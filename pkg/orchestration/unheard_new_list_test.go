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
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest"
	"go.uber.org/zap/zaptest/observer"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/observability"
)

// replanning is a machine whose FORK routes its own `escalated` to REPLAN,
// which sends the walk back to LIST: the list is written again, and FORK is
// entered with a new list.
func replanning(id string) *loomv1.WorkflowPattern {
	p := wrap(&loomv1.StateMachinePattern{EntryState: "LIST", States: map[string]*loomv1.WorkflowState{
		"LIST": {Body: &loomv1.WorkflowState_Tool{Tool: &loomv1.ToolState{Tool: "list"}},
			Route: map[string]*loomv1.Transition{"listed": to("FORK")}},
		"FORK": {Body: &loomv1.WorkflowState_Delegate{Delegate: &loomv1.DelegateState{Workflow: gatedAfterPre(), ItemsKey: "items", MaxParallel: 2}},
			Route: map[string]*loomv1.Transition{"fanned": to("DONE"), "done": to("DONE"), EscalatedSignal: to("REPLAN")}},
		"REPLAN": {Body: &loomv1.WorkflowState_Tool{Tool: &loomv1.ToolState{Tool: "replan"}},
			Route: map[string]*loomv1.Transition{"relist": to("LIST")}},
		"DONE": {Terminal: true},
	}})
	p.WorkflowId = id
	return p
}

// replanTools is the script of a replanning run: the first list is "a,b";
// the child for a stops in PRE on a word nothing routes, and the child for b
// stops at its gate. later is the list that LIST writes after the replan.
func replanTools(later string) *scriptTools {
	return newScriptTools(2, func(tool, item string, call int) string {
		switch tool {
		case "list":
			if call == 1 {
				return `{"signal": "listed", "items": "a,b"}`
			}
			return `{"signal": "listed", "items": ` + later + `}`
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
		case "replan":
			return "relist"
		}
		return ""
	})
}

// A new list that still names a held child leaves it held. The child has
// not run since it stopped, so the checkpoint the state holds is where it
// stands: its gate is put to a person with the answer it stopped with, and
// its gated step is not run again for the new list. A child that stopped is
// taken up where it stands by a new list in the same way (the child for a
// here, which the new list runs from the step it stopped at).
//
// The other choice, to drop the held children when a list arrives, takes
// the child up from its record: its gated step runs a second time, and
// nobody sees the answer it stopped with.
func TestAHeldChildThatANewListStillNamesStaysHeldAsItStopped(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const id = "relisted"
	tools := replanTools(`"a,b"`)
	orch := NewOrchestrator(Config{PatternPolicy: PatternPolicy{Operator: true}, Logger: zaptest.NewLogger(t),
		Tracer: observability.NewNoOpTracer(), ToolExecutor: tools})

	_, err := orch.ExecutePattern(ctx, replanning(id))
	var parked *WorkflowSuspended
	require.ErrorAs(t, err, &parked, "the gate of the held child is put to a person")
	require.Equal(t, 2, tools.called()["list:"], "precondition: the list was written again")
	require.Equal(t, 1, tools.called()["replan:"], "precondition: after the escalation of the child for a was routed away")
	park := ParkOf(parked.Checkpoint)
	assert.Equal(t, "FORK › GATED", park.Where(), "where the park is")
	assert.Equal(t, id+"-FORK-b", park.At.GetWorkflowId(), "the child is the one for b")
	assert.Contains(t, park.At.GetPendingGate().GetStageOutput(), "b call 1", "the gate shows the answer the child stopped with")
	assert.Equal(t, 1, tools.called()["confirm:b"], "the gated step of the held child ran again for the new list")
	assert.Equal(t, 1, tools.called()["pre:b"], "the held child was started again by the new list")
	assert.Equal(t, 2, tools.called()["pre:a"], "the child that stopped on its record is taken up at the step it stopped at")

	result, err := orch.ResumeWorkflow(ctx, replanning(id), parked.Checkpoint, approve())
	require.NoError(t, err, "the gate is answered: the run ends")
	assert.Equal(t, "DONE", result.GetMetadata()["terminal_state"], "the run ends at DONE")
	assert.Equal(t, 1, tools.called()["confirm:b"], "the gated step ran once")
}

// A held child that the state's list no longer names is let go: its stop is
// put to nobody. The engine says so, with a warning and with an event on
// the state's span, each naming the run, the state, the child, and where and
// why it stopped; and the checkpoint the state held for it leaves the run's
// variables, also when the new list is empty.
func TestAHeldChildThatLeavesTheListIsLetGoWithAWarning(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		// later is the list after the replan, as LIST writes it.
		later string
		// preA is how many times PRE ran for a: once more when the new list
		// names it.
		preA int
	}{
		{name: "a new list without the held child", later: `"a"`, preA: 2},
		{name: "an empty new list", later: `[]`, preA: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			const id = "let-go-held"
			tools := replanTools(tt.later)
			core, logs := observer.New(zap.WarnLevel)
			tracer := observability.NewMockTracer()
			orch := NewOrchestrator(Config{PatternPolicy: PatternPolicy{Operator: true}, Logger: zap.New(core),
				Tracer: tracer, ToolExecutor: tools})

			result, err := orch.ExecutePattern(context.Background(), replanning(id))
			require.NoError(t, err, "no child of the new list stops: the run ends")
			require.Equal(t, "DONE", result.GetMetadata()["terminal_state"], "the run ends at DONE")
			assert.Equal(t, 1, tools.called()["confirm:b"], "the child that was let go is not run")
			assert.Equal(t, tt.preA, tools.called()["pre:a"], "the child for a")

			want := map[string]interface{}{
				"workflow_id": id, "state": "FORK", "item": "b", "child_run_id": id + "-FORK-b",
				"stopped_at": "GATED", "suspend_reason": loomv1.SuspendReason_SUSPEND_REASON_GATE.String(),
			}
			warned := logs.FilterMessage(unheardLetGoText).All()
			require.Len(t, warned, 1, "one warning for the child that was let go")
			assert.Equal(t, want, warned[0].ContextMap(), "the warning names the run, the state, the child, and where and why it stopped")

			var events []observability.Event
			for _, span := range tracer.GetSpansByName("state_machine.state.FORK") {
				for _, ev := range span.Events {
					if ev.Name == UnheardLetGoEvent {
						events = append(events, ev)
					}
				}
			}
			require.Len(t, events, 1, "one event on the span of the entry that let the child go")
			assert.Equal(t, map[string]interface{}{
				"workflow.id": id, "state.name": "FORK", "child.item": "b", "child.run_id": id + "-FORK-b",
				"child.stopped_at": "GATED", "child.suspend_reason": loomv1.SuspendReason_SUSPEND_REASON_GATE.String(),
			}, events[0].Attributes, "the event has the fields of the warning")

			var vars map[string]string
			require.NoError(t, json.Unmarshal([]byte(result.GetMetadata()["vars"]), &vars), "read the run's variables")
			for name := range vars {
				assert.False(t, strings.HasPrefix(name, unheardPrefix), "the run still holds a checkpoint in %s", name)
			}
		})
	}
}
