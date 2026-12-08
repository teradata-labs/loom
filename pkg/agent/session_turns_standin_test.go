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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// These tests cover the two session mechanisms together: the turn count, which
// drops an agent object's copy of a session when another turn has run in it
// (session_turns.go), and the stand-in, which is what a session the store
// failed to load is served as until the turn holder loads it
// (Memory.ReloadPendingSession).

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
			flaky := &flakyLoadStore{SessionStore: store}
			llmA, llmB := &gatedLLM{}, &gatedLLM{}
			optsA := []Option{WithName("manager"), WithMemory(NewMemoryWithStore(flaky))}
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
			require.Equal(t, tc.perTurn, storedTurnCount(t, store, "s1"), "one turn has been counted, when a lease store counts")

			// A cannot load the session: the load fails, the count still
			// answers. A caller that is not the turn holder is served the
			// stand-in.
			flaky.down.Store(true)
			standIn := a.memory.GetOrCreateSessionWithAgent(ctx, "s1", "manager", "")
			require.True(t, a.memory.isLoadPlaceholder(standIn), "a session the store cannot load is served as a stand-in")

			_, err = a.Chat(ctx, "s1", "refused-alpha")
			require.ErrorIs(t, err, ErrSessionNotLoaded, "a turn on a session the store cannot load must be refused")
			cached, ok := a.memory.GetSession("s1")
			require.True(t, ok, "the stand-in must stay cached")
			assert.Same(t, standIn, cached, "the stale-copy drop must leave the stand-in for the turn holder's reload")
			assert.Equal(t, 2*tc.perTurn, storedTurnCount(t, store, "s1"), "with a lease store a refused turn is counted like any other")

			// B runs a turn in between: the count moves past what A has seen.
			_, err = b.Chat(ctx, "s1", "three")
			require.NoError(t, err, "B's turn runs while A cannot load the session")

			_, err = a.Chat(ctx, "s1", "refused-beta")
			require.ErrorIs(t, err, ErrSessionNotLoaded, "the turn is refused while the store still cannot load the session")
			cached, ok = a.memory.GetSession("s1")
			require.True(t, ok, "the stand-in must stay cached")
			assert.Same(t, standIn, cached, "a count that moved must not drop the stand-in either")
			assert.Zero(t, flaky.saves.Load(), "nothing may save the stand-in over the stored row")
			assert.Equal(t, []string{"one", "reply to one", "three", "reply to three"}, storedContents(t, store, "s1"),
				"the refused turns must write no message")

			// The store answers again: the turn holder replaces the stand-in
			// with the stored session, B's turn included.
			flaky.down.Store(false)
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
				storedContents(t, store, "s1"), "the stored history must hold the three turns that ran, in order")
			assert.Equal(t, 5*tc.perTurn, storedTurnCount(t, store, "s1"), "five entries took the session: three turns and two refusals")

			// A's copy is current now: its next turn keeps it.
			_, err = a.Chat(ctx, "s1", "five")
			require.NoError(t, err, "A's next turn runs")
			again, ok := a.memory.GetSession("s1")
			require.True(t, ok, "the session must be cached")
			assert.Same(t, loaded, again, "a copy that is current must not be reloaded")
		})
	}
}
