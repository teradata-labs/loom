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
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/observability"
	"github.com/teradata-labs/loom/pkg/shuttle"
)

// countingTool is a tool a state machine's tool state calls. It records the
// parameters of each call and answers with a fixed signal.
type countingTool struct {
	name, answer string

	mu    sync.Mutex
	calls []map[string]interface{}
}

func (c *countingTool) Name() string                     { return c.name }
func (c *countingTool) Description() string              { return c.name }
func (c *countingTool) Backend() string                  { return "" }
func (c *countingTool) InputSchema() *shuttle.JSONSchema { return &shuttle.JSONSchema{Type: "object"} }
func (c *countingTool) Execute(_ context.Context, params map[string]interface{}) (*shuttle.Result, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls = append(c.calls, params)
	return &shuttle.Result{Success: true, Data: c.answer}, nil
}

func (c *countingTool) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.calls)
}

// toolStep is a machine that walks one agent state for each of agents, in
// order, and then a tool state. The agent states make the machine name the
// agents, so AgentTools lends their tools to it.
func toolStep(tool string, agents ...string) *loomv1.WorkflowPattern {
	states := map[string]*loomv1.WorkflowState{
		"RUN": {Body: &loomv1.WorkflowState_Tool{Tool: &loomv1.ToolState{Tool: tool, Params: map[string]string{"where": "{loom_state}"}}},
			Route: map[string]*loomv1.Transition{"ran": to("DONE")}},
		"DONE": {Terminal: true},
	}
	entry := "RUN"
	for i := len(agents) - 1; i >= 0; i-- {
		name := "ASK_" + agents[i]
		states[name] = &loomv1.WorkflowState{
			Body:  &loomv1.WorkflowState_Agent{Agent: &loomv1.AgentState{AgentId: agents[i], Instructions: "say ok"}},
			Route: map[string]*loomv1.Transition{"ok": to(entry)},
		}
		entry = name
	}
	return wrap(&loomv1.StateMachinePattern{EntryState: entry, States: states})
}

// AgentTools runs a tool state with the tool of an agent the machine names,
// and refuses, before any state runs, a machine that names a tool none of
// them has. With two agents that have the tool, the first in
// order of agent id runs it, so the choice is the same on every run.
func TestAgentToolsRunsAToolStateWithAnAgentsTool(t *testing.T) {
	store := machineStore(t)
	model := &answers{say: func(string, int, string) string { return `{"signal":"ok"}` }}
	first := &countingTool{name: "probe", answer: "ran"}
	second := &countingTool{name: "probe", answer: "ran"}
	alpha := machineAgent(t, "alpha", store, model)
	alpha.RegisterTool(first)
	beta := machineAgent(t, "beta", store, model)
	beta.RegisterTool(second)

	orch := NewOrchestrator(Config{PatternPolicy: PatternPolicy{Operator: true}, Logger: zaptest.NewLogger(t), Tracer: observability.NewNoOpTracer()})
	orch.RegisterAgent("beta", beta)
	orch.RegisterAgent("alpha", alpha)
	orch.SetToolExecutor(AgentTools(orch))
	ctx := context.Background()

	p := toolStep("probe", "alpha", "beta")
	p.WorkflowId = "agent-tools"
	require.NoError(t, orch.CanWalk(ctx, p), "a tool an agent has can be walked")
	_, err := orch.ExecutePattern(ctx, p)
	require.NoError(t, err, "the tool state runs with the agent's tool")
	assert.Equal(t, 1, first.count(), "the first agent by id runs the tool")
	assert.Equal(t, 0, second.count(), "the second agent's tool is not called")
	first.mu.Lock()
	assert.Equal(t, "RUN", first.calls[0]["where"], "the tool gets the state's interpolated parameters")
	first.mu.Unlock()

	unknown := toolStep("not_a_tool", "alpha", "beta")
	unknown.WorkflowId = "agent-tools-unknown"
	err = orch.CanWalk(ctx, unknown)
	require.ErrorIs(t, err, ErrNoAgentHasTool, "a tool that no agent has is refused by CanWalk")
	var notWalkable *NotWalkable
	_, err = orch.ExecutePattern(ctx, unknown)
	require.ErrorIs(t, err, ErrNoAgentHasTool, "Execute refuses the machine before any state runs")
	assert.ErrorAs(t, err, &notWalkable, "the refusal is a NotWalkable")

	_, err = AgentTools(orch).Execute(ctx, "not_a_tool", nil)
	require.ErrorIs(t, err, ErrNoAgentHasTool, "a direct call to a tool that no agent has is refused")
}

// AgentTools reads the agents at each call, so agents registered from many
// goroutines while tools run are seen without a race.
func TestAgentToolsIsSafeForConcurrentUse(t *testing.T) {
	store := machineStore(t)
	model := &answers{say: func(string, int, string) string { return `{"signal":"ok"}` }}
	orch := NewOrchestrator(Config{PatternPolicy: PatternPolicy{Operator: true}, Logger: zaptest.NewLogger(t), Tracer: observability.NewNoOpTracer()})
	tools := AgentTools(orch)
	tool := &countingTool{name: "probe", answer: "ran"}
	owner := machineAgent(t, "owner", store, model)
	owner.RegisterTool(tool)
	orch.RegisterAgent("owner", owner)

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(2)
		go func(i int) {
			defer wg.Done()
			orch.RegisterAgent(string(rune('a'+i)), machineAgent(t, string(rune('a'+i)), store, model))
		}(i)
		go func() {
			defer wg.Done()
			_, err := tools.Execute(context.Background(), "probe", nil)
			assert.NoError(t, err, "a call runs while agents are registered")
		}()
	}
	wg.Wait()
	assert.Equal(t, 8, tool.count(), "every call reached the owner's tool")
}

// Two workflows share one orchestrator, as the scheduled workflows of looms
// serve do. Workflow B names an agent that has the tool "b_only"; workflow A
// names only an agent that does not. A tool state, an edge hook or a computed
// destination in A cannot use B's tool: A is refused before any state runs,
// and the tool is never called. B, the control, runs it.
func TestAgentToolsLendsOnlyTheToolsOfTheWorkflowsOwnAgents(t *testing.T) {
	store := machineStore(t)
	model := &answers{say: func(string, int, string) string { return `{"signal":"ok"}` }}
	bOnly := &countingTool{name: "b_only", answer: "ran"}
	aAgent := machineAgent(t, "a-agent", store, model)
	bAgent := machineAgent(t, "b-agent", store, model)
	bAgent.RegisterTool(bOnly)

	orch := NewOrchestrator(Config{PatternPolicy: PatternPolicy{Operator: true}, Logger: zaptest.NewLogger(t), Tracer: observability.NewNoOpTracer()})
	orch.RegisterAgent("a-agent", aAgent)
	orch.RegisterAgent("b-agent", bAgent)
	orch.SetToolExecutor(AgentTools(orch))
	ctx := context.Background()

	withHook := func() *loomv1.WorkflowPattern {
		p := toolStep("probe_unused", "a-agent")
		sm := p.GetStateMachine()
		delete(sm.States, "RUN")
		sm.States["ASK_a-agent"].Route["ok"] = &loomv1.Transition{Target: &loomv1.Transition_NextState{NextState: "DONE"}, Hook: &loomv1.ToolState{Tool: "b_only"}}
		return p
	}
	withNext := func() *loomv1.WorkflowPattern {
		p := toolStep("probe_unused", "a-agent")
		sm := p.GetStateMachine()
		delete(sm.States, "RUN")
		sm.States["ASK_a-agent"].Route["ok"] = &loomv1.Transition{Target: &loomv1.Transition_NextTool{NextTool: &loomv1.ToolState{Tool: "b_only"}}}
		return p
	}
	tests := []struct {
		name    string
		pattern *loomv1.WorkflowPattern
	}{
		{name: "tool state", pattern: toolStep("b_only", "a-agent")},
		{name: "edge hook", pattern: withHook()},
		{name: "computed destination", pattern: withNext()},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tc.pattern.WorkflowId = "workflow-a-" + tc.name
			err := orch.CanWalk(ctx, tc.pattern)
			require.ErrorIs(t, err, ErrNoAgentHasTool, "CanWalk refuses a tool that only another workflow's agent has")
			_, err = orch.ExecutePattern(ctx, tc.pattern)
			require.ErrorIs(t, err, ErrNoAgentHasTool, "Execute refuses a tool that only another workflow's agent has")
			var notWalkable *NotWalkable
			assert.ErrorAs(t, err, &notWalkable, "the refusal comes before any state runs")
			assert.Equal(t, 0, bOnly.count(), "workflow A never calls workflow B's tool")
		})
	}

	b := toolStep("b_only", "b-agent")
	b.WorkflowId = "workflow-b"
	_, err := orch.ExecutePattern(ctx, b)
	require.NoError(t, err, "workflow B runs the tool of its own agent")
	assert.Equal(t, 1, bOnly.count(), "workflow B's tool state calls its agent's tool once")
}

// A delegate state that names its child by workflow_name has no inline
// workflow, so the parent's own scope does not list the child's agents, and
// scoping it must not fail on the missing child. The child runs as part of
// the parent's run: it inherits the parent's scope. A saved child of tool
// states only can therefore use a tool of the parent's agent, but not a tool
// of an agent that no workflow in the run's tree names.
func TestAgentToolsScopesAMachineWithANamedDelegate(t *testing.T) {
	store := machineStore(t)
	model := &answers{say: func(string, int, string) string { return `{"signal":"ok"}` }}
	probe := &countingTool{name: "probe", answer: "ran"}
	outside := &countingTool{name: "outside_only", answer: "ran"}
	owner := machineAgent(t, "owner", store, model)
	owner.RegisterTool(probe)
	stranger := machineAgent(t, "stranger", store, model)
	stranger.RegisterTool(outside)
	orch := NewOrchestrator(Config{
		// The saved child is found by name, so it is remote: its tools are
		// listed, and the scope below is what still refuses outside_only.
		PatternPolicy: PatternPolicy{Operator: true, RemoteTools: []string{"probe", "outside_only"}},
		Logger:        zaptest.NewLogger(t), Tracer: observability.NewNoOpTracer(),
		// The saved child has only a tool state: it names no agents.
		WorkflowResolver: func(_ context.Context, name string) (*loomv1.WorkflowPattern, error) {
			return toolStep(name), nil
		},
	})
	orch.RegisterAgent("owner", owner)
	orch.RegisterAgent("stranger", stranger)
	orch.SetToolExecutor(AgentTools(orch))
	ctx := context.Background()

	parent := func(id, child string) *loomv1.WorkflowPattern {
		p := toolStep("probe", "owner")
		p.WorkflowId = id
		sm := p.GetStateMachine()
		sm.States["CALL"] = &loomv1.WorkflowState{
			Body:  &loomv1.WorkflowState_Delegate{Delegate: &loomv1.DelegateState{WorkflowName: child}},
			Route: map[string]*loomv1.Transition{"done": to("DONE")},
		}
		sm.States["RUN"].Route["ran"] = to("CALL")
		return p
	}

	assert.Empty(t, ExtractAgentIDs(nil), "no pattern names no agents")
	inherits := parent("named-delegate", "probe")
	require.NotPanics(t, func() {
		require.NoError(t, orch.CanWalk(ctx, inherits), "a machine with a named delegate can be walked")
	}, "scoping a machine with a named delegate does not panic")
	_, err := orch.ExecutePattern(ctx, inherits)
	require.NoError(t, err, "the tool-only child uses the tool of its parent's agent")
	assert.Equal(t, 2, probe.count(), "the parent's tool state and the child's tool state each call the tool once")

	_, err = orch.ExecutePattern(ctx, parent("named-delegate-outside", "outside_only"))
	// The park that stops the parent keeps the child's refusal as text.
	require.ErrorContains(t, err, ErrNoAgentHasTool.Error(), "the child cannot use a tool of an agent that no workflow of the run names")
	assert.Equal(t, 0, outside.count(), "the outside agent's tool is never called")
}

// LoadSavedWorkflow resolves only a bare name inside its directory, and
// WorkflowsIn gives the engine the same rule for a delegate state that names
// a workflow.
func TestLoadSavedWorkflow(t *testing.T) {
	dir := t.TempDir()
	saved := `apiVersion: loom/v1
kind: Workflow
metadata:
  name: child
spec:
  type: state-machine
  entry_state: RUN
  states:
    RUN:
      agent:
        agent_id: worker
        instructions: do it
      route:
        ok: DONE
    DONE:
      terminal: true
`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "child.yaml"), []byte(saved), 0o600), "save a workflow")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "broken.yaml"), []byte("spec: ["), 0o600), "save a broken workflow")

	tests := []struct {
		name    string
		ref     string
		wantErr error
		wantAny bool
	}{
		{name: "a bare name loads", ref: "child"},
		{name: "spaces around the name are ignored", ref: "  child "},
		{name: "an empty name is refused", ref: "", wantErr: ErrInvalidWorkflowName},
		{name: "a path separator is refused", ref: "sub/child", wantErr: ErrInvalidWorkflowName},
		{name: "a backslash is refused", ref: `sub\child`, wantErr: ErrInvalidWorkflowName},
		{name: "traversal is refused", ref: "../child", wantErr: ErrInvalidWorkflowName},
		{name: "a missing workflow is not found", ref: "missing", wantErr: ErrWorkflowNotFound},
		{name: "a broken file is an error", ref: "broken", wantAny: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := LoadSavedWorkflow(dir, tt.ref)
			switch {
			case tt.wantErr != nil:
				require.ErrorIs(t, err, tt.wantErr, "the refusal has its kind")
				assert.Nil(t, got, "a refusal loads nothing")
			case tt.wantAny:
				require.Error(t, err, "a file that does not load is an error")
				assert.NotErrorIs(t, err, ErrWorkflowNotFound, "the file exists")
			default:
				require.NoError(t, err, "the saved workflow loads")
				assert.Equal(t, "RUN", got.GetStateMachine().GetEntryState(), "the loaded workflow is the saved one")
			}
		})
	}

	find := WorkflowsIn(dir)
	got, err := find(context.Background(), "child")
	require.NoError(t, err, "the resolver finds a saved workflow")
	assert.NotNil(t, got.GetStateMachine(), "the resolver returns the saved pattern")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = find(ctx, "child")
	require.ErrorIs(t, err, context.Canceled, "a cancelled resolve reads nothing")
}
