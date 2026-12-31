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
package agent

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// These tests cover the turn count (session_turns.go) when the store fails
// for part of a turn: which count an agent object records for its copy of the
// session, and whether its next turn keeps that copy.

// errOutage is what turnOutageStore answers for an operation that is turned off.
var errOutage = errors.New("dial tcp: connection refused")

// turnOutageStore is the SQLite session store as one agent object reaches it,
// with operations a test turns off. It embeds the concrete store, so it
// counts turns (TurnCounter) as the store does. Another agent object given
// the store itself is not affected.
type turnOutageStore struct {
	*SessionStore
	writeDown atomic.Bool // SaveSession, CreateSessionIfAbsent and SaveMessage fail
	countDown atomic.Bool // CountTurn fails
}

func (s *turnOutageStore) SaveSession(ctx context.Context, session *Session) error {
	if s.writeDown.Load() {
		return errOutage
	}
	return s.SessionStore.SaveSession(ctx, session)
}

func (s *turnOutageStore) CreateSessionIfAbsent(ctx context.Context, session *Session) (bool, error) {
	if s.writeDown.Load() {
		return false, errOutage
	}
	return s.SessionStore.CreateSessionIfAbsent(ctx, session)
}

func (s *turnOutageStore) SaveMessage(ctx context.Context, sessionID string, msg *Message, turnStart bool) error {
	if s.writeDown.Load() {
		return errOutage
	}
	return s.SessionStore.SaveMessage(ctx, sessionID, msg, turnStart)
}

func (s *turnOutageStore) CountTurn(ctx context.Context, sessionID string) error {
	if s.countDown.Load() {
		return errOutage
	}
	return s.SessionStore.CountTurn(ctx, sessionID)
}

// storedContents is the content of every stored message of a session, in
// order, read from the store itself.
func storedContents(t *testing.T, store *SessionStore, sessionID string) []string {
	t.Helper()
	msgs, err := store.LoadMessages(context.Background(), sessionID)
	require.NoError(t, err, "the stored messages must be readable")
	out := make([]string, 0, len(msgs))
	for _, m := range msgs {
		out = append(out, m.Content)
	}
	return out
}

// storedTurnCount is the session's turn count, read from the store itself.
func storedTurnCount(t *testing.T, store *SessionStore, sessionID string) int64 {
	t.Helper()
	n, err := store.Turns(context.Background(), sessionID)
	require.NoError(t, err, "the turn count must be readable")
	return n
}

// A store outage begins in the middle of a turn: the reply row is refused, the
// session save fails and the turn's end count does not land. The reply is
// then in this object's memory only; the store never has it, and nothing
// stores it later.
//
// Without a session lease store the turn is not counted and no copy is ever
// dropped: the copy is kept, and the next turn still shows the model the
// reply.
//
// With a session lease store the count also moved when the lease was taken,
// and that write landed before the outage. The object then records the count
// its own take produced (endTurnCount), so the store's count is again the
// count it saw: its copy is kept, with the reply. When another object runs a
// turn in the session before this object's next turn, the count has moved
// past that one: the copy is dropped and the session loaded from the store,
// with the other object's turn and without the reply the store never had.
func TestTurnCount_AnOutageThatBeginsDuringATurnKeepsTheObjectsOwnCopy(t *testing.T) {
	for _, tc := range []struct {
		name   string
		leased bool
		// otherTurn: another agent object runs a turn in the session after
		// the outage and before this object's next turn.
		otherTurn bool
		// keepsCopy: the object's copy survives into the next turn, with the
		// reply the store refused.
		keepsCopy bool
		// turnsAfterOutage is the stored count after the turn that the outage
		// cut: one turn counted in full, and the lease take of the second.
		turnsAfterOutage int64
		// turnsAtEnd is the stored count after every turn of the case: the
		// turn after the outage is counted in full, and so is the other
		// object's.
		turnsAtEnd int64
	}{
		// With no lease store the turn is not counted at all, and the copy is
		// never dropped.
		{name: "no session lease store", leased: false, keepsCopy: true, turnsAfterOutage: 0, turnsAtEnd: 0},
		{name: "session lease store attached", leased: true, keepsCopy: true, turnsAfterOutage: 3, turnsAtEnd: 5},
		{name: "session lease store attached, another object ran a turn in between", leased: true, otherTurn: true,
			keepsCopy: false, turnsAfterOutage: 3, turnsAtEnd: 7},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			store := turnStore(t)
			outage := &turnOutageStore{SessionStore: store}
			llm, llmOther := &gatedLLM{}, &gatedLLM{}
			opts := []Option{WithName("solo"), WithMemory(NewMemoryWithStore(outage))}
			// The other object reaches the store itself: the outage is over
			// when it runs.
			optsOther := []Option{WithName("solo"), WithMemory(NewMemoryWithStore(store))}
			if tc.leased {
				leases := &recordingEventLog{}
				opts = append(opts, WithSessionLeases(leases))
				optsOther = append(optsOther, WithSessionLeases(leases))
			}
			a := NewAgent(nil, llm, opts...)
			other := NewAgent(nil, llmOther, optsOther...)

			_, err := a.Chat(ctx, "s1", "one")
			require.NoError(t, err, "the first turn runs")
			before, ok := a.memory.GetSession("s1")
			require.True(t, ok, "the session must be cached")

			// The outage begins while the model answers turn two.
			entered, release := llm.holdNext()
			done := make(chan error, 1)
			go func() { _, err := a.Chat(ctx, "s1", "two"); done <- err }()
			began(t, entered, done)
			outage.writeDown.Store(true)
			outage.countDown.Store(true)
			release()
			require.NoError(t, <-done, "the turn answers: a save that fails is logged, not returned")

			stored := []string{"one", "reply to one", "two"}
			assert.Equal(t, stored, storedContents(t, store, "s1"),
				"the store must hold the rows saved before the outage and not the refused reply")
			assert.Equal(t, tc.turnsAfterOutage, storedTurnCount(t, store, "s1"), "the end count of the cut turn must not have landed")

			// The store accepts writes again.
			outage.writeDown.Store(false)
			outage.countDown.Store(false)
			if tc.otherTurn {
				_, err = other.Chat(ctx, "s1", "between")
				require.NoError(t, err, "the other object's turn runs")
				stored = append(stored, "between", "reply to between")
			}
			_, err = a.Chat(ctx, "s1", "three")
			require.NoError(t, err, "the turn after the outage runs")
			seen := llm.lastCall()
			after, ok := a.memory.GetSession("s1")
			require.True(t, ok, "the session must be cached")
			if tc.keepsCopy {
				assert.Same(t, before, after, "the object's own copy must be kept: no other turn ran in the session")
				assert.Contains(t, seen, "reply to two", "the next turn must still show the reply held in memory")
			} else {
				assert.NotSame(t, before, after, "a copy from another count is dropped and the session loaded from the store")
				assert.NotContains(t, seen, "reply to two", "the reloaded session holds only what the store has")
				assert.Contains(t, seen, "reply to between", "the reloaded session must hold the other object's turn")
			}
			assert.Contains(t, seen, "reply to one", "the stored history must be shown either way")
			assert.Equal(t, append(stored, "three", "reply to three"), storedContents(t, store, "s1"),
				"the store never gets the refused reply")
			assert.Equal(t, tc.turnsAtEnd, storedTurnCount(t, store, "s1"),
				"every turn after the outage must be counted as usual: at the take and at the release with a lease store, not at all without one")
		})
	}
}

// The count write fails when the lease is taken, so the count does not move
// at the take. Whether the end count then lands or fails too, the object's
// copy is kept: no other turn ran in the session.
//
// The end count lands: the count the store holds is the one the object
// records. The end count fails too (the store refuses writes for the whole
// turn, and the reply row with them): the store's count has not moved, and
// neither has the count the object saw, so the next turn still shows the
// model the reply the store refused.
func TestTurnCount_ATakeThatWasNotCountedKeepsTheObjectsOwnCopy(t *testing.T) {
	for _, tc := range []struct {
		name string
		// endLands: the store counts again before the turn ends.
		endLands bool
		// turnsAfterCut is the stored count after the turn whose take was
		// not counted: one turn counted in full, and the end of the second
		// when it landed.
		turnsAfterCut int64
	}{
		{name: "the end count lands", endLands: true, turnsAfterCut: 3},
		{name: "the end count fails too", endLands: false, turnsAfterCut: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			store := turnStore(t)
			outage := &turnOutageStore{SessionStore: store}
			llm := &gatedLLM{}
			a := NewAgent(nil, llm, WithName("solo"), WithMemory(NewMemoryWithStore(outage)),
				WithSessionLeases(&recordingEventLog{}))

			_, err := a.Chat(ctx, "s1", "one")
			require.NoError(t, err, "the first turn runs")
			before, ok := a.memory.GetSession("s1")
			require.True(t, ok, "the session must be cached")

			// The count is down when turn two takes the lease.
			outage.countDown.Store(true)
			entered, release := llm.holdNext()
			done := make(chan error, 1)
			go func() { _, err := a.Chat(ctx, "s1", "two"); done <- err }()
			began(t, entered, done)
			require.Equal(t, int64(2), storedTurnCount(t, store, "s1"), "the take of turn two must not have been counted")
			stored := []string{"one", "reply to one", "two"}
			if tc.endLands {
				outage.countDown.Store(false)
				stored = append(stored, "reply to two")
			} else {
				outage.writeDown.Store(true)
			}
			release()
			require.NoError(t, <-done, "the turn answers: a count or a save that fails is logged, not returned")
			assert.Equal(t, stored, storedContents(t, store, "s1"), "the store must hold the rows it accepted")
			assert.Equal(t, tc.turnsAfterCut, storedTurnCount(t, store, "s1"), "only a count that landed moves the stored count")

			outage.writeDown.Store(false)
			outage.countDown.Store(false)
			_, err = a.Chat(ctx, "s1", "three")
			require.NoError(t, err, "the next turn runs")
			after, ok := a.memory.GetSession("s1")
			require.True(t, ok, "the session must be cached")
			assert.Same(t, before, after, "the object's own copy must be kept: no other turn ran in the session")
			assert.Contains(t, llm.lastCall(), "reply to two", "the next turn must show the reply, stored or held in memory")
			assert.Equal(t, append(stored, "three", "reply to three"), storedContents(t, store, "s1"),
				"the store holds the next turn's rows after the rows it accepted")
			assert.Equal(t, tc.turnsAfterCut+2, storedTurnCount(t, store, "s1"), "the next turn must be counted at its take and at its release")
		})
	}
}

// CountTurn says when it counted nothing: a session with no row has no count
// to move, and the caller must not record one.
func TestCountTurn_ASessionWithNoRowIsNotCounted(t *testing.T) {
	ctx := context.Background()
	store := turnStore(t)

	err := store.CountTurn(ctx, "no-such-session")
	require.ErrorIs(t, err, ErrTurnNotCounted, "a count that matched no row must be reported")

	require.NoError(t, store.SaveSession(ctx, &Session{ID: "s1"}))
	require.NoError(t, store.CountTurn(ctx, "s1"), "a session with a row is counted")
	assert.Equal(t, int64(1), storedTurnCount(t, store, "s1"))
}

// A new session's first save fails, so the session has no row when its first
// turn asks for the lease. The lease row references the session row, so the
// row is written first: while the store refuses it the turn is refused and
// nothing is counted, and once the store answers the row is created before
// the lease and the take is counted like any other. The object then holds
// the count the store holds, and its next turn keeps its copy.
func TestTurnCount_ANewSessionGetsItsRowBeforeItsFirstTakeIsCounted(t *testing.T) {
	ctx := context.Background()
	store := turnStore(t)
	outage := &turnOutageStore{SessionStore: store}
	llm := &gatedLLM{}
	a := NewAgent(nil, llm, WithName("solo"), WithMemory(NewMemoryWithStore(outage)),
		WithSessionLeases(&recordingEventLog{}))

	outage.writeDown.Store(true)
	_, err := a.Chat(ctx, "s1", "one")
	require.Error(t, err, "a session whose row cannot be written cannot take the lease")
	exists, err := store.SessionExists(ctx, "s1")
	require.NoError(t, err)
	require.False(t, exists, "the refused turn must leave no row")

	outage.writeDown.Store(false)
	entered, release := llm.holdNext()
	done := make(chan error, 1)
	go func() { _, err := a.Chat(ctx, "s1", "one"); done <- err }()
	began(t, entered, done)
	require.Equal(t, int64(1), storedTurnCount(t, store, "s1"), "the row is created before the lease, so the take is counted")
	release()
	require.NoError(t, <-done, "the first turn answers")
	before, ok := a.memory.GetSession("s1")
	require.True(t, ok, "the session must be cached")
	require.Equal(t, int64(2), storedTurnCount(t, store, "s1"), "the turn is counted at its take and at its release")

	_, err = a.Chat(ctx, "s1", "two")
	require.NoError(t, err, "the second turn runs")
	after, ok := a.memory.GetSession("s1")
	require.True(t, ok, "the session must be cached")
	assert.Same(t, before, after, "the object's own copy must be kept: no other turn ran in the session")
	assert.Contains(t, llm.lastCall(), "reply to one", "the second turn must show the first turn's reply")
	assert.Equal(t, int64(4), storedTurnCount(t, store, "s1"), "the second turn is counted at its take and at its release")
}
