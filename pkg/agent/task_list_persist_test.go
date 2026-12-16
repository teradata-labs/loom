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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/teradata-labs/loom/pkg/observability"
	"github.com/teradata-labs/loom/pkg/session"
)

// taskListCall runs the task_list tool as a turn in sessionID would.
func taskListCall(t *testing.T, ag *Agent, sessionID string, input map[string]interface{}) {
	t.Helper()
	res, err := NewTaskListTool(ag).Execute(session.WithSessionID(context.Background(), sessionID), input)
	require.NoError(t, err, "task_list call")
	require.True(t, res.Success, "task_list call was refused: %+v", res.Error)
}

// The task list is kept with the session, not in one agent object's memory:
// a second agent object over the same store, and a process that starts again
// on the same database, load the list as the first one left it.
func TestTheTaskListSurvivesASecondAgentObjectAndARestart(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "tasks.db")
	open := func() *SessionStore {
		store, err := NewSessionStore(dbPath, observability.NewNoOpTracer())
		require.NoError(t, err, "open the session store")
		return store
	}
	ctx := context.Background()

	store := open()
	first := NewAgent(nil, &gatedLLM{}, WithName("planner"), WithTaskList(), WithMemory(NewMemoryWithStore(store)))
	created := first.CreateSession(ctx, "work", "")
	created.Context = map[string]interface{}{"database": "sales"}
	taskListCall(t, first, "work", map[string]interface{}{"action": "create", "items": []interface{}{
		map[string]interface{}{"title": "profile the table", "criteria": "row count known"},
		map[string]interface{}{"title": "write the report"},
	}})
	taskListCall(t, first, "work", map[string]interface{}{"action": "update", "id": float64(1), "status": "in_progress"})

	// A second agent object over the same store.
	second := NewAgent(nil, &gatedLLM{}, WithName("planner"), WithTaskList(), WithMemory(NewMemoryWithStore(store)))
	loaded := second.memory.GetOrCreateSession(ctx, "work")
	require.NotNil(t, loaded.Tasks, "the second agent object did not load the task list")
	one, ok := loaded.Tasks.Item(1)
	require.True(t, ok, "task 1 is missing on the second agent object")
	assert.Equal(t, "in_progress", one.Status, "task 1's status was not kept")
	assert.Equal(t, "row count known", one.Criteria, "task 1's criteria were not kept")
	assert.Equal(t, "sales", loaded.Context["database"], "the session's own context was lost")
	assert.Len(t, loaded.Context, 1, "the stored task list leaked into the session's context")

	// The second object moves the list on; then the process starts again.
	taskListCall(t, second, "work", map[string]interface{}{"action": "update", "id": float64(1), "status": "done", "summary": "42 rows"})
	taskListCall(t, second, "work", map[string]interface{}{"action": "create", "items": []interface{}{
		map[string]interface{}{"title": "send the report"},
	}})
	require.NoError(t, store.Close(), "close the store")

	store = open()
	t.Cleanup(func() { _ = store.Close() })
	restarted := NewAgent(nil, &gatedLLM{}, WithName("planner"), WithTaskList(), WithMemory(NewMemoryWithStore(store)))
	after := restarted.memory.GetOrCreateSession(ctx, "work")
	require.NotNil(t, after.Tasks, "the task list did not survive a restart")
	one, _ = after.Tasks.Item(1)
	assert.Equal(t, "done", one.Status, "task 1's status after the restart")
	assert.Equal(t, "42 rows", one.Summary, "task 1's summary after the restart")
	three, ok := after.Tasks.Item(3)
	require.True(t, ok, "the task created by the second object is missing after the restart")
	assert.Equal(t, "send the report", three.Title, "task 3's title after the restart")
	assert.True(t, after.Tasks.Open(), "pending items must keep the list open after the restart")

	// Ids continue after the restart: a new item does not reuse one.
	taskListCall(t, restarted, "work", map[string]interface{}{"action": "create", "items": []interface{}{
		map[string]interface{}{"title": "archive"},
	}})
	four, ok := after.Tasks.Item(4)
	require.True(t, ok, "a task created after the restart did not get the next id")
	assert.Equal(t, "archive", four.Title, "task 4's title")
}
