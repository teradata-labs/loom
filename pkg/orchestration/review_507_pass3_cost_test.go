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
package orchestration

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
)

// --- sinceResume keeps the calls of a delta with no cost --------------------

// The cost of a step taken up again is what it spent since the resume. A
// delta with LLM calls but no cost or tokens (a free or unpriced model) is
// kept; before, it was dropped with its calls.
func TestSinceResumeKeepsTheCallsOfADeltaWithNoCost(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name          string
		whole, before *loomv1.AgentExecutionCost
		want          *loomv1.AgentExecutionCost
	}{
		{name: "calls only", whole: &loomv1.AgentExecutionCost{LlmCalls: 3}, before: &loomv1.AgentExecutionCost{LlmCalls: 1},
			want: &loomv1.AgentExecutionCost{LlmCalls: 2}},
		{name: "cost and calls", whole: &loomv1.AgentExecutionCost{CostUsd: 0.5, TotalTokens: 30, LlmCalls: 2}, before: &loomv1.AgentExecutionCost{CostUsd: 0.2, TotalTokens: 10, LlmCalls: 1},
			want: &loomv1.AgentExecutionCost{CostUsd: 0.3, TotalTokens: 20, LlmCalls: 1}},
		{name: "nothing since", whole: &loomv1.AgentExecutionCost{CostUsd: 0.2, LlmCalls: 1}, before: &loomv1.AgentExecutionCost{CostUsd: 0.2, LlmCalls: 1}},
		{name: "no cost", whole: nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := sinceResume(tc.whole, tc.before)
			if tc.want == nil {
				assert.Nil(t, got, "no delta")
				return
			}
			require.NotNil(t, got, "the delta is kept")
			assert.InDelta(t, tc.want.GetCostUsd(), got.GetCostUsd(), 1e-9, "the cost since the resume")
			assert.Equal(t, tc.want.GetTotalTokens(), got.GetTotalTokens(), "the tokens since the resume")
			assert.Equal(t, tc.want.GetLlmCalls(), got.GetLlmCalls(), "the calls since the resume")
		})
	}
}
