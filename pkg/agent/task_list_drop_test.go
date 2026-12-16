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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/teradata-labs/loom/pkg/session"
	"github.com/teradata-labs/loom/pkg/types"
)

// When a create makes room by dropping the oldest finished items, the tool
// says which ones in its result, so the model is not surprised that they are
// gone, and logs them with the session. Before, the drop was silent.
// Not parallel: it replaces zap's global logger, which the tool logs to.
func TestTaskListTool_ACreateThatDropsFinishedItemsSaysSo(t *testing.T) {
	core, logs := observer.New(zap.InfoLevel)
	restore := zap.ReplaceGlobals(zap.New(core))
	t.Cleanup(restore)

	ag := NewAgent(nil, &gatedLLM{}, WithName("planner"), WithTaskList())
	sess := ag.CreateSession(context.Background(), "full", "")
	sess.Tasks = types.NewTaskList()
	batch := make([]types.TaskItem, types.MaxTaskItems)
	for i := range batch {
		batch[i] = types.TaskItem{Title: fmt.Sprintf("task %d", i+1)}
	}
	ids, err := sess.Tasks.Create(batch)
	require.NoError(t, err, "fill the list")
	for _, id := range ids {
		require.NoError(t, sess.Tasks.Update(id, "done", ""), "finish #%d", id)
	}

	res, err := NewTaskListTool(ag).Execute(session.WithSessionID(context.Background(), "full"),
		map[string]interface{}{"action": "create", "items": []interface{}{map[string]interface{}{"title": "one more"}}})
	require.NoError(t, err, "task_list call")
	require.True(t, res.Success, "the create succeeds: %+v", res.Error)
	assert.Contains(t, res.Data, "the oldest finished task(s) were removed: ids [1]", "the result names the dropped item")

	entries := logs.FilterMessageSnippet("finished items were dropped").All()
	require.Len(t, entries, 1, "the drop is logged once")
	fields := entries[0].ContextMap()
	assert.Equal(t, "full", fields["session_id"], "the log names the session")
	assert.Equal(t, "[1]", fmt.Sprint(fields["dropped_ids"]), "the log names the dropped ids")
}
