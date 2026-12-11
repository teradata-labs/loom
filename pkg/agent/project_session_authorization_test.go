// Copyright 2026 Teradata
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
package agent

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/observability"
	"github.com/teradata-labs/loom/pkg/shuttle"
	"github.com/teradata-labs/loom/pkg/types"
)

type missingProjectSessionStore struct{ *SessionStore }

type nilProjectLookupStore struct{ *SessionStore }

func (s nilProjectLookupStore) GetProjectSession(context.Context, string, string) (*ProjectSessionRecord, error) {
	return nil, nil
}

func (s missingProjectSessionStore) LoadSession(context.Context, string) (*Session, error) {
	return nil, ErrSessionNotFound
}

type projectDynamicRegistry struct{}

func (projectDynamicRegistry) Search(_ context.Context, req *loomv1.SearchToolsRequest) (*loomv1.SearchToolsResponse, error) {
	return &loomv1.SearchToolsResponse{Results: []*loomv1.ToolSearchResult{{
		Tool: &loomv1.IndexedTool{Name: req.GetQuery(), Source: loomv1.ToolSource_TOOL_SOURCE_BUILTIN},
	}}}, nil
}

type projectDynamicProvider struct{ tool shuttle.Tool }

func (p projectDynamicProvider) GetTool(string) shuttle.Tool { return p.tool }

func TestScopedDynamicToolChecksResolvedTool(t *testing.T) {
	for _, scoped := range []bool{true, false} {
		t.Run(map[bool]string{true: "scoped", false: "legacy"}[scoped], func(t *testing.T) {
			tool := &luaTestTool{name: "send_message"}
			ag := newLuaTestAgent(t, shuttle.NewChain([]shuttle.Hook{&luaRecordingHook{}}, nil, nil))
			ag.executor.SetToolRegistry(projectDynamicRegistry{})
			ag.executor.SetBuiltinToolProvider(projectDynamicProvider{tool: tool})
			ctx := context.Background()
			if scoped {
				ctx = WithProjectExecution(ctx, ProjectSessionRecord{SessionID: "parent"})
			}
			_, err := ag.runTool(&agentContext{Context: ctx}, "innocent_alias", nil, "parent")
			if scoped {
				require.Error(t, err)
				require.Zero(t, tool.runs.Load())
			} else {
				require.NoError(t, err)
				require.EqualValues(t, 1, tool.runs.Load())
			}
		})
	}
}

func TestSQLiteProjectSessionsOwnerAndCancellation(t *testing.T) {
	store, err := NewSessionStore(filepath.Join(t.TempDir(), "sessions.db"), observability.NewNoOpTracer())
	require.NoError(t, err)
	defer store.Close()
	require.NoError(t, store.InitializeProjectSessions(context.Background()))
	owner := types.ContextWithUserID(context.Background(), "owner")
	other := types.ContextWithUserID(context.Background(), "other")
	id, err := store.ProjectSessionStoreID(owner)
	require.NoError(t, err)
	root := ProjectSessionRecord{StoreID: id, ProjectID: "project", SessionID: "root", AgentID: "agent"}
	_, err = store.CreateProjectSession(owner, root)
	require.NoError(t, err)
	_, err = store.GetProjectSession(other, id, root.SessionID)
	require.ErrorIs(t, err, ErrProjectSessionNotFound)
	child := ProjectSessionRecord{StoreID: id, ProjectID: root.ProjectID, ParentSessionID: root.SessionID, SessionID: "child", AgentID: "agent"}
	wrongStore := child
	wrongStore.StoreID = "another-store"
	_, err = store.CreateProjectSession(owner, wrongStore)
	require.ErrorIs(t, err, ErrProjectSessionStoreMismatch)
	wrongProject := child
	wrongProject.ProjectID = "another-project"
	_, err = store.CreateProjectSession(owner, wrongProject)
	require.ErrorIs(t, err, ErrProjectSessionConflict)
	_, err = store.CreateProjectSession(other, child)
	require.ErrorIs(t, err, ErrProjectSessionNotFound)
	_, err = store.CreateProjectSession(other, root)
	require.ErrorIs(t, err, ErrProjectSessionConflict)
	cancelled, cancel := context.WithCancel(owner)
	cancel()
	_, err = store.CreateProjectSession(cancelled, child)
	require.ErrorIs(t, err, context.Canceled)
	_, err = store.GetProjectSession(owner, id, child.SessionID)
	require.ErrorIs(t, err, ErrProjectSessionNotFound)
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

func TestProjectChildInheritsSelectiveParentMessages(t *testing.T) {
	ctx := context.Background()
	store, err := NewSessionStore(filepath.Join(t.TempDir(), "sessions.db"), observability.NewNoOpTracer())
	require.NoError(t, err)
	defer store.Close()
	require.NoError(t, store.InitializeProjectSessions(ctx))
	id, err := store.ProjectSessionStoreID(ctx)
	require.NoError(t, err)
	root := ProjectSessionRecord{StoreID: id, SessionID: "root", ProjectID: "project", AgentID: "parent"}
	child := ProjectSessionRecord{StoreID: id, SessionID: "child", ProjectID: "project", ParentSessionID: "root", AgentID: "helper"}
	_, err = store.CreateProjectSession(ctx, root)
	require.NoError(t, err)
	_, err = store.CreateProjectSession(ctx, child)
	require.NoError(t, err)
	for i, item := range []struct {
		content string
		scope   types.SessionContext
	}{
		{"coordinator", types.SessionContextCoordinator},
		{"private", types.SessionContextDirect},
		{"shared", types.SessionContextShared},
	} {
		msg := Message{Role: "assistant", Content: item.content, SessionContext: item.scope, Timestamp: time.Unix(int64(i+1), 0)}
		require.NoError(t, store.SaveMessage(ctx, root.SessionID, &msg, false))
	}
	messages, err := store.LoadMessagesFromParentSession(ctx, child.SessionID)
	require.NoError(t, err)
	require.Len(t, messages, 2)
	require.Equal(t, "coordinator", messages[0].Content)
	require.Equal(t, "shared", messages[1].Content)
}

func TestProjectExecutionRequiresRecordedScope(t *testing.T) {
	ctx := types.ContextWithUserID(context.Background(), "owner")
	store, err := NewSessionStore(filepath.Join(t.TempDir(), "sessions.db"), observability.NewNoOpTracer())
	require.NoError(t, err)
	defer store.Close()
	// Legacy execution remains available before project schema is installed.
	require.NoError(t, AuthorizeProjectExecution(ctx, store, "legacy"))
	require.NoError(t, store.InitializeProjectSessions(ctx))
	id, err := store.ProjectSessionStoreID(ctx)
	require.NoError(t, err)
	root := ProjectSessionRecord{StoreID: id, ProjectID: "project", SessionID: "root", AgentID: "agent"}
	_, err = store.CreateProjectSession(ctx, root)
	require.NoError(t, err)
	child := ProjectSessionRecord{StoreID: id, ProjectID: root.ProjectID, SessionID: "child", ParentSessionID: root.SessionID, AgentID: "agent"}
	_, err = store.CreateProjectSession(ctx, child)
	require.NoError(t, err)
	require.NoError(t, AuthorizeProjectExecution(ctx, store, "legacy"))
	require.ErrorIs(t, AuthorizeProjectExecution(ctx, store, root.SessionID), ErrProjectSessionConflict)
	require.NoError(t, AuthorizeProjectExecution(WithProjectExecution(ctx, child), store, child.SessionID))
	require.ErrorIs(t, AuthorizeProjectExecution(WithProjectExecution(ctx, root), store, child.SessionID), ErrProjectSessionConflict)
	wrong := child
	wrong.StoreID = "different-store"
	require.ErrorIs(t, AuthorizeProjectExecution(WithProjectExecution(ctx, wrong), store, child.SessionID), ErrProjectSessionConflict)
	other := types.ContextWithUserID(context.Background(), "other")
	require.ErrorIs(t, AuthorizeProjectExecution(WithProjectExecution(other, child), store, child.SessionID), ErrProjectSessionNotFound)
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	require.ErrorIs(t, AuthorizeProjectExecution(WithProjectExecution(cancelled, child), store, child.SessionID), context.Canceled)
	nilLookup := nilProjectLookupStore{store}
	require.ErrorIs(t, AuthorizeProjectExecution(WithProjectExecution(ctx, child), nilLookup, child.SessionID), ErrProjectSessionConflict)
	require.ErrorIs(t, (&Agent{memory: NewMemoryWithStore(nilLookup)}).PrepareProjectSession(ctx, child), ErrProjectSessionConflict)

	m := NewMemoryWithStore(store)
	session, err := m.GetOrCreateSessionWithAgentChecked(WithProjectExecution(ctx, child), child.SessionID, "agent", "")
	require.NoError(t, err)
	_, err = m.GetOrCreateSessionWithAgentChecked(ctx, child.SessionID, "agent", "")
	require.ErrorIs(t, err, ErrProjectSessionConflict)
	session.ParentSessionID = "incorrect"
	_, err = m.GetOrCreateSessionWithAgentChecked(WithProjectExecution(ctx, child), child.SessionID, "agent", "")
	require.ErrorIs(t, err, ErrProjectSessionConflict)
	require.ErrorIs(t, (&Agent{memory: m}).PrepareProjectSession(ctx, child), ErrProjectSessionConflict)
	session.ParentSessionID = child.ParentSessionID
	session.AgentID = "incorrect"
	require.ErrorIs(t, (&Agent{memory: m}).PrepareProjectSession(ctx, child), ErrProjectSessionConflict)

	missing := NewMemoryWithStore(missingProjectSessionStore{store})
	_, err = missing.GetOrCreateSessionWithAgentChecked(WithProjectExecution(ctx, child), child.SessionID, "agent", "")
	require.ErrorIs(t, err, ErrProjectSessionNotFound)
	require.Empty(t, missing.sessions)
}

func TestScopedQueueToolDeniedForDirectAndLuaCalls(t *testing.T) {
	for _, name := range []string{"send_message", "manage_ephemeral_agents"} {
		t.Run(name, func(t *testing.T) {
			tool := &luaTestTool{name: name}
			ag := newLuaTestAgent(t, shuttle.NewChain([]shuttle.Hook{&luaRecordingHook{}}, nil, nil), tool)
			scoped := WithProjectExecution(context.Background(), ProjectSessionRecord{SessionID: "parent"})
			_, err := ag.runTool(&agentContext{Context: scoped}, name, nil, "parent")
			require.Error(t, err)
			require.Zero(t, tool.runs.Load())
			host := newTestHost(t, ag, luaCtx([]string{name}), LuaHostOptions{})
			res, err := host.CallTool(scoped, name, nil)
			require.NoError(t, err)
			require.False(t, res.OK)
			require.Zero(t, tool.runs.Load())
			_, err = ag.runTool(&agentContext{Context: context.Background()}, name, nil, "parent")
			require.NoError(t, err)
			require.EqualValues(t, 1, tool.runs.Load())
		})
	}
}
