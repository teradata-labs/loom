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
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/agent"
	"github.com/teradata-labs/loom/pkg/observability"
	"github.com/teradata-labs/loom/pkg/shuttle"
)

// The `ok` and `error` routes of a tool state (runToolState).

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

// A tool state whose route has `ok` or `error` takes them as the engine gives
// them. A call that succeeded takes a word of its route other than `error`,
// and `ok` for every other output. A call that failed takes `error`, with
// the error text as its output. A machine with neither key behaves as
// before: a word nothing routes parks the run, and a call that failed parks
// it on the error.
func TestAToolStateTakesItsOkAndErrorRoutes(t *testing.T) {
	t.Parallel()
	const rows = "id,name\n1,ada\n2,bob"
	reported := func(context.Context, map[string]interface{}) (*shuttle.Result, error) {
		return &shuttle.Result{Success: false,
			Error: &shuttle.Error{Code: "QUERY_FAILED", Message: "the table is missing"},
			Data:  map[string]interface{}{"stderr": "ERROR 3807: object does not exist\n" + `{"vars":{"leak":"1"}}`}}, nil
	}
	const reportedText = `state "CALL" tool "query" reported failure: the table is missing` + "\nstderr:\n" +
		"ERROR 3807: object does not exist\n" + `{"vars":{"leak":"1"}}`
	refusedByBox := func(context.Context, map[string]interface{}) (*shuttle.Result, error) {
		return nil, errors.New("connection refused")
	}
	const refusedText = `state "CALL" tool "query" failed: connection refused`

	tests := []struct {
		name string
		keys []string
		does toolFunc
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
		// wantError is in the park's error.
		wantError string
	}{
		{name: "rows take ok", keys: []string{okRoute, errorRoute}, does: says(rows),
			wantEnd: "DONE", wantWord: okRoute, wantReserved: okRoute, wantOutput: rows, wantMessage: rows},
		{name: "an empty output takes ok", keys: []string{okRoute, errorRoute}, does: says(""),
			wantEnd: "DONE", wantWord: okRoute, wantReserved: okRoute},
		{name: "a last line that reads error takes ok: the call succeeded", keys: []string{okRoute, errorRoute}, does: says("1 row\nerror"),
			wantEnd: "DONE", wantWord: okRoute, wantReserved: okRoute, wantOutput: "1 row\nerror", wantMessage: "1 row\nerror"},
		{name: "a last line that reads error takes ok when the route has ok alone", keys: []string{okRoute}, does: says("1 row\nerror"),
			wantEnd: "DONE", wantWord: okRoute, wantReserved: okRoute, wantOutput: "1 row\nerror", wantMessage: "1 row\nerror"},
		{name: "a last line that reads error does not take error when the route has error alone", keys: []string{errorRoute}, does: says("1 row\nerror"),
			wantPark: loomv1.SuspendReason_SUSPEND_REASON_UNROUTABLE, wantWord: errorRoute, wantOutput: "1 row\nerror"},
		{name: "a word of the route is taken as before", keys: []string{okRoute, errorRoute, "done"}, does: says("two rows\ndone"),
			wantEnd: "NAMED", wantWord: "done", wantOutput: "two rows\ndone", wantMessage: "two rows"},
		{name: "the word ok that the tool says is taken as before", keys: []string{okRoute, errorRoute}, does: says("two rows\nok"),
			wantEnd: "DONE", wantWord: okRoute, wantOutput: "two rows\nok", wantMessage: "two rows"},
		{name: "rows park a state with neither key", keys: []string{"done"}, does: says(rows),
			wantPark: loomv1.SuspendReason_SUSPEND_REASON_UNROUTABLE, wantWord: "2,bob", wantOutput: rows},
		{name: "rows park a state with error alone", keys: []string{errorRoute}, does: says(rows),
			wantPark: loomv1.SuspendReason_SUSPEND_REASON_UNROUTABLE, wantWord: "2,bob", wantOutput: rows},

		{name: "a reported failure takes error", keys: []string{okRoute, errorRoute}, does: reported,
			wantEnd: "HANDLED", wantWord: errorRoute, wantReserved: errorRoute, wantFailed: true, wantOutput: reportedText, wantMessage: reportedText},
		{name: "an error of the executor takes error", keys: []string{errorRoute}, does: refusedByBox,
			wantEnd: "HANDLED", wantWord: errorRoute, wantReserved: errorRoute, wantFailed: true, wantOutput: refusedText, wantMessage: refusedText},
		{name: "a deadline of the tool's own takes error: the run is not being stopped", keys: []string{okRoute, errorRoute},
			does: func(context.Context, map[string]interface{}) (*shuttle.Result, error) {
				return nil, context.DeadlineExceeded
			},
			wantEnd: "HANDLED", wantWord: errorRoute, wantReserved: errorRoute, wantFailed: true,
			wantOutput:  `state "CALL" tool "query" failed: context deadline exceeded`,
			wantMessage: `state "CALL" tool "query" failed: context deadline exceeded`},
		{name: "a failure parks a state with ok alone", keys: []string{okRoute}, does: reported,
			wantPark: loomv1.SuspendReason_SUSPEND_REASON_ERROR, wantError: "the table is missing"},
		{name: "a failure parks a state with neither key", keys: []string{"done"}, does: refusedByBox,
			wantPark: loomv1.SuspendReason_SUSPEND_REASON_ERROR, wantError: "connection refused"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tools := newRouteTools(map[string]toolFunc{"query": tc.does})
			result, err := routeOrchestrator(t, tools).ExecutePattern(context.Background(), routedMachine("routes", tc.keys...))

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
				assert.NotContains(t, result.GetMetadata()["vars"], "leak", "an error text sets no variable")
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
// (so AgentTools lends its tools), and whose RUN then calls tool and routes
// `ok` to END and `error` to HANDLED.
func refusalMachine(id, tool string) *loomv1.WorkflowPattern {
	p := wrap(&loomv1.StateMachinePattern{EntryState: "ASK",
		States: map[string]*loomv1.WorkflowState{
			"ASK": {Body: &loomv1.WorkflowState_Agent{Agent: &loomv1.AgentState{AgentId: "lender", Instructions: "go"}},
				Vocab: []string{"done"}, Route: map[string]*loomv1.Transition{"done": to("RUN")}},
			"RUN": {Body: actionState(tool),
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
// not a failed call. They keep the behaviour they had whatever the route
// says: an `error` route does not hide a host that is set up wrong or a run
// that is being stopped. Each row is one way a refusal is reported; the last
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

	// stoppedRun runs routedMachine with tools under ctx on a tracer, and
	// asserts that the call was read as a stopped run: the state took no
	// reserved route, and nothing after it ran. The walk also stops between
	// states when its context is done, so the route a stopped run took is
	// read from the spans.
	stoppedRun := func(t *testing.T, ctx context.Context, id string, tools *routeTools) error {
		t.Helper()
		tracer := observability.NewMockTracer()
		orch := NewOrchestrator(Config{PatternPolicy: PatternPolicy{Operator: true}, Logger: zaptest.NewLogger(t),
			Tracer: tracer, ToolExecutor: tools})
		_, err := orch.ExecutePattern(ctx, routedMachine(id, okRoute, errorRoute))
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
		_, err := routeOrchestrator(t, nil).ExecutePattern(context.Background(), routedMachine("no-executor", okRoute, errorRoute))
		var refused *NotWalkable
		require.ErrorAs(t, err, &refused, "the machine is refused before any state runs")
		assert.ErrorContains(t, err, "no ToolExecutor is configured", "the refusal says why")
	})

	t.Run("no ToolExecutor, at the call", func(t *testing.T) {
		t.Parallel()
		p := routedMachine("no-executor-call", okRoute, errorRoute)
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
		_, err := orch.ExecutePattern(context.Background(), routedMachine("not-listed", okRoute, errorRoute))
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
		p := routedMachine("not-listed-call", okRoute, errorRoute)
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
		parksOnError(t, err, "RUN", `tool "danger" needs a person's approval`, "exports leave the tenant")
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
		parksOnError(t, err, "RUN", `state "RUN" tool "danger" reported failure`)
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
		_, err := routeOrchestrator(t, &vanishingTools{}).ExecutePattern(context.Background(), routedMachine("vanished", okRoute, errorRoute))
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

// `ok` and `error` are the engine's words for a tool state's body only. An
// agent state that ends with `error` takes its route as a plain word, and so
// does a delegate state whose child ended at a terminal of that name. A hook
// and a computed destination that fail are the step's failure, as before.
func TestOkAndErrorArePlainWordsOutsideAToolStatesBody(t *testing.T) {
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
				"query": says("two rows\ndone"),
				"edge": func(context.Context, map[string]interface{}) (*shuttle.Result, error) {
					return nil, errors.New("the commit was refused")
				},
			})
			p := routedMachine("edge-"+edge, errorRoute, "done")
			tr := p.GetStateMachine().GetStates()["CALL"].GetRoute()["done"]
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
}

// In a machine with a manager, a call that failed takes the state's own
// `error` route. Without that route it is the step's escalation, and the
// manager hears it, as before: its word sends the walk back to the step,
// whose second call succeeds.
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

// A gate on a tool state is asked about the answer the engine routes: the
// rows of a call that succeeded, or the error text of a call that failed.
// The park's record keeps the reserved route, so the approved walk takes the
// same route, and the next state reads the whole output.
func TestAToolStatesReservedRouteIsKeptAcrossAGate(t *testing.T) {
	t.Parallel()
	const rows = "id\n1\n2"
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
				p := routedMachine("gated-"+tc.name, okRoute, errorRoute)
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
			assert.Len(t, tools.heard("query"), 1, "the body does not run again")
		})
	}
}

// The state's span says which reserved route the engine gave, and the tool's
// span says whether the call failed or was refused.
func TestAReservedRouteIsOnTheSpans(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name         string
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
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tracer := observability.NewMockTracer()
			orch := NewOrchestrator(Config{PatternPolicy: PatternPolicy{Operator: true}, Logger: zaptest.NewLogger(t),
				Tracer: tracer, ToolExecutor: newRouteTools(map[string]toolFunc{"query": tc.does})})
			_, _ = orch.ExecutePattern(context.Background(), routedMachine("spans-"+tc.name, okRoute, errorRoute))

			states := tracer.GetSpansByName("state_machine.state.CALL")
			require.Len(t, states, 1, "one span of the state")
			if tc.wantReserved == "" {
				assert.NotContains(t, states[0].Attributes, "state.reserved_route", "a refused call took no reserved route")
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
