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
	"fmt"
	"sync"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/teradata-labs/loom/pkg/eventlog"
	"github.com/teradata-labs/loom/pkg/observability"
)

// ErrSessionBusy is returned by Chat, ResumeChat and ResumeSession on an agent
// with an event log when another process holds the session's lease: a live
// turn or a resume is already driving that session's conversation loop.
var ErrSessionBusy = errors.New("session is being driven by another process")

// ErrSessionLeaseLost is the cancellation cause of a turn's context when its
// session lease was taken over (it expired and another process acquired it)
// or could not be renewed before it would expire. The turn stops dispatching
// calls, because the new holder may dispatch the same ones.
var ErrSessionLeaseLost = errors.New("session lease lost")

// The spans a session lease leaves. Each carries session_id and holder. The
// acquire span has outcome taken, busy or error; the renew span is written
// only for a renewal that failed and is retried; the release span has outcome
// released or not_released, and held_ms.
const (
	spanLeaseAcquire = "agent.session_lease.acquire"
	spanLeaseRenew   = "agent.session_lease.renew"
	spanLeaseRelease = "agent.session_lease.release"
)

// sessionLeaseLost returns the cancellation cause when ctx was cancelled
// because its session lease was lost, or nil otherwise. Ordinary cancellation
// (a caller cancelling the turn) returns nil, so its handling is unchanged.
func sessionLeaseLost(ctx context.Context) error {
	if cause := context.Cause(ctx); errors.Is(cause, ErrSessionLeaseLost) {
		return cause
	}
	return nil
}

// sessionLeaseTTL returns the lease TTL this agent uses; tests shorten it.
func (a *Agent) sessionLeaseTTL() time.Duration {
	if a.leaseTTL > 0 {
		return a.leaseTTL
	}
	return eventlog.DefaultSessionLeaseTTL
}

// leaseLostError returns err with ErrSessionLeaseLost in its chain when ctx was
// cancelled because the lease was lost. A blocked LLM call or tool returns
// ctx.Err() (context.Canceled) when that happens, which would otherwise read
// as the caller cancelling and map to CANCELED instead of ABORTED. err's own
// text is kept, but not its chain: context.Canceled must not outrank the cause.
//
// The same rule drops the chain of a structured error (an *ExecutionGap or
// *TurnParkedError, say) when the lease was lost, so errors.As no longer finds
// it. That is intended: the agent's own readers of those errors run before
// this wrap, and the server maps the ResumeSession and ResolveExecutionGap
// RPCs' errors through resumeSessionResponse and resumeStatus, which check for
// a lease error first. A caller that does need the structured error from a
// lease-lost turn should change this deliberately, keeping context.Canceled
// out of the chain, not wrap err with a second %w.
func leaseLostError(ctx context.Context, err error) error {
	if err == nil || errors.Is(err, ErrSessionLeaseLost) {
		return err
	}
	if cause := sessionLeaseLost(ctx); cause != nil {
		return fmt.Errorf("%w: %s", cause, err.Error())
	}
	return err
}

// holdSessionLease takes sessionID's lease for one entry into the
// conversation loop (Chat, ResumeChat or ResumeSession), so that only one
// process at a time records events and dispatches calls for the session.
//
// It returns a context that is cancelled with cause ErrSessionLeaseLost if the
// lease is lost, and a release function the caller must defer. The lease is
// renewed every TTL/3 while held. Without an event log it takes no lease and
// returns ctx unchanged and a no-op release.
//
// On both paths it first creates the stored row of a session that has none
// (Memory.ensurePendingSessionRow): every entry into the loop comes through
// here, after the session is in memory and before the entry's first write.
func (a *Agent) holdSessionLease(ctx context.Context, sessionID string) (context.Context, func(), error) {
	// A session first seen during an outage has no stored row, and neither
	// has a new session whose first save failed. With an event log the lease
	// row references the session row: without the row no turn could ever
	// take the lease. Without one the message rows reference it: every
	// message save of the turn would fail on the foreign key with a warning,
	// and the turn's messages would never be stored.
	if a.memory != nil {
		if err := a.memory.ensurePendingSessionRow(ctx, sessionID); err != nil {
			if a.eventLog != nil {
				a.memory.log().Error("could not create the missing row of a session; the session lease will fail",
					zap.String("session_id", sessionID), zap.Error(err))
				return nil, nil, fmt.Errorf("taking the session lease: %w", err)
			}
			// Without an event log the store is not needed to run a turn:
			// a turn runs through a store outage on the cached session, and
			// each save that fails is logged. The same holds here.
			a.memory.log().Error("could not create the missing row of a session; the messages of this turn will not be stored",
				zap.String("session_id", sessionID), zap.Error(err))
		}
	}
	if a.eventLog == nil {
		return ctx, func() {}, nil
	}
	ttl := a.sessionLeaseTTL()
	holder := uuid.NewString()
	// An Agent built without NewAgent (the lease's own tests) has no tracer.
	tracer := a.tracer
	if tracer == nil {
		tracer = observability.NewNoOpTracer()
	}

	// The store stamps the expiry somewhere inside the acquire call, so the
	// lease is vouched for from before the call, not after it returns. The
	// call is bounded like a renewal: a store that does not answer must not
	// hold a turn that has not started.
	acquireBegan := time.Now()
	acquireCtx, cancelAcquire := context.WithTimeout(ctx, ttl/3)
	acquireCtx, span := tracer.StartSpan(acquireCtx, spanLeaseAcquire)
	span.SetAttribute("session_id", sessionID)
	span.SetAttribute("holder", holder)
	won, err := a.eventLog.AcquireSessionLease(acquireCtx, sessionID, holder, ttl)
	switch {
	case err != nil:
		span.SetAttribute("outcome", "error")
		span.RecordError(err)
	case !won:
		span.SetAttribute("outcome", "busy")
	default:
		span.SetAttribute("outcome", "taken")
	}
	tracer.EndSpan(span)
	cancelAcquire()
	if err != nil {
		return nil, nil, fmt.Errorf("taking the session lease: %w", err)
	}
	if !won {
		return nil, nil, fmt.Errorf("session %s: %w", sessionID, ErrSessionBusy)
	}

	leaseCtx, cancel := context.WithCancelCause(ctx)
	// Renewal and release must outlive a cancelled turn, but keep its values
	// (the caller identity the store scopes by).
	storeCtx := context.WithoutCancel(ctx)
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		ticker := time.NewTicker(ttl / 3)
		defer ticker.Stop()
		lastHeld := acquireBegan
		// The turn must stop before the lease can expire.
		margin := ttl - ttl/3
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
			}
			// A renewal that never returns must not outlive the lease: it would
			// keep the turn dispatching after another process could have taken
			// over, and block release. Each call is bounded to one renewal
			// interval and also to the time left before the safety margin, so
			// a hang after an earlier fast failure cannot run past it. The
			// lease is vouched for from when the call began, not when it
			// returned, since the store stamps the renewal somewhere inside
			// the call.
			began := time.Now()
			budget := min(ttl/3, margin-began.Sub(lastHeld))
			if budget <= 0 {
				cancel(fmt.Errorf("%w: renewal failing", ErrSessionLeaseLost))
				return
			}
			renewCtx, cancelRenew := context.WithTimeout(storeCtx, budget)
			held, err := a.eventLog.RenewSessionLease(renewCtx, sessionID, holder, ttl)
			cancelRenew()
			switch {
			case err == nil && held:
				lastHeld = began
			case err == nil:
				cancel(ErrSessionLeaseLost)
				return
			case time.Since(lastHeld) >= margin:
				// Renewal has failed long enough that the lease may expire
				// before the next attempt; stop rather than risk running
				// alongside a new holder.
				cancel(fmt.Errorf("%w: renewal failing: %v", ErrSessionLeaseLost, err))
				return
			default:
				_, span := tracer.StartSpan(storeCtx, spanLeaseRenew)
				span.SetAttribute("session_id", sessionID)
				span.SetAttribute("holder", holder)
				span.RecordError(err)
				tracer.EndSpan(span)
				zap.L().Warn("session lease renewal failed; retrying",
					zap.String("session_id", sessionID), zap.Error(err))
			}
		}
	}()

	release := func() {
		close(stop)
		wg.Wait()
		cancel(nil)
		// Bounded so a hung store cannot keep the RPC from returning; the
		// lease expires on its own if the release does not land.
		releaseCtx, cancelRelease := context.WithTimeout(storeCtx, ttl/3)
		defer cancelRelease()
		releaseCtx, span := tracer.StartSpan(releaseCtx, spanLeaseRelease)
		defer tracer.EndSpan(span)
		span.SetAttribute("session_id", sessionID)
		span.SetAttribute("holder", holder)
		span.SetAttribute("held_ms", time.Since(acquireBegan).Milliseconds())
		if err := a.eventLog.ReleaseSessionLease(releaseCtx, sessionID, holder); err != nil {
			span.SetAttribute("outcome", "not_released")
			span.RecordError(err)
			zap.L().Warn("failed to release session lease; it expires on its own",
				zap.String("session_id", sessionID), zap.Duration("ttl", ttl), zap.Error(err))
			return
		}
		span.SetAttribute("outcome", "released")
	}
	return leaseCtx, release, nil
}
