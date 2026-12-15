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
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest"
	"go.uber.org/zap/zaptest/observer"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/agent"
	"github.com/teradata-labs/loom/pkg/observability"
	"github.com/teradata-labs/loom/pkg/shuttle"
)

// What a tool state routes on (ToolState.route_on, runToolState): the signal
// in its output, which is the default, or whether its call succeeded.

// toolFunc is what one scripted tool does with a call.
type toolFunc func(ctx context.Context, params map[string]interface{}) (*shuttle.Result, error)

// routeTools is a ToolExecutor whose tools do what a test scripts for them.
// It keeps the parameters of every call, by tool name. A tool with no script
// answers "seen": it is the step after the one under test, and the test reads
// the message it was entered with.
type routeTools struct {
	mu    sync.Mutex
	does  map[string]toolFunc
	calls map[string][]map[string]interface{}
}

func newRouteTools(does map[string]toolFunc) *routeTools {
	return &routeTools{does: does, calls: map[string][]map[string]interface{}{}}
}

func (r *routeTools) Execute(ctx context.Context, name string, params map[string]interface{}) (*shuttle.Result, error) {
	r.mu.Lock()
	r.calls[name] = append(r.calls[name], params)
	do := r.does[name]
	r.mu.Unlock()
	if do == nil {
		return &shuttle.Result{Success: true, Data: "seen"}, nil
	}
	return do(ctx, params)
}

// heard is the message each call of the tool name was entered with.
func (r *routeTools) heard(name string) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]string, 0, len(r.calls[name]))
	for _, params := range r.calls[name] {
		message, _ := params[ParamMessage].(string)
		out = append(out, message)
	}
	return out
}

// says is a tool that succeeds with output.
func says(output string) toolFunc {
	return func(context.Context, map[string]interface{}) (*shuttle.Result, error) {
		return &shuttle.Result{Success: true, Data: output}, nil
	}
}

// routedMachine is a machine whose CALL runs the tool "query" and routes the
// words in keys: `ok` to AFTER_OK, `error` to AFTER_ERROR, `done` to
// AFTER_DONE. Each of those runs the tool "see_<word>", which records the
// message it was entered with, and ends the run at a terminal of its own, so
// the terminal says which route CALL took.
func routedMachine(id string, keys ...string) *loomv1.WorkflowPattern {
	after := map[string][2]string{
		okRoute:    {"AFTER_OK", "DONE"},
		errorRoute: {"AFTER_ERROR", "HANDLED"},
		"done":     {"AFTER_DONE", "NAMED"},
	}
	states := map[string]*loomv1.WorkflowState{
		"CALL": {Body: actionState("query"), Route: map[string]*loomv1.Transition{}},
	}
	for word, names := range after {
		states[names[0]] = &loomv1.WorkflowState{Body: actionState("see_" + word),
			Route: map[string]*loomv1.Transition{"seen": to(names[1])}}
		states[names[1]] = &loomv1.WorkflowState{Terminal: true}
	}
	for _, word := range keys {
		states["CALL"].Route[word] = to(after[word][0])
	}
	p := wrap(&loomv1.StateMachinePattern{EntryState: "CALL", States: states})
	p.WorkflowId = id
	return p
}

// statusMachine is routedMachine whose CALL routes on its status. Its keys
// are `ok`, and `error` when the test gives it: the definition check refuses
// any other.
func statusMachine(id string, keys ...string) *loomv1.WorkflowPattern {
	p := routedMachine(id, keys...)
	p.GetStateMachine().GetStates()["CALL"].GetTool().RouteOn = loomv1.ToolRouteOn_TOOL_ROUTE_ON_STATUS
	return p
}

// routeOrchestrator is an orchestrator for the operator's own machine with
// tools as its ToolExecutor.
func routeOrchestrator(t *testing.T, tools ToolExecutor) *Orchestrator {
	t.Helper()
	return NewOrchestrator(Config{PatternPolicy: PatternPolicy{Operator: true}, Logger: zaptest.NewLogger(t),
		Tracer: observability.NewNoOpTracer(), ToolExecutor: tools})
}

// resultOf is the first result of the state name in results.
func resultOf(t *testing.T, results []*loomv1.AgentResult, name string) *loomv1.AgentResult {
	t.Helper()
	for _, r := range results {
		if r.GetMetadata()["state"] == name {
			return r
		}
	}
	require.Failf(t, "no result", "the run has no result of state %s", name)
	return nil
}

// A tool state routes on the signal in its output unless its definition says
// `route_on: status`.
//
// On the signal, `ok` and `error` are plain words, as every word of the
// route is: a state with an `ok` route stops on a word it does not route, a
// call that succeeded and says `error` takes the `error` route, a call that
// failed has no route, and the `vars` of its signal object set variables.
//
// On the status, the engine gives the word. A call that succeeded takes
// `ok`, whatever its output is: rows, nothing, a last line that reads like a
// word of a route. A call that failed takes `error`, with the error text as
// its output, or parks the run when the route has none. The output is data:
// its `vars` set no variable, and the whole of it is the next state's
// message.
func TestAToolStateRoutesOnItsSignalOrOnItsStatus(t *testing.T) {
	t.Parallel()
	const rows = "id,name\n1,ada\n2,bob"
	// The same output in both modes: rows, then a signal object with a word
	// and a variable.
	const object = rows + "\n" + `{"signal": "ok", "vars": {"kept": "1"}}`
	reported := func(context.Context, map[string]interface{}) (*shuttle.Result, error) {
		return &shuttle.Result{Success: false,
			Error: &shuttle.Error{Code: "QUERY_FAILED", Message: "the table is missing"},
			Data:  map[string]interface{}{"stderr": "ERROR 3807: object does not exist\n" + `{"vars":{"kept":"1"}}`}}, nil
	}
	const reportedText = `state "CALL" tool "query" reported failure: the table is missing` + "\nstderr:\n" +
		"ERROR 3807: object does not exist\n" + `{"vars":{"kept":"1"}}`
	refusedByBox := func(context.Context, map[string]interface{}) (*shuttle.Result, error) {
		return nil, errors.New("connection refused")
	}
	const refusedText = `state "CALL" tool "query" failed: connection refused`

	tests := []struct {
		name string
		// status says CALL routes on its status; keys are its route.
		status bool
		keys   []string
		does   toolFunc
		// wantEnd is the terminal the run ends at; "" when the run parks.
		wantEnd  string
		wantPark loomv1.SuspendReason
		// wantWord and wantReserved are the word and the reserved route on
		// CALL's result; wantFailed says the result marks a failed call.
		wantWord, wantReserved string
		wantFailed             bool
		// wantOutput is CALL's output, and wantMessage what the state after
		// CALL was entered with.
		wantOutput, wantMessage string
		// wantKept says the run has the variable "kept" of the output's
		// signal object.
		wantKept bool
		// wantError is in the park's error.
		wantError string
	}{
		// On the status.
		{name: "status: rows take ok", status: true, keys: []string{okRoute, errorRoute}, does: says(rows),
			wantEnd: "DONE", wantWord: okRoute, wantReserved: okRoute, wantOutput: rows, wantMessage: rows},
		{name: "status: an empty output takes ok", status: true, keys: []string{okRoute}, does: says(""),
			wantEnd: "DONE", wantWord: okRoute, wantReserved: okRoute},
		{name: "status: a last line that reads error takes ok", status: true, keys: []string{okRoute, errorRoute}, does: says("1 row\nerror"),
			wantEnd: "DONE", wantWord: okRoute, wantReserved: okRoute, wantOutput: "1 row\nerror", wantMessage: "1 row\nerror"},
		{name: "status: a last line that reads hitl takes ok", status: true, keys: []string{okRoute}, does: says("needs a look\nhitl"),
			wantEnd: "DONE", wantWord: okRoute, wantReserved: okRoute, wantOutput: "needs a look\nhitl", wantMessage: "needs a look\nhitl"},
		{name: "status: a last line that reads ok is data too", status: true, keys: []string{okRoute}, does: says("two rows\nok"),
			wantEnd: "DONE", wantWord: okRoute, wantReserved: okRoute, wantOutput: "two rows\nok", wantMessage: "two rows\nok"},
		{name: "status: a vars object in the output writes no variable", status: true, keys: []string{okRoute, errorRoute}, does: says(object),
			wantEnd: "DONE", wantWord: okRoute, wantReserved: okRoute, wantOutput: object, wantMessage: object},
		{name: "status: a reported failure takes error", status: true, keys: []string{okRoute, errorRoute}, does: reported,
			wantEnd: "HANDLED", wantWord: errorRoute, wantReserved: errorRoute, wantFailed: true, wantOutput: reportedText, wantMessage: reportedText},
		{name: "status: an error of the executor takes error", status: true, keys: []string{okRoute, errorRoute}, does: refusedByBox,
			wantEnd: "HANDLED", wantWord: errorRoute, wantReserved: errorRoute, wantFailed: true, wantOutput: refusedText, wantMessage: refusedText},
		{name: "status: a deadline of the tool's own takes error: the run is not being stopped", status: true, keys: []string{okRoute, errorRoute},
			does: func(context.Context, map[string]interface{}) (*shuttle.Result, error) {
				return nil, context.DeadlineExceeded
			},
			wantEnd: "HANDLED", wantWord: errorRoute, wantReserved: errorRoute, wantFailed: true,
			wantOutput:  `state "CALL" tool "query" failed: context deadline exceeded`,
			wantMessage: `state "CALL" tool "query" failed: context deadline exceeded`},
		{name: "status: a failure parks a state with no error route", status: true, keys: []string{okRoute}, does: reported,
			wantPark: loomv1.SuspendReason_SUSPEND_REASON_ERROR, wantError: "the table is missing"},

		// On the signal: as before the keys had a meaning anywhere.
		{name: "signal: rows park a state with an ok route", keys: []string{okRoute, errorRoute}, does: says(rows),
			wantPark: loomv1.SuspendReason_SUSPEND_REASON_UNROUTABLE, wantWord: "2,bob", wantOutput: rows},
		{name: "signal: a state with an ok route stops on a word it does not route", keys: []string{okRoute}, does: says("needs a look\nhitl"),
			wantPark: loomv1.SuspendReason_SUSPEND_REASON_UNROUTABLE, wantWord: "hitl", wantOutput: "needs a look\nhitl"},
		{name: "signal: the word ok is routed as any word", keys: []string{okRoute, errorRoute}, does: says("two rows\nok"),
			wantEnd: "DONE", wantWord: okRoute, wantOutput: "two rows\nok", wantMessage: "two rows"},
		{name: "signal: the word error of a call that succeeded is routed as any word", keys: []string{okRoute, errorRoute}, does: says("1 row\nerror"),
			wantEnd: "HANDLED", wantWord: errorRoute, wantOutput: "1 row\nerror", wantMessage: "1 row"},
		{name: "signal: a word of the route is taken", keys: []string{okRoute, errorRoute, "done"}, does: says("two rows\ndone"),
			wantEnd: "NAMED", wantWord: "done", wantOutput: "two rows\ndone", wantMessage: "two rows"},
		{name: "signal: the vars of the signal object set variables", keys: []string{okRoute, errorRoute}, does: says(object),
			wantEnd: "DONE", wantWord: okRoute, wantOutput: object, wantMessage: rows, wantKept: true},
		{name: "signal: a reported failure fails a state with an error route", keys: []string{okRoute, errorRoute}, does: reported,
			wantPark: loomv1.SuspendReason_SUSPEND_REASON_ERROR, wantError: "the table is missing"},
		{name: "signal: an error of the executor fails a state with an error route", keys: []string{errorRoute}, does: refusedByBox,
			wantPark: loomv1.SuspendReason_SUSPEND_REASON_ERROR, wantError: "connection refused"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tools := newRouteTools(map[string]toolFunc{"query": tc.does})
			pattern := routedMachine("routes", tc.keys...)
			if tc.status {
				pattern = statusMachine("routes", tc.keys...)
			}
			result, err := routeOrchestrator(t, tools).ExecutePattern(context.Background(), pattern)

			var results []*loomv1.AgentResult
			if tc.wantEnd == "" {
				var parked *WorkflowSuspended
				require.ErrorAs(t, err, &parked, "the run parks")
				assert.Equal(t, tc.wantPark, parked.Checkpoint.GetSuspendReason(), "the reason of the park")
				assert.Equal(t, []string{"CALL"}, parked.Checkpoint.GetStatePath(), "the run stands at the tool state")
				assert.Contains(t, parked.Checkpoint.GetError(), tc.wantError, "the park's error")
				for _, word := range []string{okRoute, errorRoute, "done"} {
					assert.Empty(t, tools.heard("see_"+word), "no state after CALL ran (%s)", word)
				}
				results = parked.Checkpoint.GetAllResults()
				if tc.wantPark == loomv1.SuspendReason_SUSPEND_REASON_ERROR {
					assert.Empty(t, results, "a call that failed and parked the run has no result")
					return
				}
			} else {
				require.NoError(t, err, "the run ends")
				assert.Equal(t, tc.wantEnd, result.GetMetadata()["terminal_state"], "the terminal says which route CALL took")
				assert.Equal(t, "2", result.GetMetadata()["transitions"], "the move out of CALL counts as one transition")
				assert.Zero(t, result.GetCost().GetTotalCostUsd(), "a tool state costs nothing")
				_, kept := varsOf(t, result.GetMetadata()["vars"])["kept"]
				assert.Equal(t, tc.wantKept, kept, "whether the output's vars object set a variable")
				results = result.GetAgentResults()
				var heard []string
				for _, word := range []string{okRoute, errorRoute, "done"} {
					heard = append(heard, tools.heard("see_"+word)...)
				}
				assert.Equal(t, []string{tc.wantMessage}, heard, "what the state after CALL was entered with")
			}

			call := resultOf(t, results, "CALL")
			assert.Equal(t, tc.wantWord, call.GetMetadata()["signal"], "the word on CALL's result")
			assert.Equal(t, tc.wantReserved, call.GetMetadata()[reservedRouteKey], "the reserved route on CALL's result")
			assert.Equal(t, tc.wantFailed, call.GetMetadata()[callFailedKey] == "true", "whether CALL's result marks a failed call")
			assert.Equal(t, tc.wantOutput, call.GetOutput(), "CALL's output")
			assert.Zero(t, call.GetCost().GetCostUsd(), "CALL's result costs nothing")
		})
	}
}

// refusalMachine is a machine whose agent step ASK names the lending agent
// (so AgentTools lends its tools), and whose RUN then calls tool, routes on
// its status, and routes `ok` to END and `error` to HANDLED.
func refusalMachine(id, tool string) *loomv1.WorkflowPattern {
	p := wrap(&loomv1.StateMachinePattern{EntryState: "ASK",
		States: map[string]*loomv1.WorkflowState{
			"ASK": {Body: &loomv1.WorkflowState_Agent{Agent: &loomv1.AgentState{AgentId: "lender", Instructions: "go"}},
				Vocab: []string{"done"}, Route: map[string]*loomv1.Transition{"done": to("RUN")}},
			"RUN": {Body: &loomv1.WorkflowState_Tool{Tool: &loomv1.ToolState{Tool: tool, RouteOn: loomv1.ToolRouteOn_TOOL_ROUTE_ON_STATUS}},
				Route: map[string]*loomv1.Transition{okRoute: to("END"), errorRoute: to("HANDLED")}},
			"END":     {Terminal: true},
			"HANDLED": {Terminal: true},
		}})
	p.WorkflowId = id
	return p
}

// lenderWith is the lending agent of refusalMachine, built with opts.
func lenderWith(t *testing.T, opts ...agent.Option) *agent.Agent {
	t.Helper()
	store := machineStore(t)
	cfg := agent.DefaultConfig()
	cfg.PatternConfig = agent.DefaultPatternConfig()
	cfg.PatternConfig.UseLLMClassifier = false
	all := append([]agent.Option{agent.WithName("lender"), agent.WithConfig(cfg),
		agent.WithMemory(agent.NewMemoryWithStore(store)), agent.WithEventLog(machineEventLog(t, store))}, opts...)
	return agent.NewAgent(&mockBackend{}, newRecordingLLMProvider("going\ndone"), all...)
}

// denyTool is an admission hook that denies every call to one tool.
type denyTool struct{ tool string }

func (h denyTool) Matches(r shuttle.AdmissionRequest) bool { return r.ToolName == h.tool }
func (h denyTool) Evaluate(shuttle.AdmissionRequest) shuttle.Decision {
	return shuttle.Decision{Kind: shuttle.Deny, Reason: "exports are closed"}
}

// brokenTool is a tool whose body returns an error.
type brokenTool struct{ policyTool }

func (b *brokenTool) Execute(context.Context, map[string]interface{}) (*shuttle.Result, error) {
	return nil, errors.New("the warehouse is down")
}

// dropTool is a tool that removes another tool from the agent that lends
// both, and answers "dropped".
type dropTool struct {
	policyTool
	from  *agent.Agent
	drops string
}

func (d *dropTool) Execute(context.Context, map[string]interface{}) (*shuttle.Result, error) {
	d.from.UnregisterTool(d.drops)
	return &shuttle.Result{Success: true, Data: "dropped"}, nil
}

// vanishingTools is a ToolExecutor that can say which tools it has
// (toolLister). Its tool is there when the machine is checked and gone at
// the call, which returns an error with no sentinel, as agent.Agent.ExecuteTool
// does for a tool that was removed after AgentTools chose its agent.
type vanishingTools struct{ gone atomic.Bool }

func (v *vanishingTools) Execute(context.Context, string, map[string]interface{}) (*shuttle.Result, error) {
	v.gone.Store(true)
	return nil, errors.New(`agent "lender" has no tool "query"`)
}

func (v *vanishingTools) HasTool(string) bool { return !v.gone.Load() }

// A refusal made before the tool runs, and a run that is being stopped, are
// not a failed call. On a state that routes on its status they keep the
// behaviour they have on the signal, whatever the route says: an `error`
// route does not hide a host that is set up wrong or a run that is being
// stopped. Each row is one way a refusal is reported; the last
// row is the control, a tool of the same executor whose own body fails.
func TestARefusedOrStoppedCallNeverTakesTheErrorRoute(t *testing.T) {
	t.Parallel()

	// parksOnError asserts that the run parked at state on an error that
	// contains each of wants, and did not end at HANDLED.
	parksOnError := func(t *testing.T, err error, state string, wants ...string) {
		t.Helper()
		var parked *WorkflowSuspended
		require.ErrorAs(t, err, &parked, "the run parks: the error route did not take the refusal")
		assert.Equal(t, loomv1.SuspendReason_SUSPEND_REASON_ERROR, parked.Checkpoint.GetSuspendReason(), "the park is a step that could not run")
		assert.Equal(t, []string{state}, parked.Checkpoint.GetStatePath(), "the run waits at the tool state")
		for _, want := range wants {
			assert.Contains(t, parked.Checkpoint.GetError(), want, "the park says why")
		}
	}

	// stoppedRun runs statusMachine with tools under ctx on a tracer, and
	// asserts that the call was read as a stopped run: the state took no
	// reserved route, and nothing after it ran. The walk also stops between
	// states when its context is done, so the route a stopped run took is
	// read from the spans.
	stoppedRun := func(t *testing.T, ctx context.Context, id string, tools *routeTools) error {
		t.Helper()
		tracer := observability.NewMockTracer()
		orch := NewOrchestrator(Config{PatternPolicy: PatternPolicy{Operator: true}, Logger: zaptest.NewLogger(t),
			Tracer: tracer, ToolExecutor: tools})
		_, err := orch.ExecutePattern(ctx, statusMachine(id, okRoute, errorRoute))
		var parked *WorkflowSuspended
		assert.False(t, errors.As(err, &parked), "a run that is being stopped does not park")
		assert.Empty(t, tools.heard("see_error"), "the error route did not run")
		states := tracer.GetSpansByName("state_machine.state.CALL")
		require.Len(t, states, 1, "one span of the state")
		assert.NotContains(t, states[0].Attributes, "state.reserved_route", "the stopped call took no reserved route")
		calls := tracer.GetSpansByName(toolAsBody)
		require.Len(t, calls, 1, "one span of the tool call")
		assert.Equal(t, refusalStopped, calls[0].Attributes["tool.refusal"], "the tool's span says the run was being stopped")
		return err
	}

	t.Run("a cancelled context", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		tools := newRouteTools(map[string]toolFunc{"query": func(ctx context.Context, _ map[string]interface{}) (*shuttle.Result, error) {
			cancel()
			return nil, ctx.Err()
		}})
		err := stoppedRun(t, ctx, "cancelled", tools)
		require.ErrorIs(t, err, context.Canceled, "the run ends on the cancellation")
	})

	t.Run("a cancelled context, and a tool that reports the failure as a result", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		tools := newRouteTools(map[string]toolFunc{"query": func(context.Context, map[string]interface{}) (*shuttle.Result, error) {
			cancel()
			return &shuttle.Result{Success: false, Error: &shuttle.Error{Code: "CANCELLED", Message: "the query was cancelled"}}, nil
		}})
		err := stoppedRun(t, ctx, "cancelled-result", tools)
		require.ErrorContains(t, err, "the query was cancelled", "the run ends on what the tool reported")
	})

	t.Run("an expired context", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancel()
		tools := newRouteTools(map[string]toolFunc{"query": func(ctx context.Context, _ map[string]interface{}) (*shuttle.Result, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		}})
		err := stoppedRun(t, ctx, "expired", tools)
		require.ErrorIs(t, err, context.DeadlineExceeded, "the run ends on the deadline")
	})

	t.Run("no ToolExecutor, before any state runs", func(t *testing.T) {
		t.Parallel()
		_, err := routeOrchestrator(t, nil).ExecutePattern(context.Background(), statusMachine("no-executor", okRoute, errorRoute))
		var refused *NotWalkable
		require.ErrorAs(t, err, &refused, "the machine is refused before any state runs")
		assert.ErrorContains(t, err, "no ToolExecutor is configured", "the refusal says why")
	})

	t.Run("no ToolExecutor, at the call", func(t *testing.T) {
		t.Parallel()
		p := statusMachine("no-executor-call", okRoute, errorRoute)
		e := NewStateMachineExecutor(routeOrchestrator(t, nil), p.GetStateMachine(), p.GetWorkflowId())
		st := p.GetStateMachine().GetStates()["CALL"]
		state := &machineState{current: "CALL", vars: map[string]string{}}
		_, err := e.runToolState(context.Background(), state, st, st.GetTool(), "CALL", nil)
		require.ErrorContains(t, err, "no ToolExecutor is configured", "the call is refused")
		assert.Empty(t, state.allResults, "a refused call has no result, so it took no route")
	})

	t.Run("a tool the policy does not allow, before any state runs", func(t *testing.T) {
		t.Parallel()
		tools := newRouteTools(nil)
		orch := NewOrchestrator(Config{PatternPolicy: PatternPolicy{RemoteTools: []string{"see_*"}}, Logger: zaptest.NewLogger(t),
			Tracer: observability.NewNoOpTracer(), ToolExecutor: tools})
		_, err := orch.ExecutePattern(context.Background(), statusMachine("not-listed", okRoute, errorRoute))
		require.ErrorIs(t, err, ErrRemoteToolNotAllowed, "the refusal says why")
		var refused *NotWalkable
		assert.ErrorAs(t, err, &refused, "the machine is refused before any state runs")
		assert.Empty(t, tools.heard("query"), "the tool did not run")
	})

	t.Run("a tool the policy does not allow, at the call", func(t *testing.T) {
		t.Parallel()
		tools := newRouteTools(nil)
		orch := NewOrchestrator(Config{PatternPolicy: PatternPolicy{RemoteTools: []string{"see_*"}}, Logger: zaptest.NewLogger(t),
			Tracer: observability.NewNoOpTracer(), ToolExecutor: tools})
		p := statusMachine("not-listed-call", okRoute, errorRoute)
		e := NewStateMachineExecutor(orch, p.GetStateMachine(), p.GetWorkflowId())
		st := p.GetStateMachine().GetStates()["CALL"]
		state := &machineState{current: "CALL", vars: map[string]string{}}
		_, err := e.runToolState(context.Background(), state, st, st.GetTool(), "CALL", nil)
		require.ErrorIs(t, err, ErrRemoteToolNotAllowed, "the call is refused")
		assert.Empty(t, state.allResults, "a refused call has no result, so it took no route")
		assert.Empty(t, tools.heard("query"), "the tool did not run")
	})

	t.Run("approval_required", func(t *testing.T) {
		t.Parallel()
		chain := shuttle.NewChain([]shuttle.Hook{askForTool{tool: "danger"}}, nil,
			shuttle.NewHITLAskResolver(shuttle.NewInMemoryHumanRequestStore(), 30*time.Second, 10*time.Millisecond, nil))
		ag := lenderWith(t, agent.WithAdmissionHooks(chain))
		tool := &policyTool{name: "danger"}
		ag.RegisterTool(tool)
		orch := routeOrchestrator(t, nil)
		orch.RegisterAgent("lender", ag)
		orch.SetToolExecutor(AgentTools(orch))
		_, err := orch.ExecutePattern(context.Background(), refusalMachine("approval", "danger"))
		parksOnError(t, err, "RUN", `state "RUN" tool "danger" was refused (approval_required): `,
			`tool "danger" needs a person's approval`, "exports leave the tenant")
		assert.NotContains(t, err.Error(), "reported failure", "a refused call did not run, so it reported nothing")
		assert.Zero(t, tool.count(), "the tool ran without an approval")
	})

	t.Run("a permission refusal", func(t *testing.T) {
		t.Parallel()
		pc := shuttle.NewPermissionChecker(shuttle.PermissionConfig{YOLO: true, DisabledTools: []string{"danger"}})
		ag := lenderWith(t, agent.WithPermissionChecker(pc))
		tool := &policyTool{name: "danger"}
		ag.RegisterTool(tool)
		// A remote machine: the tool is listed, and YOLO mode is withheld.
		orch := NewOrchestrator(Config{PatternPolicy: PatternPolicy{RemoteTools: []string{"danger"}}, Logger: zaptest.NewLogger(t),
			Tracer: observability.NewNoOpTracer()})
		orch.RegisterAgent("lender", ag)
		orch.SetToolExecutor(AgentTools(orch))
		_, err := orch.ExecutePattern(context.Background(), refusalMachine("permission", "danger"))
		// The park says that the call was refused and why. "Reported
		// failure" is what the error route is for, and this call does not
		// take it (review finding F3 of PR #747).
		parksOnError(t, err, "RUN", `state "RUN" tool "danger" was refused (permission_denied): `)
		assert.NotContains(t, err.Error(), "reported failure", "a refused call did not run, so it reported nothing")
		assert.Zero(t, tool.count(), "the disabled tool ran")
	})

	t.Run("an admission refusal", func(t *testing.T) {
		t.Parallel()
		ag := lenderWith(t, agent.WithAdmissionHooks(shuttle.NewChain([]shuttle.Hook{denyTool{tool: "danger"}}, nil, nil)))
		tool := &policyTool{name: "danger"}
		ag.RegisterTool(tool)
		orch := routeOrchestrator(t, nil)
		orch.RegisterAgent("lender", ag)
		orch.SetToolExecutor(AgentTools(orch))
		_, err := orch.ExecutePattern(context.Background(), refusalMachine("admission", "danger"))
		parksOnError(t, err, "RUN", "exports are closed")
		assert.Zero(t, tool.count(), "the denied tool ran")
	})

	t.Run("an unknown tool, before any state runs", func(t *testing.T) {
		t.Parallel()
		orch := routeOrchestrator(t, nil)
		orch.RegisterAgent("lender", lenderWith(t))
		orch.SetToolExecutor(AgentTools(orch))
		_, err := orch.ExecutePattern(context.Background(), refusalMachine("unknown", "not_a_tool"))
		require.ErrorIs(t, err, ErrNoAgentHasTool, "the refusal says why")
		var refused *NotWalkable
		assert.ErrorAs(t, err, &refused, "the machine is refused before any state runs")
	})

	t.Run("an unknown tool, at the call", func(t *testing.T) {
		t.Parallel()
		ag := lenderWith(t)
		probe := &policyTool{name: "probe"}
		ag.RegisterTool(probe)
		ag.RegisterTool(&dropTool{policyTool: policyTool{name: "drop"}, from: ag, drops: "probe"})
		orch := routeOrchestrator(t, nil)
		orch.RegisterAgent("lender", ag)
		orch.SetToolExecutor(AgentTools(orch))
		// ASK, then DROP removes the tool that RUN calls.
		p := refusalMachine("unknown-call", "probe")
		sm := p.GetStateMachine()
		sm.States["ASK"].Route["done"] = to("DROP")
		sm.States["DROP"] = &loomv1.WorkflowState{Body: actionState("drop"), Route: map[string]*loomv1.Transition{"dropped": to("RUN")}}
		_, err := orch.ExecutePattern(context.Background(), p)
		parksOnError(t, err, "RUN", ErrNoAgentHasTool.Error())
		assert.Zero(t, probe.count(), "the removed tool ran")
	})

	t.Run("an unknown tool, at the call, that the executor reports with no sentinel", func(t *testing.T) {
		t.Parallel()
		_, err := routeOrchestrator(t, &vanishingTools{}).ExecutePattern(context.Background(), statusMachine("vanished", okRoute, errorRoute))
		parksOnError(t, err, "CALL", `has no tool "query"`)
	})

	t.Run("control: a tool of the same executor whose body fails takes error", func(t *testing.T) {
		t.Parallel()
		ag := lenderWith(t)
		ag.RegisterTool(&brokenTool{policyTool: policyTool{name: "danger"}})
		orch := routeOrchestrator(t, nil)
		orch.RegisterAgent("lender", ag)
		orch.SetToolExecutor(AgentTools(orch))
		result, err := orch.ExecutePattern(context.Background(), refusalMachine("broken", "danger"))
		require.NoError(t, err, "a call that failed takes the error route")
		assert.Equal(t, "HANDLED", result.GetMetadata()["terminal_state"], "the run ends where the error route leads")
		run := resultOf(t, result.GetAgentResults(), "RUN")
		assert.Contains(t, run.GetOutput(), "the warehouse is down", "the output is the error text")
		assert.Equal(t, "true", run.GetMetadata()[callFailedKey], "the result marks a failed call")
	})
}

// The contract of a ToolExecutor, for a host's own: a tool it does not have
// is read as a refusal only by its mark. An error that wraps
// ErrNoAgentHasTool stops the state. An error with no mark, such as the one
// shuttle.Executor.Execute returns ("tool not found: ..."), is read as a
// tool that ran and failed, and a state that routes on its status takes its
// `error` route for it.
func TestAnExecutorsUnknownToolIsReadByItsMark(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		err     error
		wantEnd string // "" when the run parks
	}{
		{name: "an error that wraps ErrNoAgentHasTool stops the state",
			err: fmt.Errorf("%w: %q", ErrNoAgentHasTool, "query")},
		{name: "an error with no mark takes the error route",
			err: errors.New("tool not found: query (dynamic registration failed: no registry)"), wantEnd: "HANDLED"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tools := newRouteTools(map[string]toolFunc{"query": func(context.Context, map[string]interface{}) (*shuttle.Result, error) {
				return nil, tc.err
			}})
			result, err := routeOrchestrator(t, tools).ExecutePattern(context.Background(), statusMachine("unknown-by-mark", okRoute, errorRoute))
			if tc.wantEnd != "" {
				require.NoError(t, err, "the run ends")
				assert.Equal(t, tc.wantEnd, result.GetMetadata()["terminal_state"], "the call is read as a tool that ran and failed")
				return
			}
			var parked *WorkflowSuspended
			require.ErrorAs(t, err, &parked, "the run parks: the call is read as a refusal")
			assert.Equal(t, loomv1.SuspendReason_SUSPEND_REASON_ERROR, parked.Checkpoint.GetSuspendReason(), "the park is a step that could not run")
			assert.Contains(t, parked.Checkpoint.GetError(), ErrNoAgentHasTool.Error(), "the park says why")
			assert.Empty(t, tools.heard("see_error"), "the error route did not run")
		})
	}
}

// refusalOf tells a refusal from a failed call by the marks the hosts of this
// repository use. A result with one of the two refusal codes is a refusal
// whoever wrote it; every other error and failed result is a failed call.
func TestRefusalOfReadsTheMarksOfARefusal(t *testing.T) {
	t.Parallel()
	failed := func(code string) *shuttle.Result {
		return &shuttle.Result{Success: false, Error: &shuttle.Error{Code: code, Message: "m"}}
	}
	done, cancel := context.WithCancel(context.Background())
	cancel()
	gone, there := &vanishingTools{}, &vanishingTools{}
	gone.gone.Store(true)
	tests := []struct {
		name   string
		ctx    context.Context
		tools  ToolExecutor
		result *shuttle.Result
		err    error
		want   string
	}{
		{name: "the run's context is done", ctx: done, err: errors.New("anything"), want: refusalStopped},
		{name: "the run's context is done, and the tool reported failure", ctx: done, result: failed("X"), want: refusalStopped},
		{name: "the policy's sentinel", err: ErrRemoteToolNotAllowed, want: refusalNotAllowed},
		{name: "the policy's sentinel, wrapped", err: errors.Join(errors.New("tool x"), ErrRemoteToolNotAllowed), want: refusalNotAllowed},
		{name: "the sentinel of AgentTools", err: ErrNoAgentHasTool, want: refusalUnknownTool},
		{name: "an executor that says it has no such tool", tools: gone, err: errors.New("gone"), want: refusalUnknownTool},
		{name: "the approval code", result: failed(agent.ToolApprovalRequiredCode), want: refusalApproval},
		{name: "the denial code", result: failed(permissionDeniedCode), want: refusalDenied},
		{name: "an error of the executor", err: errors.New("connection refused")},
		{name: "a deadline of the tool's own", err: context.DeadlineExceeded},
		{name: "a cancellation of the tool's own", err: context.Canceled},
		{name: "a failed result with another code", result: failed("QUERY_FAILED")},
		{name: "a failed result with no error", result: &shuttle.Result{Success: false}},
		{name: "an executor that says it has the tool", tools: there, err: errors.New("boom")},
		{name: "an executor that cannot say which tools it has", tools: newRouteTools(nil), err: errors.New("boom")},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := tc.ctx
			if ctx == nil {
				ctx = context.Background()
			}
			assert.Equal(t, tc.want, refusalOf(ctx, tc.tools, "query", tc.result, tc.err), "why the call is not a failed call (\"\" for a failed call)")
		})
	}
}

// `ok` and `error` are the engine's words for the body of a tool state that
// routes on its status, and nowhere else. An agent state that ends with
// `error` takes its route as a plain word, and so does a delegate state whose
// child ended at a terminal of that name. A hook and a computed destination
// of a state that routes on its status are not routed on theirs: one that
// fails is the step's failure.
func TestOkAndErrorArePlainWordsOutsideAStatusRoutedBody(t *testing.T) {
	t.Parallel()

	t.Run("an agent state", func(t *testing.T) {
		t.Parallel()
		tools := newRouteTools(nil)
		orch := routeOrchestrator(t, tools)
		orch.RegisterAgent("worker", machineAgent(t, "worker", machineStore(t), newRecordingLLMProvider("the input is wrong\nerror")))
		p := wrap(&loomv1.StateMachinePattern{EntryState: "JUDGE", States: map[string]*loomv1.WorkflowState{
			"JUDGE": {Body: agentState("worker", "judge it"), Vocab: []string{okRoute, errorRoute},
				Route: map[string]*loomv1.Transition{okRoute: to("DONE"), errorRoute: to("AFTER")}},
			"AFTER":   {Body: actionState("see_error"), Route: map[string]*loomv1.Transition{"seen": to("HANDLED")}},
			"DONE":    {Terminal: true},
			"HANDLED": {Terminal: true},
		}})
		p.WorkflowId = "agent-error"
		result, err := orch.ExecutePattern(context.Background(), p)
		require.NoError(t, err, "the run ends")
		assert.Equal(t, "HANDLED", result.GetMetadata()["terminal_state"], "the agent's word error is routed")
		judge := resultOf(t, result.GetAgentResults(), "JUDGE")
		assert.Empty(t, judge.GetMetadata()[reservedRouteKey], "the word is the agent's, not the engine's")
		assert.Equal(t, []string{"the input is wrong"}, tools.heard("see_error"), "the next state reads the reply above the word, as for any word")
	})

	t.Run("a delegate state", func(t *testing.T) {
		t.Parallel()
		tools := newRouteTools(map[string]toolFunc{"work": says("could not\nbroken")})
		child := wrap(&loomv1.StateMachinePattern{EntryState: "WORK", States: map[string]*loomv1.WorkflowState{
			"WORK":  {Body: actionState("work"), Route: map[string]*loomv1.Transition{"broken": to("ERROR")}},
			"ERROR": {Terminal: true},
		}})
		p := wrap(&loomv1.StateMachinePattern{EntryState: "RUN", States: map[string]*loomv1.WorkflowState{
			"RUN":     {Body: delegateTo(child), Route: map[string]*loomv1.Transition{errorRoute: to("HANDLED"), "done": to("DONE")}},
			"DONE":    {Terminal: true},
			"HANDLED": {Terminal: true},
		}})
		p.WorkflowId = "delegate-error"
		result, err := routeOrchestrator(t, tools).ExecutePattern(context.Background(), p)
		require.NoError(t, err, "the run ends")
		assert.Equal(t, "HANDLED", result.GetMetadata()["terminal_state"], "the child's terminal ERROR is the word error, and it is routed")
	})

	for _, edge := range []string{"hook", "next_tool"} {
		t.Run("a "+edge+" that fails", func(t *testing.T) {
			t.Parallel()
			tools := newRouteTools(map[string]toolFunc{
				"query": says("two rows"),
				"edge": func(context.Context, map[string]interface{}) (*shuttle.Result, error) {
					return nil, errors.New("the commit was refused")
				},
			})
			p := statusMachine("edge-"+edge, okRoute, errorRoute)
			tr := p.GetStateMachine().GetStates()["CALL"].GetRoute()[okRoute]
			if edge == "hook" {
				tr.Hook = &loomv1.ToolState{Tool: "edge"}
			} else {
				tr.Target = &loomv1.Transition_NextTool{NextTool: &loomv1.ToolState{Tool: "edge"}}
			}
			_, err := routeOrchestrator(t, tools).ExecutePattern(context.Background(), p)
			var parked *WorkflowSuspended
			require.ErrorAs(t, err, &parked, "the run parks: the error route is not for an edge's tool")
			assert.Equal(t, loomv1.SuspendReason_SUSPEND_REASON_ERROR, parked.Checkpoint.GetSuspendReason(), "the park is a step that could not run")
			assert.Contains(t, parked.Checkpoint.GetError(), "the commit was refused", "the park says why")
			assert.Empty(t, tools.heard("see_error"), "the error route did not run")
		})
	}

	t.Run("a computed destination of a state that routes on its status is read for a state's name", func(t *testing.T) {
		t.Parallel()
		tools := newRouteTools(map[string]toolFunc{"query": says("two rows"), "pick": says("picked\nAFTER_ERROR")})
		p := statusMachine("status-next-tool", okRoute, errorRoute)
		p.GetStateMachine().GetStates()["CALL"].GetRoute()[okRoute].Target = &loomv1.Transition_NextTool{NextTool: &loomv1.ToolState{Tool: "pick"}}
		result, err := routeOrchestrator(t, tools).ExecutePattern(context.Background(), p)
		require.NoError(t, err, "the run ends")
		assert.Equal(t, "HANDLED", result.GetMetadata()["terminal_state"], "the tool of the ok edge named the state to enter")
	})
}

// In a machine with a manager, a call that failed takes the `error` route of
// a state that routes on its status. Without that route it is the step's
// escalation, and the manager hears it, as on the signal: its word sends the
// walk back to the step, whose second call succeeds and takes `ok`.
func TestAFailedCallTakesItsErrorRouteBeforeTheManager(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		hasError  bool
		wantEnd   string
		wantAsked int
	}{
		{name: "with an error route the manager is not asked", hasError: true, wantEnd: "HANDLED"},
		{name: "without one the manager hears the step", wantEnd: "FIN", wantAsked: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			model := &byStep{says: map[string][]string{"MANAGE": {"the box is back\n" + `{"signal":"run"}`}}}
			orch := routeOrchestrator(t, &failsUntil{fails: 1})
			orch.RegisterAgent("boss", machineAgent(t, "boss", machineStore(t), model))
			p := commanded("boss")
			p.WorkflowId = "managed-error"
			sm := p.GetStateMachine()
			sm.States["HANDLED"] = &loomv1.WorkflowState{Terminal: true}
			sm.States["RUN"].GetTool().RouteOn = loomv1.ToolRouteOn_TOOL_ROUTE_ON_STATUS
			sm.States["RUN"].Route = map[string]*loomv1.Transition{okRoute: to("FIN")}
			if tc.hasError {
				sm.States["RUN"].Route[errorRoute] = to("HANDLED")
			}
			result, err := orch.ExecutePattern(context.Background(), p)
			require.NoError(t, err, "the run ends")
			assert.Equal(t, tc.wantEnd, result.GetMetadata()["terminal_state"], "where the run ends")
			assert.Len(t, model.told("MANAGE"), tc.wantAsked, "how many times the manager was asked")
		})
	}
}

// The hook of the `ok` edge of a state that routes on its status fails, in a
// machine with a manager. The failure is the step's escalation, as on the
// signal: the manager is told where it came from and what stopped it, and
// not handed the tool's output as its message.
func TestAFailedHookOfAStatusRoutedStateGoesToTheManager(t *testing.T) {
	t.Parallel()
	model := &byStep{says: map[string][]string{"MANAGE": {"the box is back\n" + `{"signal":"run"}`}}}
	tools := byTool{"bench": {}, "commit": {fails: 1}}
	orch := routeOrchestrator(t, tools)
	orch.RegisterAgent("boss", machineAgent(t, "boss", machineStore(t), model))
	p := commanded("boss")
	p.WorkflowId = "status-commit"
	run := p.GetStateMachine().States["RUN"]
	run.GetTool().RouteOn = loomv1.ToolRouteOn_TOOL_ROUTE_ON_STATUS
	run.Route = map[string]*loomv1.Transition{okRoute: {Target: &loomv1.Transition_NextState{NextState: "FIN"}, Hook: &loomv1.ToolState{Tool: "commit"}}}

	_, err := orch.ExecutePattern(context.Background(), p)
	require.NoError(t, err, "a failed commit reaches the manager, whose word runs the step and its commit again")
	require.Equal(t, 2, tools["commit"].runs, "the manager's word ran the commit again")
	told := model.told("MANAGE")
	require.Len(t, told, 1, "the manager was asked once")
	assert.Contains(t, told[0], "From: RUN", "the manager is told where the escalation came from")
	assert.Contains(t, told[0], "RUN could not run", "the manager is told that the step could not run")
	assert.Contains(t, told[0], "the box is unreachable", "the manager is told what stopped the commit")
}

// A machine with a manager, a tool state that routes on its status, and a
// gate on that state. The engine adds the manager's `escalate` route to the
// state after the check of the definition, at the start and again at the
// resume, so the check, which lets a status route have `ok` and `error`
// only, accepts the machine both times. The run parks at the gate with the
// answer the engine routes, and the approved walk takes `ok` or `error`. The
// manager is not asked, and the tool does not run again.
func TestAManagedStatusRoutedStateWithAGateParksAndResumes(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name         string
		fails        int
		wantEnd      string
		wantReserved string
		wantShown    string
	}{
		{name: "ok", wantEnd: "FIN", wantReserved: okRoute, wantShown: `{"signal":"done"}`},
		{name: "error", fails: 99, wantEnd: "HANDLED", wantReserved: errorRoute, wantShown: `state "RUN" tool "bench" reported failure: the box is unreachable`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			model := &byStep{says: map[string][]string{"MANAGE": {"go on\n" + `{"signal":"run"}`}}}
			bench := &failsUntil{fails: tc.fails}
			orch := routeOrchestrator(t, bench)
			orch.RegisterAgent("boss", machineAgent(t, "boss", machineStore(t), model))
			pattern := func() *loomv1.WorkflowPattern {
				p := commanded("boss")
				p.WorkflowId = "managed-gate-" + tc.name
				sm := p.GetStateMachine()
				sm.States["HANDLED"] = &loomv1.WorkflowState{Terminal: true}
				run := sm.States["RUN"]
				run.GetTool().RouteOn = loomv1.ToolRouteOn_TOOL_ROUTE_ON_STATUS
				run.Route = map[string]*loomv1.Transition{okRoute: to("FIN"), errorRoute: to("HANDLED")}
				run.HitlGate = &loomv1.HITLGate{PromptTemplate: "Go on? {{output}}"}
				return p
			}

			_, err := orch.ExecutePattern(context.Background(), pattern())
			var parked *WorkflowSuspended
			require.ErrorAs(t, err, &parked, "the gate parks the run")
			ckpt := parked.Checkpoint
			require.Equal(t, loomv1.SuspendReason_SUSPEND_REASON_GATE, ckpt.GetSuspendReason(), "the park is the gate")
			assert.Equal(t, []string{"RUN"}, ckpt.GetStatePath(), "the run stands at the tool state")
			assert.Equal(t, tc.wantShown, ckpt.GetPendingGate().GetStageOutput(), "the gate shows the answer the engine routes")
			assert.Equal(t, tc.wantReserved, resultOf(t, ckpt.GetAllResults(), "RUN").GetMetadata()[reservedRouteKey], "the record keeps the route the engine gave")

			result, err := orch.ResumeWorkflow(context.Background(), pattern(), ckpt, approve())
			require.NoError(t, err, "the approved walk ends: the machine passes the check again at the resume")
			assert.Equal(t, tc.wantEnd, result.GetMetadata()["terminal_state"], "the approved walk takes the route the body took")
			assert.Equal(t, 1, bench.runs, "the tool does not run again")
			assert.Empty(t, model.told("MANAGE"), "the manager is not asked")
		})
	}
}

// A list that a delegate state walks rides on the signal object of a state's
// reply, under the field the delegate state names (takeList). The output of
// a state that routes on its status is data and is not read as a reply, so
// it starts no list; the same output from a state that routes on its signal
// does. A delegate state with no list runs no child and says so in the log:
// at Info, and at Warn with the reason when the state it was entered from
// routes on its status.
func TestAStatusRoutedOutputStartsNoList(t *testing.T) {
	t.Parallel()
	const emptyList = "A delegate state has no list to walk"
	for _, tc := range []struct {
		name      string
		status    bool
		output    string
		wantWorks int
		// wantLevel is the level of the line about the empty list; wantLine
		// says there is one.
		wantLine  bool
		wantLevel zapcore.Level
	}{
		{name: "on the status the delegate state gets no list, and a warning says why", status: true,
			output: `{"signal": "ok", "repos": "alpha,beta"}`, wantLine: true, wantLevel: zapcore.WarnLevel},
		{name: "on the signal it walks the list",
			output: `{"signal": "ok", "repos": "alpha,beta"}`, wantWorks: 2},
		{name: "on the signal, an output with no list is an empty list",
			output: `{"signal": "ok"}`, wantLine: true, wantLevel: zapcore.InfoLevel},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tools := newRouteTools(map[string]toolFunc{"query": says(tc.output), "work": says("worked\ndone")})
			child := wrap(&loomv1.StateMachinePattern{EntryState: "WORK", States: map[string]*loomv1.WorkflowState{
				"WORK": {Body: actionState("work"), Route: map[string]*loomv1.Transition{"done": to("DONE")}},
				"DONE": {Terminal: true},
			}})
			call := &loomv1.ToolState{Tool: "query"}
			if tc.status {
				call.RouteOn = loomv1.ToolRouteOn_TOOL_ROUTE_ON_STATUS
			}
			p := wrap(&loomv1.StateMachinePattern{EntryState: "CALL", States: map[string]*loomv1.WorkflowState{
				"CALL": {Body: &loomv1.WorkflowState_Tool{Tool: call}, Route: map[string]*loomv1.Transition{okRoute: to("FAN")}},
				"FAN": {Body: &loomv1.WorkflowState_Delegate{Delegate: &loomv1.DelegateState{Workflow: child, ItemsKey: "repos"}},
					Route: map[string]*loomv1.Transition{"fanned": to("END"), "done": to("END")}},
				"END": {Terminal: true},
			}})
			p.WorkflowId = "status-list"
			core, logs := observer.New(zapcore.InfoLevel)
			orch := NewOrchestrator(Config{PatternPolicy: PatternPolicy{Operator: true}, Logger: zap.New(core),
				Tracer: observability.NewNoOpTracer(), ToolExecutor: tools})
			result, err := orch.ExecutePattern(context.Background(), p)
			require.NoError(t, err, "the run ends")
			assert.Equal(t, "END", result.GetMetadata()["terminal_state"], "the run ends after the delegate state")
			assert.Len(t, tools.calls["work"], tc.wantWorks, "how many children ran")

			lines := logs.FilterMessageSnippet(emptyList).All()
			if !tc.wantLine {
				assert.Empty(t, lines, "a delegate state that walks a list logs no empty list")
				return
			}
			require.Len(t, lines, 1, "one line says that the delegate state had no list")
			line := lines[0]
			assert.Equal(t, tc.wantLevel, line.Level, "the level of the line")
			fields := line.ContextMap()
			assert.Equal(t, "status-list", fields["workflow_id"], "the line names the run")
			assert.Equal(t, "FAN", fields["state"], "the line names the delegate state")
			assert.Equal(t, "repos", fields["items_key"], "the line names the field of the list")
			if tc.wantLevel == zapcore.WarnLevel {
				assert.Equal(t, "CALL", fields["entered_from"], "the warning names the tool state whose route entered the delegate state")
				assert.Contains(t, fields["reason"], "route_on: status", "the warning gives the reason")
				assert.Contains(t, line.Message, "cannot start one", "the warning says that the tool state cannot start a list")
			} else {
				assert.Equal(t, "CALL", fields["last_state"], "the line names the state the walk last left")
				assert.NotContains(t, fields, "reason", "an empty list alone has no reason to give")
			}
		})
	}
}

// The warning about an empty list blames a status-routed tool state only when
// the delegate state was entered by that tool state's own route. A delegate
// state that a manager sent the walk to, after that tool state escalated, and
// one that a gate's REVISE sent the walk to, while the tool state is still
// the state the walk last left, get the Info line and no reason. So does a
// delegate state entered from a wait state: the engine gives a wait state
// its word as it gives a status-routed tool state its word, and a wait hands
// on what it was given.
func TestAnEmptyListWarningNamesTheRightCause(t *testing.T) {
	t.Parallel()
	const emptyList = "A delegate state has no list to walk"
	child := func() *loomv1.WorkflowPattern {
		return wrap(&loomv1.StateMachinePattern{EntryState: "WORK", States: map[string]*loomv1.WorkflowState{
			"WORK": {Body: actionState("work"), Route: map[string]*loomv1.Transition{"done": to("DONE")}},
			"DONE": {Terminal: true},
		}})
	}
	fan := func() *loomv1.WorkflowState {
		return &loomv1.WorkflowState{Body: &loomv1.WorkflowState_Delegate{Delegate: &loomv1.DelegateState{Workflow: child(), ItemsKey: "repos"}},
			Route: map[string]*loomv1.Transition{"fanned": to("END"), "done": to("END")}}
	}
	statusCall := func(route map[string]*loomv1.Transition) *loomv1.WorkflowState {
		return &loomv1.WorkflowState{Body: &loomv1.WorkflowState_Tool{Tool: &loomv1.ToolState{Tool: "query", RouteOn: loomv1.ToolRouteOn_TOOL_ROUTE_ON_STATUS}}, Route: route}
	}

	tests := []struct {
		name    string
		machine func() *loomv1.StateMachinePattern
		does    map[string]toolFunc
		// handler decides the gate of the machine, when it has one.
		handler HITLHandler
		// manager says the machine has a manager, whose model is given.
		manager   bool
		wantLevel zapcore.Level
		// wantFrom is the entered_from field of a warning, and wantLast the
		// last_state field of an Info line.
		wantFrom, wantLast string
	}{
		{name: "entered by the ok route of a status-routed tool state: a warning",
			machine: func() *loomv1.StateMachinePattern {
				return &loomv1.StateMachinePattern{EntryState: "CALL", States: map[string]*loomv1.WorkflowState{
					"CALL": statusCall(map[string]*loomv1.Transition{okRoute: to("FAN")}), "FAN": fan(), "END": {Terminal: true}}}
			},
			does: map[string]toolFunc{"query": says("rows")}, wantLevel: zapcore.WarnLevel, wantFrom: "CALL"},
		{name: "entered by the error route of a status-routed tool state: a warning",
			machine: func() *loomv1.StateMachinePattern {
				return &loomv1.StateMachinePattern{EntryState: "CALL", States: map[string]*loomv1.WorkflowState{
					"CALL": statusCall(map[string]*loomv1.Transition{okRoute: to("END"), errorRoute: to("FAN")}), "FAN": fan(), "END": {Terminal: true}}}
			},
			does: map[string]toolFunc{"query": func(context.Context, map[string]interface{}) (*shuttle.Result, error) {
				return nil, errors.New("the warehouse is down")
			}}, wantLevel: zapcore.WarnLevel, wantFrom: "CALL"},
		{name: "sent by a manager after the tool state escalated: no warning",
			machine: func() *loomv1.StateMachinePattern {
				return &loomv1.StateMachinePattern{EntryState: "CALL", LogicSeat: "MANAGE", States: map[string]*loomv1.WorkflowState{
					"CALL":   statusCall(map[string]*loomv1.Transition{okRoute: to("END")}),
					"FAN":    fan(),
					"MANAGE": {Body: &loomv1.WorkflowState_Agent{Agent: &loomv1.AgentState{AgentId: "boss", Instructions: "settle it"}}},
					"END":    {Terminal: true}}}
			},
			does: map[string]toolFunc{"query": func(context.Context, map[string]interface{}) (*shuttle.Result, error) {
				return nil, errors.New("the warehouse is down")
			}}, manager: true, wantLevel: zapcore.InfoLevel, wantLast: "MANAGE"},
		{name: "sent by a gate's REVISE while the tool state is the state last left: no warning",
			machine: func() *loomv1.StateMachinePattern {
				return &loomv1.StateMachinePattern{EntryState: "CALL", States: map[string]*loomv1.WorkflowState{
					"CALL": statusCall(map[string]*loomv1.Transition{okRoute: to("CHECK")}),
					"CHECK": {Body: actionState("check"), Route: map[string]*loomv1.Transition{"checked": to("END")},
						HitlGate: &loomv1.HITLGate{ReviseTargetStageId: "FAN"}},
					"FAN": fan(), "END": {Terminal: true}}}
			},
			does: map[string]toolFunc{"query": says("rows"), "check": says("looked\nchecked")},
			handler: &scriptedHITLHandler{decisions: []*loomv1.GateDecision{
				{Action: loomv1.GateAction_GATE_ACTION_REVISE, Feedback: "walk the list first"},
			}},
			wantLevel: zapcore.InfoLevel, wantLast: "CALL"},
		{name: "entered by the done route of a wait state, which the engine gives too: no warning",
			machine: func() *loomv1.StateMachinePattern {
				return &loomv1.StateMachinePattern{EntryState: "PAUSE", States: map[string]*loomv1.WorkflowState{
					"PAUSE": {Body: &loomv1.WorkflowState_Wait{Wait: &loomv1.WaitState{Until: "2001-02-03T04:05:06Z"}},
						Route: map[string]*loomv1.Transition{waitDoneRoute: to("FAN")}},
					"FAN": fan(), "END": {Terminal: true}}}
			},
			wantLevel: zapcore.InfoLevel, wantLast: "PAUSE"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			core, logs := observer.New(zapcore.InfoLevel)
			orch := NewOrchestrator(Config{PatternPolicy: PatternPolicy{Operator: true}, Logger: zap.New(core),
				Tracer: observability.NewNoOpTracer(), ToolExecutor: newRouteTools(tc.does), HITLHandler: tc.handler})
			if tc.manager {
				orch.RegisterAgent("boss", machineAgent(t, "boss", machineStore(t),
					&byStep{says: map[string][]string{"MANAGE": {"walk the list\n" + `{"signal":"fan"}`}}}))
			}
			p := wrap(tc.machine())
			p.WorkflowId = "empty-list-cause"
			result, err := orch.ExecutePattern(context.Background(), p)
			require.NoError(t, err, "the run ends")
			require.Equal(t, "END", result.GetMetadata()["terminal_state"], "the run ends after the delegate state")

			lines := logs.FilterMessageSnippet(emptyList).All()
			require.Len(t, lines, 1, "one line says that the delegate state had no list")
			fields := lines[0].ContextMap()
			assert.Equal(t, tc.wantLevel, lines[0].Level, "the level of the line")
			assert.Equal(t, "FAN", fields["state"], "the line names the delegate state")
			if tc.wantLevel == zapcore.WarnLevel {
				assert.Equal(t, tc.wantFrom, fields["entered_from"], "the warning names the tool state whose route entered the delegate state")
				assert.Contains(t, fields["reason"], "route_on: status", "the warning gives the reason")
				return
			}
			assert.Equal(t, tc.wantLast, fields["last_state"], "the line names the state the walk last left")
			assert.NotContains(t, fields, "reason", "the line blames no tool state")
			assert.NotContains(t, fields, "entered_from", "the line does not say that the delegate state was entered from a tool state")
		})
	}
}

// The mark of a move by a status route is for that move only. A delegate
// state that the walk enters a second time, by the word of another state,
// gets the Info line, although its first entry was by the route of a
// status-routed tool state and got the warning.
func TestAnEmptyListWarningIsForTheMoveThatEnteredTheState(t *testing.T) {
	t.Parallel()
	looks := 0
	tools := newRouteTools(map[string]toolFunc{
		"query": says("rows"),
		"look": func(context.Context, map[string]interface{}) (*shuttle.Result, error) {
			looks++
			if looks == 1 {
				return &shuttle.Result{Success: true, Data: "once more\nback"}, nil
			}
			return &shuttle.Result{Success: true, Data: "enough\nstop"}, nil
		},
	})
	child := wrap(&loomv1.StateMachinePattern{EntryState: "WORK", States: map[string]*loomv1.WorkflowState{
		"WORK": {Body: actionState("work"), Route: map[string]*loomv1.Transition{"done": to("DONE")}},
		"DONE": {Terminal: true},
	}})
	p := wrap(&loomv1.StateMachinePattern{EntryState: "CALL", States: map[string]*loomv1.WorkflowState{
		"CALL": {Body: &loomv1.WorkflowState_Tool{Tool: &loomv1.ToolState{Tool: "query", RouteOn: loomv1.ToolRouteOn_TOOL_ROUTE_ON_STATUS}},
			Route: map[string]*loomv1.Transition{okRoute: to("FAN")}},
		"FAN": {Body: &loomv1.WorkflowState_Delegate{Delegate: &loomv1.DelegateState{Workflow: child, ItemsKey: "repos"}},
			Route: map[string]*loomv1.Transition{"fanned": to("LOOK")}},
		"LOOK": {Body: actionState("look"), Route: map[string]*loomv1.Transition{"back": to("FAN"), "stop": to("END")}},
		"END":  {Terminal: true},
	}})
	p.WorkflowId = "empty-list-twice"
	core, logs := observer.New(zapcore.InfoLevel)
	orch := NewOrchestrator(Config{PatternPolicy: PatternPolicy{Operator: true}, Logger: zap.New(core),
		Tracer: observability.NewNoOpTracer(), ToolExecutor: tools})
	result, err := orch.ExecutePattern(context.Background(), p)
	require.NoError(t, err, "the run ends")
	require.Equal(t, "END", result.GetMetadata()["terminal_state"], "the run ends after the second look")

	lines := logs.FilterMessageSnippet("A delegate state has no list to walk").All()
	require.Len(t, lines, 2, "the delegate state was entered twice with no list")
	assert.Equal(t, zapcore.WarnLevel, lines[0].Level, "the first entry, by the tool state's ok route, is a warning")
	assert.Equal(t, "CALL", lines[0].ContextMap()["entered_from"], "the warning names the tool state")
	assert.Equal(t, zapcore.InfoLevel, lines[1].Level, "the second entry, by the word of another state, is not")
	assert.Equal(t, "LOOK", lines[1].ContextMap()["last_state"], "the line names the state the walk last left")
	assert.NotContains(t, lines[1].ContextMap(), "reason", "the second line blames no tool state")
}

// The mark of a move by a status route is not in a checkpoint. A run that
// parks on the transition bound after the move from a status-routed tool
// state into a delegate state, and before that state runs, is resumed with
// no mark: the delegate state then logs the Info line, with no state last
// left, and not the warning. The warning is for a walk that made the move in
// this process.
func TestAnEmptyListAfterAResumeIsTheInfoLine(t *testing.T) {
	t.Parallel()
	child := wrap(&loomv1.StateMachinePattern{EntryState: "WORK", States: map[string]*loomv1.WorkflowState{
		"WORK": {Body: actionState("work"), Route: map[string]*loomv1.Transition{"done": to("DONE")}},
		"DONE": {Terminal: true},
	}})
	pattern := func() *loomv1.WorkflowPattern {
		// One entry into FAN reaches the bound, so the run parks on the move
		// CALL --ok--> FAN, before FAN runs.
		p := wrap(&loomv1.StateMachinePattern{EntryState: "CALL", MaxTransitions: 1, LoopbackStates: []string{"FAN"},
			States: map[string]*loomv1.WorkflowState{
				"CALL": {Body: &loomv1.WorkflowState_Tool{Tool: &loomv1.ToolState{Tool: "query", RouteOn: loomv1.ToolRouteOn_TOOL_ROUTE_ON_STATUS}},
					Route: map[string]*loomv1.Transition{okRoute: to("FAN")}},
				"FAN": {Body: &loomv1.WorkflowState_Delegate{Delegate: &loomv1.DelegateState{Workflow: child, ItemsKey: "repos"}},
					Route: map[string]*loomv1.Transition{"fanned": to("END")}},
				"END": {Terminal: true},
			}})
		p.WorkflowId = "empty-list-resumed"
		return p
	}
	core, logs := observer.New(zapcore.InfoLevel)
	orch := NewOrchestrator(Config{PatternPolicy: PatternPolicy{Operator: true}, Logger: zap.New(core),
		Tracer: observability.NewNoOpTracer(), ToolExecutor: newRouteTools(map[string]toolFunc{"query": says("rows")})})

	_, err := orch.ExecutePattern(context.Background(), pattern())
	var parked *WorkflowSuspended
	require.ErrorAs(t, err, &parked, "the run parks on the transition bound")
	require.Equal(t, loomv1.SuspendReason_SUSPEND_REASON_MAX_TRANSITIONS, parked.Checkpoint.GetSuspendReason(), "the park is the transition bound")
	require.Equal(t, []string{"FAN"}, parked.Checkpoint.GetStatePath(), "the run stands at the delegate state, which has not run")
	require.Empty(t, logs.FilterMessageSnippet("A delegate state has no list to walk").All(), "the delegate state has not run")

	result, err := orch.ResumeWorkflow(context.Background(), pattern(), parked.Checkpoint, approve())
	require.NoError(t, err, "the resumed run ends")
	require.Equal(t, "END", result.GetMetadata()["terminal_state"], "the resumed run ends after the delegate state")
	lines := logs.FilterMessageSnippet("A delegate state has no list to walk").All()
	require.Len(t, lines, 1, "one line says that the delegate state had no list")
	fields := lines[0].ContextMap()
	assert.Equal(t, zapcore.InfoLevel, lines[0].Level, "after a resume the line is the Info line")
	assert.Equal(t, "FAN", fields["state"], "the line names the delegate state")
	assert.Equal(t, "", fields["last_state"], "a resumed walk has no state that it last left")
	assert.NotContains(t, fields, "reason", "the line gives no reason")
	assert.NotContains(t, fields, "entered_from", "the line names no tool state")
}

// A gate on a tool state that routes on its status is asked about the answer
// the engine routes: the output of a call that succeeded, or the error text
// of a call that failed. The park's record keeps the reserved route, so the
// walk that is resumed keeps the mode: it takes the same route, does not
// read the output for a word or for variables, and the next state reads the
// whole output.
func TestAStatusRoutedStateKeepsItsModeAcrossAGate(t *testing.T) {
	t.Parallel()
	// Data that ends with a signal object: read as a reply, it would be the
	// word `error` and a variable.
	const rows = "id\n1\n" + `{"signal": "error", "vars": {"kept": "1"}}`
	for _, tc := range []struct {
		name        string
		does        toolFunc
		wantEnd     string
		wantSeen    string
		wantMessage string
	}{
		{name: "ok", does: says(rows), wantEnd: "DONE", wantSeen: "see_ok", wantMessage: rows},
		{name: "error", does: func(context.Context, map[string]interface{}) (*shuttle.Result, error) {
			return nil, errors.New("connection refused\nretry later")
		}, wantEnd: "HANDLED", wantSeen: "see_error", wantMessage: `state "CALL" tool "query" failed: connection refused` + "\nretry later"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tools := newRouteTools(map[string]toolFunc{"query": tc.does})
			orch := routeOrchestrator(t, tools)
			pattern := func() *loomv1.WorkflowPattern {
				p := statusMachine("gated-"+tc.name, okRoute, errorRoute)
				p.GetStateMachine().GetStates()["CALL"].HitlGate = &loomv1.HITLGate{PromptTemplate: "Go on? {{output}}"}
				return p
			}
			_, err := orch.ExecutePattern(context.Background(), pattern())
			var parked *WorkflowSuspended
			require.ErrorAs(t, err, &parked, "the gate parks the run")
			require.Equal(t, loomv1.SuspendReason_SUSPEND_REASON_GATE, parked.Checkpoint.GetSuspendReason(), "the park is the gate")
			assert.Contains(t, parked.Checkpoint.GetPendingGate().GetStageOutput(), tc.wantMessage, "the gate shows the answer the engine routes")

			result, err := orch.ResumeWorkflow(context.Background(), pattern(), parked.Checkpoint, approve())
			require.NoError(t, err, "the approved walk ends")
			assert.Equal(t, tc.wantEnd, result.GetMetadata()["terminal_state"], "the approved walk takes the route the body took")
			assert.Equal(t, []string{tc.wantMessage}, tools.heard(tc.wantSeen), "the next state reads the whole output")
			assert.NotContains(t, varsOf(t, result.GetMetadata()["vars"]), "kept", "the resumed walk does not read the output for variables")
			assert.Len(t, tools.heard("query"), 1, "the body does not run again")
		})
	}
}

// The span of a state that routes on its status says so, and says which
// route the engine gave. The tool's span says whether the call failed or was
// refused. The span of a state that routes on its signal has neither
// attribute.
func TestAStatusRouteIsOnTheSpans(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name         string
		signal       bool
		does         toolFunc
		wantReserved string
		wantFailed   bool
		wantRefusal  string
	}{
		{name: "ok", does: says("rows"), wantReserved: okRoute},
		{name: "error", does: func(context.Context, map[string]interface{}) (*shuttle.Result, error) {
			return nil, errors.New("boom")
		}, wantReserved: errorRoute, wantFailed: true},
		{name: "a refusal", does: func(context.Context, map[string]interface{}) (*shuttle.Result, error) {
			return nil, ErrRemoteToolNotAllowed
		}, wantRefusal: refusalNotAllowed},
		{name: "on the signal", signal: true, does: says("rows\nok")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tracer := observability.NewMockTracer()
			orch := NewOrchestrator(Config{PatternPolicy: PatternPolicy{Operator: true}, Logger: zaptest.NewLogger(t),
				Tracer: tracer, ToolExecutor: newRouteTools(map[string]toolFunc{"query": tc.does})})
			pattern := statusMachine("spans-"+tc.name, okRoute, errorRoute)
			if tc.signal {
				pattern = routedMachine("spans-signal", okRoute, errorRoute)
			}
			_, _ = orch.ExecutePattern(context.Background(), pattern)

			states := tracer.GetSpansByName("state_machine.state.CALL")
			require.Len(t, states, 1, "one span of the state")
			if tc.signal {
				assert.NotContains(t, states[0].Attributes, "state.route_on", "a state that routes on its signal has no route_on attribute")
			} else {
				assert.Equal(t, routeOnStatus, states[0].Attributes["state.route_on"], "the state's span says it routes on its status")
			}
			if tc.wantReserved == "" {
				assert.NotContains(t, states[0].Attributes, "state.reserved_route", "the engine gave no word")
			} else {
				assert.Equal(t, tc.wantReserved, states[0].Attributes["state.reserved_route"], "the state's span names the reserved route")
			}
			var call *observability.Span
			for _, span := range tracer.GetSpansByName(toolAsBody) {
				if span.Attributes["state.name"] == "CALL" {
					call = span
				}
			}
			require.NotNil(t, call, "the span of CALL's tool call")
			if tc.wantFailed {
				assert.Equal(t, true, call.Attributes["tool.call_failed"], "the tool's span marks a failed call")
			} else {
				assert.NotContains(t, call.Attributes, "tool.call_failed", "the tool's span marks no failed call")
			}
			if tc.wantRefusal == "" {
				assert.NotContains(t, call.Attributes, "tool.refusal", "the tool's span marks no refusal")
			} else {
				assert.Equal(t, tc.wantRefusal, call.Attributes["tool.refusal"], "the tool's span says why the call was refused")
			}
		})
	}
}

// TestUnsuccessfulResultWords: what the error of a tool call says about a
// result that reports no success. Only a call that was made and failed
// "reported failure".
func TestUnsuccessfulResultWords(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		call toolCall
		want string
	}{
		{name: "a tool that ran and failed", call: toolCall{failed: true}, want: "reported failure"},
		{name: "a call that needs an approval", call: toolCall{refusal: refusalApproval}, want: "was refused (approval_required)"},
		{name: "a call that a rule denied", call: toolCall{refusal: refusalDenied}, want: "was refused (permission_denied)"},
		{name: "a run that is being stopped", call: toolCall{refusal: refusalStopped}, want: "was stopped"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, unsuccessfulResultWords(tt.call), "the words between the tool's name and the result's text")
		})
	}
}
