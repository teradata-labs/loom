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
package types

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A task list keeps at most MaxTaskItems items, and no field longer than
// MaxTaskFieldBytes. The list is stored with the session row and written by
// a model, so without a limit it grows with every create. A batch that would
// go past a limit is refused whole, as a batch with an empty title is.
func TestTaskList_CreateHoldsTheStoredListToItsLimits(t *testing.T) {
	t.Parallel()
	many := func(n int) []TaskItem {
		out := make([]TaskItem, n)
		for i := range out {
			out[i] = TaskItem{Title: fmt.Sprintf("task %d", i+1)}
		}
		return out
	}
	long := strings.Repeat("x", MaxTaskFieldBytes+1)
	tests := []struct {
		name    string
		have    int
		batch   []TaskItem
		wantErr string
	}{
		{name: "up to the item limit", have: MaxTaskItems - 2, batch: many(2)},
		{name: "past the item limit", have: MaxTaskItems - 1, batch: many(2), wantErr: "at most"},
		{name: "one batch past the item limit", batch: many(MaxTaskItems + 1), wantErr: "at most"},
		{name: "a long title", batch: []TaskItem{{Title: long}}, wantErr: "title"},
		{name: "long criteria", batch: []TaskItem{{Title: "t", Criteria: long}}, wantErr: "criteria"},
		{name: "a long contract", batch: []TaskItem{{Title: "t", Contract: long}}, wantErr: "contract"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tl := NewTaskList()
			if tc.have > 0 {
				_, err := tl.Create(many(tc.have))
				require.NoError(t, err, "fill the list")
			}
			ids, err := tl.Create(tc.batch)
			if tc.wantErr == "" {
				require.NoError(t, err, "a batch inside the limits")
				assert.Len(t, ids, len(tc.batch), "every item is created")
				return
			}
			require.Error(t, err, "a batch past a limit must be refused")
			assert.Contains(t, err.Error(), tc.wantErr, "the refusal must name the limit")
			assert.Len(t, tl.State().Items, tc.have, "a refused batch creates nothing")
		})
	}
}

// A summary or a reason longer than MaxTaskFieldBytes is refused, and the
// item keeps its status.
func TestTaskList_UpdateHoldsItsTextToTheFieldLimit(t *testing.T) {
	t.Parallel()
	tl := NewTaskList()
	ids, err := tl.Create([]TaskItem{{Title: "t"}})
	require.NoError(t, err, "create one item")
	long := strings.Repeat("x", MaxTaskFieldBytes+1)
	require.Error(t, tl.UpdateWithSummary(ids[0], "done", "", long, 0), "a long summary must be refused")
	require.Error(t, tl.UpdateWithSummary(ids[0], "cancelled", long, "", 0), "a long reason must be refused")
	it, ok := tl.Item(ids[0])
	require.True(t, ok, "the item exists")
	assert.Equal(t, "pending", it.Status, "a refused update must not change the item")
}

// A long-lived session that has finished MaxTaskItems tasks can still create
// one: the oldest finished items are dropped to make room, the unfinished ones
// stay, and ids are not given out again. Before, every later create was
// refused for the life of the session.
func TestTaskList_CreateDropsTheOldestFinishedItemsToMakeRoom(t *testing.T) {
	t.Parallel()
	tl := NewTaskList()
	batch := make([]TaskItem, MaxTaskItems)
	for i := range batch {
		batch[i] = TaskItem{Title: fmt.Sprintf("task %d", i+1)}
	}
	ids, err := tl.Create(batch)
	require.NoError(t, err, "fill the list")
	// Finish every item but #2, cancel #3: #2 stays open.
	for _, id := range ids {
		switch id {
		case 2:
			continue
		case 3:
			require.NoError(t, tl.Update(id, "cancelled", "not needed"), "cancel #3")
		default:
			require.NoError(t, tl.Update(id, "done", ""), "finish #%d", id)
		}
	}

	more, dropped, err := tl.CreateDropping([]TaskItem{{Title: "next"}, {Title: "after"}})
	require.NoError(t, err, "a create after the list is full of finished items must succeed")
	assert.Equal(t, []int{MaxTaskItems + 1, MaxTaskItems + 2}, more, "new ids follow the old ones")
	assert.Equal(t, []int{1, 3}, dropped, "the create reports the finished items it dropped, oldest first")

	state := tl.State()
	assert.Len(t, state.Items, MaxTaskItems, "the list stays at its limit")
	_, kept1 := tl.Item(1)
	assert.False(t, kept1, "the oldest finished item (#1) is dropped")
	_, kept3 := tl.Item(3)
	assert.False(t, kept3, "the next oldest finished item (#3, cancelled) is dropped")
	open, kept2 := tl.Item(2)
	require.True(t, kept2, "the unfinished item (#2) is kept")
	assert.Equal(t, "pending", open.Status, "the unfinished item keeps its status")
	_, kept4 := tl.Item(4)
	assert.True(t, kept4, "a newer finished item (#4) is kept")
}

// A create is refused only when the unfinished items and the batch are more
// than MaxTaskItems; the refusal tells the model what to do.
func TestTaskList_CreateRefusesOnlyWhenTooManyAreUnfinished(t *testing.T) {
	t.Parallel()
	tl := NewTaskList()
	batch := make([]TaskItem, MaxTaskItems)
	for i := range batch {
		batch[i] = TaskItem{Title: fmt.Sprintf("task %d", i+1)}
	}
	_, err := tl.Create(batch)
	require.NoError(t, err, "fill the list with unfinished items")
	_, err = tl.Create([]TaskItem{{Title: "one more"}})
	require.Error(t, err, "a create past the unfinished limit is refused")
	assert.Contains(t, err.Error(), "unfinished", "the refusal names the unfinished items")
	assert.Contains(t, err.Error(), "finish or cancel", "the refusal says what to do")
	assert.Len(t, tl.State().Items, MaxTaskItems, "a refused batch creates nothing")

	require.NoError(t, tl.Update(1, "done", ""), "finish one item")
	_, err = tl.Create([]TaskItem{{Title: "one more"}})
	assert.NoError(t, err, "with one item finished there is room for one more")
}
