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
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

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
// stops with the size and the bound. The tool succeeded, so that is not a
// failed call: a state that routes on its status does not take its `error`
// route for it, and a state that routes on its signal stops whatever its
// route.
func TestAToolStatesOutputIsKeptInItsOutputVar(t *testing.T) {
	t.Parallel()
	const rows = "id,total\n1,9.5\n2,20"
	atBound := strings.Repeat("r", MaxOutputVarBytes)
	tooLarge := fmt.Sprintf(`state "CALL" tool "query": the output is %d bytes, and output_var "rows" keeps at most %d bytes (MaxOutputVarBytes); it was not stored. The tool ran and succeeded: running this state again calls it again`,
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
		{name: "status: an output over the bound stops a state with an error route, and is not stored", status: true, keys: []string{okRoute, errorRoute}, does: says(atBound + "x"),
			started:  map[string]string{"rows": "from the host"},
			wantPark: loomv1.SuspendReason_SUSPEND_REASON_ERROR, wantVar: "from the host", wantSet: true, wantError: tooLarge},
		{name: "status: an output over the bound stops a state with no error route", status: true, keys: []string{okRoute}, does: says(atBound + "x"),
			wantPark: loomv1.SuspendReason_SUSPEND_REASON_ERROR, wantError: tooLarge},

		{name: "signal: an output with a signal line is kept whole", keys: []string{okRoute, "done"}, does: says("two rows\ndone"),
			wantEnd: "NAMED", wantVar: "two rows\ndone", wantSet: true, wantSeen: "see_done", wantArg: "two rows\ndone", wantKept: true},
		{name: "signal: a vars entry of the state's own signal object replaces it after", keys: []string{"done"}, does: says(object),
			wantEnd: "NAMED", wantVar: "from the tool's vars", wantSet: true, wantSeen: "see_done", wantArg: "from the tool's vars", wantKept: true},
		{name: "signal: an output over the bound stops the state, whatever its route", keys: []string{okRoute, errorRoute, "done"}, does: says(atBound + "x\ndone"),
			wantPark: loomv1.SuspendReason_SUSPEND_REASON_ERROR,
			wantError: fmt.Sprintf(`state "CALL" tool "query": the output is %d bytes, and output_var "rows" keeps at most %d bytes (MaxOutputVarBytes); it was not stored. The tool ran and succeeded: running this state again calls it again`,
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
					assert.Empty(t, parked.Checkpoint.GetAllResults(), "the state has no result: it took no route")
					for _, word := range []string{okRoute, errorRoute, "done"} {
						assert.Empty(t, tools.calls["see_"+word], "no state after CALL ran (%s)", word)
					}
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

// A REVISE at the state's gate leaves the output in the variable: the state
// runs again, and the call it makes then can read what the call before it
// returned. The new output replaces it when that call succeeds, and the
// approved walk hands the new output on.
func TestAGatesReviseLeavesTheOutputInTheOutputVar(t *testing.T) {
	t.Parallel()
	answers := []string{"the first rows", "the second rows"}
	calls := 0
	tools := newRouteTools(map[string]toolFunc{"query": func(context.Context, map[string]interface{}) (*shuttle.Result, error) {
		calls++
		return &shuttle.Result{Success: true, Data: answers[calls-1]}, nil
	}})
	orch := routeOrchestrator(t, tools)
	pattern := func() *loomv1.WorkflowPattern {
		p := keepsMachine(t, "revised-output-var", true, okRoute)
		call := p.GetStateMachine().GetStates()["CALL"]
		call.GetTool().Args = argsOf(t, map[string]interface{}{"before": "before: {rows}"})
		call.HitlGate = &loomv1.HITLGate{PromptTemplate: "Go on? {{output}}"}
		return p
	}

	_, err := orch.ExecutePattern(context.Background(), pattern())
	var parked *WorkflowSuspended
	require.ErrorAs(t, err, &parked, "the gate parks the run")
	require.Equal(t, loomv1.SuspendReason_SUSPEND_REASON_GATE, parked.Checkpoint.GetSuspendReason(), "the park is the gate")
	assert.Equal(t, "the first rows", parked.Checkpoint.GetVars()["rows"], "the checkpoint has the first output")

	_, err = orch.ResumeWorkflow(context.Background(), pattern(), parked.Checkpoint,
		&loomv1.GateDecision{Action: loomv1.GateAction_GATE_ACTION_REVISE, Feedback: "ask again"})
	var again *WorkflowSuspended
	require.ErrorAs(t, err, &again, "the revised state runs again and parks at its gate")
	require.Equal(t, loomv1.SuspendReason_SUSPEND_REASON_GATE, again.Checkpoint.GetSuspendReason(), "the park is the gate")
	require.Len(t, tools.calls["query"], 2, "the state ran twice")
	assert.Equal(t, "before: {rows}", tools.calls["query"][0]["before"], "the first call ran before any output was kept")
	assert.Equal(t, "before: the first rows", tools.calls["query"][1]["before"], "the REVISE left the first output in the variable")
	assert.Equal(t, "the second rows", again.Checkpoint.GetVars()["rows"], "the second output replaces it")

	result, err := orch.ResumeWorkflow(context.Background(), pattern(), again.Checkpoint, approve())
	require.NoError(t, err, "the approved walk ends")
	assert.Equal(t, "DONE", result.GetMetadata()["terminal_state"], "the approved walk takes ok")
	require.Len(t, tools.calls["see_ok"], 1, "the state after CALL ran once")
	assert.Equal(t, "the second rows", tools.calls["see_ok"][0]["rows"], "the next state reads the second output")
	assert.Len(t, tools.calls["query"], 2, "the approved body does not run again")
}

// What a resume does after a state stopped on an output too large for its
// output_var, in both modes. The park is a step that could not run, so
// APPROVE and REVISE run the state again, and REJECT ends the run. The tool
// succeeded the first time, and a state that runs again calls it again: the
// park's error says so, because the decision is the person's. The engine
// keeps no way to go on from the first call.
func TestAResumeAfterAnOutputTooLargeRunsTheToolAgain(t *testing.T) {
	t.Parallel()
	large := strings.Repeat("r", MaxOutputVarBytes+1)
	for _, mode := range []struct {
		name          string
		status        bool
		keys          []string
		first, second string
		wantEnd       string
	}{
		{name: "status", status: true, keys: []string{okRoute, errorRoute}, first: large, second: "two rows", wantEnd: "DONE"},
		{name: "signal", keys: []string{errorRoute, "done"}, first: large + "\ndone", second: "two rows\ndone", wantEnd: "NAMED"},
	} {
		for _, decision := range []struct {
			name      string
			decision  *loomv1.GateDecision
			wantCalls int
			wantRuns  bool
		}{
			{name: "approve", decision: approve(), wantCalls: 2, wantRuns: true},
			{name: "revise", decision: &loomv1.GateDecision{Action: loomv1.GateAction_GATE_ACTION_REVISE, Feedback: "ask for fewer rows"}, wantCalls: 2, wantRuns: true},
			{name: "reject", decision: &loomv1.GateDecision{Action: loomv1.GateAction_GATE_ACTION_REJECT, Feedback: "stop here"}, wantCalls: 1},
		} {
			t.Run(mode.name+", "+decision.name, func(t *testing.T) {
				t.Parallel()
				answers := []string{mode.first, mode.second}
				calls := 0
				tools := newRouteTools(map[string]toolFunc{"query": func(context.Context, map[string]interface{}) (*shuttle.Result, error) {
					calls++
					return &shuttle.Result{Success: true, Data: answers[calls-1]}, nil
				}})
				orch := routeOrchestrator(t, tools)
				pattern := func() *loomv1.WorkflowPattern {
					return keepsMachine(t, "resume-large-"+mode.name+"-"+decision.name, mode.status, mode.keys...)
				}

				_, err := orch.ExecutePattern(context.Background(), pattern())
				var parked *WorkflowSuspended
				require.ErrorAs(t, err, &parked, "the run parks at the state")
				require.Equal(t, loomv1.SuspendReason_SUSPEND_REASON_ERROR, parked.Checkpoint.GetSuspendReason(), "the park is a step that could not run")
				assert.Contains(t, parked.Checkpoint.GetError(), "it was not stored. The tool ran and succeeded: running this state again calls it again",
					"the park's error says what a resume that runs the state again does")
				require.Len(t, tools.calls["query"], 1, "the tool ran once before the park")

				result, err := orch.ResumeWorkflow(context.Background(), pattern(), parked.Checkpoint, decision.decision)
				assert.Len(t, tools.calls["query"], decision.wantCalls, "how many times the tool ran after the decision")
				if !decision.wantRuns {
					var rejected *GateRejected
					require.ErrorAs(t, err, &rejected, "a REJECT ends the run")
					return
				}
				require.NoError(t, err, "the state runs again and the run ends")
				assert.Equal(t, mode.wantEnd, result.GetMetadata()["terminal_state"], "where the run ends")
				assert.Equal(t, mode.second, varsOf(t, result.GetMetadata()["vars"])["rows"], "the second output is kept")
			})
		}
	}
}

// In a machine with a manager, a state that stopped on an output too large is
// the step's escalation. The manager is told that the tool ran and succeeded
// and that running the state again calls it again. Its word for the step
// runs the state, and the tool, a second time.
func TestAManagerIsToldThatAnOutputTooLargeCameFromACallThatSucceeded(t *testing.T) {
	t.Parallel()
	for _, status := range []bool{true, false} {
		name := "signal"
		if status {
			name = "status"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			model := &byStep{says: map[string][]string{"MANAGE": {"once more\n" + `{"signal":"run"}`}}}
			answers := []string{strings.Repeat("r", MaxOutputVarBytes+1), "two rows\ndone"}
			calls := 0
			tools := newRouteTools(map[string]toolFunc{"bench": func(context.Context, map[string]interface{}) (*shuttle.Result, error) {
				calls++
				return &shuttle.Result{Success: true, Data: answers[calls-1]}, nil
			}})
			orch := routeOrchestrator(t, tools)
			orch.RegisterAgent("boss", machineAgent(t, "boss", machineStore(t), model))
			p := commanded("boss")
			p.WorkflowId = "managed-large-" + name
			run := p.GetStateMachine().States["RUN"]
			run.GetTool().OutputVar = "rows"
			if status {
				run.GetTool().RouteOn = loomv1.ToolRouteOn_TOOL_ROUTE_ON_STATUS
				run.Route = map[string]*loomv1.Transition{okRoute: to("FIN"), errorRoute: to("FIN")}
			}

			result, err := orch.ExecutePattern(context.Background(), p)
			require.NoError(t, err, "the manager's word runs the step again, and the run ends")
			assert.Equal(t, "FIN", result.GetMetadata()["terminal_state"], "where the run ends")
			told := model.told("MANAGE")
			require.Len(t, told, 1, "the manager was asked once: the stop did not take the error route")
			assert.Contains(t, told[0], "RUN could not run", "the manager is told that the step could not run")
			assert.Contains(t, told[0], "it was not stored. The tool ran and succeeded: running this state again calls it again",
				"the manager is told what sending the walk back to the step does")
			assert.Len(t, tools.calls["bench"], 2, "the manager's word ran the tool a second time")
		})
	}
}

// The state's span names the variable and the size of what was kept. For an
// output one byte over the bound the tool's span has ended as a success, so
// the state's span is the one that says why the state stopped: it records
// the error, the reason, the size and the bound, and names no route.
func TestAnOutputVarIsOnTheStatesSpan(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		output    string
		wantLarge bool
	}{
		{name: "an output that is kept", output: "12345"},
		{name: "an output one byte over the bound", output: strings.Repeat("r", MaxOutputVarBytes+1), wantLarge: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tracer := observability.NewMockTracer()
			core, logs := observer.New(zapcore.ErrorLevel)
			orch := NewOrchestrator(Config{PatternPolicy: PatternPolicy{Operator: true}, Logger: zap.New(core),
				Tracer: tracer, ToolExecutor: newRouteTools(map[string]toolFunc{"query": says(tc.output)})})
			_, err := orch.ExecutePattern(context.Background(), keepsMachine(t, "span-output-var", true, okRoute, errorRoute))
			refused := logs.FilterMessageSnippet("it was not stored").All()

			states := tracer.GetSpansByName("state_machine.state.CALL")
			require.Len(t, states, 1, "one span of the state")
			attrs := states[0].Attributes
			assert.Equal(t, "rows", attrs["state.output_var"], "the span names the variable")
			calls := tracer.GetSpansByName(toolAsBody)
			require.NotEmpty(t, calls, "the span of CALL's tool call")
			assert.NotEqual(t, observability.StatusError, calls[0].Status.Code, "the tool's span has no error: the tool succeeded")
			assert.NotContains(t, calls[0].Attributes, "tool.call_failed", "the tool's span marks no failed call")

			if !tc.wantLarge {
				assert.Empty(t, refused, "an output that is kept logs no error")
				require.NoError(t, err, "the run ends")
				assert.Equal(t, len(tc.output), attrs["state.output_var_bytes"], "the span has the size of what was kept")
				assert.NotContains(t, attrs, "state.output_var_max_bytes", "the bound is on the span of an output that was not kept")
				assert.NotContains(t, attrs, "state.refusal", "nothing was refused")
				assert.NotEqual(t, observability.StatusError, states[0].Status.Code, "the state's span has no error")
				return
			}
			var parked *WorkflowSuspended
			require.ErrorAs(t, err, &parked, "the run parks at the state")
			assert.Equal(t, observability.StatusError, states[0].Status.Code, "the state's span records the error")
			assert.Contains(t, states[0].Status.Message, "it was not stored", "the state's span says what happened")
			assert.Equal(t, refusalOutputTooLarge, attrs["state.refusal"], "the state's span says why the state stopped")
			assert.Equal(t, MaxOutputVarBytes+1, attrs["state.output_var_bytes"], "the state's span has the size of the output, under the name a kept output has")
			assert.Equal(t, MaxOutputVarBytes, attrs["state.output_var_max_bytes"], "the state's span has the bound")
			assert.NotContains(t, attrs, "state.output_bytes", "the size has one name")

			// The Error line has the size and the bound under the span's names.
			require.Len(t, refused, 1, "one Error line says that the output was not stored")
			fields := refused[0].ContextMap()
			assert.EqualValues(t, MaxOutputVarBytes+1, fields["output_var_bytes"], "the line has the size")
			assert.EqualValues(t, MaxOutputVarBytes, fields["output_var_max_bytes"], "the line has the bound")
			assert.Equal(t, "rows", fields["output_var"], "the line names the variable")
			assert.NotContains(t, fields, "output_bytes", "the size has the span's name")
			assert.NotContains(t, fields, "max_output_var_bytes", "the bound has the span's name")
			assert.NotContains(t, attrs, "state.reserved_route", "the state took no route")
		})
	}
}
