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
	"context"
	"fmt"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/agent"
	llmtypes "github.com/teradata-labs/loom/pkg/llm/types"
	"github.com/teradata-labs/loom/pkg/shuttle"
)

// costedStepsLLM makes `steps` tool calls and then answers. Every call costs
// $0.01 and 110 tokens, so a turn of N steps costs N+1 calls' worth.
type costedStepsLLM struct {
	mu    sync.Mutex
	steps int
	taken int
	calls int
}

func (m *costedStepsLLM) Name() string  { return "costed-steps" }
func (m *costedStepsLLM) Model() string { return "costed-steps-model" }

func (m *costedStepsLLM) Chat(_ context.Context, _ []llmtypes.Message, _ []shuttle.Tool) (*llmtypes.LLMResponse, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.calls++
	usage := llmtypes.Usage{InputTokens: 100, OutputTokens: 10, TotalTokens: 110, CostUSD: 0.01}
	if m.taken >= m.steps {
		return &llmtypes.LLMResponse{Content: "final answer", StopReason: "end_turn", Usage: usage}, nil
	}
	m.taken++
	return &llmtypes.LLMResponse{
		Content:    "taking a step",
		StopReason: "tool_use",
		Usage:      usage,
		ToolCalls:  []llmtypes.ToolCall{{ID: fmt.Sprintf("c%d", m.taken), Name: "step", Input: map[string]interface{}{}}},
	}, nil
}

func (m *costedStepsLLM) callCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.calls
}

func newCostedStepsAgent(t *testing.T, model *costedStepsLLM) *agent.Agent {
	t.Helper()
	cfg := agent.DefaultConfig()
	cfg.PatternConfig = agent.DefaultPatternConfig()
	cfg.PatternConfig.UseLLMClassifier = false
	ag := agent.NewAgent(&mockBackend{}, model, agent.WithConfig(cfg))
	ag.RegisterTool(&shuttle.MockTool{
		MockName: "step",
		MockExecute: func(context.Context, map[string]interface{}) (*shuttle.Result, error) {
			return &shuttle.Result{Success: true, Data: "ok"}, nil
		},
	})
	return ag
}

// Found in a demo rehearsal: a weaver turn that cost $0.23 showed $0.03 in the
// TUI and the CLI printed "Tokens: 1", because the server reported only the
// final LLM call's usage. Every Weave and StreamWeave path must report the
// whole turn.
func TestWeaveCost_CoversEveryLLMCallOfTheTurn(t *testing.T) {
	const steps = 2
	const wantCalls = steps + 1
	type weaveFn func(ag *agent.Agent) (*loomv1.CostInfo, error)

	streamCost := func(run func(*mockStreamWeaveServer) error) (*loomv1.CostInfo, error) {
		s := &mockStreamWeaveServer{ctx: context.Background()}
		if err := run(s); err != nil {
			return nil, err
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		last := s.messages[len(s.messages)-1]
		if last.Stage != loomv1.ExecutionStage_EXECUTION_STAGE_COMPLETED {
			return nil, fmt.Errorf("stream ended with %s", last.Stage)
		}
		return last.Cost, nil
	}

	paths := []struct {
		name string
		run  weaveFn
	}{
		{"single-agent Weave", func(ag *agent.Agent) (*loomv1.CostInfo, error) {
			resp, err := NewServer(ag, nil).Weave(context.Background(), &loomv1.WeaveRequest{Query: "go", SessionId: "s-cost-1"})
			if err != nil {
				return nil, err
			}
			return resp.Cost, nil
		}},
		{"multi-agent Weave", func(ag *agent.Agent) (*loomv1.CostInfo, error) {
			srv := NewMultiAgentServer(map[string]*agent.Agent{"agent-1": ag}, nil)
			resp, err := srv.Weave(context.Background(), &loomv1.WeaveRequest{Query: "go", SessionId: "s-cost-2"})
			if err != nil {
				return nil, err
			}
			return resp.Cost, nil
		}},
		{"single-agent StreamWeave", func(ag *agent.Agent) (*loomv1.CostInfo, error) {
			return streamCost(func(s *mockStreamWeaveServer) error {
				return NewServer(ag, nil).StreamWeave(&loomv1.WeaveRequest{Query: "go", SessionId: "s-cost-3"}, s)
			})
		}},
		{"multi-agent StreamWeave", func(ag *agent.Agent) (*loomv1.CostInfo, error) {
			return streamCost(func(s *mockStreamWeaveServer) error {
				srv := NewMultiAgentServer(map[string]*agent.Agent{"agent-1": ag}, nil)
				return srv.StreamWeave(&loomv1.WeaveRequest{Query: "go", SessionId: "s-cost-4"}, s)
			})
		}},
	}
	for _, p := range paths {
		t.Run(p.name, func(t *testing.T) {
			model := &costedStepsLLM{steps: steps}
			cost, err := p.run(newCostedStepsAgent(t, model))
			require.NoError(t, err)
			require.Equal(t, wantCalls, model.callCount(), "the fixture did not make the calls the case needs")
			require.NotNil(t, cost)
			assert.InDelta(t, 0.01*wantCalls, cost.GetTotalCostUsd(), 1e-9, "total_cost_usd")
			assert.InDelta(t, 0.01*wantCalls, cost.GetLlmCost().GetCostUsd(), 1e-9, "llm_cost.cost_usd")
			assert.Equal(t, int32(110*wantCalls), cost.GetLlmCost().GetTotalTokens(), "llm_cost.total_tokens")
			assert.Equal(t, int32(100*wantCalls), cost.GetLlmCost().GetInputTokens(), "llm_cost.input_tokens")
			assert.Equal(t, int32(10*wantCalls), cost.GetLlmCost().GetOutputTokens(), "llm_cost.output_tokens")
			assert.Equal(t, "costed-steps", cost.GetLlmCost().GetProvider())
		})
	}
}

func TestTurnCostInfo_TotalTokensFallsBackToInputPlusOutput(t *testing.T) {
	resp := &agent.Response{TurnUsage: agent.Usage{InputTokens: 7, OutputTokens: 3, CostUSD: 0.5}}
	c := turnCostInfo("p", "m", resp)
	assert.Equal(t, int32(10), c.GetLlmCost().GetTotalTokens())
	assert.InDelta(t, 0.5, c.GetTotalCostUsd(), 1e-9)
}
