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

package postgres

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/teradata-labs/loom/pkg/agent"
	"github.com/teradata-labs/loom/pkg/observability"
	"github.com/teradata-labs/loom/pkg/types"
)

// Every row of a turn is for whoever the turn is for: a row that does not say
// takes the session_context of its turn's first row, and the in-memory message
// is stamped with what was stored. A row that says keeps it, and a turn that
// says nothing is direct.
func TestPGARowIsForWhoeverItsTurnIsFor(t *testing.T) {
	_, pool := artifactScopeStore(t)
	store := NewSessionStore(pool, observability.NewNoOpTracer(), nil)
	user, sessionID := asUniqueID("kind-user"), asUniqueID("kind-conv")
	ctx := ContextWithUserID(context.Background(), user)
	require.NoError(t, store.SaveSession(ctx, &agent.Session{
		ID: sessionID, AgentID: "agent-1", CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
	}))
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), "DELETE FROM messages WHERE session_id = $1", sessionID)
		_, _ = pool.Exec(context.Background(), "DELETE FROM sessions WHERE id = $1", sessionID)
	})

	write := func(role string, kind types.SessionContext, start bool) *agent.Message {
		m := &agent.Message{Role: role, Content: role + " words", SessionContext: kind, Timestamp: time.Now().UTC()}
		require.NoError(t, store.SaveMessage(ctx, sessionID, m, start))
		return m
	}
	write("user", "", true)
	write("assistant", "", false)
	write("user", "loop:run-1@7", true)
	thinking := write("assistant", "", false)
	write("assistant", "coordinator", false)
	write("user", "", true)
	write("assistant", "", false)

	want := []types.SessionContext{"direct", "direct", "loop:run-1@7", "loop:run-1@7", "coordinator", "direct", "direct"}
	got, err := store.LoadMessages(ctx, sessionID)
	require.NoError(t, err)
	require.Len(t, got, len(want))
	for i, m := range got {
		require.Equal(t, want[i], m.SessionContext, "row %d (%s)", i+1, m.Role)
	}
	require.Equal(t, types.SessionContext("loop:run-1@7"), thinking.SessionContext, "the in-memory message was not stamped")
}

// A row written before the session's first turn is in no turn. When it says
// nothing it is direct, also when an earlier row outside any turn was shared:
// only a turn's first row gives its context to the rows after it.
func TestPGARowOutsideAnyTurnIsDirect(t *testing.T) {
	_, pool := artifactScopeStore(t)
	store := NewSessionStore(pool, observability.NewNoOpTracer(), nil)
	user, sessionID := asUniqueID("kind0-user"), asUniqueID("kind0-conv")
	ctx := ContextWithUserID(context.Background(), user)
	require.NoError(t, store.SaveSession(ctx, &agent.Session{
		ID: sessionID, AgentID: "agent-1", CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
	}))
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), "DELETE FROM messages WHERE session_id = $1", sessionID)
		_, _ = pool.Exec(context.Background(), "DELETE FROM sessions WHERE id = $1", sessionID)
	})

	write := func(role string, kind types.SessionContext, start bool) *agent.Message {
		m := &agent.Message{Role: role, Content: role + " words", SessionContext: kind, Timestamp: time.Now().UTC()}
		require.NoError(t, store.SaveMessage(ctx, sessionID, m, start))
		return m
	}
	write("user", "shared", false)
	outside := write("assistant", "", false)
	write("user", "shared", true)
	write("assistant", "", false)

	want := []types.SessionContext{"shared", "direct", "shared", "shared"}
	got, err := store.LoadMessages(ctx, sessionID)
	require.NoError(t, err)
	require.Len(t, got, len(want))
	for i, m := range got {
		require.Equal(t, want[i], m.SessionContext, "row %d (%s, turn %d)", i+1, m.Role, m.Turn)
	}
	require.Equal(t, types.SessionContext("direct"), outside.SessionContext, "the in-memory message was not stamped")
}

// One insert derives a row's session_context from its turn and stores its
// thinking text and its stop reason. A reply that says nothing of who it is
// for takes its turn's context and is read back with both; the reply of the
// next turn has its own.
func TestPGARowThatTakesItsTurnsContextKeepsItsThinkingAndStopReason(t *testing.T) {
	_, pool := artifactScopeStore(t)
	store := NewSessionStore(pool, observability.NewNoOpTracer(), nil)
	user, sessionID := asUniqueID("kindthink-user"), asUniqueID("kindthink-conv")
	ctx := ContextWithUserID(context.Background(), user)
	require.NoError(t, store.SaveSession(ctx, &agent.Session{
		ID: sessionID, AgentID: "agent-1", CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
	}))
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), "DELETE FROM messages WHERE session_id = $1", sessionID)
		_, _ = pool.Exec(context.Background(), "DELETE FROM sessions WHERE id = $1", sessionID)
	})

	write := func(m *agent.Message, start bool) *agent.Message {
		m.Timestamp = time.Now().UTC()
		require.NoError(t, store.SaveMessage(ctx, sessionID, m, start))
		return m
	}
	write(&agent.Message{Role: "user", Content: "a loop stopped", SessionContext: "loop:run-1@7"}, true)
	reply := write(&agent.Message{Role: "assistant", Content: "looking", Thinking: "why it stopped", StopReason: "tool_use"}, false)
	write(&agent.Message{Role: "user", Content: "hello"}, true)
	write(&agent.Message{Role: "assistant", Content: "hi", Thinking: "a greeting", StopReason: "end_turn"}, false)

	require.Equal(t, types.SessionContext("loop:run-1@7"), reply.SessionContext, "the in-memory reply was not stamped")
	require.Equal(t, int64(1), reply.Turn)

	got, err := store.LoadMessages(ctx, sessionID)
	require.NoError(t, err)
	require.Len(t, got, 4)
	for _, want := range []struct {
		row            int
		kind           types.SessionContext
		turn           int64
		thinking, stop string
	}{
		{0, "loop:run-1@7", 1, "", ""},
		{1, "loop:run-1@7", 1, "why it stopped", "tool_use"},
		{2, "direct", 2, "", ""},
		{3, "direct", 2, "a greeting", "end_turn"},
	} {
		m := got[want.row]
		require.Equal(t, want.kind, m.SessionContext, "row %d (%s) context", want.row+1, m.Role)
		require.Equal(t, want.turn, m.Turn, "row %d (%s) turn", want.row+1, m.Role)
		require.Equal(t, want.thinking, m.Thinking, "row %d (%s) thinking", want.row+1, m.Role)
		require.Equal(t, want.stop, m.StopReason, "row %d (%s) stop reason", want.row+1, m.Role)
	}
}
