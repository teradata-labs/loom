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
	"fmt"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/teradata-labs/loom/pkg/observability"
)

// seqsPastTheLimit is the given rows plus more ids than SQLite takes bound
// variables in one statement (32766), none of which are rows.
func seqsPastTheLimit(rows ...int64) []int64 {
	seqs := append([]int64{}, rows...)
	for i := int64(0); i < 33000; i++ {
		seqs = append(seqs, 1_000_000_000+i)
	}
	return seqs
}

// A fold or a rewrite over more rows than SQLite's bound-variable limit
// still lands on every row it names.
func TestSeqListsPastTheVariableLimit(t *testing.T) {
	store, err := NewSessionStore(filepath.Join(t.TempDir(), "s.db"), observability.NewNoOpTracer())
	require.NoError(t, err)
	defer func() { _ = store.Close() }()
	ctx := context.Background()
	require.NoError(t, store.SaveSession(ctx, &Session{ID: "s-many"}))
	for _, m := range []Message{{Role: "user", Content: "q"}, {Role: "assistant", ToolCalls: []ToolCall{{ID: "c1", Name: "rows"}}}, {Role: "tool", ToolUseID: "c1", Content: "rows"}} {
		mm := m
		require.NoError(t, store.SaveMessage(ctx, "s-many", &mm, m.Role == "user"))
	}
	msgs, err := store.LoadMessages(ctx, "s-many")
	require.NoError(t, err)
	require.Len(t, msgs, 3)
	var seqs [3]int64
	for i, m := range msgs {
		_, err := fmt.Sscan(m.ID, &seqs[i])
		require.NoError(t, err)
	}

	require.NoError(t, store.RewriteToolResults(ctx, "s-many", seqsPastTheLimit(seqs[2]), "the note"))
	msgs, err = store.LoadMessages(ctx, "s-many")
	require.NoError(t, err)
	assert.Equal(t, "the note", msgs[2].Content)

	require.NoError(t, store.FoldMessages(ctx, "s-many", seqsPastTheLimit(seqs[0], seqs[1]), 1, "covers msg:1-2\nsummary"))
	var folded int
	require.NoError(t, store.db.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM messages WHERE session_id = ? AND folded = 1", "s-many").Scan(&folded))
	assert.Equal(t, 2, folded)
}

// The chunks cover every id once, in order, and none is longer than the cap.
func TestSeqChunks(t *testing.T) {
	assert.Empty(t, seqChunks(nil, 3))
	assert.Equal(t, [][]int64{{1, 2, 3}, {4, 5, 6}, {7}}, seqChunks([]int64{1, 2, 3, 4, 5, 6, 7}, 3))
	assert.Equal(t, [][]int64{{1, 2}}, seqChunks([]int64{1, 2}, 3))
}
