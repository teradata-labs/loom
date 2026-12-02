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

package backend

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/internal/sqlitedriver"
	"github.com/teradata-labs/loom/pkg/agent"
	"github.com/teradata-labs/loom/pkg/observability"
	"github.com/teradata-labs/loom/pkg/storage/sqlite"
)

// The message search index has two schema paths on one database file: the
// session store (pkg/agent/session_store_fts.go) and migration
// 000015_messages_fts_rowid of the SQLite migrator. This file checks that
// each path recognises the triggers the other one wrote, so the index is
// rebuilt once and not once for each path.

// openRawSQLite opens the database file the way the backend's own stores do.
func openRawSQLite(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite3", sqlitedriver.DSN(path, sqlitedriver.Options{
		BusyTimeoutMS: 5000,
		WAL:           true,
		ForeignKeys:   true,
	}))
	require.NoError(t, err, "the database file must open")
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// ftsPathsCount runs a query that returns one integer.
func ftsPathsCount(t *testing.T, db *sql.DB, query string, args ...any) int {
	t.Helper()
	var n int
	require.NoError(t, db.QueryRowContext(context.Background(), query, args...).Scan(&n), "count query: %s", query)
	return n
}

// ftsPathsSearch returns the message ids the index holds for term, in id
// order.
func ftsPathsSearch(t *testing.T, db *sql.DB, term string) []int64 {
	t.Helper()
	rows, err := db.QueryContext(context.Background(),
		"SELECT message_id FROM messages_fts5 WHERE content MATCH ? ORDER BY message_id", term)
	require.NoError(t, err, "search for %q", term)
	defer func() { _ = rows.Close() }()
	ids := []int64{}
	for rows.Next() {
		var id int64
		require.NoError(t, rows.Scan(&id))
		ids = append(ids, id)
	}
	require.NoError(t, rows.Err())
	return ids
}

// assertFTSPathsKeyed checks the invariant of the keyed index, except for the
// one message whose index row the test removed (missingID, 0 for none).
func assertFTSPathsKeyed(t *testing.T, db *sql.DB, missingID int64) {
	t.Helper()
	assert.Zero(t, ftsPathsCount(t, db, "SELECT COUNT(*) FROM messages_fts5 WHERE rowid != message_id"),
		"every index row must have rowid = message id")
	assert.Zero(t, ftsPathsCount(t, db,
		"SELECT COUNT(*) FROM messages m WHERE m.id != ? AND NOT EXISTS (SELECT 1 FROM messages_fts5 f WHERE f.rowid = m.id)",
		missingID), "every message must have an index row at rowid = id")
	assert.Zero(t, ftsPathsCount(t, db,
		"SELECT COUNT(*) FROM (SELECT message_id FROM messages_fts5 GROUP BY message_id HAVING COUNT(*) > 1)"),
		"no message may have two index rows")
}

// seedRawMessages writes one session and three messages with plain SQL and
// returns the message ids.
func seedRawMessages(t *testing.T, db *sql.DB) (first, second, third int64) {
	t.Helper()
	ctx := context.Background()
	_, err := db.ExecContext(ctx,
		"INSERT INTO sessions (id, created_at, updated_at) VALUES ('fts-paths', 1700000000, 1700000000)")
	require.NoError(t, err, "the session must insert")
	insert := func(content string) int64 {
		res, err := db.ExecContext(ctx,
			"INSERT INTO messages (session_id, role, content, timestamp) VALUES ('fts-paths', 'user', ?, 1700000000)", content)
		require.NoError(t, err, "message %q must insert", content)
		id, err := res.LastInsertId()
		require.NoError(t, err)
		return id
	}
	return insert("quartz ledger alpha"), insert("quartz ledger beta"), insert("obsidian payload gamma")
}

// TestMessagesFTS_SchemaPathsAgree runs the two schema paths on one database
// file, in both orders. After the first path has keyed the index, one index
// row is removed out of band; the second path would write it back if it
// rebuilt the index.
func TestMessagesFTS_SchemaPathsAgree(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("session store first, then the migrator", func(t *testing.T) {
		t.Parallel()
		path := filepath.Join(t.TempDir(), "loom.db")
		cfg := &loomv1.SQLiteStorageConfig{Path: path}

		// A database at version 14 with the old triggers, filled there. The
		// down migration of 000015 is what restores them.
		b, err := NewSQLiteBackend(cfg, nil)
		require.NoError(t, err)
		require.NoError(t, b.Migrate(ctx), "the new database must migrate")
		require.NoError(t, b.Close())

		raw := openRawSQLite(t, path)
		migrator, err := sqlite.NewMigrator(raw, observability.NewNoOpTracer())
		require.NoError(t, err)
		require.NoError(t, migrator.MigrateDown(ctx, 1), "000015 must roll back")
		first, second, third := seedRawMessages(t, raw)
		_, err = raw.ExecContext(ctx, "UPDATE messages SET token_count = 7 WHERE id = ?", first)
		require.NoError(t, err)
		require.Positive(t, ftsPathsCount(t, raw, "SELECT COUNT(*) FROM messages_fts5 WHERE rowid != message_id"),
			"the legacy fixture must have index rows whose rowid is not the message id")

		// Path 1: the session store opens the database and keys the index.
		b, err = NewSQLiteBackend(cfg, nil)
		require.NoError(t, err, "the backend must open the legacy database")
		assertFTSPathsKeyed(t, raw, 0)
		assert.Equal(t, []int64{first, second}, ftsPathsSearch(t, raw, "ledger"),
			"search must return the same ids after the session store's upgrade")

		_, err = raw.ExecContext(ctx, "DELETE FROM messages_fts5 WHERE rowid = ?", third)
		require.NoError(t, err)
		require.Empty(t, ftsPathsSearch(t, raw, "obsidian"), "the index row must be gone before the migration")

		// Path 2: the migrator applies 000015 to the keyed database.
		pending, err := b.PendingMigrations(ctx)
		require.NoError(t, err)
		require.Len(t, pending, 1, "000015 must be pending after the rollback")
		require.NoError(t, b.Migrate(ctx), "000015 must apply")
		assert.Empty(t, ftsPathsSearch(t, raw, "obsidian"),
			"000015 must not rebuild the index the session store keyed")
		assertFTSPathsKeyed(t, raw, third)

		// The triggers now carry the text of the migration file. An update of
		// a column the index does not hold must leave the index row alone.
		_, err = raw.ExecContext(ctx, "UPDATE messages_fts5 SET content = 'zzsentinel' WHERE rowid = ?", first)
		require.NoError(t, err)
		_, err = raw.ExecContext(ctx, "UPDATE messages SET folded = 1, task_id = 'task-1' WHERE id = ?", first)
		require.NoError(t, err)
		assert.Equal(t, []int64{first}, ftsPathsSearch(t, raw, "zzsentinel"),
			"an update of folded and task_id must not rewrite the index row")
		require.NoError(t, b.Close())

		// Path 1 again: the session store must recognise the migration's
		// triggers as the keyed ones.
		b, err = NewSQLiteBackend(cfg, nil)
		require.NoError(t, err)
		t.Cleanup(func() { _ = b.Close() })
		assert.Empty(t, ftsPathsSearch(t, raw, "obsidian"),
			"the session store must not rebuild the index the migration left")
		assert.Equal(t, []int64{first}, ftsPathsSearch(t, raw, "zzsentinel"),
			"the session store must not rebuild the index the migration left")
		assertFTSPathsKeyed(t, raw, third)
	})

	t.Run("migrator first, then the session store", func(t *testing.T) {
		t.Parallel()
		path := filepath.Join(t.TempDir(), "loom.db")
		raw := openRawSQLite(t, path)

		// Path 2 on a new file: every migration, 000015 included.
		migrator, err := sqlite.NewMigrator(raw, observability.NewNoOpTracer())
		require.NoError(t, err)
		require.NoError(t, migrator.MigrateUp(ctx), "the new database must migrate")
		first, second, third := seedRawMessages(t, raw)
		assertFTSPathsKeyed(t, raw, 0)

		_, err = raw.ExecContext(ctx, "DELETE FROM messages_fts5 WHERE rowid = ?", third)
		require.NoError(t, err)
		require.Empty(t, ftsPathsSearch(t, raw, "obsidian"), "the index row must be gone before the store opens")

		// Path 1: the session store opens the migrated database.
		b, err := NewSQLiteBackend(&loomv1.SQLiteStorageConfig{Path: path}, nil)
		require.NoError(t, err, "the backend must open the migrated database")
		t.Cleanup(func() { _ = b.Close() })
		assert.Empty(t, ftsPathsSearch(t, raw, "obsidian"),
			"the session store must not rebuild the index the migration keyed")
		assert.Equal(t, []int64{first, second}, ftsPathsSearch(t, raw, "ledger"), "search must still return the same ids")
		require.NoError(t, b.Migrate(ctx), "a second Migrate must do nothing")
		assertFTSPathsKeyed(t, raw, third)

		// A message saved through the store is indexed at its id.
		store := b.SessionStorage()
		msg := &agent.Message{Role: "assistant", Content: "feldspar epsilon", Timestamp: time.Now()}
		require.NoError(t, store.SaveMessage(ctx, "fts-paths", msg, false), "the store must save into the migrated session")
		found, err := store.SearchMessages(ctx, "fts-paths", "feldspar", 5)
		require.NoError(t, err)
		require.Len(t, found, 1, "the saved message must be found")
		assert.Equal(t, "feldspar epsilon", found[0].Content, "the search must return the saved message")
		assertFTSPathsKeyed(t, raw, third)
	})
}
