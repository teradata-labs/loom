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
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/teradata-labs/loom/pkg/orchestration"
)

// machineFile is a state-machine workflow file with spec as the lines after
// `type: state-machine`.
func machineFile(spec string) []byte {
	return []byte("apiVersion: loom/v1\nkind: Workflow\nmetadata:\n  name: checked\nspec:\n  type: state-machine\n" + spec)
}

// TestCheckWithoutHost: what `looms workflow validate` and a dry run do for a
// state machine after the loader: they read the workflows it names from the
// saved-workflows folder, refuse a name that reaches itself, and say in one
// line what they did not check.
func TestCheckWithoutHost(t *testing.T) {
	t.Parallel()
	const hostPart = "   Not checked, because it needs the host (`looms workflow run` checks it before any state runs): " +
		"that each agent exists and has an event log, that each tool exists and is allowed, and `dir` against workflows.dir_roots."
	delegatesTo := func(name string) string {
		return "  entry_state: RUN\n  states:\n    RUN: {delegate: {workflow: " + name + "}, route: {done: FIN}}\n    FIN: {terminal: true}\n"
	}
	const leaf = "  entry_state: FIN\n  states:\n    FIN: {terminal: true}\n"

	tests := []struct {
		name     string
		top      []byte
		saved    map[string]string
		wantLine func(dir string) string
		wantErr  string
	}{
		{
			name:     "a machine that names no child",
			top:      machineFile(leaf),
			wantLine: func(string) string { return hostPart + " The machine names no child workflow." },
		},
		{
			name:  "named children that are saved are read and checked",
			top:   machineFile(delegatesTo("a")),
			saved: map[string]string{"a": delegatesTo("b"), "b": leaf},
			wantLine: func(dir string) string {
				return hostPart + " Named child workflows read from " + dir + " and checked: a, b."
			},
		},
		{
			name: "a named child that is not saved is named as not checked",
			top:  machineFile(delegatesTo("gone")),
			wantLine: func(dir string) string {
				return hostPart + " Named child workflows not found in " + dir + ", so not checked: gone."
			},
		},
		{
			name:  "some found, some not",
			top:   machineFile(delegatesTo("a")),
			saved: map[string]string{"a": delegatesTo("gone")},
			wantLine: func(dir string) string {
				return hostPart + " Named child workflows read from " + dir + " and checked: a; not found there, so not checked: gone."
			},
		},
		{
			name:    "a name that reaches itself is refused with the chain",
			top:     machineFile(delegatesTo("a")),
			saved:   map[string]string{"a": delegatesTo("b"), "b": delegatesTo("a")},
			wantErr: "which delegates to itself through a -> b -> a",
		},
		{
			name: "a pattern that is not a state machine gets no line",
			top: []byte("apiVersion: loom/v1\nkind: Workflow\nmetadata:\n  name: p\nspec:\n  type: pipeline\n  initial_prompt: go\n" +
				"  stages:\n    - agent_id: a\n      prompt_template: x\n"),
			wantLine: func(string) string { return "" },
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			for name, spec := range tt.saved {
				require.NoError(t, os.WriteFile(filepath.Join(dir, name+".yaml"), machineFile(spec), 0o600), "write the saved workflow %s", name)
			}
			pattern, err := orchestration.LoadWorkflowFromYAMLBytes(tt.top)
			require.NoError(t, err, "the file itself has no defect")

			line, err := checkWithoutHost(context.Background(), pattern, dir)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr, "the refusal must name the chain")
				assert.ErrorIs(t, err, orchestration.ErrInvalidMachine, "a name that reaches itself is a defect of the definition")
				return
			}
			require.NoError(t, err, "nothing to refuse")
			assert.Equal(t, tt.wantLine(dir), line, "the one line that says what was not checked")
			assert.NotContains(t, line, "\n", "it is one line")
		})
	}
}
