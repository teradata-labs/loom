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
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/agent"
	"github.com/teradata-labs/loom/pkg/shuttle"
)

// This file holds what a host (looms serve, looms workflow run, an embedder)
// gives the engine so that a state machine can run: the tools of its tool
// states, and the workflows its delegate states name.

// ErrNoAgentHasTool is the reason a tool call through AgentTools is refused:
// no agent that the running workflow names has a tool of that name.
var ErrNoAgentHasTool = errors.New("no agent of this workflow has the tool")

// AgentTools returns a ToolExecutor that runs a state machine's tool states,
// edge hooks and computed destinations with the tools of the agents
// registered with o. A call goes to the first agent, in order of agent id,
// that has a tool of that name, and runs through that agent's executor
// (agent.Agent.ExecuteTool), under that agent's admission chain and
// permission checker. A call that needs a person's approval is refused at
// once (agent.ToolApprovalRequiredCode) and does not wait for one; the engine
// handles the refusal as a step that could not run, and not as a call that
// failed (refusalOf). looms serve and looms workflow run use it; an embedder
// can use it or give its own ToolExecutor.
//
// The engine narrows it to each run: a state machine's tool states can use
// only the tools of the agents that the machine itself names
// (ExtractAgentIDs), and the agents that its parent runs name, when it runs
// as a delegated child. An orchestrator is often shared by many workflows (the
// looms serve scheduler loads the agents of every scheduled workflow into
// one), so without this a tool state could use a tool of an agent that only
// another workflow names. A call made on the returned executor directly, not
// through the engine, is not narrowed.
//
// The agents are read at each call, so an agent the orchestrator loads from
// its registry while it validates the machine is seen. validate refuses a
// machine that names a tool none of its agents has, before any state runs.
func AgentTools(o *Orchestrator) ToolExecutor {
	return &agentTools{o: o}
}

// agentTools is the ToolExecutor AgentTools returns.
type agentTools struct {
	o *Orchestrator
	// only holds the ids of the agents whose tools can run. It is nil for the
	// executor AgentTools returns, and set by forAgents for one run.
	only map[string]bool
}

// agentScoper is a ToolExecutor that the engine can narrow to the tools of
// the agents one workflow names. agentTools implements it; an embedder's
// executor does not, and the engine uses that executor as it is.
type agentScoper interface {
	forAgents(ids []string) ToolExecutor
}

// forAgents returns a copy of t that uses only the tools of the agents ids.
// An empty ids gives an executor that has no tools.
func (t *agentTools) forAgents(ids []string) ToolExecutor {
	only := make(map[string]bool, len(ids))
	for _, id := range ids {
		if id != "" {
			only[id] = true
		}
	}
	return &agentTools{o: t.o, only: only}
}

// toolScopeKey marks a context with the agent ids whose tools a child run
// inherits from the runs above it.
type toolScopeKey struct{}

// scopeAgents is the agent ids of a run's tool scope: the agents that sm
// names, and the agents that the runs above it name (inherited from ctx). A
// child run is a part of its parent's run, so a child that names no agents
// (a saved workflow of tool states only) can use its parent's tools. A run
// never gets an agent that no workflow in its own tree names: only the
// engine sets the key, through StateMachineExecutor.handDown.
func scopeAgents(ctx context.Context, sm *loomv1.StateMachinePattern) []string {
	inherited, _ := ctx.Value(toolScopeKey{}).([]string)
	own := ExtractAgentIDs(&loomv1.WorkflowPattern{
		Pattern: &loomv1.WorkflowPattern_StateMachine{StateMachine: sm},
	})
	ids := make([]string, 0, len(inherited)+len(own))
	ids = append(ids, inherited...)
	return append(ids, own...)
}

// withToolScope returns ctx marked with ids as the tool scope a child run
// inherits.
func withToolScope(ctx context.Context, ids []string) context.Context {
	return context.WithValue(ctx, toolScopeKey{}, ids)
}

// toolsFor returns exec narrowed to the run's tool scope (scopeAgents), when
// exec is an agentScoper, or exec as it is. The state-machine executor calls
// it for every tool check and every tool call (StateMachineExecutor.tools).
func toolsFor(ctx context.Context, exec ToolExecutor, sm *loomv1.StateMachinePattern) ToolExecutor {
	scoper, ok := exec.(agentScoper)
	if !ok {
		return exec
	}
	return scoper.forAgents(scopeAgents(ctx, sm))
}

// owner is the first agent, in order of agent id, that is in scope and has
// the tool, or nil.
func (t *agentTools) owner(name string) *agent.Agent {
	t.o.mu.RLock()
	ids := make([]string, 0, len(t.o.agents))
	agents := make(map[string]*agent.Agent, len(t.o.agents))
	for id, ag := range t.o.agents {
		if t.only != nil && !t.only[id] {
			continue
		}
		ids = append(ids, id)
		agents[id] = ag
	}
	t.o.mu.RUnlock()
	sort.Strings(ids)
	for _, id := range ids {
		if ag := agents[id]; ag != nil && ag.HasTool(name) {
			return ag
		}
	}
	return nil
}

// Execute runs the tool with the agent that owns it.
func (t *agentTools) Execute(ctx context.Context, toolName string, params map[string]interface{}) (*shuttle.Result, error) {
	ag := t.owner(toolName)
	if ag == nil {
		return nil, fmt.Errorf("%w: %q", ErrNoAgentHasTool, toolName)
	}
	return ag.ExecuteTool(ctx, toolName, params)
}

// HasTool reports whether an agent in scope has the tool. validate calls it
// through toolLister.
func (t *agentTools) HasTool(name string) bool {
	return t.owner(name) != nil
}

// toolLister is a ToolExecutor that can say, before a run, whether it can run
// a tool. validate uses it to refuse a machine that names a tool the executor
// cannot run. An executor that does not implement it is asked at the call.
type toolLister interface {
	HasTool(name string) bool
}

// validateToolsKnown reports the first tool a machine names that the executor
// says it cannot run. It is nil when the executor cannot say (it is not a
// toolLister).
func validateToolsKnown(sm *loomv1.StateMachinePattern, exec ToolExecutor) error {
	lister, ok := exec.(toolLister)
	if !ok {
		return nil
	}
	names := make([]string, 0, len(sm.GetStates()))
	for name := range sm.GetStates() {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		st := sm.GetStates()[name]
		if t := st.GetTool(); t != nil && !lister.HasTool(t.GetTool()) {
			return fmt.Errorf("state %q calls tool %q: %w", name, t.GetTool(), ErrNoAgentHasTool)
		}
		signals := make([]string, 0, len(st.GetRoute()))
		for signal := range st.GetRoute() {
			signals = append(signals, signal)
		}
		sort.Strings(signals)
		for _, signal := range signals {
			tr := st.GetRoute()[signal]
			if t := tr.GetNextTool(); t != nil && !lister.HasTool(t.GetTool()) {
				return fmt.Errorf("state %q signal %q computes its destination with tool %q: %w", name, signal, t.GetTool(), ErrNoAgentHasTool)
			}
			if t := tr.GetHook(); t != nil && !lister.HasTool(t.GetTool()) {
				return fmt.Errorf("state %q signal %q fires tool %q: %w", name, signal, t.GetTool(), ErrNoAgentHasTool)
			}
		}
	}
	return nil
}

// ErrInvalidWorkflowName is returned for a saved-workflow name that is not a
// bare name: it is empty, or it has a path separator or "..".
var ErrInvalidWorkflowName = errors.New("a saved workflow is named by a bare name")

// ErrWorkflowNotFound is returned when no saved workflow has the name.
var ErrWorkflowNotFound = errors.New("no saved workflow has this name")

// LoadSavedWorkflow loads the saved workflow <dir>/<name>.yaml. name must be a
// bare name, so a name can only resolve inside dir. looms serve uses it for
// ExecuteWorkflow's workflow_ref and, through WorkflowsIn, for delegate states
// that name a workflow; looms workflow run uses it through WorkflowsIn.
func LoadSavedWorkflow(dir, name string) (*loomv1.WorkflowPattern, error) {
	name = strings.TrimSpace(name)
	if name == "" || strings.ContainsAny(name, `/\`) || strings.Contains(name, "..") {
		return nil, fmt.Errorf("%w: %q", ErrInvalidWorkflowName, name)
	}
	path := filepath.Join(dir, name+".yaml")
	if _, err := os.Stat(path); err != nil {
		return nil, fmt.Errorf("%w: %q in %s", ErrWorkflowNotFound, name, dir)
	}
	pattern, err := LoadWorkflowFromYAML(path)
	if err != nil {
		return nil, fmt.Errorf("load workflow %q: %w", name, err)
	}
	return pattern, nil
}

// WorkflowsIn returns a WorkflowResolver that finds a delegated workflow by
// name among the saved workflows in dir (LoadSavedWorkflow). The directory is
// read each time a state that delegates by name is entered, so a workflow
// saved while a run is in progress is seen.
func WorkflowsIn(dir string) WorkflowResolver {
	return func(ctx context.Context, name string) (*loomv1.WorkflowPattern, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return LoadSavedWorkflow(dir, name)
	}
}
