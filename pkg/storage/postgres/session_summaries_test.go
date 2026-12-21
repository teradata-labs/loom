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
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/teradata-labs/loom/pkg/agent"
	"github.com/teradata-labs/loom/pkg/observability"
)

// ListSessionSummaries lists the caller's own sessions that are not deleted,
// each with the number of messages LoadSession would load, and reads none of
// the messages. Runs when TEST_POSTGRES_URL is set.
func TestListSessionSummaries(t *testing.T) {
	pool := migratedAdminPool(t)
	store := NewSessionStore(pool, observability.NewNoOpTracer(), nil)

	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	owner, other := "summary-owner-"+suffix, "summary-other-"+suffix
	ownerCtx := ContextWithUserID(context.Background(), owner)
	otherCtx := ContextWithUserID(context.Background(), other)

	save := func(ctx context.Context, id string, messages int) {
		t.Helper()
		require.NoError(t, store.SaveSession(ctx, &agent.Session{ID: id, Name: "Conversation " + id, AgentID: "agent-1", Context: map[string]interface{}{"k": "v"}}))
		for m := 0; m < messages; m++ {
			require.NoError(t, store.SaveMessage(ctx, id, &agent.Message{Role: "user", Content: fmt.Sprintf("message %d", m)}, true))
		}
	}
	busy, empty, gone, theirs := "busy-"+suffix, "empty-"+suffix, "gone-"+suffix, "theirs-"+suffix
	save(ownerCtx, busy, 3)
	save(ownerCtx, empty, 0)
	save(ownerCtx, gone, 2)
	save(otherCtx, theirs, 4)
	require.NoError(t, store.DeleteSession(ownerCtx, gone))

	summaries, err := store.ListSessionSummaries(ownerCtx)
	require.NoError(t, err)
	byID := map[string]agent.SessionSummary{}
	for _, s := range summaries {
		byID[s.ID] = s
	}
	require.Contains(t, byID, busy)
	require.Contains(t, byID, empty)
	assert.NotContains(t, byID, gone, "a deleted session is not listed")
	assert.NotContains(t, byID, theirs, "another user's session is not listed")

	got := byID[busy]
	require.NoError(t, got.Err)
	require.NotNil(t, got.Session)
	assert.Equal(t, 3, got.MessageCount)
	assert.Equal(t, "Conversation "+busy, got.Session.Name)
	assert.Equal(t, "agent-1", got.Session.AgentID)
	assert.Equal(t, owner, got.Session.UserID)
	assert.Equal(t, "v", got.Session.Context["k"])
	assert.Empty(t, got.Session.Messages, "messages are not read")
	assert.Equal(t, 0, byID[empty].MessageCount)

	// The count is the number of messages LoadSession loads.
	loaded, err := store.LoadSession(ownerCtx, busy)
	require.NoError(t, err)
	assert.Len(t, loaded.Messages, got.MessageCount)
}
