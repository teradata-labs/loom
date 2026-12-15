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
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/teradata-labs/loom/internal/sqlitedriver"
	"github.com/teradata-labs/loom/pkg/observability"
	"github.com/teradata-labs/loom/pkg/storage/sqlite"
)

// legacyMessagesFTSSchema puts a database back in the shape every build before
// the keyed index wrote: an empty index and the three sync triggers of that
// time, word for word (pkg/agent/session_store.go before this change, and
// pkg/storage/sqlite/migrations/000001_initial_schema.up.sql). The update and
// delete triggers find the index row by message_id, and the insert trigger
// lets FTS5 pick the rowid.
const legacyMessagesFTSSchema = `
	DROP TRIGGER IF EXISTS messages_fts5_insert;
	DROP TRIGGER IF EXISTS messages_fts5_update;
	DROP TRIGGER IF EXISTS messages_fts5_delete;
	DROP TABLE IF EXISTS messages_fts5;

	CREATE VIRTUAL TABLE IF NOT EXISTS messages_fts5 USING fts5(
		message_id UNINDEXED,
		session_id UNINDEXED,
		role UNINDEXED,
		content,
		timestamp UNINDEXED,
		tokenize='porter unicode61'
	);
` + legacyMessagesFTSTriggers

// legacyMessagesFTSTriggers are the three sync triggers before the keyed
// index.
const legacyMessagesFTSTriggers = `
	CREATE TRIGGER IF NOT EXISTS messages_fts5_insert AFTER INSERT ON messages
	BEGIN
		INSERT INTO messages_fts5(message_id, session_id, role, content, timestamp)
		VALUES (NEW.id, NEW.session_id, NEW.role, NEW.content, NEW.timestamp);
	END;

	CREATE TRIGGER IF NOT EXISTS messages_fts5_update AFTER UPDATE ON messages
	BEGIN
		DELETE FROM messages_fts5 WHERE message_id = OLD.id;
		INSERT INTO messages_fts5(message_id, session_id, role, content, timestamp)
		VALUES (NEW.id, NEW.session_id, NEW.role, NEW.content, NEW.timestamp);
	END;

	CREATE TRIGGER IF NOT EXISTS messages_fts5_delete AFTER DELETE ON messages
	BEGIN
		DELETE FROM messages_fts5 WHERE message_id = OLD.id;
	END;
`

// firstKeyedMessagesFTSTriggers replaces the sync triggers with the first
// keyed form of them (commit e35ffd4c on this branch): the rows are keyed by
// message id, but the insert trigger does not remove a stale row first.
const firstKeyedMessagesFTSTriggers = `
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

// ftsFixture is the content seedFTSMessages wrote.
type ftsFixture struct {
	// sessionA holds userID, assistantID, callID and toolID. sessionB holds
	// otherID. callID is an assistant message with tool calls and no text.
	sessionA, sessionB                           string
	userID, assistantID, callID, toolID, otherID int64
	// want maps a search term to the ids of the messages that hold it.
	want map[string][]int64
}

// openFTSStore opens the session store at path and closes it with the test.
func openFTSStore(t *testing.T, path string) *SessionStore {
	t.Helper()
	return openFTSStoreWithConfig(t, DBConfig{Path: path})
}

// openFTSStoreWithConfig is openFTSStore for a database that needs more than
// a path (an encrypted one).
func openFTSStoreWithConfig(t *testing.T, cfg DBConfig) *SessionStore {
	t.Helper()
	store, err := NewSessionStoreWithConfig(cfg, observability.NewNoOpTracer())
	require.NoError(t, err, "the session store must open")
	t.Cleanup(func() { _ = store.Close() })
	return store
}

// seedFTSMessages writes two sessions and five messages through the store,
// so the sync triggers of the database index them. One message has no
// content, as an assistant message that only calls a tool has: the sync
// triggers index it like any other, and so must a rebuild.
func seedFTSMessages(t *testing.T, store *SessionStore) ftsFixture {
	t.Helper()
	ctx := context.Background()
	fx := ftsFixture{sessionA: "fts-session-a", sessionB: "fts-session-b"}
	for _, id := range []string{fx.sessionA, fx.sessionB} {
		require.NoError(t, store.SaveSession(ctx, &Session{
			ID:        id,
			Context:   map[string]interface{}{},
			CreatedAt: time.Now(),
			UpdatedAt: time.Now(),
		}), "session %s must save", id)
	}
	save := func(sessionID, role, content string, turnStart bool) int64 {
		msg := &Message{Role: role, Content: content, Timestamp: time.Now()}
		if role == "tool" {
			msg.ToolUseID = "call-1"
		}
		require.NoError(t, store.SaveMessage(ctx, sessionID, msg, turnStart), "message %q must save", content)
		var id int64
		_, err := fmt.Sscanf(msg.ID, "%d", &id)
		require.NoError(t, err, "SaveMessage must stamp the message id")
		return id
	}
	fx.userID = save(fx.sessionA, "user", "quartz ledger alpha", true)
	fx.assistantID = save(fx.sessionA, "assistant", "quartz ledger beta", false)
	fx.callID = save(fx.sessionA, "assistant", "", false)
	fx.toolID = save(fx.sessionA, "tool", "obsidian payload gamma", false)
	fx.otherID = save(fx.sessionB, "user", "quartz harbor delta", true)
	fx.want = map[string][]int64{
		"quartz":   {fx.userID, fx.assistantID, fx.otherID},
		"ledger":   {fx.userID, fx.assistantID},
		"obsidian": {fx.toolID},
		"harbor":   {fx.otherID},
	}
	return fx
}

// buildLegacyFTSDB creates a database at path as an earlier build left it:
// the old triggers, filled through them, with index rowids that are not the
// message ids. It returns the fixture and closes the database.
func buildLegacyFTSDB(t *testing.T, path string) ftsFixture {
	t.Helper()
	return buildLegacyFTSDBWithConfig(t, DBConfig{Path: path})
}

// buildLegacyFTSDBWithConfig is buildLegacyFTSDB for a database that needs
// more than a path (an encrypted one).
func buildLegacyFTSDBWithConfig(t *testing.T, cfg DBConfig) ftsFixture {
	t.Helper()
	ctx := context.Background()
	store, err := NewSessionStoreWithConfig(cfg, observability.NewNoOpTracer())
	require.NoError(t, err, "the session store must open")
	_, err = store.db.ExecContext(ctx, legacyMessagesFTSSchema)
	require.NoError(t, err, "the legacy index and triggers must install")

	fx := seedFTSMessages(t, store)

	// Under the old triggers an update of any column deletes the index row
	// and writes it again, with a new rowid. This is how the rowids of a
	// real database stopped matching the message ids.
	_, err = store.db.ExecContext(ctx, "UPDATE messages SET token_count = 7 WHERE id = ?", fx.userID)
	require.NoError(t, err, "the legacy update must run")

	drifted := ftsCount(t, store.db, "SELECT COUNT(*) FROM messages_fts5 WHERE rowid != message_id")
	require.Positive(t, drifted, "the legacy fixture must have index rows whose rowid is not the message id")
	current, err := messagesFTSCurrent(ctx, store.db)
	require.NoError(t, err)
	require.False(t, current, "the legacy fixture must not have the keyed triggers")
	for term, ids := range fx.want {
		require.Equal(t, ids, ftsSearchIDs(t, store.db, term), "legacy search for %q, before the upgrade", term)
	}
	require.NoError(t, store.Close(), "the legacy database must close")
	return fx
}

// ftsCount runs a query that returns one integer.
func ftsCount(t *testing.T, db *sql.DB, query string, args ...any) int {
	t.Helper()
	var n int
	require.NoError(t, db.QueryRowContext(context.Background(), query, args...).Scan(&n), "count query: %s", query)
	return n
}

// ftsSearchIDs returns the message ids the index holds for term, in id order.
func ftsSearchIDs(t *testing.T, db *sql.DB, term string) []int64 {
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

// ftsTriggerSQL returns the stored text of a trigger, with whitespace
// collapsed.
func ftsTriggerSQL(t *testing.T, db *sql.DB, name string) string {
	t.Helper()
	var ddl string
	require.NoError(t, db.QueryRowContext(context.Background(),
		"SELECT sql FROM sqlite_master WHERE type = 'trigger' AND name = ?", name).Scan(&ddl),
		"trigger %s must exist", name)
	return normalizeSQL(ddl)
}

// assertFTSKeyed checks the invariant of the keyed index: every message has
// exactly one index row, and the rowid of that row is the message id.
func assertFTSKeyed(t *testing.T, db *sql.DB) {
	t.Helper()
	messages := ftsCount(t, db, "SELECT COUNT(*) FROM messages")
	assert.Equal(t, messages, ftsCount(t, db, "SELECT COUNT(*) FROM messages_fts5"),
		"the index must hold one row for each message")
	assert.Zero(t, ftsCount(t, db, "SELECT COUNT(*) FROM messages_fts5 WHERE rowid != message_id"),
		"every index row must have rowid = message id")
	assert.Zero(t, ftsCount(t, db,
		"SELECT COUNT(*) FROM messages m WHERE NOT EXISTS (SELECT 1 FROM messages_fts5 f WHERE f.rowid = m.id)"),
		"every message must have an index row at rowid = id")
	assert.Zero(t, ftsCount(t, db,
		"SELECT COUNT(*) FROM (SELECT message_id FROM messages_fts5 GROUP BY message_id HAVING COUNT(*) > 1)"),
		"no message may have two index rows")
}

// assertFTSTriggersKeyed checks the stored text of the three triggers.
func assertFTSTriggersKeyed(t *testing.T, db *sql.DB) {
	t.Helper()
	current, err := messagesFTSCurrent(context.Background(), db)
	require.NoError(t, err)
	assert.True(t, current, "the three sync triggers must have the keyed definitions")

	insert := ftsTriggerSQL(t, db, "messages_fts5_insert")
	assert.Contains(t, insert, "DELETE FROM messages_fts5 WHERE rowid = NEW.id;",
		"the insert trigger must remove a stale row at its rowid first")
	assert.Contains(t, insert, "INSERT INTO messages_fts5(rowid, message_id,",
		"the insert trigger must set the rowid")
	assert.Contains(t, insert, "VALUES (NEW.id, NEW.id,", "the insert trigger must key the row by NEW.id")

	update := ftsTriggerSQL(t, db, "messages_fts5_update")
	assert.Contains(t, update, "AFTER UPDATE OF id, session_id, role, content, timestamp ON messages",
		"the update trigger must name the columns the index row holds")
	assert.Contains(t, update, "DELETE FROM messages_fts5 WHERE rowid = OLD.id;",
		"the update trigger must delete by rowid")
	assert.Contains(t, update, "INSERT INTO messages_fts5(rowid, message_id,",
		"the update trigger must write the row back at the same rowid")

	del := ftsTriggerSQL(t, db, "messages_fts5_delete")
	assert.Contains(t, del, "DELETE FROM messages_fts5 WHERE rowid = OLD.id;",
		"the delete trigger must delete by rowid")
}

// ftsDatabaseKinds are the two databases every behaviour is checked on.
var ftsDatabaseKinds = []struct {
	name   string
	legacy bool
}{
	{name: "new database", legacy: false},
	{name: "database filled under the old triggers", legacy: true},
}

// openFTSKind opens a store of the given kind, seeded with the fixture. A
// legacy database is created with the old triggers, filled, closed, and then
// opened by the current code, which upgrades it.
func openFTSKind(t *testing.T, legacy bool) (*SessionStore, ftsFixture, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "fts.db")
	if legacy {
		fx := buildLegacyFTSDB(t, path)
		return openFTSStore(t, path), fx, path
	}
	store := openFTSStore(t, path)
	return store, seedFTSMessages(t, store), path
}

// TestMessagesFTS_InitSchema checks the shape initSchema leaves: the keyed
// triggers, one index row for each message at rowid = id, and the search
// results a legacy database had before its upgrade.
func TestMessagesFTS_InitSchema(t *testing.T) {
	t.Parallel()
	for _, tc := range ftsDatabaseKinds {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			store, fx, _ := openFTSKind(t, tc.legacy)

			assertFTSTriggersKeyed(t, store.db)
			assertFTSKeyed(t, store.db)
			for term, ids := range fx.want {
				assert.Equal(t, ids, ftsSearchIDs(t, store.db, term),
					"the index must return the same ids for %q as before the upgrade", term)
			}

			// The store's own search joins the index on message_id.
			msgs, err := store.SearchMessages(context.Background(), "", "quartz", 10)
			require.NoError(t, err, "SearchMessages must run")
			assert.Len(t, msgs, len(fx.want["quartz"]), "SearchMessages must find every message that holds the term")
			scoped, err := store.SearchMessages(context.Background(), fx.sessionB, "quartz", 10)
			require.NoError(t, err, "session-scoped SearchMessages must run")
			require.Len(t, scoped, 1, "the session filter of the index must still work")
			assert.Equal(t, "quartz harbor delta", scoped[0].Content, "the scoped search must return the session's message")
		})
	}
}

// TestMessagesFTS_TriggerEffects checks what each kind of write does to the
// index row of a message.
func TestMessagesFTS_TriggerEffects(t *testing.T) {
	t.Parallel()
	const sentinel = "zzsentinel"
	ctx := context.Background()

	// markRow changes the index row of a message out of band. A trigger that
	// rewrites the row from messages removes the mark.
	markRow := func(t *testing.T, store *SessionStore, id int64) {
		t.Helper()
		_, err := store.db.ExecContext(ctx, "UPDATE messages_fts5 SET content = ? WHERE rowid = ?", sentinel, id)
		require.NoError(t, err, "the index row must take the mark")
		require.Equal(t, []int64{id}, ftsSearchIDs(t, store.db, sentinel), "the mark must be searchable")
	}

	tests := []struct {
		name string
		run  func(t *testing.T, store *SessionStore, fx ftsFixture)
	}{
		{
			name: "fold flag leaves the index row untouched",
			run: func(t *testing.T, store *SessionStore, fx ftsFixture) {
				markRow(t, store, fx.userID)
				require.NoError(t, store.FoldMessages(ctx, fx.sessionA, []int64{fx.userID}, 1, "summary"))
				require.Equal(t, 1, ftsCount(t, store.db, "SELECT folded FROM messages WHERE id = ?", fx.userID),
					"the fold must set the flag")
				assert.Equal(t, []int64{fx.userID}, ftsSearchIDs(t, store.db, sentinel),
					"an update of folded must not rewrite the index row")
			},
		},
		{
			name: "task id leaves the index row untouched",
			run: func(t *testing.T, store *SessionStore, fx ftsFixture) {
				markRow(t, store, fx.userID)
				n, err := store.AttributeTurnMessages(ctx, fx.sessionA, "task-1", 1)
				require.NoError(t, err)
				require.Positive(t, n, "the attribution must update rows")
				assert.Equal(t, []int64{fx.userID}, ftsSearchIDs(t, store.db, sentinel),
					"an update of task_id must not rewrite the index row")
			},
		},
		{
			name: "content replaces the index row",
			run: func(t *testing.T, store *SessionStore, fx ftsFixture) {
				require.NoError(t, store.RewriteToolResults(ctx, fx.sessionA, []int64{fx.toolID}, "zircon replacement"))
				assert.Empty(t, ftsSearchIDs(t, store.db, "obsidian"), "the old words must not be found")
				assert.Equal(t, []int64{fx.toolID}, ftsSearchIDs(t, store.db, "zircon"), "the new words must be found")
			},
		},
		{
			name: "delete of a message removes the index row",
			run: func(t *testing.T, store *SessionStore, fx ftsFixture) {
				_, err := store.db.ExecContext(ctx, "DELETE FROM messages WHERE id = ?", fx.assistantID)
				require.NoError(t, err)
				assert.Equal(t, []int64{fx.userID}, ftsSearchIDs(t, store.db, "ledger"),
					"the deleted message must not be found")
				assert.Zero(t, ftsCount(t, store.db, "SELECT COUNT(*) FROM messages_fts5 WHERE rowid = ?", fx.assistantID),
					"the index row of the deleted message must be gone")
			},
		},
		{
			name: "delete of a session removes the index rows of its messages",
			run: func(t *testing.T, store *SessionStore, fx ftsFixture) {
				require.NoError(t, store.DeleteSession(ctx, fx.sessionA))
				assert.Equal(t, []int64{fx.otherID}, ftsSearchIDs(t, store.db, "quartz"),
					"only the other session's message must be found")
				assert.Equal(t, 1, ftsCount(t, store.db, "SELECT COUNT(*) FROM messages_fts5"),
					"the cascade must remove the index rows of the deleted session")
			},
		},
		{
			name: "a message saved after the others is indexed at its id",
			run: func(t *testing.T, store *SessionStore, fx ftsFixture) {
				// Remove the newest message first. The next message id is
				// then one more than the rowid FTS5 would pick by itself, so
				// only a trigger that sets the rowid puts the row at its id.
				_, err := store.db.ExecContext(ctx, "DELETE FROM messages WHERE id = ?", fx.otherID)
				require.NoError(t, err)
				msg := &Message{Role: "assistant", Content: "feldspar epsilon", Timestamp: time.Now()}
				require.NoError(t, store.SaveMessage(ctx, fx.sessionB, msg, false))
				var id int64
				_, err = fmt.Sscanf(msg.ID, "%d", &id)
				require.NoError(t, err)
				require.Greater(t, id, fx.otherID, "the new message must not reuse the deleted id")
				assert.Equal(t, []int64{id}, ftsSearchIDs(t, store.db, "feldspar"), "the new message must be found")
				assert.Equal(t, 1, ftsCount(t, store.db, "SELECT COUNT(*) FROM messages_fts5 WHERE rowid = ?", id),
					"the index row of the new message must sit at rowid = id")
			},
		},
	}

	for _, kind := range ftsDatabaseKinds {
		for _, tc := range tests {
			t.Run(kind.name+"/"+tc.name, func(t *testing.T) {
				t.Parallel()
				store, fx, _ := openFTSKind(t, kind.legacy)
				tc.run(t, store, fx)
				assertFTSKeyed(t, store.db)
			})
		}
	}
}

// ftsDeletePlan returns the query plan of the DELETE statement inside a
// trigger, with OLD.id or NEW.id as a bound parameter.
func ftsDeletePlan(t *testing.T, db *sql.DB, statement string) []string {
	t.Helper()
	rows, err := db.QueryContext(context.Background(),
		"EXPLAIN QUERY PLAN "+strings.NewReplacer("OLD.id", "?", "NEW.id", "?").Replace(statement), 1)
	require.NoError(t, err, "plan of %q", statement)
	defer func() { _ = rows.Close() }()
	var plan []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		require.NoError(t, rows.Scan(&id, &parent, &unused, &detail))
		plan = append(plan, detail)
	}
	require.NoError(t, rows.Err())
	return plan
}

// TestMessagesFTS_TriggerDeletePlan checks that the DELETE inside each of the
// three triggers finds the index row by rowid. FTS5 reports each
// constraint it uses after "INDEX n:", and "=" is equality on the rowid. With
// no constraint (the old WHERE message_id = OLD.id) it reads every row.
func TestMessagesFTS_TriggerDeletePlan(t *testing.T) {
	t.Parallel()
	deleteStmt := regexp.MustCompile(`DELETE FROM messages_fts5 WHERE [^;]+`)
	rowidLookup := regexp.MustCompile(`messages_fts5 VIRTUAL TABLE INDEX \d+:=$`)

	for _, kind := range ftsDatabaseKinds {
		for _, trigger := range []string{"messages_fts5_insert", "messages_fts5_update", "messages_fts5_delete"} {
			t.Run(kind.name+"/"+trigger, func(t *testing.T) {
				t.Parallel()
				store, _, _ := openFTSKind(t, kind.legacy)

				stmt := deleteStmt.FindString(ftsTriggerSQL(t, store.db, trigger))
				require.NotEmpty(t, stmt, "trigger %s must hold a DELETE on the index", trigger)
				plan := ftsDeletePlan(t, store.db, stmt)
				require.Len(t, plan, 1, "the DELETE must have a one-step plan")
				assert.Regexp(t, rowidLookup, plan[0], "the trigger's DELETE must look the row up by rowid")

				// The same assertion must fail for the statement the old
				// triggers ran, or it proves nothing.
				old := ftsDeletePlan(t, store.db, "DELETE FROM messages_fts5 WHERE message_id = OLD.id")
				require.Len(t, old, 1)
				assert.NotRegexp(t, rowidLookup, old[0], "a DELETE by message_id must read as a full scan")
			})
		}
	}
}

// TestMessagesFTS_SecondOpenDoesNotRebuild checks that the rebuild runs once
// for a database. One index row is removed out of band after the first open:
// a rebuild at the second open would write it back.
func TestMessagesFTS_SecondOpenDoesNotRebuild(t *testing.T) {
	t.Parallel()
	for _, tc := range ftsDatabaseKinds {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			store, fx, path := openFTSKind(t, tc.legacy)
			assertFTSKeyed(t, store.db)

			_, err := store.db.ExecContext(ctx, "DELETE FROM messages_fts5 WHERE rowid = ?", fx.toolID)
			require.NoError(t, err)
			require.Empty(t, ftsSearchIDs(t, store.db, "obsidian"), "the index row must be gone before the second open")
			require.NoError(t, store.Close())

			again := openFTSStore(t, path)
			assert.Empty(t, ftsSearchIDs(t, again.db, "obsidian"),
				"the second open must not rebuild the index")
			assertFTSTriggersKeyed(t, again.db)

			upgrade, err := again.ensureMessagesFTS(ctx)
			require.NoError(t, err)
			assert.False(t, upgrade.Rebuilt || upgrade.TriggersReplaced,
				"ensureMessagesFTS must do nothing on a database with the current triggers")
		})
	}
}

// ftsIndexRow is one row of the index: where it sits and whose it is.
type ftsIndexRow struct{ rowid, messageID int64 }

// ftsIndexRows returns every index row, in rowid order.
func ftsIndexRows(t *testing.T, db *sql.DB) []ftsIndexRow {
	t.Helper()
	rows, err := db.QueryContext(context.Background(), "SELECT rowid, message_id FROM messages_fts5 ORDER BY rowid")
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	var out []ftsIndexRow
	for rows.Next() {
		var r ftsIndexRow
		require.NoError(t, rows.Scan(&r.rowid, &r.messageID))
		out = append(out, r)
	}
	require.NoError(t, rows.Err())
	return out
}

// ftsTriggerTexts returns the stored text of the sync triggers that exist,
// by name, with whitespace collapsed.
func ftsTriggerTexts(t *testing.T, db *sql.DB) map[string]string {
	t.Helper()
	out, err := readMessagesFTSTriggers(context.Background(), db)
	require.NoError(t, err)
	return out
}

// ftsLimitPages stops the database from growing on the pooled connection of
// db, which must have one connection (the limit is a per-connection setting).
// A failed upgrade may discard that connection, so set the limit again before
// each attempt.
func ftsLimitPages(t *testing.T, db *sql.DB) {
	t.Helper()
	pages := ftsCount(t, db, "PRAGMA page_count")
	ftsCount(t, db, fmt.Sprintf("PRAGMA max_page_count = %d", pages))
}

// ftsUnlimitPages removes the limit of ftsLimitPages.
func ftsUnlimitPages(t *testing.T, db *sql.DB) {
	t.Helper()
	ftsCount(t, db, "PRAGMA max_page_count = 1073741823")
}

// buildUnfittableLegacyFTS opens a store at path and puts it in a state where
// the upgrade must fail once ftsLimitPages is set: the old triggers, an old
// index that holds only the five seeded messages, and 300 more messages that
// the rebuild must index. The rebuild then needs far more pages than dropping
// the old index frees. The store has one pooled connection.
func buildUnfittableLegacyFTS(t *testing.T, path string) (*SessionStore, ftsFixture) {
	t.Helper()
	ctx := context.Background()
	store := openFTSStore(t, path)
	// One connection, so the page limit (a per-connection setting) applies
	// to the connection the upgrade uses.
	store.db.SetMaxOpenConns(1)

	_, err := store.db.ExecContext(ctx, legacyMessagesFTSSchema)
	require.NoError(t, err)
	fx := seedFTSMessages(t, store)

	_, err = store.db.ExecContext(ctx, "DROP TRIGGER messages_fts5_insert")
	require.NoError(t, err)
	var words strings.Builder
	for i := 0; i < 400; i++ {
		fmt.Fprintf(&words, "w%dx%d ", i, i*7919)
	}
	for i := 0; i < 300; i++ {
		_, err = store.db.ExecContext(ctx,
			"INSERT INTO messages (session_id, role, content, timestamp) VALUES (?, 'assistant', ?, ?)",
			fx.sessionB, fmt.Sprintf("bulk%d %s", i, words.String()), 1700000000+i)
		require.NoError(t, err)
	}
	_, err = store.db.ExecContext(ctx, legacyMessagesFTSTriggers)
	require.NoError(t, err, "the legacy insert trigger must come back")
	return store, fx
}

// TestMessagesFTS_FailedUpgradeKeepsOldIndex makes the rebuild fail in the
// middle of its transaction (the database may not grow, and the new index
// does not fit) and checks that the old triggers and index rows are still
// there, and what initSchema's wrapper then decides.
func TestMessagesFTS_FailedUpgradeKeepsOldIndex(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store, fx := buildUnfittableLegacyFTS(t, filepath.Join(t.TempDir(), "fts.db"))
	indexRows := func() []ftsIndexRow { return ftsIndexRows(t, store.db) }
	triggers := func() map[string]string { return ftsTriggerTexts(t, store.db) }
	limitPages := func() { ftsLimitPages(t, store.db) }
	unlimitPages := func() { ftsUnlimitPages(t, store.db) }

	rowsBefore, triggersBefore := indexRows(), triggers()
	require.Len(t, triggersBefore, 3, "the fixture must have the three old triggers")
	require.Len(t, rowsBefore, 5, "the old index must hold only the seeded messages")

	// 1. The rebuild fails and rolls back.
	limitPages()
	_, err := store.ensureMessagesFTS(ctx)
	require.Error(t, err, "the rebuild must fail when the database cannot grow")
	unlimitPages()
	assert.Equal(t, triggersBefore, triggers(), "the old triggers must stay after a failed upgrade")
	assert.Equal(t, rowsBefore, indexRows(), "the old index rows must stay after a failed upgrade")
	for term, ids := range fx.want {
		assert.Equal(t, ids, ftsSearchIDs(t, store.db, term), "search for %q must still work after a failed upgrade", term)
	}
	current, err := messagesFTSCurrent(ctx, store.db)
	require.NoError(t, err)
	assert.False(t, current, "a failed upgrade must not be recorded as done")

	// 2. With the old triggers in place the store still opens.
	limitPages()
	assert.NoError(t, store.installMessagesFTS(ctx, nil),
		"a failed upgrade of a database that still has its triggers must not stop the store")
	unlimitPages()
	assert.Equal(t, triggersBefore, triggers(), "the old triggers must stay")

	// 3. Without a complete set of triggers nothing maintains the index.
	_, err = store.db.ExecContext(ctx, "DROP TRIGGER messages_fts5_delete")
	require.NoError(t, err)
	limitPages()
	err = store.installMessagesFTS(ctx, nil)
	unlimitPages()
	require.ErrorIs(t, err, errMessagesFTSUnmaintained,
		"a failed upgrade that leaves no complete set of triggers must stop the store")

	// 4. The next attempt, with room to grow, completes the upgrade.
	require.NoError(t, store.installMessagesFTS(ctx, nil))
	assertFTSTriggersKeyed(t, store.db)
	assertFTSKeyed(t, store.db)
	assert.Equal(t, 305, ftsCount(t, store.db, "SELECT COUNT(*) FROM messages_fts5"),
		"the rebuild must index the messages the old index did not hold")
}

// TestMessagesFTS_BackfillKeysByMessageID checks the fill of an empty index
// on a keyed database: it must leave the index as the triggers and the
// rebuild leave it, one row for each message at rowid = id.
func TestMessagesFTS_BackfillKeysByMessageID(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "fts.db")
	store := openFTSStore(t, path)
	fx := seedFTSMessages(t, store)

	// A gap in the ids, so rowids that FTS5 picks cannot match them by luck.
	_, err := store.db.ExecContext(ctx, "DELETE FROM messages WHERE id = ?", fx.userID)
	require.NoError(t, err)
	_, err = store.db.ExecContext(ctx, "DELETE FROM messages_fts5")
	require.NoError(t, err)
	require.Zero(t, ftsCount(t, store.db, "SELECT COUNT(*) FROM messages_fts5"), "the index must be empty")
	require.NoError(t, store.Close())

	again := openFTSStore(t, path)
	assert.Equal(t, []int64{fx.assistantID, fx.otherID}, ftsSearchIDs(t, again.db, "quartz"),
		"the backfill must index the messages that are left")
	// The backfill writes what the sync triggers write and what the rebuild
	// writes: one row for each message, the one with no content included.
	assert.Equal(t, 1, ftsCount(t, again.db, "SELECT COUNT(*) FROM messages_fts5 WHERE rowid = ?", fx.callID),
		"the backfill must write a row for the message with no content")
	assertFTSKeyed(t, again.db)

	// The sync triggers then work on those rows.
	_, err = again.db.ExecContext(ctx, "UPDATE messages SET content = 'zircon late' WHERE id = ?", fx.callID)
	require.NoError(t, err)
	assert.Equal(t, []int64{fx.callID}, ftsSearchIDs(t, again.db, "zircon"), "the updated message must be found")
	assertFTSKeyed(t, again.db)
}

// TestMessagesFTS_ConcurrentOpen opens one legacy database from several
// stores at once. Each open sees the old triggers; the write lock decides
// which one rebuilds, and the others must find the work done.
func TestMessagesFTS_ConcurrentOpen(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "fts.db")
	fx := buildLegacyFTSDB(t, path)

	const openers = 4
	stores := make([]*SessionStore, openers)
	errs := make([]error, openers)
	var wg sync.WaitGroup
	for i := 0; i < openers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			stores[i], errs[i] = NewSessionStore(path, observability.NewNoOpTracer())
		}(i)
	}
	wg.Wait()
	for i := range stores {
		require.NoError(t, errs[i], "open %d must succeed", i)
		store := stores[i]
		t.Cleanup(func() { _ = store.Close() })
	}

	assertFTSTriggersKeyed(t, stores[0].db)
	assertFTSKeyed(t, stores[0].db)
	for term, ids := range fx.want {
		assert.Equal(t, ids, ftsSearchIDs(t, stores[0].db, term), "search for %q after the concurrent upgrade", term)
	}
}

// TestMessagesFTS_ConcurrentUpgradeRebuildsOnce runs the upgrade of one
// legacy database from several connection pools at the same moment. Each one
// sees the old triggers before it has the write lock. Exactly one must
// rebuild; the others must see, under the lock, that the work is done.
func TestMessagesFTS_ConcurrentUpgradeRebuildsOnce(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "fts.db")
	fx := buildLegacyFTSDB(t, path)

	const upgraders = 4
	stores := make([]*SessionStore, upgraders)
	for i := range stores {
		db, err := OpenDB(DBConfig{Path: path})
		require.NoError(t, err, "pool %d must open", i)
		t.Cleanup(func() { _ = db.Close() })
		stores[i] = &SessionStore{db: db, tracer: observability.NewNoOpTracer()}
	}

	results := make([]messagesFTSUpgrade, upgraders)
	errs := make([]error, upgraders)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range stores {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			results[i], errs[i] = stores[i].ensureMessagesFTS(ctx)
		}(i)
	}
	close(start)
	wg.Wait()

	rebuilds := 0
	for i := range results {
		require.NoError(t, errs[i], "upgrade %d must succeed", i)
		assert.False(t, results[i].TriggersReplaced,
			"upgrade %d: one that finds the work done under the lock must change nothing", i)
		if results[i].Rebuilt {
			rebuilds++
			assert.Equal(t, int64(5), results[i].Rows, "the rebuild must write one row for each message")
		}
	}
	assert.Equal(t, 1, rebuilds, "exactly one of the concurrent upgrades must rebuild the index")
	assertFTSTriggersKeyed(t, stores[0].db)
	assertFTSKeyed(t, stores[0].db)
	for term, ids := range fx.want {
		assert.Equal(t, ids, ftsSearchIDs(t, stores[0].db, term), "search for %q after the concurrent upgrade", term)
	}
}

// TestMessagesFTS_EncryptedDatabase runs the upgrade on a SQLCipher database.
// The upgrade takes its own connection from the store's pool, and that
// connection must carry the key.
func TestMessagesFTS_EncryptedDatabase(t *testing.T) {
	t.Parallel()
	if !sqlitedriver.EncryptionSupported {
		t.Skip("SQLCipher requires CGO")
	}
	cfg := DBConfig{
		Path:            filepath.Join(t.TempDir(), "fts_encrypted.db"),
		EncryptDatabase: true,
		EncryptionKey:   "fts-upgrade-test-key",
	}
	fx := buildLegacyFTSDBWithConfig(t, cfg)

	store := openFTSStoreWithConfig(t, cfg)
	assertFTSTriggersKeyed(t, store.db)
	assertFTSKeyed(t, store.db)
	for term, ids := range fx.want {
		assert.Equal(t, ids, ftsSearchIDs(t, store.db, term),
			"the encrypted index must return the same ids for %q as before the upgrade", term)
	}

	_, err := OpenDB(DBConfig{Path: cfg.Path})
	require.Error(t, err, "the fixture must be encrypted: it must not open without the key")
}

// TestMessagesFTS_StaleIndexRowDoesNotFailSave puts an index row at the id
// the next message gets and saves a message. The state before it is the one
// an earlier build leaves when it fills an emptied index: keyed triggers and
// index rows without rowid = id. The save must succeed and leave exactly one
// index row at that rowid, with the new content.
//
// The second case installs the first keyed triggers, which have no guard:
// there the same save must fail with a constraint error, or the first case
// proves nothing.
func TestMessagesFTS_StaleIndexRowDoesNotFailSave(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	tests := []struct {
		name          string
		firstKeyed    bool
		wantSaveError string
	}{
		{name: "current triggers remove the stale row"},
		{name: "first keyed triggers fail the save", firstKeyed: true, wantSaveError: "constraint"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			store, fx, _ := openFTSKind(t, false)
			if tc.firstKeyed {
				_, err := store.db.ExecContext(ctx, firstKeyedMessagesFTSTriggers)
				require.NoError(t, err, "the first keyed triggers must install")
			}

			// The index emptied, then filled the way builds before the keyed
			// index filled it: FTS5 picks the rowids.
			_, err := store.db.ExecContext(ctx, "DELETE FROM messages_fts5")
			require.NoError(t, err)
			_, err = store.db.ExecContext(ctx, `
				INSERT INTO messages_fts5(message_id, session_id, role, content, timestamp)
				SELECT id, session_id, role, content, timestamp
				FROM messages
				WHERE content IS NOT NULL AND content != ''`)
			require.NoError(t, err)
			require.Positive(t, ftsCount(t, store.db, "SELECT COUNT(*) FROM messages_fts5 WHERE rowid != message_id"),
				"the fill must leave index rows whose rowid is not the message id")

			// That fill cannot reach the next message id by itself: it writes
			// rowids 1..n for n messages, and AUTOINCREMENT gives the next
			// message an id above every earlier one. The stale row at that id
			// is written here, out of band.
			nextID := int64(ftsCount(t, store.db, "SELECT seq FROM sqlite_sequence WHERE name = 'messages'")) + 1
			require.Zero(t, ftsCount(t, store.db, "SELECT COUNT(*) FROM messages_fts5 WHERE rowid = ?", nextID),
				"the fill alone must not put a row at the next message id")
			_, err = store.db.ExecContext(ctx, `
				INSERT INTO messages_fts5(rowid, message_id, session_id, role, content, timestamp)
				VALUES (?, 999999, 'gone-session', 'user', 'ghostword stale', 0)`, nextID)
			require.NoError(t, err)
			require.Equal(t, []int64{999999}, ftsSearchIDs(t, store.db, "ghostword"), "the stale row must be searchable")

			msg := &Message{Role: "assistant", Content: "feldspar epsilon", Timestamp: time.Now()}
			err = store.SaveMessage(ctx, fx.sessionB, msg, false)
			if tc.wantSaveError != "" {
				require.Error(t, err, "without the guard the stale row must fail the save")
				assert.Contains(t, err.Error(), tc.wantSaveError, "the failure must be the constraint error of the index")
				assert.Zero(t, ftsCount(t, store.db, "SELECT COUNT(*) FROM messages WHERE id = ?", nextID),
					"the message must not be saved when its index row cannot be written")
				return
			}
			require.NoError(t, err, "a stale index row must not fail the save of a message")
			assert.Equal(t, fmt.Sprintf("%d", nextID), msg.ID, "the message must get the id the stale row sat at")

			assert.Equal(t, 1, ftsCount(t, store.db, "SELECT COUNT(*) FROM messages_fts5 WHERE rowid = ?", nextID),
				"there must be exactly one index row at the rowid of the message")
			var content string
			var messageID int64
			require.NoError(t, store.db.QueryRowContext(ctx,
				"SELECT content, message_id FROM messages_fts5 WHERE rowid = ?", nextID).Scan(&content, &messageID))
			assert.Equal(t, "feldspar epsilon", content, "the index row must hold the content of the new message")
			assert.Equal(t, nextID, messageID, "the index row must belong to the new message")
			assert.Empty(t, ftsSearchIDs(t, store.db, "ghostword"), "the stale row must be gone")
			assert.Equal(t, []int64{nextID}, ftsSearchIDs(t, store.db, "feldspar"), "the new message must be found")
		})
	}
}

// TestMessagesFTS_FirstKeyedTriggersAreReplacedWithoutRebuild upgrades a
// database that has an earlier form of the keyed triggers. Its index rows are
// keyed already, so only the triggers may change. One index row is removed
// out of band first: a rebuild would write it back.
func TestMessagesFTS_FirstKeyedTriggersAreReplacedWithoutRebuild(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store, fx, path := openFTSKind(t, false)

	toFirstKeyed := func(db *sql.DB) {
		_, err := db.ExecContext(ctx, firstKeyedMessagesFTSTriggers)
		require.NoError(t, err, "the first keyed triggers must install")
		current, err := messagesFTSCurrent(ctx, db)
		require.NoError(t, err)
		require.False(t, current, "the first keyed triggers must not count as the current ones")
	}
	toFirstKeyed(store.db)
	_, err := store.db.ExecContext(ctx, "DELETE FROM messages_fts5 WHERE rowid = ?", fx.toolID)
	require.NoError(t, err)

	upgrade, err := store.ensureMessagesFTS(ctx)
	require.NoError(t, err)
	assert.True(t, upgrade.TriggersReplaced, "the triggers must be replaced")
	assert.False(t, upgrade.Rebuilt, "an index that is keyed already must not be rebuilt")
	assert.Zero(t, upgrade.Rows, "no index row may be written")
	assertFTSTriggersKeyed(t, store.db)
	assert.Empty(t, ftsSearchIDs(t, store.db, "obsidian"), "the index must not be rebuilt")

	upgrade, err = store.ensureMessagesFTS(ctx)
	require.NoError(t, err)
	assert.False(t, upgrade.TriggersReplaced || upgrade.Rebuilt, "a second run must do nothing")

	// The same through an open of the database.
	toFirstKeyed(store.db)
	require.NoError(t, store.Close())
	again := openFTSStore(t, path)
	assertFTSTriggersKeyed(t, again.db)
	assert.Empty(t, ftsSearchIDs(t, again.db, "obsidian"), "an open must not rebuild an index that is keyed already")
	assert.Equal(t, fx.want["quartz"], ftsSearchIDs(t, again.db, "quartz"), "the other index rows must be as they were")
}

// TestMessagesFTS_FailedUpgradeThenMigrate runs the open of the session store
// and then the SQLite migrator on a database whose index upgrade fails, which
// is the order of looms serve with auto_migrate. The store must open with a
// warning, Migrate must succeed, and the old triggers and index must be as
// they were, with search still working. The next open, with the fault gone,
// must upgrade the index.
//
// The fault is the one of TestMessagesFTS_FailedUpgradeKeepsOldIndex: the
// store's connection may not grow the database. The migrator has its own
// connection, as it has in the backend, without the fault: a migration that
// rebuilt the index would succeed there and change the index, and one that
// failed would fail Migrate. Both are caught.
func TestMessagesFTS_FailedUpgradeThenMigrate(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "fts.db")
	store, fx := buildUnfittableLegacyFTS(t, path)
	rowsBefore, triggersBefore := ftsIndexRows(t, store.db), ftsTriggerTexts(t, store.db)
	require.Len(t, triggersBefore, 3, "the fixture must have the three old triggers")

	migratorDB, err := sql.Open("sqlite3", sqlitedriver.DSN(path, sqlitedriver.Options{
		BusyTimeoutMS: 5000,
		WAL:           true,
		ForeignKeys:   true,
	}))
	require.NoError(t, err)
	t.Cleanup(func() { _ = migratorDB.Close() })
	migrator, err := sqlite.NewMigrator(migratorDB, observability.NewNoOpTracer())
	require.NoError(t, err)

	// 1. The open. initSchema is what NewSessionStoreWithConfig runs.
	ftsLimitPages(t, store.db)
	require.NoError(t, store.initSchema(), "a failed index upgrade must not stop the open of the store")
	ftsUnlimitPages(t, store.db)
	current, err := messagesFTSCurrent(ctx, store.db)
	require.NoError(t, err)
	require.False(t, current, "the fault must have made the upgrade fail")

	// 2. Migrate, right after the open.
	require.NoError(t, migrator.MigrateUp(ctx), "Migrate must succeed after a failed index upgrade")
	pending, err := migrator.PendingMigrations(ctx)
	require.NoError(t, err)
	assert.Empty(t, pending, "no migration may be pending")

	// 3. Nothing changed, and search and saves work on the old index.
	assert.Equal(t, triggersBefore, ftsTriggerTexts(t, store.db), "the old triggers must stay")
	assert.Equal(t, rowsBefore, ftsIndexRows(t, store.db), "the old index rows must stay")
	for term, ids := range fx.want {
		assert.Equal(t, ids, ftsSearchIDs(t, store.db, term), "search for %q must still work", term)
	}
	found, err := store.SearchMessages(ctx, fx.sessionB, "harbor", 5)
	require.NoError(t, err, "SearchMessages must work on the old index")
	require.Len(t, found, 1, "SearchMessages must find the message")
	msg := &Message{Role: "assistant", Content: "feldspar epsilon", Timestamp: time.Now()}
	require.NoError(t, store.SaveMessage(ctx, fx.sessionA, msg, false), "a message must save under the old triggers")
	assert.Len(t, ftsSearchIDs(t, store.db, "feldspar"), 1, "the old triggers must index the new message")
	require.NoError(t, store.Close())

	// 4. The next open, with the fault gone, upgrades the index.
	again := openFTSStore(t, path)
	assertFTSTriggersKeyed(t, again.db)
	assertFTSKeyed(t, again.db)
	for term, ids := range fx.want {
		assert.Equal(t, ids, ftsSearchIDs(t, again.db, term), "search for %q after the upgrade", term)
	}
	assert.Len(t, ftsSearchIDs(t, again.db, "feldspar"), 1, "the message saved before the upgrade must be found")
	require.NoError(t, migrator.MigrateUp(ctx), "Migrate must succeed after the upgrade")
	assertFTSTriggersKeyed(t, again.db)
}

// ftsScores returns the BM25 score of each index row that matches term, in
// rowid order.
func ftsScores(t *testing.T, db *sql.DB, term string) []float64 {
	t.Helper()
	rows, err := db.QueryContext(context.Background(),
		"SELECT bm25(messages_fts5) FROM messages_fts5 WHERE content MATCH ? ORDER BY rowid", term)
	require.NoError(t, err, "scores for %q", term)
	defer func() { _ = rows.Close() }()
	scores := []float64{}
	for rows.Next() {
		var score float64
		require.NoError(t, rows.Scan(&score))
		scores = append(scores, score)
	}
	require.NoError(t, rows.Err())
	return scores
}

// TestMessagesFTS_RebuildReordersEquallyScoredHits pins the sentence in
// CHANGELOG.md and docs/architecture/memory-systems.md about search order:
// the rebuild keeps the set of hits, and it can change the order of hits
// with equal scores, in any database in which a message was updated on the
// old triggers. No backfill and no stale index row is needed for that.
//
// Two messages have the same BM25 score for the term (the same number of
// tokens, the term once in each). On the old triggers the first one is
// updated the way a fold or a task attribution updates it (the statements of
// MarkMessagesFolded and of the task attribution in session_timeline.go),
// which moves its index row to a new rowid, behind the row of the second
// message. FTS5 returns equal scores in rowid order, so the search returns
// the second message first, and a search with LIMIT 1 returns only the
// second. After the rebuild rowid = id, the first message is first again,
// and LIMIT 1 returns the first.
//
// The case with no update is the control: there the order is the same before
// and after the rebuild, so the update is what changes it.
func TestMessagesFTS_RebuildReordersEquallyScoredHits(t *testing.T) {
	t.Parallel()
	const (
		alpha = "quartz ledger alpha"
		beta  = "quartz ledger beta"
	)
	cases := []struct {
		name string
		// update runs on the old triggers with the id of the first message.
		update     string
		wantBefore []string
		wantAfter  []string
	}{
		{
			name:       "no message updated on the old triggers",
			wantBefore: []string{alpha, beta},
			wantAfter:  []string{alpha, beta},
		},
		{
			name:       "fold on the old triggers",
			update:     "UPDATE messages SET folded = 1 WHERE id = ?",
			wantBefore: []string{beta, alpha},
			wantAfter:  []string{alpha, beta},
		},
		{
			name:       "task attribution on the old triggers",
			update:     "UPDATE messages SET task_id = 'task-1' WHERE id = ?",
			wantBefore: []string{beta, alpha},
			wantAfter:  []string{alpha, beta},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			const sessionID = "fts-tie-session"
			path := filepath.Join(t.TempDir(), "fts.db")

			search := func(store *SessionStore, limit int) []string {
				t.Helper()
				msgs, err := store.SearchMessages(ctx, sessionID, "ledger", limit)
				require.NoError(t, err, "SearchMessages must run")
				out := make([]string, 0, len(msgs))
				for _, m := range msgs {
					out = append(out, m.Content)
				}
				return out
			}

			// A database as an earlier build left it: the old triggers, and
			// every index row written through them. No backfill ran and no
			// index row is stale.
			legacy, err := NewSessionStoreWithConfig(DBConfig{Path: path}, observability.NewNoOpTracer())
			require.NoError(t, err, "the session store must open")
			t.Cleanup(func() { _ = legacy.Close() })
			_, err = legacy.db.ExecContext(ctx, legacyMessagesFTSSchema)
			require.NoError(t, err, "the legacy index and triggers must install")
			require.NoError(t, legacy.SaveSession(ctx, &Session{
				ID:        sessionID,
				Context:   map[string]interface{}{},
				CreatedAt: time.Now(),
				UpdatedAt: time.Now(),
			}), "the session must save")
			first := &Message{Role: "user", Content: alpha, Timestamp: time.Now()}
			require.NoError(t, legacy.SaveMessage(ctx, sessionID, first, true), "the first message must save")
			second := &Message{Role: "assistant", Content: beta, Timestamp: time.Now()}
			require.NoError(t, legacy.SaveMessage(ctx, sessionID, second, false), "the second message must save")
			if tc.update != "" {
				_, err = legacy.db.ExecContext(ctx, tc.update, first.ID)
				require.NoError(t, err, "the update on the old triggers must run")
			}
			require.Equal(t, 2, ftsCount(t, legacy.db, "SELECT COUNT(*) FROM messages_fts5"),
				"the legacy index must hold one row for each message: no stale row")
			scores := ftsScores(t, legacy.db, "ledger")
			require.Len(t, scores, 2, "both messages must match the term")
			require.Equal(t, scores[0], scores[1], "the two messages must have the same score, or the test is not about ties")

			before := search(legacy, 2)
			beforeTop := search(legacy, 1)
			require.NoError(t, legacy.Close(), "the legacy database must close")

			// The open by the current code rebuilds the index.
			store := openFTSStore(t, path)
			assertFTSTriggersKeyed(t, store.db)
			assertFTSKeyed(t, store.db)
			scores = ftsScores(t, store.db, "ledger")
			require.Len(t, scores, 2, "both messages must match the term after the rebuild")
			require.Equal(t, scores[0], scores[1], "the two messages must have the same score after the rebuild")
			after := search(store, 2)
			afterTop := search(store, 1)

			assert.ElementsMatch(t, before, after, "the rebuild must not change which messages a search finds")
			assert.Equal(t, tc.wantBefore, before, "order of the equally scored hits on the old triggers")
			assert.Equal(t, tc.wantAfter, after, "order of the equally scored hits after the rebuild")
			assert.Equal(t, tc.wantBefore[:1], beforeTop, "the one hit a limited search returns on the old triggers")
			assert.Equal(t, tc.wantAfter[:1], afterTop, "the one hit a limited search returns after the rebuild")
		})
	}
}

// TestInspectMessagesFTS_AgreesWithTheUpgrade checks, for each shape of the
// message search index, that InspectMessagesFTS says what ensureMessagesFTS
// then does, and that the inspection changes nothing. The inspection runs on
// a read-only connection (OpenDBReadOnly), as `looms upgrade --dry-run` runs
// it, while the store has the database open.
func TestInspectMessagesFTS_AgreesWithTheUpgrade(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		// setup puts the open database in the shape under test. It runs
		// before the messages are saved.
		setup string
		// seed is false for a database with no messages.
		seed bool
		want MessagesFTSPlan
	}{
		{name: "current triggers", seed: true, want: MessagesFTSPlan{}},
		{name: "old triggers and messages", setup: legacyMessagesFTSSchema, seed: true,
			want: MessagesFTSPlan{Rebuild: true, Messages: 5}},
		{name: "old triggers and no message", setup: legacyMessagesFTSSchema,
			want: MessagesFTSPlan{Rebuild: true}},
		{name: "first keyed triggers", setup: firstKeyedMessagesFTSTriggers, seed: true,
			want: MessagesFTSPlan{ReplaceTriggers: true}},
		{name: "no triggers", seed: true,
			setup: "DROP TRIGGER messages_fts5_insert; DROP TRIGGER messages_fts5_update; DROP TRIGGER messages_fts5_delete;",
			want:  MessagesFTSPlan{Rebuild: true, Messages: 5}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			path := filepath.Join(t.TempDir(), "fts.db")
			store := openFTSStore(t, path)
			if tc.seed && tc.setup != legacyMessagesFTSSchema {
				// The index rows are written by keyed triggers.
				seedFTSMessages(t, store)
			}
			if tc.setup != "" {
				_, err := store.db.ExecContext(ctx, tc.setup)
				require.NoError(t, err, "the shape under test must install")
			}
			if tc.seed && tc.setup == legacyMessagesFTSSchema {
				// The index rows are written by the old triggers.
				seedFTSMessages(t, store)
			}
			triggersBefore, rowsBefore := ftsTriggerTexts(t, store.db), ftsIndexRows(t, store.db)
			fileBefore, err := os.ReadFile(path)
			require.NoError(t, err)

			ro, err := OpenDBReadOnly(DBConfig{Path: path})
			require.NoError(t, err, "the database must open read-only while the store has it open")
			plan, err := InspectMessagesFTS(ctx, ro)
			require.NoError(t, err, "the inspection must run on a read-only connection")
			_, writeErr := ro.ExecContext(ctx, "CREATE TABLE inspect_write_probe (id INTEGER)")
			require.Error(t, writeErr, "the inspecting connection must not be able to write")
			require.NoError(t, ro.Close())

			assert.Equal(t, tc.want, plan, "what the inspection says the next open will do")
			assert.Equal(t, triggersBefore, ftsTriggerTexts(t, store.db), "the inspection must not change the triggers")
			assert.Equal(t, rowsBefore, ftsIndexRows(t, store.db), "the inspection must not change the index rows")
			fileAfter, err := os.ReadFile(path)
			require.NoError(t, err)
			assert.Equal(t, fileBefore, fileAfter, "the inspection must leave the database file byte-identical")

			upgrade, err := store.ensureMessagesFTS(ctx)
			require.NoError(t, err, "the upgrade must run")
			assert.Equal(t, plan.Rebuild, upgrade.Rebuilt, "the inspection and the upgrade must agree on the rebuild")
			assert.Equal(t, plan.ReplaceTriggers, upgrade.TriggersReplaced,
				"the inspection and the upgrade must agree on a replacement of the triggers only")
			assert.Equal(t, plan.Messages, upgrade.Rows, "the inspection must count the rows the rebuild writes")

			after, err := InspectMessagesFTS(ctx, store.db)
			require.NoError(t, err)
			assert.Equal(t, MessagesFTSPlan{}, after, "nothing may be due after the upgrade")
		})
	}

	t.Run("database with no messages table", func(t *testing.T) {
		t.Parallel()
		path := filepath.Join(t.TempDir(), "bare.db")
		raw, err := sql.Open("sqlite3", sqlitedriver.DSN(path, sqlitedriver.Options{BusyTimeoutMS: 5000}))
		require.NoError(t, err)
		_, err = raw.Exec("CREATE TABLE other (id INTEGER PRIMARY KEY)")
		require.NoError(t, err)
		require.NoError(t, raw.Close())

		ro, err := OpenDBReadOnly(DBConfig{Path: path})
		require.NoError(t, err)
		t.Cleanup(func() { _ = ro.Close() })
		plan, err := InspectMessagesFTS(context.Background(), ro)
		require.NoError(t, err, "a database with no messages table must inspect without an error")
		assert.Equal(t, MessagesFTSPlan{Rebuild: true}, plan,
			"the store will install the index of such a database with no row to write")
	})

	t.Run("nil database", func(t *testing.T) {
		t.Parallel()
		_, err := InspectMessagesFTS(context.Background(), nil)
		require.Error(t, err, "a nil database must be an error, not a panic")
	})
}

// TestOpenDBReadOnly checks the read-only open of a plain and of an encrypted
// database: it reads, it refuses a write, it needs the key OpenDB needs, and
// it does not create a missing file.
func TestOpenDBReadOnly(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name      string
		encrypted bool
	}{
		{name: "plain database"},
		{name: "encrypted database", encrypted: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if tc.encrypted && !sqlitedriver.EncryptionSupported {
				t.Skip("SQLCipher requires CGO")
			}
			cfg := DBConfig{Path: filepath.Join(t.TempDir(), "ro.db")}
			if tc.encrypted {
				cfg.EncryptDatabase = true
				cfg.EncryptionKey = "read-only-open-test-key"
			}
			seed, err := OpenDB(cfg)
			require.NoError(t, err)
			_, err = seed.Exec("CREATE TABLE t (v TEXT); INSERT INTO t (v) VALUES ('kept')")
			require.NoError(t, err, "the seed must be written")
			require.NoError(t, seed.Close())
			before, err := os.ReadFile(cfg.Path)
			require.NoError(t, err)

			ro, err := OpenDBReadOnly(cfg)
			require.NoError(t, err, "the database must open read-only")
			var v string
			require.NoError(t, ro.QueryRow("SELECT v FROM t").Scan(&v), "the read-only connection must read")
			assert.Equal(t, "kept", v, "the read-only connection must read the seeded row")
			_, err = ro.Exec("INSERT INTO t (v) VALUES ('new')")
			require.Error(t, err, "the read-only connection must refuse a write")
			assert.Contains(t, err.Error(), "readonly", "the refusal must be SQLite's read-only error")
			require.NoError(t, ro.Close())

			after, err := os.ReadFile(cfg.Path)
			require.NoError(t, err)
			assert.Equal(t, before, after, "the read-only open must leave the database file byte-identical")

			if tc.encrypted {
				_, err = OpenDBReadOnly(DBConfig{Path: cfg.Path})
				require.Error(t, err, "an encrypted database must not open read-only without the key")
				_, err = OpenDBReadOnly(DBConfig{Path: cfg.Path, EncryptDatabase: true, EncryptionKey: "another-key"})
				require.Error(t, err, "an encrypted database must not open read-only with another key")
			}
		})
	}

	t.Run("missing file", func(t *testing.T) {
		t.Parallel()
		path := filepath.Join(t.TempDir(), "absent.db")
		_, err := OpenDBReadOnly(DBConfig{Path: path})
		require.Error(t, err, "a read-only open of a missing file must fail")
		_, statErr := os.Stat(path)
		assert.ErrorIs(t, statErr, os.ErrNotExist, "a read-only open must not create the file")
	})

	t.Run("path that names no file", func(t *testing.T) {
		t.Parallel()
		_, err := OpenDBReadOnly(DBConfig{Path: ":memory:"})
		require.Error(t, err, "an in-memory database has no file to open read-only")
	})
}
