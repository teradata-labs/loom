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

// With no session lease store attached a turn takes no lock and is not
// counted: the store is read and written for it exactly as it was before the
// lease and the count existed. The session's count stays where it is, and the
// object's copy of the session is never dropped — not when turns overlap on
// it, and not when another object has run a turn in the session since.
//
// What must hold through overlapping turns: no turn fails, every turn's rows
// reach the store, and the turn after them is shown all of them. Run under
// -race, it also says turns that share one copy are no data race.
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
	require.Equal(t, int64(0), storedTurnCount(t, store, s), "a turn with no lease moved the session's turn count")
	copyOfOne, ok := a.memory.GetSession(s)
	require.True(t, ok)

	// Three turns overlap, each beginning while another still runs.
	releaseTwo, doneTwo := held("two")
	releaseThree, doneThree := held("three")
	releaseTwo()
	require.NoError(t, <-doneTwo)
	releaseFour, doneFour := held("four")
	releaseThree()
	require.NoError(t, <-doneThree)
	releaseFive, doneFive := held("five")
	running, ok := a.memory.GetSession(s)
	require.True(t, ok)
	require.Same(t, copyOfOne, running, "the object's copy was dropped under a running turn")
	releaseFour()
	require.NoError(t, <-doneFour)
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
	require.Equal(t, int64(0), storedTurnCount(t, store, s), "a turn with no lease moved the session's turn count")
}

// An object with no lease store keeps its copy of a session when another
// object has run a turn in it, as it did before the count existed: nothing
// tells it the copy is behind. The lease is what makes two objects on one
// session safe (session_turns_test.go).
func TestNoSessionLease_AnotherObjectsTurnDoesNotDropTheCopy(t *testing.T) {
	store := turnStore(t)
	llmA, llmB := &gatedLLM{}, &gatedLLM{}
	a := NewAgent(nil, llmA, WithName("manager"), WithMemory(NewMemoryWithStore(store)))
	b := NewAgent(nil, llmB, WithName("manager"), WithMemory(NewMemoryWithStore(store)))
	ctx := context.Background()
	const s = "s1"

	_, err := a.Chat(ctx, s, "one")
	require.NoError(t, err)
	before, ok := a.memory.GetSession(s)
	require.True(t, ok)

	_, err = b.Chat(ctx, s, "two")
	require.NoError(t, err)
	_, err = a.Chat(ctx, s, "three")
	require.NoError(t, err)

	after, ok := a.memory.GetSession(s)
	require.True(t, ok)
	require.Same(t, before, after, "the copy was dropped with no lease store attached")
	require.Equal(t, int64(0), storedTurnCount(t, store, s), "a turn with no lease moved the session's turn count")
}
