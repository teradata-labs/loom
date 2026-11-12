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
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/teradata-labs/loom/pkg/agent"
	"github.com/teradata-labs/loom/pkg/types"
)

// A session's task list is stored with the session row on PostgreSQL and
// comes back on load, and the session's own context comes back unchanged.
func TestSession_TaskListRoundTrips(t *testing.T) {
	pool := testPool(t)
	store := testSessionStore(t, pool)
	userID := uniqueID("user-tasks")
	sessionID := uniqueID("sess-tasks")
	ctx := ContextWithUserID(context.Background(), userID)
	t.Cleanup(func() { _ = store.DeleteSession(ctx, sessionID) })

	tasks := types.NewTaskList()
	_, err := tasks.Create([]types.TaskItem{{Title: "profile", Criteria: "row count known"}, {Title: "report"}})
	require.NoError(t, err, "create the items")
	require.NoError(t, tasks.UpdateWithSummary(1, "done", "", "42 rows", 2), "finish item 1")

	require.NoError(t, store.SaveSession(ctx, &agent.Session{
		ID: sessionID, AgentID: "planner", UserID: userID,
		Context:   map[string]interface{}{"database": "sales"},
		Tasks:     tasks,
		CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
	}), "save the session")

	loaded, err := store.LoadSession(ctx, sessionID)
	require.NoError(t, err, "load the session")
	require.NotNil(t, loaded, "the session must load")
	require.NotNil(t, loaded.Tasks, "the task list must come back with the session")
	assert.Equal(t, tasks.State(), loaded.Tasks.State(), "every item and the next id must come back")
	assert.Equal(t, map[string]interface{}{"database": "sales"}, loaded.Context,
		"the session's own context must come back without the stored task list")
}
