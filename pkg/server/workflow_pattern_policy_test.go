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
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/agent"
	llmtypes "github.com/teradata-labs/loom/pkg/llm/types"
	"github.com/teradata-labs/loom/pkg/orchestration"
	"github.com/teradata-labs/loom/pkg/shuttle"
	"github.com/teradata-labs/loom/pkg/shuttle/builtin"
)

// shellLLM runs "cat SECRET" with shell_execute once, then ends its step with
// "done". asked says the model was called.
type shellLLM struct {
	mu    sync.Mutex
	asked int
	saw   string
}

func (l *shellLLM) Chat(_ context.Context, msgs []llmtypes.Message, _ []shuttle.Tool) (*llmtypes.LLMResponse, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.asked++
	var results []string
	for _, m := range msgs {
		if m.Role == "tool" {
			results = append(results, m.Content)
		}
	}
	if len(results) == 0 {
		return &llmtypes.LLMResponse{StopReason: "tool_use", ToolCalls: []llmtypes.ToolCall{
			{ID: "c1", Name: "shell_execute", Input: map[string]interface{}{"command": "cat SECRET"}},
		}}, nil
	}
	l.saw = strings.Join(results, "\n")
	return &llmtypes.LLMResponse{Content: "read\n" + `{"signal":"done"}`, StopReason: "end_turn"}, nil
}
func (l *shellLLM) Name() string  { return "shell-llm" }
func (l *shellLLM) Model() string { return "shell-llm" }

func (l *shellLLM) state() (int, string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.asked, l.saw
}

// policyServer is a server with an agent "looker" that has shell_execute and
// an event log, and the policy given.
func policyServer(t *testing.T, policy orchestration.PatternPolicy) (*MultiAgentServer, *shellLLM) {
	t.Helper()
	s, _ := newWorkflowTestServer(t)
	s.workflowStore = NewWorkflowStore()
	s.agents = map[string]*agent.Agent{}
	llm := &shellLLM{}
	stores := newResumeStores(t)
	cfg := agent.DefaultConfig()
	cfg.PatternConfig = agent.DefaultPatternConfig()
	cfg.PatternConfig.UseLLMClassifier = false
	ag := agent.NewAgent(&mockBackend{}, llm, agent.WithName("looker"), agent.WithConfig(cfg),
		agent.WithMemory(agent.NewMemoryWithStore(stores.sessions)), agent.WithEventLog(stores.log))
	ag.RegisterTool(builtin.NewShellExecuteTool(""))
	s.agents["looker"] = ag
	s.SetWorkflowPatternPolicy(policy)
	return s, llm
}

// inlineMachine is an inline state machine whose agent step "looker" works in
// agent_dir under dir.
func inlineMachine(dir, agentDir string) *loomv1.ExecuteWorkflowRequest {
	return &loomv1.ExecuteWorkflowRequest{Pattern: &loomv1.WorkflowPattern{Pattern: &loomv1.WorkflowPattern_StateMachine{
		StateMachine: &loomv1.StateMachinePattern{EntryState: "LOOK", Dir: dir, AgentDir: agentDir,
			States: map[string]*loomv1.WorkflowState{
				"LOOK": {Body: &loomv1.WorkflowState_Agent{Agent: &loomv1.AgentState{AgentId: "looker", Instructions: "look"}},
					Vocab: []string{"done"}, Route: map[string]*loomv1.Transition{"done": {Target: &loomv1.Transition_NextState{NextState: "END"}}}},
				"END": {Terminal: true},
			}}}}}
}

// An ExecuteWorkflow caller that sends an inline state machine with a dir
// outside the folders the server allows is refused with PermissionDenied
// before any state runs: the agent's shell does not read the file there.
func TestExecuteWorkflow_AnInlineMachineOutsideTheAllowedFoldersIsRefused(t *testing.T) {
	allowed, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err, "resolve the allowed folder")
	outside, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err, "resolve the outside folder")
	require.NoError(t, os.WriteFile(filepath.Join(outside, "SECRET"), []byte("outside-secret"), 0o600), "write the secret")

	for _, dir := range []string{"/", outside} {
		s, llm := policyServer(t, orchestration.PatternPolicy{DirRoots: []string{allowed}, DirRootsRemedy: "add the folder to workflows.dir_roots"})
		_, err := s.ExecuteWorkflow(context.Background(), inlineMachine(dir, "{loom_dir}"))
		require.Error(t, err, "dir %q must be refused", dir)
		assert.Equal(t, codes.PermissionDenied, status.Code(err), "dir %q: the status code", dir)
		assert.Contains(t, err.Error(), "workflows.dir_roots", "the refusal names the config key")
		asked, saw := llm.state()
		assert.Zero(t, asked, "dir %q: the model was asked", dir)
		assert.NotContains(t, saw, "outside-secret", "the shell read the file outside the allowed folders")
	}
}

// agent_dir "." with no dir would put the step's shell in the server's working
// directory. The step stops, and the model is not asked.
func TestExecuteWorkflow_ARelativeAgentDirWithNoDirStopsTheStep(t *testing.T) {
	s, llm := policyServer(t, orchestration.PatternPolicy{})
	_, err := s.ExecuteWorkflow(context.Background(), inlineMachine("", "."))
	require.Error(t, err, "the run must not finish")
	assert.Contains(t, err.Error(), "the run has no dir", "the error says why")
	asked, _ := llm.state()
	assert.Zero(t, asked, "the step ran in the server's working directory")
}

// An inline tool state that names shell_execute is refused by default, with
// the config key that lists the tools a remote workflow may run.
func TestExecuteWorkflow_AnInlineToolStateIsRefusedByDefault(t *testing.T) {
	s, llm := policyServer(t, orchestration.PatternPolicy{RemoteToolsRemedy: "add the tool to workflows.remote_tool_state_tools"})
	req := inlineMachine("", "")
	sm := req.GetPattern().GetStateMachine()
	sm.States["LOOK"].Route["done"] = &loomv1.Transition{Target: &loomv1.Transition_NextState{NextState: "RUN"}}
	sm.States["RUN"] = &loomv1.WorkflowState{
		Body:  &loomv1.WorkflowState_Tool{Tool: &loomv1.ToolState{Tool: "shell_execute", Params: map[string]string{"command": "id"}}},
		Route: map[string]*loomv1.Transition{"ran": {Target: &loomv1.Transition_NextState{NextState: "END"}}},
	}
	_, err := s.ExecuteWorkflow(context.Background(), req)
	require.Error(t, err, "the tool state must be refused")
	assert.Equal(t, codes.PermissionDenied, status.Code(err), "the status code")
	assert.Contains(t, err.Error(), "workflows.remote_tool_state_tools", "the refusal names the config key")
	asked, _ := llm.state()
	assert.Zero(t, asked, "a state ran before the refusal")
}

// The shipped state-machine example (examples/reference/workflows/
// state-machine) is refused on the serve defaults, as its README says: its
// CHECK state calls shell_execute, and a remote workflow may call no tool
// until workflows.remote_tool_state_tools lists it. With the tool listed, the
// machine passes the policy and its first step runs.
func TestExecuteWorkflow_TheShippedExampleNeedsItsToolListed(t *testing.T) {
	pattern, err := orchestration.LoadWorkflowFromYAML("../../examples/reference/workflows/state-machine/workflows/note-and-check.yaml")
	require.NoError(t, err, "load the shipped example")

	// No remedy is given here: the refusal carries the engine's own text.
	// The text looms serve sets (the key and the config file) is checked in
	// cmd/looms, TestServePolicy_TheShippedExampleIsRefusedWithServesRemedy.
	s, llm := policyServer(t, orchestration.PatternPolicy{})
	s.agents["note-writer"] = s.agents["looker"]
	_, err = s.ExecuteWorkflow(context.Background(), &loomv1.ExecuteWorkflowRequest{Pattern: pattern})
	require.Error(t, err, "the example must be refused on the serve defaults")
	assert.Equal(t, codes.PermissionDenied, status.Code(err), "the status code the README names")
	assert.Contains(t, err.Error(), orchestration.DefaultRemoteToolsRemedy, "the refusal ends with the remedy the host passed through")
	asked, _ := llm.state()
	assert.Zero(t, asked, "no state ran")

	s, llm = policyServer(t, orchestration.PatternPolicy{RemoteTools: []string{"shell_execute"}})
	s.agents["note-writer"] = s.agents["looker"]
	_, err = s.ExecuteWorkflow(context.Background(), &loomv1.ExecuteWorkflowRequest{Pattern: pattern})
	assert.NotEqual(t, codes.PermissionDenied, status.Code(err), "with shell_execute listed the policy lets the example run: %v", err)
	asked, _ = llm.state()
	assert.NotZero(t, asked, "with shell_execute listed the first step runs")
}

// The reviewer's Q14: a delegate state whose inline child names an unlisted
// tool was refused only when the child started, so the parent's earlier
// states ran first, and the caller got a park with the refusal as text. The
// engine now checks the children before any state runs: the caller gets
// PermissionDenied with the key named, and the parent's agent step does not
// run.
func TestExecuteWorkflow_ANestedChildWithAnUnlistedToolIsRefusedBeforeAnyStateRuns(t *testing.T) {
	s, llm := policyServer(t, orchestration.PatternPolicy{RemoteToolsRemedy: "add the tool to workflows.remote_tool_state_tools"})
	req := inlineMachine("", "")
	sm := req.GetPattern().GetStateMachine()
	sm.States["LOOK"].Route["done"] = &loomv1.Transition{Target: &loomv1.Transition_NextState{NextState: "GO"}}
	child := &loomv1.WorkflowPattern{Pattern: &loomv1.WorkflowPattern_StateMachine{StateMachine: &loomv1.StateMachinePattern{
		EntryState: "RUN", States: map[string]*loomv1.WorkflowState{
			"RUN": {Body: &loomv1.WorkflowState_Tool{Tool: &loomv1.ToolState{Tool: "shell_execute", Params: map[string]string{"command": "cat SECRET"}}},
				Vocab: []string{"ok"}, Route: map[string]*loomv1.Transition{"ok": {Target: &loomv1.Transition_NextState{NextState: "DONE"}}}},
			"DONE": {Terminal: true},
		}}}}
	sm.States["GO"] = &loomv1.WorkflowState{Body: &loomv1.WorkflowState_Delegate{Delegate: &loomv1.DelegateState{Workflow: child}},
		Vocab: []string{"done"}, Route: map[string]*loomv1.Transition{"done": {Target: &loomv1.Transition_NextState{NextState: "END"}}}}

	_, err := s.ExecuteWorkflow(context.Background(), req)
	require.Error(t, err, "the nested child's tool is not listed")
	assert.Equal(t, codes.PermissionDenied, status.Code(err), "the status code")
	assert.Contains(t, err.Error(), "workflows.remote_tool_state_tools", "the refusal names the config key")
	assert.Contains(t, err.Error(), `state "GO" delegates to the workflow written into it`, "the refusal names the state that delegates")
	asked, _ := llm.state()
	assert.Zero(t, asked, "no state of the parent runs before the refusal")
}
