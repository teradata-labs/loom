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
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// strictBase is a machine with one of each kind of state. Each row of the
// tests below changes one line of it.
const strictBase = `  entry_state: DO
  max_transitions: 40
  max_cost_usd: 5
  loopback_states: [DO]
  signal_fields:
    done: [summary]
  states:
    DO:
      agent:
        agent_id: worker
        instructions: do it
      vocab: [done]
      hitl_gate:
        prompt_template: ok?
        timeout_seconds: 60
      route:
        done:
          next_state: CHECK
          hook: {name: note}
          dismiss: ["*"]
    CHECK:
      tool:
        name: check
        params:
          command: echo checked
      route:
        checked: RUN
        again:
          next_tool: {name: pick}
    RUN:
      delegate:
        workflow: task
        max_parallel: 2
        min_budget_usd: 0.5
        vars:
          mode: strict
      route:
        done: FIN
    FIN:
      terminal: true
`

// changed is strictBase with one line replaced. The line must be in the
// base once.
func changed(t *testing.T, old, with string) []byte {
	t.Helper()
	require.Equal(t, 1, strings.Count(strictBase, old), "the line %q must be in the base machine once", old)
	return machineYAML(strings.Replace(strictBase, old, with, 1))
}

// TestTheStrictBaseMachineLoads: the machine the refusal rows change loads as
// written, so each row's refusal is for its one change.
func TestTheStrictBaseMachineLoads(t *testing.T) {
	t.Parallel()
	p, err := LoadWorkflowFromYAMLBytes(machineYAML(strictBase))
	require.NoError(t, err, "the base machine must load")
	sm := p.GetStateMachine()
	assert.InDelta(t, 5.0, sm.GetMaxCostUsd(), 1e-9, "max_cost_usd")
	assert.Equal(t, int32(40), sm.GetMaxTransitions(), "max_transitions")
	assert.Equal(t, "echo checked", sm.GetStates()["CHECK"].GetTool().GetParams()["command"], "a tool param")
}

// TestTheMachineLoaderRefusesWhatItDoesNotRead has one row per kind of key
// the loader ignored or read as a zero value. Each refusal names the path of
// the key. Before, a misspelled `rout:` was no route, and `max_cost_usd: "5"`
// read as 0, which is no cost cap.
func TestTheMachineLoaderRefusesWhatItDoesNotRead(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		old  string
		with string
		want string
	}{
		// A key the loader does not know, at every level.
		{"unknown key in the spec", "  max_transitions: 40\n", "  max_transitons: 40\n",
			"spec.max_transitons: unknown key; the keys here are agent_dir, bubble_signals, dir, entry_state, logic_seat, loopback_states, max_cost_usd, max_transitions, signal_fields, states, type"},
		{"unknown key in a state", "      route:\n        checked: RUN\n", "      rout:\n        checked: RUN\n",
			"spec.states.CHECK.rout: unknown key; the keys here are agent, delegate, hitl_gate, route, terminal, tool, vocab, wait"},
		{"unknown key in an agent body", "        instructions: do it\n", "        instruction: do it\n",
			"spec.states.DO.agent.instruction: unknown key; the keys here are agent_id, fork_of, instructions, session_key_suffix"},
		{"unknown key in a tool body", "        params:\n          command: echo checked\n", "        parms:\n          command: echo checked\n",
			"spec.states.CHECK.tool.parms: unknown key; the keys here are args, name, output_var, params, route_on"},
		{"unknown key in a delegate body", "        max_parallel: 2\n", "        max_parallell: 2\n",
			"spec.states.RUN.delegate.max_parallell: unknown key; the keys here are dir_template, inherit, items_key, max_parallel, min_budget_usd, step, vars, workflow"},
		{"unknown key in an edge", "          next_state: CHECK\n", "          next_state: CHECK\n          checkpiont: true\n",
			"spec.states.DO.route.done.checkpiont: unknown key; the keys here are checkpoint, dismiss, enter, hook, next_state, next_tool"},
		{"unknown key in a hook", "          hook: {name: note}\n", "          hook: {name: note, arguments: {a: b}}\n",
			"spec.states.DO.route.done.hook.arguments: unknown key; the keys here are args, name, params"},
		{"unknown key in a next_tool", "          next_tool: {name: pick}\n", "          next_tool: {name: pick, tool: pick}\n",
			"spec.states.CHECK.route.again.next_tool.tool: unknown key; the keys here are args, name, params"},
		{"unknown key in a gate", "        prompt_template: ok?\n", "        prompt: ok?\n",
			"spec.states.DO.hitl_gate.prompt: unknown key; the keys here are max_revisions, on_timeout, prompt_template, request_type, revise_target_stage_id, timeout_seconds"},
		{"unknown key in a child machine written into a state", "        workflow: task\n",
			"        workflow:\n          type: state-machine\n          entry_state: A\n          states:\n            A: {terminal: true, rout: {x: A}}\n",
			`state "RUN" delegated workflow: invalid workflow structure: spec.states.RUN.delegate.workflow.states.A.rout: unknown key; the keys here are agent, delegate, hitl_gate, route, terminal, tool, vocab, wait`},

		// A value of the wrong type for a key the loader knows.
		{"a quoted number for max_cost_usd", "  max_cost_usd: 5\n", "  max_cost_usd: \"5\"\n",
			`spec.max_cost_usd: must be a number, got the string "5"`},
		{"a quoted number for max_transitions", "  max_transitions: 40\n", "  max_transitions: \"40\"\n",
			`spec.max_transitions: must be an integer, got the string "40"`},
		{"a fraction for max_transitions", "  max_transitions: 40\n", "  max_transitions: 2.5\n",
			"spec.max_transitions: must be an integer, got the number 2.5"},
		{"a number for entry_state", "  entry_state: DO\n", "  entry_state: 7\n",
			"spec.entry_state: must be a string, got the number 7"},
		{"a string for loopback_states", "  loopback_states: [DO]\n", "  loopback_states: DO\n",
			`spec.loopback_states: must be a list, got the string "DO"`},
		{"a string for a signal's fields", "    done: [summary]\n", "    done: summary\n",
			`spec.signal_fields.done: must be a list, got the string "summary"`},
		{"a list for states", "    FIN:\n      terminal: true\n", "    FIN: [terminal]\n",
			"spec.states.FIN: must be a mapping, got a list"},
		{"a quoted boolean for terminal", "      terminal: true\n", "      terminal: \"true\"\n",
			`spec.states.FIN.terminal: must be true or false, got the string "true"`},
		{"a string for an agent body", "      agent:\n        agent_id: worker\n        instructions: do it\n", "      agent: worker\n",
			`spec.states.DO.agent: must be a mapping, got the string "worker"`},
		{"a list for instructions", "        instructions: do it\n", "        instructions: [do, it]\n",
			"spec.states.DO.agent.instructions: must be a string, got a list"},
		{"a string for vocab", "      vocab: [done]\n", "      vocab: done\n",
			`spec.states.DO.vocab: must be a list, got the string "done"`},
		{"a mapping in vocab", "      vocab: [done]\n", "      vocab: [{signal: done}]\n",
			"spec.states.DO.vocab[0]: must be a word, got a mapping"},
		{"a string for route", "      route:\n        done: FIN\n", "      route: FIN\n",
			`spec.states.RUN.route: must be a mapping, got the string "FIN"`},
		{"a number for an edge", "        checked: RUN\n", "        checked: 7\n",
			"spec.states.CHECK.route.checked: must be a state name or a mapping, got the number 7"},
		{"a string for dismiss", "          dismiss: [\"*\"]\n", "          dismiss: \"*\"\n",
			`spec.states.DO.route.done.dismiss: must be a list, got the string "*"`},
		{"a string for a hook", "          hook: {name: note}\n", "          hook: note\n",
			`spec.states.DO.route.done.hook: must be a mapping, got the string "note"`},
		{"a list for params", "        params:\n          command: echo checked\n", "        params: [echo, checked]\n",
			"spec.states.CHECK.tool.params: must be a mapping, got a list"},
		{"a list for one param", "          command: echo checked\n", "          command: [echo, checked]\n",
			"spec.states.CHECK.tool.params.command: must be a string, a number or a boolean, got a list"},
		{"a tool with no name", "        name: check\n", "        name: \"\"\n",
			"spec.states.CHECK.tool.name: a tool needs a name"},
		{"a quoted number for max_parallel", "        max_parallel: 2\n", "        max_parallel: \"2\"\n",
			`spec.states.RUN.delegate.max_parallel: must be an integer, got the string "2"`},
		{"a quoted number for min_budget_usd", "        min_budget_usd: 0.5\n", "        min_budget_usd: \"0.5\"\n",
			`spec.states.RUN.delegate.min_budget_usd: must be a number, got the string "0.5"`},
		{"a string for step", "        max_parallel: 2\n", "        step: \"yes\"\n",
			`spec.states.RUN.delegate.step: must be true or false, got the string "yes"`},
		{"a mapping for one delegate var", "          mode: strict\n", "          mode: {level: strict}\n",
			"spec.states.RUN.delegate.vars.mode: must be a string, a number or a boolean, got a mapping"},
		{"a string for inherit", "        max_parallel: 2\n", "        inherit: unit\n",
			`spec.states.RUN.delegate.inherit: must be a list, got the string "unit"`},
		{"a quoted number in a gate", "        timeout_seconds: 60\n", "        timeout_seconds: \"60\"\n",
			`spec.states.DO.hitl_gate.timeout_seconds: must be an integer, got the string "60"`},
		{"a gate timeout action that is not one", "        timeout_seconds: 60\n", "        on_timeout: maybe\n",
			`spec.states.DO.hitl_gate: hitl_gate.on_timeout must be one of fail, reject, approve (got "maybe")`},
		{"an edge with both targets", "          next_tool: {name: pick}\n", "          next_tool: {name: pick}\n          next_state: RUN\n",
			"spec.states.CHECK.route.again: names both a destination (next_state) and a tool to compute one (next_tool)"},

		// signal_fields for a signal no agent state can end with.
		{"signal_fields for a signal only a tool state gives", "    done: [summary]\n", "    checked: [summary]\n",
			`spec.signal_fields.checked: no agent state can end with the signal "checked", so these fields are never checked; signal_fields is read for agent states only`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, err := LoadWorkflowFromYAMLBytes(changed(t, tt.old, tt.with))
			require.Error(t, err, "the loader must refuse the machine")
			assert.ErrorIs(t, err, ErrInvalidWorkflow, "the refusal must be an ErrInvalidWorkflow")
			want := tt.want
			if !strings.HasPrefix(want, "state ") {
				want = "invalid workflow structure: " + want
			}
			assert.Equal(t, want, err.Error(), "the refusal must name the path of the key")
		})
	}
}

// TestTheMachineLoaderStillReadsWhatItReadBefore pins what stays accepted: a
// number or a boolean where a word or a tool argument is expected becomes its
// text, a key with no value is a key that is not there, and a child of
// another pattern keeps that pattern's rules.
func TestTheMachineLoaderStillReadsWhatItReadBefore(t *testing.T) {
	t.Parallel()

	t.Run("a number in a tool param and in a delegate var becomes its text", func(t *testing.T) {
		t.Parallel()
		p, err := LoadWorkflowFromYAMLBytes(changed(t, "          command: echo checked\n", "          command: echo checked\n          count: 3\n          dry: true\n"))
		require.NoError(t, err, "a scalar param must load")
		params := p.GetStateMachine().GetStates()["CHECK"].GetTool().GetParams()
		assert.Equal(t, "3", params["count"], "a number param is its text")
		assert.Equal(t, "true", params["dry"], "a boolean param is its text")
	})

	t.Run("a number or a boolean in a list of words becomes its text", func(t *testing.T) {
		t.Parallel()
		p, err := LoadWorkflowFromYAMLBytes(changed(t, "      vocab: [done]\n", "      vocab: [done, 404, true]\n"))
		require.NoError(t, err, "scalar words must load")
		assert.Equal(t, []string{"done", "404", "true"}, p.GetStateMachine().GetStates()["DO"].GetVocab(), "the vocabulary")
	})

	t.Run("a key with no value is a key that is not there", func(t *testing.T) {
		t.Parallel()
		p, err := LoadWorkflowFromYAMLBytes(changed(t, "  max_cost_usd: 5\n", "  max_cost_usd:\n  dir:\n"))
		require.NoError(t, err, "a key with no value must load")
		assert.Zero(t, p.GetStateMachine().GetMaxCostUsd(), "no value is no cap")
		assert.Empty(t, p.GetStateMachine().GetDir(), "no value is no dir")
	})

	t.Run("a child of another pattern keeps that pattern's rules", func(t *testing.T) {
		t.Parallel()
		p, err := LoadWorkflowFromYAMLBytes(changed(t, "        workflow: task\n",
			"        workflow:\n          type: pipeline\n          initial_prompt: go\n          not_a_pipeline_key: 1\n          stages:\n            - agent_id: worker\n              prompt_template: x\n"))
		require.NoError(t, err, "the pipeline loader is not strict, and a pipeline child is read by it")
		assert.NotNil(t, p.GetStateMachine().GetStates()["RUN"].GetDelegate().GetWorkflow().GetPipeline(), "the child is a pipeline")
	})

	t.Run("signal_fields for a signal an agent state can end with", func(t *testing.T) {
		t.Parallel()
		for name, spec := range map[string]string{
			"in a vocabulary and not routed": strings.Replace(strings.Replace(strictBase, "      vocab: [done]\n", "      vocab: [done, blocked]\n", 1), "    done: [summary]\n", "    blocked: [reason]\n", 1),
			"escalate":                       strings.Replace(strictBase, "    done: [summary]\n", "    escalate: [problem]\n", 1),
			"the word a manager sends the walk to a step with": "  entry_state: DO\n  logic_seat: MANAGE\n  signal_fields:\n    do: [why]\n  states:\n" +
				"    DO: {agent: {agent_id: worker}, route: {done: FIN}}\n    MANAGE: {agent: {agent_id: worker}}\n    FIN: {terminal: true}\n",
			"an agent state with no route and no vocabulary": "  entry_state: DO\n  signal_fields:\n    anything: [why]\n  states:\n" +
				"    DO: {agent: {agent_id: worker}, terminal: true}\n",
		} {
			_, err := LoadWorkflowFromYAMLBytes(machineYAML(spec))
			assert.NoError(t, err, "%s: an agent state can end with the signal, so the entry is read", name)
		}
	})
}

// workflowBlock finds the YAML code blocks of a Markdown page.
var workflowBlock = regexp.MustCompile("(?s)```yaml\n(.*?)```")

// TestEveryShippedMachineLoads: every state machine in the repository loads
// with the strict loader: the fixtures, the examples, and the whole-workflow
// YAML blocks of the reference page.
func TestEveryShippedMachineLoads(t *testing.T) {
	t.Parallel()
	root := filepath.Join("..", "..")
	isMachine := func(data []byte) bool {
		return strings.Contains(string(data), "kind: Workflow") && strings.Contains(string(data), "type: state-machine")
	}

	var files []string
	for _, dir := range []string{filepath.Join("testdata", "machines"), filepath.Join(root, "examples")} {
		require.NoError(t, filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if ext := filepath.Ext(path); !d.IsDir() && (ext == ".yaml" || ext == ".yml") {
				files = append(files, path)
			}
			return nil
		}), "walk %s", dir)
	}
	loaded := 0
	for _, path := range files {
		data, err := os.ReadFile(path) // #nosec G304 -- a file of this repository, found by walking it
		require.NoError(t, err, "read %s", path)
		if !isMachine(data) {
			continue
		}
		_, err = LoadWorkflowFromYAMLBytes(data)
		assert.NoError(t, err, "%s must load", path)
		loaded++
	}
	assert.GreaterOrEqual(t, loaded, 5, "the four fixtures and the sample must be among the files loaded")

	page := filepath.Join(root, "docs", "reference", "workflow-state-machine.md")
	text, err := os.ReadFile(page) // #nosec G304 -- a file of this repository
	require.NoError(t, err, "read the reference page")
	blocks := 0
	for _, m := range workflowBlock.FindAllSubmatch(text, -1) {
		if !isMachine(m[1]) {
			continue
		}
		_, err := LoadWorkflowFromYAMLBytes(m[1])
		assert.NoError(t, err, "the workflow in %s must load:\n%s", page, m[1])
		blocks++
	}
	assert.GreaterOrEqual(t, blocks, 1, "the reference page has a whole workflow")
}

// FuzzLoadStateMachineYAML: a workflow file can come from a remote caller (a
// saved workflow, the MCP bridge's workflow_yaml). Whatever the bytes are, the
// loader does not panic; what it refuses is one of its own errors; and what
// it accepts as a state machine is a definition the engine's own check
// accepts.
func FuzzLoadStateMachineYAML(f *testing.F) {
	f.Add(string(machineYAML(strictBase)))
	f.Add(string(machineYAML(strings.Replace(strictBase, "  max_cost_usd: 5\n", "  max_cost_usd: \"5\"\n", 1))))
	f.Add(string(machineYAML(strings.Replace(strictBase, "      route:\n        checked: RUN\n", "      rout:\n        checked: RUN\n", 1))))
	f.Add(string(machineYAML("  entry_state: A\n  states:\n    A: {terminal: true, route: {1: A}}\n")))
	f.Add(string(machineYAML("  entry_state: A\n  states:\n    A:\n      delegate:\n        workflow: {type: state-machine, entry_state: B, states: {B: [1]}}\n")))
	f.Add(string(machineYAML("  states: [a, {b: c}]\n  signal_fields: {x: }\n")))
	f.Add(string(machineYAML("  entry_state: A\n  states:\n    A: {wait: {seconds: 172800}, route: {done: B}}\n    B: {wait: {from_var: delay}, route: {done: C}}\n    C: {wait: {until: \"2027-01-31T09:00:00Z\"}, route: {done: D}}\n    D: {terminal: true}\n")))
	f.Add(string(machineYAML("  entry_state: A\n  states:\n    A: {wait: {until: 2027-01-31T09:00:00Z, seconds: -1, from_var: \"\"}, hitl_gate: {}, route: {done: A, late: A}}\n")))
	f.Fuzz(func(t *testing.T, doc string) {
		p, err := LoadWorkflowFromYAMLBytes([]byte(doc))
		if err != nil {
			if !errors.Is(err, ErrInvalidWorkflow) && !errors.Is(err, ErrInvalidYAML) && !errors.Is(err, ErrUnsupportedPattern) {
				t.Fatalf("the loader refused with an error that is none of its own: %v", err)
			}
			return
		}
		if sm := p.GetStateMachine(); sm != nil {
			if err := ValidateStateMachine(sm); err != nil {
				t.Fatalf("the loader accepted a machine the engine's check refuses: %v", err)
			}
		}
	})
}
