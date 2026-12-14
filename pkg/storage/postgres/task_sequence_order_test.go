// Copyright 2026 Teradata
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

// The PostgreSQL half of the SQLite sequence-order tests: a deleted finished
// predecessor is finished for IsReady as it is for the ready front (pgx's
// no-rows error must read as "missing"), and a sequenced stage cannot be
// claimed while its predecessor is unfinished.
func TestSequenceOrder_Postgres(t *testing.T) {
	store, ctx := testTaskStore(t)
	mgr := task.NewManager(store, nil, observability.NewNoOpTracer(), zaptest.NewLogger(t))

	board, err := mgr.CreateBoard(ctx, &task.TaskBoard{Name: "sequence-order"})
	require.NoError(t, err)
	newTask := func(title string) *task.Task {
		tk, err := mgr.CreateTask(ctx, &task.Task{Title: title, BoardID: board.ID, Status: loomv1.TaskStatus_TASK_STATUS_OPEN})
		require.NoError(t, err)
		return tk
	}
	first, second := newTask("stage 1"), newTask("stage 2")
	require.NoError(t, mgr.AddSequenceDependency(ctx, &task.TaskDependency{
		FromTaskID: second.ID, ToTaskID: first.ID, Type: loomv1.TaskDependencyType_TASK_DEPENDENCY_TYPE_BLOCKS,
	}))

	_, err = mgr.ClaimTask(ctx, second.ID, "another-agent", "another-session")
	require.ErrorIs(t, err, task.ErrTaskNotReady, "a stage whose predecessor is unfinished cannot be claimed")
	got, err := mgr.GetTask(ctx, second.ID)
	require.NoError(t, err)
	require.Equal(t, loomv1.TaskStatus_TASK_STATUS_OPEN, got.Status)

	_, err = mgr.CloseTask(ctx, first.ID, "done")
	require.NoError(t, err)
	require.NoError(t, mgr.DeleteTask(ctx, first.ID))

	ready, err := mgr.GetReadyFront(ctx, board.ID, task.ReadyFrontOpts{})
	require.NoError(t, err)
	require.Len(t, ready, 1)
	require.Equal(t, second.ID, ready[0].ID, "the ready front offers the dependent")
	require.True(t, mgr.IsReady(ctx, second.ID), "IsReady must agree with the ready front")
	claimed, err := mgr.ClaimTask(ctx, second.ID, "another-agent", "another-session")
	require.NoError(t, err)
	require.Equal(t, loomv1.TaskStatus_TASK_STATUS_IN_PROGRESS, claimed.Status)
}
