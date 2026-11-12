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
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/teradata-labs/loom/pkg/observability"
)

// faultyTurnStore is a session store whose claim refresh and release can be
// made to fail, or to hang until their context ends.
type faultyTurnStore struct {
	*SessionStore
	keepErr  error
	endErr   error
	endHangs bool
	stop     chan struct{}
	keeps    atomic.Int32
}

func (f *faultyTurnStore) KeepTurn(ctx context.Context, sessionID, holder string) error {
	f.keeps.Add(1)
	if f.keepErr != nil {
		return f.keepErr
	}
	return f.SessionStore.KeepTurn(ctx, sessionID, holder)
}

func (f *faultyTurnStore) EndTurn(ctx context.Context, sessionID, holder string) error {
	if f.endHangs {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-f.stop:
			return errors.New("the test ended")
		}
	}
	if f.endErr != nil {
		return f.endErr
	}
	return f.SessionStore.EndTurn(ctx, sessionID, holder)
}

func spanOutcomes(tracer *observability.MockTracer, name string) []interface{} {
	var out []interface{}
	for _, s := range tracer.GetSpansByName(name) {
		out = append(out, s.Attributes["outcome"])
	}
	return out
}

// A claim and its release each leave a span that names the session, and a
// refused claim says who holds the session.
func TestATurnClaimAndItsReleaseAreTraced(t *testing.T) {
	store := turnStore(t)
	tracerA, tracerB := observability.NewMockTracer(), observability.NewMockTracer()
	llmA := &gatedLLM{}
	a := NewAgent(nil, llmA, WithName("manager"), WithTracer(tracerA), WithMemory(NewMemoryWithStore(store)))
	b := NewAgent(nil, &gatedLLM{}, WithName("manager"), WithTracer(tracerB), WithMemory(NewMemoryWithStore(store)))
	ctx := context.Background()

	entered, release := llmA.holdNext()
	done := make(chan error, 1)
	go func() { _, err := a.Chat(ctx, "s1", "one"); done <- err }()
	began(t, entered, done)
	_, err := b.Chat(ctx, "s1", "two")
	require.ErrorIs(t, err, ErrSessionBusy, "the second turn must be refused")
	release()
	require.NoError(t, <-done, "the first turn must end well")

	assert.Equal(t, []interface{}{"taken"}, spanOutcomes(tracerA, spanTurnClaim), "the claim that was taken must be traced")
	claim := tracerA.GetSpanByName(spanTurnClaim)
	require.NotNil(t, claim, "the claim span")
	assert.Equal(t, "s1", claim.Attributes["session_id"], "the claim span must name the session")
	assert.NotEmpty(t, claim.Attributes["holder"], "the claim span must name the holder")

	released := tracerA.GetSpanByName(spanTurnRelease)
	require.NotNil(t, released, "the release must be traced")
	assert.Equal(t, "s1", released.Attributes["session_id"], "the release span must name the session")
	assert.Equal(t, "released", released.Attributes["outcome"], "the release span must say the claim was released")

	assert.Equal(t, []interface{}{"busy"}, spanOutcomes(tracerB, spanTurnClaim), "the refused claim must be traced as busy")
	refused := tracerB.GetSpanByName(spanTurnClaim)
	require.NotNil(t, refused, "the refused claim span")
	assert.Equal(t, claim.Attributes["holder"], refused.Attributes["held_by"], "a refused claim must say who holds the session")
	assert.Nil(t, tracerB.GetSpanByName(spanTurnRelease), "a refused claim has nothing to release")
}

// A refresh or a release that fails is reported on a span, not dropped. The
// turn itself still ends well.
func TestAFailedRefreshOrReleaseIsReported(t *testing.T) {
	keep, stale := turnKeepEvery, turnStaleAfter
	turnKeepEvery, turnStaleAfter = 10*time.Millisecond, time.Minute
	t.Cleanup(func() { turnKeepEvery, turnStaleAfter = keep, stale })

	faulty := &faultyTurnStore{SessionStore: turnStore(t),
		keepErr: errors.New("refresh: the database went away"),
		endErr:  errors.New("release: the database went away")}
	tracer := observability.NewMockTracer()
	llm := &gatedLLM{}
	a := NewAgent(nil, llm, WithName("solo"), WithTracer(tracer), WithMemory(NewMemoryWithStore(faulty)))
	ctx := context.Background()

	entered, release := llm.holdNext()
	done := make(chan error, 1)
	go func() { _, err := a.Chat(ctx, "s1", "one"); done <- err }()
	began(t, entered, done)
	require.Eventually(t, func() bool { return faulty.keeps.Load() >= 2 }, 5*time.Second, 5*time.Millisecond,
		"the claim was never refreshed")
	release()
	require.NoError(t, <-done, "a failed refresh or release must not fail the turn")

	kept := tracer.GetSpansByName(spanTurnKeep)
	require.NotEmpty(t, kept, "a failed refresh must be traced")
	assert.Equal(t, observability.StatusError, kept[0].Status.Code, "the refresh span must carry the error")
	assert.Contains(t, kept[0].Status.Message, "refresh: the database went away", "the refresh span must say why")

	released := tracer.GetSpanByName(spanTurnRelease)
	require.NotNil(t, released, "a failed release must be traced")
	assert.Equal(t, observability.StatusError, released.Status.Code, "the release span must carry the error")
	assert.Equal(t, "not_released", released.Attributes["outcome"], "the release span must say the claim was left")
}

// A store that does not answer cannot hold a finished turn: the release is
// bounded, and the turn returns.
func TestAReleaseThatHangsDoesNotHoldTheTurn(t *testing.T) {
	was := turnStoreTimeout
	turnStoreTimeout = 100 * time.Millisecond
	t.Cleanup(func() { turnStoreTimeout = was })

	faulty := &faultyTurnStore{SessionStore: turnStore(t), endHangs: true, stop: make(chan struct{})}
	t.Cleanup(func() { close(faulty.stop) })
	a := NewAgent(nil, &gatedLLM{}, WithName("solo"), WithMemory(NewMemoryWithStore(faulty)))

	done := make(chan error, 1)
	go func() { _, err := a.Chat(context.Background(), "s1", "one"); done <- err }()
	select {
	case err := <-done:
		require.NoError(t, err, "the turn itself ended well")
	case <-time.After(5 * time.Second):
		t.Fatal("a release that never returned held the turn")
	}
}
