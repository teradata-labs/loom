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
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/agent"
	"github.com/teradata-labs/loom/pkg/observability"
	"github.com/teradata-labs/loom/pkg/shuttle"
	"github.com/teradata-labs/loom/pkg/types"
)

// machineToolTurnAgent is a state-machine seat whose one turn makes two LLM
// calls: a tool call, then the answer, which ends with signal.
func machineToolTurnAgent(t *testing.T, name, signal string, store *agent.SessionStore) *agent.Agent {
	t.Helper()
	llm := &scriptedLLM{responses: []*types.LLMResponse{
		{ToolCalls: []types.ToolCall{{ID: "c1", Name: "echo_tool", Input: map[string]interface{}{"n": 1}}}, StopReason: "tool_use", Usage: usage(1000, 0.10)},
		{Content: name + " answer\n" + signal, StopReason: "end_turn", Usage: usage(500, 0.05)},
	}}
	ag := machineAgent(t, name, store, llm)
	ag.RegisterTool(&shuttle.MockTool{
		MockName:        "echo_tool",
		MockDescription: "Echoes its input",
		MockExecute: func(_ context.Context, params map[string]interface{}) (*shuttle.Result, error) {
			return &shuttle.Result{Success: true, Data: params}, nil
		},
	})
	return ag
}

// AgentExecutionCost.llm_calls is the number of successful LLM calls behind a
// result (orchestration.proto). A state machine reports the calls of each
// agent turn, not one per result, and a delegated child's calls reach its
// parent's total.
func TestAStateMachineReportsTheLLMCallsOfEveryTurnAndChild(t *testing.T) {
	t.Parallel()
	store := machineStore(t)

	orch := NewOrchestrator(Config{PatternPolicy: PatternPolicy{Operator: true}, Logger: zaptest.NewLogger(t), Tracer: observability.NewNoOpTracer()})
	orch.RegisterAgent("tooler", machineToolTurnAgent(t, "tooler", "worked", store))
	orch.RegisterAgent("childer", machineToolTurnAgent(t, "childer", "finished", store))

	child := wrap(&loomv1.StateMachinePattern{
		EntryState: "C_WORK",
		States: map[string]*loomv1.WorkflowState{
			"C_WORK": {Body: agentState("childer", "child work"), Route: map[string]*loomv1.Transition{"finished": to("CLEAR")}},
			"CLEAR":  {Terminal: true},
		},
	})
	pattern := wrap(&loomv1.StateMachinePattern{
		EntryState: "WORK",
		States: map[string]*loomv1.WorkflowState{
			"WORK": {Body: agentState("tooler", "work"), Route: map[string]*loomv1.Transition{"worked": to("DELIVER")}},
			"DELIVER": {
				Body:  delegateTo(child),
				Vocab: []string{"clear"},
				Route: map[string]*loomv1.Transition{"clear": to("DONE")},
			},
			"DONE": {Terminal: true},
		},
	})
	pattern.WorkflowId = "llm-calls"

	res, err := orch.ExecutePattern(context.Background(), pattern)
	require.NoError(t, err, "the walk must finish")
	require.Equal(t, "DONE", res.Metadata["terminal_state"], "the walk must reach DONE")

	calls := map[string]int32{}
	for _, r := range res.AgentResults {
		calls[r.AgentId] += r.GetCost().GetLlmCalls()
	}
	assert.Equal(t, int32(2), calls["tooler"], "the tooler's turn made a tool call and an answer: two LLM calls")
	assert.Equal(t, int32(2), calls["DELIVER:"], "the delegated child's two calls must reach the parent's result")
	assert.Equal(t, int32(4), res.Cost.LlmCalls, "the run's total is every turn's calls, the child's included")
}

// machineResultCalls counts what a result states, falls back to one call for
// a result with tokens and no count, and counts none for a result with no
// LLM work (a tool state's).
func TestMachineResultCalls(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		cost *loomv1.AgentExecutionCost
		want int32
	}{
		{"stated count", &loomv1.AgentExecutionCost{LlmCalls: 3, TotalTokens: 10}, 3},
		{"tokens without a count", &loomv1.AgentExecutionCost{TotalTokens: 10}, 1},
		{"no LLM work", &loomv1.AgentExecutionCost{}, 0},
		{"nil cost", nil, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, machineResultCalls(tt.cost), "calls behind the result")
		})
	}
}

// What a resumed child spent after it was taken up includes its calls, less
// the calls it had made when it stopped.
func TestSinceResumeCarriesTheLLMCalls(t *testing.T) {
	t.Parallel()
	whole := &loomv1.AgentExecutionCost{CostUsd: 0.30, TotalTokens: 300, LlmCalls: 5}
	before := &loomv1.AgentExecutionCost{CostUsd: 0.10, TotalTokens: 100, LlmCalls: 2}
	got := sinceResume(whole, before)
	require.NotNil(t, got, "the child spent something after it was resumed")
	assert.Equal(t, int32(3), got.LlmCalls, "calls after the resume")
	assert.Equal(t, int32(200), got.TotalTokens, "tokens after the resume")

	ckpt := &loomv1.WorkflowCheckpoint{AllResults: []*loomv1.AgentResult{
		{Cost: &loomv1.AgentExecutionCost{TotalTokens: 10, LlmCalls: 2}},
		{Cost: &loomv1.AgentExecutionCost{TotalTokens: 10}},
		{Cost: &loomv1.AgentExecutionCost{}},
	}}
	assert.Equal(t, int32(3), spentBy(ckpt).LlmCalls, "a parked run's calls: 2 stated, 1 legacy, 0 for a tool state")
}
