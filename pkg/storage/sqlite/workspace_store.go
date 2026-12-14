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
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/teradata-labs/loom/pkg/observability"
	"github.com/teradata-labs/loom/pkg/workspace"
)

// WorkspaceStore keeps workspace records, UI state, the installation identity
// and notes in the main Loom database (migration 000019).
type WorkspaceStore struct {
	db     *sql.DB
	tracer observability.Tracer
	now    func() time.Time
}

var _ workspace.Store = (*WorkspaceStore)(nil)

// NewWorkspaceStore returns a store over db, which must hold the migrated schema.
func NewWorkspaceStore(db *sql.DB, tracer observability.Tracer) *WorkspaceStore {
	if tracer == nil {
		tracer = observability.NewNoOpTracer()
	}
	return &WorkspaceStore{db: db, tracer: tracer, now: time.Now}
}

// Close closes the store's connection pool.
func (s *WorkspaceStore) Close() error { return s.db.Close() }

func (s *WorkspaceStore) ts() string { return s.now().UTC().Format(time.RFC3339Nano) }

func parseTS(v string) time.Time {
	t, err := time.Parse(time.RFC3339Nano, v)
	if err != nil {
		return time.Time{}
	}
	return t
}

func parseTSPtr(v sql.NullString) *time.Time {
	if !v.Valid || v.String == "" {
		return nil
	}
	t := parseTS(v.String)
	return &t
}

func (s *WorkspaceStore) span(ctx context.Context, name string) (context.Context, func()) {
	ctx, sp := s.tracer.StartSpan(ctx, "sqlite.workspace."+name)
	return ctx, func() { s.tracer.EndSpan(sp) }
}

func withTx(ctx context.Context, db *sql.DB, fn func(*sql.Tx) error) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}

// ---------------------------------------------------------------- installation

// Installation returns this installation's identity, creating it on first use.
func (s *WorkspaceStore) Installation(ctx context.Context) (*workspace.Installation, error) {
	ctx, end := s.span(ctx, "installation")
	defer end()
	now := s.ts()
	if _, err := s.db.ExecContext(ctx,
		`INSERT OR IGNORE INTO installation(key, value, updated_at) VALUES ('install_id', ?, ?), ('created_at', ?, ?)`,
		uuid.NewString(), now, now, now); err != nil {
		return nil, err
	}
	var id, created string
	if err := s.db.QueryRowContext(ctx, `SELECT value FROM installation WHERE key = 'install_id'`).Scan(&id); err != nil {
		return nil, err
	}
	if err := s.db.QueryRowContext(ctx, `SELECT value FROM installation WHERE key = 'created_at'`).Scan(&created); err != nil {
		return nil, err
	}
	return &workspace.Installation{InstallID: id, CreatedAt: parseTS(created)}, nil
}

// ---------------------------------------------------------------- records

const recordCols = `kind, id, project_id, intent_id, work_item_id, experiment_id, session_id, execution_id,
	title, status, data_json, version, origin, created_at, updated_at, deleted_at`

type rowScanner interface{ Scan(dest ...any) error }

func scanRecord(sc rowScanner) (*workspace.Record, error) {
	var r workspace.Record
	var created, updated string
	var deleted sql.NullString
	if err := sc.Scan(&r.Kind, &r.ID, &r.ProjectID, &r.IntentID, &r.WorkItemID, &r.ExperimentID, &r.SessionID,
		&r.ExecutionID, &r.Title, &r.Status, &r.DataJSON, &r.Version, &r.Origin, &created, &updated, &deleted); err != nil {
		return nil, err
	}
	r.CreatedAt, r.UpdatedAt, r.DeletedAt = parseTS(created), parseTS(updated), parseTSPtr(deleted)
	return &r, nil
}

func validateRecord(r *workspace.Record) error {
	if r == nil || !workspace.ValidKind(r.Kind) {
		return fmt.Errorf("%w: unknown record kind", workspace.ErrInvalid)
	}
	if strings.TrimSpace(r.ID) == "" {
		return fmt.Errorf("%w: record id is required", workspace.ErrInvalid)
	}
	var obj map[string]any
	if err := json.Unmarshal([]byte(r.DataJSON), &obj); err != nil {
		return fmt.Errorf("%w: data_json must be a JSON object: %v", workspace.ErrInvalid, err)
	}
	return nil
}

func getRecordTx(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, kind, id string) (*workspace.Record, error) {
	r, err := scanRecord(q.QueryRowContext(ctx, `SELECT `+recordCols+` FROM workspace_records WHERE kind = ? AND id = ?`, kind, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, workspace.ErrNotFound
	}
	return r, err
}

func sameRecordContent(a, b *workspace.Record) bool {
	return a.ProjectID == b.ProjectID && a.IntentID == b.IntentID && a.WorkItemID == b.WorkItemID &&
		a.ExperimentID == b.ExperimentID && a.SessionID == b.SessionID && a.ExecutionID == b.ExecutionID &&
		a.Title == b.Title && a.Status == b.Status && a.DataJSON == b.DataJSON
}

// PutRecord creates a record or stores a new version of it. A put that
// changes nothing returns the record unchanged. expectedVersion > 0 makes the
// put fail with ErrVersionConflict unless it is the current version.
func (s *WorkspaceStore) PutRecord(ctx context.Context, r *workspace.Record, expectedVersion int64, changedBy string) (*workspace.Record, error) {
	ctx, end := s.span(ctx, "put_record")
	defer end()
	if err := validateRecord(r); err != nil {
		return nil, err
	}
	var out *workspace.Record
	err := withTx(ctx, s.db, func(tx *sql.Tx) error {
		var err error
		out, _, err = s.putRecordTx(ctx, tx, r, expectedVersion, changedBy, upsertRecord)
		return err
	})
	return out, err
}

type recordWriteMode int

const (
	upsertRecord recordWriteMode = iota
	insertMissingRecord
)

// putRecordTx reports whether it wrote anything.
func (s *WorkspaceStore) putRecordTx(ctx context.Context, tx *sql.Tx, r *workspace.Record, expectedVersion int64, changedBy string, mode recordWriteMode) (*workspace.Record, bool, error) {
	now := s.ts()
	cur, err := getRecordTx(ctx, tx, r.Kind, r.ID)
	switch {
	case errors.Is(err, workspace.ErrNotFound):
		if expectedVersion > 0 {
			return nil, false, fmt.Errorf("%w: %s %s does not exist", workspace.ErrVersionConflict, r.Kind, r.ID)
		}
		origin := r.Origin
		if origin == "" {
			origin = "live"
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO workspace_records(`+recordCols+`)
			VALUES (?,?,?,?,?,?,?,?,?,?,?,1,?,?,?,NULL)`,
			r.Kind, r.ID, r.ProjectID, r.IntentID, r.WorkItemID, r.ExperimentID, r.SessionID, r.ExecutionID,
			r.Title, r.Status, r.DataJSON, origin, now, now); err != nil {
			return nil, false, err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO workspace_record_versions(kind, id, version, data_json, deleted, changed_by, changed_at)
			VALUES (?,?,1,?,0,?,?)`, r.Kind, r.ID, r.DataJSON, changedBy, now); err != nil {
			return nil, false, err
		}
	case err != nil:
		return nil, false, err
	case mode == insertMissingRecord:
		// Legacy snapshots have no backend base version. Even version 1 may
		// belong to a different client. A soft delete also owns its ID.
		return cur, false, nil
	default:
		if expectedVersion > 0 && expectedVersion != cur.Version {
			return nil, false, fmt.Errorf("%w: %s %s is at version %d, not %d", workspace.ErrVersionConflict, r.Kind, r.ID, cur.Version, expectedVersion)
		}
		if cur.DeletedAt == nil && sameRecordContent(cur, r) {
			return cur, false, nil
		}
		v := cur.Version + 1
		origin := cur.Origin
		if r.Origin != "" {
			origin = r.Origin
		}
		if _, err := tx.ExecContext(ctx, `UPDATE workspace_records SET project_id=?, intent_id=?, work_item_id=?,
			experiment_id=?, session_id=?, execution_id=?, title=?, status=?, data_json=?, version=?, origin=?,
			updated_at=?, deleted_at=NULL WHERE kind=? AND id=?`,
			r.ProjectID, r.IntentID, r.WorkItemID, r.ExperimentID, r.SessionID, r.ExecutionID, r.Title, r.Status,
			r.DataJSON, v, origin, now, r.Kind, r.ID); err != nil {
			return nil, false, err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO workspace_record_versions(kind, id, version, data_json, deleted, changed_by, changed_at)
			VALUES (?,?,?,?,0,?,?)`, r.Kind, r.ID, v, r.DataJSON, changedBy, now); err != nil {
			return nil, false, err
		}
	}
	out, err := getRecordTx(ctx, tx, r.Kind, r.ID)
	return out, true, err
}

// GetRecord returns a record, deleted or not.
func (s *WorkspaceStore) GetRecord(ctx context.Context, kind, id string) (*workspace.Record, error) {
	ctx, end := s.span(ctx, "get_record")
	defer end()
	return getRecordTx(ctx, s.db, kind, id)
}

// ListRecords returns records matching f, most recently updated first.
func (s *WorkspaceStore) ListRecords(ctx context.Context, f workspace.RecordFilter) ([]*workspace.Record, error) {
	ctx, end := s.span(ctx, "list_records")
	defer end()
	var where []string
	var args []any
	for _, c := range []struct {
		col, val string
	}{{"kind", f.Kind}, {"project_id", f.ProjectID}, {"intent_id", f.IntentID}, {"work_item_id", f.WorkItemID},
		{"experiment_id", f.ExperimentID}, {"session_id", f.SessionID}} {
		if c.val != "" {
			where = append(where, c.col+" = ?")
			args = append(args, c.val)
		}
	}
	if !f.IncludeDeleted {
		where = append(where, "deleted_at IS NULL")
	}
	q := `SELECT ` + recordCols + ` FROM workspace_records`
	if len(where) > 0 {
		// #nosec G202 -- where contains fixed record column predicates. All filter and pagination values are bound.
		q += " WHERE " + strings.Join(where, " AND ")
	}
	q += " ORDER BY updated_at DESC, kind, id"
	if f.Limit > 0 {
		q += " LIMIT ? OFFSET ?"
		args = append(args, f.Limit, max(f.Offset, 0))
	}
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []*workspace.Record
	for rows.Next() {
		r, err := scanRecord(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// DeleteRecord marks a record deleted and records that as a new version.
// The row and its history stay.
func (s *WorkspaceStore) DeleteRecord(ctx context.Context, kind, id, changedBy string) (*workspace.Record, error) {
	ctx, end := s.span(ctx, "delete_record")
	defer end()
	var out *workspace.Record
	err := withTx(ctx, s.db, func(tx *sql.Tx) error {
		cur, err := getRecordTx(ctx, tx, kind, id)
		if err != nil {
			return err
		}
		if cur.DeletedAt != nil {
			out = cur
			return nil
		}
		now := s.ts()
		v := cur.Version + 1
		if _, err := tx.ExecContext(ctx, `UPDATE workspace_records SET version=?, updated_at=?, deleted_at=? WHERE kind=? AND id=?`,
			v, now, now, kind, id); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO workspace_record_versions(kind, id, version, data_json, deleted, changed_by, changed_at)
			VALUES (?,?,?,?,1,?,?)`, kind, id, v, cur.DataJSON, changedBy, now); err != nil {
			return err
		}
		out, err = getRecordTx(ctx, tx, kind, id)
		return err
	})
	return out, err
}

// RecordHistory returns every version of a record, oldest first.
func (s *WorkspaceStore) RecordHistory(ctx context.Context, kind, id string) ([]*workspace.RecordVersion, error) {
	ctx, end := s.span(ctx, "record_history")
	defer end()
	rows, err := s.db.QueryContext(ctx, `SELECT kind, id, version, data_json, deleted, changed_by, changed_at
		FROM workspace_record_versions WHERE kind = ? AND id = ? ORDER BY version`, kind, id)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []*workspace.RecordVersion
	for rows.Next() {
		var v workspace.RecordVersion
		var at string
		if err := rows.Scan(&v.Kind, &v.ID, &v.Version, &v.DataJSON, &v.Deleted, &v.ChangedBy, &at); err != nil {
			return nil, err
		}
		v.ChangedAt = parseTS(at)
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

// ---------------------------------------------------------------- UI state

// PutUIState stores one client state value (a JSON value).
func (s *WorkspaceStore) PutUIState(ctx context.Context, st *workspace.UIState) (*workspace.UIState, error) {
	ctx, end := s.span(ctx, "put_ui_state")
	defer end()
	if st == nil || st.Scope == "" || st.Key == "" {
		return nil, fmt.Errorf("%w: scope and key are required", workspace.ErrInvalid)
	}
	if !json.Valid([]byte(st.ValueJSON)) {
		return nil, fmt.Errorf("%w: value_json must be JSON", workspace.ErrInvalid)
	}
	now := s.ts()
	if _, err := s.db.ExecContext(ctx, `INSERT INTO ui_state(scope, key, value_json, updated_at) VALUES (?,?,?,?)
		ON CONFLICT(scope, key) DO UPDATE SET value_json = excluded.value_json, updated_at = excluded.updated_at`,
		st.Scope, st.Key, st.ValueJSON, now); err != nil {
		return nil, err
	}
	return &workspace.UIState{Scope: st.Scope, Key: st.Key, ValueJSON: st.ValueJSON, UpdatedAt: parseTS(now)}, nil
}

// ListUIState returns the values in a scope (all scopes when scope is empty).
func (s *WorkspaceStore) ListUIState(ctx context.Context, scope string) ([]*workspace.UIState, error) {
	ctx, end := s.span(ctx, "list_ui_state")
	defer end()
	q := `SELECT scope, key, value_json, updated_at FROM ui_state`
	var args []any
	if scope != "" {
		q += ` WHERE scope = ?`
		args = append(args, scope)
	}
	rows, err := s.db.QueryContext(ctx, q+` ORDER BY scope, key`, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []*workspace.UIState
	for rows.Next() {
		var v workspace.UIState
		var at string
		if err := rows.Scan(&v.Scope, &v.Key, &v.ValueJSON, &at); err != nil {
			return nil, err
		}
		v.UpdatedAt = parseTS(at)
		out = append(out, &v)
	}
	return out, rows.Err()
}

// DeleteUIState removes one client state value.
func (s *WorkspaceStore) DeleteUIState(ctx context.Context, scope, key string) error {
	ctx, end := s.span(ctx, "delete_ui_state")
	defer end()
	_, err := s.db.ExecContext(ctx, `DELETE FROM ui_state WHERE scope = ? AND key = ?`, scope, key)
	return err
}

// ---------------------------------------------------------------- imports

func ensureMergeTables(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx, `
		CREATE TABLE IF NOT EXISTS _merge_sources(source TEXT, file TEXT, sha256 TEXT, id_offset INTEGER, rows_json TEXT);`)
	return err
}

// importedBefore returns the counts recorded for source, if it was imported.
func importedBefore(ctx context.Context, tx *sql.Tx, source string) (map[string]int, bool, error) {
	var rows sql.NullString
	err := tx.QueryRowContext(ctx, `SELECT rows_json FROM _merge_sources WHERE source = ?`, source).Scan(&rows)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	counts := map[string]int{}
	_ = json.Unmarshal([]byte(rows.String), &counts)
	return counts, true, nil
}

func recordImport(ctx context.Context, tx *sql.Tx, source, file, sum string, counts map[string]int) error {
	b, _ := json.Marshal(counts)
	_, err := tx.ExecContext(ctx, `INSERT INTO _merge_sources(source, file, sha256, id_offset, rows_json) VALUES (?,?,?,0,?)`,
		source, file, sum, string(b))
	return err
}

func desktopStateSHA(files map[string][]byte, localStorage map[string]string) string {
	h := sha256.New()
	names := make([]string, 0, len(files))
	for n := range files {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		_, _ = fmt.Fprintf(h, "file\x00%s\x00%d\x00", n, len(files[n]))
		h.Write(files[n])
	}
	keys := make([]string, 0, len(localStorage))
	for k := range localStorage {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		_, _ = fmt.Fprintf(h, "ls\x00%s\x00%d\x00%s", k, len(localStorage[k]), localStorage[k])
	}
	return hex.EncodeToString(h.Sum(nil))
}

// ImportDesktopState stores Loom Desktop's local files and localStorage in
// one transaction. Only missing records and UI keys are inserted, even when
// changes to localStorage or files produce a new snapshot hash. Existing
// records retain their history and deletion state. Desktop's install_id becomes this
// installation's identity unless one is already set, in which case it is kept
// as desktop_install_id.
func (s *WorkspaceStore) ImportDesktopState(ctx context.Context, files map[string][]byte, localStorage map[string]string) (*workspace.ImportResult, error) {
	ctx, end := s.span(ctx, "import_desktop_state")
	defer end()
	parsed, err := workspace.ParseDesktopState(files, localStorage)
	if err != nil {
		return nil, err
	}
	sum := desktopStateSHA(files, localStorage)
	source := "desktop:" + sum
	res := &workspace.ImportResult{Counts: map[string]int{}, SourceSHA256: sum}
	err = withTx(ctx, s.db, func(tx *sql.Tx) error {
		if err := ensureMergeTables(ctx, tx); err != nil {
			return err
		}
		if counts, done, err := importedBefore(ctx, tx, source); err != nil || done {
			res.Counts, res.AlreadyImported = counts, done
			return err
		}
		for _, r := range parsed.Records {
			r.Origin = "import:" + sum
			cur, wrote, err := s.putRecordTx(ctx, tx, r, 0, "import:desktop", insertMissingRecord)
			if err != nil {
				return fmt.Errorf("%s %s: %w", r.Kind, r.ID, err)
			}
			switch {
			case wrote:
				res.Counts[r.Kind]++
			case cur.DeletedAt != nil:
				res.Counts[r.Kind+"_skipped_deleted"]++
			case sameRecordContent(cur, r):
				res.Counts[r.Kind+"_unchanged"]++
			default:
				res.Counts[r.Kind+"_skipped_existing"]++
			}
		}
		now := s.ts()
		for _, u := range parsed.UIState {
			result, err := tx.ExecContext(ctx, `INSERT INTO ui_state(scope, key, value_json, updated_at) VALUES (?,?,?,?)
				ON CONFLICT(scope, key) DO NOTHING`, u.Scope, u.Key, u.ValueJSON, now)
			if err != nil {
				return err
			}
			n, err := result.RowsAffected()
			if err != nil {
				return err
			}
			if n == 0 {
				res.Counts["ui_state_skipped_existing"]++
			} else {
				res.Counts["ui_state"]++
			}
		}
		if parsed.InstallID != "" {
			var existing string
			err := tx.QueryRowContext(ctx, `SELECT value FROM installation WHERE key = 'install_id'`).Scan(&existing)
			switch {
			case errors.Is(err, sql.ErrNoRows):
				if _, err := tx.ExecContext(ctx, `INSERT INTO installation(key, value, updated_at) VALUES ('install_id', ?, ?), ('created_at', ?, ?)
					ON CONFLICT(key) DO NOTHING`, parsed.InstallID, now, now, now); err != nil {
					return err
				}
				res.Counts["install_id"] = 1
			case err != nil:
				return err
			case existing != parsed.InstallID:
				if _, err := tx.ExecContext(ctx, `INSERT INTO installation(key, value, updated_at) VALUES ('desktop_install_id', ?, ?)
					ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at`, parsed.InstallID, now); err != nil {
					return err
				}
				res.Counts["desktop_install_id"] = 1
			}
		}
		names := make([]string, 0, len(files))
		for n := range files {
			names = append(names, n)
		}
		sort.Strings(names)
		return recordImport(ctx, tx, source, strings.Join(names, ","), sum, res.Counts)
	})
	if err != nil {
		return nil, err
	}
	return res, nil
}
