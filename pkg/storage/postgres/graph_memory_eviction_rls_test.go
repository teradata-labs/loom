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
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/teradata-labs/loom/pkg/memory"
	"github.com/teradata-labs/loom/pkg/observability"
)

// TestGraphMemoryStore_Sweep_RLSSubjectRole verifies the cross-tenant sweep
// does not report success on zero rows when the connected role is subject to
// row-level security: it returns ErrSweepNeedsRLSBypass and leaves rows intact.
// The same sweep on the bypass-capable pool evicts across users.
func TestGraphMemoryStore_Sweep_RLSSubjectRole(t *testing.T) {
	admin := migratedAdminPool(t)
	appPool := rlsSubjectPool(t, admin)
	ctx := context.Background()

	appStore := NewGraphMemoryStore(appPool, evictTokenCounter{}, observability.NewNoOpTracer())
	adminStore := NewGraphMemoryStore(admin, evictTokenCounter{}, observability.NewNoOpTracer())

	agentID := fmt.Sprintf("evict-rls-agent-%d", time.Now().UnixNano())
	t.Cleanup(func() {
		_, _ = admin.Exec(context.Background(), "DELETE FROM graph_memories WHERE agent_id = $1", agentID)
	})

	for _, u := range []string{"rls-user-a", "rls-user-b"} {
		_, err := appStore.Remember(ContextWithUserID(ctx, u), &memory.Memory{
			AgentID: agentID, Content: "stale lesson " + u, MemoryType: memory.MemoryTypeFact, Salience: 0.3,
		})
		require.NoError(t, err)
	}

	opts := memory.EvictionOptions{AgentID: agentID, MinSalience: 0.6, MaxAccessCount: 1_000_000}

	// RLS-subject role: loud failure for both phases, nothing changed.
	n, err := appStore.EvictStaleMemories(ctx, opts)
	require.ErrorIs(t, err, ErrSweepNeedsRLSBypass)
	assert.Equal(t, 0, n)
	require.ErrorIs(t, appStore.DecayIdle(ctx, time.Hour, 0.5), ErrSweepNeedsRLSBypass)

	var live int
	require.NoError(t, admin.QueryRow(ctx,
		`SELECT count(*) FROM graph_memories WHERE agent_id = $1 AND (expires_at IS NULL OR expires_at > NOW())`,
		agentID).Scan(&live))
	assert.Equal(t, 2, live, "a refused sweep must not change rows")

	// Bypass-capable role: evicts both users' rows.
	n, err = adminStore.EvictStaleMemories(ctx, opts)
	require.NoError(t, err)
	assert.Equal(t, 2, n)

	// The startup preflight agrees with the sweep: refused for the RLS-subject
	// role, accepted for the bypass-capable one.
	require.ErrorIs(t, appStore.CheckSweepPrivilege(ctx), ErrSweepNeedsRLSBypass)
	require.NoError(t, adminStore.CheckSweepPrivilege(ctx))
}
