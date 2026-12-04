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

package backend

import (
	"bytes"
	"context"
	"database/sql"
	"os"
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

// PreviewUpgrade is what `looms upgrade --dry-run` runs in place of
// NewStorageBackend. This file checks that it tells what an upgrade would do
// and changes nothing in the database.

// previewLegacyTriggers are the three sync triggers of a build before the
// keyed index, word for word (migration 000001).
const previewLegacyTriggers = `
	DROP TRIGGER IF EXISTS messages_fts5_insert;
	DROP TRIGGER IF EXISTS messages_fts5_update;
	DROP TRIGGER IF EXISTS messages_fts5_delete;
	DELETE FROM messages_fts5;

	CREATE TRIGGER messages_fts5_insert AFTER INSERT ON messages
	BEGIN
		INSERT INTO messages_fts5(message_id, session_id, role, content, timestamp)
		VALUES (NEW.id, NEW.session_id, NEW.role, NEW.content, NEW.timestamp);
	END;

	CREATE TRIGGER messages_fts5_update AFTER UPDATE ON messages
	BEGIN
		DELETE FROM messages_fts5 WHERE message_id = OLD.id;
		INSERT INTO messages_fts5(message_id, session_id, role, content, timestamp)
		VALUES (NEW.id, NEW.session_id, NEW.role, NEW.content, NEW.timestamp);
	END;

	CREATE TRIGGER messages_fts5_delete AFTER DELETE ON messages
	BEGIN
		DELETE FROM messages_fts5 WHERE message_id = OLD.id;
	END;
`

// buildMainDatabase creates a database at path as a build before the keyed
// index left it and returns an open connection to it: the migrations make the
// schema (000001 creates the old triggers), three messages are indexed
// through those triggers, and one is updated, which moves its index row. With
// pending set, the newest migration is not applied, so one is pending.
func buildMainDatabase(t *testing.T, path string, pending bool) *sql.DB {
	t.Helper()
	ctx := context.Background()
	raw := openRawSQLite(t, path)
	if pending {
		migrateAllButNewest(t, raw)
	} else {
		migrator, err := sqlite.NewMigrator(raw, observability.NewNoOpTracer())
		require.NoError(t, err)
		require.NoError(t, migrator.MigrateUp(ctx), "the new database must migrate")
	}
	require.Contains(t, ftsPathsTriggers(t, raw)["messages_fts5_update"], "DELETE FROM messages_fts5 WHERE message_id = OLD.id;",
		"the fixture must have the old triggers")
	first, _, _ := seedRawMessages(t, raw)
	_, err := raw.ExecContext(ctx, "UPDATE messages SET token_count = 7 WHERE id = ?", first)
	require.NoError(t, err)
	return raw
}

// migrateAllButNewest applies every embedded migration except the
// newest one and records them, as a build with one migration fewer did. The
// newest migration is then pending, and an upgrade can apply it. (A rollback
// of the newest migration cannot make that state: its down keeps the column
// its up adds, so the up fails when it runs again.)
func migrateAllButNewest(t *testing.T, db *sql.DB) {
	t.Helper()
	ctx := context.Background()
	migrations, err := sqlite.EmbeddedMigrations()
	require.NoError(t, err)
	require.Greater(t, len(migrations), 1, "the fixture needs a migration to leave pending")
	_, err = db.ExecContext(ctx, `CREATE TABLE schema_migrations (
		version INTEGER PRIMARY KEY,
		applied_at INTEGER NOT NULL DEFAULT (strftime('%s', 'now')),
		description TEXT
	)`)
	require.NoError(t, err, "the migrations table must be created")
	for _, m := range migrations[:len(migrations)-1] {
		_, err = db.ExecContext(ctx, m.UpSQL)
		require.NoError(t, err, "migration %d must apply", m.Version)
		_, err = db.ExecContext(ctx, "INSERT INTO schema_migrations (version, description) VALUES (?, ?)", m.Version, m.Description)
		require.NoError(t, err, "migration %d must be recorded", m.Version)
	}
}

// databaseState is what a dry run must leave as it was.
type databaseState struct {
	file     []byte
	triggers map[string]string
	rows     []string
	objects  int
}

// readDatabaseState reads the database file and, through db, the triggers,
// the index rows and the number of schema objects.
func readDatabaseState(t *testing.T, db *sql.DB, path string) databaseState {
	t.Helper()
	file, err := os.ReadFile(path)
	require.NoError(t, err, "the database file must be readable")
	return databaseState{
		file:     file,
		triggers: ftsPathsTriggers(t, db),
		rows:     ftsPathsIndexRows(t, db),
		objects:  ftsPathsCount(t, db, "SELECT COUNT(*) FROM sqlite_master"),
	}
}

// assertDatabaseUnchanged compares the database with the state read before.
func assertDatabaseUnchanged(t *testing.T, db *sql.DB, path string, before databaseState) {
	t.Helper()
	after := readDatabaseState(t, db, path)
	assert.Equal(t, before.triggers, after.triggers, "the preview must not change the triggers")
	assert.Equal(t, before.rows, after.rows, "the preview must not change the index rows")
	assert.Equal(t, before.objects, after.objects, "the preview must not create or drop a schema object")
	assert.True(t, bytes.Equal(before.file, after.file), "the preview must leave the database file byte-identical")
}

// sqliteStorageConfig is the storage configuration of a plain SQLite
// database at path.
func sqliteStorageConfig(path string) *loomv1.StorageConfig {
	return &loomv1.StorageConfig{
		Backend: loomv1.StorageBackendType_STORAGE_BACKEND_TYPE_SQLITE,
		Sqlite:  &loomv1.SQLiteStorageConfig{Path: path},
	}
}

// TestPreviewUpgrade_SQLite runs the preview on each kind of database file.
func TestPreviewUpgrade_SQLite(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	embedded, err := sqlite.EmbeddedMigrations()
	require.NoError(t, err)
	require.NotEmpty(t, embedded, "the embedded migrations must load")
	latest := safeInt32(embedded[len(embedded)-1].Version)

	t.Run("database of an earlier build, no pending migration", func(t *testing.T) {
		t.Parallel()
		path := filepath.Join(t.TempDir(), "loom.db")
		raw := buildMainDatabase(t, path, false)
		before := readDatabaseState(t, raw, path)

		preview, err := PreviewUpgrade(ctx, sqliteStorageConfig(path), nil)
		require.NoError(t, err, "the preview must run")
		assert.False(t, preview.DatabaseMissing, "the database exists")
		assert.Equal(t, path, preview.DatabasePath, "the preview must name the file it read")
		assert.Equal(t, latest, preview.CurrentVersion, "the schema version of the database")
		assert.Empty(t, preview.Pending, "no migration is pending")
		assert.True(t, preview.MessageIndexRebuild, "the old triggers mean a rebuild at the next open")
		assert.Equal(t, int64(3), preview.MessageIndexMessages, "the rebuild will index every message")
		assert.False(t, preview.MessageIndexTriggersOnly, "a rebuild is not a replacement of the triggers only")
		assertDatabaseUnchanged(t, raw, path, before)
	})

	t.Run("database of an earlier build, one pending migration", func(t *testing.T) {
		t.Parallel()
		path := filepath.Join(t.TempDir(), "loom.db")
		raw := buildMainDatabase(t, path, true)
		before := readDatabaseState(t, raw, path)

		preview, err := PreviewUpgrade(ctx, sqliteStorageConfig(path), nil)
		require.NoError(t, err, "the preview must run")
		assert.Less(t, preview.CurrentVersion, latest, "the schema version must be below the newest migration")
		require.Len(t, preview.Pending, 1, "the rolled-back migration must be pending")
		assert.Equal(t, latest, preview.Pending[0].Version, "the pending migration is the newest one")
		assert.NotEmpty(t, preview.Pending[0].Description, "a pending migration must carry its description")
		assert.True(t, preview.MessageIndexRebuild, "the old triggers mean a rebuild at the next open")
		assertDatabaseUnchanged(t, raw, path, before)
	})

	t.Run("upgraded database", func(t *testing.T) {
		t.Parallel()
		path := filepath.Join(t.TempDir(), "loom.db")
		raw := buildMainDatabase(t, path, false)
		b, err := NewSQLiteBackend(&loomv1.SQLiteStorageConfig{Path: path}, nil)
		require.NoError(t, err, "the backend must open and upgrade the database")
		require.NoError(t, b.Migrate(ctx))
		require.NoError(t, b.Close())
		assertFTSPathsTriggersKeyed(t, ftsPathsTriggers(t, raw))
		before := readDatabaseState(t, raw, path)

		preview, err := PreviewUpgrade(ctx, sqliteStorageConfig(path), nil)
		require.NoError(t, err, "the preview must run")
		assert.Equal(t, latest, preview.CurrentVersion, "the schema version of the database")
		assert.Empty(t, preview.Pending, "no migration is pending")
		assert.False(t, preview.MessageIndexRebuild, "an upgraded index needs no rebuild")
		assert.False(t, preview.MessageIndexTriggersOnly, "the current triggers need no replacement")
		assert.Zero(t, preview.MessageIndexMessages, "no rebuild means no row to index")
		assertDatabaseUnchanged(t, raw, path, before)
	})

	t.Run("missing file is not created", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		path := filepath.Join(dir, "absent.db")

		preview, err := PreviewUpgrade(ctx, sqliteStorageConfig(path), nil)
		require.NoError(t, err, "the preview of a missing database must run")
		assert.True(t, preview.DatabaseMissing, "the preview must say that the file does not exist")
		assert.Zero(t, preview.CurrentVersion, "a missing database has no schema version")
		assert.Len(t, preview.Pending, len(embedded), "every embedded migration is pending for a new database")
		assert.False(t, preview.MessageIndexRebuild, "a new database has no index to rebuild")
		entries, err := os.ReadDir(dir)
		require.NoError(t, err)
		assert.Empty(t, entries, "the preview must not create the database or any file beside it")
	})

	// The store's index upgrade takes the write lock and waits for its busy
	// timeout (5 s). The preview reads, and a reader does not wait for a
	// writer in WAL mode.
	t.Run("another connection holds the write lock", func(t *testing.T) {
		t.Parallel()
		path := filepath.Join(t.TempDir(), "loom.db")
		raw := buildMainDatabase(t, path, false)
		before := readDatabaseState(t, raw, path)

		writer, err := raw.Conn(ctx)
		require.NoError(t, err)
		t.Cleanup(func() { _ = writer.Close() })
		_, err = writer.ExecContext(ctx, "BEGIN IMMEDIATE")
		require.NoError(t, err, "the writer must take the write lock")
		_, err = writer.ExecContext(ctx,
			"INSERT INTO messages (session_id, role, content, timestamp) VALUES ('fts-paths', 'user', 'not committed', 1700000000)")
		require.NoError(t, err)

		start := time.Now()
		preview, err := PreviewUpgrade(ctx, sqliteStorageConfig(path), nil)
		elapsed := time.Since(start)
		require.NoError(t, err, "the preview must not fail with 'database is locked' while a writer holds the lock")
		assert.Less(t, elapsed, 5*time.Second, "the preview must not wait for the write lock (busy timeout 5 s)")
		assert.True(t, preview.MessageIndexRebuild, "the preview must still see the old triggers")
		assert.Equal(t, int64(3), preview.MessageIndexMessages, "the preview must count the committed messages only")

		_, err = writer.ExecContext(ctx, "ROLLBACK")
		require.NoError(t, err)
		assertDatabaseUnchanged(t, raw, path, before)
	})

	t.Run("encrypted database", func(t *testing.T) {
		t.Parallel()
		if !sqlitedriver.EncryptionSupported {
			t.Skip("SQLCipher requires CGO")
		}
		ctx := context.Background()
		path := filepath.Join(t.TempDir(), "encrypted.db")
		const key = "preview-upgrade-test-key"
		dbConfig := agent.DBConfig{Path: path, EncryptDatabase: true, EncryptionKey: key}

		// The session store makes the encrypted database. The old triggers
		// are then installed and the messages are indexed through them.
		store, err := agent.NewSessionStoreWithConfig(dbConfig, observability.NewNoOpTracer())
		require.NoError(t, err, "the session store must create the encrypted database")
		require.NoError(t, store.Close())
		raw, err := agent.OpenDB(dbConfig)
		require.NoError(t, err)
		t.Cleanup(func() { _ = raw.Close() })
		_, err = raw.ExecContext(ctx, previewLegacyTriggers)
		require.NoError(t, err, "the old triggers must install")
		seedRawMessages(t, raw)
		before := readDatabaseState(t, raw, path)

		cfg := sqliteStorageConfig(path)
		cfg.Sqlite.Encrypt = true
		cfg.Sqlite.EncryptionKey = key
		preview, err := PreviewUpgrade(ctx, cfg, nil)
		require.NoError(t, err, "the preview must read an encrypted database with its key")
		assert.True(t, preview.MessageIndexRebuild, "the old triggers mean a rebuild at the next open")
		assert.Equal(t, int64(3), preview.MessageIndexMessages, "the rebuild will index every message")
		assertDatabaseUnchanged(t, raw, path, before)

		_, err = PreviewUpgrade(ctx, sqliteStorageConfig(path), nil)
		require.Error(t, err, "the preview must fail without the key, not report an empty database")
		cfg.Sqlite.EncryptionKey = "another-key"
		_, err = PreviewUpgrade(ctx, cfg, nil)
		require.Error(t, err, "the preview must fail with another key")
		assertDatabaseUnchanged(t, raw, path, before)
	})
}

// TestPreviewUpgrade_AgreesWithTheBackend checks the preview against what the
// backend then does: the pending migrations it lists are the ones the opened
// backend lists, and the index it says will be rebuilt is rebuilt.
func TestPreviewUpgrade_AgreesWithTheBackend(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "loom.db")
	raw := buildMainDatabase(t, path, true)

	preview, err := PreviewUpgrade(ctx, sqliteStorageConfig(path), nil)
	require.NoError(t, err)
	require.True(t, preview.MessageIndexRebuild, "the preview must announce the rebuild")

	b, err := NewSQLiteBackend(&loomv1.SQLiteStorageConfig{Path: path}, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = b.Close() })
	assertFTSPathsTriggersKeyed(t, ftsPathsTriggers(t, raw))
	assertFTSPathsKeyed(t, raw, 0)
	pending, err := b.PendingMigrations(ctx)
	require.NoError(t, err)
	require.Len(t, pending, 1, "the backend must list the migration the fixture left out")
	assert.Equal(t, pending, preview.Pending, "the preview must list the migrations the backend lists")
	require.NoError(t, b.Migrate(ctx), "the pending migration must apply")

	after, err := PreviewUpgrade(ctx, sqliteStorageConfig(path), nil)
	require.NoError(t, err)
	assert.False(t, after.MessageIndexRebuild, "no rebuild may be due after the backend has opened the database")
	assert.Empty(t, after.Pending, "no migration may be pending after Migrate")
}

// TestPreviewUpgrade_UnsupportedBackend checks the refusal of a backend type
// the factory does not know.
func TestPreviewUpgrade_UnsupportedBackend(t *testing.T) {
	t.Parallel()
	_, err := PreviewUpgrade(context.Background(), &loomv1.StorageConfig{Backend: loomv1.StorageBackendType(99)}, nil)
	require.ErrorContains(t, err, "unsupported storage backend", "an unknown backend must be refused")
}
