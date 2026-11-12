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
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A session's stored context carries its task list through a JSON round trip,
// which is what a session store does with it, and gives back the Context the
// embedder wrote.
func TestSessionStoredContextRoundTrip(t *testing.T) {
	tests := []struct {
		name    string
		context map[string]interface{}
		tasks   func() *TaskList
	}{
		{name: "no task list, no context", context: nil, tasks: func() *TaskList { return nil }},
		{name: "no task list", context: map[string]interface{}{"database": "sales"}, tasks: func() *TaskList { return nil }},
		{name: "an empty task list", context: map[string]interface{}{"database": "sales"}, tasks: NewTaskList},
		{name: "a task list with every status", context: map[string]interface{}{"database": "sales"}, tasks: func() *TaskList {
			tl := NewTaskList()
			_, err := tl.Create([]TaskItem{
				{Title: "profile", Criteria: "row count known", Contract: "one row per column"},
				{Title: "report"}, {Title: "archive"}, {Title: "send"},
			})
			require.NoError(t, err, "create the items")
			require.NoError(t, tl.UpdateWithSummary(1, "in_progress", "", "", 3), "start item 1")
			require.NoError(t, tl.UpdateWithSummary(1, "done", "", "42 rows", 5), "finish item 1")
			require.NoError(t, tl.UpdateWithSummary(2, "in_progress", "", "", 6), "start item 2")
			require.NoError(t, tl.Update(3, "cancelled", "not asked for"), "cancel item 3")
			return tl
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			before := &Session{ID: "s", Context: tt.context, Tasks: tt.tasks()}

			data, err := json.Marshal(before.StoredContext())
			require.NoError(t, err, "marshal the stored context")
			after := &Session{ID: "s"}
			require.NoError(t, json.Unmarshal(data, &after.Context), "unmarshal the stored context")
			require.NoError(t, after.RestoreStoredContext(), "restore the stored context")

			if tt.context == nil {
				assert.Empty(t, after.Context, "no context was written, none must come back")
			} else {
				assert.Equal(t, tt.context, after.Context, "the embedder's context must come back unchanged")
			}
			assert.Equal(t, tt.context, before.Context, "storing must not change the live session's context")
			if before.Tasks == nil {
				assert.Nil(t, after.Tasks, "a session without a task list must not get one")
				return
			}
			require.NotNil(t, after.Tasks, "the task list must come back")
			assert.Equal(t, before.Tasks.State(), after.Tasks.State(), "every item and the next id must come back")

			// The restored list continues the ids of the stored one.
			ids, err := after.Tasks.Create([]TaskItem{{Title: "next"}})
			require.NoError(t, err, "create an item on the restored list")
			assert.Equal(t, []int{before.Tasks.State().NextID}, ids, "a restored list must not reuse an id")
		})
	}
}

// A stored next id lower than the stored items allow cannot make two items
// share an id.
func TestTaskListFromStateNeverReusesAnID(t *testing.T) {
	tl := TaskListFromState(TaskListState{NextID: 1, Items: []TaskItem{{ID: 4, Title: "kept", Status: "pending"}}})
	ids, err := tl.Create([]TaskItem{{Title: "new"}})
	require.NoError(t, err, "create an item")
	assert.Equal(t, []int{5}, ids, "the new item must get an id above every stored id")
}

// A stored task list that cannot be read is an error, not a silent empty list.
func TestRestoreStoredContextRejectsADamagedTaskList(t *testing.T) {
	s := &Session{ID: "s", Context: map[string]interface{}{taskListContextKey: "not a task list"}}
	require.Error(t, s.RestoreStoredContext(), "a damaged task list must be reported")
	assert.Nil(t, s.Tasks, "a damaged task list must not produce a list")
}
