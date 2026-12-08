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
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/memory"
	"github.com/teradata-labs/loom/pkg/observability"
	"github.com/teradata-labs/loom/pkg/shuttle"
	"github.com/teradata-labs/loom/pkg/types"
)

// overflowTool always fails with the numeric-overflow error the lesson
// fixtures are keyed on.
type overflowTool struct{ calls int }

func (o *overflowTool) Name() string        { return "overflowy" }
func (o *overflowTool) Description() string { return "always fails with a numeric overflow" }
func (o *overflowTool) InputSchema() *shuttle.JSONSchema {
	return &shuttle.JSONSchema{Type: "object"}
}
func (o *overflowTool) Execute(ctx context.Context, params map[string]interface{}) (*shuttle.Result, error) {
	o.calls++
	return &shuttle.Result{
		Success: false,
		Error: &shuttle.Error{
			Code:    "db_error",
			Message: "Error 2616: numeric overflow occurred during computation of CC_Number",
		},
	}, nil
}
func (o *overflowTool) Backend() string { return "" }

// A crash-resumed batch dispatches its never-attempted calls through
// dispatchOneCall, which buffers tool-error text in st.errTexts. ResumeSession
// must drain that buffer into the error-triggered lesson lane exactly as the
// conversation loop and ResumeChat do, or the lesson is silently dropped.
func TestResumeSession_FailedDispatchInjectsErrorLesson(t *testing.T) {
	store := newTestGraphMemoryStore(t)
	ctx := context.Background()
	_, err := store.Remember(ctx, &memory.Memory{
		AgentID:       fleetLessonAgentID,
		Content:       "numeric overflow inserting CC_Number into an INTEGER column — declare the column BIGINT",
		MemoryType:    memory.MemoryTypeLesson,
		Source:        "lesson_mined",
		MemoryAgentID: "runner-4o-09",
		Salience:      0.9,
	})
	require.NoError(t, err)

	recorder := &recordingEventLog{}
	cfg := DefaultConfig()
	cfg.PatternConfig = DefaultPatternConfig()
	cfg.PatternConfig.UseLLMClassifier = false
	ag := NewAgent(&mockBackend{}, &mockSimpleLLM{}, WithConfig(cfg), WithEventLog(recorder),
		WithGraphMemoryStore(store, &loomv1.GraphMemoryConfig{Enabled: true, FleetLessonSharing: true}))
	tool := &overflowTool{}
	ag.tools.Register(tool)

	sess := ag.memory.GetOrCreateSessionWithAgent(ctx, "s-resume-lesson", ag.config.Name, "")
	ag.appendMessage(ctx, sess, Message{Role: "user", Content: "run overflowy"}, true)
	ag.appendMessage(ctx, sess, Message{
		Role:      "assistant",
		ToolCalls: []types.ToolCall{{ID: "c1", Name: "overflowy", Input: map[string]interface{}{}}},
	}, false)
	recordTailBatch(t, recorder, sess, 0)

	_, err = ag.ResumeSession(ctx, "s-resume-lesson")
	require.NoError(t, err)
	require.Equal(t, 1, tool.calls, "the never-attempted call is dispatched exactly once")

	var lessonMsgs int
	for _, m := range sess.GetMessages() {
		if m.Role == roleLessonReminder && strings.Contains(m.Content, "matched to the error just hit") {
			lessonMsgs++
			assert.Contains(t, m.Content, "BIGINT")
		}
	}
	assert.Equal(t, 1, lessonMsgs, "the crash-resumed batch's failure must reach the error-lesson lane once")
}

// overflowLessonGraphStore is a graph memory store that holds one fleet lesson
// matching the error overflowTool returns.
func overflowLessonGraphStore(t *testing.T) memory.GraphMemoryStore {
	t.Helper()
	store := newTestGraphMemoryStore(t)
	_, err := store.Remember(context.Background(), &memory.Memory{
		AgentID:       fleetLessonAgentID,
		Content:       "numeric overflow inserting CC_Number into an INTEGER column — declare the column BIGINT",
		MemoryType:    memory.MemoryTypeLesson,
		Source:        "lesson_mined",
		MemoryAgentID: "runner-4o-09",
		Salience:      0.9,
	})
	require.NoError(t, err, "store the lesson")
	return store
}

// errorLessonReminders counts the error-lane lesson reminders in a session.
func errorLessonReminders(sess *Session) int {
	n := 0
	for _, m := range sess.GetMessages() {
		if m.Role == roleLessonReminder && strings.Contains(m.Content, "matched to the error just hit") {
			n++
		}
	}
	return n
}

// failThenHandOff is a batch whose first call fails with the error the lesson
// matches and whose second call ends the turn.
func failThenHandOff() []types.ToolCall {
	return []types.ToolCall{
		{ID: "c1", Name: "overflowy", Input: map[string]interface{}{}},
		{ID: "c2", Name: "hand_off", Input: map[string]interface{}{}},
	}
}

// batchThenReply is the model of a turn: asked with tools, it answers first
// with a batch of calls and then with a reply. A request with no tools is one
// of graph memory's own (the recall query, the extraction) and is not counted.
// A scripted mock cannot serve here, because those requests would take its
// answers.
type batchThenReply struct {
	mu    sync.Mutex
	calls []types.ToolCall
	asked int // requests that offered tools
}

func (m *batchThenReply) Name() string  { return "batch-then-reply" }
func (m *batchThenReply) Model() string { return "mock-v1" }
func (m *batchThenReply) Chat(_ context.Context, _ []types.Message, tools []shuttle.Tool) (*types.LLMResponse, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(tools) == 0 {
		return &types.LLMResponse{Content: ""}, nil
	}
	m.asked++
	if m.asked == 1 {
		return &types.LLMResponse{Content: "Handing this on.", ToolCalls: m.calls, StopReason: "tool_use"}, nil
	}
	return &types.LLMResponse{Content: "The retry's reply.", StopReason: "end_turn"}, nil
}

func (m *batchThenReply) timesAsked() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.asked
}

// The error lane delivers a lesson for the model's retry of a failed call. A
// turn that a tool ended (EndsTurnKey) has no retry: the model is asked for
// nothing more. Such a turn recalls no error lesson. Without the guard, the
// lesson partition was searched and a reminder that says "matched to the
// error just hit" was left in the session after the turn's last batch, where
// the next turn's first request carried it. The same batch in a turn that
// goes on still gets its lesson.
func TestATurnAToolEndedRecallsNoErrorLesson(t *testing.T) {
	tests := []struct {
		name          string
		calls         []types.ToolCall
		wantEndedBy   interface{}
		wantReminders int
		wantLLMCalls  int
	}{
		{
			name:  "a failed call beside a call that ends the turn",
			calls: failThenHandOff(), wantEndedBy: "hand_off", wantReminders: 0, wantLLMCalls: 1,
		},
		{
			name:  "a failed call in a turn that goes on",
			calls: failThenHandOff()[:1], wantEndedBy: nil, wantReminders: 1, wantLLMCalls: 2,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			llm := &batchThenReply{calls: tt.calls}
			cfg := DefaultConfig()
			cfg.PatternConfig = DefaultPatternConfig()
			cfg.PatternConfig.UseLLMClassifier = false
			ag := NewAgent(&mockBackend{}, llm, WithConfig(cfg),
				WithGraphMemoryStore(overflowLessonGraphStore(t), &loomv1.GraphMemoryConfig{Enabled: true, FleetLessonSharing: true}))
			failing := &overflowTool{}
			ag.RegisterTool(failing)
			ag.RegisterTool(&handOff{})

			resp, err := ag.Chat(ctx, "s-ended-lesson", "run overflowy and hand off")
			require.NoError(t, err, "the turn")
			require.Equal(t, 1, failing.calls, "the failing call ran once")
			assert.Equal(t, tt.wantEndedBy, resp.Metadata["ended_by"], "what ended the turn")
			assert.Equal(t, tt.wantLLMCalls, llm.timesAsked(), "how many times the model was asked")
			sess := ag.memory.GetOrCreateSession(ctx, "s-ended-lesson")
			assert.Equal(t, tt.wantReminders, errorLessonReminders(sess), "error-lesson reminders in the session")
		})
	}
}

// endedBefore stores the result of the batch's hand_off call, as a run that
// stopped after that call and before the failing one leaves it: the row says
// the call ended the turn.
func endedBefore(ctx context.Context, ag *Agent, sess *Session) {
	ag.appendMessage(ctx, sess, Message{
		Role:      "tool",
		Content:   "handed off",
		ToolUseID: "c2",
		ToolResult: &shuttle.Result{Success: true, Data: "handed off",
			Metadata: map[string]interface{}{EndsTurnKey: true}},
	}, false)
}

// A crash-resumed batch that ends the turn recalls no error lesson either:
// ResumeSession ends the turn after the batch and asks the model for nothing.
// The call that ended the turn runs on the resume, or ran before the crash.
func TestResumeSession_ABatchThatEndsTheTurnRecallsNoErrorLesson(t *testing.T) {
	tests := []struct {
		name        string
		endedBefore bool
	}{
		{name: "the ending call runs on the resume"},
		{name: "the ending call ran before the crash", endedBefore: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			recorder := &recordingEventLog{}
			cfg := DefaultConfig()
			cfg.PatternConfig = DefaultPatternConfig()
			cfg.PatternConfig.UseLLMClassifier = false
			llm := &batchThenReply{calls: failThenHandOff()}
			ag := NewAgent(&mockBackend{}, llm, WithConfig(cfg), WithEventLog(recorder),
				WithGraphMemoryStore(overflowLessonGraphStore(t), &loomv1.GraphMemoryConfig{Enabled: true, FleetLessonSharing: true}))
			failing, ending := &overflowTool{}, &handOff{}
			ag.tools.Register(failing)
			ag.tools.Register(ending)

			sess := ag.memory.GetOrCreateSessionWithAgent(ctx, "s-resume-ended-lesson", ag.config.Name, "")
			ag.appendMessage(ctx, sess, Message{Role: "user", Content: "run overflowy and hand off"}, true)
			ag.appendMessage(ctx, sess, Message{Role: "assistant", Content: "Handing this on.", ToolCalls: failThenHandOff()}, false)
			recordTailBatch(t, recorder, sess, 0)
			wantEndingRuns := 1
			if tt.endedBefore {
				endedBefore(ctx, ag, sess)
				wantEndingRuns = 0
			}

			resp, err := ag.ResumeSession(ctx, "s-resume-ended-lesson")
			require.NoError(t, err, "the resume")
			require.Equal(t, 1, failing.calls, "the failing call ran once")
			require.Equal(t, wantEndingRuns, ending.calls, "runs of the ending call on the resume")
			require.Equal(t, "hand_off", resp.Metadata["ended_by"], "the resumed batch ended the turn")
			assert.Equal(t, 0, llm.timesAsked(), "the model was asked after the turn ended")
			assert.Equal(t, 0, errorLessonReminders(sess), "error-lesson reminders in the session")
		})
	}
}

// A parked batch that ends the turn when it is resumed recalls no error
// lesson either: ResumeChat ends the turn after the batch. The call that ended
// the turn runs on the resume, or ran on an earlier resume that stopped before
// the failing call.
func TestResumeChat_ABatchThatEndsTheTurnRecallsNoErrorLesson(t *testing.T) {
	tests := []struct {
		name        string
		endedBefore bool
	}{
		{name: "the ending call runs on the resume"},
		{name: "the ending call ran before the resume", endedBefore: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			cfg := DefaultConfig()
			cfg.PatternConfig = DefaultPatternConfig()
			cfg.PatternConfig.UseLLMClassifier = false
			sessions, err := NewSessionStore(filepath.Join(t.TempDir(), "park.db"), observability.NewNoOpTracer())
			require.NoError(t, err, "session store")
			t.Cleanup(func() { _ = sessions.Close() })
			requests := shuttle.NewInMemoryHumanRequestStore()
			llm := &batchThenReply{calls: failThenHandOff()}
			ag := NewAgent(&mockBackend{}, llm, WithConfig(cfg),
				WithMemory(NewMemoryWithStore(sessions)),
				WithHITLPark(requests, 0, NewProgressNotifier()),
				WithAdmissionHooks(shuttle.NewChain([]shuttle.Hook{scopedAskHook{tool: "hand_off"}}, nil, nil)),
				WithGraphMemoryStore(overflowLessonGraphStore(t), &loomv1.GraphMemoryConfig{Enabled: true, FleetLessonSharing: true}))
			failing, ending := &overflowTool{}, &handOff{}
			ag.RegisterTool(failing)
			ag.RegisterTool(ending)

			_, err = ag.Chat(ctx, "s-park-ended-lesson", "run overflowy and hand off")
			var parked *TurnParkedError
			require.ErrorAs(t, err, &parked, "the batch parks on the call that asks")
			require.Equal(t, 0, failing.calls, "no call runs before the park")
			hr := (&parkFixture{ag: ag, store: requests, sessions: sessions}).pendingParked(t, "s-park-ended-lesson")
			sess := ag.memory.GetOrCreateSession(ctx, "s-park-ended-lesson")
			wantEndingRuns := 1
			if tt.endedBefore {
				endedBefore(ctx, ag, sess)
				wantEndingRuns = 0
			}

			resp, err := ag.ResumeChat(ctx, "s-park-ended-lesson", ParkDecision{RequestID: hr.ID, ItemIDs: paramKeys(hr), Approved: true}, nil)
			require.NoError(t, err, "the resume")
			require.Equal(t, 1, failing.calls, "the failing call ran once")
			require.Equal(t, wantEndingRuns, ending.calls, "runs of the ending call on the resume")
			require.Equal(t, "hand_off", resp.Metadata["ended_by"], "the resumed batch ended the turn")
			assert.Equal(t, 1, llm.timesAsked(), "the model was asked after the turn ended")
			assert.Equal(t, 0, errorLessonReminders(sess), "error-lesson reminders in the session")
		})
	}
}
