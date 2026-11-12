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

package agent

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/teradata-labs/loom/pkg/shuttle"
	"github.com/teradata-labs/loom/pkg/types"
)

// billedExchange writes one turn whose assistant row carries what an LLM call
// billed, and one tool execution record made during the turn.
func billedExchange(t *testing.T, store *SessionStore, ctx context.Context, prompt, model string, cost float64, in, out int) {
	t.Helper()
	require.NoError(t, store.SaveMessage(ctx, "s", &Message{Role: "user", Content: prompt}, true))
	require.NoError(t, store.SaveToolExecution(ctx, "s", ToolExecution{
		ToolName: "tool-of-" + prompt, Input: map[string]interface{}{"q": prompt},
		Result: &shuttle.Result{Success: true}}))
	require.NoError(t, store.SaveMessage(ctx, "s", &Message{Role: "tool", Content: "output for " + prompt, ToolUseID: "tu-" + prompt}, false))
	require.NoError(t, store.SaveMessage(ctx, "s", &Message{Role: "assistant", Content: "reply to " + prompt,
		Model: model, CostUSD: cost, InputTokens: in, OutputTokens: out}, false))
}

// usageByModel sums what the session's rows say was billed, by model.
func usageByModel(t *testing.T, store *SessionStore, ctx context.Context) map[string][3]float64 {
	t.Helper()
	rows, err := store.db.QueryContext(ctx,
		`SELECT model, SUM(cost_usd), SUM(input_tokens), SUM(output_tokens) FROM messages
		 WHERE session_id = 's' GROUP BY model HAVING SUM(input_tokens) > 0`)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	out := map[string][3]float64{}
	for rows.Next() {
		var model string
		var cost, in, o float64
		require.NoError(t, rows.Scan(&model, &cost, &in, &o))
		out[model] = [3]float64{cost, in, o}
	}
	require.NoError(t, rows.Err())
	return out
}

func toolsRecorded(t *testing.T, store *SessionStore, ctx context.Context) []string {
	t.Helper()
	recs, err := store.ToolExecutions(ctx, "s")
	require.NoError(t, err)
	names := make([]string, 0, len(recs))
	for _, r := range recs {
		names = append(names, r.Tool)
	}
	return names
}

// A rewind removes the exchange from the history. It does not remove what the
// exchange cost: the provider billed those tokens, and every roll-up sums the
// session's rows. The usage of the removed turns stays, by model, on a row
// that is never loaded as conversation.
func TestRewind_KeepsWhatTheRemovedTurnsCost(t *testing.T) {
	store, ctx := rewindStore(t)
	billedExchange(t, store, ctx, "first", "model-a", 0.10, 100, 10)
	billedExchange(t, store, ctx, "second", "model-a", 0.20, 200, 20)
	billedExchange(t, store, ctx, "third", "model-b", 0.40, 400, 40)
	costBefore, err := store.SessionCost(ctx, "s")
	require.NoError(t, err)
	usageBefore := usageByModel(t, store, ctx)

	ag := NewAgent(&mockBackend{}, nil, WithName("rewind"), WithMemory(NewMemoryWithStore(store)))
	undone, err := ag.RewindSession(ctx, "s", 2)
	require.NoError(t, err)
	require.Equal(t, 2, undone)

	costAfter, err := store.SessionCost(ctx, "s")
	require.NoError(t, err)
	assert.InDelta(t, costBefore, costAfter, 1e-9, "the rewind deleted cost the provider billed")
	assert.Equal(t, usageBefore, usageByModel(t, store, ctx), "the rewind lost billed tokens, or their model")

	msgs, err := store.LoadMessages(ctx, "s")
	require.NoError(t, err)
	assert.Equal(t, []string{"first", "output for first", "reply to first"}, contents(msgs),
		"the history must hold the first turn only; the usage row is not conversation")
	turn, err := store.MaxTurn(ctx, "s")
	require.NoError(t, err)
	assert.Equal(t, 1, turn, "the usage row must not count as a turn")

	// A second rewind after the first keeps both: the earlier usage row is not
	// mistaken for a fold and is not summed twice.
	undone, err = ag.RewindSession(ctx, "s", 1)
	require.NoError(t, err)
	require.Equal(t, 1, undone)
	costAfter, err = store.SessionCost(ctx, "s")
	require.NoError(t, err)
	assert.InDelta(t, costBefore, costAfter, 1e-9, "a second rewind changed the cost")
	assert.Equal(t, usageBefore, usageByModel(t, store, ctx), "a second rewind changed the billed tokens")
}

// A turn that billed nothing leaves no usage row behind.
func TestRewind_WritesNoUsageRowForATurnThatBilledNothing(t *testing.T) {
	store, ctx := rewindStore(t)
	exchange(t, store, ctx, "first")
	exchange(t, store, ctx, "second")
	_, err := store.TruncateFrom(ctx, "s", 2)
	require.NoError(t, err)

	var rows int
	require.NoError(t, store.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM messages WHERE session_id = 's' AND session_context = ?`,
		string(types.SessionContextRewound)).Scan(&rows))
	assert.Zero(t, rows, "a usage row was written for turns that billed nothing")
}

// The tool execution records of the removed turns go with them, and those of
// the turns that stay are kept.
func TestRewind_RemovesTheToolExecutionsOfTheRemovedTurns(t *testing.T) {
	store, ctx := rewindStore(t)
	billedExchange(t, store, ctx, "first", "model-a", 0.10, 100, 10)
	billedExchange(t, store, ctx, "second", "model-a", 0.20, 200, 20)
	billedExchange(t, store, ctx, "third", "model-a", 0.20, 200, 20)
	require.Equal(t, []string{"tool-of-first", "tool-of-second", "tool-of-third"}, toolsRecorded(t, store, ctx))

	ag := NewAgent(&mockBackend{}, nil, WithName("rewind"), WithMemory(NewMemoryWithStore(store)))
	_, err := ag.RewindSession(ctx, "s", 2)
	require.NoError(t, err)
	assert.Equal(t, []string{"tool-of-first"}, toolsRecorded(t, store, ctx),
		"the removed turns' tool executions must go, and only theirs")
}

// A rewind does not cross a fold. The summary describes the folded rows; a
// rewind that removed them would leave a summary of things that never
// happened. It is refused and nothing is removed.
func TestRewind_RefusesToCrossAFold(t *testing.T) {
	store, ctx := rewindStore(t)
	billedExchange(t, store, ctx, "first", "model-a", 0.10, 100, 10)
	billedExchange(t, store, ctx, "second", "model-a", 0.20, 200, 20)
	billedExchange(t, store, ctx, "third", "model-a", 0.20, 200, 20)

	msgs, err := store.LoadMessages(ctx, "s")
	require.NoError(t, err)
	var secondTurn []int64
	for _, m := range msgs {
		if m.Turn == 2 {
			secondTurn = append(secondTurn, messageSeq(m.ID))
		}
	}
	require.Len(t, secondTurn, 3)
	require.NoError(t, store.FoldMessages(ctx, "s", secondTurn, 1, "summary of the second turn"))

	ag := NewAgent(&mockBackend{}, nil, WithName("rewind"), WithMemory(NewMemoryWithStore(store)))
	undone, err := ag.RewindSession(ctx, "s", 2)
	require.ErrorIs(t, err, ErrRewindCrossesFold)
	assert.Zero(t, undone)
	turn, err := store.MaxTurn(ctx, "s")
	require.NoError(t, err)
	assert.Equal(t, 3, turn, "a refused rewind removed turns")
	assert.Len(t, toolsRecorded(t, store, ctx), 3, "a refused rewind removed tool executions")

	// The turn after the fold can still be undone.
	undone, err = ag.RewindSession(ctx, "s", 1)
	require.NoError(t, err)
	assert.Equal(t, 1, undone)
}

// A rewind is refused while a turn runs in the session: that turn would write
// its result on top of the rewind. Nothing is removed.
func TestRewind_IsRefusedWhileATurnRuns(t *testing.T) {
	store := turnStore(t)
	a, llmA, b, _ := twoObjects(t, store)
	ctx := context.Background()
	_, err := a.Chat(ctx, "s1", "one")
	require.NoError(t, err)

	entered, release := llmA.holdNext()
	done := make(chan error, 1)
	go func() { _, err := a.Chat(ctx, "s1", "two"); done <- err }()
	began(t, entered, done)

	undone, err := b.RewindSession(ctx, "s1", 1)
	require.ErrorIs(t, err, ErrSessionBusy, "a rewind ran while a turn was running")
	assert.Zero(t, undone)
	release()
	require.NoError(t, <-done)

	turn, err := store.MaxTurn(ctx, "s1")
	require.NoError(t, err)
	assert.Equal(t, 2, turn, "the refused rewind removed a turn")

	// With the session free the rewind runs, and the other object's copy is
	// no longer current: its next turn does not see the removed exchange.
	undone, err = b.RewindSession(ctx, "s1", 1)
	require.NoError(t, err)
	assert.Equal(t, 1, undone)
	_, err = a.Chat(ctx, "s1", "three")
	require.NoError(t, err)
	assert.NotContains(t, llmA.lastCall(), "reply to two", "the other object still held the removed turn")
}
