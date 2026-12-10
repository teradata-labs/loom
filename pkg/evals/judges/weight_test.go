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

package judges

import (
	"math"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/agent"
	decisionmock "github.com/teradata-labs/loom/pkg/decision/mock"
	"github.com/teradata-labs/loom/pkg/evals/judgeweight"
	"google.golang.org/protobuf/proto"
)

// weightCase is one weight and what the rule (judgeweight.Validate, tested
// in its own package) says about it. The table drives every constructor, so
// a constructor cannot accept a weight that the rule refuses.
type weightCase struct {
	name   string
	weight float64
	// valid is whether the rule accepts the weight.
	valid bool
	// shown is how the refusal must print the value.
	shown string
	// effective is the weight a judge built from an accepted value reports.
	effective float64
}

func weightCases() []weightCase {
	return []weightCase{
		{name: "NaN", weight: math.NaN(), shown: "NaN"},
		{name: "positive infinity", weight: math.Inf(1), shown: "+Inf"},
		{name: "negative infinity", weight: math.Inf(-1), shown: "-Inf"},
		{name: "negative", weight: -0.5, shown: "-0.5"},
		{name: "smallest negative", weight: -math.SmallestNonzeroFloat64, shown: "-5e-324"},
		{name: "zero means the default", weight: 0, valid: true, effective: 1},
		{name: "negative zero is zero", weight: math.Copysign(0, -1), valid: true, effective: 1},
		{name: "smallest positive", weight: math.SmallestNonzeroFloat64, valid: true, effective: math.SmallestNonzeroFloat64},
		{name: "fraction", weight: 0.25, valid: true, effective: 0.25},
		{name: "one", weight: 1, valid: true, effective: 1},
		{name: "above one", weight: 2.5, valid: true, effective: 2.5},
		{name: "largest finite", weight: math.MaxFloat64, valid: true, effective: math.MaxFloat64},
	}
}

// requireWeightRefusal checks one refusal: the sentinel, the judge, the
// value and the rule are all in the error.
func requireWeightRefusal(t *testing.T, err error, judge, shown string) {
	t.Helper()
	require.Error(t, err, "the weight must be refused")
	require.ErrorIs(t, err, judgeweight.ErrInvalid, "a weight refusal must wrap judgeweight.ErrInvalid")
	assert.Contains(t, err.Error(), `"`+judge+`"`, "the error must name the judge")
	assert.Contains(t, err.Error(), shown+" given", "the error must show the value")
	assert.Contains(t, err.Error(), "a finite number that is 0 or greater", "the error must say what is allowed")
	assert.Contains(t, err.Error(), "means the default, 1", "the error must say what 0 means")
}

// TestJudgeConstructors_Weight builds a judge through every constructor with
// every weight of the table. A refused weight must stop construction; an
// accepted weight must be the one the judge reports, with 0 read as 1.
func TestJudgeConstructors_Weight(t *testing.T) {
	t.Parallel()

	constructors := []struct {
		name  string
		build func(config *loomv1.JudgeConfig) (Judge, error)
		// decision marks the constructors that need a JUDGE_TYPE_DECISION config.
		decision bool
	}{
		{
			name: "NewLLMJudge",
			build: func(config *loomv1.JudgeConfig) (Judge, error) {
				return NewLLMJudge(&llmConfigTestProvider{name: "p", model: "m"}, config, nil)
			},
		},
		{
			name: "NewAgentJudge",
			build: func(config *loomv1.JudgeConfig) (Judge, error) {
				// The constructor only stores the agent.
				return NewAgentJudge(new(agent.Agent), config, nil)
			},
		},
		{
			name: "NewDecisionJudge",
			build: func(config *loomv1.JudgeConfig) (Judge, error) {
				return NewDecisionJudge(decisionmock.New(), config, nil)
			},
			decision: true,
		},
		{
			name: "NewDecisionJudgeFromConfig",
			build: func(config *loomv1.JudgeConfig) (Judge, error) {
				return NewDecisionJudgeFromConfig(config, nil, nil)
			},
			decision: true,
		},
		{
			name: "NewJudgeFromConfig with an LLM judge",
			build: func(config *loomv1.JudgeConfig) (Judge, error) {
				return NewJudgeFromConfig(&llmConfigTestProvider{name: "p", model: "m"}, config, nil)
			},
		},
		{
			name: "NewJudgeFromConfig with a decision judge",
			build: func(config *loomv1.JudgeConfig) (Judge, error) {
				return NewJudgeFromConfig(nil, config, nil)
			},
			decision: true,
		},
		{
			name: "NewJudgeFromConfig with a screened judge",
			build: func(config *loomv1.JudgeConfig) (Judge, error) {
				return NewJudgeFromConfig(&llmConfigTestProvider{name: "p", model: "m"}, config, nil)
			},
			decision: true,
		},
	}

	for _, c := range constructors {
		for _, tc := range weightCases() {
			t.Run(c.name+"/"+tc.name, func(t *testing.T) {
				t.Parallel()
				config := &loomv1.JudgeConfig{Id: "weight-judge-id", Name: "weight-judge", Weight: tc.weight}
				if c.decision {
					config.Type = loomv1.JudgeType_JUDGE_TYPE_DECISION
					config.Decision = &loomv1.DecisionConfig{Provider: "mock"}
				}

				judge, err := c.build(config)

				if !tc.valid {
					requireWeightRefusal(t, err, "weight-judge", tc.shown)
					assert.Nil(t, judge, "a refused weight must not produce a judge")
					return
				}
				require.NoError(t, err, "an accepted weight must build a judge")
				require.NotNil(t, judge, "an accepted weight must build a judge")
				// Exact: the weight is stored, not computed.
				assert.Equal(t, tc.effective, judge.Weight(),
					"the judge must report the weight it was given, with 0 read as 1")
			})
		}
	}
}

// TestJudgeConstructors_WeightRefusalNamesTheIDWithoutAName covers the two
// constructors that accept a config with no name: the refusal names the id.
func TestJudgeConstructors_WeightRefusalNamesTheIDWithoutAName(t *testing.T) {
	t.Parallel()

	t.Run("NewAgentJudge", func(t *testing.T) {
		t.Parallel()
		judge, err := NewAgentJudge(new(agent.Agent), &loomv1.JudgeConfig{Id: "agent-judge-7", Weight: -1}, nil)
		requireWeightRefusal(t, err, "agent-judge-7", "-1")
		assert.Nil(t, judge, "a refused weight must not produce a judge")
	})

	t.Run("NewDecisionJudge", func(t *testing.T) {
		t.Parallel()
		judge, err := NewDecisionJudge(decisionmock.New(), &loomv1.JudgeConfig{Id: "decision-judge-7", Weight: math.NaN()}, nil)
		requireWeightRefusal(t, err, "decision-judge-7", "NaN")
		assert.Nil(t, judge, "a refused weight must not produce a judge")
	})
}

// constructorCase is one way to build a judge from a JudgeConfig.
type constructorCase struct {
	name  string
	build func(config *loomv1.JudgeConfig) (Judge, error)
	// decision marks the constructors that need a JUDGE_TYPE_DECISION config.
	decision bool
	// criticality is the default the constructor gives a config without one.
	criticality loomv1.JudgeCriticality
}

func constructorCases() []constructorCase {
	critical := loomv1.JudgeCriticality_JUDGE_CRITICALITY_CRITICAL
	return []constructorCase{
		{name: "NewLLMJudge", criticality: critical,
			build: func(config *loomv1.JudgeConfig) (Judge, error) {
				return NewLLMJudge(&llmConfigTestProvider{name: "p", model: "m"}, config, nil)
			}},
		{name: "NewAgentJudge", criticality: loomv1.JudgeCriticality_JUDGE_CRITICALITY_NON_CRITICAL,
			build: func(config *loomv1.JudgeConfig) (Judge, error) {
				return NewAgentJudge(new(agent.Agent), config, nil)
			}},
		{name: "NewDecisionJudge", criticality: critical, decision: true,
			build: func(config *loomv1.JudgeConfig) (Judge, error) {
				return NewDecisionJudge(decisionmock.New(), config, nil)
			}},
		{name: "NewDecisionJudgeFromConfig", criticality: critical, decision: true,
			build: func(config *loomv1.JudgeConfig) (Judge, error) {
				return NewDecisionJudgeFromConfig(config, nil, nil)
			}},
		{name: "NewJudgeFromConfig with an LLM judge", criticality: critical,
			build: func(config *loomv1.JudgeConfig) (Judge, error) {
				return NewJudgeFromConfig(&llmConfigTestProvider{name: "p", model: "m"}, config, nil)
			}},
		{name: "NewJudgeFromConfig with a decision judge", criticality: critical, decision: true,
			build: func(config *loomv1.JudgeConfig) (Judge, error) {
				return NewJudgeFromConfig(nil, config, nil)
			}},
		{name: "NewJudgeFromConfig with a screened judge", criticality: critical, decision: true,
			build: func(config *loomv1.JudgeConfig) (Judge, error) {
				return NewJudgeFromConfig(&llmConfigTestProvider{name: "p", model: "m"}, config, nil)
			}},
	}
}

// bareConfig is a judge config with none of the fields a constructor
// defaults: no weight, no minimum passing score, no criticality.
func bareConfig(decision bool) *loomv1.JudgeConfig {
	config := &loomv1.JudgeConfig{Id: "bare-judge-id", Name: "bare-judge", Criteria: "is it right"}
	if decision {
		config.Type = loomv1.JudgeType_JUDGE_TYPE_DECISION
		config.Decision = &loomv1.DecisionConfig{Provider: "mock"}
	}
	return config
}

// TestJudgeConstructors_DoNotChangeTheCallersConfig pins that a constructor
// applies its defaults to its own copy of the config. The constructors used
// to write the defaults into the config they were given. A caller that
// builds judges from one stored config on several goroutines (the judge
// service builds one for each evaluation) then had a data race on it.
func TestJudgeConstructors_DoNotChangeTheCallersConfig(t *testing.T) {
	t.Parallel()

	for _, c := range constructorCases() {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			config := bareConfig(c.decision)
			before := proto.Clone(config).(*loomv1.JudgeConfig)

			judge, err := c.build(config)

			require.NoError(t, err, "a config with no weight must build a judge")
			assert.True(t, proto.Equal(before, config),
				"the constructor must not write into the caller's config\nbefore: %v\nafter:  %v", before, config)

			// The defaults are on the judge.
			assert.Equal(t, 1.0, judge.Weight(), "the judge must have the default weight")
			assert.Equal(t, c.criticality, judge.Criticality(), "the judge must have the default criticality")
			require.NotNil(t, judge.Config(), "the judge must expose its config")
			assert.Equal(t, int32(80), judge.Config().GetMinPassingScore(), "the judge's config must have the default minimum passing score")
			assert.Equal(t, 1.0, judge.Config().GetWeight(), "the judge's config must have the default weight")
			assert.NotSame(t, config, judge.Config(), "the judge must hold its own copy of the config")
		})
	}
}

// TestJudgeConstructors_ConcurrentUseOfOneConfig builds judges from one
// config on several goroutines. Run with -race it fails when a constructor
// writes into the config it was given.
func TestJudgeConstructors_ConcurrentUseOfOneConfig(t *testing.T) {
	t.Parallel()

	const builders = 8
	for _, c := range constructorCases() {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			config := bareConfig(c.decision)

			start := make(chan struct{})
			errs := make(chan error, builders)
			var wg sync.WaitGroup
			for i := 0; i < builders; i++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					<-start
					_, err := c.build(config)
					errs <- err
				}()
			}
			close(start)
			wg.Wait()
			close(errs)
			for err := range errs {
				require.NoError(t, err, "every concurrent construction must succeed")
			}
		})
	}
}
