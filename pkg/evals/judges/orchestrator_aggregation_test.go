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
//go:build hawk

package judges

import (
	"context"
	"math"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/evals/judgeweight"
	"github.com/teradata-labs/loom/pkg/observability"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

// weightFuncJudge is a testJudge whose weight comes from a function, so a
// test can return 0 (testJudge turns 0 into 1) or change the weight after
// the judge is registered.
type weightFuncJudge struct {
	testJudge
	weightFn func() float64
}

func (j *weightFuncJudge) Weight() float64 { return j.weightFn() }

// scoredJudge returns a critical judge that answers with the given verdict
// and score and reports the weight that weightFn returns.
func scoredJudge(id, verdict string, score float64, weightFn func() float64) *weightFuncJudge {
	return &weightFuncJudge{
		testJudge: testJudge{
			id:          id,
			name:        id + " judge",
			criticality: loomv1.JudgeCriticality_JUDGE_CRITICALITY_CRITICAL,
			verdict:     &loomv1.JudgeResult{JudgeId: id, JudgeName: id + " judge", Verdict: verdict, OverallScore: score},
		},
		weightFn: weightFn,
	}
}

func constantWeight(weight float64) func() float64 { return func() float64 { return weight } }

// evaluateRequest builds a request for the given judges.
func evaluateRequest(strategy loomv1.AggregationStrategy, mode loomv1.ExecutionMode, judgeIDs ...string) *loomv1.EvaluateRequest {
	return &loomv1.EvaluateRequest{
		Context:       &loomv1.EvaluationContext{AgentId: "test-agent", Prompt: "test", Response: "test"},
		JudgeIds:      judgeIDs,
		Aggregation:   strategy,
		ExecutionMode: mode,
	}
}

// TestOrchestrator_Evaluate_RefusesAnAggregateThatIsNotFinite checks that
// the orchestrator answers with an error, and no response, when the verdicts
// cannot be combined. Before the guard it answered with FinalScore NaN or
// +Inf; +Inf passed the run.
func TestOrchestrator_Evaluate_RefusesAnAggregateThatIsNotFinite(t *testing.T) {
	t.Parallel()

	weighted := loomv1.AggregationStrategy_AGGREGATION_STRATEGY_WEIGHTED_AVERAGE
	sync := loomv1.ExecutionMode_EXECUTION_MODE_SYNCHRONOUS

	tests := []struct {
		name     string
		judges   func() []*weightFuncJudge
		strategy loomv1.AggregationStrategy
		mode     loomv1.ExecutionMode
		wantIs   error
		wantText []string
	}{
		{
			name: "every judge has weight 0",
			judges: func() []*weightFuncJudge {
				return []*weightFuncJudge{
					scoredJudge("quality", "PASS", 90, constantWeight(0)),
					scoredJudge("safety", "PASS", 70, constantWeight(0)),
				}
			},
			strategy: weighted, mode: sync,
			wantIs:   judgeweight.ErrInvalid,
			wantText: []string{`"quality judge"`, `"safety judge"`, "weight 0"},
		},
		{
			name: "a weight turns NaN after registration",
			judges: func() []*weightFuncJudge {
				var calls atomic.Int32
				return []*weightFuncJudge{
					scoredJudge("quality", "PASS", 90, constantWeight(1)),
					// The first read is Registry.Register; later reads are the aggregator's.
					scoredJudge("safety", "PASS", 70, func() float64 {
						if calls.Add(1) == 1 {
							return 1
						}
						return math.NaN()
					}),
				}
			},
			strategy: weighted, mode: sync,
			wantIs:   judgeweight.ErrInvalid,
			wantText: []string{`"safety judge"`, "NaN given"},
		},
		{
			name: "a weight turns negative after registration",
			judges: func() []*weightFuncJudge {
				var calls atomic.Int32
				return []*weightFuncJudge{
					scoredJudge("quality", "PASS", 90, constantWeight(1)),
					scoredJudge("safety", "PASS", 70, func() float64 {
						if calls.Add(1) == 1 {
							return 1
						}
						return -1 // 90*1 + 70*-1 over 0: +Inf, which passed the run
					}),
				}
			},
			strategy: weighted, mode: sync,
			wantIs:   judgeweight.ErrInvalid,
			wantText: []string{`"safety judge"`, "-1 given"},
		},
		{
			name: "a score that is not a number, minimum score strategy",
			judges: func() []*weightFuncJudge {
				return []*weightFuncJudge{
					scoredJudge("quality", "PASS", 90, constantWeight(1)),
					scoredJudge("safety", "PASS", math.NaN(), constantWeight(1)),
				}
			},
			strategy: loomv1.AggregationStrategy_AGGREGATION_STRATEGY_MIN_SCORE, mode: sync,
			wantIs:   ErrInvalidVerdict,
			wantText: []string{`"safety judge"`, "overall score NaN"},
		},
		{
			// Hybrid mode with all-must-pass aggregates the critical verdicts
			// in its early exit; that call has the same guard.
			name: "a score that is not a number, hybrid early exit",
			judges: func() []*weightFuncJudge {
				return []*weightFuncJudge{
					scoredJudge("quality", "PASS", 90, constantWeight(1)),
					scoredJudge("safety", "FAIL", math.Inf(1), constantWeight(1)),
				}
			},
			strategy: loomv1.AggregationStrategy_AGGREGATION_STRATEGY_ALL_MUST_PASS,
			mode:     loomv1.ExecutionMode_EXECUTION_MODE_HYBRID,
			wantIs:   ErrInvalidVerdict,
			wantText: []string{`"safety judge"`, "overall score +Inf"},
		},
	}

	for _, tt := range tests {
		for _, streaming := range []bool{false, true} {
			name := tt.name
			if streaming {
				name += "/stream"
			}
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				core, logs := observer.New(zapcore.ErrorLevel)
				tracer := observability.NewMockTracer()
				orch := NewOrchestrator(&Config{Logger: zap.New(core), Tracer: tracer})
				ids := make([]string, 0, 2)
				for _, judge := range tt.judges() {
					require.NoError(t, orch.registry.Register(judge), "the judge must be registered")
					ids = append(ids, judge.ID())
				}
				req := evaluateRequest(tt.strategy, tt.mode, ids...)

				var (
					resp   *loomv1.EvaluateResponse
					err    error
					events []*loomv1.EvaluateProgress
				)
				if streaming {
					stream := make(chan *loomv1.EvaluateProgress, 16)
					resp, err = orch.EvaluateStream(context.Background(), req, stream)
					close(stream)
					for event := range stream {
						events = append(events, event)
					}
				} else {
					resp, err = orch.Evaluate(context.Background(), req)
				}

				require.Error(t, err, "the evaluation must be refused, not answered with a score")
				require.ErrorIs(t, err, tt.wantIs, "the refusal must keep the aggregator's sentinel")
				assert.Contains(t, err.Error(), "failed to aggregate judge verdicts", "the refusal must say which step failed")
				for _, fragment := range tt.wantText {
					assert.Contains(t, err.Error(), fragment, "the refusal must name the judge and the value")
				}
				assert.Nil(t, resp, "a refusal must carry no response and so no score")

				for _, event := range events {
					assert.Nil(t, event.GetEvaluationCompleted(), "a refused evaluation must not report completion")
				}

				refusals := logs.FilterMessage("Judge verdicts could not be aggregated").All()
				require.Len(t, refusals, 1, "the refusal must be logged once at error level")
				fields := refusals[0].ContextMap()
				assert.Equal(t, tt.strategy.String(), fields["aggregation"], "the log line must carry the strategy")
				assert.Contains(t, fields, "judge_ids", "the log line must carry the judge ids")
				assert.Contains(t, fields, "error", "the log line must carry the error")

				// The refusal is on the orchestration span, so a trace shows
				// it and not only the log. Both calls of Aggregate (the
				// hybrid early exit and the final one) go through here.
				spans := tracer.GetSpansByName(observability.SpanJudgeOrchestration)
				require.Len(t, spans, 1, "one evaluation has one orchestration span")
				span := spans[0]
				assert.Equal(t, observability.StatusError, span.Status.Code, "the span must have error status")
				for _, fragment := range tt.wantText {
					assert.Contains(t, span.Status.Message, fragment, "the span must carry the aggregator's error")
				}
				assert.Equal(t, span.Status.Message, span.Attributes[observability.AttrErrorMessage],
					"the span must carry the error as an attribute")
				assert.Equal(t, "failed to aggregate judge verdicts: "+span.Status.Message, err.Error(),
					"the span and the returned error must carry the same refusal")
			})
		}
	}
}

// TestOrchestrator_Evaluate_AJudgeWithWeightZeroCountsForNothing pins what
// weight 0 means for a Judge written in Go: its verdict is reported and it
// does not move the weighted average.
func TestOrchestrator_Evaluate_AJudgeWithWeightZeroCountsForNothing(t *testing.T) {
	t.Parallel()
	tracer := observability.NewMockTracer()
	orch := NewOrchestrator(&Config{Tracer: tracer})
	require.NoError(t, orch.registry.Register(scoredJudge("quality", "PASS", 90, constantWeight(0))), "weight 0 is allowed for a Go judge")
	require.NoError(t, orch.registry.Register(scoredJudge("safety", "PASS", 84, constantWeight(2))), "the judge must be registered")

	resp, err := orch.Evaluate(context.Background(), evaluateRequest(
		loomv1.AggregationStrategy_AGGREGATION_STRATEGY_WEIGHTED_AVERAGE,
		loomv1.ExecutionMode_EXECUTION_MODE_SYNCHRONOUS, "quality", "safety"))

	require.NoError(t, err, "one weight above 0 is enough for an average")
	require.NotNil(t, resp, "a response must be returned")
	assert.Len(t, resp.Verdicts, 2, "both verdicts are reported")
	// Exact: the only verdict that counts has the score 84.
	assert.Equal(t, 84.0, resp.FinalScore, "the judge with weight 0 must not move the average")
	assert.True(t, resp.Passed, "84 passes the weighted average")

	// The control for the span check of the refusal test: an evaluation that
	// is not refused leaves no error on the orchestration span.
	spans := tracer.GetSpansByName(observability.SpanJudgeOrchestration)
	require.Len(t, spans, 1, "one evaluation has one orchestration span")
	assert.NotEqual(t, observability.StatusError, spans[0].Status.Code, "an accepted evaluation must not mark the span as an error")
}
