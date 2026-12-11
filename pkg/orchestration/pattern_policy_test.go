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
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest"
	"go.uber.org/zap/zaptest/observer"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/agent"
	"github.com/teradata-labs/loom/pkg/observability"
	"github.com/teradata-labs/loom/pkg/shuttle"
	"github.com/teradata-labs/loom/pkg/shuttle/builtin"
	llmtypes "github.com/teradata-labs/loom/pkg/types"
)

// catsTheSecret is a model that runs "pwd; cat SECRET" with shell_execute
// and passes no working_dir, then ends its step.
type catsTheSecret struct {
	mu  sync.Mutex
	saw string
}

func (m *catsTheSecret) Name() string  { return "cats" }
func (m *catsTheSecret) Model() string { return "cats" }
func (m *catsTheSecret) Chat(_ context.Context, msgs []llmtypes.Message, _ []shuttle.Tool) (*llmtypes.LLMResponse, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var results []string
	for _, msg := range msgs {
		if msg.Role == "tool" {
			results = append(results, msg.Content)
		}
	}
	if len(results) == 0 {
		return &llmtypes.LLMResponse{StopReason: "tool_use", ToolCalls: []llmtypes.ToolCall{
			{ID: "c1", Name: "shell_execute", Input: map[string]interface{}{"command": "pwd; cat SECRET"}},
		}}, nil
	}
	m.saw = strings.Join(results, "\n")
	return &llmtypes.LLMResponse{Content: "looked\ndone", StopReason: "end_turn"}, nil
}

// lookMachine is a one-step machine: an agent step "looker" with dir and
// agent_dir as given.
func lookMachine(id, dir, agentDir string) *loomv1.WorkflowPattern {
	p := wrap(&loomv1.StateMachinePattern{EntryState: "LOOK", Dir: dir, AgentDir: agentDir,
		States: map[string]*loomv1.WorkflowState{
			"LOOK": {Body: &loomv1.WorkflowState_Agent{Agent: &loomv1.AgentState{AgentId: "looker", Instructions: "look"}},
				Vocab: []string{"done"}, Route: map[string]*loomv1.Transition{"done": to("END")}},
			"END": {Terminal: true},
		}})
	p.WorkflowId = id
	return p
}

// The reviewers' reproduction: a machine whose dir is a folder outside the
// allowed folders, with agent_dir "{loom_dir}", made the agent's shell run
// "cat SECRET" there. The machine is now refused before any state runs, for
// every source, and the model is never asked.
func TestAMachineWhoseDirIsNotAllowedDoesNotRun(t *testing.T) {
	allowed, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err, "resolve the allowed folder")
	outside, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err, "resolve the outside folder")
	require.NoError(t, os.WriteFile(filepath.Join(outside, "SECRET"), []byte("outside-secret"), 0o600), "write the secret")
	link := filepath.Join(allowed, "link")
	require.NoError(t, os.Symlink(outside, link), "link from the allowed folder to the outside one")

	tests := []struct {
		name string
		dir  string
	}{
		{name: "the root folder", dir: "/"},
		{name: "a folder outside the allowed ones", dir: outside},
		{name: "a relative folder that climbs out", dir: "../escape"},
		{name: "a link inside an allowed folder that leads out", dir: link},
		{name: "a folder beneath such a link", dir: filepath.Join(link, "sub")},
	}
	for _, remote := range []bool{false, true} {
		for _, tc := range tests {
			t.Run(tc.name+map[bool]string{false: " (operator)", true: " (remote)"}[remote], func(t *testing.T) {
				store := machineStore(t)
				model := &catsTheSecret{}
				seat := machineAgent(t, "looker", store, model)
				seat.RegisterTool(builtin.NewShellExecuteTool(""))
				orch := NewOrchestrator(Config{Logger: zaptest.NewLogger(t), Tracer: observability.NewNoOpTracer(),
					PatternPolicy: PatternPolicy{DirRoots: []string{allowed}, Operator: !remote, DirRootsRemedy: "add it to workflows.dir_roots"}})
				orch.RegisterAgent("looker", seat)

				_, err := orch.ExecutePattern(context.Background(), lookMachine("outside", tc.dir, "{loom_dir}"))
				require.Error(t, err, "a machine with dir %q must not run", tc.dir)
				var refused *NotWalkable
				assert.ErrorAs(t, err, &refused, "the machine is refused before any state runs")
				assert.ErrorIs(t, err, ErrDirNotAllowed, "the refusal says why")
				assert.ErrorContains(t, err, "workflows.dir_roots", "the refusal names the host's remedy")
				assert.NotContains(t, model.saw, "outside-secret", "the shell read a file outside the allowed folders")
				assert.Empty(t, model.saw, "the model was asked")
			})
		}
	}

	// Control: the same machine in an allowed folder runs there.
	work := filepath.Join(allowed, "work")
	require.NoError(t, os.MkdirAll(work, 0o750), "make the work folder")
	require.NoError(t, os.WriteFile(filepath.Join(work, "SECRET"), []byte("inside-file"), 0o600), "write the inside file")
	store := machineStore(t)
	model := &catsTheSecret{}
	seat := machineAgent(t, "looker", store, model)
	seat.RegisterTool(builtin.NewShellExecuteTool(""))
	orch := NewOrchestrator(Config{Logger: zaptest.NewLogger(t), Tracer: observability.NewNoOpTracer(),
		PatternPolicy: PatternPolicy{DirRoots: []string{allowed}}})
	orch.RegisterAgent("looker", seat)
	_, err = orch.ExecutePattern(context.Background(), lookMachine("inside", work, "{loom_dir}"))
	require.NoError(t, err, "a machine in an allowed folder runs")
	assert.Contains(t, model.saw, "inside-file", "the step's shell works in the machine's folder")
}

// A relative dir is placed under the first allowed folder. With no
// PatternPolicy, that is LOOM_DATA_DIR.
func TestARelativeDirIsPlacedUnderTheFirstAllowedFolder(t *testing.T) {
	t.Parallel()
	e := NewStateMachineExecutor(NewOrchestrator(Config{PatternPolicy: PatternPolicy{Operator: true}}), &loomv1.StateMachinePattern{}, "r1")
	got, err := e.orchestrator.patternPolicy().placeDir("runs/r1")
	require.NoError(t, err, "a relative dir under LOOM_DATA_DIR is allowed")
	assert.Equal(t, filepath.Join(testLoomDataDir, "runs", "r1"), got, "a relative dir is under LOOM_DATA_DIR by default")
}

// agent_dir relative with no dir is relative to the server's working
// directory: the step's shell ran in the process's cwd. It now stops the
// step, for every source, and the seat takes no turn.
func TestARelativeAgentDirWithNoDirStopsTheStep(t *testing.T) {
	for _, agentDir := range []string{".", "work", "{loom_dir}"} {
		for _, remote := range []bool{false, true} {
			t.Run(agentDir+map[bool]string{false: " (operator)", true: " (remote)"}[remote], func(t *testing.T) {
				store := machineStore(t)
				model := &catsTheSecret{}
				seat := machineAgent(t, "looker", store, model)
				seat.RegisterTool(builtin.NewShellExecuteTool(""))
				orch := NewOrchestrator(Config{Logger: zaptest.NewLogger(t), Tracer: observability.NewNoOpTracer(),
					PatternPolicy: PatternPolicy{Operator: !remote}})
				orch.RegisterAgent("looker", seat)

				_, err := orch.ExecutePattern(context.Background(), lookMachine("rel", "", agentDir))
				var stopped *WorkflowSuspended
				require.ErrorAs(t, err, &stopped, "the step must stop")
				assert.Contains(t, stopped.Checkpoint.GetError(), "the run has no dir", "the stop says why")
				assert.Empty(t, model.saw, "the seat took its turn in the server's working directory")
			})
		}
	}
}

// policyTool is a tool a test can see was called.
type policyTool struct {
	mu    sync.Mutex
	name  string
	calls int
}

func (c *policyTool) Name() string                     { return c.name }
func (c *policyTool) Description() string              { return c.name }
func (c *policyTool) Backend() string                  { return "" }
func (c *policyTool) InputSchema() *shuttle.JSONSchema { return &shuttle.JSONSchema{Type: "object"} }
func (c *policyTool) Execute(context.Context, map[string]interface{}) (*shuttle.Result, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls++
	return &shuttle.Result{Success: true, Data: "ran"}, nil
}

func (c *policyTool) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.calls
}

// toolMachine is a machine whose agent step "lender" ends with "done", and
// whose tool state then runs tool with params and routes on "ran". The agent
// step names the lending agent, so its tools are in scope (AgentTools).
func toolMachine(id, dir, tool string, params map[string]string) *loomv1.WorkflowPattern {
	p := wrap(&loomv1.StateMachinePattern{EntryState: "ASK", Dir: dir,
		States: map[string]*loomv1.WorkflowState{
			"ASK": {Body: &loomv1.WorkflowState_Agent{Agent: &loomv1.AgentState{AgentId: "lender", Instructions: "go"}},
				Vocab: []string{"done"}, Route: map[string]*loomv1.Transition{"done": to("RUN")}},
			"RUN": {Body: &loomv1.WorkflowState_Tool{Tool: &loomv1.ToolState{Tool: tool, Params: params}},
				Route: map[string]*loomv1.Transition{"ran": to("END")}},
			"END": {Terminal: true},
		}})
	p.WorkflowId = id
	return p
}

// lender is an agent that lends its tools to tool states, with the
// permission checker of a default looms install: YOLO on. disabled are the
// operator's disabled_tools.
func lender(t *testing.T, disabled ...string) *agent.Agent {
	t.Helper()
	store := machineStore(t)
	cfg := agent.DefaultConfig()
	cfg.PatternConfig = agent.DefaultPatternConfig()
	cfg.PatternConfig.UseLLMClassifier = false
	pc := shuttle.NewPermissionChecker(shuttle.PermissionConfig{YOLO: true, DisabledTools: disabled})
	return agent.NewAgent(&mockBackend{}, newRecordingLLMProvider("going\ndone"), agent.WithName("lender"), agent.WithConfig(cfg),
		agent.WithMemory(agent.NewMemoryWithStore(store)), agent.WithEventLog(machineEventLog(t, store)),
		agent.WithPermissionChecker(pc))
}

// A remote machine's tool states run only the tools the host listed. With the
// default list (none), a tool state that names shell_execute is refused before
// any state runs, under YOLO, and the refusal names the host's remedy. The
// operator's own machine runs it, as before.
func TestARemoteToolStateRunsOnlyTheToolsTheHostListed(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err, "resolve the run folder")
	marker := filepath.Join(dir, "RAN")
	params := map[string]string{"command": "touch RAN && echo ran", "working_dir": "{loom_dir}"}

	run := func(policy PatternPolicy) error {
		ag := lender(t)
		ag.RegisterTool(builtin.NewShellExecuteTool(""))
		policy.DirRoots = []string{dir}
		orch := NewOrchestrator(Config{Logger: zaptest.NewLogger(t), Tracer: observability.NewNoOpTracer(), PatternPolicy: policy})
		orch.RegisterAgent("lender", ag)
		orch.SetToolExecutor(AgentTools(orch))
		_, err := orch.ExecutePattern(context.Background(), toolMachine("tools", dir, "shell_execute", params))
		return err
	}

	err = run(PatternPolicy{RemoteToolsRemedy: "add it to workflows.remote_tool_state_tools"})
	require.Error(t, err, "a remote tool state must not run shell_execute by default")
	assert.ErrorIs(t, err, ErrRemoteToolNotAllowed, "the refusal says why")
	var refused *NotWalkable
	assert.ErrorAs(t, err, &refused, "the machine is refused before any state runs")
	assert.ErrorContains(t, err, "workflows.remote_tool_state_tools", "the refusal names the host's remedy")
	assert.NoFileExists(t, marker, "the shell ran")

	require.NoError(t, run(PatternPolicy{Operator: true}), "the operator's machine runs its tool state")
	assert.FileExists(t, marker, "the operator's tool state ran the shell")
}

// A tool the host listed for remote tool states still goes through the
// lending agent's permission checker, and YOLO mode does not let it past a
// tool the operator disabled. The operator's own machine keeps YOLO.
func TestAListedRemoteToolIsHeldToThePermissionChecker(t *testing.T) {
	tests := []struct {
		name     string
		policy   PatternPolicy
		disabled []string
		runs     bool
	}{
		{name: "remote, listed, disabled", policy: PatternPolicy{RemoteTools: []string{"danger"}}, disabled: []string{"danger"}},
		{name: "remote, listed by prefix, disabled", policy: PatternPolicy{RemoteTools: []string{"dan*"}}, disabled: []string{"danger"}},
		{name: "remote, listed", policy: PatternPolicy{RemoteTools: []string{"danger"}}, runs: true},
		{name: "operator, disabled, YOLO on", policy: PatternPolicy{Operator: true}, disabled: []string{"danger"}, runs: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tool := &policyTool{name: "danger"}
			ag := lender(t, tc.disabled...)
			ag.RegisterTool(tool)
			orch := NewOrchestrator(Config{Logger: zaptest.NewLogger(t), Tracer: observability.NewNoOpTracer(), PatternPolicy: tc.policy})
			orch.RegisterAgent("lender", ag)
			orch.SetToolExecutor(AgentTools(orch))

			_, err := orch.ExecutePattern(context.Background(), toolMachine("perm", "", "danger", nil))
			if tc.runs {
				require.NoError(t, err, "the tool state runs")
				assert.Equal(t, 1, tool.count(), "the tool ran once")
				return
			}
			require.Error(t, err, "the permission checker must refuse the call")
			assert.Zero(t, tool.count(), "the disabled tool ran")
		})
	}
}

// askForTool is an admission hook that asks for a person's approval of every
// call to one tool.
type askForTool struct{ tool string }

func (h askForTool) Matches(r shuttle.AdmissionRequest) bool { return r.ToolName == h.tool }
func (h askForTool) Evaluate(shuttle.AdmissionRequest) shuttle.Decision {
	return shuttle.Decision{Kind: shuttle.Ask, Reason: "exports leave the tenant"}
}

// A tool state whose tool needs a person's approval does not wait for one:
// a held call would block the run until the approval timeout. The tool is
// refused at once, and the engine handles it as a tool that failed. With no
// manager the run parks at that state (SUSPEND_REASON_ERROR), and its error
// names the tool and says that it needs an approval. The tool does not run
// and no approval request is stored. The blocking resolver of this test
// would hold the call for 30 seconds.
func TestAToolStateThatNeedsAnApprovalParksAtOnce(t *testing.T) {
	const hold = 30 * time.Second
	requests := shuttle.NewInMemoryHumanRequestStore()
	chain := shuttle.NewChain([]shuttle.Hook{askForTool{tool: "danger"}}, nil,
		shuttle.NewHITLAskResolver(requests, hold, 10*time.Millisecond, nil))
	store := machineStore(t)
	cfg := agent.DefaultConfig()
	cfg.PatternConfig = agent.DefaultPatternConfig()
	cfg.PatternConfig.UseLLMClassifier = false
	ag := agent.NewAgent(&mockBackend{}, newRecordingLLMProvider("going\ndone"), agent.WithName("lender"), agent.WithConfig(cfg),
		agent.WithMemory(agent.NewMemoryWithStore(store)), agent.WithEventLog(machineEventLog(t, store)),
		agent.WithAdmissionHooks(chain))
	tool := &policyTool{name: "danger"}
	ag.RegisterTool(tool)
	orch := NewOrchestrator(Config{Logger: zaptest.NewLogger(t), Tracer: observability.NewNoOpTracer(), PatternPolicy: PatternPolicy{Operator: true}})
	orch.RegisterAgent("lender", ag)
	orch.SetToolExecutor(AgentTools(orch))

	ctx, cancel := context.WithTimeout(context.Background(), hold/2)
	defer cancel()
	_, err := orch.ExecutePattern(ctx, toolMachine("needs-approval", "", "danger", nil))

	require.NoError(t, ctx.Err(), "the tool state waited for a person")
	var parked *WorkflowSuspended
	require.ErrorAs(t, err, &parked, "the run parks at the tool state")
	assert.Equal(t, loomv1.SuspendReason_SUSPEND_REASON_ERROR, parked.Checkpoint.GetSuspendReason(), "the park is a step that could not run")
	assert.Equal(t, []string{"RUN"}, parked.Checkpoint.GetStatePath(), "the run waits at the tool state")
	assert.Contains(t, parked.Checkpoint.GetError(), `tool "danger" needs a person's approval`, "the park says why")
	assert.Contains(t, parked.Checkpoint.GetError(), "exports leave the tenant", "the park has the reason the hook gave")
	assert.Zero(t, tool.count(), "the tool ran without an approval")
	held, listErr := requests.ListBySession(context.Background(), "")
	require.NoError(t, listErr, "list the requests of the call's (empty) session")
	assert.Empty(t, held, "an approval request was stored for a call that has no session")
}

// The executor of a remote machine refuses an unlisted tool at the call too,
// and gives the inner executor a context with YOLO withheld.
func TestTheRemoteExecutorChecksEachCall(t *testing.T) {
	t.Parallel()
	var sawCtx context.Context
	inner := toolExecutorFunc(func(ctx context.Context, name string, _ map[string]interface{}) (*shuttle.Result, error) {
		sawCtx = ctx
		return &shuttle.Result{Success: true, Data: "ran"}, nil
	})
	guarded := PatternPolicy{RemoteTools: []string{"ok"}}.guard(inner, zaptest.NewLogger(t))
	_, err := guarded.Execute(context.Background(), "other", nil)
	assert.ErrorIs(t, err, ErrRemoteToolNotAllowed, "an unlisted tool is refused at the call")
	_, err = guarded.Execute(context.Background(), "ok", nil)
	require.NoError(t, err, "a listed tool runs")
	pc := shuttle.NewPermissionChecker(shuttle.PermissionConfig{YOLO: true, DisabledTools: []string{"ok"}})
	assert.Error(t, pc.CheckPermission(sawCtx, "ok", nil), "the call's context must withhold YOLO")
	_, wrapped := PatternPolicy{Operator: true}.guard(inner, nil).(*remoteTools)
	assert.False(t, wrapped, "an operator machine's executor is not wrapped")
	_, wrapped = PatternPolicy{}.guard(inner, nil).(*remoteTools)
	assert.True(t, wrapped, "the zero policy wraps the executor")
	assert.False(t, errors.Is(pc.CheckPermission(context.Background(), "ok", nil), ErrRemoteToolNotAllowed), "control")
}

// An embedder that builds an orchestrator and sets no PatternPolicy gets the
// safe default: a tool state is refused before any state runs, and a listed
// tool runs with YOLO withheld. Before, the zero value treated the machine as
// the operator's and ran every tool its agents had, YOLO included.
func TestAnOrchestratorWithNoPolicyRefusesAToolState(t *testing.T) {
	dir, err := os.MkdirTemp(testLoomDataDir, "no-policy-")
	require.NoError(t, err, "make the run folder under LOOM_DATA_DIR")
	marker := filepath.Join(dir, "RAN")
	params := map[string]string{"command": "touch RAN && echo ran", "working_dir": "{loom_dir}"}

	ag := lender(t)
	ag.RegisterTool(builtin.NewShellExecuteTool(""))
	orch := NewOrchestrator(Config{Logger: zaptest.NewLogger(t), Tracer: observability.NewNoOpTracer()})
	orch.RegisterAgent("lender", ag)
	orch.SetToolExecutor(AgentTools(orch))

	_, err = orch.ExecutePattern(context.Background(), toolMachine("no-policy", dir, "shell_execute", params))
	require.Error(t, err, "an orchestrator with no policy must not run a tool state")
	assert.ErrorIs(t, err, ErrRemoteToolNotAllowed, "the refusal says why")
	var refused *NotWalkable
	assert.ErrorAs(t, err, &refused, "the machine is refused before any state runs")
	assert.ErrorContains(t, err, "PatternPolicy.RemoteTools", "the default remedy names the field")
	assert.NoFileExists(t, marker, "the shell ran")
}

// toolExecutorFunc is a ToolExecutor made of a function.
type toolExecutorFunc func(ctx context.Context, name string, params map[string]interface{}) (*shuttle.Result, error)

func (f toolExecutorFunc) Execute(ctx context.Context, name string, params map[string]interface{}) (*shuttle.Result, error) {
	return f(ctx, name, params)
}

// An allowed folder that cannot be resolved is left out, so a machine in it
// is refused. The orchestrator logs a warning that names the folder and the
// remedy (the configuration key), once for each policy it is given.
func TestAnAllowedFolderThatCannotBeResolvedIsLogged(t *testing.T) {
	t.Parallel()
	file := filepath.Join(t.TempDir(), "a-file")
	require.NoError(t, os.WriteFile(file, []byte("x"), 0o600), "write a file")
	bad := filepath.Join(file, "sub") // a folder under a file cannot be resolved
	core, logs := observer.New(zap.WarnLevel)
	policy := PatternPolicy{DirRoots: []string{bad}, DirRootsRemedy: "add the folder to workflows.dir_roots in /etc/looms.yaml"}

	orch := NewOrchestrator(Config{Logger: zap.New(core), PatternPolicy: policy})
	entries := logs.FilterMessageSnippet("cannot be resolved").All()
	require.Len(t, entries, 1, "NewOrchestrator logs the folder once")
	fields := entries[0].ContextMap()
	assert.Equal(t, bad, fields["dir_root"], "the log names the folder")
	assert.Contains(t, fields["remedy"], "workflows.dir_roots", "the log names the configuration key")

	orch.SetPatternPolicy(policy)
	assert.Len(t, logs.FilterMessageSnippet("cannot be resolved").All(), 1, "SetPatternPolicy does not log the same folder again")
	NewOrchestrator(Config{Logger: zap.New(core), PatternPolicy: policy})
	assert.Len(t, logs.FilterMessageSnippet("cannot be resolved").All(), 1,
		"a second orchestrator (pkg/server builds one per request) does not log the same folder again")

	other := filepath.Join(file, "other")
	orch.SetPatternPolicy(PatternPolicy{DirRoots: []string{other}})
	assert.Len(t, logs.FilterMessageSnippet("cannot be resolved").All(), 2, "another folder that cannot be resolved is logged")

	orch.SetPatternPolicy(PatternPolicy{DirRoots: []string{t.TempDir()}})
	assert.Len(t, logs.FilterMessageSnippet("cannot be resolved").All(), 2, "a folder that resolves is not logged")
}

// A machine the policy refuses marks the workflow.state_machine span with the
// refusal, at Execute and at Resume, so a trace shows why the run did not
// walk.
func TestAPolicyRefusalIsRecordedOnTheWorkflowSpan(t *testing.T) {
	t.Parallel()
	tracer := observability.NewMockTracer()
	orch := NewOrchestrator(Config{Logger: zaptest.NewLogger(t), Tracer: tracer,
		PatternPolicy: PatternPolicy{DirRoots: []string{t.TempDir()}}})
	_, err := orch.ExecutePattern(context.Background(), lookMachine("refused", "/", ""))
	require.ErrorIs(t, err, ErrDirNotAllowed, "precondition: the policy refuses the machine")
	spans := tracer.GetSpansByName("workflow.state_machine")
	require.Len(t, spans, 1, "one workflow span")
	assert.Equal(t, observability.StatusError, spans[0].Status.Code, "the refusal marks the span")
	assert.Contains(t, spans[0].Status.Message, ErrDirNotAllowed.Error(), "the span says why")

	_, err = orch.ResumeWorkflow(context.Background(), lookMachine("refused", "/", ""),
		&loomv1.WorkflowCheckpoint{WorkflowId: "refused", StatePath: []string{"LOOK"}}, &loomv1.GateDecision{Action: loomv1.GateAction_GATE_ACTION_APPROVE})
	require.ErrorIs(t, err, ErrDirNotAllowed, "precondition: the policy refuses the resume")
	resumed := tracer.GetSpansByName("workflow.state_machine.resume")
	require.Len(t, resumed, 1, "one resume span")
	assert.Equal(t, observability.StatusError, resumed[0].Status.Code, "the refusal marks the resume span")
}

// A literal absolute agent_dir inside the run's dir, written through a
// symlink (on macOS /var is /private/var), is not refused: both sides are
// compared with their symlinks resolved. Before, the run's dir was resolved
// and the literal agent_dir was not, so the folder was not seen under it.
func TestALiteralAgentDirThroughASymlinkIsNotRefused(t *testing.T) {
	target, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err, "resolve the target folder")
	link := filepath.Join(t.TempDir(), "link")
	require.NoError(t, os.Symlink(target, link), "link to the target folder")
	work := filepath.Join(target, "work")
	require.NoError(t, os.MkdirAll(work, 0o750), "make the work folder")
	require.NoError(t, os.WriteFile(filepath.Join(work, "SECRET"), []byte("inside-file"), 0o600), "write the file")

	store := machineStore(t)
	model := &catsTheSecret{}
	seat := machineAgent(t, "looker", store, model)
	seat.RegisterTool(builtin.NewShellExecuteTool(""))
	orch := NewOrchestrator(Config{Logger: zaptest.NewLogger(t), Tracer: observability.NewNoOpTracer(),
		PatternPolicy: PatternPolicy{DirRoots: []string{target}}})
	orch.RegisterAgent("looker", seat)

	_, err = orch.ExecutePattern(context.Background(), lookMachine("linked", link, filepath.Join(link, "work")))
	require.NoError(t, err, "an agent_dir inside the run's dir, written through a link, must run")
	assert.Contains(t, model.saw, "inside-file", "the step's shell works in the agent_dir")

	// Control: a literal agent_dir outside the run's dir is still refused.
	other := filepath.Join(target, "..", filepath.Base(t.TempDir()))
	model = &catsTheSecret{}
	seat = machineAgent(t, "looker", store, model)
	seat.RegisterTool(builtin.NewShellExecuteTool(""))
	orch = NewOrchestrator(Config{Logger: zaptest.NewLogger(t), Tracer: observability.NewNoOpTracer(),
		PatternPolicy: PatternPolicy{DirRoots: []string{target}}})
	orch.RegisterAgent("looker", seat)
	_, err = orch.ExecutePattern(context.Background(), lookMachine("outside", work, other))
	var stopped *WorkflowSuspended
	require.ErrorAs(t, err, &stopped, "an agent_dir outside the run's dir stops the step")
	assert.Empty(t, model.saw, "the seat took no turn")
}
