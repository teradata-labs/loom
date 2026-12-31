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
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/memory"
	"github.com/teradata-labs/loom/pkg/observability"
	"github.com/teradata-labs/loom/pkg/shuttle"
	"github.com/teradata-labs/loom/pkg/types"
)

// A batch holds a call that fails and a call that ends the turn
// (EndsTurnKey). The failure matches a lesson, and the error-triggered recall
// would append it for the model's retry. The turn has no retry: the model is
// not asked again, so the lesson would reach no request of this turn and
// would open the next one instead. These tests pin that no lesson is recalled
// on the three paths that run a batch: the conversation loop, a crash resume
// (ResumeSession) and the resume of a parked batch (ResumeChat).

// overflowLessonStore is a graph memory holding the one lesson the
// overflowTool's error matches.
func overflowLessonStore(t *testing.T) (Option, context.Context) {
	t.Helper()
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
	return WithGraphMemoryStore(store, &loomv1.GraphMemoryConfig{Enabled: true, FleetLessonSharing: true}), ctx
}

// errorLessons counts the session's error-triggered lesson reminders.
func errorLessons(sess *Session) int {
	n := 0
	for _, m := range sess.GetMessages() {
		if m.Role == roleLessonReminder && strings.Contains(m.Content, "matched to the error just hit") {
			n++
		}
	}
	return n
}

// failAndEndLLM answers the turn's request with the failing call and the
// ending call in one batch. Graph memory asks the model too (recall,
// extraction), with no tools on offer: those calls get plain text, and a
// request that already carries the batch's results counts as the model being
// asked again.
type failAndEndLLM struct {
	mu         sync.Mutex
	askedAgain int
}

func (m *failAndEndLLM) Name() string  { return "fail-and-end" }
func (m *failAndEndLLM) Model() string { return "fail-and-end" }
func (m *failAndEndLLM) Chat(_ context.Context, msgs []types.Message, tools []shuttle.Tool) (*types.LLMResponse, error) {
	if len(tools) == 0 {
		return &types.LLMResponse{Content: "nothing", StopReason: "end_turn"}, nil
	}
	for _, msg := range msgs {
		if msg.Role == "tool" {
			m.mu.Lock()
			m.askedAgain++
			m.mu.Unlock()
			return &types.LLMResponse{Content: "said to nobody", StopReason: "end_turn"}, nil
		}
	}
	return &types.LLMResponse{Content: "Taking you back.", ToolCalls: failAndEndBatch(), StopReason: "tool_use"}, nil
}

func (m *failAndEndLLM) again() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.askedAgain
}

func failAndEndBatch() []types.ToolCall {
	return []types.ToolCall{
		{ID: "c1", Name: "overflowy", Input: map[string]interface{}{}},
		{ID: "c2", Name: "hand_off", Input: map[string]interface{}{}},
	}
}

func TestErrorLesson_NotRecalledWhenAToolEndedTheTurn(t *testing.T) {
	lessons, ctx := overflowLessonStore(t)
	llm := &failAndEndLLM{}
	cfg := DefaultConfig()
	cfg.PatternConfig = DefaultPatternConfig()
	cfg.PatternConfig.UseLLMClassifier = false
	ag := NewAgent(&mockBackend{}, llm, WithConfig(cfg), lessons)
	failing, ending := &overflowTool{}, &handOff{}
	ag.RegisterTool(failing)
	ag.RegisterTool(ending)

	resp, err := ag.Chat(ctx, "s-live", "take me back")
	require.NoError(t, err)
	require.Equal(t, 1, failing.calls, "fixture: the failing call must have run")
	require.Equal(t, "hand_off", resp.Metadata["ended_by"], "fixture: the tool must have ended the turn")
	require.Zero(t, llm.again(), "the model is not asked again after the turn ends")

	sess, ok := ag.memory.GetSession("s-live")
	require.True(t, ok)
	require.Zero(t, errorLessons(sess), "a lesson was recalled for a retry the ended turn does not have")
}

func TestErrorLesson_NotRecalledWhenAToolEndedTheTurnOnCrashResume(t *testing.T) {
	lessons, ctx := overflowLessonStore(t)
	recorder := &recordingEventLog{}
	cfg := DefaultConfig()
	cfg.PatternConfig = DefaultPatternConfig()
	cfg.PatternConfig.UseLLMClassifier = false
	ag := NewAgent(&mockBackend{}, &mockSimpleLLM{}, WithConfig(cfg), WithEventLog(recorder), lessons)
	failing, ending := &overflowTool{}, &handOff{}
	ag.tools.Register(failing)
	ag.tools.Register(ending)

	sess := ag.memory.GetOrCreateSessionWithAgent(ctx, "s-crash", ag.config.Name, "")
	ag.appendMessage(ctx, sess, Message{Role: "user", Content: "take me back"}, true)
	ag.appendMessage(ctx, sess, Message{Role: "assistant", Content: "Taking you back.", ToolCalls: failAndEndBatch()}, false)
	recordTailBatch(t, recorder, sess, 0)

	resp, err := ag.ResumeSession(ctx, "s-crash")
	require.NoError(t, err)
	require.Equal(t, 1, failing.calls, "fixture: the failing call must have run")
	require.Equal(t, 1, ending.calls, "fixture: the ending call must have run")
	require.Equal(t, "hand_off", resp.Metadata["ended_by"], "fixture: the tool must have ended the turn")
	require.Zero(t, errorLessons(sess), "a lesson was recalled for a retry the ended turn does not have")
}

func TestErrorLesson_NotRecalledWhenAToolEndedTheTurnOnParkResume(t *testing.T) {
	lessons, ctx := overflowLessonStore(t)
	sessions, err := NewSessionStore(filepath.Join(t.TempDir(), "park.db"), observability.NewNoOpTracer())
	require.NoError(t, err)
	t.Cleanup(func() { _ = sessions.Close() })
	requests := shuttle.NewInMemoryHumanRequestStore()
	llm := &failAndEndLLM{}
	cfg := DefaultConfig()
	cfg.PatternConfig = DefaultPatternConfig()
	cfg.PatternConfig.UseLLMClassifier = false
	// Both calls need approval, so the whole batch parks and both run on resume.
	ag := NewAgent(&mockBackend{}, llm, WithConfig(cfg), WithMemory(NewMemoryWithStore(sessions)),
		WithHITLPark(requests, 0, NewProgressNotifier()),
		WithAdmissionHooks(shuttle.NewChain([]shuttle.Hook{scopedAskHook{tool: "overflowy"}, scopedAskHook{tool: "hand_off"}}, nil, nil)),
		lessons)
	failing, ending := &overflowTool{}, &handOff{}
	ag.RegisterTool(failing)
	ag.RegisterTool(ending)

	_, err = ag.Chat(ctx, "s-park", "take me back")
	var parked *TurnParkedError
	require.True(t, errors.As(err, &parked), "fixture: the batch must park, got %v", err)
	require.Zero(t, failing.calls, "fixture: nothing runs before the approval")
	reqs, err := requests.ListBySession(ctx, "s-park")
	require.NoError(t, err)
	require.Len(t, reqs, 1, "fixture: one parked request")

	resp, err := ag.ResumeChat(ctx, "s-park", ParkDecision{RequestID: reqs[0].ID, ItemIDs: paramKeys(reqs[0]), Approved: true}, nil)
	require.NoError(t, err)
	require.Equal(t, 1, failing.calls, "fixture: the failing call must have run on resume")
	require.Equal(t, 1, ending.calls, "fixture: the ending call must have run on resume")
	require.Equal(t, "hand_off", resp.Metadata["ended_by"], "fixture: the tool must have ended the turn")

	sess, ok := ag.memory.GetSession("s-park")
	require.True(t, ok)
	require.Zero(t, errorLessons(sess), "a lesson was recalled for a retry the ended turn does not have")
}
