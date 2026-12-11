// Copyright 2026 Teradata
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/teradata-labs/loom/pkg/shuttle"
	"github.com/teradata-labs/loom/pkg/types"
)

var (
	ErrProjectSessionStoreMismatch = errors.New("project session store mismatch")
	ErrProjectSessionNotFound      = errors.New("project session not found")
	ErrProjectSessionConflict      = errors.New("project session conflict")
	ErrProjectSessionInvalid       = errors.New("invalid project session")
)

// ProjectSessionRecord contains the immutable parameters of a project session.
type ProjectSessionRecord struct {
	StoreID         string
	SessionID       string
	ProjectID       string
	ParentSessionID string
	Name            string
	AgentID         string
}

// Validate checks the identifiers required by project-session creation.
func (r ProjectSessionRecord) Validate() error {
	if r.StoreID == "" || r.SessionID == "" || r.ProjectID == "" ||
		r.AgentID == "" || r.SessionID == r.ParentSessionID {
		return ErrProjectSessionInvalid
	}
	return nil
}

// ProjectSessionStorage is optional: legacy stores need not implement it.
type ProjectSessionStorage interface {
	ProjectSessionStoreID(context.Context) (string, error)
	CreateProjectSession(context.Context, ProjectSessionRecord) (*ProjectSessionRecord, error)
	GetProjectSession(context.Context, string, string) (*ProjectSessionRecord, error)
	// FindProjectSession returns nil for a legacy, missing or inaccessible
	// session, including when project schema is not installed.
	FindProjectSession(context.Context, string) (*ProjectSessionRecord, error)
}

// ProjectTurnStorage atomically records the opening message and parent context,
// and finds the opening message even when it has been folded.
type ProjectTurnStorage interface {
	SaveProjectTurnMessage(context.Context, string, *Message, string) error
	ProjectTurnOpeningMessageID(context.Context, string, int64) (string, error)
}

type projectExecutionKey struct{}
type projectParentContextKey struct{}

// WithProjectExecution carries the immutable record to a scoped turn.
// The record is verified against the store before session access.
func WithProjectExecution(ctx context.Context, record ProjectSessionRecord) context.Context {
	return context.WithValue(ctx, projectExecutionKey{}, record)
}

// ProjectExecution returns the project record carried by a scoped turn.
func ProjectExecution(ctx context.Context) (ProjectSessionRecord, bool) {
	record, ok := ctx.Value(projectExecutionKey{}).(ProjectSessionRecord)
	return record, ok
}

// withProjectParentContext freezes the eligible parent messages for this turn.
// The note is carried through recovery and counted by the normal reminder path.
func (a *Agent) withProjectParentContext(ctx context.Context, sessionID string) (context.Context, error) {
	record, scoped := ProjectExecution(ctx)
	if !scoped {
		return ctx, nil
	}
	if err := a.AuthorizeProjectExecution(ctx, sessionID); err != nil {
		return ctx, err
	}
	if record.ParentSessionID == "" {
		return context.WithValue(ctx, projectParentContextKey{}, ""), nil
	}
	a.memory.mu.RLock()
	store := a.memory.store
	a.memory.mu.RUnlock()
	messages, err := store.LoadMessagesFromParentSession(ctx, sessionID)
	if err != nil {
		return ctx, fmt.Errorf("load parent session context: %w", err)
	}
	type parentMessage struct {
		Role           string               `json:"role"`
		Content        string               `json:"content,omitempty"`
		AgentID        string               `json:"agent_id,omitempty"`
		SessionContext types.SessionContext `json:"session_context"`
		ToolCalls      []ToolCall           `json:"tool_calls,omitempty"`
		ToolUseID      string               `json:"tool_use_id,omitempty"`
		ToolResult     *shuttle.Result      `json:"tool_result,omitempty"`
	}
	visible := make([]parentMessage, 0, len(messages))
	for _, msg := range messages {
		if msg.SessionContext != types.SessionContextCoordinator && msg.SessionContext != types.SessionContextShared {
			return ctx, fmt.Errorf("parent session store returned a non-inheritable message")
		}
		visible = append(visible, parentMessage{
			Role: msg.Role, Content: msg.Content, AgentID: msg.AgentID, SessionContext: msg.SessionContext,
			ToolCalls: msg.ToolCalls, ToolUseID: msg.ToolUseID, ToolResult: msg.ToolResult,
		})
	}
	if len(visible) == 0 {
		return context.WithValue(ctx, projectParentContextKey{}, ""), nil
	}
	data, err := json.Marshal(visible)
	if err != nil {
		return ctx, fmt.Errorf("encode parent session context: %w", err)
	}
	return context.WithValue(ctx, projectParentContextKey{}, "Parent session messages (JSON):\n"+string(data)), nil
}

func (a *Agent) restoreProjectParentContext(ctx context.Context, session *Session) (context.Context, error) {
	if _, scoped := ProjectExecution(ctx); !scoped {
		return ctx, nil
	}
	if err := a.AuthorizeProjectExecution(ctx, session.ID); err != nil {
		return ctx, err
	}
	turn := sessionCurrentTurn(session)
	if turn <= 0 {
		return ctx, fmt.Errorf("project turn has no durable opening message")
	}
	a.memory.mu.RLock()
	store := a.memory.store
	a.memory.mu.RUnlock()
	turnStore, ok := store.(ProjectTurnStorage)
	if !ok {
		return ctx, fmt.Errorf("project turn snapshots are not supported by this store")
	}
	messageID, err := turnStore.ProjectTurnOpeningMessageID(ctx, session.ID, turn)
	if err != nil {
		return ctx, fmt.Errorf("load project turn opening message: %w", err)
	}
	if messageID == "" {
		return ctx, fmt.Errorf("project turn has no durable opening message")
	}
	snapshots, err := store.LoadMemorySnapshots(ctx, session.ID, projectParentSnapshotType(messageID), 0)
	if err != nil {
		return ctx, fmt.Errorf("load project turn parent context: %w", err)
	}
	if len(snapshots) != 1 {
		return ctx, fmt.Errorf("project turn parent context is missing or ambiguous")
	}
	return context.WithValue(ctx, projectParentContextKey{}, snapshots[0].Content), nil
}

func projectParentSnapshotType(messageID string) string {
	return "project_parent_context:" + messageID
}

// ProjectParentSnapshotType names the snapshot attached to a turn's opening row.
func ProjectParentSnapshotType(messageID string) string {
	return projectParentSnapshotType(messageID)
}

func (a *Agent) authorizeProjectTool(ctx context.Context, name string) error {
	if _, scoped := ProjectExecution(ctx); scoped {
		switch a.executor.CanonicalToolName(name) {
		case "send_message":
			return fmt.Errorf("send_message is unavailable in project-scoped turns: queue messages have no verified initiating session")
		case "manage_ephemeral_agents":
			return fmt.Errorf("manage_ephemeral_agents is unavailable in project-scoped turns")
		}
	}
	return nil
}

// AuthorizeProjectExecution verifies scope on every entry to a session.
func AuthorizeProjectExecution(ctx context.Context, store SessionStorage, sessionID string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	expected, scoped := ProjectExecution(ctx)
	if scoped && (expected.SessionID != sessionID || expected.Validate() != nil) {
		return ErrProjectSessionConflict
	}
	ps, ok := store.(ProjectSessionStorage)
	if !ok {
		if scoped {
			return fmt.Errorf("project session store unavailable: %w", ErrProjectSessionConflict)
		}
		return nil
	}
	actual, err := ps.FindProjectSession(ctx, sessionID)
	if err != nil {
		return fmt.Errorf("check project session: %w", err)
	}
	if actual == nil {
		if scoped {
			return ErrProjectSessionNotFound
		}
		return nil
	}
	if !scoped || *actual != expected {
		return ErrProjectSessionConflict
	}
	if actual.ParentSessionID != "" {
		parent, err := ps.GetProjectSession(ctx, actual.StoreID, actual.ParentSessionID)
		if err != nil {
			return err
		}
		if parent == nil || parent.ProjectID != actual.ProjectID {
			return ErrProjectSessionConflict
		}
	}
	return nil
}

// AuthorizeProjectExecution checks the store used by this agent.
func (a *Agent) AuthorizeProjectExecution(ctx context.Context, sessionID string) error {
	a.memory.mu.RLock()
	store := a.memory.store
	a.memory.mu.RUnlock()
	return AuthorizeProjectExecution(ctx, store, sessionID)
}

// CheckProjectSessionStore verifies the agent uses the expected durable store.
func (a *Agent) CheckProjectSessionStore(ctx context.Context, storeID string) error {
	a.memory.mu.RLock()
	store := a.memory.store
	a.memory.mu.RUnlock()
	projectStore, ok := store.(ProjectSessionStorage)
	if !ok {
		return fmt.Errorf("agent has no project session store")
	}
	actual, err := projectStore.ProjectSessionStoreID(ctx)
	if err != nil {
		return err
	}
	if actual != storeID {
		return ErrProjectSessionStoreMismatch
	}
	return nil
}

// PrepareProjectSession loads a recorded project session without the legacy
// get-or-create fallback. Existing unverified in-memory sessions are refused.
func (a *Agent) PrepareProjectSession(ctx context.Context, expected ProjectSessionRecord) error {
	m := a.memory
	m.mu.Lock()
	store := m.store
	projectStore, ok := store.(ProjectSessionStorage)
	if !ok {
		m.mu.Unlock()
		return fmt.Errorf("agent has no project session store")
	}
	actual, err := projectStore.GetProjectSession(ctx, expected.StoreID, expected.SessionID)
	if err != nil {
		m.mu.Unlock()
		return err
	}
	if actual == nil || *actual != expected {
		m.mu.Unlock()
		return ErrProjectSessionConflict
	}
	if current, exists := m.sessions[expected.SessionID]; exists {
		verified, ok := m.projectSessions[expected.SessionID]
		if !ok || verified != expected || current.ParentSessionID != expected.ParentSessionID || current.AgentID != expected.AgentID ||
			current.UserID != types.UserIDOrDefault(ctx) {
			m.mu.Unlock()
			return ErrProjectSessionConflict
		}
		m.mu.Unlock()
		return nil
	}
	session, err := store.LoadSession(ctx, expected.SessionID)
	if err != nil {
		m.mu.Unlock()
		return fmt.Errorf("load recorded project session: %w", err)
	}
	if session == nil || session.ParentSessionID != expected.ParentSessionID ||
		session.AgentID != expected.AgentID || session.UserID != types.UserIDOrDefault(ctx) {
		m.mu.Unlock()
		return ErrProjectSessionConflict
	}
	m.ensureSessionMemory(session, session.ID, m.systemPromptFunc, m.compressionProfile,
		m.maxContextTokens, m.reservedOutputTokens, m.sharedMemory, store, m.tracer,
		m.llmProvider, m.compressor, ctx)
	session.FailureTracker = newConsecutiveFailureTracker()
	if segMem, ok := session.SegmentedMem.(*SegmentedMemory); ok {
		segMem.ReplayMessages(ctx, session.Messages)
		n, text, err := newestFold(ctx, store, session.ID)
		if err != nil {
			m.mu.Unlock()
			return fmt.Errorf("load project session summary: %w", err)
		}
		if n > 0 {
			segMem.setSummary(n, text)
		}
	}
	m.sessions[session.ID] = session
	if m.projectSessions == nil {
		m.projectSessions = make(map[string]ProjectSessionRecord)
	}
	m.projectSessions[session.ID] = expected
	activate := m.restoreActivateSkill
	ctxDebug := m.ctxDebug
	messages := append([]Message(nil), session.Messages...)
	m.mu.Unlock()
	if activate != nil {
		m.reFireOnRestore(session.ID, messages, activate, ctxDebug)
	}
	return nil
}
