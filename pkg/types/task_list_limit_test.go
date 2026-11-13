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
