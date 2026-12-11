// Copyright © 2026 Teradata Corporation - All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
//go:build hawk

package evals

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/evals/judges"
)

// fixedJudge is a judges.Judge written in Go, as an embedder writes one: it
// answers with a fixed score and reports its weight as given, also 0.
type fixedJudge struct {
	id     string
	weight float64
	score  float64
}

func (j *fixedJudge) ID() string         { return j.id }
func (j *fixedJudge) Name() string       { return j.id + " judge" }
func (j *fixedJudge) Criteria() []string { return []string{"fixed"} }
func (j *fixedJudge) Weight() float64    { return j.weight }
func (j *fixedJudge) Criticality() loomv1.JudgeCriticality {
	return loomv1.JudgeCriticality_JUDGE_CRITICALITY_CRITICAL
}
func (j *fixedJudge) Dimensions() []loomv1.JudgeDimension {
	return []loomv1.JudgeDimension{loomv1.JudgeDimension_JUDGE_DIMENSION_QUALITY}
}
func (j *fixedJudge) Config() *loomv1.JudgeConfig {
	return &loomv1.JudgeConfig{Id: j.id, Name: j.Name(), Weight: j.weight}
}
func (j *fixedJudge) Evaluate(context.Context, *loomv1.EvaluationContext) (*loomv1.JudgeResult, error) {
	verdict := "PASS"
	if j.score < 80 {
		verdict = "FAIL"
	}
	return &loomv1.JudgeResult{JudgeId: j.id, JudgeName: j.Name(), Verdict: verdict, OverallScore: j.score}, nil
}

// judgedSuite returns a one-test suite that asks for the given judges with
// the weighted average.
func judgedSuite(judgeIDs ...string) *loomv1.EvalSuite {
	suite := &loomv1.EvalSuite{
		Metadata: &loomv1.EvalMetadata{Name: "judged"},
		Spec: &loomv1.EvalSpec{
			AgentId:   "test-agent",
			TestCases: []*loomv1.TestCase{{Name: "test1", Input: "say hello", ExpectedOutputContains: []string{"hello"}}},
			MultiJudge: &loomv1.MultiJudgeConfig{
				Aggregation:   loomv1.AggregationStrategy_AGGREGATION_STRATEGY_WEIGHTED_AVERAGE,
				ExecutionMode: loomv1.ExecutionMode_EXECUTION_MODE_SYNCHRONOUS,
			},
		},
	}
	for _, id := range judgeIDs {
		suite.Spec.MultiJudge.Judges = append(suite.Spec.MultiJudge.Judges, &loomv1.JudgeConfig{Id: id, Name: id})
	}
	return suite
}

// TestRunner_JudgeAggregation covers what the runner does with the result
// of the multi-judge step. The case that matters: when the judges ran and
// their verdicts cannot be combined, the test case fails with the reason.
// Before the aggregator returned an error, such a run had the score NaN and
// failed; an error that the runner only printed would let it pass.
func TestRunner_JudgeAggregation(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		registered []*fixedJudge
		asked      []string
		wantPassed bool
		// wantReason holds fragments of the failure reason of the test case.
		wantReason []string
		// wantScore is the final score when the judges gave one.
		wantScore *float64
	}{
		{
			name:       "valid weights: the judges decide",
			registered: []*fixedJudge{{id: "quality", weight: 2, score: 90}, {id: "safety", weight: 1, score: 60}},
			asked:      []string{"quality", "safety"},
			wantPassed: true,
			wantScore:  ptr(80.0), // (90*2 + 60*1) / 3
		},
		{
			name:       "valid weights: the judges fail the test case",
			registered: []*fixedJudge{{id: "quality", weight: 1, score: 90}, {id: "safety", weight: 2, score: 60}},
			asked:      []string{"quality", "safety"},
			wantPassed: false,
			wantReason: []string{"Failed multi-judge evaluation", "Weighted average score: 70.0/100"},
			wantScore:  ptr(70.0), // (90*1 + 60*2) / 3
		},
		{
			name:       "every judge has weight 0: the test case fails with the refusal",
			registered: []*fixedJudge{{id: "quality", weight: 0, score: 90}, {id: "safety", weight: 0, score: 95}},
			asked:      []string{"quality", "safety"},
			wantPassed: false,
			wantReason: []string{"Failed multi-judge evaluation", "invalid judge weight", `"quality judge"`, `"safety judge"`},
		},
		{
			// Current behaviour, recorded here; it is not a statement of
			// what the runner should do. When the judge step cannot run
			// (here a judge id that is not registered), the runner prints
			// the error and the test case keeps the result of its other
			// checks, so it can pass with no judging. `looms eval run` gets
			// there when it cannot build a judge: it prints a warning,
			// skips the judge, and the run exits 0. Whether such a test
			// case should fail is an open question for the owner. The case
			// is in this table to show that the refusal above is about
			// aggregation only; change wantPassed with the decision.
			name:       "a judge that is not registered: today the error is printed and the test case passes",
			registered: []*fixedJudge{{id: "quality", weight: 1, score: 90}},
			asked:      []string{"quality", "missing"},
			wantPassed: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			registry := judges.NewRegistry()
			for _, judge := range tt.registered {
				require.NoError(t, registry.Register(judge), "the judge must be registered")
			}
			orchestrator := judges.NewOrchestrator(&judges.Config{Registry: registry})
			runner := NewRunner(judgedSuite(tt.asked...), NewMockAgent("hello there", nil), nil, orchestrator)

			result, err := runner.Run(context.Background())

			require.NoError(t, err, "the run itself must finish")
			require.Len(t, result.TestResults, 1, "the suite has one test case")
			testResult := result.TestResults[0]
			assert.Equal(t, tt.wantPassed, testResult.Passed, "pass or fail of the test case; reason: %s", testResult.FailureReason)
			for _, fragment := range tt.wantReason {
				assert.Contains(t, testResult.FailureReason, fragment, "the failure reason must say why")
			}
			if tt.wantScore == nil {
				assert.Nil(t, testResult.MultiJudgeResult, "no judge result is recorded when the judges gave no score")
				return
			}
			require.NotNil(t, testResult.MultiJudgeResult, "the judge result must be recorded")
			// Exact: the inputs are chosen so that the average has no rounding.
			assert.Equal(t, *tt.wantScore, testResult.MultiJudgeResult.FinalScore, "the final score of the judges")
		})
	}
}

func ptr[T any](v T) *T { return &v }
