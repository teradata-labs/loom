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

package commands

import (
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestDefaultCommands_GlobalShortcuts pins the shortcuts the palette shows
// for actions bound in the global keymap (internal/tui/keys.go). Before
// 2026-12-08 the palette showed ctrl+l for Switch Model while nothing bound
// it; TestModelsDialogKey_SendsSwitchModel in internal/tui covers the binding.
func TestDefaultCommands_GlobalShortcuts(t *testing.T) {
	got := map[string]string{}
	for _, c := range (&commandDialogCmp{}).defaultCommands() {
		got[c.ID] = c.Shortcut
	}
	assert.Equal(t, "ctrl+l", got["switch_model"])
	assert.Equal(t, "ctrl+o", got["switch_session"])
}

// TestSlashHelpDialog_RowsFitOnOneLine renders /help and checks each command
// sits on one line with its description and shortcut. Before the fix the
// "/model ... ctrl+l" row was one column wider than the dialog, so lipgloss
// wrapped "ctrl+l" onto a line of its own (2026-12-08 dress rehearsal).
func TestSlashHelpDialog_RowsFitOnOneLine(t *testing.T) {
	view := ansi.Strip(NewSlashHelpDialog().View())
	lines := strings.Split(view, "\n")

	width := ansi.StringWidth(lines[0])
	for i, l := range lines {
		assert.Equalf(t, width, ansi.StringWidth(l), "line %d is not as wide as the border: %q", i, l)
	}

	for _, e := range slashHelpEntries {
		var row string
		for _, l := range lines {
			if strings.Contains(l, e.cmd) {
				row = l
				break
			}
		}
		require.NotEmptyf(t, row, "no line shows %s", e.cmd)
		assert.Containsf(t, row, e.desc, "%s row should hold its description", e.cmd)
		if e.shortcut != "" {
			assert.Containsf(t, row, e.shortcut, "%s row should hold its shortcut", e.cmd)
		}
	}
}
