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

//go:build integration

package postgres

import (
	"context"
	"strconv"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/teradata-labs/loom/pkg/agent"
	"github.com/teradata-labs/loom/pkg/shuttle"
)

// rewindFixture is one session with three billed turns, each with one tool
// execution, under one user.
type rewindFixture struct {
	store     *SessionStore
	ctx       context.Context
	sessionID string
}

func newRewindFixture(t *testing.T) *rewindFixture {
	t.Helper()
	pool := testPool(t)
	store := testSessionStore(t, pool)
	userID := uniqueID("user-rewind")
	sessionID := createTestSession(t, store, userID, uniqueID("sess-rewind"), "rewind-agent")
	f := &rewindFixture{store: store, ctx: ContextWithUserID(context.Background(), userID), sessionID: sessionID}
	f.turn(t, "first", "model-a", 0.10, 100, 10)
	f.turn(t, "second", "model-a", 0.20, 200, 20)
	f.turn(t, "third", "model-b", 0.40, 400, 40)
	return f
}

func (f *rewindFixture) turn(t *testing.T, prompt, model string, cost float64, in, out int) {
	t.Helper()
	save := func(msg agent.Message, turnStart bool) {
		t.Helper()
		require.NoError(t, f.store.SaveMessage(f.ctx, f.sessionID, &msg, turnStart))
	}
	save(agent.Message{Role: "user", Content: prompt}, true)
	require.NoError(t, f.store.SaveToolExecution(f.ctx, f.sessionID, agent.ToolExecution{
		ToolName: "tool-of-" + prompt, Input: map[string]interface{}{"q": prompt},
		Result: &shuttle.Result{Success: true}}))
	save(agent.Message{Role: "tool", Content: "output for " + prompt, ToolUseID: "tu-" + prompt}, false)
	save(agent.Message{Role: "assistant", Content: "reply to " + prompt,
		Model: model, CostUSD: cost, InputTokens: in, OutputTokens: out}, false)
}

// usage sums what the session's rows say was billed, by model.
func (f *rewindFixture) usage(t *testing.T) map[string][3]float64 {
	t.Helper()
	out := map[string][3]float64{}
	require.NoError(t, execInTx(f.ctx, f.store.pool, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx,
			`SELECT model, SUM(cost_usd)::float8, SUM(input_tokens)::float8, SUM(output_tokens)::float8
			 FROM messages WHERE session_id = $1 AND user_id = $2 GROUP BY model HAVING SUM(input_tokens) > 0`,
			f.sessionID, UserIDFromContext(ctx))
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var model string
			var cost, in, o float64
			if err := rows.Scan(&model, &cost, &in, &o); err != nil {
				return err
			}
			out[model] = [3]float64{cost, in, o}
		}
		return rows.Err()
	}))
	return out
}

func (f *rewindFixture) tools(t *testing.T) []string {
	t.Helper()
	recs, err := f.store.ToolExecutions(f.ctx, f.sessionID)
	require.NoError(t, err)
	names := make([]string, 0, len(recs))
	for _, r := range recs {
		names = append(names, r.Tool)
	}
	return names
}

func (f *rewindFixture) contents(t *testing.T) []string {
	t.Helper()
	msgs, err := f.store.LoadMessages(f.ctx, f.sessionID)
	require.NoError(t, err)
	out := make([]string, 0, len(msgs))
	for _, m := range msgs {
		out = append(out, m.Content)
	}
	return out
}

// TruncateFrom on PostgreSQL removes the turns and their tool executions and
// keeps what the turns billed, by model, on rows no conversation load returns.
func TestTruncateFrom_KeepsUsageAndRemovesToolExecutions(t *testing.T) {
	f := newRewindFixture(t)
	before := f.usage(t)
	require.Equal(t, []string{"tool-of-first", "tool-of-second", "tool-of-third"}, f.tools(t))

	rows, err := f.store.TruncateFrom(f.ctx, f.sessionID, 2)
	require.NoError(t, err)
	assert.Equal(t, 6, rows, "two turns of three messages each must go")

	assert.Equal(t, before, f.usage(t), "the rewind lost billed usage, or its model")
	assert.Equal(t, []string{"tool-of-first"}, f.tools(t), "the removed turns' tool executions must go, and only theirs")
	assert.Equal(t, []string{"first", "output for first", "reply to first"}, f.contents(t),
		"the usage rows are not conversation")
	turn, err := f.store.MaxTurn(f.ctx, f.sessionID)
	require.NoError(t, err)
	assert.Equal(t, 1, turn, "the usage rows must not count as a turn")

	// A second rewind does not take the earlier usage rows for a fold and
	// does not sum them twice.
	_, err = f.store.TruncateFrom(f.ctx, f.sessionID, 1)
	require.NoError(t, err)
	assert.Equal(t, before, f.usage(t), "a second rewind changed the billed usage")
	assert.Empty(t, f.tools(t))
}

// A rewind into folded history is refused and removes nothing.
func TestTruncateFrom_RefusesToCrossAFold(t *testing.T) {
	f := newRewindFixture(t)
	msgs, err := f.store.LoadMessages(f.ctx, f.sessionID)
	require.NoError(t, err)
	var secondTurn []int64
	for _, m := range msgs {
		if m.Turn == 2 {
			seq, err := strconv.ParseInt(m.ID, 10, 64)
			require.NoError(t, err)
			secondTurn = append(secondTurn, seq)
		}
	}
	require.Len(t, secondTurn, 3)
	require.NoError(t, f.store.FoldMessages(f.ctx, f.sessionID, secondTurn, 1, "summary of the second turn"))

	_, err = f.store.TruncateFrom(f.ctx, f.sessionID, 2)
	require.ErrorIs(t, err, agent.ErrRewindCrossesFold)
	turn, err := f.store.MaxTurn(f.ctx, f.sessionID)
	require.NoError(t, err)
	assert.Equal(t, 3, turn, "a refused rewind removed turns")
	assert.Len(t, f.tools(t), 3, "a refused rewind removed tool executions")

	rows, err := f.store.TruncateFrom(f.ctx, f.sessionID, 3)
	require.NoError(t, err, "the turn after the fold can still be undone")
	assert.Equal(t, 3, rows)
}

// Another user cannot rewind a session: nothing of it is removed.
func TestTruncateFrom_IsOwnerScoped(t *testing.T) {
	f := newRewindFixture(t)
	other := ContextWithUserID(context.Background(), uniqueID("someone-else"))
	rows, err := f.store.TruncateFrom(other, f.sessionID, 1)
	require.NoError(t, err)
	assert.Zero(t, rows, "another user's rewind removed messages")
	assert.Len(t, f.tools(t), 3, "another user's rewind removed tool executions")
	turn, err := f.store.MaxTurn(f.ctx, f.sessionID)
	require.NoError(t, err)
	assert.Equal(t, 3, turn)
}

// A rewind of a session that has no row undoes nothing and creates nothing:
// a session with no turns returns before the session lease, which references
// the session's row, and before the turn count is written.
func TestRewindSession_OfAMissingSessionCreatesNothing(t *testing.T) {
	pool := testPool(t)
	store := testSessionStore(t, pool)
	ctx := ContextWithUserID(context.Background(), uniqueID("user-rewind"))
	missing := uniqueID("no-such-session")
	t.Cleanup(func() { _ = store.DeleteSession(ctx, missing) })

	ag := agent.NewAgent(nil, nil, agent.WithMemory(agent.NewMemoryWithStore(store)))
	undone, err := ag.RewindSession(ctx, missing, 1)
	require.NoError(t, err, "a rewind of a session with nothing to undo is not an error")
	assert.Zero(t, undone, "nothing can be undone in a session that is not there")

	exists, err := store.SessionExists(ctx, missing)
	require.NoError(t, err, "check for the session row")
	assert.False(t, exists, "the rewind created a session row")
}
