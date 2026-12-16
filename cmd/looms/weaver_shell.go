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
package main

import (
	"os"
	"path/filepath"

	"go.uber.org/zap"

	"github.com/teradata-labs/loom/pkg/shuttle/builtin"
)

// weaverShellDirPerm is the mode of the weaver's working folder when serve
// creates it: the server's user reads and writes, its group reads.
const weaverShellDirPerm = 0o750

// weaverShellDir is the folder the weaver's shell commands start in.
func weaverShellDir(loomDataDir string) string {
	return filepath.Join(loomDataDir, "examples", "reference")
}

// newWeaverShellTool builds the weaver's shell_execute tool. looms serve calls
// it at both places that register the weaver's tools (startup and hot reload).
//
// The weaver's tool is placed (builtin.NewPlacedShellExecuteTool): it starts
// every command in its folder and refuses the call when the folder is missing
// (INVALID_WORKDIR). serve copies examples/ into
// LOOM_DATA_DIR only when it finds a source copy, and the runtime image and
// the Homebrew formulas ship none. So this function creates the folder before
// it builds the tool. If the folder cannot be created, the tool is not
// placed. It is the tool the weaver has on main,
// builtin.NewShellExecuteTool(dir): its commands start in LOOM_SANDBOX_DIR,
// and a relative working_dir is beneath dir, so it is refused while dir is
// missing and is never taken beneath the directory the server was started
// in. The failure is logged.
func newWeaverShellTool(loomDataDir string, logger *zap.Logger) *builtin.ShellExecuteTool {
	dir := weaverShellDir(loomDataDir)
	if err := os.MkdirAll(dir, weaverShellDirPerm); err != nil {
		logger.Error("Cannot create the weaver's shell folder; its shell starts in LOOM_SANDBOX_DIR",
			zap.String("dir", dir), zap.Error(err))
		return builtin.NewShellExecuteTool(dir)
	}
	logger.Info("Auto-registered shell_execute tool for the weaver", zap.String("dir", dir))
	return builtin.NewPlacedShellExecuteTool(dir)
}
