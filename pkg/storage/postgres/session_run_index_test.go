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

package postgres

import (
	"context"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/teradata-labs/loom/pkg/observability"
)

// runIndexName is the index SessionsInRun reads by: sessions(user_id, run_id).
const runIndexName = "idx_sessions_user_run"

// emptySchemaPool returns a pool whose connections see only a new, empty
// schema of the test database, and the schema's name. The migrations of a
// test run in it without a change to the public schema that the other tests
// share. The schema is dropped when the test ends.
func emptySchemaPool(t *testing.T) (*pgxpool.Pool, string) {
	t.Helper()
	dsn := os.Getenv("TEST_POSTGRES_URL")
	if dsn == "" {
		t.Skip("TEST_POSTGRES_URL not set; skipping PostgreSQL store test")
	}
	ctx := context.Background()
	schema := fmt.Sprintf("run_index_test_%d_%d", os.Getpid(), time.Now().UnixNano())

	admin, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err, "connect to PostgreSQL")
	_, err = admin.Exec(ctx, "CREATE SCHEMA "+schema)
	require.NoError(t, err, "create the empty schema")
	t.Cleanup(func() {
		_, _ = admin.Exec(context.Background(), "DROP SCHEMA IF EXISTS "+schema+" CASCADE")
		admin.Close()
	})

	cfg, err := pgxpool.ParseConfig(dsn)
	require.NoError(t, err, "parse the test DSN")
	cfg.AfterConnect = func(ctx context.Context, c *pgx.Conn) error {
		_, err := c.Exec(ctx, "SET search_path TO "+schema)
		return err
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	require.NoError(t, err, "connect with the schema as the search path")
	t.Cleanup(pool.Close)
	return pool, schema
}

// runIndexDef returns the definition of the run index in schema, or "" when
// the schema has no such index.
func runIndexDef(t *testing.T, pool *pgxpool.Pool, schema string) string {
	t.Helper()
	var def string
	err := pool.QueryRow(context.Background(),
		"SELECT indexdef FROM pg_indexes WHERE schemaname = $1 AND tablename = 'sessions' AND indexname = $2",
		schema, runIndexName).Scan(&def)
	if errors.Is(err, pgx.ErrNoRows) {
		return ""
	}
	require.NoError(t, err, "read the index definition")
	return def
}

// hasRunIDColumn reports whether the sessions table of schema has run_id.
func hasRunIDColumn(t *testing.T, pool *pgxpool.Pool, schema string) bool {
	t.Helper()
	var n int
	require.NoError(t, pool.QueryRow(context.Background(),
		"SELECT COUNT(*) FROM information_schema.columns WHERE table_schema = $1 AND table_name = 'sessions' AND column_name = 'run_id'",
		schema).Scan(&n), "read the columns of sessions")
	return n == 1
}

// Migration 000034 adds sessions.run_id and the index SessionsInRun reads by,
// sessions(user_id, run_id). Without the index the lookup of a run's sessions
// reads every session of the user.
//
// The test migrates an empty schema to version 33, which is what a database
// has before this branch's last migration. It puts a session in it, then
// migrates up. The session keeps its row and gets an empty run_id, and the
// index is there. The up migration can run again with no error. The down migration
// removes the index and the column, and the database can go up once more.
func TestMigration34_AVersion33DatabaseGetsTheRunColumnAndItsIndex(t *testing.T) {
	pool, schema := emptySchemaPool(t)
	ctx := context.Background()

	all, err := loadMigrations()
	require.NoError(t, err, "load the embedded migrations")
	require.Equal(t, 34, all[len(all)-1].Version, "precondition: 000034 is the last migration")
	var before34 []Migration
	var m34 Migration
	for _, m := range all {
		if m.Version < 34 {
			before34 = append(before34, m)
		} else {
			m34 = m
		}
	}

	// A database at version 33.
	at33 := &Migrator{pool: pool, tracer: observability.NewNoOpTracer(), migrations: before34}
	require.NoError(t, at33.MigrateUp(ctx), "migrate the empty schema to version 33")
	v, err := at33.CurrentVersion(ctx)
	require.NoError(t, err, "read the version")
	require.Equal(t, 33, v, "precondition: the database is at version 33")
	require.False(t, hasRunIDColumn(t, pool, schema), "precondition: version 33 has no run_id")
	require.Empty(t, runIndexDef(t, pool, schema), "precondition: version 33 has no run index")
	_, err = pool.Exec(ctx,
		"INSERT INTO sessions (id, user_id, created_at, updated_at) VALUES ('before-34', 'user-a', NOW(), NOW())")
	require.NoError(t, err, "a session written at version 33")

	// The upgrade.
	migrator, err := NewMigrator(pool, observability.NewNoOpTracer())
	require.NoError(t, err, "build the migrator")
	require.NoError(t, migrator.MigrateUp(ctx), "a database at version 33 must upgrade")
	v, err = migrator.CurrentVersion(ctx)
	require.NoError(t, err, "read the version")
	assert.Equal(t, 34, v, "the database is at version 34")
	assert.True(t, hasRunIDColumn(t, pool, schema), "version 34 has run_id")
	def := runIndexDef(t, pool, schema)
	require.NotEmpty(t, def, "version 34 has the run index")
	assert.Contains(t, def, "(user_id, run_id)", "the index is on the columns SessionsInRun filters on, user first")
	var runID string
	require.NoError(t, pool.QueryRow(ctx, "SELECT run_id FROM sessions WHERE id = 'before-34'").Scan(&runID),
		"the session from version 33 is still there")
	assert.Empty(t, runID, "a session from before the column belongs to no run")

	// The up migration is idempotent: a second run changes nothing.
	_, err = pool.Exec(ctx, m34.UpSQL)
	require.NoError(t, err, "the up migration can run on a database that has it")
	assert.Equal(t, def, runIndexDef(t, pool, schema), "the index is unchanged")

	// Down removes what up added, and up can run again.
	require.NoError(t, migrator.MigrateDown(ctx, 1), "roll 000034 back")
	v, err = migrator.CurrentVersion(ctx)
	require.NoError(t, err, "read the version")
	assert.Equal(t, 33, v, "the database is at version 33 again")
	assert.Empty(t, runIndexDef(t, pool, schema), "down removes the index")
	assert.False(t, hasRunIDColumn(t, pool, schema), "down removes the column")
	require.NoError(t, migrator.MigrateUp(ctx), "migrate up again after the rollback")
	assert.NotEmpty(t, runIndexDef(t, pool, schema), "the index is back")
}

// The database that the other store tests share has the run index too: the
// migrator that every store test runs made it.
func TestSessionsRunIndexExists_Postgres(t *testing.T) {
	pool := migratedAdminPool(t)
	var schema string
	require.NoError(t, pool.QueryRow(context.Background(), "SELECT current_schema()").Scan(&schema), "read the schema")

	def := runIndexDef(t, pool, schema)

	require.NotEmpty(t, def, "a migrated database has the run index")
	assert.Contains(t, def, "(user_id, run_id)", "the index is on the columns SessionsInRun filters on")
}
