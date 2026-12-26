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
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/teradata-labs/loom/pkg/agent"
	"github.com/teradata-labs/loom/pkg/observability"
)

// A session row the store cannot read fails the load of its owner only. The
// owner filter is in the load's query (id, user_id), so a row of another user
// is never returned and never scanned: for that caller it reads as the miss
// that a missing id gives. CallerOwnsSession says "yours" to the owner alone
// and reads no session data. The server relies on both
// (MultiAgentServer.findSessionOwner): it answers UNAVAILABLE for the owner's
// unreadable session, and must never answer it for another user's.
//
// The row is made unreadable with a NULL total_cost_usd, which the load scans
// into a float64. Runs as the superuser of the test container and as a role
// that row-level security applies to, which is how a deployment connects.
// Runs in the ordinary gate: CI sets TEST_POSTGRES_URL, a local run without
// one skips.
func TestLoadSession_UnreadableRowFailsForItsOwnerOnly_Postgres(t *testing.T) {
	admin := migratedAdminPool(t)
	pools := []struct {
		name string
		pool func(t *testing.T) *pgxpool.Pool
	}{
		{name: "superuser role", pool: func(*testing.T) *pgxpool.Pool { return admin }},
		{name: "role subject to row-level security", pool: func(t *testing.T) *pgxpool.Pool { return rlsSubjectPool(t, admin) }},
	}
	for _, p := range pools {
		t.Run(p.name, func(t *testing.T) {
			ctx := context.Background()
			store := NewSessionStore(p.pool(t), observability.NewNoOpTracer(), zap.NewNop())
			owner, other := hrUniqueID("unreadable-owner"), hrUniqueID("unreadable-other")
			sessionID, missingID := hrUniqueID("unreadable-sess"), hrUniqueID("unreadable-missing")
			ownerCtx, otherCtx := ContextWithUserID(ctx, owner), ContextWithUserID(ctx, other)
			t.Cleanup(func() {
				_, _ = admin.Exec(context.Background(), "DELETE FROM messages WHERE user_id = $1", owner)
				_, _ = admin.Exec(context.Background(), "DELETE FROM sessions WHERE user_id = $1", owner)
			})
			now := time.Now().UTC()
			require.NoError(t, store.SaveSession(ownerCtx, &agent.Session{ID: sessionID, AgentID: "a", CreatedAt: now, UpdatedAt: now}),
				"the owner's session must save")
			require.NoError(t, store.SaveMessage(ownerCtx, sessionID, &agent.Message{Role: "user", Content: "hello", Timestamp: now}, true),
				"the owner's message must save")

			loaded, err := store.LoadSession(ownerCtx, sessionID)
			require.NoError(t, err, "the owner loads the session before the row is damaged")
			require.NotNil(t, loaded, "the owner's session must be there")

			tag, err := admin.Exec(ctx, "UPDATE sessions SET total_cost_usd = NULL WHERE id = $1", sessionID)
			require.NoError(t, err, "the row must be made unreadable")
			require.EqualValues(t, 1, tag.RowsAffected(), "exactly the owner's row is damaged")

			// The owner: the load fails, and not as "no such session".
			loaded, err = store.LoadSession(ownerCtx, sessionID)
			require.Error(t, err, "the owner's load of an unreadable row must fail")
			assert.Nil(t, loaded, "a failed load returns no session")
			assert.False(t, errors.Is(err, agent.ErrSessionNotFound), "an unreadable row is not a missing session: %v", err)
			owned, err := store.CallerOwnsSession(ownerCtx, sessionID)
			require.NoError(t, err, "the ownership probe reads no session data, so the unreadable row does not fail it")
			assert.True(t, owned, "the owner owns the unreadable row")

			// Another user: the unreadable row reads exactly as a missing id.
			for name, id := range map[string]string{"the unreadable row of another user": sessionID, "a missing id": missingID} {
				loaded, err = store.LoadSession(otherCtx, id)
				require.NoError(t, err, "%s: the load of another user must not fail", name)
				assert.Nil(t, loaded, "%s: another user gets no session", name)
				owned, err = store.CallerOwnsSession(otherCtx, id)
				require.NoError(t, err, "%s: the ownership probe must answer", name)
				assert.False(t, owned, "%s: another user does not own it", name)
			}

			// Repaired: the owner loads the session with its message.
			_, err = admin.Exec(ctx, "UPDATE sessions SET total_cost_usd = 0 WHERE id = $1", sessionID)
			require.NoError(t, err, "the row must be repaired")
			loaded, err = store.LoadSession(ownerCtx, sessionID)
			require.NoError(t, err, "the owner loads the repaired session")
			require.NotNil(t, loaded, "the repaired session must be there")
			require.Len(t, loaded.Messages, 1, "the repaired session has its message")
		})
	}
}
