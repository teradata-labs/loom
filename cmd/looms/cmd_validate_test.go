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
package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/teradata-labs/loom/pkg/orchestration"
)

// TestValidateSingleFile_AgentRunsTheServerLoader pins that `looms validate`
// refuses an agent file that `looms serve` refuses at start: it runs
// agent.LoadAgentConfig and agent.ValidateAgentConfig for `kind: Agent` and
// for the legacy `agent:` layout. The CHANGELOG names this command as the
// check to run with the new binary before a restart.
func TestValidateSingleFile_AgentRunsTheServerLoader(t *testing.T) {
	const k8sHead = "apiVersion: loom/v1\nkind: Agent\nmetadata:\n  name: checked\n  description: a test agent\nspec:\n  system_prompt: Answer the question.\n"

	tests := []struct {
		name            string
		content         string
		wantErrContains string // empty: the file is valid
	}{
		{
			name:    "k8s-style, valid",
			content: k8sHead + "  memory:\n    type: memory\n    memory_compression:\n      max_l1_messages: 12\n",
		},
		{
			name:            "k8s-style, memory_compression value outside int32 (loader error)",
			content:         k8sHead + "  memory:\n    type: memory\n    memory_compression:\n      max_l1_messages: 9999999999\n",
			wantErrContains: "memory_compression.max_l1_messages",
		},
		{
			name:            "k8s-style, negative memory_compression value (loader error)",
			content:         k8sHead + "  memory:\n    type: memory\n    memory_compression:\n      min_l1_messages: -1\n",
			wantErrContains: "memory_compression.min_l1_messages",
		},
		{
			name:            "k8s-style, critical threshold not above warning (loader error)",
			content:         k8sHead + "  memory:\n    type: memory\n    memory_compression:\n      warning_threshold_percent: 80\n      critical_threshold_percent: 70\n",
			wantErrContains: "memory_compression",
		},
		{
			name:            "k8s-style, temperature above 1 (ValidateAgentConfig error)",
			content:         k8sHead + "  llm:\n    provider: anthropic\n    model: claude-sonnet-4-5\n    temperature: 1.5\n",
			wantErrContains: "temperature must be between 0 and 1",
		},
		{
			name:    "legacy layout, valid",
			content: "agent:\n  name: checked\n  system_prompt: Answer the question.\n  memory:\n    type: memory\n",
		},
		{
			name:            "legacy layout, memory_compression value outside int32 (loader error)",
			content:         "agent:\n  name: checked\n  memory:\n    type: memory\n    memory_compression:\n      max_l1_messages: 9999999999\n",
			wantErrContains: "memory_compression.max_l1_messages",
		},
		{
			name:            "legacy layout, unsupported memory type (ValidateAgentConfig error)",
			content:         "agent:\n  name: checked\n  memory:\n    type: redis\n",
			wantErrContains: "unsupported memory type",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "checked.yaml")
			require.NoError(t, os.WriteFile(path, []byte(tc.content), 0o600), "the agent file must be written")

			err := validateSingleFile(path)
			if tc.wantErrContains == "" {
				assert.NoError(t, err, "a file the server loads must validate")
				return
			}
			require.Error(t, err, "a file the server refuses must fail validation")
			assert.Contains(t, err.Error(), tc.wantErrContains, "the error must name what the server would refuse")
		})
	}
}

// TestValidateSingleFile_StateMachineRunsTheWorkflowLoader pins that `looms
// validate file` refuses a state machine that `looms workflow validate` and
// `looms workflow run` refuse, with the loader's message. Before, it checked
// only that entry_state and states were there, and accepted every defective
// file of this table.
func TestValidateSingleFile_StateMachineRunsTheWorkflowLoader(t *testing.T) {
	const head = "apiVersion: loom/v1\nkind: Workflow\nmetadata:\n  name: checked\nspec:\n  type: state-machine\n"

	tests := []struct {
		name string
		spec string
		want string // empty: the file is valid
	}{
		{
			name: "a machine with no defect",
			spec: "  entry_state: DO\n  states:\n    DO: {agent: {agent_id: worker}, route: {done: FIN}}\n    FIN: {terminal: true}\n",
		},
		{
			name: "an unknown key",
			spec: "  entry_state: DO\n  states:\n    DO: {agent: {agent_id: worker}, rout: {done: FIN}}\n    FIN: {terminal: true}\n",
			want: "invalid workflow structure: spec.states.DO.rout: unknown key; the keys here are agent, delegate, hitl_gate, route, terminal, tool, vocab, wait",
		},
		{
			name: "a value of the wrong type",
			spec: "  entry_state: DO\n  max_cost_usd: \"5\"\n  states:\n    DO: {agent: {agent_id: worker}, route: {done: FIN}}\n    FIN: {terminal: true}\n",
			want: `invalid workflow structure: spec.max_cost_usd: must be a number, got the string "5"`,
		},
		{
			name: "a logic_seat that is not an agent state",
			spec: "  entry_state: DO\n  logic_seat: FIN\n  states:\n    DO: {agent: {agent_id: worker}, route: {done: FIN}}\n    FIN: {terminal: true}\n",
			want: `invalid workflow structure: logic_seat "FIN" is not an agent state`,
		},
		{
			name: "a route to a state that is not there",
			spec: "  entry_state: DO\n  states:\n    DO: {agent: {agent_id: worker}, route: {done: GHOST}}\n    FIN: {terminal: true}\n",
			want: `invalid workflow structure: state "DO" signal "done" routes to unknown state "GHOST"`,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "checked.yaml")
			require.NoError(t, os.WriteFile(path, []byte(head+tc.spec), 0o600), "the test file must be written")

			err := validateSingleFile(path)
			_, loadErr := orchestration.LoadWorkflowFromYAML(path)
			if tc.want == "" {
				require.NoError(t, err, "`looms validate file` must accept a machine with no defect")
				require.NoError(t, loadErr, "the workflow loader must accept it too")
				return
			}
			require.Error(t, err, "`looms validate file` must refuse the machine")
			require.Error(t, loadErr, "the workflow loader must refuse the machine")
			assert.Equal(t, tc.want, loadErr.Error(), "the workflow loader must say what is wrong")
			assert.Contains(t, err.Error(), loadErr.Error(), "`looms validate file` must give the workflow loader's message")
		})
	}
}
