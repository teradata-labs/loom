// Copyright 2026 Teradata
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
package postgres

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/teradata-labs/loom/pkg/agent"
	"github.com/teradata-labs/loom/pkg/observability"
)

func TestPostgresProjectSessionsOwnerAndCancellation(t *testing.T) {
	admin := projectMigratedAdminPool(t)
	store := NewSessionStore(rlsSubjectPool(t, admin), observability.NewNoOpTracer(), nil)
	owner := ContextWithUserID(context.Background(), "owner-"+uuid.NewString())
	other := ContextWithUserID(context.Background(), "other-"+uuid.NewString())
	id, err := store.ProjectSessionStoreID(owner)
	require.NoError(t, err)
	root := agent.ProjectSessionRecord{StoreID: id, ProjectID: uuid.NewString(), SessionID: uuid.NewString(), AgentID: "agent"}
	_, err = store.CreateProjectSession(owner, root)
	require.NoError(t, err)
	_, err = store.GetProjectSession(other, id, root.SessionID)
	require.ErrorIs(t, err, agent.ErrProjectSessionNotFound)
	child := agent.ProjectSessionRecord{StoreID: id, ProjectID: root.ProjectID, ParentSessionID: root.SessionID, SessionID: uuid.NewString(), AgentID: "agent"}
	wrongStore := child
	wrongStore.StoreID = "another-store"
	_, err = store.CreateProjectSession(owner, wrongStore)
	require.ErrorIs(t, err, agent.ErrProjectSessionStoreMismatch)
	wrongProject := child
	wrongProject.ProjectID = uuid.NewString()
	_, err = store.CreateProjectSession(owner, wrongProject)
	require.ErrorIs(t, err, agent.ErrProjectSessionConflict)
	_, err = store.CreateProjectSession(other, child)
	require.ErrorIs(t, err, agent.ErrProjectSessionNotFound)
	_, err = store.CreateProjectSession(other, root)
	require.ErrorIs(t, err, agent.ErrProjectSessionConflict)
	cancelled, cancel := context.WithCancel(owner)
	cancel()
	_, err = store.CreateProjectSession(cancelled, child)
	require.ErrorIs(t, err, context.Canceled)
	_, err = store.GetProjectSession(owner, id, child.SessionID)
	require.ErrorIs(t, err, agent.ErrProjectSessionNotFound)
	_, err = store.CreateProjectSession(owner, child)
	require.NoError(t, err)
	loaded, err := store.LoadSession(owner, child.SessionID)
	require.NoError(t, err)
	loaded.ParentSessionID = ""
	require.Error(t, store.SaveSession(owner, loaded))
	require.Error(t, store.DeleteSession(owner, root.SessionID))
	got, err := store.GetProjectSession(owner, id, child.SessionID)
	require.NoError(t, err)
	require.Equal(t, root.SessionID, got.ParentSessionID)
}
