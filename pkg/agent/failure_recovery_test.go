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

//go:build fts5

package agent

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/memory"
	"github.com/teradata-labs/loom/pkg/shuttle"
	"github.com/teradata-labs/loom/pkg/types"
)

func TestFailureErrorText(t *testing.T) {
	tests := []struct {
		name   string
		result *shuttle.Result
		err    error
		want   string
	}{
		{"error wins", &shuttle.Result{Error: &shuttle.Error{Message: "from result"}}, errors.New("from err"), "from err"},
		{"result message", &shuttle.Result{Error: &shuttle.Error{Message: "from result"}}, nil, "from result"},
		{"empty message", &shuttle.Result{Error: &shuttle.Error{}}, nil, "unknown error"},
		{"nothing", nil, nil, "unknown error"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, failureErrorText(tt.result, tt.err))
		})
	}
}

func TestFormatFailureRecoveryHint(t *testing.T) {
	assert.Empty(t, formatFailureRecoveryHint("t", nil))

	one := formatFailureRecoveryHint("query", []string{"quote the identifier"})
	assert.Contains(t, one, failureRecoveryHintMarker)
	assert.Contains(t, one, `"query"`)
	assert.Contains(t, one, "Suggested remedy")
	assert.Contains(t, one, "quote the identifier")
	assert.NotContains(t, one, "resolved before")

	many := formatFailureRecoveryHint("query", []string{"fix a", "fix b"})
	assert.Contains(t, many, "Suggested remedies")
	assert.Contains(t, many, "- fix a")
	assert.Contains(t, many, "- fix b")
}

func TestLatestUserIntentSkipsReminderRows(t *testing.T) {
	s := &types.Session{ID: "s"}
	assert.Empty(t, latestUserIntent(s))

	s.AddMessage(context.Background(), types.Message{Role: "user", Content: "  first  "})
	s.AddMessage(context.Background(), types.Message{Role: "assistant", Content: "reply"})
	s.AddMessage(context.Background(), types.Message{Role: "user", Content: " second "})
	assert.Equal(t, "second", latestUserIntent(s))

	s.AddMessage(context.Background(), types.Message{Role: "user", Content: "<system-reminder>\nnote\n</system-reminder>"})
	assert.Equal(t, "second", latestUserIntent(s), "a harness reminder row is not the user's intent")
}

func TestBuildFailureRecoveryOptions(t *testing.T) {
	store := newTestGraphMemoryStore(t)
	enabled := &loomv1.BehaviorConfig{FailureRecovery: &loomv1.FailureRecoveryConfig{Enabled: true}}
	disabled := &loomv1.BehaviorConfig{FailureRecovery: &loomv1.FailureRecoveryConfig{Enabled: false}}

	assert.Nil(t, BuildFailureRecoveryOptions(FailureRecoveryWiringDeps{Behavior: enabled}), "no store")
	assert.Nil(t, BuildFailureRecoveryOptions(FailureRecoveryWiringDeps{Behavior: nil, Store: store}), "no behavior")
	assert.Nil(t, BuildFailureRecoveryOptions(FailureRecoveryWiringDeps{Behavior: &loomv1.BehaviorConfig{}, Store: store}), "not configured")
	assert.Nil(t, BuildFailureRecoveryOptions(FailureRecoveryWiringDeps{Behavior: disabled, Store: store}), "explicitly disabled")
	assert.Len(t, BuildFailureRecoveryOptions(FailureRecoveryWiringDeps{Behavior: enabled, Store: store, AgentName: "a"}), 1)
}

// frScriptedLLM replays scripted responses and records the messages of every call.
type frScriptedLLM struct {
	mu        sync.Mutex
	responses []mockLLMResponse
	calls     [][]types.Message
}

func (l *frScriptedLLM) Chat(_ context.Context, messages []types.Message, _ []shuttle.Tool) (*types.LLMResponse, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.calls = append(l.calls, append([]types.Message(nil), messages...))
	resp := mockLLMResponse{content: "done"}
	if idx := len(l.calls) - 1; idx < len(l.responses) {
		resp = l.responses[idx]
	}
	return &types.LLMResponse{Content: resp.content, ToolCalls: resp.toolCalls}, nil
}

func (l *frScriptedLLM) Name() string  { return "fr-scripted" }
func (l *frScriptedLLM) Model() string { return "fr-v1" }

// sawInCall reports whether any message of the i-th provider call contains substr.
func (l *frScriptedLLM) sawInCall(i int, substr string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if i >= len(l.calls) {
		return false
	}
	for _, m := range l.calls[i] {
		if strings.Contains(m.Content, substr) {
			return true
		}
	}
	return false
}

// frFlakyTool fails with a table-not-found error unless called with fixed=true.
type frFlakyTool struct{}

func (frFlakyTool) Name() string        { return "run_query" }
func (frFlakyTool) Description() string { return "Runs a query" }
func (frFlakyTool) InputSchema() *shuttle.JSONSchema {
	return &shuttle.JSONSchema{Type: "object"}
}
func (frFlakyTool) Backend() string { return "" }
func (frFlakyTool) Execute(_ context.Context, params map[string]interface{}) (*shuttle.Result, error) {
	if fixed, _ := params["fixed"].(bool); fixed {
		return &shuttle.Result{Success: true, Data: "ok"}, nil
	}
	return &shuttle.Result{
		Success: false,
		Error:   &shuttle.Error{Code: "EXEC", Message: `relation "secret_customers" does not exist`},
	}, nil
}

func frToolCall(id string, fixed bool) []types.ToolCall {
	in := map[string]interface{}{}
	if fixed {
		in["fixed"] = true
	}
	return []types.ToolCall{{ID: id, Name: "run_query", Input: in}}
}

func newFailureRecoveryAgent(t *testing.T, llm LLMProvider, fr *loomv1.FailureRecoveryConfig) *Agent {
	t.Helper()
	cfg := DefaultConfig()
	cfg.PatternConfig = DefaultPatternConfig()
	cfg.PatternConfig.UseLLMClassifier = false
	cfg.Name = "fr-agent"

	opts := []Option{WithConfig(cfg)}
	if fr != nil {
		opts = append(opts, BuildFailureRecoveryOptions(FailureRecoveryWiringDeps{
			Behavior:  &loomv1.BehaviorConfig{FailureRecovery: fr},
			Store:     newTestGraphMemoryStore(t),
			AgentName: cfg.Name,
		})...)
	}
	ag := NewAgent(&mockBackend{}, llm, opts...)
	ag.RegisterTool(frFlakyTool{})
	return ag
}

// A failure that is later fixed in the same session is learned; a later session
// that hits the same failure gets the fix appended to the failing tool result,
// and the fix never carries the raw identifier from the original error.
func TestAgent_FailureRecovery_LearnsThenHints(t *testing.T) {
	llm := &frScriptedLLM{responses: []mockLLMResponse{
		// Session 1: fail, recover, finish. Calls 0, 1, 2.
		{toolCalls: frToolCall("c1", false)},
		{toolCalls: frToolCall("c2", true)},
		{content: "done"},
		// Session 2: same failure. Calls 3, 4.
		{toolCalls: frToolCall("c3", false)},
		{content: "done"},
	}}
	ag := newFailureRecoveryAgent(t, llm, &loomv1.FailureRecoveryConfig{
		Enabled:   true,
		Proactive: &loomv1.FailureRecoveryProactiveConfig{Enabled: boolPtr(false)},
	})
	ctx := context.Background()

	_, err := ag.Chat(ctx, "s1", "count customers")
	require.NoError(t, err)
	assert.False(t, llm.sawInCall(1, failureRecoveryHintMarker), "nothing is known during the first failure")

	_, err = ag.Chat(ctx, "s2", "count customers again")
	require.NoError(t, err)
	assert.True(t, llm.sawInCall(4, failureRecoveryHintMarker), "learned fix is appended to the failing result")
	assert.True(t, llm.sawInCall(4, "verify the object name"), "hint carries the abstracted fix")
	assert.False(t, llm.sawInCall(4, "Suggested remedy (derived from the earlier error text, not verified for this call): relation \"secret_customers\""))
	// The raw tool error is part of the result itself, but the appended hint must not repeat it.
	llm.mu.Lock()
	defer llm.mu.Unlock()
	for _, m := range llm.calls[4] {
		if idx := strings.Index(m.Content, failureRecoveryHintMarker); idx >= 0 {
			assert.NotContains(t, m.Content[idx:], "secret_customers")
		}
	}
}

// A failure that is never followed by a success writes no lesson.
func TestAgent_FailureRecovery_UnrecoveredFailureIsNotLearned(t *testing.T) {
	llm := &frScriptedLLM{responses: []mockLLMResponse{
		{toolCalls: frToolCall("c1", false)},
		{content: "giving up"},
		{toolCalls: frToolCall("c2", false)},
		{content: "done"},
	}}
	ag := newFailureRecoveryAgent(t, llm, &loomv1.FailureRecoveryConfig{
		Enabled:   true,
		Proactive: &loomv1.FailureRecoveryProactiveConfig{Enabled: boolPtr(false)},
	})
	ctx := context.Background()

	_, err := ag.Chat(ctx, "s1", "count customers")
	require.NoError(t, err)
	_, err = ag.Chat(ctx, "s2", "count customers again")
	require.NoError(t, err)
	assert.False(t, llm.sawInCall(3, failureRecoveryHintMarker))
}

// Without the option the agent behaves exactly as before: no hints, even after
// the same recover-then-repeat sequence.
func TestAgent_FailureRecovery_DisabledInjectsNothing(t *testing.T) {
	llm := &frScriptedLLM{responses: []mockLLMResponse{
		{toolCalls: frToolCall("c1", false)},
		{toolCalls: frToolCall("c2", true)},
		{content: "done"},
		{toolCalls: frToolCall("c3", false)},
		{content: "done"},
	}}
	ag := newFailureRecoveryAgent(t, llm, nil)
	ctx := context.Background()

	_, err := ag.Chat(ctx, "s1", "count customers")
	require.NoError(t, err)
	_, err = ag.Chat(ctx, "s2", "count customers again")
	require.NoError(t, err)
	for i := range llm.calls {
		assert.False(t, llm.sawInCall(i, failureRecoveryHintMarker), "call %d", i)
		assert.False(t, llm.sawInCall(i, failureRecoveryPitfallMarker), "call %d", i)
	}
}

// With proactive on, a later turn whose request resembles a stored problem gets
// the pitfall block before any tool call.
func TestAgent_FailureRecovery_ProactiveInjectsPitfalls(t *testing.T) {
	llm := &frScriptedLLM{responses: []mockLLMResponse{
		{toolCalls: frToolCall("c1", false)},
		{toolCalls: frToolCall("c2", true)},
		{content: "done"},
		{content: "done"}, // Session 2, call 3: sees the pitfall note.
		{content: "done"}, // Session 2, second turn, call 4: sees it again.
	}}
	ag := newFailureRecoveryAgent(t, llm, &loomv1.FailureRecoveryConfig{
		Enabled:   true,
		Proactive: &loomv1.FailureRecoveryProactiveConfig{Enabled: boolPtr(true), LlmIntent: boolPtr(false), Threshold: 0.01},
	})
	ctx := context.Background()

	_, err := ag.Chat(ctx, "s1", "count customers")
	require.NoError(t, err)
	assert.False(t, llm.sawInCall(0, failureRecoveryPitfallMarker), "no lessons exist yet")

	_, err = ag.Chat(ctx, "s2", "the table does not exist when I query it")
	require.NoError(t, err)
	assert.True(t, llm.sawInCall(3, failureRecoveryPitfallMarker))

	// A second turn in the same session gets the note again, and the note is
	// carried as a turn reminder: no stored row holds it.
	_, err = ag.Chat(ctx, "s2", "the table does not exist again")
	require.NoError(t, err)
	assert.True(t, llm.sawInCall(4, failureRecoveryPitfallMarker), "every turn carries the note")
	sess, ok := ag.memory.GetSession("s2")
	require.True(t, ok)
	for _, m := range sess.GetMessages() {
		if m.Role == "system" {
			assert.NotContains(t, m.Content, failureRecoveryPitfallMarker, "the note must not be a stored system message")
		}
		if !IsSystemReminder(m) {
			assert.NotContains(t, m.Content, failureRecoveryPitfallMarker)
		}
	}
}

func boolPtr(b bool) *bool { return &b }

// With user_scoped on, user A's preserved lesson must not be reachable by user B
// through the agent's own graph_memory tool (the same read the per-turn recall
// uses), and the tool must refuse to write the reserved type.
func TestAgent_FailureRecovery_TwoUsersDoNotSeeEachOthersRows(t *testing.T) {
	llm := &frScriptedLLM{responses: []mockLLMResponse{
		{toolCalls: frToolCall("c1", false)},
		{toolCalls: frToolCall("c2", true)},
		{content: "done"},
	}}
	store := newTestGraphMemoryStore(t)
	cfg := DefaultConfig()
	cfg.PatternConfig = DefaultPatternConfig()
	cfg.PatternConfig.UseLLMClassifier = false
	cfg.Name = "fr-agent"
	opts := append([]Option{WithConfig(cfg)}, BuildFailureRecoveryOptions(FailureRecoveryWiringDeps{
		Behavior: &loomv1.BehaviorConfig{FailureRecovery: &loomv1.FailureRecoveryConfig{
			Enabled:    true,
			UserScoped: true,
			Proactive:  &loomv1.FailureRecoveryProactiveConfig{Enabled: boolPtr(false)},
		}},
		Store:     store,
		AgentName: cfg.Name,
	})...)
	ag := NewAgent(&mockBackend{}, llm, opts...)
	ag.RegisterTool(frFlakyTool{})

	ctxA := types.ContextWithUserID(context.Background(), "user-a")
	ctxB := types.ContextWithUserID(context.Background(), "user-b")
	_, err := ag.Chat(ctxA, "sa", "count customers")
	require.NoError(t, err)

	tool := NewGraphMemoryTool(store, cfg.Name)
	stored, err := store.Recall(ctxA, memory.RecallOpts{AgentID: cfg.Name + memory.FailureRecoveryPartitionSuffix, Limit: 10})
	require.NoError(t, err)
	require.NotEmpty(t, stored, "the lesson is in its own partition")
	for _, ctx := range []context.Context{ctxA, ctxB} {
		res, err := tool.Execute(ctx, map[string]interface{}{"action": "recall", "limit": 10})
		require.NoError(t, err)
		data, ok := res.Data.(map[string]interface{})
		require.True(t, ok)
		assert.EqualValues(t, 0, data["count"], "lesson rows are not in the agent's ordinary partition")
	}

	res, err := tool.Execute(ctxB, map[string]interface{}{
		"action": "remember", "content": "verify the object name", "memory_type": "failure_recovery",
	})
	require.NoError(t, err)
	require.NotNil(t, res.Error)
	assert.Equal(t, "INVALID_PARAMETER", res.Error.Code)
}

// Deleting a session drops its staged failures: a success under the same ID
// afterwards must not be mistaken for a recovery and learned.
func TestAgent_FailureRecovery_DeleteSessionDropsStagedFailure(t *testing.T) {
	llm := &frScriptedLLM{responses: []mockLLMResponse{
		{toolCalls: frToolCall("c1", false)}, // s1: fail, never recovered
		{content: "giving up"},
		{toolCalls: frToolCall("c2", true)}, // s1 again after delete: plain success
		{content: "done"},
		{toolCalls: frToolCall("c3", false)}, // s2: same failure, nothing should be known
		{content: "done"},
	}}
	ag := newFailureRecoveryAgent(t, llm, &loomv1.FailureRecoveryConfig{
		Enabled:   true,
		Proactive: &loomv1.FailureRecoveryProactiveConfig{Enabled: boolPtr(false)},
	})
	ctx := context.Background()

	_, err := ag.Chat(ctx, "s1", "count customers")
	require.NoError(t, err)
	ag.DeleteSession("s1")
	_, err = ag.Chat(ctx, "s1", "count customers")
	require.NoError(t, err)
	_, err = ag.Chat(ctx, "s2", "count customers")
	require.NoError(t, err)
	assert.False(t, llm.sawInCall(5, failureRecoveryHintMarker))
}
