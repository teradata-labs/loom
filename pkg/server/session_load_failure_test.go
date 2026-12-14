// Copyright 2026 Teradata
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
package server

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/agent"
	"github.com/teradata-labs/loom/pkg/observability"
	"github.com/teradata-labs/loom/pkg/types"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type failingSessionLoadStore struct {
	agent.SessionStorage
}

func TestSingleAgentLegacyTurnRejectsForeignCachedSession(t *testing.T) {
	ctx := types.ContextWithUserID(context.Background(), "owner")
	other := types.ContextWithUserID(context.Background(), "other")
	store, err := agent.NewSessionStore(filepath.Join(t.TempDir(), "sessions.db"), observability.NewNoOpTracer())
	require.NoError(t, err)
	defer func() { require.NoError(t, store.Close()) }()
	ag := agent.NewAgent(&mockBackend{}, &mockLLMProvider{responses: []string{"ok"}}, agent.WithMemory(agent.NewMemoryWithStore(store)))
	_, err = ag.CreateSessionChecked(ctx, "owned", "")
	require.NoError(t, err)
	srv := NewServer(ag, store)
	req := &loomv1.WeaveRequest{SessionId: "owned", Query: "hello"}
	_, err = srv.Weave(other, req)
	require.Equal(t, codes.NotFound, status.Code(err))
	stream := &mockStreamWeaveServer{ctx: other}
	require.Equal(t, codes.NotFound, status.Code(srv.StreamWeave(req, stream)))
}

func (s failingSessionLoadStore) LoadSession(context.Context, string) (*agent.Session, error) {
	return nil, errors.New("injected load failure")
}

func TestLegacyTurnsDoNotCreateSessionOnLoadFailure(t *testing.T) {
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
			failing := failingSessionLoadStore{store}
			ag := agent.NewAgent(&mockBackend{}, &mockLLMProvider{responses: []string{"ok"}}, agent.WithMemory(agent.NewMemoryWithStore(failing)))
			var svc loomv1.LoomServiceServer
			if multi {
				svc = NewMultiAgentServer(map[string]*agent.Agent{"default": ag}, failing)
			} else {
				svc = NewServer(ag, failing)
			}
			req := &loomv1.WeaveRequest{SessionId: "requested", Query: "hello"}
			_, err = svc.Weave(ctx, req)
			require.Error(t, err)
			stream := &mockStreamWeaveServer{ctx: ctx}
			require.Error(t, svc.StreamWeave(req, stream))
			_, ok := ag.GetSession(req.SessionId)
			require.False(t, ok)
			exists, err := store.SessionExists(ctx, req.SessionId)
			require.NoError(t, err)
			require.False(t, exists)
		})
	}
}
