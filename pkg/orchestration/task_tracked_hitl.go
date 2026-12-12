// Copyright © 2026 Teradata Corporation - All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package orchestration

import (
	"context"
	"errors"
	"fmt"

	"go.uber.org/zap"
	"google.golang.org/protobuf/proto"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/task"
	"github.com/teradata-labs/loom/pkg/taskctx"
)

// A run is a task.
//
// A tracked run is ONE task on a board — the root — and its stages are that
// task's subtasks (Task.ParentID = root). The root is where a person looks:
// its status is the run's status, and it is the only row that ever reads
// BLOCKED, while the run waits at a review for them. Stages never read BLOCKED:
// a stage waiting for an earlier one is OPEN, and the stage being reviewed
// stays IN_PROGRESS.
//
// A gated run is two (or more) calls: ExecutePattern runs up to the gate and
// returns *WorkflowSuspended; ResumeWorkflow carries on after a person decides.
// Only the first call used to be tracked. The resume went straight to the
// executors, so the run's tasks were never updated again: every run that paused
// for review left its first stage IN_PROGRESS and the rest waiting, for good.
//
// The board follows the run through the gate now:
//
//   - Suspended: stages that finished before the gate are DONE, the gated stage
//     stays IN_PROGRESS (noted as waiting for review), later stages stay OPEN,
//     and the root is BLOCKED.
//   - Approved: the root is IN_PROGRESS again, the gated stage is DONE with the
//     output the reviewer approved, and the run records the rest as
//     ExecutePattern would.
//   - Sent back for changes: the root is IN_PROGRESS while the stage reruns.
//     When the rerun stops at an earlier gate, only the stages the current
//     pass completed are recorded; a later stage that was under review stays
//     IN_PROGRESS (claimed by the run) without the review note until it reruns.
//   - Rejected: the root and every stage that did not finish are CANCELLED.
//
// A board waiting at a review is continued only by ResumeWorkflow: another
// execution under the same workflow id gets a board of its own.

// awaitingReviewNote is the note left on the root and the gated stage while a
// run waits at a review.
const awaitingReviewNote = "Waiting for your review"

// awaitingAnswerNote is the same for a run whose stage's agent asked a person
// a question (AgentQuestionRequestType) instead of reaching a review gate.
const awaitingAnswerNote = "Waiting for your answer"

// isWaitNote reports whether notes is one of the notes left while a run waits
// on a person.
func isWaitNote(notes string) bool {
	return notes == awaitingReviewNote || notes == awaitingAnswerNote
}

// waitNoteFor picks the note a suspended run carries.
func waitNoteFor(ckpt *loomv1.WorkflowCheckpoint) string {
	if IsAgentQuestionCheckpoint(ckpt) {
		return awaitingAnswerNote
	}
	return awaitingReviewNote
}

// stageParentKey carries the root task id to createStage while a board is built.
type stageParentKey struct{}

// RunTaskInfo is how a host names the task a run appears as on a board. Loom
// knows the run only by its workflow id; the host knows what a person calls it
// and how to open it (a run id, a definition id, a display name).
type RunTaskInfo struct {
	// Title replaces the default "<pattern> workflow" title. Empty keeps it.
	Title string
	// Metadata is merged into the root task's metadata. It cannot replace the
	// keys Loom itself relies on (the root marker, pattern type, board name,
	// workflow id).
	Metadata map[string]string
}

type runTaskInfoKey struct{}

// WithRunTaskInfo attaches how the run's root task should be titled and
// labelled. Read when the board is created, so pass it to ExecutePattern.
func WithRunTaskInfo(ctx context.Context, info RunTaskInfo) context.Context {
	return context.WithValue(ctx, runTaskInfoKey{}, info)
}

func runTaskInfoFrom(ctx context.Context) RunTaskInfo {
	info, _ := ctx.Value(runTaskInfoKey{}).(RunTaskInfo)
	return info
}

// rootWorkflowIDMetadataKey records the run's workflow id on the root task, so
// a reader holding the task can find the run (and a host that uses its run id
// as the workflow id can open it).
const rootWorkflowIDMetadataKey = "workflow_id"

// runTitle is the root task's title: the host's, else "<pattern> workflow".
func runTitle(ctx context.Context, patternType string) string {
	if title := runTaskInfoFrom(ctx).Title; title != "" {
		return title
	}
	return fmt.Sprintf("%s workflow", patternType)
}

// runMetadata builds the root task's metadata: the host's keys first, then
// Loom's own on top, so a host key can never shadow one Loom reads back.
func runMetadata(ctx context.Context, own map[string]string, workflowID string) map[string]string {
	md := map[string]string{}
	for k, v := range runTaskInfoFrom(ctx).Metadata {
		md[k] = v
	}
	for k, v := range own {
		md[k] = v
	}
	if workflowID != "" {
		md[rootWorkflowIDMetadataKey] = workflowID
	}
	return md
}

// createStage creates one of the run's stage rows as a subtask of the root.
func (t *TaskTrackedOrchestrator) createStage(ctx context.Context, tk *task.Task) (*task.Task, error) {
	if parent, ok := ctx.Value(stageParentKey{}).(string); ok && tk.ParentID == "" {
		tk.ParentID = parent
	}
	if tk.CreatedVia == "" {
		tk.CreatedVia = taskctx.CreatedViaWorkflow
	}
	return t.manager.CreateTask(ctx, tk)
}

// settleRun records how a run ended on its stages and its root.
//
// The root goes FIRST when the run did not succeed. Stages are subtasks, and
// the task manager closes a parent as DONE the moment its last child becomes
// terminal — so cancelling the stages first would have marked a failed or
// rejected run as completed before closeRootTask could say otherwise. On
// success the order is the old one, so the root closes only once its stages
// carry their outputs.
//
// On a bounded context detached from the caller's cancellation, as
// closeRootTask is: a run that ended because its caller cancelled must still
// settle its stages, and the request context is dead by then.
func (t *TaskTrackedOrchestrator) settleRun(
	ctx context.Context, boardID string, stageTasks []*task.Task, result *loomv1.WorkflowResult, execErr error,
) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), rootCloseDeadline)
	defer cancel()
	if execErr != nil || result == nil {
		t.closeRootTask(ctx, boardID, result, execErr)
		t.recordResults(ctx, stageTasks, result, execErr)
		return
	}
	t.recordResults(ctx, stageTasks, result, execErr)
	t.closeRootTask(ctx, boardID, result, execErr)
}

// setRootWaiting moves the run's root between waiting on a person (BLOCKED,
// noted) and working (IN_PROGRESS).
//
// waitNote is the note left while waiting (awaitingReviewNote or
// awaitingAnswerNote); either one is cleared when the run works again.
func (t *TaskTrackedOrchestrator) setRootWaiting(ctx context.Context, boardID string, waiting bool, waitNote string) {
	root := t.findRootTask(ctx, boardID)
	if root == nil || task.IsTerminal(root.Status) {
		return
	}
	want := loomv1.TaskStatus_TASK_STATUS_IN_PROGRESS
	notes := root.Notes
	if waiting {
		want = loomv1.TaskStatus_TASK_STATUS_BLOCKED
		notes = waitNote
	} else if isWaitNote(notes) {
		// The person answered: the note would outlive the wait otherwise, and
		// a finished run read "Waiting for your review".
		notes = ""
	}
	if notes != root.Notes {
		root.Notes = notes
		if _, err := t.manager.UpdateTask(ctx, root, nil); err != nil {
			t.logger.Warn("task tracking: could not update the review note on the run's task",
				zap.String("task_id", root.ID), zap.Error(err))
		}
	}
	if root.Status == want {
		return
	}
	if _, err := t.manager.TransitionTask(ctx, root.ID, want); err != nil {
		t.logger.Warn("task tracking: could not update the run's task status",
			zap.String("task_id", root.ID), zap.Bool("waiting", waiting), zap.Error(err))
	}
}

// withWorkflowID returns the pattern with a workflow id, generating one the
// same way the executors would when the caller gave none. The pattern is
// cloned rather than edited: it belongs to the caller.
func (t *TaskTrackedOrchestrator) withWorkflowID(pattern *loomv1.WorkflowPattern, patternType string) *loomv1.WorkflowPattern {
	if pattern == nil || pattern.GetWorkflowId() != "" {
		return pattern
	}
	pinned, ok := proto.Clone(pattern).(*loomv1.WorkflowPattern)
	if !ok {
		return pattern
	}
	pinned.WorkflowId = t.inner.resolveWorkflowID(patternType, pattern)
	return pinned
}

// findBoardByWorkflowID returns the board of the suspended run with this
// workflow id, or "" when there is none (a run started before boards recorded
// the id, one whose board could not be created, or one whose board's run has
// already finished).
//
// A workflow id is not one run: a scheduled workflow reuses it on every
// execution (WorkflowPattern.workflow_id), so several boards can carry it.
// ListBoards is oldest first, and taking the first match attached a resume to
// a previous execution's finished board. The checkpoint names no board or run,
// so the run's own state decides: the newest board whose root is waiting on a
// review (BLOCKED) wins, else the newest whose root has not finished. A board
// whose run is over is never resumed onto.
func (t *TaskTrackedOrchestrator) findBoardByWorkflowID(ctx context.Context, workflowID string) string {
	if workflowID == "" {
		return ""
	}
	boards, err := t.manager.ListBoards(ctx)
	if err != nil {
		t.logger.Warn("task tracking: could not list boards to resume", zap.Error(err))
		return ""
	}
	unfinished := ""
	for i := len(boards) - 1; i >= 0; i-- {
		b := boards[i]
		if b.WorkflowID != workflowID || b.Metadata["created_by"] != "task_tracked_orchestrator" {
			continue
		}
		root := t.findRootTask(ctx, b.ID)
		if root == nil || task.IsTerminal(root.Status) {
			continue
		}
		if root.Status == loomv1.TaskStatus_TASK_STATUS_BLOCKED {
			return b.ID
		}
		if unfinished == "" {
			unfinished = b.ID
		}
	}
	return unfinished
}

// gatedResult reports whether an agent result belongs to the stage the
// checkpoint is waiting on: the gate's agent, at the gate's stage when the
// result names its stage (pipeline results carry "stage"). An agent can run
// several stages, and by agent id alone an earlier stage's result read as the
// gated one — the earlier stage was then never recorded at the suspension, and
// the approval wrote the gated output into the earlier stage's row.
func gatedResult(res *loomv1.AgentResult, gate *loomv1.HITLGateRequest) bool {
	if gate == nil || res.GetAgentId() != gate.GetStageAgentId() {
		return false
	}
	if idx, ok := resultStageIndex(res); ok {
		return idx == int(gate.GetStageNumber())-1
	}
	return true
}

// gatedStageRow returns the stage row the checkpoint is waiting on, or nil.
func gatedStageRow(stageTasks []*task.Task, gate *loomv1.HITLGateRequest) *task.Task {
	if gate == nil {
		return nil
	}
	want := int(gate.GetStageNumber()) - 1
	for _, tk := range stageTasks {
		if isStageTask(tk) && stageIndexOf(tk) == want && tk.Metadata[agentIDMetadataKey] == gate.GetStageAgentId() {
			return tk
		}
	}
	return nil
}

// recordSuspension settles the board when a run stops at a review gate.
func (t *TaskTrackedOrchestrator) recordSuspension(ctx context.Context, boardID string, stageTasks []*task.Task, ckpt *loomv1.WorkflowCheckpoint) {
	if ckpt == nil {
		return
	}
	waitNote := waitNoteFor(ckpt)
	t.setRootWaiting(ctx, boardID, true, waitNote)
	if len(stageTasks) == 0 {
		return
	}
	gate := ckpt.GetPendingGate()

	// Only the stages the current pass has completed are done: the checkpoint's
	// stage snapshots. all_results is attempt history, and after a revision (or
	// an iterative restart) that rewinds to an earlier stage it still holds the
	// superseded output of every stage after the rewind target, the stage that
	// asked for the revision included. Recording those closed a stage that has
	// not re-run as DONE with stale output, and when it was the last open stage
	// the root auto-closed DONE while the run still waited for review. A gate's
	// stage has finished, and its result is held back until the review; an
	// asking stage has no result of its own (matching it by agent id alone
	// would also drop an earlier stage run by the same agent).
	question := IsAgentQuestionCheckpoint(ckpt)
	completed := len(ckpt.GetStageSnapshots())
	finished := make([]*loomv1.AgentResult, 0, len(ckpt.GetAllResults()))
	for _, res := range ckpt.GetAllResults() {
		if idx, ok := resultStageIndex(res); ok && idx >= completed {
			continue
		}
		if !question && gatedResult(res, gate) {
			continue
		}
		finished = append(finished, res)
	}
	t.recordResults(ctx, stageTasks, &loomv1.WorkflowResult{AgentResults: finished}, nil)

	// A rewind moves the review to an earlier stage: a later stage that was
	// under review at the previous suspension is not any more.
	row := gatedStageRow(stageTasks, gate)
	t.clearStaleWaitNotes(ctx, stageTasks, row)

	// The gated stage reads IN_PROGRESS: it ran, its output is waiting on the
	// reviewer, and the root already says so. Only the root reads BLOCKED.
	// Claimed here because only the stages ready at the start of a run are
	// claimed then, so a later gated stage is still OPEN. Read again first:
	// the row in stageTasks predates recordResults, and writing its note back
	// from that copy would restore whatever status it had then.
	if row != nil {
		fresh, err := t.manager.GetTask(ctx, row.ID)
		if err != nil || fresh == nil {
			t.logger.Warn("task tracking: could not re-read the stage waiting on a person",
				zap.String("task_id", row.ID), zap.Error(err))
			return
		}
		row = fresh
	}
	if row != nil && !task.IsTerminal(row.Status) {
		if row.Status == loomv1.TaskStatus_TASK_STATUS_OPEN {
			if claimed, err := t.manager.ClaimTask(ctx, row.ID, "workflow:"+ckpt.GetPatternType(), "workflow-executor"); err == nil && claimed != nil {
				row = claimed
			} else if err != nil {
				t.logger.Warn("task tracking: could not mark the gated stage in progress",
					zap.String("task_id", row.ID), zap.Error(err))
			}
		}
		row.Notes = waitNote
		if _, err := t.manager.UpdateTask(ctx, row, nil); err != nil {
			t.logger.Warn("task tracking: could not note the review on the gated stage",
				zap.String("task_id", row.ID), zap.Error(err))
		}
	}
}

// clearStaleWaitNotes removes a wait note ("Waiting for your review" or
// "Waiting for your answer") from every stage row other than keep (the stage
// now waiting on a person, or nil). Each row is read again before the
// write: the copies in stageTasks predate recordResults, and saving one back
// would restore the status it had then. The row keeps its status: a stage the
// rewind will run again stays claimed by the run, so it is not offered as
// ready work while the run waits.
func (t *TaskTrackedOrchestrator) clearStaleWaitNotes(ctx context.Context, stageTasks []*task.Task, keep *task.Task) {
	for _, tk := range stageTasks {
		if !isStageTask(tk) || !isWaitNote(tk.Notes) || (keep != nil && tk.ID == keep.ID) {
			continue
		}
		fresh, err := t.manager.GetTask(ctx, tk.ID)
		if err != nil || fresh == nil || !isWaitNote(fresh.Notes) {
			continue
		}
		fresh.Notes = ""
		if _, err := t.manager.UpdateTask(ctx, fresh, nil); err != nil {
			t.logger.Warn("task tracking: could not clear the wait note on a stage no longer waiting",
				zap.String("task_id", fresh.ID), zap.Error(err))
		}
	}
}

// ResumeWorkflow wraps the inner orchestrator's ResumeWorkflow with the same
// task tracking ExecutePattern has, on the board the suspended run created.
// With no such board the resume runs untracked, exactly as before.
//
// The request is validated before the board is touched: a refused resume (an
// edited definition, a corrupt checkpoint, a revision without feedback) leaves
// the run waiting exactly as it was, so a valid retry finds it there.
func (t *TaskTrackedOrchestrator) ResumeWorkflow(
	ctx context.Context,
	pattern *loomv1.WorkflowPattern,
	ckpt *loomv1.WorkflowCheckpoint,
	decision *loomv1.GateDecision,
) (*loomv1.WorkflowResult, error) {
	if err := t.inner.validateResume(ctx, pattern, ckpt, decision); err != nil {
		return nil, err
	}
	return t.resume(ctx, pattern, ckpt, decision)
}

// resume is ResumeWorkflow after validation. Every path, the fallbacks
// included, runs the executors through resumeUntracked, which cannot re-enter
// this wrapper.
func (t *TaskTrackedOrchestrator) resume(
	ctx context.Context,
	pattern *loomv1.WorkflowPattern,
	ckpt *loomv1.WorkflowCheckpoint,
	decision *loomv1.GateDecision,
) (*loomv1.WorkflowResult, error) {
	ctx, span := t.tracer.StartSpan(ctx, "task_tracked.resume_workflow")
	defer t.tracer.EndSpan(span)
	// As ExecutePattern does: nothing the resumed run starts is tracked again.
	ctx = context.WithValue(ctx, taskTrackingKey{}, true)

	boardID := t.findBoardByWorkflowID(ctx, ckpt.GetWorkflowId())
	if boardID == "" {
		return t.inner.resumeUntracked(ctx, pattern, ckpt, decision)
	}
	stageTasks, err := t.loadStageTasks(ctx, boardID)
	if err != nil {
		t.logger.Warn("task tracking: could not load the suspended run's tasks; resuming untracked",
			zap.String("board_id", boardID), zap.Error(err))
		return t.inner.resumeUntracked(ctx, pattern, ckpt, decision)
	}

	gate := ckpt.GetPendingGate()
	if decision.GetAction() != loomv1.GateAction_GATE_ACTION_REJECT {
		// The person answered; the run is working again.
		t.setRootWaiting(ctx, boardID, false, "")
	}
	// An answered question has no output to approve: the asking stage is about
	// to run again, so it must not be recorded as done.
	if decision.GetAction() == loomv1.GateAction_GATE_ACTION_APPROVE && !IsAgentQuestionCheckpoint(ckpt) {
		// The reviewer accepted the gated stage's output: it is done, and the
		// stage after it is the one about to run. After a revision the
		// checkpoint holds every attempt; the last one is what was approved.
		var approved *loomv1.AgentResult
		for _, res := range ckpt.GetAllResults() {
			if gatedResult(res, gate) {
				approved = res
			}
		}
		if approved != nil {
			t.recordResults(ctx, stageTasks, &loomv1.WorkflowResult{AgentResults: []*loomv1.AgentResult{approved}}, nil)
		}
	}

	if stageTasks, err = t.loadStageTasks(ctx, boardID); err == nil {
		t.markStagesInProgress(ctx, stageTasks, GetPatternType(pattern))
	}
	if root := t.findRootTask(ctx, boardID); root != nil {
		ctx = taskctx.ContextWithAttribution(ctx, taskctx.Attribution{
			TaskID:  root.ID,
			BoardID: root.BoardID,
			AgentID: root.OwnerAgentID,
		})
	}

	result, runErr := t.inner.resumeUntracked(ctx, pattern, ckpt, decision)

	// Settle against fresh rows: the steps above changed statuses.
	if fresh, err := t.loadStageTasks(ctx, boardID); err == nil {
		stageTasks = fresh
	}

	var suspended *WorkflowSuspended
	if errors.As(runErr, &suspended) {
		t.recordSuspension(ctx, boardID, stageTasks, suspended.Checkpoint)
		return result, runErr
	}

	var rejected *GateRejected
	if errors.As(runErr, &rejected) {
		// Root first: cancelling the last open stage would otherwise auto-close
		// the root as DONE (see settleRun). On a context detached from the
		// caller's cancellation, as settleRun's is: a caller that hangs up once
		// the rejection is decided must not leave the stages open.
		settleCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), rootCloseDeadline)
		defer cancel()
		t.closeRootTask(settleCtx, boardID, nil, runErr)
		t.cancelUnfinishedStages(settleCtx, stageTasks, rejectionReason(rejected))
		return result, runErr
	}

	t.settleRun(ctx, boardID, stageTasks, result, runErr)
	return result, runErr
}

// loadStageTasks lists a board's stage rows, root excluded.
func (t *TaskTrackedOrchestrator) loadStageTasks(ctx context.Context, boardID string) ([]*task.Task, error) {
	all, err := t.listAllBoardTasks(ctx, boardID)
	if err != nil {
		return nil, err
	}
	return excludeWorkflowRootTask(all), nil
}

// cancelUnfinishedStages cancels every stage that will now never run. After a
// rejection nothing executes, so an OPEN or BLOCKED stage would otherwise read
// as pending work forever.
func (t *TaskTrackedOrchestrator) cancelUnfinishedStages(ctx context.Context, stageTasks []*task.Task, reason string) {
	for _, tk := range stageTasks {
		if !isStageTask(tk) || task.IsTerminal(tk.Status) {
			continue
		}
		if _, err := t.manager.CancelTask(ctx, tk.ID, reason); err != nil {
			t.logger.Warn("task tracking: could not cancel a stage after rejection",
				zap.String("task_id", tk.ID), zap.Error(err))
		}
	}
}

func rejectionReason(r *GateRejected) string {
	if r.Feedback == "" {
		return "rejected at review"
	}
	return fmt.Sprintf("rejected at review: %s", r.Feedback)
}
