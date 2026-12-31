// Copyright 2026 Teradata
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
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
)

// A session's turns are counted on its row, for its owner: a session with no
// row has had none, and a count that finds no row to move says so
// (agent.ErrTurnNotCounted), for a session that does not exist and for one
// another owner holds.
func TestSessionTurns_CountedOnTheRow(t *testing.T) {
	_, pool := artifactScopeStore(t)
	store := NewSessionStore(pool, observability.NewNoOpTracer(), nil)
	var _ agent.TurnCounter = store

	owner, sessionID := asUniqueID("user-turns"), asUniqueID("sess-turns")
	ctx := ContextWithUserID(context.Background(), owner)
	require.NoError(t, store.SaveSession(ctx, &agent.Session{
		ID: sessionID, AgentID: "turns-agent", UserID: owner, CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
	}))
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), "DELETE FROM sessions WHERE id = $1", sessionID)
	})

	turns, err := store.Turns(ctx, sessionID)
	require.NoError(t, err)
	require.EqualValues(t, 0, turns)
	require.NoError(t, store.CountTurn(ctx, sessionID))
	require.NoError(t, store.CountTurn(ctx, sessionID))
	turns, err = store.Turns(ctx, sessionID)
	require.NoError(t, err)
	require.EqualValues(t, 2, turns)

	turns, err = store.Turns(ctx, asUniqueID("no-row"))
	require.NoError(t, err)
	require.EqualValues(t, 0, turns, "a session with no row has turns")
	require.ErrorIs(t, store.CountTurn(ctx, asUniqueID("no-row")), agent.ErrTurnNotCounted,
		"a count that matched no row must be reported")

	other := ContextWithUserID(context.Background(), asUniqueID("someone-else"))
	turns, err = store.Turns(other, sessionID)
	require.NoError(t, err)
	require.EqualValues(t, 0, turns, "another owner read the session's turns")
	require.ErrorIs(t, store.CountTurn(other, sessionID), agent.ErrTurnNotCounted,
		"another owner's count must not move the session's turns")
	turns, err = store.Turns(ctx, sessionID)
	require.NoError(t, err)
	require.EqualValues(t, 2, turns, "another owner counted a turn on the session")
}
