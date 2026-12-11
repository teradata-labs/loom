// Copyright 2026 Teradata
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
package agent

import (
	"context"
	"path/filepath"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/teradata-labs/loom/pkg/observability"
)

func TestSQLiteProjectMigrationConcurrentOpen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sessions.db")
	db, err := OpenDB(DBConfig{Path: path})
	require.NoError(t, err)
	_, err = db.Exec("PRAGMA journal_mode=WAL")
	require.NoError(t, err)
	_, err = db.Exec(`CREATE TABLE sessions (
		id TEXT PRIMARY KEY, name TEXT, agent_id TEXT, parent_session_id TEXT,
		context_json TEXT, created_at INTEGER NOT NULL, incarnation INTEGER,
		updated_at INTEGER NOT NULL, total_cost_usd REAL DEFAULT 0,
		total_tokens INTEGER DEFAULT 0, user_id TEXT NOT NULL DEFAULT 'default-user',
		FOREIGN KEY (parent_session_id) REFERENCES sessions(id) ON DELETE SET NULL
	);
	INSERT INTO sessions(id, name, agent_id, context_json, created_at, updated_at) VALUES ('legacy', 'old', 'agent', '{}', 1, 1)`)
	require.NoError(t, err)
	require.NoError(t, db.Close())

	start := make(chan struct{})
	results := make(chan error, 2)
	ids := make(chan string, 2)
	var ready sync.WaitGroup
	ready.Add(2)
	for range 2 {
		go func() {
			ready.Done()
			<-start
			s, err := NewSessionStore(path, observability.NewNoOpTracer())
			if err == nil {
				var id string
				err = s.InitializeProjectSessions(context.Background())
				if err == nil {
					id, err = s.ProjectSessionStoreID(context.Background())
				}
				ids <- id
				_ = s.Close()
			}
			results <- err
		}()
	}
	ready.Wait()
	close(start)
	first, second := <-results, <-results
	require.NoError(t, first)
	require.NoError(t, second)
	id := <-ids
	require.Equal(t, id, <-ids)
	store, err := NewSessionStore(path, observability.NewNoOpTracer())
	require.NoError(t, err)
	defer store.Close()
	legacy, err := store.LoadSession(context.Background(), "legacy")
	require.NoError(t, err)
	require.Equal(t, "old", legacy.Name)
	_, err = store.GetProjectSession(context.Background(), id, "legacy")
	require.ErrorIs(t, err, ErrProjectSessionNotFound)
}
