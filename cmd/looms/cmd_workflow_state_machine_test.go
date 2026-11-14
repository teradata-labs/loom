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

package main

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
	"google.golang.org/protobuf/proto"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/agent"
	loomconfig "github.com/teradata-labs/loom/pkg/config"
	llmtypes "github.com/teradata-labs/loom/pkg/llm/types"
	"github.com/teradata-labs/loom/pkg/observability"
	"github.com/teradata-labs/loom/pkg/orchestration"
	"github.com/teradata-labs/loom/pkg/shuttle"
	"github.com/teradata-labs/loom/pkg/storage/backend"
)

// sampleMachineDir is the shipped state-machine sample, relative to this
// package.
var sampleMachineDir = filepath.Join("..", "..", "examples", "reference", "workflows", "state-machine")

// noteLLM is a scripted model for the sample: every turn writes one sentence
// and ends with the signal "written". It records what each turn was told.
type noteLLM struct {
	mu   sync.Mutex
	told []string
}

func (m *noteLLM) Name() string  { return "scripted" }
func (m *noteLLM) Model() string { return "scripted-note" }

func (m *noteLLM) Chat(_ context.Context, messages []llmtypes.Message, _ []shuttle.Tool) (*llmtypes.LLMResponse, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(messages) > 0 {
		m.told = append(m.told, messages[len(messages)-1].Content)
	}
	return &llmtypes.LLMResponse{
		Content:    "A state-machine workflow routes on the signal each step ends with.\n" + `{"signal":"written"}`,
		StopReason: "end_turn",
		Usage:      llmtypes.Usage{InputTokens: 10, OutputTokens: 10, TotalTokens: 20},
	}, nil
}

func (m *noteLLM) turns() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.told...)
}

// installSampleAgents copies the sample's agent files into the
// $LOOM_DATA_DIR/agents that the runtime loads from.
func installSampleAgents(t *testing.T) {
	t.Helper()
	agentsDir := filepath.Join(loomconfig.GetLoomDataDir(), "agents")
	require.NoError(t, os.MkdirAll(agentsDir, 0o750), "create the agents directory")
	files, err := filepath.Glob(filepath.Join(sampleMachineDir, "agents", "*.yaml"))
	require.NoError(t, err, "list the sample agents")
	require.NotEmpty(t, files, "the sample ships its agents")
	for _, f := range files {
		raw, err := os.ReadFile(f) // #nosec G304 -- a fixed path in this repository
		require.NoError(t, err, "read %s", f)
		require.NoError(t, os.WriteFile(filepath.Join(agentsDir, filepath.Base(f)), raw, 0o600), "install %s", f)
	}
}

// startSampleRuntime loads the shipped sample machine the way
// `looms workflow validate` and `looms workflow run` do, and starts the run's
// runtime with the scripted model. It returns the runtime and the pattern.
func startSampleRuntime(t *testing.T, llm agent.LLMProvider) (*workflowRuntime, *loomv1.WorkflowPattern) {
	t.Helper()
	isolateWorkflowStorage(t)
	installSampleAgents(t)

	// `looms workflow validate` is LoadWorkflowFromYAML: the sample must pass it.
	pattern, err := orchestration.LoadWorkflowFromYAML(filepath.Join(sampleMachineDir, "workflows", "note-and-check.yaml"))
	require.NoError(t, err, "looms workflow validate must accept the sample")
	require.NotNil(t, pattern.GetStateMachine(), "the sample is a state machine")
	assert.Equal(t, "state-machine", getPatternType(pattern), "the CLI names the pattern")

	rt, err := newWorkflowRuntime()
	require.NoError(t, err, "newWorkflowRuntime")
	t.Cleanup(rt.Close)
	rt.newLLM = func() (agent.LLMProvider, string) { return llm, "scripted" }
	require.NoError(t, rt.startOrchestrator(pattern, false, true), "start the orchestrator as looms workflow run does for a file outside the saved-workflows folder")
	return rt, pattern
}

// TestWorkflowRun_StateMachineSampleWalksToDone runs the shipped sample, an
// agent state and a tool state joined by a route, through the code path of
// `looms workflow run`, with a scripted model. Before the CLI gave its agents
// an execution log and its orchestrator a tool executor, the run was refused
// with ErrNoEventLog before the first state.
func TestWorkflowRun_StateMachineSampleWalksToDone(t *testing.T) {
	llm := &noteLLM{}
	rt, pattern := startSampleRuntime(t, llm)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	require.NoError(t, rt.orchestrator.CanWalk(rt.runContext(ctx), pattern), "the CLI runtime can walk the sample")

	result, err := rt.orchestrator.ExecutePattern(rt.runContext(ctx), pattern)
	require.NoError(t, err, "the sample must walk to its terminal")
	require.NotNil(t, result, "a walk that ends returns a result")

	assert.Len(t, llm.turns(), 1, "only the agent state calls the model; the route and the tool state do not")
	assert.Contains(t, strings.Join(llm.turns(), "\n"), "Write one sentence", "the agent state was told its instructions")

	var states, signals []string
	for _, r := range result.GetAgentResults() {
		states = append(states, r.GetMetadata()["state_path"])
		signals = append(signals, r.GetMetadata()["signal"])
	}
	assert.Equal(t, []string{"WRITE", "CHECK"}, states, "the walk visits the agent state, then the tool state")
	assert.Equal(t, []string{"written", "checked"}, signals, "each state ends with the signal its route reads")
}

// TestWorkflowRun_StateMachineAgentsHaveAnEventLog pins the wiring the walk
// depends on: every agent the CLI builds for a state machine has an event log,
// and a tool named by no agent is refused before any state runs.
func TestWorkflowRun_StateMachineAgentsHaveAnEventLog(t *testing.T) {
	llm := &noteLLM{}
	rt, pattern := startSampleRuntime(t, llm)
	ctx := context.Background()

	ag, err := rt.orchestrator.GetAgent(ctx, "note-writer")
	require.NoError(t, err, "the sample's agent is registered")
	assert.True(t, ag.HasEventLog(), "looms workflow run must give a state machine's agents an event log")
	assert.True(t, ag.HasTool("shell_execute"), "the sample's agent has the tool its CHECK state calls")

	missing, ok := proto.Clone(pattern).(*loomv1.WorkflowPattern)
	require.True(t, ok, "clone the pattern")
	missing.GetStateMachine().GetStates()["CHECK"].GetTool().Tool = "no_such_tool"
	err = rt.orchestrator.CanWalk(ctx, missing)
	require.ErrorIs(t, err, orchestration.ErrNoAgentHasTool, "a tool that no agent has is refused before the walk")
	assert.Empty(t, llm.turns(), "no state runs when the machine is refused")
}

// TestWorkflowExecutionLog covers when `looms workflow run` turns the
// execution log on, and that a run that needs it and cannot have it fails
// with a message that names the cause.
func TestWorkflowExecutionLog(t *testing.T) {
	isolateWorkflowStorage(t)
	migrateWorkflowStorage(t)
	sb, err := backend.NewStorageBackend(context.Background(), config.BuildProtoStorageConfig(), observability.NewNoOpTracer())
	require.NoError(t, err, "open the test storage backend")
	t.Cleanup(func() { _ = sb.Close() })

	machine := &loomv1.WorkflowPattern{Pattern: &loomv1.WorkflowPattern_StateMachine{StateMachine: &loomv1.StateMachinePattern{}}}
	pipeline := &loomv1.WorkflowPattern{Pattern: &loomv1.WorkflowPattern_Pipeline{Pipeline: &loomv1.PipelinePattern{}}}
	unusable := errors.New("connection refused")

	tests := []struct {
		name       string
		pattern    *loomv1.WorkflowPattern
		enabled    bool
		storageErr error
		wantLog    bool
		wantErr    string
	}{
		{name: "a pipeline with the setting off has none", pattern: pipeline},
		{name: "a state machine always has one", pattern: machine, wantLog: true},
		{name: "execution_log.enabled gives a pipeline one", pattern: pipeline, enabled: true, wantLog: true},
		{name: "a state machine with no usable storage is an error", pattern: machine, storageErr: unusable,
			wantErr: "a state-machine workflow runs one turn at a time per session"},
		{name: "execution_log.enabled with no usable storage is an error", pattern: pipeline, enabled: true, storageErr: unusable,
			wantErr: "execution_log.enabled is set"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			config.ExecutionLog.Enabled = tt.enabled
			t.Cleanup(func() { config.ExecutionLog.Enabled = false })

			got, err := workflowExecutionLog(tt.pattern, sb, tt.storageErr)
			if tt.wantErr != "" {
				require.Error(t, err, "the run must fail before any agent is built")
				assert.ErrorContains(t, err, tt.wantErr, "the error says why the log is needed")
				assert.ErrorIs(t, err, tt.storageErr, "the error keeps its cause")
				return
			}
			require.NoError(t, err, "a usable backend gives the log")
			assert.Equal(t, tt.wantLog, got != nil, "whether the run has an execution log")
		})
	}
}

// TestServeEventLogRemedy pins the text `looms serve` ends a state machine's
// refusal with: the key, the file, the environment variable and the restart.
func TestServeEventLogRemedy(t *testing.T) {
	t.Setenv("LOOM_DATA_DIR", t.TempDir())
	tests := []struct {
		name, file, want string
	}{
		{name: "the file serve loaded", file: "/etc/loom/looms.yaml", want: "/etc/loom/looms.yaml"},
		{name: "no file: the first place serve looks", file: "", want: filepath.Join(loomconfig.GetLoomDataDir(), "looms.yaml")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := serveEventLogRemedy(tt.file)
			assert.Contains(t, got, "execution_log.enabled: true", "the remedy names the key")
			assert.Contains(t, got, tt.want, "the remedy names the file")
			assert.Contains(t, got, "LOOM_EXECUTION_LOG_ENABLED=true", "the remedy names the environment variable")
			assert.Contains(t, got, "restart looms serve", "the setting is read at startup")
		})
	}
}
