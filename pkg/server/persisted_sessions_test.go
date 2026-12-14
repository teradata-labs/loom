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

package server

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/agent"
	"github.com/teradata-labs/loom/pkg/observability"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// persistedSessionServer is a server whose store holds sessions that no
// agent has loaded: the state after a restart.
func persistedSessionServer(t *testing.T) (*MultiAgentServer, *agent.SessionStore, *agent.Agent) {
	t.Helper()
	store, err := agent.NewSessionStore(filepath.Join(t.TempDir(), "loom.db"), observability.NewNoOpTracer())
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	now := time.Now()
	save := func(user, id, name string, messages ...string) {
		ctx := ctxFor(user)
		require.NoError(t, store.SaveSession(ctx, &agent.Session{ID: id, Name: name, AgentID: "guide", UserID: user,
			CreatedAt: now.Add(-time.Hour), UpdatedAt: now}))
		for i, m := range messages {
			role := "user"
			if i%2 == 1 {
				role = "assistant"
			}
			require.NoError(t, store.SaveMessage(ctx, id, &agent.Message{Role: role, Content: m, Timestamp: now}, i == 0))
		}
	}
	save("user-a", "sess-a", "A's earlier conversation", "hello", "hi there")
	save("user-b", "sess-b", "B's earlier conversation", "secret")

	ag := createTestAgent()
	srv := NewMultiAgentServer(map[string]*agent.Agent{"agent-1": ag}, store)
	return srv, store, ag
}

func sessionIDs(resp *loomv1.ListSessionsResponse) []string {
	ids := make([]string, 0, len(resp.Sessions))
	for _, s := range resp.Sessions {
		ids = append(ids, s.Id)
	}
	return ids
}

// After a restart no agent holds the earlier sessions in memory. They are
// still listed, read and replayed from the store, for their owner only.
func TestPersistedSessions_ListedReadAndReplayedForTheirOwner(t *testing.T) {
	srv, _, _ := persistedSessionServer(t)
	srv.SetEnforceSessionOwnership(true)

	list, err := srv.ListSessions(ctxFor("user-a"), &loomv1.ListSessionsRequest{})
	require.NoError(t, err)
	require.Equal(t, []string{"sess-a"}, sessionIDs(list))
	assert.EqualValues(t, 1, list.TotalCount)
	got := list.Sessions[0]
	assert.Equal(t, "A's earlier conversation", got.Name)
	assert.Equal(t, "guide", got.AgentId)
	assert.EqualValues(t, 2, got.ConversationCount)

	sess, err := srv.GetSession(ctxFor("user-a"), &loomv1.GetSessionRequest{SessionId: "sess-a"})
	require.NoError(t, err)
	assert.Equal(t, "sess-a", sess.Id)
	assert.EqualValues(t, 2, sess.ConversationCount)

	history, err := srv.GetConversationHistory(ctxFor("user-a"), &loomv1.GetConversationHistoryRequest{SessionId: "sess-a"})
	require.NoError(t, err)
	require.Len(t, history.Messages, 2)
	assert.Equal(t, "hello", history.Messages[0].Content)
	assert.Equal(t, "hi there", history.Messages[1].Content)
}

// Another user's persisted session reads exactly like one that does not exist.
func TestPersistedSessions_AnotherUsersSessionIsNotFound(t *testing.T) {
	srv, _, _ := persistedSessionServer(t)
	srv.SetEnforceSessionOwnership(true)

	for _, id := range []string{"sess-b", "no-such-session"} {
		_, err := srv.GetSession(ctxFor("user-a"), &loomv1.GetSessionRequest{SessionId: id})
		require.Error(t, err, id)
		assert.Equal(t, codes.NotFound, status.Code(err), id)
		assert.Equal(t, "session not found", status.Convert(err).Message(), id)

		_, err = srv.GetConversationHistory(ctxFor("user-a"), &loomv1.GetConversationHistoryRequest{SessionId: id})
		require.Error(t, err, id)
		assert.Equal(t, codes.NotFound, status.Code(err), id)
		assert.Equal(t, "session not found", status.Convert(err).Message(), id)
	}

	// With ownership enforced a caller without an identity sees nothing.
	list, err := srv.ListSessions(context.Background(), &loomv1.ListSessionsRequest{})
	require.NoError(t, err)
	assert.Empty(t, list.Sessions)
	_, err = srv.GetSession(context.Background(), &loomv1.GetSessionRequest{SessionId: "sess-a"})
	assert.Equal(t, codes.NotFound, status.Code(err))
}

// A session an agent has loaded is listed once, not once from memory and
// once from the store.
func TestPersistedSessions_LoadedSessionIsListedOnce(t *testing.T) {
	srv, store, ag := persistedSessionServer(t)
	srv.SetEnforceSessionOwnership(true)

	ctx := ctxFor("user-a")
	loaded := ag.CreateSession(ctx, "sess-live", "")
	loaded.UserID = "user-a"
	require.NoError(t, store.SaveSession(ctx, loaded))

	list, err := srv.ListSessions(ctx, &loomv1.ListSessionsRequest{})
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"sess-live", "sess-a"}, sessionIDs(list))
}
