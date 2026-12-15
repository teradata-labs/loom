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
	"database/sql"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"
	"google.golang.org/protobuf/proto"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	_ "github.com/teradata-labs/loom/internal/sqlitedriver"
	"github.com/teradata-labs/loom/pkg/observability"
	"github.com/teradata-labs/loom/pkg/shuttle"
	"github.com/teradata-labs/loom/pkg/storage/sqlite"
	"github.com/teradata-labs/loom/pkg/task"
)

// The wait state of a state machine (WaitState, wait_state.go): the three
// ways through it, the park and its resume, the data it hands on, what it
// counts as, its spans, and a wait inside children.

// beforeSays is what the step before the wait ends with: two lines of
// words, and a signal object that sets a variable. What the next state reads
// of it (handoff) is the two lines. A state that read that message as a
// reply would take its last line for a signal and cut it off.
const beforeSays = "the order is packed\nit weighs 2 kg\n" + `{"signal": "ready", "vars": {"delay": "3600"}}`

// rowsThatLookLikeAReply is data that ends as a reply does: with a JSON
// object that has a signal, `vars` and the field of a list. A tool state
// that routes on its status hands it on whole (dataBeforeAWait), so it is
// the message a wait state is entered with. A wait that read its message
// would route on the signal, set the variable or start a list.
const rowsThatLookLikeAReply = "id,total\n1,9.5\n2,20\n" + `{"signal": "late", "vars": {"smuggled": "yes"}, "orders": ["x", "y"]}`

// aPastTime and aFutureTime are points in time for `until` and for a
// variable: one that has passed and one that has not, whenever the tests
// run.
const (
	aPastTime   = "2001-02-03T04:05:06Z"
	aFutureTime = "2999-02-03T04:05:06.25Z"
)

// waitWalk is a machine BEFORE → COOL_DOWN → AFTER → DONE. BEFORE runs the
// tool "before" and routes `ready`. COOL_DOWN is the wait state w. AFTER
// runs the tool "after", which records the message it was entered with, and
// routes `seen`. A nil w leaves COOL_DOWN out: BEFORE goes to AFTER, which
// is the walk that a wait must not change the data of.
func waitWalk(id string, w *loomv1.WaitState) *loomv1.WorkflowPattern {
	states := map[string]*loomv1.WorkflowState{
		"BEFORE": {Body: actionState("before"), Route: map[string]*loomv1.Transition{"ready": to("COOL_DOWN")}},
		"AFTER":  {Body: actionState("after"), Route: map[string]*loomv1.Transition{"seen": to("DONE")}},
		"DONE":   {Terminal: true},
	}
	if w == nil {
		states["BEFORE"].Route["ready"] = to("AFTER")
	} else {
		states["COOL_DOWN"] = &loomv1.WorkflowState{
			Body:  &loomv1.WorkflowState_Wait{Wait: w},
			Route: map[string]*loomv1.Transition{waitDoneRoute: to("AFTER")},
		}
	}
	p := wrap(&loomv1.StateMachinePattern{EntryState: "BEFORE", States: states})
	p.WorkflowId = id
	return p
}

// waitTools scripts the tools of waitWalk: "before" says before, and
// "after" has no script, so it answers "seen" and keeps its parameters.
func waitTools(before string) *routeTools {
	return newRouteTools(map[string]toolFunc{"before": says(before)})
}

// handedWithoutAWait is the message AFTER is entered with when no wait
// stands between it and BEFORE, for what BEFORE says: what a wait must hand
// on unchanged.
func handedWithoutAWait(t *testing.T, before string) string {
	t.Helper()
	tools := waitTools(before)
	_, err := routeOrchestrator(t, tools).ExecutePattern(context.Background(), waitWalk("no-wait", nil))
	require.NoError(t, err, "the walk without a wait ends")
	heard := tools.heard("after")
	require.Len(t, heard, 1, "AFTER ran once")
	return heard[0]
}

// throughBytes is ckpt as a host that keeps it would hand it back: written
// to bytes and read again.
func throughBytes(t *testing.T, ckpt *loomv1.WorkflowCheckpoint) *loomv1.WorkflowCheckpoint {
	t.Helper()
	raw, err := proto.Marshal(ckpt)
	require.NoError(t, err, "the checkpoint is written to bytes")
	out := &loomv1.WorkflowCheckpoint{}
	require.NoError(t, proto.Unmarshal(raw, out), "the checkpoint is read from bytes")
	return out
}

// parkedAt runs pattern on orch and returns the checkpoint it parks with.
func parkedAt(t *testing.T, orch *Orchestrator, pattern *loomv1.WorkflowPattern) *loomv1.WorkflowCheckpoint {
	t.Helper()
	_, err := orch.ExecutePattern(context.Background(), pattern)
	var parked *WorkflowSuspended
	require.ErrorAs(t, err, &parked, "the run parks")
	return parked.Checkpoint
}

// The three decisions a resume of a park at a wait is given in these tests.
var (
	waitApprove = &loomv1.GateDecision{Action: loomv1.GateAction_GATE_ACTION_APPROVE}
	waitReject  = &loomv1.GateDecision{Action: loomv1.GateAction_GATE_ACTION_REJECT, Feedback: "not now"}
	waitRevise  = &loomv1.GateDecision{Action: loomv1.GateAction_GATE_ACTION_REVISE, Feedback: "wait longer"}
)

// The message that the step before a wait hands on is what the tests of the
// data rule compare with, so it must be one that a careless state would
// change: read as a reply, it would lose its last line.
func TestTheMessageBeforeAWaitWouldBeCutAsAReply(t *testing.T) {
	t.Parallel()
	handed := handedWithoutAWait(t, beforeSays)
	assert.Equal(t, "the order is packed\nit weighs 2 kg", handed, "the words of the step before, without its signal object")
	assert.NotEqual(t, handed, handoff(handed, ""), "read as a reply, the message is changed")
}

// dataBeforeAWait is waitWalk whose BEFORE routes on its status: its output
// is data, and the whole of it is the message COOL_DOWN is entered with.
func dataBeforeAWait(id string, w *loomv1.WaitState) *loomv1.WorkflowPattern {
	p := waitWalk(id, w)
	before := p.GetStateMachine().GetStates()["BEFORE"]
	before.GetTool().RouteOn = loomv1.ToolRouteOn_TOOL_ROUTE_ON_STATUS
	before.Route = map[string]*loomv1.Transition{okRoute: to("COOL_DOWN")}
	return p
}

// A wait hands on a message that looks like a reply as it is, in each of the
// three ways through the state: it does not route on the signal in it, sets
// no variable from its `vars`, and starts no list from it. The message is
// data that ends with a signal object.
func TestAWaitHandsOnAMessageThatLooksLikeAReply(t *testing.T) {
	t.Parallel()
	check := func(t *testing.T, result *loomv1.WorkflowResult, tools *routeTools) {
		t.Helper()
		assert.Equal(t, "DONE", result.GetMetadata()["terminal_state"], "the wait took its route done, and not the signal in the message")
		assert.Equal(t, []string{rowsThatLookLikeAReply}, tools.heard("after"), "AFTER is given the message the wait was entered with, whole")
		assert.NotContains(t, result.GetMetadata()["vars"], "smuggled", "the message set no run variable")
		assert.NotContains(t, result.GetMetadata()["vars"], "__list", "the message started no list")
	}

	t.Run(waitAlreadyDue, func(t *testing.T) {
		t.Parallel()
		tools := waitTools(rowsThatLookLikeAReply)
		result, err := routeOrchestrator(t, tools).ExecutePattern(context.Background(), dataBeforeAWait("data-due", &loomv1.WaitState{Until: aPastTime}))
		require.NoError(t, err, "the run does not park")
		check(t, result, tools)
	})

	t.Run(waitParked, func(t *testing.T) {
		t.Parallel()
		pattern := dataBeforeAWait("data-park", &loomv1.WaitState{Seconds: 3600})
		ckpt := parkedAt(t, routeOrchestrator(t, waitTools(rowsThatLookLikeAReply)), pattern)
		require.Equal(t, loomv1.SuspendReason_SUSPEND_REASON_TIMER, ckpt.GetSuspendReason(), "precondition: the run parked at the wait")
		tools := waitTools(rowsThatLookLikeAReply)
		result, err := routeOrchestrator(t, tools).ResumeWorkflow(context.Background(), pattern, throughBytes(t, ckpt), waitApprove)
		require.NoError(t, err, "the resumed run ends")
		assert.Empty(t, tools.calls["before"], "the step before the wait does not run again")
		check(t, result, tools)
	})

	t.Run(waitInProcess, func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			tools := waitTools(rowsThatLookLikeAReply)
			orch := NewOrchestrator(Config{PatternPolicy: PatternPolicy{Operator: true}, Logger: zaptest.NewLogger(t),
				Tracer: observability.NewNoOpTracer(), ToolExecutor: tools, WaitInProcess: true})
			start := time.Now()
			result, err := orch.ExecutePattern(context.Background(), dataBeforeAWait("data-sleep", &loomv1.WaitState{Seconds: 3600}))
			require.NoError(t, err, "the run does not park")
			assert.Equal(t, time.Hour, time.Since(start), "the walk slept for the length of the wait")
			check(t, result, tools)
		})
	})
}

// The edge of a wait state is an edge like any other: its hook is called
// with the word `done` and with the message the wait state was entered
// with. A terminal state with no body that follows a wait ends the run with
// that message as the run's output.
func TestTheEdgeOfAWaitAndATerminalAfterIt(t *testing.T) {
	t.Parallel()
	want := handedWithoutAWait(t, beforeSays)
	tools := waitTools(beforeSays)
	p := wrap(&loomv1.StateMachinePattern{EntryState: "BEFORE", States: map[string]*loomv1.WorkflowState{
		"BEFORE": {Body: actionState("before"), Route: map[string]*loomv1.Transition{"ready": to("COOL_DOWN")}},
		"COOL_DOWN": {Body: &loomv1.WorkflowState_Wait{Wait: &loomv1.WaitState{Until: aPastTime}},
			Route: map[string]*loomv1.Transition{waitDoneRoute: {
				Target: &loomv1.Transition_NextState{NextState: "DONE"}, Hook: &loomv1.ToolState{Tool: "note"}}}},
		"DONE": {Terminal: true},
	}})
	p.WorkflowId = "edge"
	result, err := routeOrchestrator(t, tools).ExecutePattern(context.Background(), p)
	require.NoError(t, err, "the run ends")
	require.Len(t, tools.calls["note"], 1, "the hook of the wait's edge ran once")
	assert.Equal(t, waitDoneRoute, tools.calls["note"][0][ParamSignal], "the hook is given the word of the edge")
	assert.Equal(t, want, tools.calls["note"][0][ParamMessage], "the hook is given the message the wait was entered with")
	assert.Equal(t, "COOL_DOWN", tools.calls["note"][0][ParamState], "the hook is given the state the edge leaves")
	assert.Equal(t, want, result.GetMergedOutput(), "the run's output is the message the wait handed on")
}

// A wait whose time has passed ends at once: the run does not park, the
// state after the wait is given the message the wait state was entered
// with, and the wait is one move that costs nothing.
func TestAWaitThatIsAlreadyDueGoesOnAtOnce(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		wait   *loomv1.WaitState
		before string
	}{
		{name: "until, in the past", wait: &loomv1.WaitState{Until: aPastTime}, before: beforeSays},
		{name: "from_var that holds a time in the past", wait: &loomv1.WaitState{FromVar: "delay"},
			before: strings.Replace(beforeSays, `"3600"`, `"`+aPastTime+`"`, 1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			want := handedWithoutAWait(t, tc.before)
			tools := waitTools(tc.before)
			result, err := routeOrchestrator(t, tools).ExecutePattern(context.Background(), waitWalk("due", tc.wait))
			require.NoError(t, err, "the run does not park")
			assert.Equal(t, "DONE", result.GetMetadata()["terminal_state"], "the run ends at its terminal")
			assert.Equal(t, []string{want}, tools.heard("after"), "AFTER is given the message the wait was entered with, unchanged")

			wait := resultOf(t, result.GetAgentResults(), "COOL_DOWN")
			assert.Equal(t, waitAlreadyDue, wait.GetMetadata()[waitModeKey], "the way through the state")
			assert.Equal(t, aPastTime, wait.GetMetadata()[waitUntilKey], "the time the wait ends")
			assert.Equal(t, waitDoneRoute, wait.GetMetadata()[reservedRouteKey], "the engine gave the word")
			assert.Equal(t, waitDoneRoute, wait.GetMetadata()["signal"], "the word the state ended with")
			assert.Equal(t, want, wait.GetOutput(), "the state's output is the message it was entered with")
			assert.Equal(t, "3", result.GetMetadata()["transitions"], "the wait is one move: BEFORE, COOL_DOWN, AFTER")
			assert.Zero(t, result.GetCost().GetTotalCostUsd(), "a wait costs nothing")
			assert.Zero(t, result.GetCost().GetLlmCalls(), "a wait makes no model call")
		})
	}
}

// A wait whose time has not come parks the run when the host does not wait
// in the process: SUSPEND_REASON_TIMER, the time in resume_at_ms, the state
// path at the wait state, and a text that says until when. The step after
// the wait does not run. TimerParkOf tells a host whether the park is due.
func TestAWaitParksTheRunUntilItsTime(t *testing.T) {
	t.Parallel()
	future, err := time.Parse(time.RFC3339, aFutureTime)
	require.NoError(t, err, "the test's time parses")
	for _, tc := range []struct {
		name   string
		wait   *loomv1.WaitState
		before string
		// until is the time the wait ends, when it is a point in time;
		// seconds is its length, when it is one.
		until   time.Time
		seconds int64
	}{
		{name: "seconds", wait: &loomv1.WaitState{Seconds: 172800}, before: beforeSays, seconds: 172800},
		{name: "until", wait: &loomv1.WaitState{Until: aFutureTime}, before: beforeSays, until: future},
		{name: "from_var that holds seconds", wait: &loomv1.WaitState{FromVar: "delay"}, before: beforeSays, seconds: 3600},
		{name: "from_var that holds seconds as a float", wait: &loomv1.WaitState{FromVar: "delay"},
			before: strings.Replace(beforeSays, `"3600"`, `2592000`, 1), seconds: 2592000},
		{name: "from_var that holds a time", wait: &loomv1.WaitState{FromVar: "delay"},
			before: strings.Replace(beforeSays, `"3600"`, `" `+aFutureTime+` "`, 1), until: future},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tools := waitTools(tc.before)
			start := time.Now()
			ckpt := parkedAt(t, routeOrchestrator(t, tools), waitWalk("park", tc.wait))
			end := time.Now()

			assert.Equal(t, loomv1.SuspendReason_SUSPEND_REASON_TIMER, ckpt.GetSuspendReason(), "the reason of the park")
			assert.Equal(t, []string{"COOL_DOWN"}, ckpt.GetStatePath(), "the run stands at the wait state")
			assert.Empty(t, tools.calls["after"], "the step after the wait does not run")
			assert.Nil(t, ckpt.GetPendingGate(), "a wait asks no person")
			assert.Empty(t, ckpt.GetError(), "a wait is not an error")

			resumeAt := time.UnixMilli(ckpt.GetResumeAtMs())
			if tc.seconds > 0 {
				length := time.Duration(tc.seconds) * time.Second
				assert.False(t, resumeAt.Before(start.Add(length).Truncate(time.Millisecond)), "resume_at_ms is not before the entry plus the length")
				assert.False(t, resumeAt.After(end.Add(length).Add(time.Millisecond)), "resume_at_ms is not after the park plus the length")
			} else {
				// A quarter of a second is whole milliseconds.
				assert.Equal(t, tc.until.UnixMilli(), ckpt.GetResumeAtMs(), "resume_at_ms is the time the definition or the variable names")
			}

			want := fmt.Sprintf("workflow waiting at [COOL_DOWN] until %s (a timer wait)", WaitTimeText(resumeAt))
			assert.Equal(t, want, (&WorkflowSuspended{Checkpoint: ckpt}).Error(), "the park's text says until when it waits")

			park, ok := TimerParkOf(ckpt)
			require.True(t, ok, "the checkpoint waits for a time")
			assert.Equal(t, []string{"COOL_DOWN"}, park.Path, "where it waits")
			assert.True(t, resumeAt.Equal(park.ResumeAt), "until when it waits")
			assert.False(t, park.Due(end), "the wait is not over now")
			assert.False(t, park.Due(park.ResumeAt.Add(-time.Millisecond)), "the wait is not over a millisecond before its time")
			assert.True(t, park.Due(park.ResumeAt), "the wait is over at its time")
			assert.True(t, park.Due(park.ResumeAt.Add(time.Hour)), "the wait is over after its time")

			wait := resultOf(t, ckpt.GetAllResults(), "COOL_DOWN")
			assert.Equal(t, waitParked, wait.GetMetadata()[waitModeKey], "the way through the state")
			assert.Equal(t, WaitTimeText(resumeAt), wait.GetMetadata()[waitUntilKey], "the time on the result is the time of the park")
		})
	}
}

// resume_at_ms is never before the time the wait ends: a fraction of a
// millisecond is rounded up.
func TestResumeAtMillisRoundsUp(t *testing.T) {
	t.Parallel()
	whole := time.Date(2027, 1, 31, 9, 0, 0, 250_000_000, time.UTC)
	for _, tc := range []struct {
		name  string
		until time.Time
		want  int64
	}{
		{name: "whole milliseconds", until: whole, want: whole.UnixMilli()},
		{name: "one nanosecond more", until: whole.Add(time.Nanosecond), want: whole.UnixMilli() + 1},
		{name: "one nanosecond less", until: whole.Add(-time.Nanosecond), want: whole.UnixMilli()},
		{name: "before 1970", until: time.Date(1969, 12, 31, 23, 59, 59, 999_999_999, time.UTC), want: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := resumeAtMillis(tc.until)
			assert.Equal(t, tc.want, got, "the time in milliseconds")
			assert.False(t, time.UnixMilli(got).Before(tc.until), "the time in the checkpoint is not before the time the wait ends")
		})
	}
}

// A park at a wait is resumed in another process: a new orchestrator, which
// holds nothing of the first run, takes the checkpoint's bytes. APPROVE goes
// on along `done`, also before the time; REJECT ends the run; REVISE is
// refused and leaves the checkpoint as it was, so that it can be approved
// after.
func TestAParkAtAWaitIsResumed(t *testing.T) {
	t.Parallel()
	want := handedWithoutAWait(t, beforeSays)
	parked := func(t *testing.T) *loomv1.WorkflowCheckpoint {
		t.Helper()
		ckpt := parkedAt(t, routeOrchestrator(t, waitTools(beforeSays)), waitWalk("resume", &loomv1.WaitState{Seconds: 172800}))
		require.Equal(t, loomv1.SuspendReason_SUSPEND_REASON_TIMER, ckpt.GetSuspendReason(), "precondition: the run parked at the wait")
		return throughBytes(t, ckpt)
	}
	pattern := func() *loomv1.WorkflowPattern { return waitWalk("resume", &loomv1.WaitState{Seconds: 172800}) }

	t.Run("approve goes on along done, before the time", func(t *testing.T) {
		t.Parallel()
		ckpt := parked(t)
		require.True(t, time.Now().Before(time.UnixMilli(ckpt.GetResumeAtMs())), "precondition: the time has not come")
		tools := waitTools(beforeSays)
		result, err := routeOrchestrator(t, tools).ResumeWorkflow(context.Background(), pattern(), ckpt, waitApprove)
		require.NoError(t, err, "the resumed run ends")
		assert.Equal(t, "DONE", result.GetMetadata()["terminal_state"], "the run ends at its terminal")
		assert.Empty(t, tools.calls["before"], "the step before the wait does not run again")
		assert.Equal(t, []string{want}, tools.heard("after"), "AFTER is given the message the wait was entered with, unchanged")
		assert.Equal(t, "3", result.GetMetadata()["transitions"], "the resumed run counts the moves of the whole walk")
		assert.Zero(t, result.GetCost().GetTotalCostUsd(), "a wait costs nothing")

		waits := 0
		for _, r := range result.GetAgentResults() {
			if r.GetMetadata()["state"] == "COOL_DOWN" {
				waits++
			}
		}
		assert.Equal(t, 1, waits, "the wait is on the record once: its body does not run again")
	})

	t.Run("approve does not read the message the host hands the resume", func(t *testing.T) {
		t.Parallel()
		tools := waitTools(beforeSays)
		ctx := WithInitialMessage(context.Background(), "words of the host")
		_, err := routeOrchestrator(t, tools).ResumeWorkflow(ctx, pattern(), parked(t), waitApprove)
		require.NoError(t, err, "the resumed run ends")
		assert.Equal(t, []string{want}, tools.heard("after"), "AFTER is given the message the wait was entered with, not the host's")
	})

	t.Run("reject ends the run", func(t *testing.T) {
		t.Parallel()
		tools := waitTools(beforeSays)
		_, err := routeOrchestrator(t, tools).ResumeWorkflow(context.Background(), pattern(), parked(t), waitReject)
		var rejected *GateRejected
		require.ErrorAs(t, err, &rejected, "REJECT ends the run with the rejection error")
		assert.Equal(t, "workflow rejected by human at state COOL_DOWN, where it parked on a timer wait: not now", err.Error(), "what was rejected")
		assert.Equal(t, loomv1.SuspendReason_SUSPEND_REASON_TIMER, rejected.Reason, "the reason of the park that was rejected")
		assert.Empty(t, tools.calls, "nothing runs")
	})

	t.Run("revise is refused and the checkpoint stays usable", func(t *testing.T) {
		t.Parallel()
		ckpt := parked(t)
		before, ok := proto.Clone(ckpt).(*loomv1.WorkflowCheckpoint)
		require.True(t, ok, "the checkpoint is copied")
		tools := waitTools(beforeSays)
		orch := routeOrchestrator(t, tools)

		_, err := orch.ResumeWorkflow(context.Background(), pattern(), ckpt, waitRevise)
		require.ErrorIs(t, err, ErrWaitDecision, "REVISE is refused with the reason")
		assert.Equal(t, `resume: state "COOL_DOWN" waits for a time: a timer wait takes approve or reject; REVISE does not apply to it`, err.Error(), "the refusal")
		var again *WorkflowSuspended
		assert.NotErrorAs(t, err, &again, "the refusal is not a new park")
		assert.Empty(t, tools.calls, "nothing runs")
		assert.True(t, proto.Equal(before, ckpt), "the checkpoint is not changed")

		_, err = orch.ResumeWorkflow(context.Background(), pattern(), ckpt, &loomv1.GateDecision{Action: loomv1.GateAction_GATE_ACTION_REVISE})
		require.ErrorIs(t, err, ErrWaitDecision, "REVISE with no feedback is refused for the same reason")

		result, err := orch.ResumeWorkflow(context.Background(), pattern(), ckpt, waitApprove)
		require.NoError(t, err, "the same checkpoint is approved after the refusal")
		assert.Equal(t, "DONE", result.GetMetadata()["terminal_state"], "the run ends at its terminal")
		assert.Equal(t, []string{want}, tools.heard("after"), "AFTER is given the message the wait was entered with")
	})

	t.Run("a checkpoint with no result of the wait goes on from the words it kept", func(t *testing.T) {
		t.Parallel()
		ckpt := parked(t)
		require.Equal(t, "COOL_DOWN", ckpt.GetAllResults()[len(ckpt.GetAllResults())-1].GetMetadata()["state"], "precondition: the last result is the wait's")
		ckpt.AllResults = ckpt.AllResults[:len(ckpt.AllResults)-1]
		ckpt.StageSnapshots = ckpt.StageSnapshots[:len(ckpt.StageSnapshots)-1]
		tools := waitTools(beforeSays)
		result, err := routeOrchestrator(t, tools).ResumeWorkflow(context.Background(), pattern(), ckpt, waitApprove)
		require.NoError(t, err, "the resumed run ends")
		assert.Equal(t, []string{want}, tools.heard("after"), "AFTER is given the message the park kept for the wait state")
		assert.Equal(t, "3", result.GetMetadata()["transitions"], "the moves are counted as on a checkpoint that has the result")
		assert.Equal(t, waitParked, resultOf(t, result.GetAgentResults(), "COOL_DOWN").GetMetadata()[waitModeKey], "the wait is put on the record")
	})
}

// A wait whose time the engine cannot work out is a step that could not
// run, as a tool state is when its args cannot be resolved: the run parks
// with SUSPEND_REASON_ERROR and the error, the process goes on, and the
// error names the variable and not its value.
func TestAWaitTheEngineCannotWorkOutIsAStepThatCouldNotRun(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		// held is what the variable `delay` holds, as the JSON value of the
		// step before; "" leaves the variable out.
		held string
		want string
	}{
		{name: "no such variable", held: "",
			want: `state "COOL_DOWN" wait: from_var: the run has no variable "delay"`},
		{name: "words", held: `"in a while, s3cret"`,
			want: `state "COOL_DOWN" wait: from_var: the variable "delay" holds neither a whole number of seconds nor a time in RFC 3339`},
		{name: "empty", held: `""`,
			want: `state "COOL_DOWN" wait: from_var: the variable "delay" holds neither a whole number of seconds nor a time in RFC 3339`},
		{name: "a date alone", held: `"2027-01-31"`,
			want: `state "COOL_DOWN" wait: from_var: the variable "delay" holds neither a whole number of seconds nor a time in RFC 3339`},
		{name: "a time with no zone", held: `"2027-01-31T09:00:00"`,
			want: `state "COOL_DOWN" wait: from_var: the variable "delay" holds neither a whole number of seconds nor a time in RFC 3339`},
		{name: "zero", held: `"0"`,
			want: `state "COOL_DOWN" wait: from_var: the variable "delay" holds a number of seconds that is not from 1 to 315360000 (MaxWaitSeconds)`},
		{name: "a negative number", held: `-30`,
			want: `state "COOL_DOWN" wait: from_var: the variable "delay" holds a number of seconds that is not from 1 to 315360000 (MaxWaitSeconds)`},
		{name: "one more than the bound", held: `315360001`,
			want: `state "COOL_DOWN" wait: from_var: the variable "delay" holds a number of seconds that is not from 1 to 315360000 (MaxWaitSeconds)`},
		{name: "a number too large for a float", held: `"1e999"`,
			want: `state "COOL_DOWN" wait: from_var: the variable "delay" holds a number of seconds that is not from 1 to 315360000 (MaxWaitSeconds)`},
		{name: "a fraction", held: `1.5`,
			want: `state "COOL_DOWN" wait: from_var: the variable "delay" holds a number of seconds with a fraction; a wait takes whole seconds`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			before := `packed` + "\n" + `{"signal": "ready"}`
			if tc.held != "" {
				before = `packed` + "\n" + `{"signal": "ready", "vars": {"delay": ` + tc.held + `}}`
			}
			tracer := observability.NewMockTracer()
			tools := waitTools(before)
			orch := NewOrchestrator(Config{PatternPolicy: PatternPolicy{Operator: true}, Logger: zaptest.NewLogger(t), Tracer: tracer, ToolExecutor: tools})
			ckpt := parkedAt(t, orch, waitWalk("unresolved", &loomv1.WaitState{FromVar: "delay"}))

			assert.Equal(t, loomv1.SuspendReason_SUSPEND_REASON_ERROR, ckpt.GetSuspendReason(), "the park is a step that could not run")
			assert.Equal(t, []string{"COOL_DOWN"}, ckpt.GetStatePath(), "the run stands at the wait state")
			assert.Equal(t, tc.want, ckpt.GetError(), "the error names the field and the variable")
			assert.NotContains(t, ckpt.GetError(), "s3cret", "the error does not show the variable's value")
			assert.Zero(t, ckpt.GetResumeAtMs(), "a park that is not a wait has no resume_at_ms")
			assert.Empty(t, tools.calls["after"], "the step after the wait does not run")
			_, timer := TimerParkOf(ckpt)
			assert.False(t, timer, "the park is not a wait for a time")

			spans := tracer.GetSpansByName("state_machine.state.COOL_DOWN")
			require.Len(t, spans, 1, "one span of the state")
			assert.Equal(t, refusalWait, spans[0].Attributes["state.refusal"], "the state's span says why the state stopped")
			assert.Equal(t, observability.StatusError, spans[0].Status.Code, "the state's span has the error")
			assert.Equal(t, tc.want, spans[0].Status.Message, "the error on the state's span")
			assert.NotContains(t, spans[0].Attributes, "state.wait_mode", "a wait the engine could not work out took no way through the state")
		})
	}
}

// A park on a wait the engine could not work out is taken up as any step
// that could not run is: APPROVE enters the state again, and a variable that
// holds a time by then lets the wait go on.
func TestAWaitThatCouldNotRunIsEnteredAgainOnApprove(t *testing.T) {
	t.Parallel()
	tools := waitTools("packed\n" + `{"signal": "ready"}`)
	orch := routeOrchestrator(t, tools)
	pattern := waitWalk("fixed", &loomv1.WaitState{FromVar: "delay"})
	ckpt := parkedAt(t, orch, pattern)
	require.Equal(t, loomv1.SuspendReason_SUSPEND_REASON_ERROR, ckpt.GetSuspendReason(), "precondition: the wait could not run")

	ckpt.Vars["delay"] = aPastTime
	result, err := orch.ResumeWorkflow(context.Background(), pattern, throughBytes(t, ckpt), waitApprove)
	require.NoError(t, err, "the wait is entered again and its time has passed")
	assert.Equal(t, "DONE", result.GetMetadata()["terminal_state"], "the run ends at its terminal")
	assert.Equal(t, []string{"packed"}, tools.heard("after"), "AFTER is given the message the wait was entered with")
}

// In a machine with a manager, a wait the engine cannot work out is the
// step's escalation, as a tool state's failure is: the manager is told
// where it came from and what stopped it, and may send the walk back.
func TestAWaitThatCouldNotRunGoesToTheManager(t *testing.T) {
	t.Parallel()
	model := &byStep{says: map[string][]string{"MANAGE": {"set the delay first\n" + `{"signal":"set"}`}}}
	sets := 0
	tools := newRouteTools(map[string]toolFunc{"set": func(context.Context, map[string]interface{}) (*shuttle.Result, error) {
		sets++
		if sets == 1 {
			return &shuttle.Result{Success: true, Data: "nothing set\n" + `{"signal":"ready"}`}, nil
		}
		return &shuttle.Result{Success: true, Data: "set\n" + `{"signal":"ready","vars":{"delay":"` + aPastTime + `"}}`}, nil
	}})
	orch := routeOrchestrator(t, tools)
	orch.RegisterAgent("boss", machineAgent(t, "boss", machineStore(t), model))
	p := wrap(&loomv1.StateMachinePattern{EntryState: "SET", LogicSeat: "MANAGE", States: map[string]*loomv1.WorkflowState{
		"SET": {Body: actionState("set"), Route: map[string]*loomv1.Transition{"ready": to("PAUSE")}},
		"PAUSE": {Body: &loomv1.WorkflowState_Wait{Wait: &loomv1.WaitState{FromVar: "delay"}},
			Route: map[string]*loomv1.Transition{waitDoneRoute: to("FIN")}},
		"MANAGE": {Body: &loomv1.WorkflowState_Agent{Agent: &loomv1.AgentState{AgentId: "boss", Instructions: "settle it"}}},
		"FIN":    {Terminal: true},
	}})
	p.WorkflowId = "managed-wait"

	result, err := orch.ExecutePattern(context.Background(), p)
	require.NoError(t, err, "the manager hears the wait and the run ends")
	assert.Equal(t, "FIN", result.GetMetadata()["terminal_state"], "where the run ends")
	assert.Equal(t, 2, sets, "the manager's word ran SET again")
	told := model.told("MANAGE")
	require.Len(t, told, 1, "the manager was asked once")
	assert.Contains(t, told[0], "From: PAUSE", "the manager is told where the escalation came from")
	assert.Contains(t, told[0], "PAUSE could not run", "the manager is told that the step could not run")
	assert.Contains(t, told[0], `the run has no variable "delay"`, "the manager is told what stopped the wait")
	assert.Contains(t, told[0], "`pause` → PAUSE: a fixed step the loop runs itself; sent back, it runs again", "the manager's step map names the wait step")
}

// A wait counts as a tool state in its place counts: one move, no cost, no
// revision of a gate, and one entry of a loop. A loop that goes through a
// wait reaches its transition bound at the same move as the same loop
// through a tool state.
func TestAWaitCountsAsAToolStateDoes(t *testing.T) {
	t.Parallel()
	loop := func(pause *loomv1.WorkflowState) *loomv1.WorkflowPattern {
		p := wrap(&loomv1.StateMachinePattern{EntryState: "WORK", MaxTransitions: 3, LoopbackStates: []string{"WORK"},
			States: map[string]*loomv1.WorkflowState{
				"WORK":  {Body: actionState("work"), Route: map[string]*loomv1.Transition{"again": to("PAUSE"), "finished": to("DONE")}},
				"PAUSE": pause,
				"DONE":  {Terminal: true},
			}})
		p.WorkflowId = "loop"
		return p
	}
	run := func(t *testing.T, pause *loomv1.WorkflowState) (*loomv1.WorkflowCheckpoint, *routeTools) {
		t.Helper()
		tools := newRouteTools(map[string]toolFunc{"work": says("more to do\nagain"), "pause": says("rested\ndone")})
		return parkedAt(t, routeOrchestrator(t, tools), loop(pause)), tools
	}
	withTool, toolCalls := run(t, &loomv1.WorkflowState{Body: actionState("pause"), Route: map[string]*loomv1.Transition{"done": to("WORK")}})
	withWait, waitCalls := run(t, &loomv1.WorkflowState{Body: &loomv1.WorkflowState_Wait{Wait: &loomv1.WaitState{Until: aPastTime}},
		Route: map[string]*loomv1.Transition{waitDoneRoute: to("WORK")}})

	require.Equal(t, loomv1.SuspendReason_SUSPEND_REASON_MAX_TRANSITIONS, withTool.GetSuspendReason(), "precondition: the loop through a tool state reaches its bound")
	assert.Equal(t, withTool.GetSuspendReason(), withWait.GetSuspendReason(), "the loop through a wait reaches the bound too")
	assert.Equal(t, withTool.GetStatePath(), withWait.GetStatePath(), "at the same state")
	assert.Len(t, waitCalls.calls["work"], len(toolCalls.calls["work"]), "after the same number of entries of the loop")
	assert.Len(t, withWait.GetStageSnapshots(), len(withTool.GetStageSnapshots()), "and the same number of visits on the record")
	assert.Empty(t, withWait.GetGateRevisionCounts(), "a wait counts no revision of a gate")
	var spent float64
	for _, r := range withWait.GetAllResults() {
		spent += r.GetCost().GetCostUsd()
	}
	assert.Zero(t, spent, "a wait costs nothing")
}

// The state's span carries the time the wait ends and the way through the
// state, for each of the three ways.
func TestAWaitIsOnTheStatesSpan(t *testing.T) {
	t.Parallel()
	spanOf := func(t *testing.T, tracer *observability.MockTracer) *observability.Span {
		t.Helper()
		spans := tracer.GetSpansByName("state_machine.state.COOL_DOWN")
		require.Len(t, spans, 1, "one span of the state")
		return spans[0]
	}
	keysOf := func(span *observability.Span) []string {
		keys := make([]string, 0, len(span.Attributes))
		for key := range span.Attributes {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		return keys
	}
	waitKeys := []string{"state.body", "state.name", "state.transition", "state.wait_mode", "state.wait_until"}

	t.Run(waitAlreadyDue, func(t *testing.T) {
		t.Parallel()
		tracer := observability.NewMockTracer()
		orch := NewOrchestrator(Config{PatternPolicy: PatternPolicy{Operator: true}, Logger: zaptest.NewLogger(t), Tracer: tracer, ToolExecutor: waitTools(beforeSays)})
		_, err := orch.ExecutePattern(context.Background(), waitWalk("span-due", &loomv1.WaitState{Until: aPastTime}))
		require.NoError(t, err, "the run ends")
		span := spanOf(t, tracer)
		assert.Equal(t, stateBodyWait, span.Attributes["state.body"], "the kind of the state")
		assert.Equal(t, waitAlreadyDue, span.Attributes["state.wait_mode"], "the way through the state")
		assert.Equal(t, aPastTime, span.Attributes["state.wait_until"], "the time the wait ends")
		assert.Equal(t, waitKeys, keysOf(span), "the span has these attributes and no other")
	})

	t.Run(waitParked, func(t *testing.T) {
		t.Parallel()
		tracer := observability.NewMockTracer()
		orch := NewOrchestrator(Config{PatternPolicy: PatternPolicy{Operator: true}, Logger: zaptest.NewLogger(t), Tracer: tracer, ToolExecutor: waitTools(beforeSays)})
		ckpt := parkedAt(t, orch, waitWalk("span-park", &loomv1.WaitState{Until: aFutureTime}))
		span := spanOf(t, tracer)
		assert.Equal(t, stateBodyWait, span.Attributes["state.body"], "the kind of the state")
		assert.Equal(t, waitParked, span.Attributes["state.wait_mode"], "the way through the state")
		assert.Equal(t, aFutureTime, span.Attributes["state.wait_until"], "the time the wait ends")
		assert.Equal(t, WaitTimeText(time.UnixMilli(ckpt.GetResumeAtMs())), span.Attributes["state.wait_until"], "the span and the checkpoint give the same time")
		assert.Equal(t, observability.StatusUnset, span.Status.Code, "a park is not a failure of the state")
		assert.Equal(t, waitKeys, keysOf(span), "the span has these attributes and no other")
	})

	t.Run(waitInProcess, func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			tracer := observability.NewMockTracer()
			orch := NewOrchestrator(Config{PatternPolicy: PatternPolicy{Operator: true}, Logger: zaptest.NewLogger(t), Tracer: tracer,
				ToolExecutor: waitTools(beforeSays), WaitInProcess: true})
			entered := time.Now()
			_, err := orch.ExecutePattern(context.Background(), waitWalk("span-sleep", &loomv1.WaitState{Seconds: 3600}))
			require.NoError(t, err, "the run ends")
			span := spanOf(t, tracer)
			assert.Equal(t, stateBodyWait, span.Attributes["state.body"], "the kind of the state")
			assert.Equal(t, waitInProcess, span.Attributes["state.wait_mode"], "the way through the state")
			assert.Equal(t, WaitTimeText(entered.Add(time.Hour)), span.Attributes["state.wait_until"], "the time the wait ends, on the test's clock")
			assert.Equal(t, waitKeys, keysOf(span), "the span has these attributes and no other: none is measured during the sleep")
		})
	})
}

// A host that waits in the process (Config.WaitInProcess) sleeps in the
// wait state until its time and goes on: the run does not park, the state
// after the wait is given the message the wait was entered with, and the
// sleep is as long as the wait. The clock is the test's (testing/synctest),
// so the test does not sleep.
func TestAHostThatWaitsInTheProcessSleepsThroughAWait(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		// wait builds the wait state from the time the test starts at.
		wait   func(start time.Time) *loomv1.WaitState
		before string
		want   time.Duration
	}{
		{name: "seconds", wait: func(time.Time) *loomv1.WaitState { return &loomv1.WaitState{Seconds: 172800} }, before: beforeSays, want: 48 * time.Hour},
		{name: "until", wait: func(start time.Time) *loomv1.WaitState {
			return &loomv1.WaitState{Until: start.Add(90 * time.Minute).UTC().Format(time.RFC3339)}
		}, before: beforeSays, want: 90 * time.Minute},
		{name: "from_var that holds seconds", wait: func(time.Time) *loomv1.WaitState { return &loomv1.WaitState{FromVar: "delay"} }, before: beforeSays, want: time.Hour},
		{name: "the longest wait", wait: func(time.Time) *loomv1.WaitState { return &loomv1.WaitState{Seconds: MaxWaitSeconds} }, before: beforeSays,
			want: time.Duration(MaxWaitSeconds) * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				want := handedWithoutAWait(t, tc.before)
				tools := waitTools(tc.before)
				orch := NewOrchestrator(Config{PatternPolicy: PatternPolicy{Operator: true}, Logger: zaptest.NewLogger(t),
					Tracer: observability.NewNoOpTracer(), ToolExecutor: tools, WaitInProcess: true})
				start := time.Now()
				result, err := orch.ExecutePattern(context.Background(), waitWalk("sleep", tc.wait(start)))
				require.NoError(t, err, "the run does not park")
				assert.Equal(t, tc.want, time.Since(start), "the walk slept for the length of the wait, on the test's clock")
				assert.Equal(t, "DONE", result.GetMetadata()["terminal_state"], "the run ends at its terminal")
				assert.Equal(t, []string{want}, tools.heard("after"), "AFTER is given the message the wait was entered with, unchanged")
				wait := resultOf(t, result.GetAgentResults(), "COOL_DOWN")
				assert.Equal(t, waitInProcess, wait.GetMetadata()[waitModeKey], "the way through the state")
				assert.Equal(t, tc.want.Milliseconds(), wait.GetDurationMs(), "the result says how long the state took")
				assert.Equal(t, "3", result.GetMetadata()["transitions"], "the wait is one move")
				assert.Zero(t, result.GetCost().GetTotalCostUsd(), "a wait costs nothing")
			})
		})
	}
}

// A context that ends during a sleep in the process ends the run with the
// context's error, as it ends any state: the run does not park, and the
// step after the wait does not run. The context here has no deadline: a
// wait that ends after a deadline is not slept into at all
// (TestAWaitThatEndsAfterTheDeadlineParksAlsoWhenTheHostWaits).
func TestAContextThatEndsDuringAWaitEndsTheRun(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		// stop makes the context of the run from the test's context, and
		// returns the error the run must end with.
		stop func(ctx context.Context) (context.Context, context.CancelFunc, error)
		// after is how long the run lasts on the test's clock.
		after time.Duration
	}{
		{name: "a cancel", after: 25 * time.Minute, stop: func(ctx context.Context) (context.Context, context.CancelFunc, error) {
			ctx, cancel := context.WithCancel(ctx)
			go func() {
				time.Sleep(25 * time.Minute)
				cancel()
			}()
			return ctx, cancel, context.Canceled
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				tracer := observability.NewMockTracer()
				tools := waitTools(beforeSays)
				orch := NewOrchestrator(Config{PatternPolicy: PatternPolicy{Operator: true}, Logger: zaptest.NewLogger(t),
					Tracer: tracer, ToolExecutor: tools, WaitInProcess: true})
				ctx, cancel, want := tc.stop(t.Context())
				defer cancel()
				start := time.Now()
				_, err := orch.ExecutePattern(ctx, waitWalk("stopped", &loomv1.WaitState{Seconds: 3600}))
				require.ErrorIs(t, err, want, "the run ends with the context's error")
				var parked *WorkflowSuspended
				assert.NotErrorAs(t, err, &parked, "the run does not park")
				assert.Equal(t, tc.after, time.Since(start), "the run ended when the context did, and not at the end of the wait")
				assert.Empty(t, tools.calls["after"], "the step after the wait does not run")
				assert.ErrorContains(t, err, `state "COOL_DOWN" wait: the run was stopped before `+WaitTimeText(start.Add(time.Hour)), "the error says which wait was cut")

				spans := tracer.GetSpansByName("state_machine.state.COOL_DOWN")
				require.Len(t, spans, 1, "one span of the state")
				assert.Equal(t, observability.StatusError, spans[0].Status.Code, "the state's span has the error")
				assert.Equal(t, waitInProcess, spans[0].Attributes["state.wait_mode"], "the way through the state")
			})
		})
	}
}

// A host that waits in the process sleeps only through a wait that ends
// before the deadline of the run's context. A wait that ends at or after
// the deadline parks the run at once, as it does for a host that does not
// wait: a sleep into the deadline would end the run with the context's
// error and no checkpoint, and what the run did before the wait would be
// lost. With a later deadline, or none, the walk sleeps.
func TestAWaitThatEndsAfterTheDeadlineParksAlsoWhenTheHostWaits(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		// deadline is how long the run's context lasts; 0 is no deadline.
		deadline time.Duration
		parks    bool
	}{
		{name: "the deadline is before the end of the wait", deadline: 10 * time.Minute, parks: true},
		{name: "the deadline is at the end of the wait", deadline: time.Hour, parks: true},
		{name: "the deadline is after the end of the wait", deadline: 2 * time.Hour},
		{name: "no deadline"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				tracer := observability.NewMockTracer()
				tools := waitTools(beforeSays)
				orch := NewOrchestrator(Config{PatternPolicy: PatternPolicy{Operator: true}, Logger: zaptest.NewLogger(t),
					Tracer: tracer, ToolExecutor: tools, WaitInProcess: true})
				ctx := t.Context()
				if tc.deadline > 0 {
					var cancel context.CancelFunc
					ctx, cancel = context.WithTimeout(ctx, tc.deadline)
					defer cancel()
				}
				start := time.Now()
				_, err := orch.ExecutePattern(ctx, waitWalk("deadline", &loomv1.WaitState{Seconds: 3600}))

				spans := tracer.GetSpansByName("state_machine.state.COOL_DOWN")
				require.Len(t, spans, 1, "one span of the state")
				if !tc.parks {
					require.NoError(t, err, "the walk sleeps through the wait and the run ends")
					assert.Equal(t, time.Hour, time.Since(start), "the walk slept for the length of the wait")
					assert.Equal(t, waitInProcess, spans[0].Attributes["state.wait_mode"], "the way through the state")
					assert.Len(t, tools.calls["after"], 1, "the step after the wait ran")
					return
				}
				var parked *WorkflowSuspended
				require.ErrorAs(t, err, &parked, "the run parks at the wait")
				assert.Zero(t, time.Since(start), "the walk did not sleep")
				assert.Equal(t, loomv1.SuspendReason_SUSPEND_REASON_TIMER, parked.Checkpoint.GetSuspendReason(), "the park is a wait")
				assert.Equal(t, start.Add(time.Hour).UnixMilli(), parked.Checkpoint.GetResumeAtMs(), "the checkpoint has the time the wait ends")
				assert.Equal(t, waitParked, spans[0].Attributes["state.wait_mode"], "the way through the state")
				assert.NotEqual(t, observability.StatusError, spans[0].Status.Code, "a park is not a failure of the state")
				assert.Empty(t, tools.calls["after"], "the step after the wait does not run")
			})
		})
	}
}

// sleepUntil returns at once for a time that has passed, sleeps to a time
// that has not, and returns the context's error when the context ends
// first.
func TestSleepUntil(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		require.NoError(t, sleepUntil(t.Context(), start.Add(-time.Hour)), "a time that has passed")
		assert.Zero(t, time.Since(start), "no sleep for a time that has passed")

		require.NoError(t, sleepUntil(t.Context(), start), "the time is now")
		assert.Zero(t, time.Since(start), "no sleep for the time that is now")

		require.NoError(t, sleepUntil(t.Context(), start.Add(7*time.Second)), "a time that has not come")
		assert.Equal(t, 7*time.Second, time.Since(start), "the sleep ends at the time")

		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		require.ErrorIs(t, sleepUntil(ctx, start.Add(time.Hour)), context.DeadlineExceeded, "the context ends first")
		assert.Equal(t, 9*time.Second, time.Since(start), "the sleep ends when the context does")
	})
}

// waitEnd works out the time a wait ends from each of its three fields, and
// wholeSeconds reads what a variable holds as a whole number of seconds.
func TestWaitEnd(t *testing.T) {
	t.Parallel()
	entered := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	at := func(text string) time.Time {
		parsed, err := time.Parse(time.RFC3339, text)
		require.NoError(t, err, "the test's time parses")
		return parsed
	}
	for _, tc := range []struct {
		name    string
		wait    *loomv1.WaitState
		vars    map[string]string
		want    time.Time
		wantErr string
	}{
		{name: "seconds", wait: &loomv1.WaitState{Seconds: 90}, want: entered.Add(90 * time.Second)},
		{name: "seconds, the most", wait: &loomv1.WaitState{Seconds: MaxWaitSeconds}, want: entered.Add(time.Duration(MaxWaitSeconds) * time.Second)},
		{name: "until", wait: &loomv1.WaitState{Until: "2027-01-31T18:00:00+09:00"}, want: at("2027-01-31T09:00:00Z")},
		{name: "from_var, seconds", wait: &loomv1.WaitState{FromVar: "delay"}, vars: map[string]string{"delay": "90"}, want: entered.Add(90 * time.Second)},
		{name: "from_var, seconds with spaces and a sign", wait: &loomv1.WaitState{FromVar: " delay "}, vars: map[string]string{"delay": " +90\n"}, want: entered.Add(90 * time.Second)},
		{name: "from_var, seconds as Go prints a float", wait: &loomv1.WaitState{FromVar: "delay"}, vars: map[string]string{"delay": "2.592e+06"}, want: entered.Add(720 * time.Hour)},
		{name: "from_var, seconds with a zero fraction", wait: &loomv1.WaitState{FromVar: "delay"}, vars: map[string]string{"delay": "90.0"}, want: entered.Add(90 * time.Second)},
		{name: "from_var, the most seconds", wait: &loomv1.WaitState{FromVar: "delay"}, vars: map[string]string{"delay": "315360000"}, want: entered.Add(time.Duration(MaxWaitSeconds) * time.Second)},
		{name: "from_var, a time", wait: &loomv1.WaitState{FromVar: "delay"}, vars: map[string]string{"delay": "2027-01-31T09:00:00Z"}, want: at("2027-01-31T09:00:00Z")},

		{name: "seconds below the bound, in a machine that was not checked", wait: &loomv1.WaitState{Seconds: -1},
			wantErr: "seconds: must be from 1 to 315360000 (MaxWaitSeconds), got -1"},
		{name: "seconds above the bound, in a machine that was not checked", wait: &loomv1.WaitState{Seconds: MaxWaitSeconds + 1},
			wantErr: "seconds: must be from 1 to 315360000 (MaxWaitSeconds), got 315360001"},
		{name: "an until that is not a time, in a machine that was not checked", wait: &loomv1.WaitState{Until: "soon"},
			wantErr: `until: must be a time in RFC 3339, got "soon"`},
		{name: "no field, in a machine that was not checked", wait: &loomv1.WaitState{},
			wantErr: "names no time: it has none of seconds, until and from_var"},
		{name: "from_var, a hexadecimal number", wait: &loomv1.WaitState{FromVar: "delay"}, vars: map[string]string{"delay": "0x10"},
			wantErr: `from_var: the variable "delay" holds neither a whole number of seconds nor a time in RFC 3339`},
		{name: "from_var, infinity by name", wait: &loomv1.WaitState{FromVar: "delay"}, vars: map[string]string{"delay": "Inf"},
			wantErr: `from_var: the variable "delay" holds neither a whole number of seconds nor a time in RFC 3339`},
		{name: "from_var, not a number", wait: &loomv1.WaitState{FromVar: "delay"}, vars: map[string]string{"delay": "NaN"},
			wantErr: `from_var: the variable "delay" holds neither a whole number of seconds nor a time in RFC 3339`},
		{name: "from_var, a number with digits grouped", wait: &loomv1.WaitState{FromVar: "delay"}, vars: map[string]string{"delay": "1_000"},
			wantErr: `from_var: the variable "delay" holds neither a whole number of seconds nor a time in RFC 3339`},
		{name: "from_var, a number below the smallest float", wait: &loomv1.WaitState{FromVar: "delay"}, vars: map[string]string{"delay": "1e-999"},
			wantErr: `from_var: the variable "delay" holds a number of seconds that is not from 1 to 315360000 (MaxWaitSeconds)`},
		{name: "from_var, just above the bound as a float", wait: &loomv1.WaitState{FromVar: "delay"}, vars: map[string]string{"delay": "3.15360001e+08"},
			wantErr: `from_var: the variable "delay" holds a number of seconds that is not from 1 to 315360000 (MaxWaitSeconds)`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := waitEnd(tc.wait, tc.vars, entered)
			if tc.wantErr != "" {
				require.Error(t, err, "the wait cannot be worked out")
				assert.Equal(t, tc.wantErr, err.Error(), "why")
				return
			}
			require.NoError(t, err, "the wait is worked out")
			assert.True(t, tc.want.Equal(got), "the time the wait ends: want %s, got %s", tc.want, got)
		})
	}
}

// FuzzWaitEnd: the value of a wait's variable can be a model's words (a
// state's `vars`). Whatever it holds, the engine does not panic; a wait it
// works out from a number ends a whole number of seconds, from 1 to
// MaxWaitSeconds, after the state was entered; a wait it works out from a
// time ends at that time; and a refusal is one of three fixed texts, so it
// does not show the value.
func FuzzWaitEnd(f *testing.F) {
	for _, seed := range []string{"3600", "2.592e+06", "1.5", "0", "-1", "315360001", "1e999", "1e-999", "0x10", "Inf", "NaN", "1_000",
		aPastTime, aFutureTime, "2027-01-31", "2027-01-31T09:00:00", "9999-12-31T23:59:59.999999999Z", "0000-01-01T00:00:00Z", "", " ", "soon", "+", "e", "..", "--5"} {
		f.Add(seed)
	}
	entered := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	// Every refusal for a variable is one of these three texts, whole: none
	// of them has a part that comes from the value.
	refusals := map[string]bool{
		`from_var: the variable "delay" holds neither a whole number of seconds nor a time in RFC 3339`:             true,
		`from_var: the variable "delay" holds a number of seconds that is not from 1 to 315360000 (MaxWaitSeconds)`: true,
		`from_var: the variable "delay" holds a number of seconds with a fraction; a wait takes whole seconds`:      true,
	}
	f.Fuzz(func(t *testing.T, held string) {
		until, err := waitEnd(&loomv1.WaitState{FromVar: "delay"}, map[string]string{"delay": held}, entered)
		if err != nil {
			if !refusals[err.Error()] {
				t.Fatalf("the refusal for the value %q is not one of the three fixed texts: %v", held, err)
			}
			return
		}
		if parsed, parseErr := time.Parse(time.RFC3339, strings.TrimSpace(held)); parseErr == nil {
			if !parsed.Equal(until) {
				t.Fatalf("a variable that holds the time %q gave %s", held, until)
			}
			return
		}
		if length := until.Sub(entered); length < time.Second || length > time.Duration(MaxWaitSeconds)*time.Second || length%time.Second != 0 {
			t.Fatalf("a variable that holds %q gave a wait of %s, which is not a whole number of seconds from 1 to %d", held, length, MaxWaitSeconds)
		}
	})
}

// childWithAWait is a child machine C_BEFORE → C_WAIT → C_AFTER → DONE.
// C_BEFORE runs the tool "child-before" and routes `ready`; C_WAIT is the
// wait state w; C_AFTER runs the tool "child-after", which records the
// message it was entered with and the item of its child.
func childWithAWait(w *loomv1.WaitState) *loomv1.WorkflowPattern {
	item := map[string]string{"item": "{item}"}
	return wrap(&loomv1.StateMachinePattern{EntryState: "C_BEFORE", States: map[string]*loomv1.WorkflowState{
		"C_BEFORE": {Body: &loomv1.WorkflowState_Tool{Tool: &loomv1.ToolState{Tool: "child-before", Params: item}},
			Route: map[string]*loomv1.Transition{"ready": to("C_WAIT")}},
		"C_WAIT": {Body: &loomv1.WorkflowState_Wait{Wait: w}, Route: map[string]*loomv1.Transition{waitDoneRoute: to("C_AFTER")}},
		"C_AFTER": {Body: &loomv1.WorkflowState_Tool{Tool: &loomv1.ToolState{Tool: "child-after", Params: item}},
			Route: map[string]*loomv1.Transition{"seen": to("DONE")}},
		"DONE": {Terminal: true},
	}})
}

// A wait state inside a child machine parks the parent as a gate inside a
// child does: the parent parks with SUSPEND_REASON_NESTED around the
// child's SUSPEND_REASON_TIMER checkpoint. resume_at_ms is on the child's
// checkpoint and not on the parent's, and TimerParkOf finds it. The decision
// goes to the child: APPROVE takes the child up after its wait, in another
// process; REVISE is refused and leaves the checkpoint usable; REJECT ends
// the run.
func TestAWaitInAChildParksTheParent(t *testing.T) {
	t.Parallel()
	parent := func() *loomv1.WorkflowPattern {
		p := wrap(&loomv1.StateMachinePattern{EntryState: "START", States: map[string]*loomv1.WorkflowState{
			"START": {Body: actionState("start"), Route: map[string]*loomv1.Transition{"go": to("DEV")}},
			"DEV":   {Body: delegateTo(childWithAWait(&loomv1.WaitState{Seconds: 7200})), Route: map[string]*loomv1.Transition{"done": to("END")}},
			"END":   {Body: actionState("end"), Route: map[string]*loomv1.Transition{"seen": to("FIN")}},
			"FIN":   {Terminal: true},
		}})
		p.WorkflowId = "parent"
		return p
	}
	tools := func() *routeTools {
		return newRouteTools(map[string]toolFunc{
			"start":        says("the parent starts\ngo"),
			"child-before": says("the child packed the order\nready"),
		})
	}
	parked := func(t *testing.T) *loomv1.WorkflowCheckpoint {
		t.Helper()
		first := tools()
		ckpt := parkedAt(t, routeOrchestrator(t, first), parent())
		require.Empty(t, first.calls["child-after"], "precondition: the child's step after its wait did not run")
		return throughBytes(t, ckpt)
	}

	t.Run("the park", func(t *testing.T) {
		t.Parallel()
		start := time.Now()
		ckpt := parked(t)
		end := time.Now()
		assert.Equal(t, loomv1.SuspendReason_SUSPEND_REASON_NESTED, ckpt.GetSuspendReason(), "the parent parks around its child's park")
		assert.Equal(t, []string{"DEV"}, ckpt.GetStatePath(), "the parent stands at the state that runs the child")
		assert.Zero(t, ckpt.GetResumeAtMs(), "resume_at_ms is not set on the parent's checkpoint")
		inner := ckpt.GetNestedCheckpoint()
		require.NotNil(t, inner, "the parent holds the child's checkpoint")
		assert.Equal(t, loomv1.SuspendReason_SUSPEND_REASON_TIMER, inner.GetSuspendReason(), "the child parked at its wait")
		assert.Equal(t, []string{"C_WAIT"}, inner.GetStatePath(), "the child stands at its wait state")
		resumeAt := time.UnixMilli(inner.GetResumeAtMs())
		assert.False(t, resumeAt.Before(start.Add(2*time.Hour).Truncate(time.Millisecond)), "the child's resume_at_ms is not before its entry plus the length")
		assert.False(t, resumeAt.After(end.Add(2*time.Hour).Add(time.Millisecond)), "the child's resume_at_ms is not after its park plus the length")

		park, ok := TimerParkOf(ckpt)
		require.True(t, ok, "a host finds the wait through the parent's checkpoint")
		assert.Equal(t, []string{"DEV", "C_WAIT"}, park.Path, "the path goes down to the child's wait state")
		assert.True(t, resumeAt.Equal(park.ResumeAt), "the time is the child's")
		assert.Equal(t, "workflow suspended at [DEV] (SUSPEND_REASON_NESTED): workflow waiting at [C_WAIT] until "+WaitTimeText(resumeAt)+" (a timer wait)",
			(&WorkflowSuspended{Checkpoint: ckpt}).Error(), "the parent's text says until when the child waits")
	})

	t.Run("approve takes the child up after its wait, in another process", func(t *testing.T) {
		t.Parallel()
		second := tools()
		result, err := routeOrchestrator(t, second).ResumeWorkflow(context.Background(), parent(), parked(t), waitApprove)
		require.NoError(t, err, "the resumed run ends")
		assert.Equal(t, "FIN", result.GetMetadata()["terminal_state"], "the parent ends at its terminal")
		assert.Empty(t, second.calls["start"], "the parent's first step does not run again")
		assert.Empty(t, second.calls["child-before"], "the child's step before its wait does not run again")
		assert.Equal(t, []string{"the child packed the order"}, second.heard("child-after"), "the child's step after the wait is given the message the wait was entered with")
		assert.Len(t, second.calls["end"], 1, "the parent goes on after its child")
	})

	t.Run("revise is refused and the checkpoint stays usable", func(t *testing.T) {
		t.Parallel()
		ckpt := parked(t)
		before, ok := proto.Clone(ckpt).(*loomv1.WorkflowCheckpoint)
		require.True(t, ok, "the checkpoint is copied")
		second := tools()
		orch := routeOrchestrator(t, second)
		_, err := orch.ResumeWorkflow(context.Background(), parent(), ckpt, waitRevise)
		require.ErrorIs(t, err, ErrWaitDecision, "REVISE reaches the child and is refused with the reason")
		var again *WorkflowSuspended
		assert.NotErrorAs(t, err, &again, "the refusal is not a new park")
		assert.Empty(t, second.calls["child-after"], "the child does not go on")
		assert.True(t, proto.Equal(before, ckpt), "the checkpoint is not changed")

		result, err := orch.ResumeWorkflow(context.Background(), parent(), ckpt, waitApprove)
		require.NoError(t, err, "the same checkpoint is approved after the refusal")
		assert.Equal(t, "FIN", result.GetMetadata()["terminal_state"], "the parent ends at its terminal")
		assert.Len(t, second.calls["child-after"], 1, "the child's step after the wait runs once")
	})

	t.Run("reject ends the run", func(t *testing.T) {
		t.Parallel()
		second := tools()
		_, err := routeOrchestrator(t, second).ResumeWorkflow(context.Background(), parent(), parked(t), waitReject)
		var rejected *GateRejected
		require.ErrorAs(t, err, &rejected, "REJECT ends the run with the rejection error")
		assert.Equal(t, "workflow rejected by human at state DEV › C_WAIT, where it parked on a timer wait: not now", err.Error(), "what was rejected")
		assert.Empty(t, second.calls, "nothing runs")
	})
}

// bothStarted is a tool that lets no call return before n calls of it have
// started, so that n children of one delegate state that run at the same
// time all reach the state after it in one entry of the delegate state. Each
// call answers `ready` with the item of its child.
func bothStarted(n int) toolFunc {
	var mu sync.Mutex
	started := 0
	released := make(chan struct{})
	return func(ctx context.Context, params map[string]interface{}) (*shuttle.Result, error) {
		mu.Lock()
		started++
		if started == n {
			close(released)
		}
		mu.Unlock()
		select {
		case <-released:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		return &shuttle.Result{Success: true, Data: fmt.Sprintf("child %v packed its order\nready", params["item"])}, nil
	}
}

// fanOverWaits is a parent whose delegate state FAN runs one child for each
// of the items "slow" and "fast", two at a time. Each child waits for the
// seconds its item's entry of the list gives: slow, the first of the list,
// for two hours, and fast for one.
func fanOverWaits(id string) *loomv1.WorkflowPattern {
	p := wrap(&loomv1.StateMachinePattern{EntryState: "PLAN", States: map[string]*loomv1.WorkflowState{
		"PLAN": {Body: actionState("plan"), Route: map[string]*loomv1.Transition{"planned": to("FAN")}},
		"FAN": {Body: &loomv1.WorkflowState_Delegate{Delegate: &loomv1.DelegateState{
			Workflow: childWithAWait(&loomv1.WaitState{FromVar: "delay"}), ItemsKey: "orders", MaxParallel: 2,
			Vars: map[string]string{"delay": ""},
		}}, Route: map[string]*loomv1.Transition{FannedSignal: to("FIN"), "done": to("FIN")}},
		"FIN": {Terminal: true},
	}})
	p.WorkflowId = id
	return p
}

// planSays is what PLAN ends with: the list of FAN, with each item's delay.
const planSays = "two orders\n" + `{"signal":"planned","orders":[{"item":"slow","delay":"7200"},{"item":"fast","delay":"3600"}]}`

// itemsHeard is the item of each call of the tool name, in the order of the
// calls.
func itemsHeard(tools *routeTools, name string) []string {
	tools.mu.Lock()
	defer tools.mu.Unlock()
	out := make([]string, 0, len(tools.calls[name]))
	for _, params := range tools.calls[name] {
		out = append(out, fmt.Sprint(params["item"]))
	}
	return out
}

// Two children of one delegate state that run at the same time each reach a
// wait. The run does what it does for children that stop together at a
// gate: it parks once for each child, in the order of the list. The first
// park holds the wait of the first child of the list, and the other child
// is held as it stopped with its own time. So resume_at_ms of the park is
// the time of the first child of the list, and not the earliest of the
// children's times: here the child that is held waits for a shorter time.
// When the first child is approved it goes on, and the second child's wait
// is reported with the time it had when it stopped.
func TestTwoChildrenThatWaitAtTheSameTimeAreAnsweredOneAtATime(t *testing.T) {
	t.Parallel()
	tools := func() *routeTools {
		return newRouteTools(map[string]toolFunc{"plan": says(planSays), "child-before": bothStarted(2)})
	}
	pattern := fanOverWaits("fan")

	first := tools()
	start := time.Now()
	one := parkedAt(t, routeOrchestrator(t, first), pattern)
	end := time.Now()
	require.ElementsMatch(t, []string{"slow", "fast"}, itemsHeard(first, "child-before"), "precondition: both children ran up to their wait")
	require.Empty(t, first.calls["child-after"], "precondition: no child went on past its wait")

	require.Equal(t, loomv1.SuspendReason_SUSPEND_REASON_NESTED, one.GetSuspendReason(), "the parent parks around a child's park")
	assert.Zero(t, one.GetResumeAtMs(), "resume_at_ms is not set on the parent's checkpoint")
	inner := one.GetNestedCheckpoint()
	require.Equal(t, loomv1.SuspendReason_SUSPEND_REASON_TIMER, inner.GetSuspendReason(), "the child that is reported parked at its wait")
	assert.Equal(t, childID("fan", "FAN", "slow"), inner.GetWorkflowId(), "the first child of the list is the one reported")

	held, err := decodeUnheard(one.GetVars()[unheardKey("FAN")])
	require.NoError(t, err, "the note of the held children is read")
	require.Len(t, held, 1, "the other child is held as it stopped")
	fast := held["fast"]
	require.NotNil(t, fast, "the held child is the second of the list")
	assert.Equal(t, loomv1.SuspendReason_SUSPEND_REASON_TIMER, fast.GetSuspendReason(), "it stopped at its wait too")

	slowAt, fastAt := time.UnixMilli(inner.GetResumeAtMs()), time.UnixMilli(fast.GetResumeAtMs())
	assert.False(t, slowAt.Before(start.Add(2*time.Hour).Truncate(time.Millisecond)) || slowAt.After(end.Add(2*time.Hour).Add(time.Millisecond)), "the first child waits two hours")
	assert.False(t, fastAt.Before(start.Add(time.Hour).Truncate(time.Millisecond)) || fastAt.After(end.Add(time.Hour).Add(time.Millisecond)), "the second child waits one hour")
	park, ok := TimerParkOf(one)
	require.True(t, ok, "a host finds a wait through the parent's checkpoint")
	assert.Equal(t, []string{"FAN", "C_WAIT"}, park.Path, "the path goes down to the wait of the child that is reported")
	assert.True(t, slowAt.Equal(park.ResumeAt), "the time a host reads is the time of the first child of the list")
	assert.True(t, fastAt.Before(park.ResumeAt), "it is not the earliest of the children's times: the held child's is earlier")

	// The first child is answered, in another process. It goes on, and the
	// run parks again for the child that was held.
	second := tools()
	_, err = routeOrchestrator(t, second).ResumeWorkflow(context.Background(), pattern, throughBytes(t, one), waitApprove)
	var parked *WorkflowSuspended
	require.ErrorAs(t, err, &parked, "the run parks again, for the second child")
	two := parked.Checkpoint
	assert.Equal(t, []string{"slow"}, itemsHeard(second, "child-after"), "the first child went on past its wait, and the second did not")
	assert.Equal(t, []string{"child slow packed its order"}, second.heard("child-after"), "the first child's step after the wait is given the message its wait was entered with")
	assert.Empty(t, second.calls["child-before"], "no child's step before its wait runs again")
	require.Equal(t, loomv1.SuspendReason_SUSPEND_REASON_NESTED, two.GetSuspendReason(), "the parent parks around the second child's park")
	again := two.GetNestedCheckpoint()
	require.Equal(t, loomv1.SuspendReason_SUSPEND_REASON_TIMER, again.GetSuspendReason(), "the second child's wait is reported")
	assert.Equal(t, childID("fan", "FAN", "fast"), again.GetWorkflowId(), "the child reported now is the one that was held")
	assert.Equal(t, fast.GetResumeAtMs(), again.GetResumeAtMs(), "its time is the time it had when it stopped")
	left, err := decodeUnheard(two.GetVars()[unheardKey("FAN")])
	require.NoError(t, err, "the note of the held children is read")
	assert.Empty(t, left, "no child is held any more")
	next, ok := TimerParkOf(two)
	require.True(t, ok, "a host finds the second wait")
	assert.True(t, fastAt.Equal(next.ResumeAt), "the time a host reads is now the second child's")

	// The second child is answered, in a third process, and the run ends.
	third := tools()
	result, err := routeOrchestrator(t, third).ResumeWorkflow(context.Background(), pattern, throughBytes(t, two), waitApprove)
	require.NoError(t, err, "the run ends")
	assert.Equal(t, "FIN", result.GetMetadata()["terminal_state"], "the parent ends at its terminal")
	assert.Equal(t, []string{"fast"}, itemsHeard(third, "child-after"), "the second child went on past its wait")
	assert.Equal(t, []string{"child fast packed its order"}, third.heard("child-after"), "the second child's step after the wait is given the message its wait was entered with")
	assert.Empty(t, third.calls["child-before"], "no child's step before its wait runs again")
}

// A host that waits in the process runs the children's waits at the same
// time: the delegate state takes as long as the longest of them, no run
// parks, and each child's step after its wait is given its own message.
func TestTwoChildrenThatWaitInTheProcessSleepAtTheSameTime(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		tools := newRouteTools(map[string]toolFunc{"plan": says(planSays), "child-before": bothStarted(2)})
		orch := NewOrchestrator(Config{PatternPolicy: PatternPolicy{Operator: true}, Logger: zaptest.NewLogger(t),
			Tracer: observability.NewNoOpTracer(), ToolExecutor: tools, WaitInProcess: true})
		start := time.Now()
		result, err := orch.ExecutePattern(context.Background(), fanOverWaits("fan-sleep"))
		require.NoError(t, err, "the run does not park")
		assert.Equal(t, 2*time.Hour, time.Since(start), "the two waits ran at the same time: two hours, and not three")
		assert.Equal(t, "FIN", result.GetMetadata()["terminal_state"], "the parent ends at its terminal")
		assert.Equal(t, []string{"fast", "slow"}, itemsHeard(tools, "child-after"), "the child with the shorter wait went on first")
		assert.ElementsMatch(t, []string{"child fast packed its order", "child slow packed its order"}, tools.heard("child-after"),
			"each child's step after the wait is given the message its wait was entered with")
	})
}

// A park at a wait, and a park around a child's wait, are told to a host
// that keeps no checkpoint with the time (ParkedRunOf, NotKeptText): looms
// serve and its scheduler end the run with this text.
func TestAHostThatKeepsNoCheckpointIsToldUntilWhenARunWaits(t *testing.T) {
	t.Parallel()
	at := time.Date(2027, 1, 31, 9, 0, 0, 0, time.UTC)
	wait := &loomv1.WorkflowCheckpoint{WorkflowId: "run-1", PatternType: "state_machine", StatePath: []string{"COOL_DOWN"},
		SuspendReason: loomv1.SuspendReason_SUSPEND_REASON_TIMER, ResumeAtMs: at.UnixMilli()}
	for _, tc := range []struct {
		name string
		ckpt *loomv1.WorkflowCheckpoint
		want ParkedRun
	}{
		{name: "a wait", ckpt: wait, want: ParkedRun{WorkflowID: "run-1", StatePath: []string{"COOL_DOWN"}, Reason: loomv1.SuspendReason_SUSPEND_REASON_TIMER,
			Where: "workflow waiting at [COOL_DOWN] until 2027-01-31T09:00:00Z (a timer wait)"}},
		{name: "a wait in a child", ckpt: &loomv1.WorkflowCheckpoint{WorkflowId: "run-2", PatternType: "state_machine", StatePath: []string{"DEV"},
			SuspendReason: loomv1.SuspendReason_SUSPEND_REASON_NESTED, NestedCheckpoint: wait},
			want: ParkedRun{WorkflowID: "run-2", StatePath: []string{"DEV"}, Reason: loomv1.SuspendReason_SUSPEND_REASON_NESTED,
				Where: "workflow suspended at [DEV] (SUSPEND_REASON_NESTED): workflow waiting at [COOL_DOWN] until 2027-01-31T09:00:00Z (a timer wait)"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, ok := ParkedRunOf(fmt.Errorf("orchestrator execution failed: %w", &WorkflowSuspended{Checkpoint: tc.ckpt}))
			require.True(t, ok, "a parked run")
			assert.Equal(t, tc.want, got, "where and why the run parked")
			assert.Equal(t, "workflow parked: "+tc.want.Where+"; this host does not keep the checkpoint, so the run cannot be resumed here; "+NoResumeRemedy,
				got.NotKeptText(), "what a host without checkpoints says")
		})
	}
}

// TimerParkOf says no for a checkpoint that does not wait for a time.
func TestTimerParkOfIsForAWaitOnly(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		ckpt *loomv1.WorkflowCheckpoint
	}{
		{name: "no checkpoint"},
		{name: "a gate", ckpt: &loomv1.WorkflowCheckpoint{PatternType: "state_machine", StatePath: []string{"WRITE"},
			SuspendReason: loomv1.SuspendReason_SUSPEND_REASON_GATE, ResumeAtMs: 1}},
		{name: "a child's gate", ckpt: around("DEV", parkedMachine("WRITE", loomv1.SuspendReason_SUSPEND_REASON_GATE))},
		{name: "a child run that parked, with no checkpoint of the child", ckpt: parkedMachine("DEV", loomv1.SuspendReason_SUSPEND_REASON_NESTED)},
		{name: "a pipeline's gate", ckpt: gatedStage()},
		{name: "a checkpoint of another pattern that names the reason", ckpt: &loomv1.WorkflowCheckpoint{PatternType: "pipeline",
			SuspendReason: loomv1.SuspendReason_SUSPEND_REASON_TIMER, ResumeAtMs: 1}},
		{name: "the note that a run finished", ckpt: FinishedRecord(parkedMachine("COOL_DOWN", loomv1.SuspendReason_SUSPEND_REASON_TIMER), time.Now())},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			park, ok := TimerParkOf(tc.ckpt)
			assert.False(t, ok, "the checkpoint does not wait for a time")
			assert.Equal(t, TimerPark{}, park, "no wait is returned")
		})
	}
}

// A workflow file with a wait state loads through the workflow loader, in
// each of the three forms, as the reference writes them.
func TestAWaitStateLoadsFromAWorkflowFile(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, wait string
		want       *loomv1.WaitState
	}{
		{name: "seconds", wait: "seconds: 172800", want: &loomv1.WaitState{Seconds: 172800}},
		{name: "until", wait: `until: "2027-01-31T09:00:00Z"`, want: &loomv1.WaitState{Until: "2027-01-31T09:00:00Z"}},
		{name: "from_var", wait: "from_var: delay", want: &loomv1.WaitState{FromVar: "delay"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			pattern, err := LoadWorkflowFromYAMLBytes(machineYAML("  entry_state: COOL_DOWN\n  states:\n    COOL_DOWN:\n      wait:\n        " + tc.wait +
				"\n      route:\n        done: NEXT\n    NEXT: {terminal: true}\n"))
			require.NoError(t, err, "the workflow file loads")
			sm := pattern.GetStateMachine()
			require.NoError(t, ValidateStateMachine(sm), "the engine's check accepts what the loader accepts")
			got := sm.GetStates()["COOL_DOWN"].GetWait()
			require.NotNil(t, got, "the state's body is a wait")
			assert.True(t, proto.Equal(tc.want, got), "the wait as written: want %v, got %v", tc.want, got)
			assert.Equal(t, "NEXT", sm.GetStates()["COOL_DOWN"].GetRoute()[waitDoneRoute].GetNextState(), "the route of the wait")
		})
	}
}

// A wait state is on the task board of a tracked run with the kind "wait",
// and not as a terminal state.
func TestAWaitStateIsOnTheTaskBoardAsAWait(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db, err := sql.Open("sqlite3", filepath.Join(t.TempDir(), "tasks.db")+"?_fk=1&_journal_mode=WAL")
	require.NoError(t, err, "open the task database")
	t.Cleanup(func() { _ = db.Close() })
	mig, err := sqlite.NewMigrator(db, observability.NewNoOpTracer())
	require.NoError(t, err, "build the migrator")
	require.NoError(t, mig.MigrateUp(ctx), "migrate the task database")
	mgr := task.NewManager(sqlite.NewTaskStore(db, observability.NewNoOpTracer()), nil, observability.NewNoOpTracer(), zaptest.NewLogger(t))
	orch := routeOrchestrator(t, waitTools(beforeSays))
	tracked := NewTaskTrackedOrchestrator(orch, mgr, observability.NewNoOpTracer(), zaptest.NewLogger(t))

	pattern := waitWalk("board", &loomv1.WaitState{Seconds: 60})
	_, tasks, err := tracked.createBoardFromPattern(ctx, GetPatternType(pattern), pattern)
	require.NoError(t, err, "the board is made")
	kinds := map[string]string{}
	for _, tk := range tasks {
		if state := tk.Metadata["state"]; state != "" {
			kinds[state] = tk.Tags[len(tk.Tags)-1]
		}
	}
	assert.Equal(t, map[string]string{"BEFORE": "tool", "COOL_DOWN": "wait", "AFTER": "tool", "DONE": "terminal"}, kinds, "the kind of each state's task")
}
