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

// These tests cover the two session mechanisms together: the turn count, which
// drops an agent object's copy of a session when another turn has run in it
// (session_turns.go), and the stand-in, which is what a session the store
// failed to load is served as until the turn holder loads it
// (Memory.ReloadPendingSession).

// errStoreDown is what faultStore answers for an operation that is turned off.
var errStoreDown = errors.New("dial tcp: connection refused")

// faultStore is the SQLite session store as one agent object reaches it, with
// operations a test turns off. It embeds the concrete store, so it counts
// turns (TurnCounter) and creates a missing row (SessionRowCreator) as the
// store does. Another agent object given the store itself is not affected.
type faultStore struct {
	*SessionStore
	loadDown   atomic.Bool  // LoadSession and SessionExists fail
	failSaves  atomic.Int32 // SaveSession calls still to fail
	writeDown  atomic.Bool  // SaveSession, SaveMessage and CreateSessionIfAbsent fail
	countDown  atomic.Bool  // CountTurn fails
	turnsDown  atomic.Bool  // Turns fails
	loadCalls  atomic.Int32
	savedRows  atomic.Int32 // SaveSession calls that reached the store
	countCalls atomic.Int32 // CountTurn calls that reached the store
}

func (s *faultStore) LoadSession(ctx context.Context, id string) (*Session, error) {
	s.loadCalls.Add(1)
	if s.loadDown.Load() {
		return nil, errStoreDown
	}
	return s.SessionStore.LoadSession(ctx, id)
}

func (s *faultStore) SessionExists(ctx context.Context, id string) (bool, error) {
	if s.loadDown.Load() {
		return false, errStoreDown
	}
	return s.SessionStore.SessionExists(ctx, id)
}

func (s *faultStore) SaveSession(ctx context.Context, session *Session) error {
	if s.writeDown.Load() || s.failSaves.Add(-1) >= 0 {
		return errStoreDown
	}
	s.savedRows.Add(1)
	return s.SessionStore.SaveSession(ctx, session)
}

func (s *faultStore) SaveMessage(ctx context.Context, sessionID string, msg *Message, turnStart bool) error {
	if s.writeDown.Load() {
		return errStoreDown
	}
	return s.SessionStore.SaveMessage(ctx, sessionID, msg, turnStart)
}

func (s *faultStore) CreateSessionIfAbsent(ctx context.Context, session *Session) (bool, error) {
	if s.writeDown.Load() {
		return false, errStoreDown
	}
	return s.SessionStore.CreateSessionIfAbsent(ctx, session)
}

func (s *faultStore) Turns(ctx context.Context, sessionID string) (int64, error) {
	if s.turnsDown.Load() {
		return 0, errStoreDown
	}
	return s.SessionStore.Turns(ctx, sessionID)
}

func (s *faultStore) CountTurn(ctx context.Context, sessionID string) error {
	if s.countDown.Load() {
		return errStoreDown
	}
	s.countCalls.Add(1)
	return s.SessionStore.CountTurn(ctx, sessionID)
}

// storedMessageContents is the content of every stored message of a session, in
// order, read from the store itself.
func storedMessageContents(t *testing.T, store *SessionStore, sessionID string) []string {
	t.Helper()
	msgs, err := store.LoadMessages(context.Background(), sessionID)
	require.NoError(t, err, "the stored messages must be readable")
	out := make([]string, 0, len(msgs))
	for _, m := range msgs {
		out = append(out, m.Content)
	}
	return out
}

// sessionTurnCount is the session's turn count, read from the store itself.
func sessionTurnCount(t *testing.T, store *SessionStore, sessionID string) int64 {
	t.Helper()
	n, err := store.Turns(context.Background(), sessionID)
	require.NoError(t, err, "the turn count must be readable")
	return n
}

// The store fails object A's first load of a session, so A holds an empty
// stand-in. Object B then runs a turn in the session, which moves the turn
// count past anything A has seen. The stale-copy drop of the turn count must
// leave the stand-in alone: it is not a copy of the session, and the turn
// holder's ReloadPendingSession is what replaces it. While the store still
// cannot load the session, A's turn is refused with ErrSessionNotLoaded and
// writes nothing but the count. When the store answers, A's turn runs on the
// stored history, B's turn included, and the stand-in is never saved.
//
// It runs with a session lease store and without one. Only the lease counts
// turns: without a lease store the count stays 0 and no copy is dropped.
func TestTurnCount_LeavesAStandInToTheTurnHolder(t *testing.T) {
	for _, tc := range []struct {
		name   string
		leased bool
		// perTurn is how far one turn moves the count: at the lease take and
		// at its release with a lease store, not at all without one.
		perTurn int64
	}{
		{name: "session lease store attached", leased: true, perTurn: 2},
		{name: "no session lease store", leased: false, perTurn: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			store := turnStore(t)
			fault := &faultStore{SessionStore: store}
			llmA, llmB := &gatedLLM{}, &gatedLLM{}
			optsA := []Option{WithName("manager"), WithMemory(NewMemoryWithStore(fault))}
			optsB := []Option{WithName("manager"), WithMemory(NewMemoryWithStore(store))}
			if tc.leased {
				leases := &recordingEventLog{}
				optsA = append(optsA, WithSessionLeases(leases))
				optsB = append(optsB, WithSessionLeases(leases))
			}
			a := NewAgent(nil, llmA, optsA...)
			b := NewAgent(nil, llmB, optsB...)

			_, err := b.Chat(ctx, "s1", "one")
			require.NoError(t, err, "B's first turn creates the session")
			require.Equal(t, tc.perTurn, sessionTurnCount(t, store, "s1"), "one turn has been counted, when a lease store counts")

			// A cannot load the session: reads of the session fail, the count
			// still answers. A caller that is not the turn holder is served
			// the stand-in.
			fault.loadDown.Store(true)
			standIn := a.memory.GetOrCreateSessionWithAgent(ctx, "s1", "manager", "")
			require.True(t, a.memory.isLoadPlaceholder(standIn), "a session the store cannot load is served as a stand-in")

			_, err = a.Chat(ctx, "s1", "refused-alpha")
			require.ErrorIs(t, err, ErrSessionNotLoaded, "a turn on a session the store cannot load must be refused")
			cached, ok := a.memory.GetSession("s1")
			require.True(t, ok, "the stand-in must stay cached")
			assert.Same(t, standIn, cached, "the stale-copy drop must leave the stand-in for the turn holder's reload")
			assert.Equal(t, 2*tc.perTurn, sessionTurnCount(t, store, "s1"), "with a lease store a refused turn is counted like any other")

			// B runs a turn in between: the count moves past what A has seen.
			_, err = b.Chat(ctx, "s1", "three")
			require.NoError(t, err, "B's turn runs while A cannot load the session")

			_, err = a.Chat(ctx, "s1", "refused-beta")
			require.ErrorIs(t, err, ErrSessionNotLoaded, "the turn is refused while the store still cannot load the session")
			cached, ok = a.memory.GetSession("s1")
			require.True(t, ok, "the stand-in must stay cached")
			assert.Same(t, standIn, cached, "a count that moved must not drop the stand-in either")
			assert.Zero(t, fault.savedRows.Load(), "nothing may save the stand-in over the stored row")
			assert.Equal(t, []string{"one", "reply to one", "three", "reply to three"}, storedMessageContents(t, store, "s1"),
				"the refused turns must write no message")

			// The store answers again: the turn holder replaces the stand-in
			// with the stored session, B's turn included.
			fault.loadDown.Store(false)
			_, err = a.Chat(ctx, "s1", "four")
			require.NoError(t, err, "the turn runs once the store loads the session")
			seen := llmA.lastCall()
			assert.Contains(t, seen, "reply to one", "the turn must run on the stored history")
			assert.Contains(t, seen, "reply to three", "the turn must see the turn another object ran in between")
			assert.NotContains(t, seen, "refused-alpha", "a refused turn must leave nothing in the session")
			assert.NotContains(t, seen, "refused-beta", "a refused turn must leave nothing in the session")
			loaded, ok := a.memory.GetSession("s1")
			require.True(t, ok, "the loaded session must be cached")
			assert.NotSame(t, standIn, loaded, "the stand-in must be replaced by the stored session")
			assert.False(t, a.memory.isLoadPlaceholder(loaded), "the loaded session is not a stand-in")
			assert.True(t, a.memory.isLoadPlaceholder(standIn), "the old stand-in stays marked, so a late save of it is skipped")
			assert.Equal(t,
				[]string{"one", "reply to one", "three", "reply to three", "four", "reply to four"},
				storedMessageContents(t, store, "s1"), "the stored history must hold the three turns that ran, in order")
			assert.Equal(t, 5*tc.perTurn, sessionTurnCount(t, store, "s1"), "five entries took the session: three turns and two refusals")

			// A's copy is current now: its next turn keeps it.
			_, err = a.Chat(ctx, "s1", "five")
			require.NoError(t, err, "A's next turn runs")
			again, ok := a.memory.GetSession("s1")
			require.True(t, ok, "the session must be cached")
			assert.Same(t, loaded, again, "a copy that is current must not be reloaded")
		})
	}
}

// A store outage begins in the middle of a turn: the reply row is refused, the
// session save fails and the turn's end count does not land. The reply is
// then in this object's memory only; the store never has it, and nothing
// stores it later.
//
// Without a session lease store the turn is not counted at all and no copy
// is ever dropped: the copy is kept, and the next turn still shows the model
// the reply.
//
// With a session lease store the count moved when the lease was taken,
// and that write landed before the outage. The object then records the count
// its own take produced (endTurnCount), so the store's count is again the
// count it saw: its copy is kept, with the reply. When another object runs a
// turn in the session before this object's next turn, the count has moved
// past that one: the copy is dropped and the session loaded from the store,
// with the other object's turn and without the reply the store never had.
func TestTurnCount_AFailedEndCountAndTheObjectsOwnCopy(t *testing.T) {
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
		{name: "no session lease store", leased: false, keepsCopy: true, turnsAfterOutage: 0, turnsAtEnd: 0},
		{name: "session lease store attached", leased: true, keepsCopy: true, turnsAfterOutage: 3, turnsAtEnd: 5},
		{name: "session lease store attached, another object ran a turn in between", leased: true, otherTurn: true,
			keepsCopy: false, turnsAfterOutage: 3, turnsAtEnd: 7},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			store := turnStore(t)
			fault := &faultStore{SessionStore: store}
			llm, llmOther := &gatedLLM{}, &gatedLLM{}
			opts := []Option{WithName("solo"), WithMemory(NewMemoryWithStore(fault))}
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
			fault.writeDown.Store(true)
			fault.countDown.Store(true)
			release()
			require.NoError(t, <-done, "the turn answers: a save that fails is logged, not returned")

			stored := []string{"one", "reply to one", "two"}
			assert.Equal(t, stored, storedMessageContents(t, store, "s1"),
				"the store must hold the rows saved before the outage and not the refused reply")
			assert.Equal(t, tc.turnsAfterOutage, sessionTurnCount(t, store, "s1"), "the end count of the cut turn must not have landed")

			// The store accepts writes again.
			fault.writeDown.Store(false)
			fault.countDown.Store(false)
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
			assert.Equal(t, append(stored, "three", "reply to three"), storedMessageContents(t, store, "s1"),
				"the store never gets the refused reply")
			assert.Equal(t, tc.turnsAtEnd, sessionTurnCount(t, store, "s1"),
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
func TestTurnCount_AFailedBeginCountAndTheObjectsOwnCopy(t *testing.T) {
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
			fault := &faultStore{SessionStore: store}
			llm := &gatedLLM{}
			a := NewAgent(nil, llm, WithName("solo"), WithMemory(NewMemoryWithStore(fault)),
				WithSessionLeases(&recordingEventLog{}))

			_, err := a.Chat(ctx, "s1", "one")
			require.NoError(t, err, "the first turn runs")
			before, ok := a.memory.GetSession("s1")
			require.True(t, ok, "the session must be cached")

			// The count is down when turn two takes the lease.
			fault.countDown.Store(true)
			entered, release := llm.holdNext()
			done := make(chan error, 1)
			go func() { _, err := a.Chat(ctx, "s1", "two"); done <- err }()
			began(t, entered, done)
			require.Equal(t, int64(2), sessionTurnCount(t, store, "s1"), "the take of turn two must not have been counted")
			stored := []string{"one", "reply to one", "two"}
			if tc.endLands {
				fault.countDown.Store(false)
				stored = append(stored, "reply to two")
			} else {
				fault.writeDown.Store(true)
			}
			release()
			require.NoError(t, <-done, "the turn answers: a count or a save that fails is logged, not returned")
			assert.Equal(t, stored, storedMessageContents(t, store, "s1"), "the store must hold the rows it accepted")
			assert.Equal(t, tc.turnsAfterCut, sessionTurnCount(t, store, "s1"), "only a count that landed moves the stored count")

			fault.writeDown.Store(false)
			fault.countDown.Store(false)
			_, err = a.Chat(ctx, "s1", "three")
			require.NoError(t, err, "the next turn runs")
			after, ok := a.memory.GetSession("s1")
			require.True(t, ok, "the session must be cached")
			assert.Same(t, before, after, "the object's own copy must be kept: no other turn ran in the session")
			assert.Contains(t, llm.lastCall(), "reply to two", "the next turn must show the reply, stored or held in memory")
			assert.Equal(t, append(stored, "three", "reply to three"), storedMessageContents(t, store, "s1"),
				"the store holds the next turn's rows after the rows it accepted")
			assert.Equal(t, tc.turnsAfterCut+2, sessionTurnCount(t, store, "s1"), "the next turn must be counted at its take and at its release")
		})
	}
}

// A new session whose first save failed is cached with no stored row
// (rowPending). It is a real session: the entry into the loop creates its row
// before the turn is counted and before the turn's first message save, with a
// session lease store and without one, and the turn count keeps the object's
// copy for its next turn.
func TestTurnCount_KeepsANewSessionWhoseFirstSaveFailed(t *testing.T) {
	for _, tc := range []struct {
		name   string
		leased bool
		// perTurn is how far one turn moves the count: only the lease counts.
		perTurn int64
	}{
		{name: "session lease store attached", leased: true, perTurn: 2},
		{name: "no session lease store", leased: false, perTurn: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			store := turnStore(t)
			fault := &faultStore{SessionStore: store}
			fault.failSaves.Store(1)
			llm := &gatedLLM{}
			opts := []Option{WithName("solo"), WithMemory(NewMemoryWithStore(fault))}
			if tc.leased {
				opts = append(opts, WithSessionLeases(&recordingEventLog{}))
			}
			a := NewAgent(nil, llm, opts...)

			_, err := a.Chat(ctx, "s1", "one")
			require.NoError(t, err, "turn 1 runs: the row is created before the turn's first write")
			first, ok := a.memory.GetSession("s1")
			require.True(t, ok, "the session must be cached")
			assert.Equal(t, tc.perTurn, sessionTurnCount(t, store, "s1"), "with a lease store turn 1 must be counted on the row it created")

			_, err = a.Chat(ctx, "s1", "two")
			require.NoError(t, err, "turn 2 runs")
			second, ok := a.memory.GetSession("s1")
			require.True(t, ok, "the session must be cached")
			assert.Same(t, first, second, "the object's copy must be kept: no other turn ran in the session")
			assert.Contains(t, llm.lastCall(), "reply to one", "turn 2 must be shown turn 1")
			assert.Equal(t, []string{"one", "reply to one", "two", "reply to two"}, storedMessageContents(t, store, "s1"),
				"the stored messages must be those of both turns")
			assert.Equal(t, 2*tc.perTurn, sessionTurnCount(t, store, "s1"), "with a lease store both turns must be counted")
		})
	}
}
