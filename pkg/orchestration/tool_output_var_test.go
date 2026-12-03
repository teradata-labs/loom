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
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/observability"
	"github.com/teradata-labs/loom/pkg/shuttle"
)

// The run variable that keeps a tool state's output (ToolState.output_var,
// keepOutput).

// keepsMachine is routedMachine, or statusMachine when status is set, whose
// CALL keeps its output in the run variable "rows", and whose states after
// CALL get that variable as the typed argument "rows" and, in text, as the
// argument "text".
func keepsMachine(t testing.TB, id string, status bool, keys ...string) *loomv1.WorkflowPattern {
	t.Helper()
	p := routedMachine(id, keys...)
	if status {
		p = statusMachine(id, keys...)
	}
	states := p.GetStateMachine().GetStates()
	states["CALL"].GetTool().OutputVar = "rows"
	for _, after := range []string{"AFTER_OK", "AFTER_ERROR", "AFTER_DONE"} {
		states[after].GetTool().Args = argsOf(t, map[string]interface{}{"rows": bind("rows", ""), "text": "got {rows}"})
	}
	return p
}

// varsOf is the run variables of a finished run or of a checkpoint.
func varsOf(t *testing.T, raw string) map[string]string {
	t.Helper()
	vars := map[string]string{}
	require.NoError(t, json.Unmarshal([]byte(raw), &vars), "the run's vars metadata is JSON")
	return vars
}

// After a call that succeeded, the output text of a tool state is in the run
// variable its output_var names, and the next state can name it, in both
// modes. The whole output is kept, with the signal line when it has one. A
// call that failed writes nothing: the variable keeps what it held. An
// output larger than MaxOutputVarBytes is not stored and not cut: the state
// fails with the size and the bound, which is a failed call. A state that
// routes on its status takes its `error` route for it; a state that routes
// on its signal fails, whatever its route.
func TestAToolStatesOutputIsKeptInItsOutputVar(t *testing.T) {
	t.Parallel()
	const rows = "id,total\n1,9.5\n2,20"
	atBound := strings.Repeat("r", MaxOutputVarBytes)
	tooLarge := fmt.Sprintf(`state "CALL" tool "query": the output is %d bytes, and output_var "rows" keeps at most %d bytes (MaxOutputVarBytes); it was not stored`,
		MaxOutputVarBytes+1, MaxOutputVarBytes)
	failed := func(context.Context, map[string]interface{}) (*shuttle.Result, error) {
		return nil, errors.New("the warehouse is down")
	}

	const object = `{"signal": "done", "vars": {"rows": "from the tool's vars"}}`

	tests := []struct {
		name string
		// status says CALL routes on its status; keys are its route.
		status bool
		keys   []string
		does   toolFunc
		// started are the variables the run is started with.
		started map[string]string
		// wantEnd is the terminal the run ends at; "" when the run parks.
		wantEnd  string
		wantPark loomv1.SuspendReason
		// wantVar is the variable after the run, and wantSet whether the run
		// has it at all.
		wantVar string
		wantSet bool
		// wantSeen is the tool of the state after CALL, and wantArg the typed
		// argument "rows" that state got.
		wantSeen string
		wantArg  interface{}
		// wantKept says CALL's result names the variable.
		wantKept  bool
		wantError string
	}{
		{name: "status: rows are kept", status: true, keys: []string{okRoute, errorRoute}, does: says(rows),
			wantEnd: "DONE", wantVar: rows, wantSet: true, wantSeen: "see_ok", wantArg: rows, wantKept: true},
		{name: "status: an empty output is kept as an empty variable", status: true, keys: []string{okRoute}, does: says(""),
			wantEnd: "DONE", wantVar: "", wantSet: true, wantSeen: "see_ok", wantArg: "", wantKept: true},
		{name: "status: the output replaces a variable the run was started with", status: true, keys: []string{okRoute}, does: says(rows),
			started: map[string]string{"rows": "from the host"},
			wantEnd: "DONE", wantVar: rows, wantSet: true, wantSeen: "see_ok", wantArg: rows, wantKept: true},
		{name: "status: a vars object in the output does not replace it", status: true, keys: []string{okRoute}, does: says(object),
			wantEnd: "DONE", wantVar: object, wantSet: true, wantSeen: "see_ok", wantArg: object, wantKept: true},
		{name: "status: an output of exactly the bound is kept", status: true, keys: []string{okRoute, errorRoute}, does: says(atBound),
			wantEnd: "DONE", wantVar: atBound, wantSet: true, wantSeen: "see_ok", wantArg: atBound, wantKept: true},
		{name: "status: a failed call keeps what the variable held", status: true, keys: []string{okRoute, errorRoute}, does: failed,
			started: map[string]string{"rows": "from the host"},
			wantEnd: "HANDLED", wantVar: "from the host", wantSet: true, wantSeen: "see_error", wantArg: "from the host"},
		{name: "status: an output over the bound takes error and is not stored", status: true, keys: []string{okRoute, errorRoute}, does: says(atBound + "x"),
			started: map[string]string{"rows": "from the host"},
			wantEnd: "HANDLED", wantVar: "from the host", wantSet: true, wantSeen: "see_error", wantArg: "from the host", wantError: tooLarge},
		{name: "status: an output over the bound parks a state with no error route", status: true, keys: []string{okRoute}, does: says(atBound + "x"),
			wantPark: loomv1.SuspendReason_SUSPEND_REASON_ERROR, wantError: tooLarge},

		{name: "signal: an output with a signal line is kept whole", keys: []string{okRoute, "done"}, does: says("two rows\ndone"),
			wantEnd: "NAMED", wantVar: "two rows\ndone", wantSet: true, wantSeen: "see_done", wantArg: "two rows\ndone", wantKept: true},
		{name: "signal: a vars entry of the state's own signal object replaces it after", keys: []string{"done"}, does: says(object),
			wantEnd: "NAMED", wantVar: "from the tool's vars", wantSet: true, wantSeen: "see_done", wantArg: "from the tool's vars", wantKept: true},
		{name: "signal: an output over the bound fails the state, whatever its route", keys: []string{okRoute, errorRoute, "done"}, does: says(atBound + "x\ndone"),
			wantPark: loomv1.SuspendReason_SUSPEND_REASON_ERROR,
			wantError: fmt.Sprintf(`state "CALL" tool "query": the output is %d bytes, and output_var "rows" keeps at most %d bytes (MaxOutputVarBytes); it was not stored`,
				MaxOutputVarBytes+6, MaxOutputVarBytes)},
		{name: "signal: the output is kept before the route is settled: an unrouted word parks with it", keys: []string{"done"}, does: says(rows),
			wantPark: loomv1.SuspendReason_SUSPEND_REASON_UNROUTABLE, wantVar: rows, wantSet: true, wantKept: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tools := newRouteTools(map[string]toolFunc{"query": tc.does})
			ctx := WithRunVars(context.Background(), tc.started)
			result, err := routeOrchestrator(t, tools).ExecutePattern(ctx, keepsMachine(t, "keeps", tc.status, tc.keys...))

			var vars map[string]string
			var results []*loomv1.AgentResult
			if tc.wantEnd == "" {
				var parked *WorkflowSuspended
				require.ErrorAs(t, err, &parked, "the run parks")
				require.Equal(t, tc.wantPark, parked.Checkpoint.GetSuspendReason(), "the reason of the park")
				if tc.wantError != "" {
					assert.Equal(t, tc.wantError, parked.Checkpoint.GetError(), "the park's error gives the size and the bound")
				}
				vars, results = parked.Checkpoint.GetVars(), parked.Checkpoint.GetAllResults()
			} else {
				require.NoError(t, err, "the run ends")
				require.Equal(t, tc.wantEnd, result.GetMetadata()["terminal_state"], "the terminal says which route CALL took")
				vars, results = varsOf(t, result.GetMetadata()["vars"]), result.GetAgentResults()
			}

			got, set := vars["rows"]
			assert.Equal(t, tc.wantSet, set, "whether the run has the variable")
			assert.Equal(t, tc.wantVar, got, "the variable")

			if tc.wantSeen != "" {
				require.Len(t, tools.calls[tc.wantSeen], 1, "the state after CALL ran once")
				if tc.wantSet {
					assert.Equal(t, tc.wantArg, tools.calls[tc.wantSeen][0]["rows"], "the next state reads the variable as a typed argument")
					assert.Equal(t, "got "+tc.wantVar, tools.calls[tc.wantSeen][0]["text"], "the next state reads the variable in text")
				}
			}
			if tc.wantPark == loomv1.SuspendReason_SUSPEND_REASON_ERROR {
				return
			}
			call := resultOf(t, results, "CALL")
			if tc.wantKept {
				assert.Equal(t, "rows", call.GetMetadata()[outputVarKey], "CALL's result names the variable")
			} else {
				assert.NotContains(t, call.GetMetadata(), outputVarKey, "CALL's result names no variable: nothing was kept")
			}
			if tc.wantError != "" {
				assert.Equal(t, tc.wantError, call.GetOutput(), "the error text gives the size and the bound")
				assert.Equal(t, "true", call.GetMetadata()[callFailedKey], "the result marks a failed call")
			}
		})
	}
}

// A call that failed writes nothing. In a run that has no variable of that
// name, the binding of the state the `error` route leads to then fails its
// own call.
func TestABindingToAnOutputVarThatWasNotWrittenFails(t *testing.T) {
	t.Parallel()
	tools := newRouteTools(map[string]toolFunc{"query": func(context.Context, map[string]interface{}) (*shuttle.Result, error) {
		return nil, errors.New("the warehouse is down")
	}})
	_, err := routeOrchestrator(t, tools).ExecutePattern(context.Background(), keepsMachine(t, "not-written", true, okRoute, errorRoute))
	var parked *WorkflowSuspended
	require.ErrorAs(t, err, &parked, "the state after the failed call parks")
	assert.Equal(t, []string{"AFTER_ERROR"}, parked.Checkpoint.GetStatePath(), "the run stands at the state that reads the variable")
	assert.Equal(t, `state "AFTER_ERROR" tool "see_error": argument args.rows: the run has no variable "rows"`, parked.Checkpoint.GetError(), "the park's error")
	assert.NotContains(t, parked.Checkpoint.GetVars(), "rows", "the failed call wrote no variable")
	assert.NotContains(t, resultOf(t, parked.Checkpoint.GetAllResults(), "CALL").GetMetadata(), outputVarKey, "CALL's result names no variable")
}

// The engine's write to an output_var is held to the rule that the `vars` of
// a tool state that routes on its signal have, and not to an agent state's:
// a tool state can replace a variable the run was started with, and an agent
// state's `vars` cannot.
func TestAnOutputVarIsHeldToTheRuleOfAToolStatesVars(t *testing.T) {
	t.Parallel()
	started := map[string]string{"rows": "from the host"}

	t.Run("a tool state's vars replace a started variable", func(t *testing.T) {
		t.Parallel()
		tools := newRouteTools(map[string]toolFunc{"query": says(`{"signal": "done", "vars": {"rows": "from the tool"}}`)})
		result, err := routeOrchestrator(t, tools).ExecutePattern(WithRunVars(context.Background(), started), routedMachine("tool-vars", "done"))
		require.NoError(t, err, "the run ends")
		assert.Equal(t, "from the tool", varsOf(t, result.GetMetadata()["vars"])["rows"], "the tool state's own vars replace it")
	})

	t.Run("a tool state's output_var replaces a started variable", func(t *testing.T) {
		t.Parallel()
		tools := newRouteTools(map[string]toolFunc{"query": says("from the tool")})
		result, err := routeOrchestrator(t, tools).ExecutePattern(WithRunVars(context.Background(), started), keepsMachine(t, "tool-output-var", true, okRoute))
		require.NoError(t, err, "the run ends")
		assert.Equal(t, "from the tool", varsOf(t, result.GetMetadata()["vars"])["rows"], "the output_var replaces it")
	})

	t.Run("an agent state's vars do not", func(t *testing.T) {
		t.Parallel()
		orch := routeOrchestrator(t, newRouteTools(nil))
		orch.RegisterAgent("worker", machineAgent(t, "worker", machineStore(t),
			newRecordingLLMProvider(`{"signal": "done", "vars": {"rows": "from the model"}}`)))
		p := wrap(&loomv1.StateMachinePattern{EntryState: "ASK", States: map[string]*loomv1.WorkflowState{
			"ASK": {Body: agentState("worker", "say it"), Vocab: []string{"done"}, Route: map[string]*loomv1.Transition{"done": to("FIN")}},
			"FIN": {Terminal: true},
		}})
		p.WorkflowId = "agent-vars"
		result, err := orch.ExecutePattern(WithRunVars(context.Background(), started), p)
		require.NoError(t, err, "the run ends")
		assert.Equal(t, "from the host", varsOf(t, result.GetMetadata()["vars"])["rows"], "a model's vars do not replace a started variable")
	})
}

// A gate on the state parks after the output is kept: the variable is in the
// park's checkpoint, and the approved walk goes on with it.
func TestAnOutputVarIsInTheCheckpointOfAGate(t *testing.T) {
	t.Parallel()
	const rows = "id\n1\n2"
	tools := newRouteTools(map[string]toolFunc{"query": says(rows)})
	orch := routeOrchestrator(t, tools)
	pattern := func() *loomv1.WorkflowPattern {
		p := keepsMachine(t, "gated-output-var", true, okRoute)
		p.GetStateMachine().GetStates()["CALL"].HitlGate = &loomv1.HITLGate{PromptTemplate: "Go on? {{output}}"}
		return p
	}
	_, err := orch.ExecutePattern(context.Background(), pattern())
	var parked *WorkflowSuspended
	require.ErrorAs(t, err, &parked, "the gate parks the run")
	require.Equal(t, loomv1.SuspendReason_SUSPEND_REASON_GATE, parked.Checkpoint.GetSuspendReason(), "the park is the gate")
	assert.Equal(t, rows, parked.Checkpoint.GetVars()["rows"], "the variable is in the checkpoint")

	result, err := orch.ResumeWorkflow(context.Background(), pattern(), parked.Checkpoint, approve())
	require.NoError(t, err, "the approved walk ends")
	assert.Equal(t, "DONE", result.GetMetadata()["terminal_state"], "the approved walk takes ok")
	require.Len(t, tools.calls["see_ok"], 1, "the state after CALL ran once")
	assert.Equal(t, rows, tools.calls["see_ok"][0]["rows"], "the next state reads the variable")
	assert.Len(t, tools.calls["query"], 1, "the body does not run again")
}

// A run that is being stopped when its output is too large to keep is not a
// failed call.
func TestAnOutputTooLargeOfAStoppedRunTakesNoRoute(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	tools := newRouteTools(map[string]toolFunc{"query": func(context.Context, map[string]interface{}) (*shuttle.Result, error) {
		cancel()
		return &shuttle.Result{Success: true, Data: strings.Repeat("r", MaxOutputVarBytes+1)}, nil
	}})
	p := keepsMachine(t, "stopped-large", true, okRoute, errorRoute)
	e := NewStateMachineExecutor(routeOrchestrator(t, tools), p.GetStateMachine(), p.GetWorkflowId())
	st := p.GetStateMachine().GetStates()["CALL"]
	state := &machineState{current: "CALL", vars: map[string]string{}}
	_, err := e.runToolState(ctx, state, st, st.GetTool(), "CALL", nil)
	require.ErrorContains(t, err, "it was not stored", "the output is not kept")
	assert.Empty(t, state.allResults, "a stopped run takes no route")
	assert.NotContains(t, state.vars, "rows", "nothing was stored")
}

// The state's span names the variable and the size of what was kept.
func TestAnOutputVarIsOnTheStatesSpan(t *testing.T) {
	t.Parallel()
	tracer := observability.NewMockTracer()
	orch := NewOrchestrator(Config{PatternPolicy: PatternPolicy{Operator: true}, Logger: zaptest.NewLogger(t),
		Tracer: tracer, ToolExecutor: newRouteTools(map[string]toolFunc{"query": says("12345")})})
	_, err := orch.ExecutePattern(context.Background(), keepsMachine(t, "span-output-var", true, okRoute))
	require.NoError(t, err, "the run ends")
	states := tracer.GetSpansByName("state_machine.state.CALL")
	require.Len(t, states, 1, "one span of the state")
	assert.Equal(t, "rows", states[0].Attributes["state.output_var"], "the span names the variable")
	assert.Equal(t, 5, states[0].Attributes["state.output_var_bytes"], "the span has the size of the output")
}
