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

	"github.com/teradata-labs/loom/pkg/prompts"
	"github.com/teradata-labs/loom/pkg/shuttle"
)

// The task_list tool asks the registry for tools.task_list. The shipped
// registry has that key, and its text is the Go fallback, so an agent with a
// registry and an agent without one describe the tool the same way.
func TestTaskListPromptInTheShippedRegistry(t *testing.T) {
	reg := prompts.NewFileRegistry(filepath.Join("..", "..", "prompts"))
	require.NoError(t, reg.Reload(context.Background()), "load the shipped prompts")

	got, err := reg.Get(context.Background(), "tools.task_list", nil)
	require.NoError(t, err, "the shipped registry has tools.task_list")
	assert.Equal(t, taskListDescription, got, "the shipped text is the Go fallback")

	tool := shuttle.NewPromptAwareTool(NewTaskListTool(nil), reg, "tools.task_list")
	assert.Equal(t, taskListDescription, tool.Description(), "the registry-backed tool has the same description")
}
