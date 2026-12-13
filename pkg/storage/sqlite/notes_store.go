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

package sqlite

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/google/uuid"

	"github.com/teradata-labs/loom/pkg/workspace"
)

const noteCols = `n.id, n.project_id, n.path, n.title, n.current_version, v.markdown, v.frontmatter_json, v.author,
	n.origin, n.created_at, n.updated_at, n.deleted_at`

func scanNote(sc rowScanner) (*workspace.Note, error) {
	var n workspace.Note
	var created, updated string
	var deleted sql.NullString
	if err := sc.Scan(&n.ID, &n.ProjectID, &n.Path, &n.Title, &n.CurrentVersion, &n.Markdown, &n.FrontmatterJSON,
		&n.Author, &n.Origin, &created, &updated, &deleted); err != nil {
		return nil, err
	}
	n.CreatedAt, n.UpdatedAt, n.DeletedAt = parseTS(created), parseTS(updated), parseTSPtr(deleted)
	return &n, nil
}

type queryRower interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

// getNoteQ returns a note with the given version (0 = current).
func getNoteQ(ctx context.Context, q queryRower, id string, version int64) (*workspace.Note, error) {
	vexpr := "n.current_version"
	args := []any{id}
	if version > 0 {
		vexpr = "?"
		args = []any{version, id}
	}
	n, err := scanNote(q.QueryRowContext(ctx, `SELECT `+noteCols+` FROM notes n
		JOIN note_versions v ON v.note_id = n.id AND v.version = `+vexpr+` WHERE n.id = ?`, args...))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, workspace.ErrNotFound
	}
	if err == nil && version > 0 {
		n.CurrentVersion = version
	}
	return n, err
}

// SaveNote creates a note or appends a version. Saving content identical to
// the current version changes nothing; saving a deleted note restores it.
func (s *WorkspaceStore) SaveNote(ctx context.Context, in workspace.SaveNoteInput) (*workspace.Note, error) {
	ctx, end := s.span(ctx, "save_note")
	defer end()
	var out *workspace.Note
	err := withTx(ctx, s.db, func(tx *sql.Tx) error {
		var err error
		out, _, _, err = s.saveNoteTx(ctx, tx, in)
		return err
	})
	return out, err
}

// saveNoteTx reports whether it created the note and whether it added a version.
func (s *WorkspaceStore) saveNoteTx(ctx context.Context, tx *sql.Tx, in workspace.SaveNoteInput) (*workspace.Note, bool, bool, error) {
	var cur *workspace.Note
	var err error
	switch {
	case in.NoteID != "":
		cur, err = getNoteQ(ctx, tx, in.NoteID, 0)
		if err != nil {
			return nil, false, false, err
		}
	default:
		in.Path = workspace.NormalizeNotePath(in.Path)
		if in.Path == "" {
			return nil, false, false, fmt.Errorf("%w: a note needs an id or a path", workspace.ErrInvalid)
		}
		var id string
		err = tx.QueryRowContext(ctx, `SELECT id FROM notes WHERE project_id = ? AND path = ?`, in.ProjectID, in.Path).Scan(&id)
		switch {
		case errors.Is(err, sql.ErrNoRows):
		case err != nil:
			return nil, false, false, err
		default:
			if cur, err = getNoteQ(ctx, tx, id, 0); err != nil {
				return nil, false, false, err
			}
		}
	}

	parsed := workspace.ParseMarkdown(in.Markdown)
	now := s.ts()
	origin := in.Origin
	if origin == "" {
		origin = "live"
	}

	var id string
	var version int64
	created := false
	if cur == nil {
		if in.ExpectedVersion > 0 {
			return nil, false, false, fmt.Errorf("%w: note %s does not exist", workspace.ErrVersionConflict, in.Path)
		}
		id, version, created = uuid.NewString(), 1, true
		title := workspace.NoteTitle(in.Title, in.Markdown, in.Path)
		if _, err := tx.ExecContext(ctx, `INSERT INTO notes(id, project_id, path, title, current_version, origin, created_at, updated_at)
			VALUES (?,?,?,?,1,?,?,?)`, id, in.ProjectID, in.Path, title, origin, now, now); err != nil {
			return nil, false, false, err
		}
	} else {
		if in.ExpectedVersion > 0 && in.ExpectedVersion != cur.CurrentVersion {
			return nil, false, false, fmt.Errorf("%w: note %s is at version %d, not %d", workspace.ErrVersionConflict, cur.ID, cur.CurrentVersion, in.ExpectedVersion)
		}
		title := cur.Title
		if t := strings.TrimSpace(in.Title); t != "" {
			title = t
		} else if t := parsed.Title; t != "" {
			title = t
		}
		if cur.DeletedAt == nil && cur.Markdown == in.Markdown && cur.Title == title {
			return cur, false, false, nil
		}
		id, version = cur.ID, cur.CurrentVersion
		if cur.Markdown != in.Markdown {
			version++
		}
		if _, err := tx.ExecContext(ctx, `UPDATE notes SET title=?, current_version=?, updated_at=?, deleted_at=NULL WHERE id=?`,
			title, version, now, id); err != nil {
			return nil, false, false, err
		}
		if version == cur.CurrentVersion {
			// Title change or restore only: no new content version.
			if err := s.indexNoteTx(ctx, tx, id); err != nil {
				return nil, false, false, err
			}
			n, err := getNoteQ(ctx, tx, id, 0)
			return n, false, false, err
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO note_versions(note_id, version, markdown, frontmatter_json, author, created_at)
		VALUES (?,?,?,?,?,?)`, id, version, in.Markdown, parsed.FrontmatterJSON(), in.Author, now); err != nil {
		return nil, false, false, err
	}
	if err := s.relinkNoteTx(ctx, tx, id, parsed.Links); err != nil {
		return nil, false, false, err
	}
	if err := s.indexNoteTx(ctx, tx, id); err != nil {
		return nil, false, false, err
	}
	n, err := getNoteQ(ctx, tx, id, 0)
	return n, created, true, err
}

// relinkNoteTx replaces a note's outgoing links and resolves links in either
// direction between it and the other notes of its project.
func (s *WorkspaceStore) relinkNoteTx(ctx context.Context, tx *sql.Tx, id string, links []workspace.NoteLink) error {
	var project, notePath string
	if err := tx.QueryRowContext(ctx, `SELECT project_id, path FROM notes WHERE id = ?`, id).Scan(&project, &notePath); err != nil {
		return err
	}
	// key -> note id, for the live notes of this project.
	byKey := map[string]string{}
	rows, err := tx.QueryContext(ctx, `SELECT id, path FROM notes WHERE project_id = ? AND deleted_at IS NULL ORDER BY path`, project)
	if err != nil {
		return err
	}
	for rows.Next() {
		var nid, p string
		if err := rows.Scan(&nid, &p); err != nil {
			_ = rows.Close()
			return err
		}
		if _, taken := byKey[workspace.LinkKey(p)]; !taken {
			byKey[workspace.LinkKey(p)] = nid
		}
	}
	if err := rows.Close(); err != nil {
		return err
	}

	if _, err := tx.ExecContext(ctx, `DELETE FROM note_links WHERE source_note_id = ?`, id); err != nil {
		return err
	}
	for _, l := range links {
		var target any
		if l.Kind != "tag" {
			if t, ok := byKey[workspace.LinkKey(l.TargetName)]; ok {
				target = t
			}
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO note_links(source_note_id, target_name, kind, target_note_id) VALUES (?,?,?,?)`,
			id, l.TargetName, l.Kind, target); err != nil {
			return err
		}
	}

	// Links elsewhere in the project that name this note and were dangling.
	key := workspace.LinkKey(notePath)
	rows, err = tx.QueryContext(ctx, `SELECT l.source_note_id, l.target_name, l.kind FROM note_links l
		JOIN notes n ON n.id = l.source_note_id
		WHERE n.project_id = ? AND l.kind <> 'tag' AND l.target_note_id IS NULL`, project)
	if err != nil {
		return err
	}
	type dangling struct{ src, name, kind string }
	var fix []dangling
	for rows.Next() {
		var d dangling
		if err := rows.Scan(&d.src, &d.name, &d.kind); err != nil {
			_ = rows.Close()
			return err
		}
		if workspace.LinkKey(d.name) == key {
			fix = append(fix, d)
		}
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, d := range fix {
		if _, err := tx.ExecContext(ctx, `UPDATE note_links SET target_note_id = ? WHERE source_note_id = ? AND target_name = ? AND kind = ?`,
			id, d.src, d.name, d.kind); err != nil {
			return err
		}
	}
	return nil
}

// indexNoteTx refreshes a note's search entry: its current title and
// Markdown when live, nothing when deleted.
func (s *WorkspaceStore) indexNoteTx(ctx context.Context, tx *sql.Tx, id string) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM notes_fts WHERE note_id = ?`, id); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO notes_fts(note_id, title, body)
		SELECT n.id, n.title, v.markdown FROM notes n
		JOIN note_versions v ON v.note_id = n.id AND v.version = n.current_version
		WHERE n.id = ? AND n.deleted_at IS NULL`, id)
	return err
}

// GetNote returns a note at its current version, or at version when > 0.
func (s *WorkspaceStore) GetNote(ctx context.Context, id string, version int64) (*workspace.Note, error) {
	ctx, end := s.span(ctx, "get_note")
	defer end()
	return getNoteQ(ctx, s.db, id, version)
}

// GetNoteByPath returns the note at a project path.
func (s *WorkspaceStore) GetNoteByPath(ctx context.Context, projectID, notePath string) (*workspace.Note, error) {
	ctx, end := s.span(ctx, "get_note_by_path")
	defer end()
	var id string
	err := s.db.QueryRowContext(ctx, `SELECT id FROM notes WHERE project_id = ? AND path = ?`,
		projectID, workspace.NormalizeNotePath(notePath)).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, workspace.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return getNoteQ(ctx, s.db, id, 0)
}

// ListNotes returns a project's notes by path.
func (s *WorkspaceStore) ListNotes(ctx context.Context, projectID string, includeDeleted bool, limit, offset int) ([]*workspace.Note, error) {
	ctx, end := s.span(ctx, "list_notes")
	defer end()
	q := `SELECT ` + noteCols + ` FROM notes n JOIN note_versions v ON v.note_id = n.id AND v.version = n.current_version
		WHERE n.project_id = ?`
	if !includeDeleted {
		q += ` AND n.deleted_at IS NULL`
	}
	q += ` ORDER BY n.path`
	if limit > 0 {
		q += fmt.Sprintf(" LIMIT %d OFFSET %d", limit, max(offset, 0))
	}
	return s.queryNotes(ctx, q, projectID)
}

func (s *WorkspaceStore) queryNotes(ctx context.Context, q string, args ...any) ([]*workspace.Note, error) {
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []*workspace.Note
	for rows.Next() {
		n, err := scanNote(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// DeleteNote marks a note deleted. Its versions, links and associations stay,
// and RestoreNote brings it back.
func (s *WorkspaceStore) DeleteNote(ctx context.Context, id, _ string) (*workspace.Note, error) {
	ctx, end := s.span(ctx, "delete_note")
	defer end()
	var out *workspace.Note
	err := withTx(ctx, s.db, func(tx *sql.Tx) error {
		if _, err := getNoteQ(ctx, tx, id, 0); err != nil {
			return err
		}
		now := s.ts()
		if _, err := tx.ExecContext(ctx, `UPDATE notes SET deleted_at = COALESCE(deleted_at, ?), updated_at = ? WHERE id = ?`, now, now, id); err != nil {
			return err
		}
		if err := s.indexNoteTx(ctx, tx, id); err != nil {
			return err
		}
		var err error
		out, err = getNoteQ(ctx, tx, id, 0)
		return err
	})
	return out, err
}

// RestoreNote clears a note's deletion.
func (s *WorkspaceStore) RestoreNote(ctx context.Context, id, _ string) (*workspace.Note, error) {
	ctx, end := s.span(ctx, "restore_note")
	defer end()
	var out *workspace.Note
	err := withTx(ctx, s.db, func(tx *sql.Tx) error {
		cur, err := getNoteQ(ctx, tx, id, 0)
		if err != nil {
			return err
		}
		if cur.DeletedAt == nil {
			out = cur
			return nil
		}
		var clash string
		err = tx.QueryRowContext(ctx, `SELECT id FROM notes WHERE project_id = ? AND path = ? AND id <> ? AND deleted_at IS NULL`,
			cur.ProjectID, cur.Path, id).Scan(&clash)
		if err == nil {
			return fmt.Errorf("%w: another note now uses path %s", workspace.ErrVersionConflict, cur.Path)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE notes SET deleted_at = NULL, updated_at = ? WHERE id = ?`, s.ts(), id); err != nil {
			return err
		}
		if err := s.indexNoteTx(ctx, tx, id); err != nil {
			return err
		}
		out, err = getNoteQ(ctx, tx, id, 0)
		return err
	})
	return out, err
}

// NoteHistory returns every version of a note, oldest first.
func (s *WorkspaceStore) NoteHistory(ctx context.Context, id string) ([]*workspace.NoteVersion, error) {
	ctx, end := s.span(ctx, "note_history")
	defer end()
	rows, err := s.db.QueryContext(ctx, `SELECT note_id, version, markdown, frontmatter_json, author, created_at
		FROM note_versions WHERE note_id = ? ORDER BY version`, id)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []*workspace.NoteVersion
	for rows.Next() {
		var v workspace.NoteVersion
		var at string
		if err := rows.Scan(&v.NoteID, &v.Version, &v.Markdown, &v.FrontmatterJSON, &v.Author, &at); err != nil {
			return nil, err
		}
		v.CreatedAt = parseTS(at)
		out = append(out, &v)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return nil, workspace.ErrNotFound
	}
	return out, nil
}

// ftsQuery turns free text into an FTS5 query of quoted terms (all must match),
// so user input can never be parsed as FTS syntax.
func ftsQuery(q string) string {
	var terms []string
	for _, f := range strings.Fields(q) {
		f = strings.ReplaceAll(f, `"`, `""`)
		terms = append(terms, `"`+f+`"`)
	}
	return strings.Join(terms, " ")
}

// SearchNotes finds live notes whose current title or Markdown match query.
// An empty projectID searches every project.
func (s *WorkspaceStore) SearchNotes(ctx context.Context, query, projectID string, limit int) ([]*workspace.Note, error) {
	ctx, end := s.span(ctx, "search_notes")
	defer end()
	fq := ftsQuery(query)
	if fq == "" {
		return nil, fmt.Errorf("%w: empty search", workspace.ErrInvalid)
	}
	if limit <= 0 {
		limit = 50
	}
	q := `SELECT ` + noteCols + ` FROM notes_fts f
		JOIN notes n ON n.id = f.note_id
		JOIN note_versions v ON v.note_id = n.id AND v.version = n.current_version
		WHERE notes_fts MATCH ? AND n.deleted_at IS NULL`
	args := []any{fq}
	if projectID != "" {
		q += ` AND n.project_id = ?`
		args = append(args, projectID)
	}
	q += fmt.Sprintf(` ORDER BY bm25(notes_fts) LIMIT %d`, limit)
	return s.queryNotes(ctx, q, args...)
}

// NoteLinks returns a note's outgoing links and the links that point to it.
func (s *WorkspaceStore) NoteLinks(ctx context.Context, id string) ([]*workspace.NoteLink, []*workspace.NoteLink, error) {
	ctx, end := s.span(ctx, "note_links")
	defer end()
	if _, err := getNoteQ(ctx, s.db, id, 0); err != nil {
		return nil, nil, err
	}
	scan := func(q string) ([]*workspace.NoteLink, error) {
		rows, err := s.db.QueryContext(ctx, q, id)
		if err != nil {
			return nil, err
		}
		defer func() { _ = rows.Close() }()
		var out []*workspace.NoteLink
		for rows.Next() {
			var l workspace.NoteLink
			var target sql.NullString
			if err := rows.Scan(&l.SourceNoteID, &l.TargetName, &l.Kind, &target); err != nil {
				return nil, err
			}
			l.TargetNoteID = target.String
			out = append(out, &l)
		}
		return out, rows.Err()
	}
	out, err := scan(`SELECT source_note_id, target_name, kind, target_note_id FROM note_links WHERE source_note_id = ? ORDER BY kind, target_name`)
	if err != nil {
		return nil, nil, err
	}
	back, err := scan(`SELECT l.source_note_id, l.target_name, l.kind, l.target_note_id FROM note_links l
		JOIN notes n ON n.id = l.source_note_id
		WHERE l.target_note_id = ? AND n.deleted_at IS NULL ORDER BY n.path`)
	return out, back, err
}

// Associate ties a note to another Loom entity.
func (s *WorkspaceStore) Associate(ctx context.Context, a *workspace.Association) error {
	ctx, end := s.span(ctx, "associate")
	defer end()
	if a == nil || a.NoteID == "" || a.EntityType == "" || a.EntityID == "" {
		return fmt.Errorf("%w: note_id, entity_type and entity_id are required", workspace.ErrInvalid)
	}
	if _, err := getNoteQ(ctx, s.db, a.NoteID, 0); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx, `INSERT OR IGNORE INTO note_associations(note_id, entity_type, entity_id, created_by, created_at)
		VALUES (?,?,?,?,?)`, a.NoteID, a.EntityType, a.EntityID, a.CreatedBy, s.ts())
	return err
}

// Dissociate removes an association.
func (s *WorkspaceStore) Dissociate(ctx context.Context, noteID, entityType, entityID string) error {
	ctx, end := s.span(ctx, "dissociate")
	defer end()
	_, err := s.db.ExecContext(ctx, `DELETE FROM note_associations WHERE note_id = ? AND entity_type = ? AND entity_id = ?`,
		noteID, entityType, entityID)
	return err
}

// ListAssociations lists a note's associations, or the notes associated with
// an entity, depending on which arguments are given.
func (s *WorkspaceStore) ListAssociations(ctx context.Context, noteID, entityType, entityID string) ([]*workspace.Association, error) {
	ctx, end := s.span(ctx, "list_associations")
	defer end()
	var where []string
	var args []any
	for _, c := range []struct{ col, val string }{{"note_id", noteID}, {"entity_type", entityType}, {"entity_id", entityID}} {
		if c.val != "" {
			where = append(where, c.col+" = ?")
			args = append(args, c.val)
		}
	}
	if len(where) == 0 {
		return nil, fmt.Errorf("%w: give a note_id or an entity", workspace.ErrInvalid)
	}
	// #nosec G202 -- where contains only the three fixed column predicates above. All filter values are bound.
	rows, err := s.db.QueryContext(ctx, `SELECT note_id, entity_type, entity_id, created_by, created_at FROM note_associations
		WHERE `+strings.Join(where, " AND ")+` ORDER BY created_at, note_id`, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []*workspace.Association
	for rows.Next() {
		var a workspace.Association
		var at string
		if err := rows.Scan(&a.NoteID, &a.EntityType, &a.EntityID, &a.CreatedBy, &at); err != nil {
			return nil, err
		}
		a.CreatedAt = parseTS(at)
		out = append(out, &a)
	}
	return out, rows.Err()
}

func markdownFilesSHA(projectID string, files []workspace.MarkdownFile) string {
	sorted := append([]workspace.MarkdownFile(nil), files...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Path < sorted[j].Path })
	h := sha256.New()
	_, _ = fmt.Fprintf(h, "project\x00%s\x00", projectID)
	for _, f := range sorted {
		_, _ = fmt.Fprintf(h, "file\x00%s\x00%d\x00", f.Path, len(f.History))
		for _, c := range append(append([]string(nil), f.History...), f.Markdown) {
			_, _ = fmt.Fprintf(h, "%d\x00%s", len(c), c)
		}
	}
	return hex.EncodeToString(h.Sum(nil))
}

// ImportMarkdown imports an Obsidian-style vault into a project in one
// transaction: each file's History becomes its earlier versions and Markdown
// its current one. Importing the same files again changes nothing.
func (s *WorkspaceStore) ImportMarkdown(ctx context.Context, projectID string, files []workspace.MarkdownFile, author string) (*workspace.ImportResult, error) {
	ctx, end := s.span(ctx, "import_markdown")
	defer end()
	sum := markdownFilesSHA(projectID, files)
	source := "markdown:" + sum
	res := &workspace.ImportResult{Counts: map[string]int{}, SourceSHA256: sum}
	err := withTx(ctx, s.db, func(tx *sql.Tx) error {
		if err := ensureMergeTables(ctx, tx); err != nil {
			return err
		}
		if counts, done, err := importedBefore(ctx, tx, source); err != nil || done {
			res.Counts, res.AlreadyImported = counts, done
			return err
		}
		sorted := append([]workspace.MarkdownFile(nil), files...)
		sort.Slice(sorted, func(i, j int) bool { return sorted[i].Path < sorted[j].Path })
		for _, f := range sorted {
			if workspace.NormalizeNotePath(f.Path) == "" {
				return fmt.Errorf("%w: a file has no path", workspace.ErrInvalid)
			}
			for _, content := range append(append([]string(nil), f.History...), f.Markdown) {
				_, created, added, err := s.saveNoteTx(ctx, tx, workspace.SaveNoteInput{
					ProjectID: projectID, Path: f.Path, Markdown: content, Author: author, Origin: "import:" + sum,
				})
				if err != nil {
					return fmt.Errorf("%s: %w", f.Path, err)
				}
				if created {
					res.Counts["notes"]++
				}
				if added {
					res.Counts["versions"]++
				} else {
					res.Counts["unchanged"]++
				}
			}
		}
		return recordImport(ctx, tx, source, fmt.Sprintf("%d files", len(files)), sum, res.Counts)
	})
	if err != nil {
		return nil, err
	}
	return res, nil
}

// ExportMarkdown returns a project's live notes as Markdown files at their
// current versions, ready to write as an Obsidian vault.
func (s *WorkspaceStore) ExportMarkdown(ctx context.Context, projectID string) ([]workspace.MarkdownFile, error) {
	ctx, end := s.span(ctx, "export_markdown")
	defer end()
	notes, err := s.ListNotes(ctx, projectID, false, 0, 0)
	if err != nil {
		return nil, err
	}
	out := make([]workspace.MarkdownFile, 0, len(notes))
	for _, n := range notes {
		out = append(out, workspace.MarkdownFile{Path: n.Path, Markdown: n.Markdown})
	}
	return out, nil
}
