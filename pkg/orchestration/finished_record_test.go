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
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/observability"
)

// FinishedRecord is the note a host keeps when a run has ended. It names the
// run (workflow ID, walk, tenant) and when it finished, and carries nothing
// of the run's position, results or variables.
func TestFinishedRecord(t *testing.T) {
	ckpt := &loomv1.WorkflowCheckpoint{
		CheckpointVersion: CheckpointVersion,
		WorkflowId:        "run-1",
		PatternType:       "state_machine",
		TenantUserId:      "alice",
		CreatedAtMs:       1000,
		StatePath:         []string{"WRITE"},
		SuspendReason:     loomv1.SuspendReason_SUSPEND_REASON_GATE,
		Vars:              map[string]string{walkVar: "walk-1", "draft": "v2", recordsVar: "{}"},
		AllResults:        []*loomv1.AgentResult{{AgentId: "writer"}},
		PendingGate:       &loomv1.HITLGateRequest{Question: "ok?"},
	}
	require.Equal(t, "walk-1", WalkID(ckpt), "WalkID reads the walk of a top checkpoint")
	assert.Empty(t, WalkID(&loomv1.WorkflowCheckpoint{WorkflowId: "pipeline-1"}), "a checkpoint with no walk has no walk id")
	assert.Empty(t, WalkID(nil), "a nil checkpoint has no walk id")

	record := FinishedRecord(ckpt, time.UnixMilli(5000))
	assert.Equal(t, int64(5000), record.GetRunFinishedAtMs(), "when the run finished")
	assert.Equal(t, "run-1", record.GetWorkflowId(), "the workflow ID is kept")
	assert.Equal(t, "state_machine", record.GetPatternType(), "the pattern type is kept")
	assert.Equal(t, "alice", record.GetTenantUserId(), "the tenant is kept")
	assert.Equal(t, int64(1000), record.GetCreatedAtMs(), "the creation time of the last checkpoint is kept")
	assert.Equal(t, map[string]string{walkVar: "walk-1"}, record.GetVars(), "only the walk id is kept of the variables")
	assert.Empty(t, record.GetStatePath(), "the record holds no position")
	assert.Empty(t, record.GetAllResults(), "the record holds no results")
	assert.Nil(t, record.GetPendingGate(), "the record holds no gate")

	assert.Nil(t, FinishedRecord(&loomv1.WorkflowCheckpoint{WorkflowId: "pipeline-1"}, time.UnixMilli(5000)).GetVars(),
		"a record of a run with no walk has no variables")
}

// ResumeWorkflow refuses a record that says its run finished, for every
// pattern and every decision, a rejection included, before anything runs.
func TestResumeWorkflow_RefusesAFinishedRecord(t *testing.T) {
	model := &answers{say: func(string, int, string) string { return "done\n" + `{"signal":"ok"}` }}
	orch := NewOrchestrator(Config{PatternPolicy: PatternPolicy{Operator: true}, Logger: zaptest.NewLogger(t), Tracer: observability.NewNoOpTracer()})
	orch.RegisterAgent("worker", machineAgent(t, "worker", machineStore(t), model))
	machine := oneStep("ASK")
	pipeline := &loomv1.WorkflowPattern{Pattern: &loomv1.WorkflowPattern_Pipeline{Pipeline: &loomv1.PipelinePattern{
		Stages: []*loomv1.PipelineStage{{AgentId: "worker", PromptTemplate: "do it"}},
	}}}
	tests := []struct {
		name     string
		pattern  *loomv1.WorkflowPattern
		kind     string
		decision loomv1.GateAction
	}{
		{name: "a state machine, approve", pattern: machine, kind: "state_machine", decision: loomv1.GateAction_GATE_ACTION_APPROVE},
		{name: "a state machine, revise", pattern: machine, kind: "state_machine", decision: loomv1.GateAction_GATE_ACTION_REVISE},
		{name: "a state machine, reject", pattern: machine, kind: "state_machine", decision: loomv1.GateAction_GATE_ACTION_REJECT},
		{name: "a pipeline, approve", pattern: pipeline, kind: "pipeline", decision: loomv1.GateAction_GATE_ACTION_APPROVE},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			record := FinishedRecord(&loomv1.WorkflowCheckpoint{WorkflowId: "run-1", PatternType: tt.kind,
				Vars: map[string]string{walkVar: "walk-1"}}, time.UnixMilli(5000))
			_, err := orch.ResumeWorkflow(context.Background(), tt.pattern, record,
				&loomv1.GateDecision{Action: tt.decision, Feedback: "again"})
			require.ErrorIs(t, err, ErrRunFinished, "a finished record must be refused")
			assert.ErrorContains(t, err, "run-1", "the refusal names the workflow ID")
			var rejected *GateRejected
			assert.NotErrorAs(t, err, &rejected, "a finished record is not a park that a person rejected")
			assert.Empty(t, model.told("ASK"), "no state may run")
		})
	}
}
