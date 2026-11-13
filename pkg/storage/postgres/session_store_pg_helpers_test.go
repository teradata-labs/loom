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
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/teradata-labs/loom/pkg/agent"
	"github.com/teradata-labs/loom/pkg/observability"
)

// These helpers have no build tag. The session store tests for rewind, the
// turn count, holding, the task list and owner reads use them, so those tests
// run in the ordinary CI gate (which sets TEST_POSTGRES_URL) and skip without
// it, through migratedAdminPool. The integration-tagged helpers in
// rls_integration_test.go do the same work for the older tagged tests.

// newPGTestSessionStore is a SessionStore on pool with a no-op tracer.
func newPGTestSessionStore(pool *pgxpool.Pool) *SessionStore {
	return NewSessionStore(pool, observability.NewNoOpTracer(), nil)
}

// testUIDSeq makes testUID unique within one process, also for two calls in
// the same nanosecond.
var testUIDSeq atomic.Int64

// testUID is a test-unique identifier, so tests that share a database do not
// see each other's rows.
func testUID(prefix string) string {
	return fmt.Sprintf("%s-%d-%d", prefix, time.Now().UnixNano(), testUIDSeq.Add(1))
}

// saveTestSession saves a session owned by userID and deletes it, as that
// user, when the test ends. It returns sessionID.
func saveTestSession(t *testing.T, store *SessionStore, userID, sessionID, agentID string) string {
	t.Helper()
	ctx := ContextWithUserID(context.Background(), userID)
	now := time.Now().UTC()
	require.NoError(t, store.SaveSession(ctx, &agent.Session{
		ID: sessionID, AgentID: agentID, UserID: userID, CreatedAt: now, UpdatedAt: now,
	}), "save the test session of user %s", userID)
	t.Cleanup(func() {
		// Best effort: the test has its result already.
		_ = store.DeleteSession(ContextWithUserID(context.Background(), userID), sessionID)
	})
	return sessionID
}
