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
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"

	"github.com/teradata-labs/loom/internal/sqlitedriver"
)

// LegacySource is a database file that older Loom versions kept beside the
// main database (hitl.db, scheduler.db, loom.db.tools, observability.db).
type LegacySource struct {
	Label string // short name recorded as the row origin, e.g. "hitl.db"
	Path  string
}

// TableConsolidation counts what happened to one legacy table.
type TableConsolidation struct {
	Rows       int // rows in the legacy table
	Inserted   int // rows copied into the main database
	Identical  int // rows the main database already held unchanged
	Superseded int // rows whose key the main database holds with other content; kept in _merge_superseded_rows
}

// SourceConsolidation reports one legacy file.
type SourceConsolidation struct {
	Source    LegacySource
	Tables    map[string]TableConsolidation
	Removed   bool  // the legacy file (and its -wal/-shm) was deleted
	RemoveErr error // set when verification passed but deletion failed
}

// ConsolidateOptions controls ConsolidateLegacy.
type ConsolidateOptions struct {
	// DryRun reports which legacy files exist without changing anything.
	DryRun bool
	// KeepLegacy leaves the legacy files in place after a verified import.
	KeepLegacy bool
}

// ConsolidateLegacy folds each legacy database file into the main database at
// mainPath, so one file holds all of Loom's data.
//
// For every legacy file that exists: tables, indexes, triggers and FTS5 tables
// the main database lacks are created from the legacy file's own DDL; every
// row is copied with INSERT OR IGNORE; a row whose primary key the main
// database already holds with different content is kept as JSON in
// _merge_superseded_rows instead of overwriting the main row. The import of
// one file is a single transaction and is recorded in _merge_sources with the
// file's SHA-256. Only when every legacy row is verified present (unchanged or
// recorded as superseded) is the legacy file deleted, unless KeepLegacy is set.
// Running it again after a partial run is safe: nothing is duplicated.
func ConsolidateLegacy(ctx context.Context, mainPath string, sources []LegacySource, opts ConsolidateOptions) ([]SourceConsolidation, error) {
	var present []LegacySource
	for _, s := range sources {
		if s.Path == "" || samePath(s.Path, mainPath) {
			continue
		}
		if st, err := os.Stat(s.Path); err == nil && st.Mode().IsRegular() {
			present = append(present, s)
		}
	}
	if len(present) == 0 {
		return nil, nil
	}
	if opts.DryRun {
		out := make([]SourceConsolidation, 0, len(present))
		for _, s := range present {
			out = append(out, SourceConsolidation{Source: s})
		}
		return out, nil
	}

	if dir := filepath.Dir(mainPath); dir != "" {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			return nil, fmt.Errorf("create database directory: %w", err)
		}
	}
	db, err := sql.Open("sqlite3", sqlitedriver.DSN(mainPath, sqlitedriver.Options{BusyTimeoutMS: 5000, WAL: true}))
	if err != nil {
		return nil, fmt.Errorf("open main database: %w", err)
	}
	defer func() { _ = db.Close() }()
	conn, err := db.Conn(ctx)
	if err != nil {
		return nil, fmt.Errorf("open main database: %w", err)
	}
	defer func() { _ = conn.Close() }()

	if _, err := conn.ExecContext(ctx, `
		CREATE TABLE IF NOT EXISTS _merge_sources(source TEXT, file TEXT, sha256 TEXT, id_offset INTEGER, rows_json TEXT);
		CREATE TABLE IF NOT EXISTS _merge_superseded_rows(tbl TEXT, pk TEXT, source TEXT, kept_from TEXT, row_json TEXT);`); err != nil {
		return nil, fmt.Errorf("create merge record tables: %w", err)
	}

	var results []SourceConsolidation
	for _, s := range present {
		res, err := consolidateOne(ctx, conn, s)
		if err != nil {
			return results, fmt.Errorf("consolidate %s: %w", s.Path, err)
		}
		if !opts.KeepLegacy {
			res.RemoveErr = removeSQLiteFile(s.Path)
			res.Removed = res.RemoveErr == nil
		}
		results = append(results, res)
	}
	return results, nil
}

func consolidateOne(ctx context.Context, conn *sql.Conn, s LegacySource) (SourceConsolidation, error) {
	res := SourceConsolidation{Source: s, Tables: map[string]TableConsolidation{}}
	fileSum, err := fileSHA256(s.Path)
	if err != nil {
		return res, err
	}
	walSum, _ := fileSHA256(s.Path + "-wal")

	if _, err := conn.ExecContext(ctx, `ATTACH DATABASE ? AS legacy`, s.Path); err != nil {
		return res, fmt.Errorf("attach: %w", err)
	}
	defer func() { _, _ = conn.ExecContext(context.Background(), `DETACH DATABASE legacy`) }()

	objs, err := legacyObjects(ctx, conn)
	if err != nil {
		return res, err
	}

	if _, err := conn.ExecContext(ctx, `BEGIN IMMEDIATE`); err != nil {
		return res, fmt.Errorf("begin: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = conn.ExecContext(context.Background(), `ROLLBACK`)
		}
	}()

	// Create what the main database lacks: tables first, then indexes and
	// triggers (which need their tables), from the legacy file's own DDL.
	for _, kind := range []string{"table", "index", "trigger"} {
		for _, o := range objs.all {
			if o.typ != kind || objs.shadow[o.name] {
				continue
			}
			exists, err := mainHas(ctx, conn, o.name)
			if err != nil {
				return res, err
			}
			if exists {
				continue
			}
			if _, err := conn.ExecContext(ctx, o.sql); err != nil {
				return res, fmt.Errorf("create %s %s: %w", o.typ, o.name, err)
			}
		}
	}

	for _, t := range objs.dataTables() {
		tr, err := copyTable(ctx, conn, t, s.Label)
		if err != nil {
			return res, fmt.Errorf("table %s: %w", t, err)
		}
		res.Tables[t] = tr
	}

	stats, _ := json.Marshal(res.Tables)
	sums, _ := json.Marshal(map[string]string{"db": fileSum, "wal": walSum})
	// One record per source (some databases declare source UNIQUE). A re-run
	// of the same file leaves the first record, which holds the real counts;
	// a changed file updates it.
	var recordedSums sql.NullString
	err = conn.QueryRowContext(ctx, `SELECT sha256 FROM _merge_sources WHERE source = ?`, "legacy:"+s.Label).Scan(&recordedSums)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		_, err = conn.ExecContext(ctx,
			`INSERT INTO _merge_sources(source, file, sha256, id_offset, rows_json) VALUES(?,?,?,0,?)`,
			"legacy:"+s.Label, s.Path, string(sums), string(stats))
	case err == nil && recordedSums.String != string(sums):
		_, err = conn.ExecContext(ctx,
			`UPDATE _merge_sources SET file = ?, sha256 = ?, rows_json = ? WHERE source = ?`,
			s.Path, string(sums), string(stats), "legacy:"+s.Label)
	}
	if err != nil {
		return res, fmt.Errorf("record source: %w", err)
	}

	// Verify before committing: every legacy row is in main unchanged or
	// recorded as superseded from this source.
	for _, t := range objs.dataTables() {
		missing, err := unpreservedRows(ctx, conn, t, s.Label)
		if err != nil {
			return res, fmt.Errorf("verify %s: %w", t, err)
		}
		if missing != 0 {
			return res, fmt.Errorf("verify %s: %d legacy rows not preserved", t, missing)
		}
	}

	if _, err := conn.ExecContext(ctx, `COMMIT`); err != nil {
		return res, fmt.Errorf("commit: %w", err)
	}
	committed = true
	return res, nil
}

type sqliteObject struct{ typ, name, tbl, sql string }

type legacySchema struct {
	all     []sqliteObject
	virtual map[string]bool // FTS5 and other virtual tables
	shadow  map[string]bool // their shadow tables, created by the virtual table itself
}

// dataTables are the ordinary tables whose rows are copied. Virtual tables are
// filled by the triggers created alongside them (or rebuilt by their owner).
func (s legacySchema) dataTables() []string {
	var out []string
	for _, o := range s.all {
		if o.typ == "table" && !s.virtual[o.name] && !s.shadow[o.name] {
			out = append(out, o.name)
		}
	}
	sort.Strings(out)
	return out
}

func legacyObjects(ctx context.Context, conn *sql.Conn) (legacySchema, error) {
	rows, err := conn.QueryContext(ctx, `SELECT type, name, tbl_name, sql FROM legacy.sqlite_master
		WHERE sql IS NOT NULL AND name NOT LIKE 'sqlite\_%' ESCAPE '\' ORDER BY rowid`)
	if err != nil {
		return legacySchema{}, fmt.Errorf("read legacy schema: %w", err)
	}
	defer func() { _ = rows.Close() }()
	s := legacySchema{virtual: map[string]bool{}, shadow: map[string]bool{}}
	for rows.Next() {
		var o sqliteObject
		if err := rows.Scan(&o.typ, &o.name, &o.tbl, &o.sql); err != nil {
			return s, err
		}
		if o.typ == "table" && strings.HasPrefix(strings.ToUpper(strings.TrimSpace(o.sql)), "CREATE VIRTUAL TABLE") {
			s.virtual[o.name] = true
		}
		s.all = append(s.all, o)
	}
	if err := rows.Err(); err != nil {
		return s, err
	}
	for v := range s.virtual {
		for _, suffix := range []string{"_data", "_idx", "_docsize", "_config", "_content"} {
			s.shadow[v+suffix] = true
		}
	}
	return s, nil
}

func mainHas(ctx context.Context, conn *sql.Conn, name string) (bool, error) {
	var n int
	if err := conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM main.sqlite_master WHERE name = ?`, name).Scan(&n); err != nil {
		return false, err
	}
	return n > 0, nil
}

type tableColumns struct {
	common []string // columns both copies have, in legacy order
	pk     []string // the main table's primary key (all common columns if it has none)
}

func columnsOf(ctx context.Context, conn *sql.Conn, schema, table string) ([]string, map[string]int, error) {
	rows, err := conn.QueryContext(ctx, fmt.Sprintf(`PRAGMA %s.table_info(%s)`, schema, quoteIdent(table)))
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = rows.Close() }()
	var cols []string
	pk := map[string]int{}
	for rows.Next() {
		var (
			cid           int
			name, typ     string
			notnull, pkNo int
			dflt          sql.NullString
		)
		if err := rows.Scan(&cid, &name, &typ, &notnull, &dflt, &pkNo); err != nil {
			return nil, nil, err
		}
		cols = append(cols, name)
		if pkNo > 0 {
			pk[name] = pkNo
		}
	}
	return cols, pk, rows.Err()
}

func tableShape(ctx context.Context, conn *sql.Conn, table string) (tableColumns, error) {
	legacyCols, _, err := columnsOf(ctx, conn, "legacy", table)
	if err != nil {
		return tableColumns{}, err
	}
	mainCols, mainPK, err := columnsOf(ctx, conn, "main", table)
	if err != nil {
		return tableColumns{}, err
	}
	inMain := map[string]bool{}
	for _, c := range mainCols {
		inMain[c] = true
	}
	var tc tableColumns
	for _, c := range legacyCols {
		if inMain[c] {
			tc.common = append(tc.common, c)
		}
	}
	pkCols := make([]string, 0, len(mainPK))
	for c := range mainPK {
		pkCols = append(pkCols, c)
	}
	sort.Slice(pkCols, func(i, j int) bool { return mainPK[pkCols[i]] < mainPK[pkCols[j]] })
	tc.pk = pkCols
	if len(tc.pk) == 0 {
		tc.pk = tc.common
	}
	return tc, nil
}

func copyTable(ctx context.Context, conn *sql.Conn, table, label string) (TableConsolidation, error) {
	var tr TableConsolidation
	if err := addMissingColumns(ctx, conn, table); err != nil {
		return tr, err
	}
	tc, err := tableShape(ctx, conn, table)
	if err != nil {
		return tr, err
	}
	if len(tc.common) == 0 {
		return tr, fmt.Errorf("no columns in common with the main table")
	}
	q := quoteIdent(table)
	cols := joinIdents(tc.common)
	if err := conn.QueryRowContext(ctx, fmt.Sprintf(`SELECT COUNT(*) FROM legacy.%s`, q)).Scan(&tr.Rows); err != nil {
		return tr, err
	}

	// Rows main already holds unchanged.
	if err := conn.QueryRowContext(ctx, fmt.Sprintf(
		`SELECT COUNT(*) FROM (SELECT %[1]s FROM legacy.%[2]s INTERSECT SELECT %[1]s FROM main.%[2]s)`, cols, q),
	).Scan(&tr.Identical); err != nil {
		return tr, err
	}

	res, err := conn.ExecContext(ctx, fmt.Sprintf(
		`INSERT OR IGNORE INTO main.%[2]s(%[1]s) SELECT %[1]s FROM legacy.%[2]s`, cols, q))
	if err != nil {
		return tr, fmt.Errorf("copy rows: %w", err)
	}
	n, _ := res.RowsAffected()
	tr.Inserted = int(n)

	// Rows the main database refused because it holds their key (or another
	// unique value) with other content: main's row stays and the legacy row is
	// recorded, so nothing is lost.
	divergent, err := divergentRows(ctx, conn, table, tc)
	if err != nil {
		return tr, err
	}
	for _, d := range divergent {
		res, err := conn.ExecContext(ctx, `
			INSERT INTO _merge_superseded_rows(tbl, pk, source, kept_from, row_json)
			SELECT ?, ?, ?, 'main', ?
			WHERE NOT EXISTS (SELECT 1 FROM _merge_superseded_rows WHERE tbl = ? AND source = ? AND row_json = ?)`,
			table, d.pk, "legacy:"+label, d.row, table, "legacy:"+label, d.row)
		if err != nil {
			return tr, fmt.Errorf("record superseded row: %w", err)
		}
		n, _ := res.RowsAffected()
		tr.Superseded += int(n)
	}
	return tr, nil
}

// addMissingColumns adds to the main table any column the legacy table has
// and main lacks, so no legacy value is dropped.
func addMissingColumns(ctx context.Context, conn *sql.Conn, table string) error {
	mainCols, _, err := columnsOf(ctx, conn, "main", table)
	if err != nil {
		return err
	}
	have := map[string]bool{}
	for _, c := range mainCols {
		have[strings.ToLower(c)] = true
	}
	rows, err := conn.QueryContext(ctx, fmt.Sprintf(`PRAGMA legacy.table_info(%s)`, quoteIdent(table)))
	if err != nil {
		return err
	}
	type column struct{ name, typ string }
	var add []column
	for rows.Next() {
		var (
			cid           int
			name, typ     string
			notnull, pkNo int
			dflt          sql.NullString
		)
		if err := rows.Scan(&cid, &name, &typ, &notnull, &dflt, &pkNo); err != nil {
			_ = rows.Close()
			return err
		}
		if !have[strings.ToLower(name)] {
			add = append(add, column{name, typ})
		}
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, c := range add {
		if _, err := conn.ExecContext(ctx, fmt.Sprintf(`ALTER TABLE main.%s ADD COLUMN %s %s`,
			quoteIdent(table), quoteIdent(c.name), c.typ)); err != nil {
			return fmt.Errorf("add column %s: %w", c.name, err)
		}
	}
	return nil
}

// unpreservedRows counts legacy rows that are neither in main unchanged nor
// recorded in _merge_superseded_rows for this source.
// unpreservedRows counts legacy rows that are neither in main unchanged nor
// recorded in _merge_superseded_rows for this source.
func unpreservedRows(ctx context.Context, conn *sql.Conn, table, label string) (int, error) {
	tc, err := tableShape(ctx, conn, table)
	if err != nil {
		return 0, err
	}
	divergent, err := divergentRows(ctx, conn, table, tc)
	if err != nil {
		return 0, err
	}
	missing := 0
	for _, d := range divergent {
		var n int
		if err := conn.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM _merge_superseded_rows WHERE tbl = ? AND source = ? AND row_json = ?`,
			table, "legacy:"+label, d.row).Scan(&n); err != nil {
			return 0, err
		}
		if n == 0 {
			missing++
		}
	}
	return missing, nil
}

type recordedRow struct{ pk, row string }

// divergentRows returns, as JSON, the legacy rows the main database does not
// hold unchanged. Values are read through a CASE so the driver returns raw
// SQLite values (no datetime conversion); BLOBs, which JSON cannot hold, are
// written as SQLite blob literals (x'...') so the bytes are kept.
func divergentRows(ctx context.Context, conn *sql.Conn, table string, tc tableColumns) ([]recordedRow, error) {
	cols := joinIdents(tc.common)
	exprs := make([]string, len(tc.common))
	for i, c := range tc.common {
		exprs[i] = fmt.Sprintf(`CASE WHEN typeof(d.%[1]s) = 'blob' THEN 'x''' || hex(d.%[1]s) || '''' ELSE d.%[1]s END`, quoteIdent(c))
	}
	rows, err := conn.QueryContext(ctx, fmt.Sprintf(
		`SELECT %[3]s FROM (SELECT %[1]s FROM legacy.%[2]s EXCEPT SELECT %[1]s FROM main.%[2]s) d`,
		cols, quoteIdent(table), strings.Join(exprs, ", ")))
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	pos := map[string]int{}
	for i, c := range tc.common {
		pos[c] = i
	}
	var out []recordedRow
	for rows.Next() {
		vals := make([]any, len(tc.common))
		ptrs := make([]any, len(vals))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, err
		}
		var b strings.Builder
		b.WriteByte('{')
		for i, c := range tc.common {
			if i > 0 {
				b.WriteByte(',')
			}
			k, _ := json.Marshal(c)
			v, err := json.Marshal(jsonable(vals[i]))
			if err != nil {
				return nil, err
			}
			b.Write(k)
			b.WriteByte(':')
			b.Write(v)
		}
		b.WriteByte('}')
		pk := make([]any, len(tc.pk))
		for i, c := range tc.pk {
			if j, ok := pos[c]; ok {
				pk[i] = jsonable(vals[j])
			}
		}
		pkJSON, err := json.Marshal(pk)
		if err != nil {
			return nil, err
		}
		out = append(out, recordedRow{pk: string(pkJSON), row: b.String()})
	}
	return out, rows.Err()
}

func jsonable(v any) any {
	if b, ok := v.([]byte); ok {
		return string(b)
	}
	return v
}

func quoteIdent(s string) string { return `"` + strings.ReplaceAll(s, `"`, `""`) + `"` }

func joinIdents(cols []string) string {
	q := make([]string, len(cols))
	for i, c := range cols {
		q[i] = quoteIdent(c)
	}
	return strings.Join(q, ", ")
}

func fileSHA256(path string) (string, error) {
	f, err := os.Open(path) // #nosec G304 -- path is a Loom database file chosen by the caller
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func removeSQLiteFile(path string) error {
	var errs []error
	for _, p := range []string{path, path + "-wal", path + "-shm", path + "-journal"} {
		if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func samePath(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	aa, errA := filepath.Abs(a)
	bb, errB := filepath.Abs(b)
	if errA != nil || errB != nil {
		aa, bb = filepath.Clean(a), filepath.Clean(b)
	}
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		return strings.EqualFold(aa, bb)
	}
	return aa == bb
}
