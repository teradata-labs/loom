// Copyright © 2026 Teradata Corporation - All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package validation

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// stateMachineFile is a workflow file whose spec is a state machine. spec is
// the lines of the `spec:` block after `type: state-machine`.
func stateMachineFile(spec string) string {
	return "apiVersion: loom/v1\nkind: Workflow\nmetadata:\n  name: checked\nspec:\n  type: state-machine\n" + spec
}

// TestAStateMachineIsValidatedByItsLoader: ValidateYAMLContent gives a state
// machine to the loader that pkg/orchestration runs
// (workflowdef.CheckStateMachineSpec). Before, it checked only that
// entry_state and states were there, so `looms validate` and the weaver
// accepted a file that `looms workflow validate`, `looms workflow run` and
// `looms serve` refuse. Each row is one such file; the message is the
// loader's, word for word.
func TestAStateMachineIsValidatedByItsLoader(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		spec string
		want string // "" means the file is valid
	}{
		{
			name: "a machine with no defect",
			spec: `  entry_state: DO
  logic_seat: LEAD
  max_cost_usd: 5
  signal_fields:
    done: [summary]
  states:
    DO: {agent: {agent_id: worker, instructions: do it}, route: {done: CHECK}}
    CHECK: {tool: {name: check}, route: {checked: RUN}}
    RUN: {delegate: {workflow: task}, route: {done: FIN}}
    LEAD: {agent: {agent_id: lead}}
    FIN: {terminal: true}
`,
		},
		{
			name: "an unknown key",
			spec: `  entry_state: DO
  states:
    DO: {agent: {agent_id: worker}, rout: {done: FIN}}
    FIN: {terminal: true}
`,
			want: "invalid workflow structure: spec.states.DO.rout: unknown key; the keys here are agent, delegate, hitl_gate, route, terminal, tool, vocab, wait",
		},
		{
			name: "a value of the wrong type",
			spec: `  entry_state: DO
  max_cost_usd: "5"
  states:
    DO: {agent: {agent_id: worker}, route: {done: FIN}}
    FIN: {terminal: true}
`,
			want: `invalid workflow structure: spec.max_cost_usd: must be a number, got the string "5"`,
		},
		{
			name: "a logic_seat that is not an agent state",
			spec: `  entry_state: DO
  logic_seat: FIN
  states:
    DO: {agent: {agent_id: worker}, route: {done: FIN}}
    FIN: {terminal: true}
`,
			want: `invalid workflow structure: logic_seat "FIN" is not an agent state`,
		},
		{
			name: "a route to a state that is not there",
			spec: `  entry_state: DO
  states:
    DO: {agent: {agent_id: worker}, route: {done: GHOST}}
    FIN: {terminal: true}
`,
			want: `invalid workflow structure: state "DO" signal "done" routes to unknown state "GHOST"`,
		},
		{
			name: "no terminal state",
			spec: `  entry_state: DO
  states:
    DO: {agent: {agent_id: worker}, route: {done: DO}}
`,
			want: "invalid workflow structure: state machine has no terminal state — a walk could never end",
		},
		{
			name: "signal_fields for a signal no agent state can end with",
			spec: `  entry_state: DO
  signal_fields:
    checked: [summary]
  states:
    DO: {agent: {agent_id: worker}, route: {done: CHECK}}
    CHECK: {tool: {name: check}, route: {checked: FIN}}
    FIN: {terminal: true}
`,
			want: `invalid workflow structure: spec.signal_fields.checked: no agent state can end with the signal "checked", so these fields are never checked; signal_fields is read for agent states only`,
		},
		{
			name: "a defect of a child machine written into a state",
			spec: `  entry_state: RUN
  states:
    RUN:
      delegate:
        workflow:
          type: state-machine
          entry_state: A
          states:
            A: {terminal: true, rout: {x: A}}
      route: {done: FIN}
    FIN: {terminal: true}
`,
			want: `state "RUN" delegated workflow: invalid workflow structure: spec.states.RUN.delegate.workflow.states.A.rout: unknown key; the keys here are agent, delegate, hitl_gate, route, terminal, tool, vocab, wait`,
		},
		// What the validator checked before the loader was called, with the
		// loader's text.
		{
			name: "no entry_state",
			spec: "  states:\n    FIN: {terminal: true}\n",
			want: "invalid workflow structure: state machine has no entry_state",
		},
		{
			name: "no states",
			spec: "  entry_state: DO\n",
			want: "invalid workflow structure: state machine has no states",
		},
		{
			name: "states with nothing in it",
			spec: "  entry_state: DO\n  states: {}\n",
			want: "invalid workflow structure: state machine has no states",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			result := ValidateYAMLContent(stateMachineFile(tt.spec), "checked.yaml")
			if tt.want == "" {
				assert.True(t, result.Valid, "a machine with no defect must be valid, got: %+v", result.Errors)
				assert.Empty(t, result.Errors, "a machine with no defect must give no error")
				return
			}
			require.False(t, result.Valid, "the file must be refused")
			require.Len(t, result.Errors, 1, "the loader stops at the first defect, so there is one error: %+v", result.Errors)
			got := result.Errors[0]
			assert.Equal(t, tt.want, got.Message, "the message must be the loader's")
			assert.Equal(t, LevelStructure, got.Level, "a refusal of the loader is a structure error")
			assert.Equal(t, "spec", got.Field, "the error is on the spec; the message has the path")
			assert.Contains(t, result.FormatForWeaver(), tt.want, "the text the weaver reads must hold the loader's message")
		})
	}
}

// TestAStateMachineNamedByPatternIsRefused: the loader of a state machine
// reads `type`, and `pattern` is not a key of its spec. The validator
// accepts `pattern:` in place of `type:` for the other workflow types; for a
// state machine it gives the loader's refusal, and pkg/orchestration refuses
// the same file (for its missing spec.type).
func TestAStateMachineNamedByPatternIsRefused(t *testing.T) {
	t.Parallel()
	file := `apiVersion: loom/v1
kind: Workflow
metadata:
  name: by-pattern
spec:
  pattern: state-machine
  entry_state: DO
  states:
    DO: {agent: {agent_id: worker}, route: {done: FIN}}
    FIN: {terminal: true}
`
	result := ValidateYAMLContent(file, "by-pattern.yaml")
	require.False(t, result.Valid, "a state machine named by pattern must be refused")
	require.Len(t, result.Errors, 1, "one error: %+v", result.Errors)
	assert.Equal(t,
		"invalid workflow structure: spec.pattern: unknown key; the keys here are agent_dir, bubble_signals, dir, entry_state, logic_seat, loopback_states, max_cost_usd, max_transitions, signal_fields, states, type",
		result.Errors[0].Message, "the message must be the loader's")
}
