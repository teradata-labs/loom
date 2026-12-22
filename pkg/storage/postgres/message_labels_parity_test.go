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
	"os"
	"path/filepath"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/teradata-labs/loom/pkg/agent"
	llmtypes "github.com/teradata-labs/loom/pkg/llm/types"
	"github.com/teradata-labs/loom/pkg/observability"
)

// toolFieldLabeler labels from two fields both stores round-trip, ToolUseID and
// ToolCalls. Only Role, Content and ToolUseID are restart-stable (see
// WithMessageLabeler): ToolCalls is stable only until an in-loop fold. No row
// is folded here, so this labeler may read it. A labeler reading TaskID,
// SessionContext or sub-second Timestamp can label the same row differently
// live and restored, and differently per store.
func toolFieldLabeler(m *agent.Message) map[string]string {
	if m.ToolUseID != "" {
		return map[string]string{"tool_use": m.ToolUseID}
	}
	if len(m.ToolCalls) > 0 {
		return map[string]string{"call": m.ToolCalls[0].Name}
	}
	return nil
}

// labelParitySnapshot maps each labelled tool row to its labels: tool results
// by ToolUseID, call rows by their first call's ID. Plain prose rows are
// skipped — the labeler labels nothing on them.
func labelParitySnapshot(sm *agent.SegmentedMemory) map[string]map[string]string {
	out := map[string]map[string]string{}
	for _, m := range sm.GetMessages() {
		var key string
		if m.ToolUseID != "" {
			key = "use:" + m.ToolUseID
		} else if len(m.ToolCalls) > 0 {
			key = "call:" + m.ToolCalls[0].ID
		} else {
			continue
		}
		if len(m.Labels) > 0 {
			out[key] = m.Labels
		}
	}
	return out
}

// runLabelParity seeds tool rows through store into a labelled segmented
// memory, restores the stored rows into a fresh memory running the same
// labeler, and asserts the labels came out identical.
func runLabelParity(t *testing.T, ctx context.Context, store agent.SessionStorage, sessionID string) {
	t.Helper()
	sm := agent.NewSegmentedMemory("ROM", 6000, 600)
	sm.SetThreshold(6000)
	sm.SetSessionStore(store, sessionID)
	sm.SetMessageLabeler(toolFieldLabeler)

	save := func(m *agent.Message, turnStart bool) {
		require.NoError(t, store.SaveMessage(ctx, sessionID, m, turnStart))
		sm.AddMessage(ctx, *m)
	}
	save(&agent.Message{Role: "user", Content: "go"}, true)
	save(&agent.Message{Role: "assistant", Content: "let me check",
		ToolCalls: []llmtypes.ToolCall{{ID: "call-1", Name: "search", Input: map[string]interface{}{}}}}, false)
	save(&agent.Message{Role: "tool", ToolUseID: "call-1", Content: "rows"}, false)
	save(&agent.Message{Role: "assistant", Content: "again",
		ToolCalls: []llmtypes.ToolCall{{ID: "call-2", Name: "fetch", Input: map[string]interface{}{}}}}, false)
	save(&agent.Message{Role: "tool", ToolUseID: "call-2", Content: "rows2"}, false)

	live := labelParitySnapshot(sm)
	require.Equal(t, map[string]map[string]string{
		"call:call-1": {"call": "search"},
		"use:call-1":  {"tool_use": "call-1"},
		"call:call-2": {"call": "fetch"},
		"use:call-2":  {"tool_use": "call-2"},
	}, live, "the live rows carry the tool-field labels")

	// A fresh process: restore the stored rows and re-run the same labeler.
	rows, err := store.LoadMessages(ctx, sessionID)
	require.NoError(t, err)
	fresh := agent.NewSegmentedMemory("ROM", 6000, 600)
	fresh.SetThreshold(6000)
	fresh.SetSessionStore(store, sessionID)
	fresh.SetMessageLabeler(toolFieldLabeler)
	fresh.ReplayMessages(ctx, rows)

	require.Equal(t, live, labelParitySnapshot(fresh),
		"a labeler reading only the round-tripped fields labels the restored rows identically")
}

// Replay parity for WithMessageLabeler on both stores, for a session with no
// in-loop fold: a labeler reading ToolUseID and ToolCalls[0].Name labels the
// restored rows identically to the live ones. ToolCalls is not restart-stable
// after a fold (see WithMessageLabeler). Dropping the labeler loop in
// agent.SegmentedMemory.ReplayMessages turns both subtests red.
func TestMessageLabels_ReplayParity_ToolFields(t *testing.T) {
	ctx := context.Background()

	t.Run("sqlite", func(t *testing.T) {
		store, err := agent.NewSessionStore(filepath.Join(t.TempDir(), "parity.db"), observability.NewNoOpTracer())
		require.NoError(t, err)
		t.Cleanup(func() { _ = store.Close() })
		const sessionID = "sess-label-parity"
		require.NoError(t, store.SaveSession(ctx, &agent.Session{ID: sessionID, Context: map[string]interface{}{}}))
		runLabelParity(t, ctx, store, sessionID)
	})

	t.Run("postgres", func(t *testing.T) {
		dsn := os.Getenv("TEST_POSTGRES_URL")
		if dsn == "" {
			t.Skip("TEST_POSTGRES_URL not set; skipping PostgreSQL store test")
		}
		pool, err := pgxpool.New(ctx, dsn)
		require.NoError(t, err, "failed to connect to PostgreSQL")
		t.Cleanup(pool.Close)
		migrator, err := NewMigrator(pool, observability.NewNoOpTracer())
		require.NoError(t, err)
		require.NoError(t, migrator.MigrateUp(ctx), "failed to run migrations")

		store := NewSessionStore(pool, observability.NewNoOpTracer(), zap.NewNop())
		userID := hrUniqueID("parity-user")
		sessionID := hrUniqueID("parity-sess")
		_, err = pool.Exec(ctx, "INSERT INTO sessions (id, agent_id, user_id) VALUES ($1, 'agent-1', $2)", sessionID, userID)
		require.NoError(t, err)
		t.Cleanup(func() {
			_, _ = pool.Exec(context.Background(), "DELETE FROM messages WHERE user_id = $1", userID)
			_, _ = pool.Exec(context.Background(), "DELETE FROM sessions WHERE id = $1", sessionID)
		})
		runLabelParity(t, ContextWithUserID(ctx, userID), store, sessionID)
	})
}
