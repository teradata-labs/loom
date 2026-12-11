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

package workflowdef

import (
	"errors"
	"math"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/structpb"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
)

// argsMachine is a state-machine spec whose one tool state DO has the tool
// mapping tool (YAML, in flow style), and whose edge has the mapping edge
// when it is not empty.
func argsMachine(tool, edge string) string {
	route := "FIN"
	if edge != "" {
		route = edge
	}
	return "type: state-machine\nentry_state: DO\nstates:\n  DO:\n    tool: " + tool + "\n    route: {done: " + route + "}\n  FIN: {terminal: true}\n"
}

// TestToolArgsAreRefusedByTheCheckAndTheLoaderAlike has one row per refusal
// of a tool's typed arguments. Each spec goes to CheckStateMachineSpec (what
// pkg/validation calls) and to LoadStateMachine (what pkg/orchestration
// calls): both give the same text, with the path of the argument. A row with
// wantMachine is a defect that ValidateStateMachine finds, so the engine
// refuses the same machine with the same text when it gets the proto.
func TestToolArgsAreRefusedByTheCheckAndTheLoaderAlike(t *testing.T) {
	t.Parallel()
	const prefix = "invalid workflow structure: "
	tests := []struct {
		name        string
		spec        string
		want        string
		wantMachine bool
	}{
		// The definition check: params or args, and the "$" rule.
		{name: "a tool state with params and args",
			spec:        argsMachine(`{name: q, params: {a: b}, args: {c: 1}}`, ""),
			want:        prefix + `state "DO" tool gives both params and args; a tool takes one of them`,
			wantMachine: true},
		{name: "a hook with params and args",
			spec:        argsMachine(`{name: q}`, `{next_state: FIN, hook: {name: h, params: {a: b}, args: {c: 1}}}`),
			want:        prefix + `state "DO" signal "done" hook gives both params and args; a tool takes one of them`,
			wantMachine: true},
		{name: "a computed destination with params and args",
			spec:        argsMachine(`{name: q}`, `{next_tool: {name: n, params: {a: b}, args: {c: 1}}}`),
			want:        prefix + `state "DO" signal "done" next_tool gives both params and args; a tool takes one of them`,
			wantMachine: true},
		{name: "params and an args key with no entry",
			spec:        argsMachine(`{name: q, params: {a: b}, args: {}}`, ""),
			want:        prefix + `state "DO" tool gives both params and args; a tool takes one of them`,
			wantMachine: true},
		{name: "a hook with params and an args key with no entry",
			spec:        argsMachine(`{name: q}`, `{next_state: FIN, hook: {name: h, params: {a: b}, args: {}}}`),
			want:        prefix + `state "DO" signal "done" hook gives both params and args; a tool takes one of them`,
			wantMachine: true},
		{name: "a binding with no $var",
			spec:        argsMachine(`{name: q, args: {where: {$as: number}}}`, ""),
			want:        prefix + `state "DO" tool args.where: a mapping with a key that begins with "$" binds a run variable and needs "$var"; it has "$as"`,
			wantMachine: true},
		{name: "a literal key that begins with $",
			spec:        argsMachine(`{name: q, args: {filter: {age: {$gt: 21, unit: years}}}}`, ""),
			want:        prefix + `state "DO" tool args.filter.age: a mapping with a key that begins with "$" binds a run variable and needs "$var"; it has "$gt", "unit"`,
			wantMachine: true},
		{name: "an empty $var",
			spec:        argsMachine(`{name: q, args: {id: {$var: "  "}}}`, ""),
			want:        prefix + `state "DO" tool args.id.$var: must be the name of a run variable, a string that is not empty`,
			wantMachine: true},
		{name: "a $var that is not a string",
			spec:        argsMachine(`{name: q, args: {id: {$var: 7}}}`, ""),
			want:        prefix + `state "DO" tool args.id.$var: must be the name of a run variable, a string that is not empty`,
			wantMachine: true},
		{name: "a $var with no value",
			spec:        argsMachine(`{name: q, args: {id: {$var: }}}`, ""),
			want:        prefix + `state "DO" tool args.id.$var: must be the name of a run variable, a string that is not empty`,
			wantMachine: true},
		{name: "a $as that is not one of the four words",
			spec:        argsMachine(`{name: q, args: {id: {$var: id, $as: int}}}`, ""),
			want:        prefix + `state "DO" tool args.id.$as: must be one of string, number, bool, json; got the string "int"`,
			wantMachine: true},
		{name: "a $as that is not a string",
			spec:        argsMachine(`{name: q, args: {id: {$var: id, $as: [number]}}}`, ""),
			want:        prefix + `state "DO" tool args.id.$as: must be one of string, number, bool, json; got a list`,
			wantMachine: true},
		{name: "a binding with another key",
			spec:        argsMachine(`{name: q, args: {id: {$var: id, default: 0}}}`, ""),
			want:        prefix + `state "DO" tool args.id: a variable binding takes "$var" and "$as" and nothing else; it also has "default"`,
			wantMachine: true},
		{name: "a binding with another $ key",
			spec:        argsMachine(`{name: q, args: {id: {$var: id, $default: 0}}}`, ""),
			want:        prefix + `state "DO" tool args.id: a variable binding takes "$var" and "$as" and nothing else; it also has "$default"`,
			wantMachine: true},
		{name: "a defect deep in a list",
			spec:        argsMachine(`{name: q, args: {filters: [{value: 1}, {value: {$var: v, $as: text}}]}}`, ""),
			want:        prefix + `state "DO" tool args.filters[1].value.$as: must be one of string, number, bool, json; got the string "text"`,
			wantMachine: true},
		{name: "the top level of args as a binding",
			spec:        argsMachine(`{name: q, args: {$var: all, $as: json}}`, ""),
			want:        prefix + `state "DO" tool args: the top level of args is the tool's parameters and cannot be a variable binding; bind each argument`,
			wantMachine: true},
		{name: "a defect in a hook's args",
			spec:        argsMachine(`{name: q}`, `{next_state: FIN, hook: {name: h, args: {n: {$var: ""}}}}`),
			want:        prefix + `state "DO" signal "done" hook args.n.$var: must be the name of a run variable, a string that is not empty`,
			wantMachine: true},
		{name: "a defect in a computed destination's args",
			spec:        argsMachine(`{name: q}`, `{next_tool: {name: n, args: {n: {$as: json}}}}`),
			want:        prefix + `state "DO" signal "done" next_tool args.n: a mapping with a key that begins with "$" binds a run variable and needs "$var"; it has "$as"`,
			wantMachine: true},
		{name: "a defect in the args of a child machine's tool",
			spec: "type: state-machine\nentry_state: RUN\nstates:\n  RUN:\n    delegate:\n      workflow:\n        type: state-machine\n        entry_state: A\n        states:\n" +
				"          A: {tool: {name: q, args: {id: {$as: number}}}, route: {done: DONE}}\n          DONE: {terminal: true}\n    route: {done: FIN}\n  FIN: {terminal: true}\n",
			want:        `state "RUN" delegated workflow: ` + prefix + `state "A" tool args.id: a mapping with a key that begins with "$" binds a run variable and needs "$var"; it has "$as"`,
			wantMachine: true},

		// The loader: what only the YAML shows.
		{name: "args that are not a mapping",
			spec: argsMachine(`{name: q, args: "limit=5"}`, ""),
			want: prefix + `spec.states.DO.tool.args: must be a mapping, got the string "limit=5"`},
		{name: "an integer a number cannot hold exactly",
			spec: argsMachine(`{name: q, args: {id: 9007199254740993}}`, ""),
			want: prefix + `spec.states.DO.tool.args.id: the integer 9007199254740993 is beyond what a number holds exactly (2^53 - 1 = 9007199254740991); write it as a string`},
		{name: "a negative integer a number cannot hold exactly",
			spec: argsMachine(`{name: q, args: {id: -9007199254740993}}`, ""),
			want: prefix + `spec.states.DO.tool.args.id: the integer -9007199254740993 is beyond what a number holds exactly (2^53 - 1 = 9007199254740991); write it as a string`},
		{name: "an unsigned integer beyond the int64 range",
			spec: argsMachine(`{name: q, args: {ids: [1, 18446744073709551615]}}`, ""),
			want: prefix + `spec.states.DO.tool.args.ids[1]: the integer 18446744073709551615 is beyond what a number holds exactly (2^53 - 1 = 9007199254740991); write it as a string`},
		{name: "2^53, which 2^53 + 1 rounds to",
			spec: argsMachine(`{name: q, args: {id: 9007199254740992}}`, ""),
			want: prefix + `spec.states.DO.tool.args.id: the integer 9007199254740992 is beyond what a number holds exactly (2^53 - 1 = 9007199254740991); write it as a string`},
		{name: "2^53 + 1 with a fraction part, which YAML reads as the float 2^53",
			spec: argsMachine(`{name: q, args: {id: 9007199254740993.0}}`, ""),
			want: prefix + `spec.states.DO.tool.args.id: this number is beyond what a number holds exactly (2^53 - 1 = 9007199254740991), and what args hold may not be the number that was written; write it as a string`},
		{name: "2^53 + 1 with an exponent, which YAML reads as the float 2^53",
			spec: argsMachine(`{name: q, args: {ids: [1, -9007199254740993e0]}}`, ""),
			want: prefix + `spec.states.DO.tool.args.ids[1]: this number is beyond what a number holds exactly (2^53 - 1 = 9007199254740991), and what args hold may not be the number that was written; write it as a string`},
		{name: "an integer too large for an int64, which YAML reads as a float",
			spec: argsMachine(`{name: q, args: {id: 100000000000000000001}}`, ""),
			want: prefix + `spec.states.DO.tool.args.id: this number is beyond what a number holds exactly (2^53 - 1 = 9007199254740991), and what args hold may not be the number that was written; write it as a string`},
		{name: "a negative integer one below the int64 range",
			spec: argsMachine(`{name: q, args: {where: {id: -9223372036854775809}}}`, ""),
			want: prefix + `spec.states.DO.tool.args.where.id: this number is beyond what a number holds exactly (2^53 - 1 = 9007199254740991), and what args hold may not be the number that was written; write it as a string`},
		{name: "a float beyond the exact range",
			spec: argsMachine(`{name: q, args: {ids: [1, 1e+20]}}`, ""),
			want: prefix + `spec.states.DO.tool.args.ids[1]: this number is beyond what a number holds exactly (2^53 - 1 = 9007199254740991), and what args hold may not be the number that was written; write it as a string`},
		{name: "not a number",
			spec: argsMachine(`{name: q, args: {ratio: .nan}}`, ""),
			want: prefix + `spec.states.DO.tool.args.ratio: must be a finite number, got NaN`},
		{name: "infinity",
			spec: argsMachine(`{name: q, args: {deep: {ratio: -.inf}}}`, ""),
			want: prefix + `spec.states.DO.tool.args.deep.ratio: must be a finite number, got -Inf`},
		{name: "a mapping with a key that is not a string",
			spec: argsMachine(`{name: q, args: {by: {1: a}}}`, ""),
			want: prefix + `spec.states.DO.tool.args.by: must be a string, a number, a boolean, a list or a mapping, got a mapping with a key that is not a string`},
		{name: "a date that is not in quotes",
			spec: argsMachine(`{name: q, args: {since: 2026-01-31}}`, ""),
			want: prefix + `spec.states.DO.tool.args.since: is a date or a time that is not in quotes; write it in quotes to give the tool that text`},
		{name: "an unknown key of the tool beside args",
			spec: argsMachine(`{name: q, args: {a: 1}, arg: {b: 2}}`, ""),
			want: prefix + `spec.states.DO.tool.arg: unknown key; the keys here are args, name, output_var, params, route_on`},
		{name: "an unknown key of a hook: only a hook's keys are listed",
			spec: argsMachine(`{name: q}`, `{next_state: FIN, hook: {name: h, outputvar: rows}}`),
			want: prefix + `spec.states.DO.route.done.hook.outputvar: unknown key; the keys here are args, name, params`},
		{name: "an unknown key of a computed destination: only its keys are listed",
			spec: argsMachine(`{name: q}`, `{next_tool: {name: n, route: status}}`),
			want: prefix + `spec.states.DO.route.done.next_tool.route: unknown key; the keys here are args, name, params`},
		{name: "an unknown key of a hook that also has a key of a state's tool",
			spec: argsMachine(`{name: q}`, `{next_state: FIN, hook: {name: h, output_var: rows, arg: 1}}`),
			want: prefix + `spec.states.DO.route.done.hook.arg: unknown key; the keys here are args, name, params`},
		{name: "an empty params key and args",
			spec: argsMachine(`{name: q, params: {}, args: {c: 1}}`, ""),
			want: prefix + `spec.states.DO.tool: gives both params and args; a tool takes one of them`},
		{name: "an empty params key and an empty args key",
			spec: argsMachine(`{name: q, params: {}, args: {}}`, ""),
			want: prefix + `spec.states.DO.tool: gives both params and args; a tool takes one of them`},
		{name: "an empty params key and args, on a computed destination",
			spec: argsMachine(`{name: q}`, `{next_tool: {name: n, params: {}, args: {c: 1}}}`),
			want: prefix + `spec.states.DO.route.done.next_tool: gives both params and args; a tool takes one of them`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			checkErr := CheckStateMachineSpec(specOf(t, tt.spec))
			require.Error(t, checkErr, "CheckStateMachineSpec must refuse the spec")
			assert.Equal(t, tt.want, checkErr.Error(), "the refusal, with the path of the argument")
			assert.ErrorIs(t, checkErr, ErrInvalidWorkflow, "the refusal must be an ErrInvalidWorkflow")
			assert.Equal(t, tt.wantMachine, errors.Is(checkErr, ErrInvalidMachine), "only a defect of the definition is an ErrInvalidMachine")

			pattern, loadErr := LoadStateMachine(specOf(t, tt.spec), refuseOther)
			require.Error(t, loadErr, "LoadStateMachine must refuse the spec")
			assert.Nil(t, pattern, "a refused spec gives no pattern")
			assert.Equal(t, checkErr.Error(), loadErr.Error(), "the check and the loader must give the same text")
		})
	}
}

// argsOfTool builds a Struct from a Go map, for a machine a host builds
// itself.
func argsOfTool(t *testing.T, fields map[string]interface{}) *structpb.Struct {
	t.Helper()
	args, err := structpb.NewStruct(fields)
	require.NoError(t, err, "the test's args must be a Struct")
	return args
}

// TestValidateStateMachineChecksAToolsArgs: a machine that a host builds as
// a proto message, without the loader, is refused by ValidateStateMachine
// with the text the loader gives (less its prefix).
func TestValidateStateMachineChecksAToolsArgs(t *testing.T) {
	t.Parallel()
	machine := func(body, hook, next *loomv1.ToolState) *loomv1.StateMachinePattern {
		edge := &loomv1.Transition{Target: &loomv1.Transition_NextState{NextState: "FIN"}, Hook: hook}
		if next != nil {
			edge.Target = &loomv1.Transition_NextTool{NextTool: next}
		}
		return &loomv1.StateMachinePattern{EntryState: "DO", States: map[string]*loomv1.WorkflowState{
			"DO":  {Body: &loomv1.WorkflowState_Tool{Tool: body}, Route: map[string]*loomv1.Transition{"done": edge}},
			"FIN": {Terminal: true},
		}}
	}
	bad := map[string]interface{}{"id": map[string]interface{}{"$var": "id", "$as": "int"}}
	tests := []struct {
		name string
		sm   *loomv1.StateMachinePattern
		want string // "" when the machine is accepted
	}{
		{name: "args with a binding and data",
			sm: machine(&loomv1.ToolState{Tool: "q", Args: argsOfTool(t, map[string]interface{}{
				"id": map[string]interface{}{"$var": "id", "$as": "number"}, "where": map[string]interface{}{"name": "x", "tags": []interface{}{"a", 1.0, nil}}})}, nil, nil)},
		{name: "params alone", sm: machine(&loomv1.ToolState{Tool: "q", Params: map[string]string{"a": "b"}}, nil, nil)},
		{name: "args with no field", sm: machine(&loomv1.ToolState{Tool: "q", Args: &structpb.Struct{}}, nil, nil)},
		{name: "params and args with no field", sm: machine(&loomv1.ToolState{Tool: "q", Params: map[string]string{"a": "b"}, Args: &structpb.Struct{}}, nil, nil),
			want: `state "DO" tool gives both params and args; a tool takes one of them`},
		{name: "a hook with params and args with no field", sm: machine(&loomv1.ToolState{Tool: "q"}, &loomv1.ToolState{Tool: "h", Params: map[string]string{"a": "b"}, Args: &structpb.Struct{}}, nil),
			want: `state "DO" signal "done" hook gives both params and args; a tool takes one of them`},
		{name: "params and args", sm: machine(&loomv1.ToolState{Tool: "q", Params: map[string]string{"a": "b"}, Args: argsOfTool(t, map[string]interface{}{"c": 1.0})}, nil, nil),
			want: `state "DO" tool gives both params and args; a tool takes one of them`},
		{name: "a defect in the body's args", sm: machine(&loomv1.ToolState{Tool: "q", Args: argsOfTool(t, bad)}, nil, nil),
			want: `state "DO" tool args.id.$as: must be one of string, number, bool, json; got the string "int"`},
		{name: "a defect in a hook's args", sm: machine(&loomv1.ToolState{Tool: "q"}, &loomv1.ToolState{Tool: "h", Args: argsOfTool(t, bad)}, nil),
			want: `state "DO" signal "done" hook args.id.$as: must be one of string, number, bool, json; got the string "int"`},
		{name: "a defect in a computed destination's args", sm: machine(&loomv1.ToolState{Tool: "q"}, nil, &loomv1.ToolState{Tool: "n", Args: argsOfTool(t, bad)}),
			want: `state "DO" signal "done" next_tool args.id.$as: must be one of string, number, bool, json; got the string "int"`},
		{name: "the top level as a binding", sm: machine(&loomv1.ToolState{Tool: "q", Args: argsOfTool(t, map[string]interface{}{"$var": "all"})}, nil, nil),
			want: `state "DO" tool args: the top level of args is the tool's parameters and cannot be a variable binding; bind each argument`},
		// A definition that came through JSON holds every number as a
		// float64: the two integers below arrive as these values.
		{name: "the bound, 2^53 - 1", sm: machine(&loomv1.ToolState{Tool: "q", Args: argsOfTool(t, map[string]interface{}{"id": 9007199254740991.0, "least": -9007199254740991.0})}, nil, nil)},
		{name: "2^53, which 2^53 + 1 rounds to", sm: machine(&loomv1.ToolState{Tool: "q", Args: argsOfTool(t, map[string]interface{}{"id": 9007199254740992.0})}, nil, nil),
			want: `state "DO" tool args.id: this number is beyond what a number holds exactly (2^53 - 1 = 9007199254740991), and what args hold may not be the number that was written; write it as a string`},
		{name: "-2^53", sm: machine(&loomv1.ToolState{Tool: "q", Args: argsOfTool(t, map[string]interface{}{"id": -9007199254740992.0})}, nil, nil),
			want: `state "DO" tool args.id: this number is beyond what a number holds exactly (2^53 - 1 = 9007199254740991), and what args hold may not be the number that was written; write it as a string`},
		{name: "100000000000000000001", sm: machine(&loomv1.ToolState{Tool: "q", Args: argsOfTool(t, map[string]interface{}{"id": 100000000000000000001.0})}, nil, nil),
			want: `state "DO" tool args.id: this number is beyond what a number holds exactly (2^53 - 1 = 9007199254740991), and what args hold may not be the number that was written; write it as a string`},
		{name: "-9223372036854775809, deep in a list", sm: machine(&loomv1.ToolState{Tool: "q", Args: argsOfTool(t, map[string]interface{}{"ids": []interface{}{1.0, map[string]interface{}{"id": -9223372036854775809.0}}})}, nil, nil),
			want: `state "DO" tool args.ids[1].id: this number is beyond what a number holds exactly (2^53 - 1 = 9007199254740991), and what args hold may not be the number that was written; write it as a string`},
		{name: "the next float above the exact range", sm: machine(&loomv1.ToolState{Tool: "q", Args: argsOfTool(t, map[string]interface{}{"id": 9007199254740994.0})}, nil, nil),
			want: `state "DO" tool args.id: this number is beyond what a number holds exactly (2^53 - 1 = 9007199254740991), and what args hold may not be the number that was written; write it as a string`},
		{name: "a number in a hook's args", sm: machine(&loomv1.ToolState{Tool: "q"}, &loomv1.ToolState{Tool: "h", Args: argsOfTool(t, map[string]interface{}{"n": -9007199254740994.0})}, nil),
			want: `state "DO" signal "done" hook args.n: this number is beyond what a number holds exactly (2^53 - 1 = 9007199254740991), and what args hold may not be the number that was written; write it as a string`},
		{name: "not a number", sm: machine(&loomv1.ToolState{Tool: "q", Args: &structpb.Struct{Fields: map[string]*structpb.Value{"r": structpb.NewNumberValue(math.NaN())}}}, nil, nil),
			want: `state "DO" tool args.r: must be a finite number, got NaN`},
		{name: "infinity", sm: machine(&loomv1.ToolState{Tool: "q", Args: &structpb.Struct{Fields: map[string]*structpb.Value{"r": structpb.NewNumberValue(math.Inf(-1))}}}, nil, nil),
			want: `state "DO" tool args.r: must be a finite number, got -Inf`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := ValidateStateMachine(tt.sm)
			if tt.want == "" {
				require.NoError(t, err, "the machine has no defect")
				return
			}
			require.Error(t, err, "the machine must be refused")
			assert.Equal(t, tt.want, err.Error(), "the refusal, with the path of the argument")
			assert.ErrorIs(t, err, ErrInvalidMachine, "the refusal is a defect of the definition")
		})
	}
}

// TestToolArgsLoadWithTheirTypes: the YAML `args:` mapping is data. Each
// value keeps its type, a key the loader does not know is kept, and a
// binding is kept as its mapping for the engine to resolve.
func TestToolArgsLoadWithTheirTypes(t *testing.T) {
	t.Parallel()
	spec := argsMachine(`{name: q, args: {text: "select {n}", count: 3, exact: 9007199254740991, least: -9007199254740991, exact_fraction: 9007199254740991.0, exact_exponent: 9007199254740991e0, ratio: 0.5, big: 9.007199254740991e+15, on: true, off: false, none: , `+
		`list: [a, 2, false, null, [x], {k: v}], nest: {any_key: {deeper: 1}, rout: kept}, id: {$var: customer, $as: number}, name: {$var: who}}}`,
		`{next_state: FIN, hook: {name: h, args: {to: {$var: lead}}}}`)
	pattern, err := LoadStateMachine(specOf(t, spec), refuseOther)
	require.NoError(t, err, "a machine with typed args loads")
	states := pattern.GetStateMachine().GetStates()
	tool := states["DO"].GetTool()
	assert.Empty(t, tool.GetParams(), "a tool with args has no params")

	want := map[string]interface{}{
		"text": "select {n}", "count": 3.0, "exact": 9007199254740991.0, "least": -9007199254740991.0, "exact_fraction": 9007199254740991.0, "exact_exponent": 9007199254740991.0, "ratio": 0.5, "big": 9007199254740991.0,
		"on": true, "off": false, "none": nil,
		"list": []interface{}{"a", 2.0, false, nil, []interface{}{"x"}, map[string]interface{}{"k": "v"}},
		"nest": map[string]interface{}{"any_key": map[string]interface{}{"deeper": 1.0}, "rout": "kept"},
		"id":   map[string]interface{}{"$var": "customer", "$as": "number"},
		"name": map[string]interface{}{"$var": "who"},
	}
	assert.Equal(t, want, tool.GetArgs().AsMap(), "each argument keeps its type")
	assert.Equal(t, map[string]interface{}{"to": map[string]interface{}{"$var": "lead"}},
		states["DO"].GetRoute()["done"].GetHook().GetArgs().AsMap(), "a hook's args load too")

	plain, err := LoadStateMachine(specOf(t, argsMachine(`{name: q, params: {a: b}, args: }`, "")), refuseOther)
	require.NoError(t, err, "args written with no value is a key that is not there, beside params too")
	assert.Nil(t, plain.GetStateMachine().GetStates()["DO"].GetTool().GetArgs(), "no args")

	typed, err := LoadStateMachine(specOf(t, argsMachine(`{name: q, params: , args: {c: 1}}`, "")), refuseOther)
	require.NoError(t, err, "params written with no value is a key that is not there, beside args too")
	assert.Equal(t, map[string]interface{}{"c": 1.0}, typed.GetStateMachine().GetStates()["DO"].GetTool().GetArgs().AsMap(), "the args")

	empty, err := LoadStateMachine(specOf(t, argsMachine(`{name: q, args: {}}`, "")), refuseOther)
	require.NoError(t, err, "an args key with no entry, alone, loads")
	assert.NotNil(t, empty.GetStateMachine().GetStates()["DO"].GetTool().GetArgs(), "the args key is kept")
}

// TestArgBinding: which mappings of args are a binding, which are data, and
// which are refused.
func TestArgBinding(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name               string
		fields             map[string]interface{}
		wantName, wantAs   string
		wantBound          bool
		wantKey, wantWrong string
	}{
		{name: "data", fields: map[string]interface{}{"a": 1.0, "var": "x"}},
		{name: "an empty mapping", fields: map[string]interface{}{}},
		{name: "a binding", fields: map[string]interface{}{"$var": "id"}, wantName: "id", wantAs: ArgAsString, wantBound: true},
		{name: "a binding with a type", fields: map[string]interface{}{"$var": "rows", "$as": "json"}, wantName: "rows", wantAs: ArgAsJSON, wantBound: true},
		{name: "the name is kept as it is written", fields: map[string]interface{}{"$var": " id "}, wantName: " id ", wantAs: ArgAsString, wantBound: true},
		{name: "no $var", fields: map[string]interface{}{"$as": "bool"}, wantBound: true, wantWrong: `needs "$var"`},
		{name: "an empty $var", fields: map[string]interface{}{"$var": ""}, wantBound: true, wantKey: ArgVarKey, wantWrong: "a string that is not empty"},
		{name: "a $var that is null", fields: map[string]interface{}{"$var": nil}, wantBound: true, wantKey: ArgVarKey, wantWrong: "a string that is not empty"},
		{name: "a $as that is not a word of it", fields: map[string]interface{}{"$var": "id", "$as": "String"}, wantBound: true, wantKey: ArgAsKey, wantWrong: `got the string "String"`},
		{name: "another key", fields: map[string]interface{}{"$var": "id", "limit": 1.0}, wantBound: true, wantWrong: `it also has "limit"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			name, as, bound, problem := ArgBinding(argsOfTool(t, tt.fields).GetFields())
			assert.Equal(t, tt.wantBound, bound, "whether the mapping has a key that begins with $")
			if tt.wantWrong != "" {
				require.NotNil(t, problem, "the mapping is refused")
				assert.Equal(t, tt.wantKey, problem.Key, "the key the problem is at")
				assert.Contains(t, problem.Problem, tt.wantWrong, "what is wrong")
				wantPath := "args.x"
				if tt.wantKey != "" {
					wantPath = "args.x." + tt.wantKey
				}
				assert.Equal(t, wantPath, problem.At("args.x"), "the path of the problem")
				assert.True(t, strings.HasSuffix(problem.Error(), problem.Problem), "the error ends with the problem")
				return
			}
			require.Nil(t, problem, "the mapping is not refused")
			assert.Equal(t, tt.wantName, name, "the variable")
			assert.Equal(t, tt.wantAs, as, "the type")
		})
	}
}

// TestOutputVarIsRefusedByTheCheckAndTheLoaderAlike has one row per refusal
// of a tool's output_var. Each spec goes to CheckStateMachineSpec and to
// LoadStateMachine: both give the same text.
func TestOutputVarIsRefusedByTheCheckAndTheLoaderAlike(t *testing.T) {
	t.Parallel()
	const prefix = "invalid workflow structure: "
	type row struct {
		name        string
		spec        string
		want        string
		wantMachine bool
	}
	tests := []row{
		{name: "a name of the engine's own",
			spec:        argsMachine(`{name: q, output_var: __rows}`, ""),
			want:        prefix + `state "DO" tool output_var "__rows": a name that begins with "__" is the engine's own`,
			wantMachine: true},
		{name: "a name of the engine's own, with spaces around it",
			spec:        argsMachine(`{name: q, output_var: "  __records "}`, ""),
			want:        prefix + `state "DO" tool output_var "__records": a name that begins with "__" is the engine's own`,
			wantMachine: true},
		{name: "a name that seats an agent in a copy of a conversation",
			spec:        argsMachine(`{name: q, output_var: "fork:coder"}`, ""),
			want:        prefix + `state "DO" tool output_var "fork:coder": a name that begins with "fork:" or "session:" seats an agent in a conversation`,
			wantMachine: true},
		{name: "a name that seats an agent in a conversation",
			spec:        argsMachine(`{name: q, output_var: "session:coder"}`, ""),
			want:        prefix + `state "DO" tool output_var "session:coder": a name that begins with "fork:" or "session:" seats an agent in a conversation`,
			wantMachine: true},
		{name: "a name that is only spaces",
			spec:        argsMachine(`{name: q, output_var: "   "}`, ""),
			want:        prefix + `state "DO" tool output_var: must name a run variable; it is blank`,
			wantMachine: true},
		{name: "on a hook",
			spec:        argsMachine(`{name: q}`, `{next_state: FIN, hook: {name: h, output_var: rows}}`),
			want:        prefix + `state "DO" signal "done" hook gives output_var; only the tool of a state's body keeps its output in a run variable`,
			wantMachine: true},
		{name: "on a computed destination",
			spec:        argsMachine(`{name: q}`, `{next_tool: {name: n, output_var: rows}}`),
			want:        prefix + `state "DO" signal "done" next_tool gives output_var; only the tool of a state's body keeps its output in a run variable`,
			wantMachine: true},

		// The loader: what only the YAML shows.
		{name: "an empty name",
			spec: argsMachine(`{name: q, output_var: ""}`, ""),
			want: prefix + `spec.states.DO.tool.output_var: must name a run variable; it is empty`},
		{name: "a name that is not a string",
			spec: argsMachine(`{name: q, output_var: [rows]}`, ""),
			want: prefix + `spec.states.DO.tool.output_var: must be a string, got a list`},
		{name: "an unknown key of the tool beside output_var",
			spec: argsMachine(`{name: q, output_var: rows, output: rows}`, ""),
			want: prefix + `spec.states.DO.tool.output: unknown key; the keys here are args, name, output_var, params, route_on`},
	}
	for _, reserved := range []string{ParamDir, ParamState, ParamSignal, ParamMessage, ParamRun} {
		tests = append(tests, row{name: "the reserved parameter " + reserved,
			spec:        argsMachine(`{name: q, output_var: `+reserved+`}`, ""),
			want:        prefix + `state "DO" tool output_var "` + reserved + `": is a name the engine supplies (loom_dir, loom_state, loom_signal, loom_message, loom_run)`,
			wantMachine: true})
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			checkErr := CheckStateMachineSpec(specOf(t, tt.spec))
			require.Error(t, checkErr, "CheckStateMachineSpec must refuse the spec")
			assert.Equal(t, tt.want, checkErr.Error(), "the refusal")
			assert.ErrorIs(t, checkErr, ErrInvalidWorkflow, "the refusal must be an ErrInvalidWorkflow")
			assert.Equal(t, tt.wantMachine, errors.Is(checkErr, ErrInvalidMachine), "only a defect of the definition is an ErrInvalidMachine")

			pattern, loadErr := LoadStateMachine(specOf(t, tt.spec), refuseOther)
			require.Error(t, loadErr, "LoadStateMachine must refuse the spec")
			assert.Nil(t, pattern, "a refused spec gives no pattern")
			assert.Equal(t, checkErr.Error(), loadErr.Error(), "the check and the loader must give the same text")
		})
	}
}

// TestValidateStateMachineChecksOutputVar: a machine that a host builds as a
// proto message is held to the same rules, and a name a state may write is
// accepted.
func TestValidateStateMachineChecksOutputVar(t *testing.T) {
	t.Parallel()
	machine := func(body, hook, next *loomv1.ToolState) *loomv1.StateMachinePattern {
		edge := &loomv1.Transition{Target: &loomv1.Transition_NextState{NextState: "FIN"}, Hook: hook}
		if next != nil {
			edge.Target = &loomv1.Transition_NextTool{NextTool: next}
		}
		return &loomv1.StateMachinePattern{EntryState: "DO", States: map[string]*loomv1.WorkflowState{
			"DO":  {Body: &loomv1.WorkflowState_Tool{Tool: body}, Route: map[string]*loomv1.Transition{"done": edge}},
			"FIN": {Terminal: true},
		}}
	}
	tests := []struct {
		name    string
		sm      *loomv1.StateMachinePattern
		want    string // "" when the machine is accepted
		wantVar string // the variable of DO's tool, for an accepted machine
	}{
		{name: "no output_var", sm: machine(&loomv1.ToolState{Tool: "q"}, nil, nil)},
		{name: "a plain name", sm: machine(&loomv1.ToolState{Tool: "q", OutputVar: "rows"}, nil, nil), wantVar: "rows"},
		{name: "a name with spaces around it", sm: machine(&loomv1.ToolState{Tool: "q", OutputVar: " rows\t"}, nil, nil), wantVar: "rows"},
		{name: "a name that only holds a reserved word", sm: machine(&loomv1.ToolState{Tool: "q", OutputVar: "loom_dir_rows"}, nil, nil), wantVar: "loom_dir_rows"},
		{name: "a name with one underscore", sm: machine(&loomv1.ToolState{Tool: "q", OutputVar: "_rows"}, nil, nil), wantVar: "_rows"},
		{name: "the engine's prefix", sm: machine(&loomv1.ToolState{Tool: "q", OutputVar: "__message"}, nil, nil),
			want: `state "DO" tool output_var "__message": a name that begins with "__" is the engine's own`},
		{name: "a reserved parameter", sm: machine(&loomv1.ToolState{Tool: "q", OutputVar: "loom_message"}, nil, nil),
			want: `state "DO" tool output_var "loom_message": is a name the engine supplies (loom_dir, loom_state, loom_signal, loom_message, loom_run)`},
		{name: "fork:", sm: machine(&loomv1.ToolState{Tool: "q", OutputVar: "fork:a"}, nil, nil),
			want: `state "DO" tool output_var "fork:a": a name that begins with "fork:" or "session:" seats an agent in a conversation`},
		{name: "session:", sm: machine(&loomv1.ToolState{Tool: "q", OutputVar: "session:a"}, nil, nil),
			want: `state "DO" tool output_var "session:a": a name that begins with "fork:" or "session:" seats an agent in a conversation`},
		{name: "only spaces", sm: machine(&loomv1.ToolState{Tool: "q", OutputVar: " \t"}, nil, nil),
			want: `state "DO" tool output_var: must name a run variable; it is blank`},
		{name: "on a hook", sm: machine(&loomv1.ToolState{Tool: "q"}, &loomv1.ToolState{Tool: "h", OutputVar: "rows"}, nil),
			want: `state "DO" signal "done" hook gives output_var; only the tool of a state's body keeps its output in a run variable`},
		{name: "on a computed destination", sm: machine(&loomv1.ToolState{Tool: "q"}, nil, &loomv1.ToolState{Tool: "n", OutputVar: "rows"}),
			want: `state "DO" signal "done" next_tool gives output_var; only the tool of a state's body keeps its output in a run variable`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := ValidateStateMachine(tt.sm)
			if tt.want == "" {
				require.NoError(t, err, "the machine has no defect")
				assert.Equal(t, tt.wantVar, OutputVar(tt.sm.GetStates()["DO"].GetTool()), "the variable the engine writes")
				return
			}
			require.Error(t, err, "the machine must be refused")
			assert.Equal(t, tt.want, err.Error(), "the refusal")
			assert.ErrorIs(t, err, ErrInvalidMachine, "the refusal is a defect of the definition")
		})
	}
}

// TestOutputVarLoads: the YAML key is read as it is written, and a key with
// no value is a key that is not there.
func TestOutputVarLoads(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, tool, want string }{
		{name: "a name", tool: `{name: q, output_var: rows}`, want: "rows"},
		{name: "a name with spaces around it", tool: `{name: q, output_var: " rows "}`, want: "rows"},
		{name: "no value", tool: `{name: q, output_var: }`, want: ""},
		{name: "no key", tool: `{name: q}`, want: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			pattern, err := LoadStateMachine(specOf(t, argsMachine(tc.tool, "")), refuseOther)
			require.NoError(t, err, "the machine loads")
			assert.Equal(t, tc.want, OutputVar(pattern.GetStateMachine().GetStates()["DO"].GetTool()), "the variable the engine writes")
		})
	}
}

// routeOnMachine is a state-machine spec whose one tool state DO has the tool
// mapping tool and the route mapping route (YAML, in flow style).
func routeOnMachine(tool, route string) string {
	return "type: state-machine\nentry_state: DO\nstates:\n  DO:\n    tool: " + tool + "\n    route: " + route + "\n  FIN: {terminal: true}\n"
}

// TestRouteOnIsRefusedByTheCheckAndTheLoaderAlike has one row per refusal of
// a tool's route_on, and of the route of a state that routes on its status.
// Each spec goes to CheckStateMachineSpec and to LoadStateMachine: both give
// the same text, with the path of the key.
func TestRouteOnIsRefusedByTheCheckAndTheLoaderAlike(t *testing.T) {
	t.Parallel()
	const prefix = "invalid workflow structure: "
	tests := []struct {
		name        string
		spec        string
		want        string
		wantMachine bool
	}{
		{name: "a route key other than ok and error",
			spec:        routeOnMachine(`{name: q, route_on: status}`, `{ok: FIN, hitl: FIN}`),
			want:        prefix + `state "DO" route.hitl: a tool state with route_on: status routes "ok" and "error" and no other word`,
			wantMachine: true},
		{name: "the first of two route keys other than ok and error, in order",
			spec:        routeOnMachine(`{name: q, route_on: status}`, `{ok: FIN, error: FIN, zeta: FIN, done: FIN}`),
			want:        prefix + `state "DO" route.done: a tool state with route_on: status routes "ok" and "error" and no other word`,
			wantMachine: true},
		{name: "no ok route",
			spec:        routeOnMachine(`{name: q, route_on: status}`, `{error: FIN}`),
			want:        prefix + `state "DO" route: a tool state with route_on: status needs the route "ok"`,
			wantMachine: true},
		{name: "no route at all",
			spec:        "type: state-machine\nentry_state: DO\nstates:\n  DO:\n    tool: {name: q, route_on: status}\n  FIN: {terminal: true}\n",
			want:        prefix + `state "DO" route: a tool state with route_on: status needs the route "ok"`,
			wantMachine: true},
		{name: "on a hook",
			spec:        routeOnMachine(`{name: q}`, `{done: {next_state: FIN, hook: {name: h, route_on: status}}}`),
			want:        prefix + `state "DO" signal "done" hook gives route_on; only the tool of a state's body routes`,
			wantMachine: true},
		{name: "on a hook, the default word",
			spec:        routeOnMachine(`{name: q}`, `{done: {next_state: FIN, hook: {name: h, route_on: signal}}}`),
			want:        prefix + `state "DO" signal "done" hook gives route_on; only the tool of a state's body routes`,
			wantMachine: true},
		{name: "on a computed destination",
			spec:        routeOnMachine(`{name: q}`, `{done: {next_tool: {name: n, route_on: status}}}`),
			want:        prefix + `state "DO" signal "done" next_tool gives route_on; only the tool of a state's body routes`,
			wantMachine: true},

		// The loader: what only the YAML shows.
		{name: "a word that is not one of the two",
			spec: routeOnMachine(`{name: q, route_on: result}`, `{ok: FIN}`),
			want: prefix + `spec.states.DO.tool.route_on: must be signal or status, got the string "result"`},
		{name: "the word in another case",
			spec: routeOnMachine(`{name: q, route_on: Status}`, `{ok: FIN}`),
			want: prefix + `spec.states.DO.tool.route_on: must be signal or status, got the string "Status"`},
		{name: "a value that is not a string",
			spec: routeOnMachine(`{name: q, route_on: 2}`, `{ok: FIN}`),
			want: prefix + `spec.states.DO.tool.route_on: must be signal or status, got the number 2`},
		{name: "a word that is not one of the two, on a hook",
			spec: routeOnMachine(`{name: q}`, `{done: {next_state: FIN, hook: {name: h, route_on: always}}}`),
			want: prefix + `spec.states.DO.route.done.hook.route_on: must be signal or status, got the string "always"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			checkErr := CheckStateMachineSpec(specOf(t, tt.spec))
			require.Error(t, checkErr, "CheckStateMachineSpec must refuse the spec")
			assert.Equal(t, tt.want, checkErr.Error(), "the refusal, with the path of the key")
			assert.ErrorIs(t, checkErr, ErrInvalidWorkflow, "the refusal must be an ErrInvalidWorkflow")
			assert.Equal(t, tt.wantMachine, errors.Is(checkErr, ErrInvalidMachine), "only a defect of the definition is an ErrInvalidMachine")

			pattern, loadErr := LoadStateMachine(specOf(t, tt.spec), refuseOther)
			require.Error(t, loadErr, "LoadStateMachine must refuse the spec")
			assert.Nil(t, pattern, "a refused spec gives no pattern")
			assert.Equal(t, checkErr.Error(), loadErr.Error(), "the check and the loader must give the same text")
		})
	}
}

// TestValidateStateMachineChecksRouteOn: a machine that a host builds as a
// proto message is refused with the text the loader gives (less its prefix),
// and the routes that each mode takes are accepted. A manager's routes are
// added after the check (SeatRoutes), so a machine with a manager and a state
// that routes on its status is accepted, and seating it keeps the mode.
func TestValidateStateMachineChecksRouteOn(t *testing.T) {
	t.Parallel()
	const status, signal = loomv1.ToolRouteOn_TOOL_ROUTE_ON_STATUS, loomv1.ToolRouteOn_TOOL_ROUTE_ON_SIGNAL
	to := func(state string) *loomv1.Transition {
		return &loomv1.Transition{Target: &loomv1.Transition_NextState{NextState: state}}
	}
	machine := func(body *loomv1.ToolState, route map[string]*loomv1.Transition) *loomv1.StateMachinePattern {
		return &loomv1.StateMachinePattern{EntryState: "DO", States: map[string]*loomv1.WorkflowState{
			"DO":  {Body: &loomv1.WorkflowState_Tool{Tool: body}, Route: route},
			"FIN": {Terminal: true},
		}}
	}
	onEdge := func(hook, next *loomv1.ToolState) *loomv1.StateMachinePattern {
		edge := &loomv1.Transition{Target: &loomv1.Transition_NextState{NextState: "FIN"}, Hook: hook}
		if next != nil {
			edge.Target = &loomv1.Transition_NextTool{NextTool: next}
		}
		return machine(&loomv1.ToolState{Tool: "q"}, map[string]*loomv1.Transition{"done": edge})
	}
	managed := machine(&loomv1.ToolState{Tool: "q", RouteOn: status}, map[string]*loomv1.Transition{StatusOKRoute: to("FIN")})
	managed.LogicSeat = "LEAD"
	managed.States["LEAD"] = &loomv1.WorkflowState{Body: &loomv1.WorkflowState_Agent{Agent: &loomv1.AgentState{AgentId: "lead"}}}

	tests := []struct {
		name string
		sm   *loomv1.StateMachinePattern
		want string // "" when the machine is accepted
	}{
		{name: "status, with ok", sm: machine(&loomv1.ToolState{Tool: "q", RouteOn: status}, map[string]*loomv1.Transition{StatusOKRoute: to("FIN")})},
		{name: "status, with ok and error", sm: machine(&loomv1.ToolState{Tool: "q", RouteOn: status}, map[string]*loomv1.Transition{StatusOKRoute: to("FIN"), StatusErrorRoute: to("FIN")})},
		{name: "status, in a machine with a manager", sm: managed},
		{name: "signal, with any words", sm: machine(&loomv1.ToolState{Tool: "q", RouteOn: signal}, map[string]*loomv1.Transition{"ok": to("FIN"), "hitl": to("FIN"), "error": to("FIN")})},
		{name: "unspecified, with any words", sm: machine(&loomv1.ToolState{Tool: "q"}, map[string]*loomv1.Transition{"error": to("FIN"), "done": to("FIN")})},
		{name: "status, with another word", sm: machine(&loomv1.ToolState{Tool: "q", RouteOn: status}, map[string]*loomv1.Transition{StatusOKRoute: to("FIN"), "done": to("FIN")}),
			want: `state "DO" route.done: a tool state with route_on: status routes "ok" and "error" and no other word`},
		{name: "status, with the manager's word written in", sm: machine(&loomv1.ToolState{Tool: "q", RouteOn: status}, map[string]*loomv1.Transition{StatusOKRoute: to("FIN"), EscalateSignal: to("FIN")}),
			want: `state "DO" route.escalate: a tool state with route_on: status routes "ok" and "error" and no other word`},
		{name: "status, with error alone", sm: machine(&loomv1.ToolState{Tool: "q", RouteOn: status}, map[string]*loomv1.Transition{StatusErrorRoute: to("FIN")}),
			want: `state "DO" route: a tool state with route_on: status needs the route "ok"`},
		{name: "status on a hook", sm: onEdge(&loomv1.ToolState{Tool: "h", RouteOn: status}, nil),
			want: `state "DO" signal "done" hook gives route_on; only the tool of a state's body routes`},
		{name: "signal on a computed destination", sm: onEdge(nil, &loomv1.ToolState{Tool: "n", RouteOn: signal}),
			want: `state "DO" signal "done" next_tool gives route_on; only the tool of a state's body routes`},
		{name: "a value the engine does not know", sm: machine(&loomv1.ToolState{Tool: "q", RouteOn: loomv1.ToolRouteOn(7)}, map[string]*loomv1.Transition{StatusOKRoute: to("FIN")}),
			want: `state "DO" tool route_on: must be signal or status, got the value 7`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := ValidateStateMachine(tt.sm)
			if tt.want == "" {
				require.NoError(t, err, "the machine has no defect")
				return
			}
			require.Error(t, err, "the machine must be refused")
			assert.Equal(t, tt.want, err.Error(), "the refusal, with the path of the key")
			assert.ErrorIs(t, err, ErrInvalidMachine, "the refusal is a defect of the definition")
		})
	}

	seated, err := SeatRoutes(managed, nil)
	require.NoError(t, err, "the managed machine is seated")
	do := seated.GetStates()["DO"]
	assert.Equal(t, status, do.GetTool().GetRouteOn(), "seating keeps the mode")
	assert.Contains(t, do.GetRoute(), EscalateSignal, "the engine adds the manager's route after the check")
}

// TestRouteOnLoads: the YAML key gives the mode, a key with no value is a key
// that is not there, and route keys are lower-cased before the check.
func TestRouteOnLoads(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, tool, route string
		want              loomv1.ToolRouteOn
	}{
		{name: "status", tool: `{name: q, route_on: status}`, route: `{ok: FIN, error: FIN}`, want: loomv1.ToolRouteOn_TOOL_ROUTE_ON_STATUS},
		{name: "status, with route keys in another case", tool: `{name: q, route_on: status}`, route: `{OK: FIN, Error: FIN}`, want: loomv1.ToolRouteOn_TOOL_ROUTE_ON_STATUS},
		{name: "signal", tool: `{name: q, route_on: signal}`, route: `{ok: FIN, hitl: FIN}`, want: loomv1.ToolRouteOn_TOOL_ROUTE_ON_SIGNAL},
		{name: "no value", tool: `{name: q, route_on: }`, route: `{done: FIN}`, want: loomv1.ToolRouteOn_TOOL_ROUTE_ON_UNSPECIFIED},
		{name: "no key", tool: `{name: q}`, route: `{ok: FIN, hitl: FIN}`, want: loomv1.ToolRouteOn_TOOL_ROUTE_ON_UNSPECIFIED},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			pattern, err := LoadStateMachine(specOf(t, routeOnMachine(tc.tool, tc.route)), refuseOther)
			require.NoError(t, err, "the machine loads")
			assert.Equal(t, tc.want, pattern.GetStateMachine().GetStates()["DO"].GetTool().GetRouteOn(), "what the state routes on")
		})
	}
}

// TestArgNumberProblem_NamesNoValue: the refusal of a float64 beyond the
// bound does not show the number. A definition that arrives as JSON holds
// 2^53 + 1 as 2^53, and a message with 9007199254740992 in it tells the
// author, or the model that wrote the definition, about a number that it did
// not write (review finding F1 of PR #747). The refusal keeps the bound and
// the fix.
func TestArgNumberProblem_NamesNoValue(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		// json is the number as a definition gives it in JSON.
		json string
		// rounded is the float64 that JSON reads it as, in digits.
		rounded string
	}{
		{name: "2^53 + 1, which reads as 2^53", json: "9007199254740993", rounded: "9007199254740992"},
		{name: "-(2^53 + 1)", json: "-9007199254740993", rounded: "9007199254740992"},
		{name: "an integer too large for an int64", json: "100000000000000000001", rounded: "100000000000000000000"},
		{name: "a float literal", json: "1e20", rounded: "100000000000000000000"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			args := &structpb.Struct{}
			require.NoError(t, protojson.Unmarshal([]byte(`{"id": `+tt.json+`}`), args), "the definition's args arrive as JSON")
			number := args.GetFields()["id"].GetNumberValue()
			require.Equal(t, tt.rounded, strings.TrimPrefix(strconv.FormatFloat(number, 'f', 0, 64), "-"),
				"JSON reads the number as this float64")

			problem := ArgNumberProblem(number)
			require.NotEmpty(t, problem, "a number beyond the bound must be refused")
			assert.NotContains(t, problem, tt.rounded, "the refusal must not show a number that the author did not write")
			assert.Contains(t, problem, "2^53 - 1 = 9007199254740991", "the refusal keeps the bound")
			assert.Contains(t, problem, "write it as a string", "the refusal keeps the fix")

			// The same text through the check of a definition that came
			// through JSON, with the path of the argument.
			sm := &loomv1.StateMachinePattern{EntryState: "DO", States: map[string]*loomv1.WorkflowState{
				"DO":  {Body: &loomv1.WorkflowState_Tool{Tool: &loomv1.ToolState{Tool: "q", Args: args}}, Route: map[string]*loomv1.Transition{"done": {Target: &loomv1.Transition_NextState{NextState: "FIN"}}}},
				"FIN": {Terminal: true},
			}}
			err := ValidateStateMachine(sm)
			require.Error(t, err, "the definition must be refused")
			assert.ErrorContains(t, err, "args.id: "+problem, "the definition check gives the same refusal, at the argument's path")
			assert.NotContains(t, err.Error(), tt.rounded, "the definition check must not show the rounded number")
		})
	}

	assert.Empty(t, ArgNumberProblem(9007199254740991), "the bound itself is a number a tool can be given")
	assert.Empty(t, ArgNumberProblem(-9007199254740991), "the negative bound too")
}
