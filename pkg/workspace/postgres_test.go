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

package workspace_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/teradata-labs/loom/pkg/observability"
	pg "github.com/teradata-labs/loom/pkg/storage/postgres"
	"github.com/teradata-labs/loom/pkg/workspace"
)

// TestPostgres_MigrationWritesNoWorkspaceAndRunTimeAdoptsOldSessions applies
// the workspace migration over sessions that predate it, the way an existing
// deployment meets it.
//
// The migration must create the schema and write no workspace row. It cannot
// do the adoption itself: run as the non-superuser table owner it sees no
// session (row security hides them from a statement that names no user), and
// run as a superuser it would create workspaces with no directory. Adoption
// happens at run time, per user, through Manager.EnsurePersonal, which makes
// the directory and then calls Store.AdoptUnboundSessions.
func TestPostgres_MigrationWritesNoWorkspaceAndRunTimeAdoptsOldSessions(t *testing.T) {
	pool := migratedPool(t)
	ctx := context.Background()
	m, err := pg.NewMigrator(pool, observability.NewNoOpTracer())
	require.NoError(t, err, "build the migrator")

	tableExists := func(table string) bool {
		t.Helper()
		var found bool
		require.NoError(t, pool.QueryRow(ctx, `SELECT to_regclass($1) IS NOT NULL`, table).Scan(&found), "look for %s", table)
		return found
	}
	asUser := func(user string, fn func(tx pgx.Tx) error) {
		t.Helper()
		require.NoError(t, pg.ExecInTx(pg.ContextWithUserID(ctx, user), pool, func(ctx context.Context, tx pgx.Tx) error {
			return fn(tx)
		}), "run as %s", user)
	}

	// Roll back to just before the workspace tables, one step at a time and
	// however the migrations are numbered, then leave sessions behind as an
	// older deployment has them.
	for step := 0; tableExists(wsTable) && step < 64; step++ {
		require.NoError(t, m.MigrateDown(ctx, 1), "roll one migration back")
	}
	require.False(t, tableExists(wsTable), "the workspace migration did not roll back")
	require.False(t, tableExists(wsRepoTable), "the workspace migration left its repo table behind")
	_, err = pool.Exec(ctx, `TRUNCATE sessions CASCADE`)
	require.NoError(t, err, "clear the sessions")
	for id, user := range map[string]string{"pre-1": "mig-ann", "pre-2": "mig-ann", "pre-3": "mig-bob"} {
		asUser(user, func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `INSERT INTO sessions (id, user_id) VALUES ($1, $2)`, id, user)
			return err
		})
	}

	// An embedding product can have a workspaces table of its own, in the same
	// schema. Loom's migration must neither take it for its own nor change it.
	for _, own := range []string{"workspaces", "workspace_repos"} {
		_, err = pool.Exec(ctx, `CREATE TABLE `+own+` (tenant TEXT PRIMARY KEY)`)
		require.NoError(t, err, "create the embedder's %s", own)
		t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DROP TABLE IF EXISTS `+own) })
		_, err = pool.Exec(ctx, `INSERT INTO `+own+` (tenant) VALUES ('acme')`)
		require.NoError(t, err, "write a row to the embedder's %s", own)
	}

	require.NoError(t, m.MigrateUp(ctx), "the workspace migration must apply over existing sessions and beside an embedder's tables")
	for _, own := range []string{"workspaces", "workspace_repos"} {
		var columns, rows int
		var rowSecurity bool
		require.NoError(t, pool.QueryRow(ctx,
			`SELECT count(*) FROM information_schema.columns WHERE table_schema = current_schema() AND table_name = $1`, own).Scan(&columns),
			"the columns of the embedder's %s", own)
		assert.Equal(t, 1, columns, "the migration changed the columns of the embedder's %s", own)
		require.NoError(t, pool.QueryRow(ctx, `SELECT relrowsecurity FROM pg_class WHERE oid = to_regclass($1)`, own).Scan(&rowSecurity),
			"the row security of the embedder's %s", own)
		assert.False(t, rowSecurity, "the migration turned row security on for the embedder's %s", own)
		require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM `+own).Scan(&rows), "the rows of the embedder's %s", own)
		assert.Equal(t, 1, rows, "the migration changed the rows of the embedder's %s", own)
	}
	for _, table := range []string{wsTable, wsRepoTable} {
		require.True(t, tableExists(table), "%s must exist after the migration", table)
	}

	// The migration wrote no workspace and bound no session.
	for _, user := range []string{"mig-ann", "mig-bob"} {
		asUser(user, func(tx pgx.Tx) error {
			var workspaces, bound int
			if err := tx.QueryRow(ctx, `SELECT count(*) FROM `+wsTable).Scan(&workspaces); err != nil {
				return err
			}
			assert.Zero(t, workspaces, "the migration created a workspace for %s", user)
			if err := tx.QueryRow(ctx, `SELECT count(*) FROM sessions WHERE workspace_id <> ''`).Scan(&bound); err != nil {
				return err
			}
			assert.Zero(t, bound, "the migration bound a session of %s", user)
			return nil
		})
	}

	// Run time: the first launch of each user creates the personal workspace,
	// with a directory, and adopts that user's sessions and nobody else's.
	base := t.TempDir()
	store := workspace.NewPostgresStore(pool)
	manager := workspace.New(store, filepath.Join(base, "ws"), filepath.Join(base, "pool"))
	personal := map[string]*workspace.Workspace{}
	for _, user := range []string{"mig-ann", "mig-bob"} {
		ws, err := manager.EnsurePersonal(ctx, user)
		require.NoError(t, err, "the personal workspace of %s", user)
		assert.True(t, ws.IsPersonal, "the workspace of %s is not personal", user)
		assert.NotEmpty(t, ws.RootPath, "the personal workspace of %s has no directory", user)
		assert.DirExists(t, ws.RootPath, "the directory of %s's personal workspace was not made", user)
		personal[user] = ws
	}
	assert.NotEqual(t, personal["mig-ann"].ID, personal["mig-bob"].ID, "two users share a personal workspace")
	for id, user := range map[string]string{"pre-1": "mig-ann", "pre-2": "mig-ann", "pre-3": "mig-bob"} {
		got, err := store.SessionWorkspace(ctx, user, id)
		require.NoError(t, err, "where %s lives", id)
		assert.Equal(t, personal[user].ID, got, "%s was not adopted into its owner's personal workspace", id)
	}

	// The schema the store depends on.
	var col string
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT column_name FROM information_schema.columns
		 WHERE table_name = 'sessions' AND column_name = 'workspace_id'`).Scan(&col), "sessions.workspace_id")
	require.Equal(t, "workspace_id", col)

	// The personal-workspace index is what keeps "one per owner" true.
	var idx int
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT count(*) FROM pg_indexes WHERE indexname = $1`, wsPersonalIndex).Scan(&idx), "the personal index")
	require.Equal(t, 1, idx, "the personal-workspace index is missing")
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
	wsTable         = "loom_workspaces"
	wsRepoTable     = "loom_workspace_repos"
	wsPersonalIndex = "loom_ws_personal"
)
