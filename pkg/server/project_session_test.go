// Copyright 2026 Teradata
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
package server

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/agent"
	"github.com/teradata-labs/loom/pkg/communication"
	"github.com/teradata-labs/loom/pkg/observability"
	"github.com/teradata-labs/loom/pkg/shuttle/builtin"
	"github.com/teradata-labs/loom/pkg/types"
	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type nilProjectServerStore struct{ *agent.SessionStore }

func (s nilProjectServerStore) GetProjectSession(context.Context, string, string) (*agent.ProjectSessionRecord, error) {
	return nil, nil
}

func TestProjectSessionServers(t *testing.T) {
	for _, multi := range []bool{false, true} {
		name := "single"
		if multi {
			name = "multi"
		}

		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			store, err := agent.NewSessionStore(filepath.Join(t.TempDir(), "sessions.db"), observability.NewNoOpTracer())
			require.NoError(t, err)
			defer func() { require.NoError(t, store.Close()) }()
			require.NoError(t, store.InitializeProjectSessions(ctx))
			ag := agent.NewAgent(&mockBackend{}, &mockLLMProvider{responses: []string{"ok"}}, agent.WithMemory(agent.NewMemoryWithStore(store)))
			var svc loomv1.LoomServiceServer
			if multi {
				svc = NewMultiAgentServer(map[string]*agent.Agent{"default": ag}, store)
			} else {
				svc = NewServer(ag, store)
			}
			_, err = svc.GetProjectSessionCapabilities(ctx, &loomv1.GetProjectSessionCapabilitiesRequest{})
			require.Equal(t, codes.Unimplemented, status.Code(err))
			caps, err := projectCapabilities(ctx, store)
			require.NoError(t, err)
			require.EqualValues(t, 1, caps.Version)
			root := &loomv1.CreateProjectSessionRequest{StoreId: caps.StoreId, SessionId: "root", ProjectId: "project", AgentId: ag.GetID()}
			_, err = svc.CreateProjectSession(ctx, root)
			require.Equal(t, codes.Unimplemented, status.Code(err))
			got, err := createProjectSession(ctx, store, root)
			require.NoError(t, err)
			require.Equal(t, "root", got.SessionId)
			_, err = createProjectSession(ctx, store, root)
			require.NoError(t, err)
			child := &loomv1.CreateProjectSessionRequest{StoreId: caps.StoreId, SessionId: "child", ProjectId: "project", ParentSessionId: "root", AgentId: ag.GetID()}
			_, err = createProjectSession(ctx, store, child)
			require.NoError(t, err)
			_, err = svc.GetProjectSession(ctx, &loomv1.GetProjectSessionRequest{StoreId: caps.StoreId, SessionId: "child"})
			require.Equal(t, codes.Unimplemented, status.Code(err))
			got, err = getProjectSession(ctx, store, &loomv1.GetProjectSessionRequest{StoreId: caps.StoreId, SessionId: "child"})
			require.NoError(t, err)
			require.Equal(t, "root", got.ParentSessionId)
			_, err = getProjectSession(ctx, store, &loomv1.GetProjectSessionRequest{StoreId: "wrong", SessionId: "child"})
			require.Equal(t, codes.FailedPrecondition, status.Code(err))

			turn := &loomv1.ProjectWeaveRequest{
				StoreId: caps.StoreId, PathSessionId: "child", SessionId: "child",
				ProjectId: "project", ParentSessionId: "root",
				Request: &loomv1.WeaveRequest{SessionId: "child", Query: "hello"},
			}

			_, err = svc.ProjectWeave(ctx, turn)
			require.Equal(t, codes.Unimplemented, status.Code(err))
			stream := &mockStreamWeaveServer{ctx: ctx}
			require.Equal(t, codes.Unimplemented, status.Code(svc.StreamProjectWeave(turn, stream)))
			require.Empty(t, stream.messages)
			_, err = projectTurnRecord(ctx, store, turn)
			require.NoError(t, err)
			_, err = projectTurnRecord(ctx, nilProjectServerStore{store}, turn)
			require.Equal(t, codes.NotFound, status.Code(err))
			turn.PathSessionId = "other"
			_, err = projectTurnRecord(ctx, store, turn)
			require.Equal(t, codes.InvalidArgument, status.Code(err))
			turn.PathSessionId = "child"
			turn.ParentSessionId = ""
			_, err = projectTurnRecord(ctx, store, turn)
			require.Equal(t, codes.FailedPrecondition, status.Code(err))
			turn.ParentSessionId = "root"
			turn.Request.SessionId = "other"
			_, err = projectTurnRecord(ctx, store, turn)
			require.Equal(t, codes.InvalidArgument, status.Code(err))
			turn.Request.SessionId = "child"
			turn.ProjectId = "other"
			_, err = projectTurnRecord(ctx, store, turn)
			require.Equal(t, codes.FailedPrecondition, status.Code(err))
			turn.ProjectId = "project"
			turn.StoreId = "other"
			_, err = projectTurnRecord(ctx, store, turn)
			require.Equal(t, codes.FailedPrecondition, status.Code(err))
			turn.StoreId = caps.StoreId
			cancelled, cancel := context.WithCancel(ctx)
			cancel()
			_, err = projectTurnRecord(cancelled, store, turn)
			require.Equal(t, codes.Canceled, status.Code(err))
			_, cached := ag.GetSession("child")
			require.False(t, cached)
		})
	}
}

func TestProjectTurnRejectsUnsafeHelperPathsWithoutChangingLegacyTurns(t *testing.T) {
	for _, mode := range []string{"queue", "spawn-config", "registered-spawn-tool"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			store, err := agent.NewSessionStore(filepath.Join(t.TempDir(), "sessions.db"), observability.NewNoOpTracer())
			require.NoError(t, err)
			defer func() { require.NoError(t, store.Close()) }()
			require.NoError(t, store.InitializeProjectSessions(ctx))
			ag := agent.NewAgent(&mockBackend{}, &mockLLMProvider{responses: []string{"ok"}}, agent.WithMemory(agent.NewMemoryWithStore(store)))
			srv := NewMultiAgentServer(map[string]*agent.Agent{"default": ag}, store)
			caps, err := projectCapabilities(ctx, store)
			require.NoError(t, err)
			_, err = createProjectSession(ctx, store, &loomv1.CreateProjectSessionRequest{
				StoreId: caps.StoreId, SessionId: "root", ProjectId: "project", AgentId: ag.GetID(),
			})
			require.NoError(t, err)

			switch mode {
			case "queue":
				queue, err := communication.NewMessageQueue(":memory:", observability.NewNoOpTracer(), zap.NewNop())
				require.NoError(t, err)
				defer func() { require.NoError(t, queue.Close()) }()
				require.NoError(t, srv.ConfigureCommunication(nil, queue, nil, nil, nil, zap.NewNop()))
			case "spawn-config":
				srv.SetAgentSpawnEnabled(ag.GetID(), true)
			case "registered-spawn-tool":
				ag.RegisterTool(builtin.NewManageEphemeralAgentsTool(srv, "previous-session", ag.GetID()))
			}

			turn := &loomv1.ProjectWeaveRequest{
				StoreId: caps.StoreId, PathSessionId: "root", SessionId: "root", ProjectId: "project",
				Request: &loomv1.WeaveRequest{SessionId: "root", Query: "hello"},
			}
			err = srv.prepareProjectTurn(ctx, turn)
			require.Equal(t, codes.FailedPrecondition, status.Code(err))
			stream := &mockStreamWeaveServer{ctx: ctx}
			_, err = srv.ProjectWeave(ctx, turn)
			require.Equal(t, codes.Unimplemented, status.Code(err))
			err = srv.StreamProjectWeave(turn, stream)
			require.Equal(t, codes.Unimplemented, status.Code(err))
			require.Empty(t, stream.messages)
			_, ok := ag.GetSession("root")
			require.False(t, ok)

			response, err := srv.Weave(ctx, &loomv1.WeaveRequest{SessionId: "legacy", Query: "hello"})
			require.NoError(t, err)
			require.Equal(t, "legacy", response.SessionId)
			legacyStream := &mockStreamWeaveServer{ctx: ctx}
			require.NoError(t, srv.StreamWeave(&loomv1.WeaveRequest{SessionId: "legacy", Query: "hello"}, legacyStream))
			require.NotEmpty(t, legacyStream.messages)
		})
	}
}

func TestLegacyRecoveryRejectsProjectSession(t *testing.T) {
	ctx := context.Background()
	store, err := agent.NewSessionStore(filepath.Join(t.TempDir(), "sessions.db"), observability.NewNoOpTracer())
	require.NoError(t, err)
	defer func() { require.NoError(t, store.Close()) }()
	require.NoError(t, store.InitializeProjectSessions(ctx))
	ag := agent.NewAgent(&mockBackend{}, &mockLLMProvider{responses: []string{"ok"}}, agent.WithMemory(agent.NewMemoryWithStore(store)))
	srv := NewMultiAgentServer(map[string]*agent.Agent{ag.GetID(): ag}, store)
	id, err := store.ProjectSessionStoreID(ctx)
	require.NoError(t, err)
	_, err = store.CreateProjectSession(ctx, agent.ProjectSessionRecord{
		StoreID: id, SessionID: "root", ProjectID: "project", AgentID: ag.GetID(),
	})
	require.NoError(t, err)
	_, err = srv.ResumeSession(ctx, &loomv1.ResumeSessionRequest{SessionId: "root"})
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	_, err = srv.ResolveExecutionGap(ctx, &loomv1.ResolveExecutionGapRequest{
		SessionId: "root", Outcome: loomv1.ExecutionGapOutcome_EXECUTION_GAP_OUTCOME_FAILED,
	})
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
}

func TestProjectRecoveryQualification(t *testing.T) {
	for _, multi := range []bool{false, true} {
		t.Run(map[bool]string{false: "single", true: "multi"}[multi], func(t *testing.T) {
			ctx := context.Background()
			store, err := agent.NewSessionStore(filepath.Join(t.TempDir(), "sessions.db"), observability.NewNoOpTracer())
			require.NoError(t, err)
			defer func() { require.NoError(t, store.Close()) }()
			require.NoError(t, store.InitializeProjectSessions(ctx))
			ag := agent.NewAgent(&mockBackend{}, &mockLLMProvider{responses: []string{"ok"}}, agent.WithMemory(agent.NewMemoryWithStore(store)))
			var svc loomv1.LoomServiceServer
			var prepare interface {
				projectRecoveryContext(context.Context, *loomv1.ProjectExecutionScope, string) (context.Context, error)
			}
			if multi {
				s := NewMultiAgentServer(map[string]*agent.Agent{ag.GetID(): ag}, store)
				svc, prepare = s, s
			} else {
				s := NewServer(ag, store)
				svc, prepare = s, s
			}
			id, err := store.ProjectSessionStoreID(ctx)
			require.NoError(t, err)
			root := agent.ProjectSessionRecord{StoreID: id, SessionID: "root", ProjectID: "project", AgentID: ag.GetID()}
			child := agent.ProjectSessionRecord{StoreID: id, SessionID: "child", ProjectID: "project", ParentSessionID: "root", AgentID: ag.GetID()}
			_, err = store.CreateProjectSession(ctx, root)
			require.NoError(t, err)
			_, err = store.CreateProjectSession(ctx, child)
			require.NoError(t, err)
			scope := &loomv1.ProjectExecutionScope{StoreId: id, SessionId: "child", PathSessionId: "child", ProjectId: "project", ParentSessionId: "root"}
			_, err = svc.ProjectResumeSession(ctx, &loomv1.ProjectResumeSessionRequest{Scope: scope, Request: &loomv1.ResumeSessionRequest{SessionId: "child"}})
			require.Equal(t, codes.Unimplemented, status.Code(err))
			_, err = svc.ProjectResolveExecutionGap(ctx, &loomv1.ProjectResolveExecutionGapRequest{Scope: scope, Request: &loomv1.ResolveExecutionGapRequest{SessionId: "child"}})
			require.Equal(t, codes.Unimplemented, status.Code(err))
			_, err = prepare.projectRecoveryContext(ctx, scope, "other")
			require.Equal(t, codes.InvalidArgument, status.Code(err))
			scope.PathSessionId = "other"
			_, err = prepare.projectRecoveryContext(ctx, scope, "child")
			require.Equal(t, codes.InvalidArgument, status.Code(err))
			scope.PathSessionId = "child"
			scope.ParentSessionId = ""
			_, err = prepare.projectRecoveryContext(ctx, scope, "child")
			require.Equal(t, codes.FailedPrecondition, status.Code(err))
			scope.ParentSessionId = "root"
			scope.StoreId = "wrong"
			_, err = prepare.projectRecoveryContext(ctx, scope, "child")
			require.Equal(t, codes.FailedPrecondition, status.Code(err))
			scope.StoreId = id
			scope.ProjectId = "wrong"
			_, err = prepare.projectRecoveryContext(ctx, scope, "child")
			require.Equal(t, codes.FailedPrecondition, status.Code(err))
			scope.ProjectId = "project"
			_, err = prepare.projectRecoveryContext(types.ContextWithUserID(ctx, "other-owner"), scope, "child")
			require.Equal(t, codes.NotFound, status.Code(err))
			cancelled, cancel := context.WithCancel(ctx)
			cancel()
			_, err = prepare.projectRecoveryContext(cancelled, scope, "child")
			require.Equal(t, codes.Canceled, status.Code(err))
			scoped, err := prepare.projectRecoveryContext(ctx, scope, "child")
			require.NoError(t, err)
			got, ok := agent.ProjectExecution(scoped)
			require.True(t, ok)
			require.Equal(t, child, got)
		})
	}
}

func TestSingleServerRejectsProjectSessionInDifferentAgentStore(t *testing.T) {
	ctx := context.Background()
	store, err := agent.NewSessionStore(filepath.Join(t.TempDir(), "server.db"), observability.NewNoOpTracer())
	require.NoError(t, err)
	defer func() { require.NoError(t, store.Close()) }()
	require.NoError(t, store.InitializeProjectSessions(ctx))
	agentStore, err := agent.NewSessionStore(filepath.Join(t.TempDir(), "agent.db"), observability.NewNoOpTracer())
	require.NoError(t, err)
	defer func() { require.NoError(t, agentStore.Close()) }()
	ag := agent.NewAgent(&mockBackend{}, &mockLLMProvider{responses: []string{"ok"}}, agent.WithMemory(agent.NewMemoryWithStore(agentStore)))
	srv := NewServer(ag, store)
	id, err := store.ProjectSessionStoreID(ctx)
	require.NoError(t, err)
	root := agent.ProjectSessionRecord{StoreID: id, SessionID: "root", ProjectID: "project", AgentID: ag.GetID()}
	_, err = store.CreateProjectSession(ctx, root)
	require.NoError(t, err)
	req := &loomv1.WeaveRequest{SessionId: root.SessionID, Query: "hello"}
	_, err = srv.Weave(ctx, req)
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	stream := &mockStreamWeaveServer{ctx: ctx}
	require.Equal(t, codes.FailedPrecondition, status.Code(srv.StreamWeave(req, stream)))
	require.Empty(t, stream.messages)
	_, err = srv.Weave(agent.WithProjectExecution(ctx, root), req)
	require.Error(t, err)
	_, cached := ag.GetSession(root.SessionID)
	require.False(t, cached)
}

func TestScopedTurnPathsOnBothServers(t *testing.T) {
	for _, multi := range []bool{false, true} {
		t.Run(map[bool]string{false: "single", true: "multi"}[multi], func(t *testing.T) {
			ctx := context.Background()
			store, err := agent.NewSessionStore(filepath.Join(t.TempDir(), "sessions.db"), observability.NewNoOpTracer())
			require.NoError(t, err)
			defer func() { require.NoError(t, store.Close()) }()
			require.NoError(t, store.InitializeProjectSessions(ctx))
			ag := agent.NewAgent(&mockBackend{}, &mockLLMProvider{responses: []string{"unary", "stream"}}, agent.WithMemory(agent.NewMemoryWithStore(store)))
			var svc loomv1.LoomServiceServer
			if multi {
				svc = NewMultiAgentServer(map[string]*agent.Agent{ag.GetID(): ag}, store)
			} else {
				svc = NewServer(ag, store)
			}
			id, err := store.ProjectSessionStoreID(ctx)
			require.NoError(t, err)
			root := agent.ProjectSessionRecord{StoreID: id, SessionID: "root", ProjectID: "project", AgentID: ag.GetID()}
			_, err = store.CreateProjectSession(ctx, root)
			require.NoError(t, err)
			require.NoError(t, ag.PrepareProjectSession(ctx, root))
			req := &loomv1.WeaveRequest{SessionId: root.SessionID, Query: "hello"}
			_, err = svc.Weave(ctx, req)
			require.Equal(t, codes.FailedPrecondition, status.Code(err))
			scoped := agent.WithProjectExecution(ctx, root)
			response, err := svc.Weave(scoped, req)
			require.NoError(t, err)
			require.Equal(t, root.SessionID, response.GetSessionId())
			stream := &mockStreamWeaveServer{ctx: scoped}
			require.NoError(t, svc.StreamWeave(req, stream))
			require.NotEmpty(t, stream.messages)
			cancelled, cancel := context.WithCancel(scoped)
			cancel()
			_, err = svc.Weave(cancelled, req)
			require.Equal(t, codes.Canceled, status.Code(err))
			err = svc.StreamWeave(req, &mockStreamWeaveServer{ctx: cancelled})
			require.Equal(t, codes.Canceled, status.Code(err))
			messages, err := store.LoadMessages(ctx, root.SessionID)
			require.NoError(t, err)
			var turns int
			for _, msg := range messages {
				if msg.Role == "user" {
					turns++
				}
			}
			require.Equal(t, 2, turns)
		})
	}
}

func TestProjectTurnDedupeDoesNotJoinOtherSessions(t *testing.T) {
	ctx := keyedCtx("", "same-key")
	store, err := agent.NewSessionStore(filepath.Join(t.TempDir(), "sessions.db"), observability.NewNoOpTracer())
	require.NoError(t, err)
	defer func() { require.NoError(t, store.Close()) }()
	require.NoError(t, store.InitializeProjectSessions(ctx))
	ag := agent.NewAgent(&mockBackend{}, &mockLLMProvider{responses: []string{"legacy", "root", "child"}},
		agent.WithMemory(agent.NewMemoryWithStore(store)))
	srv := NewMultiAgentServer(map[string]*agent.Agent{ag.GetID(): ag}, store)
	id, err := store.ProjectSessionStoreID(ctx)
	require.NoError(t, err)
	root := agent.ProjectSessionRecord{StoreID: id, SessionID: "root", ProjectID: "project", AgentID: ag.GetID()}
	child := agent.ProjectSessionRecord{StoreID: id, SessionID: "child", ProjectID: "project", ParentSessionID: "root", AgentID: ag.GetID()}
	for _, record := range []agent.ProjectSessionRecord{root, child} {
		_, err = store.CreateProjectSession(ctx, record)
		require.NoError(t, err)
		require.NoError(t, ag.PrepareProjectSession(ctx, record))
	}

	legacy, err := srv.Weave(ctx, &loomv1.WeaveRequest{SessionId: "legacy", Query: "hello"})
	require.NoError(t, err)
	require.Equal(t, "legacy", legacy.SessionId)
	rootCtx := agent.WithProjectExecution(ctx, root)
	response, err := srv.Weave(rootCtx, &loomv1.WeaveRequest{SessionId: root.SessionID, Query: "hello"})
	require.NoError(t, err)
	require.Equal(t, root.SessionID, response.SessionId)
	childCtx := agent.WithProjectExecution(ctx, child)
	stream := &mockStreamWeaveServer{ctx: childCtx}
	require.NoError(t, srv.StreamWeave(&loomv1.WeaveRequest{SessionId: child.SessionID, Query: "hello"}, stream))
	persisted, err := store.LoadSession(ctx, child.SessionID)
	require.NoError(t, err)
	require.NotEmpty(t, persisted.Messages)
	require.NotEmpty(t, stream.messages)
}
