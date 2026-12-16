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
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
)

// ParkedRunOf finds a park at any depth of wrapping and says where and why
// the run parked. An error that is not a park, and a park with no
// checkpoint, are not parked runs. NotKeptText says that the run parked,
// where, that the host did not keep the checkpoint, and how to run the
// workflow so that a park can be resumed.
func TestParkedRunOf(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		err  error
		// want is the parked run, or nil when err is not one.
		want *ParkedRun
		// text are parts of NotKeptText.
		text []string
	}{
		{
			name: "a state machine at a gate, wrapped by its host",
			err: fmt.Errorf("orchestrator execution failed: %w", &WorkflowSuspended{Checkpoint: &loomv1.WorkflowCheckpoint{
				WorkflowId: "run-1", StatePath: []string{"REVIEW"}, SuspendReason: loomv1.SuspendReason_SUSPEND_REASON_GATE,
				PendingGate: &loomv1.HITLGateRequest{StageAgentId: "reviewer"},
			}}),
			want: &ParkedRun{WorkflowID: "run-1", StatePath: []string{"REVIEW"}, Reason: loomv1.SuspendReason_SUSPEND_REASON_GATE,
				Where: "workflow suspended awaiting human decision at [REVIEW] (reviewer)"},
			text: []string{"workflow parked: workflow suspended awaiting human decision at [REVIEW] (reviewer)",
				"this host does not keep the checkpoint, so the run cannot be resumed here", NoResumeRemedy},
		},
		{
			name: "a state machine at a step that could not run",
			err: &WorkflowSuspended{Checkpoint: &loomv1.WorkflowCheckpoint{
				WorkflowId: "run-2", StatePath: []string{"PLAN"}, SuspendReason: loomv1.SuspendReason_SUSPEND_REASON_ERROR, Error: "no model",
			}},
			want: &ParkedRun{WorkflowID: "run-2", StatePath: []string{"PLAN"}, Reason: loomv1.SuspendReason_SUSPEND_REASON_ERROR,
				Where: "workflow waiting at [PLAN], which could not run: no model"},
			text: []string{"workflow parked: workflow waiting at [PLAN], which could not run: no model", "cannot be resumed here"},
		},
		{
			name: "a pipeline at a stage gate",
			err: &WorkflowSuspended{Checkpoint: &loomv1.WorkflowCheckpoint{
				WorkflowId: "run-3", PendingGate: &loomv1.HITLGateRequest{StageNumber: 2, StageAgentId: "writer"},
			}},
			want: &ParkedRun{WorkflowID: "run-3", Where: "workflow suspended awaiting human decision at stage 2 (writer)"},
			text: []string{"workflow parked: workflow suspended awaiting human decision at stage 2 (writer)", "cannot be resumed here"},
		},
		{name: "an error that is not a park", err: errors.New("state RUN failed")},
		{name: "a refusal that ended the walk", err: fmt.Errorf("state %q: %w", "CALL", ErrChildRecordMissing)},
		{name: "a park with no checkpoint", err: &WorkflowSuspended{}},
		{name: "no error"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, ok := ParkedRunOf(tc.err)
			if tc.want == nil {
				assert.False(t, ok, "not a parked run")
				assert.Equal(t, ParkedRun{}, got, "no parked run is returned")
				return
			}
			require.True(t, ok, "a parked run")
			assert.Equal(t, *tc.want, got, "where and why the run parked")
			for _, part := range tc.text {
				assert.Contains(t, got.NotKeptText(), part, "what a host without checkpoints says")
			}
		})
	}
}
