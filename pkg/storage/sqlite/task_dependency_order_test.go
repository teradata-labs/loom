// Copyright © 2026 Teradata Corporation - All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package sqlite

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/observability"
	"github.com/teradata-labs/loom/pkg/task"
)

func newOrderManager(t *testing.T) *task.Manager {
	t.Helper()
	return task.NewManager(NewTaskStore(migratedDB(t), observability.NewNoOpTracer()), nil, observability.NewNoOpTracer(), zaptest.NewLogger(t))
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
	mgr := newOrderManager(t)
	first, second := openTask(t, mgr, "first"), openTask(t, mgr, "second")
	require.NoError(t, mgr.AddDependency(ctx, &task.TaskDependency{
		FromTaskID: second.ID, ToTaskID: first.ID, Type: loomv1.TaskDependencyType_TASK_DEPENDENCY_TYPE_BLOCKS,
	}))
	// The old auto-block, as it left existing rows.
	_, err := mgr.TransitionTask(ctx, second.ID, loomv1.TaskStatus_TASK_STATUS_BLOCKED)
	require.NoError(t, err)

	_, err = mgr.TransitionTask(ctx, first.ID, loomv1.TaskStatus_TASK_STATUS_DEFERRED)
	require.NoError(t, err)
	require.Equal(t, loomv1.TaskStatus_TASK_STATUS_OPEN, statusOf(t, mgr, second.ID),
		"a deferred blocker counts as finished for readiness, so it must release its dependents")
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
