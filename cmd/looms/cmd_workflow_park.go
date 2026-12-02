// Copyright 2026 Teradata

package main

import (
	"fmt"
	"strings"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
)

// stateMachinePatternType is WorkflowCheckpoint.pattern_type of a state
// machine's checkpoint (StateMachineExecutor.buildCheckpoint writes it).
const stateMachinePatternType = "state_machine"

// maxPrintedGateOutput bounds the output under review that a suspension
// prints. The checkpoint holds the whole output.
const maxPrintedGateOutput = 4000

// resumeTarget is what a printed `looms workflow resume` command names.
// writeCheckpointAndPrintGate fills it from the command's flags and from what
// persistCheckpoint reports.
type resumeTarget struct {
	// workflowPath is the workflow file, as given on the command line.
	workflowPath string
	// checkpointPath is the file the checkpoint was written to.
	checkpointPath string
	// user is --user of the run. Every printed command carries it when it is
	// set: a resume that leaves it out looks for the stored copy under
	// another tenant.
	user string
	// stored says that the checkpoint is also in the storage backend, so a
	// resume by --workflow-id works.
	stored bool
}

// byFile is the start of a resume command that reads the checkpoint file.
func (t resumeTarget) byFile() string {
	return fmt.Sprintf("looms workflow resume %s %s%s", t.workflowPath, t.checkpointPath, t.userArg())
}

// userArg is " --user <user>", or nothing when the run had no --user.
func (t resumeTarget) userArg() string {
	if t.user == "" {
		return ""
	}
	return " --user " + t.user
}

// isStateMachineCheckpoint reports whether ckpt is a state machine's. Only a
// state machine parks for a reason other than a gate, and only its checkpoint
// has a state path, a suspend reason and an error.
func isStateMachineCheckpoint(ckpt *loomv1.WorkflowCheckpoint) bool {
	return ckpt.GetPatternType() == stateMachinePatternType
}

// renderSuspension is the text `looms workflow run` and `looms workflow
// resume` print for a run that stopped with a checkpoint
// (writeCheckpointAndPrintGate). A pipeline or an iterative workflow stops
// only at a stage gate (renderStageGate). A state machine also parks on a
// cost ceiling, a transition bound, a signal nothing routes, a step that could
// not run and a child that parked (renderPark).
func renderSuspension(ckpt *loomv1.WorkflowCheckpoint, target resumeTarget) string {
	if isStateMachineCheckpoint(ckpt) {
		return renderPark(ckpt, target)
	}
	return renderStageGate(ckpt, target)
}

// renderStageGate is the suspension text of a pipeline's or an iterative
// workflow's stage gate: the question, the output under review, where the
// checkpoint is and the three resume commands.
func renderStageGate(ckpt *loomv1.WorkflowCheckpoint, target resumeTarget) string {
	var b strings.Builder
	gate := ckpt.GetPendingGate()
	b.WriteString("\n" + strings.Repeat("=", 80) + "\n")
	b.WriteString("⏸  WORKFLOW SUSPENDED — HUMAN REVIEW REQUIRED\n")
	b.WriteString(strings.Repeat("=", 80) + "\n")
	fmt.Fprintf(&b, "\nStage %d (%s) asks:\n\n%s\n", gate.GetStageNumber(), gate.GetStageAgentId(), gate.GetQuestion())
	writeOutputUnderReview(&b, gate.GetStageOutput())
	fmt.Fprintf(&b, "\n💾 Checkpoint written: %s\n", target.checkpointPath)
	b.WriteString("\nResume with one of:\n")
	fmt.Fprintf(&b, "  %s --approve\n", target.byFile())
	fmt.Fprintf(&b, "  %s --revise \"<feedback>\"\n", target.byFile())
	fmt.Fprintf(&b, "  %s --reject\n", target.byFile())
	writeResumeByID(&b, ckpt, target)
	return b.String()
}

// writeOutputUnderReview writes the output a gate asks about, cut to
// maxPrintedGateOutput bytes.
func writeOutputUnderReview(b *strings.Builder, output string) {
	if len(output) > maxPrintedGateOutput {
		output = output[:maxPrintedGateOutput] + "\n... (truncated — full output is in the checkpoint)"
	}
	b.WriteString("\n--- Output under review " + strings.Repeat("-", 55) + "\n")
	b.WriteString(output + "\n")
	b.WriteString(strings.Repeat("-", 80) + "\n")
}

// writeResumeByID writes the resume by workflow ID, when the checkpoint is in
// the storage backend.
func writeResumeByID(b *strings.Builder, ckpt *loomv1.WorkflowCheckpoint, target resumeTarget) {
	if !target.stored {
		return
	}
	fmt.Fprintf(b, "\nIf %s is lost, the checkpoint is also stored under workflow ID %s:\n", target.checkpointPath, ckpt.GetWorkflowId())
	fmt.Fprintf(b, "  looms workflow resume %s --workflow-id %s%s --approve\n", target.workflowPath, ckpt.GetWorkflowId(), target.userArg())
}

// parkedAt is where and why a state machine's run parked: the path of states
// from the top run down to the run that stopped, and that run's own
// checkpoint. A run that parked because a child parked (SUSPEND_REASON_NESTED)
// holds the child's checkpoint, and a person's decision goes to that child, so
// the child's reason is the one a person answers.
type parkedAt struct {
	// path is the state each run stands at, the top run first.
	path []string
	// at is the checkpoint of the run that stopped: the innermost one.
	at *loomv1.WorkflowCheckpoint
}

// parkOf walks a state machine's checkpoint down its nested checkpoints.
func parkOf(ckpt *loomv1.WorkflowCheckpoint) parkedAt {
	p := parkedAt{at: ckpt}
	for {
		p.path = append(p.path, placeIn(p.at))
		inner := p.at.GetNestedCheckpoint()
		if p.at.GetSuspendReason() != loomv1.SuspendReason_SUSPEND_REASON_NESTED || inner == nil {
			return p
		}
		p.at = inner
	}
}

// placeIn names where one run stands: its state, for a state machine; the
// gated stage, for a child that is a pipeline or an iterative workflow.
func placeIn(ckpt *loomv1.WorkflowCheckpoint) string {
	if path := ckpt.GetStatePath(); len(path) > 0 {
		return strings.Join(path, parkPathSeparator)
	}
	if gate := ckpt.GetPendingGate(); gate != nil {
		return fmt.Sprintf("stage %d (%s)", gate.GetStageNumber(), gate.GetStageAgentId())
	}
	return "(no state recorded)"
}

// parkPathSeparator joins the states of a park's path. It is the separator
// the engine uses for the path of a step deep in children.
const parkPathSeparator = " › "

// where is the path as one line.
func (p parkedAt) where() string { return strings.Join(p.path, parkPathSeparator) }

// isGate reports whether the run that stopped waits at a person's gate. A
// child that is a pipeline has no suspend reason: it stops only at a gate.
func (p parkedAt) isGate() bool {
	if !isStateMachineCheckpoint(p.at) {
		return p.at.GetPendingGate() != nil
	}
	return p.at.GetSuspendReason() == loomv1.SuspendReason_SUSPEND_REASON_GATE
}

// parkText is what the command says about one reason a run parked: a title
// for the banner, a short name for one-line messages, the reason in words,
// and what each decision does. A decision with an empty text is not offered:
// the engine refuses it for that park (a NESTED checkpoint with no child
// checkpoint cannot be resumed).
type parkText struct {
	title   string
	short   string
	reason  string
	approve string
	revise  string
	reject  string
}

// rejectEndsTheRun is what --reject does, for every reason.
const rejectEndsTheRun = "End the run. Nothing more runs."

// text is the words for the park. The decisions are the rows of the Resume
// table in docs/reference/workflow-state-machine.md.
func (p parkedAt) text() parkText {
	if p.isGate() && !isStateMachineCheckpoint(p.at) {
		// A child that is a pipeline or an iterative workflow, at a stage gate.
		return parkText{
			title:   "HUMAN REVIEW REQUIRED",
			short:   "a gate",
			reason:  "A person's gate (hitl_gate) on this stage waits for a decision.",
			approve: "Go on to the stage after the gate.",
			revise:  "Run the gate's revise target stage again with your feedback.",
			reject:  rejectEndsTheRun,
		}
	}
	if p.isGate() {
		return parkText{
			title:   "HUMAN REVIEW REQUIRED",
			short:   "a gate",
			reason:  "A person's gate (hitl_gate) on this state waits for a decision.",
			approve: "Go on from the answer under review. The state does not run again.",
			revise:  "Run the state again, or the gate's revise_target_stage_id, with your feedback.",
			reject:  rejectEndsTheRun,
		}
	}
	at := p.at
	switch at.GetSuspendReason() {
	case loomv1.SuspendReason_SUSPEND_REASON_UNROUTABLE:
		return parkText{
			title:   "UNROUTED SIGNAL",
			short:   "an unrouted signal",
			reason:  "The state ended with a signal that its route does not name.",
			approve: "Run the state again.",
			revise:  "Run the state again with your feedback.",
			reject:  rejectEndsTheRun,
		}
	case loomv1.SuspendReason_SUSPEND_REASON_COST_CAP:
		reason := "The run spent more than its cost ceiling (max_cost_usd)."
		if ceiling := at.GetGrantedCostUsd(); ceiling > 0 {
			reason = fmt.Sprintf("The run spent $%.4f, which is more than its cost ceiling of $%.4f (max_cost_usd).", spentIn(at), ceiling)
		}
		return parkText{
			title:   "COST CEILING REACHED",
			short:   "the cost ceiling",
			reason:  reason,
			approve: "Raise the ceiling to what was spent plus one max_cost_usd, and go on from the state's answer. The state does not run again.",
			revise:  "Raise the ceiling in the same way, and run the state again with your feedback.",
			reject:  rejectEndsTheRun,
		}
	case loomv1.SuspendReason_SUSPEND_REASON_MAX_TRANSITIONS:
		reason := "The walk reached its bound on moves (max_transitions) before it entered this state."
		if bound := at.GetGrantedTransitions(); bound > 0 {
			reason = fmt.Sprintf("The walk reached its bound on moves (max_transitions: %d) before it entered this state.", bound)
		}
		return parkText{
			title:   "TRANSITION BOUND REACHED",
			short:   "the transition bound",
			reason:  reason,
			approve: "Enter the state. The counts start again from zero, so the walk has one more bound.",
			revise:  "Enter the state with your feedback. The counts start again from zero too.",
			reject:  rejectEndsTheRun,
		}
	case loomv1.SuspendReason_SUSPEND_REASON_BUBBLED:
		return parkText{
			title:   "SIGNAL FOR THE RUN ABOVE",
			short:   "a bubbled signal",
			reason:  "The state ended with an unrouted signal that its machine lists in bubble_signals. The decision belongs to whoever started the run.",
			approve: "Run the state again.",
			revise:  "Run the state again with your feedback.",
			reject:  rejectEndsTheRun,
		}
	case loomv1.SuspendReason_SUSPEND_REASON_ERROR:
		return parkText{
			title:   "A STEP COULD NOT RUN",
			short:   "a step that could not run",
			reason:  "The state could not run. Everything before it is kept.",
			approve: "Run the state again. Do this when you have dealt with the error.",
			revise:  "Run the state again with your feedback.",
			reject:  rejectEndsTheRun,
		}
	case loomv1.SuspendReason_SUSPEND_REASON_NESTED:
		// parkOf stops at a NESTED checkpoint only when it holds no child
		// checkpoint: the engine refuses to resume it (answerNested).
		return parkText{
			title:  "A CHILD RUN PARKED",
			short:  "a child run that parked",
			reason: "A child run of this state parked, and the checkpoint does not hold the child's own checkpoint. The engine cannot resume it.",
			reject: rejectEndsTheRun,
		}
	default:
		// SUSPEND_REASON_UNSPECIFIED: a checkpoint a host kept on an edge
		// marked `checkpoint: true`. The run did not park.
		return parkText{
			title:   "CHECKPOINT ON AN EDGE",
			short:   "an edge checkpoint",
			reason:  "The checkpoint was written on an edge marked `checkpoint: true`, before this state ran. The run did not park.",
			approve: "Enter the state.",
			revise:  "Enter the state with your feedback.",
			reject:  rejectEndsTheRun,
		}
	}
}

// spentIn is what the run of ckpt spent: the sum the engine compares with the
// cost ceiling (the cost of every result, children included).
func spentIn(ckpt *loomv1.WorkflowCheckpoint) float64 {
	var total float64
	for _, r := range ckpt.GetAllResults() {
		total += r.GetCost().GetCostUsd()
	}
	return total
}

// renderPark is the text for a state machine's run that parked: that it
// parked, the state path, the reason in words, the error when there is one,
// the question when a person's gate asks one, where the checkpoint is, and
// the commands that take the run up, each with what it does for that reason.
func renderPark(ckpt *loomv1.WorkflowCheckpoint, target resumeTarget) string {
	park := parkOf(ckpt)
	text := park.text()

	var b strings.Builder
	b.WriteString("\n" + strings.Repeat("=", 80) + "\n")
	b.WriteString("⏸  WORKFLOW PARKED — " + text.title + "\n")
	b.WriteString(strings.Repeat("=", 80) + "\n")
	fmt.Fprintf(&b, "\nState:  %s\n", park.where())
	if len(park.path) > 1 {
		b.WriteString("        The last state is in a child run. Your decision goes to that child.\n")
	}
	fmt.Fprintf(&b, "Reason: %s\n", text.reason)
	if msg := strings.TrimSpace(park.at.GetError()); msg != "" {
		fmt.Fprintf(&b, "Error:  %s\n", msg)
	}
	if park.isGate() {
		gate := park.at.GetPendingGate()
		fmt.Fprintf(&b, "\nThe gate asks:\n\n%s\n", gate.GetQuestion())
		writeOutputUnderReview(&b, gate.GetStageOutput())
	}
	fmt.Fprintf(&b, "\n💾 Checkpoint written: %s\n", target.checkpointPath)

	b.WriteString("\nTake the run up with one of:\n")
	if text.approve != "" {
		fmt.Fprintf(&b, "  %s --approve\n      %s\n", target.byFile(), text.approve)
	}
	if text.revise != "" {
		fmt.Fprintf(&b, "  %s --revise \"<feedback>\"\n      %s\n", target.byFile(), text.revise)
	}
	fmt.Fprintf(&b, "  %s --reject\n      %s\n", target.byFile(), text.reject)
	if text.approve != "" {
		writeResumeByID(&b, ckpt, target)
	}
	return b.String()
}

// resumeNotice is the line `looms workflow resume` prints before it applies a
// decision: what the checkpoint waits at, and the decision.
func resumeNotice(ckpt *loomv1.WorkflowCheckpoint, action loomv1.GateAction) string {
	if !isStateMachineCheckpoint(ckpt) {
		gate := ckpt.GetPendingGate()
		return fmt.Sprintf("   Pending gate: stage %d (%s), decision: %s",
			gate.GetStageNumber(), gate.GetStageAgentId(), action.String())
	}
	park := parkOf(ckpt)
	return fmt.Sprintf("   Parked at: %s (%s), decision: %s", park.where(), park.text().short, action.String())
}

// rejectedNotice is the line `looms workflow resume --reject` prints: the run
// is over, and nothing more ran.
func rejectedNotice(ckpt *loomv1.WorkflowCheckpoint) string {
	if !isStateMachineCheckpoint(ckpt) {
		return fmt.Sprintf("\n🛑 Workflow rejected at gate on stage %s. No further stages executed.",
			ckpt.GetPendingGate().GetStageAgentId())
	}
	park := parkOf(ckpt)
	return fmt.Sprintf("\n🛑 Workflow rejected at state %s, where it parked on %s. No further states run.",
		park.where(), park.text().short)
}
