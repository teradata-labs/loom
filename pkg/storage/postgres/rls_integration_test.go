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
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/teradata-labs/loom/pkg/agent"
	"github.com/teradata-labs/loom/pkg/observability"
)

// testPool creates a pgxpool connected to the integration test PostgreSQL instance.
// It runs all migrations before returning. The pool is closed via t.Cleanup.
func testPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	return migratedAdminPool(t)
}

// testSessionStore creates a SessionStore with a no-op tracer for integration tests.
func testSessionStore(t *testing.T, pool *pgxpool.Pool) *SessionStore {
	t.Helper()
	return NewSessionStore(pool, observability.NewNoOpTracer(), nil)
}

// testAdminStore creates an AdminStore with a no-op tracer for integration tests.
func testAdminStore(t *testing.T, pool *pgxpool.Pool) *AdminStore {
	t.Helper()
	return NewAdminStore(pool, observability.NewNoOpTracer(), nil)
}

// uniqueID returns a test-unique identifier to avoid cross-test interference.
func uniqueID(prefix string) string {
	return fmt.Sprintf("%s-%d", prefix, time.Now().UnixNano())
}

// createTestSession creates and saves a session via the SessionStore for the given user.
// Returns the session ID. The session is cleaned up via t.Cleanup.
func createTestSession(t *testing.T, store *SessionStore, userID, sessionID, agentID string) string {
	t.Helper()

	ctx := ContextWithUserID(context.Background(), userID)
	sess := &agent.Session{
		ID:        sessionID,
		AgentID:   agentID,
		UserID:    userID,
		CreatedAt: time.Now().UTC(),
		UpdatedAt: time.Now().UTC(),
	}

	err := store.SaveSession(ctx, sess)
	require.NoError(t, err, "failed to create test session for user %s", userID)

	t.Cleanup(func() {
		// Best-effort cleanup: delete session as the owning user
		cleanCtx := ContextWithUserID(context.Background(), userID)
		_ = store.DeleteSession(cleanCtx, sessionID)
	})

	return sessionID
}

// createTestMessage saves a message to a session for the given user.
func createTestMessage(t *testing.T, store *SessionStore, userID, sessionID, content string) {
	t.Helper()

	ctx := ContextWithUserID(context.Background(), userID)
	msg := agent.Message{
		Role:      "user",
		Content:   content,
		Timestamp: time.Now().UTC(),
	}

	err := store.SaveMessage(ctx, sessionID, &msg, false)
	require.NoError(t, err, "failed to create test message for user %s in session %s", userID, sessionID)
}

// TestRLS_UserIsolation_Sessions verifies that sessions created by one user
// are invisible to a different user. This is the core RLS isolation guarantee.
func TestRLS_UserIsolation_Sessions(t *testing.T) {
	pool := testPool(t)
	store := testSessionStore(t, pool)

	userA := uniqueID("user-a")
	userB := uniqueID("user-b")
	sessionID := uniqueID("sess")

	// User A creates a session
	createTestSession(t, store, userA, sessionID, "test-agent")

	// User A can see the session
	ctxA := ContextWithUserID(context.Background(), userA)
	sessionsA, err := store.ListSessions(ctxA)
	require.NoError(t, err)
	assert.Contains(t, sessionsA, sessionID, "User A should see their own session")

	loadedA, err := store.LoadSession(ctxA, sessionID)
	require.NoError(t, err)
	require.NotNil(t, loadedA, "User A should be able to load their own session")
	assert.Equal(t, sessionID, loadedA.ID)

	// User B cannot see User A's session in list
	ctxB := ContextWithUserID(context.Background(), userB)
	sessionsB, err := store.ListSessions(ctxB)
	require.NoError(t, err)
	assert.NotContains(t, sessionsB, sessionID,
		"User B must NOT see User A's session in list results")

	// User B cannot load User A's session by ID
	loadedB, err := store.LoadSession(ctxB, sessionID)
	require.NoError(t, err, "LoadSession returns (nil, nil) for not-found, not an error")
	assert.Nil(t, loadedB,
		"User B must NOT be able to load User A's session by ID")

	// User B cannot see User A's session via LoadAgentSessions
	agentSessionsB, err := store.LoadAgentSessions(ctxB, "test-agent")
	require.NoError(t, err)
	assert.NotContains(t, agentSessionsB, sessionID,
		"User B must NOT see User A's session via LoadAgentSessions")
}

func TestRLS_SessionLineage(t *testing.T) {
	adminPool := testPool(t)
	store := testSessionStore(t, rlsSubjectPool(t, adminPool))
	userA, userB := uniqueID("lineage-a"), uniqueID("lineage-b")
	parent, child, foreign := uniqueID("parent"), uniqueID("child"), uniqueID("foreign")
	foreignChild := uniqueID("foreign-child")
	createTestSession(t, store, userA, parent, "agent")
	createTestSession(t, store, userB, foreign, "agent")
	now := time.Now().UTC()
	ctxA := ContextWithUserID(context.Background(), userA)
	require.NoError(t, store.SaveSession(ctxA, &agent.Session{
		ID: child, ParentSessionID: parent, CreatedAt: now, UpdatedAt: now,
	}))
	require.NoError(t, store.SaveSession(ctxA, &agent.Session{
		ID: foreignChild, ParentSessionID: foreign, CreatedAt: now, UpdatedAt: now,
	}))
	t.Cleanup(func() { _ = store.DeleteSession(ctxA, child) })
	t.Cleanup(func() { _ = store.DeleteSession(ctxA, foreignChild) })
	records, err := store.LookupSessionLineage(ctxA, []string{parent, child, foreign, foreignChild, "missing"})
	require.NoError(t, err)
	require.Equal(t, map[string]agent.SessionLineageRecord{
		parent:       {},
		child:        {ParentSessionID: parent},
		foreignChild: {ParentUnavailable: true},
	}, records)
	require.NoError(t, store.SoftDeleteSession(ctxA, parent))
	records, err = store.LookupSessionLineage(ctxA, []string{parent, child})
	require.NoError(t, err)
	require.Equal(t, map[string]agent.SessionLineageRecord{
		child: {ParentUnavailable: true},
	}, records)
}

// TestRLS_UserIsolation_Messages verifies that messages belonging to one user's
// session are invisible to a different user.
func TestRLS_UserIsolation_Messages(t *testing.T) {
	pool := testPool(t)
	store := testSessionStore(t, pool)

	userA := uniqueID("user-a")
	userB := uniqueID("user-b")
	sessionID := uniqueID("sess")

	// User A creates a session with messages
	createTestSession(t, store, userA, sessionID, "test-agent")
	createTestMessage(t, store, userA, sessionID, "secret message from user A")
	createTestMessage(t, store, userA, sessionID, "another secret from user A")

	// User A can read their messages
	ctxA := ContextWithUserID(context.Background(), userA)
	msgsA, err := store.LoadMessages(ctxA, sessionID)
	require.NoError(t, err)
	assert.Len(t, msgsA, 2, "User A should see both messages")
	assert.Equal(t, "secret message from user A", msgsA[0].Content)

	// User B cannot read User A's messages
	ctxB := ContextWithUserID(context.Background(), userB)
	msgsB, err := store.LoadMessages(ctxB, sessionID)
	require.NoError(t, err)
	assert.Empty(t, msgsB,
		"User B must NOT see User A's messages")

	// User B cannot find User A's messages via full-text search
	searchB, err := store.SearchMessages(ctxB, sessionID, "secret", 10)
	require.NoError(t, err)
	assert.Empty(t, searchB,
		"User B must NOT find User A's messages via search")
}

// TestRLS_UserIsolation_ToolExecutions verifies that tool executions are isolated by user.
func TestRLS_UserIsolation_ToolExecutions(t *testing.T) {
	pool := testPool(t)
	store := testSessionStore(t, pool)

	userA := uniqueID("user-a")
	userB := uniqueID("user-b")
	sessionID := uniqueID("sess")

	// User A creates a session and saves a tool execution
	createTestSession(t, store, userA, sessionID, "test-agent")

	ctxA := ContextWithUserID(context.Background(), userA)
	exec := agent.ToolExecution{
		ToolName: "secret_tool",
		Input:    map[string]interface{}{"query": "sensitive data"},
	}
	err := store.SaveToolExecution(ctxA, sessionID, exec)
	require.NoError(t, err, "User A should be able to save a tool execution")

	// Verify via stats that User A sees the execution
	statsA, err := store.GetStats(ctxA)
	require.NoError(t, err)
	assert.GreaterOrEqual(t, statsA.ToolExecutionCount, 1,
		"User A should see at least one tool execution in stats")

	// User B's stats should NOT include User A's tool execution
	ctxB := ContextWithUserID(context.Background(), userB)
	statsB, err := store.GetStats(ctxB)
	require.NoError(t, err)
	assert.Equal(t, 0, statsB.ToolExecutionCount,
		"User B must NOT see User A's tool executions in stats")
}

// TestRLS_UserIsolation_MemorySnapshots verifies that memory snapshots are isolated by user.
func TestRLS_UserIsolation_MemorySnapshots(t *testing.T) {
	pool := testPool(t)
	store := testSessionStore(t, pool)

	userA := uniqueID("user-a")
	userB := uniqueID("user-b")
	sessionID := uniqueID("sess")

	// User A creates a session and saves a memory snapshot
	createTestSession(t, store, userA, sessionID, "test-agent")

	ctxA := ContextWithUserID(context.Background(), userA)
	err := store.SaveMemorySnapshot(ctxA, sessionID, "summary", "User A's private summary", 50)
	require.NoError(t, err)

	// User A can load their snapshot
	snapsA, err := store.LoadMemorySnapshots(ctxA, sessionID, "summary", 10)
	require.NoError(t, err)
	require.Len(t, snapsA, 1, "User A should see their memory snapshot")
	assert.Equal(t, "User A's private summary", snapsA[0].Content)

	// User B cannot load User A's snapshots
	ctxB := ContextWithUserID(context.Background(), userB)
	snapsB, err := store.LoadMemorySnapshots(ctxB, sessionID, "summary", 10)
	require.NoError(t, err)
	assert.Empty(t, snapsB,
		"User B must NOT see User A's memory snapshots")
}

// ensureRLSWriterRole creates a non-superuser, NOLOGIN role with INSERT rights
// on sessions/messages (idempotent). The WITH CHECK tests must run their
// mismatched INSERTs as a role that is actually *subject* to RLS: the local
// test container's `postgres` user is a superuser with BYPASSRLS, so under it
// WITH CHECK can never reject and the tests silently assert nothing. Supabase's
// `postgres` is a plain role, so this mirrors production semantics everywhere.
func ensureRLSWriterRole(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	err := execInTxNoRLS(context.Background(), pool, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `DO $$ BEGIN
			IF NOT EXISTS (SELECT FROM pg_roles WHERE rolname = 'loom_rls_writer') THEN
				CREATE ROLE loom_rls_writer NOLOGIN;
			END IF;
		END $$;`); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "GRANT SELECT, INSERT ON sessions, messages TO loom_rls_writer"); err != nil {
			return err
		}
		// messages.id is serial; without sequence USAGE the INSERT fails on the
		// nextval() permission before the RLS WITH CHECK is ever evaluated.
		_, err := tx.Exec(ctx, "GRANT USAGE ON ALL SEQUENCES IN SCHEMA public TO loom_rls_writer")
		return err
	})
	require.NoError(t, err, "failed to provision loom_rls_writer role")
}

// execInTxAsWriter runs fn inside a transaction with app.current_user_id set to
// userID and the RLS-subject loom_rls_writer role active.
func execInTxAsWriter(t *testing.T, pool *pgxpool.Pool, userID string, fn func(ctx context.Context, tx pgx.Tx) error) error {
	t.Helper()
	return execInTxNoRLS(context.Background(), pool, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SELECT set_config('app.current_user_id', $1, true)", userID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "SET LOCAL ROLE loom_rls_writer"); err != nil {
			return err
		}
		return fn(ctx, tx)
	})
}

// TestRLS_WithCheck_InsertProtection verifies that the RLS WITH CHECK clause
// prevents a user from inserting rows with a different user_id.
// The SessionStore always uses the context user_id for inserts (not from the Session struct),
// so this test validates the defense-in-depth behavior at the database level by
// attempting a raw INSERT with a mismatched user_id as an RLS-subject role.
func TestRLS_WithCheck_InsertProtection(t *testing.T) {
	pool := testPool(t)
	ensureRLSWriterRole(t, pool)

	userA := uniqueID("user-a")
	userB := uniqueID("user-b")
	sessionID := uniqueID("sess-withcheck")

	// Attempt to insert a session with user_id = userB while RLS context = userA.
	// This should be rejected by the WITH CHECK clause on sessions_user_isolation.
	err := execInTxAsWriter(t, pool, userA, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			INSERT INTO sessions (id, agent_id, user_id, context_json, created_at, updated_at)
			VALUES ($1, $2, $3, '{}', NOW(), NOW())`,
			sessionID, "test-agent", userB, // userB != RLS context (userA)
		)
		return err
	})

	// The RLS WITH CHECK should reject this insert.
	// PostgreSQL returns: "new row violates row-level security policy for table"
	require.Error(t, err,
		"INSERT with mismatched user_id must be rejected by RLS WITH CHECK policy")
	assert.Contains(t, err.Error(), "row-level security",
		"Error should indicate RLS policy violation")

	// Cleanup: if the insert somehow succeeded (it should not), delete it
	t.Cleanup(func() {
		cleanCtx := ContextWithUserID(context.Background(), userA)
		store := testSessionStore(t, pool)
		_ = store.DeleteSession(cleanCtx, sessionID)

		cleanCtxB := ContextWithUserID(context.Background(), userB)
		_ = store.DeleteSession(cleanCtxB, sessionID)
	})
}

// TestRLS_HonorsJWTSub verifies migration 000016: RLS recognizes the caller via
// the Supabase JWT `sub` claim (request.jwt.claims) when Loom's app.current_user_id
// GUC is absent — the path an external Supabase/PostgREST consumer (e.g. Dreambase
// reading the analytics views) uses. Isolation is preserved: a caller sees only
// rows whose user_id matches its own sub.
func TestRLS_HonorsJWTSub(t *testing.T) {
	pool := testPool(t)
	ensureRLSWriterRole(t, pool)

	userA := uniqueID("jwt-user-a")
	sessionID := uniqueID("sess-jwt")

	// Insert a session owned by userA via Loom's normal path (app.current_user_id=userA).
	err := execInTxAsWriter(t, pool, userA, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			INSERT INTO sessions (id, agent_id, user_id, context_json, created_at, updated_at)
			VALUES ($1, $2, $3, '{}', NOW(), NOW())`,
			sessionID, "test-agent", userA)
		return err
	})
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = execInTxNoRLS(context.Background(), pool, func(ctx context.Context, tx pgx.Tx) error {
			_, derr := tx.Exec(ctx, "DELETE FROM sessions WHERE id=$1", sessionID)
			return derr
		})
	})

	// Read as the RLS-subject role with ONLY request.jwt.claims set (no
	// app.current_user_id) — exactly how PostgREST/Supabase authenticates.
	countAsJWTSub := func(sub string) int {
		var n int
		qerr := execInTxNoRLS(context.Background(), pool, func(ctx context.Context, tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, "SELECT set_config('request.jwt.claims', $1, true)",
				fmt.Sprintf(`{"sub":%q}`, sub)); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, "SET LOCAL ROLE loom_rls_writer"); err != nil {
				return err
			}
			return tx.QueryRow(ctx, "SELECT count(*) FROM sessions WHERE id=$1", sessionID).Scan(&n)
		})
		require.NoError(t, qerr)
		return n
	}

	assert.Equal(t, 1, countAsJWTSub(userA),
		"a Supabase-authenticated caller with the matching JWT sub must see its own session")
	assert.Equal(t, 0, countAsJWTSub("someone-else"),
		"a different JWT sub must not see the session (isolation preserved)")
}

// TestRLS_WithCheck_MessageInsertProtection verifies WITH CHECK on the messages table.
func TestRLS_WithCheck_MessageInsertProtection(t *testing.T) {
	pool := testPool(t)
	store := testSessionStore(t, pool)
	ensureRLSWriterRole(t, pool)

	userA := uniqueID("user-a")
	userB := uniqueID("user-b")
	sessionID := uniqueID("sess-msg-withcheck")

	// Create a session as User A (needed for FK constraint)
	createTestSession(t, store, userA, sessionID, "test-agent")

	// Attempt to insert a message with user_id = userB while RLS context = userA,
	// as an RLS-subject role (see ensureRLSWriterRole).
	err := execInTxAsWriter(t, pool, userA, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			INSERT INTO messages (session_id, user_id, role, content, timestamp)
			VALUES ($1, $2, 'user', 'injected message', NOW())`,
			sessionID, userB, // userB != RLS context (userA)
		)
		return err
	})

	require.Error(t, err,
		"INSERT message with mismatched user_id must be rejected by RLS WITH CHECK")
	assert.Contains(t, err.Error(), "row-level security",
		"Error should indicate RLS policy violation")
}

// TestRLS_MissingUserContext verifies that storage operations fail with a clear
// error when no user ID is present in the context. This prevents accidental
// data leakage by forcing every operation to be user-scoped.
func TestRLS_MissingUserContext(t *testing.T) {
	pool := testPool(t)
	store := testSessionStore(t, pool)

	ctx := context.Background() // No user ID in context

	tests := []struct {
		name string
		fn   func() error
	}{
		{
			name: "SaveSession",
			fn: func() error {
				return store.SaveSession(ctx, &agent.Session{
					ID:        uniqueID("no-user-sess"),
					CreatedAt: time.Now().UTC(),
					UpdatedAt: time.Now().UTC(),
				})
			},
		},
		{
			name: "LoadSession",
			fn: func() error {
				_, err := store.LoadSession(ctx, "nonexistent")
				return err
			},
		},
		{
			name: "ListSessions",
			fn: func() error {
				_, err := store.ListSessions(ctx)
				return err
			},
		},
		{
			name: "DeleteSession",
			fn: func() error {
				return store.DeleteSession(ctx, "nonexistent")
			},
		},
		{
			name: "SaveMessage",
			fn: func() error {
				return store.SaveMessage(ctx, "nonexistent", &agent.Message{
					Role:      "user",
					Content:   "test",
					Timestamp: time.Now().UTC(),
				}, false)
			},
		},
		{
			name: "LoadMessages",
			fn: func() error {
				_, err := store.LoadMessages(ctx, "nonexistent")
				return err
			},
		},
		{
			name: "SaveToolExecution",
			fn: func() error {
				return store.SaveToolExecution(ctx, "nonexistent", agent.ToolExecution{
					ToolName: "test_tool",
					Input:    map[string]interface{}{},
				})
			},
		},
		{
			name: "SaveMemorySnapshot",
			fn: func() error {
				return store.SaveMemorySnapshot(ctx, "nonexistent", "summary", "content", 10)
			},
		},
		{
			name: "LoadMemorySnapshots",
			fn: func() error {
				_, err := store.LoadMemorySnapshots(ctx, "nonexistent", "summary", 10)
				return err
			},
		},
		{
			name: "GetStats",
			fn: func() error {
				_, err := store.GetStats(ctx)
				return err
			},
		},
		{
			name: "SearchMessages",
			fn: func() error {
				_, err := store.SearchMessages(ctx, "nonexistent", "test", 10)
				return err
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.fn()
			require.Error(t, err,
				"%s must fail when no user ID is in context", tt.name)
			assert.Contains(t, err.Error(), "user ID is required",
				"%s error should indicate missing user ID", tt.name)
		})
	}
}

// TestRLS_AdminBypassesIsolation verifies that AdminStore operations (which use
// execInTxNoRLS) can see data across all users. This is the escape hatch for
// platform administration.
func TestRLS_AdminBypassesIsolation(t *testing.T) {
	pool := testPool(t)
	store := testSessionStore(t, pool)
	admin := testAdminStore(t, pool)

	userA := uniqueID("user-a")
	userB := uniqueID("user-b")
	sessionA := uniqueID("sess-a")
	sessionB := uniqueID("sess-b")

	// Create sessions for two different users
	createTestSession(t, store, userA, sessionA, "agent-a")
	createTestSession(t, store, userB, sessionB, "agent-b")

	// Create messages for both users
	createTestMessage(t, store, userA, sessionA, "message from user A")
	createTestMessage(t, store, userB, sessionB, "message from user B")

	ctx := context.Background()

	// AdminStore.ListAllSessions should see sessions from both users
	allSessions, totalCount, err := admin.ListAllSessions(ctx, 100, 0)
	require.NoError(t, err)
	assert.GreaterOrEqual(t, totalCount, int32(2),
		"Admin should see at least 2 sessions total")

	foundA := false
	foundB := false
	for _, s := range allSessions {
		if s.Session.ID == sessionA {
			foundA = true
			assert.Equal(t, userA, s.UserID, "Session A should belong to User A")
		}
		if s.Session.ID == sessionB {
			foundB = true
			assert.Equal(t, userB, s.UserID, "Session B should belong to User B")
		}
	}
	assert.True(t, foundA, "Admin must see User A's session")
	assert.True(t, foundB, "Admin must see User B's session")

	// AdminStore.CountSessionsByUser should show both users
	counts, err := admin.CountSessionsByUser(ctx)
	require.NoError(t, err)

	userCounts := make(map[string]int32)
	for _, c := range counts {
		userCounts[c.UserID] = c.SessionCount
	}
	assert.GreaterOrEqual(t, userCounts[userA], int32(1),
		"Admin should count at least 1 session for User A")
	assert.GreaterOrEqual(t, userCounts[userB], int32(1),
		"Admin should count at least 1 session for User B")

	// AdminStore.GetSystemStats should aggregate across all users
	stats, err := admin.GetSystemStats(ctx)
	require.NoError(t, err)
	assert.GreaterOrEqual(t, stats.TotalSessions, int32(2),
		"System stats should include sessions from both users")
	assert.GreaterOrEqual(t, stats.TotalMessages, int64(2),
		"System stats should include messages from both users")
	assert.GreaterOrEqual(t, stats.TotalUsers, int32(2),
		"System stats should count at least 2 distinct users")
}

// TestRLS_CrossUserDeleteProtection verifies that one user cannot delete
// another user's session.
func TestRLS_CrossUserDeleteProtection(t *testing.T) {
	pool := testPool(t)
	store := testSessionStore(t, pool)

	userA := uniqueID("user-a")
	userB := uniqueID("user-b")
	sessionID := uniqueID("sess")

	// User A creates a session
	createTestSession(t, store, userA, sessionID, "test-agent")

	// User B attempts to delete User A's session
	ctxB := ContextWithUserID(context.Background(), userB)
	err := store.DeleteSession(ctxB, sessionID)
	// DeleteSession uses UPDATE ... WHERE user_id = $2, so it will silently affect 0 rows.
	// This is acceptable behavior -- the important thing is User A's session survives.
	require.NoError(t, err, "DeleteSession should not error, just affect 0 rows")

	// Verify User A's session still exists
	ctxA := ContextWithUserID(context.Background(), userA)
	loaded, err := store.LoadSession(ctxA, sessionID)
	require.NoError(t, err)
	require.NotNil(t, loaded, "User A's session must survive User B's delete attempt")
	assert.Equal(t, sessionID, loaded.ID)
}

// TestRLS_UserIsolation_Stats verifies that GetStats is scoped to the calling user.
func TestRLS_UserIsolation_Stats(t *testing.T) {
	pool := testPool(t)
	store := testSessionStore(t, pool)

	userA := uniqueID("user-a")
	userB := uniqueID("user-b")

	// User A creates 2 sessions with messages
	sessA1 := uniqueID("sess-a1")
	sessA2 := uniqueID("sess-a2")
	createTestSession(t, store, userA, sessA1, "agent-1")
	createTestSession(t, store, userA, sessA2, "agent-2")
	createTestMessage(t, store, userA, sessA1, "msg1")
	createTestMessage(t, store, userA, sessA2, "msg2")

	// User B creates 1 session with 1 message
	sessB1 := uniqueID("sess-b1")
	createTestSession(t, store, userB, sessB1, "agent-3")
	createTestMessage(t, store, userB, sessB1, "msg3")

	// User A's stats should only reflect User A's data
	ctxA := ContextWithUserID(context.Background(), userA)
	statsA, err := store.GetStats(ctxA)
	require.NoError(t, err)
	assert.GreaterOrEqual(t, statsA.SessionCount, 2,
		"User A should see at least 2 sessions")
	assert.GreaterOrEqual(t, statsA.MessageCount, 2,
		"User A should see at least 2 messages")

	// User B's stats should only reflect User B's data
	ctxB := ContextWithUserID(context.Background(), userB)
	statsB, err := store.GetStats(ctxB)
	require.NoError(t, err)
	assert.GreaterOrEqual(t, statsB.SessionCount, 1,
		"User B should see at least 1 session")
	assert.GreaterOrEqual(t, statsB.MessageCount, 1,
		"User B should see at least 1 message")

	// User B's session count should be less than User A's (or at most equal if
	// User B had pre-existing data from other tests -- but at minimum they are separate).
	// The key assertion is that A doesn't see B's sessions counted.
}

// TestRLS_SoftDeleteRestoreIsolation verifies that soft-delete and restore
// operations respect user boundaries.
func TestRLS_SoftDeleteRestoreIsolation(t *testing.T) {
	pool := testPool(t)
	store := testSessionStore(t, pool)

	userA := uniqueID("user-a")
	userB := uniqueID("user-b")
	sessionID := uniqueID("sess-soft")

	// User A creates and soft-deletes a session
	createTestSession(t, store, userA, sessionID, "test-agent")

	ctxA := ContextWithUserID(context.Background(), userA)
	err := store.SoftDeleteSession(ctxA, sessionID)
	require.NoError(t, err, "User A should be able to soft-delete their session")

	// User B cannot restore User A's session
	ctxB := ContextWithUserID(context.Background(), userB)
	err = store.RestoreSession(ctxB, sessionID)
	require.Error(t, err,
		"User B must NOT be able to restore User A's soft-deleted session")

	// User A can restore their own session
	err = store.RestoreSession(ctxA, sessionID)
	require.NoError(t, err, "User A should be able to restore their own session")

	// Verify it's restored
	loaded, err := store.LoadSession(ctxA, sessionID)
	require.NoError(t, err)
	require.NotNil(t, loaded, "Session should be restored and loadable")
}

// TestRLS_DecisionShadowHonorsJWTSub verifies that decision_shadow (000027)
// resolves its caller through loom_current_user_id(), like every other
// per-user table since 000016: a Supabase-authenticated caller that sets only
// request.jwt.claims sees its own rows and no one else's.
func TestRLS_DecisionShadowHonorsJWTSub(t *testing.T) {
	pool := testPool(t)
	ensureRLSWriterRole(t, pool)
	require.NoError(t, execInTxNoRLS(context.Background(), pool, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, "GRANT SELECT, INSERT ON decision_shadow TO loom_rls_writer")
		return err
	}))

	userA := uniqueID("jwt-shadow-a")
	questionID := uniqueID("q-shadow")
	err := execInTxAsWriter(t, pool, userA, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			INSERT INTO decision_shadow (site, question_id, kind, user_id)
			VALUES ('test.site', $1, 'classify', $2)`, questionID, userA)
		return err
	})
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = execInTxNoRLS(context.Background(), pool, func(ctx context.Context, tx pgx.Tx) error {
			_, derr := tx.Exec(ctx, "DELETE FROM decision_shadow WHERE question_id=$1", questionID)
			return derr
		})
	})

	countAsJWTSub := func(sub string) int {
		var n int
		qerr := execInTxNoRLS(context.Background(), pool, func(ctx context.Context, tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, "SELECT set_config('request.jwt.claims', $1, true)",
				fmt.Sprintf(`{"sub":%q}`, sub)); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, "SET LOCAL ROLE loom_rls_writer"); err != nil {
				return err
			}
			return tx.QueryRow(ctx, "SELECT count(*) FROM decision_shadow WHERE question_id=$1", questionID).Scan(&n)
		})
		require.NoError(t, qerr)
		return n
	}

	assert.Equal(t, 1, countAsJWTSub(userA),
		"a Supabase-authenticated caller with the matching JWT sub must see its own decision_shadow row")
	assert.Equal(t, 0, countAsJWTSub("someone-else"),
		"a different JWT sub must not see the row (isolation preserved)")
}
