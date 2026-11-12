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
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/teradata-labs/loom/pkg/agent"
	"github.com/teradata-labs/loom/pkg/observability"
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

// pushFile commits one file in a checkout and pushes it to a branch of origin.
func pushFile(t *testing.T, checkout, branch, name, content string) {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(checkout, name), []byte(content), 0o600), "write %s", name)
	git(t, checkout, "add", ".")
	git(t, checkout, "commit", "-q", "-m", "add "+name)
	git(t, checkout, "push", "-q", "origin", "HEAD:"+branch)
}

// TestAddRepo_ASecondUserWithTheSameRepoNameDoesNotGetTheFirstUsersClone: two
// remotes whose last path segment is the same are two repositories. The pool
// used to key a clone by that segment alone, so the second user was given a
// worktree cut from the first user's clone, with the first user's code in it.
func TestAddRepo_ASecondUserWithTheSameRepoNameDoesNotGetTheFirstUsersClone(t *testing.T) {
	_, store := openStores(t)
	m := newManager(t, store)
	ctx := context.Background()

	annURL, annCheckout := remoteAndCheckout(t, "loom")
	pushFile(t, annCheckout, "release", "ANN_PRIVATE.txt", "ann's private code\n")
	bobURL, bobCheckout := remoteAndCheckout(t, "loom")
	pushFile(t, bobCheckout, "release", "BOB.txt", "bob's code\n")
	require.NotEqual(t, annURL, bobURL, "the two remotes must differ")
	require.Equal(t, NameFromURL(annURL), NameFromURL(bobURL), "the two remotes must share their last segment")

	annWS, err := m.Create(ctx, "ann", "work", KindSoftwareDelivery)
	require.NoError(t, err, "ann's workspace")
	bobWS, err := m.Create(ctx, "bob", "work", KindSoftwareDelivery)
	require.NoError(t, err, "bob's workspace")

	_, err = m.AddRepo(ctx, "ann", annWS.ID, annURL, "develop")
	require.NoError(t, err, "ann registers her repository")
	bobRepo, err := m.AddRepo(ctx, "bob", bobWS.ID, bobURL, "release")
	require.NoError(t, err, "bob registers a different repository of the same name")

	assert.FileExists(t, filepath.Join(bobRepo.WorktreePath, "BOB.txt"), "bob's worktree does not hold bob's code")
	assert.NoFileExists(t, filepath.Join(bobRepo.WorktreePath, "ANN_PRIVATE.txt"), "bob's worktree holds ann's private code")
	origin := strings.TrimSpace(git(t, bobRepo.WorktreePath, "remote", "get-url", "origin"))
	assert.Equal(t, bobURL, origin, "bob's worktree is cut from a clone of another remote")

	// The same holds inside one owner: a second URL of the same name is a
	// second clone.
	annOther, err := m.Create(ctx, "ann", "other", KindSoftwareDelivery)
	require.NoError(t, err, "ann's second workspace")
	annSecond, err := m.AddRepo(ctx, "ann", annOther.ID, bobURL, "release")
	require.NoError(t, err, "ann registers the other repository of the same name")
	assert.FileExists(t, filepath.Join(annSecond.WorktreePath, "BOB.txt"), "the second URL was served from the first URL's clone")
	assert.NoFileExists(t, filepath.Join(annSecond.WorktreePath, "ANN_PRIVATE.txt"), "the second URL was served from the first URL's clone")
}

// TestEnsureClone_RefusesACloneOfAnotherRemote: the pool path is derived from
// the URL, so a clone found there with another origin was not put there by the
// pool. It is not used, by a new registration or by the open check.
func TestEnsureClone_RefusesACloneOfAnotherRemote(t *testing.T) {
	_, store := openStores(t)
	m := newManager(t, store)
	ctx := context.Background()

	wantURL, _ := remoteAndCheckout(t, "loom")
	otherURL, otherCheckout := remoteAndCheckout(t, "loom")
	pushFile(t, otherCheckout, "develop", "OTHER.txt", "code of another remote\n")

	// Something other than the pool puts a clone of another remote at the path
	// the pool will use for wantURL.
	planted := m.Pool.BareClonePath("ann", wantURL)
	require.NoError(t, os.MkdirAll(filepath.Dir(planted), 0o750), "make the owner's pool directory")
	git(t, filepath.Dir(planted), "clone", "-q", "--bare", otherURL, planted)

	cloned, err := m.Pool.EnsureClone(ctx, "ann", wantURL)
	require.ErrorIs(t, err, ErrCloneMismatch, "the planted clone was accepted")
	assert.False(t, cloned, "EnsureClone said it cloned")

	ws, err := m.Create(ctx, "ann", "work", KindSoftwareDelivery)
	require.NoError(t, err, "ann's workspace")
	_, err = m.AddRepo(ctx, "ann", ws.ID, wantURL, "develop")
	require.ErrorIs(t, err, ErrCloneMismatch, "a worktree was cut from the planted clone")
	assert.NoFileExists(t, filepath.Join(ws.RootPath, DirRepos, "loom", "OTHER.txt"), "the workspace holds code of another remote")
}

// TestSQLiteStore_KeepsToItsOwnTables: an embedding product can have tables
// named workspaces and workspace_repos of its own, in the same file. The store
// must work beside them and must not change them.
func TestSQLiteStore_KeepsToItsOwnTables(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "embedder.db")
	sessions, err := agent.NewSessionStoreWithConfig(agent.DBConfig{Path: path}, observability.NewNoOpTracer())
	require.NoError(t, err, "open the session store")
	t.Cleanup(func() { _ = sessions.Close() })
	db, err := agent.OpenDB(agent.DBConfig{Path: path})
	require.NoError(t, err, "open the database")
	t.Cleanup(func() { _ = db.Close() })

	for _, own := range []string{"workspaces", "workspace_repos"} {
		_, err = db.ExecContext(ctx, `CREATE TABLE `+own+` (tenant TEXT PRIMARY KEY)`)
		require.NoError(t, err, "create the embedder's %s", own)
		_, err = db.ExecContext(ctx, `INSERT INTO `+own+` (tenant) VALUES ('acme')`)
		require.NoError(t, err, "write a row to the embedder's %s", own)
	}

	store, err := NewSQLiteStore(ctx, db)
	require.NoError(t, err, "the store must open beside an embedder's tables")
	require.NoError(t, store.Create(ctx, &Workspace{ID: "w1", OwnerUserID: "ann", Name: "work", Kind: KindScratch, RootPath: "/w1"}),
		"create a workspace")
	require.NoError(t, store.AddRepo(ctx, "ann", &Repo{WorkspaceID: "w1", Name: "loom", URL: "https://example.com/o/loom.git", Ref: "main", WorktreePath: "/w1/repos/loom"}),
		"register a repo")
	got, err := store.Get(ctx, "ann", "w1")
	require.NoError(t, err, "read the workspace back")
	assert.Equal(t, "work", got.Name, "the workspace read back")

	for _, own := range []string{"workspaces", "workspace_repos"} {
		var rows int
		require.NoError(t, db.QueryRowContext(ctx, `SELECT count(*) FROM `+own).Scan(&rows), "read the embedder's %s", own)
		assert.Equal(t, 1, rows, "the store wrote to the embedder's %s", own)
	}
	for _, table := range []string{"loom_workspaces", "loom_workspace_repos"} {
		var n int
		require.NoError(t, db.QueryRowContext(ctx,
			`SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = ?`, table).Scan(&n), "look for %s", table)
		assert.Equal(t, 1, n, "the store's table %s is missing", table)
	}
}

// TestEnsurePersonal_AfterTheFirstWasDeleted: deleting a personal workspace is
// a status change, and the row stays. The next launch must still give the user
// a personal workspace: a new one, with a new directory.
func TestEnsurePersonal_AfterTheFirstWasDeleted(t *testing.T) {
	_, store := openStores(t)
	m := newManager(t, store)
	ctx := context.Background()

	first, err := m.EnsurePersonal(ctx, "ann")
	require.NoError(t, err, "the first personal workspace")
	require.NoError(t, store.SetStatus(ctx, "ann", first.ID, StatusDeleted), "delete it")

	second, err := m.EnsurePersonal(ctx, "ann")
	require.NoError(t, err, "a personal workspace after the first was deleted")
	assert.NotEqual(t, first.ID, second.ID, "the deleted workspace was returned")
	assert.NotEqual(t, first.RootPath, second.RootPath, "the new workspace took the directory of the deleted one")
	assert.DirExists(t, second.RootPath, "the new directory was not made")
	assert.True(t, second.IsPersonal, "the new workspace is not personal")
}

// TestEnsurePersonal_ConcurrentFirstLaunch: two requests of one user that
// arrive together both find no personal workspace and both create one. The
// store keeps one. Both callers must get that one, and the loser's directory
// must not stay behind.
func TestEnsurePersonal_ConcurrentFirstLaunch(t *testing.T) {
	_, store := openStores(t)
	m := newManager(t, store)
	ctx := context.Background()

	const callers = 8
	got := make([]*Workspace, callers)
	errs := make([]error, callers)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			got[i], errs[i] = m.EnsurePersonal(ctx, "ann")
		}(i)
	}
	close(start)
	wg.Wait()

	for i := range got {
		require.NoError(t, errs[i], "caller %d", i)
		assert.Equal(t, got[0].ID, got[i].ID, "caller %d got another personal workspace", i)
	}
	entries, err := os.ReadDir(filepath.Join(m.Root, OwnerDir("ann")))
	require.NoError(t, err, "read ann's directory")
	assert.Len(t, entries, 1, "a directory of a workspace that lost the race was left behind")
}
