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
// Cross-user session isolation tests for the gRPC layer (MCP 2026-07-28
// Immediate brief Part A). These are the first tests covering the ownership
// checks; wrong-owner must be indistinguishable from not-found everywhere.
package server

import (
	"context"
	"github.com/teradata-labs/loom/pkg/observability"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/agent"
	"github.com/teradata-labs/loom/pkg/storage/postgres"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// newOwnershipServer builds a server with one agent holding one session
// owned by "user-a".
func newOwnershipServer(t *testing.T) (*MultiAgentServer, *agent.Agent, string) {
	t.Helper()
	ag := createTestAgent()
	srv := NewMultiAgentServer(map[string]*agent.Agent{"agent-1": ag}, nil)

	sessionID := GenerateSessionID()
	session := ag.CreateSession(context.Background(), sessionID, "")
	session.UserID = "user-a"
	return srv, ag, sessionID
}

func ctxFor(user string) context.Context {
	if user == "" {
		return context.Background()
	}
	return postgres.ContextWithUserID(context.Background(), user)
}

func TestGetSessionCrossUserIsNotFound(t *testing.T) {
	srv, _, sessionID := newOwnershipServer(t)

	// Owner sees the session.
	_, err := srv.GetSession(ctxFor("user-a"), &loomv1.GetSessionRequest{SessionId: sessionID})
	require.NoError(t, err)

	// Another user gets exactly what a nonexistent session produces.
	_, errCross := srv.GetSession(ctxFor("user-b"), &loomv1.GetSessionRequest{SessionId: sessionID})
	_, errMissing := srv.GetSession(ctxFor("user-b"), &loomv1.GetSessionRequest{SessionId: "no-such-session"})
	require.Error(t, errCross)
	require.Error(t, errMissing)
	assert.Equal(t, status.Code(errMissing), status.Code(errCross))
	assert.Equal(t, errMissing.Error(), errCross.Error(), "wrong-owner must be indistinguishable from not-found")
}

func TestListSessionsFiltersByOwner(t *testing.T) {
	srv, ag, _ := newOwnershipServer(t)

	otherID := GenerateSessionID()
	other := ag.CreateSession(context.Background(), otherID, "")
	other.UserID = "user-b"

	resp, err := srv.ListSessions(ctxFor("user-a"), &loomv1.ListSessionsRequest{})
	require.NoError(t, err)
	for _, s := range resp.Sessions {
		assert.NotEqual(t, otherID, s.Id, "user-a must not see user-b's session")
	}
}

func TestGetConversationHistoryCrossUserIsNotFound(t *testing.T) {
	srv, _, sessionID := newOwnershipServer(t)

	_, err := srv.GetConversationHistory(ctxFor("user-b"), &loomv1.GetConversationHistoryRequest{SessionId: sessionID})
	require.Error(t, err)
	assert.Equal(t, codes.NotFound, status.Code(err))
}

func TestDeleteSessionCrossUserIsNotFound(t *testing.T) {
	srv, ag, sessionID := newOwnershipServer(t)

	_, err := srv.DeleteSession(ctxFor("user-b"), &loomv1.DeleteSessionRequest{SessionId: sessionID})
	require.Error(t, err)
	assert.Equal(t, codes.NotFound, status.Code(err))

	// The owner's session survived.
	_, stillThere := ag.GetSession(sessionID)
	assert.True(t, stillThere)
}

func TestFindAgentBySessionEnforcesOwnership(t *testing.T) {
	srv, _, sessionID := newOwnershipServer(t)

	_, _, ok := srv.findAgentBySession(sessionID, "user-a")
	assert.True(t, ok, "owner resolves the session")

	_, _, ok = srv.findAgentBySession(sessionID, "user-b")
	assert.False(t, ok, "foreign session must not resolve (gates Weave/StreamWeave routing)")

	_, _, ok = srv.findAgentBySession(sessionID, "")
	assert.True(t, ok, "identity-less caller (single-tenant) resolves everything")
}

func TestUnstampedSessionRemainsAccessible(t *testing.T) {
	// Compatibility: sessions created before ownership stamping (UserID == "")
	// stay reachable so upgrades do not strand live sessions. Deliberate and
	// documented on sessionAccessibleBy.
	srv, ag, _ := newOwnershipServer(t)
	unstampedID := GenerateSessionID()
	ag.CreateSession(context.Background(), unstampedID, "")

	_, err := srv.GetSession(ctxFor("user-b"), &loomv1.GetSessionRequest{SessionId: unstampedID})
	assert.NoError(t, err)
}

// TestEnforcedOwnershipModeDeniesWildcards (review finding 3, PR #328):
// with enforcement on — any authenticated deployment — a blank caller
// identity sees nothing, and an unowned legacy session is not
// world-readable. The permissive single-tenant behavior survives only as
// the explicit non-enforced mode.
func TestEnforcedOwnershipModeDeniesWildcards(t *testing.T) {
	srv, ag, sessionID := newOwnershipServer(t)

	unownedID := GenerateSessionID()
	ag.CreateSession(context.Background(), unownedID, "") // UserID == ""

	// Permissive mode (default): historical wildcards hold.
	assert.True(t, srv.sessionAccessibleBy("", mustGetSession(t, ag, sessionID)))
	assert.True(t, srv.sessionAccessibleBy("user-b", mustGetSession(t, ag, unownedID)))

	srv.SetEnforceSessionOwnership(true)

	// Anonymous callers see nothing.
	assert.False(t, srv.sessionAccessibleBy("", mustGetSession(t, ag, sessionID)))
	// Unowned sessions are not wildcards.
	assert.False(t, srv.sessionAccessibleBy("user-b", mustGetSession(t, ag, unownedID)))
	assert.False(t, srv.sessionAccessibleBy("user-b", mustGetSession(t, ag, sessionID)))
	// Exact owner still matches.
	assert.True(t, srv.sessionAccessibleBy("user-a", mustGetSession(t, ag, sessionID)))
}

func mustGetSession(t *testing.T, ag *agent.Agent, id string) *agent.Session {
	t.Helper()
	session, ok := ag.GetSession(id)
	require.True(t, ok)
	return session
}

// TestWeaveForeignSessionIsNotFound (review finding 4, PR #328): a foreign
// session_id on Weave must surface as not-found — never fall through to the
// explicit or default agent, which would resume or shadow the session.
func TestWeaveForeignSessionIsNotFound(t *testing.T) {
	srv, _, sessionID := newOwnershipServer(t)

	_, err := srv.Weave(ctxFor("user-b"), &loomv1.WeaveRequest{
		Query:     "hello",
		SessionId: sessionID,
	})
	require.Error(t, err)
	assert.Equal(t, codes.NotFound, status.Code(err), "foreign session must be indistinguishable from missing")

	// With an explicit agent_id the outcome must be identical: the bypass
	// the review flagged was exactly agent_id skipping the ownership lookup.
	_, err = srv.Weave(ctxFor("user-b"), &loomv1.WeaveRequest{
		Query:     "hello",
		SessionId: sessionID,
		AgentId:   "agent-1",
	})
	require.Error(t, err)
	assert.Equal(t, codes.NotFound, status.Code(err))
}

// TestSessionsStampedAtCreation (review finding 3, PR #328): every session
// creation path stamps ownership from the authenticated context — not just
// the CreateSession RPC.
func TestSessionsStampedAtCreation(t *testing.T) {
	_, ag, _ := newOwnershipServer(t)

	id := GenerateSessionID()
	session := ag.CreateSession(ctxFor("user-c"), id, "")
	assert.Equal(t, "user-c", session.UserID,
		"sessions created through the agent path must carry the context identity")
}

// Round-3 finding 1: a session that lives only in the store (post-restart,
// evicted, not yet loaded) must still gate Weave authorization. Before the
// store fallback, findSessionOwner saw only memory, so an attacker could
// mint a fresh in-memory session under a persisted foreign id — squatting it
// and locking the real owner out.
func TestWeaveStoreOnlySessionCannotBeSquatted(t *testing.T) {
	store, err := agent.NewSessionStore(filepath.Join(t.TempDir(), "sessions.db"), observability.NewNoOpTracer())
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	ag := createTestAgent()
	srv := NewMultiAgentServer(map[string]*agent.Agent{"agent-1": ag}, store)
	srv.SetEnforceSessionOwnership(true)

	// The victim's session exists only in the store, as after a restart.
	// Stored sessions record the agent's config name (what
	// GetOrCreateSessionWithAgent stamps), not the registry map key.
	victimCtx := ctxFor("victim")
	stored := &agent.Session{ID: "squat-target", AgentID: ag.GetName(), Context: map[string]interface{}{}}
	require.NoError(t, store.SaveSession(victimCtx, stored))

	// The attacker must get NotFound — and, critically, no in-memory session
	// may be created under the victim's id.
	_, err = srv.Weave(ctxFor("attacker"), &loomv1.WeaveRequest{Query: "hi", SessionId: "squat-target"})
	require.Error(t, err)
	assert.Equal(t, codes.NotFound, status.Code(err))
	_, squatted := ag.GetSession("squat-target")
	assert.False(t, squatted, "a foreign store-only session must never be re-minted in memory")

	// The owner resumes their own store-only session.
	_, err = srv.Weave(victimCtx, &loomv1.WeaveRequest{Query: "hi", SessionId: "squat-target"})
	require.NoError(t, err, "owner must be able to resume a store-only session")

	// A store session bound to an unregistered agent must not silently
	// resume under a different agent.
	ghost := &agent.Session{ID: "ghost-sess", AgentID: "agent-gone", Context: map[string]interface{}{}}
	require.NoError(t, store.SaveSession(victimCtx, ghost))
	_, err = srv.Weave(victimCtx, &loomv1.WeaveRequest{Query: "hi", SessionId: "ghost-sess"})
	require.Error(t, err)
	assert.Equal(t, codes.FailedPrecondition, status.Code(err))
}

// After a restart a session lives only in the store until its next message
// arrives. Its owner can still read it (a client reopening the conversation
// shows it); anyone else gets exactly what a missing session produces.
func TestStoreOnlySessionIsReadableByOwnerOnly(t *testing.T) {
	store, err := agent.NewSessionStore(filepath.Join(t.TempDir(), "sessions.db"), observability.NewNoOpTracer())
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	ag := createTestAgent()
	srv := NewMultiAgentServer(map[string]*agent.Agent{"agent-1": ag}, store)
	srv.SetEnforceSessionOwnership(true)

	ownerCtx := ctxFor("owner")
	stored := &agent.Session{ID: "stored-only", Name: "Conversation", AgentID: ag.GetName(), Context: map[string]interface{}{}}
	require.NoError(t, store.SaveSession(ownerCtx, stored))
	require.NoError(t, store.SaveMessage(ownerCtx, "stored-only", &agent.Message{Role: "user", Content: "plan my meals"}, true))
	_, inMemory := ag.GetSession("stored-only")
	require.False(t, inMemory)

	got, err := srv.GetSession(ownerCtx, &loomv1.GetSessionRequest{SessionId: "stored-only"})
	require.NoError(t, err)
	assert.Equal(t, "Conversation", got.Name)

	history, err := srv.GetConversationHistory(ownerCtx, &loomv1.GetConversationHistoryRequest{SessionId: "stored-only"})
	require.NoError(t, err)
	require.Len(t, history.Messages, 1)
	assert.Equal(t, "plan my meals", history.Messages[0].Content)

	list, err := srv.ListSessions(ownerCtx, &loomv1.ListSessionsRequest{})
	require.NoError(t, err)
	require.Len(t, list.Sessions, 1)
	assert.Equal(t, "stored-only", list.Sessions[0].Id)
	assert.EqualValues(t, 1, list.TotalCount)

	// Reading does not load the session into memory (the next message does).
	_, inMemory = ag.GetSession("stored-only")
	assert.False(t, inMemory)

	otherCtx := ctxFor("someone-else")
	_, errCross := srv.GetSession(otherCtx, &loomv1.GetSessionRequest{SessionId: "stored-only"})
	_, errMissing := srv.GetSession(otherCtx, &loomv1.GetSessionRequest{SessionId: "no-such-session"})
	require.Error(t, errCross)
	assert.Equal(t, errMissing.Error(), errCross.Error(), "wrong-owner must be indistinguishable from not-found")
	_, err = srv.GetConversationHistory(otherCtx, &loomv1.GetConversationHistoryRequest{SessionId: "stored-only"})
	assert.Equal(t, codes.NotFound, status.Code(err))
	list, err = srv.ListSessions(otherCtx, &loomv1.ListSessionsRequest{})
	require.NoError(t, err)
	assert.Empty(t, list.Sessions)
}

// A session row its owner's store cannot read answers UNAVAILABLE to the
// owner, as the other session RPCs do, so a client does not take the
// conversation as gone; to anyone else it is NOT_FOUND, like a missing id.
// ListSessions leaves the row out and still answers. Runs on SQLite, and on
// Postgres when TEST_POSTGRES_URL is set.
func TestStoreOnlyUnreadableSessionIsUnavailableToOwner(t *testing.T) {
	fixtures := []struct {
		name  string
		build func(t *testing.T) storeFixture
	}{
		{name: "sqlite", build: sqliteFixture},
		{name: "postgres", build: postgresFixture},
	}
	for _, f := range fixtures {
		t.Run(f.name, func(t *testing.T) {
			fx := f.build(t)
			ag := createTestAgent()
			srv := NewMultiAgentServer(map[string]*agent.Agent{"agent-1": ag}, fx.store)
			srv.SetEnforceSessionOwnership(true)

			owner := fx.id("owner")
			unreadable, readable := fx.id("unreadable"), fx.id("readable")
			ownerCtx := ctxFor(owner)
			require.NoError(t, fx.store.SaveSession(ownerCtx, &agent.Session{ID: unreadable, AgentID: ag.GetName(), Context: map[string]interface{}{}}))
			require.NoError(t, fx.store.SaveSession(ownerCtx, &agent.Session{ID: readable, AgentID: ag.GetName(), Context: map[string]interface{}{}}))
			fx.damage(t, unreadable)
			t.Cleanup(func() { fx.repair(t, unreadable) })

			_, err := srv.GetSession(ownerCtx, &loomv1.GetSessionRequest{SessionId: unreadable})
			assert.Equal(t, codes.Unavailable, status.Code(err))
			_, err = srv.GetConversationHistory(ownerCtx, &loomv1.GetConversationHistoryRequest{SessionId: unreadable})
			assert.Equal(t, codes.Unavailable, status.Code(err))

			list, err := srv.ListSessions(ownerCtx, &loomv1.ListSessionsRequest{})
			require.NoError(t, err)
			require.Len(t, list.Sessions, 1)
			assert.Equal(t, readable, list.Sessions[0].Id)

			otherCtx := ctxFor(fx.id("someone-else"))
			_, errCross := srv.GetSession(otherCtx, &loomv1.GetSessionRequest{SessionId: unreadable})
			_, errMissing := srv.GetSession(otherCtx, &loomv1.GetSessionRequest{SessionId: fx.id("no-such-session")})
			require.Error(t, errCross)
			assert.Equal(t, errMissing.Error(), errCross.Error())

			fx.repair(t, unreadable)
			_, err = srv.GetSession(ownerCtx, &loomv1.GetSessionRequest{SessionId: unreadable})
			assert.NoError(t, err)
		})
	}
}
