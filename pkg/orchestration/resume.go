// Copyright © 2026 Teradata Corporation - All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package orchestration

import (
	"context"
	"fmt"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"go.uber.org/zap"
)

// ResumeWorkflow continues a workflow that suspended at a HITL gate.
//
// The host supplies the SAME workflow pattern the run was started with (the
// checkpoint's config fingerprint is verified against it — a mismatch fails
// fast rather than executing an edited, unreviewed definition), the persisted
// WorkflowCheckpoint, and the human's GateDecision.
//
//   - APPROVE continues at the stage after the gate.
//   - REVISE jumps back to the gate's revise target with GateDecision.feedback
//     threaded into that stage's prompt ({{revision_feedback}}).
//   - REJECT ends the run immediately with a *GateRejected error; nothing
//     executes.
//
// A resumed run can suspend again at a later gate — callers should handle
// *WorkflowSuspended exactly as they do for ExecutePattern.
//
// A refused request (an edited definition, a corrupt checkpoint, a revision
// without feedback, ...) changes nothing: it is refused before the run's task
// board records the decision, so a valid retry finds the run still waiting.
func (o *Orchestrator) ResumeWorkflow(ctx context.Context, pattern *loomv1.WorkflowPattern, ckpt *loomv1.WorkflowCheckpoint, decision *loomv1.GateDecision) (*loomv1.WorkflowResult, error) {
	if err := o.validateResume(ctx, pattern, ckpt, decision); err != nil {
		return nil, err
	}

	// Track the resumed run on the board the suspended run created, as
	// ExecutePattern does for a fresh run. Without this the stage tasks of
	// every run that paused for review were never updated again.
	if o.taskManager != nil && ctx.Value(taskTrackingKey{}) == nil {
		tracked := NewTaskTrackedOrchestrator(o, o.taskManager, o.tracer, o.logger)
		return tracked.resume(ctx, pattern, ckpt, decision)
	}
	return o.resumeUntracked(ctx, pattern, ckpt, decision)
}

// validateResume reports whether a gate resume can be carried out, and changes
// nothing. It runs every check the executors make before a stage executes, so a
// caller that records the decision somewhere (the task board) validates first
// and leaves the waiting state as it was when the request is refused.
func (o *Orchestrator) validateResume(ctx context.Context, pattern *loomv1.WorkflowPattern, ckpt *loomv1.WorkflowCheckpoint, decision *loomv1.GateDecision) error {
	if err := validateResumeRequest(pattern, ckpt); err != nil {
		return err
	}
	if decision == nil || decision.Action == loomv1.GateAction_GATE_ACTION_UNSPECIFIED {
		return fmt.Errorf("resume: a gate decision (approve, revise, or reject) is required")
	}
	// A rejection runs nothing, so it does not depend on the definition.
	if decision.Action == loomv1.GateAction_GATE_ACTION_REJECT {
		return nil
	}

	switch p := pattern.Pattern.(type) {
	case *loomv1.WorkflowPattern_Pipeline:
		return NewPipelineExecutor(o, p.Pipeline, ckpt.WorkflowId).checkResume(ctx, ckpt, decision)
	case *loomv1.WorkflowPattern_Iterative:
		return NewIterativePipelineExecutor(o, p.Iterative, o.messageBus, ckpt.WorkflowId).checkResume(ctx, ckpt, decision)
	default:
		return fmt.Errorf("resume: pattern type %s does not support HITL gates", GetPatternType(pattern))
	}
}

// validateResumeRequest holds the checks every resume shares, whatever answer
// it carries: a pattern, and a checkpoint this build can read.
func validateResumeRequest(pattern *loomv1.WorkflowPattern, ckpt *loomv1.WorkflowCheckpoint) error {
	if pattern == nil {
		return fmt.Errorf("resume: nil workflow pattern")
	}
	if ckpt == nil {
		return fmt.Errorf("resume: nil checkpoint")
	}
	if ckpt.CheckpointVersion > CheckpointVersion {
		return fmt.Errorf("resume: checkpoint version %d is newer than supported version %d", ckpt.CheckpointVersion, CheckpointVersion)
	}
	return nil
}

// resumeUntracked runs a validated resume on the executors, without task
// tracking. Both the plain and the tracked resume end here, and it never
// re-enters the tracking wrapper, so a tracked resume that falls back (no board,
// an unreadable board) reaches the executor instead of wrapping itself again.
func (o *Orchestrator) resumeUntracked(ctx context.Context, pattern *loomv1.WorkflowPattern, ckpt *loomv1.WorkflowCheckpoint, decision *loomv1.GateDecision) (*loomv1.WorkflowResult, error) {
	if decision.Action == loomv1.GateAction_GATE_ACTION_REJECT {
		o.logger.Info("Workflow rejected at HITL gate",
			zap.String("workflow_id", ckpt.WorkflowId),
			zap.String("stage", ckpt.GetPendingGate().GetStageAgentId()))
		return nil, &GateRejected{
			StageAgentID: ckpt.GetPendingGate().GetStageAgentId(),
			Feedback:     decision.Feedback,
		}
	}

	switch p := pattern.Pattern.(type) {
	case *loomv1.WorkflowPattern_Pipeline:
		executor := NewPipelineExecutor(o, p.Pipeline, ckpt.WorkflowId)
		return executor.Resume(ctx, ckpt, decision)

	case *loomv1.WorkflowPattern_Iterative:
		executor := NewIterativePipelineExecutor(o, p.Iterative, o.messageBus, ckpt.WorkflowId)
		return executor.Resume(ctx, ckpt, decision)

	default:
		return nil, fmt.Errorf("resume: pattern type %s does not support HITL gates", GetPatternType(pattern))
	}
}
