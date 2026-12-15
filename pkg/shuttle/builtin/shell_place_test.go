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
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/teradata-labs/loom/pkg/session"
)

// placeRoot is a new folder outside the temp directory, removed when the test
// ends. A tool that is not placed may run anywhere in the temp directory, and
// on Linux t.TempDir() is beneath /tmp, so a test of what a tool refuses, or
// of the places a suggestion names, cannot use it. The folder is made beneath
// the package directory, as TestShellGuardAllowsTheTurnsDirectory makes its
// own.
func placeRoot(t *testing.T) string {
	t.Helper()
	root, err := os.MkdirTemp(".", "shell-place-*")
	require.NoError(t, err, "make a folder beneath the package directory")
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	root, err = filepath.Abs(root)
	require.NoError(t, err, "make the folder absolute")
	root, err = filepath.EvalSymlinks(root)
	require.NoError(t, err, "resolve the folder")
	if strings.HasPrefix(root, "/tmp/") || strings.HasPrefix(root, "/private/tmp/") {
		t.Skip("the package directory is in the temp directory on this host; a refusal there cannot be told apart")
	}
	return root
}

// A placed tool (NewPlacedShellExecuteTool) runs commands in its folder and in
// what it was allowed besides — whatever LOOM_SANDBOX_DIR says, because two
// agents for two workspaces live in one process and the variable is one for
// all of them.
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

	tool := NewPlacedShellExecuteTool(mine)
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
	root := placeRoot(t)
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
			name: "placed tool, folder outside", tool: NewPlacedShellExecuteTool(place), workingDir: "/tmp",
			wantCode: "PATH_RESTRICTED", mustName: []string{place, data}, mustNot: []string{"/tmp", "LOOM_SANDBOX_DIR"},
		},
		{
			name: "placed tool, folder missing", tool: NewPlacedShellExecuteTool(place), workingDir: filepath.Join(place, "gone"),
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

// Only NewPlacedShellExecuteTool places a tool. NewShellExecuteTool(dir) is
// the tool main has: dir is where a relative working_dir resolves, and nothing
// more. Its commands start in LOOM_SANDBOX_DIR, a session may run them there
// and not in dir, and Allow gives it nothing. The placed tool is the reverse
// on every row. A placed constructor that is given no folder places nothing.
func TestOnlyThePlacedConstructorPlacesAShell(t *testing.T) {
	root := placeRoot(t)
	data, sandbox := filepath.Join(root, "data"), filepath.Join(root, "sandbox")
	built, extra := filepath.Join(root, "built"), filepath.Join(root, "extra")
	for _, d := range []string{data, sandbox, built, extra} {
		require.NoError(t, os.MkdirAll(d, 0o750), "make %s", d)
	}
	t.Setenv("LOOM_DATA_DIR", data)
	t.Setenv("LOOM_SANDBOX_DIR", sandbox)
	ctx := session.WithSessionID(context.Background(), "s-plain")

	const refused = "PATH_RESTRICTED"
	makers := map[string]func() *ShellExecuteTool{
		"plain":                   func() *ShellExecuteTool { return NewShellExecuteTool(built) },
		"placed":                  func() *ShellExecuteTool { return NewPlacedShellExecuteTool(built) },
		"placed, given no folder": func() *ShellExecuteTool { return NewPlacedShellExecuteTool("") },
	}
	tests := []struct {
		name       string
		maker      string
		workingDir string // empty: the call names none
		wantDir    string // where the command ran; empty when wantCode is set
		wantCode   string
	}{
		{name: "plain starts in the sandbox", maker: "plain", wantDir: sandbox},
		{name: "plain runs in the sandbox", maker: "plain", workingDir: sandbox, wantDir: sandbox},
		{name: "plain does not run in the folder it was built with", maker: "plain", workingDir: built, wantCode: refused},
		{name: "plain gets nothing from Allow", maker: "plain", workingDir: extra, wantCode: refused},
		{name: "placed starts in its folder", maker: "placed", wantDir: built},
		{name: "placed does not run in the sandbox", maker: "placed", workingDir: sandbox, wantCode: refused},
		{name: "placed runs in its folder", maker: "placed", workingDir: built, wantDir: built},
		{name: "placed runs in a folder it was allowed", maker: "placed", workingDir: extra, wantDir: extra},
		{name: "placed with no folder starts in the sandbox", maker: "placed, given no folder", wantDir: sandbox},
		{name: "placed with no folder runs in the sandbox", maker: "placed, given no folder", workingDir: sandbox, wantDir: sandbox},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tool := makers[tt.maker]()
			tool.Allow(extra)
			params := map[string]interface{}{"command": "pwd -P"}
			if tt.workingDir != "" {
				params["working_dir"] = tt.workingDir
			}
			res, err := tool.Execute(ctx, params)
			require.NoError(t, err, "Execute returns refusals in the result")
			if tt.wantCode != "" {
				require.NotNil(t, res.Error, "the call must be refused")
				assert.Equal(t, tt.wantCode, res.Error.Code, "refusal code")
				return
			}
			require.True(t, res.Success, "the call must run: %+v", res.Error)
			assert.Equal(t, tt.wantDir, strings.TrimSpace(res.Data.(map[string]interface{})["stdout"].(string)),
				"where the command ran")
		})
	}
}
