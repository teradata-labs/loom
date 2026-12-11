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
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest"
	"go.uber.org/zap/zaptest/observer"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/observability"
	"github.com/teradata-labs/loom/pkg/shuttle"
)

// gatedAfterPre is a child of two tool steps: PRE, which ends with "go" (on
// to GATED), "skip" (to DONE) or a word the child does not route; and GATED,
// whose tool `confirm` is the side effect the tests count, with a gate
// after it.
func gatedAfterPre() *loomv1.WorkflowPattern {
	item := func() map[string]string { return map[string]string{"item": "{item}"} }
	return wrap(&loomv1.StateMachinePattern{EntryState: "PRE", States: map[string]*loomv1.WorkflowState{
		"PRE": {Body: &loomv1.WorkflowState_Tool{Tool: &loomv1.ToolState{Tool: "pre", Params: item()}},
			Route: map[string]*loomv1.Transition{"go": to("GATED"), "skip": to("DONE")}},
		"GATED": {Body: &loomv1.WorkflowState_Tool{Tool: &loomv1.ToolState{Tool: "confirm", Params: item()}},
			HitlGate: &loomv1.HITLGate{PromptTemplate: "Approve? {{output}}"},
			Route:    map[string]*loomv1.Transition{"confirmed": to("DONE")}},
		"DONE": {Terminal: true},
	}})
}

// scriptTools is a ToolExecutor whose every tool answers from say, with the
// tool, the item it was called for and the number of that call (from 1). It
// counts the calls by "<tool>:<item>", and keeps the folder of each call
// (the engine's loom_dir) under the same key. The first call of `pre` for
// each item arrives at meet, so that the children of one entry are in PRE
// together.
type scriptTools struct {
	mu    sync.Mutex
	meet  *meeting
	calls map[string]int
	dirs  map[string][]string
	say   func(tool, item string, call int) string
}

func newScriptTools(together int, say func(tool, item string, call int) string) *scriptTools {
	return &scriptTools{meet: newMeeting(together), calls: map[string]int{}, dirs: map[string][]string{}, say: say}
}

// ranIn is the folder of each call of tool for item, in call order.
func (s *scriptTools) ranIn(tool, item string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.dirs[tool+":"+item]...)
}

func (s *scriptTools) Execute(ctx context.Context, name string, params map[string]interface{}) (*shuttle.Result, error) {
	item, _ := params["item"].(string)
	dir, _ := params[ParamDir].(string)
	s.mu.Lock()
	s.calls[name+":"+item]++
	call := s.calls[name+":"+item]
	s.dirs[name+":"+item] = append(s.dirs[name+":"+item], dir)
	s.mu.Unlock()
	if name == "pre" && call == 1 {
		s.meet.arrive(ctx)
	}
	return &shuttle.Result{Success: true, Data: s.say(name, item, call)}, nil
}

// called is how many times each tool ran for each item.
func (s *scriptTools) called() map[string]int {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string]int, len(s.calls))
	for k, v := range s.calls {
		out[k] = v
	}
	return out
}

// besideTools scripts one entry in which a child cannot be run while another
// child of the same entry is inside its gated step. It answers HasTool, so
// the engine asks it before any state of a machine runs whether it has the
// machine's tools; while refusing is set it has none, and the machine of the
// child that starts then cannot be walked.
//
// The order is fixed by three channels and not by time. `confirm` for b
// waits until the child for x is inside PRE, so that the machine of x was
// walkable when it started; only then does the executor begin to refuse.
// The child for x stays in PRE until then. When it ends, it frees the slot
// in which the child for a starts, and that start is refused. `confirm`
// returns once the refusal has happened, so the child for b stops at its
// gate in the entry that also has a child that could not run.
type besideTools struct {
	mu        sync.Mutex
	calls     map[string]int
	refusing  bool
	xInPre    chan struct{}
	inConfirm chan struct{}
	refused   chan struct{}
	started   sync.Once
	entered   sync.Once
	turned    sync.Once
}

func newBesideTools() *besideTools {
	return &besideTools{calls: map[string]int{}, xInPre: make(chan struct{}),
		inConfirm: make(chan struct{}), refused: make(chan struct{})}
}

// awaitOrGiveUp waits for ch. It gives up after ten seconds, or when ctx is
// done, so a test whose order breaks fails on its assertions.
func awaitOrGiveUp(ctx context.Context, ch <-chan struct{}) {
	select {
	case <-ch:
	case <-ctx.Done():
	case <-time.After(10 * time.Second):
	}
}

func (b *besideTools) HasTool(string) bool {
	b.mu.Lock()
	refusing := b.refusing
	b.mu.Unlock()
	if refusing {
		b.turned.Do(func() { close(b.refused) })
		return false
	}
	return true
}

// allow ends the refusal: what stopped the child from running is dealt with.
func (b *besideTools) allow() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.refusing = false
}

func (b *besideTools) Execute(ctx context.Context, name string, params map[string]interface{}) (*shuttle.Result, error) {
	item, _ := params["item"].(string)
	b.mu.Lock()
	b.calls[name+":"+item]++
	call := b.calls[name+":"+item]
	b.mu.Unlock()
	said := ""
	switch name {
	case "list":
		said = `{"signal": "listed", "items": "x,b,a"}`
	case "pre":
		said = "skip"
		if item == "b" {
			said = "go"
		}
		if item == "x" {
			b.started.Do(func() { close(b.xInPre) })
			awaitOrGiveUp(ctx, b.inConfirm)
		}
	case "confirm":
		if call == 1 {
			awaitOrGiveUp(ctx, b.xInPre)
			b.mu.Lock()
			b.refusing = true
			b.mu.Unlock()
			b.entered.Do(func() { close(b.inConfirm) })
			awaitOrGiveUp(ctx, b.refused)
		}
		said = fmt.Sprintf("%s call %d\nconfirmed", item, call)
	}
	return &shuttle.Result{Success: true, Data: said}, nil
}

func (b *besideTools) called() map[string]int {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make(map[string]int, len(b.calls))
	for k, v := range b.calls {
		out[k] = v
	}
	return out
}

// An entry can end before the state says which stopped child is heard: a
// child of it could not be run at all, and the state is then a step that
// could not run. A child that stopped at its gate in that same entry is
// held as it stopped all the same. When the run is taken up, that child is
// not run: its gate is put to a person with the answer it stopped with, and
// its gated step, which has a side effect, runs once.
//
// Without the note written before the entry ends (noteUnheard in
// runDelegateState), the child that stopped is taken up from its record on
// the resume, and `confirm` runs a second time.
func TestAChildThatStoppedBesideAChildThatCouldNotRunIsHeldAndNotRunAgain(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const id = "beside"
	tools := newBesideTools()
	host := func() *Orchestrator {
		return NewOrchestrator(Config{PatternPolicy: PatternPolicy{Operator: true}, Logger: zaptest.NewLogger(t),
			Tracer: observability.NewNoOpTracer(), ToolExecutor: tools})
	}
	spec := func() *loomv1.WorkflowPattern { return forkOver(id, gatedAfterPre(), 2) }

	_, err := host().ExecutePattern(ctx, spec())
	var first *WorkflowSuspended
	require.ErrorAs(t, err, &first, "the run parks: its FORK state could not run a child")
	require.Equal(t, loomv1.SuspendReason_SUSPEND_REASON_ERROR, first.Checkpoint.GetSuspendReason(), "the park is of a step that could not run")
	require.Equal(t, []string{"FORK"}, first.Checkpoint.GetStatePath(), "the step is FORK")
	require.ErrorContains(t, err, "its child a cannot be walked", "precondition: the child for a could not be run")
	require.ErrorContains(t, err, ErrNoAgentHasTool.Error(), "precondition: and why")
	require.Equal(t, map[string]int{"list:": 1, "pre:x": 1, "pre:b": 1, "confirm:b": 1}, tools.called(),
		"precondition: x ended, b ran its gated step, and a ran nothing")

	tools.allow()
	_, err = host().ResumeWorkflow(ctx, spec(), cold(t, first.Checkpoint), approve())
	var second *WorkflowSuspended
	require.ErrorAs(t, err, &second, "the gate of the child that stopped is put to a person")
	park := ParkOf(second.Checkpoint)
	assert.Equal(t, "FORK › GATED", park.Where(), "the park is the gate of the child that stopped")
	assert.Equal(t, id+"-FORK-b", park.At.GetWorkflowId(), "the child is the one for b")
	assert.Contains(t, park.At.GetPendingGate().GetStageOutput(), "b call 1", "the gate shows the answer the child stopped with")
	assert.Equal(t, 1, tools.called()["confirm:b"], "the gated step ran again, and nobody had decided on its gate")
	assert.Zero(t, tools.called()["pre:a"], "a child after a held child waits for it")

	result, err := host().ResumeWorkflow(ctx, spec(), cold(t, second.Checkpoint), approve())
	require.NoError(t, err, "the gate is answered: the run ends")
	assert.Equal(t, "DONE", result.GetMetadata()["terminal_state"], "the run ends at DONE")
	assert.Equal(t, map[string]int{"list:": 1, "pre:x": 1, "pre:b": 1, "confirm:b": 1, "pre:a": 1}, tools.called(),
		"each step ran once")
}

// A run that ended is sent back in by a route that names one of its steps
// (enter). It starts that step again with what it had worked out, and with
// none of the engine's notes about the walk that ended: the children that
// had stopped in that walk are not held by the new one.
//
// Here the child run ends DONE while it holds the child for b at its gate:
// the child for a had stopped on a word nothing routes, and the run's own
// route for that took the walk to its end. Sent back in at FORK, the run
// walks the list again: the last child of the list runs again, as `enter`
// says, and the child for b is started and parks with a new answer.
//
// Without unheardPrefix among heldPrefixes (sentBackIn), the new walk holds
// the checkpoint of the walk that ended: it reports that old gate, does not
// run the child for b, and does not start the last child, which is after it.
func TestARunSentBackInHoldsNoChildOfTheWalkThatEnded(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const id = "sent-in"
	tools := newScriptTools(3, func(tool, item string, call int) string {
		switch tool {
		case "list":
			return `{"signal": "listed", "items": "a,b,c"}`
		case "pre":
			switch {
			case item == "b":
				return "go"
			case item == "a" && call == 1:
				return "the fixture for a is missing\nstuck"
			}
			return "skip"
		case "confirm":
			return fmt.Sprintf("%s call %d\nconfirmed", item, call)
		case "wrap":
			return "wrapped"
		case "judge":
			if call == 1 {
				return "again"
			}
			return "ok"
		}
		return ""
	})
	orch := NewOrchestrator(Config{PatternPolicy: PatternPolicy{Operator: true}, Logger: zaptest.NewLogger(t),
		Tracer: observability.NewNoOpTracer(), ToolExecutor: tools})
	spec := func() *loomv1.WorkflowPattern {
		work := wrap(&loomv1.StateMachinePattern{EntryState: "LIST", States: map[string]*loomv1.WorkflowState{
			"LIST": {Body: &loomv1.WorkflowState_Tool{Tool: &loomv1.ToolState{Tool: "list"}},
				Route: map[string]*loomv1.Transition{"listed": to("FORK")}},
			"FORK": {Body: &loomv1.WorkflowState_Delegate{Delegate: &loomv1.DelegateState{Workflow: gatedAfterPre(), ItemsKey: "items", MaxParallel: 3}},
				Route: map[string]*loomv1.Transition{"fanned": to("DONE"), "done": to("DONE"), EscalatedSignal: to("WRAP")}},
			"WRAP": {Body: &loomv1.WorkflowState_Tool{Tool: &loomv1.ToolState{Tool: "wrap"}},
				Route: map[string]*loomv1.Transition{"wrapped": to("DONE")}},
			"DONE": {Terminal: true},
		}})
		p := wrap(&loomv1.StateMachinePattern{EntryState: "RUN", States: map[string]*loomv1.WorkflowState{
			"RUN": {Body: delegateTo(work), Route: map[string]*loomv1.Transition{"done": to("JUDGE")}},
			"JUDGE": {Body: &loomv1.WorkflowState_Tool{Tool: &loomv1.ToolState{Tool: "judge"}},
				Route: map[string]*loomv1.Transition{
					"again": {Target: &loomv1.Transition_NextState{NextState: "RUN"}, Enter: "FORK"},
					"ok":    to("FIN")}},
			"FIN": {Terminal: true},
		}})
		p.WorkflowId = id
		return p
	}

	_, err := orch.ExecutePattern(ctx, spec())
	var parked *WorkflowSuspended
	require.ErrorAs(t, err, &parked, "the run sent back in parks at the gate of the child for b")
	require.Equal(t, 1, tools.called()["wrap:"], "precondition: the first walk of the child run ended by its own route for the escalation")
	require.Equal(t, 1, tools.called()["judge:"], "precondition: the top run sent the child run back in once")
	park := ParkOf(parked.Checkpoint)
	assert.Equal(t, "RUN › FORK › GATED", park.Where(), "where the park is")
	assert.Contains(t, park.At.GetPendingGate().GetStageOutput(), "b call 2",
		"the park is the gate of the child the new walk started, and not the checkpoint the walk that ended held")
	assert.Equal(t, 2, tools.called()["pre:c"], "the last child of the list runs again, as the route's enter says")
	assert.Equal(t, 2, tools.called()["pre:a"], "the child for a is started by the new walk")
	assert.Equal(t, 1, tools.called()["list:"], "the run is taken up at FORK: LIST does not run again")

	result, err := orch.ResumeWorkflow(ctx, spec(), parked.Checkpoint, approve())
	require.NoError(t, err, "the gate is answered: the run ends")
	assert.Equal(t, "FIN", result.GetMetadata()["terminal_state"], "the run ends at FIN")
	assert.Equal(t, 2, tools.called()["confirm:b"], "the gated step ran once in each walk")
}

// sentBackIn carries none of the engine's notes about a walk in hand: the
// children a state holds as they stopped, and its note of the ones that
// stand on their records, are of the walk that ended.
func TestSentBackInCarriesNoNoteOfTheChildrenThatHadStopped(t *testing.T) {
	t.Parallel()
	worked := map[string]string{
		listKeyFor("FORK"):     "a,b,c",
		outcomesKeyFor("FORK"): summarise(map[string]string{"c": "DONE"}),
		unheardKey("FORK"):     `{"b":"CAE="}`,
		waitingKey("FORK"):     `{"a":"PRE","b":"GATED"}`,
		"draft":                "v2",
	}
	again := sentBackIn(worked, "FORK")
	require.NotNil(t, again, "a run whose list's last child finished can be sent back in")
	assert.NotContains(t, again, unheardKey("FORK"), "the children the ended walk held are not the new walk's")
	assert.NotContains(t, again, waitingKey("FORK"), "nor its note of the children that stand on their records")
	assert.Equal(t, "v2", again["draft"], "what the run worked out is carried")
	assert.Equal(t, "a,b,c", again[listKeyFor("FORK")], "the list is carried")
	assert.Empty(t, again[outcomesKeyFor("FORK")], "the last child of the list is no longer finished")
}

// A child run that stopped on a word nothing routes is taken up from its
// record, and not from a checkpoint. The record keeps the children the run
// holds (savedPlaceOf writes them for a record with a stop word), also
// through a resume in another process. Here the child for a stops on such a
// word in a child run that does not route it, beside the child for b at its
// gate. The top run parks on the word. Answered, the child run is taken up:
// the child for a runs its step again with the answer, and the child for b
// is still held, so its gate shows the answer it stopped with and its gated
// step has run once.
//
// With the held children left out of every saved record, the child run comes
// back without them, takes the child for b up from its record, and runs its
// gated step a second time.
func TestAChildRunTakenUpFromItsRecordStillHoldsItsStoppedChildren(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const id = "on-its-record"
	tools := newScriptTools(2, func(tool, item string, call int) string {
		switch tool {
		case "list":
			return `{"signal": "listed", "items": "a,b"}`
		case "pre":
			switch {
			case item == "b":
				return "go"
			case call == 1:
				return "the ledger for a is missing\nstuck"
			}
			return "skip"
		case "confirm":
			return fmt.Sprintf("%s call %d\nconfirmed", item, call)
		}
		return ""
	})
	host := func() *Orchestrator {
		return NewOrchestrator(Config{PatternPolicy: PatternPolicy{Operator: true}, Logger: zaptest.NewLogger(t),
			Tracer: observability.NewNoOpTracer(), ToolExecutor: tools})
	}
	spec := func() *loomv1.WorkflowPattern {
		p := running(forkOver("", gatedAfterPre(), 2))
		p.WorkflowId = id
		return p
	}

	_, err := host().ExecutePattern(ctx, spec())
	var first *WorkflowSuspended
	require.ErrorAs(t, err, &first, "the run parks on the word of the child for a")
	require.Equal(t, loomv1.SuspendReason_SUSPEND_REASON_UNROUTABLE, first.Checkpoint.GetSuspendReason(), "the park is on an unrouted word")
	require.Equal(t, []string{"RUN"}, first.Checkpoint.GetStatePath(), "at the state that runs the child run")
	require.Equal(t, 1, tools.called()["confirm:b"], "precondition: the child for b ran its gated step")
	place, ok := recordIn(t, first.Checkpoint, id+"-RUN")
	require.True(t, ok, "the checkpoint carries the record of the child run")
	require.NotEmpty(t, place.StopWord, "precondition: the child run stands on its record, with the word it stopped on")
	assert.Contains(t, place.Vars, unheardKey("FORK"), "the record keeps the child that the run holds")

	_, err = host().ResumeWorkflow(ctx, spec(), cold(t, first.Checkpoint),
		&loomv1.GateDecision{Action: loomv1.GateAction_GATE_ACTION_REVISE, Feedback: "the ledger is restored"})
	var second *WorkflowSuspended
	require.ErrorAs(t, err, &second, "the gate of the held child is put to a person")
	park := ParkOf(second.Checkpoint)
	assert.Equal(t, "RUN › FORK › GATED", park.Where(), "where the park is")
	assert.Equal(t, id+"-RUN-FORK-b", park.At.GetWorkflowId(), "the child is the one for b")
	assert.Contains(t, park.At.GetPendingGate().GetStageOutput(), "b call 1", "the gate shows the answer the child stopped with")
	assert.Equal(t, 1, tools.called()["confirm:b"], "the gated step of the held child ran again when the child run was taken up")
	assert.Equal(t, 2, tools.called()["pre:a"], "the child that asked runs its step again with the answer")

	result, err := host().ResumeWorkflow(ctx, spec(), cold(t, second.Checkpoint), approve())
	require.NoError(t, err, "the gate is answered: the run ends")
	assert.Equal(t, "DONE", result.GetMetadata()["terminal_state"], "the run ends at DONE")
	assert.Equal(t, 1, tools.called()["confirm:b"], "the gated step ran once")
}

// The second rule of the note: a child that its state holds as it stopped
// is never taken up from its record, because that take-up enters the step
// the child stands at and runs it again. The state does not send a held
// child there. runChild, the one place that takes a child up from a record,
// refuses it all the same: if a defect ever sends one, the walk ends with
// ErrHeldChildTakenUp, with the state and the child in the text, and the
// step does not run.
//
// The same take-up of a child that is not held runs the step: the refusal
// is what stops it.
func TestAHeldChildIsNotTakenUpFromItsRecord(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		// inNote says the state holds the child.
		inNote bool
		// confirms is how often the gated step runs.
		confirms int
	}{
		{name: "a child the state holds is refused", inNote: true, confirms: 0},
		{name: "a child the state does not hold is taken up", inNote: false, confirms: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			tools := newScriptTools(0, func(tool, item string, call int) string {
				return fmt.Sprintf("%s call %d\nconfirmed", item, call)
			})
			orch := NewOrchestrator(Config{PatternPolicy: PatternPolicy{Operator: true}, Logger: zaptest.NewLogger(t),
				Tracer: observability.NewNoOpTracer(), ToolExecutor: tools})
			top := forkOver("guarded", gatedAfterPre(), 2)
			fork := top.GetStateMachine().GetStates()["FORK"].GetDelegate()
			e := NewStateMachineExecutor(orch, top.GetStateMachine(), "guarded")

			// The child for b stands at GATED on its record.
			stands := &Place{StatePath: []string{"GATED"}}
			_, _, ckpt, _, err := e.runChild(context.Background(), fork, fork.GetWorkflow(), "FORK", listEntry{Item: "b"}, 0, nil, nil, stands, tt.inNote)
			assert.Equal(t, tt.confirms, tools.called()["confirm:b"], "how often the gated step ran")
			if !tt.inNote {
				require.NoError(t, err, "a child that is not held is taken up")
				require.NotNil(t, ckpt, "and stops at its gate")
				return
			}
			require.ErrorIs(t, err, ErrHeldChildTakenUp, "the take-up is refused")
			var refusal *walkRefusal
			assert.ErrorAs(t, err, &refusal, "the refusal ends the walk: it is not a step that could not run")
			for _, part := range []string{`state "FORK"`, `its child "b"`, `run "guarded-FORK-b"`, `at "GATED"`} {
				assert.ErrorContains(t, err, part, "the refusal names the state, the child, its run and its step")
			}
		})
	}
}

// When a state reports one stopped child and holds others of its list, it
// says which one is heard and which are held, in one Info line. When it
// reports the last one, it holds none, and logs no such line.
func TestTheStateSaysWhichChildrenItHoldsWhenItReportsOne(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const id = "says-held"
	tools := newScriptTools(2, func(tool, item string, call int) string {
		switch tool {
		case "list":
			return `{"signal": "listed", "items": "a,b"}`
		case "pre":
			return "go"
		}
		return fmt.Sprintf("%s call %d\nconfirmed", item, call)
	})
	core, logs := observer.New(zap.InfoLevel)
	orch := NewOrchestrator(Config{PatternPolicy: PatternPolicy{Operator: true}, Logger: zap.New(core),
		Tracer: observability.NewNoOpTracer(), ToolExecutor: tools})
	spec := func() *loomv1.WorkflowPattern { return forkOver(id, gatedAfterPre(), 2) }

	_, err := orch.ExecutePattern(ctx, spec())
	var first *WorkflowSuspended
	require.ErrorAs(t, err, &first, "the run parks at the gate of the first child")
	said := logs.FilterMessage(unheardHeldText).All()
	require.Len(t, said, 1, "one line for the park that holds another child")
	assert.Equal(t, map[string]interface{}{"workflow_id": id, "state": "FORK", "heard": "a", "held": []interface{}{"b"}},
		said[0].ContextMap(), "it names the run, the state, the child that is heard and the ones that are held")

	_, err = orch.ResumeWorkflow(ctx, spec(), first.Checkpoint, approve())
	var second *WorkflowSuspended
	require.ErrorAs(t, err, &second, "the run parks at the gate of the second child")
	assert.Len(t, logs.FilterMessage(unheardHeldText).All(), 1, "no line for a park that holds no other child")
}
