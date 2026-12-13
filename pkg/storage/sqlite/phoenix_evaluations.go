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

//go:build fts5

package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"

	"github.com/teradata-labs/loom/internal/sqlitedriver"
	"github.com/teradata-labs/loom/pkg/tracedb"
)

// importPhoenixEvaluations copies what a Phoenix database holds about its
// traces beyond the spans: trace and session annotations, per-span cost
// records and session groupings. It runs in one transaction, never
// overwrites a stored row, and skips rows of traces that are excluded or
// stored under another owner, so repeating it changes nothing.
func (s *TraceDBStore) importPhoenixEvaluations(ctx context.Context, path string, opts tracedb.ImportOptions, res *tracedb.ImportResult) error {
	src, err := sql.Open("sqlite3", sqlitedriver.DSN("file:"+path+"?mode=ro", sqlitedriver.Options{BusyTimeoutMS: 5000}))
	if err != nil {
		return err
	}
	defer func() { _ = src.Close() }()
	has := func(table string) bool {
		var n int
		_ = src.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = ?`, table).Scan(&n)
		return n > 0
	}
	ts := func(v sql.NullString) any {
		if !v.Valid {
			return nil
		}
		if us := phoenixTime(v.String); us != nil {
			return *us
		}
		return nil
	}
	return withTx(ctx, s.db, func(tx *sql.Tx) error {
		// owned reports whether the trace is stored for this import's owner.
		ownedCache := map[string]bool{}
		owned := func(traceID string) (string, bool, error) {
			id := tracedb.CanonicalTraceID(traceID)
			if opts.ExcludeTraceIDs[id] || opts.ExcludeTraceIDs[traceID] {
				return id, false, nil
			}
			if ok, seen := ownedCache[id]; seen {
				return id, ok, nil
			}
			var owner string
			err := tx.QueryRowContext(ctx, `SELECT owner_user_id FROM traces WHERE trace_id = ?`, id).Scan(&owner)
			if err != nil && err != sql.ErrNoRows {
				return id, false, err
			}
			ownedCache[id] = err == nil && owner == opts.Owner
			return id, ownedCache[id], nil
		}
		added := func(r sql.Result) int {
			n, _ := r.RowsAffected()
			return int(n)
		}

		if has("project_sessions") {
			rows, err := src.QueryContext(ctx, `SELECT ps.session_id, COALESCE(p.name, ''), ps.start_time, ps.end_time
				FROM project_sessions ps LEFT JOIN projects p ON p.id = ps.project_id ORDER BY ps.id`)
			if err != nil {
				return fmt.Errorf("read Phoenix sessions: %w", err)
			}
			for rows.Next() {
				var id, project string
				var start, end sql.NullString
				if err := rows.Scan(&id, &project, &start, &end); err != nil {
					_ = rows.Close()
					return err
				}
				r, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO trace_sessions(session_id, project, start_us, end_us, owner_user_id, source)
					VALUES (?,?,?,?,?,?)`, id, project, ts(start), ts(end), opts.Owner, res.Source)
				if err != nil {
					_ = rows.Close()
					return err
				}
				res.Sessions += added(r)
			}
			if err := rows.Close(); err != nil {
				return err
			}
		}

		if has("project_session_annotations") && has("project_sessions") {
			rows, err := src.QueryContext(ctx, `SELECT ps.session_id, a.name, a.identifier, a.label, a.score, a.explanation,
				COALESCE(CAST(a.metadata AS TEXT), '{}'), a.annotator_kind, a.source, a.created_at, a.updated_at
				FROM project_session_annotations a JOIN project_sessions ps ON ps.id = a.project_session_id ORDER BY a.id`)
			if err != nil {
				return fmt.Errorf("read Phoenix session annotations: %w", err)
			}
			for rows.Next() {
				var session, name, identifier, metadata, kind, source, created, updated string
				var label, explanation sql.NullString
				var score sql.NullFloat64
				if err := rows.Scan(&session, &name, &identifier, &label, &score, &explanation, &metadata, &kind, &source,
					&created, &updated); err != nil {
					_ = rows.Close()
					return err
				}
				r, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO trace_session_annotations(session_id, name, identifier, label, score,
					explanation, metadata_json, annotator_kind, annotation_source, created_at, updated_at, owner_user_id, source)
					VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)`, session, name, identifier, label, score, explanation, metadata, kind, source,
					created, updated, opts.Owner, res.Source)
				if err != nil {
					_ = rows.Close()
					return err
				}
				res.SessionAnnotations += added(r)
			}
			if err := rows.Close(); err != nil {
				return err
			}
		}

		if has("trace_annotations") {
			rows, err := src.QueryContext(ctx, `SELECT t.trace_id, a.name, a.identifier, a.label, a.score, a.explanation,
				COALESCE(CAST(a.metadata AS TEXT), '{}'), a.annotator_kind, a.source, a.created_at, a.updated_at
				FROM trace_annotations a JOIN traces t ON t.id = a.trace_rowid ORDER BY a.id`)
			if err != nil {
				return fmt.Errorf("read Phoenix trace annotations: %w", err)
			}
			for rows.Next() {
				var traceID, name, identifier, metadata, kind, source, created, updated string
				var label, explanation sql.NullString
				var score sql.NullFloat64
				if err := rows.Scan(&traceID, &name, &identifier, &label, &score, &explanation, &metadata, &kind, &source,
					&created, &updated); err != nil {
					_ = rows.Close()
					return err
				}
				id, ok, err := owned(traceID)
				if err != nil {
					_ = rows.Close()
					return err
				}
				if !ok {
					res.EvaluationsSkipped++
					continue
				}
				r, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO trace_annotations(trace_id, name, identifier, label, score,
					explanation, metadata_json, annotator_kind, annotation_source, created_at, updated_at, owner_user_id, source)
					VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)`, id, name, identifier, label, score, explanation, metadata, kind, source,
					created, updated, opts.Owner, res.Source)
				if err != nil {
					_ = rows.Close()
					return err
				}
				res.Annotations += added(r)
			}
			if err := rows.Close(); err != nil {
				return err
			}
		}

		if has("span_costs") {
			type detail struct {
				TokenType    string   `json:"token_type"`
				IsPrompt     bool     `json:"is_prompt"`
				Cost         *float64 `json:"cost"`
				Tokens       *float64 `json:"tokens"`
				CostPerToken *float64 `json:"cost_per_token"`
			}
			details := map[int64][]detail{}
			if has("span_cost_details") {
				rows, err := src.QueryContext(ctx, `SELECT span_cost_id, token_type, is_prompt, cost, tokens, cost_per_token
					FROM span_cost_details ORDER BY id`)
				if err != nil {
					return fmt.Errorf("read Phoenix span cost details: %w", err)
				}
				for rows.Next() {
					var costID int64
					var d detail
					var cost, tokens, per sql.NullFloat64
					if err := rows.Scan(&costID, &d.TokenType, &d.IsPrompt, &cost, &tokens, &per); err != nil {
						_ = rows.Close()
						return err
					}
					for _, p := range []struct {
						v   sql.NullFloat64
						dst **float64
					}{{cost, &d.Cost}, {tokens, &d.Tokens}, {per, &d.CostPerToken}} {
						if p.v.Valid {
							v := p.v.Float64
							*p.dst = &v
						}
					}
					details[costID] = append(details[costID], d)
				}
				if err := rows.Close(); err != nil {
					return err
				}
			}
			modelJoin, modelCols := "", "'', ''"
			if has("generative_models") {
				modelJoin, modelCols = "LEFT JOIN generative_models m ON m.id = c.model_id", "COALESCE(m.name, ''), COALESCE(m.provider, '')"
			}
			// #nosec G202 -- the joined fragments are the two constants above
			rows, err := src.QueryContext(ctx, `SELECT c.id, t.trace_id, s.span_id, `+modelCols+`, c.span_start_time, c.total_cost,
				c.total_tokens, c.prompt_cost, c.prompt_tokens, c.completion_cost, c.completion_tokens
				FROM span_costs c JOIN spans s ON s.id = c.span_rowid JOIN traces t ON t.id = c.trace_rowid `+modelJoin+` ORDER BY c.id`)
			if err != nil {
				return fmt.Errorf("read Phoenix span costs: %w", err)
			}
			for rows.Next() {
				var costID int64
				var traceID, spanID, model, provider string
				var start sql.NullString
				var totalCost, totalTokens, promptCost, promptTokens, completionCost, completionTokens sql.NullFloat64
				if err := rows.Scan(&costID, &traceID, &spanID, &model, &provider, &start, &totalCost, &totalTokens, &promptCost,
					&promptTokens, &completionCost, &completionTokens); err != nil {
					_ = rows.Close()
					return err
				}
				id, ok, err := owned(traceID)
				if err != nil {
					_ = rows.Close()
					return err
				}
				if !ok {
					res.EvaluationsSkipped++
					continue
				}
				ds := details[costID]
				if ds == nil {
					ds = []detail{}
				}
				dj, err := json.Marshal(ds)
				if err != nil {
					_ = rows.Close()
					return err
				}
				r, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO trace_span_costs(trace_id, span_id, model, provider, span_start_us,
					total_cost, total_tokens, prompt_cost, prompt_tokens, completion_cost, completion_tokens, details_json,
					owner_user_id, source) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, id, spanID, model, provider, ts(start), totalCost,
					totalTokens, promptCost, promptTokens, completionCost, completionTokens, string(dj), opts.Owner, res.Source)
				if err != nil {
					_ = rows.Close()
					return err
				}
				res.SpanCosts += added(r)
			}
			if err := rows.Close(); err != nil {
				return err
			}
		}
		return nil
	})
}
