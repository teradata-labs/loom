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

package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/teradata-labs/loom/pkg/session"
)

// The runtime image and the Homebrew formulas ship no examples/, so
// LOOM_DATA_DIR/examples/reference is missing on those installs. The weaver's
// shell must still run a command that names no working_dir.
func TestTheWeaverShellRunsWhenItsFolderWasNeverCopied(t *testing.T) {
	data := t.TempDir()
	t.Setenv("LOOM_DATA_DIR", data)
	t.Setenv("LOOM_SANDBOX_DIR", "")
	dir := weaverShellDir(data)
	_, err := os.Stat(dir)
	require.True(t, os.IsNotExist(err), "precondition: the weaver's folder does not exist yet")

	core, logs := observer.New(zapcore.InfoLevel)
	tool := newWeaverShellTool(data, zap.New(core))

	info, err := os.Stat(dir)
	require.NoError(t, err, "serve must create the weaver's folder")
	assert.True(t, info.IsDir(), "the weaver's folder must be a directory")
	assert.Equal(t, os.FileMode(weaverShellDirPerm), info.Mode().Perm()&^currentUmask(t), "folder mode")
	assert.Equal(t, 1, logs.FilterField(zap.String("dir", dir)).Len(), "serve must log the folder it built the tool with")

	ctx := session.WithSessionID(context.Background(), "weaver-s1")
	res, err := tool.Execute(ctx, map[string]interface{}{"command": "pwd"})
	require.NoError(t, err, "Execute returns refusals in the result")
	require.Nil(t, res.Error, "the weaver's shell refused a call with no working_dir")
	require.True(t, res.Success, "the weaver's shell call failed")
	got, err := filepath.EvalSymlinks(dir)
	require.NoError(t, err, "resolve the weaver's folder")
	assert.Contains(t, res.Data.(map[string]interface{})["stdout"], got, "the command must start in the weaver's folder")
}

// When the folder cannot be created, the weaver keeps a shell that starts in
// LOOM_SANDBOX_DIR, and the failure is logged at error level. The fallback
// tool is built with the weaver's folder, as the weaver's tool is on main: a
// relative working_dir is beneath that folder, and not beneath the directory
// the server was started in.
func TestTheWeaverShellFallsBackWhenItsFolderCannotBeMade(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err, "resolve the test folder")
	data := filepath.Join(root, "data")
	require.NoError(t, os.MkdirAll(data, 0o750), "make LOOM_DATA_DIR")
	// A file where examples/ should be makes MkdirAll fail.
	require.NoError(t, os.WriteFile(filepath.Join(data, "examples"), nil, 0o600), "block the folder")
	t.Setenv("LOOM_DATA_DIR", data)
	t.Setenv("LOOM_SANDBOX_DIR", data)
	// The server's working directory has a folder "sub", inside LOOM_DATA_DIR.
	require.NoError(t, os.MkdirAll(filepath.Join(data, "sub"), 0o750), "make a folder in the server's working directory")
	t.Chdir(data)

	core, logs := observer.New(zapcore.InfoLevel)
	tool := newWeaverShellTool(data, zap.New(core))
	assert.Equal(t, 1, logs.FilterLevelExact(zapcore.ErrorLevel).Len(), "the failure must be logged at error level")

	ctx := session.WithSessionID(context.Background(), "weaver-s2")
	res, err := tool.Execute(ctx, map[string]interface{}{"command": "pwd"})
	require.NoError(t, err, "Execute returns refusals in the result")
	require.Nil(t, res.Error, "the fallback shell refused a call with no working_dir")
	assert.True(t, res.Success, "the fallback shell call failed")

	res, err = tool.Execute(ctx, map[string]interface{}{"command": "pwd", "working_dir": "sub"})
	require.NoError(t, err, "Execute returns refusals in the result")
	require.NotNil(t, res.Error, "a relative working_dir ran in the server's working directory")
	assert.Equal(t, "INVALID_WORKDIR", res.Error.Code, "the code of the refusal")
	assert.Contains(t, res.Error.Message, filepath.Join(weaverShellDir(data), "sub"),
		"a relative working_dir is beneath the weaver's folder")
}

// currentUmask reads the process umask without changing it for long.
func currentUmask(t *testing.T) os.FileMode {
	t.Helper()
	probe := filepath.Join(t.TempDir(), "probe")
	require.NoError(t, os.Mkdir(probe, 0o777), "make the umask probe")
	info, err := os.Stat(probe)
	require.NoError(t, err, "stat the umask probe")
	return 0o777 &^ info.Mode().Perm()
}
