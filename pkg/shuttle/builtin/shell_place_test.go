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

//go:build !windows

package builtin

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/teradata-labs/loom/pkg/session"
)

// A tool built for a folder runs commands in that folder and in what it was
// allowed besides — whatever LOOM_SANDBOX_DIR says, because two agents for two
// workspaces live in one process and the variable is one for all of them.
func TestAPlacedShellRunsOnlyWhereItWasPlaced(t *testing.T) {
	root := t.TempDir()
	mine, theirs, extra := filepath.Join(root, "mine"), filepath.Join(root, "theirs"), filepath.Join(root, "extra")
	for _, d := range []string{filepath.Join(mine, "repo"), theirs, extra, mine + "-sibling"} {
		require.NoError(t, os.MkdirAll(d, 0o755))
	}
	t.Setenv("LOOM_DATA_DIR", filepath.Join(root, "data"))
	t.Setenv("LOOM_SANDBOX_DIR", theirs)
	ctx := session.WithSessionID(context.Background(), "s1")
	runs := func(tool *ShellExecuteTool, dir string) bool {
		res, err := tool.Execute(ctx, map[string]interface{}{"command": "pwd", "working_dir": dir})
		require.NoError(t, err)
		return res.Success
	}

	tool := NewShellExecuteTool(mine)
	require.True(t, runs(tool, filepath.Join(mine, "repo")), "refused in its own folder")
	require.False(t, runs(tool, theirs), "ran in the folder LOOM_SANDBOX_DIR names, which is not its own")
	require.False(t, runs(tool, mine+"-sibling"), "a folder whose name starts with its own is not its own")
	require.False(t, runs(tool, extra), "ran in a folder it was not allowed")

	tool.Allow(extra)
	require.True(t, runs(tool, extra), "refused in a folder it was allowed")
}

// A refused call's suggestion names only the folders the tool allows. A placed
// tool may not use LOOM_SANDBOX_DIR or /tmp, so a suggestion that names them
// sends the model to a second refusal.
func TestARefusalNamesOnlyThePlacesTheToolAllows(t *testing.T) {
	root := t.TempDir()
	data, place := filepath.Join(root, "data"), filepath.Join(root, "place")
	require.NoError(t, os.MkdirAll(place, 0o750), "make the tool's folder")
	t.Setenv("LOOM_DATA_DIR", data)
	t.Setenv("LOOM_SANDBOX_DIR", "")
	ctx := session.WithSessionID(context.Background(), "s-hint")

	tests := []struct {
		name       string
		tool       *ShellExecuteTool
		workingDir string
		wantCode   string
		mustName   []string
		mustNot    []string
	}{
		{
			name: "placed tool, folder outside", tool: NewShellExecuteTool(place), workingDir: "/tmp",
			wantCode: "PATH_RESTRICTED", mustName: []string{place, data}, mustNot: []string{"/tmp", "LOOM_SANDBOX_DIR"},
		},
		{
			name: "placed tool, folder missing", tool: NewShellExecuteTool(place), workingDir: filepath.Join(place, "gone"),
			wantCode: "INVALID_WORKDIR", mustName: []string{place}, mustNot: []string{"/tmp", "LOOM_SANDBOX_DIR"},
		},
		{
			name: "tool without a folder, folder outside", tool: NewShellExecuteTool(""), workingDir: root,
			wantCode: "PATH_RESTRICTED", mustName: []string{"LOOM_SANDBOX_DIR", "/tmp", data},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res, err := tt.tool.Execute(ctx, map[string]interface{}{"command": "pwd", "working_dir": tt.workingDir})
			require.NoError(t, err, "Execute returns refusals in the result")
			require.NotNil(t, res.Error, "the call must be refused")
			require.Equal(t, tt.wantCode, res.Error.Code, "refusal code")
			for _, want := range tt.mustName {
				require.Contains(t, res.Error.Suggestion, want, "the suggestion must name a place the tool allows")
			}
			for _, bad := range tt.mustNot {
				require.NotContains(t, res.Error.Suggestion, bad, "the suggestion names a place this tool refuses")
			}
		})
	}
}
