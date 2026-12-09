// Copyright © 2026 Teradata Corporation - All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package postgres

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/observability"
	"github.com/teradata-labs/loom/pkg/task"
)

// The PostgreSQL half of the SQLite dependency-order tests: the ready front
// joins only live blocker rows, so the claim must not be held by a deleted
// predecessor either; and an explicit hold, whose history detail comes back
// re-serialised from jsonb, outlasts its ordering dependency.
func TestDependencyOrder_DeletedPredecessorAndExplicitHold_Postgres(t *testing.T) {
	store, ctx := testTaskStore(t)
	mgr := task.NewManager(store, nil, observability.NewNoOpTracer(), zaptest.NewLogger(t))

	newTask := func(boardID, title string) *task.Task {
		tk, err := mgr.CreateTask(ctx, &task.Task{Title: title, BoardID: boardID, Status: loomv1.TaskStatus_TASK_STATUS_OPEN})
		require.NoError(t, err)
		return tk
	}
	blocks := func(from, to string) {
		require.NoError(t, mgr.AddDependency(ctx, &task.TaskDependency{
			FromTaskID: from, ToTaskID: to, Type: loomv1.TaskDependencyType_TASK_DEPENDENCY_TYPE_BLOCKS,
		}))
	}

	t.Run("deleted predecessor", func(t *testing.T) {
		board, err := mgr.CreateBoard(ctx, &task.TaskBoard{Name: "order"})
		require.NoError(t, err)
		first, second := newTask(board.ID, "first"), newTask(board.ID, "second")
		blocks(second.ID, first.ID)
		_, err = mgr.CloseTask(ctx, first.ID, "done")
		require.NoError(t, err)
		require.NoError(t, mgr.DeleteTask(ctx, first.ID))

		ready, err := mgr.GetReadyFront(ctx, board.ID, task.ReadyFrontOpts{})
		require.NoError(t, err)
		require.Len(t, ready, 1)
		require.Equal(t, second.ID, ready[0].ID)

		require.True(t, mgr.IsReady(ctx, second.ID))
		claimed, err := mgr.ClaimTask(ctx, second.ID, "agent", "sess")
		require.NoError(t, err, "what the ready front offers must be claimable")
		require.Equal(t, loomv1.TaskStatus_TASK_STATUS_IN_PROGRESS, claimed.Status)
	})

	t.Run("explicit hold", func(t *testing.T) {
		first, second := newTask("", "first"), newTask("", "second: needs an answer")
		blocks(second.ID, first.ID)
		_, err := mgr.TransitionTask(ctx, second.ID, loomv1.TaskStatus_TASK_STATUS_BLOCKED)
		require.NoError(t, err)

		_, err = mgr.TransitionTask(ctx, first.ID, loomv1.TaskStatus_TASK_STATUS_DEFERRED)
		require.NoError(t, err)
		got, err := mgr.GetTask(ctx, second.ID)
		require.NoError(t, err)
		require.Equal(t, loomv1.TaskStatus_TASK_STATUS_BLOCKED, got.Status, "an explicit hold must outlast its ordering dependency")
	})
}
