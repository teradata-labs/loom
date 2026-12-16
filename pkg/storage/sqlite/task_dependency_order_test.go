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

func newOrderManager(t *testing.T) *task.Manager {
	t.Helper()
	mgr, _ := newOrderRig(t)
	return mgr
}

// newOrderRig is newOrderManager plus the store under it, for writing rows the
// way an older build left them.
func newOrderRig(t *testing.T) (*task.Manager, *TaskStore) {
	t.Helper()
	store := NewTaskStore(migratedDB(t), observability.NewNoOpTracer())
	return task.NewManager(store, nil, observability.NewNoOpTracer(), zaptest.NewLogger(t)), store
}

// legacyAutoBlock leaves a task BLOCKED the way AddDependency used to: a
// "transitioned" history entry with no detail.
func legacyAutoBlock(t *testing.T, store *TaskStore, id string) {
	t.Helper()
	ctx := context.Background()
	_, err := store.TransitionTask(ctx, id, loomv1.TaskStatus_TASK_STATUS_BLOCKED)
	require.NoError(t, err)
	require.NoError(t, store.RecordHistory(ctx, &task.TaskHistoryEntry{
		TaskID: id, Action: "transitioned",
		OldStatus: task.StatusName(loomv1.TaskStatus_TASK_STATUS_OPEN),
		NewStatus: task.StatusName(loomv1.TaskStatus_TASK_STATUS_BLOCKED),
	}))
}

func blocks(t *testing.T, mgr *task.Manager, from, to string) {
	t.Helper()
	require.NoError(t, mgr.AddDependency(context.Background(), &task.TaskDependency{
		FromTaskID: from, ToTaskID: to, Type: loomv1.TaskDependencyType_TASK_DEPENDENCY_TYPE_BLOCKS,
	}))
}

func openTask(t *testing.T, mgr *task.Manager, title string) *task.Task {
	t.Helper()
	tk, err := mgr.CreateTask(context.Background(), &task.Task{Title: title, Status: loomv1.TaskStatus_TASK_STATUS_OPEN})
	require.NoError(t, err)
	return tk
}

func statusOf(t *testing.T, mgr *task.Manager, id string) loomv1.TaskStatus {
	t.Helper()
	tk, err := mgr.GetTask(context.Background(), id)
	require.NoError(t, err)
	return tk.Status
}

// A task that waits on an earlier one is OPEN, not BLOCKED: boards read
// BLOCKED as "waiting on you", and every planned chain read that way from the
// moment it was created. Order still holds: it cannot be claimed out of turn.
func TestDependencyOrder_WaitingTaskIsOpenAndCannotBeClaimedEarly(t *testing.T) {
	ctx := context.Background()
	mgr := newOrderManager(t)
	first, second := openTask(t, mgr, "first"), openTask(t, mgr, "second")

	require.NoError(t, mgr.AddDependency(ctx, &task.TaskDependency{
		FromTaskID: second.ID, ToTaskID: first.ID, Type: loomv1.TaskDependencyType_TASK_DEPENDENCY_TYPE_BLOCKS,
	}))
	require.Equal(t, loomv1.TaskStatus_TASK_STATUS_OPEN, statusOf(t, mgr, second.ID), "a dependency is order, not a wait on a person")
	require.False(t, mgr.IsReady(ctx, second.ID))

	_, err := mgr.ClaimTask(ctx, second.ID, "agent", "sess")
	require.ErrorIs(t, err, task.ErrTaskNotReady, "claiming ahead of the order must be refused")
	require.Equal(t, loomv1.TaskStatus_TASK_STATUS_OPEN, statusOf(t, mgr, second.ID))

	_, err = mgr.CloseTask(ctx, first.ID, "done")
	require.NoError(t, err)
	require.True(t, mgr.IsReady(ctx, second.ID))
	claimed, err := mgr.ClaimTask(ctx, second.ID, "agent", "sess")
	require.NoError(t, err)
	require.Equal(t, loomv1.TaskStatus_TASK_STATUS_IN_PROGRESS, claimed.Status)
}

// Deferring a step releases what waits on it the way closing or cancelling
// does. A chain created before dependencies stopped auto-blocking has its
// dependents in BLOCKED; a deferred first step used to leave them there.
func TestDependencyOrder_DeferringTheBlockerReleasesABlockedDependent(t *testing.T) {
	ctx := context.Background()
	mgr, store := newOrderRig(t)
	first, second := openTask(t, mgr, "first"), openTask(t, mgr, "second")
	blocks(t, mgr, second.ID, first.ID)
	legacyAutoBlock(t, store, second.ID)

	_, err := mgr.TransitionTask(ctx, first.ID, loomv1.TaskStatus_TASK_STATUS_DEFERRED)
	require.NoError(t, err)
	require.Equal(t, loomv1.TaskStatus_TASK_STATUS_OPEN, statusOf(t, mgr, second.ID),
		"a deferred blocker counts as finished for readiness, so it must release its dependents")
}

// A hold set on purpose is a wait on a person, not on the earlier task, so
// finishing (or deferring, or unlinking) the earlier task must not lift it —
// even though the task also has an ordering dependency. Only the legacy
// auto-block above is released that way.
func TestDependencyOrder_ExplicitHoldWithAnOrderingDependencyStays(t *testing.T) {
	ctx := context.Background()
	finish := map[string]func(mgr *task.Manager, first, second string) error{
		"deferred": func(mgr *task.Manager, first, _ string) error {
			_, err := mgr.TransitionTask(ctx, first, loomv1.TaskStatus_TASK_STATUS_DEFERRED)
			return err
		},
		"closed": func(mgr *task.Manager, first, _ string) error {
			_, err := mgr.CloseTask(ctx, first, "done")
			return err
		},
		"cancelled": func(mgr *task.Manager, first, _ string) error {
			_, err := mgr.CancelTask(ctx, first, "dropped")
			return err
		},
		"unlinked": func(mgr *task.Manager, first, second string) error {
			return mgr.RemoveDependency(ctx, second, first)
		},
	}
	for name, release := range finish {
		t.Run(name, func(t *testing.T) {
			mgr := newOrderManager(t)
			first, second := openTask(t, mgr, "first"), openTask(t, mgr, "second: needs an answer")
			blocks(t, mgr, second.ID, first.ID)
			_, err := mgr.TransitionTask(ctx, second.ID, loomv1.TaskStatus_TASK_STATUS_BLOCKED)
			require.NoError(t, err)

			require.NoError(t, release(mgr, first.ID, second.ID))
			require.Equal(t, loomv1.TaskStatus_TASK_STATUS_BLOCKED, statusOf(t, mgr, second.ID),
				"an explicit hold must outlast its ordering dependency")

			history, err := mgr.GetHistory(ctx, second.ID)
			require.NoError(t, err)
			for _, h := range history {
				require.NotEqual(t, task.StatusName(loomv1.TaskStatus_TASK_STATUS_BLOCKED), h.OldStatus,
					"nothing may have moved the held task out of blocked (history: %+v)", h)
			}
		})
	}
}

// The ready front skips a blocker that was deleted (it joins only live rows),
// so the claim must too: deleting a finished predecessor used to leave its
// dependent listed as ready and refused on every claim.
func TestDependencyOrder_DeletedPredecessorNoLongerHoldsItsDependent(t *testing.T) {
	ctx := context.Background()
	for name, settle := range map[string]func(mgr *task.Manager, id string){
		"finished then deleted": func(mgr *task.Manager, id string) {
			_, err := mgr.CloseTask(ctx, id, "done")
			require.NoError(t, err)
		},
		"deleted unfinished": func(*task.Manager, string) {},
	} {
		t.Run(name, func(t *testing.T) {
			mgr := newOrderManager(t)
			board, err := mgr.CreateBoard(ctx, &task.TaskBoard{Name: "b"})
			require.NoError(t, err)
			first, err := mgr.CreateTask(ctx, &task.Task{Title: "first", BoardID: board.ID, Status: loomv1.TaskStatus_TASK_STATUS_OPEN})
			require.NoError(t, err)
			second, err := mgr.CreateTask(ctx, &task.Task{Title: "second", BoardID: board.ID, Status: loomv1.TaskStatus_TASK_STATUS_OPEN})
			require.NoError(t, err)
			blocks(t, mgr, second.ID, first.ID)
			settle(mgr, first.ID)
			require.NoError(t, mgr.DeleteTask(ctx, first.ID))

			ready, err := mgr.GetReadyFront(ctx, board.ID, task.ReadyFrontOpts{})
			require.NoError(t, err)
			require.Len(t, ready, 1)
			require.Equal(t, second.ID, ready[0].ID, "the ready front offers the dependent")

			require.True(t, mgr.IsReady(ctx, second.ID))
			claimed, err := mgr.ClaimTask(ctx, second.ID, "agent", "sess")
			require.NoError(t, err, "what the ready front offers must be claimable")
			require.Equal(t, loomv1.TaskStatus_TASK_STATUS_IN_PROGRESS, claimed.Status)
		})
	}
}

// failingBlockerStore fails every read of one task with a storage error that
// is not "not found".
type failingBlockerStore struct {
	*TaskStore
	failID string
}

func (s *failingBlockerStore) GetTask(ctx context.Context, id string) (*task.Task, error) {
	if id == s.failID {
		return nil, errors.New("database is locked")
	}
	return s.TaskStore.GetTask(ctx, id)
}

// nilBlockerStore reports one task as absent the way some stores do: (nil, nil).
type nilBlockerStore struct {
	*TaskStore
	nilID string
}

func (s *nilBlockerStore) GetTask(ctx context.Context, id string) (*task.Task, error) {
	if id == s.nilID {
		return nil, nil
	}
	return s.TaskStore.GetTask(ctx, id)
}

// A store that answers (nil, nil) for a blocker means it is absent, the shape
// CloseTask and CancelTask already allow for. The claim reads it as deleted
// instead of dereferencing it.
func TestDependencyOrder_NilBlockerReadsAsAbsent(t *testing.T) {
	ctx := context.Background()
	store := NewTaskStore(migratedDB(t), observability.NewNoOpTracer())
	plain := task.NewManager(store, nil, observability.NewNoOpTracer(), zaptest.NewLogger(t))
	first, second := openTask(t, plain, "first"), openTask(t, plain, "second")
	blocks(t, plain, second.ID, first.ID)

	mgr := task.NewManager(&nilBlockerStore{TaskStore: store, nilID: first.ID}, nil, observability.NewNoOpTracer(), zaptest.NewLogger(t))
	require.True(t, mgr.IsReady(ctx, second.ID))
	claimed, err := mgr.ClaimTask(ctx, second.ID, "agent", "sess")
	require.NoError(t, err)
	require.Equal(t, loomv1.TaskStatus_TASK_STATUS_IN_PROGRESS, claimed.Status)
}

// Only a missing row releases the order. A blocker that cannot be read is
// still unfinished, so its dependent is neither ready nor claimable; the claim
// says the store failed rather than "not ready".
func TestDependencyOrder_UnreadableBlockerFailsClosed(t *testing.T) {
	ctx := context.Background()
	store := NewTaskStore(migratedDB(t), observability.NewNoOpTracer())
	plain := task.NewManager(store, nil, observability.NewNoOpTracer(), zaptest.NewLogger(t))
	first, second := openTask(t, plain, "first"), openTask(t, plain, "second")
	blocks(t, plain, second.ID, first.ID)
	_, err := plain.CloseTask(ctx, first.ID, "done")
	require.NoError(t, err)

	mgr := task.NewManager(&failingBlockerStore{TaskStore: store, failID: first.ID}, nil, observability.NewNoOpTracer(), zaptest.NewLogger(t))
	require.False(t, mgr.IsReady(ctx, second.ID))
	_, err = mgr.ClaimTask(ctx, second.ID, "agent", "sess")
	require.ErrorContains(t, err, "database is locked", "the claim reports the storage failure it hit")
	require.NotErrorIs(t, err, task.ErrTaskNotReady, "a read failure is not an unfinished blocker")
}

// A person or an outside system is still a real wait: BLOCKED set on purpose
// stays BLOCKED while its blocker is unfinished.
func TestDependencyOrder_ExplicitBlockStays(t *testing.T) {
	ctx := context.Background()
	mgr := newOrderManager(t)
	waiting := openTask(t, mgr, "needs an answer")
	_, err := mgr.TransitionTask(ctx, waiting.ID, loomv1.TaskStatus_TASK_STATUS_BLOCKED)
	require.NoError(t, err)
	other := openTask(t, mgr, "unrelated")
	_, err = mgr.TransitionTask(ctx, other.ID, loomv1.TaskStatus_TASK_STATUS_DEFERRED)
	require.NoError(t, err)
	require.Equal(t, loomv1.TaskStatus_TASK_STATUS_BLOCKED, statusOf(t, mgr, waiting.ID))
}
