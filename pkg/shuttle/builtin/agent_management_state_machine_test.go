// Copyright © 2026 Teradata Corporation - All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package builtin

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"

	"github.com/teradata-labs/loom/pkg/config"
	"github.com/teradata-labs/loom/pkg/orchestration/workflowdef"
	"github.com/teradata-labs/loom/pkg/session"
	"github.com/teradata-labs/loom/pkg/shuttle"
	"github.com/teradata-labs/loom/pkg/validation"
)

// goodStateMachineSpec is a state-machine spec with no defect.
const goodStateMachineSpec = `type: state-machine
entry_state: DO
max_cost_usd: 5
states:
  DO: {agent: {agent_id: worker, instructions: do it}, route: {done: FIN}}
  FIN: {terminal: true}
`

// workflowParams are the params of create_workflow or update_workflow for a
// workflow called name whose spec is the YAML text spec. The spec reaches the
// tool as a model sends it: a JSON object.
func workflowParams(t *testing.T, action, name, spec string) map[string]interface{} {
	t.Helper()
	var parsed map[string]interface{}
	require.NoError(t, yaml.Unmarshal([]byte(spec), &parsed), "the test's spec must parse")
	return map[string]interface{}{
		"action": action,
		"name":   name,
		"config": map[string]interface{}{
			"metadata": map[string]interface{}{"name": name},
			"spec":     parsed,
		},
	}
}

// refusedBy is the one validation error of a result that the YAML validation
// refused.
func refusedBy(t *testing.T, result *shuttle.Result) validation.ValidationError {
	t.Helper()
	require.False(t, result.Success, "the workflow must be refused")
	require.NotNil(t, result.Error, "a refusal must carry an error")
	require.Equal(t, "VALIDATION_ERROR", result.Error.Code, "the refusal must be the YAML validation's: %s", result.Error.Message)
	data, ok := result.Data.(map[string]interface{})
	require.True(t, ok, "a validation refusal must carry its data")
	errs, ok := data["errors"].([]validation.ValidationError)
	require.True(t, ok, "the data must hold the validation errors")
	require.Len(t, errs, 1, "the loader stops at the first defect, so there is one error: %+v", errs)
	return errs[0]
}

// TestAgentManagementTool_StateMachineIsCheckedByItsLoader: create_workflow
// and update_workflow refuse a state machine that the loader of
// pkg/orchestration refuses, with the loader's message, and write nothing.
// Before, the weaver saved such a file, and `looms workflow run` and `looms
// serve` refused it later.
func TestAgentManagementTool_StateMachineIsCheckedByItsLoader(t *testing.T) {
	tests := []struct {
		name string
		spec string
		want string
	}{
		{
			name: "an unknown key",
			spec: "type: state-machine\nentry_state: DO\nstates:\n  DO: {agent: {agent_id: worker}, rout: {done: FIN}}\n  FIN: {terminal: true}\n",
			want: "invalid workflow structure: spec.states.DO.rout: unknown key; the keys here are agent, delegate, hitl_gate, route, terminal, tool, vocab, wait",
		},
		{
			name: "a value of the wrong type",
			spec: "type: state-machine\nentry_state: DO\nmax_cost_usd: \"5\"\nstates:\n  DO: {agent: {agent_id: worker}, route: {done: FIN}}\n  FIN: {terminal: true}\n",
			want: `invalid workflow structure: spec.max_cost_usd: must be a number, got the string "5"`,
		},
		{
			name: "a logic_seat that is not an agent state",
			spec: "type: state-machine\nentry_state: DO\nlogic_seat: FIN\nstates:\n  DO: {agent: {agent_id: worker}, route: {done: FIN}}\n  FIN: {terminal: true}\n",
			want: `invalid workflow structure: logic_seat "FIN" is not an agent state`,
		},
		{
			name: "a route to a state that is not there",
			spec: "type: state-machine\nentry_state: DO\nstates:\n  DO: {agent: {agent_id: worker}, route: {done: GHOST}}\n  FIN: {terminal: true}\n",
			want: `invalid workflow structure: state "DO" signal "done" routes to unknown state "GHOST"`,
		},
	}

	tool := NewAgentManagementTool()
	ctx := session.WithAgentID(context.Background(), "weaver")
	t.Setenv("LOOM_DATA_DIR", t.TempDir())
	workflowsDir := config.GetLoomSubDir("workflows")

	// A good machine is created, so update_workflow has a file to keep.
	created, err := tool.Execute(ctx, workflowParams(t, "create_workflow", "kept", goodStateMachineSpec))
	require.NoError(t, err)
	require.True(t, created.Success, "a machine with no defect must be created: %+v", created.Error)
	keptPath := filepath.Join(workflowsDir, "kept.yaml")
	kept, err := os.ReadFile(keptPath)
	require.NoError(t, err, "create_workflow must write the good machine")

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Run("create_workflow", func(t *testing.T) {
				result, err := tool.Execute(ctx, workflowParams(t, "create_workflow", "refused", tt.spec))
				require.NoError(t, err)
				assert.Equal(t, tt.want, refusedBy(t, result).Message, "the message must be the loader's")
				assert.NoFileExists(t, filepath.Join(workflowsDir, "refused.yaml"), "a refused create must write no file")
				entries, err := os.ReadDir(workflowsDir)
				require.NoError(t, err)
				require.Len(t, entries, 1, "the folder must hold the good machine and nothing else")
				assert.Equal(t, "kept.yaml", entries[0].Name(), "the folder must hold the good machine and nothing else")
			})

			t.Run("update_workflow", func(t *testing.T) {
				result, err := tool.Execute(ctx, workflowParams(t, "update_workflow", "kept", tt.spec))
				require.NoError(t, err)
				assert.Equal(t, tt.want, refusedBy(t, result).Message, "the message must be the loader's")
				after, err := os.ReadFile(keptPath)
				require.NoError(t, err)
				assert.Equal(t, string(kept), string(after), "a refused update must leave the file as it was")
			})
		})
	}

	t.Run("a machine with no defect is updated", func(t *testing.T) {
		const changedSpec = "type: state-machine\nentry_state: DO\nmax_cost_usd: 7\nstates:\n  DO: {agent: {agent_id: worker, instructions: do it}, route: {done: FIN}}\n  FIN: {terminal: true}\n"
		result, err := tool.Execute(ctx, workflowParams(t, "update_workflow", "kept", changedSpec))
		require.NoError(t, err)
		require.True(t, result.Success, "a machine with no defect must be updated: %+v", result.Error)
		after, err := os.ReadFile(keptPath)
		require.NoError(t, err)
		assert.Contains(t, string(after), "max_cost_usd: 7", "the update must be written")
	})
}

// TestAgentManagementTool_AStateMachineWithALargeIntegerIsCreated: the weaver
// gets a workflow's config as JSON, so every number in it is a float64, and
// writes it as YAML, which writes a float64 of a million or more with an
// exponent (1e+06). The strict state-machine loader refused such a file
// ("must be an integer, got the number 1e+06"); the loader before it read it.
func TestAgentManagementTool_AStateMachineWithALargeIntegerIsCreated(t *testing.T) {
	const body = `{
		"metadata": {"name": "long"},
		"spec": {
			"type": "state-machine",
			"entry_state": "DO",
			"max_transitions": 1000000,
			"states": {
				"DO": {
					"agent": {"agent_id": "worker", "instructions": "do it"},
					"hitl_gate": {"timeout_seconds": 2592000, "max_revisions": 2},
					"route": {"done": "FIN"}
				},
				"FIN": {"terminal": true}
			}
		}
	}`
	var parsed map[string]interface{}
	require.NoError(t, json.Unmarshal([]byte(body), &parsed), "the test's config must parse")

	tool := NewAgentManagementTool()
	ctx := session.WithAgentID(context.Background(), "weaver")
	t.Setenv("LOOM_DATA_DIR", t.TempDir())

	result, err := tool.Execute(ctx, map[string]interface{}{"action": "create_workflow", "name": "long", "config": parsed})
	require.NoError(t, err)
	require.True(t, result.Success, "a machine whose integers arrived as JSON numbers must be created: %+v", result.Error)

	written, err := os.ReadFile(filepath.Join(config.GetLoomSubDir("workflows"), "long.yaml"))
	require.NoError(t, err, "create_workflow must write the machine")
	var file map[string]interface{}
	require.NoError(t, yaml.Unmarshal(written, &file), "the written file must parse")
	spec, ok := file["spec"].(map[string]interface{})
	require.True(t, ok, "the written file must hold a spec")
	require.NoError(t, workflowdef.CheckStateMachineSpec(spec), "the file the weaver wrote must pass the loader's check")
}
