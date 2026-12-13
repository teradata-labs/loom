// Copyright 2026 Teradata
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
package postgres

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
	"github.com/teradata-labs/loom/pkg/agent"
	"github.com/teradata-labs/loom/pkg/observability"
	"github.com/teradata-labs/loom/pkg/types"
)

func projectMigratedAdminPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	pool := migratedAdminPool(t)
	ctx := context.Background()
	tx, err := pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(ctx) }() // Already closed after a successful commit.
	_, err = tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtext('loom.project_sessions.test_schema'))")
	require.NoError(t, err)
	var installed bool
	require.NoError(t, tx.QueryRow(ctx, "SELECT to_regclass('public.project_session_store') IS NOT NULL").Scan(&installed))
	if !installed {
		schema, err := os.ReadFile(filepath.Join("testdata", "project_sessions.sql"))
		require.NoError(t, err)
		_, err = tx.Exec(ctx, string(schema))
		require.NoError(t, err)
	}
	require.NoError(t, tx.Commit(ctx))
	return pool
}

func TestPostgresProjectSessionsAtomicTurnSnapshot(t *testing.T) {
	admin := projectMigratedAdminPool(t)
	store := NewSessionStore(rlsSubjectPool(t, admin), observability.NewNoOpTracer(), nil)
	ctx := ContextWithUserID(context.Background(), "owner-"+uuid.NewString())
	id, err := store.ProjectSessionStoreID(ctx)
	require.NoError(t, err)
	root := agent.ProjectSessionRecord{StoreID: id, SessionID: uuid.NewString(), ProjectID: uuid.NewString(), AgentID: "agent"}
	_, err = store.CreateProjectSession(ctx, root)
	require.NoError(t, err)
	function := "reject_project_snapshot_" + uuid.NewString()[:8]
	trigger := function + "_trigger"
	_, err = admin.Exec(ctx, fmt.Sprintf(`CREATE FUNCTION %s() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN IF NEW.session_id = '%s' THEN RAISE EXCEPTION 'snapshot failure'; END IF; RETURN NEW; END $$;
		CREATE TRIGGER %s BEFORE INSERT ON memory_snapshots FOR EACH ROW EXECUTE FUNCTION %s()`,
		function, root.SessionID, trigger, function))
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = admin.Exec(context.Background(), fmt.Sprintf("DROP TRIGGER IF EXISTS %s ON memory_snapshots; DROP FUNCTION IF EXISTS %s()", trigger, function))
	})
	msg := agent.Message{Role: "user", Content: "go", Timestamp: time.Now(), SessionContext: types.SessionContextDirect}
	err = store.SaveProjectTurnMessage(ctx, root.SessionID, &msg, "inherited")
	require.ErrorContains(t, err, "snapshot failure")
	messages, err := store.LoadMessages(ctx, root.SessionID)
	require.NoError(t, err)
	require.Empty(t, messages)
	_, err = admin.Exec(ctx, fmt.Sprintf("DROP TRIGGER %s ON memory_snapshots", trigger))
	require.NoError(t, err)
	require.NoError(t, store.SaveProjectTurnMessage(ctx, root.SessionID, &msg, "inherited"))
	require.NotEmpty(t, msg.ID)
	snapshots, err := store.LoadMemorySnapshots(ctx, root.SessionID, agent.ProjectParentSnapshotType(msg.ID), 0)
	require.NoError(t, err)
	require.Len(t, snapshots, 1)
	require.Equal(t, "inherited", snapshots[0].Content)
	seq, err := strconv.ParseInt(msg.ID, 10, 64)
	require.NoError(t, err)
	require.NoError(t, store.FoldMessages(ctx, root.SessionID, []int64{seq}, 1, "folded"))
	openingID, err := store.ProjectTurnOpeningMessageID(ctx, root.SessionID, msg.Turn)
	require.NoError(t, err)
	require.Equal(t, msg.ID, openingID)
	other := ContextWithUserID(context.Background(), "other-"+uuid.NewString())
	_, err = store.ProjectTurnOpeningMessageID(other, root.SessionID, msg.Turn)
	require.ErrorIs(t, err, agent.ErrSessionNotFound)
	_, err = store.ProjectTurnOpeningMessageID(ctx, root.SessionID, msg.Turn+1)
	require.ErrorIs(t, err, agent.ErrSessionNotFound)
}

func TestPostgresProjectSessions(t *testing.T) {
	admin := projectMigratedAdminPool(t)
	store := NewSessionStore(rlsSubjectPool(t, admin), observability.NewNoOpTracer(), nil)
	ctx := ContextWithUserID(context.Background(), "owner-"+uuid.NewString())
	id, err := store.ProjectSessionStoreID(ctx)
	require.NoError(t, err)
	root := agent.ProjectSessionRecord{StoreID: id, SessionID: uuid.NewString(), ProjectID: uuid.NewString(), AgentID: "agent"}
	got, err := store.CreateProjectSession(ctx, root)
	require.NoError(t, err)
	require.Equal(t, root, *got)
	got, err = store.CreateProjectSession(ctx, root)
	require.NoError(t, err)
	require.Equal(t, root, *got)
	changed := root
	changed.Name = "changed"
	_, err = store.CreateProjectSession(ctx, changed)
	require.ErrorIs(t, err, agent.ErrProjectSessionConflict)
	otherRoot := root
	otherRoot.SessionID = uuid.NewString()
	_, err = store.CreateProjectSession(ctx, otherRoot)
	require.ErrorIs(t, err, agent.ErrProjectSessionConflict)
	child := agent.ProjectSessionRecord{StoreID: id, SessionID: uuid.NewString(), ProjectID: root.ProjectID, ParentSessionID: root.SessionID, AgentID: "helper"}
	_, err = store.CreateProjectSession(ctx, child)
	require.NoError(t, err)
	loaded, err := store.LoadSession(ctx, child.SessionID)
	require.NoError(t, err)
	require.Equal(t, root.SessionID, loaded.ParentSessionID)
	var ids []int64
	for i, item := range []struct {
		content string
		scope   types.SessionContext
	}{
		{"coordinator", types.SessionContextCoordinator},
		{"private", types.SessionContextDirect},
		{"shared", types.SessionContextShared},
	} {
		msg := agent.Message{Role: "assistant", Content: item.content, SessionContext: item.scope, Timestamp: time.Unix(int64(3-i), 0)}
		require.NoError(t, store.SaveMessage(ctx, root.SessionID, &msg, false))
		seq, err := strconv.ParseInt(msg.ID, 10, 64)
		require.NoError(t, err)
		ids = append(ids, seq)
	}
	require.NoError(t, store.FoldMessages(ctx, root.SessionID, ids, 1, "summary could contain private"))
	_, err = store.LoadMessagesFromParentSession(ctx, child.SessionID)
	require.ErrorIs(t, err, agent.ErrProjectSessionConflict)
	messages, err := store.LoadMessagesFromParentSession(agent.WithProjectExecution(ctx, child), child.SessionID)
	require.NoError(t, err)
	require.Len(t, messages, 2)
	require.Equal(t, "coordinator", messages[0].Content)
	require.Equal(t, "shared", messages[1].Content)
	require.Error(t, store.DeleteSession(ctx, root.SessionID))
	got, err = store.GetProjectSession(ctx, id, child.SessionID)
	require.NoError(t, err)
	require.Equal(t, child, *got)
	other := ContextWithUserID(context.Background(), "owner-"+uuid.NewString())
	_, err = store.GetProjectSession(other, id, child.SessionID)
	require.ErrorIs(t, err, agent.ErrProjectSessionNotFound)
	_, err = store.GetProjectSession(ctx, "another-store", child.SessionID)
	require.ErrorIs(t, err, agent.ErrProjectSessionStoreMismatch)
}
