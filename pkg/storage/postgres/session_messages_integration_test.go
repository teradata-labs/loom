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

//go:build integration

package postgres

import (
	"context"
	"encoding/json"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/teradata-labs/loom/pkg/agent"
)

// TestMessages_RoundTrip_ContextCompilationColumns proves the full
// save→load path through scanMessages on real postgres: every SELECT lists
// the 000019 columns (evicted, folded, turn) and the scan maps them onto
// agent.Message. This is the exact seam where a column/destination mismatch
// makes every postgres session read fail — it must be exercised on a live
// database, not asserted by migration count.
func TestMessages_RoundTrip_ContextCompilationColumns(t *testing.T) {
	pool := testPool(t)
	store := testSessionStore(t, pool)

	userID := uniqueID("user-rt")
	sessionID := createTestSession(t, store, userID, uniqueID("sess-rt"), "rt-agent")
	ctx := ContextWithUserID(context.Background(), userID)

	// Turn 1: user + assistant tool call + tool result. Turn 2: user.
	save := func(msg agent.Message, turnStart bool) {
		t.Helper()
		require.NoError(t, store.SaveMessage(ctx, sessionID, &msg, turnStart))
	}
	save(agent.Message{Role: "user", Content: "q1"}, true)
	save(agent.Message{Role: "assistant", ToolCalls: []agent.ToolCall{{ID: "c1", Name: "query"}},
		CostUSD: 0.5, InputTokens: 10, OutputTokens: 20, CacheReadTokens: 30, CacheCreateTokens: 7,
		CacheCreate1hTokens: 4, CacheCreate5mTokens: 3, ThinkingTokens: 12, Model: "claude-opus-5-5", Effort: "high",
		Thinking: "the table is small, one query is enough", StopReason: "tool_use"}, false)
	save(agent.Message{Role: "tool", ToolUseID: "c1", Content: "42 rows"}, false)
	save(agent.Message{Role: "user", Content: "q2"}, true)

	// Load back: turn must be derived-at-insert (1,1,1,2), folded false.
	msgs, err := store.LoadMessages(ctx, sessionID)
	require.NoError(t, err, "LoadMessages must scan every selected column")
	require.Len(t, msgs, 4)
	wantTurns := []int64{1, 1, 1, 2}
	for i, m := range msgs {
		require.Equal(t, wantTurns[i], m.Turn, "msg %d turn", i)
		require.False(t, m.Folded, "msg %d folded", i)
	}
	require.Equal(t, "42 rows", msgs[2].Content)
	require.Equal(t, "c1", msgs[2].ToolUseID)

	// What a billed row carries comes back as it was written.
	billed := msgs[1]
	require.Equal(t, "claude-opus-5-5", billed.Model)
	require.Equal(t, "high", billed.Effort)
	require.Equal(t, 4, billed.CacheCreate1hTokens)
	require.Equal(t, 3, billed.CacheCreate5mTokens)
	require.Equal(t, 12, billed.ThinkingTokens)
	require.Equal(t, 7, billed.CacheCreateTokens)

	// The thinking text and the stop reason come back with the message, as
	// in the SQLite store.
	require.Equal(t, "the table is small, one query is enough", billed.Thinking)
	require.Equal(t, "tool_use", billed.StopReason)
	require.Empty(t, msgs[0].Thinking, "a row with no thinking reads back empty")
	require.Empty(t, msgs[0].StopReason, "a row no reply was made from reads back with no stop reason")

	// Relief roundtrip: fold the first user row, its summary carrying the
	// labels it replaces (LabeledFoldStorage) — not nil, so the labeled path
	// is exercised on a live database, not only the nil default.
	firstSeq, err := strconv.ParseInt(msgs[0].ID, 10, 64)
	require.NoError(t, err)
	require.NoError(t, store.FoldMessagesWithLabels(ctx, sessionID, []int64{firstSeq}, 1, "covers msg:1-1\nsummary",
		map[string]string{"tier": "t0,t1"}))

	// The fold snapshot persists the labels it was given.
	snaps, err := store.LoadMemorySnapshots(ctx, sessionID, "fold", 0)
	require.NoError(t, err)
	require.NotEmpty(t, snaps, "the fold must leave its snapshot row")
	var snap struct {
		N      int               `json:"n"`
		Text   string            `json:"text"`
		Labels map[string]string `json:"labels"`
	}
	require.NoError(t, json.Unmarshal([]byte(snaps[len(snaps)-1].Content), &snap))
	require.Equal(t, map[string]string{"tier": "t0,t1"}, snap.Labels,
		"the fold snapshot must carry the summary's labels")

	msgs, err = store.LoadMessages(ctx, sessionID)
	require.NoError(t, err)
	// The folded row is filtered at the read; the rest return intact.
	require.Len(t, msgs, 3, "folded rows are filtered at the database read")
	for _, m := range msgs {
		require.False(t, m.Folded)
	}
	require.Equal(t, int64(1), msgs[1].Turn, "turn survives the roundtrip")

	// LoadSession drives the same scan through its own SELECT.
	sess, err := store.LoadSession(ctx, sessionID)
	require.NoError(t, err, "LoadSession must scan every selected column")
	require.NotNil(t, sess)
}

// TestMessages_CrossAgentReadsFilterFolded proves the two cross-agent readers
// exclude folded rows, matching LoadSession/LoadMessages and the SQLite store.
// Before the fix both queries selected `folded` and never filtered on it, so a
// postgres deployment leaked folded rows into cross-agent context while SQLite
// did not.
func TestMessages_CrossAgentReadsFilterFolded(t *testing.T) {
	pool := testPool(t)
	store := testSessionStore(t, pool)

	userID := uniqueID("user-xa")
	agentID := uniqueID("agent-xa")
	parentID := createTestSession(t, store, userID, uniqueID("sess-parent"), agentID)
	ctx := ContextWithUserID(context.Background(), userID)

	require.NoError(t, store.SaveMessage(ctx, parentID,
		&agent.Message{Role: "user", Content: "folded-away", SessionContext: "coordinator"}, true))
	require.NoError(t, store.SaveMessage(ctx, parentID,
		&agent.Message{Role: "user", Content: "still-here", SessionContext: "coordinator"}, true))

	msgs, err := store.LoadMessages(ctx, parentID)
	require.NoError(t, err)
	require.Len(t, msgs, 2)
	foldSeq, err := strconv.ParseInt(msgs[0].ID, 10, 64)
	require.NoError(t, err)
	require.NoError(t, store.FoldMessagesWithLabels(ctx, parentID, []int64{foldSeq}, 1, "covers msg:1-1\nsummary", nil))

	// Reader 1: by agent.
	byAgent, err := store.LoadMessagesForAgent(ctx, agentID)
	require.NoError(t, err)
	for _, m := range byAgent {
		require.NotEqual(t, "folded-away", m.Content, "LoadMessagesForAgent must not return folded rows")
	}
	require.NotEmpty(t, byAgent, "the unfolded row is still returned")

	// Reader 2: from parent session, via a child session.
	childID := createTestSession(t, store, userID, uniqueID("sess-child"), uniqueID("agent-child"))
	_, err = pool.Exec(ctx, "UPDATE sessions SET parent_session_id = $1 WHERE id = $2", parentID, childID)
	require.NoError(t, err)

	fromParent, err := store.LoadMessagesFromParentSession(ctx, childID)
	require.NoError(t, err)
	require.NotEmpty(t, fromParent, "the unfolded coordinator row is visible to the child")
	for _, m := range fromParent {
		require.NotEqual(t, "folded-away", m.Content, "LoadMessagesFromParentSession must not return folded rows")
	}
}

// Every read of a message returns its thinking text and its stop reason: the
// session with its messages, the session's messages, a span of them, an
// agent's, a parent session's, and both searches. Each read has its own
// SELECT in front of the one scan, so each is read here.
func TestMessages_EveryReadReturnsThinkingAndStopReason(t *testing.T) {
	pool := testPool(t)
	store := testSessionStore(t, pool)

	userID := uniqueID("user-think")
	agentID := uniqueID("agent-think")
	parentID := createTestSession(t, store, userID, uniqueID("sess-think-parent"), agentID)
	ctx := ContextWithUserID(context.Background(), userID)

	const wantThinking = "the quagga question has one answer"
	const wantStop = "max_tokens"
	require.NoError(t, store.SaveMessage(ctx, parentID, &agent.Message{
		Role: "assistant", Content: "quagga", Thinking: wantThinking, StopReason: wantStop,
		SessionContext: "coordinator"}, true))

	childID := createTestSession(t, store, userID, uniqueID("sess-think-child"), uniqueID("agent-think-child"))
	_, err := pool.Exec(ctx, "UPDATE sessions SET parent_session_id = $1 WHERE id = $2", parentID, childID)
	require.NoError(t, err)

	reads := map[string]func() ([]agent.Message, error){
		"LoadSession": func() ([]agent.Message, error) {
			sess, err := store.LoadSession(ctx, parentID)
			if err != nil || sess == nil {
				return nil, err
			}
			return sess.Messages, nil
		},
		"LoadMessages": func() ([]agent.Message, error) { return store.LoadMessages(ctx, parentID) },
		"ListMessagesBySeqRange": func() ([]agent.Message, error) {
			msgs, err := store.LoadMessages(ctx, parentID)
			if err != nil || len(msgs) != 1 {
				return nil, err
			}
			seq, err := strconv.ParseInt(msgs[0].ID, 10, 64)
			if err != nil {
				return nil, err
			}
			return store.ListMessagesBySeqRange(ctx, parentID, seq, seq)
		},
		"LoadMessagesForAgent": func() ([]agent.Message, error) { return store.LoadMessagesForAgent(ctx, agentID) },
		"LoadMessagesFromParentSession": func() ([]agent.Message, error) {
			return store.LoadMessagesFromParentSession(ctx, childID)
		},
		"SearchMessages in a session": func() ([]agent.Message, error) {
			return store.SearchMessages(ctx, parentID, "quagga", 5)
		},
		"SearchMessages in every session": func() ([]agent.Message, error) {
			return store.SearchMessages(ctx, "", "quagga", 5)
		},
		"SearchMessagesByAgent": func() ([]agent.Message, error) {
			return store.SearchMessagesByAgent(ctx, agentID, "quagga", 5)
		},
	}
	for name, read := range reads {
		got, err := read()
		require.NoError(t, err, name)
		require.Len(t, got, 1, name)
		require.Equal(t, wantThinking, got[0].Thinking, "%s: thinking", name)
		require.Equal(t, wantStop, got[0].StopReason, "%s: stop reason", name)
	}
}
