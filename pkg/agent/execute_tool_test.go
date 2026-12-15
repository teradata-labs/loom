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
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/teradata-labs/loom/pkg/shuttle"
)

// executeToolHold is how long the blocking resolver of these tests would hold
// a call that reached it. A call that takes less than executeToolAtOnce did
// not reach it.
const (
	executeToolHold   = 3 * time.Second
	executeToolAtOnce = 1 * time.Second
)

// executeToolAgent is an agent whose admission chain has hooks and the
// blocking HITL resolver, as looms serve wires it when approvals are not
// parked. The store is the one the resolver writes a held call to.
func executeToolAgent(t *testing.T, hooks ...shuttle.Hook) (*Agent, *shuttle.InMemoryHumanRequestStore) {
	t.Helper()
	store := shuttle.NewInMemoryHumanRequestStore()
	chain := shuttle.NewChain(hooks, nil,
		shuttle.NewHITLAskResolver(store, executeToolHold, 10*time.Millisecond, nil))
	cfg := DefaultConfig()
	cfg.PatternConfig = DefaultPatternConfig()
	cfg.PatternConfig.UseLLMClassifier = false
	ag := NewAgent(&mockBackend{}, &mockSimpleLLM{}, WithConfig(cfg), WithAdmissionHooks(chain))
	return ag, store
}

// ExecuteTool is the path of a state machine's tool state: no model made the
// call, and a call held for a person would block the run. A call that needs an
// approval is refused at once with approval_required. It does not go to the
// blocking resolver, no request is stored, and the tool does not run. An
// approval that the caller's context carries for another call does not cover
// it. A denied tool is refused with the deny's reason, and an allowed tool
// runs.
func TestExecuteToolRefusesACallThatNeedsAnApprovalAtOnce(t *testing.T) {
	tests := []struct {
		name string
		// hooks are the admission hooks on the tool "export_csv".
		hooks []shuttle.Hook
		// grant is an approval the caller's context carries, or nil.
		grant *shuttle.AskGrant
		// wantCode is the error code of the refusal; empty means the tool runs.
		wantCode string
		// wantText is a part of the refusal's message.
		wantText string
	}{
		{
			name:     "a tool that needs an approval is refused",
			hooks:    []shuttle.Hook{scopedAskHook{tool: "export_csv"}},
			wantCode: ToolApprovalRequiredCode,
			wantText: "export_csv",
		},
		{
			// The refusal carries the hook's reason: the context's approval is
			// hidden before the call is judged, so the hook's Ask is what is
			// reported, and not an Ask the approval already answered.
			name:     "an approval of another call in the context does not cover it",
			hooks:    []shuttle.Hook{reasonGrantAskHook{tool: "export_csv", reason: cardReasonDestination, grant: cardGrantDestination}},
			grant:    &shuttle.AskGrant{Approved: true},
			wantCode: ToolApprovalRequiredCode,
			wantText: cardReasonDestination,
		},
		{
			name:     "a denied tool is refused with the reason of the deny",
			hooks:    []shuttle.Hook{scopedDenyHook{tool: "export_csv"}},
			wantCode: "permission_denied",
			wantText: "denied by policy",
		},
		{
			name:  "a tool that no hook matches runs",
			hooks: []shuttle.Hook{scopedAskHook{tool: "another_tool"}},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ag, store := executeToolAgent(t, tc.hooks...)
			tool := &grantRecordingTool{name: "export_csv"}
			ag.RegisterTool(tool)
			ctx := context.Background()
			if tc.grant != nil {
				ctx = shuttle.ContextWithAskGrant(ctx, tc.grant)
			}

			start := time.Now()
			res, err := ag.ExecuteTool(ctx, "export_csv", map[string]interface{}{"v": "w"})
			took := time.Since(start)

			require.NoError(t, err, "a refusal is a result, not an error")
			require.NotNil(t, res, "the call has a result")
			assert.Less(t, took, executeToolAtOnce, "the call must not wait for a person")
			held, listErr := store.ListBySession(context.Background(), "")
			require.NoError(t, listErr, "list the requests of the call's (empty) session")
			assert.Empty(t, held, "no approval request may be stored for a call that has no session")

			if tc.wantCode == "" {
				assert.True(t, res.Success, "the allowed tool runs")
				assert.Len(t, tool.seen(), 1, "the tool body ran once")
				return
			}
			assert.False(t, res.Success, "the call is refused")
			require.NotNil(t, res.Error, "a refusal says why")
			assert.Equal(t, tc.wantCode, res.Error.Code, "the code of the refusal")
			assert.Contains(t, res.Error.Message, tc.wantText, "the message of the refusal")
			assert.Empty(t, tool.seen(), "the tool body must not run")
			if tc.wantCode == ToolApprovalRequiredCode {
				assertApprovalRemedy(t, res.Error.Suggestion)
			}
		})
	}
}

// assertApprovalRemedy pins what the refusal of a call that needs an approval
// tells the operator to do. The narrow route is an agent state. Loom has no
// setting that allows a tool for one agent: on looms serve the hook bindings
// and tools.permissions.allowed_tools are server-wide, so the text must not
// tell the operator to allow the tool "for this agent", and must say that a
// change to the rule changes it for every agent. The text must also say what
// the agent state costs: on looms serve its call holds the run until a person
// answers or the approval timeout ends, because looms serve gives the chain
// the blocking resolver (shuttle.NewHITLAskResolver) and no host in this
// repository parks the turn (WithHITLPark).
func assertApprovalRemedy(t *testing.T, suggestion string) {
	t.Helper()
	for _, part := range []string{
		"make the step an agent state",
		"asks for the approval in a session",
		"On looms serve that call holds the run until a person answers (looms hitl respond) or tools.permissions.timeout_seconds ends (300 s when unset)",
		"no setting that allows a tool for one agent",
		"server-wide",
		"removes the approval for every agent",
		"tools.permissions.allowed_tools is server-wide too and does not answer a hook that asks",
	} {
		assert.Contains(t, suggestion, part, "the remedy of an approval refusal")
	}
	for _, part := range []string{"for this agent", "for that agent", "allow the tool"} {
		assert.NotContains(t, suggestion, part, "the remedy must not name a per-agent setting: loom has none")
	}
}

// lateAskHook allows the first evaluation of a call to its tool and asks for
// an approval on every later one: the state that a hook reads can change
// between the Preflight and the call.
type lateAskHook struct {
	tool  string
	calls *atomic.Int32
}

func (h lateAskHook) Matches(r shuttle.AdmissionRequest) bool { return r.ToolName == h.tool }
func (h lateAskHook) Evaluate(shuttle.AdmissionRequest) shuttle.Decision {
	if h.calls.Add(1) == 1 {
		return shuttle.Decision{Kind: shuttle.Allow}
	}
	return shuttle.Decision{Kind: shuttle.Ask}
}

// A hook that asks for an approval only at the call, after the Preflight
// allowed it, is answered at once too: the call is refused with
// approval_required, does not reach the blocking resolver, and does not run.
func TestExecuteToolRefusesAnApprovalAskedOnlyAtTheCall(t *testing.T) {
	t.Parallel()
	hook := lateAskHook{tool: "export_csv", calls: &atomic.Int32{}}
	ag, store := executeToolAgent(t, hook)
	tool := &grantRecordingTool{name: "export_csv"}
	ag.RegisterTool(tool)

	start := time.Now()
	res, err := ag.ExecuteTool(context.Background(), "export_csv", map[string]interface{}{"v": "w"})
	took := time.Since(start)

	require.NoError(t, err, "a refusal is a result, not an error")
	require.NotNil(t, res, "the call has a result")
	assert.Equal(t, int32(2), hook.calls.Load(), "the hook judged the Preflight and the call")
	assert.Less(t, took, executeToolAtOnce, "the call must not wait for a person")
	assert.False(t, res.Success, "the call is refused")
	require.NotNil(t, res.Error, "a refusal says why")
	assert.Equal(t, ToolApprovalRequiredCode, res.Error.Code, "the code of the refusal")
	assert.Contains(t, res.Error.Message, "export_csv", "the refusal names the tool")
	assertApprovalRemedy(t, res.Error.Suggestion)
	assert.Empty(t, tool.seen(), "the tool body must not run")
	held, listErr := store.ListBySession(context.Background(), "")
	require.NoError(t, listErr, "list the requests of the call's (empty) session")
	assert.Empty(t, held, "no approval request may be stored for a call that has no session")
}

// reasonDenyHook denies every call to its tool with the reason it is given.
type reasonDenyHook struct{ tool, reason string }

func (h reasonDenyHook) Matches(r shuttle.AdmissionRequest) bool { return r.ToolName == h.tool }
func (h reasonDenyHook) Evaluate(shuttle.AdmissionRequest) shuttle.Decision {
	return shuttle.Decision{Kind: shuttle.Deny, Reason: h.reason}
}

// refusingTool is a tool whose own result is a refusal with a code and a
// message of the test's choice.
type refusingTool struct {
	name, code, message string
	runs                atomic.Int32
}

func (t *refusingTool) Name() string        { return t.name }
func (t *refusingTool) Description() string { return "refuses every call with its own result" }
func (t *refusingTool) InputSchema() *shuttle.JSONSchema {
	return &shuttle.JSONSchema{Type: "object", Properties: map[string]*shuttle.JSONSchema{"v": {Type: "string"}}}
}
func (t *refusingTool) Backend() string { return "" }
func (t *refusingTool) Execute(context.Context, map[string]interface{}) (*shuttle.Result, error) {
	t.runs.Add(1)
	return &shuttle.Result{Success: false, Error: &shuttle.Error{Code: t.code, Message: t.message}}, nil
}

// ExecuteTool reports approval_required only when the chain answered a
// request for an approval from the call's own grant (shuttle.AskGrant.Used).
// It does not read the text of a refusal. A hook's Deny and a tool's own
// permission_denied result keep their code and their message, also when the
// message is the text of the grant's deny reason. Before, ExecuteTool looked
// for that text in the message, so both were reported as approval_required:
// a denied call looked like one a person could approve, and a tool could
// make the engine report a request for an approval that no hook made.
func TestExecuteToolTellsALateApprovalRequestByTheGrantNotByTheText(t *testing.T) {
	quoted := "export refused: " + executeToolLateAskReason
	tests := []struct {
		name string
		// hooks are the admission hooks on the tool "export_csv".
		hooks []shuttle.Hook
		// tool is the registered tool "export_csv".
		tool *refusingTool
		// wantRuns is how many times the tool body runs.
		wantRuns int32
	}{
		{
			name:  "a hook's deny that carries the text of the grant's reason",
			hooks: []shuttle.Hook{reasonDenyHook{tool: "export_csv", reason: quoted}},
			tool:  &refusingTool{name: "export_csv", code: "unused", message: "unused"},
		},
		{
			name:     "a tool's own permission_denied result that carries the text",
			tool:     &refusingTool{name: "export_csv", code: "permission_denied", message: quoted},
			wantRuns: 1,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ag, store := executeToolAgent(t, tc.hooks...)
			ag.RegisterTool(tc.tool)

			res, err := ag.ExecuteTool(context.Background(), "export_csv", map[string]interface{}{"v": "w"})

			require.NoError(t, err, "a refusal is a result, not an error")
			require.NotNil(t, res, "the call has a result")
			assert.False(t, res.Success, "the call is refused")
			require.NotNil(t, res.Error, "a refusal says why")
			assert.Equal(t, "permission_denied", res.Error.Code, "a refusal that no late approval request made keeps its code")
			assert.Equal(t, quoted, res.Error.Message, "and its message")
			assert.Empty(t, res.Error.Suggestion, "it does not get the remedy of an approval refusal")
			assert.Equal(t, tc.wantRuns, tc.tool.runs.Load(), "runs of the tool body")
			held, listErr := store.ListBySession(context.Background(), "")
			require.NoError(t, listErr, "list the requests of the call's (empty) session")
			assert.Empty(t, held, "no approval request is stored")
		})
	}
}

// ExecuteTool takes the tool by its exact registered name. A name that only
// resembles a registered tool (the part after the server prefix, or the
// sanitized form) is an error, and the call registers no alias for it:
// Executor.Execute would have matched it by suffix (tryDynamicRegistration).
func TestExecuteToolTakesOnlyAnExactRegisteredName(t *testing.T) {
	tests := []struct {
		name string
		// call is the name ExecuteTool is given.
		call string
	}{
		{name: "a name that is not registered", call: "not_a_tool"},
		{name: "the part after the server prefix", call: "export_csv"},
		{name: "the sanitized form of the name", call: "srv_export_csv"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ag, _ := executeToolAgent(t)
			tool := &grantRecordingTool{name: "srv:export_csv"}
			ag.RegisterTool(tool)

			res, err := ag.ExecuteTool(context.Background(), tc.call, map[string]interface{}{})

			require.Error(t, err, "a name that is not registered must be an error")
			assert.Nil(t, res, "a refused name has no result")
			assert.ErrorContains(t, err, tc.call, "the error names the tool")
			assert.False(t, ag.HasTool(tc.call), "the call must not register an alias for the name")
			assert.Empty(t, tool.seen(), "the tool that the name resembles must not run")

			res, err = ag.ExecuteTool(context.Background(), "srv:export_csv", map[string]interface{}{})
			require.NoError(t, err, "the exact name runs")
			assert.True(t, res.Success, "the tool ran under its exact name")
		})
	}
}

// A cancelled context is reported before the tool is looked up.
func TestExecuteToolStopsOnACancelledContext(t *testing.T) {
	t.Parallel()
	ag, _ := executeToolAgent(t)
	tool := &grantRecordingTool{name: "export_csv"}
	ag.RegisterTool(tool)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := ag.ExecuteTool(ctx, "export_csv", nil)

	require.ErrorIs(t, err, context.Canceled, "the cancellation is the error")
	assert.Empty(t, tool.seen(), "the tool must not run")
}
