// Copyright 2026 Teradata
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
package tui

import (
	"testing"

	"charm.land/bubbles/v2/key"
	tea "charm.land/bubbletea/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/teradata-labs/loom/embedded"
	"github.com/teradata-labs/loom/internal/tui/components/completions"
	"github.com/teradata-labs/loom/internal/tui/components/dialogs"
	"github.com/teradata-labs/loom/internal/tui/components/dialogs/commands"
)

// TestDefaultKeyMap_ReadlineKeysFreed is a regression test for #171: the global
// keymap must not bind the editor's readline editing keys (ctrl+a/e/k/u/w), so
// they fall through to the chat input's textarea (LineStart/LineEnd/kill/word-
// delete). The agents/workflows panels move to alt+a/alt+w, and the command
// palette keeps ctrl+p (ctrl+k is freed for kill-to-end-of-line).
func TestDefaultKeyMap_ReadlineKeysFreed(t *testing.T) {
	km := DefaultKeyMap()

	assert.Equal(t, []string{"alt+a"}, km.AgentsDialog.Keys(), "agents dialog should move to alt+a")
	assert.Equal(t, []string{"alt+w"}, km.WorkflowsDialog.Keys(), "workflows dialog should move to alt+w")
	assert.Equal(t, []string{"ctrl+p"}, km.Commands.Keys(), "commands should keep ctrl+p only (ctrl+k freed)")

	readline := map[string]bool{"ctrl+a": true, "ctrl+e": true, "ctrl+k": true, "ctrl+u": true, "ctrl+w": true}
	for name, keys := range map[string][]string{
		"AgentsDialog":    km.AgentsDialog.Keys(),
		"WorkflowsDialog": km.WorkflowsDialog.Keys(),
		"Commands":        km.Commands.Keys(),
		"Sessions":        km.Sessions.Keys(),
	} {
		for _, k := range keys {
			assert.Falsef(t, readline[k], "%s must not bind editor readline key %q", name, k)
		}
	}
}

// TestModelsDialogKey_SendsSwitchModel covers ctrl+l. The command palette,
// /help and the docs have named ctrl+l for "switch model" since v1.0.0, but
// no keymap bound it, so pressing it did nothing (found in the 2026-12-08
// dress rehearsal).
func TestModelsDialogKey_SendsSwitchModel(t *testing.T) {
	km := DefaultKeyMap()
	assert.Equal(t, []string{"ctrl+l"}, km.ModelsDialog.Keys())

	a := &appModel{
		keyMap:       km,
		dialog:       dialogs.NewDialogCmp(),
		completions:  completions.New(),
		isConfigured: true,
	}
	cmd := a.handleKeyPressMsg(tea.KeyPressMsg{Code: 'l', Mod: tea.ModCtrl})
	require.NotNil(t, cmd, "ctrl+l should do something")
	assert.IsType(t, commands.SwitchModelMsg{}, cmd())

	a.isConfigured = false
	assert.Nil(t, a.handleKeyPressMsg(tea.KeyPressMsg{Code: 'l', Mod: tea.ModCtrl}),
		"ctrl+l does nothing before the app is configured, like alt+a")
}

// TestGuidePrompt_NamesBoundKeys checks that the guide agent tells users the
// keys the TUI binds. After #171 moved agents and workflows to alt+a and
// alt+w, the guide kept telling users to press ctrl+e and ctrl+w, which edit
// the input line instead (found in the 2026-12-08 dress rehearsal).
func TestGuidePrompt_NamesBoundKeys(t *testing.T) {
	km := DefaultKeyMap()
	prompt := string(embedded.GetGuide())

	for _, b := range []key.Binding{km.AgentsDialog, km.WorkflowsDialog, km.Sessions} {
		assert.Contains(t, prompt, b.Help().Key, "guide should name %s for %s", b.Help().Key, b.Help().Desc)
	}
	for _, k := range []string{"ctrl+e", "ctrl+w", "ctrl+k"} {
		assert.NotContains(t, prompt, k, "guide names %s, which the editor uses for line editing", k)
	}
}
