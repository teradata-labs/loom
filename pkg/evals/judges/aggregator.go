// Copyright 2026 Teradata
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.
//go:build hawk

// Copyright © 2026 Teradata Corporation - All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package judges

import (
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/evals/judgeweight"
)

// ErrInvalidVerdict marks a set of verdicts that Aggregator.Aggregate cannot
// combine: a nil verdict, a score that is not a finite number, or scores too
// large to add. Callers test for it with errors.Is; the wrapping error names
// the judge.
var ErrInvalidVerdict = errors.New("invalid judge verdict")

// Aggregator combines verdicts from multiple judges into a final result.
type Aggregator struct {
	// Configuration for aggregation
	config *AggregatorConfig
}

// AggregatorConfig configures verdict aggregation behavior.
type AggregatorConfig struct {
	// Default min passing score if not specified per judge
	DefaultMinPassingScore int32

	// Dimension weights for multi-dimensional scoring
	DimensionWeights map[string]float64
}

// NewAggregator creates a new verdict aggregator.
func NewAggregator(config *AggregatorConfig) *Aggregator {
	if config == nil {
		config = &AggregatorConfig{
			DefaultMinPassingScore: 80,
			DimensionWeights: map[string]float64{
				"quality": 1.0,
				"cost":    1.0,
				"safety":  1.0,
				"domain":  1.0,
			},
		}
	}

	return &Aggregator{
		config: config,
	}
}

// Aggregate combines judge results using the specified strategy. The
// orchestrator calls it with the verdicts of the judges that answered and
// with the judges it asked.
//
// It returns an error, never a score that is not a finite number:
//   - A nil verdict, or an overall or dimension score that is NaN or an
//     infinity, is refused for every strategy (ErrInvalidVerdict). No judge
//     that loom builds produces one; a Judge written in Go can.
//   - For the weighted average, which is also what an unspecified or unknown
//     strategy means, every judge's Weight() must follow judgeweight.Validate, and
//     at least one judge that returned a verdict must have a weight above 0
//     (judgeweight.ErrInvalid). The other strategies do not read the weights and
//     do not check them.
//   - Scores so large that their sum is not finite are refused
//     (ErrInvalidVerdict).
//
// With no verdicts it returns metrics that carry only the strategy, and no
// error: the orchestrator aggregates an empty set when every judge failed.
// TotalCostUsd and TotalExecutionTimeMs are plain sums of what the verdicts
// carry and are not checked. A finite score outside 0-100 is not refused:
// MinScore and MaxScore are the lowest and the highest score of the
// verdicts, whatever their range.
func (a *Aggregator) Aggregate(
	verdicts []*loomv1.JudgeResult,
	judges []Judge,
	strategy loomv1.AggregationStrategy,
) (*loomv1.AggregatedJudgeMetrics, error) {
	if len(verdicts) == 0 {
		return &loomv1.AggregatedJudgeMetrics{
			Strategy: strategy,
		}, nil
	}
	if err := validateVerdicts(verdicts); err != nil {
		return nil, err
	}

	var (
		aggregated *loomv1.AggregatedJudgeMetrics
		err        error
	)
	switch strategy {
	case loomv1.AggregationStrategy_AGGREGATION_STRATEGY_WEIGHTED_AVERAGE:
		aggregated, err = a.weightedAverage(verdicts, judges)

	case loomv1.AggregationStrategy_AGGREGATION_STRATEGY_ALL_MUST_PASS:
		aggregated = a.allMustPass(verdicts)

	case loomv1.AggregationStrategy_AGGREGATION_STRATEGY_MAJORITY_PASS:
		aggregated = a.majorityPass(verdicts)

	case loomv1.AggregationStrategy_AGGREGATION_STRATEGY_ANY_PASS:
		aggregated = a.anyPass(verdicts)

	case loomv1.AggregationStrategy_AGGREGATION_STRATEGY_MIN_SCORE:
		aggregated = a.minScore(verdicts, strategy)

	case loomv1.AggregationStrategy_AGGREGATION_STRATEGY_MAX_SCORE:
		aggregated = a.maxScore(verdicts, strategy)

	default:
		// Default to weighted average
		aggregated, err = a.weightedAverage(verdicts, judges)
	}
	if err != nil {
		return nil, err
	}
	if err := checkFiniteScores(aggregated, len(verdicts)); err != nil {
		return nil, err
	}
	return aggregated, nil
}

// validateVerdicts is the first check of Aggregate, for every strategy: each
// verdict exists and its scores are finite numbers. One NaN score makes
// every average NaN, and a comparison with NaN is always false, so the
// minimum and the maximum would silently skip it.
func validateVerdicts(verdicts []*loomv1.JudgeResult) error {
	for i, verdict := range verdicts {
		if verdict == nil {
			return fmt.Errorf("%w: verdict %d of %d is nil", ErrInvalidVerdict, i+1, len(verdicts))
		}
		label := judgeweight.Label(verdict.JudgeName, verdict.JudgeId)
		if !isFinite(verdict.OverallScore) {
			return fmt.Errorf("judge %q: %w: overall score %s is not a finite number",
				label, ErrInvalidVerdict, formatNumber(verdict.OverallScore))
		}
		// Sorted, so the same verdict always names the same dimension.
		for _, dim := range slices.Sorted(maps.Keys(verdict.DimensionScores)) {
			if score := verdict.DimensionScores[dim]; !isFinite(score) {
				return fmt.Errorf("judge %q: %w: score %s of dimension %q is not a finite number",
					label, ErrInvalidVerdict, formatNumber(score), dim)
			}
		}
	}
	return nil
}

// checkFiniteScores is the last check of Aggregate: no score of the result
// is NaN or an infinity. validateVerdicts and the weight checks leave one
// way to get there, finite scores so large that a sum of them overflows.
func checkFiniteScores(aggregated *loomv1.AggregatedJudgeMetrics, verdictCount int) error {
	scores := []struct {
		name  string
		value float64
	}{
		{"weighted_average_score", aggregated.WeightedAverageScore},
		{"min_score", aggregated.MinScore},
		{"max_score", aggregated.MaxScore},
		{"score_stddev", aggregated.ScoreStddev},
		{"pass_rate", aggregated.PassRate},
	}
	for _, dim := range slices.Sorted(maps.Keys(aggregated.AvgDimensionScores)) {
		scores = append(scores, struct {
			name  string
			value float64
		}{"avg_dimension_scores[" + dim + "]", aggregated.AvgDimensionScores[dim]})
	}
	for _, score := range scores {
		if !isFinite(score.value) {
			return fmt.Errorf("%w: %s of %d verdicts is not a finite number (%s); the scores are too large to combine",
				ErrInvalidVerdict, score.name, verdictCount, formatNumber(score.value))
		}
	}
	return nil
}

// formatNumber prints a score in an error the way judgeweight.Validate
// prints a weight: the shortest decimal that reads back as the same number,
// and NaN, +Inf and -Inf by name.
func formatNumber(value float64) string {
	return strconv.FormatFloat(value, 'g', -1, 64)
}

// scoreSeeds returns the values that every strategy starts its minimum and
// its maximum from: +Inf and -Inf, which the first verdict replaces. Each
// strategy runs on at least one verdict (Aggregate returns before it for an
// empty set), and checkFiniteScores would refuse a seed that was left.
func scoreSeeds() (minScore, maxScore float64) {
	return math.Inf(1), math.Inf(-1)
}

// isFinite reports whether value is neither NaN nor an infinity.
func isFinite(value float64) bool {
	return !math.IsNaN(value) && !math.IsInf(value, 0)
}

// weightedAverage aggregates using weighted average of scores.
//
// Each verdict counts with the Weight() of the judge that has its JudgeId,
// and with 1 when no judge in judges has that id. A weight of 0 is allowed
// for a judge: its verdict is in the pass rate, the minimum, the maximum and
// the dimension averages, and counts for nothing in the weighted average.
// (A judge built from a JudgeConfig never has weight 0; the constructors
// read a config weight of 0 as 1.)
//
// It returns an error that wraps judgeweight.ErrInvalid when a judge's weight is
// not a finite number of 0 or more, also for a judge that returned no
// verdict, and when every verdict has weight 0, which leaves no divisor.
func (a *Aggregator) weightedAverage(verdicts []*loomv1.JudgeResult, judges []Judge) (*loomv1.AggregatedJudgeMetrics, error) {
	totalWeight := 0.0
	weightedSum := 0.0
	passCount := 0
	totalExecutionTime := int64(0)
	totalCost := 0.0

	// Calculate min/max scores. The seeds are the infinities, so the first
	// verdict replaces both: a score outside 0-100, which only a Judge
	// written in Go can return, is then reported as it is. Seeds of 100 and
	// 0 gave a minimum of 100 for scores 120 and 110. Aggregate calls this
	// with at least one verdict.
	minScore, maxScore := scoreSeeds()

	// Aggregate dimension scores
	dimensionScoresSum := make(map[string]float64)
	dimensionCounts := make(map[string]int)

	// Build judge weight map. Registry.Register checked each weight once;
	// Weight() is a method and can return another value now.
	judgeWeights := make(map[string]float64, len(judges))
	for _, judge := range judges {
		if judge == nil {
			continue
		}
		weight := judge.Weight()
		if err := judgeweight.Validate(judgeweight.Label(judge.Name(), judge.ID()), weight); err != nil {
			return nil, err
		}
		judgeWeights[judge.ID()] = weight
	}

	// The weight of each verdict, and the largest of them.
	weights := make([]float64, len(verdicts))
	largestWeight := 0.0
	for i, verdict := range verdicts {
		weights[i] = 1.0
		if w, ok := judgeWeights[verdict.JudgeId]; ok {
			weights[i] = w
		}
		largestWeight = math.Max(largestWeight, weights[i])
	}
	if largestWeight == 0 {
		labels := make([]string, 0, len(verdicts))
		for _, verdict := range verdicts {
			labels = append(labels, strconv.Quote(judgeweight.Label(verdict.JudgeName, verdict.JudgeId)))
		}
		return nil, fmt.Errorf("%w: every judge that returned a verdict has weight 0 (%s), so the weighted average has no divisor; at least one of them must have a weight above 0",
			judgeweight.ErrInvalid, strings.Join(labels, ", "))
	}

	// Scale the weights by a power of two that brings the largest into
	// [0.5, 1). Scaling by a power of two is exact, so for weights in the
	// usual range the average is the same float64 as with the unscaled
	// weights. At the ends of the range it keeps the sums finite: two
	// weights near the largest float64 no longer add up to +Inf, and a
	// weight near the smallest float64 times a score below 1 no longer
	// rounds to 0.
	_, exponent := math.Frexp(largestWeight)

	for i, verdict := range verdicts {
		weight := math.Ldexp(weights[i], -exponent)

		totalWeight += weight
		weightedSum += verdict.OverallScore * weight

		if verdict.Verdict == "PASS" {
			passCount++
		}

		if verdict.OverallScore < minScore {
			minScore = verdict.OverallScore
		}
		if verdict.OverallScore > maxScore {
			maxScore = verdict.OverallScore
		}

		totalExecutionTime += verdict.ExecutionTimeMs
		totalCost += verdict.CostUsd

		// Aggregate dimension scores
		for dim, score := range verdict.DimensionScores {
			dimensionScoresSum[dim] += score
			dimensionCounts[dim]++
		}
	}

	// totalWeight is at least 0.5: the largest scaled weight.
	weightedAvg := weightedSum / totalWeight
	passRate := float64(passCount) / float64(len(verdicts))

	// Calculate standard deviation
	varianceSum := 0.0
	for _, verdict := range verdicts {
		diff := verdict.OverallScore - weightedAvg
		varianceSum += diff * diff
	}
	stddev := 0.0
	if len(verdicts) > 1 {
		stddev = math.Sqrt(varianceSum / float64(len(verdicts)))
	}

	// Calculate average dimension scores
	avgDimensionScores := make(map[string]float64)
	for dim, sum := range dimensionScoresSum {
		avgDimensionScores[dim] = sum / float64(dimensionCounts[dim])
	}

	return &loomv1.AggregatedJudgeMetrics{
		WeightedAverageScore: weightedAvg,
		MinScore:             minScore,
		MaxScore:             maxScore,
		ScoreStddev:          stddev,
		PassRate:             passRate,
		Strategy:             loomv1.AggregationStrategy_AGGREGATION_STRATEGY_WEIGHTED_AVERAGE,
		TotalExecutionTimeMs: totalExecutionTime,
		TotalCostUsd:         totalCost,
		AvgDimensionScores:   avgDimensionScores,
	}, nil
}

// allMustPass requires all judges to pass.
func (a *Aggregator) allMustPass(verdicts []*loomv1.JudgeResult) *loomv1.AggregatedJudgeMetrics {
	passCount := 0
	avgScore := 0.0
	minScore, maxScore := scoreSeeds()
	totalExecutionTime := int64(0)
	totalCost := 0.0

	for _, verdict := range verdicts {
		if verdict.Verdict == "PASS" {
			passCount++
		}

		avgScore += verdict.OverallScore

		if verdict.OverallScore < minScore {
			minScore = verdict.OverallScore
		}
		if verdict.OverallScore > maxScore {
			maxScore = verdict.OverallScore
		}

		totalExecutionTime += verdict.ExecutionTimeMs
		totalCost += verdict.CostUsd
	}

	avgScore /= float64(len(verdicts))
	passRate := float64(passCount) / float64(len(verdicts))

	return &loomv1.AggregatedJudgeMetrics{
		WeightedAverageScore: avgScore,
		MinScore:             minScore,
		MaxScore:             maxScore,
		PassRate:             passRate,
		Strategy:             loomv1.AggregationStrategy_AGGREGATION_STRATEGY_ALL_MUST_PASS,
		TotalExecutionTimeMs: totalExecutionTime,
		TotalCostUsd:         totalCost,
	}
}

// majorityPass requires >50% of judges to pass.
func (a *Aggregator) majorityPass(verdicts []*loomv1.JudgeResult) *loomv1.AggregatedJudgeMetrics {
	passCount := 0
	avgScore := 0.0
	minScore, maxScore := scoreSeeds()
	totalExecutionTime := int64(0)
	totalCost := 0.0

	for _, verdict := range verdicts {
		if verdict.Verdict == "PASS" {
			passCount++
		}

		avgScore += verdict.OverallScore

		if verdict.OverallScore < minScore {
			minScore = verdict.OverallScore
		}
		if verdict.OverallScore > maxScore {
			maxScore = verdict.OverallScore
		}

		totalExecutionTime += verdict.ExecutionTimeMs
		totalCost += verdict.CostUsd
	}

	avgScore /= float64(len(verdicts))
	passRate := float64(passCount) / float64(len(verdicts))

	return &loomv1.AggregatedJudgeMetrics{
		WeightedAverageScore: avgScore,
		MinScore:             minScore,
		MaxScore:             maxScore,
		PassRate:             passRate,
		Strategy:             loomv1.AggregationStrategy_AGGREGATION_STRATEGY_MAJORITY_PASS,
		TotalExecutionTimeMs: totalExecutionTime,
		TotalCostUsd:         totalCost,
	}
}

// anyPass requires at least one judge to pass.
func (a *Aggregator) anyPass(verdicts []*loomv1.JudgeResult) *loomv1.AggregatedJudgeMetrics {
	passCount := 0
	avgScore := 0.0
	minScore, maxScore := scoreSeeds()
	totalExecutionTime := int64(0)
	totalCost := 0.0

	for _, verdict := range verdicts {
		if verdict.Verdict == "PASS" {
			passCount++
		}

		avgScore += verdict.OverallScore

		if verdict.OverallScore < minScore {
			minScore = verdict.OverallScore
		}
		if verdict.OverallScore > maxScore {
			maxScore = verdict.OverallScore
		}

		totalExecutionTime += verdict.ExecutionTimeMs
		totalCost += verdict.CostUsd
	}

	avgScore /= float64(len(verdicts))
	passRate := float64(passCount) / float64(len(verdicts))

	return &loomv1.AggregatedJudgeMetrics{
		WeightedAverageScore: avgScore,
		MinScore:             minScore,
		MaxScore:             maxScore,
		PassRate:             passRate,
		Strategy:             loomv1.AggregationStrategy_AGGREGATION_STRATEGY_ANY_PASS,
		TotalExecutionTimeMs: totalExecutionTime,
		TotalCostUsd:         totalCost,
	}
}

// minScore uses the minimum score across all judges.
func (a *Aggregator) minScore(verdicts []*loomv1.JudgeResult, strategy loomv1.AggregationStrategy) *loomv1.AggregatedJudgeMetrics {
	passCount := 0
	minScore, maxScore := scoreSeeds()
	totalExecutionTime := int64(0)
	totalCost := 0.0

	for _, verdict := range verdicts {
		if verdict.Verdict == "PASS" {
			passCount++
		}

		if verdict.OverallScore < minScore {
			minScore = verdict.OverallScore
		}
		if verdict.OverallScore > maxScore {
			maxScore = verdict.OverallScore
		}

		totalExecutionTime += verdict.ExecutionTimeMs
		totalCost += verdict.CostUsd
	}

	passRate := float64(passCount) / float64(len(verdicts))

	return &loomv1.AggregatedJudgeMetrics{
		WeightedAverageScore: minScore, // Use min score as final score
		MinScore:             minScore,
		MaxScore:             maxScore,
		PassRate:             passRate,
		Strategy:             strategy,
		TotalExecutionTimeMs: totalExecutionTime,
		TotalCostUsd:         totalCost,
	}
}

// maxScore uses the maximum score across all judges.
func (a *Aggregator) maxScore(verdicts []*loomv1.JudgeResult, strategy loomv1.AggregationStrategy) *loomv1.AggregatedJudgeMetrics {
	passCount := 0
	minScore, maxScore := scoreSeeds()
	totalExecutionTime := int64(0)
	totalCost := 0.0

	for _, verdict := range verdicts {
		if verdict.Verdict == "PASS" {
			passCount++
		}

		if verdict.OverallScore < minScore {
			minScore = verdict.OverallScore
		}
		if verdict.OverallScore > maxScore {
			maxScore = verdict.OverallScore
		}

		totalExecutionTime += verdict.ExecutionTimeMs
		totalCost += verdict.CostUsd
	}

	passRate := float64(passCount) / float64(len(verdicts))

	return &loomv1.AggregatedJudgeMetrics{
		WeightedAverageScore: maxScore, // Use max score as final score
		MinScore:             minScore,
		MaxScore:             maxScore,
		PassRate:             passRate,
		Strategy:             strategy,
		TotalExecutionTimeMs: totalExecutionTime,
		TotalCostUsd:         totalCost,
	}
}

// ComputeFinalVerdict determines the final pass/fail verdict based on aggregated metrics.
func (a *Aggregator) ComputeFinalVerdict(
	aggregated *loomv1.AggregatedJudgeMetrics,
	verdicts []*loomv1.JudgeResult,
) string {
	switch aggregated.Strategy {
	case loomv1.AggregationStrategy_AGGREGATION_STRATEGY_WEIGHTED_AVERAGE:
		if aggregated.WeightedAverageScore >= 80 {
			return "PASS"
		} else if aggregated.WeightedAverageScore >= 60 {
			return "PARTIAL"
		}
		return "FAIL"

	case loomv1.AggregationStrategy_AGGREGATION_STRATEGY_ALL_MUST_PASS:
		// All judges must pass
		if aggregated.PassRate >= 1.0 {
			return "PASS"
		}
		return "FAIL"

	case loomv1.AggregationStrategy_AGGREGATION_STRATEGY_MAJORITY_PASS:
		// >50% must pass
		if aggregated.PassRate > 0.5 {
			return "PASS"
		} else if aggregated.PassRate >= 0.3 {
			return "PARTIAL"
		}
		return "FAIL"

	case loomv1.AggregationStrategy_AGGREGATION_STRATEGY_ANY_PASS:
		// At least one judge passes
		if aggregated.PassRate > 0 {
			return "PASS"
		}
		return "FAIL"

	case loomv1.AggregationStrategy_AGGREGATION_STRATEGY_MIN_SCORE:
		if aggregated.MinScore >= 80 {
			return "PASS"
		} else if aggregated.MinScore >= 60 {
			return "PARTIAL"
		}
		return "FAIL"

	case loomv1.AggregationStrategy_AGGREGATION_STRATEGY_MAX_SCORE:
		if aggregated.MaxScore >= 80 {
			return "PASS"
		} else if aggregated.MaxScore >= 60 {
			return "PARTIAL"
		}
		return "FAIL"

	default:
		return "PARTIAL"
	}
}

// FormatJudgeFailures formats failure reasons from judge verdicts.
func FormatJudgeFailures(verdicts []*loomv1.JudgeResult) string {
	failures := make([]string, 0)
	for _, verdict := range verdicts {
		if verdict.Verdict != "PASS" {
			failure := fmt.Sprintf("%s: %s (score: %.1f)",
				verdict.JudgeName,
				verdict.Reasoning,
				verdict.OverallScore,
			)
			failures = append(failures, failure)
		}
	}

	if len(failures) == 0 {
		return "All judges passed"
	}

	result := fmt.Sprintf("%d judge(s) failed: ", len(failures))
	for i, f := range failures {
		if i > 0 {
			result += "; "
		}
		result += f
	}

	return result
}
