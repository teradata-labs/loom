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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
)

// goodMachine is a state-machine spec with no defect, with every key the
// loader reads: an agent state, a tool state, a delegate state that names its
// child and one that holds it, a wait state, a gate, a manager, a
// signal_fields entry that an agent state can end with, and each form of an
// edge.
const goodMachine = `type: state-machine
entry_state: DO
logic_seat: LEAD
max_transitions: 40
max_cost_usd: 5
dir: /work
agent_dir: /work/agents
loopback_states: [DO]
bubble_signals: [Stop]
signal_fields:
  Done: [summary, 7]
states:
  DO:
    agent: {agent_id: worker, instructions: do it, session_key_suffix: a, fork_of: LEAD}
    vocab: [Done, again]
    hitl_gate: {prompt_template: "ok?", request_type: approval, timeout_seconds: 60, max_revisions: 2, revise_target_stage_id: DO, on_timeout: reject}
    route:
      Done: {next_state: CHECK, checkpoint: true, hook: {name: note, params: {to: lead, tries: 3, loud: true}}, dismiss: ["*"]}
      again: DO
  CHECK:
    tool: {name: check, params: {command: echo checked}, output_var: checked}
    route:
      checked: {next_state: RUN, enter: BUILD}
      pick: {next_tool: {name: pick, args: {limit: 3, unit: {$var: unit}, where: {tags: [a, 2, true, null]}}}}
  RUN:
    delegate:
      workflow: task
      items_key: units
      dir_template: "{loom_dir}/{item}"
      step: true
      max_parallel: 2
      min_budget_usd: 0.5
      vars: {mode: strict, depth: 2}
      inherit: [unit, " ", plan]
    route: {done: ONE}
  ONE:
    delegate:
      workflow:
        type: state-machine
        entry_state: A
        states:
          A: {agent: {agent_id: worker}, route: {done: DONE}}
          DONE: {terminal: true}
          FAILED: {terminal: true}
    route: {done: REST}
  REST:
    wait: {seconds: 172800}
    route: {done: FIN}
  LEAD:
    agent: {agent_id: lead}
  FIN: {terminal: true}
`

// specOf is the `spec:` mapping of a workflow file, read as the callers of
// this package read it: with yaml.v3 into a map[string]interface{}.
func specOf(t testing.TB, text string) map[string]interface{} {
	t.Helper()
	var spec map[string]interface{}
	require.NoError(t, yaml.Unmarshal([]byte(text), &spec), "the test's YAML must parse")
	return spec
}

// refuseOther is a ChildLoader that refuses every child of another type.
func refuseOther(map[string]interface{}) (*loomv1.WorkflowPattern, error) {
	return nil, errors.New("a child of another type must not be read in this test")
}

// TestCheckAndLoadRefuseTheSameSpec has one row per kind of refusal. Each
// spec is given to CheckStateMachineSpec (what pkg/validation calls) and to
// LoadStateMachine (what pkg/orchestration calls): both must give the same
// text and the same sentinels.
func TestCheckAndLoadRefuseTheSameSpec(t *testing.T) {
	t.Parallel()
	// head and oneStep make a machine with one agent step: a row puts its
	// defect between them, or writes its own states after head.
	const head = "type: state-machine\nentry_state: DO\n"
	const oneStep = "states:\n  DO: {agent: {agent_id: worker}, route: {done: FIN}}\n  FIN: {terminal: true}\n"
	tests := []struct {
		name        string
		spec        string
		want        string
		wantMachine bool // the refusal is an ErrInvalidMachine too
	}{
		{
			name: "an unknown key in a state",
			spec: "type: state-machine\nentry_state: DO\nstates:\n  DO: {agent: {agent_id: worker}, rout: {done: FIN}}\n  FIN: {terminal: true}\n",
			want: "invalid workflow structure: spec.states.DO.rout: unknown key; the keys here are agent, delegate, hitl_gate, route, terminal, tool, vocab, wait",
		},
		{
			name: "pattern in place of type",
			spec: "pattern: state-machine\nentry_state: DO\nstates:\n  DO: {agent: {agent_id: worker}, route: {done: FIN}}\n  FIN: {terminal: true}\n",
			want: "invalid workflow structure: spec.pattern: unknown key; the keys here are agent_dir, bubble_signals, dir, entry_state, logic_seat, loopback_states, max_cost_usd, max_transitions, signal_fields, states, type",
		},
		{
			name: "a quoted number",
			spec: "type: state-machine\nentry_state: DO\nmax_cost_usd: \"5\"\nstates:\n  DO: {agent: {agent_id: worker}, route: {done: FIN}}\n  FIN: {terminal: true}\n",
			want: `invalid workflow structure: spec.max_cost_usd: must be a number, got the string "5"`,
		},
		{
			name: "a gate timeout action that is not one",
			spec: "type: state-machine\nentry_state: DO\nstates:\n  DO: {agent: {agent_id: worker}, hitl_gate: {on_timeout: maybe}, route: {done: FIN}}\n  FIN: {terminal: true}\n",
			want: `invalid workflow structure: spec.states.DO.hitl_gate: hitl_gate.on_timeout must be one of fail, reject, approve (got "maybe")`,
		},
		{
			name: "a state with two bodies",
			spec: "type: state-machine\nentry_state: DO\nstates:\n  DO: {agent: {agent_id: worker}, tool: {name: check}, route: {done: FIN}}\n  FIN: {terminal: true}\n",
			want: `invalid workflow structure: state "DO" declares more than one body`,
		},
		{
			name:        "a logic_seat that is not an agent state",
			spec:        "type: state-machine\nentry_state: DO\nlogic_seat: FIN\nstates:\n  DO: {agent: {agent_id: worker}, route: {done: FIN}}\n  FIN: {terminal: true}\n",
			want:        `invalid workflow structure: logic_seat "FIN" is not an agent state`,
			wantMachine: true,
		},
		{
			name:        "a route to a state that is not there",
			spec:        "type: state-machine\nentry_state: DO\nstates:\n  DO: {agent: {agent_id: worker}, route: {done: GHOST}}\n  FIN: {terminal: true}\n",
			want:        `invalid workflow structure: state "DO" signal "done" routes to unknown state "GHOST"`,
			wantMachine: true,
		},
		{
			name:        "no entry_state",
			spec:        "type: state-machine\nstates:\n  FIN: {terminal: true}\n",
			want:        "invalid workflow structure: state machine has no entry_state",
			wantMachine: true,
		},
		{
			name:        "no states",
			spec:        "type: state-machine\nentry_state: DO\n",
			want:        "invalid workflow structure: state machine has no states",
			wantMachine: true,
		},
		{
			name: "signal_fields for a signal that only a tool state gives",
			spec: "type: state-machine\nentry_state: DO\nsignal_fields: {checked: [summary]}\nstates:\n  DO: {agent: {agent_id: worker}, route: {done: CHECK}}\n  CHECK: {tool: {name: check}, route: {checked: FIN}}\n  FIN: {terminal: true}\n",
			want: `invalid workflow structure: spec.signal_fields.checked: no agent state can end with the signal "checked", so these fields are never checked; signal_fields is read for agent states only`,
		},
		{
			name: "an unknown key in a child machine written into a state",
			spec: "type: state-machine\nentry_state: RUN\nstates:\n  RUN:\n    delegate:\n      workflow:\n        type: state-machine\n        entry_state: A\n        states:\n          A: {terminal: true, rout: {x: A}}\n    route: {done: FIN}\n  FIN: {terminal: true}\n",
			want: `state "RUN" delegated workflow: invalid workflow structure: spec.states.RUN.delegate.workflow.states.A.rout: unknown key; the keys here are agent, delegate, hitl_gate, route, terminal, tool, vocab, wait`,
		},
		{
			name:        "a defect of a child machine written into a state",
			spec:        "type: state-machine\nentry_state: RUN\nstates:\n  RUN:\n    delegate:\n      workflow:\n        type: state-machine\n        entry_state: A\n        states:\n          A: {agent: {agent_id: worker}, route: {done: GHOST}}\n          END: {terminal: true}\n    route: {done: FIN}\n  FIN: {terminal: true}\n",
			want:        `state "RUN" delegated workflow: invalid workflow structure: state "A" signal "done" routes to unknown state "GHOST"`,
			wantMachine: true,
		},

		// The other kinds of value the loader names in a refusal.
		{
			name: "a fraction where an integer is expected",
			spec: head + "max_transitions: 2.5\n" + oneStep,
			want: "invalid workflow structure: spec.max_transitions: must be an integer, got the number 2.5",
		},
		{
			name: "a boolean where a string is expected",
			spec: "type: state-machine\nentry_state: true\n" + oneStep,
			want: "invalid workflow structure: spec.entry_state: must be a string, got the boolean true",
		},
		{
			name: "a list where a mapping is expected",
			spec: head + "states: [DO, FIN]\n",
			want: "invalid workflow structure: spec.states: must be a mapping, got a list",
		},
		{
			name: "a mapping where a boolean is expected",
			spec: head + "states:\n  DO: {agent: {agent_id: worker}, route: {done: FIN}}\n  FIN: {terminal: {yes: true}}\n",
			want: "invalid workflow structure: spec.states.FIN.terminal: must be true or false, got a mapping",
		},
		{
			name: "a mapping with a key that is not a string",
			spec: head + "states:\n  DO: {agent: {agent_id: worker}, route: {done: FIN}}\n  FIN: {terminal: {1: true}}\n",
			want: "invalid workflow structure: spec.states.FIN.terminal: must be true or false, got a mapping with a key that is not a string",
		},
		{
			name: "a state with no value",
			spec: head + "states:\n  DO:\n  FIN: {terminal: true}\n",
			want: "invalid workflow structure: spec.states.DO: must be a mapping, got nothing",
		},
		{
			name: "a signal_fields entry with no value",
			spec: head + "signal_fields:\n  done:\n" + oneStep,
			want: "invalid workflow structure: spec.signal_fields.done: must be a list, got nothing",
		},
		{
			name: "a list in a list of words",
			spec: head + "loopback_states: [[DO]]\n" + oneStep,
			want: "invalid workflow structure: spec.loopback_states[0]: must be a word, got a list",
		},
		{
			name: "a quoted number where a number is expected in a delegate",
			spec: head + "states:\n  DO: {delegate: {workflow: task, min_budget_usd: \"1\"}, route: {done: FIN}}\n  FIN: {terminal: true}\n",
			want: `invalid workflow structure: spec.states.DO.delegate.min_budget_usd: must be a number, got the string "1"`,
		},
		{
			name: "a list for one param of a tool",
			spec: head + "states:\n  DO: {tool: {name: check, params: {command: [echo]}}, route: {done: FIN}}\n  FIN: {terminal: true}\n",
			want: "invalid workflow structure: spec.states.DO.tool.params.command: must be a string, a number or a boolean, got a list",
		},
		{
			name: "a tool with no name",
			spec: head + "states:\n  DO: {tool: {params: {command: echo}}, route: {done: FIN}}\n  FIN: {terminal: true}\n",
			want: "invalid workflow structure: spec.states.DO.tool.name: a tool needs a name",
		},
		{
			name: "an edge that is a number",
			spec: head + "states:\n  DO: {agent: {agent_id: worker}, route: {done: 7}}\n  FIN: {terminal: true}\n",
			want: "invalid workflow structure: spec.states.DO.route.done: must be a state name or a mapping, got the number 7",
		},
		{
			name: "an edge with both a destination and a tool to compute one",
			spec: head + "states:\n  DO: {agent: {agent_id: worker}, route: {done: {next_state: FIN, next_tool: {name: pick}}}}\n  FIN: {terminal: true}\n",
			want: "invalid workflow structure: spec.states.DO.route.done: names both a destination (next_state) and a tool to compute one (next_tool)",
		},
		{
			name: "an unknown key in an edge",
			spec: head + "states:\n  DO: {agent: {agent_id: worker}, route: {done: {next_state: FIN, checkpiont: true}}}\n  FIN: {terminal: true}\n",
			want: "invalid workflow structure: spec.states.DO.route.done.checkpiont: unknown key; the keys here are checkpoint, dismiss, enter, hook, next_state, next_tool",
		},
		{
			name: "a hook that is a string",
			spec: head + "states:\n  DO: {agent: {agent_id: worker}, route: {done: {next_state: FIN, hook: note}}}\n  FIN: {terminal: true}\n",
			want: `invalid workflow structure: spec.states.DO.route.done.hook: must be a mapping, got the string "note"`,
		},
		{
			name: "a quoted number in a gate",
			spec: head + "states:\n  DO: {agent: {agent_id: worker}, hitl_gate: {max_revisions: \"2\"}, route: {done: FIN}}\n  FIN: {terminal: true}\n",
			want: `invalid workflow structure: spec.states.DO.hitl_gate.max_revisions: must be an integer, got the string "2"`,
		},
		{
			name: "an unknown key in a gate",
			spec: head + "states:\n  DO: {agent: {agent_id: worker}, hitl_gate: {prompt: \"ok?\"}, route: {done: FIN}}\n  FIN: {terminal: true}\n",
			want: "invalid workflow structure: spec.states.DO.hitl_gate.prompt: unknown key; the keys here are max_revisions, on_timeout, prompt_template, request_type, revise_target_stage_id, timeout_seconds",
		},
		{
			name: "an agent body with a key of the earlier spec",
			spec: head + "states:\n  DO: {agent: {agent_id: worker, mint_prompt: do it}, route: {done: FIN}}\n  FIN: {terminal: true}\n",
			want: `invalid workflow structure: state "DO" uses "mint_prompt"; a state's text is 'instructions'`,
		},
		{
			name: "a delegate that names no workflow",
			spec: head + "states:\n  DO: {delegate: {max_parallel: 2}, route: {done: FIN}}\n  FIN: {terminal: true}\n",
			want: `invalid workflow structure: state "DO" delegates but names no workflow`,
		},

		// The other checks of the definition.
		{
			name:        "a logic_seat that is not a state",
			spec:        head + "logic_seat: NOPE\n" + oneStep,
			want:        `invalid workflow structure: logic_seat "NOPE" is not a state of this loop`,
			wantMachine: true,
		},
		{
			name:        "an entry_state that is not a state",
			spec:        "type: state-machine\nentry_state: NOPE\n" + oneStep,
			want:        `invalid workflow structure: entry_state "NOPE" is not a state in this machine`,
			wantMachine: true,
		},
		{
			name:        "a state with no body that is not terminal",
			spec:        head + "states:\n  DO: {route: {done: FIN}}\n  FIN: {terminal: true}\n",
			want:        `invalid workflow structure: state "DO" has no body and is not terminal`,
			wantMachine: true,
		},
		{
			name:        "an agent body with no agent_id",
			spec:        head + "states:\n  DO: {agent: {instructions: do it}, route: {done: FIN}}\n  FIN: {terminal: true}\n",
			want:        `invalid workflow structure: state "DO" has an agent body with no agent_id`,
			wantMachine: true,
		},
		{
			name:        "an edge with enter whose destination runs no child",
			spec:        head + "states:\n  DO: {agent: {agent_id: worker}, route: {done: {next_state: FIN, enter: BUILD}}}\n  FIN: {terminal: true}\n",
			want:        `invalid workflow structure: state "DO" signal "done" says where a child takes up, and "FIN" runs no child`,
			wantMachine: true,
		},
		{
			name:        "an edge with neither a destination nor a tool",
			spec:        head + "states:\n  DO: {agent: {agent_id: worker}, route: {done: {checkpoint: true}}}\n  FIN: {terminal: true}\n",
			want:        `invalid workflow structure: state "DO" signal "done" has neither a destination nor a tool to compute one`,
			wantMachine: true,
		},
		{
			name:        "a gate whose revise target is not a state",
			spec:        head + "states:\n  DO: {agent: {agent_id: worker}, hitl_gate: {revise_target_stage_id: GHOST}, route: {done: FIN}}\n  FIN: {terminal: true}\n",
			want:        `invalid workflow structure: state "DO" gate names unknown revise target "GHOST"`,
			wantMachine: true,
		},
		{
			name:        "no terminal state",
			spec:        head + "states:\n  DO: {agent: {agent_id: worker}, route: {done: DO}}\n",
			want:        "invalid workflow structure: state machine has no terminal state — a walk could never end",
			wantMachine: true,
		},
		{
			name:        "two delegate states whose children could share an id",
			spec:        head + "states:\n  DO: {delegate: {workflow: task}, route: {done: DO-a}}\n  DO-a: {delegate: {workflow: task}, route: {done: FIN}}\n  FIN: {terminal: true}\n",
			want:        `invalid workflow structure: states "DO" and "DO-a" both run children, and "DO-a" is "DO" followed by "-": a child of one could have the id of a child of the other`,
			wantMachine: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			checkErr := CheckStateMachineSpec(specOf(t, tt.spec))
			require.Error(t, checkErr, "CheckStateMachineSpec must refuse the spec")
			assert.Equal(t, tt.want, checkErr.Error(), "CheckStateMachineSpec must say what is wrong, with the path")
			assert.ErrorIs(t, checkErr, ErrInvalidWorkflow, "the refusal must be an ErrInvalidWorkflow")
			assert.Equal(t, tt.wantMachine, errors.Is(checkErr, ErrInvalidMachine), "only a defect of the definition is an ErrInvalidMachine")

			pattern, loadErr := LoadStateMachine(specOf(t, tt.spec), refuseOther)
			require.Error(t, loadErr, "LoadStateMachine must refuse the spec")
			assert.Nil(t, pattern, "a refused spec gives no pattern")
			assert.Equal(t, checkErr.Error(), loadErr.Error(), "the check and the loader must give the same text")
			assert.Equal(t, tt.wantMachine, errors.Is(loadErr, ErrInvalidMachine), "the loader's sentinel must be the check's")
		})
	}
}

// TestCheckAndLoadAcceptAGoodMachine: the machine with no defect is accepted
// by both, and the loader gives the message the file describes.
func TestCheckAndLoadAcceptAGoodMachine(t *testing.T) {
	t.Parallel()
	require.NoError(t, CheckStateMachineSpec(specOf(t, goodMachine)), "the check must accept a machine with no defect")

	pattern, err := LoadStateMachine(specOf(t, goodMachine), refuseOther)
	require.NoError(t, err, "the loader must accept a machine with no defect")
	sm := pattern.GetStateMachine()
	require.NotNil(t, sm, "the pattern must hold a state machine")
	assert.Equal(t, "DO", sm.GetEntryState(), "entry_state")
	assert.Equal(t, "LEAD", sm.GetLogicSeat(), "logic_seat")
	assert.Equal(t, int32(40), sm.GetMaxTransitions(), "max_transitions")
	assert.InDelta(t, 5.0, sm.GetMaxCostUsd(), 1e-9, "max_cost_usd")
	assert.Equal(t, "/work", sm.GetDir(), "dir")
	assert.Equal(t, "/work/agents", sm.GetAgentDir(), "agent_dir")
	assert.Equal(t, []string{"DO"}, sm.GetLoopbackStates(), "loopback_states")
	assert.Equal(t, []string{"stop"}, sm.GetBubbleSignals(), "bubble_signals are read in lower case")
	assert.Equal(t, []string{"summary", "7"}, sm.GetSignalFields()["done"].GetFields(), "a signal_fields key is read in lower case, and a number in the list as its text")

	do := sm.GetStates()["DO"]
	assert.Equal(t, "worker", do.GetAgent().GetAgentId(), "agent_id")
	assert.Equal(t, "do it", do.GetAgent().GetInstructions(), "instructions")
	assert.Equal(t, "a", do.GetAgent().GetSessionKeySuffix(), "session_key_suffix")
	assert.Equal(t, "LEAD", do.GetAgent().GetForkOf(), "fork_of")
	assert.Equal(t, []string{"done", "again"}, do.GetVocab(), "vocab is read in lower case")
	gate := do.GetHitlGate()
	assert.Equal(t, "ok?", gate.GetPromptTemplate(), "the gate's prompt_template")
	assert.Equal(t, "approval", gate.GetRequestType(), "the gate's request_type")
	assert.Equal(t, int32(60), gate.GetTimeoutSeconds(), "the gate's timeout")
	assert.Equal(t, int32(2), gate.GetMaxRevisions(), "the gate's max_revisions")
	assert.Equal(t, "DO", gate.GetReviseTargetStageId(), "the gate's revise target")
	assert.Equal(t, loomv1.GateTimeoutAction_GATE_TIMEOUT_ACTION_REJECT, gate.GetOnTimeout(), "the gate's timeout action")
	done := do.GetRoute()["done"]
	require.NotNil(t, done, "a signal of a route is read in lower case")
	assert.Equal(t, "CHECK", done.GetNextState(), "an edge's next_state")
	assert.True(t, done.GetCheckpoint(), "an edge's checkpoint")
	assert.Equal(t, "note", done.GetHook().GetTool(), "an edge's hook")
	assert.Equal(t, map[string]string{"to": "lead", "tries": "3", "loud": "true"}, done.GetHook().GetParams(), "a number or a boolean in params becomes its text")
	assert.Equal(t, []string{"*"}, done.GetDismiss(), "an edge's dismiss")
	assert.Equal(t, "DO", do.GetRoute()["again"].GetNextState(), "an edge written as a state name")

	check := sm.GetStates()["CHECK"]
	assert.Equal(t, "check", check.GetTool().GetTool(), "a tool state's name")
	assert.Equal(t, "BUILD", check.GetRoute()["checked"].GetEnter(), "an edge's enter")
	assert.Equal(t, "pick", check.GetRoute()["pick"].GetNextTool().GetTool(), "an edge's next_tool")

	run := sm.GetStates()["RUN"].GetDelegate()
	assert.Equal(t, "task", run.GetWorkflowName(), "the delegate's workflow name")
	assert.Equal(t, "units", run.GetItemsKey(), "items_key")
	assert.Equal(t, "{loom_dir}/{item}", run.GetDirTemplate(), "dir_template")
	assert.True(t, run.GetStep(), "step")
	assert.Equal(t, int32(2), run.GetMaxParallel(), "max_parallel")
	assert.InDelta(t, 0.5, run.GetMinBudgetUsd(), 1e-9, "min_budget_usd")
	assert.Equal(t, map[string]string{"mode": "strict", "depth": "2"}, run.GetVars(), "vars")
	assert.Equal(t, []string{"unit", "plan"}, run.GetInherit(), "inherit, with the blank entry dropped")

	child := sm.GetStates()["ONE"].GetDelegate().GetWorkflow().GetStateMachine()
	require.NotNil(t, child, "a child machine written into a state is read by this loader")
	assert.Equal(t, "A", child.GetEntryState(), "the child's entry_state")

	rest := sm.GetStates()["REST"]
	assert.Equal(t, int64(172800), rest.GetWait().GetSeconds(), "a wait state's seconds")
	assert.Equal(t, "FIN", rest.GetRoute()[WaitDoneRoute].GetNextState(), "a wait state's route")
	assert.Empty(t, sm.GetStates()["DO"].GetRoute()[EscalateSignal].GetNextState(),
		"the loader must not write the manager's routes into the spec: the engine seats a machine when it takes it up")
}

// TestAWholeFloatIsAnInteger: an integer key takes a float that has no
// fraction. The weaver's create_workflow gets its config as JSON, where every
// number is a float64, and writes it as YAML, where a float64 of a million or
// more is written with an exponent (1e+06) and reads back as a float. Before,
// the strict loader refused such a file ("must be an integer, got the number
// 1e+06"), which the loader before it had read.
func TestAWholeFloatIsAnInteger(t *testing.T) {
	t.Parallel()
	const spec = `type: state-machine
entry_state: RUN
max_transitions: 1e+06
states:
  RUN:
    delegate: {workflow: child, max_parallel: 3.0}
    hitl_gate: {timeout_seconds: 2.592e+06, max_revisions: 2.0}
    route: {done: FIN}
  FIN: {terminal: true}
`
	require.NoError(t, CheckStateMachineSpec(specOf(t, spec)), "the check must accept whole numbers written as floats")
	pattern, err := LoadStateMachine(specOf(t, spec), refuseOther)
	require.NoError(t, err, "the loader must accept whole numbers written as floats")
	sm := pattern.GetStateMachine()
	assert.Equal(t, int32(1000000), sm.GetMaxTransitions(), "max_transitions")
	run := sm.GetStates()["RUN"]
	assert.Equal(t, int32(3), run.GetDelegate().GetMaxParallel(), "max_parallel")
	assert.Equal(t, int32(2592000), run.GetHitlGate().GetTimeoutSeconds(), "timeout_seconds")
	assert.Equal(t, int32(2), run.GetHitlGate().GetMaxRevisions(), "max_revisions")
}

// TestWholeNumber: which values an integer key takes.
func TestWholeNumber(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		value  interface{}
		want   int64
		wantOK bool
	}{
		{name: "an int", value: 40, want: 40, wantOK: true},
		{name: "an int32", value: int32(-3), want: -3, wantOK: true},
		{name: "an int64", value: int64(1) << 40, want: 1 << 40, wantOK: true},
		{name: "a float with no fraction", value: 40.0, want: 40, wantOK: true},
		{name: "a million as a float", value: 1e6, want: 1000000, wantOK: true},
		{name: "a negative whole float", value: -2.0, want: -2, wantOK: true},
		{name: "a fraction", value: 2.5},
		{name: "a float too large to be exact", value: 1e300},
		{name: "not a number", value: math.NaN()},
		{name: "infinity", value: math.Inf(1)},
		{name: "a quoted number", value: "40"},
		{name: "a boolean", value: true},
		{name: "no value", value: nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, ok := wholeNumber(tt.value)
			assert.Equal(t, tt.wantOK, ok, "whether the value is an integer")
			assert.Equal(t, tt.want, got, "the integer read")
		})
	}
}

// TestAChildOfAnotherTypeGoesToItsLoader: a pipeline written into a delegate
// state is not this package's to read. LoadStateMachine gives it to the
// ChildLoader, keeps what that returns and gives its refusal with the state;
// with no ChildLoader it refuses the child; CheckStateMachineSpec does not
// read the child.
func TestAChildOfAnotherTypeGoesToItsLoader(t *testing.T) {
	t.Parallel()
	const withPipeline = "type: state-machine\nentry_state: RUN\nstates:\n  RUN:\n    delegate:\n      workflow: {type: pipeline, no_such_key: 1}\n    route: {done: FIN}\n  FIN: {terminal: true}\n"

	t.Run("the loader gives the child to the ChildLoader", func(t *testing.T) {
		t.Parallel()
		var got map[string]interface{}
		child := &loomv1.WorkflowPattern{Pattern: &loomv1.WorkflowPattern_Pipeline{Pipeline: &loomv1.PipelinePattern{InitialPrompt: "from the child loader"}}}
		pattern, err := LoadStateMachine(specOf(t, withPipeline), func(spec map[string]interface{}) (*loomv1.WorkflowPattern, error) {
			got = spec
			return child, nil
		})
		require.NoError(t, err, "the loader must accept what the ChildLoader accepts")
		assert.Equal(t, map[string]interface{}{"type": "pipeline", "no_such_key": 1}, got, "the ChildLoader must be given the mapping under workflow")
		assert.Same(t, child, pattern.GetStateMachine().GetStates()["RUN"].GetDelegate().GetWorkflow(), "the state must hold the ChildLoader's pattern")
	})

	t.Run("the loader gives the ChildLoader's refusal with the state", func(t *testing.T) {
		t.Parallel()
		refusal := errors.New("pipeline pattern requires 'stages' field")
		_, err := LoadStateMachine(specOf(t, withPipeline), func(map[string]interface{}) (*loomv1.WorkflowPattern, error) {
			return nil, refusal
		})
		require.ErrorIs(t, err, refusal, "the ChildLoader's refusal must not be hidden")
		assert.Equal(t, `state "RUN" delegated workflow: pipeline pattern requires 'stages' field`, err.Error(), "the refusal must name the state")
	})

	t.Run("the loader refuses the child when it has no ChildLoader", func(t *testing.T) {
		t.Parallel()
		_, err := LoadStateMachine(specOf(t, withPipeline), nil)
		require.ErrorIs(t, err, ErrInvalidWorkflow, "a child nothing can read must be refused")
		assert.Equal(t, `state "RUN" delegated workflow: invalid workflow structure: spec.states.RUN.delegate.workflow: is a workflow of another type, and this loader was given no reader for one`, err.Error(),
			"the refusal must name the path of the child")
	})

	t.Run("the check does not read the child", func(t *testing.T) {
		t.Parallel()
		assert.NoError(t, CheckStateMachineSpec(specOf(t, withPipeline)),
			"CheckStateMachineSpec has no loader of a pipeline: it accepts the child and checks the machine around it")
	})
}

// TestASpecWithTwoDefectsIsRefusedForTheSameOne: the loader reads the states,
// the edges, the signal_fields and a tool's params in the order of their
// names, so a spec with a defect in each of several places is refused for the
// same one each time. Read in map order, two callers could name two
// different defects for one file.
func TestASpecWithTwoDefectsIsRefusedForTheSameOne(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		spec string
		want string
	}{
		{
			name: "a defect in each of four states",
			spec: "type: state-machine\nentry_state: A\nstates:\n  D: {terminal: true, rout: {}}\n  C: {terminal: true, rout: {}}\n  B: {terminal: true, rout: {}}\n  A: {terminal: true, rout: {}}\n",
			want: "invalid workflow structure: spec.states.A.rout: unknown key; the keys here are agent, delegate, hitl_gate, route, terminal, tool, vocab, wait",
		},
		{
			name: "a defect in each of four edges",
			spec: "type: state-machine\nentry_state: A\nstates:\n  A: {agent: {agent_id: worker}, route: {z: 1, y: 2, x: 3, w: 4}}\n  FIN: {terminal: true}\n",
			want: "invalid workflow structure: spec.states.A.route.w: must be a state name or a mapping, got the number 4",
		},
		{
			name: "a defect in each of four signal_fields entries",
			spec: "type: state-machine\nentry_state: A\nsignal_fields: {z: 1, y: 2, x: 3, w: 4}\nstates:\n  A: {agent: {agent_id: worker}, route: {done: FIN}}\n  FIN: {terminal: true}\n",
			want: "invalid workflow structure: spec.signal_fields.w: must be a list, got the number 4",
		},
		{
			name: "a defect in each of four params",
			spec: "type: state-machine\nentry_state: A\nstates:\n  A: {tool: {name: check, params: {z: [1], y: [2], x: [3], w: [4]}}, route: {done: FIN}}\n  FIN: {terminal: true}\n",
			want: "invalid workflow structure: spec.states.A.tool.params.w: must be a string, a number or a boolean, got a list",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			// Go starts a map's iteration at a random place: with four
			// defects, 40 reads in map order give the same one each time
			// with a chance of about 1 in 4^39.
			for i := 0; i < 40; i++ {
				err := CheckStateMachineSpec(specOf(t, tt.spec))
				require.Error(t, err, "the spec must be refused")
				require.Equal(t, tt.want, err.Error(), "read %d must name the first defect in the order of the names", i)
			}
		})
	}
}

// TestInt32OfStaysInTheInt32Range: a number that an int32 cannot hold is
// capped, and not wrapped to a small or a negative number.
func TestInt32OfStaysInTheInt32Range(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		in   int64
		want int32
	}{
		{"zero", 0, 0},
		{"a small number", 40, 40},
		{"a negative number", -7, -7},
		{"the largest int32", math.MaxInt32, math.MaxInt32},
		{"one more than the largest int32", math.MaxInt32 + 1, math.MaxInt32},
		{"the largest int64", math.MaxInt64, math.MaxInt32},
		{"the smallest int32", math.MinInt32, math.MinInt32},
		{"one less than the smallest int32", math.MinInt32 - 1, math.MinInt32},
		{"the smallest int64", math.MinInt64, math.MinInt32},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, int32Of(tt.in), "int32Of(%d)", tt.in)
		})
	}
}

// FuzzCheckStateMachineSpec gives the loader any YAML mapping as a spec. A
// spec comes from a file a person wrote or from a model (the weaver's
// create_workflow), so the loader must refuse what it cannot read and never
// panic. Every refusal is an ErrInvalidWorkflow, and the check and the loader
// agree.
func FuzzCheckStateMachineSpec(f *testing.F) {
	f.Add(goodMachine)
	f.Add("type: state-machine\nentry_state: DO\nstates:\n  DO: {agent: {agent_id: worker}, rout: {done: FIN}}\n  FIN: {terminal: true}\n")
	f.Add("type: state-machine\nentry_state: 7\nstates: [a, b]\n")
	f.Add("states:\n  ? [a, b]\n  : {terminal: true}\n")
	f.Add("states:\n  A: {route: {1: {2: 3}}, vocab: [[x]], hitl_gate: {timeout_seconds: 99999999999}}\n")
	f.Add("signal_fields: {done: }\nlogic_seat: A\nstates: {A: {delegate: {workflow: {type: state-machine}}}}\n")
	f.Add("entry_state: A\nstates:\n  A: {tool: {name: q, args: {id: {$var: id, $as: number}, big: 9007199254740993, m: {1: 2}}}, route: {ok: B}}\n  B: {terminal: true}\n")
	f.Add("entry_state: A\nstates:\n  A: {tool: {name: q, params: {a: b}, args: {$var: x, when: 2026-01-31, r: .nan}}, route: {error: B}}\n  B: {terminal: true}\n")
	f.Add("entry_state: A\nstates:\n  A: {tool: {name: q, output_var: __x}, route: {ok: {next_state: B, hook: {name: h, output_var: \"\"}}}}\n  B: {terminal: true}\n")
	f.Add("entry_state: A\nstates:\n  A: {tool: {name: q, route_on: status}, route: {ok: B, hitl: {next_state: B, hook: {name: h, route_on: signal}}}}\n  B: {terminal: true}\n")
	f.Add("entry_state: A\nstates:\n  A: {wait: {seconds: 172800}, route: {done: B}}\n  B: {wait: {from_var: delay}, route: {done: C}}\n  C: {wait: {until: \"2027-01-31T09:00:00Z\"}, route: {done: D}}\n  D: {terminal: true}\n")
	f.Add("entry_state: A\nstates:\n  A: {wait: {until: \"2027-01-31T09:00:00Z\", from_var: delay, seconds: 0}, hitl_gate: {}, vocab: [done], route: {done: B, late: B}}\n  B: {wait: {until: 2027-01-31, seconds: 1e+30}, terminal: true}\n")
	f.Add("entry_state: A\nstates:\n  A: {wait: {from_var: \" \"}, tool: {name: q}, route: {done: B}}\n  B: {wait: 7}\n  C: {wait: {seconds: -1, second: 2}}\n")
	f.Fuzz(func(t *testing.T, text string) {
		var spec map[string]interface{}
		if err := yaml.Unmarshal([]byte(text), &spec); err != nil {
			t.Skip("not a YAML mapping")
		}
		checkErr := CheckStateMachineSpec(spec)
		_, loadErr := LoadStateMachine(spec, func(map[string]interface{}) (*loomv1.WorkflowPattern, error) {
			return &loomv1.WorkflowPattern{}, nil
		})
		if checkErr == nil {
			require.NoError(t, loadErr, "the loader must accept what the check accepts")
			return
		}
		require.ErrorIs(t, checkErr, ErrInvalidWorkflow, "every refusal must be an ErrInvalidWorkflow")
		require.Error(t, loadErr, "the loader must refuse what the check refuses")
		require.Equal(t, checkErr.Error(), loadErr.Error(), "the check and the loader must give the same text")
	})
}
