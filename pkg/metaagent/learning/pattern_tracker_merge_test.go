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
	"database/sql/driver"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/internal/sqlitedriver"
	"github.com/teradata-labs/loom/pkg/communication"
	"github.com/teradata-labs/loom/pkg/observability"
)

// mergeUsage is one usage of the pattern, variant and agent that the merge
// tests write.
type mergeUsage struct {
	success   bool
	costUSD   float64
	latency   time.Duration
	errorType string
	llmModel  string
	judge     *loomv1.EvaluateResponse
}

// mergeUsages are four usages of one key. The tests write the first three and
// the fourth in two flushes. Each figure of the fourth differs from the
// average of the first three, so a row that holds only one of the two flushes
// fails every assertion of assertMergedRow.
var mergeUsages = []mergeUsage{
	{
		success: true, costUSD: 0.01, latency: 100 * time.Millisecond, llmModel: "first-model",
		judge: &loomv1.EvaluateResponse{Passed: true, FinalScore: 90, DimensionScores: map[string]float64{"safety": 0.9}},
	},
	{
		success: true, costUSD: 0.02, latency: 200 * time.Millisecond, llmModel: "first-model",
		judge: &loomv1.EvaluateResponse{Passed: true, FinalScore: 80, DimensionScores: map[string]float64{"safety": 0.8}},
	},
	{
		success: false, costUSD: 0.03, latency: 300 * time.Millisecond, errorType: "timeout", llmModel: "first-model",
		judge: &loomv1.EvaluateResponse{Passed: false, FinalScore: 40, DimensionScores: map[string]float64{"safety": 0.4}},
	},
	{
		success: false, costUSD: 0.06, latency: 600 * time.Millisecond, errorType: "timeout", llmModel: "later-model",
		judge: &loomv1.EvaluateResponse{Passed: false, FinalScore: 30, DimensionScores: map[string]float64{"safety": 0.3, "cost": 0.5}},
	},
}

const mergePattern = "sql.joins.optimize"

// recordMergeUsages records mergeUsages[from:to] on tracker.
func recordMergeUsages(tracker *PatternEffectivenessTracker, from, to int) {
	for _, u := range mergeUsages[from:to] {
		tracker.RecordUsage(context.Background(), mergePattern, "control", "sql", "agent-1",
			u.success, u.costUSD, u.latency, u.errorType, "anthropic", u.llmModel, u.judge)
	}
}

// assertMergedRow checks that the one row of mergePattern holds all four
// mergeUsages: the counts, and every derived column over the four.
func assertMergedRow(t *testing.T, db *sql.DB) {
	t.Helper()
	got := readStoredUsage(t, db, mergePattern)
	assert.Equal(t, 4, got.totalUsages, "the row must hold the usage of both writes")
	assert.Equal(t, 2, got.successCount, "success count")
	assert.Equal(t, 2, got.failureCount, "failure count")
	assert.InDelta(t, 0.5, got.successRate, 1e-9, "the success rate is over the four usages")
	assert.InDelta(t, 0.03, got.avgCostUSD, 1e-9, "the average cost is over the four usages")
	assert.Equal(t, int64(300), got.avgLatencyMS, "the average latency is over the four usages")
	assert.Equal(t, map[string]int{"timeout": 2}, got.errorTypes, "error types are summed")
	assert.InDelta(t, 0.5, got.judgePassRate.Float64, 1e-9, "the judge pass rate is over the four evaluations")
	assert.InDelta(t, 60.0, got.judgeAvgScore.Float64, 1e-9, "the judge score is over the four evaluations")
	assert.InDelta(t, 0.6, got.judgeCriterionScores["safety"], 1e-9, "a criterion of all four evaluations")
	assert.InDelta(t, 0.5, got.judgeCriterionScores["cost"], 1e-9, "a criterion of one evaluation is over that one")
	assert.Equal(t, "first-model", got.llmModel, "the first usage of the window sets the model")
}

// A write of a key that already has a row in the window must add to that row.
// The buffer holds only the usage since the last flush, and the readers sum
// the rows, so a write that replaces the row drops the usage of every earlier
// flush of the window.
//
// Each case runs on the fake clock of testing/synctest, which stands still
// while the test runs: every usage is in the same window.
func TestPatternEffectivenessTracker_WritesAddToStoredRow(t *testing.T) {
	tests := []struct {
		name string
		// write stores the four mergeUsages in two writes of the same key.
		write func(t *testing.T, ctx context.Context, path string)
	}{
		{
			// The default settings (1 h window, 5 min flush) do this in every
			// run that records for longer than one flush interval.
			name: "second flush in the window",
			write: func(t *testing.T, ctx context.Context, path string) {
				db, _ := openGatedTrackerDBAt(t, path)
				tracker := NewPatternEffectivenessTracker(db, observability.NewNoOpTracer(), nil, time.Hour, time.Hour)
				recordMergeUsages(tracker, 0, 3)
				require.NoError(t, tracker.flush(ctx), "the first flush")
				recordMergeUsages(tracker, 3, 4)
				require.NoError(t, tracker.flush(ctx), "the second flush")
			},
		},
		{
			name: "retry of a failed flush after a committed row",
			write: func(t *testing.T, ctx context.Context, path string) {
				db, gate := openGatedTrackerDBAt(t, path)
				tracker := NewPatternEffectivenessTracker(db, observability.NewNoOpTracer(), nil, time.Hour, time.Hour)
				recordMergeUsages(tracker, 0, 3)
				require.NoError(t, tracker.flush(ctx), "the first flush")
				recordMergeUsages(tracker, 3, 4)
				gate.failNextCommit(errCommitRefused)
				require.ErrorIs(t, tracker.flush(ctx), errCommitRefused, "the second flush must fail")
				require.NoError(t, tracker.flush(ctx), "the retry")
			},
		},
		{
			// A second process on the same file, or the same one after a restart.
			name: "second tracker on the same file after the first stopped",
			write: func(t *testing.T, ctx context.Context, path string) {
				first, _ := openGatedTrackerDBAt(t, path)
				before := NewPatternEffectivenessTracker(first, observability.NewNoOpTracer(), nil, time.Hour, time.Hour)
				require.NoError(t, before.Start(ctx), "start the first tracker")
				recordMergeUsages(before, 0, 3)
				require.NoError(t, before.Stop(ctx), "stop the first tracker")
				require.NoError(t, first.Close(), "close the first handle")

				second, _ := openGatedTrackerDBAt(t, path)
				after := NewPatternEffectivenessTracker(second, observability.NewNoOpTracer(), nil, time.Hour, time.Hour)
				require.NoError(t, after.Start(ctx), "start the second tracker")
				recordMergeUsages(after, 3, 4)
				require.NoError(t, after.Stop(ctx), "stop the second tracker")
			},
		},
		{
			// Two processes. The second flushes while the first holds the
			// write lock: it must fail (its busy timeout is 1 ms), keep its
			// usage, and add it to the row of the first on its next flush.
			name: "second tracker flushes while the flush of the first is in flight",
			write: func(t *testing.T, ctx context.Context, path string) {
				dbA, gateA := openGatedTrackerDBAt(t, path)
				trackerA := NewPatternEffectivenessTracker(dbA, observability.NewNoOpTracer(), nil, time.Hour, time.Hour)
				dbB, _ := openGatedTrackerDBAt(t, sqlitedriver.DSN(path, sqlitedriver.Options{BusyTimeoutMS: 1}))
				trackerB := NewPatternEffectivenessTracker(dbB, observability.NewNoOpTracer(), nil, time.Hour, time.Hour)

				recordMergeUsages(trackerA, 0, 3)
				hold := gateA.holdNextCommit()
				t.Cleanup(hold.letGo)
				doneA := make(chan error, 1)
				go func() { doneA <- trackerA.flush(ctx) }()
				synctest.Wait()
				require.True(t, hold.isReached(), "the first tracker's flush must be stopped at its commit")

				recordMergeUsages(trackerB, 3, 4)
				require.Error(t, trackerB.flush(ctx), "the second tracker must not write while the first holds the write lock")

				hold.letGo()
				require.NoError(t, <-doneA, "the first tracker's flush")
				require.NoError(t, trackerB.flush(ctx), "the second tracker's next flush")
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				path := filepath.Join(t.TempDir(), "tracker.db")
				tt.write(t, context.Background(), path)

				db, _ := openGatedTrackerDBAt(t, path)
				assertMergedRow(t, db)
			})
		})
	}
}

// Two trackers on one file (two processes) record and flush the same key at
// the same time, each from several goroutines. The table must hold every
// usage of both, and no flush may fail. Run under -race.
//
// No flush may fail because the first statement of a write is the one that
// takes the write lock (mergeIntoStoredRow): a tracker that finds the lock
// taken waits there for its busy timeout, 5 s here. A write that read the row
// first would hold a read lock when it asks for the write lock, and SQLite
// refuses that at once with "database is locked" while the other tracker
// waits to commit. This test pins that order.
//
// The test runs on the real clock, not in a testing/synctest bubble: the
// pure-Go SQLite driver waits for a lock with time.Sleep, and a fake clock
// does not move while another goroutine runs. The assertions add up over the
// rows, so they also hold when the clock passes a window boundary during the
// test and the key gets a second row.
func TestPatternEffectivenessTracker_ConcurrentTrackersShareOneKey(t *testing.T) {
	const (
		trackers        = 2
		recorders       = 4
		usagesPerRecord = 50
		flushers        = 2
	)

	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "tracker.db")
	// The busy timeout that looms serve and looms eval open the file with.
	dsn := sqlitedriver.DSN(path, sqlitedriver.Options{BusyTimeoutMS: 5000})

	all := make([]*PatternEffectivenessTracker, 0, trackers)
	for range trackers {
		db, _ := openGatedTrackerDBAt(t, dsn)
		all = append(all, NewPatternEffectivenessTracker(db, observability.NewNoOpTracer(), nil, time.Hour, time.Hour))
	}

	recording := make(chan struct{})
	var recordWG, flushWG sync.WaitGroup
	failed := make(chan error, trackers*flushers)
	for _, tracker := range all {
		for range recorders {
			recordWG.Add(1)
			go func() {
				defer recordWG.Done()
				for u := range usagesPerRecord {
					// Every second usage fails, costs three times as much and
					// does not pass its judge.
					success, cost, errorType := true, 0.01, ""
					if u%2 == 1 {
						success, cost, errorType = false, 0.03, "timeout"
					}
					tracker.RecordUsage(ctx, "shared-pattern", "control", "sql", "agent-1",
						success, cost, 100*time.Millisecond, errorType, "anthropic", "claude-3",
						&loomv1.EvaluateResponse{Passed: success, FinalScore: 50})
				}
			}()
		}
		for range flushers {
			flushWG.Add(1)
			go func() {
				defer flushWG.Done()
				for {
					select {
					case <-recording:
						return
					default:
					}
					if err := tracker.flush(ctx); err != nil {
						failed <- err
						return
					}
				}
			}()
		}
	}

	recordWG.Wait()
	close(recording)
	flushWG.Wait()
	close(failed)
	for err := range failed {
		require.NoError(t, err, "no flush may fail while the other tracker writes")
	}

	// No flush is in flight now: each tracker writes what it still holds.
	for i, tracker := range all {
		require.NoError(t, tracker.flush(ctx), "the last flush of tracker %d", i)
	}

	const usages = trackers * recorders * usagesPerRecord
	db, _ := openGatedTrackerDBAt(t, dsn)
	var (
		total, successes, failures int
		rateSum, cost, passSum     float64
	)
	require.NoError(t, db.QueryRow(`
		SELECT COALESCE(SUM(total_usages), 0), COALESCE(SUM(success_count), 0), COALESCE(SUM(failure_count), 0),
		       COALESCE(SUM(success_rate * total_usages), 0), COALESCE(SUM(avg_cost_usd * total_usages), 0),
		       COALESCE(SUM(judge_pass_rate * total_usages), 0)
		FROM pattern_effectiveness WHERE pattern_name = 'shared-pattern'`).
		Scan(&total, &successes, &failures, &rateSum, &cost, &passSum), "read the stored rows")
	assert.Equal(t, usages, total, "every usage of both trackers must be stored once")
	assert.Equal(t, usages/2, successes, "every success must be stored once")
	assert.Equal(t, usages/2, failures, "every failure must be stored once")
	assert.InDelta(t, float64(usages/2), rateSum, 1e-6, "the stored success rates must give the successes")
	assert.InDelta(t, float64(usages/2)*(0.01+0.03), cost, 1e-6, "the stored average costs must give the cost of all usages")
	assert.InDelta(t, float64(usages/2), passSum, 1e-6, "the stored judge pass rates must give the passed evaluations")
}

// The metric that goes to the MessageBus after a write is the row as it is
// stored: the whole window so far, not only the usage of that flush.
func TestPatternEffectivenessTracker_PublishesTheStoredRow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		db, _ := openGatedTrackerDB(t)
		bus := communication.NewMessageBus(nil, nil, nil, nil)
		t.Cleanup(func() { _ = bus.Close() })
		tracker := NewPatternEffectivenessTracker(db, observability.NewNoOpTracer(), bus, time.Hour, time.Hour)

		sub, err := bus.Subscribe(ctx, "test-subscriber", "meta.pattern.effectiveness", nil, 10)
		require.NoError(t, err, "subscribe to the metrics topic")

		recordMergeUsages(tracker, 0, 3)
		require.NoError(t, tracker.flush(ctx), "the first flush")
		recordMergeUsages(tracker, 3, 4)
		require.NoError(t, tracker.flush(ctx), "the second flush")

		require.Len(t, sub.Channel, 2, "one metric for each flush")
		var first, second loomv1.PatternMetric
		require.NoError(t, json.Unmarshal((<-sub.Channel).Payload.GetValue(), &first), "decode the first metric")
		require.NoError(t, json.Unmarshal((<-sub.Channel).Payload.GetValue(), &second), "decode the second metric")

		assert.Equal(t, int32(3), first.TotalUsages, "the first metric is the row after the first flush")
		assert.Equal(t, int32(4), second.TotalUsages, "the second metric is the row after the second flush")
		assert.Equal(t, int32(2), second.SuccessCount, "success count of the stored row")
		assert.Equal(t, int32(2), second.FailureCount, "failure count of the stored row")
		assert.InDelta(t, 0.5, second.SuccessRate, 1e-9, "success rate of the stored row")
		assert.InDelta(t, 0.03, second.AvgCostUsd, 1e-9, "average cost of the stored row")
		assert.Equal(t, int64(300), second.AvgLatencyMs, "average latency of the stored row")
		assert.Equal(t, map[string]int32{"timeout": 2}, second.ErrorTypes, "error types of the stored row")
		assert.Equal(t, "first-model", second.LlmModel, "model of the stored row")
	})
}

// The reader of the learning loop gets the figures of the whole window from a
// row that two flushes wrote.
func TestLearningAgent_AnalyzesRowOfTwoFlushes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		db, _ := openGatedTrackerDB(t)
		tracker := NewPatternEffectivenessTracker(db, observability.NewNoOpTracer(), nil, time.Hour, time.Hour)
		learningAgent := setupLearningAgent(t, db, tracker)

		recordMergeUsages(tracker, 0, 3)
		require.NoError(t, tracker.flush(ctx), "the first flush")
		recordMergeUsages(tracker, 3, 4)
		require.NoError(t, tracker.flush(ctx), "the second flush")

		resp, err := learningAgent.AnalyzePatternEffectiveness(ctx, &loomv1.AnalyzePatternEffectivenessRequest{
			Domain:      "sql",
			AgentId:     "agent-1",
			WindowHours: 24,
		})
		require.NoError(t, err, "analyze the pattern")
		require.Len(t, resp.Patterns, 1, "the pattern has one row")

		got := resp.Patterns[0]
		assert.Equal(t, mergePattern, got.PatternName, "pattern name")
		assert.Equal(t, int32(4), got.TotalUsages, "usages of both flushes")
		assert.Equal(t, int32(2), got.SuccessCount, "success count")
		assert.Equal(t, int32(2), got.FailureCount, "failure count")
		assert.InDelta(t, 0.5, got.SuccessRate, 1e-9, "success rate over the four usages")
		assert.InDelta(t, 0.03, got.AvgCostUsd, 1e-9, "average cost over the four usages")
		assert.Equal(t, int64(300), got.AvgLatencyMs, "average latency over the four usages")
		assert.InDelta(t, 0.5, got.JudgePassRate, 1e-9, "judge pass rate over the four evaluations")
		assert.InDelta(t, 60.0, got.JudgeAvgScore, 1e-9, "judge score over the four evaluations")
		assert.InDelta(t, 0.6, got.JudgeCriterionScores["safety"], 1e-9, "criterion score over the four evaluations")
		assert.InDelta(t, 0.12, resp.Summary.TotalCostUsd, 1e-9, "cost of the four usages")
	})
}

// A stored JSON column that cannot be decoded (a hand edit, a writer that is
// not loom) must not stop the flush. A flush is one transaction over all keys,
// so an error for one row would keep every key out of the table, on every
// later flush, and the buffer would grow. The write takes the column as it
// can (see storedPatternRow.stats), rebuilds it, and says so at error level
// and in the trace, with the row's key. Every other figure of the row stays
// exact.
func TestPatternEffectivenessTracker_UndecodableStoredColumnDoesNotBlock(t *testing.T) {
	const notJSON = `{"timeout": 1, not json`

	tests := []struct {
		name string
		// damage maps a column to the text that replaces it in the stored row.
		damage map[string]string
		// wantReported are the columns that the log and the trace must name.
		wantReported []string
		// wantErrorTypes and wantCriteria are the two rebuilt columns.
		wantErrorTypes map[string]int
		wantCriteria   map[string]float64
	}{
		{
			// The earlier counts cannot be read: the column holds this write's.
			name:           "error types",
			damage:         map[string]string{"error_types_json": notJSON},
			wantReported:   []string{"error_types_json"},
			wantErrorTypes: map[string]int{"timeout": 1},
			wantCriteria:   map[string]float64{"safety": 0.6, "cost": 0.5},
		},
		{
			// A map of the wrong type is as unreadable as broken text.
			name:           "error types of the wrong type",
			damage:         map[string]string{"error_types_json": `{"timeout": "many"}`},
			wantReported:   []string{"error_types_json"},
			wantErrorTypes: map[string]int{"timeout": 1},
			wantCriteria:   map[string]float64{"safety": 0.6, "cost": 0.5},
		},
		{
			// Without the sums, the stored averages give them, as for an old row.
			name:           "criterion sums",
			damage:         map[string]string{"judge_criterion_sums_json": notJSON},
			wantReported:   []string{"judge_criterion_sums_json"},
			wantErrorTypes: map[string]int{"timeout": 2},
			wantCriteria:   map[string]float64{"safety": 0.6, "cost": 0.5},
		},
		{
			name:           "criterion counts",
			damage:         map[string]string{"judge_criterion_counts_json": notJSON},
			wantReported:   []string{"judge_criterion_counts_json"},
			wantErrorTypes: map[string]int{"timeout": 2},
			wantCriteria:   map[string]float64{"safety": 0.6, "cost": 0.5},
		},
		{
			// The averages are worked out from the sums on every write, so a
			// damaged average with good sums loses nothing and is not reported.
			name:           "criterion averages, sums intact",
			damage:         map[string]string{"judge_criterion_scores_json": notJSON},
			wantErrorTypes: map[string]int{"timeout": 2},
			wantCriteria:   map[string]float64{"safety": 0.6, "cost": 0.5},
		},
		{
			// Nothing of the earlier criterion scores can be read: the column
			// holds this write's.
			name: "criterion sums and averages",
			damage: map[string]string{
				"judge_criterion_sums_json":   notJSON,
				"judge_criterion_scores_json": notJSON,
			},
			wantReported:   []string{"judge_criterion_sums_json", "judge_criterion_scores_json"},
			wantErrorTypes: map[string]int{"timeout": 2},
			wantCriteria:   map[string]float64{"safety": 0.3, "cost": 0.5},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := context.Background()
				db, _ := openGatedTrackerDB(t)
				tracer := observability.NewMockTracer()
				tracker := NewPatternEffectivenessTracker(db, tracer, nil, time.Hour, time.Hour)

				logs, restore := observeGlobalLogger()
				t.Cleanup(restore)

				recordMergeUsages(tracker, 0, 3)
				require.NoError(t, tracker.flush(ctx), "the first flush")
				for column, text := range tt.damage {
					// The column names come from the test table.
					_, err := db.Exec("UPDATE pattern_effectiveness SET "+column+" = ? WHERE pattern_name = ?", text, mergePattern)
					require.NoError(t, err, "damage column %s", column)
				}
				tracer.Reset()

				// The damaged key and another key, in one flush.
				recordMergeUsages(tracker, 3, 4)
				tracker.RecordUsage(ctx, "other-pattern", "control", "sql", "agent-1",
					true, 0.01, 100*time.Millisecond, "", "anthropic", "claude-3", nil)
				require.NoError(t, tracker.flush(ctx), "a row that cannot be decoded must not stop the flush")

				assert.Equal(t, 1, readStoredUsage(t, db, "other-pattern").totalUsages, "the other key must be stored")

				got := readStoredUsage(t, db, mergePattern)
				assert.Equal(t, 4, got.totalUsages, "usages of both flushes")
				assert.Equal(t, 2, got.successCount, "success count")
				assert.Equal(t, 2, got.failureCount, "failure count")
				assert.InDelta(t, 0.03, got.avgCostUSD, 1e-9, "average cost over the four usages")
				assert.Equal(t, int64(300), got.avgLatencyMS, "average latency over the four usages")
				assert.InDelta(t, 0.5, got.judgePassRate.Float64, 1e-9, "judge pass rate over the four evaluations")
				assert.InDelta(t, 60.0, got.judgeAvgScore.Float64, 1e-9, "judge score over the four evaluations")
				assert.Equal(t, tt.wantErrorTypes, got.errorTypes, "the error types column must be readable again")
				assert.InDeltaMapValues(t, tt.wantCriteria, got.judgeCriterionScores, 1e-9, "the criterion scores column must be readable again")

				// Reported once for each column, with the key of the row.
				var logged, traced []string
				for _, entry := range logs.FilterLevelExact(zap.ErrorLevel).All() {
					fields := entry.ContextMap()
					assert.Equal(t, mergePattern, fields["pattern_name"], "the log line must name the pattern")
					assert.Equal(t, "control", fields["variant"], "the log line must name the variant")
					assert.Equal(t, "agent-1", fields["agent_id"], "the log line must name the agent")
					assert.Contains(t, fields, "window_start", "the log line must name the window")
					assert.Contains(t, fields, "error", "the log line must carry the decode error")
					logged = append(logged, fields["column"].(string))
				}
				flushSpans := tracer.GetSpansByName(flushSpanName)
				require.Len(t, flushSpans, 1, "the flush must have one span")
				assert.Equal(t, observability.StatusOK, flushSpans[0].Status.Code, "the flush succeeded")
				for _, event := range flushSpans[0].Events {
					if event.Name != "pattern_tracker.stored_column_undecodable" {
						continue
					}
					assert.Equal(t, mergePattern, event.Attributes["pattern_name"], "the span event must name the pattern")
					traced = append(traced, event.Attributes["column"].(string))
				}
				assert.ElementsMatch(t, tt.wantReported, logged, "columns in the error log")
				assert.ElementsMatch(t, tt.wantReported, traced, "columns in the trace")
			})
		})
	}
}

// observeGlobalLogger replaces zap's global logger, which the tracker logs
// through, with one that records its lines. The returned function puts the
// earlier logger back.
func observeGlobalLogger() (*observer.ObservedLogs, func()) {
	core, logs := observer.New(zap.DebugLevel)
	return logs, zap.ReplaceGlobals(zap.New(core))
}

// patternEffectivenessSchemaBeforeSums is the table as InitSelfImprovementSchema
// created it before the row held sums and counts (schema.go at c2e66bce).
const patternEffectivenessSchemaBeforeSums = `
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

		UNIQUE(pattern_name, variant, agent_id, window_start)
	)`

// patternEffectivenessInsertBeforeSums is the write of flush at c2e66bce.
const patternEffectivenessInsertBeforeSums = `
	INSERT OR REPLACE INTO pattern_effectiveness (
		pattern_name, variant, domain, agent_id,
		window_start, window_end,
		total_usages, success_count, failure_count, success_rate,
		avg_cost_usd, avg_latency_ms, error_types_json,
		judge_pass_rate, judge_avg_score, judge_criterion_scores_json,
		llm_provider, llm_model
	) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`

// A database file from before the row held sums and counts must open, keep
// its rows as they are, and take a later write of the same key and window as
// an addition. The old row has averages and rates only. What its sums and
// counts are taken to be is the old-row rule of storedPatternRow.stats: every
// usage was judged when the row has judge figures, none when it has not, and
// each sum is the average times its count.
//
// The two old rows are the two kinds that shipped: "judged-pattern" as the
// eval runner wrote it (a judge result with every usage), "plain-pattern" as
// looms serve of v1.3.0 wrote it (no judge result).
func TestInitSelfImprovementSchema_UpgradesFileBeforeSums(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		tracer := observability.NewNoOpTracer()
		path := filepath.Join(t.TempDir(), "old.db")

		db, err := sql.Open("sqlite3", path)
		require.NoError(t, err, "open the old file")
		t.Cleanup(func() { _ = db.Close() })
		_, err = db.Exec(patternEffectivenessSchemaBeforeSums)
		require.NoError(t, err, "create the table of the old schema")

		// Two rows of the window that is open now, as the old flush wrote them.
		windowStart := time.Now().Truncate(time.Hour)
		windowEnd := windowStart.Add(time.Hour)
		passRate, avgScore, criteria := 0.75, 80.0, `{"safety":0.8}`
		_, err = db.Exec(patternEffectivenessInsertBeforeSums,
			"judged-pattern", "control", "sql", "agent-1", windowStart.Unix(), windowEnd.Unix(),
			4, 3, 1, 0.75, 0.02, 150, `{"timeout":1}`, &passRate, &avgScore, &criteria, "anthropic", "old-model")
		require.NoError(t, err, "insert the old row with judge figures")
		_, err = db.Exec(patternEffectivenessInsertBeforeSums,
			"plain-pattern", "control", "sql", "agent-1", windowStart.Unix(), windowEnd.Unix(),
			2, 2, 0, 1.0, 0.01, 100, `{}`, nil, nil, nil, "anthropic", "old-model")
		require.NoError(t, err, "insert the old row without judge figures")

		judgedBefore := readStoredUsage(t, db, "judged-pattern")
		plainBefore := readStoredUsage(t, db, "plain-pattern")

		// The upgrade, twice: the second run must find nothing to do.
		require.NoError(t, InitSelfImprovementSchema(ctx, db, tracer), "open the old file with the new schema")
		require.NoError(t, InitSelfImprovementSchema(ctx, db, tracer), "open it again")

		for _, column := range []string{
			"total_cost_usd", "total_latency_ms", "judge_evaluations_count", "judge_pass_count",
			"judge_total_score", "judge_criterion_sums_json", "judge_criterion_counts_json",
		} {
			var n int
			require.NoError(t, db.QueryRow(
				"SELECT COUNT(*) FROM pragma_table_info('pattern_effectiveness') WHERE name = ?", column).Scan(&n),
				"look for column %s", column)
			assert.Equal(t, 1, n, "the upgrade must add column %s once", column)
		}
		assert.Equal(t, judgedBefore, readStoredUsage(t, db, "judged-pattern"), "the upgrade must leave the old row as it is")
		assert.Equal(t, plainBefore, readStoredUsage(t, db, "plain-pattern"), "the upgrade must leave the old row as it is")
		var unknownSums int
		require.NoError(t, db.QueryRow(
			"SELECT COUNT(*) FROM pattern_effectiveness WHERE total_cost_usd IS NULL AND judge_evaluations_count IS NULL").Scan(&unknownSums),
			"count the rows without sums")
		assert.Equal(t, 2, unknownSums, "the upgrade must not invent sums for the old rows")

		// One more usage of each key, in the same window.
		tracker := NewPatternEffectivenessTracker(db, tracer, nil, time.Hour, time.Hour)
		tracker.RecordUsage(ctx, "judged-pattern", "control", "sql", "agent-1",
			false, 0.07, 400*time.Millisecond, "timeout", "anthropic", "new-model",
			&loomv1.EvaluateResponse{Passed: false, FinalScore: 30, DimensionScores: map[string]float64{"safety": 0.3, "cost": 0.5}})
		tracker.RecordUsage(ctx, "plain-pattern", "control", "sql", "agent-1",
			false, 0.04, 400*time.Millisecond, "rate_limit", "anthropic", "new-model",
			&loomv1.EvaluateResponse{Passed: true, FinalScore: 90, DimensionScores: map[string]float64{"safety": 0.9}})
		require.NoError(t, tracker.flush(ctx), "write into the upgraded file")

		// The old row had 4 usages, all taken as judged: 3 passed (0.75 x 4),
		// score sum 320 (80 x 4), safety sum 3.2 over 4, cost sum 0.08, latency sum 600.
		judged := readStoredUsage(t, db, "judged-pattern")
		assert.Equal(t, 5, judged.totalUsages, "old usages plus the new one")
		assert.Equal(t, 3, judged.successCount, "success count")
		assert.Equal(t, 2, judged.failureCount, "failure count")
		assert.InDelta(t, 0.6, judged.successRate, 1e-9, "success rate over five usages")
		assert.InDelta(t, 0.03, judged.avgCostUSD, 1e-9, "(0.02 x 4 + 0.07) / 5")
		assert.Equal(t, int64(200), judged.avgLatencyMS, "(150 x 4 + 400) / 5")
		assert.Equal(t, map[string]int{"timeout": 2}, judged.errorTypes, "error types are summed")
		assert.InDelta(t, 0.6, judged.judgePassRate.Float64, 1e-9, "3 of 5 evaluations passed")
		assert.InDelta(t, 70.0, judged.judgeAvgScore.Float64, 1e-9, "(80 x 4 + 30) / 5")
		assert.InDelta(t, 0.7, judged.judgeCriterionScores["safety"], 1e-9, "(0.8 x 4 + 0.3) / 5")
		assert.InDelta(t, 0.5, judged.judgeCriterionScores["cost"], 1e-9, "a criterion the old row did not have")
		assert.Equal(t, "old-model", judged.llmModel, "the stored row keeps its model")
		var evaluations, passes int
		require.NoError(t, db.QueryRow(
			"SELECT judge_evaluations_count, judge_pass_count FROM pattern_effectiveness WHERE pattern_name = 'judged-pattern'").
			Scan(&evaluations, &passes), "read the stored counts")
		assert.Equal(t, 5, evaluations, "the old row's evaluations are taken as its usages")
		assert.Equal(t, 3, passes, "the old row's passes are its pass rate times its usages")

		// The old row had no judge figures: no evaluation is taken from it.
		plain := readStoredUsage(t, db, "plain-pattern")
		assert.Equal(t, 3, plain.totalUsages, "old usages plus the new one")
		assert.InDelta(t, 2.0/3.0, plain.successRate, 1e-9, "success rate over three usages")
		assert.InDelta(t, 0.02, plain.avgCostUSD, 1e-9, "(0.01 x 2 + 0.04) / 3")
		assert.Equal(t, int64(200), plain.avgLatencyMS, "(100 x 2 + 400) / 3")
		assert.Equal(t, map[string]int{"rate_limit": 1}, plain.errorTypes, "error types")
		assert.InDelta(t, 1.0, plain.judgePassRate.Float64, 1e-9, "the one evaluation passed")
		assert.InDelta(t, 90.0, plain.judgeAvgScore.Float64, 1e-9, "the score of the one evaluation")
		assert.InDelta(t, 0.9, plain.judgeCriterionScores["safety"], 1e-9, "the criterion of the one evaluation")
	})
}

// sumColumns are the columns that the upgrade adds to pattern_effectiveness.
var sumColumns = []string{
	"total_cost_usd", "total_latency_ms", "judge_evaluations_count", "judge_pass_count",
	"judge_total_score", "judge_criterion_sums_json", "judge_criterion_counts_json",
}

// countSumColumns returns how many of sumColumns the table has.
func countSumColumns(t *testing.T, db *sql.DB) int {
	t.Helper()
	present := 0
	for _, column := range sumColumns {
		var n int
		require.NoError(t, db.QueryRow(
			"SELECT COUNT(*) FROM pragma_table_info('pattern_effectiveness') WHERE name = ?", column).Scan(&n),
			"look for column %s", column)
		present += n
	}
	return present
}

// createFileBeforeSums creates a database file as a version before the sums
// left it: every table and index of the schema, with pattern_effectiveness in
// its old shape. Opening such a file needs a write for the column upgrade
// only.
func createFileBeforeSums(t *testing.T, path string) {
	t.Helper()
	db, err := sql.Open("sqlite3", path)
	require.NoError(t, err, "open the file")
	defer func() { require.NoError(t, db.Close(), "close the file") }()
	require.NoError(t, InitSelfImprovementSchema(context.Background(), db, observability.NewNoOpTracer()),
		"create the tables and indexes")

	// Put pattern_effectiveness back into its old shape, and its indexes with it.
	rows, err := db.Query("SELECT sql FROM sqlite_master WHERE type = 'index' AND tbl_name = 'pattern_effectiveness' AND sql IS NOT NULL")
	require.NoError(t, err, "read the index definitions")
	var indexes []string
	for rows.Next() {
		var ddl string
		require.NoError(t, rows.Scan(&ddl), "read an index definition")
		indexes = append(indexes, ddl)
	}
	require.NoError(t, rows.Err(), "read the index definitions")
	require.NoError(t, rows.Close(), "close the index query")
	require.NotEmpty(t, indexes, "the table must have indexes")

	_, err = db.Exec("DROP TABLE pattern_effectiveness")
	require.NoError(t, err, "drop the table of the new shape")
	_, err = db.Exec(patternEffectivenessSchemaBeforeSums)
	require.NoError(t, err, "create the table of the old schema")
	for _, ddl := range indexes {
		_, err = db.Exec(ddl)
		require.NoError(t, err, "create an index again")
	}
	require.Equal(t, 0, countSumColumns(t, db), "the file must have the old shape")
}

// The first open of a file from before the sums needs the write lock for the
// column upgrade. When another process holds that lock for longer than the
// busy timeout, the open fails: without the columns the tracker cannot add to
// a row, so the failure is not swallowed. The error must say what happened
// and what to do, and the open must succeed once the other process is done.
func TestInitSelfImprovementSchema_UpgradeWhileWriteLockHeld(t *testing.T) {
	ctx := context.Background()
	tracer := observability.NewNoOpTracer()
	path := filepath.Join(t.TempDir(), "old.db")
	createFileBeforeSums(t, path)

	// Another process in a write transaction.
	other, err := sql.Open("sqlite3", path)
	require.NoError(t, err, "open the file as the other process")
	t.Cleanup(func() { _ = other.Close() })
	holder, err := other.Conn(ctx)
	require.NoError(t, err, "take a connection for the write lock")
	t.Cleanup(func() { _ = holder.Close() })
	_, err = holder.ExecContext(ctx, "BEGIN IMMEDIATE")
	require.NoError(t, err, "hold the write lock")

	// This process waits 1 ms for a lock.
	db, err := sql.Open("sqlite3", sqlitedriver.DSN(path, sqlitedriver.Options{BusyTimeoutMS: 1}))
	require.NoError(t, err, "open the file")
	t.Cleanup(func() { _ = db.Close() })

	err = InitSelfImprovementSchema(ctx, db, tracer)
	require.Error(t, err, "the open must fail while it cannot add the columns")
	for _, part := range []string{
		"pattern_effectiveness",        // which table
		"total_cost_usd",               // which column
		"database is locked",           // the cause, from SQLite
		"earlier version",              // what the file is
		"another process",              // what holds the lock
		"open the database file again", // what to do
	} {
		assert.ErrorContains(t, err, part, "the error must say what happened and what to do")
	}
	assert.Equal(t, 0, countSumColumns(t, db), "the failed open must add no column")

	// The other process is done.
	_, err = holder.ExecContext(ctx, "ROLLBACK")
	require.NoError(t, err, "release the write lock")

	require.NoError(t, InitSelfImprovementSchema(ctx, db, tracer), "the next open must succeed")
	assert.Equal(t, len(sumColumns), countSumColumns(t, db), "the next open must add every column")
}

// schemaSpanName is the name of the span of InitSelfImprovementSchema.
const schemaSpanName = "metaagent.learning.init_self_improvement_schema"

// racingConnector opens connections that call before with every statement
// they are about to execute. A test uses it to let another process get in
// between the check for a column and its ALTER TABLE.
type racingConnector struct {
	drv    driver.Driver
	dsn    string
	before func(query string)
}

func (c *racingConnector) Connect(context.Context) (driver.Conn, error) {
	conn, err := c.drv.Open(c.dsn)
	if err != nil {
		return nil, err
	}
	return &racingConn{Conn: conn, before: c.before}, nil
}

func (c *racingConnector) Driver() driver.Driver { return c.drv }

type racingConn struct {
	driver.Conn
	before func(query string)
}

func (c *racingConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	execer, ok := c.Conn.(driver.ExecerContext)
	if !ok {
		return nil, errors.New("racing connection: the wrapped driver has no ExecerContext")
	}
	c.before(query)
	return execer.ExecContext(ctx, query, args)
}

func (c *racingConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	queryer, ok := c.Conn.(driver.QueryerContext)
	if !ok {
		return nil, errors.New("racing connection: the wrapped driver has no QueryerContext")
	}
	c.before(query)
	return queryer.QueryContext(ctx, query, args)
}

// The trace of the schema step says how many columns the upgrade added, and
// names a column that another process added between this process's check and
// its ALTER TABLE.
func TestInitSelfImprovementSchema_TracesTheColumnUpgrade(t *testing.T) {
	const racedColumn = "total_latency_ms"

	tests := []struct {
		name string
		// oldFile creates the file in the shape of an earlier version.
		oldFile bool
		// race lets another process add racedColumn first.
		race       bool
		wantAdded  int
		wantEvents []string
	}{
		{name: "file of an earlier version", oldFile: true, wantAdded: len(sumColumns)},
		{name: "file that has the columns", wantAdded: 0},
		{
			name:    "another process adds one column first",
			oldFile: true, race: true,
			wantAdded:  len(sumColumns) - 1,
			wantEvents: []string{racedColumn},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			path := filepath.Join(t.TempDir(), "learning.db")
			plain, err := sql.Open("sqlite3", path)
			require.NoError(t, err, "open the file")
			t.Cleanup(func() { _ = plain.Close() })
			if tt.oldFile {
				createFileBeforeSums(t, path)
			} else {
				require.NoError(t, InitSelfImprovementSchema(ctx, plain, observability.NewNoOpTracer()), "create the file")
			}

			db := sql.OpenDB(&racingConnector{drv: plain.Driver(), dsn: path, before: func(query string) {
				if tt.race && strings.HasPrefix(query, "ALTER TABLE") && strings.Contains(query, " "+racedColumn+" ") {
					_, err := plain.Exec(query)
					require.NoError(t, err, "the other process adds the column")
				}
			}})
			t.Cleanup(func() { _ = db.Close() })

			tracer := observability.NewMockTracer()
			require.NoError(t, InitSelfImprovementSchema(ctx, db, tracer), "open the file")
			assert.Equal(t, len(sumColumns), countSumColumns(t, plain), "every column must be there once")

			spans := tracer.GetSpansByName(schemaSpanName)
			require.Len(t, spans, 1, "the schema step must have one span")
			assert.Equal(t, observability.StatusOK, spans[0].Status.Code, "status of the schema span")
			assert.Equal(t, tt.wantAdded, spans[0].Attributes["pattern_effectiveness_columns_added"],
				"the span must say how many columns the upgrade added")

			var events []string
			for _, event := range spans[0].Events {
				if event.Name == "pattern_effectiveness.column_added_by_another_process" {
					assert.Contains(t, event.Attributes, "error", "the event must carry the ALTER TABLE error")
					events = append(events, event.Attributes["column"].(string))
				}
			}
			assert.ElementsMatch(t, tt.wantEvents, events, "columns that another process added first")
		})
	}
}

// The upgrade reads the table's columns before it adds one. That read can
// fail with "database is locked" too: in rollback-journal mode a process that
// commits holds the file exclusively for a moment. The error of the read must
// carry the same advice as the error of a failed ALTER TABLE, and the next
// open must succeed.
//
// The other process takes the exclusive lock just before the first column
// check of this open, through the hook of the driver wrapper, so the schema
// statements before the check have passed.
func TestInitSelfImprovementSchema_ColumnCheckWhileLocked(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "old.db")
	createFileBeforeSums(t, path)

	other, err := sql.Open("sqlite3", path)
	require.NoError(t, err, "open the file as the other process")
	t.Cleanup(func() { _ = other.Close() })
	holder, err := other.Conn(ctx)
	require.NoError(t, err, "take a connection for the lock")
	t.Cleanup(func() { _ = holder.Close() })

	locked := false
	db := sql.OpenDB(&racingConnector{
		drv: other.Driver(),
		dsn: sqlitedriver.DSN(path, sqlitedriver.Options{BusyTimeoutMS: 1}),
		before: func(query string) {
			if !locked && strings.Contains(query, "pragma_table_info") {
				_, err := holder.ExecContext(ctx, "BEGIN EXCLUSIVE")
				require.NoError(t, err, "the other process takes the exclusive lock")
				locked = true
			}
		},
	})
	t.Cleanup(func() { _ = db.Close() })

	err = InitSelfImprovementSchema(ctx, db, observability.NewNoOpTracer())
	require.Error(t, err, "the open must fail while it cannot read the columns")
	require.True(t, locked, "the lock must have been taken at the column check")
	for _, part := range []string{
		"pattern_effectiveness",          // which table
		"look for column total_cost_usd", // which step
		"database is locked",             // the cause, from SQLite
		"another process",                // what holds the lock
		"open the database file again",   // what to do
	} {
		assert.ErrorContains(t, err, part, "the error must say what happened and what to do")
	}

	_, err = holder.ExecContext(ctx, "ROLLBACK")
	require.NoError(t, err, "release the lock")
	assert.Equal(t, 0, countSumColumns(t, other), "the failed open must add no column")

	require.NoError(t, InitSelfImprovementSchema(ctx, db, observability.NewNoOpTracer()), "the next open must succeed")
	assert.Equal(t, len(sumColumns), countSumColumns(t, other), "the next open must add every column")
}
