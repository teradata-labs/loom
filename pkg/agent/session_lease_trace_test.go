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

// faultyLeaseLog is an event log whose lease renewal and release can be made
// to fail, or the release to hang until its context ends.
type faultyLeaseLog struct {
	recordingEventLog
	renewErr     error
	releaseErr   error
	releaseHangs bool
	stop         chan struct{}
	renewals     atomic.Int32
}

func (f *faultyLeaseLog) RenewSessionLease(ctx context.Context, sessionID, holder string, ttl time.Duration) (bool, error) {
	f.renewals.Add(1)
	if f.renewErr != nil {
		return false, f.renewErr
	}
	return f.recordingEventLog.RenewSessionLease(ctx, sessionID, holder, ttl)
}

func (f *faultyLeaseLog) ReleaseSessionLease(ctx context.Context, sessionID, holder string) error {
	if f.releaseHangs {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-f.stop:
			return errors.New("the test ended")
		}
	}
	if f.releaseErr != nil {
		return f.releaseErr
	}
	return f.recordingEventLog.ReleaseSessionLease(ctx, sessionID, holder)
}

func spanOutcomes(tracer *observability.MockTracer, name string) []interface{} {
	var out []interface{}
	for _, s := range tracer.GetSpansByName(name) {
		out = append(out, s.Attributes["outcome"])
	}
	return out
}

// A lease acquire and its release each leave a span that names the session
// and the holder, and a refused acquire is traced as busy.
func TestATurnClaimAndItsReleaseAreTraced(t *testing.T) {
	store := turnStore(t)
	log := &recordingEventLog{}
	tracerA, tracerB := observability.NewMockTracer(), observability.NewMockTracer()
	llmA := &gatedLLM{}
	a := NewAgent(nil, llmA, WithName("manager"), WithTracer(tracerA), WithMemory(NewMemoryWithStore(store)), WithEventLog(log))
	b := NewAgent(nil, &gatedLLM{}, WithName("manager"), WithTracer(tracerB), WithMemory(NewMemoryWithStore(store)), WithEventLog(log))
	ctx := context.Background()

	entered, release := llmA.holdNext()
	done := make(chan error, 1)
	go func() { _, err := a.Chat(ctx, "s1", "one"); done <- err }()
	began(t, entered, done)
	_, err := b.Chat(ctx, "s1", "two")
	require.ErrorIs(t, err, ErrSessionBusy, "the second turn must be refused")
	release()
	require.NoError(t, <-done, "the first turn must end well")

	assert.Equal(t, []interface{}{"taken"}, spanOutcomes(tracerA, spanLeaseAcquire), "the acquire that was taken must be traced")
	acquired := tracerA.GetSpanByName(spanLeaseAcquire)
	require.NotNil(t, acquired, "the acquire span")
	assert.Equal(t, "s1", acquired.Attributes["session_id"], "the acquire span must name the session")
	assert.NotEmpty(t, acquired.Attributes["holder"], "the acquire span must name the holder")

	released := tracerA.GetSpanByName(spanLeaseRelease)
	require.NotNil(t, released, "the release must be traced")
	assert.Equal(t, "s1", released.Attributes["session_id"], "the release span must name the session")
	assert.Equal(t, acquired.Attributes["holder"], released.Attributes["holder"], "the release span must name the holder that acquired")
	assert.Equal(t, "released", released.Attributes["outcome"], "the release span must say the lease was released")

	assert.Equal(t, []interface{}{"busy"}, spanOutcomes(tracerB, spanLeaseAcquire), "the refused acquire must be traced as busy")
	assert.Nil(t, tracerB.GetSpanByName(spanLeaseRelease), "a refused acquire has nothing to release")
}

// A renewal or a release that fails is reported on a span, not dropped. The
// turn itself still ends well.
func TestAFailedRefreshOrReleaseIsReported(t *testing.T) {
	faulty := &faultyLeaseLog{
		renewErr:   errors.New("renew: the database went away"),
		releaseErr: errors.New("release: the database went away")}
	tracer := observability.NewMockTracer()
	llm := &gatedLLM{}
	a := NewAgent(nil, llm, WithName("solo"), WithTracer(tracer), WithMemory(NewMemoryWithStore(turnStore(t))), WithEventLog(faulty))
	// Renewal runs every TTL/3; a failing renewal stops the turn only once it
	// has failed for TTL-TTL/3, so two failed renewals still leave it running.
	a.leaseTTL = 300 * time.Millisecond
	ctx := context.Background()

	entered, release := llm.holdNext()
	done := make(chan error, 1)
	go func() { _, err := a.Chat(ctx, "s1", "one"); done <- err }()
	began(t, entered, done)
	require.Eventually(t, func() bool { return faulty.renewals.Load() >= 1 }, 5*time.Second, 5*time.Millisecond,
		"the lease was never renewed")
	release()
	<-done

	renewed := tracer.GetSpansByName(spanLeaseRenew)
	require.NotEmpty(t, renewed, "a failed renewal must be traced")
	assert.Equal(t, observability.StatusError, renewed[0].Status.Code, "the renew span must carry the error")
	assert.Contains(t, renewed[0].Status.Message, "renew: the database went away", "the renew span must say why")

	released := tracer.GetSpanByName(spanLeaseRelease)
	require.NotNil(t, released, "a failed release must be traced")
	assert.Equal(t, observability.StatusError, released.Status.Code, "the release span must carry the error")
	assert.Equal(t, "not_released", released.Attributes["outcome"], "the release span must say the lease was left")
}

// A store that does not answer cannot hold a finished turn: the release is
// bounded, and the turn returns.
func TestAReleaseThatHangsDoesNotHoldTheTurn(t *testing.T) {
	faulty := &faultyLeaseLog{releaseHangs: true, stop: make(chan struct{})}
	t.Cleanup(func() { close(faulty.stop) })
	a := NewAgent(nil, &gatedLLM{}, WithName("solo"), WithMemory(NewMemoryWithStore(turnStore(t))), WithEventLog(faulty))
	a.leaseTTL = 300 * time.Millisecond

	done := make(chan error, 1)
	go func() { _, err := a.Chat(context.Background(), "s1", "one"); done <- err }()
	select {
	case err := <-done:
		require.NoError(t, err, "the turn itself ended well")
	case <-time.After(5 * time.Second):
		t.Fatal("a release that never returned held the turn")
	}
}
