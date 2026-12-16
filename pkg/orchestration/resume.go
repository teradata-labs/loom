// Copyright © 2026 Teradata Corporation - All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package orchestration

import (
	"context"
	"fmt"
	"time"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"go.uber.org/zap"
)

// ResumeWorkflow continues a workflow that suspended at a HITL gate.
//
// The host supplies the workflow pattern, the persisted WorkflowCheckpoint,
// and the human's GateDecision. A pipeline or iterative workflow must be the
// SAME pattern the run was started with: the checkpoint's config fingerprint
// is verified against it, and a mismatch fails fast rather than executing an
// edited, unreviewed definition. A state machine is resumed on the pattern as
// it stands now — its checkpoint is a position, not a copy of the machine —
// and is refused only when it stands in a state the pattern does not have.
//
//   - APPROVE continues at the stage after the gate.
//   - REVISE jumps back to the gate's revise target with GateDecision.feedback
//     threaded into that stage's prompt ({{revision_feedback}}).
//   - REJECT ends the run immediately with a *GateRejected error; nothing
//     executes. For a state machine the error names the state path and the
//     reason of the park that was rejected.
//
// A resumed run can suspend again at a later gate — callers should handle
// *WorkflowSuspended exactly as they do for ExecutePattern.
func (o *Orchestrator) ResumeWorkflow(ctx context.Context, pattern *loomv1.WorkflowPattern, ckpt *loomv1.WorkflowCheckpoint, decision *loomv1.GateDecision) (*loomv1.WorkflowResult, error) {
	if pattern == nil {
		return nil, fmt.Errorf("resume: nil workflow pattern")
	}
	if ckpt == nil {
		return nil, fmt.Errorf("resume: nil checkpoint")
	}
	if ckpt.CheckpointVersion > CheckpointVersion {
		return nil, fmt.Errorf("resume: checkpoint version %d is newer than supported version %d", ckpt.CheckpointVersion, CheckpointVersion)
	}
	// A record that says its run finished is not a checkpoint: it holds no
	// position, and no decision applies to it, a rejection included.
	if finished := ckpt.GetRunFinishedAtMs(); finished != 0 {
		return nil, fmt.Errorf("resume: workflow %s: %w at %s; there is nothing to resume",
			ckpt.GetWorkflowId(), ErrRunFinished, time.UnixMilli(finished).UTC().Format(time.RFC3339))
	}
	if decision == nil || decision.Action == loomv1.GateAction_GATE_ACTION_UNSPECIFIED {
		return nil, fmt.Errorf("resume: a gate decision (approve, revise, or reject) is required")
	}

	if decision.Action == loomv1.GateAction_GATE_ACTION_REJECT {
		rejected := rejectionOf(ckpt, decision.Feedback)
		o.logger.Info("Workflow rejected",
			zap.String("workflow_id", ckpt.WorkflowId),
			zap.String("rejected_at", rejected.Where()),
			zap.String("stage", rejected.StageAgentID),
			zap.Strings("state_path", rejected.StatePath),
			zap.String("suspend_reason", rejected.Reason.String()))
		return nil, rejected
	}

	switch p := pattern.Pattern.(type) {
	case *loomv1.WorkflowPattern_Pipeline:
		executor := NewPipelineExecutor(o, p.Pipeline, ckpt.WorkflowId)
		return executor.Resume(ctx, ckpt, decision)

	case *loomv1.WorkflowPattern_Iterative:
		executor := NewIterativePipelineExecutor(o, p.Iterative, o.messageBus, ckpt.WorkflowId)
		return executor.Resume(ctx, ckpt, decision)

	case *loomv1.WorkflowPattern_StateMachine:
		executor := NewStateMachineExecutor(o, p.StateMachine, ckpt.WorkflowId)
		return executor.Resume(ctx, ckpt, decision)

	default:
		return nil, fmt.Errorf("resume: pattern type %s cannot suspend, so there is nothing to resume", GetPatternType(pattern))
	}
}
