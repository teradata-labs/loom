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

// checkConfigName reports whether name is one plain file name. configPath
// calls it with filepath.IsLocal; a test calls it with a stand-in for the
// rule of another operating system.
//
// The name as a whole must not be empty, "." or "..", and must have no "/",
// "\" or NUL in it. Each part between ":" must be a local path element by
// isLocal, and not "." or "..". An empty part is not local, so ":a", "a:"
// and "a::b" are refused. On Windows isLocal also refuses a reserved device
// name, such as CON or NUL, so such a name is refused in any part.
//
// There is no separate check for an absolute name. An absolute path has a
// separator on Unix ("/") and on Windows ("\" or "/", at the start or after
// the volume), so the separator check refuses it. A filepath.IsAbs case
// after the separator case cannot fire on either OS.
//
// A ":" is allowed, as it was before this check. Every workflow-template
// agent is named <template>:<role> (pkg/templates/workflows.go), and
// filepath.IsLocal refuses a whole name with ":" on Windows. On NTFS a ":" in
// a file name addresses a named data stream of the file before the ":". That
// was so before this check, and this check does not change it.
func checkConfigName(name string, isLocal func(string) bool) error {
	switch {
	case name == "" || name == "." || name == "..":
		return fmt.Errorf("name %q: %w", name, errConfigName)
	case strings.ContainsAny(name, `/\`):
		return fmt.Errorf("name %q has a path separator: %w", name, errConfigName)
	case strings.ContainsRune(name, 0):
		return fmt.Errorf("name %q has a NUL character: %w", name, errConfigName)
	}
	for part := range strings.SplitSeq(name, ":") {
		if part == "." || part == ".." || !isLocal(part) {
			return fmt.Errorf("name %q is not a local file name: %w", name, errConfigName)
		}
	}
	return nil
}

// checkHostConfigName is checkConfigName with this host's rule for a local
// path element. The update actions use it for the name inside a config,
// which names no file but is the name the registry loads the config under.
func checkHostConfigName(name string) error {
	return checkConfigName(name, filepath.IsLocal)
}

// configPath is the file of the config called name in dir: dir/<name>.yaml,
// or dir/<name> when name already ends with .yaml or .yml. Every weaver file
// action builds its path here or in configWritePath, so the file of a name
// from a remote caller is always one file in dir.
//
// name must be one plain file name (checkConfigName). configPath does not
// look at the file. read, delete, checkAgentExists and existsAgentFile use
// it: they write nothing through the file, and the registry loads an agent
// file that is a symbolic link, so these actions agree with the registry.
// delete removes a link, not the file the link leads to.
func configPath(dir, name string) (string, error) {
	if err := checkConfigName(name, filepath.IsLocal); err != nil {
		return "", err
	}
	filename := name
	if !strings.HasSuffix(filename, ".yaml") && !strings.HasSuffix(filename, ".yml") {
		filename += ".yaml"
	}
	return filepath.Join(dir, filename), nil
}

// configWritePath is configPath for an action that writes the file:
// writeAgentFile, writeWorkflowFile, writeSkillFile, and the check of
// apply_template before its first write. A write through a symbolic link
// changes the file the link leads to, so a file in dir that is a link must
// lead to a file inside dir after links are resolved. A link that cannot be
// resolved is refused, because a write through it would make its target.
// dir itself may be a link.
func configWritePath(dir, name string) (string, error) {
	path, err := configPath(dir, name)
	if err != nil {
		return "", err
	}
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
	if !pathWithin(target, realDir) {
		return "", fmt.Errorf("name %q is a link to a file outside its folder: %w", name, errConfigName)
	}
	return path, nil
}

// invalidConfigName is the INVALID_PARAMS result of a name configPath or
// configWritePath refused. Nothing is read, written or deleted.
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
