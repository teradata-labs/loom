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
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/config"
	"github.com/teradata-labs/loom/pkg/session"
	"github.com/teradata-labs/loom/pkg/shuttle"
	"github.com/teradata-labs/loom/pkg/shuttle/builtin"
	"github.com/teradata-labs/loom/pkg/validation"
)

// entryFile is a state-machine workflow file called name. spec is the lines
// of its `spec:` block after `type: state-machine`.
func entryFile(name, spec string) string {
	return "apiVersion: loom/v1\nkind: Workflow\nmetadata:\n  name: " + name + "\nspec:\n  type: state-machine\n" + spec
}

// weaverParams are the params of the weaver's create_workflow or
// update_workflow for the workflow file. The file reaches the tool as a
// model sends it: a JSON object with metadata and spec.
func weaverParams(t *testing.T, action, name, file string) map[string]interface{} {
	t.Helper()
	var parsed map[string]interface{}
	require.NoError(t, yaml.Unmarshal([]byte(file), &parsed), "the test's file must parse")
	return map[string]interface{}{
		"action": action,
		"name":   name,
		"config": map[string]interface{}{"metadata": parsed["metadata"], "spec": parsed["spec"]},
	}
}

// weaverRefusal is the message of the one validation error of a result that
// the weaver's YAML validation refused.
func weaverRefusal(t *testing.T, result *shuttle.Result) string {
	t.Helper()
	require.False(t, result.Success, "the weaver must refuse the workflow")
	require.NotNil(t, result.Error, "a refusal must carry an error")
	require.Equal(t, "VALIDATION_ERROR", result.Error.Code, "the refusal must be the YAML validation's: %s", result.Error.Message)
	data, ok := result.Data.(map[string]interface{})
	require.True(t, ok, "a validation refusal must carry its data")
	errs, ok := data["errors"].([]validation.ValidationError)
	require.True(t, ok, "the data must hold the validation errors")
	require.Len(t, errs, 1, "the loader stops at the first defect, so there is one error: %+v", errs)
	return errs[0].Message
}

// TestEveryEntryPointRefusesTheSameStateMachine gives each defective machine
// to every place that accepts a state machine: the strict loader (`looms
// workflow validate`, `looms workflow run`, a saved workflow of `looms
// serve`), pkg/validation (`looms validate`), the weaver's create_workflow
// and update_workflow, and the engine (ExecutePattern). Each one must refuse
// it with the same message. Before, pkg/validation checked only that
// entry_state and states were there, so `looms validate` and the weaver
// accepted every file of this table.
//
// The engine takes a message, not a file. A defect that only a file can
// hold (a key the loader does not know, a quoted number) has no form as a
// message, so those rows have no machine and are not given to the engine:
// the loader is the only way such a file becomes a message, and it refuses
// the file.
func TestEveryEntryPointRefusesTheSameStateMachine(t *testing.T) {
	tests := []struct {
		name string
		spec string
		// core is the defect, as the engine says it. The loader, the
		// validator and the weaver say it after "invalid workflow
		// structure: ".
		core string
		// machine is the same defect built as a message; nil when only a
		// file can hold it.
		machine *loomv1.StateMachinePattern
	}{
		{
			name: "an unknown key",
			spec: `  entry_state: DO
  states:
    DO: {agent: {agent_id: worker}, rout: {done: FIN}}
    FIN: {terminal: true}
`,
			core: "spec.states.DO.rout: unknown key; the keys here are agent, delegate, hitl_gate, route, terminal, tool, vocab, wait",
		},
		{
			name: "a value of the wrong type",
			spec: `  entry_state: DO
  max_cost_usd: "5"
  states:
    DO: {agent: {agent_id: worker}, route: {done: FIN}}
    FIN: {terminal: true}
`,
			core: `spec.max_cost_usd: must be a number, got the string "5"`,
		},
		{
			name: "a logic_seat that is not an agent state",
			spec: `  entry_state: DO
  logic_seat: FIN
  states:
    DO: {agent: {agent_id: worker}, route: {done: FIN}}
    FIN: {terminal: true}
`,
			core: `logic_seat "FIN" is not an agent state`,
			machine: &loomv1.StateMachinePattern{EntryState: "DO", LogicSeat: "FIN", States: map[string]*loomv1.WorkflowState{
				"DO": workerStep("FIN"), "FIN": {Terminal: true}}},
		},
		{
			name: "a route to a state that is not there",
			spec: `  entry_state: DO
  states:
    DO: {agent: {agent_id: worker}, route: {done: GHOST}}
    FIN: {terminal: true}
`,
			core: `state "DO" signal "done" routes to unknown state "GHOST"`,
			machine: &loomv1.StateMachinePattern{EntryState: "DO", States: map[string]*loomv1.WorkflowState{
				"DO": workerStep("GHOST"), "FIN": {Terminal: true}}},
		},
	}

	const goodSpec = `  entry_state: DO
  states:
    DO: {agent: {agent_id: worker, instructions: do it}, route: {done: FIN}}
    FIN: {terminal: true}
`
	weaver := builtin.NewAgentManagementTool()
	ctx := session.WithAgentID(context.Background(), "weaver")
	t.Setenv("LOOM_DATA_DIR", t.TempDir())
	workflowsDir := config.GetLoomSubDir("workflows")
	keptPath := filepath.Join(workflowsDir, "kept.yaml")
	done := func(string, int, string) string { return "x\n" + `{"signal":"done"}` }

	// The good machine goes first: every entry point accepts it, and the
	// weaver's file is what the refused updates below must leave alone.
	t.Run("a machine with no defect is accepted everywhere", func(t *testing.T) {
		file := entryFile("kept", goodSpec)

		pattern, err := LoadWorkflowFromYAMLBytes([]byte(file))
		require.NoError(t, err, "the loader must accept the machine")

		result := validation.ValidateYAMLContent(file, "kept.yaml")
		assert.True(t, result.Valid, "pkg/validation must accept the machine: %+v", result.Errors)

		created, err := weaver.Execute(ctx, weaverParams(t, "create_workflow", "kept", file))
		require.NoError(t, err)
		require.True(t, created.Success, "create_workflow must accept the machine: %+v", created.Error)
		require.FileExists(t, keptPath, "create_workflow must write the machine")
		updated, err := weaver.Execute(ctx, weaverParams(t, "update_workflow", "kept", file))
		require.NoError(t, err)
		assert.True(t, updated.Success, "update_workflow must accept the machine: %+v", updated.Error)

		model := &answers{say: done}
		pattern.WorkflowId = "good"
		_, err = orchestratorWith(t, model).ExecutePattern(context.Background(), pattern)
		require.NoError(t, err, "the engine must run the machine")
		assert.NotEmpty(t, model.prompts, "the machine's agent state must run")
	})
	kept, err := os.ReadFile(keptPath)
	require.NoError(t, err, "the good machine must be on disk before the refusals")

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// The loader's text is the reference: each other entry point is
			// compared with it.
			_, loadErr := LoadWorkflowFromYAMLBytes([]byte(entryFile("refused", tt.spec)))
			require.Error(t, loadErr, "the loader must refuse the machine")
			require.ErrorIs(t, loadErr, ErrInvalidWorkflow, "the loader's refusal must be an ErrInvalidWorkflow")
			want := "invalid workflow structure: " + tt.core
			require.Equal(t, want, loadErr.Error(), "the loader must say what is wrong")

			t.Run("pkg/validation", func(t *testing.T) {
				result := validation.ValidateYAMLContent(entryFile("refused", tt.spec), "refused.yaml")
				require.False(t, result.Valid, "pkg/validation must refuse the machine")
				require.Len(t, result.Errors, 1, "one error: %+v", result.Errors)
				assert.Equal(t, want, result.Errors[0].Message, "pkg/validation must give the loader's message")
			})

			t.Run("the weaver's create_workflow", func(t *testing.T) {
				result, err := weaver.Execute(ctx, weaverParams(t, "create_workflow", "refused", entryFile("refused", tt.spec)))
				require.NoError(t, err)
				assert.Equal(t, want, weaverRefusal(t, result), "create_workflow must give the loader's message")
				assert.NoFileExists(t, filepath.Join(workflowsDir, "refused.yaml"), "a refused create must write no file")
			})

			t.Run("the weaver's update_workflow", func(t *testing.T) {
				result, err := weaver.Execute(ctx, weaverParams(t, "update_workflow", "kept", entryFile("kept", tt.spec)))
				require.NoError(t, err)
				assert.Equal(t, want, weaverRefusal(t, result), "update_workflow must give the loader's message")
				after, err := os.ReadFile(keptPath)
				require.NoError(t, err)
				assert.Equal(t, string(kept), string(after), "a refused update must leave the file as it was")
			})

			if tt.machine == nil {
				return
			}
			t.Run("the engine", func(t *testing.T) {
				model := &answers{say: done}
				p := wrap(tt.machine)
				p.WorkflowId = "refused"
				_, err := orchestratorWith(t, model).ExecutePattern(context.Background(), p)
				var refused *NotWalkable
				require.ErrorAs(t, err, &refused, "the engine must refuse the machine before any state runs")
				assert.ErrorIs(t, err, ErrInvalidMachine, "the engine's refusal must be an ErrInvalidMachine")
				assert.ErrorIs(t, loadErr, ErrInvalidMachine, "the loader's refusal of the same defect must be one too")
				assert.ErrorContains(t, err, tt.core, "the engine must name the defect as the loader does")
				assert.Empty(t, model.prompts, "no state may run")
			})
		})
	}
}
