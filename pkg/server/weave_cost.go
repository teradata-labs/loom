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

package server

import (
	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/agent"
	"github.com/teradata-labs/loom/pkg/types"
)

// turnCostInfo reports what a Weave turn cost: every LLM call it made, summed
// (agent.Response.TurnUsage). Response.Usage is only the final call's, so a
// turn that ran N tool-loop iterations reported a fraction of its cost; a
// weaver turn that cost $0.23 showed as $0.03 in the TUI.
func turnCostInfo(provider, model string, resp *agent.Response) *loomv1.CostInfo {
	u := resp.TurnUsage
	total := u.TotalTokens
	if total == 0 {
		total = u.InputTokens + u.OutputTokens
	}
	return &loomv1.CostInfo{
		TotalCostUsd: u.CostUSD,
		LlmCost: &loomv1.LLMCost{
			Provider:                 provider,
			Model:                    model,
			TotalTokens:              types.SafeInt32(total),
			InputTokens:              types.SafeInt32(u.InputTokens),
			OutputTokens:             types.SafeInt32(u.OutputTokens),
			CostUsd:                  u.CostUSD,
			CacheReadInputTokens:     types.SafeInt32(u.CacheReadInputTokens),
			CacheCreationInputTokens: types.SafeInt32(u.CacheCreationInputTokens),
			CostEstimated:            u.CostEstimated,
		},
	}
}
