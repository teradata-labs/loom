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
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/orchestration"
)

// TestWriteCheckpointAndPrintGate_PipelineGateTextIsUnchanged pins, to the
// character, what `looms workflow run` prints for a pipeline (or iterative)
// run that suspends at a stage gate. The text is the one the command printed
// before a state machine's parks got a text of their own.
func TestWriteCheckpointAndPrintGate_PipelineGateTextIsUnchanged(t *testing.T) {
	origSuspend := workflowSuspendTo
	t.Cleanup(func() { workflowSuspendTo = origSuspend })
	isolateWorkflowStorage(t)
	workflowUser = "alice"
	path := filepath.Join(t.TempDir(), "wf.checkpoint.pb")
	workflowSuspendTo = path
	rt := &workflowRuntime{logger: zap.NewNop()}

	ckpt := &loomv1.WorkflowCheckpoint{
		CheckpointVersion: 1,
		WorkflowId:        "pipeline-3f2b9c1e",
		PatternType:       "pipeline",
		PendingGate: &loomv1.HITLGateRequest{
			StageAgentId: "designer",
			StageNumber:  1,
			Question:     "Review:\nCREATE TABLE t (a INT);",
			StageOutput:  "CREATE TABLE t (a INT);",
		},
	}

	var persistErr error
	out := captureStdout(t, func() { persistErr = writeCheckpointAndPrintGate(rt, "wf.yaml", ckpt) })
	require.NoError(t, persistErr, "the checkpoint is written")

	rule, dash := strings.Repeat("=", 80), strings.Repeat("-", 80)
	want := "\n" + rule + "\n" +
		"⏸  WORKFLOW SUSPENDED — HUMAN REVIEW REQUIRED\n" +
		rule + "\n" +
		"\nStage 1 (designer) asks:\n\nReview:\nCREATE TABLE t (a INT);\n" +
		"\n--- Output under review " + strings.Repeat("-", 55) + "\n" +
		"CREATE TABLE t (a INT);\n" +
		dash + "\n" +
		"\n💾 Checkpoint written: " + path + "\n" +
		"\nResume with one of:\n" +
		"  looms workflow resume wf.yaml " + path + " --user alice --approve\n" +
		"  looms workflow resume wf.yaml " + path + " --user alice --revise \"<feedback>\"\n" +
		"  looms workflow resume wf.yaml " + path + " --user alice --reject\n"
	require.NotEmpty(t, out, "the command must print the suspension")
	assert.Equal(t, want, out, "a pipeline's gate must print as it did before")
}

// machineCheckpoint is a state machine's checkpoint at state, parked for
// reason.
func machineCheckpoint(state string, reason loomv1.SuspendReason) *loomv1.WorkflowCheckpoint {
	return &loomv1.WorkflowCheckpoint{
		CheckpointVersion: 1,
		WorkflowId:        "machine-1",
		PatternType:       stateMachinePatternType,
		StatePath:         []string{state},
		SuspendReason:     reason,
	}
}

// TestRenderPark_SaysWhyAStateMachineParked has one row per suspend reason.
// `looms workflow run` printed every park as a gate: "Stage 0 () asks:" with
// an empty question, and neither the reason nor the error. Each row pins the
// lines the command prints for that reason, and that it does not print a
// gate's question for a park that is not a gate.
func TestRenderPark_SaysWhyAStateMachineParked(t *testing.T) {
	t.Parallel()
	const (
		file    = "looms workflow resume wf.yaml wf.checkpoint.pb --user alice"
		approve = "  " + file + " --approve"
		revise  = "  " + file + ` --revise "<feedback>"`
		reject  = "  " + file + " --reject"
		byID    = "  looms workflow resume wf.yaml --workflow-id machine-1 --user alice --approve"
	)
	target := resumeTarget{workflowPath: "wf.yaml", checkpointPath: "wf.checkpoint.pb", user: "alice", stored: true}

	gate := machineCheckpoint("WRITE", loomv1.SuspendReason_SUSPEND_REASON_GATE)
	gate.PendingGate = &loomv1.HITLGateRequest{StageAgentId: "note-writer", StageNumber: 3, StatePath: "WRITE",
		Question: "Approve this note?", StageOutput: "A note."}

	costCap := machineCheckpoint("BUILD", loomv1.SuspendReason_SUSPEND_REASON_COST_CAP)
	costCap.GrantedCostUsd = 1
	costCap.AllResults = []*loomv1.AgentResult{
		{Cost: &loomv1.AgentExecutionCost{CostUsd: 0.75}},
		{Cost: &loomv1.AgentExecutionCost{CostUsd: 0.5}},
		{}, // a result with no cost
	}

	bound := machineCheckpoint("CHECK", loomv1.SuspendReason_SUSPEND_REASON_MAX_TRANSITIONS)
	bound.GrantedTransitions = 3

	stepError := machineCheckpoint("DEPLOY", loomv1.SuspendReason_SUSPEND_REASON_ERROR)
	stepError.Error = "tool shell_execute failed: exit status 2"

	nestedError := machineCheckpoint("DEV", loomv1.SuspendReason_SUSPEND_REASON_NESTED)
	nestedError.NestedCheckpoint = machineCheckpoint("PROVE", loomv1.SuspendReason_SUSPEND_REASON_ERROR)
	nestedError.NestedCheckpoint.Error = "model unreachable"

	bubbled := machineCheckpoint("DEV", loomv1.SuspendReason_SUSPEND_REASON_NESTED)
	bubbled.NestedCheckpoint = machineCheckpoint("PLAN", loomv1.SuspendReason_SUSPEND_REASON_BUBBLED)

	deepGate := machineCheckpoint("SHIP", loomv1.SuspendReason_SUSPEND_REASON_NESTED)
	deepGate.NestedCheckpoint = machineCheckpoint("DEV", loomv1.SuspendReason_SUSPEND_REASON_NESTED)
	deepGate.NestedCheckpoint.NestedCheckpoint = machineCheckpoint("REVIEW", loomv1.SuspendReason_SUSPEND_REASON_GATE)
	deepGate.NestedCheckpoint.NestedCheckpoint.PendingGate = &loomv1.HITLGateRequest{Question: "Ship it?", StageOutput: "diff"}

	pipelineChild := machineCheckpoint("DESIGN", loomv1.SuspendReason_SUSPEND_REASON_NESTED)
	pipelineChild.NestedCheckpoint = &loomv1.WorkflowCheckpoint{PatternType: "pipeline",
		PendingGate: &loomv1.HITLGateRequest{StageAgentId: "designer", StageNumber: 2, Question: "Good?", StageOutput: "ddl"}}

	tests := []struct {
		name string
		ckpt *loomv1.WorkflowCheckpoint
		// want are whole lines of the output, in this order.
		want []string
		// absent are texts the output must not contain.
		absent []string
	}{
		{
			name: "GATE prints the question, the output and the three decisions",
			ckpt: gate,
			want: []string{
				"⏸  WORKFLOW PARKED — HUMAN REVIEW REQUIRED",
				"State:  WRITE",
				"Reason: A person's gate (hitl_gate) on this state waits for a decision.",
				"The gate asks:",
				"Approve this note?",
				"A note.",
				"💾 Checkpoint written: wf.checkpoint.pb",
				"Take the run up with one of:",
				approve,
				"      Go on from the answer under review. The state does not run again.",
				revise,
				"      Run the state again, or the gate's revise_target_stage_id, with your feedback.",
				reject,
				"      End the run. Nothing more runs.",
				byID,
			},
			absent: []string{"Stage 3", "Error:"},
		},
		{
			name: "UNROUTABLE",
			ckpt: machineCheckpoint("TRIAGE", loomv1.SuspendReason_SUSPEND_REASON_UNROUTABLE),
			want: []string{
				"⏸  WORKFLOW PARKED — UNROUTED SIGNAL",
				"State:  TRIAGE",
				"Reason: The state ended with a signal that its route does not name.",
				"💾 Checkpoint written: wf.checkpoint.pb",
				approve,
				"      Run the state again.",
				revise,
				"      Run the state again with your feedback.",
				reject,
				byID,
			},
			absent: []string{"asks:", "Output under review", "Error:"},
		},
		{
			name: "COST_CAP says what was spent and the ceiling, and that both decisions raise it",
			ckpt: costCap,
			want: []string{
				"⏸  WORKFLOW PARKED — COST CEILING REACHED",
				"State:  BUILD",
				"Reason: The run spent $1.2500, which is more than its cost ceiling of $1.0000 (max_cost_usd).",
				approve,
				"      Raise the ceiling to what was spent plus one max_cost_usd, and go on from the state's answer. The state does not run again.",
				revise,
				"      Raise the ceiling in the same way, and run the state again with your feedback.",
				reject,
				byID,
			},
			absent: []string{"asks:", "Output under review"},
		},
		{
			name: "MAX_TRANSITIONS names the bound",
			ckpt: bound,
			want: []string{
				"⏸  WORKFLOW PARKED — TRANSITION BOUND REACHED",
				"State:  CHECK",
				"Reason: The walk reached its bound on moves (max_transitions: 3) before it entered this state.",
				approve,
				"      Enter the state. The counts start again from zero, so the walk has one more bound.",
				revise,
				"      Enter the state with your feedback. The counts start again from zero too.",
				reject,
			},
			absent: []string{"asks:", "Output under review"},
		},
		{
			name: "ERROR prints the error text",
			ckpt: stepError,
			want: []string{
				"⏸  WORKFLOW PARKED — A STEP COULD NOT RUN",
				"State:  DEPLOY",
				"Reason: The state could not run. Everything before it is kept.",
				"Error:  tool shell_execute failed: exit status 2",
				approve,
				"      Run the state again. Do this when you have dealt with the error.",
				revise,
				reject,
			},
			absent: []string{"asks:", "Output under review"},
		},
		{
			name: "NESTED names the path to the child and the child's own reason and error",
			ckpt: nestedError,
			want: []string{
				"⏸  WORKFLOW PARKED — A STEP COULD NOT RUN",
				"State:  DEV › PROVE",
				"        The last state is in a child run. Your decision goes to that child.",
				"Reason: The state could not run. Everything before it is kept.",
				"Error:  model unreachable",
				approve,
				revise,
				reject,
			},
			absent: []string{"asks:", "A CHILD RUN PARKED"},
		},
		{
			name: "BUBBLED, which only a child run parks on",
			ckpt: bubbled,
			want: []string{
				"⏸  WORKFLOW PARKED — SIGNAL FOR THE RUN ABOVE",
				"State:  DEV › PLAN",
				"Reason: The state ended with an unrouted signal that its machine lists in bubble_signals. The decision belongs to whoever started the run.",
				approve,
				revise,
				reject,
			},
			absent: []string{"asks:"},
		},
		{
			name: "a gate two children down prints that child's question",
			ckpt: deepGate,
			want: []string{
				"⏸  WORKFLOW PARKED — HUMAN REVIEW REQUIRED",
				"State:  SHIP › DEV › REVIEW",
				"The gate asks:",
				"Ship it?",
				"diff",
				approve,
				revise,
				reject,
			},
		},
		{
			name: "a child that is a pipeline, at a stage gate",
			ckpt: pipelineChild,
			want: []string{
				"⏸  WORKFLOW PARKED — HUMAN REVIEW REQUIRED",
				"State:  DESIGN › stage 2 (designer)",
				"Reason: A person's gate (hitl_gate) on this stage waits for a decision.",
				"The gate asks:",
				"Good?",
				approve,
				"      Go on to the stage after the gate.",
				revise,
				"      Run the gate's revise target stage again with your feedback.",
				reject,
			},
		},
		{
			name: "NESTED with no child checkpoint cannot be resumed, and says so",
			ckpt: machineCheckpoint("DEV", loomv1.SuspendReason_SUSPEND_REASON_NESTED),
			want: []string{
				"⏸  WORKFLOW PARKED — A CHILD RUN PARKED",
				"State:  DEV",
				"Reason: A child run of this state parked, and the checkpoint does not hold the child's own checkpoint. The engine cannot resume it.",
				reject,
			},
			absent: []string{"--approve", "--revise", "asks:"},
		},
		{
			// The whole text of a wait, at the top and in a child, is pinned
			// by TestRenderPark_AWaitSaysUntilWhenAndHowToTakeTheRunUp.
			name: "TIMER says until when the run waits, and offers no revision",
			ckpt: timerCheckpoint("COOL_DOWN", time.Date(2027, 1, 31, 9, 0, 0, 0, time.UTC)),
			want: []string{
				"⏸  WORKFLOW PARKED — WAITING FOR A TIME",
				"State:  COOL_DOWN",
				"Reason: A wait state (wait) waits until 2027-01-31T09:00:00Z. The run may go on then. No command of looms takes it up by itself.",
				"  " + file,
				approve,
				"      Go on now, also before the time. The wait state does not run again.",
				reject,
				"  looms workflow resume wf.yaml --workflow-id machine-1 --user alice",
			},
			absent: []string{"--revise", "asks:"},
		},
		{
			name: "UNSPECIFIED is a checkpoint a host kept on an edge",
			ckpt: machineCheckpoint("NEXT", loomv1.SuspendReason_SUSPEND_REASON_UNSPECIFIED),
			want: []string{
				"⏸  WORKFLOW PARKED — CHECKPOINT ON AN EDGE",
				"State:  NEXT",
				"Reason: The checkpoint was written on an edge marked `checkpoint: true`, before this state ran. The run did not park.",
				approve,
				"      Enter the state.",
				revise,
				"      Enter the state with your feedback.",
				reject,
			},
			absent: []string{"asks:"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			out := renderSuspension(tt.ckpt, target)

			lines := strings.Split(out, "\n")
			from := 0
			for _, want := range tt.want {
				found := -1
				for i := from; i < len(lines); i++ {
					if lines[i] == want {
						found = i
						break
					}
				}
				require.NotEqual(t, -1, found, "the output must have the line %q after line %d:\n%s", want, from, out)
				from = found + 1
			}
			for _, absent := range tt.absent {
				assert.NotContains(t, out, absent, "the output must not contain %q", absent)
			}
			assert.NotContains(t, out, "Stage 0 () asks:", "a state machine's park must not print as an empty stage gate")
			assert.NotContains(t, out, "WORKFLOW SUSPENDED", "a state machine's park has its own banner")
		})
	}
}

// TestRenderPark_OffersResumeByIDOnlyWhenStored: the resume by workflow ID is
// printed only when the checkpoint is in the storage backend, and no command
// names --user when the run had none.
func TestRenderPark_OffersResumeByIDOnlyWhenStored(t *testing.T) {
	t.Parallel()
	ckpt := machineCheckpoint("TRIAGE", loomv1.SuspendReason_SUSPEND_REASON_UNROUTABLE)

	out := renderSuspension(ckpt, resumeTarget{workflowPath: "wf.yaml", checkpointPath: "wf.checkpoint.pb"})

	assert.NotContains(t, out, "--workflow-id", "a checkpoint that is not stored cannot be resumed by ID")
	assert.NotContains(t, out, "--user", "a run with no --user prints none")
	assert.Contains(t, out, "  looms workflow resume wf.yaml wf.checkpoint.pb --approve\n", "the file resume must be printed")
}

// TestRenderPark_CutsALongGateOutput: the output under review is cut at 4000
// bytes, as a pipeline's is.
func TestRenderPark_CutsALongGateOutput(t *testing.T) {
	t.Parallel()
	ckpt := machineCheckpoint("WRITE", loomv1.SuspendReason_SUSPEND_REASON_GATE)
	ckpt.PendingGate = &loomv1.HITLGateRequest{Question: "ok?", StageOutput: strings.Repeat("x", maxPrintedGateOutput+10)}

	out := renderSuspension(ckpt, resumeTarget{workflowPath: "wf.yaml", checkpointPath: "c.pb"})

	assert.Contains(t, out, strings.Repeat("x", maxPrintedGateOutput)+"\n... (truncated — full output is in the checkpoint)\n", "the output is cut and says so")
	assert.NotContains(t, out, strings.Repeat("x", maxPrintedGateOutput+1), "no more than the bound is printed")
}

// TestResumeNotices: what `looms workflow resume` prints before it applies a
// decision, and for --reject. A state machine's park that is not a gate
// printed "Pending gate: stage 0 ()" and "rejected at gate on stage .".
func TestResumeNotices(t *testing.T) {
	t.Parallel()
	nested := machineCheckpoint("DEV", loomv1.SuspendReason_SUSPEND_REASON_NESTED)
	nested.NestedCheckpoint = machineCheckpoint("BUILD", loomv1.SuspendReason_SUSPEND_REASON_COST_CAP)

	// A child pipeline's checkpoint has no suspend reason: it parks only at a
	// stage gate. Park.Reason says "a gate" for it; the checkpoint's own
	// reason is UNSPECIFIED, which names an edge checkpoint.
	pipelineChild := machineCheckpoint("DESIGN", loomv1.SuspendReason_SUSPEND_REASON_NESTED)
	pipelineChild.NestedCheckpoint = &loomv1.WorkflowCheckpoint{PatternType: "pipeline",
		PendingGate: &loomv1.HITLGateRequest{StageAgentId: "designer", StageNumber: 2, Question: "Good?"}}

	tests := []struct {
		name         string
		ckpt         *loomv1.WorkflowCheckpoint
		action       loomv1.GateAction
		wantNotice   string
		wantRejected string
	}{
		{
			name:         "a state machine's child pipeline at a stage gate",
			ckpt:         pipelineChild,
			action:       loomv1.GateAction_GATE_ACTION_REJECT,
			wantNotice:   "   Parked at: DESIGN › stage 2 (designer) (a gate), decision: GATE_ACTION_REJECT",
			wantRejected: "\n🛑 Workflow rejected at gate on state DESIGN › stage 2 (designer). No further states run.",
		},
		{
			name:         "a pipeline's gate prints as before",
			ckpt:         gatedCheckpoint("pipeline-1"),
			action:       loomv1.GateAction_GATE_ACTION_APPROVE,
			wantNotice:   "   Pending gate: stage 1 (designer), decision: GATE_ACTION_APPROVE",
			wantRejected: "\n🛑 Workflow rejected at gate on stage designer. No further stages executed.",
		},
		{
			name:         "a state machine's step that could not run",
			ckpt:         machineCheckpoint("DEPLOY", loomv1.SuspendReason_SUSPEND_REASON_ERROR),
			action:       loomv1.GateAction_GATE_ACTION_REVISE,
			wantNotice:   "   Parked at: DEPLOY (a step that could not run), decision: GATE_ACTION_REVISE",
			wantRejected: "\n🛑 Workflow rejected at state DEPLOY, where it parked on a step that could not run. No further states run.",
		},
		{
			name:         "a state machine's child on its cost ceiling",
			ckpt:         nested,
			action:       loomv1.GateAction_GATE_ACTION_REJECT,
			wantNotice:   "   Parked at: DEV › BUILD (the cost ceiling), decision: GATE_ACTION_REJECT",
			wantRejected: "\n🛑 Workflow rejected at state DEV › BUILD, where it parked on the cost ceiling. No further states run.",
		},
		{
			name:         "a state machine's gate",
			ckpt:         machineCheckpoint("WRITE", loomv1.SuspendReason_SUSPEND_REASON_GATE),
			action:       loomv1.GateAction_GATE_ACTION_APPROVE,
			wantNotice:   "   Parked at: WRITE (a gate), decision: GATE_ACTION_APPROVE",
			wantRejected: "\n🛑 Workflow rejected at gate on state WRITE. No further states run.",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.wantNotice, resumeNotice(tt.ckpt, tt.action), "the line before the decision is applied")
			assert.Equal(t, tt.wantRejected, rejectedNotice(tt.ckpt), "the line for --reject")
		})
	}
}

// TestHandleWorkflowOutcome_SaysWhatWasRejected: the line `looms workflow
// run` and `looms workflow resume` print for a rejection that the engine
// returns (orchestration.GateRejected). A pipeline's gate prints as before.
// A state machine's rejection printed "rejected at gate on stage <state>."
// for a gate and "rejected at gate on stage ." for a park that is not a gate;
// it now names the state path and the reason.
func TestHandleWorkflowOutcome_SaysWhatWasRejected(t *testing.T) {
	tests := []struct {
		name     string
		rejected *orchestration.GateRejected
		want     string
	}{
		{
			name:     "a pipeline's gate prints as before",
			rejected: &orchestration.GateRejected{StageAgentID: "designer"},
			want:     "\n🛑 Workflow rejected at gate on stage designer.\n",
		},
		{
			name:     "a pipeline's gate with feedback prints as before",
			rejected: &orchestration.GateRejected{StageAgentID: "designer", Feedback: "use MULTISET"},
			want:     "\n🛑 Workflow rejected at gate on stage designer.\n   Feedback: use MULTISET\n",
		},
		{
			name: "a state machine's gate",
			rejected: &orchestration.GateRejected{StageAgentID: "WRITE", StatePath: []string{"WRITE"},
				Reason: loomv1.SuspendReason_SUSPEND_REASON_GATE},
			want: "\n🛑 Workflow rejected at gate on state WRITE.\n",
		},
		{
			name: "a state machine's child on its cost ceiling",
			rejected: &orchestration.GateRejected{StatePath: []string{"DEV", "BUILD"},
				Reason: loomv1.SuspendReason_SUSPEND_REASON_COST_CAP, Feedback: "too dear"},
			want: "\n🛑 Workflow rejected at state DEV › BUILD, where it parked on the cost ceiling.\n   Feedback: too dear\n",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var outcome error
			out := captureStdout(t, func() {
				outcome = handleWorkflowOutcome(nil, "wf.yaml", nil, fmt.Errorf("resume: %w", tt.rejected), 0)
			})
			assert.NoError(t, outcome, "a rejection is not a failure of the command")
			assert.Equal(t, tt.want, out, "the line for a rejection")
		})
	}
}

// TestParkShortNamesAreTheEngines: the short name of a park's reason in the
// one-line messages of this command is the engine's
// (orchestration.ParkReasonName), so the command and the engine's rejection
// error name a reason with the same words.
func TestParkShortNamesAreTheEngines(t *testing.T) {
	t.Parallel()
	for value, name := range loomv1.SuspendReason_name {
		reason := loomv1.SuspendReason(value)
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			park := orchestration.ParkOf(machineCheckpoint("S", reason))
			assert.Equal(t, orchestration.ParkReasonName(reason), parkTextOf(park).short, "the short name of %s", name)
			assert.NotEmpty(t, parkTextOf(park).short, "every reason has a short name")
		})
	}
}
