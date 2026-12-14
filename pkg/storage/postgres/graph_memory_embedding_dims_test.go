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
package postgres

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/teradata-labs/loom/pkg/memory"
	"github.com/teradata-labs/loom/pkg/observability"
)

// unitVector returns a dim-length vector with a single 1.0 at position hot.
func unitVector(dim, hot int) []float32 {
	v := make([]float32, dim)
	v[hot] = 1
	return v
}

// TestGraphMemoryStore_MixedEmbeddingDimensions_Postgres pins that the
// embedding column is dimension-agnostic: memories embedded at 1536 (OpenAI
// text-embedding-3-small), 768 (common Ollama models) and 1024 (Titan V2) all
// store, and VectorRecall returns only rows of the queried embedding model, so
// a query never compares vectors of different dimensions. Needs pgvector; it
// skips when the extension is unavailable.
func TestGraphMemoryStore_MixedEmbeddingDimensions_Postgres(t *testing.T) {
	dsn := os.Getenv("TEST_POSTGRES_URL")
	if dsn == "" {
		t.Skip("TEST_POSTGRES_URL not set; skipping PostgreSQL store test")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err, "failed to connect to PostgreSQL")
	t.Cleanup(pool.Close)

	migrator, err := NewMigrator(pool, observability.NewNoOpTracer())
	require.NoError(t, err)
	require.NoError(t, migrator.MigrateUp(ctx), "failed to run migrations")

	store := NewGraphMemoryStore(pool, evictTokenCounter{}, observability.NewNoOpTracer())
	if !store.vectorColumnPresent(ctx) {
		t.Skip("pgvector not available on this server; vector column not created")
	}

	agentID := fmt.Sprintf("dims-agent-%d", time.Now().UnixNano())
	userCtx := ContextWithUserID(ctx, fmt.Sprintf("dims-user-%d", time.Now().UnixNano()))
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), "DELETE FROM graph_memories WHERE agent_id = $1", agentID)
	})

	cases := []struct {
		model string
		dim   int
	}{
		{"openai/text-embedding-3-small", 1536},
		{"ollama/nomic-embed-text", 768},
		{"amazon.titan-embed-text-v2:0", 1024},
	}
	for i, c := range cases {
		_, err := store.Remember(userCtx, &memory.Memory{
			AgentID:        agentID,
			Content:        fmt.Sprintf("lesson for %s", c.model),
			MemoryType:     memory.MemoryTypeFact,
			Salience:       0.9,
			Embedding:      unitVector(c.dim, i),
			EmbeddingModel: c.model,
		})
		require.NoError(t, err, "Remember with a %d-dimension embedding must succeed", c.dim)
	}

	for i, c := range cases {
		got, err := store.VectorRecall(userCtx, memory.VectorRecallOpts{
			AgentID:   agentID,
			Embedding: unitVector(c.dim, i),
			Model:     c.model,
			Threshold: 0.5,
			Limit:     10,
		})
		require.NoError(t, err, "VectorRecall at %d dimensions", c.dim)
		require.Len(t, got, 1, "only the row embedded by %s is a candidate", c.model)
		assert.Equal(t, fmt.Sprintf("lesson for %s", c.model), got[0].Content)
	}
}
