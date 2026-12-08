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
	"reflect"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"
	"google.golang.org/protobuf/types/known/structpb"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/observability"
	"github.com/teradata-labs/loom/pkg/orchestration/workflowdef"
	"github.com/teradata-labs/loom/pkg/shuttle"
)

// A tool's typed arguments (ToolState.args, resolveArgs).

// argsOf builds the Struct of a tool's args from a Go map.
func argsOf(t testing.TB, fields map[string]interface{}) *structpb.Struct {
	t.Helper()
	args, err := structpb.NewStruct(fields)
	require.NoError(t, err, "the test's args must be a Struct")
	return args
}

// bind is a variable binding of args: the variable and, when as is not
// empty, its type.
func bind(variable, as string) map[string]interface{} {
	b := map[string]interface{}{workflowdef.ArgVarKey: variable}
	if as != "" {
		b[workflowdef.ArgAsKey] = as
	}
	return b
}

// argsMachine is statusMachine whose CALL calls "query" with args.
func argsMachine(t testing.TB, id string, args map[string]interface{}, keys ...string) *loomv1.WorkflowPattern {
	t.Helper()
	p := statusMachine(id, keys...)
	p.GetStateMachine().GetStates()["CALL"].GetTool().Args = argsOf(t, args)
	return p
}

// A tool's args reach the tool with their types. A string is interpolated
// as a params value is. A binding is replaced by the variable's value, whole
// and with its type: the value is not read for placeholders or for bindings.
// Every other value passes through, and a key is never interpolated. The
// reserved parameters are supplied beside them.
func TestAToolsArgsReachTheToolWithTheirTypes(t *testing.T) {
	t.Parallel()
	vars := map[string]string{
		"region":   "emea",
		"customer": "42",
		"name":     "ada {customer} {loom_dir}",
		"active":   "true",
		"rows":     `[{"id": 1, "note": "{customer}"}, {"$var": "customer"}, 2.5, null]`,
		// A run variable with a name the engine supplies is never read.
		ParamMessage: "a run variable of the engine's name",
	}
	args := map[string]interface{}{
		"sql":      "select * from t where region = '{region}' at {loom_state}",
		"greeting": "hello {name}",
		// A placeholder the run cannot fill stays as it is written.
		"unknown":  "for {nobody}",
		"id":       bind("customer", workflowdef.ArgAsNumber),
		"who":      bind("name", ""),
		"who_text": bind("name", workflowdef.ArgAsString),
		"active":   bind("active", workflowdef.ArgAsBool),
		"rows":     bind("rows", workflowdef.ArgAsJSON),
		"said":     bind(ParamMessage, ""),
		"limit":    5.0,
		"ratio":    0.25,
		"dry":      false,
		"none":     nil,
		"filter": map[string]interface{}{
			"{customer}": "a key is not interpolated",
			"tags":       []interface{}{"a", "{region}", 2.0, bind("customer", ""), nil},
		},
	}
	tools := newRouteTools(map[string]toolFunc{"query": says("rows")})
	ctx := WithInitialMessage(WithRunVars(context.Background(), vars), "the brief")
	_, err := routeOrchestrator(t, tools).ExecutePattern(ctx, argsMachine(t, "typed", args, okRoute))
	require.NoError(t, err, "the run ends")

	require.Len(t, tools.calls["query"], 1, "the tool was called once")
	want := map[string]interface{}{
		"sql":      "select * from t where region = 'emea' at CALL",
		"greeting": "hello ada {customer} {loom_dir}",
		"unknown":  "for {nobody}",
		"id":       42.0,
		"who":      "ada {customer} {loom_dir}",
		"who_text": "ada {customer} {loom_dir}",
		"active":   true,
		"rows": []interface{}{
			map[string]interface{}{"id": 1.0, "note": "{customer}"},
			map[string]interface{}{"$var": "customer"},
			2.5, nil,
		},
		"said":  "the brief",
		"limit": 5.0,
		"ratio": 0.25,
		"dry":   false,
		"none":  nil,
		"filter": map[string]interface{}{
			"{customer}": "a key is not interpolated",
			"tags":       []interface{}{"a", "emea", 2.0, "42", nil},
		},
		ParamDir: "", ParamState: "CALL", ParamSignal: "", ParamMessage: "the brief", ParamRun: "typed",
	}
	assert.Equal(t, want, tools.calls["query"][0], "the parameters the tool received")
}

// A top-level key of params or of args that names a reserved parameter
// replaces the engine's value. args is held to the rule params has.
func TestAnArgsKeyThatNamesAReservedParameterReplacesIt(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, id string
		tool     *loomv1.ToolState
		want     interface{}
	}{
		{name: "params", id: "reserved-params", tool: &loomv1.ToolState{Tool: "query", Params: map[string]string{ParamState: "mine at {loom_state}"}}, want: "mine at CALL"},
		{name: "args, a string", id: "reserved-args-string", tool: &loomv1.ToolState{Tool: "query", Args: argsOf(t, map[string]interface{}{ParamState: "mine at {loom_state}"})}, want: "mine at CALL"},
		{name: "args, a number", id: "reserved-args-number", tool: &loomv1.ToolState{Tool: "query", Args: argsOf(t, map[string]interface{}{ParamState: 7.0})}, want: 7.0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tools := newRouteTools(map[string]toolFunc{"query": says("rows")})
			p := statusMachine(tc.id, okRoute)
			tc.tool.RouteOn = loomv1.ToolRouteOn_TOOL_ROUTE_ON_STATUS
			p.GetStateMachine().GetStates()["CALL"].Body = &loomv1.WorkflowState_Tool{Tool: tc.tool}
			_, err := routeOrchestrator(t, tools).ExecutePattern(context.Background(), p)
			require.NoError(t, err, "the run ends")
			require.Len(t, tools.calls["query"], 1, "the tool was called once")
			assert.Equal(t, tc.want, tools.calls["query"][0][ParamState], "the definition's value replaces the engine's")
			assert.Equal(t, p.GetWorkflowId(), tools.calls["query"][0][ParamRun], "the other reserved parameters are the engine's")
		})
	}
}

// Args that cannot be resolved stop the state before the tool is called. The
// message names the state, the path of the argument and the variable, and
// not the variable's value. The tool did not run, so it did not fail: the
// stop is the engine's own refusal, in both modes, and a state that routes
// on its status does not take its `error` route for it. The state's span
// records the error and says why.
func TestArgsThatCannotBeResolvedStopTheStateBeforeTheToolRuns(t *testing.T) {
	t.Parallel()
	const secret = "s3cr3t-value-of-the-variable"
	tests := []struct {
		name string
		args map[string]interface{}
		vars map[string]string
		want string
	}{
		{name: "a variable the run does not have",
			args: map[string]interface{}{"where": map[string]interface{}{"id": bind("customer", "")}},
			want: `argument args.where.id: the run has no variable "customer"`},
		{name: "a number that is text",
			args: map[string]interface{}{"limit": bind("n", workflowdef.ArgAsNumber)}, vars: map[string]string{"n": secret},
			want: `argument args.limit: the variable "n" does not convert to a number: it is not JSON`},
		{name: "a number that is a JSON string",
			args: map[string]interface{}{"limit": bind("n", workflowdef.ArgAsNumber)}, vars: map[string]string{"n": `"5"`},
			want: `argument args.limit: the variable "n" does not convert to a number: it is not a number`},
		{name: "a number that is an integer a float cannot hold",
			args: map[string]interface{}{"id": bind("n", workflowdef.ArgAsNumber)}, vars: map[string]string{"n": "9007199254740993"},
			want: `argument args.id: the variable "n" does not convert to a number: it has an integer beyond what a number holds exactly (2^53 - 1)`},
		{name: "a number out of range",
			args: map[string]interface{}{"id": bind("n", workflowdef.ArgAsNumber)}, vars: map[string]string{"n": "1e999"},
			want: `argument args.id: the variable "n" does not convert to a number: it has a number out of range`},
		{name: "2^53, which 2^53 + 1 rounds to",
			args: map[string]interface{}{"id": bind("n", workflowdef.ArgAsNumber)}, vars: map[string]string{"n": "9007199254740992"},
			want: `argument args.id: the variable "n" does not convert to a number: it has an integer beyond what a number holds exactly (2^53 - 1)`},
		{name: "2^53 + 1 with a fraction part, which reads as 2^53",
			args: map[string]interface{}{"id": bind("n", workflowdef.ArgAsNumber)}, vars: map[string]string{"n": "9007199254740993.0"},
			want: `argument args.id: the variable "n" does not convert to a number: it has a number beyond what a number holds exactly (2^53 - 1)`},
		{name: "a fraction just under 2^53, which rounds to 2^53",
			args: map[string]interface{}{"id": bind("n", workflowdef.ArgAsNumber)}, vars: map[string]string{"n": "9007199254740991.5"},
			want: `argument args.id: the variable "n" does not convert to a number: it has a number beyond what a number holds exactly (2^53 - 1)`},
		{name: "2^53 + 1 with an exponent, which reads as 2^53",
			args: map[string]interface{}{"id": bind("n", workflowdef.ArgAsNumber)}, vars: map[string]string{"n": "9007199254740993e0"},
			want: `argument args.id: the variable "n" does not convert to a number: it has a number beyond what a number holds exactly (2^53 - 1)`},
		{name: "JSON with 2^53 + 1 with a fraction part",
			args: map[string]interface{}{"rows": bind("rows", workflowdef.ArgAsJSON)}, vars: map[string]string{"rows": `[{"id": 9007199254740993.0}]`},
			want: `argument args.rows: the variable "rows" does not convert to JSON: it has a number beyond what a number holds exactly (2^53 - 1)`},
		{name: "JSON with 2^53 + 1 with an exponent",
			args: map[string]interface{}{"rows": bind("rows", workflowdef.ArgAsJSON)}, vars: map[string]string{"rows": `{"id": -9007199254740993e0}`},
			want: `argument args.rows: the variable "rows" does not convert to JSON: it has a number beyond what a number holds exactly (2^53 - 1)`},
		{name: "a number with a fraction that is beyond the exact range",
			args: map[string]interface{}{"id": bind("n", workflowdef.ArgAsNumber)}, vars: map[string]string{"n": "100000000000000000001.0"},
			want: `argument args.id: the variable "n" does not convert to a number: it has a number beyond what a number holds exactly (2^53 - 1)`},
		{name: "a number with an exponent that is beyond the exact range",
			args: map[string]interface{}{"id": bind("n", workflowdef.ArgAsNumber)}, vars: map[string]string{"n": "1e20"},
			want: `argument args.id: the variable "n" does not convert to a number: it has a number beyond what a number holds exactly (2^53 - 1)`},
		{name: "JSON that is a number with a fraction beyond the exact range",
			args: map[string]interface{}{"id": bind("n", workflowdef.ArgAsJSON)}, vars: map[string]string{"n": "-100000000000000000001.0"},
			want: `argument args.id: the variable "n" does not convert to JSON: it has a number beyond what a number holds exactly (2^53 - 1)`},
		{name: "JSON that is a number with an exponent beyond the exact range",
			args: map[string]interface{}{"id": bind("n", workflowdef.ArgAsJSON)}, vars: map[string]string{"n": "1e20"},
			want: `argument args.id: the variable "n" does not convert to JSON: it has a number beyond what a number holds exactly (2^53 - 1)`},
		{name: "JSON with such a number deep in it",
			args: map[string]interface{}{"rows": bind("rows", workflowdef.ArgAsJSON)}, vars: map[string]string{"rows": `{"a": [1, {"id": 1.0e20}]}`},
			want: `argument args.rows: the variable "rows" does not convert to JSON: it has a number beyond what a number holds exactly (2^53 - 1)`},
		{name: "a number with text after it",
			args: map[string]interface{}{"id": bind("n", workflowdef.ArgAsNumber)}, vars: map[string]string{"n": "5 6"},
			want: `argument args.id: the variable "n" does not convert to a number: it has text after the JSON value`},
		{name: "a bool that is another word",
			args: map[string]interface{}{"dry": bind("flag", workflowdef.ArgAsBool)}, vars: map[string]string{"flag": "yes"},
			want: `argument args.dry: the variable "flag" does not convert to a bool: it is not the text true or false`},
		{name: "JSON that is not JSON",
			args: map[string]interface{}{"rows": bind("rows", workflowdef.ArgAsJSON)}, vars: map[string]string{"rows": "{" + secret},
			want: `argument args.rows: the variable "rows" does not convert to JSON: it is not JSON`},
		{name: "JSON with an integer a float cannot hold",
			args: map[string]interface{}{"rows": bind("rows", workflowdef.ArgAsJSON)}, vars: map[string]string{"rows": `[{"id": 9007199254740993}]`},
			want: `argument args.rows: the variable "rows" does not convert to JSON: it has an integer beyond what a number holds exactly (2^53 - 1)`},
		{name: "a binding deep in a list",
			args: map[string]interface{}{"filters": []interface{}{map[string]interface{}{"value": 1.0}, map[string]interface{}{"value": bind("gone", workflowdef.ArgAsJSON)}}},
			want: `argument args.filters[1].value: the run has no variable "gone"`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			text := `state "CALL" tool "query": ` + tc.want

			for _, park := range []struct {
				name    string
				pattern func() *loomv1.WorkflowPattern
			}{
				{name: "on the status, with an error route", pattern: func() *loomv1.WorkflowPattern {
					return argsMachine(t, "bad-args", tc.args, okRoute, errorRoute)
				}},
				{name: "on the status, with no error route", pattern: func() *loomv1.WorkflowPattern {
					return argsMachine(t, "bad-args-park", tc.args, okRoute)
				}},
				{name: "on the signal, with a route named error", pattern: func() *loomv1.WorkflowPattern {
					p := routedMachine("bad-args-signal", okRoute, errorRoute)
					p.GetStateMachine().GetStates()["CALL"].GetTool().Args = argsOf(t, tc.args)
					return p
				}},
			} {
				t.Run(park.name, func(t *testing.T) {
					t.Parallel()
					tools := newRouteTools(map[string]toolFunc{"query": says("rows")})
					tracer := observability.NewMockTracer()
					orch := NewOrchestrator(Config{PatternPolicy: PatternPolicy{Operator: true}, Logger: zaptest.NewLogger(t),
						Tracer: tracer, ToolExecutor: tools})
					_, err := orch.ExecutePattern(WithRunVars(context.Background(), tc.vars), park.pattern())
					var parked *WorkflowSuspended
					require.ErrorAs(t, err, &parked, "the run parks")
					assert.Equal(t, loomv1.SuspendReason_SUSPEND_REASON_ERROR, parked.Checkpoint.GetSuspendReason(), "the park is a step that could not run")
					assert.Equal(t, []string{"CALL"}, parked.Checkpoint.GetStatePath(), "the run stands at the tool state")
					assert.Equal(t, text, parked.Checkpoint.GetError(), "the state, the path of the argument and the variable")
					assert.NotContains(t, parked.Checkpoint.GetError(), secret, "the message does not have the variable's value")
					assert.Empty(t, tools.calls["query"], "the tool is not called")
					assert.Empty(t, tools.heard("see_error"), "no route was taken")
					assert.Empty(t, parked.Checkpoint.GetAllResults(), "the state has no result")

					states := tracer.GetSpansByName("state_machine.state.CALL")
					require.Len(t, states, 1, "one span of the state")
					assert.Equal(t, observability.StatusError, states[0].Status.Code, "the state's span records the error")
					assert.Equal(t, refusalArgs, states[0].Attributes["state.refusal"], "the state's span says why")
					assert.NotContains(t, states[0].Attributes, "state.reserved_route", "no route was taken")
					calls := tracer.GetSpansByName(toolAsBody)
					require.Len(t, calls, 1, "one span of the tool call")
					assert.Equal(t, refusalArgs, calls[0].Attributes["tool.refusal"], "the tool's span says why the tool was not called")
					assert.NotContains(t, calls[0].Attributes, "tool.call_failed", "the tool did not fail")
				})
			}
		})
	}
}

// The values a binding converts, for each type.
func TestBindArgConvertsAVariableToItsType(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, as, text string
		want           interface{}
	}{
		{name: "a string is the text as it is", as: workflowdef.ArgAsString, text: "  {x} \n", want: "  {x} \n"},
		{name: "an empty string", as: workflowdef.ArgAsString, text: "", want: ""},
		{name: "an integer", as: workflowdef.ArgAsNumber, text: "42", want: 42.0},
		{name: "an integer with spaces around it", as: workflowdef.ArgAsNumber, text: " 7\n", want: 7.0},
		{name: "a negative fraction", as: workflowdef.ArgAsNumber, text: "-0.5", want: -0.5},
		{name: "an exponent", as: workflowdef.ArgAsNumber, text: "1e3", want: 1000.0},
		{name: "the bound, 2^53 - 1", as: workflowdef.ArgAsNumber, text: "9007199254740991", want: 9007199254740991.0},
		{name: "the bound, with a fraction part", as: workflowdef.ArgAsNumber, text: "9007199254740991.0", want: 9007199254740991.0},
		{name: "the bound, with an exponent", as: workflowdef.ArgAsNumber, text: "9007199254740991e0", want: 9007199254740991.0},
		{name: "the bound, in a JSON value", as: workflowdef.ArgAsJSON, text: "[9007199254740991, 9.007199254740991e15]", want: []interface{}{9007199254740991.0, 9007199254740991.0}},
		{name: "the bound, negative", as: workflowdef.ArgAsNumber, text: "-9007199254740991", want: -9007199254740991.0},
		{name: "a fraction that rounds to the bound is taken as the bound", as: workflowdef.ArgAsNumber, text: "9007199254740991.4", want: 9007199254740991.0},
		{name: "true", as: workflowdef.ArgAsBool, text: "true", want: true},
		{name: "false with spaces around it", as: workflowdef.ArgAsBool, text: " false ", want: false},
		{name: "a JSON object", as: workflowdef.ArgAsJSON, text: `{"a": [1, "x", null, true], "b": {"c": 0.5}}`,
			want: map[string]interface{}{"a": []interface{}{1.0, "x", nil, true}, "b": map[string]interface{}{"c": 0.5}}},
		{name: "a JSON string", as: workflowdef.ArgAsJSON, text: `"{x}"`, want: "{x}"},
		{name: "a JSON null", as: workflowdef.ArgAsJSON, text: "null", want: nil},
		{name: "a JSON number", as: workflowdef.ArgAsJSON, text: "3", want: 3.0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := bindArg("args.x", "v", tc.as, map[string]string{ParamDir: "/d"}, map[string]string{"v": tc.text, "x": "never read"})
			require.NoError(t, err, "the value converts")
			assert.Equal(t, tc.want, got, "the value the tool receives")
		})
	}
}

// The definition check refuses a mapping of args that has a key which begins
// with "$" and is not a binding, and a number that a tool cannot be given,
// before any state runs. The resolver refuses them too, with the same words,
// so neither reaches a tool when a host calls the engine with a machine it
// did not check.
func TestResolveArgsRefusesWhatTheDefinitionCheckRefuses(t *testing.T) {
	t.Parallel()
	// The variable with the empty name is what a binding with no name would
	// read, if the resolver took the mapping for a binding.
	vars := map[string]string{"": "[]", "v": "1"}
	tests := []struct {
		name string
		args map[string]interface{}
		want string
	}{
		{name: "no $var", args: map[string]interface{}{"x": map[string]interface{}{"$as": "json"}},
			want: `argument args.x: a mapping with a key that begins with "$" binds a run variable and needs "$var"; it has "$as"`},
		{name: "another key", args: map[string]interface{}{"x": []interface{}{map[string]interface{}{"$var": "v", "extra": 1.0}}},
			want: `argument args.x[0]: a variable binding takes "$var" and "$as" and nothing else; it also has "extra"`},
		{name: "a $as that is not a word of it", args: map[string]interface{}{"x": map[string]interface{}{"$var": "v", "$as": "int"}},
			want: `argument args.x.$as: must be one of string, number, bool, json; got the string "int"`},
		{name: "the top level", args: map[string]interface{}{"$var": "v"},
			want: "argument args: " + workflowdef.ArgsTopLevelProblem},
		{name: "a number beyond the exact range", args: map[string]interface{}{"ids": []interface{}{1.0, 100000000000000000001.0}},
			want: `argument args.ids[1]: this number is beyond what a number holds exactly (2^53 - 1 = 9007199254740991), and what args hold may not be the number that was written; write it as a string`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := resolveArgs(argsOf(t, tc.args), map[string]string{ParamDir: "/d"}, vars)
			require.Error(t, err, "the mapping is refused")
			assert.Equal(t, tc.want, err.Error(), "the refusal, with the path of the mapping")
			assert.Nil(t, got, "a refused call has no parameters")
		})
	}
}

// A hook's args that cannot be resolved are the step's failure, as any
// failure of a hook is.
func TestAHooksUnresolvedArgsAreTheStepsFailure(t *testing.T) {
	t.Parallel()
	tools := newRouteTools(map[string]toolFunc{"query": says("two rows")})
	p := statusMachine("hook-args", okRoute, errorRoute)
	p.GetStateMachine().GetStates()["CALL"].GetRoute()[okRoute].Hook = &loomv1.ToolState{Tool: "edge",
		Args: argsOf(t, map[string]interface{}{"to": bind("nobody", "")})}
	_, err := routeOrchestrator(t, tools).ExecutePattern(context.Background(), p)
	var parked *WorkflowSuspended
	require.ErrorAs(t, err, &parked, "the run parks")
	assert.Equal(t, `state "CALL" tool "edge": argument args.to: the run has no variable "nobody"`, parked.Checkpoint.GetError(), "the park's error")
	assert.Empty(t, tools.calls["edge"], "the hook's tool is not called")
	assert.Empty(t, tools.heard("see_error"), "the error route did not run")
}

// The request variables of ExecuteWorkflow ({{name}}, InterpolateVariables)
// are replaced in a tool state's params, and are not replaced in its args.
func TestRequestVariablesAreNotReplacedInArgs(t *testing.T) {
	t.Parallel()
	p := routedMachine("request-vars", okRoute)
	sm := p.GetStateMachine()
	sm.States["CALL"].GetTool().Args = argsOf(t, map[string]interface{}{"sql": "select {{table}}", "id": bind("{{table}}", "")})
	sm.States["AFTER_OK"].GetTool().Params = map[string]string{"sql": "select {{table}}"}
	got := InterpolateVariables(p, map[string]string{"table": "orders"}).GetStateMachine()
	assert.Equal(t, map[string]interface{}{"sql": "select {{table}}", "id": map[string]interface{}{"$var": "{{table}}"}},
		got.GetStates()["CALL"].GetTool().GetArgs().AsMap(), "args are as they were written")
	assert.Equal(t, "select orders", got.GetStates()["AFTER_OK"].GetTool().GetParams()["sql"], "control: params are replaced")
}

// wantResolved asserts that got is what resolveArgs must give for the value
// def of a definition: a string read once with interpolateRun, a binding
// replaced by its variable's value (computed here with encoding/json alone,
// apart from resolveArgs), and every other value as it is.
func wantResolved(t *testing.T, path string, def *structpb.Value, got interface{}, reserved, vars map[string]string) {
	t.Helper()
	switch kind := def.GetKind().(type) {
	case *structpb.Value_StringValue:
		require.Equal(t, interpolateRun(kind.StringValue, reserved, vars), got, "%s: a string is read once, as a params value is", path)
	case *structpb.Value_NumberValue:
		require.Equal(t, kind.NumberValue, got, "%s: a number passes through", path)
	case *structpb.Value_BoolValue:
		require.Equal(t, kind.BoolValue, got, "%s: a boolean passes through", path)
	case *structpb.Value_ListValue:
		list, ok := got.([]interface{})
		require.True(t, ok, "%s: a list stays a list", path)
		require.Len(t, list, len(kind.ListValue.GetValues()), "%s: a list keeps its length", path)
		for i, entry := range kind.ListValue.GetValues() {
			wantResolved(t, workflowdef.ArgIndexPath(path, i), entry, list[i], reserved, vars)
		}
	case *structpb.Value_StructValue:
		fields := kind.StructValue.GetFields()
		name, as, bound, problem := workflowdef.ArgBinding(fields)
		require.Nil(t, problem, "%s: resolveArgs accepted a mapping that is not a binding", path)
		if !bound {
			m, ok := got.(map[string]interface{})
			require.True(t, ok, "%s: a mapping stays a mapping", path)
			require.Len(t, m, len(fields), "%s: a mapping keeps its keys", path)
			for key, entry := range fields {
				wantResolved(t, workflowdef.ArgPath(path, key), entry, m[key], reserved, vars)
			}
			return
		}
		text, has := reserved[name]
		if !has {
			text, has = vars[name]
		}
		require.True(t, has, "%s: resolveArgs bound a variable the run does not have", path)
		switch as {
		case workflowdef.ArgAsString:
			require.Equal(t, text, got, "%s: a string binding is the variable's text, not read again", path)
		case workflowdef.ArgAsBool:
			require.Equal(t, strings.TrimSpace(text) == "true", got, "%s: a bool binding", path)
		default:
			var want interface{}
			require.NoError(t, json.Unmarshal([]byte(text), &want), "%s: resolveArgs converted text that is not JSON", path)
			require.True(t, reflect.DeepEqual(want, got), "%s: a %s binding is the variable's JSON value, not read again", path, as)
		}
	default:
		require.Nil(t, got, "%s: null passes through", path)
	}
}

// FuzzResolveArgs gives the resolver any JSON object as a tool's args and
// any two variables. A definition comes from a file a person wrote or from a
// model, and a variable holds a model's words or a tool's rows, so the
// resolver must never panic. When it succeeds, no binding of the definition
// is left in the result, a string is read once, and a value that was put in
// is not read again (wantResolved). It refuses what the definition check
// refuses, and its error does not have a variable's value.
func FuzzResolveArgs(f *testing.F) {
	f.Add(`{"sql":"select {n} {loom_state}","id":{"$var":"id","$as":"number"}}`, "id", "42", "n", "{id} {loom_dir}")
	f.Add(`{"rows":{"$var":"rows","$as":"json"},"who":{"$var":"n"}}`, "rows", `[{"$var":"n"},"{n}",1.5,null]`, "n", `{"$var":"rows"}`)
	f.Add(`{"a":[{"b":{"$var":"x","$as":"bool"}},{"$var":"loom_message"}],"c":{"{x}":"{x}{x}"}}`, "x", "true", "loom_message", "shadowed")
	f.Add(`{"bad":{"$as":"number"}}`, "a", "1", "b", "2")
	f.Add(`{"$var":"x"}`, "x", "1", "y", "2")
	f.Add(`{"n":{"$var":"x","$as":"number"}}`, "x", "9007199254740993", "y", "abc")
	f.Add(`{"n":{"$var":"x","$as":"json"},"m":{"$var":"y","$as":"int"}}`, "x", `{"k":[1e999]}`, "y", "")
	f.Add(`{"deep":[[[[{"$var":"gone"}]]]],"k":null}`, "", "", "x", "{x}")
	f.Add(`{"id":100000000000000000001,"m":[-9223372036854775809,9007199254740992]}`, "a", "1", "b", "2")
	f.Add(`{"ok":9007199254740991,"n":{"$var":"a","$as":"number"},"j":{"$var":"b","$as":"json"}}`, "a", "9007199254740993.0", "b", "[9007199254740993e0, 9007199254740991.0]")
	f.Add(`{"n":{"$var":"a","$as":"number"},"j":{"$var":"b","$as":"json"}}`, "a", "100000000000000000001.0", "b", `{"k":[1e20]}`)
	f.Fuzz(func(t *testing.T, argsJSON, name1, value1, name2, value2 string) {
		var raw map[string]interface{}
		if err := json.Unmarshal([]byte(argsJSON), &raw); err != nil {
			t.Skip("not a JSON object")
		}
		args, err := structpb.NewStruct(raw)
		if err != nil {
			t.Skip("not a Struct")
		}
		vars := map[string]string{name1: value1, name2: value2}
		reserved := map[string]string{ParamDir: "/work", ParamState: "CALL", ParamSignal: "", ParamMessage: "the {loom_dir} message", ParamRun: "run-1"}

		got, err := resolveArgs(args, reserved, vars)

		// What the definition check refuses, the resolver refuses.
		checked := ValidateStateMachine(&loomv1.StateMachinePattern{EntryState: "CALL", States: map[string]*loomv1.WorkflowState{
			"CALL": {Body: &loomv1.WorkflowState_Tool{Tool: &loomv1.ToolState{Tool: "query", Args: args}}, Route: map[string]*loomv1.Transition{"done": to("FIN")}},
			"FIN":  {Terminal: true},
		}})
		if checked != nil {
			require.Error(t, err, "the resolver must refuse the args the definition check refuses: %v", checked)
		}
		if err != nil {
			var failure *argError
			require.True(t, errors.As(err, &failure), "every refusal is an argError, got %T", err)
			require.True(t, strings.HasPrefix(failure.path, argsPath), "the refusal names the path of the argument")
			// A value long enough to tell from the fixed words of a message
			// must not be in it, unless the definition itself has that text
			// (a key, a variable's name).
			written := name1 + "\x00" + name2 + "\x00" + textOf(raw)
			for _, value := range []string{value1, value2} {
				if len(value) >= 12 && !strings.Contains(written, value) {
					require.NotContains(t, err.Error(), value, "the refusal must not have a variable's value")
				}
			}
			return
		}

		require.Len(t, got, len(args.GetFields()), "the result has the keys of args")
		for key, def := range args.GetFields() {
			wantResolved(t, workflowdef.ArgPath(argsPath, key), def, got[key], reserved, vars)
		}
		// With no variable whose JSON has the key "$var", no mapping with
		// that key can be in the result: every binding was replaced.
		if !holdsVarKey(value1) && !holdsVarKey(value2) {
			body, marshalErr := json.Marshal(got)
			require.NoError(t, marshalErr, "the result is JSON")
			var back interface{}
			require.NoError(t, json.Unmarshal(body, &back), "the result reads back")
			require.False(t, hasVarKey(back), "a binding was left in the result")
		}
	})
}

// holdsVarKey reports whether text, read as JSON, has a mapping with the key
// "$var" (a binding with "$as: json" puts such a value in as data).
func holdsVarKey(text string) bool {
	var value interface{}
	return json.Unmarshal([]byte(text), &value) == nil && hasVarKey(value)
}

// textOf is every key and every string of a decoded JSON value, joined.
func textOf(v interface{}) string {
	var b strings.Builder
	var walk func(interface{})
	walk = func(v interface{}) {
		switch value := v.(type) {
		case string:
			b.WriteString(value + "\x00")
		case map[string]interface{}:
			for key, entry := range value {
				b.WriteString(key + "\x00")
				walk(entry)
			}
		case []interface{}:
			for _, entry := range value {
				walk(entry)
			}
		}
	}
	walk(v)
	return b.String()
}

// hasVarKey reports whether a decoded JSON value has, at any depth, a mapping
// with the key "$var".
func hasVarKey(v interface{}) bool {
	switch value := v.(type) {
	case map[string]interface{}:
		if _, has := value[workflowdef.ArgVarKey]; has {
			return true
		}
		for _, entry := range value {
			if hasVarKey(entry) {
				return true
			}
		}
	case []interface{}:
		for _, entry := range value {
			if hasVarKey(entry) {
				return true
			}
		}
	}
	return false
}

// A failed result of the tool is not confused with args: a tool that gets
// its args and reports failure is a failed call with the tool's own text.
func TestAToolWithArgsThatFailsReportsItsOwnFailure(t *testing.T) {
	t.Parallel()
	tools := newRouteTools(map[string]toolFunc{"query": func(context.Context, map[string]interface{}) (*shuttle.Result, error) {
		return &shuttle.Result{Success: false, Error: &shuttle.Error{Code: "QUERY_FAILED", Message: "syntax error near 42"}}, nil
	}})
	result, err := routeOrchestrator(t, tools).ExecutePattern(WithRunVars(context.Background(), map[string]string{"id": "42"}),
		argsMachine(t, "args-then-failure", map[string]interface{}{"id": bind("id", workflowdef.ArgAsNumber)}, okRoute, errorRoute))
	require.NoError(t, err, "the run ends")
	assert.Equal(t, "HANDLED", result.GetMetadata()["terminal_state"], "the failure takes the error route")
	require.Len(t, tools.calls["query"], 1, "the tool was called")
	assert.Equal(t, 42.0, tools.calls["query"][0]["id"], "with its typed argument")
	assert.Equal(t, `state "CALL" tool "query" reported failure: syntax error near 42`, resultOf(t, result.GetAgentResults(), "CALL").GetOutput(), "the tool's own failure")
}
