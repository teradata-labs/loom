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
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"sync"
	"time"

	"github.com/google/uuid"
	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/communication"
	"github.com/teradata-labs/loom/pkg/observability"
	"go.uber.org/zap"
)

// PatternEffectivenessTracker tracks pattern usage effectiveness in real-time.
// Runs as a background goroutine, aggregating metrics and flushing to database
// and MessageBus periodically.
//
// Thread-safe for concurrent RecordUsage calls from multiple agents.
type PatternEffectivenessTracker struct {
	db     *sql.DB
	tracer observability.Tracer
	bus    *communication.MessageBus

	windowSize    time.Duration // Aggregation window (default: 1 hour)
	flushInterval time.Duration // Batch write interval (default: 5 minutes)

	// In-memory buffer: key = "pattern:variant:agent:window_start" → stats
	buffer   map[string]*patternStats
	bufferMu sync.RWMutex

	// flushSem lets one flush run at a time. A flush holds it from before it
	// takes the buffer until its transaction is committed or has failed. A
	// flush that starts while another is in flight (the background loop's
	// tick against an explicit flush) therefore waits for it, and does not
	// find the buffer empty and report success while the usage it was asked
	// to flush is still uncommitted. It is a channel, not a sync.Mutex, so
	// that the wait ends when the caller's context does.
	flushSem chan struct{}

	// Background goroutine control
	stopChan chan struct{}
	wg       sync.WaitGroup
	started  bool
	mu       sync.Mutex // Protects started flag
}

// patternStats holds aggregated statistics for a pattern variant during a time window.
type patternStats struct {
	PatternName string
	Variant     string
	Domain      string
	AgentID     string
	WindowStart time.Time
	WindowEnd   time.Time

	TotalUsages    int
	SuccessCount   int
	FailureCount   int
	TotalCostUSD   float64
	TotalLatencyMS int64
	ErrorTypes     map[string]int
	LLMProvider    string
	LLMModel       string

	// Judge evaluation metrics (optional)
	JudgeEvaluationsCount int                // Number of judge evaluations
	JudgePassCount        int                // Number that passed judges
	JudgeTotalScore       float64            // Sum of all judge scores
	JudgeCriterionScores  map[string]float64 // Sum of scores per criterion (safety, cost, etc.)
	JudgeCriterionCounts  map[string]int     // Count per criterion (for averaging)
}

// NewPatternEffectivenessTracker creates a new pattern effectiveness tracker.
//
// Parameters:
//   - db: SQLite database with pattern_effectiveness table (see schema.go)
//   - tracer: Observability tracer for instrumentation
//   - bus: MessageBus for publishing aggregated metrics (optional, can be nil)
//   - windowSize: Aggregation window (e.g., 1 hour)
//   - flushInterval: How often to batch-write to DB (e.g., 5 minutes)
func NewPatternEffectivenessTracker(
	db *sql.DB,
	tracer observability.Tracer,
	bus *communication.MessageBus,
	windowSize time.Duration,
	flushInterval time.Duration,
) *PatternEffectivenessTracker {
	if windowSize == 0 {
		windowSize = 1 * time.Hour
	}
	if flushInterval == 0 {
		flushInterval = 5 * time.Minute
	}

	return &PatternEffectivenessTracker{
		db:            db,
		tracer:        tracer,
		bus:           bus,
		windowSize:    windowSize,
		flushInterval: flushInterval,
		buffer:        make(map[string]*patternStats),
		flushSem:      make(chan struct{}, 1),
		stopChan:      make(chan struct{}),
	}
}

// Start begins the background goroutine for periodic flushing.
// Safe to call multiple times (subsequent calls are no-ops).
func (t *PatternEffectivenessTracker) Start(ctx context.Context) error {
	t.mu.Lock()
	defer t.mu.Unlock()

	if t.started {
		return nil // Already started
	}

	_, span := t.tracer.StartSpan(ctx, "metaagent.learning.pattern_tracker.start")
	defer t.tracer.EndSpan(span)

	t.wg.Add(1)
	go t.flushLoop()

	t.started = true
	span.Status = observability.Status{Code: observability.StatusOK, Message: "Pattern tracker started"}
	return nil
}

// Stop gracefully stops the background goroutine and flushes remaining data.
// Blocks until all pending data is flushed to database. That includes the
// usage of a background flush that failed: it is back in the buffer, and the
// final flush writes it. When the final flush fails, Stop returns its error
// and the usage is not stored.
func (t *PatternEffectivenessTracker) Stop(ctx context.Context) error {
	t.mu.Lock()
	if !t.started {
		t.mu.Unlock()
		return nil // Not started, nothing to stop
	}
	// Mark as stopped before releasing lock to prevent double-stop
	t.started = false
	t.mu.Unlock()

	ctx, span := t.tracer.StartSpan(ctx, "metaagent.learning.pattern_tracker.stop")
	defer t.tracer.EndSpan(span)

	// Signal stop
	close(t.stopChan)

	// Wait for background goroutine to finish
	t.wg.Wait()

	// Final flush
	if err := t.flush(ctx); err != nil {
		span.RecordError(err)
		return fmt.Errorf("failed to flush on stop: %w", err)
	}

	span.Status = observability.Status{Code: observability.StatusOK, Message: "Pattern tracker stopped"}
	return nil
}

// RecordUsage records a single pattern usage event.
// Variant is extracted from context or defaults to "default".
// judgeResult is optional - if provided, judge evaluation metrics will be tracked.
//
// A figure is counted only when it is a finite number, so that no NaN or
// infinity gets into a sum, and each average stays over the figures that
// were counted:
//   - a criterion score of the judge result that is not finite is left out;
//     the rest of the judge result counts.
//   - a judge result whose final score is not finite is left out whole; the
//     usage counts.
//   - a usage whose cost is not finite is refused whole. The cost average is
//     over the usages of the row, so the usage cannot count without a cost.
//
// RecordUsage has no error to return. It reports each such value at error
// level and in the trace (reportNonFiniteValue). A NaN that got into a sum
// would be stored as NULL and read back as 0, and a non-finite criterion sum
// cannot be encoded, so it would stop the flush.
//
// Thread-safe for concurrent calls.
func (t *PatternEffectivenessTracker) RecordUsage(
	ctx context.Context,
	patternName string,
	variant string,
	domain string,
	agentID string,
	success bool,
	costUSD float64,
	latency time.Duration,
	errorType string,
	llmProvider string,
	llmModel string,
	judgeResult *loomv1.EvaluateResponse, // Optional: multi-judge evaluation result
) {
	_, span := t.tracer.StartSpan(ctx, "metaagent.learning.pattern_tracker.record_usage")
	defer t.tracer.EndSpan(span)

	// Normalize variant
	if variant == "" {
		variant = "default"
	}

	// Report what is not a finite number, before the buffer lock is taken.
	costIsFinite := isFinite(costUSD)
	judgeIsFinite := judgeResult != nil && isFinite(judgeResult.FinalScore)
	if !costIsFinite {
		t.reportNonFiniteValue(span, patternName, variant, agentID, nonFiniteValue{
			field: "cost_usd", value: costUSD, leftOut: "usage",
		})
		span.Status = observability.Status{Code: observability.StatusError, Message: "Usage refused: the cost is not a finite number"}
		return
	}
	if judgeResult != nil {
		if !judgeIsFinite {
			t.reportNonFiniteValue(span, patternName, variant, agentID, nonFiniteValue{
				field: "judge_final_score", value: judgeResult.FinalScore, leftOut: "judge result",
			})
		} else {
			for dimension, score := range judgeResult.DimensionScores {
				if !isFinite(score) {
					t.reportNonFiniteValue(span, patternName, variant, agentID, nonFiniteValue{
						field: "judge_dimension_score", dimension: dimension, value: score, leftOut: "criterion score",
					})
				}
			}
		}
	}

	// Calculate time window
	now := time.Now()
	windowStart := now.Truncate(t.windowSize)
	windowEnd := windowStart.Add(t.windowSize)

	// Generate buffer key: pattern:variant:agent:window_start
	key := fmt.Sprintf("%s:%s:%s:%d", patternName, variant, agentID, windowStart.Unix())

	// Update in-memory buffer
	t.bufferMu.Lock()
	defer t.bufferMu.Unlock()

	stats, exists := t.buffer[key]
	if !exists {
		stats = &patternStats{
			PatternName:          patternName,
			Variant:              variant,
			Domain:               domain,
			AgentID:              agentID,
			WindowStart:          windowStart,
			WindowEnd:            windowEnd,
			ErrorTypes:           make(map[string]int),
			LLMProvider:          llmProvider,
			LLMModel:             llmModel,
			JudgeCriterionScores: make(map[string]float64),
			JudgeCriterionCounts: make(map[string]int),
		}
		t.buffer[key] = stats
	}

	// Aggregate metrics
	stats.TotalUsages++
	if success {
		stats.SuccessCount++
	} else {
		stats.FailureCount++
		if errorType != "" {
			stats.ErrorTypes[errorType]++
		}
	}
	stats.TotalCostUSD += costUSD
	stats.TotalLatencyMS += latency.Milliseconds()

	// Aggregate judge evaluation metrics if provided, the finite ones only
	if judgeIsFinite {
		stats.JudgeEvaluationsCount++
		if judgeResult.Passed {
			stats.JudgePassCount++
		}
		stats.JudgeTotalScore += judgeResult.FinalScore

		// Aggregate dimension scores
		for dimension, score := range judgeResult.DimensionScores {
			if !isFinite(score) {
				continue
			}
			stats.JudgeCriterionScores[dimension] += score
			stats.JudgeCriterionCounts[dimension]++
		}
	}

	// Update span attributes
	span.SetAttribute("pattern_name", patternName)
	span.SetAttribute("variant", variant)
	span.SetAttribute("domain", domain)
	span.SetAttribute("agent_id", agentID)
	span.SetAttribute("success", success)
	span.Status = observability.Status{Code: observability.StatusOK, Message: "Usage recorded"}

	t.tracer.RecordMetric("metaagent.pattern_tracker.usage_recorded", 1.0, map[string]string{
		"pattern": patternName,
		"variant": variant,
		"success": fmt.Sprintf("%t", success),
	})
}

// isFinite reports whether f is a number that a sum and a JSON column can
// hold: not NaN and not an infinity.
func isFinite(f float64) bool {
	return !math.IsNaN(f) && !math.IsInf(f, 0)
}

// nonFiniteValue is a figure that RecordUsage did not count.
type nonFiniteValue struct {
	field     string // cost_usd, judge_final_score or judge_dimension_score
	dimension string // the criterion, for judge_dimension_score
	value     float64
	leftOut   string // what is not counted because of it
}

// reportNonFiniteValue says, at error level and in the trace, that
// RecordUsage did not count a figure because it is not a finite number. span
// is the span of that RecordUsage call. The line goes to zap's global logger,
// as in reportUndecodableColumn, with the same limit: a program that sets no
// global logger and no recording tracer (looms eval) gets no message.
func (t *PatternEffectivenessTracker) reportNonFiniteValue(span *observability.Span, patternName, variant, agentID string, v nonFiniteValue) {
	value := strconv.FormatFloat(v.value, 'g', -1, 64)
	zap.L().Error("pattern tracker: a recorded figure is not a finite number; it is not counted",
		zap.String("pattern_name", patternName),
		zap.String("variant", variant),
		zap.String("agent_id", agentID),
		zap.String("field", v.field),
		zap.String("dimension", v.dimension),
		zap.String("value", value),
		zap.String("left_out", v.leftOut),
	)
	span.AddEvent("pattern_tracker.non_finite_value", map[string]interface{}{
		"pattern_name": patternName,
		"variant":      variant,
		"agent_id":     agentID,
		"field":        v.field,
		"dimension":    v.dimension,
		"value":        value,
		"left_out":     v.leftOut,
	})
	t.tracer.RecordMetric("metaagent.pattern_tracker.non_finite_values", 1.0, map[string]string{
		"pattern": patternName,
		"field":   v.field,
	})
}

// flushLoop runs in background, periodically flushing buffered metrics.
func (t *PatternEffectivenessTracker) flushLoop() {
	defer t.wg.Done()

	ticker := time.NewTicker(t.flushInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			ctx := context.Background()
			if err := t.flush(ctx); err != nil {
				errCtx, span := t.tracer.StartSpan(ctx, "metaagent.learning.pattern_tracker.flush_error")
				_ = errCtx // Context returned from tracing
				span.RecordError(err)
				span.Status = observability.Status{Code: observability.StatusError, Message: err.Error()}
				t.tracer.EndSpan(span)
			}
		case <-t.stopChan:
			return
		}
	}
}

// flush writes buffered metrics to database and publishes to MessageBus.
//
// The background loop calls it on every tick and Stop calls it once more after
// the loop has ended. Flushes run one at a time: a call that starts while
// another flush is in flight waits for that flush to commit or fail, then
// writes what is in the buffer.
//
// The buffer holds the usage since the last flush, and the table holds one
// row for each pattern, variant, agent and window. A write therefore adds to
// the row that is stored (see mergeIntoStoredRow); it never replaces it. A
// second flush in a window, the retry of a failed flush, a tracker that starts
// again and another tracker on the same file all add to the same row.
//
// A flush that fails puts the usage it took back into the buffer and returns
// the error, so the next flush writes that usage again. When flush returns
// nil, every usage recorded before the call is committed, and it stays in its
// row. The one exception is a buffer entry that cannot be encoded (see
// writeSnapshot): no retry can write it, so the flush drops it, reports it,
// and stores the rest. The metric of each written row goes to the MessageBus after the
// commit: it is the row as stored, the window so far. If ctx ends while the
// call waits for the flush in flight, flush returns the context's error and
// leaves the buffer as it is.
//
// Limit: while every flush fails, the buffer keeps one entry for each
// pattern, variant, agent and window that was used, with no cap.
func (t *PatternEffectivenessTracker) flush(ctx context.Context) (err error) {
	ctx, span := t.tracer.StartSpan(ctx, "metaagent.learning.pattern_tracker.flush")
	defer t.tracer.EndSpan(span)

	// One flush at a time; see flushSem.
	select {
	case t.flushSem <- struct{}{}:
		defer func() { <-t.flushSem }()
	case <-ctx.Done():
		err := fmt.Errorf("wait for the flush in flight: %w", ctx.Err())
		span.RecordError(err) // also sets the span's status to error
		return err
	}

	// Snapshot and clear buffer
	t.bufferMu.Lock()
	snapshot := t.buffer
	t.buffer = make(map[string]*patternStats)
	t.bufferMu.Unlock()

	if len(snapshot) == 0 {
		span.Status = observability.Status{Code: observability.StatusOK, Message: "No data to flush"}
		return nil
	}

	// A failed flush gives back what it took, and its span says how much is
	// held for the next flush. This runs before the deferred release of
	// flushSem, so the flush that waits finds the usage in the buffer.
	defer func() {
		if err != nil {
			keys, usages := t.restoreBuffer(snapshot)
			span.RecordError(err) // also sets the span's status to error
			span.SetAttribute("restored_keys", keys)
			span.SetAttribute("restored_usages", usages)
			t.tracer.RecordMetric("metaagent.pattern_tracker.usages_restored", float64(usages), nil)
		}
	}()

	written, dropped, err := t.writeSnapshot(ctx, snapshot)
	if err != nil {
		return err
	}

	// The columns that could not be decoded are rebuilt now, not before.
	for _, m := range written {
		for _, column := range m.undecodable {
			t.reportUndecodableColumn(ctx, m.stats, column)
		}
	}

	// The entries that cannot be encoded are dropped now, not before: a
	// flush that failed put them back with the rest.
	for _, entry := range dropped {
		t.reportDroppedEntry(ctx, entry)
	}
	if len(dropped) > 0 {
		span.SetAttribute("entries_dropped", len(dropped))
	}

	// Publish to MessageBus if available. Only now: a subscriber must not
	// get a metric for a row that a failed commit did not store, and a flush
	// that is tried again must not publish the same write twice.
	if t.bus != nil {
		for _, m := range written {
			if err := t.publishMetric(ctx, m.stats, m.successRate, m.avgCost, m.avgLatency); err != nil {
				// Log error but don't fail the flush
				span.RecordError(err)
			}
		}
	}

	span.SetAttribute("records_written", len(written))
	span.Status = observability.Status{Code: observability.StatusOK, Message: "Flush completed"}
	t.tracer.RecordMetric("metaagent.pattern_tracker.records_flushed", float64(len(written)), nil)

	return nil
}

// The three statements that add the usage of one buffer entry to its row.
const (
	// ensurePatternRowSQL creates an empty row for a key and window that has
	// none. A row that exists is left as it is.
	ensurePatternRowSQL = `
		INSERT INTO pattern_effectiveness (
			pattern_name, variant, domain, agent_id,
			window_start, window_end,
			total_usages, success_count, failure_count, success_rate,
			avg_cost_usd, avg_latency_ms, error_types_json,
			total_cost_usd, total_latency_ms,
			judge_evaluations_count, judge_pass_count, judge_total_score,
			judge_criterion_sums_json, judge_criterion_counts_json,
			llm_provider, llm_model
		) VALUES (?, ?, ?, ?, ?, ?, 0, 0, 0, 0, 0, 0, '{}', 0, 0, 0, 0, 0, '{}', '{}', ?, ?)
		ON CONFLICT(pattern_name, variant, agent_id, window_start) DO NOTHING
	`

	readPatternRowSQL = `
		SELECT
			domain, llm_provider, llm_model,
			total_usages, success_count, failure_count,
			avg_cost_usd, avg_latency_ms, error_types_json,
			judge_pass_rate, judge_avg_score, judge_criterion_scores_json,
			total_cost_usd, total_latency_ms,
			judge_evaluations_count, judge_pass_count, judge_total_score,
			judge_criterion_sums_json, judge_criterion_counts_json
		FROM pattern_effectiveness
		WHERE pattern_name = ? AND variant = ? AND agent_id = ? AND window_start = ?
	`

	// writePatternRowSQL leaves the columns that the first write of the window
	// set (domain, window end, LLM provider and model) as they are.
	writePatternRowSQL = `
		UPDATE pattern_effectiveness SET
			total_usages = ?, success_count = ?, failure_count = ?, success_rate = ?,
			avg_cost_usd = ?, avg_latency_ms = ?, error_types_json = ?,
			judge_pass_rate = ?, judge_avg_score = ?, judge_criterion_scores_json = ?,
			total_cost_usd = ?, total_latency_ms = ?,
			judge_evaluations_count = ?, judge_pass_count = ?, judge_total_score = ?,
			judge_criterion_sums_json = ?, judge_criterion_counts_json = ?
		WHERE pattern_name = ? AND variant = ? AND agent_id = ? AND window_start = ?
	`
)

// patternRowStatements are the prepared statements of one flush transaction.
type patternRowStatements struct {
	ensure, read, write *sql.Stmt
}

// writeSnapshot adds every entry of snapshot to its row, in one transaction.
// It returns the rows as they are stored after the commit. On an error nothing
// is stored; flush then puts snapshot back into the buffer, so writeSnapshot
// must not change the entries.
//
// An entry that cannot be encoded (unencodableEntryError) is not an error of
// the flush. No retry can write it, and as an error it would keep every other
// key out of the table on every later flush. writeSnapshot writes nothing for
// it, goes on with the other entries, and returns it as dropped; flush
// reports it after the commit and does not put it back.
func (t *PatternEffectivenessTracker) writeSnapshot(
	ctx context.Context,
	snapshot map[string]*patternStats,
) (written []writtenMetric, dropped []droppedEntry, err error) {
	tx, err := t.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to begin transaction: %w", err)
	}
	defer func() {
		_ = tx.Rollback() // Rollback is safe to call even after commit
	}()

	var stmts patternRowStatements
	for _, prepare := range []struct {
		stmt **sql.Stmt
		sql  string
	}{
		{&stmts.ensure, ensurePatternRowSQL},
		{&stmts.read, readPatternRowSQL},
		{&stmts.write, writePatternRowSQL},
	} {
		stmt, err := tx.PrepareContext(ctx, prepare.sql)
		if err != nil {
			return nil, nil, fmt.Errorf("failed to prepare statement: %w", err)
		}
		defer func() { _ = stmt.Close() }()
		*prepare.stmt = stmt
	}

	written = make([]writtenMetric, 0, len(snapshot))
	for _, stats := range snapshot {
		metric, err := mergeIntoStoredRow(ctx, stmts, stats)
		var unencodable *unencodableEntryError
		if errors.As(err, &unencodable) {
			dropped = append(dropped, droppedEntry{stats: stats, err: unencodable.err})
			continue
		}
		if err != nil {
			return nil, nil, err
		}
		written = append(written, metric)
	}

	if err := tx.Commit(); err != nil {
		return nil, nil, fmt.Errorf("failed to commit transaction: %w", err)
	}
	return written, dropped, nil
}

// unencodableEntryError is the error of mergeIntoStoredRow for a buffer entry
// whose figures cannot be encoded for the table: alone, or added to its
// stored row. The cause is a sum that is not a finite number, which JSON
// cannot hold. RecordUsage counts finite figures only, but finite figures can
// add up to an infinity.
type unencodableEntryError struct {
	err error
}

func (e *unencodableEntryError) Error() string {
	return "the entry cannot be encoded: " + e.err.Error()
}

func (e *unencodableEntryError) Unwrap() error { return e.err }

// droppedEntry is a buffer entry that a flush did not write because it cannot
// be encoded, with the encoder's error.
type droppedEntry struct {
	stats *patternStats
	err   error
}

// reportDroppedEntry says, at error level and in the trace, that a flush
// dropped a buffer entry it could not encode, with the key of the entry and
// the usages that are lost with it. flush calls it after the commit. The line
// goes to zap's global logger, with the limit of reportUndecodableColumn.
func (t *PatternEffectivenessTracker) reportDroppedEntry(ctx context.Context, entry droppedEntry) {
	zap.L().Error("pattern tracker: a buffer entry cannot be encoded; its usage is dropped",
		zap.String("pattern_name", entry.stats.PatternName),
		zap.String("variant", entry.stats.Variant),
		zap.String("agent_id", entry.stats.AgentID),
		zap.Int64("window_start", entry.stats.WindowStart.Unix()),
		zap.Int("dropped_usages", entry.stats.TotalUsages),
		zap.Error(entry.err),
	)
	if span := observability.SpanFromContext(ctx); span != nil {
		span.AddEvent("pattern_tracker.entry_dropped", map[string]interface{}{
			"pattern_name":   entry.stats.PatternName,
			"variant":        entry.stats.Variant,
			"agent_id":       entry.stats.AgentID,
			"window_start":   entry.stats.WindowStart.Unix(),
			"dropped_usages": entry.stats.TotalUsages,
			"error":          entry.err.Error(),
		})
	}
	t.tracer.RecordMetric("metaagent.pattern_tracker.entries_dropped", 1.0, map[string]string{
		"pattern": entry.stats.PatternName,
	})
}

// mergeIntoStoredRow adds the usage in recorded (one buffer entry: the usage
// of its key since the last flush) to the row of that key and window, and
// returns the row as it now is. It does not change recorded.
//
// The row holds the sums and counts of the window, and the rates and averages
// that the readers use are worked out from them on every write. So two writes
// of a key give the same row as one write of all their usage.
//
// The first statement is a write on purpose. It takes the database's write
// lock, where a tracker on another connection waits for its busy timeout. A
// transaction that read the row first would fail with "database is locked",
// with no wait, when another writer got in between its read and its write.
//
// A JSON column of the stored row that cannot be decoded does not fail the
// write; see storedPatternRow.stats. The returned metric names such columns.
//
// When the figures of recorded cannot be encoded, alone or added to the row,
// the error is an unencodableEntryError and nothing is written for the entry.
func mergeIntoStoredRow(ctx context.Context, stmts patternRowStatements, recorded *patternStats) (writtenMetric, error) {
	key := []any{recorded.PatternName, recorded.Variant, recorded.AgentID, recorded.WindowStart.Unix()}

	// An entry that cannot be encoded on its own is refused before the first
	// statement, so that no empty row is created for it.
	if _, err := recorded.metric(); err != nil {
		return writtenMetric{}, &unencodableEntryError{err: err}
	}

	if _, err := stmts.ensure.ExecContext(ctx,
		recorded.PatternName, recorded.Variant, recorded.Domain, recorded.AgentID,
		recorded.WindowStart.Unix(), recorded.WindowEnd.Unix(),
		recorded.LLMProvider, recorded.LLMModel,
	); err != nil {
		return writtenMetric{}, fmt.Errorf("failed to insert pattern effectiveness: %w", err)
	}

	var row storedPatternRow
	if err := stmts.read.QueryRowContext(ctx, key...).Scan(
		&row.domain, &row.llmProvider, &row.llmModel,
		&row.totalUsages, &row.successCount, &row.failureCount,
		&row.avgCostUSD, &row.avgLatencyMS, &row.errorTypesJSON,
		&row.judgePassRate, &row.judgeAvgScore, &row.judgeCriterionScoresJSON,
		&row.totalCostUSD, &row.totalLatencyMS,
		&row.judgeEvaluationsCount, &row.judgePassCount, &row.judgeTotalScore,
		&row.judgeCriterionSumsJSON, &row.judgeCriterionCountsJSON,
	); err != nil {
		return writtenMetric{}, fmt.Errorf("failed to read pattern effectiveness: %w", err)
	}

	merged, undecodable := row.stats(recorded)
	merged.merge(recorded)

	// The entry can be encoded alone (checked above) and not with its row:
	// the row had figures, so the first statement did not create it, and
	// nothing has been written for this entry.
	metric, err := merged.metric()
	if err != nil {
		return writtenMetric{}, &unencodableEntryError{err: err}
	}
	metric.undecodable = undecodable

	args := append([]any{
		merged.TotalUsages, merged.SuccessCount, merged.FailureCount, metric.successRate,
		metric.avgCost, metric.avgLatency, metric.errorTypesJSON,
		metric.judgePassRate, metric.judgeAvgScore, metric.judgeCriterionScoresJSON,
		merged.TotalCostUSD, merged.TotalLatencyMS,
		merged.JudgeEvaluationsCount, merged.JudgePassCount, merged.JudgeTotalScore,
		metric.judgeCriterionSumsJSON, metric.judgeCriterionCountsJSON,
	}, key...)
	if _, err := stmts.write.ExecContext(ctx, args...); err != nil {
		return writtenMetric{}, fmt.Errorf("failed to update pattern effectiveness: %w", err)
	}
	return metric, nil
}

// storedPatternRow is the row of one key and window as the database holds it.
// A column that can be NULL is a Null type. The sums and counts (from
// totalCostUSD on) are NULL in a row that a version before them wrote.
type storedPatternRow struct {
	domain, llmProvider, llmModel sql.NullString

	totalUsages, successCount, failureCount int64
	avgCostUSD                              sql.NullFloat64
	avgLatencyMS                            sql.NullInt64
	errorTypesJSON                          sql.NullString

	judgePassRate, judgeAvgScore sql.NullFloat64
	judgeCriterionScoresJSON     sql.NullString

	totalCostUSD             sql.NullFloat64
	totalLatencyMS           sql.NullInt64
	judgeEvaluationsCount    sql.NullInt64
	judgePassCount           sql.NullInt64
	judgeTotalScore          sql.NullFloat64
	judgeCriterionSumsJSON   sql.NullString
	judgeCriterionCountsJSON sql.NullString
}

// stats returns the row as the sums and counts that merge adds to. key gives
// the pattern, variant, agent and window, which the caller read the row by.
//
// Old-row rule. A row that a version before the sums wrote has averages and
// rates only. Its missing figures are taken to be:
//   - cost sum and latency sum: the average times the row's usages. The
//     average was the sum over those usages, so this is the sum again (the
//     latency average was an integer division; up to one millisecond for each
//     usage is lost). An average that is NULL is taken as 0. The earlier
//     write stored a NULL only for a NaN, which SQLite keeps as NULL; that
//     figure is lost. RecordUsage no longer lets a NaN in.
//   - judge evaluations: the row's usages when the row has a judge figure,
//     otherwise none. The row does not say how many of its usages were judged.
//     Two recorders shipped with the old schema, and the rule gives the true
//     count for the rows of both. The eval runner records a usage only with
//     its judge result, so each of its rows has a judge figure for every
//     usage. looms serve of v1.3.0 recorded usage with no judge result
//     (Agent called Orchestrator.RecordPatternUsage; removed in f38df287,
//     #278, before v1.4.0), so its rows have no judge figure and count no
//     evaluation. Only a row where some usages were judged and others were
//     not gets a count that is too high: its old judge figures then weigh
//     more in the merged averages than they should. No shipped recorder
//     wrote such a row; an embedder that calls RecordUsage itself can.
//   - judge passes and score sum: the pass rate and the average score times
//     the evaluations.
//   - sum and count of each criterion: its average times the evaluations, and
//     the evaluations.
//
// A JSON column that cannot be decoded. A flush is one transaction over all
// keys, so an error here would keep every key out of the table on every later
// flush, for as long as the buffer holds an entry of this row's window. The
// column is therefore taken as far as it can be, and the write rebuilds it:
//   - error types: taken as empty. The earlier counts are lost.
//   - criterion sums or counts: the pair is taken as missing, and the stored
//     averages give the sums as for an old row. When the averages cannot be
//     decoded either, the criteria are taken as empty.
//   - criterion averages of a row with good sums: not read. The write works
//     them out again from the sums; nothing is lost.
//
// Every other figure of the row is a number column and stays exact. stats
// returns the columns it could not decode; flush reports each one after the
// commit (reportUndecodableColumn). No writer in loom stores such a column:
// each one is json.Marshal output. A hand edit or another program can.
func (r *storedPatternRow) stats(key *patternStats) (*patternStats, []undecodableColumn) {
	s := &patternStats{
		PatternName: key.PatternName,
		Variant:     key.Variant,
		AgentID:     key.AgentID,
		WindowStart: key.WindowStart,
		WindowEnd:   key.WindowEnd,

		Domain:      r.domain.String,
		LLMProvider: r.llmProvider.String,
		LLMModel:    r.llmModel.String,

		TotalUsages:  int(r.totalUsages),
		SuccessCount: int(r.successCount),
		FailureCount: int(r.failureCount),

		ErrorTypes:           make(map[string]int),
		JudgeCriterionScores: make(map[string]float64),
		JudgeCriterionCounts: make(map[string]int),
	}
	var undecodable []undecodableColumn
	usages := float64(r.totalUsages)

	s.TotalCostUSD = r.avgCostUSD.Float64 * usages
	if r.totalCostUSD.Valid {
		s.TotalCostUSD = r.totalCostUSD.Float64
	}
	s.TotalLatencyMS = r.avgLatencyMS.Int64 * r.totalUsages
	if r.totalLatencyMS.Valid {
		s.TotalLatencyMS = r.totalLatencyMS.Int64
	}

	if errorTypes, err := decodeStoredMap[int](r.errorTypesJSON); err != nil {
		undecodable = append(undecodable, undecodableColumn{name: "error_types_json", err: err})
	} else {
		s.ErrorTypes = errorTypes
	}

	// The sums and counts of each criterion, when the row has both and both
	// can be decoded.
	haveCriterionSums := false
	if r.judgeCriterionSumsJSON.Valid && r.judgeCriterionCountsJSON.Valid {
		sums, sumsErr := decodeStoredMap[float64](r.judgeCriterionSumsJSON)
		counts, countsErr := decodeStoredMap[int](r.judgeCriterionCountsJSON)
		if sumsErr != nil {
			undecodable = append(undecodable, undecodableColumn{name: "judge_criterion_sums_json", err: sumsErr})
		}
		if countsErr != nil {
			undecodable = append(undecodable, undecodableColumn{name: "judge_criterion_counts_json", err: countsErr})
		}
		if sumsErr == nil && countsErr == nil {
			s.JudgeCriterionScores, s.JudgeCriterionCounts = sums, counts
			haveCriterionSums = true
		}
	}

	// Otherwise the averages of each criterion stand in for them.
	criterionAverages := make(map[string]float64)
	if !haveCriterionSums {
		averages, err := decodeStoredMap[float64](r.judgeCriterionScoresJSON)
		if err != nil {
			undecodable = append(undecodable, undecodableColumn{name: "judge_criterion_scores_json", err: err})
		} else {
			criterionAverages = averages
		}
	}

	evaluations := int64(0)
	if r.judgePassRate.Valid || r.judgeAvgScore.Valid || len(criterionAverages) > 0 {
		evaluations = r.totalUsages
	}
	if r.judgeEvaluationsCount.Valid {
		evaluations = r.judgeEvaluationsCount.Int64
	}
	s.JudgeEvaluationsCount = int(evaluations)

	s.JudgePassCount = int(math.Round(r.judgePassRate.Float64 * float64(evaluations)))
	if r.judgePassCount.Valid {
		s.JudgePassCount = int(r.judgePassCount.Int64)
	}
	s.JudgeTotalScore = r.judgeAvgScore.Float64 * float64(evaluations)
	if r.judgeTotalScore.Valid {
		s.JudgeTotalScore = r.judgeTotalScore.Float64
	}

	if !haveCriterionSums {
		for criterion, average := range criterionAverages {
			s.JudgeCriterionScores[criterion] = average * float64(evaluations)
			s.JudgeCriterionCounts[criterion] = int(evaluations)
		}
	}

	return s, undecodable
}

// undecodableColumn is a JSON column of a stored row that stats could not
// decode, with the decoder's error.
type undecodableColumn struct {
	name string
	err  error
}

// decodeStoredMap decodes a stored JSON map column. NULL and the empty string
// are an empty map. On an error it returns no map: json.Unmarshal can fill a
// map in part before it fails.
func decodeStoredMap[V int | float64](column sql.NullString) (map[string]V, error) {
	decoded := make(map[string]V)
	if !column.Valid || column.String == "" {
		return decoded, nil
	}
	if err := json.Unmarshal([]byte(column.String), &decoded); err != nil {
		return nil, err
	}
	if decoded == nil { // the JSON text "null"
		decoded = make(map[string]V)
	}
	return decoded, nil
}

// reportUndecodableColumn says, at error level and in the trace, that a write
// rebuilt a stored JSON column it could not decode. flush calls it after the
// commit for each such column. row gives the key of the row.
//
// The tracker has no logger of its own, so the line goes to zap's global
// logger, as in pkg/llm/tool_schema.go. looms serve sets that logger; a
// program that does not (looms eval) gets no line, and with a tracer that
// drops spans it gets no span event either.
func (t *PatternEffectivenessTracker) reportUndecodableColumn(ctx context.Context, row *patternStats, column undecodableColumn) {
	zap.L().Error("pattern tracker: a stored column of pattern_effectiveness could not be decoded; the write rebuilt it without its earlier content",
		zap.String("column", column.name),
		zap.String("pattern_name", row.PatternName),
		zap.String("variant", row.Variant),
		zap.String("agent_id", row.AgentID),
		zap.Int64("window_start", row.WindowStart.Unix()),
		zap.Error(column.err),
	)
	if span := observability.SpanFromContext(ctx); span != nil {
		span.AddEvent("pattern_tracker.stored_column_undecodable", map[string]interface{}{
			"column":       column.name,
			"pattern_name": row.PatternName,
			"variant":      row.Variant,
			"agent_id":     row.AgentID,
			"window_start": row.WindowStart.Unix(),
			"error":        column.err.Error(),
		})
	}
	t.tracer.RecordMetric("metaagent.pattern_tracker.undecodable_columns", 1.0, map[string]string{
		"column": column.name,
	})
}

// writtenMetric is one row as flush stored it: the sums and counts in stats,
// and the columns that are worked out from them. flush keeps it until the
// commit and then publishes it.
type writtenMetric struct {
	stats       *patternStats
	successRate float64
	avgCost     float64
	avgLatency  int64

	errorTypesJSON string

	// nil when the row has no judge evaluation
	judgePassRate            *float64
	judgeAvgScore            *float64
	judgeCriterionScoresJSON *string

	judgeCriterionSumsJSON   string
	judgeCriterionCountsJSON string

	// undecodable are the JSON columns of the stored row that could not be
	// decoded and that this write rebuilt.
	undecodable []undecodableColumn
}

// metric works out the rates, averages and JSON columns of a row from its
// sums and counts.
func (s *patternStats) metric() (writtenMetric, error) {
	m := writtenMetric{stats: s}

	if s.TotalUsages > 0 {
		m.successRate = float64(s.SuccessCount) / float64(s.TotalUsages)
		m.avgCost = s.TotalCostUSD / float64(s.TotalUsages)
		m.avgLatency = s.TotalLatencyMS / int64(s.TotalUsages)
	}

	errorTypesJSON, err := json.Marshal(s.ErrorTypes)
	if err != nil {
		return writtenMetric{}, fmt.Errorf("failed to marshal error types: %w", err)
	}
	m.errorTypesJSON = string(errorTypesJSON)

	sumsJSON, err := json.Marshal(s.JudgeCriterionScores)
	if err != nil {
		return writtenMetric{}, fmt.Errorf("failed to marshal judge criterion sums: %w", err)
	}
	m.judgeCriterionSumsJSON = string(sumsJSON)

	countsJSON, err := json.Marshal(s.JudgeCriterionCounts)
	if err != nil {
		return writtenMetric{}, fmt.Errorf("failed to marshal judge criterion counts: %w", err)
	}
	m.judgeCriterionCountsJSON = string(countsJSON)

	if s.JudgeEvaluationsCount > 0 {
		passRate := float64(s.JudgePassCount) / float64(s.JudgeEvaluationsCount)
		m.judgePassRate = &passRate

		avgScore := s.JudgeTotalScore / float64(s.JudgeEvaluationsCount)
		m.judgeAvgScore = &avgScore

		avgCriterionScores := make(map[string]float64)
		for criterion, sum := range s.JudgeCriterionScores {
			if count := s.JudgeCriterionCounts[criterion]; count > 0 {
				avgCriterionScores[criterion] = sum / float64(count)
			}
		}
		criterionJSON, err := json.Marshal(avgCriterionScores)
		if err != nil {
			return writtenMetric{}, fmt.Errorf("failed to marshal judge criterion scores: %w", err)
		}
		criterionJSONStr := string(criterionJSON)
		m.judgeCriterionScoresJSON = &criterionJSONStr
	}

	return m, nil
}

// restoreBuffer puts the usage that a failed flush took back into the buffer.
// flush calls it while it still holds flushSem, so no other flush has taken
// the buffer in between. An entry that RecordUsage created for the same key
// during the flush is merged into the older one. It returns what went back:
// the number of entries and the usages in them.
func (t *PatternEffectivenessTracker) restoreBuffer(snapshot map[string]*patternStats) (keys, usages int) {
	t.bufferMu.Lock()
	defer t.bufferMu.Unlock()

	for key, taken := range snapshot {
		keys++
		usages += taken.TotalUsages
		if recorded, exists := t.buffer[key]; exists {
			taken.merge(recorded)
		}
		t.buffer[key] = taken
	}
	return keys, usages
}

// merge adds the usage in later to s. Both hold the same pattern, variant,
// agent and window, and s is the older one: the values that the first usage of
// a window sets (domain, LLM provider and model) stay those of s, as they
// would in a buffer that no flush had taken.
func (s *patternStats) merge(later *patternStats) {
	s.TotalUsages += later.TotalUsages
	s.SuccessCount += later.SuccessCount
	s.FailureCount += later.FailureCount
	s.TotalCostUSD += later.TotalCostUSD
	s.TotalLatencyMS += later.TotalLatencyMS
	for errorType, count := range later.ErrorTypes {
		s.ErrorTypes[errorType] += count
	}

	s.JudgeEvaluationsCount += later.JudgeEvaluationsCount
	s.JudgePassCount += later.JudgePassCount
	s.JudgeTotalScore += later.JudgeTotalScore
	for criterion, score := range later.JudgeCriterionScores {
		s.JudgeCriterionScores[criterion] += score
	}
	for criterion, count := range later.JudgeCriterionCounts {
		s.JudgeCriterionCounts[criterion] += count
	}
}

// publishMetric publishes an aggregated metric to the MessageBus.
func (t *PatternEffectivenessTracker) publishMetric(
	ctx context.Context,
	stats *patternStats,
	successRate float64,
	avgCost float64,
	avgLatency int64,
) error {
	ctx, span := t.tracer.StartSpan(ctx, "metaagent.learning.pattern_tracker.publish_metric")
	defer t.tracer.EndSpan(span)

	// Build PatternMetric proto message
	metric := &loomv1.PatternMetric{
		PatternName:  stats.PatternName,
		Variant:      stats.Variant,
		Domain:       stats.Domain,
		TotalUsages:  safeInt32(stats.TotalUsages),
		SuccessCount: safeInt32(stats.SuccessCount),
		FailureCount: safeInt32(stats.FailureCount),
		SuccessRate:  successRate,
		AvgCostUsd:   avgCost,
		AvgLatencyMs: avgLatency,
		ErrorTypes:   convertErrorTypes(stats.ErrorTypes),
		LlmProvider:  stats.LLMProvider,
		LlmModel:     stats.LLMModel,
	}

	// Serialize to JSON for payload
	metricJSON, err := json.Marshal(metric)
	if err != nil {
		return fmt.Errorf("failed to marshal metric: %w", err)
	}

	// Create BusMessage
	busMsg := &loomv1.BusMessage{
		Id:        uuid.New().String(),
		Topic:     "meta.pattern.effectiveness",
		FromAgent: "learning-agent",
		Payload: &loomv1.MessagePayload{
			Data: &loomv1.MessagePayload_Value{
				Value: metricJSON,
			},
		},
		Metadata: map[string]string{
			"pattern":      stats.PatternName,
			"variant":      stats.Variant,
			"domain":       stats.Domain,
			"agent_id":     stats.AgentID,
			"window_start": fmt.Sprintf("%d", stats.WindowStart.Unix()),
		},
		Timestamp: time.Now().UnixMilli(),
	}

	// Publish
	_, _, err = t.bus.Publish(ctx, "meta.pattern.effectiveness", busMsg)
	if err != nil {
		return fmt.Errorf("failed to publish to message bus: %w", err)
	}

	return nil
}

// convertErrorTypes converts Go map to proto map format.
func convertErrorTypes(errorTypes map[string]int) map[string]int32 {
	result := make(map[string]int32, len(errorTypes))
	for k, v := range errorTypes {
		result[k] = safeInt32(v)
	}
	return result
}

// GetMessageBus returns the MessageBus instance used by this tracker.
// Returns nil if no MessageBus was configured.
func (t *PatternEffectivenessTracker) GetMessageBus() *communication.MessageBus {
	return t.bus
}
