// Copyright © 2026 Teradata Corporation - All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package orchestration

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	_ "github.com/teradata-labs/loom/internal/sqlitedriver"
	"github.com/teradata-labs/loom/pkg/observability"
	"github.com/teradata-labs/loom/pkg/storage/sqlite"
	"github.com/teradata-labs/loom/pkg/task"
	"github.com/teradata-labs/loom/pkg/taskctx"
)

// newGatedTrackedRig is newGateTestOrchestrator (analyst → designer[gate] →
// executor) with a task manager, so runs are tracked on a board.
func newGatedTrackedRig(t *testing.T) (*Orchestrator, *task.Manager) {
	t.Helper()
	db, err := sql.Open("sqlite3", filepath.Join(t.TempDir(), "tasks.db")+"?_fk=1&_journal_mode=WAL")
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	mig, err := sqlite.NewMigrator(db, observability.NewNoOpTracer())
	require.NoError(t, err)
	require.NoError(t, mig.MigrateUp(context.Background()))
	mgr := task.NewManager(sqlite.NewTaskStore(db, observability.NewNoOpTracer()), nil, observability.NewNoOpTracer(), zaptest.NewLogger(t))

	orch := NewOrchestrator(Config{
		Logger:      zaptest.NewLogger(t),
		Tracer:      observability.NewNoOpTracer(),
		TaskManager: mgr,
	})
	orch.RegisterAgent("analyst", createMockAgent(t, "analyst", newRecordingLLMProvider("requirements: orders table")))
	orch.RegisterAgent("designer", createMockAgent(t, "designer", newRecordingLLMProvider("CREATE TABLE orders (...)", "CREATE MULTISET TABLE orders (...)")))
	orch.RegisterAgent("executor", createMockAgent(t, "executor", newRecordingLLMProvider("Table created successfully")))
	return orch, mgr
}

// boardRows returns the single board's stage rows keyed by agent id, and its root.
func boardRows(t *testing.T, mgr *task.Manager) (map[string]*task.Task, *task.Task) {
	t.Helper()
	ctx := context.Background()
	boards, err := mgr.ListBoards(ctx)
	require.NoError(t, err)
	require.Len(t, boards, 1, "the resumed run must stay on the board the first segment created")
	rows, _, err := mgr.ListTasks(ctx, task.ListTasksOpts{BoardID: boards[0].ID, Limit: 100})
	require.NoError(t, err)
	stages := map[string]*task.Task{}
	var root *task.Task
	for _, tk := range rows {
		if isWorkflowRootTask(tk) {
			root = tk
			continue
		}
		stages[tk.Metadata[agentIDMetadataKey]] = tk
	}
	require.Len(t, stages, 3)
	require.NotNil(t, root)
	return stages, root
}

func suspendGated(t *testing.T, orch *Orchestrator, pattern *loomv1.WorkflowPattern) *WorkflowSuspended {
	t.Helper()
	_, err := orch.ExecutePattern(context.Background(), pattern)
	var suspended *WorkflowSuspended
	require.ErrorAs(t, err, &suspended)
	return suspended
}

// At the review, the board says what is actually happening: the run's task is
// waiting on a person (the ONE blocked row), the stage before the gate is done,
// the stage under review keeps working, and the stage after it has simply not
// started. It used to read run IN_PROGRESS and stages IN_PROGRESS, BLOCKED,
// BLOCKED — forever, since nothing updated them after the review.
func TestTrackedGate_SuspendedBoardShowsDoneWaitingAndNotStarted(t *testing.T) {
	orch, mgr := newGatedTrackedRig(t)
	suspended := suspendGated(t, orch, gatedPipelinePattern(&loomv1.HITLGate{}))

	stages, root := boardRows(t, mgr)
	require.Equal(t, loomv1.TaskStatus_TASK_STATUS_BLOCKED, root.Status, "the run waits on the reviewer")
	require.Equal(t, awaitingReviewNote, root.Notes)
	require.Equal(t, loomv1.TaskStatus_TASK_STATUS_DONE, stages["analyst"].Status)
	require.Contains(t, stages["analyst"].Notes, "requirements: orders table")
	require.Equal(t, loomv1.TaskStatus_TASK_STATUS_IN_PROGRESS, stages["designer"].Status, "only the run's task reads blocked")
	require.Equal(t, awaitingReviewNote, stages["designer"].Notes)
	require.Equal(t, loomv1.TaskStatus_TASK_STATUS_OPEN, stages["executor"].Status, "a stage that has not started is not blocked")

	boards, err := mgr.ListBoards(context.Background())
	require.NoError(t, err)
	require.Equal(t, suspended.Checkpoint.GetWorkflowId(), boards[0].WorkflowID,
		"the board must record the id the checkpoint carries, or the resume cannot find it")
}

func TestTrackedGate_ApproveSettlesEveryStage(t *testing.T) {
	orch, mgr := newGatedTrackedRig(t)
	pattern := gatedPipelinePattern(&loomv1.HITLGate{})
	suspended := suspendGated(t, orch, pattern)

	_, err := orch.ResumeWorkflow(context.Background(), pattern, suspended.Checkpoint,
		&loomv1.GateDecision{Action: loomv1.GateAction_GATE_ACTION_APPROVE})
	require.NoError(t, err)

	stages, root := boardRows(t, mgr)
	for agent, tk := range stages {
		require.Equal(t, loomv1.TaskStatus_TASK_STATUS_DONE, tk.Status, "%s must be done after the run completes", agent)
	}
	require.Contains(t, stages["designer"].Notes, "CREATE TABLE orders (...)", "the gated stage keeps the output the reviewer approved")
	require.Contains(t, stages["executor"].Notes, "Table created successfully")
	require.Equal(t, loomv1.TaskStatus_TASK_STATUS_DONE, root.Status)
	require.NotEqual(t, awaitingReviewNote, root.Notes, "a finished run must not still say it waits for review")
	require.NotEqual(t, awaitingReviewNote, stages["designer"].Notes)

	// While the resumed run worked, its task read in progress, not still
	// waiting on the reviewer who had already answered.
	history, err := mgr.GetHistory(context.Background(), root.ID)
	require.NoError(t, err)
	var moves []string
	for _, h := range history {
		if h.OldStatus != h.NewStatus {
			moves = append(moves, h.OldStatus+">"+h.NewStatus)
		}
	}
	require.Contains(t, moves, task.StatusName(loomv1.TaskStatus_TASK_STATUS_BLOCKED)+">"+task.StatusName(loomv1.TaskStatus_TASK_STATUS_IN_PROGRESS),
		"after the approval the run's task must go back to in progress (moves: %v)", moves)
}

func TestTrackedGate_ReviseRerunsThenApproveSettles(t *testing.T) {
	orch, mgr := newGatedTrackedRig(t)
	pattern := gatedPipelinePattern(&loomv1.HITLGate{})
	suspended := suspendGated(t, orch, pattern)

	_, err := orch.ResumeWorkflow(context.Background(), pattern, suspended.Checkpoint,
		&loomv1.GateDecision{Action: loomv1.GateAction_GATE_ACTION_REVISE, Feedback: "Use MULTISET"})
	var again *WorkflowSuspended
	require.ErrorAs(t, err, &again)

	stages, root := boardRows(t, mgr)
	require.Equal(t, loomv1.TaskStatus_TASK_STATUS_BLOCKED, root.Status, "the revised stage waits for review again")
	require.Equal(t, loomv1.TaskStatus_TASK_STATUS_IN_PROGRESS, stages["designer"].Status)
	require.Equal(t, loomv1.TaskStatus_TASK_STATUS_OPEN, stages["executor"].Status)

	_, err = orch.ResumeWorkflow(context.Background(), pattern, again.Checkpoint,
		&loomv1.GateDecision{Action: loomv1.GateAction_GATE_ACTION_APPROVE})
	require.NoError(t, err)

	stages, root = boardRows(t, mgr)
	require.Equal(t, loomv1.TaskStatus_TASK_STATUS_DONE, stages["designer"].Status)
	require.Contains(t, stages["designer"].Notes, "CREATE MULTISET TABLE orders (...)", "the revised output is the one recorded")
	require.Equal(t, loomv1.TaskStatus_TASK_STATUS_DONE, stages["executor"].Status)
	require.Equal(t, loomv1.TaskStatus_TASK_STATUS_DONE, root.Status)
}

func TestTrackedGate_RejectCancelsWhatWillNeverRun(t *testing.T) {
	orch, mgr := newGatedTrackedRig(t)
	pattern := gatedPipelinePattern(&loomv1.HITLGate{})
	suspended := suspendGated(t, orch, pattern)

	_, err := orch.ResumeWorkflow(context.Background(), pattern, suspended.Checkpoint,
		&loomv1.GateDecision{Action: loomv1.GateAction_GATE_ACTION_REJECT, Feedback: "not needed"})
	var rejected *GateRejected
	require.ErrorAs(t, err, &rejected)

	stages, root := boardRows(t, mgr)
	require.Equal(t, loomv1.TaskStatus_TASK_STATUS_DONE, stages["analyst"].Status, "work finished before the review stays done")
	require.Equal(t, loomv1.TaskStatus_TASK_STATUS_CANCELLED, stages["designer"].Status)
	require.Equal(t, "rejected at review: not needed", stages["designer"].CloseReason)
	require.Equal(t, loomv1.TaskStatus_TASK_STATUS_CANCELLED, stages["executor"].Status)
	require.Equal(t, loomv1.TaskStatus_TASK_STATUS_CANCELLED, root.Status,
		"a rejected run must not read as completed (cancelling its last open stage auto-closes the parent)")
}

// A paused run has DONE and OPEN stages — what findResumableBoard calls
// resumable — so before boards recorded their run's id, the next unrelated
// pipeline run adopted the paused board and recorded nothing of its own.
func TestTrackedGate_PausedBoardIsNotAdoptedByAnotherRun(t *testing.T) {
	orch, mgr := newGatedTrackedRig(t)
	_ = suspendGated(t, orch, gatedPipelinePattern(&loomv1.HITLGate{}))

	plain := &loomv1.WorkflowPattern{Pattern: &loomv1.WorkflowPattern_Pipeline{Pipeline: &loomv1.PipelinePattern{
		InitialPrompt: "x",
		Stages:        []*loomv1.PipelineStage{{AgentId: "analyst", PromptTemplate: "{{previous}}"}, {AgentId: "executor", PromptTemplate: "{{previous}}"}},
	}}}
	_, err := orch.ExecutePattern(context.Background(), plain)
	require.NoError(t, err)

	boards, err := mgr.ListBoards(context.Background())
	require.NoError(t, err)
	require.Len(t, boards, 2, "the second run adopted the paused run's board")
}

// A scheduled workflow reuses its workflow id on every execution, so two
// boards carry it. The first execution finished; the second is paused at the
// gate. Resuming the second must settle the second board and leave the first,
// finished one exactly as it was (ListBoards is oldest first, and the resume
// used to take the first match).
func TestTrackedGate_ResumeWithReusedWorkflowIDUsesTheSuspendedRunsBoard(t *testing.T) {
	ctx := context.Background()
	orch, mgr := newGatedTrackedRig(t)
	pattern := gatedPipelinePattern(&loomv1.HITLGate{})
	pattern.WorkflowId = "nightly-orders"

	first := suspendGated(t, orch, pattern)
	_, err := orch.ResumeWorkflow(ctx, pattern, first.Checkpoint,
		&loomv1.GateDecision{Action: loomv1.GateAction_GATE_ACTION_APPROVE})
	require.NoError(t, err)

	boards, err := mgr.ListBoards(ctx)
	require.NoError(t, err)
	require.Len(t, boards, 1)
	firstBoard := boards[0].ID

	snapshot := func(boardID string) map[string]string {
		rows, _, err := mgr.ListTasks(ctx, task.ListTasksOpts{BoardID: boardID, Limit: 100})
		require.NoError(t, err)
		out := map[string]string{}
		for _, tk := range rows {
			history, err := mgr.GetHistory(ctx, tk.ID)
			require.NoError(t, err)
			out[tk.ID] = fmt.Sprintf("%s|%s|%s|%d", task.StatusName(tk.Status), tk.Notes, tk.CloseReason, len(history))
		}
		return out
	}
	finishedBefore := snapshot(firstBoard)

	second := suspendGated(t, orch, pattern)
	require.Equal(t, "nightly-orders", second.Checkpoint.GetWorkflowId())
	boards, err = mgr.ListBoards(ctx)
	require.NoError(t, err)
	require.Len(t, boards, 2, "the second execution has its own board")
	var secondBoard string
	for _, b := range boards {
		if b.ID != firstBoard {
			secondBoard = b.ID
		}
	}
	require.Equal(t, finishedBefore, snapshot(firstBoard), "suspending the second run must not touch the first board")

	_, err = orch.ResumeWorkflow(ctx, pattern, second.Checkpoint,
		&loomv1.GateDecision{Action: loomv1.GateAction_GATE_ACTION_APPROVE})
	require.NoError(t, err)

	require.Equal(t, finishedBefore, snapshot(firstBoard), "the finished run's board must be left untouched")

	rows, _, err := mgr.ListTasks(ctx, task.ListTasksOpts{BoardID: secondBoard, Limit: 100})
	require.NoError(t, err)
	require.Len(t, rows, 4)
	for _, tk := range rows {
		require.Equal(t, loomv1.TaskStatus_TASK_STATUS_DONE, tk.Status,
			"%s on the suspended run's board must be settled by its resume", tk.Title)
		require.NotEqual(t, awaitingReviewNote, tk.Notes, "%s still says it waits for review", tk.Title)
	}
}

// Stages are ordered by a BLOCKS edge but stay OPEN, and only the first one is
// claimed when the run starts.
func TestTrackedPipeline_LaterStagesWaitOpenAndOnlyTheFirstIsClaimed(t *testing.T) {
	tracked, _, mgr := newTrackedRig(t)
	ctx := context.Background()
	three := &loomv1.WorkflowPattern{Pattern: &loomv1.WorkflowPattern_Pipeline{Pipeline: &loomv1.PipelinePattern{
		Stages: []*loomv1.PipelineStage{{AgentId: "f1"}, {AgentId: "f2"}, {AgentId: "f1"}},
	}}}
	_, stages, err := tracked.createBoardFromPattern(ctx, "pipeline", three)
	require.NoError(t, err)
	require.Len(t, stages, 3)
	for i, st := range stages {
		require.Equal(t, loomv1.TaskStatus_TASK_STATUS_OPEN, st.Status, "stage %d", i+1)
	}
	require.True(t, mgr.IsReady(ctx, stages[0].ID))
	require.False(t, mgr.IsReady(ctx, stages[1].ID), "stage 2 must still be ordered after stage 1")

	tracked.markStagesInProgress(ctx, stages, "pipeline")
	require.Equal(t, loomv1.TaskStatus_TASK_STATUS_IN_PROGRESS, stages[0].Status)
	require.Equal(t, loomv1.TaskStatus_TASK_STATUS_OPEN, stages[1].Status, "a stage that has not started must not read in progress")
	require.Equal(t, loomv1.TaskStatus_TASK_STATUS_OPEN, stages[2].Status)
}

// A run is one task: the root carries the host's title and labels, and every
// stage is its subtask.
func TestTrackedRun_RootIsTheRunAndStagesAreItsSubtasks(t *testing.T) {
	orch, mgr := newGatedTrackedRig(t)
	ctx := WithRunTaskInfo(context.Background(), RunTaskInfo{
		Title: "Churn review",
		Metadata: map[string]string{
			"workflow_run_id":       "run-123",
			workflowRootMetadataKey: "false", // a host key cannot unmark the root
		},
	})
	pattern := gatedPipelinePattern(&loomv1.HITLGate{})
	pattern.WorkflowId = "run-123"
	_, err := orch.ExecutePattern(ctx, pattern)
	var suspended *WorkflowSuspended
	require.ErrorAs(t, err, &suspended)
	require.Equal(t, "run-123", suspended.Checkpoint.GetWorkflowId(), "a host-supplied id is the one the checkpoint carries")

	stages, root := boardRows(t, mgr)
	require.Equal(t, "Churn review", root.Title)
	require.Equal(t, "run-123", root.Metadata["workflow_run_id"])
	require.Equal(t, "run-123", root.Metadata[rootWorkflowIDMetadataKey])
	require.Equal(t, "true", root.Metadata[workflowRootMetadataKey])
	require.Equal(t, taskctx.CreatedViaWorkflow, root.CreatedVia,
		"boards hide implicit tasks: an implicit root leaves the run with no card")
	for agent, st := range stages {
		require.Equal(t, root.ID, st.ParentID, "%s must be a subtask of the run", agent)
		require.Equal(t, taskctx.CreatedViaWorkflow, st.CreatedVia)
	}
	require.Empty(t, root.ParentID)
}

// Stages are subtasks, and the task manager closes a parent as DONE once every
// child is terminal. A run whose every stage failed must still read as failed.
func TestTrackedRun_FailedRunIsNotAutoCompleted(t *testing.T) {
	tracked, _, mgr := newTrackedRig(t)
	ctx := context.Background()
	board, stages, err := tracked.createBoardFromPattern(ctx, "parallel", &loomv1.WorkflowPattern{
		WorkflowId: "wf-fail",
		Pattern: &loomv1.WorkflowPattern_Parallel{Parallel: &loomv1.ParallelPattern{
			Tasks: []*loomv1.AgentTask{{AgentId: "f1"}, {AgentId: "f2"}},
		}},
	})
	require.NoError(t, err)
	tracked.markStagesInProgress(ctx, stages, "parallel")

	tracked.settleRun(ctx, board.ID, stages, nil, fmt.Errorf("boom"))

	root := tracked.findRootTask(ctx, board.ID)
	require.NotNil(t, root)
	require.Equal(t, loomv1.TaskStatus_TASK_STATUS_CANCELLED, root.Status)
	for _, st := range stages {
		got, err := mgr.GetTask(ctx, st.ID)
		require.NoError(t, err)
		require.Equal(t, loomv1.TaskStatus_TASK_STATUS_CANCELLED, got.Status)
	}
}
