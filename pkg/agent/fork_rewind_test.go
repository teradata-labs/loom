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
	"path/filepath"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/teradata-labs/loom/pkg/observability"
)

// foldedParent writes a parent session of four turns of two rows each. During
// turn three it folds every row of turns one and two under summary v1. It
// returns the store and the rows the fold covers.
func foldedParent(t *testing.T) (*SessionStore, context.Context, []int64) {
	t.Helper()
	ctx := context.Background()
	store, err := NewSessionStore(filepath.Join(t.TempDir(), "sessions.db"), observability.NewNoOpTracer())
	require.NoError(t, err, "open the session store")
	t.Cleanup(func() { _ = store.Close() })
	require.NoError(t, store.SaveSession(ctx, &Session{ID: "parent", AgentID: "creator", Context: map[string]interface{}{}}),
		"save the parent session")
	turn := func(k int) {
		require.NoError(t, store.SaveMessage(ctx, "parent", &Message{Role: "user", Content: "step " + strconv.Itoa(k)}, true), "user row")
		require.NoError(t, store.SaveMessage(ctx, "parent", &Message{Role: "assistant", Content: "done " + strconv.Itoa(k)}, false), "reply row")
	}
	turn(1)
	turn(2)
	turn(3)
	folded := append(seqsOfTurn(t, store, ctx, "parent", 1), seqsOfTurn(t, store, ctx, "parent", 2)...)
	require.NoError(t, store.FoldMessages(ctx, "parent", folded, 1, "summary v1: steps one and two"), "fold during turn three")
	turn(4)
	return store, ctx, folded
}

// sessionShape is what a session holds: its live rows, its folded rows, and
// how many summaries it keeps.
type sessionShape struct {
	Live   []string
	Folded []string
	Folds  int
}

func shapeOf(t *testing.T, store *SessionStore, ctx context.Context, sessionID string) sessionShape {
	t.Helper()
	rows, err := store.ListMessagesBySeqRange(ctx, sessionID, 0, 1<<62)
	require.NoError(t, err, "read the rows of %s", sessionID)
	shape := sessionShape{Live: []string{}, Folded: []string{}, Folds: foldCount(t, store, ctx, sessionID)}
	for _, m := range rows {
		row := m.Role + ":" + m.Content
		if m.Folded {
			shape.Folded = append(shape.Folded, row)
		} else {
			shape.Live = append(shape.Live, row)
		}
	}
	return shape
}

// A fork copies its parent's folded rows and its parent's summary. A rewind
// of the fork must leave what the same rewind of the parent leaves: a summary
// stays only while every row it stands for stays, and a rewind that undoes
// the turn the summary was written in removes it and makes the rows it
// folded, which the rewind keeps, live again. A fork that recorded its copied
// summary with no turn and no rows kept the summary of exchanges the rewind
// had removed.
func TestARewindOfAForkLeavesWhatTheSameRewindOfItsParentLeaves(t *testing.T) {
	tests := []struct {
		name string
		undo int
		want sessionShape
	}{
		{
			name: "the turn after the fold",
			undo: 1,
			want: sessionShape{
				Live:   []string{"user:step 3", "assistant:done 3"},
				Folded: []string{"user:step 1", "assistant:done 1", "user:step 2", "assistant:done 2"},
				Folds:  1,
			},
		},
		{
			name: "back to the turn the fold was made in",
			undo: 2,
			want: sessionShape{
				Live:   []string{"user:step 1", "assistant:done 1", "user:step 2", "assistant:done 2"},
				Folded: []string{},
				Folds:  0,
			},
		},
		{
			name: "into the folded turns",
			undo: 3,
			want: sessionShape{
				Live:   []string{"user:step 1", "assistant:done 1"},
				Folded: []string{},
				Folds:  0,
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			store, ctx, _ := foldedParent(t)
			a := NewAgent(&mockBackend{}, &mockToolCallingLLM{}, WithMemory(NewMemoryWithStore(store)), WithoutSelfCorrection())
			require.NoError(t, a.ForkSession(ctx, "parent", "fork"), "fork the parent")
			require.Equal(t, shapeOf(t, store, ctx, "parent"), shapeOf(t, store, ctx, "fork"), "the fork starts as its parent is")

			for _, id := range []string{"parent", "fork"} {
				undone, err := a.RewindSession(ctx, id, tc.undo)
				require.NoError(t, err, "rewind %s", id)
				require.Equal(t, tc.undo, undone, "turns undone in %s", id)
			}
			assert.Equal(t, tc.want, shapeOf(t, store, ctx, "parent"), "the parent after the rewind")
			assert.Equal(t, tc.want, shapeOf(t, store, ctx, "fork"), "the fork after the same rewind")
		})
	}
}

// A fold written before folds recorded their turn cannot be placed in the
// parent, so the fork records its copy at the end of what it copied. A rewind
// of the fork into the copied turns then removes the summary and makes the
// rows it stood for, which the rewind keeps, live again. Nothing is lost, and
// no summary of removed rows stays.
func TestARewindOfAForkOfAnUnplacedFoldKeepsNoSummaryOfRemovedRows(t *testing.T) {
	store, ctx, folded := foldedParent(t)
	_, err := store.db.ExecContext(ctx,
		`UPDATE memory_snapshots SET content = ? WHERE session_id = 'parent' AND snapshot_type = 'fold'`,
		`{"n":1,"text":"summary v1: steps one and two"}`)
	require.NoError(t, err, "rewrite the parent's fold as one that records no turn")
	require.Len(t, folded, 4, "the parent folded the rows of two turns")

	a := NewAgent(&mockBackend{}, &mockToolCallingLLM{}, WithMemory(NewMemoryWithStore(store)), WithoutSelfCorrection())
	require.NoError(t, a.ForkSession(ctx, "parent", "fork"), "fork the parent")
	require.Equal(t, shapeOf(t, store, ctx, "parent"), shapeOf(t, store, ctx, "fork"), "the fork starts as its parent is")

	undone, err := a.RewindSession(ctx, "fork", 3)
	require.NoError(t, err, "rewind the fork into the folded turns")
	require.Equal(t, 3, undone, "turns undone in the fork")
	assert.Equal(t, sessionShape{
		Live:   []string{"user:step 1", "assistant:done 1"},
		Folded: []string{},
		Folds:  0,
	}, shapeOf(t, store, ctx, "fork"), "the fork after the rewind")
}
