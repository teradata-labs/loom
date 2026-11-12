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

package workspace

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"unicode"
)

// ErrInvalidName is returned for a workspace name that could be read as a
// path: one with a path separator, with "..", or with a control character. The
// name is a label. It is never used to build a path, and it is refused all the
// same so that no other reader of the row can be misled by it.
var ErrInvalidName = errors.New("workspace: invalid name")

// maxNameBytes bounds a workspace name.
const maxNameBytes = 255

// validateName checks a workspace name given by a user. Manager.Create calls
// it before anything is written.
func validateName(name string) error {
	switch {
	case name == "":
		return fmt.Errorf("%w: name is required", ErrInvalidName)
	case len(name) > maxNameBytes:
		return fmt.Errorf("%w: longer than %d bytes", ErrInvalidName, maxNameBytes)
	case name == "." || strings.Contains(name, ".."):
		return fmt.Errorf("%w: %q contains a path traversal", ErrInvalidName, name)
	case strings.ContainsAny(name, `/\`):
		return fmt.Errorf("%w: %q contains a path separator", ErrInvalidName, name)
	}
	for _, r := range name {
		if unicode.IsControl(r) {
			return fmt.Errorf("%w: control character", ErrInvalidName)
		}
	}
	return nil
}

// OwnerDir is the directory component that holds everything of one owner: the
// owner's workspace directories under Manager.Root and the owner's clones under
// Pool.Root. It is a hash of the owner id, because an owner id comes from an
// identity provider and can hold any character, a path separator included. The
// same owner always maps to the same component and two owners never share one.
func OwnerDir(owner string) string {
	sum := sha256.Sum256([]byte(owner))
	return "u-" + hex.EncodeToString(sum[:16])
}

// safeComponent reports whether s can be one path component: letters, digits,
// '.', '_' and '-', starting with a letter or digit, with no "..". Workspace
// ids and clone names are checked with it before they are joined to a root.
func safeComponent(s string) bool {
	if s == "" || len(s) > 128 || strings.Contains(s, "..") {
		return false
	}
	for i, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case i > 0 && (r == '.' || r == '_' || r == '-'):
		default:
			return false
		}
	}
	return true
}

// within reports whether path is root or lies under it. Both are cleaned
// first; neither is resolved through symlinks.
func within(root, path string) bool {
	rel, err := filepath.Rel(filepath.Clean(root), filepath.Clean(path))
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}
