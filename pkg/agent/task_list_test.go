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
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/teradata-labs/loom/pkg/shuttle"
	"github.com/teradata-labs/loom/pkg/types"
)

// Invariant: IDs are sequential from 1 across create batches.
func TestTaskList_CreateAssignsSequentialIDs(t *testing.T) {
	tl := types.NewTaskList()
	ids, err := tl.Create([]types.TaskItem{{Title: "a"}, {Title: "b"}})
	require.NoError(t, err)
	assert.Equal(t, []int{1, 2}, ids)

	ids, err = tl.Create([]types.TaskItem{{Title: "c"}})
	require.NoError(t, err)
	assert.Equal(t, []int{3}, ids)
}

// Invariant: an empty title rejects the whole batch — nothing is created.
func TestTaskList_CreateRejectsEmptyTitleWholesale(t *testing.T) {
	tl := types.NewTaskList()
	_, err := tl.Create([]types.TaskItem{{Title: "a"}, {Title: "  "}})
	require.Error(t, err)

	ids, err := tl.Create([]types.TaskItem{{Title: "first"}})
	require.NoError(t, err)
	assert.Equal(t, []int{1}, ids, "failed batch must not have consumed IDs or slots")
}

// Invariant: pending→in_progress→done; done and cancelled are terminal.
func TestTaskList_UpdateLifecycle(t *testing.T) {
	tl := types.NewTaskList()
	_, err := tl.Create([]types.TaskItem{{Title: "a"}, {Title: "b"}})
	require.NoError(t, err)

	require.NoError(t, tl.Update(1, "in_progress", ""))
	require.NoError(t, tl.Update(1, "done", ""))
	assert.Error(t, tl.Update(1, "in_progress", ""), "done is terminal")

	require.NoError(t, tl.Update(2, "cancelled", "task text says snowflake not graded"))
	assert.Error(t, tl.Update(2, "done", ""), "cancelled is terminal")

	assert.Error(t, tl.Update(99, "done", ""), "unknown id")
	assert.Error(t, tl.Update(1, "bogus", ""), "unknown status")
}

// Invariant: cancelling requires a reason — silent removal is impossible.
func TestTaskList_CancelRequiresReason(t *testing.T) {
	tl := types.NewTaskList()
	_, err := tl.Create([]types.TaskItem{{Title: "a"}})
	require.NoError(t, err)
	assert.Error(t, tl.Update(1, "cancelled", "  "))
	assert.NoError(t, tl.Update(1, "cancelled", "superseded by #2"))
}

// Invariant: render shows in_progress criteria verbatim, pending titles only,
// done/cancelled as counts.
func TestTaskList_RenderGolden(t *testing.T) {
	tl := types.NewTaskList()
	_, err := tl.Create([]types.TaskItem{
		{Title: "intermediates", Criteria: "share = source transaction count; rates as decimals"},
		{Title: "marts"},
		{Title: "validate"},
		{Title: "snowflake mirror"},
	})
	require.NoError(t, err)
	require.NoError(t, tl.Update(1, "in_progress", ""))
	require.NoError(t, tl.Update(4, "cancelled", "not graded"))

	got := tl.Render(2400)
	assert.Equal(t, strings.Join([]string{
		"TASKS (0 done, 1 cancelled)",
		"#1 IN PROGRESS: intermediates — criteria: share = source transaction count; rates as decimals",
		"#2 pending: marts",
		"#3 pending: validate",
	}, "\n"), got)
}

// Invariant: under budget pressure pending titles truncate (with a count);
// in_progress criteria never truncate. Empty list renders "".
func TestTaskList_RenderTruncatesPendingNotInProgress(t *testing.T) {
	tl := types.NewTaskList()
	items := []types.TaskItem{{Title: "worked", Criteria: strings.Repeat("c", 120)}}
	for i := 0; i < 20; i++ {
		items = append(items, types.TaskItem{Title: strings.Repeat("p", 40)})
	}
	_, err := tl.Create(items)
	require.NoError(t, err)
	require.NoError(t, tl.Update(1, "in_progress", ""))

	got := tl.Render(400)
	assert.Contains(t, got, strings.Repeat("c", 120), "criteria survive any budget")
	assert.Contains(t, got, "more pending)", "overflow is declared, never silent")
	assert.Less(t, len(got), 400+80, "block stays near budget")

	assert.Equal(t, "", types.NewTaskList().Render(2400))
}

// Invariant: Open is true while any item is pending or in_progress.
func TestTaskList_OpenGate(t *testing.T) {
	tl := types.NewTaskList()
	_, err := tl.Create([]types.TaskItem{{Title: "a"}, {Title: "b"}})
	require.NoError(t, err)
	assert.True(t, tl.Open())

	require.NoError(t, tl.Update(1, "done", ""))
	assert.True(t, tl.Open())

	require.NoError(t, tl.Update(2, "cancelled", "dropped per task text"))
	assert.False(t, tl.Open())
}

// taskListMechLLM scripts three provider calls: create two tasks, update #1,
// then finish — capturing the exact message list each call receives.
type taskListMechLLM struct {
	call     int
	captured [][]types.Message
}

func (m *taskListMechLLM) Chat(_ context.Context, messages []types.Message, _ []shuttle.Tool) (*types.LLMResponse, error) {
	cp := make([]types.Message, len(messages))
	copy(cp, messages)
	m.captured = append(m.captured, cp)
	m.call++
	switch m.call {
	case 1:
		return &types.LLMResponse{ToolCalls: []types.ToolCall{{
			ID: "t1", Name: "task_list",
			Input: map[string]interface{}{
				"action": "create",
				"items": []interface{}{
					map[string]interface{}{"title": "intermediates", "criteria": "share = source transaction count"},
					map[string]interface{}{"title": "marts"},
				},
			},
		}}}, nil
	case 2:
		return &types.LLMResponse{ToolCalls: []types.ToolCall{{
			ID: "t2", Name: "task_list",
			Input: map[string]interface{}{"action": "update", "id": float64(1), "status": "in_progress"},
		}}}, nil
	default:
		return &types.LLMResponse{Content: "done"}, nil
	}
}
func (m *taskListMechLLM) Name() string  { return "mock-task-mech" }
func (m *taskListMechLLM) Model() string { return "mock" }

// The task list rides each provider call as a <system-reminder> user message
// (system-role tails get hoisted into the cached head by OpenAI→Anthropic
// gateways). It is pinned where it was sent (PinTurnNotes), so a later call
// keeps that copy unchanged before the model's reply, and a list that changed
// since is sent again after the rows that changed it.
func TestMech_TaskListIsPinnedAsAReminder(t *testing.T) {
	mock := &taskListMechLLM{}
	patternCfg := DefaultPatternConfig()
	patternCfg.UseLLMClassifier = false
	ag := NewAgent(&mockBackend{}, mock, WithTaskList(), WithConfig(&Config{
		MaxTurns:          6,
		MaxToolExecutions: 10,
		PatternConfig:     patternCfg,
	}))

	_, err := ag.Chat(context.Background(), "task-mech", "build the models")
	require.NoError(t, err, "the turn")
	require.Len(t, mock.captured, 3, "three provider calls")

	// Call 1: no task state yet — no TASKS block anywhere.
	for _, msg := range mock.captured[0] {
		assert.NotContains(t, msg.Content, "TASKS (", "call 1 must carry no task list")
	}

	// Call 2: created — the trailing user message carries the render, in the
	// reminder tag so it reads as state, not a user ask.
	last2 := mock.captured[1][len(mock.captured[1])-1]
	assert.Equal(t, "user", last2.Role, "the list rides a user message")
	assert.Contains(t, last2.Content, "<system-reminder>", "the list is a reminder")
	assert.Contains(t, last2.Content, "TASKS (0 done)", "call 2 carries the new list")
	assert.Contains(t, last2.Content, "#1 pending: intermediates", "call 2 carries the items")

	// Call 3: after the update, the trailing message has the changed list
	// with the criteria verbatim.
	last3 := mock.captured[2][len(mock.captured[2])-1]
	assert.Equal(t, "user", last3.Role, "the changed list rides a user message")
	assert.Contains(t, last3.Content, "#1 IN PROGRESS: intermediates — criteria: share = source transaction count",
		"call 3 carries the changed list")

	// The copy sent on call 2 is still in call 3, byte for byte, where it was
	// sent: an earlier send is never changed.
	pinned := 0
	for _, msg := range mock.captured[2][:len(mock.captured[2])-1] {
		if msg.Content == last2.Content {
			pinned++
		}
	}
	assert.Equal(t, 1, pinned, "call 3 must keep call 2's list unchanged, once")
}
