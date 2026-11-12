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
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestCreate_DirectoryIsPerOwnerAndBuiltFromTheID: two users who pick the same
// workspace name, and each user's personal workspace (which always has the
// same name), must not share a directory. The directory is built from the
// workspace id under the owner's component, and never from the name.
func TestCreate_DirectoryIsPerOwnerAndBuiltFromTheID(t *testing.T) {
	_, store := openStores(t)
	m := newManager(t, store)
	ctx := context.Background()

	annNamed, err := m.Create(ctx, "ann", "tera", KindScratch)
	require.NoError(t, err, "ann creates a workspace")
	bobNamed, err := m.Create(ctx, "bob", "tera", KindScratch)
	require.NoError(t, err, "bob creates a workspace with the same name")
	annPersonal, err := m.EnsurePersonal(ctx, "ann")
	require.NoError(t, err, "ann's personal workspace")
	bobPersonal, err := m.EnsurePersonal(ctx, "bob")
	require.NoError(t, err, "bob's personal workspace")

	seen := map[string]string{}
	for label, ws := range map[string]*Workspace{
		"ann/tera": annNamed, "bob/tera": bobNamed, "ann/personal": annPersonal, "bob/personal": bobPersonal,
	} {
		if other, dup := seen[ws.RootPath]; dup {
			t.Errorf("%s and %s share the directory %s", label, other, ws.RootPath)
		}
		seen[ws.RootPath] = label
		assert.Equal(t, ws.ID, filepath.Base(ws.RootPath), "%s: the directory is not the workspace id", label)
		assert.Equal(t, filepath.Join(m.Root, OwnerDir(ws.OwnerUserID)), filepath.Dir(ws.RootPath),
			"%s: the directory is not under the owner's component", label)
		assert.DirExists(t, ws.RootPath, "%s: the directory was not created", label)
	}

	// What ann writes, bob's workspace of the same name does not hold.
	require.NoError(t, os.WriteFile(filepath.Join(annNamed.RootPath, DirScratch, "secret.txt"), []byte("ann's"), 0o600), "ann writes a file")
	assert.NoFileExists(t, filepath.Join(bobNamed.RootPath, DirScratch, "secret.txt"), "bob's workspace holds ann's file")
	require.NoError(t, os.WriteFile(filepath.Join(annPersonal.RootPath, DirScratch, "secret.txt"), []byte("ann's"), 0o600), "ann writes a file")
	assert.NoFileExists(t, filepath.Join(bobPersonal.RootPath, DirScratch, "secret.txt"), "bob's personal workspace holds ann's file")
}

// TestCreate_RefusesANameThatIsAPath: a name with a separator or ".." is
// refused before anything is written, on disk or in the store.
func TestCreate_RefusesANameThatIsAPath(t *testing.T) {
	tests := []struct {
		label string
		name  string
		// escaped is where the old Root/<name> layout put the directory.
		escaped func(root string) string
	}{
		{"climbs out of the root", "../../x", func(root string) string { return filepath.Join(root, "..", "..", "x") }},
		{"parent", "..", nil},
		{"current", ".", nil},
		{"nested", "a/b", func(root string) string { return filepath.Join(root, "a") }},
		{"backslash", `a\b`, nil},
		{"dots inside", "a..b", nil},
		{"absolute", "/abs", nil},
		{"control character", "a\x00b", nil},
		{"newline", "a\nb", nil},
	}
	for _, tc := range tests {
		t.Run(tc.label, func(t *testing.T) {
			_, store := openStores(t)
			m := newManager(t, store)
			ctx := context.Background()

			_, err := m.Create(ctx, "ann", tc.name, KindScratch)
			require.ErrorIs(t, err, ErrInvalidName, "the name %q was accepted", tc.name)

			if tc.escaped != nil {
				assert.NoDirExists(t, tc.escaped(m.Root), "a directory was created from the name")
			}
			list, err := store.List(ctx, "ann")
			require.NoError(t, err, "list ann's workspaces")
			assert.Empty(t, list, "a row was written for a refused name")
		})
	}
}

// TestCreate_ARefusedDuplicateLeavesNoDirectory: the directory of a workspace
// that the store refused is removed, so a refused create leaves nothing.
func TestCreate_ARefusedDuplicateLeavesNoDirectory(t *testing.T) {
	_, store := openStores(t)
	m := newManager(t, store)
	ctx := context.Background()

	_, err := m.Create(ctx, "ann", "tera", KindScratch)
	require.NoError(t, err, "first create")
	_, err = m.Create(ctx, "ann", "tera", KindScratch)
	require.ErrorIs(t, err, ErrExists, "a second workspace of the same name")

	entries, err := os.ReadDir(filepath.Join(m.Root, OwnerDir("ann")))
	require.NoError(t, err, "read ann's directory")
	assert.Len(t, entries, 1, "the refused create left a directory behind")
}

func TestOwnerDir(t *testing.T) {
	assert.Equal(t, OwnerDir("ann"), OwnerDir("ann"), "the same owner maps to the same component")
	assert.NotEqual(t, OwnerDir("ann"), OwnerDir("bob"), "two owners share a component")
	for _, owner := range []string{"", "../../etc", "auth0|123", "a/b", "ann@example.com", `a\b`} {
		assert.True(t, safeComponent(OwnerDir(owner)), "the component for %q is not one safe path component", owner)
	}
}
