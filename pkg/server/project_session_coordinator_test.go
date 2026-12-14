// Copyright 2026 Teradata
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
package server

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/agent"
	"github.com/teradata-labs/loom/pkg/observability"
	"github.com/teradata-labs/loom/pkg/shuttle/builtin"
	"go.uber.org/zap/zaptest"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestProjectTurnRejectsWorkflowCoordinator(t *testing.T) {
	ctx := context.Background()
	store, err := agent.NewSessionStore(filepath.Join(t.TempDir(), "sessions.db"), observability.NewNoOpTracer())
	require.NoError(t, err)
	defer func() { require.NoError(t, store.Close()) }()
	require.NoError(t, store.InitializeProjectSessions(ctx))
	registry, _, dir := newDeploymentRegistry(t)
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "agents"), 0700))
	require.NoError(t, agent.SaveAgentConfig(&loomv1.AgentConfig{
		Name: "coordinator", Metadata: map[string]string{"role": "coordinator", "workflow": "workflow"},
	}, filepath.Join(dir, "agents", "coordinator.yaml")))
	require.NoError(t, registry.LoadAgents(ctx))
	ag := agent.NewAgent(&mockBackend{}, &mockLLMProvider{responses: []string{"ok"}},
		agent.WithName("coordinator"), agent.WithMemory(agent.NewMemoryWithStore(store)))
	srv := NewMultiAgentServer(map[string]*agent.Agent{"default": ag}, store)
	srv.SetAgentRegistry(registry)
	caps, err := projectCapabilities(ctx, store)
	require.NoError(t, err)
	_, err = createProjectSession(ctx, store, &loomv1.CreateProjectSessionRequest{
		StoreId: caps.StoreId, SessionId: "root", ProjectId: "project", AgentId: ag.GetID(),
	})
	require.NoError(t, err)
	err = srv.prepareProjectTurn(ctx, &loomv1.ProjectWeaveRequest{
		StoreId: caps.StoreId, PathSessionId: "root", SessionId: "root", ProjectId: "project",
		Request: &loomv1.WeaveRequest{SessionId: "root", Query: "hello"},
	})
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	require.Contains(t, err.Error(), "workflow coordinators")
}

func TestScopedSpawnUsesInitiatingProject(t *testing.T) {
	ctx := context.Background()
	store, err := agent.NewSessionStore(filepath.Join(t.TempDir(), "sessions.db"), observability.NewNoOpTracer())
	require.NoError(t, err)
	defer func() { require.NoError(t, store.Close()) }()
	require.NoError(t, store.InitializeProjectSessions(ctx))
	logger := zaptest.NewLogger(t)
	registry, err := agent.NewRegistry(agent.RegistryConfig{
		ConfigDir: t.TempDir(), DBPath: ":memory:", Logger: logger,
		LLMProvider: &replyingLLM{}, SessionStore: store,
	})
	require.NoError(t, err)
	defer func() { require.NoError(t, registry.Close()) }()
	registry.RegisterConfig(&loomv1.AgentConfig{Name: "helper"})
	srv := NewMultiAgentServer(nil, store)
	srv.registry, srv.logger = registry, logger
	defer func() { require.NoError(t, srv.ShutdownBackgroundWorkers(ctx)) }()
	id, err := store.ProjectSessionStoreID(ctx)
	require.NoError(t, err)
	parent := agent.ProjectSessionRecord{StoreID: id, ProjectID: "project", SessionID: "parent", AgentID: "parent-agent"}
	_, err = store.CreateProjectSession(ctx, parent)
	require.NoError(t, err)
	scoped := agent.WithProjectExecution(ctx, parent)
	req := &builtin.SpawnSubAgentRequest{ParentSessionID: parent.SessionID, ParentAgentID: parent.AgentID, AgentID: "helper"}
	_, err = srv.SpawnSubAgent(ctx, req)
	require.Error(t, err, "legacy callers must not spawn under a project session")
	bad := *req
	bad.ParentSessionID = "another-parent"
	_, err = srv.SpawnSubAgent(scoped, &bad)
	require.Error(t, err)

	result, err := srv.SpawnSubAgent(scoped, req)
	require.NoError(t, err)
	t.Cleanup(func() { srv.cleanupSpawnedAgentsByParent(parent.SessionID) })
	child, err := store.GetProjectSession(ctx, id, result.SessionID)
	require.NoError(t, err)
	require.Equal(t, parent.ProjectID, child.ProjectID)
	require.Equal(t, parent.SessionID, child.ParentSessionID)
	srv.spawnedAgentsMu.RLock()
	spawned := srv.spawnedAgents[result.SessionID]
	srv.spawnedAgentsMu.RUnlock()
	require.NotNil(t, spawned)
	carried, ok := agent.ProjectExecution(spawned.runCtx)
	require.True(t, ok)
	require.Equal(t, *child, carried)

	task := *req
	task.InitialMessage = "do the task"
	completed, err := srv.SpawnSubAgent(scoped, &task)
	require.NoError(t, err)
	require.Equal(t, "completed", completed.Status)
	require.NotEmpty(t, completed.Output)
	taskChild, err := store.GetProjectSession(ctx, id, completed.SessionID)
	require.NoError(t, err)
	require.Equal(t, parent.ProjectID, taskChild.ProjectID)
	require.Equal(t, parent.SessionID, taskChild.ParentSessionID)
	persisted, err := store.LoadSession(ctx, completed.SessionID)
	require.NoError(t, err)
	require.NotEmpty(t, persisted.Messages)
}
