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

package orchestration

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"go.uber.org/zap"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/observability"
	"github.com/teradata-labs/loom/pkg/orchestration/workflowdef"
)

// This file is the wait state of a state machine (WaitState): a state that
// does nothing until a point in time, and then goes on along its route
// `done`. It runs no model and no tool.
//
// There are three ways through the state, and the walk settles which when it
// enters it (runWaitState):
//
//   - the time has passed: the state ends at once (waitAlreadyDue);
//   - the host waits in the process (Config.WaitInProcess), and the time is
//     before the deadline of the run's context when it has one: the walk
//     sleeps in the state until the time (waitInProcess);
//   - otherwise the run parks with SUSPEND_REASON_TIMER and the time in the
//     checkpoint's resume_at_ms (waitParked, suspendTimer), and a host
//     resumes it (Resume).
//
// In all three the state after the wait is given the message that the wait
// state was entered with, unchanged. The message is the output of the
// state's result, so a resume reads it from the checkpoint's results and not
// from what the host hands the resumed run.

// MaxWaitSeconds is the longest wait that a number of seconds can ask for:
// ten years of 365 days. It bounds WaitState.seconds, and the number that a
// from_var variable holds when the state is entered. It is
// workflowdef.MaxWaitSeconds (the same value), which says why it is there.
const MaxWaitSeconds = workflowdef.MaxWaitSeconds

// waitDoneRoute is the route key the engine gives the visit of a wait state
// when its wait is over (visit.reserved). It is workflowdef.WaitDoneRoute:
// the check of the definition reads it there.
const waitDoneRoute = workflowdef.WaitDoneRoute

// The three ways through a wait state. Each is the value of the span
// attribute state.wait_mode and of the result metadata waitModeKey.
const (
	// waitAlreadyDue: the time had passed when the state was entered.
	waitAlreadyDue = "already_due"
	// waitInProcess: the walk slept in the state until the time
	// (Config.WaitInProcess).
	waitInProcess = "in_process"
	// waitParked: the run parked with SUSPEND_REASON_TIMER.
	waitParked = "parked"
)

// Metadata keys of a wait state's result (AgentResult.Metadata). The result
// also has reservedRouteKey, with waitDoneRoute.
const (
	// waitModeKey holds the way through the state: waitAlreadyDue,
	// waitInProcess or waitParked.
	waitModeKey = "wait_mode"
	// waitUntilKey holds the time the wait ends (WaitTimeText).
	waitUntilKey = "wait_until"
)

// stateBodyWait is the value of the span attribute state.body for a wait
// state.
const stateBodyWait = "wait"

// refusalWait is the value of the span attribute state.refusal when the
// engine could not work out the time a wait state waits for (waitEnd): its
// from_var names a variable that the run does not have, or one that holds
// neither a whole number of seconds within the bounds nor a time. The state
// is then a step that could not run, as a tool state is when its args
// cannot be resolved (refusalArgs).
const refusalWait = "wait_unresolved"

// ErrWaitDecision is the reason Resume refuses a REVISE of a run that
// parked at a wait state (SUSPEND_REASON_TIMER): a wait has no answer to
// revise. APPROVE goes on, and REJECT ends the run. The refusal changes
// nothing, and the checkpoint can be resumed again. A run that parked around
// a child's wait gives the decision to the child, and is refused with the
// same error.
var ErrWaitDecision = errors.New("a timer wait takes approve or reject")

// WaitTimeText is a time a wait ends at, as the engine writes it for a
// person and on a span: UTC, in RFC 3339, with a fraction of a second only
// when the time has one. A host that prints the time of a wait (TimerParkOf)
// uses it, so that its text and the engine's are one form.
func WaitTimeText(t time.Time) string {
	return t.UTC().Format(time.RFC3339Nano)
}

// resumeAtMillis is until as WorkflowCheckpoint.resume_at_ms: Unix
// milliseconds, with a fraction of a millisecond rounded up, so that the
// time in the checkpoint is never before the time the wait ends.
func resumeAtMillis(until time.Time) int64 {
	ms := until.UnixMilli()
	if until.After(time.UnixMilli(ms)) {
		ms++
	}
	return ms
}

// wholeSeconds reads text as a whole number of seconds. ok is false when
// text is not a decimal number at all, and the caller then reads it as a
// time. A number with a fraction, and one outside 1 to MaxWaitSeconds, is an
// error.
//
// A whole number written as a float is taken (`2592000.0`, `2.592e+06`):
// a variable that a state's `vars` set from a JSON number is the text Go
// prints for a float64, which has an exponent from a million up (applyVars).
// The loader takes a definition's own numbers in the same way
// (workflowdef.wholeNumber).
func wholeSeconds(text string) (seconds int64, ok bool, err error) {
	if text == "" || strings.Trim(text, "0123456789+-.eE") != "" {
		return 0, false, nil
	}
	n, parseErr := strconv.ParseFloat(text, 64)
	if parseErr != nil && !errors.Is(parseErr, strconv.ErrRange) {
		return 0, false, nil
	}
	if n != math.Trunc(n) {
		return 0, true, errors.New("holds a number of seconds with a fraction; a wait takes whole seconds")
	}
	if n < 1 || n > float64(MaxWaitSeconds) {
		return 0, true, fmt.Errorf("holds a number of seconds that is not from 1 to %d (MaxWaitSeconds)", MaxWaitSeconds)
	}
	return int64(n), true, nil
}

// waitEnd is the time a wait state's wait ends, worked out when the walk
// enters the state at entered: entered plus `seconds`; the time `until`
// names; or what the variable `from_var` names holds then, a whole number of
// seconds (wholeSeconds) or a time in RFC 3339. vars is the run's variables.
//
// An error is a wait the engine cannot work out, and names the field and
// the variable, and not the variable's value: the run has no such variable,
// or the variable holds neither. A definition that passed
// ValidateStateMachine gives no other error.
func waitEnd(w *loomv1.WaitState, vars map[string]string, entered time.Time) (time.Time, error) {
	if n := w.GetSeconds(); n != 0 {
		// The bounds are the definition's (checkWait). They are checked
		// again here, so that a length of time can never overflow a time,
		// whatever reached the engine.
		if n < 1 || n > MaxWaitSeconds {
			return time.Time{}, fmt.Errorf("seconds: must be from 1 to %d (MaxWaitSeconds), got %d", MaxWaitSeconds, n)
		}
		return entered.Add(time.Duration(n) * time.Second), nil
	}
	if until := w.GetUntil(); until != "" {
		t, err := workflowdef.ParseWaitTime(until)
		if err != nil {
			return time.Time{}, fmt.Errorf("until: must be a time in RFC 3339, got %q", until)
		}
		return t, nil
	}
	name := workflowdef.WaitFromVar(w)
	if name == "" {
		return time.Time{}, errors.New("names no time: it has none of seconds, until and from_var")
	}
	held, has := vars[name]
	if !has {
		return time.Time{}, fmt.Errorf("from_var: the run has no variable %q", name)
	}
	text := strings.TrimSpace(held)
	seconds, isNumber, err := wholeSeconds(text)
	if err != nil {
		return time.Time{}, fmt.Errorf("from_var: the variable %q %w", name, err)
	}
	if isNumber {
		return entered.Add(time.Duration(seconds) * time.Second), nil
	}
	t, err := workflowdef.ParseWaitTime(text)
	if err != nil {
		return time.Time{}, fmt.Errorf("from_var: the variable %q holds neither a whole number of seconds nor a time in RFC 3339", name)
	}
	return t, nil
}

// endsAfterDeadline reports whether a wait that ends at until cannot be
// slept out under ctx: ctx has a deadline, and the wait ends at or after it.
// A host that waits in the process (Config.WaitInProcess) parks such a wait
// as a host that does not wait would: a sleep into the deadline would end
// the run with the context's error and no checkpoint, and what the run did
// before the wait would be lost. With no deadline every wait is slept out.
func endsAfterDeadline(ctx context.Context, until time.Time) bool {
	deadline, bounded := ctx.Deadline()
	return bounded && !until.Before(deadline)
}

// sleepUntil returns nil when the clock reaches until, and ctx's error when
// ctx ends first. until is a wall-clock time, and the clock is read again
// after each timer: a timer that fires early by the wall clock (the clock
// was set back, or the length was more than one timer holds) sleeps again,
// so the wait never ends before its time.
func sleepUntil(ctx context.Context, until time.Time) error {
	for {
		left := time.Until(until)
		if left <= 0 {
			return nil
		}
		timer := time.NewTimer(left)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

// runWaitState runs a wait state's body. It works out the time the wait
// ends (waitEnd) and takes one of the three ways through the state: the
// time has passed, the host waits in the process, or the run parks. It
// returns the visit: the route key waitDoneRoute, which the engine gives,
// and as its output the message the state was entered with, whole. The
// output is not a reply: leave reads no signal, no `vars` and no list from
// it (visit.reserved), and hands it to the next state as it is.
//
// For a park the visit also has the time (visit.parkUntil), and the walk
// parks the run with it (suspendTimer). The state's result is on the record
// by then, as a gated state's is when its gate parks the run: a resume goes
// on from that result (Resume, waitedAt), and the body does not run again.
//
// A wait the engine cannot work out returns an error and no visit: the
// state is a step that could not run, as a tool state is when its args
// cannot be resolved. The walk escalates it to a manager, or parks the run
// with SUSPEND_REASON_ERROR. A context that ends during a sleep in the
// process returns its error, and the walk ends the run with it.
//
// span is the state's span (runState). It gets state.body, and
// state.wait_until with state.wait_mode once the time is known; for a wait
// the engine cannot work out it records the error and gets state.refusal.
// Nothing on it is measured during the sleep. The time is in whole
// milliseconds, rounded up (resumeAtMillis): the span, the state's result
// and the checkpoint of a park give the same one.
func (e *StateMachineExecutor) runWaitState(ctx context.Context, state *machineState, w *loomv1.WaitState, name string, span *observability.Span) (visit, error) {
	if span != nil {
		span.SetAttribute("state.body", stateBodyWait)
	}
	// The wall clock only: the time goes into a checkpoint and is compared
	// with the clock of another process, and `until` names a wall-clock
	// time.
	entered := time.Now().Round(0)
	until, err := waitEnd(w, state.vars, entered)
	if err != nil {
		err = fmt.Errorf("state %q wait: %w", name, err)
		if span != nil {
			span.RecordError(err)
			span.SetAttribute("state.refusal", refusalWait)
		}
		return visit{}, err
	}

	// The time is whole milliseconds from here on, rounded up: it is what a
	// checkpoint holds (resume_at_ms), so the span, the result, the park and
	// a sleep in the process all have one time, and none is before the time
	// that was asked for.
	until = time.UnixMilli(resumeAtMillis(until))

	mode := waitParked
	switch {
	case !until.After(entered):
		mode = waitAlreadyDue
	case e.orchestrator.waitInProcess && !endsAfterDeadline(ctx, until):
		mode = waitInProcess
	}
	if span != nil {
		span.SetAttribute("state.wait_until", WaitTimeText(until))
		span.SetAttribute("state.wait_mode", mode)
	}
	e.orchestrator.logger.Info("Wait state entered",
		zap.String("workflow_id", e.workflowID),
		zap.String("state", name),
		zap.String("wait_until", WaitTimeText(until)),
		zap.String("wait_mode", mode))

	if mode == waitInProcess {
		if err := sleepUntil(ctx, until); err != nil {
			err = fmt.Errorf("state %q wait: the run was stopped before %s: %w", name, WaitTimeText(until), err)
			if span != nil {
				span.RecordError(err)
			}
			return visit{}, err
		}
	}

	e.record(state, name, name, waitResult(name, state.message, mode, until, time.Since(entered)))
	v := visit{signal: waitDoneRoute, output: state.message, reserved: waitDoneRoute}
	if mode == waitParked {
		v.parkUntil = until
	}
	return v, nil
}

// waitResult is the result of a wait state named name: the message the
// state was entered with as its output, no cost, and in its metadata the
// way through the state, the time the wait ends and the route key the
// engine gave it. runWaitState records it, and waitedAt does for a
// checkpoint that holds none.
func waitResult(name, message, mode string, until time.Time, took time.Duration) *loomv1.AgentResult {
	return &loomv1.AgentResult{
		AgentId: name,
		Output:  message,
		Metadata: map[string]string{
			"state":          name,
			waitModeKey:      mode,
			waitUntilKey:     WaitTimeText(until),
			reservedRouteKey: waitDoneRoute,
		},
		ConfidenceScore: 1.0,
		DurationMs:      took.Milliseconds(),
		Cost:            &loomv1.AgentExecutionCost{},
	}
}

// suspendTimer parks the run at the wait state it stands at, with
// SUSPEND_REASON_TIMER and the time the wait ends in the checkpoint's
// resume_at_ms (resumeAtMillis). The walk calls it for a visit that
// runWaitState returned with a time to park until.
func (e *StateMachineExecutor) suspendTimer(ctx context.Context, state *machineState, until time.Time) error {
	e.reportStop(ctx, state)
	ckpt, err := e.buildCheckpoint(ctx, state, loomv1.SuspendReason_SUSPEND_REASON_TIMER, nil)
	if err != nil {
		return err
	}
	ckpt.ResumeAtMs = resumeAtMillis(until)
	e.orchestrator.logger.Info("State machine parked at a wait state",
		zap.String("workflow_id", e.workflowID),
		zap.String("state", state.current),
		zap.String("resume_at", WaitTimeText(time.UnixMilli(ckpt.ResumeAtMs))),
		zap.Int64("resume_at_ms", ckpt.ResumeAtMs))
	return &WorkflowSuspended{Checkpoint: ckpt}
}

// waitedAt is the visit that a park at the wait state current came after,
// for a resume that goes on: the wait's result on the checkpoint, with the
// message the state was entered with as its output. Resume calls it for an
// APPROVE of a SUSPEND_REASON_TIMER park.
//
// The engine writes that result before it parks the run (runWaitState). A
// checkpoint that holds none, which a host built itself, is given one here
// from the words the park kept for the state (state.message, read from the
// checkpoint's variables): the visit is then on the record as on any other
// checkpoint, and the walk counts it in the same way.
func (e *StateMachineExecutor) waitedAt(state *machineState, ckpt *loomv1.WorkflowCheckpoint, current string) *visit {
	if v := ranBefore(ckpt, current); v != nil {
		return v
	}
	e.record(state, current, current, waitResult(current, state.message, waitParked, time.UnixMilli(ckpt.GetResumeAtMs()), 0))
	stamp(state, waitDoneRoute)
	// The count of moves is read from the visits on the record (Resume),
	// and this visit is on it now.
	state.transitions++
	return &visit{signal: waitDoneRoute, output: state.message, reserved: waitDoneRoute}
}

// TimerPark is a run that parked at a wait state and waits for a time
// (SUSPEND_REASON_TIMER). TimerParkOf builds it.
type TimerPark struct {
	// Path is where the run waits, the top run first (Park.Path): the last
	// element is the wait state, in the run that parked.
	Path []string
	// ResumeAt is the time the wait ends (WorkflowCheckpoint.resume_at_ms
	// of the run that parked).
	ResumeAt time.Time
}

// Due reports whether the wait is over at now: now is not before ResumeAt.
func (p TimerPark) Due(now time.Time) bool {
	return !now.Before(p.ResumeAt)
}

// TimerParkOf reports whether the run of a state machine's checkpoint
// waits for a time, and until when. It is for a host that keeps checkpoints
// and takes a parked run up when its time has come: the host calls it on
// each checkpoint it keeps, and resumes with APPROVE the ones that are due
// (TimerPark.Due). The engine resumes such a run whenever it is told to, and
// does not read the clock for it. `looms workflow resume` calls it.
//
// It walks the checkpoint down its nested checkpoints to the run that
// stopped (ParkOf), so a run that parked around a child's wait
// (SUSPEND_REASON_NESTED) is found too: the time is the child's. ok is
// false for a checkpoint of another pattern, for a park of any other
// reason, and for a nil checkpoint.
//
// When more than one child of a delegate state waits at the same time, the
// checkpoint holds the park of one of them, the first in the order of the
// list, and that child's time is the one returned: it is not the earliest
// of the children's times. The other children are held as they stopped and
// are reported one at a time, each with its own time, after the one before
// it is answered.
func TimerParkOf(ckpt *loomv1.WorkflowCheckpoint) (TimerPark, bool) {
	if ckpt.GetPatternType() != patternTypeStateMachine {
		return TimerPark{}, false
	}
	park := ParkOf(ckpt)
	if park.At.GetSuspendReason() != loomv1.SuspendReason_SUSPEND_REASON_TIMER {
		return TimerPark{}, false
	}
	return TimerPark{Path: park.Path, ResumeAt: time.UnixMilli(park.At.GetResumeAtMs())}, true
}
