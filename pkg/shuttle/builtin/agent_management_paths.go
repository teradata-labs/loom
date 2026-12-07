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
	"runtime"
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

// configFileName is the file name of the config called name: <name>.yaml, or
// name itself when it already ends with .yaml or .yml. name must be one
// plain file name (checkConfigName), so the file name has no folder in it.
func configFileName(name string) (string, error) {
	if err := checkConfigName(name, filepath.IsLocal); err != nil {
		return "", err
	}
	if strings.HasSuffix(name, ".yaml") || strings.HasSuffix(name, ".yml") {
		return name, nil
	}
	return name + ".yaml", nil
}

// configPath is the file of the config called name in dir: dir/<name>.yaml,
// or dir/<name> when name already ends with .yaml or .yml. Every weaver file
// action builds its path here or in configWriteFile, so the file of a name
// from a remote caller is always one file in dir.
//
// name must be one plain file name (checkConfigName). configPath does not
// look at the file. read, delete, checkAgentExists and existsAgentFile use
// it: they write nothing through the file, and the registry loads an agent
// file that is a symbolic link, so these actions agree with the registry.
// delete removes a link, not the file the link leads to.
func configPath(dir, name string) (string, error) {
	file, err := configFileName(name)
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, file), nil
}

// configFile is the file a write action writes. configWriteFile makes it
// after the checks; writeAgentFile, writeWorkflowFile and writeSkillFile
// write through it.
type configFile struct {
	// dir is the folder: $LOOM_DATA_DIR/agents, workflows or skills. It
	// comes from the configuration, not from the caller.
	dir string
	// path is dir/<file name>, the path the results name.
	path string
	// rel is the file a write changes, relative to dir. It is the file
	// name, or, when the file is a symbolic link, what the link led to
	// when configWriteFile resolved it.
	rel string
}

// configWriteFile is configPath for an action that writes the file:
// writeAgentFile, writeWorkflowFile, writeSkillFile, and (through
// configWritePath) the check of apply_template before its first write. A
// write through a symbolic link changes the file the link leads to, so a
// file in dir that is a link must lead to a file inside dir after links are
// resolved. A link that cannot be resolved is refused, because a write
// through it would make its target. dir itself may be a link.
//
// This check gives the caller the reason for a refusal, and it runs before
// the folder is made, so a refused call writes nothing. It is not what
// keeps the write in dir: the file can change after the check. configFile's
// write does that.
func configWriteFile(dir, name string) (configFile, error) {
	file, err := configFileName(name)
	if err != nil {
		return configFile{}, err
	}
	out := configFile{dir: dir, path: filepath.Join(dir, file), rel: file}
	info, err := os.Lstat(out.path)
	if err != nil || info.Mode()&os.ModeSymlink == 0 {
		return out, nil
	}
	target, err := filepath.EvalSymlinks(out.path)
	if err != nil {
		return configFile{}, fmt.Errorf("name %q is a link that cannot be resolved: %w", name, errConfigName)
	}
	realDir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return configFile{}, fmt.Errorf("name %q: the folder cannot be resolved: %w", name, errConfigName)
	}
	if !pathWithin(target, realDir) {
		return configFile{}, fmt.Errorf("name %q is a link to a file outside its folder: %w", name, errConfigName)
	}
	// pathWithin took the same relative path, so this cannot fail.
	if out.rel, err = filepath.Rel(realDir, target); err != nil {
		return configFile{}, fmt.Errorf("name %q is a link to a file outside its folder: %w", name, errConfigName)
	}
	return out, nil
}

// configWritePath is the path of configWriteFile, for a caller that checks a
// name and writes nothing itself: apply_template, before its first write.
func configWritePath(dir, name string) (string, error) {
	file, err := configWriteFile(dir, name)
	if err != nil {
		return "", err
	}
	return file.path, nil
}

// rootOpensName reports whether an os.Root on goos opens the file rel.
//
// On Windows an os.Root refuses a name with ":" (os.Root cleans the name and
// then requires filepath.IsLocal, which refuses every ":" there). The name
// rule allows ":" because every workflow-template agent is named
// <template>:<role> (checkConfigName), so on Windows such a file cannot be
// written through an os.Root.
func rootOpensName(goos, rel string) bool {
	return goos != "windows" || !strings.Contains(rel, ":")
}

// write writes content to the file, with mode 0600 for a new file. It
// replaces the content in place, as os.WriteFile does.
func (f configFile) write(content []byte) error {
	return f.writeOn(runtime.GOOS, content)
}

// writeOn is write with the rule of the operating system goos. write calls
// it with runtime.GOOS; a test calls it with "windows" on another host.
//
// The write goes through an os.Root opened on dir, so a symbolic link at
// the path cannot take it outside dir, whatever link is there when the
// write happens. If a symbolic link is put there after configWriteFile,
// the root follows it only when it is a relative link that stays in dir.
// It refuses a link that leaves dir and every absolute link, and the write
// fails.
//
// Limit: a hard link is not a link the root or configWriteFile can see. A
// file in dir that is a hard link to a file elsewhere is that file under a
// second name, and the write changes it.
//
// The root is opened for one write and then closed. dir is not from the
// caller, and the caller of write has made it. dir itself may be a link, so
// opening the root follows the links in the path of dir: the write is kept
// in the folder that path leads to when the root is opened.
//
// Limit: on Windows a file with ":" in its name is written with
// os.WriteFile on path, with no os.Root (rootOpensName). For that file the
// check of configWriteFile is the only containment, as it was before.
func (f configFile) writeOn(goos string, content []byte) (err error) {
	if !rootOpensName(goos, f.rel) {
		return os.WriteFile(f.path, content, 0o600)
	}
	root, err := os.OpenRoot(f.dir)
	if err != nil {
		return err
	}
	defer func() {
		if cerr := root.Close(); err == nil {
			err = cerr
		}
	}()
	return root.WriteFile(f.rel, content, 0o600)
}

// invalidConfigName is the INVALID_PARAMS result of a name configPath,
// configWriteFile or configWritePath refused. Nothing is read, written or deleted.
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
