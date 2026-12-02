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

package agent

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/teradata-labs/loom/pkg/observability"
)

// SessionsInRun reads the sessions of one run for one user. The SQLite store
// has an index on sessions(user_id, run_id) for it, with the name and the
// columns of the Postgres index (migration 000033), and the lookup uses it.
// A new database gets the index, and so does a database from before run_id
// and user_id, which gets the two columns in the store's schema pass. Without
// the index the lookup reads every session of the user.
func TestSessionStore_RunIndexExistsOnANewAndAnUpgradedDatabase(t *testing.T) {
	// oldSchema is the sessions table of a database from before user_id and
	// run_id, with the tables the schema pass alters beside it.
	const oldSchema = `
	CREATE TABLE sessions (
		id TEXT PRIMARY KEY,
		context_json TEXT,
		created_at INTEGER NOT NULL,
		updated_at INTEGER NOT NULL,
		total_cost_usd REAL DEFAULT 0,
		total_tokens INTEGER DEFAULT 0
	);
	CREATE TABLE messages (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		session_id TEXT NOT NULL,
		role TEXT NOT NULL,
		content TEXT,
		tool_calls_json TEXT,
		tool_use_id TEXT,
		tool_result_json TEXT,
		timestamp INTEGER NOT NULL,
		token_count INTEGER DEFAULT 0,
		cost_usd REAL DEFAULT 0,
		FOREIGN KEY (session_id) REFERENCES sessions(id) ON DELETE CASCADE
	);
	INSERT INTO sessions (id, context_json, created_at, updated_at) VALUES ('before-run-id', '{}', 1000000, 1000000);`

	tests := []struct {
		name string
		// prepare makes the database file at path before the store opens it.
		prepare func(t *testing.T, path string)
	}{
		{name: "a new database", prepare: func(*testing.T, string) {}},
		{name: "a database from before run_id and user_id", prepare: func(t *testing.T, path string) {
			db, err := sql.Open("sqlite3", path)
			require.NoError(t, err, "open the old database")
			_, err = db.Exec(oldSchema)
			require.NoError(t, err, "create the old schema")
			require.NoError(t, db.Close(), "close the old database")
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), "sessions.db")
			tc.prepare(t, path)
			store, err := NewSessionStore(path, observability.NewNoOpTracer())
			require.NoError(t, err, "open the store")
			t.Cleanup(func() { _ = store.Close() })
			ctx := context.Background()

			var def string
			require.NoError(t, store.db.QueryRowContext(ctx,
				"SELECT sql FROM sqlite_master WHERE type = 'index' AND tbl_name = 'sessions' AND name = 'idx_sessions_user_run'").Scan(&def),
				"the store's database has the run index")
			assert.Contains(t, def, "sessions(user_id, run_id)", "the index is on the columns SessionsInRun filters on, user first")

			rows, err := store.db.QueryContext(ctx,
				"EXPLAIN QUERY PLAN SELECT id FROM sessions WHERE run_id = ? AND user_id = ?", "run-1", storeUserID(ctx))
			require.NoError(t, err, "plan the lookup of SessionsInRun")
			defer func() { _ = rows.Close() }()
			var plan []string
			for rows.Next() {
				var id, parent, notUsed int
				var detail string
				require.NoError(t, rows.Scan(&id, &parent, &notUsed, &detail), "read a step of the plan")
				plan = append(plan, detail)
			}
			require.NoError(t, rows.Err(), "read the plan")
			assert.Contains(t, strings.Join(plan, "; "), "idx_sessions_user_run", "the lookup reads by the run index")

			// The lookup still gives the run's sessions, and only them.
			for _, id := range []string{"in-run-a", "in-run-b", "not-in-run"} {
				require.NoError(t, store.SaveSession(ctx, &Session{ID: id, AgentID: "a", Context: map[string]interface{}{}}), "save %s", id)
			}
			require.NoError(t, store.StampRunID(ctx, "in-run-a", "run-1"), "stamp the first session")
			require.NoError(t, store.StampRunID(ctx, "in-run-b", "run-1"), "stamp the second session")
			got, err := store.SessionsInRun(ctx, "run-1")
			require.NoError(t, err, "list the sessions of the run")
			assert.ElementsMatch(t, []string{"in-run-a", "in-run-b"}, got, "the sessions stamped with the run")
		})
	}
}
