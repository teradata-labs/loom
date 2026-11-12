// Copyright 2026 Teradata
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package builtin

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

// toolPrompts reads one file of prompts/tools and returns the content of each
// prompt by id, and how many entries each id has.
func toolPrompts(t *testing.T, file string) (map[string]string, map[string]int) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "prompts", "tools", file)) // #nosec G304 -- a fixed path in this repository
	require.NoError(t, err, "read prompts/tools/%s", file)

	// The file is a metadata document, then the prompts document.
	var doc struct {
		Prompts []struct {
			ID      string `yaml:"id"`
			Content string `yaml:"content"`
		} `yaml:"prompts"`
	}
	dec := yaml.NewDecoder(strings.NewReader(string(raw)))
	content, count := map[string]string{}, map[string]int{}
	for {
		doc.Prompts = nil
		if err := dec.Decode(&doc); err != nil {
			break
		}
		for _, p := range doc.Prompts {
			content[p.ID] = p.Content
			count[p.ID]++
		}
	}
	require.NotEmpty(t, content, "prompts/tools/%s holds no prompt", file)
	return content, count
}

// TestShellGuidance checks what every agent is told about the shell tool, in
// the registry prompt and in the fallback description: file tools come first
// for reading and changing files, the exit code is to be checked, the batch
// form is documented, and the example is not from another repository.
func TestShellGuidance(t *testing.T) {
	shell, _ := toolPrompts(t, "shell.yaml")
	texts := map[string]string{
		"prompts/tools/shell.yaml":     shell["shell_execute"],
		"ShellExecuteTool.Description": NewShellExecuteTool("").Description(),
	}
	for name, text := range texts {
		t.Run(name, func(t *testing.T) {
			flat := strings.Join(strings.Fields(text), " ")
			require.NotEmpty(t, flat, "the text must exist")
			assert.Contains(t, flat, "Prefer file_read for reading and searching files, and file_write/edit_files for changing them",
				"the file tools come first for files")
			assert.Contains(t, flat, "exit code", "the exit code guidance")
			assert.Contains(t, strings.ToLower(flat), "sensitive", "the safety guidance")
			assert.Contains(t, flat, "commands", "the batch form is documented")
			assert.Contains(t, flat, "== label ==", "the section format is documented")
			for _, foreign := range []string{"ansible", "play_iterator", "run_handlers"} {
				assert.NotContains(t, flat, foreign, "the example must not come from another repository")
			}
			assert.NotContains(t, flat, "Reading code is a batch", "the shell is not the tool for reading files")
		})
	}
}

// TestFilePromptsAgreeWithShell checks prompts/tools/file.yaml: each tool has
// one entry, and file_read is the tool for reading, as the shell prompt says.
func TestFilePromptsAgreeWithShell(t *testing.T) {
	file, count := toolPrompts(t, "file.yaml")
	for id, n := range count {
		assert.Equal(t, 1, n, "prompts/tools/file.yaml has %d entries for %s", n, id)
	}
	assert.Contains(t, file["file_read"], "Use this for all file reading and searching",
		"file_read is the tool for reading files")
	require.Contains(t, file, "edit_files", "edit_files has a prompt")
}
