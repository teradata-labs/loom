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
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/teradata-labs/loom/pkg/observability"
)

// Tests for migration 000015_messages_fts_rowid: the message search index
// keyed by message id, on the migrator schema path. The session store path
// has the same tests in pkg/agent/session_store_fts_test.go.

// messagesFTSMigration is the version of 000015_messages_fts_rowid.
const messagesFTSMigration = 15

// newMigratorUpTo returns a migrator that knows only the migrations up to and
// including maxVersion, so a test can stop a database at an earlier schema.
func newMigratorUpTo(t *testing.T, db *sql.DB, maxVersion int) *Migrator {
	t.Helper()
	m, err := NewMigrator(db, observability.NewNoOpTracer())
	require.NoError(t, err, "the migrator must load")
	var kept []Migration
	for _, mig := range m.migrations {
		if mig.Version <= maxVersion {
			kept = append(kept, mig)
		}
	}
	m.migrations = kept
	return m
}

// firstKeyedMigrationTriggers replaces the sync triggers with the first keyed
// form of them (commit e35ffd4c on this branch): the rows are keyed by
// message id, but the insert trigger does not remove a stale row first.
const firstKeyedMigrationTriggers = `
DROP TRIGGER IF EXISTS messages_fts5_insert;
DROP TRIGGER IF EXISTS messages_fts5_update;
DROP TRIGGER IF EXISTS messages_fts5_delete;

CREATE TRIGGER messages_fts5_insert AFTER INSERT ON messages
BEGIN
    INSERT INTO messages_fts5(rowid, message_id, session_id, role, content, timestamp)
    VALUES (NEW.id, NEW.id, NEW.session_id, NEW.role, NEW.content, NEW.timestamp);
END;

CREATE TRIGGER messages_fts5_update AFTER UPDATE OF id, session_id, role, content, timestamp ON messages
BEGIN
    DELETE FROM messages_fts5 WHERE rowid = OLD.id;
    INSERT INTO messages_fts5(rowid, message_id, session_id, role, content, timestamp)
    VALUES (NEW.id, NEW.id, NEW.session_id, NEW.role, NEW.content, NEW.timestamp);
END;

CREATE TRIGGER messages_fts5_delete AFTER DELETE ON messages
BEGIN
    DELETE FROM messages_fts5 WHERE rowid = OLD.id;
END;
`

// migFTSFixture is the content seedMigratorMessages wrote.
type migFTSFixture struct {
	// sessionA holds userID, assistantID, callID and toolID. sessionB holds
	// otherID. callID is an assistant message with no content.
	sessionA, sessionB                           string
	userID, assistantID, callID, toolID, otherID int64
	// want maps a search term to the ids of the messages that hold it.
	want map[string][]int64
}

// seedMigratorMessages writes two sessions and five messages with plain SQL,
// so the sync triggers of the database index them. One message has no
// content, as an assistant message that only calls a tool has.
func seedMigratorMessages(t *testing.T, db *sql.DB) migFTSFixture {
	t.Helper()
	ctx := context.Background()
	fx := migFTSFixture{sessionA: "fts-session-a", sessionB: "fts-session-b"}
	for _, id := range []string{fx.sessionA, fx.sessionB} {
		_, err := db.ExecContext(ctx,
			"INSERT INTO sessions (id, created_at, updated_at) VALUES (?, 1700000000, 1700000000)", id)
		require.NoError(t, err, "session %s must insert", id)
	}
	insert := func(sessionID, role, content string) int64 {
		res, err := db.ExecContext(ctx,
			"INSERT INTO messages (session_id, role, content, timestamp) VALUES (?, ?, ?, 1700000000)",
			sessionID, role, content)
		require.NoError(t, err, "message %q must insert", content)
		id, err := res.LastInsertId()
		require.NoError(t, err)
		return id
	}
	fx.userID = insert(fx.sessionA, "user", "quartz ledger alpha")
	fx.assistantID = insert(fx.sessionA, "assistant", "quartz ledger beta")
	fx.callID = insert(fx.sessionA, "assistant", "")
	fx.toolID = insert(fx.sessionA, "tool", "obsidian payload gamma")
	fx.otherID = insert(fx.sessionB, "user", "quartz harbor delta")
	fx.want = map[string][]int64{
		"quartz":   {fx.userID, fx.assistantID, fx.otherID},
		"ledger":   {fx.userID, fx.assistantID},
		"obsidian": {fx.toolID},
		"harbor":   {fx.otherID},
	}
	return fx
}

// migFTSCount runs a query that returns one integer.
func migFTSCount(t *testing.T, db *sql.DB, query string, args ...any) int {
	t.Helper()
	var n int
	require.NoError(t, db.QueryRowContext(context.Background(), query, args...).Scan(&n), "count query: %s", query)
	return n
}

// migFTSSearchIDs returns the message ids the index holds for term, in id
// order.
func migFTSSearchIDs(t *testing.T, db *sql.DB, term string) []int64 {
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

// migFTSTriggerSQL returns the stored text of a trigger, with whitespace
// collapsed.
func migFTSTriggerSQL(t *testing.T, db *sql.DB, name string) string {
	t.Helper()
	var ddl string
	require.NoError(t, db.QueryRowContext(context.Background(),
		"SELECT sql FROM sqlite_master WHERE type = 'trigger' AND name = ?", name).Scan(&ddl),
		"trigger %s must exist", name)
	return strings.Join(strings.Fields(ddl), " ")
}

// assertMigFTSKeyed checks the invariant of the keyed index: every message
// has exactly one index row, and the rowid of that row is the message id.
func assertMigFTSKeyed(t *testing.T, db *sql.DB) {
	t.Helper()
	messages := migFTSCount(t, db, "SELECT COUNT(*) FROM messages")
	assert.Equal(t, messages, migFTSCount(t, db, "SELECT COUNT(*) FROM messages_fts5"),
		"the index must hold one row for each message")
	assert.Zero(t, migFTSCount(t, db, "SELECT COUNT(*) FROM messages_fts5 WHERE rowid != message_id"),
		"every index row must have rowid = message id")
	assert.Zero(t, migFTSCount(t, db,
		"SELECT COUNT(*) FROM messages m WHERE NOT EXISTS (SELECT 1 FROM messages_fts5 f WHERE f.rowid = m.id)"),
		"every message must have an index row at rowid = id")
	assert.Zero(t, migFTSCount(t, db,
		"SELECT COUNT(*) FROM (SELECT message_id FROM messages_fts5 GROUP BY message_id HAVING COUNT(*) > 1)"),
		"no message may have two index rows")
}

// migFTSTriggersKeyed reports whether the three triggers have the keyed
// definitions of 000015, the guard of the insert trigger included.
func migFTSTriggersKeyed(t *testing.T, db *sql.DB) bool {
	t.Helper()
	insert := migFTSTriggerSQL(t, db, "messages_fts5_insert")
	update := migFTSTriggerSQL(t, db, "messages_fts5_update")
	del := migFTSTriggerSQL(t, db, "messages_fts5_delete")
	return strings.Contains(insert, "DELETE FROM messages_fts5 WHERE rowid = NEW.id;") &&
		strings.Contains(insert, "INSERT INTO messages_fts5(rowid, message_id,") &&
		strings.Contains(insert, "VALUES (NEW.id, NEW.id,") &&
		strings.Contains(update, "AFTER UPDATE OF id, session_id, role, content, timestamp ON messages") &&
		strings.Contains(update, "DELETE FROM messages_fts5 WHERE rowid = OLD.id;") &&
		strings.Contains(update, "INSERT INTO messages_fts5(rowid, message_id,") &&
		strings.Contains(del, "DELETE FROM messages_fts5 WHERE rowid = OLD.id;")
}

// migFTSDatabaseKinds are the two databases every behaviour is checked on.
var migFTSDatabaseKinds = []struct {
	name   string
	legacy bool
}{
	{name: "new database", legacy: false},
	{name: "database filled at version 14", legacy: true},
}

// openMigFTSKind returns a database at the latest version, seeded with the
// fixture. A legacy database is migrated to version 14 (the triggers of
// 000001), filled there so its index rowids are not the message ids, and
// migrated up afterwards.
func openMigFTSKind(t *testing.T, legacy bool) (*sql.DB, migFTSFixture) {
	t.Helper()
	ctx := context.Background()
	db := newTestDB(t)

	if !legacy {
		m, err := NewMigrator(db, observability.NewNoOpTracer())
		require.NoError(t, err)
		require.NoError(t, m.MigrateUp(ctx), "a new database must migrate to the latest version")
		return db, seedMigratorMessages(t, db)
	}

	fx := buildLegacyMigratorDB(t, db)
	m, err := NewMigrator(db, observability.NewNoOpTracer())
	require.NoError(t, err)
	require.NoError(t, m.MigrateUp(ctx), "the filled database must migrate to the latest version")
	return db, fx
}

// buildLegacyMigratorDB stops db at version 14 and fills it under the
// triggers of 000001.
func buildLegacyMigratorDB(t *testing.T, db *sql.DB) migFTSFixture {
	t.Helper()
	ctx := context.Background()
	old := newMigratorUpTo(t, db, messagesFTSMigration-1)
	require.NoError(t, old.MigrateUp(ctx), "the database must migrate to version 14")
	version, err := old.CurrentVersion(ctx)
	require.NoError(t, err)
	require.Equal(t, messagesFTSMigration-1, version, "the legacy fixture must stop before 000015")
	require.False(t, migFTSTriggersKeyed(t, db), "version 14 must have the old triggers")

	fx := seedMigratorMessages(t, db)
	// Under the old triggers an update of any column deletes the index row
	// and writes it again, with a new rowid.
	_, err = db.ExecContext(ctx, "UPDATE messages SET token_count = 7 WHERE id = ?", fx.userID)
	require.NoError(t, err)
	require.Positive(t, migFTSCount(t, db, "SELECT COUNT(*) FROM messages_fts5 WHERE rowid != message_id"),
		"the legacy fixture must have index rows whose rowid is not the message id")
	for term, ids := range fx.want {
		require.Equal(t, ids, migFTSSearchIDs(t, db, term), "legacy search for %q, before the upgrade", term)
	}
	return fx
}

// TestMigration15_MessagesFTSShape checks the shape migration 000015 leaves:
// the keyed triggers, one index row for each message at rowid = id, and the
// search results a filled database had before the migration.
func TestMigration15_MessagesFTSShape(t *testing.T) {
	t.Parallel()
	for _, tc := range migFTSDatabaseKinds {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			db, fx := openMigFTSKind(t, tc.legacy)

			assert.True(t, migFTSTriggersKeyed(t, db), "the three sync triggers must have the keyed definitions")
			assertMigFTSKeyed(t, db)
			for term, ids := range fx.want {
				assert.Equal(t, ids, migFTSSearchIDs(t, db, term),
					"the index must return the same ids for %q as before the migration", term)
			}
		})
	}
}

// TestMigration15_TriggerEffects checks what each kind of write does to the
// index row of a message.
func TestMigration15_TriggerEffects(t *testing.T) {
	t.Parallel()
	const sentinel = "zzsentinel"
	ctx := context.Background()

	// markRow changes the index row of a message out of band. A trigger that
	// rewrites the row from messages removes the mark.
	markRow := func(t *testing.T, db *sql.DB, id int64) {
		t.Helper()
		_, err := db.ExecContext(ctx, "UPDATE messages_fts5 SET content = ? WHERE rowid = ?", sentinel, id)
		require.NoError(t, err, "the index row must take the mark")
		require.Equal(t, []int64{id}, migFTSSearchIDs(t, db, sentinel), "the mark must be searchable")
	}
	exec := func(t *testing.T, db *sql.DB, query string, args ...any) {
		t.Helper()
		res, err := db.ExecContext(ctx, query, args...)
		require.NoError(t, err, "statement: %s", query)
		n, err := res.RowsAffected()
		require.NoError(t, err)
		require.Positive(t, n, "the statement must change a row: %s", query)
	}

	tests := []struct {
		name string
		run  func(t *testing.T, db *sql.DB, fx migFTSFixture)
	}{
		{
			name: "token count leaves the index row untouched",
			run: func(t *testing.T, db *sql.DB, fx migFTSFixture) {
				markRow(t, db, fx.userID)
				exec(t, db, "UPDATE messages SET token_count = 42, cost_usd = 0.5 WHERE id = ?", fx.userID)
				assert.Equal(t, []int64{fx.userID}, migFTSSearchIDs(t, db, sentinel),
					"an update of a column the index does not hold must not rewrite the index row")
			},
		},
		{
			name: "content replaces the index row",
			run: func(t *testing.T, db *sql.DB, fx migFTSFixture) {
				exec(t, db, "UPDATE messages SET content = 'zircon replacement', tool_result_json = NULL WHERE id = ?", fx.toolID)
				assert.Empty(t, migFTSSearchIDs(t, db, "obsidian"), "the old words must not be found")
				assert.Equal(t, []int64{fx.toolID}, migFTSSearchIDs(t, db, "zircon"), "the new words must be found")
			},
		},
		{
			name: "delete of a message removes the index row",
			run: func(t *testing.T, db *sql.DB, fx migFTSFixture) {
				exec(t, db, "DELETE FROM messages WHERE id = ?", fx.assistantID)
				assert.Equal(t, []int64{fx.userID}, migFTSSearchIDs(t, db, "ledger"),
					"the deleted message must not be found")
			},
		},
		{
			name: "delete of a session removes the index rows of its messages",
			run: func(t *testing.T, db *sql.DB, fx migFTSFixture) {
				exec(t, db, "DELETE FROM sessions WHERE id = ?", fx.sessionA)
				assert.Equal(t, []int64{fx.otherID}, migFTSSearchIDs(t, db, "quartz"),
					"only the other session's message must be found")
			},
		},
		{
			name: "a message inserted after the others is indexed at its id",
			run: func(t *testing.T, db *sql.DB, fx migFTSFixture) {
				// Remove the newest message first. The next message id is
				// then one more than the rowid FTS5 would pick by itself, so
				// only a trigger that sets the rowid puts the row at its id.
				exec(t, db, "DELETE FROM messages WHERE id = ?", fx.otherID)
				res, err := db.ExecContext(ctx,
					"INSERT INTO messages (session_id, role, content, timestamp) VALUES (?, 'assistant', 'feldspar epsilon', 1700000001)",
					fx.sessionB)
				require.NoError(t, err)
				id, err := res.LastInsertId()
				require.NoError(t, err)
				require.Greater(t, id, fx.otherID, "the new message must not reuse the deleted id")
				assert.Equal(t, []int64{id}, migFTSSearchIDs(t, db, "feldspar"), "the new message must be found")
				assert.Equal(t, 1, migFTSCount(t, db, "SELECT COUNT(*) FROM messages_fts5 WHERE rowid = ?", id),
					"the index row of the new message must sit at rowid = id")
			},
		},
	}

	for _, kind := range migFTSDatabaseKinds {
		for _, tc := range tests {
			t.Run(kind.name+"/"+tc.name, func(t *testing.T) {
				t.Parallel()
				db, fx := openMigFTSKind(t, kind.legacy)
				tc.run(t, db, fx)
				assertMigFTSKeyed(t, db)
			})
		}
	}
}

// TestMigration15_TriggerDeletePlan checks that the DELETE inside each of the
// three triggers finds the index row by rowid. FTS5 reports each
// constraint it uses after "INDEX n:", and "=" is equality on the rowid. With
// no constraint (the old WHERE message_id = OLD.id) it reads every row.
func TestMigration15_TriggerDeletePlan(t *testing.T) {
	t.Parallel()
	deleteStmt := regexp.MustCompile(`DELETE FROM messages_fts5 WHERE [^;]+`)
	rowidLookup := regexp.MustCompile(`messages_fts5 VIRTUAL TABLE INDEX \d+:=$`)
	plan := func(t *testing.T, db *sql.DB, statement string) []string {
		t.Helper()
		rows, err := db.QueryContext(context.Background(),
			"EXPLAIN QUERY PLAN "+strings.NewReplacer("OLD.id", "?", "NEW.id", "?").Replace(statement), 1)
		require.NoError(t, err, "plan of %q", statement)
		defer func() { _ = rows.Close() }()
		var out []string
		for rows.Next() {
			var id, parent, unused int
			var detail string
			require.NoError(t, rows.Scan(&id, &parent, &unused, &detail))
			out = append(out, detail)
		}
		require.NoError(t, rows.Err())
		return out
	}

	for _, kind := range migFTSDatabaseKinds {
		for _, trigger := range []string{"messages_fts5_insert", "messages_fts5_update", "messages_fts5_delete"} {
			t.Run(kind.name+"/"+trigger, func(t *testing.T) {
				t.Parallel()
				db, _ := openMigFTSKind(t, kind.legacy)

				stmt := deleteStmt.FindString(migFTSTriggerSQL(t, db, trigger))
				require.NotEmpty(t, stmt, "trigger %s must hold a DELETE on the index", trigger)
				got := plan(t, db, stmt)
				require.Len(t, got, 1, "the DELETE must have a one-step plan")
				assert.Regexp(t, rowidLookup, got[0], "the trigger's DELETE must look the row up by rowid")

				// The same assertion must fail for the statement the old
				// triggers ran, or it proves nothing.
				old := plan(t, db, "DELETE FROM messages_fts5 WHERE message_id = OLD.id")
				require.Len(t, old, 1)
				assert.NotRegexp(t, rowidLookup, old[0], "a DELETE by message_id must read as a full scan")
			})
		}
	}
}

// TestMigration15_DoesNotRebuildAKeyedIndex applies 000015 to a database
// whose index is keyed already, which is what the migrator meets after the
// session store has opened the database. One index row is removed out of band
// first: a rebuild would write it back.
func TestMigration15_DoesNotRebuildAKeyedIndex(t *testing.T) {
	t.Parallel()
	for _, tc := range migFTSDatabaseKinds {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			db, fx := openMigFTSKind(t, tc.legacy)

			_, err := db.ExecContext(ctx, "DELETE FROM messages_fts5 WHERE rowid = ?", fx.toolID)
			require.NoError(t, err)
			require.Empty(t, migFTSSearchIDs(t, db, "obsidian"), "the index row must be gone before the second run")

			// A second MigrateUp does nothing: the version is recorded.
			m, err := NewMigrator(db, observability.NewNoOpTracer())
			require.NoError(t, err)
			require.NoError(t, m.MigrateUp(ctx))
			assert.Empty(t, migFTSSearchIDs(t, db, "obsidian"), "a second MigrateUp must not rebuild the index")

			// The version record is gone but the triggers are keyed: the
			// migration runs again and must see that the index is keyed.
			_, err = db.ExecContext(ctx, "DELETE FROM schema_migrations WHERE version = ?", messagesFTSMigration)
			require.NoError(t, err)
			require.NoError(t, m.MigrateUp(ctx), "000015 must apply to a keyed database")
			version, err := m.CurrentVersion(ctx)
			require.NoError(t, err)
			require.Equal(t, latestMigrationVersion(t), version, "000015 must be recorded again")
			assert.Empty(t, migFTSSearchIDs(t, db, "obsidian"),
				"000015 must not rebuild an index that is keyed already")
			assert.True(t, migFTSTriggersKeyed(t, db), "the triggers must still be keyed")
		})
	}
}

// TestMigration15_Down checks the down migration: the old triggers come back,
// the index stays correct under them, and a later up keys it again.
func TestMigration15_Down(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db, fx := openMigFTSKind(t, true)
	m, err := NewMigrator(db, observability.NewNoOpTracer())
	require.NoError(t, err)

	require.NoError(t, m.MigrateDown(ctx, 1), "000015 must roll back")
	version, err := m.CurrentVersion(ctx)
	require.NoError(t, err)
	require.Equal(t, messagesFTSMigration-1, version, "the rollback must stop at version 14")

	assert.False(t, migFTSTriggersKeyed(t, db), "the down migration must restore the old triggers")
	update := migFTSTriggerSQL(t, db, "messages_fts5_update")
	assert.Contains(t, update, "AFTER UPDATE ON messages", "the restored update trigger must have no column list")
	assert.Contains(t, update, "DELETE FROM messages_fts5 WHERE message_id = OLD.id;",
		"the restored update trigger must delete by message_id")
	assert.Contains(t, migFTSTriggerSQL(t, db, "messages_fts5_delete"),
		"DELETE FROM messages_fts5 WHERE message_id = OLD.id;", "the restored delete trigger must delete by message_id")
	assert.Contains(t, migFTSTriggerSQL(t, db, "messages_fts5_insert"),
		"INSERT INTO messages_fts5(message_id,", "the restored insert trigger must let FTS5 pick the rowid")

	// The restored triggers keep the index in step with the keyed rows.
	_, err = db.ExecContext(ctx, "UPDATE messages SET content = 'zircon replacement' WHERE id = ?", fx.toolID)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, "DELETE FROM messages WHERE id = ?", fx.assistantID)
	require.NoError(t, err)
	res, err := db.ExecContext(ctx,
		"INSERT INTO messages (session_id, role, content, timestamp) VALUES (?, 'user', 'feldspar epsilon', 1700000002)",
		fx.sessionB)
	require.NoError(t, err)
	newID, err := res.LastInsertId()
	require.NoError(t, err)
	want := map[string][]int64{
		"quartz":   {fx.userID, fx.otherID},
		"obsidian": {},
		"zircon":   {fx.toolID},
		"feldspar": {newID},
	}
	for term, ids := range want {
		assert.Equal(t, ids, migFTSSearchIDs(t, db, term), "search for %q under the restored triggers", term)
	}
	assert.Equal(t, migFTSCount(t, db, "SELECT COUNT(*) FROM messages"),
		migFTSCount(t, db, "SELECT COUNT(*) FROM messages_fts5"),
		"the restored triggers must leave one index row for each message")

	// Up again: the old triggers are the record that the index must be
	// rebuilt.
	require.NoError(t, m.MigrateUp(ctx), "000015 must apply again")
	assert.True(t, migFTSTriggersKeyed(t, db), "the triggers must be keyed after the second up")
	assertMigFTSKeyed(t, db)
	for term, ids := range want {
		assert.Equal(t, ids, migFTSSearchIDs(t, db, term), "search for %q after the second up", term)
	}
}

// TestMigration15_FailureKeepsOldIndex runs the statements of 000015 followed
// by one that fails. The migrator applies a migration in one transaction, so
// the old triggers and the old index rows must still be there.
func TestMigration15_FailureKeepsOldIndex(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := newTestDB(t)
	fx := buildLegacyMigratorDB(t, db)

	type indexRow struct{ rowid, messageID int64 }
	indexRows := func() []indexRow {
		rows, err := db.QueryContext(ctx, "SELECT rowid, message_id FROM messages_fts5 ORDER BY rowid")
		require.NoError(t, err)
		defer func() { _ = rows.Close() }()
		var out []indexRow
		for rows.Next() {
			var r indexRow
			require.NoError(t, rows.Scan(&r.rowid, &r.messageID))
			out = append(out, r)
		}
		require.NoError(t, rows.Err())
		return out
	}
	triggers := func() []string {
		return []string{
			migFTSTriggerSQL(t, db, "messages_fts5_insert"),
			migFTSTriggerSQL(t, db, "messages_fts5_update"),
			migFTSTriggerSQL(t, db, "messages_fts5_delete"),
		}
	}
	rowsBefore, triggersBefore := indexRows(), triggers()

	m, err := NewMigrator(db, observability.NewNoOpTracer())
	require.NoError(t, err)
	found := false
	for i := range m.migrations {
		if m.migrations[i].Version == messagesFTSMigration {
			m.migrations[i].UpSQL += "\nINSERT INTO no_such_table_for_this_test VALUES (1);\n"
			found = true
		}
	}
	require.True(t, found, "migration 000015 must be embedded")

	require.Error(t, m.MigrateUp(ctx), "the migration must fail on its last statement")
	version, err := m.CurrentVersion(ctx)
	require.NoError(t, err)
	assert.Equal(t, messagesFTSMigration-1, version, "a failed 000015 must not be recorded")
	assert.Equal(t, triggersBefore, triggers(), "the old triggers must stay after a failed migration")
	assert.Equal(t, rowsBefore, indexRows(), "the old index rows must stay after a failed migration")
	for term, ids := range fx.want {
		assert.Equal(t, ids, migFTSSearchIDs(t, db, term), "search for %q must still work after a failed migration", term)
	}
}

// TestMigration15_BootstrappedWithoutMessages applies 000015 to a database
// the migrator took over at version 1 without running 000001, and that has
// neither a messages table nor the index. The migration must create both
// and not fail with "no such table".
func TestMigration15_BootstrappedWithoutMessages(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := newTestDB(t)
	_, err := db.ExecContext(ctx,
		"CREATE TABLE sessions (id TEXT PRIMARY KEY, created_at INTEGER NOT NULL, updated_at INTEGER NOT NULL)")
	require.NoError(t, err)

	m, err := NewMigrator(db, observability.NewNoOpTracer())
	require.NoError(t, err)
	require.NoError(t, m.MigrateUp(ctx), "a bootstrapped database without messages must migrate")

	fx := seedMigratorMessages(t, db)
	assert.True(t, migFTSTriggersKeyed(t, db), "the keyed triggers must be installed")
	assertMigFTSKeyed(t, db)
	assert.Equal(t, fx.want["quartz"], migFTSSearchIDs(t, db, "quartz"), "messages written afterwards must be indexed")
}

// TestMigration15_StaleIndexRowDoesNotFailInsert puts an index row at the id
// the next message gets and inserts a message. The state before it is the one
// an earlier build leaves when it fills an emptied index: keyed triggers and
// index rows without rowid = id. The insert must succeed and leave exactly
// one index row at that rowid, with the new content.
//
// The second case installs the first keyed triggers, which have no guard:
// there the same insert must fail with a constraint error, or the first case
// proves nothing.
func TestMigration15_StaleIndexRowDoesNotFailInsert(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	tests := []struct {
		name            string
		firstKeyed      bool
		wantInsertError string
	}{
		{name: "triggers of 000015 remove the stale row"},
		{name: "first keyed triggers fail the insert", firstKeyed: true, wantInsertError: "constraint"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			db, fx := openMigFTSKind(t, false)
			if tc.firstKeyed {
				_, err := db.ExecContext(ctx, firstKeyedMigrationTriggers)
				require.NoError(t, err, "the first keyed triggers must install")
			}

			// The index emptied, then filled the way builds before the keyed
			// index filled it: FTS5 picks the rowids.
			_, err := db.ExecContext(ctx, "DELETE FROM messages_fts5")
			require.NoError(t, err)
			_, err = db.ExecContext(ctx, `
				INSERT INTO messages_fts5(message_id, session_id, role, content, timestamp)
				SELECT id, session_id, role, content, timestamp
				FROM messages
				WHERE content IS NOT NULL AND content != ''`)
			require.NoError(t, err)
			require.Positive(t, migFTSCount(t, db, "SELECT COUNT(*) FROM messages_fts5 WHERE rowid != message_id"),
				"the fill must leave index rows whose rowid is not the message id")

			// That fill cannot reach the next message id by itself: it writes
			// rowids 1..n for n messages, and AUTOINCREMENT gives the next
			// message an id above every earlier one. The stale row at that id
			// is written here, out of band.
			nextID := int64(migFTSCount(t, db, "SELECT seq FROM sqlite_sequence WHERE name = 'messages'")) + 1
			require.Zero(t, migFTSCount(t, db, "SELECT COUNT(*) FROM messages_fts5 WHERE rowid = ?", nextID),
				"the fill alone must not put a row at the next message id")
			_, err = db.ExecContext(ctx, `
				INSERT INTO messages_fts5(rowid, message_id, session_id, role, content, timestamp)
				VALUES (?, 999999, 'gone-session', 'user', 'ghostword stale', 0)`, nextID)
			require.NoError(t, err)
			require.Equal(t, []int64{999999}, migFTSSearchIDs(t, db, "ghostword"), "the stale row must be searchable")

			res, err := db.ExecContext(ctx,
				"INSERT INTO messages (session_id, role, content, timestamp) VALUES (?, 'assistant', 'feldspar epsilon', 1700000003)",
				fx.sessionB)
			if tc.wantInsertError != "" {
				require.Error(t, err, "without the guard the stale row must fail the insert")
				assert.Contains(t, err.Error(), tc.wantInsertError, "the failure must be the constraint error of the index")
				assert.Zero(t, migFTSCount(t, db, "SELECT COUNT(*) FROM messages WHERE id = ?", nextID),
					"the message must not be saved when its index row cannot be written")
				return
			}
			require.NoError(t, err, "a stale index row must not fail the insert of a message")
			id, err := res.LastInsertId()
			require.NoError(t, err)
			require.Equal(t, nextID, id, "the message must get the id the stale row sat at")

			assert.Equal(t, 1, migFTSCount(t, db, "SELECT COUNT(*) FROM messages_fts5 WHERE rowid = ?", nextID),
				"there must be exactly one index row at the rowid of the message")
			var content string
			var messageID int64
			require.NoError(t, db.QueryRowContext(ctx,
				"SELECT content, message_id FROM messages_fts5 WHERE rowid = ?", nextID).Scan(&content, &messageID))
			assert.Equal(t, "feldspar epsilon", content, "the index row must hold the content of the new message")
			assert.Equal(t, nextID, messageID, "the index row must belong to the new message")
			assert.Empty(t, migFTSSearchIDs(t, db, "ghostword"), "the stale row must be gone")
			assert.Equal(t, []int64{nextID}, migFTSSearchIDs(t, db, "feldspar"), "the new message must be found")
		})
	}
}

// TestMigration15_FirstKeyedTriggersAreReplacedWithoutRebuild applies 000015
// to a database that has an earlier form of the keyed triggers and no record
// of 000015. Its index rows are keyed already, so only the triggers may
// change. One index row is removed out of band first: a rebuild would write
// it back.
func TestMigration15_FirstKeyedTriggersAreReplacedWithoutRebuild(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db, fx := openMigFTSKind(t, false)

	_, err := db.ExecContext(ctx, firstKeyedMigrationTriggers)
	require.NoError(t, err, "the first keyed triggers must install")
	require.False(t, migFTSTriggersKeyed(t, db), "the first keyed triggers must not have the guard")
	_, err = db.ExecContext(ctx, "DELETE FROM schema_migrations WHERE version = ?", messagesFTSMigration)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, "DELETE FROM messages_fts5 WHERE rowid = ?", fx.toolID)
	require.NoError(t, err)

	m, err := NewMigrator(db, observability.NewNoOpTracer())
	require.NoError(t, err)
	require.NoError(t, m.MigrateUp(ctx), "000015 must apply")

	assert.True(t, migFTSTriggersKeyed(t, db), "the triggers must be the ones of 000015, with the guard")
	assert.Empty(t, migFTSSearchIDs(t, db, "obsidian"), "000015 must not rebuild an index that is keyed already")
	assert.Equal(t, fx.want["quartz"], migFTSSearchIDs(t, db, "quartz"), "the other index rows must be as they were")
}
