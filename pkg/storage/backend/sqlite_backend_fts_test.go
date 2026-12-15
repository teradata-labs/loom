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

// The session store (pkg/agent/session_store_fts.go) is the one owner of the
// shape of the message search index. The SQLite migrator works on the same
// database file: its 000001 creates the earlier triggers on a database it
// makes first, and it has no migration for the keyed index. This file checks
// both orders of the two on one file.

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

// ftsPathsTriggers returns the stored text of the three sync triggers, by
// name.
func ftsPathsTriggers(t *testing.T, db *sql.DB) map[string]string {
	t.Helper()
	rows, err := db.QueryContext(context.Background(),
		`SELECT name, sql FROM sqlite_master
		 WHERE type = 'trigger'
		   AND name IN ('messages_fts5_insert', 'messages_fts5_update', 'messages_fts5_delete')`)
	require.NoError(t, err, "the triggers must be readable")
	defer func() { _ = rows.Close() }()
	out := map[string]string{}
	for rows.Next() {
		var name, ddl string
		require.NoError(t, rows.Scan(&name, &ddl))
		out[name] = ddl
	}
	require.NoError(t, rows.Err())
	return out
}

// assertFTSPathsTriggersKeyed checks that the three triggers are the keyed
// ones of the session store.
func assertFTSPathsTriggersKeyed(t *testing.T, triggers map[string]string) {
	t.Helper()
	require.Len(t, triggers, 3, "the three sync triggers must exist")
	assert.Contains(t, triggers["messages_fts5_insert"], "DELETE FROM messages_fts5 WHERE rowid = NEW.id;",
		"the insert trigger must remove a stale row first")
	assert.Contains(t, triggers["messages_fts5_insert"], "INSERT INTO messages_fts5(rowid, message_id,",
		"the insert trigger must set the rowid")
	assert.Contains(t, triggers["messages_fts5_update"], "AFTER UPDATE OF id, session_id, role, content, timestamp ON messages",
		"the update trigger must name the indexed columns")
	assert.Contains(t, triggers["messages_fts5_update"], "DELETE FROM messages_fts5 WHERE rowid = OLD.id;",
		"the update trigger must delete by rowid")
	assert.Contains(t, triggers["messages_fts5_delete"], "DELETE FROM messages_fts5 WHERE rowid = OLD.id;",
		"the delete trigger must delete by rowid")
}

// ftsPathsIndexRows returns "rowid:message_id" for each index row, in rowid
// order.
func ftsPathsIndexRows(t *testing.T, db *sql.DB) []string {
	t.Helper()
	rows, err := db.QueryContext(context.Background(), "SELECT rowid || ':' || message_id FROM messages_fts5 ORDER BY rowid")
	require.NoError(t, err, "the index rows must be readable")
	defer func() { _ = rows.Close() }()
	out := []string{}
	for rows.Next() {
		var r string
		require.NoError(t, rows.Scan(&r))
		out = append(out, r)
	}
	require.NoError(t, rows.Err())
	return out
}

// TestMessagesFTS_StoreAndMigratorOrders runs the session store and the
// SQLite migrator on one database file, in both orders.
func TestMessagesFTS_StoreAndMigratorOrders(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// The migrator makes the database: 000001 creates the earlier triggers
	// (delete by message_id). The session store must key the index at its
	// first open, and the migrator must leave that alone afterwards.
	t.Run("migrator first, then the session store", func(t *testing.T) {
		t.Parallel()
		path := filepath.Join(t.TempDir(), "loom.db")
		raw := openRawSQLite(t, path)

		migrator, err := sqlite.NewMigrator(raw, observability.NewNoOpTracer())
		require.NoError(t, err)
		require.NoError(t, migrator.MigrateUp(ctx), "the new database must migrate")
		old := ftsPathsTriggers(t, raw)
		require.Contains(t, old["messages_fts5_update"], "DELETE FROM messages_fts5 WHERE message_id = OLD.id;",
			"a database the migrator makes must have the earlier triggers")

		first, second, third := seedRawMessages(t, raw)
		_, err = raw.ExecContext(ctx, "UPDATE messages SET token_count = 7 WHERE id = ?", first)
		require.NoError(t, err)
		require.Positive(t, ftsPathsCount(t, raw, "SELECT COUNT(*) FROM messages_fts5 WHERE rowid != message_id"),
			"the earlier triggers must leave index rows whose rowid is not the message id")

		b, err := NewSQLiteBackend(&loomv1.SQLiteStorageConfig{Path: path}, nil)
		require.NoError(t, err, "the backend must open the migrated database")
		keyed := ftsPathsTriggers(t, raw)
		assertFTSPathsTriggersKeyed(t, keyed)
		assertFTSPathsKeyed(t, raw, 0)
		assert.Equal(t, []int64{first, second}, ftsPathsSearch(t, raw, "ledger"),
			"search must find the same messages after the session store's upgrade")
		assert.Equal(t, []int64{third}, ftsPathsSearch(t, raw, "obsidian"),
			"search must find the same messages after the session store's upgrade")

		// A rebuild at a later step would write this row back.
		_, err = raw.ExecContext(ctx, "DELETE FROM messages_fts5 WHERE rowid = ?", third)
		require.NoError(t, err)
		rows := ftsPathsIndexRows(t, raw)

		require.NoError(t, b.Migrate(ctx), "Migrate must succeed on the keyed database")
		pending, err := b.PendingMigrations(ctx)
		require.NoError(t, err)
		assert.Empty(t, pending, "no migration may be pending")
		assert.Equal(t, keyed, ftsPathsTriggers(t, raw), "the migrator must not change the keyed triggers")
		assert.Equal(t, rows, ftsPathsIndexRows(t, raw), "the migrator must not change the index rows")

		// A message saved through the store is indexed at its id.
		store := b.SessionStorage()
		msg := &agent.Message{Role: "assistant", Content: "feldspar epsilon", Timestamp: time.Now()}
		require.NoError(t, store.SaveMessage(ctx, "fts-paths", msg, false), "the store must save into the migrated session")
		found, err := store.SearchMessages(ctx, "fts-paths", "feldspar", 5)
		require.NoError(t, err)
		require.Len(t, found, 1, "the saved message must be found")
		assert.Equal(t, "feldspar epsilon", found[0].Content, "the search must return the saved message")
		assertFTSPathsKeyed(t, raw, third)
		require.NoError(t, b.Close())

		// The next open finds the keyed triggers and does not rebuild.
		b, err = NewSQLiteBackend(&loomv1.SQLiteStorageConfig{Path: path}, nil)
		require.NoError(t, err)
		t.Cleanup(func() { _ = b.Close() })
		assert.Equal(t, keyed, ftsPathsTriggers(t, raw), "a second open must not change the triggers")
		assert.Empty(t, ftsPathsSearch(t, raw, "obsidian"), "a second open must not rebuild the index")
	})

	// The session store makes the database (the order in looms serve). The
	// migrator then takes it over at version 1 and applies the later
	// migrations: it must leave the keyed triggers and the index alone.
	t.Run("session store first, then the migrator", func(t *testing.T) {
		t.Parallel()
		path := filepath.Join(t.TempDir(), "loom.db")
		cfg := &loomv1.SQLiteStorageConfig{Path: path}
		b, err := NewSQLiteBackend(cfg, nil)
		require.NoError(t, err)

		raw := openRawSQLite(t, path)
		keyed := ftsPathsTriggers(t, raw)
		assertFTSPathsTriggersKeyed(t, keyed)
		first, second, third := seedRawMessages(t, raw)
		assertFTSPathsKeyed(t, raw, 0)

		// A rebuild at a later step would write this row back.
		_, err = raw.ExecContext(ctx, "DELETE FROM messages_fts5 WHERE rowid = ?", third)
		require.NoError(t, err)
		rows := ftsPathsIndexRows(t, raw)

		require.NoError(t, b.Migrate(ctx), "Migrate must succeed")
		pending, err := b.PendingMigrations(ctx)
		require.NoError(t, err)
		assert.Empty(t, pending, "no migration may be pending after Migrate")
		assert.Equal(t, keyed, ftsPathsTriggers(t, raw), "the migrator must not change the keyed triggers")
		assert.Equal(t, rows, ftsPathsIndexRows(t, raw), "the migrator must not change the index rows")
		assert.Equal(t, []int64{first, second}, ftsPathsSearch(t, raw, "ledger"), "search must still find the messages")

		// An update of a column the index does not hold leaves the row alone.
		_, err = raw.ExecContext(ctx, "UPDATE messages_fts5 SET content = 'zzsentinel' WHERE rowid = ?", first)
		require.NoError(t, err)
		_, err = raw.ExecContext(ctx, "UPDATE messages SET folded = 1, task_id = 'task-1' WHERE id = ?", first)
		require.NoError(t, err)
		assert.Equal(t, []int64{first}, ftsPathsSearch(t, raw, "zzsentinel"),
			"an update of folded and task_id must not rewrite the index row")
		require.NoError(t, b.Close())

		b, err = NewSQLiteBackend(cfg, nil)
		require.NoError(t, err)
		t.Cleanup(func() { _ = b.Close() })
		assert.Equal(t, keyed, ftsPathsTriggers(t, raw), "a second open must not change the triggers")
		assert.Empty(t, ftsPathsSearch(t, raw, "obsidian"), "a second open must not rebuild the index")
		pending, err = b.PendingMigrations(ctx)
		require.NoError(t, err)
		assert.Empty(t, pending, "no migration may be pending at the second open")
	})
}
