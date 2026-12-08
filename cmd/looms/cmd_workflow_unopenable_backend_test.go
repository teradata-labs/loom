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

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/agent"
	"github.com/teradata-labs/loom/pkg/orchestration"
)

// `looms workflow run` with a storage backend that cannot be opened (a wrong
// or unwritable storage path). The factory's error return carries a nil
// *SQLiteBackend inside a non-nil interface, so a `!= nil` check on it passes
// and the first call on it panics. startOrchestrator used the factory
// directly: a pipeline crashed after the warning, where it used to warn and
// run on.
//
// A pattern that needs no execution log starts without the backend (its
// decision shadow rows are not kept, and the warning says so). A state machine
// needs the execution log, which the backend holds, and is refused with a
// message that names the storage section.
func TestStartOrchestrator_AStorageBackendThatCannotBeOpened(t *testing.T) {
	machine, err := orchestration.LoadWorkflowFromYAML(filepath.Join(sampleMachineDir, "workflows", "note-and-check.yaml"))
	require.NoError(t, err, "load the sample machine")
	pipeline := &loomv1.WorkflowPattern{Pattern: &loomv1.WorkflowPattern_Pipeline{Pipeline: &loomv1.PipelinePattern{
		InitialPrompt: "write a note",
		Stages:        []*loomv1.PipelineStage{{AgentId: "note-writer", PromptTemplate: "{{previous}}"}},
	}}}

	tests := []struct {
		name    string
		pattern *loomv1.WorkflowPattern
		wantErr string // empty: the runtime starts
	}{
		{name: "a pipeline warns and starts", pattern: pipeline},
		{name: "a state machine is refused and says why", pattern: machine, wantErr: "the storage backend is not usable"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			isolateWorkflowStorage(t)
			installSampleAgents(t)
			// A storage path under a regular file cannot be created or opened.
			notADir := filepath.Join(t.TempDir(), "file")
			require.NoError(t, os.WriteFile(notADir, nil, 0o600), "write the file that stands where a directory is needed")
			config.Storage.SQLite.Path = filepath.Join(notADir, "loom.db")

			rt, err := newWorkflowRuntime()
			require.NoError(t, err, "newWorkflowRuntime")
			t.Cleanup(rt.Close)
			rt.newLLM = func() (agent.LLMProvider, string) { return &noteLLM{}, "scripted" }

			var startErr error
			require.NotPanics(t, func() { startErr = rt.startOrchestrator(tt.pattern, false, true) },
				"a backend that cannot be opened must not reach a call as a nil pointer")
			if tt.wantErr == "" {
				require.NoError(t, startErr, "a pattern that needs no execution log starts without the storage backend")
				assert.NotNil(t, rt.orchestrator, "the orchestrator is built")
				return
			}
			require.Error(t, startErr, "a state machine cannot run without the execution log")
			assert.Contains(t, startErr.Error(), tt.wantErr, "the refusal names the cause")
			assert.Contains(t, startErr.Error(), "looms.yaml", "the refusal names where to look")
		})
	}
}
