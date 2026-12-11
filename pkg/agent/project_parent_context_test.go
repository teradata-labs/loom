// Copyright 2026 Teradata
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
package agent

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/teradata-labs/loom/pkg/llm"
	"github.com/teradata-labs/loom/pkg/observability"
	"github.com/teradata-labs/loom/pkg/shuttle"
	"github.com/teradata-labs/loom/pkg/types"
)

type failingParentContextStore struct {
	*SessionStore
	err error
}

type unsafeParentContextStore struct{ *SessionStore }

type projectStoreWithoutTurnSnapshots struct {
	SessionStorage
	ProjectSessionStorage
}

type failingParentSnapshotStore struct {
	*SessionStore
	err error
}

type failingParentOpeningStore struct {
	*SessionStore
	err error
}

func (s failingParentOpeningStore) ProjectTurnOpeningMessageID(context.Context, string, int64) (string, error) {
	return "", s.err
}

type parentContextRetryLLM struct {
	synthesisRefusalLLM
	mu       sync.Mutex
	messages [][]Message
	refused  bool
}

func (m *parentContextRetryLLM) Chat(ctx context.Context, messages []Message, tools []shuttle.Tool) (*LLMResponse, error) {
	m.mu.Lock()
	m.messages = append(m.messages, append([]Message(nil), messages...))
	refuse := len(tools) > 0 && !m.refused
	if refuse {
		m.refused = true
	}
	m.mu.Unlock()
	if refuse {
		return nil, fmt.Errorf("prompt is too long: %w", llm.ErrContextTooLong)
	}
	return m.synthesisRefusalLLM.Chat(ctx, messages, tools)
}

func (s failingParentSnapshotStore) LoadMemorySnapshots(ctx context.Context, sessionID, snapshotType string, limit int) ([]MemorySnapshot, error) {
	if strings.HasPrefix(snapshotType, "project_parent_context:") {
		return nil, s.err
	}
	return s.SessionStore.LoadMemorySnapshots(ctx, sessionID, snapshotType, limit)
}

func (s unsafeParentContextStore) LoadMessagesFromParentSession(context.Context, string) ([]Message, error) {
	return []Message{{Role: "user", Content: "private", SessionContext: types.SessionContextDirect}}, nil
}

func TestProjectParentSnapshotFailurePreservesParkedDecision(t *testing.T) {
	ctx := context.Background()
	f := newParkFixture(t, []shuttle.Hook{scopedAskHook{tool: "export_csv"}}, twoCallBatch(), "read_table", "export_csv")
	store := f.sessions.(*SessionStore)
	require.NoError(t, store.InitializeProjectSessions(ctx))
	id, err := store.ProjectSessionStoreID(ctx)
	require.NoError(t, err)
	root := ProjectSessionRecord{StoreID: id, SessionID: "root", ProjectID: "project", AgentID: "parent"}
	child := ProjectSessionRecord{StoreID: id, SessionID: "child", ProjectID: "project", ParentSessionID: "root", AgentID: "helper"}
	_, err = store.CreateProjectSession(ctx, root)
	require.NoError(t, err)
	_, err = store.CreateProjectSession(ctx, child)
	require.NoError(t, err)
	require.NoError(t, f.ag.PrepareProjectSession(ctx, child))
	scoped := WithProjectExecution(ctx, child)
	_, err = f.ag.Chat(scoped, child.SessionID, "go")
	var parked *TurnParkedError
	require.ErrorAs(t, err, &parked)
	held := f.pendingParked(t, child.SessionID)
	failure := errors.New("parent snapshot unavailable")
	decision := ParkDecision{RequestID: held.ID, ItemIDs: paramKeys(held), Approved: true}
	f.ag.memory.store = failingParentOpeningStore{store, failure}
	_, err = f.ag.ResumeChat(scoped, child.SessionID, decision, nil)
	require.ErrorIs(t, err, failure)
	require.Equal(t, held.ID, f.pendingParked(t, child.SessionID).ID)
	require.Zero(t, f.tools["export_csv"].runs.Load())
	f.ag.memory.store = failingParentSnapshotStore{store, failure}
	_, err = f.ag.ResumeChat(scoped, child.SessionID, decision, nil)
	require.ErrorIs(t, err, failure)
	require.Equal(t, held.ID, f.pendingParked(t, child.SessionID).ID)
	require.Zero(t, f.tools["export_csv"].runs.Load())
	f.ag.memory.store = store
	result, err := f.ag.ResumeChat(scoped, child.SessionID, decision, nil)
	require.NoError(t, err)
	require.Equal(t, "continued", result.Content)
	require.EqualValues(t, 1, f.tools["export_csv"].runs.Load())
}

func TestProjectResumeUsesOriginalParentSnapshot(t *testing.T) {
	ctx := context.Background()
	f := newParkFixture(t, []shuttle.Hook{scopedAskHook{tool: "export_csv"}}, twoCallBatch(), "read_table", "export_csv")
	store := f.sessions.(*SessionStore)
	require.NoError(t, store.InitializeProjectSessions(ctx))
	id, err := store.ProjectSessionStoreID(ctx)
	require.NoError(t, err)
	root := ProjectSessionRecord{StoreID: id, SessionID: "root", ProjectID: "project", AgentID: "parent"}
	child := ProjectSessionRecord{StoreID: id, SessionID: "child", ProjectID: "project", ParentSessionID: "root", AgentID: "helper"}
	_, err = store.CreateProjectSession(ctx, root)
	require.NoError(t, err)
	_, err = store.CreateProjectSession(ctx, child)
	require.NoError(t, err)
	original := Message{Role: "user", Content: "original parent message", SessionContext: types.SessionContextShared, Timestamp: time.Now()}
	require.NoError(t, store.SaveMessage(ctx, root.SessionID, &original, false))
	require.NoError(t, f.ag.PrepareProjectSession(ctx, child))
	scoped := WithProjectExecution(ctx, child)
	_, err = f.ag.Chat(scoped, child.SessionID, "go")
	var parked *TurnParkedError
	require.ErrorAs(t, err, &parked)
	held := f.pendingParked(t, child.SessionID)
	later := Message{Role: "user", Content: "later parent message", SessionContext: types.SessionContextShared, Timestamp: time.Now()}
	require.NoError(t, store.SaveMessage(ctx, root.SessionID, &later, false))
	rows, err := store.LoadMessages(ctx, child.SessionID)
	require.NoError(t, err)
	var openingID int64
	for _, row := range rows {
		if row.Role == "user" && row.Content == "go" {
			openingID, err = strconv.ParseInt(row.ID, 10, 64)
			require.NoError(t, err)
		}
	}
	require.Positive(t, openingID)
	require.NoError(t, store.FoldMessages(ctx, child.SessionID, []int64{openingID}, 1, "folded opening"))
	f.ag.memory.DeleteSession(child.SessionID)
	capture := &capturingLLM{}
	f.ag.llm = capture
	_, err = f.ag.ResumeChat(scoped, child.SessionID, ParkDecision{RequestID: held.ID, ItemIDs: paramKeys(held), Approved: true}, nil)
	require.NoError(t, err)
	var sent string
	for _, msg := range capture.lastMessages() {
		sent += msg.Content
	}
	require.Contains(t, sent, "original parent message")
	require.NotContains(t, sent, "later parent message")
}

func TestProjectCrashResumeUsesOriginalParentSnapshot(t *testing.T) {
	ctx := context.Background()
	store := newSQLiteSessions(t)
	require.NoError(t, store.InitializeProjectSessions(ctx))
	id, err := store.ProjectSessionStoreID(ctx)
	require.NoError(t, err)
	root := ProjectSessionRecord{StoreID: id, SessionID: "root", ProjectID: "project", AgentID: "parent"}
	child := ProjectSessionRecord{StoreID: id, SessionID: "child", ProjectID: "project", ParentSessionID: "root", AgentID: "helper"}
	_, err = store.CreateProjectSession(ctx, root)
	require.NoError(t, err)
	_, err = store.CreateProjectSession(ctx, child)
	require.NoError(t, err)
	original := Message{Role: "user", Content: "original parent message", SessionContext: types.SessionContextShared, Timestamp: time.Now()}
	require.NoError(t, store.SaveMessage(ctx, root.SessionID, &original, false))
	recorder := &recordingEventLog{}
	turnCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	first := newEventLogAgent(t, &scriptedLLM{steps: []func(context.Context) (*LLMResponse, error){crashStep(cancel)}}, store, recorder)
	require.NoError(t, first.PrepareProjectSession(ctx, child))
	_, err = first.Chat(WithProjectExecution(turnCtx, child), child.SessionID, "go")
	require.Error(t, err)
	later := Message{Role: "user", Content: "later parent message", SessionContext: types.SessionContextShared, Timestamp: time.Now()}
	require.NoError(t, store.SaveMessage(ctx, root.SessionID, &later, false))
	capture := &capturingLLM{}
	second := newEventLogAgent(t, capture, store, recorder)
	_, err = second.ResumeSession(WithProjectExecution(ctx, child), child.SessionID)
	require.NoError(t, err)
	var sent string
	for _, msg := range capture.lastMessages() {
		sent += msg.Content
	}
	require.Contains(t, sent, "original parent message")
	require.NotContains(t, sent, "later parent message")
}

func TestProjectTurnSnapshotWriteFailureRollsBackOpeningMessage(t *testing.T) {
	ctx := context.Background()
	store, err := NewSessionStore(filepath.Join(t.TempDir(), "sessions.db"), observability.NewNoOpTracer())
	require.NoError(t, err)
	defer store.Close()
	require.NoError(t, store.InitializeProjectSessions(ctx))
	id, err := store.ProjectSessionStoreID(ctx)
	require.NoError(t, err)
	root := ProjectSessionRecord{StoreID: id, SessionID: "root", ProjectID: "project", AgentID: "parent"}
	_, err = store.CreateProjectSession(ctx, root)
	require.NoError(t, err)
	_, err = store.db.ExecContext(ctx, `CREATE TRIGGER reject_project_snapshot BEFORE INSERT ON memory_snapshots
		WHEN NEW.snapshot_type LIKE 'project_parent_context:%' BEGIN SELECT RAISE(ABORT, 'snapshot failure'); END`)
	require.NoError(t, err)
	llm := &capturingLLM{}
	ag := NewAgent(&mockBackend{}, llm, WithMemory(NewMemoryWithStore(store)))
	require.NoError(t, ag.PrepareProjectSession(ctx, root))
	_, err = ag.Chat(WithProjectExecution(ctx, root), root.SessionID, "go")
	require.ErrorContains(t, err, "snapshot failure")
	require.Zero(t, llm.calls)
	loaded, err := store.LoadSession(ctx, root.SessionID)
	require.NoError(t, err)
	require.Empty(t, loaded.Messages)
	_, cached := ag.memory.GetSession(root.SessionID)
	require.False(t, cached)
}

func TestProjectTurnWithoutAtomicSnapshotStoreFailsClosed(t *testing.T) {
	ctx := context.Background()
	store := newSQLiteSessions(t)
	require.NoError(t, store.InitializeProjectSessions(ctx))
	id, err := store.ProjectSessionStoreID(ctx)
	require.NoError(t, err)
	root := ProjectSessionRecord{StoreID: id, SessionID: "root", ProjectID: "project", AgentID: "parent"}
	_, err = store.CreateProjectSession(ctx, root)
	require.NoError(t, err)
	wrapped := projectStoreWithoutTurnSnapshots{SessionStorage: store, ProjectSessionStorage: store}
	llm := &capturingLLM{}
	ag := NewAgent(&mockBackend{}, llm, WithMemory(NewMemoryWithStore(wrapped)))
	require.NoError(t, ag.PrepareProjectSession(ctx, root))
	_, err = ag.Chat(WithProjectExecution(ctx, root), root.SessionID, "go")
	require.ErrorContains(t, err, "snapshots are not supported")
	require.Zero(t, llm.calls)
	loaded, err := store.LoadSession(ctx, root.SessionID)
	require.NoError(t, err)
	require.Empty(t, loaded.Messages)
}

func (s failingParentContextStore) LoadMessagesFromParentSession(context.Context, string) ([]Message, error) {
	return nil, s.err
}

func TestProjectTurnDeliversSelectiveParentContext(t *testing.T) {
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
	var ids []int64
	for i, item := range []struct {
		content string
		scope   types.SessionContext
	}{
		{"coordinator-visible", types.SessionContextCoordinator},
		{"private-not-inherited", types.SessionContextDirect},
		{"shared-visible", types.SessionContextShared},
	} {
		msg := Message{Role: "user", Content: item.content, SessionContext: item.scope, Timestamp: time.Unix(int64(3-i), 0)}
		require.NoError(t, store.SaveMessage(ctx, root.SessionID, &msg, false))
		seq, err := strconv.ParseInt(msg.ID, 10, 64)
		require.NoError(t, err)
		ids = append(ids, seq)
	}
	require.NoError(t, store.FoldMessages(ctx, root.SessionID, ids, 1, "summary could include private-not-inherited"))
	llm := &capturingLLM{}
	ag := NewAgent(&mockBackend{}, llm, WithMemory(NewMemoryWithStore(store)))
	require.NoError(t, ag.PrepareProjectSession(ctx, child))
	scoped := WithProjectExecution(ctx, child)
	_, err = ag.Chat(scoped, child.SessionID, "child request")
	require.NoError(t, err)
	var sent string
	for _, msg := range llm.lastMessages() {
		sent += msg.Content
	}
	require.Contains(t, sent, "coordinator-visible")
	require.Contains(t, sent, "shared-visible")
	require.Less(t, strings.Index(sent, "coordinator-visible"), strings.Index(sent, "shared-visible"))
	require.NotContains(t, sent, "private-not-inherited")
	persisted, err := store.LoadSession(ctx, child.SessionID)
	require.NoError(t, err)
	for _, msg := range persisted.Messages {
		require.NotContains(t, msg.Content, "coordinator-visible")
		require.NotContains(t, msg.Content, "shared-visible")
	}
	_, err = ag.Chat(scoped, child.SessionID, "another request")
	require.NoError(t, err)
	var second string
	for _, msg := range llm.lastMessages() {
		second += msg.Content
	}
	require.Equal(t, 1, strings.Count(second, "coordinator-visible"))
}

func TestProjectParentContextSurvivesResendsAndSynthesis(t *testing.T) {
	ctx := context.Background()
	store := newSQLiteSessions(t)
	require.NoError(t, store.InitializeProjectSessions(ctx))
	id, err := store.ProjectSessionStoreID(ctx)
	require.NoError(t, err)
	root := ProjectSessionRecord{StoreID: id, SessionID: "root", ProjectID: "project", AgentID: "parent"}
	child := ProjectSessionRecord{StoreID: id, SessionID: "child", ProjectID: "project", ParentSessionID: "root", AgentID: "helper"}
	_, err = store.CreateProjectSession(ctx, root)
	require.NoError(t, err)
	_, err = store.CreateProjectSession(ctx, child)
	require.NoError(t, err)
	parent := Message{Role: "user", Content: "inherited-sentinel", SessionContext: types.SessionContextShared, Timestamp: time.Now()}
	require.NoError(t, store.SaveMessage(ctx, root.SessionID, &parent, false))

	model := &parentContextRetryLLM{synthesisRefusalLLM: synthesisRefusalLLM{
		mockToolCallingLLM: mockToolCallingLLM{alwaysCallTools: true}, refusals: 1,
	}}
	config := DefaultConfig()
	config.PatternConfig = DefaultPatternConfig()
	config.PatternConfig.UseLLMClassifier = false
	config.MaxTurns = 1
	config.MaxToolExecutions = 50
	ag := NewAgent(&mockBackend{}, model, WithConfig(config), WithMemory(NewMemoryWithStore(store)))
	ag.RegisterTool(&mockCalculatorTool{})
	require.NoError(t, ag.PrepareProjectSession(ctx, child))
	response, err := ag.Chat(WithProjectExecution(ctx, child), child.SessionID, "go")
	require.NoError(t, err)
	require.Equal(t, "synthesized answer", response.Content)
	require.Equal(t, 2, model.calls())
	require.GreaterOrEqual(t, len(model.messages), 4)
	for _, messages := range model.messages {
		var sent string
		for _, message := range messages {
			sent += message.Content
		}
		require.Equal(t, 1, strings.Count(sent, "inherited-sentinel"))
	}
}

func TestProjectParentContextSurvivesInLoopFold(t *testing.T) {
	ctx := context.Background()
	model := &foldingStream{steps: 24, refuseFolds: 1}
	ag, store := foldingAgent(t, model)
	require.NoError(t, store.InitializeProjectSessions(ctx))
	id, err := store.ProjectSessionStoreID(ctx)
	require.NoError(t, err)
	root := ProjectSessionRecord{StoreID: id, SessionID: "root", ProjectID: "project", AgentID: "parent"}
	child := ProjectSessionRecord{StoreID: id, SessionID: "child", ProjectID: "project", ParentSessionID: "root", AgentID: "helper"}
	_, err = store.CreateProjectSession(ctx, root)
	require.NoError(t, err)
	_, err = store.CreateProjectSession(ctx, child)
	require.NoError(t, err)
	parent := Message{Role: "user", Content: "inherited-sentinel", SessionContext: types.SessionContextShared, Timestamp: time.Now()}
	require.NoError(t, store.SaveMessage(ctx, root.SessionID, &parent, false))
	require.NoError(t, ag.PrepareProjectSession(ctx, child))
	response, err := ag.Chat(WithProjectExecution(ctx, child), child.SessionID, "do the long job")
	require.NoError(t, err)
	require.Equal(t, "final answer", response.Content)
	require.Positive(t, model.folds)
	for i, messages := range model.sent {
		if model.foldAt[i] {
			continue
		}
		var sent string
		for _, message := range messages {
			sent += message.Content
		}
		require.Equal(t, 1, strings.Count(sent, "inherited-sentinel"), "provider call %d", i)
	}
	session, ok := ag.memory.GetSession(child.SessionID)
	require.True(t, ok)
	var openingID int64
	for _, message := range rawSessionMessages(session) {
		if message.Role == "user" && message.Content == "do the long job" {
			openingID, err = strconv.ParseInt(message.ID, 10, 64)
			require.NoError(t, err)
		}
	}
	require.Positive(t, openingID)
	require.NoError(t, store.FoldMessages(ctx, child.SessionID, []int64{openingID}, 100, "folded opening"))
	other := types.ContextWithUserID(ctx, "another-owner")
	_, err = store.ProjectTurnOpeningMessageID(other, child.SessionID, 1)
	require.ErrorIs(t, err, ErrSessionNotFound)
	ag.memory.DeleteSession(child.SessionID)
	require.NoError(t, ag.PrepareProjectSession(ctx, child))
	for _, cold := range []bool{false, true} {
		t.Run(map[bool]string{false: "warm", true: "cold"}[cold], func(t *testing.T) {
			if cold {
				ag.memory.DeleteSession(child.SessionID)
				require.NoError(t, ag.PrepareProjectSession(ctx, child))
			}
			session, ok := ag.memory.GetSession(child.SessionID)
			require.True(t, ok)
			for _, message := range rawSessionMessages(session) {
				require.NotEqual(t, "do the long job", message.Content, "opening row must be folded for this regression")
			}
			restored, err := ag.restoreProjectParentContext(WithProjectExecution(ctx, child), session)
			require.NoError(t, err)
			require.Contains(t, restored.Value(projectParentContextKey{}), "inherited-sentinel")
		})
	}
}

func TestProjectParentReadFailureDoesNotAppendTurn(t *testing.T) {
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
	failure := errors.New("parent read failed")
	llm := &capturingLLM{}
	ag := NewAgent(&mockBackend{}, llm, WithMemory(NewMemoryWithStore(failingParentContextStore{store, failure})))
	require.NoError(t, ag.PrepareProjectSession(ctx, child))
	_, err = ag.Chat(WithProjectExecution(ctx, child), child.SessionID, "child request")
	require.ErrorIs(t, err, failure)
	require.Zero(t, llm.calls)
	persisted, err := store.LoadSession(ctx, child.SessionID)
	require.NoError(t, err)
	require.Empty(t, persisted.Messages)

	ag.memory.store = unsafeParentContextStore{store}
	_, err = ag.Chat(WithProjectExecution(ctx, child), child.SessionID, "child request")
	require.ErrorContains(t, err, "non-inheritable")
	require.Zero(t, llm.calls)
	persisted, err = store.LoadSession(ctx, child.SessionID)
	require.NoError(t, err)
	require.Empty(t, persisted.Messages)
}

func TestProjectParentContextSkipsRootAndLegacy(t *testing.T) {
	ctx := context.Background()
	store, err := NewSessionStore(filepath.Join(t.TempDir(), "sessions.db"), observability.NewNoOpTracer())
	require.NoError(t, err)
	defer store.Close()
	require.NoError(t, store.InitializeProjectSessions(ctx))
	id, err := store.ProjectSessionStoreID(ctx)
	require.NoError(t, err)
	root := ProjectSessionRecord{StoreID: id, SessionID: "root", ProjectID: "project", AgentID: "parent"}
	_, err = store.CreateProjectSession(ctx, root)
	require.NoError(t, err)
	ag := NewAgent(&mockBackend{}, &capturingLLM{}, WithMemory(NewMemoryWithStore(
		failingParentContextStore{store, errors.New("unexpected parent read")})))
	got, err := ag.withProjectParentContext(WithProjectExecution(ctx, root), root.SessionID)
	require.NoError(t, err)
	require.Empty(t, got.Value(projectParentContextKey{}))
	got, err = ag.withProjectParentContext(ctx, "legacy")
	require.NoError(t, err)
	require.Nil(t, got.Value(projectParentContextKey{}))
}

func TestProjectParentContextTooLargeFailsWithoutRunningTools(t *testing.T) {
	ctx := context.Background()
	model := &windowedModel{limit: 1000, fanOut: 1}
	ag, store := windowedAgent(t, model, 10)
	require.NoError(t, store.InitializeProjectSessions(ctx))
	id, err := store.ProjectSessionStoreID(ctx)
	require.NoError(t, err)
	root := ProjectSessionRecord{StoreID: id, SessionID: "root", ProjectID: "project", AgentID: "parent"}
	child := ProjectSessionRecord{StoreID: id, SessionID: "child", ProjectID: "project", ParentSessionID: "root", AgentID: "helper"}
	_, err = store.CreateProjectSession(ctx, root)
	require.NoError(t, err)
	_, err = store.CreateProjectSession(ctx, child)
	require.NoError(t, err)
	message := Message{Role: "user", Content: strings.Repeat("x", 20000), SessionContext: types.SessionContextShared, Timestamp: time.Now()}
	require.NoError(t, store.SaveMessage(ctx, root.SessionID, &message, false))
	require.NoError(t, ag.PrepareProjectSession(ctx, child))
	_, err = ag.Chat(WithProjectExecution(ctx, child), child.SessionID, "go")
	require.Error(t, err)
	messages, err := store.LoadMessages(ctx, child.SessionID)
	require.NoError(t, err)
	for _, msg := range messages {
		require.NotEqual(t, "tool", msg.Role)
	}
}
