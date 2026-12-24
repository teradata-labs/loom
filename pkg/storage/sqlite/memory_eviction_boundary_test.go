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

package sqlite

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/teradata-labs/loom/pkg/memory"
)

// TestEvictStaleMemories_AgeBoundary guards the timestamp comparison between
// created_at (normalised through datetime() on insert) and datetime('now',
// '-N seconds'). A format mismatch would skew the cutoff by up to a day, so rows
// only minutes either side of the MinAge cutoff must be classified correctly.
func TestEvictStaleMemories_AgeBoundary(t *testing.T) {
	store := newTestGraphMemoryStore(t)
	ctx := context.Background()

	ids := map[string]string{}
	for name, age := range map[string]string{
		"older":   "-61 minutes",
		"younger": "-59 minutes",
	} {
		m, err := store.Remember(ctx, &memory.Memory{
			AgentID: "boundary-agent", Content: name, MemoryType: memory.MemoryTypeFact, Salience: 0.1,
		})
		require.NoError(t, err)
		ids[name] = m.ID
		_, err = store.db.ExecContext(ctx,
			`UPDATE graph_memories SET created_at = datetime('now', ?) WHERE id = ?`, age, m.ID)
		require.NoError(t, err)
	}

	evicted, err := store.EvictStaleMemories(ctx, memory.EvictionOptions{
		AgentID:        "boundary-agent",
		MinSalience:    0.5,
		MinAge:         time.Hour,
		MaxAccessCount: 1_000_000,
	})
	require.NoError(t, err)
	assert.Equal(t, 1, evicted, "only the row older than MinAge is evicted")

	var expiresOlder, expiresYounger *string
	require.NoError(t, store.db.QueryRowContext(ctx,
		`SELECT expires_at FROM graph_memories WHERE id = ?`, ids["older"]).Scan(&expiresOlder))
	require.NoError(t, store.db.QueryRowContext(ctx,
		`SELECT expires_at FROM graph_memories WHERE id = ?`, ids["younger"]).Scan(&expiresYounger))
	assert.NotNil(t, expiresOlder)
	assert.Nil(t, expiresYounger)
}

// TestDecayIdle_IdleBoundary checks the same cutoff for DecayIdle: only the row
// idle for longer than the window loses salience.
func TestDecayIdle_IdleBoundary(t *testing.T) {
	store := newTestGraphMemoryStore(t)
	ctx := context.Background()

	ids := map[string]string{}
	for name, age := range map[string]string{
		"idle":   "-61 minutes",
		"recent": "-59 minutes",
	} {
		m, err := store.Remember(ctx, &memory.Memory{
			AgentID: "boundary-agent", Content: name, MemoryType: memory.MemoryTypeFact, Salience: 0.8,
		})
		require.NoError(t, err)
		ids[name] = m.ID
		_, err = store.db.ExecContext(ctx,
			`UPDATE graph_memories SET created_at = datetime('now', ?) WHERE id = ?`, age, m.ID)
		require.NoError(t, err)
	}

	require.NoError(t, store.DecayIdle(ctx, time.Hour, 0.5))

	salience := func(id string) float64 {
		var s float64
		require.NoError(t, store.db.QueryRowContext(ctx,
			`SELECT salience FROM graph_memories WHERE id = ?`, id).Scan(&s))
		return s
	}
	assert.InDelta(t, 0.4, salience(ids["idle"]), 1e-9)
	assert.InDelta(t, 0.8, salience(ids["recent"]), 1e-9)
}
