// Copyright 2026 Teradata
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//	http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.
package learning

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/teradata-labs/loom/pkg/observability"
)

// patternEffectivenessSumColumns are the columns that pattern_effectiveness got
// after its first shape shipped: the sums and counts that let a write add to a
// stored row. The CREATE TABLE text below has them too, for a new file.
var patternEffectivenessSumColumns = []struct{ name, ddl string }{
	{"total_cost_usd", "ALTER TABLE pattern_effectiveness ADD COLUMN total_cost_usd REAL"},
	{"total_latency_ms", "ALTER TABLE pattern_effectiveness ADD COLUMN total_latency_ms INTEGER"},
	{"judge_evaluations_count", "ALTER TABLE pattern_effectiveness ADD COLUMN judge_evaluations_count INTEGER"},
	{"judge_pass_count", "ALTER TABLE pattern_effectiveness ADD COLUMN judge_pass_count INTEGER"},
	{"judge_total_score", "ALTER TABLE pattern_effectiveness ADD COLUMN judge_total_score REAL"},
	{"judge_criterion_sums_json", "ALTER TABLE pattern_effectiveness ADD COLUMN judge_criterion_sums_json TEXT"},
	{"judge_criterion_counts_json", "ALTER TABLE pattern_effectiveness ADD COLUMN judge_criterion_counts_json TEXT"},
}

// sumColumnsUpgradeHelp ends the error of a column upgrade that failed. It
// says what the file is and what to do; the cause is the wrapped error.
const sumColumnsUpgradeHelp = "the table is from an earlier version of loom, and usage cannot be added to its rows without this column; " +
	"if another process holds the write lock of the database file, open the database file again when that process is done"

// sumColumnsCheckHelp ends the error of a column check that failed. The check
// reads the table's columns; it does not know yet whether the table is from
// an earlier version.
const sumColumnsCheckHelp = "the open could not read the columns of the table to see whether it is from an earlier version of loom; " +
	"if another process holds a lock on the database file, open the database file again when that process is done"

// addPatternEffectivenessSumColumns upgrades a pattern_effectiveness table that
// an earlier version created. CREATE TABLE IF NOT EXISTS does nothing to a
// table that exists, so each missing column is added with a pragma_table_info
// guard, as pkg/shuttle/human_store_sqlite.go does for its store.
//
// The upgrade adds columns only. The rows keep their values, and the new
// columns of an old row stay NULL: "not known". The tracker works out what
// they are taken to be when it next adds to such a row (the old-row rule of
// storedPatternRow.stats), so the rule is in one place and the upgrade does
// not rewrite the table.
//
// Two processes can open the same file at the same time and both find a
// column missing. The one whose ALTER TABLE then fails looks again, and goes
// on when the column is there.
//
// Each ALTER TABLE needs the write lock of the file. When another process
// holds that lock for longer than the connection's busy timeout, the upgrade
// fails with SQLite's "database is locked" and the columns added so far stay.
// The error is returned, not swallowed: the tracker cannot add to a row
// without the columns. It carries sumColumnsUpgradeHelp, which says what to
// do. The next open adds the columns that are still missing.
//
// The check for a column is a read, and it can fail on a lock too: in
// rollback-journal mode a process that commits holds the file exclusively
// for a moment. That error carries sumColumnsCheckHelp.
//
// It returns the number of columns that this call added: 0 for a file that
// has them. A column that another process added first is not counted; span
// gets the event pattern_effectiveness.column_added_by_another_process for it.
func addPatternEffectivenessSumColumns(ctx context.Context, db *sql.DB, span *observability.Span) (int, error) {
	hasColumn := func(name string) (bool, error) {
		var n int
		err := db.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM pragma_table_info('pattern_effectiveness') WHERE name = ?`, name).Scan(&n)
		if err != nil {
			return false, fmt.Errorf("look for column %s: %w (%s)", name, err, sumColumnsCheckHelp)
		}
		return n > 0, nil
	}

	added := 0
	for _, column := range patternEffectivenessSumColumns {
		present, err := hasColumn(column.name)
		if err != nil {
			return added, err
		}
		if present {
			continue
		}
		if _, addErr := db.ExecContext(ctx, column.ddl); addErr != nil {
			present, err := hasColumn(column.name)
			if err != nil {
				return added, err
			}
			if !present {
				return added, fmt.Errorf("add column %s: %w (%s)", column.name, addErr, sumColumnsUpgradeHelp)
			}
			span.AddEvent("pattern_effectiveness.column_added_by_another_process", map[string]interface{}{
				"column": column.name,
				"error":  addErr.Error(),
			})
			continue
		}
		added++
	}
	return added, nil
}

// InitSelfImprovementSchema creates database tables for self-improvement tracking.
// This extends the existing metaagent_deployments table with runtime metrics
// and improvement history tracking. It also upgrades a pattern_effectiveness
// table of an earlier version; see addPatternEffectivenessSumColumns.
func InitSelfImprovementSchema(ctx context.Context, db *sql.DB, tracer observability.Tracer) error {
	ctx, span := tracer.StartSpan(ctx, "metaagent.learning.init_self_improvement_schema")
	defer tracer.EndSpan(span)

	schema := `
	-- Runtime pattern effectiveness (complements metaagent_deployments)
	-- Tracks pattern usage across all agents, not just metaagent-generated ones
	-- Supports A/B testing and canary deployments via variant tracking
	CREATE TABLE IF NOT EXISTS pattern_effectiveness (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		pattern_name TEXT NOT NULL,
		variant TEXT DEFAULT 'default',  -- A/B testing variant (default, control, treatment, etc.)
		domain TEXT NOT NULL,
		agent_id TEXT NOT NULL,
		window_start INTEGER NOT NULL,  -- Unix timestamp
		window_end INTEGER NOT NULL,

		-- Usage metrics
		total_usages INTEGER NOT NULL,
		success_count INTEGER NOT NULL,
		failure_count INTEGER NOT NULL,
		success_rate REAL NOT NULL,

		-- Performance metrics
		avg_cost_usd REAL,
		avg_latency_ms INTEGER,
		error_types_json TEXT,  -- JSON map of error type → count

		-- Judge evaluation metrics (from multi-judge evaluation)
		judge_pass_rate REAL,  -- Percentage that passed judges (0-1)
		judge_avg_score REAL,  -- Average score across evaluations (0-100)
		judge_criterion_scores_json TEXT,  -- JSON map: "safety" -> 0.92, "cost" -> 0.85, etc.

		-- Context
		llm_provider TEXT,
		llm_model TEXT,
		created_at INTEGER DEFAULT (strftime('%s', 'now')),

		-- Sums and counts of the window. The rates and averages above are
		-- worked out from them on every write, so that a write can add to the
		-- row. NULL in a row written before these columns existed.
		-- Keep in step with patternEffectivenessSumColumns.
		total_cost_usd REAL,                -- sum that avg_cost_usd is over total_usages
		total_latency_ms INTEGER,           -- sum that avg_latency_ms is over total_usages
		judge_evaluations_count INTEGER,    -- usages that had a judge result
		judge_pass_count INTEGER,           -- evaluations that passed
		judge_total_score REAL,             -- sum that judge_avg_score is over the evaluations
		judge_criterion_sums_json TEXT,     -- JSON map: criterion -> sum of its scores
		judge_criterion_counts_json TEXT,   -- JSON map: criterion -> evaluations that scored it

		UNIQUE(pattern_name, variant, agent_id, window_start)
	);

	-- Indexes for pattern_effectiveness
	CREATE INDEX IF NOT EXISTS idx_pattern_effectiveness_pattern
		ON pattern_effectiveness(pattern_name);
	CREATE INDEX IF NOT EXISTS idx_pattern_effectiveness_variant
		ON pattern_effectiveness(variant);
	CREATE INDEX IF NOT EXISTS idx_pattern_effectiveness_pattern_variant
		ON pattern_effectiveness(pattern_name, variant);
	CREATE INDEX IF NOT EXISTS idx_pattern_effectiveness_agent
		ON pattern_effectiveness(agent_id);
	CREATE INDEX IF NOT EXISTS idx_pattern_effectiveness_domain
		ON pattern_effectiveness(domain);
	CREATE INDEX IF NOT EXISTS idx_pattern_effectiveness_window
		ON pattern_effectiveness(window_start, window_end);
	CREATE INDEX IF NOT EXISTS idx_pattern_effectiveness_success_rate
		ON pattern_effectiveness(success_rate);

	-- Improvement history
	-- Tracks all improvement proposals and their outcomes
	CREATE TABLE IF NOT EXISTS improvement_history (
		id TEXT PRIMARY KEY,  -- UUID
		type TEXT NOT NULL,   -- pattern_add, pattern_remove, parameter_tune, template_adjust, config_adjust
		description TEXT,
		confidence REAL,
		impact TEXT,  -- low, medium, high, critical
		details_json TEXT,  -- JSON: PatternChange, expected deltas, rationale

		-- Application tracking
		status TEXT NOT NULL,  -- pending, approved, applying, applied, canary_testing, rolled_back, rejected
		created_at INTEGER NOT NULL,
		applied_at INTEGER,
		applied_by TEXT,  -- "meta-agent" or "human:{user_id}"

		-- Target
		target_agent_id TEXT NOT NULL,
		domain TEXT NOT NULL,
		target_pattern TEXT,

		-- Pre/post metrics (for effectiveness tracking)
		pre_success_rate REAL,
		post_success_rate REAL,
		pre_cost_usd REAL,
		post_cost_usd REAL,
		pre_latency_ms INTEGER,
		post_latency_ms INTEGER,

		-- Rollback tracking
		rolled_back INTEGER DEFAULT 0,
		rollback_reason TEXT,
		rollback_at INTEGER,

		-- Canary test info (JSON)
		canary_test_json TEXT
	);

	-- Indexes for improvement_history
	CREATE INDEX IF NOT EXISTS idx_improvement_history_agent
		ON improvement_history(target_agent_id);
	CREATE INDEX IF NOT EXISTS idx_improvement_history_domain
		ON improvement_history(domain);
	CREATE INDEX IF NOT EXISTS idx_improvement_history_status
		ON improvement_history(status);
	CREATE INDEX IF NOT EXISTS idx_improvement_history_created_at
		ON improvement_history(created_at);
	CREATE INDEX IF NOT EXISTS idx_improvement_history_type
		ON improvement_history(type);

	-- Config snapshots (for rollback)
	-- Stores previous configurations before applying improvements
	CREATE TABLE IF NOT EXISTS config_snapshots (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		improvement_id TEXT NOT NULL,
		target_agent_id TEXT NOT NULL,
		pattern_name TEXT,

		-- Configs (YAML strings)
		previous_config TEXT NOT NULL,
		new_config TEXT NOT NULL,
		created_at INTEGER NOT NULL,

		FOREIGN KEY (improvement_id) REFERENCES improvement_history(id) ON DELETE CASCADE
	);

	-- Indexes for config_snapshots
	CREATE INDEX IF NOT EXISTS idx_config_snapshots_improvement
		ON config_snapshots(improvement_id);
	CREATE INDEX IF NOT EXISTS idx_config_snapshots_agent
		ON config_snapshots(target_agent_id);
	CREATE INDEX IF NOT EXISTS idx_config_snapshots_created_at
		ON config_snapshots(created_at);
	`

	_, err := db.ExecContext(ctx, schema)
	if err != nil {
		span.RecordError(err)
		return fmt.Errorf("failed to initialize self-improvement schema: %w", err)
	}

	// The span says whether this open upgraded the file: how many columns it
	// added, also when the upgrade then failed.
	columnsAdded, err := addPatternEffectivenessSumColumns(ctx, db, span)
	span.SetAttribute("pattern_effectiveness_columns_added", columnsAdded)
	if err != nil {
		span.RecordError(err)
		return fmt.Errorf("failed to upgrade pattern_effectiveness: %w", err)
	}

	span.Status = observability.Status{Code: observability.StatusOK, Message: "Self-improvement schema initialized"}
	tracer.RecordMetric("metaagent.schema.init", 1.0, map[string]string{
		"success": "true",
	})

	return nil
}
