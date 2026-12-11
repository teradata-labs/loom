// Copyright 2026 Teradata
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
package postgres

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/teradata-labs/loom/pkg/agent"
	"github.com/teradata-labs/loom/pkg/observability"
)

type unavailableSessionLoad struct {
	agent.SessionStorage
	err error
}

type competingSessionCreate struct {
	agent.SessionStorage
	winnerCtx context.Context
	winner    *agent.Session
}

type failingSessionUpdate struct {
	agent.SessionStorage
}

func (s failingSessionUpdate) SaveSession(context.Context, *agent.Session) error {
	return errors.New("unexpected second session write")
}

func (s failingSessionUpdate) CreateSessionIfAbsent(ctx context.Context, session *agent.Session) (bool, error) {
	return s.SessionStorage.(agent.AtomicSessionCreator).CreateSessionIfAbsent(ctx, session)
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

func (s competingSessionCreate) CreateSessionIfAbsent(ctx context.Context, session *agent.Session) (bool, error) {
	return s.SessionStorage.(agent.AtomicSessionCreator).CreateSessionIfAbsent(ctx, session)
}

func (s unavailableSessionLoad) LoadSession(context.Context, string) (*agent.Session, error) {
	return nil, s.err
}

func TestPostgresSessionLoadFailureDoesNotCreate(t *testing.T) {
	admin := migratedAdminPool(t)
	store := NewSessionStore(rlsSubjectPool(t, admin), observability.NewNoOpTracer(), nil)
	ctx := ContextWithUserID(context.Background(), "owner-"+uuid.NewString())
	id := uuid.NewString()
	initial := agent.NewMemoryWithStore(store)
	_, err := initial.GetOrCreateSessionWithAgentChecked(ctx, id, "agent", "")
	require.NoError(t, err)
	failure := errors.New("storage unavailable")
	restarted := agent.NewMemoryWithStore(unavailableSessionLoad{store, failure})
	_, err = restarted.GetOrCreateSessionWithAgentChecked(ctx, id, "agent", "")
	require.ErrorIs(t, err, failure)
	_, ok := restarted.GetSession(id)
	require.False(t, ok)
	other := ContextWithUserID(context.Background(), "other-"+uuid.NewString())
	_, err = agent.NewMemoryWithStore(store).GetOrCreateSessionWithAgentChecked(other, id, "agent", "")
	require.Error(t, err)
	_, err = agent.NewMemoryWithStore(store).GetOrCreateSessionWithAgentChecked(ctx, id, "agent", "")
	require.NoError(t, err)
}

func TestPostgresSessionLoadFailureSoftDeletedIDDoesNotCreateFreshSession(t *testing.T) {
	admin := migratedAdminPool(t)
	store := NewSessionStore(rlsSubjectPool(t, admin), observability.NewNoOpTracer(), nil)
	ctx := ContextWithUserID(context.Background(), "owner-"+uuid.NewString())
	id := uuid.NewString()
	_, err := agent.NewMemoryWithStore(store).GetOrCreateSessionWithAgentChecked(ctx, id, "original", "")
	require.NoError(t, err)
	require.NoError(t, store.SoftDeleteSession(ctx, id))
	memory := agent.NewMemoryWithStore(store)
	_, err = memory.GetOrCreateSessionWithAgentChecked(ctx, id, "replacement", "")
	require.ErrorIs(t, err, agent.ErrSessionNotFound)
	_, cached := memory.GetSession(id)
	require.False(t, cached)
	require.NoError(t, store.RestoreSession(ctx, id))
	original, err := store.LoadSession(ctx, id)
	require.NoError(t, err)
	require.Equal(t, "original", original.AgentID)
}

func TestPostgresNamedSessionCreatedWithoutSecondWrite(t *testing.T) {
	admin := migratedAdminPool(t)
	store := NewSessionStore(rlsSubjectPool(t, admin), observability.NewNoOpTracer(), nil)
	ctx := ContextWithUserID(context.Background(), "owner-"+uuid.NewString())
	ag := agent.NewAgent(nil, nil, agent.WithMemory(agent.NewMemoryWithStore(failingSessionUpdate{store})))
	id := uuid.NewString()
	created, err := ag.CreateSessionChecked(ctx, id, "display name")
	require.NoError(t, err)
	require.Equal(t, "display name", created.Name)
	persisted, err := store.LoadSession(ctx, id)
	require.NoError(t, err)
	require.Equal(t, "display name", persisted.Name)
}

func TestPostgresSessionCreateConcurrentWinner(t *testing.T) {
	admin := migratedAdminPool(t)
	store := NewSessionStore(rlsSubjectPool(t, admin), observability.NewNoOpTracer(), nil)
	for _, foreign := range []bool{false, true} {
		t.Run(map[bool]string{false: "same-owner", true: "foreign-owner"}[foreign], func(t *testing.T) {
			ctx := ContextWithUserID(context.Background(), "owner-"+uuid.NewString())
			winnerCtx := ctx
			if foreign {
				winnerCtx = ContextWithUserID(context.Background(), "other-"+uuid.NewString())
			}
			now := time.Now()
			winner := &agent.Session{
				ID: uuid.NewString(), AgentID: "winner", Context: map[string]interface{}{"winner": true},
				CreatedAt: now, UpdatedAt: now,
			}
			m := agent.NewMemoryWithStore(competingSessionCreate{store, winnerCtx, winner})
			got, err := m.GetOrCreateSessionWithAgentChecked(ctx, winner.ID, "loser", "")
			if foreign {
				require.ErrorIs(t, err, agent.ErrSessionNotFound)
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
			require.NotNil(t, persisted)
			require.Equal(t, "winner", persisted.AgentID)
			require.Equal(t, true, persisted.Context["winner"])
		})
	}
}
