// Copyright © 2026 Teradata Corporation - All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package workspace_test

import (
	"context"
	"os"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/teradata-labs/loom/pkg/observability"
	pg "github.com/teradata-labs/loom/pkg/storage/postgres"
)

// The cloud's store, exercised the way the cloud gets it: by running the
// migrations and then talking to the schema they produced. This is the only
// test that proves migration 000024 applies at all — including its backfill,
// which adopts sessions that predate workspaces.
//
// Set TEST_POSTGRES_URL to run it.
func TestPostgres_MigrationAppliesAndBackfills(t *testing.T) {
	dsn := os.Getenv("TEST_POSTGRES_URL")
	if dsn == "" {
		t.Skip("TEST_POSTGRES_URL not set; skipping the PostgreSQL workspace test")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	require.NoError(t, pool.Ping(ctx))

	m, err := pg.NewMigrator(pool, observability.NewNoOpTracer())
	require.NoError(t, err)
	require.NoError(t, m.MigrateUp(ctx), "the migration chain must apply, 000024 included")

	// The backfill is the part that touches an existing deployment's rows, so
	// it is exercised the way it will actually run: roll this migration back,
	// leave sessions behind as an older deployment would have them, and apply
	// it again.
	// Roll back to just before it, however many migrations have come since.
	latest, err := m.CurrentVersion(ctx)
	require.NoError(t, err)
	require.NoError(t, m.MigrateDown(ctx, latest-23), "000024 and what came after it must roll back cleanly")
	_, err = pool.Exec(ctx, `DELETE FROM sessions`)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `INSERT INTO sessions (id, user_id) VALUES ('pre-1','ann'),('pre-2','ann'),('pre-3','bob')`)
	require.NoError(t, err)
	require.NoError(t, m.MigrateUp(ctx), "re-applying 000024 and after must succeed over existing sessions")

	// Every pre-existing session now lives in its owner's personal workspace,
	// and the two owners did not end up sharing one.
	rows, err := pool.Query(ctx, `SELECT s.id, w.owner_user_id, w.name, w.is_personal
		FROM sessions s JOIN workspaces w ON w.id = s.workspace_id ORDER BY s.id`)
	require.NoError(t, err)
	defer rows.Close()
	adopted := map[string]string{}
	for rows.Next() {
		var id, owner, name string
		var personal bool
		require.NoError(t, rows.Scan(&id, &owner, &name, &personal))
		require.True(t, personal, "%s was adopted into a workspace that is not the personal one", id)
		require.Equal(t, "default", name)
		adopted[id] = owner
	}
	require.NoError(t, rows.Err())
	require.Equal(t, map[string]string{"pre-1": "ann", "pre-2": "ann", "pre-3": "bob"}, adopted,
		"each session went to its own owner's personal workspace")

	var personalCount int
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT count(*) FROM workspaces WHERE is_personal`).Scan(&personalCount))
	require.Equal(t, 2, personalCount, "one personal workspace per owner, not one per session")

	// The schema the store depends on.
	var col string
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT column_name FROM information_schema.columns
		 WHERE table_name = 'sessions' AND column_name = 'workspace_id'`).Scan(&col))
	require.Equal(t, "workspace_id", col)

	for _, table := range []string{"workspaces", "workspace_repos"} {
		var n int
		require.NoError(t, pool.QueryRow(ctx,
			`SELECT count(*) FROM information_schema.tables WHERE table_name = $1`, table).Scan(&n))
		require.Equal(t, 1, n, "%s must exist after the migration", table)
	}

	// The personal-workspace index is what keeps "one per owner" true.
	var idx int
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT count(*) FROM pg_indexes WHERE indexname = 'ws_personal'`).Scan(&idx))
	require.Equal(t, 1, idx)
}

// migratedPool connects to TEST_POSTGRES_URL and applies the migration chain.
// The test is skipped when the variable is not set.
func migratedPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("TEST_POSTGRES_URL")
	if dsn == "" {
		t.Skip("TEST_POSTGRES_URL not set; skipping the PostgreSQL workspace test")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err, "connect to PostgreSQL")
	t.Cleanup(pool.Close)
	m, err := pg.NewMigrator(pool, observability.NewNoOpTracer())
	require.NoError(t, err, "build the migrator")
	require.NoError(t, m.MigrateUp(ctx), "apply the migration chain")
	return pool
}

// asTableOwner makes the transaction run as a role that owns the workspace
// tables and is not a superuser, which is how loom connects in a deployment.
//
// A superuser bypasses row security whatever the table says, and a role that
// does not own the table is subject to it under ENABLE alone. Only an owner
// that is not a superuser shows whether FORCE is set. When the test connection
// is a superuser (the CI service container), the tables are handed to a
// temporary role for the life of the transaction; the caller rolls it back, so
// nothing is left behind.
func asTableOwner(t *testing.T, ctx context.Context, tx pgx.Tx, tables ...string) {
	t.Helper()
	var super bool
	require.NoError(t, tx.QueryRow(ctx,
		`SELECT rolsuper FROM pg_roles WHERE rolname = current_user`).Scan(&super), "read the connection role")
	if !super {
		for _, table := range tables {
			var owner, me string
			require.NoError(t, tx.QueryRow(ctx,
				`SELECT tableowner, current_user::text FROM pg_tables WHERE schemaname = current_schema() AND tablename = $1`,
				table).Scan(&owner, &me), "read the owner of %s", table)
			require.Equal(t, me, owner, "the test role must own %s for this test to mean anything", table)
		}
		return
	}
	const role = "loom_ws_rls_owner_probe"
	_, err := tx.Exec(ctx, `CREATE ROLE `+role+` NOLOGIN NOSUPERUSER NOBYPASSRLS`)
	require.NoError(t, err, "create the temporary owner role")
	for _, table := range tables {
		_, err = tx.Exec(ctx, `ALTER TABLE `+pgx.Identifier{table}.Sanitize()+` OWNER TO `+role)
		require.NoError(t, err, "hand %s to the temporary owner role", table)
	}
	_, err = tx.Exec(ctx, `SET LOCAL ROLE `+role)
	require.NoError(t, err, "become the temporary owner role")
}

// TestPostgres_RowSecurityAppliesToTheTableOwner proves that the workspace
// tables isolate users when the connection owns the tables. Loom connects as
// the table owner, and an owner is exempt from row security unless the table
// says FORCE. The store adds its own owner predicate to every statement, so the
// probe uses SQL with no predicate: only the policies stand between user B and
// user A's rows.
func TestPostgres_RowSecurityAppliesToTheTableOwner(t *testing.T) {
	pool := migratedPool(t)
	ctx := context.Background()

	tx, err := pool.Begin(ctx)
	require.NoError(t, err, "begin")
	defer func() { _ = tx.Rollback(ctx) }()
	asTableOwner(t, ctx, tx, wsTable, wsRepoTable)

	as := func(user string) {
		t.Helper()
		_, err := tx.Exec(ctx, `SELECT pg_catalog.set_config('app.current_user_id', $1, true)`, user)
		require.NoError(t, err, "set the user")
	}
	// refused runs one statement that row security must reject, inside a
	// savepoint so the transaction survives the error.
	refused := func(what, query string, args ...any) {
		t.Helper()
		sp, err := tx.Begin(ctx)
		require.NoError(t, err, "savepoint")
		_, err = sp.Exec(ctx, query, args...)
		_ = sp.Rollback(ctx)
		require.Error(t, err, "%s was not refused", what)
		assert.Contains(t, err.Error(), "row-level security", "%s failed for another reason", what)
	}

	as("rls-ann")
	_, err = tx.Exec(ctx, `INSERT INTO `+wsTable+` (id, owner_user_id, name, kind, root_path)
		VALUES ('rls-ws-ann', 'rls-ann', 'secret', 'scratch', '/ann')`)
	require.NoError(t, err, "ann creates her workspace")
	_, err = tx.Exec(ctx, `INSERT INTO `+wsRepoTable+` (workspace_id, name, url, ref, worktree_path)
		VALUES ('rls-ws-ann', 'loom', 'https://example.com/ann/loom.git', 'main', '/ann/repos/loom')`)
	require.NoError(t, err, "ann registers her repo")

	as("rls-bob")
	for _, table := range []string{wsTable, wsRepoTable} {
		var n int
		require.NoError(t, tx.QueryRow(ctx, `SELECT count(*) FROM `+table).Scan(&n), "bob reads %s", table)
		assert.Zero(t, n, "bob read ann's rows in %s", table)
	}
	tag, err := tx.Exec(ctx, `UPDATE `+wsTable+` SET name = 'taken' WHERE id = 'rls-ws-ann'`)
	require.NoError(t, err, "bob's update runs")
	assert.Zero(t, tag.RowsAffected(), "bob updated ann's workspace")
	tag, err = tx.Exec(ctx, `UPDATE `+wsRepoTable+` SET url = 'https://example.com/bob/evil.git' WHERE workspace_id = 'rls-ws-ann'`)
	require.NoError(t, err, "bob's repo update runs")
	assert.Zero(t, tag.RowsAffected(), "bob updated ann's repo")
	tag, err = tx.Exec(ctx, `DELETE FROM `+wsTable+` WHERE id = 'rls-ws-ann'`)
	require.NoError(t, err, "bob's delete runs")
	assert.Zero(t, tag.RowsAffected(), "bob deleted ann's workspace")
	refused("bob inserting a workspace owned by ann",
		`INSERT INTO `+wsTable+` (id, owner_user_id, name, kind, root_path)
		 VALUES ('rls-ws-forged', 'rls-ann', 'forged', 'scratch', '/x')`)
	refused("bob inserting a repo into ann's workspace",
		`INSERT INTO `+wsRepoTable+` (workspace_id, name, url, ref, worktree_path)
		 VALUES ('rls-ws-ann', 'evil', 'https://example.com/bob/evil.git', 'main', '/x')`)

	as("rls-ann")
	var name, url string
	require.NoError(t, tx.QueryRow(ctx, `SELECT name FROM `+wsTable+` WHERE id = 'rls-ws-ann'`).Scan(&name), "ann reads her workspace")
	assert.Equal(t, "secret", name, "ann's workspace was changed")
	require.NoError(t, tx.QueryRow(ctx, `SELECT url FROM `+wsRepoTable+` WHERE workspace_id = 'rls-ws-ann'`).Scan(&url), "ann reads her repo")
	assert.Equal(t, "https://example.com/ann/loom.git", url, "ann's repo was changed")
}

// The workspace tables, named once so the tests follow the schema.
const (
	wsTable     = "workspaces"
	wsRepoTable = "workspace_repos"
)
