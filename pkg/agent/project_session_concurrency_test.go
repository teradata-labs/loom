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
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/teradata-labs/loom/pkg/observability"
)

func TestSQLiteProjectSessionsConcurrentConnections(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "sessions.db")
	a, err := NewSessionStore(path, observability.NewNoOpTracer())
	require.NoError(t, err)
	defer a.Close()
	require.NoError(t, a.InitializeProjectSessions(ctx))
	b, err := NewSessionStore(path, observability.NewNoOpTracer())
	require.NoError(t, err)
	defer b.Close()
	id, err := a.ProjectSessionStoreID(ctx)
	require.NoError(t, err)

	for _, same := range []bool{true, false} {
		t.Run(fmt.Sprintf("matching=%t", same), func(t *testing.T) {
			project := fmt.Sprintf("project-%t", same)
			start := make(chan struct{})
			results := make(chan error, 2)
			var ready sync.WaitGroup
			ready.Add(2)
			for i, store := range []*SessionStore{a, b} {
				record := ProjectSessionRecord{StoreID: id, ProjectID: project, AgentID: "agent", SessionID: "root"}
				if !same {
					record.SessionID = fmt.Sprintf("root-%d", i)
				} else {
					record.SessionID = "same-root"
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
				require.True(t, (first == nil && errors.Is(second, ErrProjectSessionConflict)) ||
					(second == nil && errors.Is(first, ErrProjectSessionConflict)), "results: %v, %v", first, second)
			}
		})
	}
}
