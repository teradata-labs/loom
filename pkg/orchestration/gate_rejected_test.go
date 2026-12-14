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

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/observability"
)

// parkedMachine is a state machine's checkpoint at state, parked for reason.
func parkedMachine(state string, reason loomv1.SuspendReason) *loomv1.WorkflowCheckpoint {
	return &loomv1.WorkflowCheckpoint{
		CheckpointVersion: CheckpointVersion,
		WorkflowId:        "machine-1",
		PatternType:       "state_machine",
		StatePath:         []string{state},
		SuspendReason:     reason,
	}
}

// around is a state machine's checkpoint at state that parked because the
// child run of that state parked with inner.
func around(state string, inner *loomv1.WorkflowCheckpoint) *loomv1.WorkflowCheckpoint {
	ckpt := parkedMachine(state, loomv1.SuspendReason_SUSPEND_REASON_NESTED)
	ckpt.NestedCheckpoint = inner
	return ckpt
}

// gatedStage is a pipeline's checkpoint at the gate of the stage of the
// agent "designer".
func gatedStage() *loomv1.WorkflowCheckpoint {
	return &loomv1.WorkflowCheckpoint{
		CheckpointVersion: CheckpointVersion,
		WorkflowId:        "pipeline-1",
		PatternType:       "pipeline",
		PendingGate:       &loomv1.HITLGateRequest{StageAgentId: "designer", StageNumber: 1},
	}
}

// TestRejectSaysWhatWasRejected has one row per reason a run parks. A REJECT
// of a state machine's park that is not a gate gave "workflow rejected by
// human at gate on stage " with nothing after it: the text named a gate that
// is not there, and no state. Each row pins the text of the rejection: the
// state path and the reason of the park, and for a pipeline's gate the text
// as it was.
func TestRejectSaysWhatWasRejected(t *testing.T) {
	t.Parallel()
	gate := parkedMachine("WRITE", loomv1.SuspendReason_SUSPEND_REASON_GATE)
	gate.PendingGate = &loomv1.HITLGateRequest{StageAgentId: "writer", StatePath: "WRITE"}
	machine := wrap(&loomv1.StateMachinePattern{EntryState: "WRITE", States: map[string]*loomv1.WorkflowState{
		"WRITE": workerStep("FIN"), "FIN": {Terminal: true}}})

	tests := []struct {
		name    string
		pattern *loomv1.WorkflowPattern
		ckpt    *loomv1.WorkflowCheckpoint
		want    string
	}{
		{
			name:    "a pipeline's gate, as it was",
			pattern: gatedPipelinePattern(&loomv1.HITLGate{}),
			ckpt:    gatedStage(),
			want:    "workflow rejected by human at gate on stage designer",
		},
		{
			name:    "SUSPEND_REASON_GATE: a state machine's gate names the state",
			pattern: machine,
			ckpt:    gate,
			want:    "workflow rejected by human at gate on state WRITE",
		},
		{
			name:    "SUSPEND_REASON_UNROUTABLE",
			pattern: machine,
			ckpt:    parkedMachine("CHECK", loomv1.SuspendReason_SUSPEND_REASON_UNROUTABLE),
			want:    "workflow rejected by human at state CHECK, where it parked on an unrouted signal",
		},
		{
			name:    "SUSPEND_REASON_COST_CAP",
			pattern: machine,
			ckpt:    parkedMachine("BUILD", loomv1.SuspendReason_SUSPEND_REASON_COST_CAP),
			want:    "workflow rejected by human at state BUILD, where it parked on the cost ceiling",
		},
		{
			name:    "SUSPEND_REASON_MAX_TRANSITIONS",
			pattern: machine,
			ckpt:    parkedMachine("LOOP", loomv1.SuspendReason_SUSPEND_REASON_MAX_TRANSITIONS),
			want:    "workflow rejected by human at state LOOP, where it parked on the transition bound",
		},
		{
			name:    "SUSPEND_REASON_NESTED: a child on its cost ceiling",
			pattern: machine,
			ckpt:    around("DEV", parkedMachine("BUILD", loomv1.SuspendReason_SUSPEND_REASON_COST_CAP)),
			want:    "workflow rejected by human at state DEV › BUILD, where it parked on the cost ceiling",
		},
		{
			name:    "SUSPEND_REASON_NESTED: a child's child at a gate",
			pattern: machine,
			ckpt:    around("DEV", around("UNIT", gate)),
			want:    "workflow rejected by human at gate on state DEV › UNIT › WRITE",
		},
		{
			name:    "SUSPEND_REASON_NESTED: a child that is a pipeline, at a stage gate",
			pattern: machine,
			ckpt:    around("DEV", gatedStage()),
			want:    "workflow rejected by human at gate on state DEV › stage 1 (designer)",
		},
		{
			name:    "SUSPEND_REASON_NESTED: a checkpoint with no child checkpoint",
			pattern: machine,
			ckpt:    parkedMachine("DEV", loomv1.SuspendReason_SUSPEND_REASON_NESTED),
			want:    "workflow rejected by human at state DEV, where it parked on a child run that parked",
		},
		{
			name:    "SUSPEND_REASON_BUBBLED",
			pattern: machine,
			ckpt:    parkedMachine("ASK", loomv1.SuspendReason_SUSPEND_REASON_BUBBLED),
			want:    "workflow rejected by human at state ASK, where it parked on a bubbled signal",
		},
		{
			name:    "SUSPEND_REASON_ERROR",
			pattern: machine,
			ckpt:    parkedMachine("DEPLOY", loomv1.SuspendReason_SUSPEND_REASON_ERROR),
			want:    "workflow rejected by human at state DEPLOY, where it parked on a step that could not run",
		},
		{
			name:    "SUSPEND_REASON_TIMER",
			pattern: machine,
			ckpt:    parkedMachine("COOL_DOWN", loomv1.SuspendReason_SUSPEND_REASON_TIMER),
			want:    "workflow rejected by human at state COOL_DOWN, where it parked on a timer wait",
		},
		{
			name:    "SUSPEND_REASON_UNSPECIFIED: a checkpoint a host kept on an edge",
			pattern: machine,
			ckpt:    parkedMachine("NEXT", loomv1.SuspendReason_SUSPEND_REASON_UNSPECIFIED),
			want:    "workflow rejected by human at state NEXT, where it parked on an edge checkpoint",
		},
	}

	// Every reason of the proto has a row, so a new reason cannot be added
	// without its text.
	covered := map[string]bool{}
	for _, tt := range tests {
		covered[tt.ckpt.GetSuspendReason().String()] = true
	}
	for _, reason := range loomv1.SuspendReason_name {
		assert.True(t, covered[reason], "the table must have a row for %s", reason)
	}

	orch := NewOrchestrator(Config{Logger: zaptest.NewLogger(t), Tracer: observability.NewNoOpTracer()})
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			for _, feedback := range []string{"", "not this way"} {
				_, err := orch.ResumeWorkflow(context.Background(), tt.pattern, tt.ckpt,
					&loomv1.GateDecision{Action: loomv1.GateAction_GATE_ACTION_REJECT, Feedback: feedback})
				var rejected *GateRejected
				require.ErrorAs(t, err, &rejected, "REJECT must end the run with a *GateRejected")
				want := tt.want
				if feedback != "" {
					want += ": " + feedback
				}
				assert.Equal(t, want, err.Error(), "the rejection must say what was rejected (feedback %q)", feedback)
				assert.Equal(t, feedback, rejected.Feedback, "the feedback is kept")
				assert.Equal(t, tt.ckpt.GetPendingGate().GetStageAgentId(), rejected.StageAgentID,
					"StageAgentID stays the agent of the checkpoint's own pending gate")

				wrapped := fmt.Errorf("resume: %w", err)
				var again *GateRejected
				require.ErrorAs(t, wrapped, &again, "a wrapped rejection must still be found with errors.As")
				assert.Same(t, rejected, again, "errors.As must give the same rejection")
			}
		})
	}
}

// TestRejectionKeepsThePathAndTheReason: a rejection of a state machine's
// run carries the path and the reason of the run that stopped, which for a
// nested park is the child's; a rejection of a pipeline's gate carries
// neither.
func TestRejectionKeepsThePathAndTheReason(t *testing.T) {
	t.Parallel()
	gate := parkedMachine("WRITE", loomv1.SuspendReason_SUSPEND_REASON_GATE)
	gate.PendingGate = &loomv1.HITLGateRequest{StageAgentId: "writer"}
	tests := []struct {
		name       string
		ckpt       *loomv1.WorkflowCheckpoint
		wantPath   []string
		wantReason loomv1.SuspendReason
		wantAgent  string
		wantIsGate bool
	}{
		{"a pipeline's gate", gatedStage(), nil, loomv1.SuspendReason_SUSPEND_REASON_UNSPECIFIED, "designer", true},
		{"a state machine's gate", gate, []string{"WRITE"}, loomv1.SuspendReason_SUSPEND_REASON_GATE, "writer", true},
		{"a cost ceiling", parkedMachine("BUILD", loomv1.SuspendReason_SUSPEND_REASON_COST_CAP), []string{"BUILD"}, loomv1.SuspendReason_SUSPEND_REASON_COST_CAP, "", false},
		{"a child on its cost ceiling", around("DEV", parkedMachine("BUILD", loomv1.SuspendReason_SUSPEND_REASON_COST_CAP)),
			[]string{"DEV", "BUILD"}, loomv1.SuspendReason_SUSPEND_REASON_COST_CAP, "", false},
		{"a child at a gate", around("DEV", gate), []string{"DEV", "WRITE"}, loomv1.SuspendReason_SUSPEND_REASON_GATE, "", true},
		{"a child that is a pipeline, at a stage gate", around("DEV", gatedStage()),
			[]string{"DEV", "stage 1 (designer)"}, loomv1.SuspendReason_SUSPEND_REASON_GATE, "", true},
		{"a nested checkpoint with no child checkpoint", parkedMachine("DEV", loomv1.SuspendReason_SUSPEND_REASON_NESTED),
			[]string{"DEV"}, loomv1.SuspendReason_SUSPEND_REASON_NESTED, "", false},
		{"a state machine's checkpoint with no state", &loomv1.WorkflowCheckpoint{PatternType: "state_machine", SuspendReason: loomv1.SuspendReason_SUSPEND_REASON_ERROR},
			[]string{"(no state recorded)"}, loomv1.SuspendReason_SUSPEND_REASON_ERROR, "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			rejected := rejectionOf(tt.ckpt, "no")
			assert.Equal(t, tt.wantPath, rejected.StatePath, "the path of the run that stopped")
			assert.Equal(t, tt.wantReason, rejected.Reason, "the reason of the run that stopped")
			assert.Equal(t, tt.wantAgent, rejected.StageAgentID, "the agent of the checkpoint's own pending gate")
			assert.Equal(t, "no", rejected.Feedback, "the feedback")

			park := ParkOf(tt.ckpt)
			assert.Equal(t, tt.wantIsGate, park.IsGate(), "whether the run that stopped waits at a gate")
			if tt.wantPath != nil {
				assert.Equal(t, tt.wantPath, park.Path, "ParkOf gives the same path")
				assert.Equal(t, tt.wantReason, park.Reason(), "ParkOf gives the same reason")
			}
		})
	}
}

// TestGateRejectedWhere: the text from the fields alone. A rejection built
// with the two fields it had before the path and the reason were added reads
// as it did.
func TestGateRejectedWhere(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		rejected  *GateRejected
		wantWhere string
		wantError string
	}{
		{"the two fields of before", &GateRejected{StageAgentID: "designer"},
			"gate on stage designer", "workflow rejected by human at gate on stage designer"},
		{"the two fields of before, with feedback", &GateRejected{StageAgentID: "designer", Feedback: "no"},
			"gate on stage designer", "workflow rejected by human at gate on stage designer: no"},
		{"a state machine's gate", &GateRejected{StageAgentID: "writer", StatePath: []string{"DEV", "WRITE"}, Reason: loomv1.SuspendReason_SUSPEND_REASON_GATE},
			"gate on state DEV › WRITE", "workflow rejected by human at gate on state DEV › WRITE"},
		{"a state machine's park that is not a gate", &GateRejected{StatePath: []string{"BUILD"}, Reason: loomv1.SuspendReason_SUSPEND_REASON_ERROR, Feedback: "give up"},
			"state BUILD, where it parked on a step that could not run", "workflow rejected by human at state BUILD, where it parked on a step that could not run: give up"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.wantWhere, tt.rejected.Where(), "what was rejected")
			assert.Equal(t, tt.wantError, tt.rejected.Error(), "the error text")
		})
	}
}

// TestAStateMachinesGateRejectedInlineNamesTheState: a REJECT that a host's
// HITLHandler gives at a state's gate, with no park, names the state too.
func TestAStateMachinesGateRejectedInlineNamesTheState(t *testing.T) {
	t.Parallel()
	handler := &scriptedHITLHandler{decisions: []*loomv1.GateDecision{
		{Action: loomv1.GateAction_GATE_ACTION_REJECT, Feedback: "not good"},
	}}
	model := &answers{say: func(string, int, string) string { return "x\n" + `{"signal":"done"}` }}
	orch := NewOrchestrator(Config{PatternPolicy: PatternPolicy{Operator: true}, Logger: zaptest.NewLogger(t),
		Tracer: observability.NewNoOpTracer(), HITLHandler: handler})
	orch.RegisterAgent("worker", machineAgent(t, "worker", machineStore(t), model))

	write := workerStep("FIN")
	write.HitlGate = &loomv1.HITLGate{}
	p := wrap(&loomv1.StateMachinePattern{EntryState: "WRITE", States: map[string]*loomv1.WorkflowState{
		"WRITE": write, "FIN": {Terminal: true}}})
	p.WorkflowId = "inline-reject"

	_, err := orch.ExecutePattern(context.Background(), p)
	var rejected *GateRejected
	require.ErrorAs(t, err, &rejected, "a REJECT at the gate must end the run with a *GateRejected")
	assert.Equal(t, "workflow rejected by human at gate on state WRITE: not good", rejected.Error(), "the rejection must name the state")
	assert.Equal(t, []string{"WRITE"}, rejected.StatePath, "the path is the gated state")
	assert.Equal(t, loomv1.SuspendReason_SUSPEND_REASON_GATE, rejected.Reason, "the reason is the gate")
	assert.Equal(t, "WRITE", rejected.StageAgentID, "StageAgentID stays the gated state's name, as before")
	assert.Equal(t, "not good", rejected.Feedback, "the feedback is kept")
}
