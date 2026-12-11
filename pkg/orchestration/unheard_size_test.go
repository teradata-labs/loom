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
	"encoding/json"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
	"google.golang.org/protobuf/proto"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/observability"
	"github.com/teradata-labs/loom/pkg/shuttle"
)

// keepsItsOutput is a child whose CHECK keeps its tool's output in the run
// variable `rows` (output_var) and has a gate with the default question.
func keepsItsOutput() *loomv1.WorkflowPattern {
	st := checkState(&loomv1.HITLGate{}, map[string]*loomv1.Transition{"checked": to("DONE")})
	st.GetTool().OutputVar = "rows"
	return wrap(&loomv1.StateMachinePattern{EntryState: "CHECK", States: map[string]*loomv1.WorkflowState{
		"CHECK": st, "DONE": {Terminal: true}}})
}

// fullOutput is an output of exactly MaxOutputVarBytes that ends with word:
// the most a child's output_var keeps.
func fullOutput(word string) string {
	return strings.Repeat("r", MaxOutputVarBytes-len(word)-1) + "\n" + word
}

// What it costs to hold stopped children, measured: eight children run at
// once, each keeps a 64 KiB output in a variable (the most output_var takes),
// and all eight stop at a gate. The run parks eight times, in list order,
// each child's step runs once, and no park fails for its size, with the
// state in the top run and with the state in a child run.
//
// The sizes are the figures the reference gives. A held checkpoint of such a
// child is 0.26 MB (the size of the 64 KiB output four times), and 0.35 MB
// in the note. The first checkpoint of the
// run is 2.7 MB, 2.45 MB of it the note for the seven children that wait,
// and each answer takes one child out. The engine before this change wrote
// 0.26 MB at the first park and ran the last child's step eight times.
//
// With the state in a child run, the note is in that run's checkpoint and
// not in its record: written there too (savedPlaceOf), the records of the
// walk are 2.5 MB at the second park, above MaxRecordsBytes, and the run
// fails after the first answer was applied.
func TestEightChildrenWithFullOutputVarsThatAllStopAreEachHeard(t *testing.T) {
	t.Parallel()
	items := []string{"a", "b", "c", "d", "e", "f", "g", "h"}
	tests := []struct {
		name string
		// spec is the run; forkIn is the checkpoint of the run whose FORK
		// holds the children, in the top run's checkpoint.
		spec   func(id string) *loomv1.WorkflowPattern
		forkIn func(top *loomv1.WorkflowCheckpoint) *loomv1.WorkflowCheckpoint
		where  string
	}{
		{name: "the state is in the top run", where: "FORK › CHECK",
			spec:   func(id string) *loomv1.WorkflowPattern { return forkOver(id, keepsItsOutput(), 8) },
			forkIn: func(top *loomv1.WorkflowCheckpoint) *loomv1.WorkflowCheckpoint { return top }},
		{name: "the state is in a child run", where: "RUN › FORK › CHECK",
			spec: func(id string) *loomv1.WorkflowPattern {
				p := running(forkOver("", keepsItsOutput(), 8))
				p.WorkflowId = id
				return p
			},
			forkIn: func(top *loomv1.WorkflowCheckpoint) *loomv1.WorkflowCheckpoint { return top.GetNestedCheckpoint() }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			const id = "wide"
			tools := &forkTools{meet: newMeeting(len(items)), items: strings.Join(items, ","), calls: map[string]int{},
				reply: func(string, int) *shuttle.Result { return &shuttle.Result{Success: true, Data: fullOutput("checked")} }}
			host := func() *Orchestrator {
				return NewOrchestrator(Config{PatternPolicy: PatternPolicy{Operator: true}, Logger: zap.NewNop(),
					Tracer: observability.NewNoOpTracer(), ToolExecutor: tools})
			}
			once := map[string]int{}
			for _, item := range items {
				once[item] = 1
			}

			_, err := host().ExecutePattern(ctx, tt.spec(id))
			for n, item := range items {
				var parked *WorkflowSuspended
				require.ErrorAs(t, err, &parked, "park %d: the gate of %s must be put to a person", n+1, item)
				ckpt := parked.Checkpoint
				park := ParkOf(ckpt)
				require.Equal(t, tt.where, park.Where(), "park %d: where", n+1)
				require.True(t, strings.HasSuffix(park.At.GetWorkflowId(), "-FORK-"+item), "park %d is of %s, in list order; it is of %s", n+1, item, park.At.GetWorkflowId())
				require.Equal(t, once, tools.called(), "park %d: each child's step has run once", n+1)

				held, readErr := decodeUnheard(tt.forkIn(ckpt).GetVars()[unheardKey("FORK")])
				require.NoError(t, readErr, "park %d: read the note", n+1)
				assert.Len(t, held, len(items)-n-1, "park %d: the children that still wait are held", n+1)
				note, records := len(tt.forkIn(ckpt).GetVars()[unheardKey("FORK")]), len(ckpt.GetVars()[recordsVar])
				t.Logf("park %d (%s): checkpoint %d bytes; note of the %d held children %d bytes; records %d bytes; the heard child's checkpoint %d bytes",
					n+1, item, proto.Size(ckpt), len(held), note, records, proto.Size(park.At))
				assert.LessOrEqual(t, records, MaxRecordsBytes, "park %d: the records are within their bound", n+1)
				if n == 0 {
					// The figures of the reference, with room for a change of a few percent.
					assert.InDelta(t, 0.2625e6, proto.Size(park.At), 0.015e6, "a held checkpoint of a child with a full output_var and a gate")
					assert.InDelta(t, 2.45e6, note, 0.15e6, "the note of seven such children")
					assert.InDelta(t, 2.71e6, proto.Size(ckpt), 0.15e6, "the first checkpoint of the run")
				}
				for run, saved := range savedRecordsOf(t, ckpt).Runs {
					for name := range saved.Vars {
						assert.False(t, strings.HasPrefix(name, unheardPrefix),
							"park %d: the record of %s carries %s, which no resume reads from it", n+1, run, name)
					}
				}
				_, err = host().ResumeWorkflow(ctx, tt.spec(id), cold(t, ckpt), approve())
			}
			require.NoError(t, err, "the eight gates are answered: the run ends")
			assert.Equal(t, once, tools.called(), "each child's step ran once")
		})
	}
}

// savedRecordsOf is the run records a top run's checkpoint carries.
func savedRecordsOf(t *testing.T, ckpt *loomv1.WorkflowCheckpoint) savedRecords {
	t.Helper()
	var saved savedRecords
	if raw := ckpt.GetVars()[recordsVar]; raw != "" {
		require.NoError(t, json.Unmarshal([]byte(raw), &saved), "read the checkpoint's records")
	}
	return saved
}

// A child run that stops on a word nothing routes is taken up from its
// record, so the checkpoints it holds for its children are written there
// (savedPlaceOf). They are not counted toward MaxRecordsBytes (unheardBytes):
// the run parks, and every child is heard once.
//
// Here one child stops on such a word in a child run that does not route
// it, beside seven children with full output variables that stop at their
// gates. Each child has a step with a side effect after its gate (`ship`).
// The records of the park on the unrouted word are 3.1 MB with the stuck
// child first, and 2.7 MB with it second.
//
// Counted, those records made that park fail with ErrRecordsTooLarge. With
// the stuck child second, the failure came from the resume that approved the
// first child's gate: `ship` had run for that child, no checkpoint was
// written, and each new resume of the checkpoint from before ran `ship` for
// it again.
func TestAChildRunThatStopsOnAnUnroutedWordWhileItHoldsChildrenParksAndEachIsHeardOnce(t *testing.T) {
	t.Parallel()
	items := []string{"a", "b", "c", "d", "e", "f", "g", "h"}
	tests := []struct {
		name string
		// stuck is the child that stops on the word nothing routes.
		stuck string
		// records is the size of the run records of the park on that word.
		records float64
	}{
		{name: "the first child stops on the word", stuck: "a", records: 3.06e6},
		{name: "the second child stops on the word, after the first was approved", stuck: "b", records: 2.69e6},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			tools := newScriptTools(len(items), func(tool, item string, call int) string {
				switch tool {
				case "list":
					return `{"signal": "listed", "items": "` + strings.Join(items, ",") + `"}`
				case "pre":
					if item == tt.stuck && call == 1 {
						return "the ledger for " + item + " is missing\nstuck"
					}
					return "go"
				case "confirm":
					return fullOutput("confirmed")
				case "ship":
					return "shipped"
				}
				return ""
			})
			host := func() *Orchestrator {
				return NewOrchestrator(Config{PatternPolicy: PatternPolicy{Operator: true}, Logger: zap.NewNop(),
					Tracer: observability.NewNoOpTracer(), ToolExecutor: tools})
			}
			// PRE, then GATED, which keeps its output and has the gate, then
			// SHIP. The stuck child stops in PRE, before any gate.
			spec := func() *loomv1.WorkflowPattern {
				child := gatedAfterPre()
				sm := child.GetStateMachine()
				sm.GetStates()["GATED"].GetTool().OutputVar = "rows"
				sm.GetStates()["GATED"].Route["confirmed"] = to("SHIP")
				sm.States["SHIP"] = &loomv1.WorkflowState{
					Body:  &loomv1.WorkflowState_Tool{Tool: &loomv1.ToolState{Tool: "ship", Params: map[string]string{"item": "{item}"}}},
					Route: map[string]*loomv1.Transition{"shipped": to("DONE")}}
				p := running(forkOver("", child, int32(len(items)))) // #nosec G115 -- eight items
				p.WorkflowId = "wide-stuck"
				return p
			}

			onTheWord := 0
			_, err := host().ExecutePattern(ctx, spec())
			for n := 1; err != nil; n++ {
				require.LessOrEqual(t, n, 2*len(items), "the run parks more often than it has stops")
				require.NotErrorIs(t, err, ErrRecordsTooLarge, "park %d: the held checkpoints must not make the park fail", n)
				var parked *WorkflowSuspended
				require.ErrorAs(t, err, &parked, "park %d: the run parks", n)
				park := ParkOf(parked.Checkpoint)
				decision := approve()
				if park.Reason() == loomv1.SuspendReason_SUSPEND_REASON_UNROUTABLE {
					// The child run stands on its record with the children it
					// holds. The answer goes to the child that asked.
					onTheWord++
					records := len(parked.Checkpoint.GetVars()[recordsVar])
					t.Logf("park %d on the unrouted word, at %s: records %d bytes, checkpoint %d bytes", n, park.Where(), records, proto.Size(parked.Checkpoint))
					assert.Greater(t, records, MaxRecordsBytes, "the records carry the checkpoints that the child run holds")
					assert.InDelta(t, tt.records, records, 0.2e6, "the size of those records")
					decision = &loomv1.GateDecision{Action: loomv1.GateAction_GATE_ACTION_REVISE, Feedback: "the ledger is restored"}
				}
				_, err = host().ResumeWorkflow(ctx, spec(), cold(t, parked.Checkpoint), decision)
			}
			assert.Equal(t, 1, onTheWord, "the run parked once on the unrouted word")
			calls := tools.called()
			for _, item := range items {
				assert.Equal(t, 1, calls["confirm:"+item], "the gated step of %s", item)
				assert.Equal(t, 1, calls["ship:"+item], "the step after the gate of %s: once, by the approval of its own gate", item)
			}
		})
	}
}

// A child run can end while it holds children: its own route for a stop
// takes its walk to a terminal other than DONE. The state that ran it keeps
// what it had worked out, the children it holds among it (stoppedVarsKey),
// and takes it up again with that at the step that ended it. So the held
// children are, at depth two, inside a copy of a run's variables in another
// run's variables.
//
// Here the innermost run holds seven children with full output variables
// and ends at STUCK, because the eighth stopped on an unrouted word. The
// run above it goes to REVIEW, a step with a gate, and the walk parks
// there. The copy is 3.1 MB. It is not counted toward MaxRecordsBytes, and
// the saved record of the run above, which parked with a checkpoint of its
// own, does not repeat it (withoutUnheard reads the copy too). Counted, the
// park failed with ErrRecordsTooLarge.
//
// Approved, REVIEW sends the walk back to the state that runs the innermost
// run. It is taken up at the step that ended it, with the children it held:
// each gate is put to a person with the answer the child stopped with, and
// each gated step has run once.
func TestHeldChildrenInsideTheVariablesOfAChildRunThatEndedAreKeptAndNotCounted(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const id = "deep-held"
	items := []string{"a", "b", "c", "d", "e", "f", "g", "h"}
	tools := newScriptTools(len(items), func(tool, item string, call int) string {
		switch tool {
		case "list":
			return `{"signal": "listed", "items": "` + strings.Join(items, ",") + `"}`
		case "pre":
			if item == "a" && call == 1 {
				return "the ledger for a is missing\nstuck"
			}
			return "go"
		case "confirm":
			return strings.Repeat("r", MaxOutputVarBytes-len(item)-len(" call 1\nconfirmed")) + item + " call " + strconv.Itoa(call) + "\nconfirmed"
		case "review":
			return "reviewed"
		}
		return ""
	})
	core, logs := observer.New(zap.WarnLevel)
	host := func() *Orchestrator {
		return NewOrchestrator(Config{PatternPolicy: PatternPolicy{Operator: true}, Logger: zap.New(core),
			Tracer: observability.NewNoOpTracer(), ToolExecutor: tools})
	}
	spec := func() *loomv1.WorkflowPattern {
		child := gatedAfterPre()
		child.GetStateMachine().GetStates()["GATED"].GetTool().OutputVar = "rows"
		// The innermost run: its FORK routes its own `escalated` to STUCK.
		inner := forkOver("", child, int32(len(items))) // #nosec G115 -- eight items
		sm := inner.GetStateMachine()
		sm.GetStates()["FORK"].Route[EscalatedSignal] = to("STUCK")
		sm.States["STUCK"] = &loomv1.WorkflowState{Terminal: true}
		// The run above it: RUN runs the innermost run; its end at STUCK
		// goes to REVIEW, which has a gate, and from there back to RUN.
		middle := wrap(&loomv1.StateMachinePattern{EntryState: "RUN", States: map[string]*loomv1.WorkflowState{
			"RUN": {Body: delegateTo(inner), Route: map[string]*loomv1.Transition{"done": to("DONE"), "stuck": to("REVIEW")}},
			"REVIEW": {Body: &loomv1.WorkflowState_Tool{Tool: &loomv1.ToolState{Tool: "review"}},
				HitlGate: &loomv1.HITLGate{}, Route: map[string]*loomv1.Transition{"reviewed": to("RUN")}},
			"DONE": {Terminal: true},
		}})
		p := running(middle)
		p.WorkflowId = id
		return p
	}

	_, err := host().ExecutePattern(ctx, spec())
	require.NotErrorIs(t, err, ErrRecordsTooLarge, "the copy of the held checkpoints must not make the park fail")
	var first *WorkflowSuspended
	require.ErrorAs(t, err, &first, "the run parks at the gate of REVIEW")
	park := ParkOf(first.Checkpoint)
	require.Equal(t, "RUN › REVIEW", park.Where(), "where the park is")
	copied := park.At.GetVars()[stoppedVarsKey("RUN")]
	inner, err := decodeVars(copied)
	require.NoError(t, err, "read the variables of the run that ended")
	held, err := decodeUnheard(inner[unheardKey("FORK")])
	require.NoError(t, err, "read the note of the run that ended")
	assert.Len(t, held, len(items)-1, "the run that ended still holds its seven children, in the checkpoint of the run above it")
	assert.InDelta(t, 3.06e6, len(copied), 0.2e6, "the size of the copy")
	records := len(first.Checkpoint.GetVars()[recordsVar])
	t.Logf("the copy: %d bytes; the run records of the park: %d bytes; the checkpoint: %d bytes", len(copied), records, proto.Size(first.Checkpoint))
	assert.Less(t, records, MaxRecordsBytes, "the saved record of the run above does not repeat the copy")
	ended := logs.FilterMessage(unheardKeptAtEndText).All()
	require.Len(t, ended, 1, "the child run that ended while it held children says so")
	assert.Equal(t, map[string]interface{}{"workflow_id": id + "-RUN-RUN", "terminal_state": "STUCK", "states": []interface{}{"FORK"}},
		ended[0].ContextMap(), "it names the run, where it ended and the state that holds them")

	_, err = host().ResumeWorkflow(ctx, spec(), cold(t, first.Checkpoint), approve())
	for n, item := range items {
		var parked *WorkflowSuspended
		require.ErrorAs(t, err, &parked, "park %d: the gate of %s must be put to a person", n+2, item)
		park := ParkOf(parked.Checkpoint)
		require.Equal(t, "RUN › RUN › FORK › GATED", park.Where(), "park %d: where", n+2)
		require.True(t, strings.HasSuffix(park.At.GetWorkflowId(), "-FORK-"+item), "park %d is of %s; it is of %s", n+2, item, park.At.GetWorkflowId())
		assert.True(t, strings.HasSuffix(strings.TrimSpace(park.At.GetPendingGate().GetStageOutput()), item+" call 1\nconfirmed"),
			"park %d: the gate shows the answer %s stopped with", n+2, item)
		_, err = host().ResumeWorkflow(ctx, spec(), cold(t, parked.Checkpoint), approve())
	}
	require.NoError(t, err, "the eight gates are answered: the run ends")
	for _, item := range items {
		assert.Equal(t, 1, tools.called()["confirm:"+item], "the gated step of %s", item)
	}
	assert.Equal(t, 2, tools.called()["pre:a"], "the child that stopped on the word runs its step again when its run is taken up")
	assert.Equal(t, 1, tools.called()["list:"], "the run that ended is taken up at the step that ended it, not from its entry")
}

// The run above can also stand on its record while it keeps the variables
// of a child run that ended: it stopped on a word nothing routes. Its
// record is then written whole, the copy with the held checkpoints in it,
// and the copy is not counted: the run parks, with records of 3.1 MB.
func TestARunOnItsRecordThatKeepsTheVariablesOfAChildRunThatHeldChildrenParks(t *testing.T) {
	t.Parallel()
	const id = "deep-on-record"
	items := []string{"a", "b", "c", "d", "e", "f", "g", "h"}
	tools := newScriptTools(len(items), func(tool, item string, call int) string {
		switch tool {
		case "list":
			return `{"signal": "listed", "items": "` + strings.Join(items, ",") + `"}`
		case "pre":
			if item == "a" && call == 1 {
				return "the ledger for a is missing\nstuck"
			}
			return "go"
		}
		return fullOutput("confirmed")
	})
	orch := NewOrchestrator(Config{PatternPolicy: PatternPolicy{Operator: true}, Logger: zap.NewNop(),
		Tracer: observability.NewNoOpTracer(), ToolExecutor: tools})
	child := gatedAfterPre()
	child.GetStateMachine().GetStates()["GATED"].GetTool().OutputVar = "rows"
	inner := forkOver("", child, int32(len(items))) // #nosec G115 -- eight items
	sm := inner.GetStateMachine()
	sm.GetStates()["FORK"].Route[EscalatedSignal] = to("STUCK")
	sm.States["STUCK"] = &loomv1.WorkflowState{Terminal: true}
	// The run above routes only `done`: the end at STUCK is a word nothing
	// routes, here and in the top run.
	spec := running(running(inner))
	spec.WorkflowId = id

	_, err := orch.ExecutePattern(context.Background(), spec)
	require.NotErrorIs(t, err, ErrRecordsTooLarge, "the copy of the held checkpoints must not make the park fail")
	var parked *WorkflowSuspended
	require.ErrorAs(t, err, &parked, "the run parks on the unrouted word")
	require.Equal(t, loomv1.SuspendReason_SUSPEND_REASON_UNROUTABLE, parked.Checkpoint.GetSuspendReason(), "why it parks")
	place, ok := recordIn(t, parked.Checkpoint, id+"-RUN")
	require.True(t, ok, "the checkpoint carries the record of the run above")
	require.NotEmpty(t, place.StopWord, "which stands on its record")
	inside, err := decodeVars(place.Vars[stoppedVarsKey("RUN")])
	require.NoError(t, err, "read the variables it keeps of the run that ended")
	held, err := decodeUnheard(inside[unheardKey("FORK")])
	require.NoError(t, err, "read the note in them")
	assert.Len(t, held, len(items)-1, "the record keeps the seven held children, one level down")
	records := len(parked.Checkpoint.GetVars()[recordsVar])
	assert.Greater(t, records, MaxRecordsBytes, "the records carry them")
	assert.InDelta(t, 3.06e6, records, 0.2e6, "the size of the records")
}

// withoutUnheard takes the held checkpoints out of a run's variables at any
// depth, and unheardBytes is the size their values take as JSON.
func TestHeldCheckpointsAreTakenOutOfVariablesAtAnyDepth(t *testing.T) {
	t.Parallel()
	innermost := map[string]string{unheardKey("FORK"): `{"b":"CAE="}`, "draft": "v3"}
	inner := map[string]string{unheardKey("EACH"): `{"x":"CAE="}`, stoppedVarsKey("RUN"): varsJSON(innermost), "plan": "p1"}
	tests := []struct {
		name string
		vars map[string]string
		want map[string]string
	}{
		{name: "no held checkpoint", vars: map[string]string{"draft": "v1", stoppedVarsKey("RUN"): varsJSON(map[string]string{"draft": "v2"})},
			want: map[string]string{"draft": "v1", stoppedVarsKey("RUN"): varsJSON(map[string]string{"draft": "v2"})}},
		{name: "a note of the run's own", vars: map[string]string{unheardKey("FORK"): `{"b":"CAE="}`, "draft": "v1"},
			want: map[string]string{"draft": "v1"}},
		{name: "a note in the variables of a child run that ended", vars: map[string]string{stoppedVarsKey("RUN"): varsJSON(innermost), "draft": "v1"},
			want: map[string]string{stoppedVarsKey("RUN"): varsJSON(map[string]string{"draft": "v3"}), "draft": "v1"}},
		{name: "notes at three depths", vars: map[string]string{unheardKey("TOP"): `{"t":"CAE="}`, stoppedVarsKey("PHASE"): varsJSON(inner)},
			want: map[string]string{stoppedVarsKey("PHASE"): varsJSON(map[string]string{
				stoppedVarsKey("RUN"): varsJSON(map[string]string{"draft": "v3"}), "plan": "p1"})}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			before := varsJSON(tt.vars)
			got := withoutUnheard(tt.vars)
			assert.Equal(t, tt.want, got, "the variables without every held checkpoint")
			assert.Equal(t, before, varsJSON(tt.vars), "the variables themselves are not changed")
			// What is not counted: the value of each variable that left, and
			// what a copy of a child run's variables lost. The names of the
			// variables stay counted.
			want := 0
			for name, value := range tt.vars {
				kept, stays := got[name]
				if stays && kept == value {
					continue
				}
				whole, err := json.Marshal(value)
				require.NoError(t, err, "the value as JSON")
				want += len(whole)
				if stays {
					rest, err := json.Marshal(kept)
					require.NoError(t, err, "what is left of it as JSON")
					want -= len(rest)
				}
			}
			assert.Equal(t, want, unheardBytes(tt.vars), "the bytes that are not counted")
			if len(got) < len(tt.vars) {
				assert.Positive(t, unheardBytes(tt.vars), "a held checkpoint takes bytes")
			}
		})
	}
}
