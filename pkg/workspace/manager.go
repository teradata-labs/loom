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
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/google/uuid"
)

// PersonalName is the personal workspace's name. One per owner, created on
// first launch, kind scratch: the place unnamed work lives.
const PersonalName = "default"

// ErrPersonalNoRepos: the personal workspace references repos by path and never
// adopts them. Adoption is what naming a workspace does.
var ErrPersonalNoRepos = errors.New("workspace: the personal workspace does not adopt repos — create a named workspace")

// Manager composes the store, the directory layout and git into the operations
// an embedding product calls. It owns no state of its own. The product sets
// where workspaces and clones live (New), what the machinery directory is
// called (MachineryDir), how a shorthand becomes a URL (ShorthandPrefix) and
// whether local sources are allowed (Pool.AllowLocal). Loom has no default
// location and names no product or host.
type Manager struct {
	Store Store

	// Root is where workspace directories are created:
	// Root/<OwnerDir(owner)>/<workspace id>. The name a user gives a workspace
	// is a label on the row and is never part of the path.
	Root string

	// Pool holds loom's own clones, one per owner and remote.
	Pool *Pool

	// MachineryDir is the name of the directory, inside every workspace, that
	// holds what the embedding product keeps about the workspace. Empty means
	// DefaultMachineryDir. It is one directory name: no separator, no "..",
	// and not a name the layout already uses (ErrInvalidMachineryDir).
	MachineryDir string

	// ShorthandPrefix, when set, is what AddRepo puts before an input of the
	// form "org/repo" to make a URL: ShorthandPrefix + "org/repo" + ".git".
	// For example "git@github.com:" or "https://git.example.com/". Empty
	// means no expansion: "org/repo" is then not a URL and is refused. Loom
	// names no host of its own.
	ShorthandPrefix string

	git Git
	ids func() string
}

// ErrInvalidMachineryDir is returned when Manager.MachineryDir is not one
// usable directory name.
var ErrInvalidMachineryDir = errors.New("workspace: MachineryDir must be one directory name the layout does not already use")

// Layout is every directory a workspace root contains, in creation order: the
// machinery directory, then the five fixed ones. Create makes them and the
// open check repairs them. It fails when MachineryDir is not usable.
func (m *Manager) Layout() ([]string, error) {
	machinery := m.MachineryDir
	if machinery == "" {
		machinery = DefaultMachineryDir
	}
	fixed := []string{DirPack, DirUnits, DirRepos, DirArtifacts, DirScratch}
	if machinery == "." || strings.Contains(machinery, "..") || strings.ContainsAny(machinery, `/\`) {
		return nil, fmt.Errorf("%w: %q", ErrInvalidMachineryDir, machinery)
	}
	for _, r := range machinery {
		if r < 0x20 || r == 0x7f {
			return nil, fmt.Errorf("%w: control character", ErrInvalidMachineryDir)
		}
	}
	for _, d := range fixed {
		if machinery == d {
			return nil, fmt.Errorf("%w: %q", ErrInvalidMachineryDir, machinery)
		}
	}
	return append([]string{machinery}, fixed...), nil
}

// sourceURL turns what a user typed into the URL AddRepo works with. A full
// URL passes through, trimmed. An input of two plain names, "org/repo", is a
// shorthand: it is expanded only when the embedder set ShorthandPrefix, and
// is otherwise left as it is, for validateURL to refuse.
func (m *Manager) sourceURL(input string) string {
	s := strings.TrimSpace(input)
	if m.ShorthandPrefix == "" {
		return s
	}
	if parts := strings.Split(s, "/"); len(parts) == 2 && safeComponent(parts[0]) && safeComponent(parts[1]) {
		return m.ShorthandPrefix + parts[0] + "/" + parts[1] + ".git"
	}
	return s
}

// New builds a manager. root is where workspace directories are made and
// poolRoot is where clones are kept. The embedder chooses both; they must not
// be inside one another.
func New(store Store, root, poolRoot string) *Manager {
	g := Git{}
	return &Manager{
		Store: store,
		Root:  root,
		Pool:  NewPool(poolRoot, g),
		git:   g,
		ids:   uuid.NewString,
	}
}

// Create makes a workspace: the row and the six directories. Working
// immediately, empty pack — onboarding fills it later, if the work earns it.
func (m *Manager) Create(ctx context.Context, owner, name string, kind Kind) (*Workspace, error) {
	name = strings.TrimSpace(name)
	if err := validateName(name); err != nil {
		return nil, err
	}
	if !kind.Valid() {
		return nil, fmt.Errorf("%w: %q", ErrInvalidKind, kind)
	}
	return m.create(ctx, &Workspace{
		OwnerUserID: owner,
		Name:        name,
		Kind:        kind,
		Status:      StatusActive,
		Config:      map[string]any{},
	})
}

// create gives ws its id and its directory, lays the directory out and writes
// the row. Create and EnsurePersonal both end here, so there is one place that
// decides where a workspace lives.
//
// The directory is made new: a directory that already exists at the path is an
// error, never adopted. If the store then refuses the row (a duplicate name),
// the directory this call made is removed again.
func (m *Manager) create(ctx context.Context, ws *Workspace) (*Workspace, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if _, err := m.Layout(); err != nil {
		return nil, err
	}
	ws.ID = m.ids()
	root, err := m.rootFor(ws.OwnerUserID, ws.ID)
	if err != nil {
		return nil, err
	}
	ws.RootPath = root
	if err := os.MkdirAll(filepath.Dir(root), 0o750); err != nil {
		return nil, fmt.Errorf("workspace layout: %w", err)
	}
	if err := os.Mkdir(root, 0o750); err != nil {
		return nil, fmt.Errorf("workspace layout: %w", err)
	}
	if err := m.layout(root); err != nil {
		_ = os.RemoveAll(root)
		return nil, err
	}
	if err := m.Store.Create(ctx, ws); err != nil {
		_ = os.RemoveAll(root)
		return nil, err
	}
	return ws, nil
}

// rootFor is the directory of one workspace: the workspace id under the
// owner's component under Root. The id comes from this manager and is checked
// all the same, so that nothing but one safe component is ever joined on.
func (m *Manager) rootFor(owner, id string) (string, error) {
	if !safeComponent(id) {
		return "", fmt.Errorf("workspace: id %q cannot be a directory name", id)
	}
	root := filepath.Join(m.Root, OwnerDir(owner), id)
	if !within(m.Root, root) {
		return "", fmt.Errorf("workspace: directory for %q is outside the root", id)
	}
	return root, nil
}

// EnsurePersonal returns the owner's personal workspace, creating it on first
// launch. Sessions from before workspaces existed are adopted into it, so
// nothing is left unbound. It is safe to call from requests that arrive
// together: the store keeps one personal workspace and every caller gets it.
// After a personal workspace was deleted, the next call creates a new one.
func (m *Manager) EnsurePersonal(ctx context.Context, owner string) (*Workspace, error) {
	ws, err := m.Store.Personal(ctx, owner)
	if err == nil {
		return ws, nil
	}
	if !errors.Is(err, ErrNotFound) {
		return nil, err
	}
	ws, err = m.create(ctx, &Workspace{
		OwnerUserID: owner,
		Name:        PersonalName,
		Kind:        KindScratch,
		IsPersonal:  true,
		Status:      StatusActive,
		Config:      map[string]any{},
	})
	if errors.Is(err, ErrExists) {
		// Another request of the same owner created it between the read
		// above and this write. That one is the personal workspace; this
		// call's directory was removed by create.
		return m.Store.Personal(ctx, owner)
	}
	if err != nil {
		return nil, err
	}
	if _, err := m.Store.AdoptUnboundSessions(ctx, owner, ws.ID); err != nil {
		return nil, err
	}
	return ws, nil
}

// AddRepo registers a repo from what the user gave — a path or a URL — and cuts
// its worktree. Everything else is derived: a path yields its origin URL and
// current branch and is then forgotten; a URL yields its name and, if no ref is
// given, the remote's default branch.
//
// The URL must be an https or ssh remote (ErrURLNotAllowed). A path, and a
// file URL, are accepted only when Pool.AllowLocal is set. The ref must be a
// valid branch name (ErrInvalidRef). Both are checked before anything is
// cloned or written.
func (m *Manager) AddRepo(ctx context.Context, owner, workspaceID, input, ref string) (*Repo, error) {
	ws, err := m.Store.Get(ctx, owner, workspaceID)
	if err != nil {
		return nil, err
	}
	if ws.IsPersonal {
		return nil, ErrPersonalNoRepos
	}
	if ws.Status != StatusActive {
		return nil, ErrArchived
	}

	// The ref a user gave is checked before anything else is done with it.
	if ref != "" {
		if err := validateRef(ref); err != nil {
			return nil, err
		}
	}

	// A local checkout is read only where local sources are allowed: reading
	// one runs git inside a directory the caller chose.
	var url string
	if abs, e := filepath.Abs(input); m.Pool.AllowLocal && e == nil && m.git.IsRepo(ctx, abs) {
		url, err = m.git.RemoteURL(ctx, abs)
		if err != nil {
			return nil, err
		}
		if ref == "" {
			if ref, err = m.git.CurrentBranch(ctx, abs); err != nil {
				return nil, err
			}
		}
	} else {
		url = m.sourceURL(input)
	}
	// The URL may have come from a checkout's config, so it is checked here
	// whichever way it was learned. The same holds for the ref below.
	if err := validateURL(url, m.Pool.AllowLocal); err != nil {
		return nil, err
	}
	if ref != "" {
		if err := validateRef(ref); err != nil {
			return nil, err
		}
	}
	name := NameFromURL(url)
	if !safeComponent(name) {
		return nil, fmt.Errorf("workspace: cannot derive a repo name from %q", input)
	}

	existing, err := m.Store.Repos(ctx, ws.OwnerUserID, ws.ID)
	if err != nil {
		return nil, err
	}
	for _, r := range existing {
		if r.Name == name {
			return nil, fmt.Errorf("%w: repo %s", ErrExists, name)
		}
	}

	if _, err := m.Pool.EnsureClone(ctx, ws.OwnerUserID, url); err != nil {
		return nil, err
	}
	if ref == "" {
		if ref, err = m.Pool.DefaultBranch(ctx, ws.OwnerUserID, url); err != nil {
			return nil, fmt.Errorf("workspace: no ref given and no default branch found for %s", name)
		}
		if err := validateRef(ref); err != nil {
			return nil, err
		}
	}

	repo := &Repo{
		WorkspaceID:  ws.ID,
		Name:         name,
		URL:          url,
		Ref:          ref,
		WorktreePath: filepath.Join(ws.RootPath, DirRepos, name),
	}
	if err := m.Pool.AddWorktree(ctx, ws.OwnerUserID, url, repo.WorktreePath, ref); err != nil {
		return nil, err
	}
	if err := m.Store.AddRepo(ctx, ws.OwnerUserID, repo); err != nil {
		_ = m.Pool.RemoveWorktree(ctx, ws.OwnerUserID, url, repo.WorktreePath)
		return nil, err
	}
	return repo, nil
}

// RemoveRepo forgets a repo and removes its worktree. A dirty worktree refuses:
// uncommitted work is never deleted here.
func (m *Manager) RemoveRepo(ctx context.Context, owner, workspaceID, name string) error {
	repos, err := m.Store.Repos(ctx, owner, workspaceID)
	if err != nil {
		return err
	}
	for _, r := range repos {
		if r.Name != name {
			continue
		}
		if st := m.git.Worktree(ctx, r.WorktreePath); st.Exists && st.Attached {
			if err := m.Pool.RemoveWorktree(ctx, owner, r.URL, r.WorktreePath); err != nil {
				return fmt.Errorf("workspace: %s has uncommitted changes or could not be removed: %w", name, err)
			}
		}
		return m.Store.RemoveRepo(ctx, owner, workspaceID, name)
	}
	return ErrNotFound
}

// Archive hides a workspace and refuses new sessions. The directory stays.
func (m *Manager) Archive(ctx context.Context, owner, workspaceID string) error {
	return m.Store.SetStatus(ctx, owner, workspaceID, StatusArchived)
}

// Open is what a session does before it binds: fetch the row and run the check.
func (m *Manager) Open(ctx context.Context, owner, workspaceID string, opts CheckOptions) (*Workspace, []Finding, error) {
	ws, err := m.Store.Get(ctx, owner, workspaceID)
	if err != nil {
		return nil, nil, err
	}
	if ws.Status != StatusActive {
		return ws, nil, ErrArchived
	}
	findings, err := m.Check(ctx, ws, opts)
	return ws, findings, err
}

// Bind sets a session's workspace, once.
func (m *Manager) Bind(ctx context.Context, owner, sessionID, workspaceID string) error {
	ws, err := m.Store.Get(ctx, owner, workspaceID)
	if err != nil {
		return err
	}
	if ws.Status != StatusActive {
		return ErrArchived
	}
	return m.Store.BindSession(ctx, owner, sessionID, workspaceID)
}

func (m *Manager) layout(root string) error {
	dirs, err := m.Layout()
	if err != nil {
		return err
	}
	for _, d := range dirs {
		if err := os.MkdirAll(filepath.Join(root, d), 0o750); err != nil {
			return fmt.Errorf("workspace layout %s: %w", d, err)
		}
	}
	return nil
}

// Worktree reports the state of a worktree directory — what the /workspace
// view shows beside each repo.
func (m *Manager) Worktree(ctx context.Context, path string) WorktreeState {
	return m.git.Worktree(ctx, path)
}
