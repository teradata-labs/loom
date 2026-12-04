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
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// With no session lease store attached nothing keeps two turns of one session
// apart, and each turn is counted once, at its end. Two turns that overlap
// both began at the same count, so the second to end records a count one
// behind the store's. The next turn to begin then reads this object's copy as
// stale and drops it — while another turn may still be running on it.
//
// What must hold through that: no turn fails, every turn's rows reach the
// store, and the turn after them is shown all of them. Run under -race, it
// also says the drop under a running turn is no data race.
func TestOverlappingTurnsWithNoSessionLease(t *testing.T) {
	store := turnStore(t)
	llm := &gatedLLM{}
	a := NewAgent(nil, llm, WithName("solo"), WithMemory(NewMemoryWithStore(store)))
	require.Nil(t, a.leaseStore(), "the agent must run with no session lease store")
	ctx := context.Background()
	const s = "s1"

	// held starts a turn and returns once it is inside the model call.
	held := func(text string) (release func(), done chan error) {
		t.Helper()
		entered, release := llm.holdNext()
		done = make(chan error, 1)
		go func() { _, err := a.Chat(ctx, s, text); done <- err }()
		began(t, entered, done)
		return release, done
	}

	_, err := a.Chat(ctx, s, "one")
	require.NoError(t, err)
	require.Equal(t, int64(1), storedTurnCount(t, store, s), "a turn with no lease is counted once, at its end")

	// Two turns overlap: both began at count 1.
	releaseTwo, doneTwo := held("two")
	releaseThree, doneThree := held("three")
	releaseTwo()
	require.NoError(t, <-doneTwo)

	// A third begins while "three" still runs, then "three" ends: the store
	// says 3 and this object's copy says 2.
	releaseFour, doneFour := held("four")
	releaseThree()
	require.NoError(t, <-doneThree)
	require.Equal(t, int64(3), storedTurnCount(t, store, s))
	require.True(t, a.memory.staleCopy(s, 3), "the overlap did not leave this object's count behind the store's")

	// The next turn to begin drops the copy "four" is running on.
	running, _ := a.memory.GetSession(s)
	releaseFive, doneFive := held("five")
	reloaded, ok := a.memory.GetSession(s)
	require.True(t, ok)
	require.NotSame(t, running, reloaded, "the stale copy was not dropped under the running turn")

	releaseFour()
	require.NoError(t, <-doneFour, "the turn whose copy was dropped under it failed")
	releaseFive()
	require.NoError(t, <-doneFive)

	_, err = a.Chat(ctx, s, "six")
	require.NoError(t, err)

	inStore := strings.Join(storedContents(t, store, s), "\n")
	shown := llm.lastCall()
	for _, turn := range []string{"one", "two", "three", "four", "five"} {
		require.Contains(t, inStore, "reply to "+turn, "the reply of turn %q never reached the store", turn)
		require.Contains(t, shown, "reply to "+turn, "the turn after the overlap was not shown the reply of turn %q", turn)
	}
	require.Contains(t, inStore, "reply to six")
	require.Equal(t, int64(6), storedTurnCount(t, store, s), "a turn was counted twice, or not at all")
}
