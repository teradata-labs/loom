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

package main

import (
	"bytes"
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/teradata-labs/loom/internal/sqlitedriver"
	"github.com/teradata-labs/loom/pkg/observability"
	"github.com/teradata-labs/loom/pkg/storage/sqlite"
)

// setupUpgradeTestConfig sets the global config variable to a minimal
// configuration backed by a temporary SQLite database and resets the
// package-level flag variables so tests do not leak state.
func setupUpgradeTestConfig(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	origConfig := config
	t.Cleanup(func() { config = origConfig })
	config = &Config{
		DataDir: dir,
		Storage: StorageBackendConfig{
			Backend: "sqlite",
			SQLite: SQLiteConfig{
				Path: filepath.Join(dir, "test.db"),
			},
			Migration: MigrationStorageConfig{
				AutoMigrate: true,
			},
		},
	}

	// Save and restore flag state so tests are isolated.
	origDryRun := upgradeDryRun
	origBackupOnly := upgradeBackupOnly
	origNoBackup := upgradeNoBackup
	origYes := upgradeYes

	t.Cleanup(func() {
		upgradeDryRun = origDryRun
		upgradeBackupOnly = origBackupOnly
		upgradeNoBackup = origNoBackup
		upgradeYes = origYes
	})

	// Reset to defaults for this test.
	upgradeDryRun = false
	upgradeBackupOnly = false
	upgradeNoBackup = false
	upgradeYes = false
}

func TestUpgradeCmd_DryRun(t *testing.T) {
	setupUpgradeTestConfig(t)

	upgradeDryRun = true
	upgradeYes = true

	buf := new(bytes.Buffer)
	upgradeCmd.SetOut(buf)
	upgradeCmd.SetErr(buf)

	// Call RunE directly to bypass cobra argument parsing issues.
	err := runUpgrade(upgradeCmd, nil)
	require.NoError(t, err)

	output := buf.String()
	// The output should contain either information about pending migrations
	// or an indication that the database is already up to date.
	hasMigrationInfo := strings.Contains(output, "pending") ||
		strings.Contains(output, "up to date") ||
		strings.Contains(output, "dry-run") ||
		strings.Contains(output, "No changes applied")

	assert.True(t, hasMigrationInfo,
		"dry-run output should indicate pending migrations or up-to-date status; got: %s", output)
}

func TestUpgradeCmd_BackupOnly(t *testing.T) {
	setupUpgradeTestConfig(t)

	upgradeBackupOnly = true

	// Create an actual database file on disk so backup has something to work with.
	dbPath := config.Storage.SQLite.Path
	db, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	_, err = db.Exec("CREATE TABLE test_sentinel (id INTEGER PRIMARY KEY)")
	require.NoError(t, err)
	err = db.Close()
	require.NoError(t, err)

	buf := new(bytes.Buffer)
	upgradeCmd.SetOut(buf)
	upgradeCmd.SetErr(buf)

	err = runUpgrade(upgradeCmd, nil)
	require.NoError(t, err)

	output := buf.String()
	assert.Contains(t, output, "Backup created",
		"backup-only output should confirm backup creation")

	// The output should contain the timestamped backup file path.
	assert.Contains(t, output, ".backup.",
		"output should contain the timestamped backup file path")

	// Extract the backup path from the output and verify its integrity.
	backupPath := extractBackupPathFromOutput(output)
	if backupPath != "" {
		err = sqlite.VerifyBackup(backupPath)
		assert.NoError(t, err, "backup file should pass integrity verification")
	}
}

func TestUpgradeCmd_Flags(t *testing.T) {
	// Verify the upgrade command has the expected flags registered.
	flags := []struct {
		name     string
		flagType string
	}{
		{name: "dry-run", flagType: "bool"},
		{name: "backup-only", flagType: "bool"},
		{name: "no-backup", flagType: "bool"},
		{name: "yes", flagType: "bool"},
	}

	for _, f := range flags {
		t.Run(f.name, func(t *testing.T) {
			flag := upgradeCmd.Flags().Lookup(f.name)
			require.NotNil(t, flag,
				"upgrade command should have a --%s flag", f.name)
			assert.Equal(t, f.flagType, flag.Value.Type(),
				"--%s flag should be of type %s", f.name, f.flagType)
		})
	}
}

// extractBackupPathFromOutput finds the backup file path in command output.
// It expects a line of the form: "Backup created: /path/to/file.db.backup.TIMESTAMP"
func extractBackupPathFromOutput(output string) string {
	for _, line := range strings.Split(output, "\n") {
		if strings.Contains(line, ".backup.") {
			idx := strings.Index(line, ": ")
			if idx >= 0 {
				return strings.TrimSpace(line[idx+2:])
			}
		}
	}
	return ""
}

// The tests below pin what `looms upgrade --dry-run` does after review
// finding F2 of PR #709: it changes nothing. Before, the dry run built the
// storage backend, and the open of the session store replaced the triggers of
// the message search index and refilled the index under the write lock.

// upgradeTriggerNames are the three sync triggers of the message search
// index.
const upgradeTriggerNames = "'messages_fts5_insert', 'messages_fts5_update', 'messages_fts5_delete'"

// openUpgradeTestDB opens the configured test database the way the backend's
// own stores do and closes it with the test.
func openUpgradeTestDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite3", sqlitedriver.DSN(config.Storage.SQLite.Path, sqlitedriver.Options{
		BusyTimeoutMS: 5000,
		WAL:           true,
		ForeignKeys:   true,
	}))
	require.NoError(t, err, "the test database must open")
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// buildMainUpgradeDB creates the configured test database as a build before
// the keyed message search index left it: the migrations make the schema
// (000001 creates the old triggers), three messages are indexed through those
// triggers, and one is updated, which moves its index row. With pending set,
// the newest migration is not applied, so one migration is pending.
func buildMainUpgradeDB(t *testing.T, pending bool) *sql.DB {
	t.Helper()
	ctx := context.Background()
	db := openUpgradeTestDB(t)
	if pending {
		migrateUpgradeDBAllButNewest(t, db)
	} else {
		migrator, err := sqlite.NewMigrator(db, observability.NewNoOpTracer())
		require.NoError(t, err)
		require.NoError(t, migrator.MigrateUp(ctx), "the new database must migrate")
	}
	_, err := db.ExecContext(ctx, "INSERT INTO sessions (id, created_at, updated_at) VALUES ('upgrade-test', 1700000000, 1700000000)")
	require.NoError(t, err, "the session must insert")
	for _, content := range []string{"quartz ledger alpha", "quartz ledger beta", "obsidian payload gamma"} {
		_, err = db.ExecContext(ctx,
			"INSERT INTO messages (session_id, role, content, timestamp) VALUES ('upgrade-test', 'user', ?, 1700000000)", content)
		require.NoError(t, err, "message %q must insert", content)
	}
	_, err = db.ExecContext(ctx, "UPDATE messages SET token_count = 7 WHERE content = 'quartz ledger alpha'")
	require.NoError(t, err)
	require.Contains(t, upgradeTriggers(t, db)["messages_fts5_update"], "DELETE FROM messages_fts5 WHERE message_id = OLD.id;",
		"the fixture must have the old triggers")
	require.Positive(t, upgradeCount(t, db, "SELECT COUNT(*) FROM messages_fts5 WHERE rowid != message_id"),
		"the fixture must have index rows whose rowid is not the message id")
	return db
}

// migrateUpgradeDBAllButNewest applies every embedded migration except the
// newest one and records them, as a build with one migration fewer did. The
// newest migration is then pending, and an upgrade can apply it. (A rollback
// of the newest migration cannot make that state: its down keeps the column
// its up adds, so the up fails when it runs again.)
func migrateUpgradeDBAllButNewest(t *testing.T, db *sql.DB) {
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

// upgradeCount runs a query that returns one integer.
func upgradeCount(t *testing.T, db *sql.DB, query string) int {
	t.Helper()
	var n int
	require.NoError(t, db.QueryRowContext(context.Background(), query).Scan(&n), "count query: %s", query)
	return n
}

// upgradeTriggers returns the stored text of the three sync triggers, by
// name.
func upgradeTriggers(t *testing.T, db *sql.DB) map[string]string {
	t.Helper()
	rows, err := db.QueryContext(context.Background(),
		"SELECT name, sql FROM sqlite_master WHERE type = 'trigger' AND name IN ("+upgradeTriggerNames+")")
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

// upgradeDBState is what a dry run must leave as it was.
type upgradeDBState struct {
	file     []byte
	triggers map[string]string
	rows     string
	objects  int
}

// readUpgradeDBState reads the database file and, through db, the triggers,
// the index rows ("rowid:message_id", in rowid order) and the number of
// schema objects.
func readUpgradeDBState(t *testing.T, db *sql.DB) upgradeDBState {
	t.Helper()
	file, err := os.ReadFile(config.Storage.SQLite.Path)
	require.NoError(t, err, "the database file must be readable")
	var rows sql.NullString
	require.NoError(t, db.QueryRowContext(context.Background(),
		"SELECT group_concat(pair, ' ') FROM (SELECT rowid || ':' || message_id AS pair FROM messages_fts5 ORDER BY rowid)").Scan(&rows))
	return upgradeDBState{
		file:     file,
		triggers: upgradeTriggers(t, db),
		rows:     rows.String,
		objects:  upgradeCount(t, db, "SELECT COUNT(*) FROM sqlite_master"),
	}
}

// assertUpgradeDBUnchanged compares the database with the state read before.
func assertUpgradeDBUnchanged(t *testing.T, db *sql.DB, before upgradeDBState) {
	t.Helper()
	after := readUpgradeDBState(t, db)
	assert.Equal(t, before.triggers, after.triggers, "the dry run must not change the triggers")
	assert.Equal(t, before.rows, after.rows, "the dry run must not change the index rows")
	assert.Equal(t, before.objects, after.objects, "the dry run must not create or drop a schema object")
	assert.True(t, bytes.Equal(before.file, after.file), "the dry run must leave the database file byte-identical")
}

// runUpgradeForTest runs the upgrade command with the flags the test has set
// and returns what it printed.
func runUpgradeForTest(t *testing.T) (string, error) {
	t.Helper()
	buf := new(bytes.Buffer)
	upgradeCmd.SetOut(buf)
	upgradeCmd.SetErr(buf)
	t.Cleanup(func() {
		upgradeCmd.SetOut(nil)
		upgradeCmd.SetErr(nil)
	})
	err := runUpgrade(upgradeCmd, nil)
	return buf.String(), err
}

const (
	upgradeRebuildNotice = "The message search index will be rebuilt once on the next upgrade or server start (3 messages)."
	upgradeDryRunLine    = "[dry-run] No changes applied."
)

// TestUpgradeCmd_DryRunChangesNothing runs `looms upgrade --dry-run` on each
// kind of database and checks what it prints and that the database is as it
// was: the file byte for byte, the triggers, the index rows and the schema
// objects.
func TestUpgradeCmd_DryRunChangesNothing(t *testing.T) {
	cases := []struct {
		name string
		// pending leaves the newest migration unapplied in the fixture.
		pending bool
		// upgraded opens the fixture with a real run of the command first.
		upgraded bool
		// locked holds the write lock on another connection during the dry
		// run.
		locked bool
		// closed closes every other connection before the dry run, so no
		// "-wal" file is beside the database.
		closed      bool
		wantNotice  bool
		wantPending bool
	}{
		{name: "database of an earlier build, no pending migration", wantNotice: true},
		{name: "database of an earlier build, one pending migration", pending: true, wantNotice: true, wantPending: true},
		{name: "database of an earlier build that no process has open", closed: true, wantNotice: true},
		{name: "another connection holds the write lock", locked: true, wantNotice: true},
		{name: "upgraded database", upgraded: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			setupUpgradeTestConfig(t)
			ctx := context.Background()
			db := buildMainUpgradeDB(t, tc.pending)
			if tc.upgraded {
				upgradeYes, upgradeNoBackup = true, true
				_, err := runUpgradeForTest(t)
				require.NoError(t, err, "the real run that upgrades the fixture must succeed")
				require.Contains(t, upgradeTriggers(t, db)["messages_fts5_update"], "DELETE FROM messages_fts5 WHERE rowid = OLD.id;",
					"the real run must have keyed the index")
			}
			before := readUpgradeDBState(t, db)
			if tc.locked {
				writer, err := db.Conn(ctx)
				require.NoError(t, err)
				t.Cleanup(func() { _ = writer.Close() })
				_, err = writer.ExecContext(ctx, "BEGIN IMMEDIATE")
				require.NoError(t, err, "the writer must take the write lock")
				t.Cleanup(func() { _, _ = writer.ExecContext(ctx, "ROLLBACK") })
				_, err = writer.ExecContext(ctx,
					"INSERT INTO messages (session_id, role, content, timestamp) VALUES ('upgrade-test', 'user', 'not committed', 1700000000)")
				require.NoError(t, err)
			}
			if tc.closed {
				// The close checkpoints the write-ahead log into the
				// database file, so the file is read again after it.
				require.NoError(t, db.Close(), "the fixture connection must close")
				_, statErr := os.Stat(config.Storage.SQLite.Path + "-wal")
				require.ErrorIs(t, statErr, os.ErrNotExist, "no -wal file may be beside a database that no process has open")
				file, err := os.ReadFile(config.Storage.SQLite.Path)
				require.NoError(t, err)
				before.file = file
			}

			upgradeDryRun, upgradeYes, upgradeNoBackup = true, false, false
			start := time.Now()
			output, err := runUpgradeForTest(t)
			elapsed := time.Since(start)
			require.NoError(t, err, "the dry run must succeed; output: %s", output)

			assert.NotContains(t, output, "database is locked", "the dry run must not fail on the write lock")
			assert.Less(t, elapsed, 5*time.Second, "the dry run must not wait for the write lock (busy timeout 5 s)")
			assert.Contains(t, output, upgradeDryRunLine, "the dry run must say that it changed nothing")
			assert.Contains(t, output, "Current schema version:", "the dry run must print the schema version")
			if tc.wantNotice {
				assert.Contains(t, output, upgradeRebuildNotice, "the dry run must announce the one-time index rebuild")
				assert.NotContains(t, output, "up to date", "a database with a rebuild due is not up to date")
			} else {
				assert.NotContains(t, output, "will be rebuilt", "an upgraded database needs no rebuild notice")
				assert.Contains(t, output, "Database is up to date. No pending migrations.", "an upgraded database is up to date")
			}
			if tc.wantPending {
				assert.Contains(t, output, "Pending migrations: 1", "the dry run must list the pending migration")
			} else {
				assert.Contains(t, output, "No pending migrations.", "the dry run must say that no migration is pending")
			}

			if tc.closed {
				db = openUpgradeTestDB(t)
				wal, statErr := os.Stat(config.Storage.SQLite.Path + "-wal")
				if statErr == nil {
					// SQLite creates the file for a reader of a WAL database.
					// It must hold nothing: a frame in it would be a write.
					assert.Zero(t, wal.Size(), "the dry run must write no frame to the write-ahead log")
				}
			}
			assertUpgradeDBUnchanged(t, db, before)
		})
	}
}

// TestUpgradeCmd_DryRunDoesNotCreateTheDatabase runs the dry run where no
// database file exists. Before, the dry run created the file and its schema.
func TestUpgradeCmd_DryRunDoesNotCreateTheDatabase(t *testing.T) {
	setupUpgradeTestConfig(t)
	upgradeDryRun = true

	output, err := runUpgradeForTest(t)
	require.NoError(t, err, "the dry run must succeed; output: %s", output)
	assert.Contains(t, output, "Database file does not exist: "+config.Storage.SQLite.Path,
		"the dry run must say that the database does not exist")
	assert.Contains(t, output, "Pending migrations:", "every migration is pending for a new database")
	assert.Contains(t, output, upgradeDryRunLine, "the dry run must say that it changed nothing")
	assert.NotContains(t, output, "will be rebuilt", "a new database has no index to rebuild")

	entries, err := os.ReadDir(filepath.Dir(config.Storage.SQLite.Path))
	require.NoError(t, err)
	assert.Empty(t, entries, "the dry run must not create the database or any file beside it")
}

// TestUpgradeCmd_RealRunStillRebuilds runs `looms upgrade` without --dry-run
// on a database of an earlier build, after a dry run on the same file. The
// real run must key the index: the dry run announces what this run does.
func TestUpgradeCmd_RealRunStillRebuilds(t *testing.T) {
	for _, tc := range []struct {
		name    string
		pending bool
	}{
		{name: "no pending migration"},
		{name: "one pending migration", pending: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setupUpgradeTestConfig(t)
			db := buildMainUpgradeDB(t, tc.pending)

			upgradeDryRun = true
			output, err := runUpgradeForTest(t)
			require.NoError(t, err, "the dry run must succeed")
			require.Contains(t, output, upgradeRebuildNotice, "the dry run must announce the rebuild")

			upgradeDryRun, upgradeYes, upgradeNoBackup = false, true, true
			output, err = runUpgradeForTest(t)
			require.NoError(t, err, "the real run must succeed; output: %s", output)
			assert.NotContains(t, output, upgradeDryRunLine, "a real run is not a dry run")

			triggers := upgradeTriggers(t, db)
			require.Len(t, triggers, 3, "the three sync triggers must exist after the real run")
			assert.Contains(t, triggers["messages_fts5_update"], "DELETE FROM messages_fts5 WHERE rowid = OLD.id;",
				"the real run must install the keyed triggers")
			assert.Zero(t, upgradeCount(t, db, "SELECT COUNT(*) FROM messages_fts5 WHERE rowid != message_id"),
				"the real run must rebuild the index with rowid = message id")
			assert.Equal(t, 3, upgradeCount(t, db, "SELECT COUNT(*) FROM messages_fts5"),
				"the rebuilt index must hold one row for each message")
			embedded, err := sqlite.EmbeddedMigrations()
			require.NoError(t, err)
			require.NotEmpty(t, embedded, "the embedded migrations must load")
			assert.Equal(t, embedded[len(embedded)-1].Version, upgradeCount(t, db, "SELECT MAX(version) FROM schema_migrations"),
				"the real run must leave the schema at the newest migration")

			upgradeDryRun, upgradeYes, upgradeNoBackup = true, false, false
			output, err = runUpgradeForTest(t)
			require.NoError(t, err, "the dry run after the real run must succeed")
			assert.NotContains(t, output, "will be rebuilt", "nothing may be due after the real run")
			assert.Contains(t, output, "Database is up to date. No pending migrations.", "the database is up to date after the real run")
		})
	}
}

// TestUpgradeCmd_DryRunHelp checks that the help of --dry-run says what the
// flag does: it changes nothing, and it covers the index rebuild.
func TestUpgradeCmd_DryRunHelp(t *testing.T) {
	flag := upgradeCmd.Flags().Lookup("dry-run")
	require.NotNil(t, flag, "the upgrade command must have a --dry-run flag")
	assert.Contains(t, flag.Usage, "change nothing", "the flag help must say that a dry run changes nothing")
	assert.Contains(t, flag.Usage, "index rebuild", "the flag help must name the index rebuild")
	assert.Contains(t, upgradeCmd.Long, "--dry-run changes nothing in the database", "the long help must say that a dry run changes nothing")
	assert.NotContains(t, upgradeCmd.Long, "without applying", "the help text from before the read-only dry run must be gone")
}
