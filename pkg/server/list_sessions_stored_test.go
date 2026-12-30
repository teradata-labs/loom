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
	"fmt"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/agent"
	"github.com/teradata-labs/loom/pkg/observability"
)

// countingSessionStore is the SQLite store with a count of the calls that
// read a session's messages.
type countingSessionStore struct {
	*agent.SessionStore
	loads        atomic.Int64
	messageLoads atomic.Int64
}

func (c *countingSessionStore) LoadSession(ctx context.Context, id string) (*agent.Session, error) {
	c.loads.Add(1)
	return c.SessionStore.LoadSession(ctx, id)
}

func (c *countingSessionStore) LoadMessages(ctx context.Context, id string) ([]agent.Message, error) {
	c.messageLoads.Add(1)
	return c.SessionStore.LoadMessages(ctx, id)
}

// plainSessionStore hides every optional capability of the store it wraps,
// as a store implemented outside this repository has none of them.
type plainSessionStore struct {
	agent.SessionStorage
}

func newCountingStore(t *testing.T) *countingSessionStore {
	t.Helper()
	store, err := agent.NewSessionStore(filepath.Join(t.TempDir(), "sessions.db"), observability.NewNoOpTracer())
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	return &countingSessionStore{SessionStore: store}
}

// saveStored writes n sessions of the given number of messages each, for the
// caller, as they are after a restart: in the store and loaded by no agent.
func saveStored(t *testing.T, store agent.SessionStorage, ctx context.Context, agentName string, n, messages int) {
	t.Helper()
	for i := 0; i < n; i++ {
		id := fmt.Sprintf("stored-%03d", i)
		require.NoError(t, store.SaveSession(ctx, &agent.Session{ID: id, AgentID: agentName, Context: map[string]interface{}{}}))
		for m := 0; m < messages; m++ {
			require.NoError(t, store.SaveMessage(ctx, id, &agent.Message{Role: "user", Content: fmt.Sprintf("message %d", m)}, true))
		}
	}
}

// Listing reads no stored session's messages, however many sessions and
// messages there are, and still reports each session's message count.
func TestListSessionsReadsNoStoredMessages(t *testing.T) {
	store := newCountingStore(t)
	ag := createTestAgent()
	srv := NewMultiAgentServer(map[string]*agent.Agent{"agent-1": ag}, store)
	srv.SetEnforceSessionOwnership(true)
	ownerCtx := ctxFor("owner")
	saveStored(t, store, ownerCtx, ag.GetName(), 60, 5)

	list, err := srv.ListSessions(ownerCtx, &loomv1.ListSessionsRequest{Limit: 20})
	require.NoError(t, err)
	assert.Len(t, list.Sessions, 20)
	assert.EqualValues(t, 60, list.TotalCount)
	for _, sess := range list.Sessions {
		assert.EqualValues(t, 5, sess.ConversationCount, sess.Id)
	}
	assert.Zero(t, store.loads.Load(), "ListSessions must not load stored sessions")
	assert.Zero(t, store.messageLoads.Load(), "ListSessions must not load stored messages")

	// Someone else sees none of them.
	list, err = srv.ListSessions(ctxFor("someone-else"), &loomv1.ListSessionsRequest{Limit: 20})
	require.NoError(t, err)
	assert.Empty(t, list.Sessions)
	assert.Zero(t, list.TotalCount)
}

// A session that is both loaded and in the store is listed once, from
// memory, next to the sessions that are only in the store.
func TestListSessionsLoadedAndStoredOnce(t *testing.T) {
	for _, tc := range []struct {
		name  string
		wrap  func(*countingSessionStore) agent.SessionStorage
		loads bool
	}{
		{name: "summaries", wrap: func(c *countingSessionStore) agent.SessionStorage { return c }},
		{name: "store without summaries", wrap: func(c *countingSessionStore) agent.SessionStorage { return plainSessionStore{c} }, loads: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			counting := newCountingStore(t)
			store := tc.wrap(counting)
			ag := createTestAgent()
			srv := NewMultiAgentServer(map[string]*agent.Agent{"agent-1": ag}, store)
			srv.SetEnforceSessionOwnership(true)
			ownerCtx := ctxFor("owner")
			saveStored(t, store, ownerCtx, ag.GetName(), 2, 3)

			// stored-000 is also loaded in memory, as after its next message.
			ag.CreateSession(ownerCtx, "stored-000", "")
			_, inMemory := ag.GetSession("stored-000")
			require.True(t, inMemory)

			list, err := srv.ListSessions(ownerCtx, &loomv1.ListSessionsRequest{})
			require.NoError(t, err)
			ids := make([]string, 0, len(list.Sessions))
			for _, sess := range list.Sessions {
				ids = append(ids, sess.Id)
			}
			assert.ElementsMatch(t, []string{"stored-000", "stored-001"}, ids)
			assert.EqualValues(t, 2, list.TotalCount)
			for _, sess := range list.Sessions {
				if sess.Id == "stored-001" {
					assert.EqualValues(t, 3, sess.ConversationCount)
				}
			}
			if tc.loads {
				// Only the session no agent has loaded is read from the store.
				assert.EqualValues(t, 1, counting.loads.Load())
			} else {
				assert.Zero(t, counting.loads.Load())
			}
		})
	}
}

// Reading a store-only session's history reads its messages once.
func TestStoreOnlyHistoryReadsMessagesOnce(t *testing.T) {
	store := newCountingStore(t)
	ag := createTestAgent()
	srv := NewMultiAgentServer(map[string]*agent.Agent{"agent-1": ag}, store)
	srv.SetEnforceSessionOwnership(true)
	ownerCtx := ctxFor("owner")
	saveStored(t, store, ownerCtx, ag.GetName(), 1, 4)

	history, err := srv.GetConversationHistory(ownerCtx, &loomv1.GetConversationHistoryRequest{SessionId: "stored-000"})
	require.NoError(t, err)
	require.Len(t, history.Messages, 4)
	assert.Equal(t, "message 0", history.Messages[0].Content)
	assert.NotZero(t, history.Messages[0].Id, "stored messages carry their database ids")
	assert.EqualValues(t, 1, store.loads.Load())
	assert.Zero(t, store.messageLoads.Load(), "the messages LoadSession read are not read again")
}
