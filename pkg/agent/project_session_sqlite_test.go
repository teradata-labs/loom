// Copyright 2026 Teradata
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
package agent

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/teradata-labs/loom/pkg/observability"
)

func TestSQLiteProjectSessions(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "sessions.db")
	store, err := NewSessionStore(path, observability.NewNoOpTracer())
	require.NoError(t, err)
	defer func() { _ = store.Close() }()
	require.NoError(t, store.InitializeProjectSessions(ctx))
	id, err := store.ProjectSessionStoreID(ctx)
	require.NoError(t, err)
	root := ProjectSessionRecord{StoreID: id, SessionID: "root", ProjectID: "project", AgentID: "agent"}
	got, err := store.CreateProjectSession(ctx, root)
	require.NoError(t, err)
	require.Equal(t, root, *got)
	got, err = store.CreateProjectSession(ctx, root)
	require.NoError(t, err)
	require.Equal(t, root, *got)
	changed := root
	changed.Name = "different"
	_, err = store.CreateProjectSession(ctx, changed)
	require.ErrorIs(t, err, ErrProjectSessionConflict)
	otherRoot := root
	otherRoot.SessionID = "other-root"
	_, err = store.CreateProjectSession(ctx, otherRoot)
	require.ErrorIs(t, err, ErrProjectSessionConflict)
	child := ProjectSessionRecord{StoreID: id, SessionID: "child", ProjectID: "project", ParentSessionID: "root", AgentID: "helper"}
	_, err = store.CreateProjectSession(ctx, child)
	require.NoError(t, err)
	loaded, err := store.LoadSession(ctx, child.SessionID)
	require.NoError(t, err)
	require.Equal(t, root.SessionID, loaded.ParentSessionID)
	err = store.DeleteSession(ctx, root.SessionID)
	require.Error(t, err)
	require.NoError(t, store.Close())

	store, err = NewSessionStore(path, observability.NewNoOpTracer())
	require.NoError(t, err)
	defer store.Close()
	sameID, err := store.ProjectSessionStoreID(ctx)
	require.NoError(t, err)
	require.Equal(t, id, sameID)
	got, err = store.GetProjectSession(ctx, id, child.SessionID)
	require.NoError(t, err)
	require.Equal(t, child, *got)
	_, err = store.GetProjectSession(ctx, "another-store", child.SessionID)
	require.ErrorIs(t, err, ErrProjectSessionStoreMismatch)
	wrongProject := child
	wrongProject.SessionID = "wrong-project"
	wrongProject.ProjectID = "another-project"
	_, err = store.CreateProjectSession(ctx, wrongProject)
	require.ErrorIs(t, err, ErrProjectSessionConflict)
}
