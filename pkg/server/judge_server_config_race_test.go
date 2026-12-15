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

package server

import (
	"context"
	"fmt"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"google.golang.org/protobuf/proto"
)

// TestJudgeServer_ConcurrentEvaluationsLeaveTheRegisteredConfigAlone is the
// regression test for a data race between evaluations. RegisterJudge stores
// the request's JudgeConfig, and every evaluation builds a judge from that
// stored pointer. The judge constructors wrote their defaults (weight 1,
// minimum passing score 80, criticality) into the config they were given,
// so two evaluations of a judge that was registered without those fields
// wrote and read the same memory with no lock.
//
// Two checks, and each fails without the fix:
//   - run with -race, the concurrent evaluations must not report a race;
//   - with or without -race, the stored config must be what was registered.
func TestJudgeServer_ConcurrentEvaluationsLeaveTheRegisteredConfigAlone(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		// config returns a judge config with no weight, no minimum passing
		// score and no criticality: the fields a constructor defaults.
		config func(id string) *loomv1.JudgeConfig
	}{
		{
			name: "LLM judge",
			config: func(id string) *loomv1.JudgeConfig {
				return &loomv1.JudgeConfig{Id: id, Name: id, Criteria: "accuracy"}
			},
		},
		{
			name: "decision judge screened by an LLM judge",
			config: func(id string) *loomv1.JudgeConfig {
				return &loomv1.JudgeConfig{
					Id: id, Name: id, Criteria: "accuracy",
					Type:     loomv1.JudgeType_JUDGE_TYPE_DECISION,
					Decision: &loomv1.DecisionConfig{Provider: "mock"},
				}
			},
		},
	}

	// Enough rounds and callers that the race detector sees the unlocked
	// write of the first evaluation beside the reads of the others. Each
	// round uses a new judge: only its first evaluation wrote the defaults.
	const (
		rounds  = 20
		callers = 8
	)

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			s := newTestJudgeServer()
			ctx := context.Background()

			for round := 0; round < rounds; round++ {
				id := fmt.Sprintf("judge-%d", round)
				registered := tt.config(id)
				want := proto.Clone(registered).(*loomv1.JudgeConfig)
				_, err := s.RegisterJudge(ctx, &loomv1.RegisterJudgeRequest{Config: registered})
				require.NoError(t, err, "the judge must be registered")

				start := make(chan struct{})
				errs := make(chan error, callers)
				var wg sync.WaitGroup
				for caller := 0; caller < callers; caller++ {
					wg.Add(1)
					go func() {
						defer wg.Done()
						<-start
						_, err := s.EvaluateWithJudges(ctx, &loomv1.EvaluateRequest{
							JudgeIds:    []string{id},
							Aggregation: loomv1.AggregationStrategy_AGGREGATION_STRATEGY_WEIGHTED_AVERAGE,
							Context:     &loomv1.EvaluationContext{Prompt: "find duplicates", Response: "use a map"},
						})
						errs <- err
					}()
				}
				close(start)
				wg.Wait()
				close(errs)
				for err := range errs {
					require.NoError(t, err, "every concurrent evaluation must succeed")
				}

				stored, err := s.GetJudgeConfig(id)
				require.NoError(t, err, "the judge must still be registered")
				assert.True(t, proto.Equal(want, stored),
					"an evaluation must not write into the registered config\nregistered: %v\nstored:     %v", want, stored)
			}
		})
	}
}
