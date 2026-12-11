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
	"math"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/observability"
)

const (
	badPattern  = "bad-pattern"
	goodPattern = "good-pattern"

	recordSpanName = "metaagent.learning.pattern_tracker.record_usage"
)

// recordFiniteUsage records one usage with finite figures: cost, final judge
// score, and the criteria "safety" (score/100) and "quality" (0.4).
func recordFiniteUsage(tracker *PatternEffectivenessTracker, pattern string, cost, score float64) {
	tracker.RecordUsage(context.Background(), pattern, "control", "sql", "agent-1",
		true, cost, 100*time.Millisecond, "", "anthropic", "claude-3",
		&loomv1.EvaluateResponse{Passed: true, FinalScore: score, DimensionScores: map[string]float64{"safety": score / 100, "quality": 0.4}})
}

// storedJudgeEvaluations returns judge_evaluations_count of the row of pattern.
func storedJudgeEvaluations(t *testing.T, db *sql.DB, pattern string) int {
	t.Helper()
	var n int
	require.NoError(t, db.QueryRow(
		"SELECT judge_evaluations_count FROM pattern_effectiveness WHERE pattern_name = ?", pattern).Scan(&n),
		"read the evaluations of %s", pattern)
	return n
}

// A cost or a judge score that is not a finite number (NaN, +Inf, -Inf) must
// not get into the aggregates, and it must not stop the flush of any key.
//
// Before, a non-finite criterion score made json.Marshal fail on every flush:
// the entry went back into the buffer each time, and no key was stored again.
// A NaN cost or final score was stored as NULL by SQLite and the next write
// took it as 0, a number that looks right.
//
// The rule: a figure is counted only when it is finite, and each average
// stays over the figures that were counted.
//   - criterion score: left out; the rest of the judge result counts.
//   - final score: the judge result is left out whole; the usage counts.
//   - cost: the usage is refused whole, because the row has no count for the
//     cost average other than its usages.
//
// Each such value is reported at error level and in the trace, with the
// pattern and the field.
func TestPatternEffectivenessTracker_NonFiniteValueIsNotCounted(t *testing.T) {
	type want struct {
		usages      int
		evaluations int
		avgCost     float64
		avgScore    float64
		safety      float64
		quality     float64
	}
	// What the row of the bad pattern holds after the bad usage and one usage
	// with cost 0.02 and score 60.
	var (
		criterionLeftOut = want{usages: 2, evaluations: 2, avgCost: 0.015, avgScore: 70, safety: 0.7, quality: 0.4}
		judgeLeftOut     = want{usages: 2, evaluations: 1, avgCost: 0.015, avgScore: 60, safety: 0.6, quality: 0.4}
		usageRefused     = want{usages: 1, evaluations: 1, avgCost: 0.02, avgScore: 60, safety: 0.6, quality: 0.4}
	)

	tests := []struct {
		name string
		// cost, final and quality are the figures of the bad usage.
		cost, final, quality float64
		wantField            string
		wantValue            string
		want                 want
	}{
		{name: "NaN criterion score", cost: 0.01, final: 80, quality: math.NaN(), wantField: "judge_dimension_score", wantValue: "NaN", want: criterionLeftOut},
		{name: "+Inf criterion score", cost: 0.01, final: 80, quality: math.Inf(1), wantField: "judge_dimension_score", wantValue: "+Inf", want: criterionLeftOut},
		{name: "-Inf criterion score", cost: 0.01, final: 80, quality: math.Inf(-1), wantField: "judge_dimension_score", wantValue: "-Inf", want: criterionLeftOut},
		{name: "NaN final score", cost: 0.01, final: math.NaN(), quality: 0.4, wantField: "judge_final_score", wantValue: "NaN", want: judgeLeftOut},
		{name: "+Inf final score", cost: 0.01, final: math.Inf(1), quality: 0.4, wantField: "judge_final_score", wantValue: "+Inf", want: judgeLeftOut},
		{name: "NaN cost", cost: math.NaN(), final: 80, quality: 0.4, wantField: "cost_usd", wantValue: "NaN", want: usageRefused},
		{name: "+Inf cost", cost: math.Inf(1), final: 80, quality: 0.4, wantField: "cost_usd", wantValue: "+Inf", want: usageRefused},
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

				// The bad usage, and a usage of another key.
				tracker.RecordUsage(ctx, badPattern, "control", "sql", "agent-1",
					true, tt.cost, 100*time.Millisecond, "", "anthropic", "claude-3",
					&loomv1.EvaluateResponse{Passed: true, FinalScore: tt.final, DimensionScores: map[string]float64{"safety": 0.8, "quality": tt.quality}})
				recordFiniteUsage(tracker, goodPattern, 0.01, 80)
				require.NoError(t, tracker.flush(ctx), "the first flush must not fail on the value")
				assert.Equal(t, 1, readStoredUsage(t, db, goodPattern).totalUsages, "the other key must be stored by the first flush")

				// One more usage of each key, and a second flush.
				recordFiniteUsage(tracker, goodPattern, 0.01, 80)
				recordFiniteUsage(tracker, badPattern, 0.02, 60)
				require.NoError(t, tracker.flush(ctx), "the second flush must not fail on the value")
				assert.Equal(t, 2, readStoredUsage(t, db, goodPattern).totalUsages, "the other key must be stored by the second flush")

				// Every figure of the row is over the values that were counted.
				got := readStoredUsage(t, db, badPattern)
				assert.Equal(t, tt.want.usages, got.totalUsages, "usages that were counted")
				assert.Equal(t, tt.want.evaluations, storedJudgeEvaluations(t, db, badPattern), "judge results that were counted")
				assert.InDelta(t, tt.want.avgCost, got.avgCostUSD, 1e-9, "the average cost is over the counted usages")
				assert.InDelta(t, tt.want.avgScore, got.judgeAvgScore.Float64, 1e-9, "the average score is over the counted judge results")
				assert.InDelta(t, tt.want.safety, got.judgeCriterionScores["safety"], 1e-9, "the finite criterion is over the counted judge results")
				assert.InDelta(t, tt.want.quality, got.judgeCriterionScores["quality"], 1e-9, "the criterion is over its finite scores only")

				// Reported once: error log and span event, with pattern and field.
				errorLines := logs.FilterLevelExact(zap.ErrorLevel).All()
				require.Len(t, errorLines, 1, "one error line for the value")
				fields := errorLines[0].ContextMap()
				assert.Equal(t, badPattern, fields["pattern_name"], "the log line must name the pattern")
				assert.Equal(t, "control", fields["variant"], "the log line must name the variant")
				assert.Equal(t, "agent-1", fields["agent_id"], "the log line must name the agent")
				assert.Equal(t, tt.wantField, fields["field"], "the log line must name the field")
				assert.Equal(t, tt.wantValue, fields["value"], "the log line must give the value")
				if tt.wantField == "judge_dimension_score" {
					assert.Equal(t, "quality", fields["dimension"], "the log line must name the criterion")
				}

				var events []observability.Event
				for _, span := range tracer.GetSpansByName(recordSpanName) {
					for _, event := range span.Events {
						if event.Name == "pattern_tracker.non_finite_value" {
							events = append(events, event)
						}
					}
				}
				require.Len(t, events, 1, "one span event for the value")
				assert.Equal(t, badPattern, events[0].Attributes["pattern_name"], "the span event must name the pattern")
				assert.Equal(t, tt.wantField, events[0].Attributes["field"], "the span event must name the field")
				assert.Equal(t, tt.wantValue, events[0].Attributes["value"], "the span event must give the value")
			})
		})
	}
}

// A buffer entry whose own figures cannot be encoded must not stop the flush
// of the other keys. Finite values can still add up to one that JSON cannot
// hold: two criterion scores near the largest float64 sum to +Inf. A retry
// cannot write such an entry, so the flush stores the rest, drops the entry,
// and reports it with its key and its usages. It leaves no empty row.
func TestPatternEffectivenessTracker_UnencodableEntryIsDropped(t *testing.T) {
	// huge is a finite criterion score; two of them overflow the sum.
	const huge = math.MaxFloat64

	recordHuge := func(tracker *PatternEffectivenessTracker) {
		tracker.RecordUsage(context.Background(), badPattern, "control", "sql", "agent-1",
			true, 0.01, 100*time.Millisecond, "", "anthropic", "claude-3",
			&loomv1.EvaluateResponse{Passed: true, FinalScore: 80, DimensionScores: map[string]float64{"quality": huge}})
	}

	tests := []struct {
		name string
		// storedFirst writes one huge usage before the flush under test, so
		// that the sum overflows only when the entry meets the stored row.
		storedFirst bool
		// wantStoredUsages is what the row of the bad pattern holds at the end.
		wantStoredUsages int
		wantDropped      int
	}{
		{name: "the sum overflows in the buffer entry", wantStoredUsages: 0, wantDropped: 2},
		{name: "the sum overflows with the stored row", storedFirst: true, wantStoredUsages: 1, wantDropped: 1},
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

				if tt.storedFirst {
					recordHuge(tracker)
					require.NoError(t, tracker.flush(ctx), "one huge score is a number that can be stored")
					tracer.Reset()
				} else {
					recordHuge(tracker)
				}
				recordHuge(tracker)
				recordFiniteUsage(tracker, goodPattern, 0.01, 80)
				require.Empty(t, logs.FilterLevelExact(zap.ErrorLevel).All(), "the scores are finite when they are recorded")

				require.NoError(t, tracker.flush(ctx), "the entry that cannot be encoded must not stop the flush")
				assert.Equal(t, 1, readStoredUsage(t, db, goodPattern).totalUsages, "the other key must be stored")

				var badUsages, emptyRows int
				require.NoError(t, db.QueryRow(
					"SELECT COALESCE(SUM(total_usages), 0) FROM pattern_effectiveness WHERE pattern_name = ?", badPattern).Scan(&badUsages),
					"read the row of the bad pattern")
				assert.Equal(t, tt.wantStoredUsages, badUsages, "the usage that cannot be encoded must not be stored")
				require.NoError(t, db.QueryRow("SELECT COUNT(*) FROM pattern_effectiveness WHERE total_usages = 0").Scan(&emptyRows),
					"count the empty rows")
				assert.Equal(t, 0, emptyRows, "the dropped entry must leave no empty row")

				tracker.bufferMu.RLock()
				held := len(tracker.buffer)
				tracker.bufferMu.RUnlock()
				assert.Equal(t, 0, held, "the entry must not go back into the buffer")

				// Reported once, with the key and what was dropped.
				errorLines := logs.FilterLevelExact(zap.ErrorLevel).All()
				require.Len(t, errorLines, 1, "one error line for the dropped entry")
				fields := errorLines[0].ContextMap()
				assert.Equal(t, badPattern, fields["pattern_name"], "the log line must name the pattern")
				assert.Equal(t, "agent-1", fields["agent_id"], "the log line must name the agent")
				assert.EqualValues(t, tt.wantDropped, fields["dropped_usages"], "the log line must say how many usages were dropped")
				assert.Contains(t, fields, "error", "the log line must carry the encoder's error")

				spans := tracer.GetSpansByName(flushSpanName)
				require.Len(t, spans, 1, "the flush must have one span")
				assert.Equal(t, observability.StatusOK, spans[0].Status.Code, "the flush succeeded")
				assert.Equal(t, 1, spans[0].Attributes["entries_dropped"], "the span must count the dropped entry")
				var events int
				for _, event := range spans[0].Events {
					if event.Name == "pattern_tracker.entry_dropped" {
						assert.Equal(t, badPattern, event.Attributes["pattern_name"], "the span event must name the pattern")
						events++
					}
				}
				assert.Equal(t, 1, events, "one span event for the dropped entry")

				// The next flush has nothing to do and reports nothing more.
				require.NoError(t, tracker.flush(ctx), "the next flush")
				assert.Len(t, logs.FilterLevelExact(zap.ErrorLevel).All(), 1, "the dropped entry is reported once")
			})
		})
	}
}
