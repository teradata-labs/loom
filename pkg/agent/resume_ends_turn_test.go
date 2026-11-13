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

// A resumed turn can also end because a tool ended it. The resume paths
// (ResumeChat, ResumeSession) then write no final reply, as Chat writes none:
// the words and the cost of the call that ended the turn are on its stored
// row already, and a second row would hold both twice.

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	llmtypes "github.com/teradata-labs/loom/pkg/llm/types"
	"github.com/teradata-labs/loom/pkg/observability"
	"github.com/teradata-labs/loom/pkg/shuttle"
)

// endingWords is what the model says alongside the call that ends the turn.
const endingWords = "Taking you back."

// endingCall is the LLM reply whose hand_off call ends the turn, at cost.
func endingCall(cost float64) *LLMResponse {
	return &LLMResponse{
		Content:    endingWords,
		ToolCalls:  []llmtypes.ToolCall{{ID: "c-end", Name: "hand_off", Input: map[string]interface{}{}}},
		StopReason: "tool_use",
		Usage:      llmtypes.Usage{InputTokens: 90, OutputTokens: 4, TotalTokens: 94, CostUSD: cost},
	}
}

// newEndsTurnStore opens a SQLite session store that the test closes.
func newEndsTurnStore(t *testing.T) *SessionStore {
	t.Helper()
	sessions, err := NewSessionStore(filepath.Join(t.TempDir(), "ends-turn.db"), observability.NewNoOpTracer())
	require.NoError(t, err, "open the session store")
	t.Cleanup(func() { _ = sessions.Close() })
	return sessions
}

// assertEndedOnce checks the stored rows after a resumed turn that a tool
// ended: the ending words are stored once, and the stored rows sum to want.
func assertEndedOnce(t *testing.T, sessions *SessionStore, sessionID string, resp *Response, want float64) {
	t.Helper()
	ctx := context.Background()
	assert.Equal(t, "hand_off", resp.Metadata["ended_by"], "the reply does not say what ended the turn")
	assert.Equal(t, endingWords, resp.Content, "the turn's reply is not what was said with the call")

	stored, err := sessions.LoadMessages(ctx, sessionID)
	require.NoError(t, err, "load the stored rows")
	count := 0
	for _, m := range stored {
		if m.Role == "assistant" && m.Content == endingWords {
			count++
		}
	}
	assert.Equal(t, 1, count, "the ending words are stored %d times, want once", count)

	rows, err := sessions.SessionCost(ctx, sessionID)
	require.NoError(t, err, "read the stored cost")
	assert.InDelta(t, want, rows, 1e-9, "the stored rows do not hold what the calls cost, once each")
}

// ResumeChat: the parked batch runs under approval, and the next call's
// hand_off ends the turn. The session's stored cost is the parking turn's
// TurnUsage plus the resumed turn's TurnUsage, and nothing more.
func TestResumeChat_ATurnAToolEndedWritesNoFinalReply(t *testing.T) {
	t.Parallel()
	cfg := DefaultConfig()
	cfg.PatternConfig = DefaultPatternConfig()
	cfg.PatternConfig.UseLLMClassifier = false
	sessions := newEndsTurnStore(t)
	requests := shuttle.NewInMemoryHumanRequestStore()
	llm := &usageScriptLLM{responses: []*LLMResponse{
		{ToolCalls: []llmtypes.ToolCall{{ID: "c-w", Name: "export_csv", Input: map[string]interface{}{"v": "w"}}}, StopReason: "tool_use",
			Usage: llmtypes.Usage{InputTokens: 120, OutputTokens: 5, TotalTokens: 125, CostUSD: 0.02}},
		endingCall(0.03),
	}}
	ag := NewAgent(&mockBackend{}, llm, WithConfig(cfg), WithMemory(NewMemoryWithStore(sessions)),
		WithHITLPark(requests, 0, NewProgressNotifier()),
		WithAdmissionHooks(shuttle.NewChain([]shuttle.Hook{scopedAskHook{tool: "export_csv"}}, nil, nil)))
	ag.RegisterTool(&countingTool{name: "export_csv"})
	ender := &handOff{}
	ag.RegisterTool(ender)

	ctx := context.Background()
	const sessionID = "s-resume-chat-ends"
	_, err := ag.Chat(ctx, sessionID, "export it")
	var parked *TurnParkedError
	require.True(t, errors.As(err, &parked), "the turn did not park: %v", err)
	reqs, err := requests.ListBySession(ctx, sessionID)
	require.NoError(t, err, "list the parked requests")
	require.Len(t, reqs, 1, "want one parked request")

	resp, err := ag.ResumeChat(ctx, sessionID, ParkDecision{
		RequestID: reqs[0].ID, ItemIDs: paramKeys(reqs[0]), Approved: true,
	}, nil)
	require.NoError(t, err, "ResumeChat")
	require.Equal(t, 1, ender.calls, "the ending tool did not run once")
	assert.InDelta(t, 0.03, resp.TurnUsage.CostUSD, 1e-9, "the resumed turn's TurnUsage is not the ending call's cost")

	assertEndedOnce(t, sessions, sessionID, resp, parked.TurnUsage.CostUSD+resp.TurnUsage.CostUSD)
	live, ok := ag.memory.GetSession(sessionID)
	require.True(t, ok, "the session is not in memory")
	assert.InDelta(t, 0.05, live.TotalCostUSD, 1e-9, "the session total counts a call twice or not at all")
}

// ResumeSession: the crashed turn's batch has its row, so the resume goes
// straight to the next call, whose hand_off ends the turn. The seeded rows
// cost nothing, so the stored cost is the resumed turn's TurnUsage.
func TestResumeSession_ATurnAToolEndedWritesNoFinalReply(t *testing.T) {
	t.Parallel()
	cfg := DefaultConfig()
	cfg.PatternConfig = DefaultPatternConfig()
	cfg.PatternConfig.UseLLMClassifier = false
	sessions := newEndsTurnStore(t)
	recorder := &recordingEventLog{}
	llm := &usageScriptLLM{responses: []*LLMResponse{endingCall(0.03)}}
	ag := NewAgent(&mockBackend{}, llm, WithConfig(cfg), WithMemory(NewMemoryWithStore(sessions)), WithEventLog(recorder))
	ender := &handOff{}
	ag.RegisterTool(ender)

	ctx := context.Background()
	const sessionID = "s-resume-session-ends"
	sess := ag.memory.GetOrCreateSessionWithAgent(ctx, sessionID, ag.config.Name, "")
	ag.appendMessage(ctx, sess, Message{Role: "user", Content: "run crashy"}, true)
	ag.appendMessage(ctx, sess, Message{
		Role:      "assistant",
		ToolCalls: []llmtypes.ToolCall{{ID: "c1", Name: "crashy", Input: map[string]interface{}{}}},
	}, false)
	recordTailBatch(t, recorder, sess, 0)
	ag.appendMessage(ctx, sess, Message{Role: "tool", ToolUseID: "c1", ToolResult: &shuttle.Result{Success: true, Data: "ok"}}, false)

	resp, err := ag.ResumeSession(ctx, sessionID)
	require.NoError(t, err, "ResumeSession")
	require.Equal(t, 1, ender.calls, "the ending tool did not run once")
	assert.InDelta(t, 0.03, resp.TurnUsage.CostUSD, 1e-9, "the resumed turn's TurnUsage is not the ending call's cost")

	assertEndedOnce(t, sessions, sessionID, resp, resp.TurnUsage.CostUSD)
	assert.InDelta(t, 0.03, sess.TotalCostUSD, 1e-9, "the session total counts a call twice or not at all")
}
