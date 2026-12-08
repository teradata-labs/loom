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
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/teradata-labs/loom/pkg/agent"
)

// Every cost the Weave/StreamWeave handlers report comes from turnCostInfo,
// so the estimate flag (the asterisk clients show on an estimated cost) is
// mapped in one place. The scan keeps a handler from building its own
// LLMCost again, which is how the flag, and the turn's full cost, got lost.
func TestLLMCost_CarriesCostEstimated(t *testing.T) {
	for _, f := range []string{"server.go", "multi_agent.go"} {
		src, err := os.ReadFile(f)
		require.NoError(t, err)
		text := string(src)
		require.Zero(t, strings.Count(text, "LlmCost: &loomv1.LLMCost{"),
			"%s: build Weave costs with turnCostInfo, not an inline LLMCost", f)
		require.Positive(t, len(regexp.MustCompile(`turnCostInfo\(`).FindAllString(text, -1)), f)
	}
	for _, estimated := range []bool{true, false} {
		resp := &agent.Response{TurnUsage: agent.Usage{InputTokens: 1, OutputTokens: 1, CostUSD: 0.1, CostEstimated: estimated}}
		require.Equal(t, estimated, turnCostInfo("p", "m", resp).GetLlmCost().GetCostEstimated())
	}
}
