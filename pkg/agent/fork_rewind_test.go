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

// twiceFoldedParent writes a parent session of five turns of two rows each
// that folded twice. During turn three it folds the rows of turn one under
// summary v1, and leaves turn two live. During turn four it folds the rows of
// turns two and three under summary v2. So the rows of turn two come before
// the first fold and belong to the second. It returns the store and the rows
// the two folds cover.
func twiceFoldedParent(t *testing.T) (*SessionStore, context.Context, []int64) {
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
	first := seqsOfTurn(t, store, ctx, "parent", 1)
	require.NoError(t, store.FoldMessages(ctx, "parent", first, 1, "summary v1: step one"), "fold during turn three")
	turn(4)
	second := append(seqsOfTurn(t, store, ctx, "parent", 2), seqsOfTurn(t, store, ctx, "parent", 3)...)
	require.NoError(t, store.FoldMessages(ctx, "parent", second, 2, "summary v2: steps one to three"), "fold during turn four")
	turn(5)
	return store, ctx, append(first, second...)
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
		// parent writes the parent session; nil is foldedParent.
		parent func(*testing.T) (*SessionStore, context.Context, []int64)
		undo   int
		want   sessionShape
	}{
		{
			// The parent folded twice. Its older summary and the rows under
			// it stay through every rewind that keeps the turn it was made
			// in. A fork that copied only the newest summary, with every
			// folded row under it, started with one summary where its parent
			// has two.
			name:   "a parent that folded twice, the turn after the second fold",
			parent: twiceFoldedParent,
			undo:   1,
			want: sessionShape{
				Live:   []string{"user:step 4", "assistant:done 4"},
				Folded: []string{"user:step 1", "assistant:done 1", "user:step 2", "assistant:done 2", "user:step 3", "assistant:done 3"},
				Folds:  2,
			},
		},
		{
			// The rewind removes the second summary only: the rows it folded
			// are live again, and the rows of the first summary stay folded.
			name:   "a parent that folded twice, back to the turn of the second fold",
			parent: twiceFoldedParent,
			undo:   2,
			want: sessionShape{
				Live:   []string{"user:step 2", "assistant:done 2", "user:step 3", "assistant:done 3"},
				Folded: []string{"user:step 1", "assistant:done 1"},
				Folds:  1,
			},
		},
		{
			name:   "a parent that folded twice, back to the turn of the first fold",
			parent: twiceFoldedParent,
			undo:   3,
			want: sessionShape{
				Live:   []string{"user:step 1", "assistant:done 1", "user:step 2", "assistant:done 2"},
				Folded: []string{},
				Folds:  0,
			},
		},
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
			parent := tc.parent
			if parent == nil {
				parent = foldedParent
			}
			store, ctx, _ := parent(t)
			// A rewind needs the session lease (ErrRewindWithoutLease).
			a := NewAgent(&mockBackend{}, &mockToolCallingLLM{}, WithMemory(NewMemoryWithStore(store)), WithoutSelfCorrection(),
				WithSessionLeases(&recordingEventLog{}))
			require.NoError(t, a.ForkSession(ctx, "parent", "fork"), "fork the parent")
			require.Equal(t, shapeOf(t, store, ctx, "parent"), shapeOf(t, store, ctx, "fork"), "the fork starts as its parent is")
			require.Equal(t, foldRowsOf(t, store, ctx, "parent"), foldRowsOf(t, store, ctx, "fork"), "each summary of the fork stands for the rows its parent's does")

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

	// A rewind needs the session lease (ErrRewindWithoutLease).
	a := NewAgent(&mockBackend{}, &mockToolCallingLLM{}, WithMemory(NewMemoryWithStore(store)), WithoutSelfCorrection(),
		WithSessionLeases(&recordingEventLog{}))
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

// foldRowsOf is, for each summary a session keeps, the rows it stands for:
// "v<n>" mapped to the content of the rows that fold names, in row order.
func foldRowsOf(t *testing.T, store *SessionStore, ctx context.Context, sessionID string) map[string][]string {
	t.Helper()
	rows, err := store.ListMessagesBySeqRange(ctx, sessionID, 0, 1<<62)
	require.NoError(t, err, "read the rows of %s", sessionID)
	content := make(map[int64]string, len(rows))
	for _, m := range rows {
		seq, perr := strconv.ParseInt(m.ID, 10, 64)
		require.NoError(t, perr, "a row id of %s", sessionID)
		content[seq] = m.Role + ":" + m.Content
	}
	snaps, err := store.LoadMemorySnapshots(ctx, sessionID, "fold", 0)
	require.NoError(t, err, "read the folds of %s", sessionID)
	out := make(map[string][]string, len(snaps))
	for _, snap := range snaps {
		r, ok := DecodeFoldRecord(snap.Content)
		require.True(t, ok, "a fold of %s decodes", sessionID)
		under := []string{}
		for _, seq := range r.Seqs {
			under = append(under, content[seq])
		}
		out["v"+strconv.Itoa(r.N)] = under
	}
	return out
}

// changingParentStore is a session store whose parent changes while a fork
// reads it: after each of the first `times` reads of the parent's rows, it
// runs change. The rows that read returned are from before the change, and
// the next read of the folds is from after it.
type changingParentStore struct {
	*SessionStore
	parent string
	times  int
	change func()
	reads  int
}

func (c *changingParentStore) ListMessagesBySeqRange(ctx context.Context, sessionID string, lo, hi int64) ([]Message, error) {
	rows, err := c.SessionStore.ListMessagesBySeqRange(ctx, sessionID, lo, hi)
	if sessionID == c.parent && c.reads < c.times {
		c.reads++
		c.change()
	}
	return rows, err
}

// A fork reads its parent's rows and its parent's folds as they were at one
// moment. The two are separate reads, so a fold or a rewind of the parent
// between them is read again. Otherwise a fold in between gave the fork the
// new summary beside the rows it stands for, still live, and a rewind in
// between gave the fork folded rows whose summary was gone and the rows of a
// turn that was undone. In both cases the fork must be what the parent is
// after the change.
func TestAForkReadsItsParentsRowsAndFoldsAsOneState(t *testing.T) {
	tests := []struct {
		name string
		// change is what happens to the parent between the fork's reads.
		change func(t *testing.T, store *SessionStore, ctx context.Context, a *Agent)
		want   sessionShape
	}{
		{
			name: "the parent folds between the reads",
			change: func(t *testing.T, store *SessionStore, ctx context.Context, _ *Agent) {
				require.NoError(t, store.FoldMessages(ctx, "parent", seqsOfTurn(t, store, ctx, "parent", 3), 2, "summary v2: steps one to three"),
					"fold turn three during turn four")
			},
			want: sessionShape{
				Live:   []string{"user:step 4", "assistant:done 4"},
				Folded: []string{"user:step 1", "assistant:done 1", "user:step 2", "assistant:done 2", "user:step 3", "assistant:done 3"},
				Folds:  2,
			},
		},
		{
			name: "the parent is rewound past its fold between the reads",
			change: func(t *testing.T, _ *SessionStore, ctx context.Context, a *Agent) {
				undone, err := a.RewindSession(ctx, "parent", 2)
				require.NoError(t, err, "rewind the parent to before the turn of its fold")
				require.Equal(t, 2, undone, "turns undone in the parent")
			},
			want: sessionShape{
				Live:   []string{"user:step 1", "assistant:done 1", "user:step 2", "assistant:done 2"},
				Folded: []string{},
				Folds:  0,
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			store, ctx, _ := foldedParent(t)
			// The other agent rewinds the parent in one case, and a rewind
			// needs the session lease (ErrRewindWithoutLease).
			other := NewAgent(&mockBackend{}, &mockToolCallingLLM{}, WithMemory(NewMemoryWithStore(store)), WithoutSelfCorrection(),
				WithSessionLeases(&recordingEventLog{}))
			changing := &changingParentStore{SessionStore: store, parent: "parent", times: 1,
				change: func() { tc.change(t, store, ctx, other) }}
			a := NewAgent(&mockBackend{}, &mockToolCallingLLM{}, WithMemory(NewMemoryWithStore(changing)), WithoutSelfCorrection())

			require.NoError(t, a.ForkSession(ctx, "parent", "fork"), "fork the parent")

			require.Equal(t, 1, changing.reads, "the parent changed during the fork's read")
			assert.Equal(t, tc.want, shapeOf(t, store, ctx, "parent"), "the parent after the change")
			assert.Equal(t, tc.want, shapeOf(t, store, ctx, "fork"), "the fork is what its parent is after the change")
			assert.Equal(t, foldRowsOf(t, store, ctx, "parent"), foldRowsOf(t, store, ctx, "fork"), "each summary of the fork stands for the rows its parent's does")
		})
	}
}

// A parent whose folds change during every read of it refuses the fork with
// ErrForkParentChanged, after forkReadAttempts reads. Nothing is written
// under the fork's id, so the fork can be made again.
func TestAForkOfAParentThatKeepsChangingIsRefused(t *testing.T) {
	store, ctx, _ := foldedParent(t)
	n := 1
	changing := &changingParentStore{SessionStore: store, parent: "parent", times: 1 << 30,
		change: func() {
			n++
			require.NoError(t, store.FoldMessages(ctx, "parent", nil, n, "summary v"+strconv.Itoa(n)), "another fold of the parent")
		}}
	a := NewAgent(&mockBackend{}, &mockToolCallingLLM{}, WithMemory(NewMemoryWithStore(changing)), WithoutSelfCorrection())

	err := a.ForkSession(ctx, "parent", "fork")

	require.ErrorIs(t, err, ErrForkParentChanged, "the refusal has its sentinel")
	assert.Equal(t, forkReadAttempts, changing.reads, "the parent is read a bounded number of times")
	exists, existsErr := store.SessionExists(ctx, "fork")
	require.NoError(t, existsErr, "ask the store for the fork")
	assert.False(t, exists, "a refused fork left a session row behind")

	changing.times = 0
	require.NoError(t, a.ForkSession(ctx, "parent", "fork"), "the fork can be made once the parent is at rest")
	assert.Equal(t, shapeOf(t, store, ctx, "parent"), shapeOf(t, store, ctx, "fork"), "the fork is what its parent is")
}
