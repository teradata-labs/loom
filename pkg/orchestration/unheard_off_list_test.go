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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
	"google.golang.org/protobuf/proto"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/observability"
)

// relisting is a replanning machine that can also write its list again
// after FORK ended: AGAIN sends the walk back to LIST while its tool says
// "relist", and to DONE when it says "finish".
func relisting(id string, atOnce int32) *loomv1.WorkflowPattern {
	p := replanning(id)
	sm := p.GetStateMachine()
	fork := sm.GetStates()["FORK"]
	fork.GetDelegate().MaxParallel = atOnce
	fork.Route["fanned"], fork.Route["done"] = to("AGAIN"), to("AGAIN")
	sm.States["AGAIN"] = &loomv1.WorkflowState{Body: &loomv1.WorkflowState_Tool{Tool: &loomv1.ToolState{Tool: "again"}},
		Route: map[string]*loomv1.Transition{"relist": to("LIST"), "finish": to("DONE")}}
	return p
}

// relistTools is the script of a relisting run. lists is what LIST writes,
// call by call (the last one again after that). The child for a stops in PRE
// on a word nothing routes the first time and ends the second; every other
// child stops at its gate. AGAIN says "relist" until relists calls are used.
func relistTools(together, relists int, lists ...string) *scriptTools {
	return newScriptTools(together, func(tool, item string, call int) string {
		switch tool {
		case "list":
			return `{"signal": "listed", "items": ` + lists[min(call, len(lists))-1] + `}`
		case "pre":
			switch {
			case item == "a" && call == 1:
				return "the fixture for a is missing\nstuck"
			case item == "a":
				return "skip"
			}
			return "go"
		case "confirm":
			return fmt.Sprintf("%s call %d\nconfirmed", item, call)
		case "replan":
			return "relist"
		case "again":
			if call <= relists {
				return "relist"
			}
			return "finish"
		}
		return ""
	})
}

// A held child that the state's list stops naming stays held, with its
// checkpoint. While it is off the list it is not run and not reported. When
// a later list names it again, its stop is put to a person with the answer
// it stopped with, and its gated step, which has a side effect, has run
// once. This holds when the list in between is empty and when it names
// other children.
//
// Dropped from the note when it leaves the list, the child is taken up from
// its record by the list that names it again, and its gated step runs a
// second time: the person sees only the second answer.
//
// Each entry in which the state holds a child that its list does not name
// says so, with a warning and an event on the state's span.
func TestAHeldChildThatLeavesTheListIsKeptAndHeardWhenAListNamesItAgain(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		// between is the list that does not name the held child.
		between string
		// preA is how many times PRE has run for a: once more when the
		// list in between names it.
		preA int
	}{
		{name: "an empty list in between", between: `[]`, preA: 1},
		{name: "a list of another child in between", between: `"a"`, preA: 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			const id = "kept-off-list"
			tools := relistTools(2, 1, `"a,b"`, tt.between, `"b"`)
			core, logs := observer.New(zap.WarnLevel)
			tracer := observability.NewMockTracer()
			orch := NewOrchestrator(Config{PatternPolicy: PatternPolicy{Operator: true}, Logger: zap.New(core),
				Tracer: tracer, ToolExecutor: tools})

			_, err := orch.ExecutePattern(ctx, relisting(id, 2))
			var parked *WorkflowSuspended
			require.ErrorAs(t, err, &parked, "the list that names the held child again puts its gate to a person")
			require.Equal(t, 3, tools.called()["list:"], "precondition: three lists were written")
			park := ParkOf(parked.Checkpoint)
			assert.Equal(t, "FORK › GATED", park.Where(), "where the park is")
			assert.Equal(t, id+"-FORK-b", park.At.GetWorkflowId(), "the child is the one for b")
			assert.Contains(t, park.At.GetPendingGate().GetStageOutput(), "b call 1", "the gate shows the answer the child stopped with")
			assert.Equal(t, 1, tools.called()["confirm:b"], "the gated step of the held child ran again when a list named it again")
			assert.Equal(t, 1, tools.called()["pre:b"], "the held child was not started again")
			assert.Equal(t, tt.preA, tools.called()["pre:a"], "the child for a")

			warned := logs.FilterMessage(unheardOffListText).All()
			require.Len(t, warned, 1, "one warning, for the one entry whose list did not name the held child")
			assert.Equal(t, map[string]interface{}{
				"workflow_id": id, "state": "FORK", "item": "b", "child_run_id": id + "-FORK-b",
				"stopped_at": "GATED", "suspend_reason": loomv1.SuspendReason_SUSPEND_REASON_GATE.String(),
			}, warned[0].ContextMap(), "the warning names the run, the state, the child, and where and why it stopped")
			var events []observability.Event
			for _, span := range tracer.GetSpansByName("state_machine.state.FORK") {
				for _, ev := range span.Events {
					if ev.Name == UnheardOffListEvent {
						events = append(events, ev)
					}
				}
			}
			require.Len(t, events, 1, "one event, on the span of that entry")
			assert.Equal(t, map[string]interface{}{
				"workflow.id": id, "state.name": "FORK", "child.item": "b", "child.run_id": id + "-FORK-b",
				"child.stopped_at": "GATED", "child.suspend_reason": loomv1.SuspendReason_SUSPEND_REASON_GATE.String(),
			}, events[0].Attributes, "the event has the fields of the warning")

			result, err := orch.ResumeWorkflow(ctx, relisting(id, 2), parked.Checkpoint, approve())
			require.NoError(t, err, "the gate is answered: the run ends")
			assert.Equal(t, "DONE", result.GetMetadata()["terminal_state"], "the run ends at DONE")
			assert.Equal(t, 1, tools.called()["confirm:b"], "the gated step ran once")
		})
	}
}

// A held child that is off the list stays in the run's checkpoint through a
// park and a resume in another process. Three children run at once: the
// child for a stops on a word nothing routes, and the children for b and c
// stop at their gates. The next list names a and c. The run parks at the
// gate of c, and its checkpoint still holds the child for b, unchanged. The
// list after that names b, and its gate shows the answer it stopped with.
func TestAHeldChildOffTheListSurvivesAParkAndAColdResume(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const id = "kept-cold"
	tools := relistTools(3, 1, `"a,b,c"`, `"a,c"`, `"b"`)
	host := func() *Orchestrator {
		return NewOrchestrator(Config{PatternPolicy: PatternPolicy{Operator: true}, Logger: zap.NewNop(),
			Tracer: observability.NewNoOpTracer(), ToolExecutor: tools})
	}

	_, err := host().ExecutePattern(ctx, relisting(id, 3))
	var first *WorkflowSuspended
	require.ErrorAs(t, err, &first, "the gate of c, which the second list names, is put to a person")
	park := ParkOf(first.Checkpoint)
	require.Equal(t, id+"-FORK-c", park.At.GetWorkflowId(), "the park is of the child for c")
	assert.Contains(t, park.At.GetPendingGate().GetStageOutput(), "c call 1", "its gate shows the answer it stopped with")
	held, err := decodeUnheard(first.Checkpoint.GetVars()[unheardKey("FORK")])
	require.NoError(t, err, "read the note of the checkpoint")
	require.Len(t, held, 1, "the checkpoint holds the one child that is off the list")
	require.Contains(t, held, "b", "and that child is the one for b")
	assert.Contains(t, held["b"].GetPendingGate().GetStageOutput(), "b call 1", "it is held as it stopped")
	before := proto.Size(held["b"])

	_, err = host().ResumeWorkflow(ctx, relisting(id, 3), cold(t, first.Checkpoint), approve())
	var second *WorkflowSuspended
	require.ErrorAs(t, err, &second, "the third list names b: its gate is put to a person")
	park = ParkOf(second.Checkpoint)
	assert.Equal(t, id+"-FORK-b", park.At.GetWorkflowId(), "the park is of the child for b")
	assert.Contains(t, park.At.GetPendingGate().GetStageOutput(), "b call 1", "its gate shows the answer it stopped with")
	assert.Equal(t, before, proto.Size(park.At), "the checkpoint that is reported is the one that was held")
	assert.Equal(t, map[string]int{"confirm:b": 1, "confirm:c": 1}, map[string]int{
		"confirm:b": tools.called()["confirm:b"], "confirm:c": tools.called()["confirm:c"]}, "each gated step ran once")

	result, err := host().ResumeWorkflow(ctx, relisting(id, 3), cold(t, second.Checkpoint), approve())
	require.NoError(t, err, "the gate is answered: the run ends")
	assert.Equal(t, "DONE", result.GetMetadata()["terminal_state"], "the run ends at DONE")
	assert.Equal(t, 1, tools.called()["confirm:b"], "the gated step of b ran once")
}
