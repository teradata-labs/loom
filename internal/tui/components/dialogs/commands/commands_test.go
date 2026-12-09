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
	"testing"

	"github.com/stretchr/testify/assert"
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
