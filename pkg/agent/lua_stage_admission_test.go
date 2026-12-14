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

package agent

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	llmtypes "github.com/teradata-labs/loom/pkg/llm/types"
	"github.com/teradata-labs/loom/pkg/luasandbox"
	"github.com/teradata-labs/loom/pkg/shuttle"
)

// W6.2.5: the server-stage tool projection and the bridge admission. A pipeline
// stage runs its agent through Agent.Chat / ChatWithProgress
// (pkg/orchestration.PipelineExecutor.runStageAgent), the same conversation
// loop exercised here, so these are the stage path's guarantees: a hidden tool
// stays hidden to a script, every nested call is admitted individually, and an
// unknown nested name can never register a tool.

func stageLoopAgent(t *testing.T, script string, hook *luaRecordingHook, hidden []string, tools ...shuttle.Tool) (*Agent, *luaTestTool) {
	t.Helper()
	llm := &mockToolCallingLLM{responses: []mockLLMResponse{
		{toolCalls: []llmtypes.ToolCall{{ID: "call_lua", Name: RunLuaToolName, Input: map[string]interface{}{"script": script}}}},
		{content: "done"},
	}}
	checker := shuttle.NewPermissionChecker(shuttle.PermissionConfig{DisabledTools: hidden})
	cfg := DefaultConfig()
	cfg.PatternConfig = DefaultPatternConfig()
	cfg.PatternConfig.UseLLMClassifier = false
	ag := NewAgent(&mockBackend{}, llm, WithConfig(cfg), WithPermissionChecker(checker),
		WithAdmissionHooks(shuttle.NewChain([]shuttle.Hook{hook}, nil, nil)))
	var hiddenTool *luaTestTool
	for _, tool := range tools {
		ag.RegisterTool(tool)
		if lt, ok := tool.(*luaTestTool); ok && len(hidden) > 0 && lt.name == hidden[0] {
			hiddenTool = lt
		}
	}
	require.NoError(t, ag.RegisterRunLuaTool(RunLuaToolOptions{
		Policy: staticLuaPolicy(luasandbox.Policy{}),
		Gate:   luasandbox.NewGate(2, 1),
	}))
	return ag, hiddenTool
}

func luaExecFrom(t *testing.T, resp *Response) *shuttle.Result {
	t.Helper()
	for _, te := range resp.ToolExecutions {
		if te.ToolName == RunLuaToolName {
			require.NotNil(t, te.Result)
			return te.Result
		}
	}
	t.Fatal("no run_lua execution in the response")
	return nil
}

func TestStageAdmission_HiddenToolStaysHiddenAndNestedCallsAreAdmittedIndividually(t *testing.T) {
	hook := &luaRecordingHook{}
	script := `local a = tools.must("read_note", {q = "a"})
local h = tools.call("hidden_note", {})
local b = tools.must("read_note", {q = "b"})
return {a.echo, h.error.code, b.echo}`
	read := &luaTestTool{name: "read_note"}
	ag, hidden := stageLoopAgent(t, script, hook, []string{"hidden_note"}, read, &luaTestTool{name: "hidden_note"})

	resp, err := ag.Chat(context.Background(), "stage-session", "collect")
	require.NoError(t, err)
	res := luaExecFrom(t, resp)
	require.True(t, res.Success, "%+v", res.Error)
	assert.Equal(t, []any{"a", luasandbox.CodeToolNotVisible, "b"}, res.Data)
	assert.EqualValues(t, 0, hidden.runs.Load(), "a hidden tool never runs from a script")
	assert.EqualValues(t, 2, read.runs.Load())

	// The admission hook saw the run_lua call and each visible nested call by
	// name. The bridge evaluates the chain twice per nested call — once in
	// Preflight with any approval grant hidden, once in ExecuteWithTool under
	// the deny grant — so two visible calls are four evaluations, none of them
	// skipped or batched. The hidden call was refused as not visible before
	// admission and never reached the hook.
	seen := hook.calls()
	assert.Contains(t, seen, RunLuaToolName)
	assert.Equal(t, 4, countOf(seen, "read_note"), "each nested call is admitted individually (preflight + execute): %v", seen)
	assert.Equal(t, 0, countOf(seen, "hidden_note"), "a not-visible call never reaches admission: %v", seen)
}

func TestStageAdmission_UnknownNestedNamesRegisterNothing(t *testing.T) {
	hook := &luaRecordingHook{}
	var calls []string
	for i := 0; i < 25; i++ {
		calls = append(calls, fmt.Sprintf(`tools.call("mcp_remote_tool_%d", {})`, i))
	}
	script := strings.Join(calls, "\n") + "\nreturn tools.call(\"mcp_remote_tool_0\", {}).error.code"
	ag, _ := stageLoopAgent(t, script, hook, nil, &luaTestTool{name: "read_note"})
	before := ag.tools.Count()

	resp, err := ag.Chat(context.Background(), "stage-session-2", "probe")
	require.NoError(t, err)
	res := luaExecFrom(t, resp)
	require.True(t, res.Success, "%+v", res.Error)
	assert.Equal(t, luasandbox.CodeToolNotVisible, res.Data)
	assert.Equal(t, before, ag.tools.Count(), "unknown nested names must not register tools")
	for _, n := range hook.calls() {
		assert.False(t, strings.HasPrefix(n, "mcp_remote_tool_"), "an unknown name never reaches admission: %s", n)
	}
}

func countOf(xs []string, want string) int {
	n := 0
	for _, x := range xs {
		if x == want {
			n++
		}
	}
	return n
}
