// Copyright 2026 Teradata
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
package server

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/agent"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type failingDeleteStore struct {
	agent.SessionStorage
}

func (f failingDeleteStore) DeleteSession(context.Context, string) error {
	return errors.New("delete rejected")
}

func TestDeleteSessionPreservesMemoryWhenStoreRejects(t *testing.T) {
	for _, multi := range []bool{false, true} {
		name := "single"
		if multi {
			name = "multi"
		}
		t.Run(name, func(t *testing.T) {
			ag := createTestAgent()
			ag.CreateSession(context.Background(), "delete-rejected", "")
			req := &loomv1.DeleteSessionRequest{SessionId: "delete-rejected"}
			var err error
			if multi {
				srv := NewMultiAgentServer(map[string]*agent.Agent{"agent": ag}, failingDeleteStore{})
				_, err = srv.DeleteSession(context.Background(), req)
			} else {
				srv := NewServer(ag, failingDeleteStore{})
				_, err = srv.DeleteSession(context.Background(), req)
			}
			require.Equal(t, codes.Internal, status.Code(err))
			_, ok := ag.GetSession(req.SessionId)
			require.True(t, ok)
		})
	}
}
