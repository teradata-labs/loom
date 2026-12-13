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
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/teradata-labs/loom/internal/sqlitedriver"
)

func openTestDB(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite3", sqlitedriver.DSN(path, sqlitedriver.Options{BusyTimeoutMS: 5000}))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func execAll(t *testing.T, db *sql.DB, stmts ...string) {
	t.Helper()
	for _, s := range stmts {
		_, err := db.Exec(s)
		require.NoError(t, err, s)
	}
}

// A legacy tool-registry file with an external-content FTS5 table and sync triggers.
func writeLegacyTools(t *testing.T, path string) {
	t.Helper()
	db := openTestDB(t, path)
	execAll(t, db,
		`CREATE TABLE tools (id TEXT PRIMARY KEY, name TEXT NOT NULL, description TEXT NOT NULL)`,
		`CREATE VIRTUAL TABLE tools_fts USING fts5(name, description, content='tools', content_rowid='rowid')`,
		`CREATE TRIGGER tools_ai AFTER INSERT ON tools BEGIN
			INSERT INTO tools_fts(rowid, name, description) VALUES (new.rowid, new.name, new.description); END`,
		`CREATE INDEX idx_tools_name ON tools(name)`,
		`INSERT INTO tools VALUES ('builtin:http', 'http_request', 'Makes HTTP requests')`,
		`INSERT INTO tools VALUES ('builtin:search', 'web_search', 'Searches the web')`,
	)
	require.NoError(t, db.Close())
}

func TestConsolidateLegacy_CreatesSchemaCopiesRowsAndRemovesFile(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	mainPath := filepath.Join(dir, "loom.db")
	legacyPath := filepath.Join(dir, "loom.db.tools")
	writeLegacyTools(t, legacyPath)

	res, err := ConsolidateLegacy(ctx, mainPath, []LegacySource{{Label: "loom.db.tools", Path: legacyPath}}, ConsolidateOptions{})
	require.NoError(t, err)
	require.Len(t, res, 1)
	assert.True(t, res[0].Removed)
	assert.Equal(t, TableConsolidation{Rows: 2, Inserted: 2}, res[0].Tables["tools"])
	_, statErr := os.Stat(legacyPath)
	assert.True(t, os.IsNotExist(statErr), "legacy file should be removed after a verified import")

	db := openTestDB(t, mainPath)
	var n int
	require.NoError(t, db.QueryRow(`SELECT COUNT(*) FROM tools`).Scan(&n))
	assert.Equal(t, 2, n)
	// The FTS table and its trigger came across, and the copied rows are searchable.
	require.NoError(t, db.QueryRow(`SELECT COUNT(*) FROM tools_fts WHERE tools_fts MATCH 'web'`).Scan(&n))
	assert.Equal(t, 1, n)
	require.NoError(t, db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE name = 'idx_tools_name'`).Scan(&n))
	assert.Equal(t, 1, n)
	// New rows written to main keep the index in sync.
	execAll(t, db, `INSERT INTO tools VALUES ('builtin:shell', 'shell_execute', 'Runs shell commands')`)
	require.NoError(t, db.QueryRow(`SELECT COUNT(*) FROM tools_fts WHERE tools_fts MATCH 'shell'`).Scan(&n))
	assert.Equal(t, 1, n)
	// The import is recorded with the file's hash.
	var src, sums string
	require.NoError(t, db.QueryRow(`SELECT source, sha256 FROM _merge_sources`).Scan(&src, &sums))
	assert.Equal(t, "legacy:loom.db.tools", src)
	assert.Contains(t, sums, `"db":"`)
}

func TestConsolidateLegacy_KeepsMainRowAndRecordsConflictingLegacyRow(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	mainPath := filepath.Join(dir, "loom.db")
	legacyPath := filepath.Join(dir, "hitl.db")

	m := openTestDB(t, mainPath)
	execAll(t, m,
		`CREATE TABLE human_requests (id TEXT PRIMARY KEY, question TEXT, status TEXT)`,
		`INSERT INTO human_requests VALUES ('r1', 'Deploy?', 'approved')`,
		`INSERT INTO human_requests VALUES ('r2', 'Delete?', 'pending')`,
	)
	require.NoError(t, m.Close())

	l := openTestDB(t, legacyPath)
	execAll(t, l,
		// The legacy table has a column main lacks.
		`CREATE TABLE human_requests (id TEXT PRIMARY KEY, question TEXT, status TEXT, task_id TEXT, payload BLOB)`,
		`INSERT INTO human_requests VALUES ('r1', 'Deploy?', 'rejected', 't9', x'00ff')`, // same key, other content
		`INSERT INTO human_requests VALUES ('r3', 'Restart?', 'pending', 't7', NULL)`,    // new
	)
	require.NoError(t, l.Close())

	res, err := ConsolidateLegacy(ctx, mainPath, []LegacySource{{Label: "hitl.db", Path: legacyPath}}, ConsolidateOptions{KeepLegacy: true})
	require.NoError(t, err)
	require.Len(t, res, 1)
	assert.False(t, res[0].Removed)
	assert.Equal(t, TableConsolidation{Rows: 2, Inserted: 1, Superseded: 1}, res[0].Tables["human_requests"])

	db := openTestDB(t, mainPath)
	var status string
	require.NoError(t, db.QueryRow(`SELECT status FROM human_requests WHERE id = 'r1'`).Scan(&status))
	assert.Equal(t, "approved", status, "the main database's row wins")
	var task sql.NullString
	require.NoError(t, db.QueryRow(`SELECT task_id FROM human_requests WHERE id = 'r3'`).Scan(&task))
	assert.Equal(t, "t7", task.String, "the column main lacked was added and filled")
	var pk, row string
	require.NoError(t, db.QueryRow(`SELECT pk, row_json FROM _merge_superseded_rows WHERE tbl = 'human_requests'`).Scan(&pk, &row))
	assert.Equal(t, `["r1"]`, pk)
	assert.Contains(t, row, `"status":"rejected"`)
	assert.Contains(t, row, `"payload":"x'00FF'"`)

	// A second run adds nothing and records nothing twice.
	res, err = ConsolidateLegacy(ctx, mainPath, []LegacySource{{Label: "hitl.db", Path: legacyPath}}, ConsolidateOptions{})
	require.NoError(t, err)
	assert.Equal(t, TableConsolidation{Rows: 2, Identical: 1}, res[0].Tables["human_requests"])
	assert.True(t, res[0].Removed)
	var n int
	require.NoError(t, db.QueryRow(`SELECT COUNT(*) FROM _merge_superseded_rows`).Scan(&n))
	assert.Equal(t, 1, n)
	require.NoError(t, db.QueryRow(`SELECT COUNT(*) FROM human_requests`).Scan(&n))
	assert.Equal(t, 3, n)
}

// A database whose _merge_sources declares source UNIQUE (as an earlier
// history merge created it) can be consolidated twice: the re-run removes the
// file instead of failing on the existing record.
func TestConsolidateLegacy_RerunWithUniqueMergeSources(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	mainPath := filepath.Join(dir, "loom.db")
	legacyPath := filepath.Join(dir, "loom.db.tools")
	m := openTestDB(t, mainPath)
	execAll(t, m, `CREATE TABLE _merge_sources(source TEXT PRIMARY KEY, file TEXT, sha256 TEXT, id_offset INTEGER, rows_json TEXT)`)
	require.NoError(t, m.Close())
	writeLegacyTools(t, legacyPath)
	src := []LegacySource{{Label: "loom.db.tools", Path: legacyPath}}

	_, err := ConsolidateLegacy(ctx, mainPath, src, ConsolidateOptions{KeepLegacy: true})
	require.NoError(t, err)
	res, err := ConsolidateLegacy(ctx, mainPath, src, ConsolidateOptions{})
	require.NoError(t, err)
	assert.True(t, res[0].Removed)

	db := openTestDB(t, mainPath)
	var rows string
	require.NoError(t, db.QueryRow(`SELECT rows_json FROM _merge_sources WHERE source = 'legacy:loom.db.tools'`).Scan(&rows))
	assert.Contains(t, rows, `"Inserted":2`, "the first run's counts are kept")
}

func TestConsolidateLegacy_SkipsMainMissingAndDryRun(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	mainPath := filepath.Join(dir, "loom.db")
	legacyPath := filepath.Join(dir, "scheduler.db")
	writeLegacyTools(t, legacyPath)

	sources := []LegacySource{
		{Label: "self", Path: mainPath},
		{Label: "missing", Path: filepath.Join(dir, "nope.db")},
		{Label: "scheduler.db", Path: legacyPath},
	}
	res, err := ConsolidateLegacy(ctx, mainPath, sources, ConsolidateOptions{DryRun: true})
	require.NoError(t, err)
	require.Len(t, res, 1)
	assert.Equal(t, "scheduler.db", res[0].Source.Label)
	_, err = os.Stat(legacyPath)
	require.NoError(t, err, "a dry run changes nothing")
	_, err = os.Stat(mainPath)
	assert.True(t, os.IsNotExist(err), "a dry run does not create the main database")
}
