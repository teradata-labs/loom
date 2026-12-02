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
	"strconv"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/teradata-labs/loom/pkg/agent"
	"github.com/teradata-labs/loom/pkg/observability"
)

// forkTestAgent is an agent whose sessions are in store. It makes no LLM
// call in these tests.
func forkTestAgent(store *SessionStore) *agent.Agent {
	cfg := agent.DefaultConfig()
	cfg.PatternConfig = agent.DefaultPatternConfig()
	cfg.PatternConfig.UseLLMClassifier = false
	return agent.NewAgent(nil, replyLLM{}, agent.WithConfig(cfg), agent.WithName("fork-agent"),
		agent.WithMemory(agent.NewMemoryWithStore(store)))
}

// forkTestCleanup removes the rows of the sessions ids when the test ends.
func forkTestCleanup(t *testing.T, admin *pgxpool.Pool, ids func() []string) {
	t.Helper()
	t.Cleanup(func() {
		bg := context.Background()
		for _, id := range ids() {
			_, _ = admin.Exec(bg, "DELETE FROM memory_snapshots WHERE session_id = $1", id)
			_, _ = admin.Exec(bg, "DELETE FROM messages WHERE session_id = $1", id)
			_, _ = admin.Exec(bg, "DELETE FROM sessions WHERE id = $1", id)
		}
	})
}

// A fork happens once on Postgres too, under the caller's row-security
// context. When several agent objects fork one parent onto one target id at
// the same time, exactly one copies the parent; the others are refused as a
// fork onto an id that already has history is, and the target holds the
// parent's rows once (SessionStore.CreateSessionIfAbsent claims the id).
func TestForksOntoOneTargetAtTheSameTimeCopyTheParentOnce_Postgres(t *testing.T) {
	const (
		rounds  = 10
		callers = 4
		turns   = 6
	)
	admin := migratedAdminPool(t)
	store := NewSessionStore(rlsSubjectPool(t, admin), observability.NewNoOpTracer(), zap.NewNop())
	userID := hrUniqueID("fork-user")
	parent := hrUniqueID("fork-parent")
	ids := []string{parent}
	forkTestCleanup(t, admin, func() []string { return ids })
	ctx := ContextWithUserID(context.Background(), userID)

	require.NoError(t, store.SaveSession(ctx, &agent.Session{ID: parent, AgentID: "creator", UserID: userID}), "save the parent session")
	for turn := 1; turn <= turns; turn++ {
		k := strconv.Itoa(turn)
		require.NoError(t, store.SaveMessage(ctx, parent, &agent.Message{Role: "user", Content: "step " + k}, true), "user row")
		require.NoError(t, store.SaveMessage(ctx, parent, &agent.Message{Role: "assistant", Content: "done " + k}, false), "reply row")
	}

	for round := 0; round < rounds; round++ {
		target := hrUniqueID("fork-target-" + strconv.Itoa(round))
		ids = append(ids, target)
		errs := make([]error, callers)
		start := make(chan struct{})
		var wg sync.WaitGroup
		for i := 0; i < callers; i++ {
			ag := forkTestAgent(store)
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				<-start
				errs[i] = ag.ForkSession(ctx, parent, target)
			}(i)
		}
		close(start)
		wg.Wait()

		forked := 0
		for i, e := range errs {
			if e == nil {
				forked++
				continue
			}
			assert.ErrorContains(t, e, "already has history", "round %d: caller %d must be refused as a fork onto an id that exists", round, i)
		}
		assert.Equal(t, 1, forked, "round %d: exactly one fork may copy the parent", round)
		rows, err := store.ListMessagesBySeqRange(ctx, target, 0, 1<<62)
		require.NoError(t, err, "round %d: read the fork", round)
		require.Equal(t, 2*turns, len(rows), "round %d: the fork holds the parent's rows once", round)
		for i, m := range rows {
			want := "step " + strconv.Itoa(i/2+1)
			if i%2 == 1 {
				want = "done " + strconv.Itoa(i/2+1)
			}
			require.Equal(t, want, m.Content, "round %d: row %d of the fork is in the parent's order", round, i)
		}
	}
}
