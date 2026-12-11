// Copyright © 2026 Teradata Corporation - All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package sqlite

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/observability"
	"github.com/teradata-labs/loom/pkg/task"
)

// Workflow stages are ordered with AddSequenceDependency and wait OPEN, not
// BLOCKED. These pin the two rules that keep that order honest without
// changing anything for an ordinary BLOCKS edge: IsReady reads a deleted
// predecessor the way the ready front does, and ClaimTask refuses a stage
// whose sequence predecessor is unfinished.

func seqRig(t *testing.T) (*task.Manager, *TaskStore) {
	t.Helper()
	store := NewTaskStore(migratedDB(t), observability.NewNoOpTracer())
	return task.NewManager(store, nil, observability.NewNoOpTracer(), zaptest.NewLogger(t)), store
}

func seqTask(t *testing.T, mgr *task.Manager, boardID, title string) *task.Task {
	t.Helper()
	tk, err := mgr.CreateTask(context.Background(), &task.Task{Title: title, BoardID: boardID, Status: loomv1.TaskStatus_TASK_STATUS_OPEN})
	require.NoError(t, err)
	return tk
}

func seqStatus(t *testing.T, mgr *task.Manager, id string) loomv1.TaskStatus {
	t.Helper()
	tk, err := mgr.GetTask(context.Background(), id)
	require.NoError(t, err)
	return tk.Status
}

func seqHistoryActions(t *testing.T, mgr *task.Manager, id string) []string {
	t.Helper()
	h, err := mgr.GetHistory(context.Background(), id)
	require.NoError(t, err)
	actions := make([]string, 0, len(h))
	for _, e := range h {
		actions = append(actions, e.Action)
	}
	return actions
}

// The ready front joins only live blocker rows, so deleting a finished
// predecessor releases its dependent there. IsReady read the deleted row as an
// error and kept the dependent waiting forever.
func TestSequenceOrder_DeletedFinishedPredecessorIsFinished(t *testing.T) {
	ctx := context.Background()
	edges := map[string]func(mgr *task.Manager, ctx context.Context, dep *task.TaskDependency) error{
		"sequence edge": (*task.Manager).AddSequenceDependency,
		"ordinary edge": (*task.Manager).AddDependency,
	}
	for name, addEdge := range edges {
		t.Run(name, func(t *testing.T) {
			mgr, _ := seqRig(t)
			board, err := mgr.CreateBoard(ctx, &task.TaskBoard{Name: "b"})
			require.NoError(t, err)
			first, second := seqTask(t, mgr, board.ID, "first"), seqTask(t, mgr, board.ID, "second")
			require.NoError(t, addEdge(mgr, ctx, &task.TaskDependency{
				FromTaskID: second.ID, ToTaskID: first.ID, Type: loomv1.TaskDependencyType_TASK_DEPENDENCY_TYPE_BLOCKS,
			}))
			_, err = mgr.CloseTask(ctx, first.ID, "done")
			require.NoError(t, err)
			require.NoError(t, mgr.DeleteTask(ctx, first.ID))

			ready, err := mgr.GetReadyFront(ctx, board.ID, task.ReadyFrontOpts{})
			require.NoError(t, err)
			require.Len(t, ready, 1)
			require.Equal(t, second.ID, ready[0].ID, "the ready front offers the dependent")
			require.True(t, mgr.IsReady(ctx, second.ID), "IsReady must agree with the ready front")

			claimed, err := mgr.ClaimTask(ctx, second.ID, "agent", "sess")
			require.NoError(t, err)
			require.Equal(t, loomv1.TaskStatus_TASK_STATUS_IN_PROGRESS, claimed.Status)
		})
	}
}

// errStoreLocked is the storage failure the fakes below inject.
var errStoreLocked = errors.New("database is locked")

// unreadableTaskStore fails every read of one task with a storage error that
// is not "not found".
type unreadableTaskStore struct {
	*TaskStore
	failID string
}

func (s *unreadableTaskStore) GetTask(ctx context.Context, id string) (*task.Task, error) {
	if id == s.failID {
		return nil, errStoreLocked
	}
	return s.TaskStore.GetTask(ctx, id)
}

// unreadableDepsStore fails every dependency read.
type unreadableDepsStore struct {
	*TaskStore
}

func (s *unreadableDepsStore) GetDependencies(context.Context, string) ([]*task.TaskDependency, error) {
	return nil, errStoreLocked
}

// requireStorageRefusal asserts a claim was refused with the store's own error,
// not as "not ready", and that the row was left as it was.
func requireStorageRefusal(t *testing.T, plain *task.Manager, err error, id string) {
	t.Helper()
	require.ErrorIs(t, err, errStoreLocked, "the claim reports the storage failure it hit")
	require.NotErrorIs(t, err, task.ErrTaskNotReady, "a read failure is not an unfinished predecessor")
	require.Contains(t, err.Error(), id, "the refusal names the task")
	require.Equal(t, loomv1.TaskStatus_TASK_STATUS_OPEN, seqStatus(t, plain, id))
	require.NotContains(t, seqHistoryActions(t, plain, id), "claimed")
}

// Only a missing row counts as finished. A predecessor that cannot be read is
// still unfinished: IsReady says no and a sequenced claim is refused, with the
// storage error rather than ErrTaskNotReady.
func TestSequenceOrder_UnreadablePredecessorFailsClosed(t *testing.T) {
	ctx := context.Background()
	plain, store := seqRig(t)
	first, second := seqTask(t, plain, "", "first"), seqTask(t, plain, "", "second")
	require.NoError(t, plain.AddSequenceDependency(ctx, &task.TaskDependency{
		FromTaskID: second.ID, ToTaskID: first.ID, Type: loomv1.TaskDependencyType_TASK_DEPENDENCY_TYPE_BLOCKS,
	}))
	_, err := plain.CloseTask(ctx, first.ID, "done")
	require.NoError(t, err)

	mgr := task.NewManager(&unreadableTaskStore{TaskStore: store, failID: first.ID}, nil, observability.NewNoOpTracer(), zaptest.NewLogger(t))
	require.False(t, mgr.IsReady(ctx, second.ID))
	_, err = mgr.ClaimTask(ctx, second.ID, "agent", "sess")
	requireStorageRefusal(t, plain, err, second.ID)
}

// A failed dependency read holds only a task that can carry a sequence edge.
// An ordinary task (the task_board tool, TaskService, the decomposer) claims
// exactly as it did before sequence edges existed, even while the store cannot
// read dependencies.
func TestSequenceOrder_UnreadableDependenciesDoNotBlockOrdinaryClaims(t *testing.T) {
	ctx := context.Background()
	plain, store := seqRig(t)
	lone := seqTask(t, plain, "", "no dependencies")

	mgr := task.NewManager(&unreadableDepsStore{TaskStore: store}, nil, observability.NewNoOpTracer(), zaptest.NewLogger(t))
	claimed, err := mgr.ClaimTask(ctx, lone.ID, "agent", "sess")
	require.NoError(t, err)
	require.Equal(t, loomv1.TaskStatus_TASK_STATUS_IN_PROGRESS, claimed.Status)
}

// A workflow stage (created_via "workflow") is what AddSequenceDependency
// orders, so a failed dependency read refuses its claim (fail closed: the order
// cannot be checked). It must say what happened: reported as ErrTaskNotReady,
// the stage looked as if it waited on work that does not exist. Once the store
// answers, the same claim goes through.
func TestSequenceOrder_UnreadableDependenciesRefuseAWorkflowStage(t *testing.T) {
	ctx := context.Background()
	plain, store := seqRig(t)
	stage, err := plain.CreateTask(ctx, &task.Task{
		Title: "stage", Status: loomv1.TaskStatus_TASK_STATUS_OPEN, CreatedVia: task.CreatedViaWorkflow,
	})
	require.NoError(t, err)
	require.Equal(t, task.CreatedViaWorkflow, stage.CreatedVia, "the store keeps created_via")

	mgr := task.NewManager(&unreadableDepsStore{TaskStore: store}, nil, observability.NewNoOpTracer(), zaptest.NewLogger(t))
	_, err = mgr.ClaimTask(ctx, stage.ID, "agent", "sess")
	requireStorageRefusal(t, plain, err, stage.ID)

	claimed, err := plain.ClaimTask(ctx, stage.ID, "agent", "sess")
	require.NoError(t, err)
	require.Equal(t, loomv1.TaskStatus_TASK_STATUS_IN_PROGRESS, claimed.Status)
}

// A task ordered by AddSequenceDependency waits OPEN, so the store's
// OPEN-and-unclaimed check alone let anyone claim it ahead of its predecessor.
// The claim is refused, the row stays OPEN and unclaimed, and nothing is
// recorded; once the predecessor finishes the same claim succeeds.
func TestSequenceOrder_ClaimRefusedUntilThePredecessorFinishes(t *testing.T) {
	ctx := context.Background()
	mgr, _ := seqRig(t)
	first, second := seqTask(t, mgr, "", "stage 1"), seqTask(t, mgr, "", "stage 2")
	require.NoError(t, mgr.AddSequenceDependency(ctx, &task.TaskDependency{
		FromTaskID: second.ID, ToTaskID: first.ID, Type: loomv1.TaskDependencyType_TASK_DEPENDENCY_TYPE_BLOCKS,
	}))
	require.Equal(t, loomv1.TaskStatus_TASK_STATUS_OPEN, seqStatus(t, mgr, second.ID), "a sequenced stage waits OPEN")

	for _, predecessor := range []string{"open", "in progress"} {
		if predecessor == "in progress" {
			_, err := mgr.ClaimTask(ctx, first.ID, "workflow", "workflow-executor")
			require.NoError(t, err)
		}
		_, err := mgr.ClaimTask(ctx, second.ID, "another-agent", "another-session")
		require.ErrorIs(t, err, task.ErrTaskNotReady, "predecessor %s", predecessor)
		require.Contains(t, err.Error(), second.ID, "the refusal names the task")

		got, err := mgr.GetTask(ctx, second.ID)
		require.NoError(t, err)
		require.Equal(t, loomv1.TaskStatus_TASK_STATUS_OPEN, got.Status)
		require.Empty(t, got.ClaimedBySession)
		require.NotContains(t, seqHistoryActions(t, mgr, second.ID), "claimed")
	}

	_, err := mgr.CloseTask(ctx, first.ID, "done")
	require.NoError(t, err)
	claimed, err := mgr.ClaimTask(ctx, second.ID, "another-agent", "another-session")
	require.NoError(t, err)
	require.Equal(t, loomv1.TaskStatus_TASK_STATUS_IN_PROGRESS, claimed.Status)
}

// An ordinary BLOCKS edge (AddDependency) claims exactly as before: its
// dependent is held by the BLOCKED status, and once someone moves it back to
// OPEN on purpose the claim goes through even though the blocker is still
// open, because the sequence guard does not apply to it.
func TestSequenceOrder_OrdinaryBlocksEdgeClaimsAsBefore(t *testing.T) {
	ctx := context.Background()
	mgr, _ := seqRig(t)
	blocker, dependent := seqTask(t, mgr, "", "blocker"), seqTask(t, mgr, "", "dependent")
	require.NoError(t, mgr.AddDependency(ctx, &task.TaskDependency{
		FromTaskID: dependent.ID, ToTaskID: blocker.ID, Type: loomv1.TaskDependencyType_TASK_DEPENDENCY_TYPE_BLOCKS,
	}))
	require.Equal(t, loomv1.TaskStatus_TASK_STATUS_BLOCKED, seqStatus(t, mgr, dependent.ID))

	_, err := mgr.ClaimTask(ctx, dependent.ID, "agent", "sess")
	require.Error(t, err, "a BLOCKED task is not claimable")
	require.NotErrorIs(t, err, task.ErrTaskNotReady, "the refusal is the store's status check, as before")

	_, err = mgr.TransitionTask(ctx, dependent.ID, loomv1.TaskStatus_TASK_STATUS_OPEN)
	require.NoError(t, err)
	claimed, err := mgr.ClaimTask(ctx, dependent.ID, "agent", "sess")
	require.NoError(t, err, "an ordinary edge does not add a readiness check to the claim")
	require.Equal(t, loomv1.TaskStatus_TASK_STATUS_IN_PROGRESS, claimed.Status)
}
