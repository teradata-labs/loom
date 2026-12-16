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
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"
	"google.golang.org/protobuf/proto"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/observability"
)

// draftMachine is one agent step with a gate that takes one REVISE.
func draftMachine(id string) *loomv1.WorkflowPattern {
	p := wrap(&loomv1.StateMachinePattern{EntryState: "DRAFT", States: map[string]*loomv1.WorkflowState{
		"DRAFT": {Body: &loomv1.WorkflowState_Agent{Agent: &loomv1.AgentState{AgentId: "worker", Instructions: "draft the letter"}},
			Vocab: []string{"drafted"}, HitlGate: &loomv1.HITLGate{MaxRevisions: 1},
			Route: map[string]*loomv1.Transition{"drafted": to("DONE")}},
		"DONE": {Terminal: true},
	}})
	p.WorkflowId = id
	return p
}

// drafts is a model whose every turn is a draft with its number.
func drafts() *answers {
	return &answers{say: func(_ string, turn int, _ string) string {
		return fmt.Sprintf("draft %d\n", turn+1) + `{"signal":"drafted"}`
	}}
}

// What one REVISE above a gate's max_revisions does, as the reference says
// it (docs/reference/workflow-state-machine.md, the hitl_gate table).
//
// On a parked gate the resume is refused, and the run is as it was: the
// checkpoint is not changed, nothing runs, the same REVISE is refused again,
// and an APPROVE of the same checkpoint goes on from the answer at the gate.
// The bound stops a loop of revisions. It does not end a parked run: the
// engine does not use a checkpoint up, so a person can still approve or
// reject the answer that the last revision gave.
func TestAReviseAboveMaxRevisionsOfAParkedGateIsRefusedAndTheParkStands(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	model := drafts()
	orch := orchestratorWith(t, model)
	revise := &loomv1.GateDecision{Action: loomv1.GateAction_GATE_ACTION_REVISE, Feedback: "shorter"}

	_, err := orch.ExecutePattern(ctx, draftMachine("revise-limit"))
	var first *WorkflowSuspended
	require.ErrorAs(t, err, &first, "the run parks at the gate")

	_, err = orch.ResumeWorkflow(ctx, draftMachine("revise-limit"), first.Checkpoint, revise)
	var second *WorkflowSuspended
	require.ErrorAs(t, err, &second, "the one REVISE the gate takes runs the state again, and the run parks at the gate again")
	require.Equal(t, int32(1), second.Checkpoint.GetGateRevisionCounts()["DRAFT"], "the checkpoint counts the revision")
	require.Len(t, model.told("DRAFT"), 2, "the state ran twice")
	before, ok := proto.Clone(second.Checkpoint).(*loomv1.WorkflowCheckpoint)
	require.True(t, ok, "copy the checkpoint")

	for _, attempt := range []string{"the REVISE above the bound", "the same REVISE once more"} {
		_, err = orch.ResumeWorkflow(ctx, draftMachine("revise-limit"), second.Checkpoint, revise)
		require.Error(t, err, "%s is refused", attempt)
		assert.ErrorContains(t, err, "gate on state DRAFT exceeded max_revisions (1)", "%s: the refusal names the state and the bound", attempt)
		var parked *WorkflowSuspended
		assert.NotErrorAs(t, err, &parked, "%s: the refusal is not a new park", attempt)
		var rejected *GateRejected
		assert.NotErrorAs(t, err, &rejected, "%s: the refusal is not a rejection", attempt)
		assert.Len(t, model.told("DRAFT"), 2, "%s: nothing runs", attempt)
		assert.True(t, proto.Equal(before, second.Checkpoint), "%s: the checkpoint is not changed", attempt)
	}

	result, err := orch.ResumeWorkflow(ctx, draftMachine("revise-limit"), second.Checkpoint, approve())
	require.NoError(t, err, "the gate can still be approved")
	assert.Equal(t, "DONE", result.GetMetadata()["terminal_state"], "the run goes on from the answer at the gate")
	assert.Len(t, model.told("DRAFT"), 2, "the approval runs nothing again")
}

// With an inline handler there is no park to go back to: one REVISE above
// max_revisions ends the run with an error.
func TestAReviseAboveMaxRevisionsFromAnInlineHandlerEndsTheRun(t *testing.T) {
	t.Parallel()
	model := drafts()
	revise := &loomv1.GateDecision{Action: loomv1.GateAction_GATE_ACTION_REVISE, Feedback: "shorter"}
	handler := &scriptedHITLHandler{decisions: []*loomv1.GateDecision{revise, revise}}
	orch := NewOrchestrator(Config{PatternPolicy: PatternPolicy{Operator: true}, Logger: zaptest.NewLogger(t),
		Tracer: observability.NewNoOpTracer(), HITLHandler: handler})
	orch.RegisterAgent("worker", machineAgent(t, "worker", machineStore(t), model))

	result, err := orch.ExecutePattern(context.Background(), draftMachine("revise-limit-inline"))
	require.Error(t, err, "the run ends with an error")
	assert.Nil(t, result, "the run has no result")
	assert.ErrorContains(t, err, "gate on state DRAFT exceeded max_revisions (1)", "the error names the state and the bound")
	var parked *WorkflowSuspended
	assert.NotErrorAs(t, err, &parked, "the run did not park")
	assert.Len(t, model.told("DRAFT"), 2, "the state ran for the first answer and for the one revision")
}
