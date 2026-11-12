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
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestLayout_TheMachineryDirectoryIsTheEmbeddersChoice: loom names no product.
// The directory that holds what the embedding product keeps about a workspace
// has a neutral default, and the embedder sets its own.
func TestLayout_TheMachineryDirectoryIsTheEmbeddersChoice(t *testing.T) {
	tests := []struct {
		name    string
		set     string
		want    string
		wantErr bool
	}{
		{"the default names no product", "", ".loom", false},
		{"the embedder's own name", ".tera", ".tera", false},
		{"a path is refused", "a/b", "", true},
		{"a traversal is refused", "..", "", true},
		{"a name the layout already uses is refused", DirRepos, "", true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, store := openStores(t)
			m := newManager(t, store)
			m.MachineryDir = tc.set
			ctx := context.Background()

			ws, err := m.Create(ctx, "ann", "work", KindScratch)
			if tc.wantErr {
				require.ErrorIs(t, err, ErrInvalidMachineryDir, "MachineryDir %q was accepted", tc.set)
				list, lerr := store.List(ctx, "ann")
				require.NoError(t, lerr, "list ann's workspaces")
				assert.Empty(t, list, "a workspace was created with a refused MachineryDir")
				return
			}
			require.NoError(t, err, "create")
			assert.DirExists(t, filepath.Join(ws.RootPath, tc.want), "the machinery directory")
			if tc.want != ".tera" {
				assert.NoDirExists(t, filepath.Join(ws.RootPath, ".tera"), "a product's directory name is built in")
			}
			layout, err := m.Layout()
			require.NoError(t, err, "the layout")
			assert.Equal(t, []string{tc.want, DirPack, DirUnits, DirRepos, DirArtifacts, DirScratch}, layout, "the layout")

			// The open check repairs the same directory it created.
			_, findings, err := m.Open(ctx, "ann", ws.ID, CheckOptions{Offline: true})
			require.NoError(t, err, "open")
			for _, f := range findings {
				assert.NotEqual(t, LevelRepaired, f.Level, "the open check does not agree with create on the layout: %+v", f)
			}
		})
	}
}

// TestAddRepo_ShorthandIsExpandedOnlyWithThePrefixTheEmbedderSets: "org/repo"
// is not a URL. Loom used to turn it into an ssh URL at one named host. Which
// host, and which protocol, is the embedder's choice; with no choice made, the
// input is refused.
func TestAddRepo_ShorthandIsExpandedOnlyWithThePrefixTheEmbedderSets(t *testing.T) {
	url, _ := remoteAndCheckout(t, "loom")
	// The remote is <base>/remotes/loom.git, so "remotes/loom" is its shorthand
	// under the prefix file://<base>/.
	prefix := strings.TrimSuffix(url, "remotes/loom.git")
	require.NotEqual(t, url, prefix, "the test remote is not where the test expects it")

	t.Run("no prefix: refused, and nothing is contacted", func(t *testing.T) {
		_, store := openStores(t)
		m := newManager(t, store)
		m.Pool.AllowLocal = false
		ctx := context.Background()
		ws, err := m.Create(ctx, "ann", "work", KindSoftwareDelivery)
		require.NoError(t, err, "ann's workspace")

		_, err = m.AddRepo(ctx, "ann", ws.ID, "remotes/loom", "develop")
		require.ErrorIs(t, err, ErrURLNotAllowed, "a shorthand was expanded with no prefix set")
		poolIsEmpty(t, m)
	})

	t.Run("with a prefix: expanded to it", func(t *testing.T) {
		_, store := openStores(t)
		m := newManager(t, store)
		m.ShorthandPrefix = prefix
		ctx := context.Background()
		ws, err := m.Create(ctx, "ann", "work", KindSoftwareDelivery)
		require.NoError(t, err, "ann's workspace")

		repo, err := m.AddRepo(ctx, "ann", ws.ID, "remotes/loom", "develop")
		require.NoError(t, err, "a shorthand with the prefix set")
		assert.Equal(t, url, repo.URL, "the shorthand expanded to the prefix")
		assert.FileExists(t, filepath.Join(repo.WorktreePath, "README.md"), "the worktree")
	})

	t.Run("a full URL is never rewritten", func(t *testing.T) {
		m := &Manager{ShorthandPrefix: "git@git.example.com:"}
		for _, full := range []string{"https://x/y.git", "git@host:org/repo.git", "ssh://git@host/org/repo"} {
			assert.Equal(t, full, m.sourceURL(full), "a full URL was rewritten")
		}
		assert.Equal(t, "git@git.example.com:org/repo.git", m.sourceURL(" org/repo "), "the shorthand under the prefix")
		assert.Equal(t, "ext::sh/x", m.sourceURL("ext::sh/x"), "something that is not two plain names was expanded")
		assert.Equal(t, "org/repo", (&Manager{}).sourceURL("org/repo"), "a shorthand was expanded with no prefix")
	})
}
