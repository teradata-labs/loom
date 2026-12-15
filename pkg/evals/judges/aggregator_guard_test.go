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
	"errors"
	"math"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/evals/judgeweight"
)

// allStrategies lists every aggregation strategy, the unspecified one
// included (it falls back to the weighted average).
func allStrategies() []loomv1.AggregationStrategy {
	return []loomv1.AggregationStrategy{
		loomv1.AggregationStrategy_AGGREGATION_STRATEGY_UNSPECIFIED,
		loomv1.AggregationStrategy_AGGREGATION_STRATEGY_WEIGHTED_AVERAGE,
		loomv1.AggregationStrategy_AGGREGATION_STRATEGY_ALL_MUST_PASS,
		loomv1.AggregationStrategy_AGGREGATION_STRATEGY_MAJORITY_PASS,
		loomv1.AggregationStrategy_AGGREGATION_STRATEGY_ANY_PASS,
		loomv1.AggregationStrategy_AGGREGATION_STRATEGY_MIN_SCORE,
		loomv1.AggregationStrategy_AGGREGATION_STRATEGY_MAX_SCORE,
	}
}

// usesWeights reports whether a strategy reads the judge weights.
func usesWeights(strategy loomv1.AggregationStrategy) bool {
	return strategy == loomv1.AggregationStrategy_AGGREGATION_STRATEGY_WEIGHTED_AVERAGE ||
		strategy == loomv1.AggregationStrategy_AGGREGATION_STRATEGY_UNSPECIFIED
}

// requireFiniteMetrics fails when any score of the aggregate is not a finite
// number. This is the property the aggregator guarantees.
func requireFiniteMetrics(t *testing.T, got *loomv1.AggregatedJudgeMetrics) {
	t.Helper()
	require.NotNil(t, got, "an aggregate must be returned when there is no error")
	for name, value := range map[string]float64{
		"weighted_average_score": got.WeightedAverageScore,
		"min_score":              got.MinScore,
		"max_score":              got.MaxScore,
		"score_stddev":           got.ScoreStddev,
		"pass_rate":              got.PassRate,
	} {
		require.Falsef(t, math.IsNaN(value) || math.IsInf(value, 0), "%s must be a finite number, got %v", name, value)
	}
	for dim, value := range got.AvgDimensionScores {
		require.Falsef(t, math.IsNaN(value) || math.IsInf(value, 0), "the average of dimension %q must be a finite number, got %v", dim, value)
	}
}

// twoVerdicts returns the verdicts of judges "quality" and "safety" with the
// given overall scores.
func twoVerdicts(quality, safety float64) []*loomv1.JudgeResult {
	return []*loomv1.JudgeResult{
		{JudgeId: "quality", JudgeName: "Quality Judge", Verdict: "PASS", OverallScore: quality},
		{JudgeId: "safety", JudgeName: "Safety Judge", Verdict: "FAIL", OverallScore: safety},
	}
}

// twoJudges returns judges "quality" and "safety" that report the given
// weights as written (mockJudge applies no default).
func twoJudges(quality, safety float64) []Judge {
	return []Judge{
		&mockJudge{id: "quality", name: "Quality Judge", weight: quality},
		&mockJudge{id: "safety", name: "Safety Judge", weight: safety},
	}
}

// TestAggregator_WeightedAverage_Weights is the regression test for the
// unchecked weights. Before the guard, weights 1 and -1 gave +Inf or NaN,
// weights 1 and -0.5 on scores 90 and 70 gave 110, and weights 1 and -2 gave
// 50; each was returned as the final score of the run.
func TestAggregator_WeightedAverage_Weights(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		weights [2]float64
		scores  [2]float64
		// wantErr holds the fragments of the refusal; nil means a score.
		wantErr []string
		want    float64
	}{
		{name: "NaN", weights: [2]float64{1, math.NaN()}, scores: [2]float64{90, 70},
			wantErr: []string{`"Safety Judge"`, "NaN given"}},
		{name: "positive infinity", weights: [2]float64{math.Inf(1), 1}, scores: [2]float64{90, 70},
			wantErr: []string{`"Quality Judge"`, "+Inf given"}},
		{name: "negative infinity", weights: [2]float64{1, math.Inf(-1)}, scores: [2]float64{90, 70},
			wantErr: []string{`"Safety Judge"`, "-Inf given"}},
		{name: "negative: 1 and -0.5 gave 110", weights: [2]float64{1, -0.5}, scores: [2]float64{90, 70},
			wantErr: []string{`"Safety Judge"`, "-0.5 given"}},
		{name: "negative: 1 and -2 gave 50", weights: [2]float64{1, -2}, scores: [2]float64{90, 70},
			wantErr: []string{`"Safety Judge"`, "-2 given"}},
		{name: "a mix that sums to zero gave Inf", weights: [2]float64{1, -1}, scores: [2]float64{90, 70},
			wantErr: []string{`"Safety Judge"`, "-1 given"}},
		{name: "a mix that sums to zero with equal scores gave NaN", weights: [2]float64{1, -1}, scores: [2]float64{80, 80},
			wantErr: []string{`"Safety Judge"`, "-1 given"}},
		{name: "all zero", weights: [2]float64{0, 0}, scores: [2]float64{90, 70},
			wantErr: []string{`"Quality Judge"`, `"Safety Judge"`, "weight 0", "above 0"}},
		{name: "one zero: that judge counts for nothing", weights: [2]float64{0, 3}, scores: [2]float64{90, 70}, want: 70},
		{name: "valid", weights: [2]float64{2, 1}, scores: [2]float64{90, 60}, want: 80},
		{name: "valid fractions", weights: [2]float64{0.75, 0.25}, scores: [2]float64{100, 60}, want: 90},
		// The sum of these weights is above the largest float64. The average
		// is still 80: the weights are scaled before they are added.
		{name: "largest finite weights", weights: [2]float64{math.MaxFloat64, math.MaxFloat64}, scores: [2]float64{90, 70}, want: 80},
		// A weight this small times a score below 1 rounds to zero unless the
		// weights are scaled first.
		{name: "smallest weights", weights: [2]float64{math.SmallestNonzeroFloat64, math.SmallestNonzeroFloat64}, scores: [2]float64{0.5, 0.25}, want: 0.375},
		{name: "smallest weight alone", weights: [2]float64{math.SmallestNonzeroFloat64, 0}, scores: [2]float64{0.25, 90}, want: 0.25},
	}

	agg := NewAggregator(nil)
	for _, tt := range tests {
		for _, strategy := range []loomv1.AggregationStrategy{
			loomv1.AggregationStrategy_AGGREGATION_STRATEGY_WEIGHTED_AVERAGE,
			loomv1.AggregationStrategy_AGGREGATION_STRATEGY_UNSPECIFIED, // falls back to the weighted average
		} {
			t.Run(tt.name+"/"+strategy.String(), func(t *testing.T) {
				t.Parallel()
				got, err := agg.Aggregate(
					twoVerdicts(tt.scores[0], tt.scores[1]),
					twoJudges(tt.weights[0], tt.weights[1]),
					strategy,
				)

				if tt.wantErr != nil {
					require.Error(t, err, "these weights must be refused, not turned into a score")
					require.ErrorIs(t, err, judgeweight.ErrInvalid, "a weight refusal must wrap judgeweight.ErrInvalid")
					for _, fragment := range tt.wantErr {
						assert.Contains(t, err.Error(), fragment, "the refusal must name the judge and the value")
					}
					assert.Nil(t, got, "a refusal must carry no aggregate")
					return
				}

				require.NoError(t, err, "these weights are allowed")
				requireFiniteMetrics(t, got)
				// Exact: every expected value is representable and the
				// arithmetic on these inputs has no rounding.
				assert.Equal(t, tt.want, got.WeightedAverageScore, "the weighted average must be exact for these inputs")
			})
		}
	}
}

// TestAggregator_WeightedAverage_SameBitsAsThePlainFormula pins that the
// scaling of the weights does not change the result for ordinary weights:
// the score must be the same float64 as sum(score*weight)/sum(weight). A
// verdict at exactly 80 must stay a PASS.
func TestAggregator_WeightedAverage_SameBitsAsThePlainFormula(t *testing.T) {
	t.Parallel()

	weights := []float64{1, 2, 3, 0.1, 0.3, 0.7, 2.5, 10, 1e-3, 1e6, 1.0 / 3.0}
	scores := []float64{0, 100, 80, 79.99, 85, 65, 33.3, 66.7, 90, 70, 0.1}

	agg := NewAggregator(nil)
	for _, w1 := range weights {
		for _, w2 := range weights {
			for _, s1 := range scores {
				for _, s2 := range scores {
					plain := (s1*w1 + s2*w2) / (w1 + w2)

					got, err := agg.Aggregate(twoVerdicts(s1, s2), twoJudges(w1, w2),
						loomv1.AggregationStrategy_AGGREGATION_STRATEGY_WEIGHTED_AVERAGE)

					require.NoError(t, err, "ordinary weights are allowed")
					if math.Float64bits(plain) != math.Float64bits(got.WeightedAverageScore) {
						t.Fatalf("weights (%v, %v), scores (%v, %v): got %v, the plain formula gives %v",
							w1, w2, s1, s2, got.WeightedAverageScore, plain)
					}
				}
			}
		}
	}
}

// TestAggregator_WeightedAverage_WeightSources covers which weight a verdict
// is counted with.
func TestAggregator_WeightedAverage_WeightSources(t *testing.T) {
	t.Parallel()
	agg := NewAggregator(nil)
	weighted := loomv1.AggregationStrategy_AGGREGATION_STRATEGY_WEIGHTED_AVERAGE

	t.Run("a verdict with no matching judge counts with weight 1", func(t *testing.T) {
		t.Parallel()
		got, err := agg.Aggregate(twoVerdicts(90, 60), []Judge{&mockJudge{id: "quality", name: "Quality Judge", weight: 3}}, weighted)
		require.NoError(t, err, "a verdict without a judge is counted, as before")
		assert.Equal(t, 82.5, got.WeightedAverageScore, "(90*3 + 60*1) / 4")
	})

	t.Run("no judges at all: every verdict counts with weight 1", func(t *testing.T) {
		t.Parallel()
		got, err := agg.Aggregate(twoVerdicts(90, 60), nil, weighted)
		require.NoError(t, err, "verdicts without judges are counted, as before")
		assert.Equal(t, 75.0, got.WeightedAverageScore, "(90 + 60) / 2")
	})

	t.Run("a nil judge in the list is skipped", func(t *testing.T) {
		t.Parallel()
		got, err := agg.Aggregate(twoVerdicts(90, 60), []Judge{nil, &mockJudge{id: "quality", name: "Quality Judge", weight: 3}}, weighted)
		require.NoError(t, err, "a nil judge must not stop the aggregation")
		assert.Equal(t, 82.5, got.WeightedAverageScore, "(90*3 + 60*1) / 4")
	})

	t.Run("a bad weight is refused also when its judge returned no verdict", func(t *testing.T) {
		t.Parallel()
		judges := append(twoJudges(1, 1), &mockJudge{id: "cost", name: "Cost Judge", weight: math.NaN()})
		got, err := agg.Aggregate(twoVerdicts(90, 60), judges, weighted)
		require.ErrorIs(t, err, judgeweight.ErrInvalid, "a judge set with a bad weight must be refused")
		assert.Contains(t, err.Error(), `"Cost Judge"`, "the refusal must name the judge")
		assert.Nil(t, got, "a refusal must carry no aggregate")
	})

	t.Run("zero weights of judges with no verdict do not matter", func(t *testing.T) {
		t.Parallel()
		judges := append(twoJudges(0, 0), &mockJudge{id: "cost", name: "Cost Judge", weight: 2})
		verdicts := []*loomv1.JudgeResult{{JudgeId: "cost", JudgeName: "Cost Judge", Verdict: "PASS", OverallScore: 88}}
		got, err := agg.Aggregate(verdicts, judges, weighted)
		require.NoError(t, err, "the one verdict has a weight above 0")
		assert.Equal(t, 88.0, got.WeightedAverageScore, "the one verdict is the average")
	})

	t.Run("the judges with a verdict all have weight 0", func(t *testing.T) {
		t.Parallel()
		// The cost judge has a weight above 0 and returned no verdict, as a
		// non-critical judge does in hybrid mode.
		judges := append(twoJudges(0, 0), &mockJudge{id: "cost", name: "Cost Judge", weight: 2})
		got, err := agg.Aggregate(twoVerdicts(90, 60), judges, weighted)
		require.ErrorIs(t, err, judgeweight.ErrInvalid, "verdicts that all carry weight 0 have no average")
		assert.NotContains(t, err.Error(), "Cost Judge", "only the judges that returned a verdict are named")
		assert.Nil(t, got, "a refusal must carry no aggregate")
	})
}

// TestAggregator_StrategiesThatDoNotReadWeights pins that the weight rule is
// applied only where a weight is used: the other strategies gave correct
// results with any weight and must keep doing so.
func TestAggregator_StrategiesThatDoNotReadWeights(t *testing.T) {
	t.Parallel()
	agg := NewAggregator(nil)
	for _, strategy := range allStrategies() {
		if usesWeights(strategy) {
			continue
		}
		t.Run(strategy.String(), func(t *testing.T) {
			t.Parallel()
			got, err := agg.Aggregate(twoVerdicts(90, 70), twoJudges(math.NaN(), -1), strategy)
			require.NoError(t, err, "a strategy that does not read the weights must not refuse them")
			requireFiniteMetrics(t, got)
			assert.Equal(t, strategy, got.Strategy, "the aggregate must carry the strategy")
		})
	}
}

// TestAggregator_RefusesVerdictsItCannotCombine checks every strategy
// against a score that is not a finite number. No judge that loom builds
// produces one; a Judge written in Go can.
func TestAggregator_RefusesVerdictsItCannotCombine(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		verdicts []*loomv1.JudgeResult
		wantErr  []string
	}{
		{
			name:     "NaN overall score",
			verdicts: twoVerdicts(90, math.NaN()),
			wantErr:  []string{`"Safety Judge"`, "overall score NaN"},
		},
		{
			name:     "infinite overall score",
			verdicts: twoVerdicts(math.Inf(1), 70),
			wantErr:  []string{`"Quality Judge"`, "overall score +Inf"},
		},
		{
			name:     "negative infinite overall score",
			verdicts: twoVerdicts(90, math.Inf(-1)),
			wantErr:  []string{`"Safety Judge"`, "overall score -Inf"},
		},
		{
			name: "NaN dimension score",
			verdicts: []*loomv1.JudgeResult{
				{JudgeId: "quality", JudgeName: "Quality Judge", Verdict: "PASS", OverallScore: 90,
					DimensionScores: map[string]float64{"quality": 90, "safety": math.NaN()}},
			},
			wantErr: []string{`"Quality Judge"`, `dimension "safety"`, "score NaN"},
		},
		{
			name: "infinite dimension score: the first bad dimension by name is reported",
			verdicts: []*loomv1.JudgeResult{
				{JudgeId: "quality", JudgeName: "Quality Judge", Verdict: "PASS", OverallScore: 90,
					DimensionScores: map[string]float64{"z": math.NaN(), "cost": math.Inf(-1), "quality": 90}},
			},
			wantErr: []string{`"Quality Judge"`, `dimension "cost"`, "score -Inf"},
		},
		{
			name: "a verdict with no name is named by its id",
			verdicts: []*loomv1.JudgeResult{
				{JudgeId: "judge-7", Verdict: "PASS", OverallScore: math.NaN()},
			},
			wantErr: []string{`"judge-7"`, "overall score NaN"},
		},
		{
			name:     "nil verdict",
			verdicts: []*loomv1.JudgeResult{{JudgeId: "quality", Verdict: "PASS", OverallScore: 90}, nil},
			wantErr:  []string{"verdict 2 of 2 is nil"},
		},
	}

	agg := NewAggregator(nil)
	for _, tt := range tests {
		for _, strategy := range allStrategies() {
			t.Run(tt.name+"/"+strategy.String(), func(t *testing.T) {
				t.Parallel()
				got, err := agg.Aggregate(tt.verdicts, twoJudges(1, 1), strategy)

				require.Error(t, err, "these verdicts must be refused, not turned into a score")
				require.ErrorIs(t, err, ErrInvalidVerdict, "a verdict refusal must wrap ErrInvalidVerdict")
				for _, fragment := range tt.wantErr {
					assert.Contains(t, err.Error(), fragment, "the refusal must say which verdict and why")
				}
				assert.Nil(t, got, "a refusal must carry no aggregate")
			})
		}
	}
}

// TestAggregator_FiniteScoresTooLargeToCombine covers the last check of
// Aggregate. Every input is a finite number, and a sum inside a strategy is
// not. Which strategies overflow depends on what each one adds, so the
// table names them; a strategy that does not overflow must return a finite
// aggregate.
func TestAggregator_FiniteScoresTooLargeToCombine(t *testing.T) {
	t.Parallel()

	const (
		unspecified = loomv1.AggregationStrategy_AGGREGATION_STRATEGY_UNSPECIFIED
		weighted    = loomv1.AggregationStrategy_AGGREGATION_STRATEGY_WEIGHTED_AVERAGE
		allMustPass = loomv1.AggregationStrategy_AGGREGATION_STRATEGY_ALL_MUST_PASS
		majority    = loomv1.AggregationStrategy_AGGREGATION_STRATEGY_MAJORITY_PASS
		anyPass     = loomv1.AggregationStrategy_AGGREGATION_STRATEGY_ANY_PASS
	)

	tests := []struct {
		name     string
		verdicts []*loomv1.JudgeResult
		// refusedBy maps a strategy that must refuse to the field it names.
		refusedBy map[loomv1.AggregationStrategy]string
	}{
		{
			// The plain average adds the two scores: +Inf. The weighted
			// average scales the weights to 0.5 each and stays finite.
			name:     "two scores at the largest float64",
			verdicts: twoVerdicts(math.MaxFloat64, math.MaxFloat64),
			refusedBy: map[loomv1.AggregationStrategy]string{
				allMustPass: "weighted_average_score", majority: "weighted_average_score", anyPass: "weighted_average_score",
			},
		},
		{
			// The average is 0; the squared distance from it is not finite.
			// Only the weighted average computes a deviation.
			name:     "two scores at opposite ends",
			verdicts: twoVerdicts(math.MaxFloat64, -math.MaxFloat64),
			refusedBy: map[loomv1.AggregationStrategy]string{
				unspecified: "score_stddev", weighted: "score_stddev",
			},
		},
		{
			name: "dimension scores at the largest float64",
			verdicts: []*loomv1.JudgeResult{
				{JudgeId: "quality", JudgeName: "Quality Judge", Verdict: "PASS", OverallScore: 90,
					DimensionScores: map[string]float64{"quality": math.MaxFloat64}},
				{JudgeId: "safety", JudgeName: "Safety Judge", Verdict: "PASS", OverallScore: 70,
					DimensionScores: map[string]float64{"quality": math.MaxFloat64}},
			},
			// Only the weighted average computes dimension averages.
			refusedBy: map[loomv1.AggregationStrategy]string{
				unspecified: "avg_dimension_scores[quality]", weighted: "avg_dimension_scores[quality]",
			},
		},
	}

	agg := NewAggregator(nil)
	for _, tt := range tests {
		for _, strategy := range allStrategies() {
			t.Run(tt.name+"/"+strategy.String(), func(t *testing.T) {
				t.Parallel()
				got, err := agg.Aggregate(tt.verdicts, twoJudges(1, 1), strategy)

				field, refused := tt.refusedBy[strategy]
				if !refused {
					require.NoError(t, err, "nothing overflows in this strategy")
					requireFiniteMetrics(t, got)
					return
				}
				require.Error(t, err, "a sum that is not finite must be refused, not returned")
				require.ErrorIs(t, err, ErrInvalidVerdict, "the refusal must wrap ErrInvalidVerdict")
				assert.Contains(t, err.Error(), field, "the refusal must name the score that overflowed")
				assert.Contains(t, err.Error(), "of 2 verdicts is not a finite number", "the refusal must say what happened")
				assert.Nil(t, got, "a refusal must carry no aggregate")
			})
		}
	}
}

// TestAggregator_MinAndMaxAreTheScoresOfTheVerdicts covers scores outside
// 0-100. The judges that loom builds stay inside that range (the LLM judge
// refuses a component outside it, the decision judge averages probabilities
// that the decision router checks), and nothing checks the range of a
// verdict from a Judge written in Go. The aggregator started its minimum at
// 100 and its maximum at 0, so for scores 120 and 110 it reported a minimum
// of 100, and for scores -5 and -20 a maximum of 0. Under MIN_SCORE and
// MAX_SCORE that wrong figure was the final score.
func TestAggregator_MinAndMaxAreTheScoresOfTheVerdicts(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		scores  [2]float64
		wantMin float64
		wantMax float64
	}{
		{name: "inside 0-100", scores: [2]float64{90, 70}, wantMin: 70, wantMax: 90},
		{name: "the ends of 0-100", scores: [2]float64{0, 100}, wantMin: 0, wantMax: 100},
		{name: "both above 100", scores: [2]float64{120, 110}, wantMin: 110, wantMax: 120},
		{name: "both below 0", scores: [2]float64{-5, -20}, wantMin: -20, wantMax: -5},
		{name: "one on each side", scores: [2]float64{-5, 120}, wantMin: -5, wantMax: 120},
		{name: "equal scores above 100", scores: [2]float64{150, 150}, wantMin: 150, wantMax: 150},
	}

	agg := NewAggregator(nil)
	for _, tt := range tests {
		for _, strategy := range allStrategies() {
			t.Run(tt.name+"/"+strategy.String(), func(t *testing.T) {
				t.Parallel()
				got, err := agg.Aggregate(twoVerdicts(tt.scores[0], tt.scores[1]), twoJudges(1, 1), strategy)

				require.NoError(t, err, "finite scores must aggregate")
				// Exact: the minimum and the maximum are two of the inputs.
				assert.Equal(t, tt.wantMin, got.MinScore, "the minimum must be the lowest score of the verdicts")
				assert.Equal(t, tt.wantMax, got.MaxScore, "the maximum must be the highest score of the verdicts")
				switch strategy {
				case loomv1.AggregationStrategy_AGGREGATION_STRATEGY_MIN_SCORE:
					assert.Equal(t, tt.wantMin, got.WeightedAverageScore, "MIN_SCORE reports the minimum as the final score")
				case loomv1.AggregationStrategy_AGGREGATION_STRATEGY_MAX_SCORE:
					assert.Equal(t, tt.wantMax, got.WeightedAverageScore, "MAX_SCORE reports the maximum as the final score")
				}
			})
		}
	}

	t.Run("one verdict", func(t *testing.T) {
		t.Parallel()
		for _, strategy := range allStrategies() {
			got, err := agg.Aggregate(
				[]*loomv1.JudgeResult{{JudgeId: "quality", JudgeName: "Quality Judge", Verdict: "PASS", OverallScore: 130}},
				twoJudges(1, 1), strategy)
			require.NoError(t, err, "one finite score must aggregate under %s", strategy)
			assert.Equal(t, 130.0, got.MinScore, "with one verdict the minimum is its score (%s)", strategy)
			assert.Equal(t, 130.0, got.MaxScore, "with one verdict the maximum is its score (%s)", strategy)
		}
	})
}

// TestAggregator_EmptyVerdictsNeverFail pins that no verdicts is not an
// error for any strategy, with any judges: the orchestrator aggregates an
// empty set when every judge failed.
func TestAggregator_EmptyVerdictsNeverFail(t *testing.T) {
	t.Parallel()
	agg := NewAggregator(nil)
	for _, strategy := range allStrategies() {
		t.Run(strategy.String(), func(t *testing.T) {
			t.Parallel()
			got, err := agg.Aggregate(nil, twoJudges(math.NaN(), 0), strategy)
			require.NoError(t, err, "an empty set of verdicts is not an error")
			requireFiniteMetrics(t, got)
			assert.Equal(t, strategy, got.Strategy, "the aggregate must carry the strategy")
			assert.Zero(t, got.WeightedAverageScore, "no verdicts give a score of 0")
		})
	}
}

// FuzzAggregate drives the aggregator with any two weights and any two
// scores under every strategy. The property: Aggregate returns either an
// error that wraps one of its two sentinels, or an aggregate in which every
// score is a finite number. For the weighted average of allowed weights and
// finite scores it also checks the value: the average lies between the
// scores of the judges whose weight is above 0.
func FuzzAggregate(f *testing.F) {
	bits := math.Float64bits
	seeds := []struct {
		strategy       uint8
		w1, w2, s1, s2 float64
	}{
		{1, 1, -1, 90, 70},   // +Inf before the guard
		{1, 1, -1, 80, 80},   // NaN before the guard
		{1, 1, -0.5, 90, 70}, // 110 before the guard
		{1, 1, -2, 90, 70},   // 50 before the guard
		{1, 0, 0, 90, 70},    // NaN before the guard
		{1, 2, 1, 90, 60},    // 80
		{0, 2, 1, 90, 60},    // unspecified: weighted average
		{1, math.NaN(), 1, 90, 70},
		{1, math.Inf(1), 1, 90, 70},
		{1, math.Inf(-1), 1, 90, 70},
		{1, math.MaxFloat64, math.MaxFloat64, 90, 70},
		{1, math.SmallestNonzeroFloat64, math.SmallestNonzeroFloat64, 0.5, 0.25},
		{1, 1, 1, math.NaN(), 70},
		{2, 1, 1, math.Inf(1), 70},
		{3, 1, 1, math.MaxFloat64, math.MaxFloat64},
		{4, math.NaN(), -1, 90, 70},
		{5, 1, 1, -5, 120},
		{6, 1, 1, 1e300, -1e300},
		{7, 1, 1, 90, 70},   // not a strategy: weighted average
		{5, 1, 1, 120, 110}, // minimum 100 before the seeds were fixed
		{6, 1, 1, -5, -20},  // maximum 0 before the seeds were fixed
	}
	for _, s := range seeds {
		f.Add(s.strategy, bits(s.w1), bits(s.w2), bits(s.s1), bits(s.s2))
	}

	agg := NewAggregator(nil)
	f.Fuzz(func(t *testing.T, strategyByte uint8, w1Bits, w2Bits, s1Bits, s2Bits uint64) {
		strategy := loomv1.AggregationStrategy(strategyByte % 8)
		w1, w2 := math.Float64frombits(w1Bits), math.Float64frombits(w2Bits)
		s1, s2 := math.Float64frombits(s1Bits), math.Float64frombits(s2Bits)
		finite := func(v float64) bool { return !math.IsNaN(v) && !math.IsInf(v, 0) }

		verdicts := twoVerdicts(s1, s2)
		verdicts[0].DimensionScores = map[string]float64{"quality": s1}
		verdicts[1].DimensionScores = map[string]float64{"quality": s2, "safety": s2}

		got, err := agg.Aggregate(verdicts, twoJudges(w1, w2), strategy)

		weighted := strategy != loomv1.AggregationStrategy_AGGREGATION_STRATEGY_ALL_MUST_PASS &&
			strategy != loomv1.AggregationStrategy_AGGREGATION_STRATEGY_MAJORITY_PASS &&
			strategy != loomv1.AggregationStrategy_AGGREGATION_STRATEGY_ANY_PASS &&
			strategy != loomv1.AggregationStrategy_AGGREGATION_STRATEGY_MIN_SCORE &&
			strategy != loomv1.AggregationStrategy_AGGREGATION_STRATEGY_MAX_SCORE
		weightsAllowed := finite(w1) && finite(w2) && w1 >= 0 && w2 >= 0
		scoresFinite := finite(s1) && finite(s2)

		if err != nil {
			if got != nil {
				t.Fatalf("Aggregate returned an aggregate with an error: %v", err)
			}
			isWeight, isVerdict := errors.Is(err, judgeweight.ErrInvalid), errors.Is(err, ErrInvalidVerdict)
			if !isWeight && !isVerdict {
				t.Fatalf("the error wraps neither judgeweight.ErrInvalid nor ErrInvalidVerdict: %v", err)
			}
			if isWeight && !weighted {
				t.Fatalf("strategy %v does not read the weights and refused them: %v", strategy, err)
			}
			if isWeight && weightsAllowed && (w1 > 0 || w2 > 0) {
				t.Fatalf("weights (%v, %v) are allowed and were refused: %v", w1, w2, err)
			}
			return
		}

		// No error: every score is finite.
		for name, value := range map[string]float64{
			"weighted_average_score": got.WeightedAverageScore, "min_score": got.MinScore,
			"max_score": got.MaxScore, "score_stddev": got.ScoreStddev, "pass_rate": got.PassRate,
		} {
			if !finite(value) {
				t.Fatalf("strategy %v, weights (%v, %v), scores (%v, %v): %s is %v", strategy, w1, w2, s1, s2, name, value)
			}
		}
		for dim, value := range got.AvgDimensionScores {
			if !finite(value) {
				t.Fatalf("strategy %v, scores (%v, %v): dimension %q average is %v", strategy, s1, s2, dim, value)
			}
		}
		if !scoresFinite {
			t.Fatalf("scores (%v, %v) are not finite and were accepted", s1, s2)
		}
		// The minimum and the maximum are the scores of the verdicts,
		// whatever their range.
		if got.MinScore != math.Min(s1, s2) || got.MaxScore != math.Max(s1, s2) {
			t.Fatalf("strategy %v, scores (%v, %v): min %v, max %v", strategy, s1, s2, got.MinScore, got.MaxScore)
		}
		if !weighted {
			return
		}
		if !weightsAllowed || (w1 == 0 && w2 == 0) {
			t.Fatalf("weights (%v, %v) are not allowed and gave the score %v", w1, w2, got.WeightedAverageScore)
		}

		// The average of allowed weights lies between the scores that count.
		lo, hi := math.Inf(1), math.Inf(-1)
		for _, counted := range []struct{ weight, score float64 }{{w1, s1}, {w2, s2}} {
			if counted.weight > 0 {
				lo, hi = math.Min(lo, counted.score), math.Max(hi, counted.score)
			}
		}
		// Room for the rounding of two products, one sum and one quotient.
		slack := 8 * math.Max(math.Abs(lo), math.Abs(hi)) * (1.0 / (1 << 52))
		if slack == 0 {
			slack = math.SmallestNonzeroFloat64
		}
		// A weight more than 2^53 times smaller than the other cannot move
		// the average by one unit in the last place, so the bound holds for
		// it as well.
		if got.WeightedAverageScore < lo-slack || got.WeightedAverageScore > hi+slack {
			t.Fatalf("weights (%v, %v), scores (%v, %v): the average %v is outside [%v, %v]",
				w1, w2, s1, s2, got.WeightedAverageScore, lo, hi)
		}
	})
}
