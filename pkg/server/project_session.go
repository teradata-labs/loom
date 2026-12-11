// Copyright 2026 Teradata
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
package server

import (
	"context"
	"errors"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/agent"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func projectSessionStore(store agent.SessionStorage) (agent.ProjectSessionStorage, error) {
	s, ok := store.(agent.ProjectSessionStorage)
	if !ok {
		return nil, status.Error(codes.Unimplemented, "project sessions require a supported persistent store")
	}
	return s, nil
}

func projectSessionError(err error) error {
	switch {
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return status.FromContextError(err).Err()
	case errors.Is(err, agent.ErrProjectSessionInvalid):
		return status.Error(codes.InvalidArgument, err.Error())
	case errors.Is(err, agent.ErrProjectSessionNotFound):
		return status.Error(codes.NotFound, err.Error())
	case errors.Is(err, agent.ErrProjectSessionStoreMismatch):
		return status.Error(codes.FailedPrecondition, err.Error())
	case errors.Is(err, agent.ErrProjectSessionConflict):
		return status.Error(codes.AlreadyExists, err.Error())
	default:
		return status.Errorf(codes.Internal, "project session storage: %v", err)
	}
}

func projectSessionProto(r *agent.ProjectSessionRecord) *loomv1.ProjectSession {
	return &loomv1.ProjectSession{
		StoreId: r.StoreID, SessionId: r.SessionID, ProjectId: r.ProjectID,
		ParentSessionId: r.ParentSessionID, Name: r.Name, AgentId: r.AgentID,
	}
}

// Project turns are unavailable until every helper path preserves verified lineage.
func projectSessionsUnavailable() error {
	return status.Error(codes.Unimplemented, "project sessions are not available")
}

func projectCapabilities(ctx context.Context, store agent.SessionStorage) (*loomv1.ProjectSessionCapabilities, error) {
	s, err := projectSessionStore(store)
	if err != nil {
		return nil, err
	}
	id, err := s.ProjectSessionStoreID(ctx)
	if err != nil {
		return nil, projectSessionError(err)
	}
	return &loomv1.ProjectSessionCapabilities{Version: 1, StoreId: id}, nil
}

func getProjectSession(ctx context.Context, store agent.SessionStorage, req *loomv1.GetProjectSessionRequest) (*loomv1.ProjectSession, error) {
	if req.GetStoreId() == "" || req.GetSessionId() == "" {
		return nil, status.Error(codes.InvalidArgument, "store_id and session_id are required")
	}
	s, err := projectSessionStore(store)
	if err != nil {
		return nil, err
	}
	r, err := s.GetProjectSession(ctx, req.GetStoreId(), req.GetSessionId())
	if err != nil {
		return nil, projectSessionError(err)
	}
	if r == nil {
		return nil, projectSessionError(agent.ErrProjectSessionNotFound)
	}
	return projectSessionProto(r), nil
}

func createProjectSession(ctx context.Context, store agent.SessionStorage, req *loomv1.CreateProjectSessionRequest) (*loomv1.ProjectSession, error) {
	s, err := projectSessionStore(store)
	if err != nil {
		return nil, err
	}
	r := agent.ProjectSessionRecord{
		StoreID: req.GetStoreId(), SessionID: req.GetSessionId(), ProjectID: req.GetProjectId(),
		ParentSessionID: req.GetParentSessionId(), Name: req.GetName(), AgentID: req.GetAgentId(),
	}
	result, err := s.CreateProjectSession(ctx, r)
	if err != nil {
		return nil, projectSessionError(err)
	}
	if result == nil {
		return nil, status.Error(codes.Internal, "project session store returned no created session")
	}
	return projectSessionProto(result), nil
}

func (s *Server) GetProjectSessionCapabilities(context.Context, *loomv1.GetProjectSessionCapabilitiesRequest) (*loomv1.ProjectSessionCapabilities, error) {
	return nil, projectSessionsUnavailable()
}

func (s *MultiAgentServer) GetProjectSessionCapabilities(context.Context, *loomv1.GetProjectSessionCapabilitiesRequest) (*loomv1.ProjectSessionCapabilities, error) {
	return nil, projectSessionsUnavailable()
}

func (s *Server) GetProjectSession(context.Context, *loomv1.GetProjectSessionRequest) (*loomv1.ProjectSession, error) {
	return nil, projectSessionsUnavailable()
}

func (s *MultiAgentServer) GetProjectSession(context.Context, *loomv1.GetProjectSessionRequest) (*loomv1.ProjectSession, error) {
	return nil, projectSessionsUnavailable()
}

func (s *Server) CreateProjectSession(ctx context.Context, req *loomv1.CreateProjectSessionRequest) (*loomv1.ProjectSession, error) {
	if err := projectSessionsUnavailable(); err != nil {
		return nil, err
	}
	if req.GetAgentId() != s.agent.GetID() && req.GetAgentId() != s.agent.GetName() {
		return nil, status.Error(codes.NotFound, "agent not found")
	}
	if err := s.agent.CheckProjectSessionStore(ctx, req.GetStoreId()); err != nil {
		return nil, status.Errorf(codes.FailedPrecondition, "agent session store: %v", err)
	}
	return createProjectSession(ctx, s.sessionStore, req)
}

func (s *MultiAgentServer) CreateProjectSession(ctx context.Context, req *loomv1.CreateProjectSessionRequest) (*loomv1.ProjectSession, error) {
	if err := projectSessionsUnavailable(); err != nil {
		return nil, err
	}
	if req.GetAgentId() == "" {
		return nil, status.Error(codes.InvalidArgument, "agent_id is required")
	}
	ag, _, err := s.getAgent(req.GetAgentId())
	if err != nil {
		return nil, err
	}
	if err := ag.CheckProjectSessionStore(ctx, req.GetStoreId()); err != nil {
		return nil, status.Errorf(codes.FailedPrecondition, "agent session store: %v", err)
	}
	return createProjectSession(ctx, s.sessionStore, req)
}

func projectTurnRecord(ctx context.Context, store agent.SessionStorage, req *loomv1.ProjectWeaveRequest) (*agent.ProjectSessionRecord, error) {
	if req.GetStoreId() == "" || req.GetSessionId() == "" || req.GetProjectId() == "" ||
		req.GetPathSessionId() != req.GetSessionId() || req.GetRequest() == nil ||
		req.GetRequest().GetSessionId() != req.GetSessionId() {
		return nil, status.Error(codes.InvalidArgument, "project turn session identifiers must match")
	}
	ps, err := projectSessionStore(store)
	if err != nil {
		return nil, err
	}
	r, err := ps.GetProjectSession(ctx, req.GetStoreId(), req.GetSessionId())
	if err != nil {
		return nil, projectSessionError(err)
	}
	if r == nil {
		return nil, projectSessionError(agent.ErrProjectSessionNotFound)
	}
	if r.ProjectID != req.GetProjectId() || r.ParentSessionID != req.GetParentSessionId() ||
		(req.GetRequest().GetAgentId() != "" && req.GetRequest().GetAgentId() != r.AgentID) {
		return nil, status.Error(codes.FailedPrecondition, "project turn does not match recorded session")
	}
	if r.ParentSessionID != "" {
		parent, err := ps.GetProjectSession(ctx, req.GetStoreId(), r.ParentSessionID)
		if err != nil {
			return nil, projectSessionError(err)
		}
		if parent == nil || parent.ProjectID != r.ProjectID {
			return nil, status.Error(codes.FailedPrecondition, "recorded parent belongs to a different project")
		}
	}
	return r, nil
}

func (s *Server) prepareProjectTurn(ctx context.Context, req *loomv1.ProjectWeaveRequest) error {
	r, err := projectTurnRecord(ctx, s.sessionStore, req)
	if err != nil {
		return err
	}
	if r.AgentID != s.agent.GetID() && r.AgentID != s.agent.GetName() {
		return status.Error(codes.FailedPrecondition, "recorded agent is unavailable")
	}
	if err := projectTurnToolsAllowed(s.agent); err != nil {
		return err
	}
	if err := s.agent.PrepareProjectSession(ctx, *r); err != nil {
		return projectSessionError(err)
	}
	return nil
}

func (s *MultiAgentServer) prepareProjectTurn(ctx context.Context, req *loomv1.ProjectWeaveRequest) error {
	r, err := projectTurnRecord(ctx, s.sessionStore, req)
	if err != nil {
		return err
	}
	ag, agentID, err := s.getAgent(r.AgentID)
	if err != nil {
		return err
	}
	s.mu.RLock()
	queueConfigured := s.messageQueue != nil
	registry := s.registry
	s.mu.RUnlock()
	if queueConfigured {
		return status.Error(codes.FailedPrecondition, "project turns are unavailable while the message queue is configured")
	}
	if s.agentAllowsSpawn(agentID) {
		return status.Error(codes.FailedPrecondition, "project turns are unavailable for agents configured to spawn helpers")
	}
	if err := projectTurnToolsAllowed(ag); err != nil {
		return err
	}
	if registry != nil {
		cfg := registry.GetConfig(agentID)
		if cfg == nil && ag.GetName() != agentID {
			cfg = registry.GetConfig(ag.GetName())
		}
		if cfg != nil && cfg.Metadata["role"] == "coordinator" {
			if _, ok := cfg.Metadata["workflow"]; ok {
				return status.Error(codes.FailedPrecondition, "project turns are unavailable for workflow coordinators")
			}
		}
	}
	if err := ag.PrepareProjectSession(ctx, *r); err != nil {
		return projectSessionError(err)
	}
	return nil
}

func projectTurnToolsAllowed(ag *agent.Agent) error {
	for _, name := range ag.ListTools() {
		if name == "manage_ephemeral_agents" || name == "send_message" {
			return status.Errorf(codes.FailedPrecondition, "project turns are unavailable with the %s tool", name)
		}
	}
	return nil
}

type projectWeaveStream struct {
	loomv1.LoomService_StreamWeaveServer
	ctx context.Context
}

func (s projectWeaveStream) Context() context.Context { return s.ctx }

func (s *Server) ProjectWeave(ctx context.Context, req *loomv1.ProjectWeaveRequest) (*loomv1.WeaveResponse, error) {
	if err := projectSessionsUnavailable(); err != nil {
		return nil, err
	}
	if err := s.prepareProjectTurn(ctx, req); err != nil {
		return nil, err
	}
	r, err := projectTurnRecord(ctx, s.sessionStore, req)
	if err != nil {
		return nil, err
	}
	ctx = agent.WithProjectExecution(ctx, *r)
	return s.Weave(ctx, req.GetRequest())
}

func (s *MultiAgentServer) ProjectWeave(ctx context.Context, req *loomv1.ProjectWeaveRequest) (*loomv1.WeaveResponse, error) {
	if err := projectSessionsUnavailable(); err != nil {
		return nil, err
	}
	if err := s.prepareProjectTurn(ctx, req); err != nil {
		return nil, err
	}
	r, err := projectTurnRecord(ctx, s.sessionStore, req)
	if err != nil {
		return nil, err
	}
	ctx = agent.WithProjectExecution(ctx, *r)
	return s.Weave(ctx, req.GetRequest())
}

func (s *Server) StreamProjectWeave(req *loomv1.ProjectWeaveRequest, stream loomv1.LoomService_StreamProjectWeaveServer) error {
	if err := projectSessionsUnavailable(); err != nil {
		return err
	}
	if err := s.prepareProjectTurn(stream.Context(), req); err != nil {
		return err
	}
	r, err := projectTurnRecord(stream.Context(), s.sessionStore, req)
	if err != nil {
		return err
	}
	ctx := agent.WithProjectExecution(stream.Context(), *r)
	return s.StreamWeave(req.GetRequest(), projectWeaveStream{stream, ctx})
}

func (s *MultiAgentServer) StreamProjectWeave(req *loomv1.ProjectWeaveRequest, stream loomv1.LoomService_StreamProjectWeaveServer) error {
	if err := projectSessionsUnavailable(); err != nil {
		return err
	}
	if err := s.prepareProjectTurn(stream.Context(), req); err != nil {
		return err
	}
	r, err := projectTurnRecord(stream.Context(), s.sessionStore, req)
	if err != nil {
		return err
	}
	ctx := agent.WithProjectExecution(stream.Context(), *r)
	return s.StreamWeave(req.GetRequest(), projectWeaveStream{stream, ctx})
}

func projectRecoveryTurn(scope *loomv1.ProjectExecutionScope, nestedSessionID string) (*loomv1.ProjectWeaveRequest, error) {
	if scope == nil || nestedSessionID == "" || nestedSessionID != scope.GetSessionId() {
		return nil, status.Error(codes.InvalidArgument, "project recovery session identifiers must match")
	}
	return &loomv1.ProjectWeaveRequest{
		StoreId: scope.GetStoreId(), SessionId: scope.GetSessionId(), ProjectId: scope.GetProjectId(),
		ParentSessionId: scope.GetParentSessionId(), PathSessionId: scope.GetPathSessionId(),
		Request: &loomv1.WeaveRequest{SessionId: nestedSessionID},
	}, nil
}

func (s *Server) projectRecoveryContext(ctx context.Context, scope *loomv1.ProjectExecutionScope, sessionID string) (context.Context, error) {
	req, err := projectRecoveryTurn(scope, sessionID)
	if err != nil {
		return ctx, err
	}
	if err := s.prepareProjectTurn(ctx, req); err != nil {
		return ctx, err
	}
	record, err := projectTurnRecord(ctx, s.sessionStore, req)
	if err != nil {
		return ctx, err
	}
	return agent.WithProjectExecution(ctx, *record), nil
}

func (s *MultiAgentServer) projectRecoveryContext(ctx context.Context, scope *loomv1.ProjectExecutionScope, sessionID string) (context.Context, error) {
	req, err := projectRecoveryTurn(scope, sessionID)
	if err != nil {
		return ctx, err
	}
	if err := s.prepareProjectTurn(ctx, req); err != nil {
		return ctx, err
	}
	record, err := projectTurnRecord(ctx, s.sessionStore, req)
	if err != nil {
		return ctx, err
	}
	return agent.WithProjectExecution(ctx, *record), nil
}

func (s *Server) ProjectResumeSession(ctx context.Context, req *loomv1.ProjectResumeSessionRequest) (*loomv1.ResumeSessionResponse, error) {
	if err := projectSessionsUnavailable(); err != nil {
		return nil, err
	}
	ctx, err := s.projectRecoveryContext(ctx, req.GetScope(), req.GetRequest().GetSessionId())
	if err != nil {
		return nil, err
	}
	return resumeSessionResponse(s.agent.ResumeSession(ctx, req.GetRequest().GetSessionId()))
}

func (s *MultiAgentServer) ProjectResumeSession(ctx context.Context, req *loomv1.ProjectResumeSessionRequest) (*loomv1.ResumeSessionResponse, error) {
	if err := projectSessionsUnavailable(); err != nil {
		return nil, err
	}
	ctx, err := s.projectRecoveryContext(ctx, req.GetScope(), req.GetRequest().GetSessionId())
	if err != nil {
		return nil, err
	}
	return s.ResumeSession(ctx, req.GetRequest())
}

func (s *Server) ProjectResolveExecutionGap(ctx context.Context, req *loomv1.ProjectResolveExecutionGapRequest) (*loomv1.ResolveExecutionGapResponse, error) {
	if err := projectSessionsUnavailable(); err != nil {
		return nil, err
	}
	ctx, err := s.projectRecoveryContext(ctx, req.GetScope(), req.GetRequest().GetSessionId())
	if err != nil {
		return nil, err
	}
	outcome, err := executionGapOutcome(req.GetRequest())
	if err != nil {
		return nil, err
	}
	return resolveAgentExecutionGap(ctx, s.agent, req.GetRequest(), outcome)
}

func (s *MultiAgentServer) ProjectResolveExecutionGap(ctx context.Context, req *loomv1.ProjectResolveExecutionGapRequest) (*loomv1.ResolveExecutionGapResponse, error) {
	if err := projectSessionsUnavailable(); err != nil {
		return nil, err
	}
	ctx, err := s.projectRecoveryContext(ctx, req.GetScope(), req.GetRequest().GetSessionId())
	if err != nil {
		return nil, err
	}
	return s.ResolveExecutionGap(ctx, req.GetRequest())
}
