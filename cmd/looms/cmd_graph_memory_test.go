// Copyright 2026 Teradata
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//	http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

//go:build fts5

package main

import (
	"bytes"
	"context"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/teradata-labs/loom/pkg/memory"
	"github.com/teradata-labs/loom/pkg/observability"
	"github.com/teradata-labs/loom/pkg/storage/backend"
	"github.com/teradata-labs/loom/pkg/types"
)

// setupGraphMemoryAdoptTest points the global config at a fresh SQLite
// database and resets the adopt flags.
func setupGraphMemoryAdoptTest(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	orig := config
	config = &Config{
		DataDir: dir,
		Storage: StorageBackendConfig{
			Backend: "sqlite",
			SQLite:  SQLiteConfig{Path: filepath.Join(dir, "loom.db")},
		},
	}
	t.Cleanup(func() {
		config = orig
		graphMemoryAdoptTo, graphMemoryAdoptAgent, graphMemoryAdoptDryRun, graphMemoryAdoptKeep = "", "", false, false
	})
	graphMemoryAdoptTo, graphMemoryAdoptAgent, graphMemoryAdoptDryRun, graphMemoryAdoptKeep = "", "", false, false
}

// withGraphStore opens the configured backend, optionally migrates it, and
// hands its graph memory store to fn.
func withGraphStore(t *testing.T, migrate bool, fn func(memory.GraphMemoryStore)) {
	t.Helper()
	ctx := context.Background()
	b, err := backend.NewStorageBackend(ctx, config.BuildProtoStorageConfig(), observability.NewNoOpTracer())
	require.NoError(t, err)
	defer func() { _ = b.Close() }()
	if migrate {
		require.NoError(t, b.Migrate(ctx))
	}
	if fn != nil {
		gmp, ok := b.(backend.GraphMemoryProvider)
		require.True(t, ok)
		fn(gmp.GraphMemoryStore())
	}
}

func runAdopt(t *testing.T) (string, error) {
	t.Helper()
	buf := new(bytes.Buffer)
	graphMemoryAdoptCmd.SetOut(buf)
	graphMemoryAdoptCmd.SetErr(buf)
	err := runGraphMemoryAdopt(graphMemoryAdoptCmd, nil)
	return buf.String(), err
}

// The upgrade path for a one-person SQLite deployment: memory written before
// per-user scoping is under the default user; after adopt, the named person
// reaches it, lessons included.
func TestGraphMemoryAdopt_GivesLegacyMemoryToOnePerson(t *testing.T) {
	setupGraphMemoryAdoptTest(t)
	legacy := types.ContextWithUserID(context.Background(), types.DefaultUserID)
	withGraphStore(t, true, func(s memory.GraphMemoryStore) {
		_, err := s.CreateEntity(legacy, &memory.Entity{AgentID: "helper", Name: "mom", EntityType: "person"})
		require.NoError(t, err)
		_, err = s.Remember(legacy, &memory.Memory{AgentID: "helper", Content: "mom waters the garden on Sundays", MemoryType: memory.MemoryTypeFact, Salience: 0.8})
		require.NoError(t, err)
		_, err = s.Remember(legacy, &memory.Memory{AgentID: "helper__lessons", Content: "declare 16-digit ids BIGINT", MemoryType: memory.MemoryTypeLesson, Salience: 0.9})
		require.NoError(t, err)
	})

	graphMemoryAdoptTo = "alice"
	graphMemoryAdoptDryRun = true
	out, err := runAdopt(t)
	require.NoError(t, err)
	assert.Contains(t, out, "Would move to alice (every agent): 1 entities, 0 relationships, 1 memories, 1 lessons.")

	graphMemoryAdoptDryRun = false
	out, err = runAdopt(t)
	require.NoError(t, err)
	assert.Contains(t, out, "Moved to alice (every agent): 1 entities, 0 relationships, 1 memories, 1 lessons.")
	assert.NotContains(t, out, "Left")

	alice := types.ContextWithUserID(context.Background(), "alice")
	withGraphStore(t, false, func(s memory.GraphMemoryStore) {
		_, err := s.GetEntity(alice, "helper", "mom")
		require.NoError(t, err)
		got, err := s.Recall(alice, memory.RecallOpts{AgentID: "helper", Query: "garden Sundays", Limit: 5})
		require.NoError(t, err)
		assert.Len(t, got, 1)
		lessons, err := s.Recall(alice, memory.RecallOpts{AgentID: "helper__lessons", MemoryType: memory.MemoryTypeLesson, Limit: 5})
		require.NoError(t, err)
		assert.Len(t, lessons, 1)
	})
}

func TestGraphMemoryAdopt_KeepLessons(t *testing.T) {
	setupGraphMemoryAdoptTest(t)
	legacy := types.ContextWithUserID(context.Background(), types.DefaultUserID)
	withGraphStore(t, true, func(s memory.GraphMemoryStore) {
		_, err := s.Remember(legacy, &memory.Memory{AgentID: "helper__lessons", Content: "declare 16-digit ids BIGINT", MemoryType: memory.MemoryTypeLesson, Salience: 0.9})
		require.NoError(t, err)
	})

	graphMemoryAdoptTo = "alice"
	graphMemoryAdoptKeep = true
	out, err := runAdopt(t)
	require.NoError(t, err)
	assert.Contains(t, out, "0 lessons.")
	assert.Contains(t, out, "Left 1 lessons shared by everyone using the agent.")
}

func TestGraphMemoryAdopt_RefusesBeforeUpgrade(t *testing.T) {
	setupGraphMemoryAdoptTest(t)
	graphMemoryAdoptTo = "alice"
	_, err := runAdopt(t)
	require.Error(t, err)
	assert.Contains(t, err.Error(), `run "looms upgrade" first`)
}

func TestGraphMemoryAdopt_PostgresHasNothingToAdopt(t *testing.T) {
	setupGraphMemoryAdoptTest(t)
	config.Storage.Backend = "postgres"
	graphMemoryAdoptTo = "alice"
	out, err := runAdopt(t)
	require.NoError(t, err)
	assert.Contains(t, out, "Nothing to adopt")
}
