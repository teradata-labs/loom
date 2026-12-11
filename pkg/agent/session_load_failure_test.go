// Copyright 2026 Teradata
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
package agent

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/teradata-labs/loom/pkg/observability"
	"github.com/teradata-labs/loom/pkg/shuttle"
	"github.com/teradata-labs/loom/pkg/types"
)

type failingSessionLoad struct {
	SessionStorage
	err error
}

type failingSessionSummary struct {
	SessionStorage
	err error
}

// Insert a competing session after the caller has observed the ID as absent.
type competingSessionCreate struct {
	SessionStorage
	winnerCtx context.Context
	winner    *Session
}

func (s competingSessionCreate) SessionExists(ctx context.Context, id string) (bool, error) {
	exists, err := s.SessionStorage.SessionExists(ctx, id)
	if err != nil || exists {
		return exists, err
	}
	if err := s.SessionStorage.SaveSession(s.winnerCtx, s.winner); err != nil {
		return false, err
	}
	return false, nil
}

func (s competingSessionCreate) CreateSessionIfAbsent(ctx context.Context, session *Session) (bool, error) {
	return s.SessionStorage.(AtomicSessionCreator).CreateSessionIfAbsent(ctx, session)
}

type failedCollisionReload struct {
	competingSessionCreate
	loads int
	err   error
}

func (s *failedCollisionReload) LoadSession(ctx context.Context, id string) (*Session, error) {
	s.loads++
	if s.loads > 1 {
		return nil, s.err
	}
	return s.SessionStorage.LoadSession(ctx, id)
}

type failingAtomicCreate struct {
	SessionStorage
	err error
}

type failingSessionUpdate struct {
	SessionStorage
}

func (s failingSessionUpdate) SaveSession(context.Context, *Session) error {
	return errors.New("unexpected second session write")
}

func (s failingSessionUpdate) CreateSessionIfAbsent(ctx context.Context, session *Session) (bool, error) {
	return s.SessionStorage.(AtomicSessionCreator).CreateSessionIfAbsent(ctx, session)
}

func (s failingAtomicCreate) CreateSessionIfAbsent(context.Context, *Session) (bool, error) {
	return false, s.err
}

func (s failingSessionSummary) LoadMemorySnapshots(context.Context, string, string, int) ([]MemorySnapshot, error) {
	return nil, s.err
}

type failingSessionCreate struct {
	SessionStorage
	existsErr error
	saveErr   error
}

func (s failingSessionCreate) SessionExists(ctx context.Context, id string) (bool, error) {
	if s.existsErr != nil {
		return false, s.existsErr
	}
	return s.SessionStorage.SessionExists(ctx, id)
}

func (s failingSessionCreate) SaveSession(ctx context.Context, session *Session) error {
	if s.saveErr != nil {
		return s.saveErr
	}
	return s.SessionStorage.SaveSession(ctx, session)
}

func (s failingSessionLoad) LoadSession(context.Context, string) (*Session, error) {
	return nil, s.err
}

func TestSessionCreateFailuresDoNotCacheSession(t *testing.T) {
	store, err := NewSessionStore(filepath.Join(t.TempDir(), "sessions.db"), observability.NewNoOpTracer())
	require.NoError(t, err)
	defer store.Close()
	failure := errors.New("storage unavailable")
	for _, wrapped := range []SessionStorage{
		failingSessionCreate{SessionStorage: store, existsErr: failure},
		failingSessionCreate{SessionStorage: store, saveErr: failure},
		failingAtomicCreate{SessionStorage: store, err: failure},
	} {
		m := NewMemoryWithStore(wrapped)
		created, err := m.GetOrCreateSessionWithAgentChecked(context.Background(), "new", "agent", "")
		require.Nil(t, created)
		require.ErrorIs(t, err, failure)
		_, ok := m.GetSession("new")
		require.False(t, ok)
	}
}

func TestNamedSessionCreatedWithoutSecondWrite(t *testing.T) {
	store, err := NewSessionStore(filepath.Join(t.TempDir(), "sessions.db"), observability.NewNoOpTracer())
	require.NoError(t, err)
	defer store.Close()
	ag := NewAgent(nil, nil, WithMemory(NewMemoryWithStore(failingSessionUpdate{store})))
	created, err := ag.CreateSessionChecked(context.Background(), "named", "display name")
	require.NoError(t, err)
	require.Equal(t, "display name", created.Name)
	persisted, err := store.LoadSession(context.Background(), "named")
	require.NoError(t, err)
	require.Equal(t, "display name", persisted.Name)
}

func TestExistingSessionNameSaveFailureCanRetry(t *testing.T) {
	store, err := NewSessionStore(filepath.Join(t.TempDir(), "sessions.db"), observability.NewNoOpTracer())
	require.NoError(t, err)
	defer store.Close()
	memory := NewMemoryWithStore(store)
	ag := NewAgent(nil, nil, WithMemory(memory))
	_, err = ag.CreateSessionChecked(context.Background(), "existing-name", "")
	require.NoError(t, err)
	memory.store = failingSessionUpdate{store}
	_, err = ag.CreateSessionChecked(context.Background(), "existing-name", "new name")
	require.Error(t, err)
	memory.store = store
	_, err = ag.CreateSessionChecked(context.Background(), "existing-name", "new name")
	require.NoError(t, err)
	persisted, err := store.LoadSession(context.Background(), "existing-name")
	require.NoError(t, err)
	require.Equal(t, "new name", persisted.Name)
}

func TestSessionCreateCollisionReloadFailureDoesNotCache(t *testing.T) {
	store, err := NewSessionStore(filepath.Join(t.TempDir(), "sessions.db"), observability.NewNoOpTracer())
	require.NoError(t, err)
	defer store.Close()
	ctx := types.ContextWithUserID(context.Background(), "owner")
	failure := errors.New("reload unavailable")
	wrapped := &failedCollisionReload{
		competingSessionCreate: competingSessionCreate{
			SessionStorage: store, winnerCtx: ctx,
			winner: &Session{ID: "race", AgentID: "winner", Context: map[string]interface{}{}},
		},
		err: failure,
	}
	m := NewMemoryWithStore(wrapped)
	got, err := m.GetOrCreateSessionWithAgentChecked(ctx, "race", "loser", "")
	require.Nil(t, got)
	require.ErrorIs(t, err, failure)
	_, cached := m.GetSession("race")
	require.False(t, cached)
	winner, err := store.LoadSession(ctx, "race")
	require.NoError(t, err)
	require.Equal(t, "winner", winner.AgentID)
}

func TestSessionLoadFailureDoesNotCreateSession(t *testing.T) {
	store, err := NewSessionStore(filepath.Join(t.TempDir(), "sessions.db"), observability.NewNoOpTracer())
	require.NoError(t, err)
	defer store.Close()
	ctx := types.ContextWithUserID(context.Background(), "owner")
	m := NewMemoryWithStore(store)
	original, err := m.getOrCreateSessionWithAgent(ctx, "existing", "agent", "")
	require.NoError(t, err)
	require.NotNil(t, original)
	other := types.ContextWithUserID(context.Background(), "other")
	_, err = m.getOrCreateSessionWithAgent(other, "existing", "agent", "")
	require.ErrorIs(t, err, ErrSessionNotFound)
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	_, err = m.getOrCreateSessionWithAgent(cancelled, "existing", "agent", "")
	require.ErrorIs(t, err, context.Canceled)
	m.DeleteSession("existing")

	for _, failure := range []error{errors.New("storage unavailable"), context.DeadlineExceeded, context.Canceled} {
		m.store = failingSessionLoad{store, failure}
		created, err := m.getOrCreateSessionWithAgent(ctx, "existing", "agent", "")
		require.ErrorIs(t, err, failure)
		require.Nil(t, created)
		_, ok := m.GetSession("existing")
		require.False(t, ok)
	}
	summaryFailure := errors.New("summary unavailable")
	m.store = failingSessionSummary{store, summaryFailure}
	_, err = m.getOrCreateSessionWithAgent(ctx, "existing", "agent", "")
	require.ErrorIs(t, err, summaryFailure)
	_, ok := m.GetSession("existing")
	require.False(t, ok)
	m.store = store
	loaded, err := m.getOrCreateSessionWithAgent(ctx, "existing", "agent", "")
	require.NoError(t, err)
	require.Equal(t, original.Incarnation, loaded.Incarnation)
	m.DeleteSession("existing")
	_, err = m.getOrCreateSessionWithAgent(other, "existing", "agent", "")
	require.ErrorIs(t, err, ErrSessionNotFound)
	_, ok = m.GetSession("existing")
	require.False(t, ok)
}

func TestSessionCreateConcurrentWinner(t *testing.T) {
	for _, foreign := range []bool{false, true} {
		t.Run(map[bool]string{false: "same-owner", true: "foreign-owner"}[foreign], func(t *testing.T) {
			store, err := NewSessionStore(filepath.Join(t.TempDir(), "sessions.db"), observability.NewNoOpTracer())
			require.NoError(t, err)
			defer store.Close()
			ctx := types.ContextWithUserID(context.Background(), "owner")
			winnerCtx := ctx
			if foreign {
				winnerCtx = types.ContextWithUserID(context.Background(), "other")
			}
			winner := &Session{ID: "race", AgentID: "winner", Context: map[string]interface{}{"winner": true}}
			m := NewMemoryWithStore(competingSessionCreate{store, winnerCtx, winner})
			got, err := m.GetOrCreateSessionWithAgentChecked(ctx, winner.ID, "loser", "")
			if foreign {
				require.ErrorIs(t, err, ErrSessionNotFound)
				require.Nil(t, got)
				_, cached := m.GetSession(winner.ID)
				require.False(t, cached)
			} else {
				require.NoError(t, err)
				require.Equal(t, "winner", got.AgentID)
				require.Equal(t, true, got.Context["winner"])
			}
			persisted, err := store.LoadSession(winnerCtx, winner.ID)
			require.NoError(t, err)
			require.Equal(t, "winner", persisted.AgentID)
			require.Equal(t, true, persisted.Context["winner"])
		})
	}
}

func TestResumeLoadFailurePreservesParkedRequest(t *testing.T) {
	f := newParkFixture(t, []shuttle.Hook{scopedAskHook{tool: "export_csv"}}, twoCallBatch(), "read_table", "export_csv")
	ctx := context.Background()
	_, err := f.ag.Chat(ctx, "held-session", "go")
	var parked *TurnParkedError
	require.ErrorAs(t, err, &parked)
	held := f.pendingParked(t, "held-session")
	f.ag.memory.DeleteSession("held-session")
	failure := errors.New("storage unavailable")
	f.ag.memory.store = failingSessionLoad{f.sessions, failure}

	_, err = f.ag.ResumeChat(ctx, "held-session", ParkDecision{RequestID: held.ID, Approved: true}, nil)
	require.ErrorIs(t, err, failure)
	require.Equal(t, held.ID, f.pendingParked(t, "held-session").ID)
	require.Zero(t, f.tools["export_csv"].runs.Load())
	f.ag.memory.store = f.sessions
	require.NoError(t, f.sessions.DeleteSession(ctx, "held-session"))
	_, err = f.ag.ResumeChat(ctx, "held-session", ParkDecision{RequestID: held.ID, Approved: true}, nil)
	require.ErrorIs(t, err, ErrSessionNotFound)
	require.Equal(t, held.ID, f.pendingParked(t, "held-session").ID)
	exists, err := f.sessions.SessionExists(ctx, "held-session")
	require.NoError(t, err)
	require.False(t, exists)
	require.Zero(t, f.tools["export_csv"].runs.Load())
}

func TestResumeAfterLoadFailureRecoversParkedRequest(t *testing.T) {
	f := newParkFixture(t, []shuttle.Hook{scopedAskHook{tool: "export_csv"}}, twoCallBatch(), "read_table", "export_csv")
	ctx := context.Background()
	_, err := f.ag.Chat(ctx, "recover-session", "go")
	var parked *TurnParkedError
	require.ErrorAs(t, err, &parked)
	held := f.pendingParked(t, "recover-session")
	f.ag.memory.DeleteSession("recover-session")
	failure := errors.New("storage unavailable")
	f.ag.memory.store = failingSessionLoad{f.sessions, failure}
	decision := ParkDecision{RequestID: held.ID, ItemIDs: paramKeys(held), Approved: true}
	_, err = f.ag.ResumeChat(ctx, "recover-session", decision, nil)
	require.ErrorIs(t, err, failure)
	require.Equal(t, held.ID, f.pendingParked(t, "recover-session").ID)
	f.ag.memory.store = f.sessions
	response, err := f.ag.ResumeChat(ctx, "recover-session", decision, nil)
	require.NoError(t, err)
	require.Equal(t, "continued", response.Content)
	require.EqualValues(t, 1, f.tools["export_csv"].runs.Load())
}
