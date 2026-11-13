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

	"github.com/stretchr/testify/require"

	"github.com/teradata-labs/loom/pkg/agent"
)

// This file has no build tag, so the ordinary CI gate (which sets
// TEST_POSTGRES_URL) runs the test below. It skips without that variable.

// TestMessages_TheStoreDoesNotGuessWhoARowIsFor proves on real postgres what
// the SQLite store does: a row that names no session_context is direct, also
// when the row before it is shared, coordinator or a turn kind; a row that
// names one keeps it; RETURNING stamps what was stored onto the in-memory
// message.
func TestMessages_TheStoreDoesNotGuessWhoARowIsFor(t *testing.T) {
	pool := migratedAdminPool(t)
	store := newPGTestSessionStore(pool)

	userID := testUID("user-kind")
	sessionID := saveTestSession(t, store, userID, testUID("sess-kind"), "kind-agent")
	ctx := ContextWithUserID(context.Background(), userID)

	save := func(msg *agent.Message, turnStart bool) {
		t.Helper()
		require.NoError(t, store.SaveMessage(ctx, sessionID, msg, turnStart))
	}
	save(&agent.Message{Role: "user", Content: "from the parent", SessionContext: "shared"}, false)
	beside := agent.Message{Role: "assistant", Content: "beside it"}
	save(&beside, false)
	save(&agent.Message{Role: "user", Content: "loop stopped", SessionContext: "loop:run-1@7"}, true)
	save(&agent.Message{Role: "assistant", ToolCalls: []agent.ToolCall{{ID: "c1", Name: "work"}}}, false)
	save(&agent.Message{Role: "assistant", Content: "report", SessionContext: "coordinator"}, false)
	save(&agent.Message{Role: "user", Content: "hi"}, true)
	save(&agent.Message{Role: "assistant", Content: "hello"}, false)

	msgs, err := store.LoadMessages(ctx, sessionID)
	require.NoError(t, err)
	want := []string{"shared", "direct", "loop:run-1@7", "direct", "coordinator", "direct", "direct"}
	require.Len(t, msgs, len(want))
	for i, m := range msgs {
		require.Equal(t, want[i], string(m.SessionContext), "row %d (%s, turn %d)", i+1, m.Role, m.Turn)
	}
	require.Equal(t, "direct", string(beside.SessionContext), "RETURNING stamps the in-memory message")
}
