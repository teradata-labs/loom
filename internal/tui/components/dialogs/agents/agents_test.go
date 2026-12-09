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

package agents

import (
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newDialog(t *testing.T, agents []AgentInfo) *agentsDialogCmp {
	t.Helper()
	d, ok := NewAgentsDialog(agents).(*agentsDialogCmp)
	require.True(t, ok)
	_ = d.Init()
	_, _ = d.Update(tea.WindowSizeMsg{Width: 160, Height: 50})
	return d
}

// On a fresh install only weaver and guide exist, and both are filtered out,
// so the picker opened as a blank box (found in a demo rehearsal).
func TestAgentsDialog_EmptyState(t *testing.T) {
	d := newDialog(t, nil)
	view := d.View()
	assert.Contains(t, view, "No agents yet")
	assert.Contains(t, view, "Ask weaver to create one")
	assert.Nil(t, d.Cursor(), "no filter input to place a cursor in")
}

func TestAgentsDialog_ListsAgentsWithModel(t *testing.T) {
	d := newDialog(t, []AgentInfo{{ID: "a1", Name: "td-analyst", ModelInfo: "Claude Opus 5.5 (Bedrock, global)"}})
	view := d.View()
	assert.Contains(t, view, "td-analyst")
	assert.Contains(t, view, "Claude Opus 5.5")
	assert.NotContains(t, view, "No agents yet")
}
