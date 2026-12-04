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
	"database/sql/driver"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/teradata-labs/loom/pkg/observability"
)

// The message search index (messages_fts5) and the triggers that keep it in
// step with the messages table.
//
// Each index row is keyed by the id of its message: messages_fts5.rowid =
// messages.id. FTS5 finds a row by rowid with a primary-key lookup. It can
// find a row by message_id only by reading every index row, because
// message_id is an UNINDEXED column. The triggers therefore delete by rowid,
// so the cost of one changed message does not grow with the index. The
// message_id column is still written: the search queries join on it.
//
// The session store is the one owner of the shape of this index. Every
// statement that writes a messages row or reads messages_fts5 is a method of
// SessionStore, and the only way to get a SessionStore is
// NewSessionStoreWithConfig, which runs initSchema and so
// installMessagesFTS. There is no migration of the SQLite migrator for this
// change, on purpose: a second upgrade path cannot do nothing when this one
// failed (SQL cannot make trigger DDL conditional), and it stopped a server
// that this path had let start with a warning. Migration 000001 still
// creates the earlier triggers on a database the migrator makes first; the
// session store replaces them at its first open of that database
// (TestMessagesFTS_StoreAndMigratorOrders in pkg/storage/backend).

// messagesFTSTableDDL creates the index table. initSchema runs it for a new
// database, and ensureMessagesFTS runs it again after it drops the table.
const messagesFTSTableDDL = `CREATE VIRTUAL TABLE IF NOT EXISTS messages_fts5 USING fts5(
		message_id UNINDEXED,
		session_id UNINDEXED,
		role UNINDEXED,
		content,
		timestamp UNINDEXED,
		tokenize='porter unicode61'
	)`

// messagesFTSTrigger is one of the triggers that keep messages_fts5 in step
// with messages.
type messagesFTSTrigger struct {
	name string
	ddl  string
}

// messagesFTSTriggers are the definitions a database must have. The update
// trigger names the columns the index row holds, so an update of any other
// column (folded, task_id, cost_usd, ...) does not touch the index.
//
// The update trigger has no guard for a stale row at NEW.id, and must not
// get one "for symmetry" with the insert trigger: it deletes the row at
// OLD.id, and no statement in Loom changes the id of a message, so NEW.id is
// OLD.id and the row it writes replaces the one it deleted.
//
// The insert trigger first removes any index row at rowid = NEW.id. No row
// is there when the index is in step. If one is (an index row written out of
// band, without the triggers), the INSERT would fail with a constraint error
// and take the save of the message with it. A failed save is worse than one
// wrong search hit, so the stale row goes. It is a DELETE and not INSERT OR
// REPLACE: the conflict clause of the statement that fires a trigger
// replaces the one inside it, and the plan of the DELETE can be checked (a
// rowid lookup, the same as in the other two triggers).
var messagesFTSTriggers = []messagesFTSTrigger{
	{
		name: "messages_fts5_insert",
		ddl: `CREATE TRIGGER messages_fts5_insert AFTER INSERT ON messages
	BEGIN
		DELETE FROM messages_fts5 WHERE rowid = NEW.id;
		INSERT INTO messages_fts5(rowid, message_id, session_id, role, content, timestamp)
		VALUES (NEW.id, NEW.id, NEW.session_id, NEW.role, NEW.content, NEW.timestamp);
	END`,
	},
	{
		name: "messages_fts5_update",
		ddl: `CREATE TRIGGER messages_fts5_update AFTER UPDATE OF id, session_id, role, content, timestamp ON messages
	BEGIN
		DELETE FROM messages_fts5 WHERE rowid = OLD.id;
		INSERT INTO messages_fts5(rowid, message_id, session_id, role, content, timestamp)
		VALUES (NEW.id, NEW.id, NEW.session_id, NEW.role, NEW.content, NEW.timestamp);
	END`,
	},
	{
		name: "messages_fts5_delete",
		ddl: `CREATE TRIGGER messages_fts5_delete AFTER DELETE ON messages
	BEGIN
		DELETE FROM messages_fts5 WHERE rowid = OLD.id;
	END`,
	},
}

// messagesFTSFillSQL writes one index row for each message, keyed by the
// message id. It is the one statement that fills the index: the rebuild in
// ensureMessagesFTS and backfillFTS5 both run it. It has no filter on the
// content, because the sync triggers write a row for a message with no
// content also (an assistant message that only calls a tool): the index
// must hold the same rows whichever way it was filled.
const messagesFTSFillSQL = `
	INSERT INTO messages_fts5(rowid, message_id, session_id, role, content, timestamp)
	SELECT id, id, session_id, role, content, timestamp
	FROM messages
	ORDER BY id`

// messagesFTSUpgrade is what ensureMessagesFTS did.
type messagesFTSUpgrade struct {
	// Rebuilt is true when the triggers were replaced and the index was
	// filled again from messages.
	Rebuilt bool
	// TriggersReplaced is true when only the triggers were replaced: the
	// index rows were keyed already and were not touched.
	TriggersReplaced bool
	// Rows is the number of index rows the rebuild wrote.
	Rows int64
	// Elapsed is the time the upgrade took, lock wait included.
	Elapsed time.Duration
}

// sqlQueryer is the read both *sql.DB and *sql.Conn offer, so
// messagesFTSCurrent runs outside and inside the upgrade transaction.
type sqlQueryer interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// normalizeSQL collapses each run of whitespace to one space. SQLite stores
// the text of a trigger as it was written, so a definition must compare
// equal however it was indented.
func normalizeSQL(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

// readMessagesFTSTriggers returns the stored text of the three sync
// triggers, by name, with whitespace collapsed. A trigger that does not exist
// has no entry. It reads three rows of sqlite_master and no index row, so
// initSchema can call it on every open.
func readMessagesFTSTriggers(ctx context.Context, q sqlQueryer) (map[string]string, error) {
	rows, err := q.QueryContext(ctx,
		`SELECT name, sql FROM sqlite_master
		 WHERE type = 'trigger'
		   AND name IN ('messages_fts5_insert', 'messages_fts5_update', 'messages_fts5_delete')`)
	if err != nil {
		return nil, fmt.Errorf("failed to read the message search triggers: %w", err)
	}
	defer func() { _ = rows.Close() }()

	found := make(map[string]string, len(messagesFTSTriggers))
	for rows.Next() {
		var name string
		var ddl sql.NullString
		if err := rows.Scan(&name, &ddl); err != nil {
			return nil, fmt.Errorf("failed to scan a message search trigger: %w", err)
		}
		found[name] = normalizeSQL(ddl.String)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("failed to read the message search triggers: %w", err)
	}
	return found, nil
}

// messagesFTSTriggersCurrent reports whether found (from
// readMessagesFTSTriggers) is exactly messagesFTSTriggers.
func messagesFTSTriggersCurrent(found map[string]string) bool {
	for _, trg := range messagesFTSTriggers {
		if found[trg.name] != normalizeSQL(trg.ddl) {
			return false
		}
	}
	return true
}

// The statements that make a set of triggers a keyed one, whatever else the
// triggers hold.
const (
	messagesFTSKeyedInsert = "INSERT INTO messages_fts5(rowid, message_id,"
	messagesFTSKeyedDelete = "DELETE FROM messages_fts5 WHERE rowid = OLD.id;"
)

// messagesFTSTriggersKeyed reports whether found (from
// readMessagesFTSTriggers) is a set of triggers that keeps the index keyed
// by message id: the insert and update triggers write each row at its
// rowid, and the update and delete triggers delete by rowid.
//
// Such triggers are the record that the index rows have rowid = id.
// ensureMessagesFTS installs keyed triggers in two cases only: together with
// a rebuild, in one transaction, or in place of triggers that were keyed
// already. A database with keyed triggers that are not the current ones (an
// earlier form of them) therefore needs new triggers and no rebuild.
//
// This is a substring test: it accepts any trigger text that holds the two
// statements. That is enough because only this file writes triggers with
// these names with those statements.
func messagesFTSTriggersKeyed(found map[string]string) bool {
	return strings.Contains(found["messages_fts5_insert"], messagesFTSKeyedInsert) &&
		strings.Contains(found["messages_fts5_update"], messagesFTSKeyedInsert) &&
		strings.Contains(found["messages_fts5_update"], messagesFTSKeyedDelete) &&
		strings.Contains(found["messages_fts5_delete"], messagesFTSKeyedDelete)
}

// messagesFTSCurrent reports whether the database has exactly the triggers in
// messagesFTSTriggers.
func messagesFTSCurrent(ctx context.Context, q sqlQueryer) (bool, error) {
	found, err := readMessagesFTSTriggers(ctx, q)
	if err != nil {
		return false, err
	}
	return messagesFTSTriggersCurrent(found), nil
}

// MessagesFTSPlan is what the session store will do to the message search
// index of a database at its next open. InspectMessagesFTS returns it.
type MessagesFTSPlan struct {
	// Rebuild is true when the next open will replace the triggers, drop the
	// index and fill it again from messages, with the write lock held.
	Rebuild bool
	// ReplaceTriggers is true when the next open will replace the triggers
	// only: the index rows are keyed already.
	ReplaceTriggers bool
	// Messages is the number of rows the rebuild will index. It is 0 when
	// Rebuild is false, and for a database that has no messages yet: the
	// store prints no rebuild line for that one.
	Messages int64
}

// InspectMessagesFTS reports what the next open of the session store will do
// to the message search index of db, and changes nothing. It reads the three
// trigger rows of sqlite_master and, when a rebuild is due, the number of
// messages. db may be a read-only connection (OpenDBReadOnly).
//
// It decides with the functions ensureMessagesFTS decides with, in the same
// order, so the two cannot disagree
// (TestInspectMessagesFTS_AgreesWithTheUpgrade). backend.PreviewUpgrade calls
// it for `looms upgrade --dry-run`.
func InspectMessagesFTS(ctx context.Context, db *sql.DB) (MessagesFTSPlan, error) {
	var plan MessagesFTSPlan
	if db == nil {
		return plan, errors.New("inspect the message search index: no database")
	}

	found, err := readMessagesFTSTriggers(ctx, db)
	if err != nil {
		return plan, err
	}
	if messagesFTSTriggersCurrent(found) {
		return plan, nil
	}
	if messagesFTSTriggersKeyed(found) {
		plan.ReplaceTriggers = true
		return plan, nil
	}
	plan.Rebuild = true

	// A database that no session store has opened has no messages table.
	// The store creates it empty, so the rebuild will index nothing.
	var tables int
	if err := db.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'messages'").Scan(&tables); err != nil {
		return plan, fmt.Errorf("failed to look for the messages table: %w", err)
	}
	if tables == 0 {
		return plan, nil
	}
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM messages").Scan(&plan.Messages); err != nil {
		return plan, fmt.Errorf("failed to count the messages: %w", err)
	}
	return plan, nil
}

// messagesFTSTriggerCount returns how many of the three sync triggers exist,
// with any definition. initSchema uses it after a failed upgrade: three means
// the previous triggers are still in place and the index is still maintained.
func messagesFTSTriggerCount(ctx context.Context, q sqlQueryer) (int, error) {
	rows, err := q.QueryContext(ctx,
		`SELECT COUNT(*) FROM sqlite_master
		 WHERE type = 'trigger'
		   AND name IN ('messages_fts5_insert', 'messages_fts5_update', 'messages_fts5_delete')`)
	if err != nil {
		return 0, fmt.Errorf("failed to count the message search triggers: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var n int
	if rows.Next() {
		if err := rows.Scan(&n); err != nil {
			return 0, fmt.Errorf("failed to scan the message search trigger count: %w", err)
		}
	}
	if err := rows.Err(); err != nil {
		return 0, fmt.Errorf("failed to count the message search triggers: %w", err)
	}
	return n, nil
}

// ensureMessagesFTS brings the message search index to the keyed shape, once
// per database. initSchema calls it on every open, after the static schema has
// created the messages and messages_fts5 tables.
//
// When the triggers are current it returns after one read of sqlite_master.
// Otherwise it takes the write lock and replaces the triggers. If the
// previous triggers were not keyed ones (a new database, or one written by a
// build whose triggers deleted by message_id), it also drops the index table,
// creates it again and writes one index row for each message with rowid =
// id. If they were keyed (an earlier form of the current triggers), the
// index rows are keyed already and stay as they are. All of that is one
// transaction: if a step fails, the previous index and triggers stay.
func (s *SessionStore) ensureMessagesFTS(ctx context.Context) (messagesFTSUpgrade, error) {
	var out messagesFTSUpgrade

	current, err := messagesFTSCurrent(ctx, s.db)
	if err != nil {
		return out, err
	}
	if current {
		return out, nil
	}

	start := time.Now()

	// One connection for the whole transaction. BEGIN IMMEDIATE takes the
	// write lock before the first read, so the busy timeout applies to the
	// wait. A deferred transaction that reads and then writes fails at once
	// with SQLITE_BUSY_SNAPSHOT when another connection commits in between.
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return out, fmt.Errorf("failed to get a connection for the message search upgrade: %w", err)
	}
	defer func() { _ = conn.Close() }()

	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return out, fmt.Errorf("failed to begin the message search upgrade: %w", err)
	}
	committed := false
	defer func() {
		if committed {
			return
		}
		// The rollback must run even when ctx is already cancelled. A
		// connection that cannot roll back must not return to the pool with
		// the transaction open, so it is discarded.
		if _, rbErr := conn.ExecContext(context.WithoutCancel(ctx), "ROLLBACK"); rbErr != nil {
			_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		}
	}()

	// Another process may have upgraded the database while this one waited
	// for the lock.
	found, err := readMessagesFTSTriggers(ctx, conn)
	if err != nil {
		return out, err
	}
	if messagesFTSTriggersCurrent(found) {
		if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
			return out, fmt.Errorf("failed to end the message search upgrade: %w", err)
		}
		committed = true
		return out, nil
	}
	rebuild := !messagesFTSTriggersKeyed(found)

	for _, trg := range messagesFTSTriggers {
		// #nosec G202 -- trg.name is a constant of this package, not input.
		if _, err := conn.ExecContext(ctx, "DROP TRIGGER IF EXISTS "+trg.name); err != nil {
			return out, fmt.Errorf("failed to drop trigger %s: %w", trg.name, err)
		}
	}

	if rebuild {
		// Drop and create, not DELETE: FTS5 deletes row by row and tokenizes
		// each row again to do it, and a table with a damaged index cannot
		// be emptied that way at all.
		if _, err := conn.ExecContext(ctx, "DROP TABLE IF EXISTS messages_fts5"); err != nil {
			return out, fmt.Errorf("failed to drop the message search index: %w", err)
		}
		if _, err := conn.ExecContext(ctx, messagesFTSTableDDL); err != nil {
			return out, fmt.Errorf("failed to create the message search index: %w", err)
		}

		res, err := conn.ExecContext(ctx, messagesFTSFillSQL)
		if err != nil {
			return out, fmt.Errorf("failed to fill the message search index: %w", err)
		}
		if n, raErr := res.RowsAffected(); raErr == nil {
			out.Rows = n
		}
	}

	for _, trg := range messagesFTSTriggers {
		if _, err := conn.ExecContext(ctx, trg.ddl); err != nil {
			return out, fmt.Errorf("failed to create trigger %s: %w", trg.name, err)
		}
	}

	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return out, fmt.Errorf("failed to commit the message search upgrade: %w", err)
	}
	committed = true

	out.Rebuilt = rebuild
	out.TriggersReplaced = !rebuild
	out.Elapsed = time.Since(start)
	return out, nil
}

// errMessagesFTSUnmaintained is returned by installMessagesFTS when the
// upgrade failed and the database does not have all three sync triggers: new
// messages would not reach the search index.
var errMessagesFTSUnmaintained = errors.New("message search index has no complete set of sync triggers")

// installMessagesFTS runs ensureMessagesFTS for initSchema and decides what a
// failure means. span is the init_schema span, or nil when the store has no
// tracer.
//
// The upgrade is one transaction, so a failure leaves the database as it was.
// With all three triggers still there (an existing database), the index is
// still maintained, only at the old cost: the store opens, the failure is
// logged, and the next open tries again. Without them (a new database)
// nothing would maintain the index, so the error is returned and the store
// does not open.
func (s *SessionStore) installMessagesFTS(ctx context.Context, span *observability.Span) error {
	upgrade, err := s.ensureMessagesFTS(ctx)
	if err != nil {
		if span != nil {
			span.RecordError(fmt.Errorf("messages_fts upgrade: %w", err))
		}
		n, countErr := messagesFTSTriggerCount(ctx, s.db)
		if countErr != nil || n != len(messagesFTSTriggers) {
			return fmt.Errorf("%w: %w", errMessagesFTSUnmaintained, errors.Join(err, countErr))
		}
		zap.L().Warn("message search index upgrade failed; the previous triggers stay",
			zap.Error(err))
		fmt.Fprintf(os.Stderr, "WARNING: message search index upgrade failed (non-fatal): %v\n", err)
		fmt.Fprintf(os.Stderr, "         Search still works. An update or a delete of a message stays slow\n")
		fmt.Fprintf(os.Stderr, "         in a large database until the upgrade succeeds at a later start.\n")
		return nil
	}
	if upgrade.TriggersReplaced {
		if span != nil {
			span.SetAttribute("messages_fts_triggers_replaced", "true")
		}
		zap.L().Info("message search triggers replaced; the index was keyed already and was not rebuilt",
			zap.Duration("elapsed", upgrade.Elapsed))
		return nil
	}
	if !upgrade.Rebuilt {
		return nil
	}

	if span != nil {
		span.SetAttribute("messages_fts_rebuilt", "true")
		span.SetAttribute("messages_fts_rebuild_rows", fmt.Sprintf("%d", upgrade.Rows))
		span.SetAttribute("messages_fts_rebuild_ms", fmt.Sprintf("%d", upgrade.Elapsed.Milliseconds()))
	}
	// A new database also gets here, with no rows: say nothing.
	if upgrade.Rows > 0 {
		zap.L().Info("message search index rebuilt, keyed by message id",
			zap.Int64("messages", upgrade.Rows),
			zap.Duration("elapsed", upgrade.Elapsed))
		fmt.Fprintf(os.Stderr, "Message search index rebuilt once, keyed by message id (%d messages, %s)\n",
			upgrade.Rows, upgrade.Elapsed.Round(time.Millisecond))
	}
	return nil
}
