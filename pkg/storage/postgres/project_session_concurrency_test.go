// Copyright 2026 Teradata
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
package postgres

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/teradata-labs/loom/pkg/agent"
	"github.com/teradata-labs/loom/pkg/observability"
)

func TestPostgresProjectSessionsConcurrentConnections(t *testing.T) {
	admin := projectMigratedAdminPool(t)
	pool := rlsSubjectPool(t, admin)
	a := NewSessionStore(pool, observability.NewNoOpTracer(), nil)
	b := NewSessionStore(pool, observability.NewNoOpTracer(), nil)
	ctx := ContextWithUserID(context.Background(), "owner-"+uuid.NewString())
	id, err := a.ProjectSessionStoreID(ctx)
	require.NoError(t, err)

	for _, same := range []bool{true, false} {
		t.Run(fmt.Sprintf("matching=%t", same), func(t *testing.T) {
			project, session := uuid.NewString(), uuid.NewString()
			start := make(chan struct{})
			results := make(chan error, 2)
			var ready sync.WaitGroup
			ready.Add(2)
			for _, store := range []*SessionStore{a, b} {
				record := agent.ProjectSessionRecord{StoreID: id, ProjectID: project, AgentID: "agent", SessionID: session}
				if !same {
					record.SessionID = uuid.NewString()
				}
				go func() {
					ready.Done()
					<-start
					_, err := store.CreateProjectSession(ctx, record)
					results <- err
				}()
			}
			ready.Wait()
			close(start)
			first, second := <-results, <-results
			if same {
				require.NoError(t, first)
				require.NoError(t, second)
			} else {
				require.True(t, (first == nil && errors.Is(second, agent.ErrProjectSessionConflict)) ||
					(second == nil && errors.Is(first, agent.ErrProjectSessionConflict)), "results: %v, %v", first, second)
			}
		})
	}
}
