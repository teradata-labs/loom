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
	"regexp"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	_ "github.com/teradata-labs/loom/internal/sqlitedriver"
	"github.com/teradata-labs/loom/pkg/observability"
)

// latestMigrationVersion returns the highest numeric prefix among the
// embedded migration files. Keeps the migrator tests from hardcoding a
// specific count so new migrations don't break these assertions.
func latestMigrationVersion(t *testing.T) int {
	t.Helper()
	entries, err := migrationFS.ReadDir("migrations")
	require.NoError(t, err)
	re := regexp.MustCompile(`^(\d+)_.*\.up\.sql$`)
	latest := 0
	for _, e := range entries {
		m := re.FindStringSubmatch(e.Name())
		if m == nil {
			continue
		}
		n, err := strconv.Atoi(m[1])
		require.NoError(t, err)
		if n > latest {
			latest = n
		}
	}
	require.Greater(t, latest, 0, "expected at least one migration file")
	return latest
}

// newTestDB creates a temporary SQLite database for testing.
// The database is opened with foreign keys enabled and WAL mode for
// realistic migration testing conditions.
func newTestDB(t *testing.T) *sql.DB {
	t.Helper()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "test.db")
	db, err := sql.Open("sqlite3", dbPath+"?_fk=1&_journal_mode=WAL")
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// tableExists checks whether a table with the given name exists in the database.
func tableExists(t *testing.T, db *sql.DB, tableName string) bool {
	t.Helper()
	var count int
	err := db.QueryRow(
		"SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name=?",
		tableName,
	).Scan(&count)
	require.NoError(t, err)
	return count > 0
}

func TestMigrateUp_FreshDB(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()

	migrator, err := NewMigrator(db, observability.NewNoOpTracer())
	require.NoError(t, err)

	err = migrator.MigrateUp(ctx)
	require.NoError(t, err)

	// Verify schema_migrations table exists
	assert.True(t, tableExists(t, db, "schema_migrations"),
		"schema_migrations table should exist after MigrateUp")

	// Verify CurrentVersion returns 2 (latest migration)
	version, err := migrator.CurrentVersion(ctx)
	require.NoError(t, err)
	assert.Equal(t, latestMigrationVersion(t), version, "version should match the latest migration after MigrateUp")

	// Verify all expected tables exist
	expectedTables := []string{
		"sessions",
		"messages",
		"tool_executions",
		"memory_snapshots",
		"artifacts",
		"agent_errors",
		"sql_result_metadata",
		"human_requests",
		"graph_entities",
		"graph_edges",
		"graph_memories",
		"graph_memory_entities",
		"graph_memory_lineage",
	}
	for _, table := range expectedTables {
		assert.True(t, tableExists(t, db, table),
			"table %q should exist after MigrateUp", table)
	}

	// Verify PendingMigrations returns empty list
	pending, err := migrator.PendingMigrations(ctx)
	require.NoError(t, err)
	assert.Empty(t, pending, "no migrations should be pending after MigrateUp")
}

func TestMigrateUp_Idempotent(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()

	migrator, err := NewMigrator(db, observability.NewNoOpTracer())
	require.NoError(t, err)

	// First call
	err = migrator.MigrateUp(ctx)
	require.NoError(t, err)

	versionAfterFirst, err := migrator.CurrentVersion(ctx)
	require.NoError(t, err)

	// Second call should succeed without error
	err = migrator.MigrateUp(ctx)
	require.NoError(t, err)

	versionAfterSecond, err := migrator.CurrentVersion(ctx)
	require.NoError(t, err)

	assert.Equal(t, versionAfterFirst, versionAfterSecond,
		"version should be identical after running MigrateUp twice")
}

func TestBootstrap_PreMigrationDB(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()

	// Simulate a pre-migration database: create the sessions table manually
	// with some data, but no schema_migrations table.
	_, err := db.ExecContext(ctx, `
		CREATE TABLE sessions (
			id TEXT PRIMARY KEY,
			name TEXT,
			agent_id TEXT,
			created_at INTEGER NOT NULL,
			updated_at INTEGER NOT NULL
		)
	`)
	require.NoError(t, err)

	_, err = db.ExecContext(ctx,
		"INSERT INTO sessions (id, name, agent_id, created_at, updated_at) VALUES (?, ?, ?, ?, ?)",
		"sess-001", "test session", "agent-1", 1700000000, 1700000000,
	)
	require.NoError(t, err)

	// Verify schema_migrations does NOT exist yet
	assert.False(t, tableExists(t, db, "schema_migrations"),
		"schema_migrations should not exist in a pre-migration database")

	// Create migrator and run MigrateUp
	migrator, err := NewMigrator(db, observability.NewNoOpTracer())
	require.NoError(t, err)

	err = migrator.MigrateUp(ctx)
	require.NoError(t, err)

	// Verify schema_migrations was created
	assert.True(t, tableExists(t, db, "schema_migrations"),
		"schema_migrations should exist after bootstrap + MigrateUp")

	// Verify version is 1 (bootstrapped)
	version, err := migrator.CurrentVersion(ctx)
	require.NoError(t, err)
	assert.Equal(t, latestMigrationVersion(t), version,
		"version should match the latest migration after bootstrapping a pre-migration database")

	// Verify the original data in sessions is still present
	var sessionName string
	err = db.QueryRowContext(ctx,
		"SELECT name FROM sessions WHERE id = ?", "sess-001",
	).Scan(&sessionName)
	require.NoError(t, err)
	assert.Equal(t, "test session", sessionName,
		"pre-existing session data should survive bootstrap migration")
}

func TestPendingMigrations_FreshDB(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()

	migrator, err := NewMigrator(db, observability.NewNoOpTracer())
	require.NoError(t, err)

	// ensureMigrationsTable must be called before PendingMigrations,
	// because PendingMigrations queries schema_migrations.
	err = migrator.ensureMigrationsTable(ctx)
	require.NoError(t, err)

	pending, err := migrator.PendingMigrations(ctx)
	require.NoError(t, err)

	// On a fresh DB with no applied migrations, all loaded migrations should be pending.
	assert.NotEmpty(t, pending, "fresh DB should have pending migrations")
	assert.Equal(t, 1, pending[0].Version,
		"first pending migration should be version 1")
}

func TestCurrentVersion_AfterMigrateUp(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()

	migrator, err := NewMigrator(db, observability.NewNoOpTracer())
	require.NoError(t, err)

	err = migrator.MigrateUp(ctx)
	require.NoError(t, err)

	version, err := migrator.CurrentVersion(ctx)
	require.NoError(t, err)
	assert.Equal(t, latestMigrationVersion(t), version,
		"CurrentVersion should match the latest migration after applying all migrations")
}

func TestMigrateDown(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()

	migrator, err := NewMigrator(db, observability.NewNoOpTracer())
	require.NoError(t, err)

	// First migrate up
	err = migrator.MigrateUp(ctx)
	require.NoError(t, err)

	version, err := migrator.CurrentVersion(ctx)
	require.NoError(t, err)
	assert.Equal(t, latestMigrationVersion(t), version, "should be at latest version before rollback")

	// Now migrate down all steps
	err = migrator.MigrateDown(ctx, latestMigrationVersion(t))
	require.NoError(t, err)

	// Verify CurrentVersion returns 0
	version, err = migrator.CurrentVersion(ctx)
	require.NoError(t, err)
	assert.Equal(t, 0, version,
		"CurrentVersion should return 0 after rolling back all migrations")

	// Verify all user tables are dropped
	droppedTables := []string{
		"sessions",
		"messages",
		"tool_executions",
		"memory_snapshots",
		"artifacts",
		"agent_errors",
		"sql_result_metadata",
		"human_requests",
		"graph_entities",
		"graph_edges",
		"graph_memories",
		"graph_memory_entities",
		"graph_memory_lineage",
	}
	for _, table := range droppedTables {
		assert.False(t, tableExists(t, db, table),
			"table %q should not exist after MigrateDown", table)
	}
}

// seedAppliedVersions records the given versions into schema_migrations
// without running any migration SQL. Used to simulate drifted databases.
func seedAppliedVersions(t *testing.T, db *sql.DB, versions ...int) {
	t.Helper()
	ctx := context.Background()
	_, err := db.ExecContext(ctx, `
		CREATE TABLE IF NOT EXISTS schema_migrations (
			version INTEGER PRIMARY KEY,
			applied_at INTEGER NOT NULL DEFAULT (strftime('%s', 'now')),
			description TEXT
		)
	`)
	require.NoError(t, err)
	for _, v := range versions {
		_, err := db.ExecContext(ctx,
			"INSERT INTO schema_migrations(version, description) VALUES (?, ?)",
			v, "seeded",
		)
		require.NoError(t, err)
	}
}

// TestMigrateUp_RepairsMissingV3Drift simulates the PR #141 drift state: a
// pre-existing DB whose schema_migrations records versions 1, 2, 5, 6, 7
// but never had migration 3 (tasks) applied. MigrateUp must repair it by
// running migration 3 and then proceed cleanly through later migrations.
func TestMigrateUp_RepairsMissingV3Drift(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()

	// Manually run migrations 1 and 2 so their tables (sessions, graph_*)
	// exist. Migration 3 (tasks) is intentionally NOT run.
	migrator, err := NewMigrator(db, observability.NewNoOpTracer())
	require.NoError(t, err)
	for _, mig := range migrator.migrations {
		if mig.Version == 1 || mig.Version == 2 {
			require.NoError(t, migrator.applyMigration(ctx, mig))
		}
	}

	// Seed versions 5,6,7 as if they had been applied (simulating the
	// historical renumber). Migration 3 is missing.
	seedAppliedVersions(t, db, 5, 6, 7)

	require.False(t, tableExists(t, db, "tasks"),
		"precondition: tasks table should not exist before MigrateUp")

	// MigrateUp should repair v3, then apply v8 (and anything else newer).
	err = migrator.MigrateUp(ctx)
	require.NoError(t, err, "MigrateUp should repair the drift, not fail")

	assert.True(t, tableExists(t, db, "tasks"),
		"tasks table should exist after repair")
	assert.True(t, tableExists(t, db, "task_boards"),
		"task_boards table should exist after repair")

	// Version 3 should now be recorded.
	var v3Count int
	err = db.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM schema_migrations WHERE version = 3",
	).Scan(&v3Count)
	require.NoError(t, err)
	assert.Equal(t, 1, v3Count, "version 3 should be recorded after repair")

	// All embedded migrations should be applied now.
	version, err := migrator.CurrentVersion(ctx)
	require.NoError(t, err)
	assert.Equal(t, latestMigrationVersion(t), version)
}

// TestMigrateUp_ValidationCatchesUnrecoverableDrift verifies that a drift
// pattern outside the known v3 repair case fails loudly instead of being
// silently skipped. Here we seed versions 1 and 5 without any way for the
// repair logic to fix versions 2, 3, etc., and require an error.
func TestMigrateUp_ValidationCatchesUnrecoverableDrift(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()

	migrator, err := NewMigrator(db, observability.NewNoOpTracer())
	require.NoError(t, err)

	// Apply migration 1 so its tables exist (sessions, etc.); the repair
	// path for v3 only triggers if some version > 3 is recorded AND v3 is
	// missing. We avoid triggering repair by seeding v3 present but v2
	// missing — that is the unrecoverable pattern.
	for _, mig := range migrator.migrations {
		if mig.Version == 1 {
			require.NoError(t, migrator.applyMigration(ctx, mig))
		}
	}
	seedAppliedVersions(t, db, 3, 5)

	err = migrator.MigrateUp(ctx)
	require.Error(t, err, "MigrateUp must refuse to proceed on unrecoverable drift")
	assert.Contains(t, err.Error(), "schema_migrations is inconsistent",
		"error should identify the inconsistency")
}

func TestNewMigrator_NilTracer(t *testing.T) {
	db := newTestDB(t)

	// Passing nil tracer should not panic; NewMigrator falls back to NoOpTracer.
	migrator, err := NewMigrator(db, nil)
	require.NoError(t, err)
	require.NotNil(t, migrator, "migrator should not be nil when tracer is nil")

	// Verify operations still work with the nil-safe tracer fallback.
	ctx := context.Background()
	err = migrator.MigrateUp(ctx)
	require.NoError(t, err)

	version, err := migrator.CurrentVersion(ctx)
	require.NoError(t, err)
	assert.Equal(t, latestMigrationVersion(t), version, "migration should succeed with nil tracer fallback")
}

// TestMigrations_LeaveTheMessageSearchIndexToTheSessionStore checks that no
// migration after 000001 touches messages_fts5 or its triggers. The session
// store is the one owner of the shape of that index
// (pkg/agent/session_store_fts.go): it upgrades the index when it opens a
// database, and it lets the server start with a warning when the upgrade
// fails. A migration that changed the index would run right after that open
// and stop the server when it failed for the same reason.
func TestMigrations_LeaveTheMessageSearchIndexToTheSessionStore(t *testing.T) {
	migrations, err := loadMigrations()
	require.NoError(t, err)
	require.NotEmpty(t, migrations, "the embedded migrations must load")
	for _, m := range migrations {
		if m.Version == 1 {
			continue // creates the table and the earlier triggers on a new database
		}
		assert.NotContains(t, m.UpSQL, "messages_fts5",
			"migration %d (%s) up must not touch the message search index", m.Version, m.Description)
		assert.NotContains(t, m.DownSQL, "messages_fts5",
			"migration %d (%s) down must not touch the message search index", m.Version, m.Description)
	}
}

// TestMigrateUp_NewerSchemaIsLeftAlone records what MigrateUp does on a
// database that a newer build migrated (a version above every embedded
// migration is applied): it does not refuse the database. It applies nothing,
// returns nil and leaves the version as it is. cmd/loom/decision.go relies on
// this description.
func TestMigrateUp_NewerSchemaIsLeftAlone(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()

	migrator, err := NewMigrator(db, observability.NewNoOpTracer())
	require.NoError(t, err)
	require.NoError(t, migrator.MigrateUp(ctx))

	newer := latestMigrationVersion(t) + 1
	seedAppliedVersions(t, db, newer)

	require.NoError(t, migrator.MigrateUp(ctx), "MigrateUp must not refuse a database with a newer schema")
	version, err := migrator.CurrentVersion(ctx)
	require.NoError(t, err)
	assert.Equal(t, newer, version, "MigrateUp must leave the newer version as it is")
	pending, err := migrator.PendingMigrations(ctx)
	require.NoError(t, err)
	assert.Empty(t, pending, "nothing may be pending on a database with a newer schema")
}
