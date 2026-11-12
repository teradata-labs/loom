// Copyright 2026 Teradata
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"go.uber.org/zap"
)

// One turn at a time per session.
//
// A session can be reached by more than one agent object — a loop's step and
// the conversation a person is connected to — and by more than one process.
// Two turns writing one session at once interleave its history. So a turn
// claims its session before it touches it and releases it when it ends, on
// every path; a turn that finds the session claimed is refused with
// ErrSessionBusy, and whoever sent it decides whether to wait. The claim is on
// the session's row, so it holds across processes; a claim left by a process
// that died is taken over at once on the same host, or when it goes stale.
//
// An agent object holds each session it has loaded in memory. The claim says
// how many turns the session has had; an object whose copy is from fewer turns
// ago — another object or process took one since — drops it and loads fresh.

// ErrSessionBusy is a turn refused because another turn is running in the
// session.
var ErrSessionBusy = errors.New("session busy")

// SessionBusyError names the session and who is taking a turn in it.
type SessionBusyError struct {
	SessionID, Holder string
}

func (e *SessionBusyError) Error() string {
	return fmt.Sprintf("session %s is busy: a turn is running in it (%s)", e.SessionID, e.Holder)
}

func (e *SessionBusyError) Is(target error) bool { return target == ErrSessionBusy }

// How a claim stays fresh: refreshed this often while its turn runs, and taken
// over by anyone when not refreshed for this long.
var (
	turnKeepEvery  = 30 * time.Second
	turnStaleAfter = 5 * time.Minute
)

// turnStoreTimeout bounds one call to the store for a claim: the take, a
// refresh, the release. A store that does not answer must not hold a turn
// that has not started, or one that has ended. A release that does not land
// leaves the claim to go stale after turnStaleAfter.
var turnStoreTimeout = 10 * time.Second

// The spans a claim leaves. Each carries session_id and holder. The claim
// span has outcome taken, busy or error (and held_by when busy); the keep
// span is written only for a refresh that failed; the release span has
// outcome released or not_released and held_ms.
const (
	spanTurnClaim   = "agent.session_turn.claim"
	spanTurnKeep    = "agent.session_turn.keep"
	spanTurnRelease = "agent.session_turn.release"
)

// thisProcess is this process as a claim names it: pid@host.
var thisProcess = func() string {
	host, _ := os.Hostname()
	return fmt.Sprintf("%d@%s", os.Getpid(), host)
}()

// turnSerial tells this process's claims apart, so a claim one of its turns
// left behind is not mistaken for another's.
var turnSerial atomic.Int64

// takeTurn claims a session for a turn and returns how to release it. It
// refuses with ErrSessionBusy when another turn holds the session, and drops
// this agent's copy of the session when another has taken a turn in it since.
// Chat, ResumeChat and RewindSession call it before they touch the session.
//
// Every store call is bounded by turnStoreTimeout. The claim, a refresh that
// failed and the release each leave a span; a refresh or a release that failed
// is also logged, because nothing else reports it: the turn itself goes on.
func (a *Agent) takeTurn(ctx context.Context, sessionID string) (func(), error) {
	store, ok := a.memory.GetStore().(TurnLock)
	if !ok || sessionID == "" {
		return func() {}, nil
	}
	holder := fmt.Sprintf("%s#%d", thisProcess, turnSerial.Add(1))

	claimCtx, span := a.tracer.StartSpan(ctx, spanTurnClaim)
	span.SetAttribute("session_id", sessionID)
	span.SetAttribute("holder", holder)
	claim, err := a.claimTurn(claimCtx, store, sessionID, holder)
	switch {
	case err != nil:
		span.SetAttribute("outcome", "error")
		span.RecordError(err)
	case !claim.Taken:
		span.SetAttribute("outcome", "busy")
		span.SetAttribute("held_by", claim.Holder)
	default:
		span.SetAttribute("outcome", "taken")
		span.SetAttribute("turns", claim.Turns)
	}
	a.tracer.EndSpan(span)
	if err != nil {
		return nil, err
	}
	if !claim.Taken {
		return nil, &SessionBusyError{SessionID: sessionID, Holder: claim.Holder}
	}
	if a.memory.staleCopy(sessionID, claim.Turns) {
		a.memory.DeleteSession(sessionID)
	}
	taken := time.Now()

	// Refresh and release must outlive a cancelled turn, but keep its values
	// (the caller identity the store scopes by).
	storeCtx := context.WithoutCancel(ctx)
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		tick := time.NewTicker(turnKeepEvery)
		defer tick.Stop()
		for {
			select {
			case <-stop:
				return
			case <-tick.C:
				a.keepTurn(storeCtx, store, sessionID, holder)
			}
		}
	}()
	return func() {
		close(stop)
		<-done
		// Released even when the turn's context was cancelled: a claim left
		// behind would refuse every turn after it until it went stale.
		releaseCtx, cancel := context.WithTimeout(storeCtx, turnStoreTimeout)
		defer cancel()
		releaseCtx, span := a.tracer.StartSpan(releaseCtx, spanTurnRelease)
		defer a.tracer.EndSpan(span)
		span.SetAttribute("session_id", sessionID)
		span.SetAttribute("holder", holder)
		span.SetAttribute("held_ms", time.Since(taken).Milliseconds())
		if err := store.EndTurn(releaseCtx, sessionID, holder); err != nil {
			span.SetAttribute("outcome", "not_released")
			span.RecordError(err)
			zap.L().Error("session turn claim was not released; it is taken over when it goes stale",
				zap.String("session_id", sessionID),
				zap.String("holder", holder),
				zap.Duration("stale_after", turnStaleAfter),
				zap.Error(err))
			return
		}
		span.SetAttribute("outcome", "released")
		a.memory.sawTurns(sessionID, claim.Turns+1)
	}, nil
}

// claimTurn asks the store for the session's claim for holder; takeTurn calls
// it. It takes over a claim left by a process on this host that no longer
// exists, and gives a session with no row its row first. A claim it returns
// with Taken false is held by another turn. Each store call is bounded by
// turnStoreTimeout.
func (a *Agent) claimTurn(ctx context.Context, store TurnLock, sessionID, holder string) (TurnClaim, error) {
	take := func(replacing string) (TurnClaim, error) {
		callCtx, cancel := context.WithTimeout(ctx, turnStoreTimeout)
		defer cancel()
		return store.TakeTurn(callCtx, sessionID, holder, replacing, time.Now().Add(-turnStaleAfter))
	}
	claim, err := take("")
	if err != nil {
		return TurnClaim{}, err
	}
	if claim.Exists && !claim.Taken && deadHere(claim.Holder) {
		claim, err = take(claim.Holder)
		if err != nil {
			return TurnClaim{}, err
		}
	}
	if !claim.Exists {
		// A first turn: give the session its row, then claim it like any
		// other. A second first turn racing this one finds the row and is
		// refused, and this turn's count is recorded, so its own copy of the
		// session is current at the next turn.
		session := a.memory.GetOrCreateSessionWithAgent(ctx, sessionID, a.config.Name, "")
		if err := a.memory.PersistSession(ctx, session); err != nil {
			return TurnClaim{}, fmt.Errorf("create session %s for its first turn: %w", sessionID, err)
		}
		claim, err = take("")
		if err != nil {
			return TurnClaim{}, err
		}
		if !claim.Exists {
			// The store did not keep the row — an owner it will not write for.
			return TurnClaim{}, fmt.Errorf("session %s could not be created for its first turn", sessionID)
		}
	}
	return claim, nil
}

// keepTurn refreshes a held claim once, bounded by the shorter of the refresh
// interval and turnStoreTimeout so one call cannot run into the next. The
// claim's refresh loop calls it. A refresh that fails is traced and logged:
// when refreshes keep failing the claim goes stale and another turn can take
// the session while this one still runs.
func (a *Agent) keepTurn(ctx context.Context, store TurnLock, sessionID, holder string) {
	callCtx, cancel := context.WithTimeout(ctx, min(turnKeepEvery, turnStoreTimeout))
	defer cancel()
	err := store.KeepTurn(callCtx, sessionID, holder)
	if err == nil {
		return
	}
	_, span := a.tracer.StartSpan(callCtx, spanTurnKeep)
	span.SetAttribute("session_id", sessionID)
	span.SetAttribute("holder", holder)
	span.RecordError(err)
	a.tracer.EndSpan(span)
	zap.L().Warn("session turn claim was not refreshed; it goes stale if this continues",
		zap.String("session_id", sessionID),
		zap.String("holder", holder),
		zap.Duration("stale_after", turnStaleAfter),
		zap.Error(err))
}

// deadHere is a claim held by a process on this host that no longer exists.
func deadHere(holder string) bool {
	pidHost, _, _ := strings.Cut(holder, "#")
	pidText, host, ok := strings.Cut(pidHost, "@")
	if !ok {
		return false
	}
	if here, _ := os.Hostname(); host != here {
		return false
	}
	pid, err := strconv.Atoi(pidText)
	if err != nil || pid <= 0 || pid == os.Getpid() {
		return false
	}
	proc, err := os.FindProcess(pid)
	if err != nil {
		return true
	}
	err = proc.Signal(syscall.Signal(0))
	return errors.Is(err, os.ErrProcessDone) || errors.Is(err, syscall.ESRCH)
}
