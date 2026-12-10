// Copyright © 2026 Teradata Corporation - All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package evals

import (
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/evals/judgeweight"
	"gopkg.in/yaml.v3"
)

// suiteWithJudges returns an eval suite YAML whose multi_judge block holds
// the given judge entries, one per line pair.
func suiteWithJudges(judgeLines ...string) string {
	return `apiVersion: loom/v1
kind: EvalSuite
metadata:
  name: weights
spec:
  agent_id: test_agent
  test_cases:
    - name: test1
      input: "test input"
  multi_judge:
    aggregation: AGGREGATION_STRATEGY_WEIGHTED_AVERAGE
    judges:
` + strings.Join(judgeLines, "")
}

// judgeEntry is one judge of a suite; an empty weight leaves the key out.
func judgeEntry(name, weight string) string {
	entry := "      - name: " + name + "\n        criteria: \"is it right\"\n"
	if weight != "" {
		entry += "        weight: " + weight + "\n"
	}
	return entry
}

// TestLoadEvalSuite_JudgeWeights checks the weight rule where a suite file
// is loaded: a weight that is not a finite number of 0 or more stops the
// load with an error that names the judge and the value. Nothing is clamped.
func TestLoadEvalSuite_JudgeWeights(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		yaml string
		// wantErr holds the fragments the refusal must contain; nil means the
		// suite must load.
		wantErr []string
		// wantWeights are the weights the loaded suite carries, in order.
		wantWeights []float64
	}{
		{
			name:    "NaN",
			yaml:    suiteWithJudges(judgeEntry("quality", "1"), judgeEntry("safety", ".nan")),
			wantErr: []string{"multi_judge.judges[1]", `"safety"`, "NaN given"},
		},
		{
			name:    "positive infinity",
			yaml:    suiteWithJudges(judgeEntry("quality", ".inf")),
			wantErr: []string{"multi_judge.judges[0]", `"quality"`, "+Inf given"},
		},
		{
			name:    "negative infinity",
			yaml:    suiteWithJudges(judgeEntry("quality", "1"), judgeEntry("safety", "-.inf")),
			wantErr: []string{"multi_judge.judges[1]", `"safety"`, "-Inf given"},
		},
		{
			name:    "negative",
			yaml:    suiteWithJudges(judgeEntry("quality", "1"), judgeEntry("safety", "-0.5")),
			wantErr: []string{"multi_judge.judges[1]", `"safety"`, "-0.5 given"},
		},
		{
			// 1 and -1 sum to zero; before the rule the score was +Inf or NaN.
			name:    "a mix that sums to zero",
			yaml:    suiteWithJudges(judgeEntry("quality", "1"), judgeEntry("safety", "-1")),
			wantErr: []string{"multi_judge.judges[1]", `"safety"`, "-1 given"},
		},
		{
			// 0 is "no weight": the constructors read it as the default, 1.
			name:        "all zero",
			yaml:        suiteWithJudges(judgeEntry("quality", "0"), judgeEntry("safety", "0.0")),
			wantWeights: []float64{0, 0},
		},
		{
			name:        "no weight key",
			yaml:        suiteWithJudges(judgeEntry("quality", ""), judgeEntry("safety", "")),
			wantWeights: []float64{0, 0},
		},
		{
			name:        "valid",
			yaml:        suiteWithJudges(judgeEntry("quality", "2"), judgeEntry("safety", "0.5"), judgeEntry("cost", "1e3")),
			wantWeights: []float64{2, 0.5, 1000},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			suiteFile := filepath.Join(t.TempDir(), "eval.yaml")
			require.NoError(t, os.WriteFile(suiteFile, []byte(tt.yaml), 0o600), "the suite file must be written")

			suite, err := LoadEvalSuite(suiteFile)

			if tt.wantErr != nil {
				require.Error(t, err, "a suite with this weight must not load")
				require.ErrorIs(t, err, judgeweight.ErrInvalid, "the refusal must wrap judgeweight.ErrInvalid")
				for _, fragment := range tt.wantErr {
					assert.Contains(t, err.Error(), fragment, "the refusal must name the judge, its place and the value")
				}
				assert.Contains(t, err.Error(), "a finite number that is 0 or greater", "the refusal must say what is allowed")
				assert.Nil(t, suite, "a refused suite must not be returned")
				return
			}

			require.NoError(t, err, "a suite with these weights must load")
			require.NotNil(t, suite.GetSpec().GetMultiJudge(), "the multi-judge block must be loaded")
			got := make([]float64, 0, len(tt.wantWeights))
			for _, judge := range suite.Spec.MultiJudge.Judges {
				got = append(got, judge.Weight)
			}
			assert.Equal(t, tt.wantWeights, got, "the loader passes an accepted weight through as written")
		})
	}
}

// TestValidateEvalSuite_JudgeWeights checks the same rule on a suite that
// was built in Go and never went through the YAML loader.
func TestValidateEvalSuite_JudgeWeights(t *testing.T) {
	t.Parallel()

	suiteWithWeights := func(weights ...float64) *loomv1.EvalSuite {
		suite := &loomv1.EvalSuite{
			Metadata: &loomv1.EvalMetadata{Name: "weights"},
			Spec: &loomv1.EvalSpec{
				AgentId:    "test_agent",
				TestCases:  []*loomv1.TestCase{{Name: "test1", Input: "test input"}},
				MultiJudge: &loomv1.MultiJudgeConfig{},
			},
		}
		for i, weight := range weights {
			name := []string{"quality", "safety", "cost"}[i]
			suite.Spec.MultiJudge.Judges = append(suite.Spec.MultiJudge.Judges,
				&loomv1.JudgeConfig{Id: name, Name: name, Weight: weight})
		}
		return suite
	}

	tests := []struct {
		name    string
		weights []float64
		wantErr []string
	}{
		{name: "NaN", weights: []float64{1, math.NaN()}, wantErr: []string{"multi_judge.judges[1]", `"safety"`, "NaN given"}},
		{name: "positive infinity", weights: []float64{math.Inf(1)}, wantErr: []string{"multi_judge.judges[0]", `"quality"`, "+Inf given"}},
		{name: "negative infinity", weights: []float64{1, 1, math.Inf(-1)}, wantErr: []string{"multi_judge.judges[2]", `"cost"`, "-Inf given"}},
		{name: "negative", weights: []float64{-0.5}, wantErr: []string{"multi_judge.judges[0]", `"quality"`, "-0.5 given"}},
		{name: "a mix that sums to zero", weights: []float64{1, -1}, wantErr: []string{"multi_judge.judges[1]", `"safety"`, "-1 given"}},
		{name: "all zero", weights: []float64{0, 0}},
		{name: "valid", weights: []float64{2, 0.5, 1000}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := ValidateEvalSuite(suiteWithWeights(tt.weights...))

			if tt.wantErr == nil {
				require.NoError(t, err, "a suite with these weights must be valid")
				return
			}
			require.Error(t, err, "a suite with this weight must be refused")
			require.ErrorIs(t, err, judgeweight.ErrInvalid, "the refusal must wrap judgeweight.ErrInvalid")
			for _, fragment := range tt.wantErr {
				assert.Contains(t, err.Error(), fragment, "the refusal must name the judge, its place and the value")
			}
		})
	}

	t.Run("a suite with no multi-judge block is valid", func(t *testing.T) {
		t.Parallel()
		suite := suiteWithWeights()
		suite.Spec.MultiJudge = nil
		require.NoError(t, ValidateEvalSuite(suite), "the weight check must not need a multi-judge block")
	})
}

// FuzzEvalSuiteJudgeWeight feeds arbitrary text as the weight of a judge in
// a suite file. Whatever the text, a suite that passes the loader's
// validation carries only weights that are finite and not negative. The
// text reaches the loader from a file a user wrote.
func FuzzEvalSuiteJudgeWeight(f *testing.F) {
	for _, seed := range []string{
		"1", "0", "-0", "2.5", "1e3", "-1", "-0.5", ".nan", ".NaN", ".inf", "-.inf", "+.inf", ".Inf",
		"1e309", "-1e309", "0x10", "0o7", "1_000", "~", "null", "\"1\"", "true", "[1]", "{a: 1}", "",
		"!!float .nan", "!!float 1", "&a 1", "1 # one", "4.9e-324", "1.7976931348623157e308",
	} {
		f.Add(seed)
	}

	f.Fuzz(func(t *testing.T, weightText string) {
		if strings.ContainsAny(weightText, "\n\r") {
			// A line break would end the weight value and start other keys;
			// this target is about the weight scalar.
			t.Skip()
		}
		doc := suiteWithJudges(judgeEntry("quality", "1"), judgeEntry("safety", weightText))

		var parsed EvalSuiteYAML
		if err := yaml.Unmarshal([]byte(doc), &parsed); err != nil {
			return // not a suite; the loader refuses it before validation
		}
		if err := validateEvalSuiteYAML(&parsed); err != nil {
			return // refused, which is always allowed
		}
		suite := yamlToProtoEvalSuite(&parsed)
		for _, judge := range suite.GetSpec().GetMultiJudge().GetJudges() {
			weight := judge.GetWeight()
			if math.IsNaN(weight) || math.IsInf(weight, 0) || weight < 0 {
				t.Fatalf("weight text %q loaded as %v for judge %q; the loader must refuse it", weightText, weight, judge.GetName())
			}
		}
	})
}
