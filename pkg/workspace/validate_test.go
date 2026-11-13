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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// poolIsEmpty reports that nothing was cloned for anybody.
func poolIsEmpty(t *testing.T, m *Manager) {
	t.Helper()
	var found []string
	_ = filepath.WalkDir(m.Pool.Root, func(path string, d os.DirEntry, err error) error {
		if err == nil && path != m.Pool.Root && strings.HasSuffix(path, ".git") {
			found = append(found, path)
		}
		return nil
	})
	assert.Empty(t, found, "a clone was made")
}

// TestAddRepo_RefusesARefThatGitWouldReadAsAnOption: the ref goes on a git
// command line. "--detach" used to be accepted, and git took it as the option:
// the worktree was cut detached at HEAD and a repo was registered on a branch
// that does not exist.
func TestAddRepo_RefusesARefThatGitWouldReadAsAnOption(t *testing.T) {
	for _, ref := range []string{"--detach", "-B", "--orphan=x", "a..b", "a b", "a:b", "refs/heads/x.lock", "@{u}", "x^", "x~1", "/x", "x/", "x//y", ".hidden", "x.", "a*b", `a\b`, "HEAD", "@"} {
		t.Run(ref, func(t *testing.T) {
			_, store := openStores(t)
			m := newManager(t, store)
			ctx := context.Background()
			url, _ := remoteAndCheckout(t, "loom")
			ws, err := m.Create(ctx, "ann", "work", KindSoftwareDelivery)
			require.NoError(t, err, "ann's workspace")

			_, err = m.AddRepo(ctx, "ann", ws.ID, url, ref)
			require.ErrorIs(t, err, ErrInvalidRef, "the ref %q was accepted", ref)

			assert.NoDirExists(t, filepath.Join(ws.RootPath, DirRepos, "loom"), "a worktree was cut for a refused ref")
			repos, err := store.Repos(ctx, "ann", ws.ID)
			require.NoError(t, err, "list ann's repos")
			assert.Empty(t, repos, "a repo was registered with a refused ref")
		})
	}
}

// TestAddRepo_RefusesAURLOutsideTheAllowList: with local URLs off, which is the
// default, only https and ssh remotes are cloned. A file URL or a path reads
// any repository the server process can read; a transport helper runs a
// command; a leading dash is an option.
func TestAddRepo_RefusesAURLOutsideTheAllowList(t *testing.T) {
	fileURL, checkout := remoteAndCheckout(t, "loom")
	marker := filepath.Join(t.TempDir(), "ran")
	tests := []struct {
		label string
		input string
	}{
		{"file url", fileURL},
		{"local checkout path", checkout},
		{"bare local path", strings.TrimPrefix(fileURL, "file://")},
		{"plain http", "http://example.com/org/loom.git"},
		{"git protocol", "git://example.com/org/loom.git"},
		{"transport helper", "ext::sh -c touch% " + marker},
		{"fd helper", "fd::17/loom"},
		{"option as url", "--upload-pack=touch " + marker},
		{"scp form with an option host", "-oProxyCommand=touch " + marker + ":x"},
		{"ssh url with an option host", "ssh://-oProxyCommand=touch " + marker + "/x"},
		{"newline", "https://example.com/org/loom.git\n--upload-pack=x"},
		{"empty", "   "},
	}
	for _, tc := range tests {
		t.Run(tc.label, func(t *testing.T) {
			_, store := openStores(t)
			m := newManager(t, store)
			m.Pool.AllowLocal = false
			ctx := context.Background()
			ws, err := m.Create(ctx, "ann", "work", KindSoftwareDelivery)
			require.NoError(t, err, "ann's workspace")

			_, err = m.AddRepo(ctx, "ann", ws.ID, tc.input, "develop")
			require.ErrorIs(t, err, ErrURLNotAllowed, "the input %q was accepted", tc.input)

			poolIsEmpty(t, m)
			assert.NoFileExists(t, marker, "a command ran")
			repos, err := store.Repos(ctx, "ann", ws.ID)
			require.NoError(t, err, "list ann's repos")
			assert.Empty(t, repos, "a repo was registered from a refused URL")
		})
	}
}

// TestEnsureClone_ChecksTheURLItself: the pool is exported, so it does not
// rely on the manager to have checked the URL.
func TestEnsureClone_ChecksTheURLItself(t *testing.T) {
	fileURL, _ := remoteAndCheckout(t, "loom")
	pool := NewPool(filepath.Join(t.TempDir(), "pool"), Git{})

	_, err := pool.EnsureClone(context.Background(), "ann", fileURL)
	require.ErrorIs(t, err, ErrURLNotAllowed, "the pool cloned a file URL with local URLs off")

	pool.AllowLocal = true
	cloned, err := pool.EnsureClone(context.Background(), "ann", fileURL)
	require.NoError(t, err, "the pool clones a file URL with local URLs on")
	assert.True(t, cloned, "the clone was made")
}

// TestPool_ChecksTheRefItself: a ref read from a stored row reaches the pool
// without passing through AddRepo.
func TestPool_ChecksTheRefItself(t *testing.T) {
	fileURL, _ := remoteAndCheckout(t, "loom")
	pool := NewPool(filepath.Join(t.TempDir(), "pool"), Git{})
	pool.AllowLocal = true
	ctx := context.Background()
	_, err := pool.EnsureClone(ctx, "ann", fileURL)
	require.NoError(t, err, "clone")

	wt := filepath.Join(t.TempDir(), "wt")
	assert.ErrorIs(t, pool.AddWorktree(ctx, "ann", fileURL, wt, "--detach"), ErrInvalidRef, "AddWorktree took an option as a ref")
	assert.NoDirExists(t, wt, "a worktree was cut")
	_, err = pool.RefExistsRemote(ctx, "ann", fileURL, "--upload-pack=x")
	assert.ErrorIs(t, err, ErrInvalidRef, "RefExistsRemote took an option as a ref")
}

func TestValidateRef(t *testing.T) {
	for _, ref := range []string{"main", "develop", "loop/UNIT-1", "feature/a.b", "v1.2.3", "user@host", "a-b_c", "release/2026.11"} {
		assert.NoError(t, validateRef(ref), "the branch name %q was refused", ref)
	}
	for _, ref := range []string{"", "-x", "--detach", "a..b", "a b", "a\tb", "a:b", "a?b", "a*b", "a[b", "a^b", "a~b", `a\b`,
		"/a", "a/", "a//b", ".a", "a/.b", "a.lock", "a.lock/b", "a.", "a@{b", "@", "HEAD", "a\x7fb", "a\x00b", strings.Repeat("a", 300)} {
		assert.ErrorIs(t, validateRef(ref), ErrInvalidRef, "the ref %q was accepted", ref)
	}
}

func TestValidateURL(t *testing.T) {
	tests := []struct {
		url        string
		allowLocal bool
		ok         bool
	}{
		{"https://github.com/org/loom.git", false, true},
		{"HTTPS://github.com/org/loom", false, true},
		{"https://token@github.com/org/loom.git", false, true},
		{"ssh://git@github.com/org/loom.git", false, true},
		{"ssh://git@github.com:2222/org/loom.git", false, true},
		{"git@github.com:org/loom.git", false, true},
		{"deploy@git.example.com:~/loom.git", false, true},
		{"file:///srv/git/loom.git", true, true},
		{"/srv/git/loom.git", true, true},
		{"file:///srv/git/loom.git", false, false},
		{"/srv/git/loom.git", false, false},
		{"relative/loom", false, false},
		{"http://github.com/org/loom.git", false, false},
		{"http://github.com/org/loom.git", true, false},
		{"git://github.com/org/loom.git", false, false},
		{"ftp://example.com/loom.git", true, false},
		{"ext::sh -c id", false, false},
		{"ext::sh -c id", true, false},
		{"fd::3", true, false},
		{"-oProxyCommand=id:x", true, false},
		{"--upload-pack=id", true, false},
		{"git@-oProxyCommand=id:x", false, false},
		{"ssh://-oProxyCommand=id/x", false, false},
		{"git@github.com:-x", false, false},
		{"https:///no-host", false, false},
		{"https://github.com/org/loom.git\n-x", false, false},
		{"", true, false},
	}
	for _, tc := range tests {
		err := validateURL(tc.url, tc.allowLocal)
		if tc.ok {
			assert.NoError(t, err, "the URL %q (local %v) was refused", tc.url, tc.allowLocal)
		} else {
			assert.ErrorIs(t, err, ErrURLNotAllowed, "the URL %q (local %v) was accepted", tc.url, tc.allowLocal)
		}
	}
}

// FuzzValidateRef: whatever validateRef accepts must be safe on a git command
// line and safe as a path under refs/heads.
func FuzzValidateRef(f *testing.F) {
	for _, seed := range []string{"main", "--detach", "a..b", "loop/UNIT-1", "a.lock", "@{u}", "x\x00y", ""} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, ref string) {
		if validateRef(ref) != nil {
			return
		}
		if ref == "" || strings.HasPrefix(ref, "-") || strings.Contains(ref, "..") ||
			strings.HasPrefix(ref, "/") || strings.ContainsAny(ref, " \t\n\r\x00~^:?*[\\") {
			t.Fatalf("validateRef accepted %q", ref)
		}
	})
}

// FuzzValidateURL: whatever validateURL accepts with local URLs off is an https
// or ssh remote, and never something git reads as an option or a helper.
func FuzzValidateURL(f *testing.F) {
	for _, seed := range []string{"https://h/x", "git@h:x", "ext::sh", "-o", "file:///x", "ssh://-o/x", "h:x", ""} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, url string) {
		if validateURL(url, false) != nil {
			return
		}
		lower := strings.ToLower(url)
		isRemote := strings.HasPrefix(lower, "https://") || strings.HasPrefix(lower, "ssh://") ||
			(strings.Contains(url, "@") && strings.Contains(url, ":"))
		if !isRemote || strings.HasPrefix(url, "-") || strings.ContainsAny(url, " \t\n\r\x00") {
			t.Fatalf("validateURL accepted %q", url)
		}
	})
}
