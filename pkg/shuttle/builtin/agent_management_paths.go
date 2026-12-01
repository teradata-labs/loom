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

package builtin

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/teradata-labs/loom/pkg/shuttle"
)

// errConfigName is the refusal of a config name that is not one plain file
// name in its folder.
var errConfigName = errors.New("the name must be one plain file name, with no folder in it")

// configPath is the file of the config called name in dir: dir/<name>.yaml,
// or dir/<name> when name already ends with .yaml or .yml. Every weaver file
// action builds its path here (read, delete, and the writes of create,
// update, apply_preset and apply_template for agents, workflows and skills),
// so a name from a remote caller cannot reach a file outside dir.
//
// name must be one plain local path element: not empty, not "." or "..",
// not absolute, and with no "/" or "\" (filepath.IsLocal plus no separator).
// A file in dir that is a symbolic link must lead to a file inside dir after
// links are resolved; a link that cannot be resolved is refused, because a
// write through it would make its target. dir itself may be a link.
func configPath(dir, name string) (string, error) {
	switch {
	case name == "" || name == "." || name == "..":
		return "", fmt.Errorf("name %q: %w", name, errConfigName)
	case strings.ContainsAny(name, `/\`) || strings.ContainsRune(name, 0):
		return "", fmt.Errorf("name %q has a path separator: %w", name, errConfigName)
	case filepath.IsAbs(name) || !filepath.IsLocal(name):
		return "", fmt.Errorf("name %q is not a local file name: %w", name, errConfigName)
	}
	filename := name
	if !strings.HasSuffix(filename, ".yaml") && !strings.HasSuffix(filename, ".yml") {
		filename += ".yaml"
	}
	path := filepath.Join(dir, filename)
	info, err := os.Lstat(path)
	if err != nil || info.Mode()&os.ModeSymlink == 0 {
		return path, nil
	}
	target, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", fmt.Errorf("name %q is a link that cannot be resolved: %w", name, errConfigName)
	}
	realDir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return "", fmt.Errorf("name %q: the folder cannot be resolved: %w", name, errConfigName)
	}
	if rel, err := filepath.Rel(realDir, target); err != nil || !filepath.IsLocal(rel) {
		return "", fmt.Errorf("name %q is a link to a file outside its folder: %w", name, errConfigName)
	}
	return path, nil
}

// invalidConfigName is the INVALID_PARAMS result of a name configPath
// refused. Nothing is read, written or deleted.
func invalidConfigName(err error, start time.Time) *shuttle.Result {
	return &shuttle.Result{
		Success: false,
		Error: &shuttle.Error{
			Code:    "INVALID_PARAMS",
			Message: err.Error(),
		},
		ExecutionTimeMs: time.Since(start).Milliseconds(),
	}
}
