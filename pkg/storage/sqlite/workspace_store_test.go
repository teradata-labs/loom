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

//go:build fts5

package sqlite

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/teradata-labs/loom/internal/sqlitedriver"
	"github.com/teradata-labs/loom/pkg/observability"
	"github.com/teradata-labs/loom/pkg/workspace"
)

func newWorkspaceTestStore(t *testing.T) (*WorkspaceStore, context.Context) {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "loom.db")
	db, err := sql.Open("sqlite3", sqlitedriver.DSN(dbPath, sqlitedriver.Options{BusyTimeoutMS: 5000, WAL: true, ForeignKeys: true}))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	ctx := context.Background()
	m, err := NewMigrator(db, observability.NewNoOpTracer())
	require.NoError(t, err)
	require.NoError(t, m.MigrateUp(ctx))
	return NewWorkspaceStore(db, nil), ctx
}

func TestWorkspaceStore_InstallationIsStable(t *testing.T) {
	s, ctx := newWorkspaceTestStore(t)
	a, err := s.Installation(ctx)
	require.NoError(t, err)
	require.NotEmpty(t, a.InstallID)
	b, err := s.Installation(ctx)
	require.NoError(t, err)
	assert.Equal(t, a.InstallID, b.InstallID)
}

func TestWorkspaceStore_RecordVersionsConflictsAndSoftDelete(t *testing.T) {
	s, ctx := newWorkspaceTestStore(t)
	r := &workspace.Record{Kind: workspace.KindWorkItem, ID: "w1", IntentID: "i1", Title: "Review PR", Status: "active", DataJSON: `{"id":"w1"}`}
	got, err := s.PutRecord(ctx, r, 0, "user")
	require.NoError(t, err)
	assert.EqualValues(t, 1, got.Version)
	assert.Equal(t, "live", got.Origin)

	// Same content: no new version.
	got, err = s.PutRecord(ctx, r, 0, "user")
	require.NoError(t, err)
	assert.EqualValues(t, 1, got.Version)

	r2 := *r
	r2.Status, r2.DataJSON = "done", `{"id":"w1","status":"done"}`
	got, err = s.PutRecord(ctx, &r2, 1, "agent:weaver")
	require.NoError(t, err)
	assert.EqualValues(t, 2, got.Version)

	_, err = s.PutRecord(ctx, &r2, 1, "user")
	assert.ErrorIs(t, err, workspace.ErrVersionConflict, "a stale expected version is refused")

	_, err = s.PutRecord(ctx, &workspace.Record{Kind: "unknown", ID: "x", DataJSON: `{}`}, 0, "")
	assert.ErrorIs(t, err, workspace.ErrInvalid)
	_, err = s.PutRecord(ctx, &workspace.Record{Kind: workspace.KindProject, ID: "p", DataJSON: `[1]`}, 0, "")
	assert.ErrorIs(t, err, workspace.ErrInvalid, "data must be a JSON object")

	list, err := s.ListRecords(ctx, workspace.RecordFilter{IntentID: "i1"})
	require.NoError(t, err)
	require.Len(t, list, 1)

	del, err := s.DeleteRecord(ctx, workspace.KindWorkItem, "w1", "user")
	require.NoError(t, err)
	require.NotNil(t, del.DeletedAt)
	list, err = s.ListRecords(ctx, workspace.RecordFilter{Kind: workspace.KindWorkItem})
	require.NoError(t, err)
	assert.Empty(t, list, "deleted records are hidden by default")
	list, err = s.ListRecords(ctx, workspace.RecordFilter{Kind: workspace.KindWorkItem, IncludeDeleted: true})
	require.NoError(t, err)
	assert.Len(t, list, 1, "and kept")

	hist, err := s.RecordHistory(ctx, workspace.KindWorkItem, "w1")
	require.NoError(t, err)
	require.Len(t, hist, 3)
	assert.Equal(t, "agent:weaver", hist[1].ChangedBy)
	assert.True(t, hist[2].Deleted)

	// Putting it again revives it as a new version.
	got, err = s.PutRecord(ctx, r, 0, "user")
	require.NoError(t, err)
	assert.Nil(t, got.DeletedAt)
	assert.EqualValues(t, 4, got.Version)
}

func TestWorkspaceStore_UIState(t *testing.T) {
	s, ctx := newWorkspaceTestStore(t)
	_, err := s.PutUIState(ctx, &workspace.UIState{Scope: "projects", Key: "active_project_id", ValueJSON: `"p1"`})
	require.NoError(t, err)
	_, err = s.PutUIState(ctx, &workspace.UIState{Scope: "projects", Key: "active_project_id", ValueJSON: `"p2"`})
	require.NoError(t, err)
	_, err = s.PutUIState(ctx, &workspace.UIState{Scope: "projects", Key: "bad", ValueJSON: `not json`})
	assert.ErrorIs(t, err, workspace.ErrInvalid)
	got, err := s.ListUIState(ctx, "projects")
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, `"p2"`, got[0].ValueJSON)
	require.NoError(t, s.DeleteUIState(ctx, "projects", "active_project_id"))
	got, err = s.ListUIState(ctx, "projects")
	require.NoError(t, err)
	assert.Empty(t, got)
}

func desktopFiles() (map[string][]byte, map[string]string) {
	files := map[string][]byte{
		"projects.json":      []byte(`{"version":1,"active_project_id":"p1","projects":[{"id":"p1","name":"Loom","description":"","trace_projects":[{"source":"live","project":"default"}]}]}`),
		"intents.json":       []byte(`{"active_intent_id":"i1","intents":[{"id":"i1","statement":"Ship it","status":"active","version":2,"history":[{"version":1,"statement":"Ship"}]}]}`),
		"work.json":          []byte(`[{"id":"w1","title":"Review a PR","status":"active","session_id":"sess_1","intent_id":"i1","autonomy_history":[]}]`),
		"experiments.json":   []byte(`[{"id":"e1","title":"Markdown skill","question":"q","hypothesis":"h","status":"draft","arms":[{"id":"a1","label":"A","config":"x","status":"draft"}]}]`),
		"installation.json":  []byte(`{"install_id":"desk-install-1"}`),
		"workspace.json":     []byte(`{"root":"C:/Users/me/Documents/Loom"}`),
		"canvas-layout.json": []byte(`{"n1":{"x":1,"y":2}}`),
		"future.json":        []byte(`{"anything":true}`),
	}
	localStorage := map[string]string{
		"loom-ide-tauri:exp-work": `{"e1":"w1"}`,
		"chat-draft":              "half a sentence",
	}
	return files, localStorage
}

func TestWorkspaceStore_ImportDesktopState(t *testing.T) {
	s, ctx := newWorkspaceTestStore(t)
	files, ls := desktopFiles()
	res, err := s.ImportDesktopState(ctx, files, ls)
	require.NoError(t, err)
	assert.False(t, res.AlreadyImported)
	assert.Equal(t, 1, res.Counts[workspace.KindProject])
	assert.Equal(t, 1, res.Counts[workspace.KindIntent])
	assert.Equal(t, 1, res.Counts[workspace.KindWorkItem])
	assert.Equal(t, 1, res.Counts[workspace.KindExperiment])
	assert.Equal(t, 1, res.Counts["install_id"])

	w, err := s.GetRecord(ctx, workspace.KindWorkItem, "w1")
	require.NoError(t, err)
	assert.Equal(t, "i1", w.IntentID)
	assert.Equal(t, "sess_1", w.SessionID)
	assert.Equal(t, "import:"+res.SourceSHA256, w.Origin)
	e, err := s.GetRecord(ctx, workspace.KindExperiment, "e1")
	require.NoError(t, err)
	assert.Equal(t, "w1", e.WorkItemID, "the webview's exp-work map becomes a real link")
	assert.Contains(t, e.DataJSON, `"arms"`)
	p, err := s.GetRecord(ctx, workspace.KindProject, "p1")
	require.NoError(t, err)
	assert.Equal(t, "Loom", p.Title)

	inst, err := s.Installation(ctx)
	require.NoError(t, err)
	assert.Equal(t, "desk-install-1", inst.InstallID, "Desktop's install id is kept so trace keys stay valid")

	ui, err := s.ListUIState(ctx, "")
	require.NoError(t, err)
	byKey := map[string]string{}
	for _, u := range ui {
		byKey[u.Scope+"/"+u.Key] = u.ValueJSON
	}
	assert.Equal(t, `"p1"`, byKey["projects/active_project_id"])
	assert.Equal(t, `"i1"`, byKey["intents/active_intent_id"])
	assert.Equal(t, `1`, byKey["projects/version"])
	assert.Equal(t, `"C:/Users/me/Documents/Loom"`, byKey["workspace/root"])
	assert.Equal(t, `{"n1":{"x":1,"y":2}}`, byKey["knowledge/canvas-layout"])
	assert.Equal(t, `{"anything":true}`, byKey["desktop.file/future.json"], "an unknown file is kept whole")
	assert.Equal(t, `"half a sentence"`, byKey["desktop.localStorage/chat-draft"])

	again, err := s.ImportDesktopState(ctx, files, ls)
	require.NoError(t, err)
	assert.True(t, again.AlreadyImported)
	assert.Equal(t, res.Counts, again.Counts)
	hist, err := s.RecordHistory(ctx, workspace.KindWorkItem, "w1")
	require.NoError(t, err)
	assert.Len(t, hist, 1, "a repeated import adds no versions")
}

func TestWorkspaceStore_DesktopImportPreservesEditsAndDeletes(t *testing.T) {
	s, ctx := newWorkspaceTestStore(t)
	files, ls := desktopFiles()
	first, err := s.ImportDesktopState(ctx, files, ls)
	require.NoError(t, err)

	w, err := s.GetRecord(ctx, workspace.KindWorkItem, "w1")
	require.NoError(t, err)
	w.Title, w.DataJSON = "Edited", `{"id":"w1","title":"Edited"}`
	edited, err := s.PutRecord(ctx, w, 1, "user")
	require.NoError(t, err)
	deleted, err := s.DeleteRecord(ctx, workspace.KindProject, "p1", "user")
	require.NoError(t, err)
	_, err = s.PutUIState(ctx, &workspace.UIState{Scope: "workspace", Key: "root", ValueJSON: `"new root"`})
	require.NoError(t, err)

	// The first startup after upgrading has no client marker. Only a draft changed.
	ls["chat-draft"] = "new draft"
	restart, err := s.ImportDesktopState(ctx, files, ls)
	require.NoError(t, err)
	require.NotEqual(t, first.SourceSHA256, restart.SourceSHA256)
	assert.Equal(t, 1, restart.Counts["work_item_skipped_existing"])
	assert.Equal(t, 1, restart.Counts["project_skipped_deleted"])
	assert.Equal(t, 1, restart.Counts["intent_unchanged"])
	assert.Zero(t, restart.Counts["ui_state"])
	assert.Equal(t, first.Counts["ui_state"], restart.Counts["ui_state_skipped_existing"])
	got, err := s.GetRecord(ctx, w.Kind, w.ID)
	require.NoError(t, err)
	assert.Equal(t, edited, got)
	ui, err := s.ListUIState(ctx, "workspace")
	require.NoError(t, err)
	require.Len(t, ui, 1)
	assert.Equal(t, `"new root"`, ui[0].ValueJSON)

	// A changed file can introduce a new ID alongside a previously deleted one.
	files["projects.json"] = []byte(`{"projects":[{"id":"p1","name":"Stale"},{"id":"p2","name":"New"}]}`)
	ls["new-key"] = "first value"
	changed, err := s.ImportDesktopState(ctx, files, ls)
	require.NoError(t, err)
	assert.Equal(t, 1, changed.Counts["ui_state"])
	assert.Equal(t, 1, changed.Counts["project"])
	assert.Equal(t, 1, changed.Counts["project_skipped_deleted"])
	p, err := s.GetRecord(ctx, workspace.KindProject, "p2")
	require.NoError(t, err)
	assert.Equal(t, "New", p.Title)
	assert.EqualValues(t, 1, p.Version)
	for _, want := range []*workspace.Record{edited, deleted} {
		got, err := s.GetRecord(ctx, want.Kind, want.ID)
		require.NoError(t, err)
		assert.Equal(t, want, got)
		history, err := s.RecordHistory(ctx, want.Kind, want.ID)
		require.NoError(t, err)
		assert.Len(t, history, 2)
	}
	again, err := s.ImportDesktopState(ctx, files, ls)
	require.NoError(t, err)
	assert.True(t, again.AlreadyImported)
	assert.Equal(t, changed.Counts, again.Counts)
}

func TestWorkspaceStore_FirstDesktopImportIntoPopulatedBackend(t *testing.T) {
	s, ctx := newWorkspaceTestStore(t)
	live, err := s.PutRecord(ctx, &workspace.Record{
		Kind: workspace.KindProject, ID: "shared", Title: "Live", DataJSON: `{"id":"shared","name":"Live"}`,
	}, 0, "user")
	require.NoError(t, err)
	files := map[string][]byte{
		"projects.json": []byte(`{"projects":[{"id":"shared","name":"Stale"},{"id":"new","name":"New"}]}`),
		"work.json":     []byte(`[{"id":"shared","title":"Different kind"}]`),
	}
	res, err := s.ImportDesktopState(ctx, files, nil)
	require.NoError(t, err)
	assert.Equal(t, 1, res.Counts["project_skipped_existing"])
	assert.Equal(t, 1, res.Counts["project"])
	assert.Equal(t, 1, res.Counts["work_item"])
	got, err := s.GetRecord(ctx, live.Kind, live.ID)
	require.NoError(t, err)
	assert.Equal(t, live, got)
}

func TestWorkspaceStore_ImportDesktopStateRejectsBrokenFile(t *testing.T) {
	s, ctx := newWorkspaceTestStore(t)
	_, err := s.ImportDesktopState(ctx, map[string][]byte{"work.json": []byte(`[{"title":"no id"}]`)}, nil)
	assert.ErrorIs(t, err, workspace.ErrInvalid)
	list, err := s.ListRecords(ctx, workspace.RecordFilter{})
	require.NoError(t, err)
	assert.Empty(t, list, "nothing is stored from a rejected import")
}

func TestWorkspaceStore_NotesVersionsLinksSearch(t *testing.T) {
	s, ctx := newWorkspaceTestStore(t)
	// A links to B before B exists.
	a, err := s.SaveNote(ctx, workspace.SaveNoteInput{ProjectID: "p1", Path: "Research/Alpha", Markdown: "# Alpha\nSee [[Beta]] and ![[diagram.png]]. #idea\n```\n[[NotALink]]\n```", Author: "user"})
	require.NoError(t, err)
	assert.Equal(t, "Research/Alpha.md", a.Path)
	assert.Equal(t, "Alpha", a.Title)
	assert.EqualValues(t, 1, a.CurrentVersion)

	out, _, err := s.NoteLinks(ctx, a.ID)
	require.NoError(t, err)
	kinds := map[string]string{}
	for _, l := range out {
		kinds[l.Kind+":"+l.TargetName] = l.TargetNoteID
	}
	assert.Contains(t, kinds, "wikilink:Beta")
	assert.Contains(t, kinds, "embed:diagram.png")
	assert.Contains(t, kinds, "tag:idea")
	assert.NotContains(t, kinds, "wikilink:NotALink", "links inside code are ignored")
	assert.Empty(t, kinds["wikilink:Beta"], "Beta does not exist yet")

	b, err := s.SaveNote(ctx, workspace.SaveNoteInput{ProjectID: "p1", Path: "beta.md", Markdown: "---\ntitle: Beta note\ntags: [x, y]\n---\nBody about lanterns.", Author: "agent:guide"})
	require.NoError(t, err)
	assert.Equal(t, "Beta note", b.Title)
	assert.Contains(t, b.FrontmatterJSON, `"title":"Beta note"`)

	_, back, err := s.NoteLinks(ctx, b.ID)
	require.NoError(t, err)
	require.Len(t, back, 1, "the dangling link resolved when Beta appeared")
	assert.Equal(t, a.ID, back[0].SourceNoteID)

	// New version, stale write refused, identical save is a no-op.
	a2, err := s.SaveNote(ctx, workspace.SaveNoteInput{NoteID: a.ID, Markdown: "# Alpha\nNo links now.", ExpectedVersion: 1, Author: "user"})
	require.NoError(t, err)
	assert.EqualValues(t, 2, a2.CurrentVersion)
	_, err = s.SaveNote(ctx, workspace.SaveNoteInput{NoteID: a.ID, Markdown: "x", ExpectedVersion: 1})
	assert.ErrorIs(t, err, workspace.ErrVersionConflict)
	same, err := s.SaveNote(ctx, workspace.SaveNoteInput{NoteID: a.ID, Markdown: "# Alpha\nNo links now."})
	require.NoError(t, err)
	assert.EqualValues(t, 2, same.CurrentVersion)
	_, back, err = s.NoteLinks(ctx, b.ID)
	require.NoError(t, err)
	assert.Empty(t, back, "the backlink went with the edit")

	old, err := s.GetNote(ctx, a.ID, 1)
	require.NoError(t, err)
	assert.Contains(t, old.Markdown, "[[Beta]]", "earlier versions stay readable")
	hist, err := s.NoteHistory(ctx, a.ID)
	require.NoError(t, err)
	assert.Len(t, hist, 2)

	found, err := s.SearchNotes(ctx, "lanterns", "p1", 10)
	require.NoError(t, err)
	require.Len(t, found, 1)
	assert.Equal(t, b.ID, found[0].ID)
	found, err = s.SearchNotes(ctx, `"unbalanced OR (`, "", 10)
	require.NoError(t, err, "search input is never parsed as FTS syntax")
	assert.Empty(t, found)

	// Soft delete hides from lists and search; restore brings it back.
	_, err = s.DeleteNote(ctx, b.ID, "user")
	require.NoError(t, err)
	found, err = s.SearchNotes(ctx, "lanterns", "p1", 10)
	require.NoError(t, err)
	assert.Empty(t, found)
	list, err := s.ListNotes(ctx, "p1", false, 0, 0)
	require.NoError(t, err)
	assert.Len(t, list, 1)
	_, err = s.RestoreNote(ctx, b.ID, "user")
	require.NoError(t, err)
	found, err = s.SearchNotes(ctx, "lanterns", "p1", 10)
	require.NoError(t, err)
	assert.Len(t, found, 1)

	require.NoError(t, s.Associate(ctx, &workspace.Association{NoteID: b.ID, EntityType: "experiment", EntityID: "e1", CreatedBy: "user"}))
	require.NoError(t, s.Associate(ctx, &workspace.Association{NoteID: b.ID, EntityType: "experiment", EntityID: "e1"}), "idempotent")
	assoc, err := s.ListAssociations(ctx, "", "experiment", "e1")
	require.NoError(t, err)
	require.Len(t, assoc, 1)
	assert.Equal(t, b.ID, assoc[0].NoteID)
	require.NoError(t, s.Dissociate(ctx, b.ID, "experiment", "e1"))
	assoc, err = s.ListAssociations(ctx, b.ID, "", "")
	require.NoError(t, err)
	assert.Empty(t, assoc)
	assert.ErrorIs(t, s.Associate(ctx, &workspace.Association{NoteID: "missing", EntityType: "trace", EntityID: "t"}), workspace.ErrNotFound)
}

func TestWorkspaceStore_MarkdownImportExportRoundTrip(t *testing.T) {
	s, ctx := newWorkspaceTestStore(t)
	files := []workspace.MarkdownFile{
		{Path: `Daily\2026-12-12.md`, Markdown: "Met with [[Ada]].", History: []string{"draft 1", "draft 2"}},
		{Path: "Ada.md", Markdown: "# Ada\nPerson."},
	}
	res, err := s.ImportMarkdown(ctx, "p1", files, "import:obsidian")
	require.NoError(t, err)
	assert.Equal(t, 2, res.Counts["notes"])
	assert.Equal(t, 4, res.Counts["versions"])

	again, err := s.ImportMarkdown(ctx, "p1", files, "import:obsidian")
	require.NoError(t, err)
	assert.True(t, again.AlreadyImported)

	daily, err := s.GetNoteByPath(ctx, "p1", "Daily/2026-12-12")
	require.NoError(t, err)
	assert.EqualValues(t, 3, daily.CurrentVersion, "history became earlier versions")
	out, _, err := s.NoteLinks(ctx, daily.ID)
	require.NoError(t, err)
	require.Len(t, out, 1)
	assert.NotEmpty(t, out[0].TargetNoteID, "[[Ada]] resolved to Ada.md")

	exported, err := s.ExportMarkdown(ctx, "p1")
	require.NoError(t, err)
	got := map[string]string{}
	for _, f := range exported {
		got[f.Path] = f.Markdown
	}
	assert.Equal(t, map[string]string{"Ada.md": "# Ada\nPerson.", "Daily/2026-12-12.md": "Met with [[Ada]]."}, got)

	other, err := s.ExportMarkdown(ctx, "p2")
	require.NoError(t, err)
	assert.Empty(t, other, "projects keep their notes apart")
}
