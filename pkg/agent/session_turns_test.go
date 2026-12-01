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
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/teradata-labs/loom/pkg/observability"
	"github.com/teradata-labs/loom/pkg/shuttle"
	"github.com/teradata-labs/loom/pkg/types"
)

// gatedLLM answers every call with a reply naming what it was asked, and can
// be made to wait, or to fail, on its next call.
type gatedLLM struct {
	mu      sync.Mutex
	seen    [][]string // the contents of every call's messages
	hold    chan struct{}
	entered chan struct{}
	down    int // calls still to fail: more than the agent retries is a failed turn
}

func (m *gatedLLM) Name() string  { return "gated" }
func (m *gatedLLM) Model() string { return "gated" }
func (m *gatedLLM) Chat(ctx context.Context, msgs []types.Message, _ []shuttle.Tool) (*types.LLMResponse, error) {
	m.mu.Lock()
	var contents []string
	for _, msg := range msgs {
		contents = append(contents, msg.Content)
	}
	m.seen = append(m.seen, contents)
	hold, entered, fail := m.hold, m.entered, m.down > 0
	m.hold, m.entered = nil, nil
	if fail {
		m.down--
	}
	m.mu.Unlock()
	if entered != nil {
		close(entered)
	}
	if hold != nil {
		select {
		case <-hold:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if fail {
		return nil, errors.New("the model could not be reached")
	}
	// What was asked, without the arrival time the agent puts in front.
	last := contents[len(contents)-1]
	if strings.HasPrefix(last, "[") {
		if _, rest, ok := strings.Cut(last, "] "); ok {
			last = rest
		}
	}
	return &types.LLMResponse{Content: "reply to " + last, StopReason: "end_turn",
		Usage: types.Usage{InputTokens: 1, OutputTokens: 1, TotalTokens: 2}}, nil
}

// lastCall is what the model was shown on its latest call.
func (m *gatedLLM) lastCall() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return strings.Join(m.seen[len(m.seen)-1], "\n")
}

// holdNext makes the next call wait until released, and says when it began.
func (m *gatedLLM) holdNext() (entered <-chan struct{}, release func()) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.hold, m.entered = make(chan struct{}), make(chan struct{})
	hold := m.hold
	return m.entered, func() { close(hold) }
}

func (m *gatedLLM) failNext() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.down = 6
}

// began waits for a held turn to reach the model, failing when the turn ended
// first — refused, or failed — rather than waiting for ever.
func began(t *testing.T, entered <-chan struct{}, done <-chan error) {
	t.Helper()
	select {
	case <-entered:
	case err := <-done:
		t.Fatalf("the turn ended before it reached the model: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("the turn never reached the model")
	}
}

func turnStore(t *testing.T) *SessionStore {
	t.Helper()
	store, err := NewSessionStore(filepath.Join(t.TempDir(), "turns.db"), observability.NewNoOpTracer())
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	return store
}

// twoObjects is one agent, built twice over one store and one event log — as a
// loop's step and the conversation a person is connected to each build it.
// The shared event log is what puts both under one session lease.
func twoObjects(t *testing.T, store *SessionStore) (*Agent, *gatedLLM, *Agent, *gatedLLM) {
	t.Helper()
	log := &recordingEventLog{}
	llmA, llmB := &gatedLLM{}, &gatedLLM{}
	a := NewAgent(nil, llmA, WithName("manager"), WithMemory(NewMemoryWithStore(store)), WithEventLog(log))
	b := NewAgent(nil, llmB, WithName("manager"), WithMemory(NewMemoryWithStore(store)), WithEventLog(log))
	return a, llmA, b, llmB
}

// One turn at a time in a session, whichever agent object takes it: a second
// turn while one runs is refused as busy. Afterwards the other object sees the
// session as it now is — the turn it did not take included — not the copy it
// held before.
func TestOneTurnAtATimeInASession(t *testing.T) {
	store := turnStore(t)
	a, llmA, b, llmB := twoObjects(t, store)
	ctx := context.Background()

	_, err := a.Chat(ctx, "s1", "one")
	require.NoError(t, err, "a first turn of a new session")
	_, err = b.Chat(ctx, "s1", "two")
	require.NoError(t, err)
	require.Contains(t, llmB.lastCall(), "reply to one", "the other object did not see the first turn")

	entered, release := llmA.holdNext()
	done := make(chan error, 1)
	go func() { _, err := a.Chat(ctx, "s1", "three"); done <- err }()
	began(t, entered, done)
	_, err = b.Chat(ctx, "s1", "four")
	require.ErrorIs(t, err, ErrSessionBusy, "a second turn ran while one was running")
	release()
	require.NoError(t, <-done)

	_, err = b.Chat(ctx, "s1", "five")
	require.NoError(t, err, "the session was left claimed after its turn")
	seen := llmB.lastCall()
	require.Contains(t, seen, "reply to three", "the other object used its old copy of the session")
	require.NotContains(t, seen, "four", "the refused turn wrote into the session")
}

// A turn that ends in an error, or is cancelled, releases the session like
// one that ends well.
func TestEveryWayOutOfATurnReleasesTheSession(t *testing.T) {
	store := turnStore(t)
	a, llmA, b, _ := twoObjects(t, store)
	ctx := context.Background()
	_, err := a.Chat(ctx, "s1", "one")
	require.NoError(t, err)

	llmA.failNext()
	_, err = a.Chat(ctx, "s1", "fails")
	require.Error(t, err)
	_, err = b.Chat(ctx, "s1", "after a failure")
	require.NoError(t, err, "a failed turn left the session claimed")

	cancelled, cancel := context.WithCancel(ctx)
	entered, _ := llmA.holdNext()
	done := make(chan error, 1)
	go func() { _, err := a.Chat(cancelled, "s1", "cancelled"); done <- err }()
	began(t, entered, done)
	cancel()
	<-done
	_, err = b.Chat(ctx, "s1", "after a cancel")
	require.NoError(t, err, "a cancelled turn left the session claimed")
}

// Taking a turn up after a park is a turn too: refused while another runs.
func TestAResumedTurnWaitsItsTurn(t *testing.T) {
	store := turnStore(t)
	log := &recordingEventLog{}
	// ResumeChat refuses an agent with no park configured before it asks
	// for the lease, so this agent can park.
	a := NewAgent(nil, &gatedLLM{}, WithName("manager"), WithMemory(NewMemoryWithStore(store)),
		WithEventLog(log), WithHITLPark(shuttle.NewInMemoryHumanRequestStore(), 0, nil))
	ctx := context.Background()
	_, err := a.Chat(ctx, "s1", "one")
	require.NoError(t, err)
	won, err := log.AcquireSessionLease(ctx, "s1", "another-process", time.Hour)
	require.NoError(t, err)
	require.True(t, won, "the other process must hold the lease")
	_, err = a.ResumeChat(ctx, "s1", ParkDecision{RequestID: "r1", Approved: true}, nil)
	require.ErrorIs(t, err, ErrSessionBusy)
}

// A brand-new session is held by its first turn like any other: a second
// first turn, on another agent object, is refused rather than writing beside
// it.
func TestTheFirstTurnOfANewSessionHoldsIt(t *testing.T) {
	store := turnStore(t)
	a, llmA, b, _ := twoObjects(t, store)
	ctx := context.Background()

	entered, release := llmA.holdNext()
	done := make(chan error, 1)
	go func() { _, err := a.Chat(ctx, "fresh", "one"); done <- err }()
	began(t, entered, done)
	_, err := b.Chat(ctx, "fresh", "two")
	require.ErrorIs(t, err, ErrSessionBusy, "a second first turn ran beside the first")
	release()
	require.NoError(t, <-done)
}

// What an agent keeps on its own copy of a session, outside the messages,
// carries into its next turn: nothing else took a turn, so its copy is current
// and is not thrown away and reloaded.
func TestAnAgentsOwnCopySurvivesIntoItsNextTurn(t *testing.T) {
	store := turnStore(t)
	a := NewAgent(nil, &gatedLLM{}, WithName("solo"), WithMemory(NewMemoryWithStore(store)))
	ctx := context.Background()

	_, err := a.Chat(ctx, "kept", "one")
	require.NoError(t, err)
	first, ok := a.memory.GetSession("kept")
	require.True(t, ok)
	first.Tasks = types.NewTaskList()

	_, err = a.Chat(ctx, "kept", "two")
	require.NoError(t, err)
	second, ok := a.memory.GetSession("kept")
	require.True(t, ok)
	require.Same(t, first, second, "the session was reloaded at turn two, losing what it held")
	require.NotNil(t, second.Tasks, "the task list did not survive into turn two")
}

// A session the embedder created and seeded in memory before its first turn
// is this agent's own, current copy: no turn has run in it anywhere, so
// nothing can be newer. The first turn under the lease keeps it, the seed reaches the
// model, and the pointer the embedder holds is still the live session.
func TestTheFirstTurnKeepsASessionTheEmbedderSeeded(t *testing.T) {
	store := turnStore(t)
	llm := &gatedLLM{}
	a := NewAgent(nil, llm, WithName("solo"), WithMemory(NewMemoryWithStore(store)))
	ctx := context.Background()

	seeded := a.CreateSession(ctx, "seeded", "")
	seeded.AddMessage(ctx, Message{Role: "user", Content: "seed: the table is ORDERS", Timestamp: time.Now()})

	_, err := a.Chat(ctx, "seeded", "one")
	require.NoError(t, err)
	require.Contains(t, llm.lastCall(), "seed: the table is ORDERS",
		"the first turn threw away what the embedder put in the session")
	live, ok := a.memory.GetSession("seeded")
	require.True(t, ok)
	require.Same(t, seeded, live, "the embedder's session pointer is no longer the live session")
}

// A copy this object never took a turn with is still dropped when the session
// has had turns: another object took them, and the store is newer.
func TestACopyOfUnknownAgeIsDroppedOnceTheSessionHasHadTurns(t *testing.T) {
	store := turnStore(t)
	a, _, b, llmB := twoObjects(t, store)
	ctx := context.Background()

	held := b.CreateSession(ctx, "shared", "")
	_, err := a.Chat(ctx, "shared", "one")
	require.NoError(t, err)

	_, err = b.Chat(ctx, "shared", "two")
	require.NoError(t, err)
	require.Contains(t, llmB.lastCall(), "reply to one", "the object used a copy older than the session")
	live, ok := b.memory.GetSession("shared")
	require.True(t, ok)
	require.NotSame(t, held, live, "a copy from before another object's turn was kept")
}

// A rewind followed by new turns can bring a session back to as many turns as
// an old copy held. The turn count only grows, so the old copy is still
// dropped: the other object's next turn does not see the rewound exchange.
func TestAnOldCopyIsDroppedAfterARewindAndNewTurns(t *testing.T) {
	store := turnStore(t)
	a, llmA, b, _ := twoObjects(t, store)
	ctx := context.Background()

	_, err := a.Chat(ctx, "s1", "one")
	require.NoError(t, err, "turn one")
	_, err = a.Chat(ctx, "s1", "two")
	require.NoError(t, err, "turn two")

	undone, err := b.RewindSession(ctx, "s1", 1)
	require.NoError(t, err, "the rewind")
	require.Equal(t, 1, undone, "the rewind must remove turn two")
	_, err = b.Chat(ctx, "s1", "replacement")
	require.NoError(t, err, "the turn that replaces turn two")
	turns, err := store.MaxTurn(ctx, "s1")
	require.NoError(t, err)
	require.Equal(t, 2, turns, "the session must have as many turns as the old copy")

	_, err = a.Chat(ctx, "s1", "three")
	require.NoError(t, err, "turn three on the other object")
	seen := llmA.lastCall()
	require.NotContains(t, seen, "reply to two", "the other object kept the rewound exchange")
	require.Contains(t, seen, "reply to replacement", "the other object did not load the session as it now is")
}

// SessionHasUserTurnWithPrefix is embedder API: it reports whether a
// session's live history holds a user message that starts with the prefix.
// With storage, storage answers, so another agent object over the same store
// answers the same as the one that wrote the turn. Without storage, the
// in-memory session answers.
func TestSessionHasUserTurnWithPrefix_ReadsTheLiveHistory(t *testing.T) {
	store := turnStore(t)
	a, _, b, _ := twoObjects(t, store)
	ctx := context.Background()
	_, err := a.Chat(ctx, "s1", "[req-1] look at the logs")
	require.NoError(t, err, "a turn with a tagged message")

	for name, ag := range map[string]*Agent{"the object that wrote it": a, "another object over the store": b} {
		has, err := ag.SessionHasUserTurnWithPrefix(ctx, "s1", "[req-1]")
		require.NoError(t, err, "%s: the read", name)
		assert.True(t, has, "%s: the tagged turn is in the live history", name)
		has, err = ag.SessionHasUserTurnWithPrefix(ctx, "s1", "[req-2]")
		require.NoError(t, err, "%s: the read", name)
		assert.False(t, has, "%s: no turn has the other prefix", name)
	}
	has, err := a.SessionHasUserTurnWithPrefix(ctx, "no-such-session", "[req-1]")
	require.NoError(t, err, "a session that does not exist is not an error")
	assert.False(t, has, "a session that does not exist holds no turn")

	mem := NewAgent(nil, &gatedLLM{}, WithName("manager"))
	_, err = mem.Chat(ctx, "m1", "[req-3] hello")
	require.NoError(t, err, "a turn with no storage")
	has, err = mem.SessionHasUserTurnWithPrefix(ctx, "m1", "[req-3]")
	require.NoError(t, err, "the in-memory read")
	assert.True(t, has, "without storage the in-memory session answers")
}

// A turn that Chat refuses because the store cannot load the session changed
// nothing, so it counts no turn (as a refused resume and a compaction that
// folds nothing count none): another agent object need not drop its copy.
// The turn after the store answers counts one.
func TestChat_ATurnRefusedOnAStandInCountsNoTurn(t *testing.T) {
	ctx := context.Background()
	sqlite, err := NewSessionStore(filepath.Join(t.TempDir(), "s.db"), observability.NewNoOpTracer())
	require.NoError(t, err)
	t.Cleanup(func() { _ = sqlite.Close() })
	require.NoError(t, sqlite.SaveSession(ctx, &Session{ID: "s-count", AgentID: "a", Context: map[string]interface{}{}}))
	require.NoError(t, sqlite.SaveMessage(ctx, "s-count", &Message{Role: "user", Content: "earlier"}, true))

	store := &flakyLoadStore{SessionStore: sqlite}
	store.down.Store(true)
	cfg := DefaultConfig()
	cfg.PatternConfig = DefaultPatternConfig()
	cfg.PatternConfig.UseLLMClassifier = false
	ag := NewAgent(&mockBackend{}, &simpleLLM{response: "hi"}, WithConfig(cfg), WithMemory(NewMemoryWithStore(store)))

	_, err = ag.Chat(ctx, "s-count", "question")
	require.ErrorIs(t, err, ErrSessionNotLoaded)
	turns, err := sqlite.TurnCount(ctx, "s-count")
	require.NoError(t, err)
	assert.Zero(t, turns, "a refused turn was counted")

	store.down.Store(false)
	_, err = ag.Chat(ctx, "s-count", "question")
	require.NoError(t, err)
	turns, err = sqlite.TurnCount(ctx, "s-count")
	require.NoError(t, err)
	assert.EqualValues(t, 1, turns, "the turn that ran was not counted once")
}
