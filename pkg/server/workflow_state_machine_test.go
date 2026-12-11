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
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/agent"
	llmtypes "github.com/teradata-labs/loom/pkg/llm/types"
	"github.com/teradata-labs/loom/pkg/observability"
	"github.com/teradata-labs/loom/pkg/orchestration"
	"github.com/teradata-labs/loom/pkg/shuttle"
)

// echoTool answers every call with a fixed signal.
type echoTool struct{ calls int }

func (e *echoTool) Name() string                     { return "echo" }
func (e *echoTool) Description() string              { return "echo" }
func (e *echoTool) Backend() string                  { return "" }
func (e *echoTool) InputSchema() *shuttle.JSONSchema { return &shuttle.JSONSchema{Type: "object"} }
func (e *echoTool) Execute(context.Context, map[string]interface{}) (*shuttle.Result, error) {
	e.calls++
	return &shuttle.Result{Success: true, Data: "echoed"}, nil
}

// signalLLM answers every turn with one state-machine signal.
type signalLLM struct{ signal string }

func (l *signalLLM) Chat(context.Context, []llmtypes.Message, []shuttle.Tool) (*llmtypes.LLMResponse, error) {
	return &llmtypes.LLMResponse{Content: `{"signal":"` + l.signal + `"}`}, nil
}
func (l *signalLLM) Name() string  { return "signal-llm" }
func (l *signalLLM) Model() string { return "signal-llm" }

// The orchestrator looms serve builds for ExecuteWorkflow runs a state
// machine's tool state with the tool of the workflow's agent, finds a
// delegated workflow by name among the saved workflows, and ends a refusal of
// an agent without an event log with the server's remedy.
func TestCreateOrchestratorWithProgress_WiresStateMachines(t *testing.T) {
	s, dir := newWorkflowTestServer(t)
	writeTestWorkflow(t, dir, "saved-child", `apiVersion: loom/v1
kind: Workflow
metadata:
  name: saved-child
spec:
  type: state-machine
  entry_state: RUN
  states:
    RUN:
      tool:
        name: echo
      route:
        echoed: DONE
    DONE:
      terminal: true
`)
	tool := &echoTool{}
	// worker has an event log, so an agent state can seat it. The parent
	// names it, so the saved child, which names no agent, inherits its tools.
	stores := newResumeStores(t)
	ag := agent.NewAgent(&mockBackend{}, &signalLLM{signal: "ok"}, agent.WithName("worker"),
		agent.WithMemory(agent.NewMemoryWithStore(stores.sessions)),
		agent.WithEventLog(stores.log))
	ag.RegisterTool(tool)
	bare := agent.NewAgent(nil, &mockLLMForMultiAgent{}, agent.WithName("bare"))
	remedy := "set execution_log.enabled: true in /etc/loom/looms.yaml"
	// A remote workflow's tool state runs only a tool the server lists.
	orch := createOrchestratorWithProgress(map[string]*agent.Agent{"worker": ag, "bare": bare}, s.registry,
		zaptest.NewLogger(t), observability.NewNoOpTracer(), nil, nil, remedy,
		orchestration.PatternPolicy{RemoteTools: []string{"echo"}})
	ctx := context.Background()

	parent := &loomv1.WorkflowPattern{WorkflowId: "serve-parent", Pattern: &loomv1.WorkflowPattern_StateMachine{StateMachine: &loomv1.StateMachinePattern{
		EntryState: "ASK",
		States: map[string]*loomv1.WorkflowState{
			"ASK": {Body: &loomv1.WorkflowState_Agent{Agent: &loomv1.AgentState{AgentId: "worker", Instructions: "say ok"}},
				Route: map[string]*loomv1.Transition{"ok": {Target: &loomv1.Transition_NextState{NextState: "CALL"}}}},
			"CALL": {Body: &loomv1.WorkflowState_Delegate{Delegate: &loomv1.DelegateState{WorkflowName: "saved-child"}},
				Route: map[string]*loomv1.Transition{"done": {Target: &loomv1.Transition_NextState{NextState: "DONE"}}}},
			"DONE": {Terminal: true},
		},
	}}}
	_, err := orch.ExecutePattern(ctx, parent)
	require.NoError(t, err, "the delegate finds the saved child, and the child's tool state runs")
	assert.Equal(t, 1, tool.calls, "the child's tool state called the agent's tool once")

	asks := &loomv1.WorkflowPattern{WorkflowId: "serve-asks", Pattern: &loomv1.WorkflowPattern_StateMachine{StateMachine: &loomv1.StateMachinePattern{
		EntryState: "ASK",
		States: map[string]*loomv1.WorkflowState{
			"ASK": {Body: &loomv1.WorkflowState_Agent{Agent: &loomv1.AgentState{AgentId: "bare", Instructions: "do it"}},
				Route: map[string]*loomv1.Transition{"ok": {Target: &loomv1.Transition_NextState{NextState: "DONE"}}}},
			"DONE": {Terminal: true},
		},
	}}}
	err = orch.CanWalk(ctx, asks)
	require.ErrorIs(t, err, orchestration.ErrNoEventLog, "an agent without an event log is refused")
	assert.ErrorContains(t, err, remedy, "the refusal names the server's remedy")
}

// workflowFailure answers a workflow the engine refused before any state ran
// with FailedPrecondition, and any other failure with Internal.
func TestWorkflowFailure(t *testing.T) {
	s := &MultiAgentServer{logger: zaptest.NewLogger(t)}
	tests := []struct {
		name string
		err  error
		want codes.Code
	}{
		{name: "a refused machine", err: fmt.Errorf("orchestrator execution failed: %w", &orchestration.NotWalkable{Err: orchestration.ErrNoEventLog}), want: codes.FailedPrecondition},
		{name: "a dir the server does not allow", err: fmt.Errorf("orchestrator execution failed: %w", &orchestration.NotWalkable{Err: orchestration.ErrDirNotAllowed}), want: codes.PermissionDenied},
		{name: "a tool a remote workflow may not run", err: fmt.Errorf("orchestrator execution failed: %w", &orchestration.NotWalkable{Err: orchestration.ErrRemoteToolNotAllowed}), want: codes.PermissionDenied},
		{name: "a failed run", err: errors.New("state RUN failed"), want: codes.Internal},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := s.workflowFailure("exec-1", tt.err)
			assert.Equal(t, tt.want, status.Code(got), "the status code")
			assert.Contains(t, got.Error(), tt.err.Error(), "the status keeps the cause")
		})
	}
}
