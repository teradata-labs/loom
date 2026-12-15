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
package orchestration

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

// TestMain gives the package's tests a LOOM_DATA_DIR of their own. A
// machine's dir is held to LOOM_DATA_DIR by default (PatternPolicy), and a
// relative dir is placed under it, so a test run would otherwise make folders
// in the person's own ~/.loom.
func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "loom-orchestration-test-")
	if err != nil {
		fmt.Fprintln(os.Stderr, "make the test LOOM_DATA_DIR:", err)
		os.Exit(1)
	}
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil {
		fmt.Fprintln(os.Stderr, "resolve the test LOOM_DATA_DIR:", err)
		os.Exit(1)
	}
	testLoomDataDir = resolved
	if err := os.Setenv("LOOM_DATA_DIR", resolved); err != nil {
		fmt.Fprintln(os.Stderr, "set LOOM_DATA_DIR:", err)
		os.Exit(1)
	}
	code := m.Run()
	_ = os.RemoveAll(resolved)
	os.Exit(code)
}

// testLoomDataDir is the package tests' LOOM_DATA_DIR, with symlinks resolved.
var testLoomDataDir string
