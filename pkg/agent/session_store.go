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
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/teradata-labs/loom/pkg/artifacts"
	"github.com/teradata-labs/loom/pkg/config"
	"github.com/teradata-labs/loom/pkg/observability"
	"github.com/teradata-labs/loom/pkg/task"
	"github.com/teradata-labs/loom/pkg/types"
	"go.uber.org/zap"
)

// validSQLIdentifier matches only safe SQL identifiers (alphanumeric and underscores).
var validSQLIdentifier = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)

// SessionCleanupHook is called when a session is deleted.
// Used for cleanup tasks like releasing shared memory references.
// The hook receives the session ID being deleted.
type SessionCleanupHook func(ctx context.Context, sessionID string)

// storeUserID resolves the owner identity for session rows: the
// authenticated caller when present, otherwise the single-tenant default —
// so local no-auth deployments keep their pre-existing behavior while
// auth-enabled deployments get per-user isolation (migration 000009).
func storeUserID(ctx context.Context) string {
	return types.UserIDOrDefault(ctx)
}

// sessionTxKey is the context key under which WriteAtomically carries its
// transaction to the writes made inside it.
type sessionTxKey struct{}

// sessionTx is a transaction WriteAtomically opened, with the store it
// belongs to: a context that carries another store's transaction is not
// joined.
type sessionTx struct {
	store *SessionStore
	tx    *sql.Tx
}

// sqlRunner is what one statement of a write runs on: the database, or the
// transaction the context carries.
type sqlRunner interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// carriedTx returns the transaction WriteAtomically opened on this store and
// put in ctx, or nil when ctx is not inside one.
func (s *SessionStore) carriedTx(ctx context.Context) *sql.Tx {
	if c, ok := ctx.Value(sessionTxKey{}).(*sessionTx); ok && c.store == s {
		return c.tx
	}
	return nil
}

// runner returns what a statement of a write runs on: the transaction ctx
// carries, else the database. The writes that WriteAtomically joins
// (CreateSessionIfAbsent, SaveSession, SaveMessage, FoldMessages and their
// ownership check) call it. A statement that ran on the database inside a
// transaction would use another connection, which does not see what the
// transaction wrote and waits for its write lock.
func (s *SessionStore) runner(ctx context.Context) sqlRunner {
	if tx := s.carriedTx(ctx); tx != nil {
		return tx
	}
	return s.db
}

// lockWrite takes the store lock for one write and returns its release.
// Inside WriteAtomically the transaction holds the lock for all of its
// writes, so nothing is taken and the release does nothing.
func (s *SessionStore) lockWrite(ctx context.Context) (release func()) {
	if s.carriedTx(ctx) != nil {
		return func() {}
	}
	s.mu.Lock()
	return s.mu.Unlock
}

// WriteAtomically runs write in one transaction (AtomicSessionWriter):
// CreateSessionIfAbsent, SaveSession, SaveMessage and FoldMessages called
// inside write, with the ctx write is given, are committed together when
// write returns nil and rolled back together when it returns an error or
// panics. Agent.ForkSession calls it so that a fork is whole or not there.
//
// The store lock is held until write returns, so write must not call a store
// operation other than those four: it would wait for the lock. A call made
// inside another WriteAtomically joins that transaction. A ctx that is
// cancelled rolls the transaction back.
func (s *SessionStore) WriteAtomically(ctx context.Context, write func(ctx context.Context) error) error {
	if s.carriedTx(ctx) != nil {
		return write(ctx)
	}
	ctx, span := s.tracer.StartSpan(ctx, "session_store.write_atomically")
	defer s.tracer.EndSpan(span)

	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		span.RecordError(err)
		return fmt.Errorf("failed to begin transaction: %w", err)
	}
	// A rollback after the commit does nothing. It also runs when write
	// panics, before the lock is released.
	defer func() { _ = tx.Rollback() }()
	if err := write(context.WithValue(ctx, sessionTxKey{}, &sessionTx{store: s, tx: tx})); err != nil {
		span.RecordError(err)
		return err
	}
	if err := tx.Commit(); err != nil {
		span.RecordError(err)
		return fmt.Errorf("failed to commit transaction: %w", err)
	}
	return nil
}

var _ AtomicSessionWriter = (*SessionStore)(nil)

// SessionExists reports whether any session row has this id, regardless of
// owner (see SessionStorage: an authorization primitive for resume gates,
// not a data read — no session data is returned).
func (s *SessionStore) SessionExists(ctx context.Context, sessionID string) (bool, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var one int
	err := s.db.QueryRowContext(ctx, "SELECT 1 FROM sessions WHERE id = ?", sessionID).Scan(&one)
	if err == sql.ErrNoRows {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("failed to check session existence: %w", err)
	}
	return true, nil
}

// ownsSession reports whether the context identity owns sessionID. Child
// reads and writes are guarded through the owned parent: predicating on
// session_id alone would let any caller who learns an ID read or write
// another user's conversation. An unowned session is indistinguishable from
// a missing one by design.
func (s *SessionStore) ownsSession(ctx context.Context, sessionID string) (bool, error) {
	var one int
	err := s.runner(ctx).QueryRowContext(ctx,
		"SELECT 1 FROM sessions WHERE id = ? AND user_id = ?", sessionID, storeUserID(ctx)).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// CallerOwnsSession reports whether the context identity owns a session row
// with this id. The server asks it after a LoadSession that failed
// (MultiAgentServer.findSessionOwner), to tell the caller's own unreadable
// session, which is retried, from a session that is missing or another
// user's, which is not found. The query is scoped to the caller and reads no
// session data (ownsSession), so the answer never depends on what another
// user's row holds, and a true result is proof of the caller's own ownership.
func (s *SessionStore) CallerOwnsSession(ctx context.Context, sessionID string) (bool, error) {
	owned, err := s.ownsSession(ctx, sessionID)
	if err != nil {
		return false, fmt.Errorf("session ownership check: %w", err)
	}
	return owned, nil
}

// requireOwnedSession is ownsSession for write paths: the not-owned case is
// an error naming the session as not found (never revealing foreign
// existence).
func (s *SessionStore) requireOwnedSession(ctx context.Context, sessionID string) error {
	owned, err := s.ownsSession(ctx, sessionID)
	if err != nil {
		return fmt.Errorf("session ownership check: %w", err)
	}
	if !owned {
		return fmt.Errorf("session %s not found", sessionID)
	}
	return nil
}

// SessionStore provides persistent storage for sessions, messages, and tool executions.
// All database operations are traced to hawk for observability.
type SessionStore struct {
	db           *sql.DB
	mu           sync.RWMutex
	tracer       observability.Tracer
	cleanupHooks []SessionCleanupHook
}

// NewSessionStore creates a new SessionStore with SQLite persistence.
// For backward compatibility, encryption is disabled by default.
// Use NewSessionStoreWithConfig for encryption support.
func NewSessionStore(dbPath string, tracer observability.Tracer) (*SessionStore, error) {
	return NewSessionStoreWithConfig(DBConfig{Path: dbPath}, tracer)
}

// NewSessionStoreWithConfig creates a new SessionStore with optional encryption.
func NewSessionStoreWithConfig(config DBConfig, tracer observability.Tracer) (*SessionStore, error) {
	// Open database with optional encryption
	db, err := OpenDB(config)
	if err != nil {
		return nil, err
	}

	// Enable WAL mode for better concurrency. journal_mode is a persistent
	// database-level setting (stored in the file header), so a one-time Exec
	// is sufficient — unlike busy_timeout/foreign_keys/key, which are
	// per-connection and set via the DSN in OpenDB. Kept as an Exec here
	// because OpenDB is also used for databases that must not be converted
	// to WAL.
	if _, err := db.Exec("PRAGMA journal_mode=WAL"); err != nil {
		return nil, fmt.Errorf("failed to enable WAL mode: %w", err)
	}

	store := &SessionStore{
		db:     db,
		tracer: tracer,
	}

	// Initialize schema
	if err := store.initSchema(); err != nil {
		return nil, fmt.Errorf("failed to initialize schema: %w", err)
	}

	return store, nil
}

// initSchema creates the database schema if it doesn't exist.
func (s *SessionStore) initSchema() error {
	// context.Background() is intentional here: schema initialization runs at startup
	// before any user context exists. This is a bootstrap operation that creates/migrates
	// database tables and is not subject to RLS policies.
	ctx := context.Background()
	var span *observability.Span
	if s.tracer != nil {
		ctx, span = s.tracer.StartSpan(ctx, "session_store.init_schema")
		defer s.tracer.EndSpan(span)
	}

	schema := `
	CREATE TABLE IF NOT EXISTS sessions (
		id TEXT PRIMARY KEY,
		name TEXT,
		agent_id TEXT,
		parent_session_id TEXT,
		context_json TEXT,
		created_at INTEGER NOT NULL,
		incarnation INTEGER,
		updated_at INTEGER NOT NULL,
		total_cost_usd REAL DEFAULT 0,
		total_tokens INTEGER DEFAULT 0,
		user_id TEXT NOT NULL DEFAULT 'default-user',
		-- run_id links a session to the loop run that created it (phase-agent
		-- sessions of a run all share the same value). Empty for sessions
		-- created directly by a person or by a non-loop caller. This is what
		-- turns "cost of this loop" into a SUM(messages) with a WHERE clause.
		run_id TEXT NOT NULL DEFAULT '',
		FOREIGN KEY (parent_session_id) REFERENCES sessions(id) ON DELETE SET NULL
	);

	CREATE TABLE IF NOT EXISTS messages (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		session_id TEXT NOT NULL,
		role TEXT NOT NULL,
		content TEXT,
		tool_calls_json TEXT,
		tool_use_id TEXT,
		tool_result_json TEXT,
		session_context TEXT DEFAULT 'direct',
		task_id TEXT,
		timestamp INTEGER NOT NULL,
		token_count INTEGER DEFAULT 0,
		cost_usd REAL DEFAULT 0,
		-- Per-turn token breakdown recorded from the LLM response of the
		-- call that produced this message. SUM over these columns is the
		-- source of truth for every cost/token roll-up in the product.
		input_tokens INTEGER NOT NULL DEFAULT 0,
		output_tokens INTEGER NOT NULL DEFAULT 0,
		cache_read_tokens INTEGER NOT NULL DEFAULT 0,
		cache_create_tokens INTEGER NOT NULL DEFAULT 0,
		-- The model that answered, on a message an LLM call billed, and the
		-- effort that call was made at.
		model TEXT NOT NULL DEFAULT '',
		effort TEXT NOT NULL DEFAULT '',
		-- cache_create_tokens split by how long the entry lives, and the part
		-- of output_tokens spent thinking, as the provider reported them.
		cache_create_1h_tokens INTEGER NOT NULL DEFAULT 0,
		cache_create_5m_tokens INTEGER NOT NULL DEFAULT 0,
		thinking_tokens INTEGER NOT NULL DEFAULT 0,
		-- The thinking text of an assistant message, as the provider returned
		-- it. Kept for reading a session back; never sent to a provider.
		thinking_content TEXT NOT NULL DEFAULT '',
		-- Why the provider ended the reply the message was made from.
		stop_reason TEXT NOT NULL DEFAULT '',
		evicted INTEGER NOT NULL DEFAULT 0,
		folded INTEGER NOT NULL DEFAULT 0,
		turn INTEGER NOT NULL DEFAULT 0,
		FOREIGN KEY (session_id) REFERENCES sessions(id) ON DELETE CASCADE
	);

	CREATE TABLE IF NOT EXISTS tool_executions (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		session_id TEXT NOT NULL,
		tool_name TEXT NOT NULL,
		input_json TEXT,
		result_json TEXT,
		error TEXT,
		execution_time_ms INTEGER,
		admission_decision TEXT,
		timestamp INTEGER NOT NULL,
		FOREIGN KEY (session_id) REFERENCES sessions(id) ON DELETE CASCADE
	);

	CREATE TABLE IF NOT EXISTS memory_snapshots (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		session_id TEXT NOT NULL,
		snapshot_type TEXT NOT NULL,
		content TEXT NOT NULL,
		token_count INTEGER DEFAULT 0,
		created_at INTEGER NOT NULL,
		FOREIGN KEY (session_id) REFERENCES sessions(id) ON DELETE CASCADE
	);

	-- FTS5 virtual table for semantic search (BM25 ranking)
	CREATE VIRTUAL TABLE IF NOT EXISTS messages_fts5 USING fts5(
		message_id UNINDEXED,
		session_id UNINDEXED,
		role UNINDEXED,
		content,
		timestamp UNINDEXED,
		tokenize='porter unicode61'
	);

	-- Sync triggers: Keep FTS5 in sync with messages table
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

	CREATE INDEX IF NOT EXISTS idx_messages_session ON messages(session_id);
	CREATE INDEX IF NOT EXISTS idx_tool_executions_session ON tool_executions(session_id);
	CREATE INDEX IF NOT EXISTS idx_sessions_updated ON sessions(updated_at);
	CREATE INDEX IF NOT EXISTS idx_snapshots_session ON memory_snapshots(session_id, created_at);

	-- Artifacts table for user-provided and agent-generated files
	CREATE TABLE IF NOT EXISTS artifacts (
		id TEXT PRIMARY KEY,
		name TEXT NOT NULL,
		path TEXT NOT NULL,
		source TEXT NOT NULL,
		source_agent_id TEXT,
		purpose TEXT,
		content_type TEXT NOT NULL,
		size_bytes INTEGER NOT NULL,
		checksum TEXT NOT NULL,
		created_at INTEGER NOT NULL,
		updated_at INTEGER NOT NULL,
		last_accessed_at INTEGER,
		access_count INTEGER DEFAULT 0,
		tags TEXT,
		metadata_json TEXT,
		deleted_at INTEGER,
		session_id TEXT,
		FOREIGN KEY (session_id) REFERENCES sessions(id) ON DELETE CASCADE
	);

	-- Artifacts indexes
	CREATE INDEX IF NOT EXISTS idx_artifacts_name ON artifacts(name);
	CREATE INDEX IF NOT EXISTS idx_artifacts_source ON artifacts(source);
	CREATE INDEX IF NOT EXISTS idx_artifacts_content_type ON artifacts(content_type);
	CREATE INDEX IF NOT EXISTS idx_artifacts_created ON artifacts(created_at DESC);
	CREATE INDEX IF NOT EXISTS idx_artifacts_deleted ON artifacts(deleted_at);

	-- FTS5 virtual table for artifact search
	CREATE VIRTUAL TABLE IF NOT EXISTS artifacts_fts5 USING fts5(
		artifact_id UNINDEXED,
		name,
		purpose,
		tags,
		tokenize='porter unicode61'
	);

	-- Sync triggers for artifacts FTS5
	CREATE TRIGGER IF NOT EXISTS artifacts_fts5_insert AFTER INSERT ON artifacts
	BEGIN
		INSERT INTO artifacts_fts5(artifact_id, name, purpose, tags)
		VALUES (NEW.id, NEW.name, NEW.purpose, NEW.tags);
	END;

	CREATE TRIGGER IF NOT EXISTS artifacts_fts5_update AFTER UPDATE ON artifacts
	BEGIN
		DELETE FROM artifacts_fts5 WHERE artifact_id = OLD.id;
		INSERT INTO artifacts_fts5(artifact_id, name, purpose, tags)
		VALUES (NEW.id, NEW.name, NEW.purpose, NEW.tags);
	END;

	CREATE TRIGGER IF NOT EXISTS artifacts_fts5_delete AFTER DELETE ON artifacts
	BEGIN
		DELETE FROM artifacts_fts5 WHERE artifact_id = OLD.id;
	END;
	`

	_, err := s.db.ExecContext(ctx, schema)
	if err != nil {
		if span != nil {
			span.RecordError(err)
		}
		return err
	}

	// Migration: Add tool_use_id column to existing tables (safe for new databases too)
	// SQLite doesn't error if the column already exists with "ADD COLUMN IF NOT EXISTS" syntax
	// but that syntax isn't supported in older SQLite versions, so we check first
	var columnCount int
	checkQuery := `SELECT COUNT(*) FROM pragma_table_info('messages') WHERE name='tool_use_id'`
	if err := s.db.QueryRowContext(ctx, checkQuery).Scan(&columnCount); err == nil && columnCount == 0 {
		migration := `ALTER TABLE messages ADD COLUMN tool_use_id TEXT`
		if _, err := s.db.ExecContext(ctx, migration); err != nil {
			// Log but don't fail - column might already exist from another process
			if span != nil {
				span.RecordError(fmt.Errorf("migration warning (non-fatal): %w", err))
			}
		} else {
			if span != nil {
				span.SetAttribute("migration_applied", "tool_use_id_column")
			}
		}
	}

	// Migration: Add agent_id, parent_session_id, session_context columns for cross-session memory
	agentMemoryMigrations := map[string]string{
		"agent_id":          "ALTER TABLE sessions ADD COLUMN agent_id TEXT",
		"parent_session_id": "ALTER TABLE sessions ADD COLUMN parent_session_id TEXT REFERENCES sessions(id) ON DELETE SET NULL",
		"session_context":   "ALTER TABLE messages ADD COLUMN session_context TEXT DEFAULT 'direct'",
		"message_agent_id":  "ALTER TABLE messages ADD COLUMN agent_id TEXT", // Track which agent created each message
		// Context-compilation columns (HLD §4.5): seq is the existing
		// messages.id; folded is the write-once relief flag; turn is derived at
		// insert. Legacy rows keep turn = 0 (uniformly old). evicted is legacy:
		// eviction was removed, so nothing sets it any more, but the column and
		// the ALTER stay so an older DB still matches the SELECT list.
		"evicted": "ALTER TABLE messages ADD COLUMN evicted INTEGER NOT NULL DEFAULT 0",
		"folded":  "ALTER TABLE messages ADD COLUMN folded INTEGER NOT NULL DEFAULT 0",
		"turn":    "ALTER TABLE messages ADD COLUMN turn INTEGER NOT NULL DEFAULT 0",
		// Admission audit decision (TER-710): stamped on every persisted tool
		// execution; without this guard an upgraded DB fails every
		// tool_executions INSERT (the error is swallowed) and persistence
		// silently stops.
		"admission_decision": "ALTER TABLE tool_executions ADD COLUMN admission_decision TEXT",
		// Session ownership (MCP 2026-07-28 migration, Immediate brief Part A):
		// pre-existing rows belong to the single-tenant default owner, matching
		// the postgres 000006 convention. The sessions schema is owned by this
		// initSchema (not the pkg/storage/sqlite migrator, whose 000001 only
		// bootstraps): a numbered migration here would double-ALTER.
		"user_id": "ALTER TABLE sessions ADD COLUMN user_id TEXT NOT NULL DEFAULT 'default-user'",
		// Loop attribution: the run that owns this session (a phase agent's
		// per-run session). Empty for sessions a person opened or a non-loop
		// caller made. Turns "cost of loop R" into a SUM(messages) join.
		"run_id": "ALTER TABLE sessions ADD COLUMN run_id TEXT NOT NULL DEFAULT ''",
		// Per-turn token breakdown on messages: what the LLM billed for the
		// call that produced this row. Every product cost/token roll-up sums
		// these; there is no other truth to read.
		"input_tokens":        "ALTER TABLE messages ADD COLUMN input_tokens INTEGER NOT NULL DEFAULT 0",
		"output_tokens":       "ALTER TABLE messages ADD COLUMN output_tokens INTEGER NOT NULL DEFAULT 0",
		"cache_read_tokens":   "ALTER TABLE messages ADD COLUMN cache_read_tokens INTEGER NOT NULL DEFAULT 0",
		"cache_create_tokens": "ALTER TABLE messages ADD COLUMN cache_create_tokens INTEGER NOT NULL DEFAULT 0",
		// The model that answered, on a message an LLM call billed, and the
		// effort that call was made at.
		"model":  "ALTER TABLE messages ADD COLUMN model TEXT NOT NULL DEFAULT ''",
		"effort": "ALTER TABLE messages ADD COLUMN effort TEXT NOT NULL DEFAULT ''",
		// The cache write split by how long the entry lives, and the part of
		// the output spent thinking, as the provider reported them.
		"cache_create_1h_tokens": "ALTER TABLE messages ADD COLUMN cache_create_1h_tokens INTEGER NOT NULL DEFAULT 0",
		"cache_create_5m_tokens": "ALTER TABLE messages ADD COLUMN cache_create_5m_tokens INTEGER NOT NULL DEFAULT 0",
		"thinking_tokens":        "ALTER TABLE messages ADD COLUMN thinking_tokens INTEGER NOT NULL DEFAULT 0",
		// thinking_content is the thinking text of an assistant message. '' is
		// every existing row: its thinking was not kept.
		"thinking_content": "ALTER TABLE messages ADD COLUMN thinking_content TEXT NOT NULL DEFAULT ''",
		// stop_reason is why the provider ended the reply. '' is every existing
		// row, and every row no reply was made from.
		"stop_reason": "ALTER TABLE messages ADD COLUMN stop_reason TEXT NOT NULL DEFAULT ''",
		// incarnation is the session's creation nonce (nanosecond, stamped
		// once, never updated): created_at survives the round trip at SECOND
		// resolution only, so the implicit-task epoch needs its own column to
		// distinguish a same-second delete-and-recreate. NULL on legacy rows,
		// which read back 0 and fall back to a CreatedAt-derived epoch.
		"incarnation": "ALTER TABLE sessions ADD COLUMN incarnation INTEGER",
		// task_id attributes a message to the task claimed when it was written,
		// so a task's timeline can be reconstructed from the rows that already
		// record the work. NULL for ordinary chat.
		"task_id": "ALTER TABLE messages ADD COLUMN task_id TEXT",
		// turns is how many turns the session has had (session_turns.go): an
		// agent object whose copy is from fewer turns reloads it. 0 is every
		// existing row.
		"turns": "ALTER TABLE sessions ADD COLUMN turns INTEGER NOT NULL DEFAULT 0",
	}

	for columnName, migration := range agentMemoryMigrations {
		// Check if column exists
		var table string
		switch columnName {
		case "session_context", "message_agent_id", "evicted", "folded", "turn", "task_id",
			"input_tokens", "output_tokens", "cache_read_tokens", "cache_create_tokens", "model",
			"effort", "cache_create_1h_tokens", "cache_create_5m_tokens", "thinking_tokens", "thinking_content", "stop_reason":
			table = "messages"
		case "admission_decision":
			table = "tool_executions"
		default:
			table = "sessions"
		}

		// Validate table and column names are safe SQL identifiers to prevent injection.
		// Parameterized queries cannot be used for SQLite pragma_table_info() arguments.
		if !validSQLIdentifier.MatchString(table) || !validSQLIdentifier.MatchString(columnName) {
			return fmt.Errorf("invalid SQL identifier: table=%q column=%q", table, columnName)
		}
		checkQuery := fmt.Sprintf("SELECT COUNT(*) FROM pragma_table_info('%s') WHERE name='%s'", table, columnName) // #nosec G201 -- table and columnName validated above
		var count int
		if err := s.db.QueryRowContext(ctx, checkQuery).Scan(&count); err == nil && count == 0 {
			if _, err := s.db.ExecContext(ctx, migration); err != nil {
				// Log but don't fail - column might already exist from another process
				if span != nil {
					span.RecordError(fmt.Errorf("migration warning (non-fatal) for %s: %w", columnName, err))
				}
			} else {
				// Create corresponding index after successful column addition
				var indexSQL string
				switch columnName {
				case "agent_id":
					indexSQL = "CREATE INDEX IF NOT EXISTS idx_sessions_agent ON sessions(agent_id)"
				case "parent_session_id":
					indexSQL = "CREATE INDEX IF NOT EXISTS idx_sessions_parent ON sessions(parent_session_id)"
				case "session_context":
					indexSQL = "CREATE INDEX IF NOT EXISTS idx_messages_context ON messages(session_context)"
				case "message_agent_id":
					indexSQL = "CREATE INDEX IF NOT EXISTS idx_messages_agent ON messages(agent_id)"
				case "user_id":
					indexSQL = "CREATE INDEX IF NOT EXISTS idx_sessions_user ON sessions(user_id)"
				case "task_id":
					// Partial: task_id is NULL for most rows, so the NULL
					// majority costs nothing to index.
					indexSQL = "CREATE INDEX IF NOT EXISTS idx_messages_task ON messages(task_id, timestamp) WHERE task_id IS NOT NULL"
				}
				if indexSQL != "" {
					if _, err := s.db.ExecContext(ctx, indexSQL); err != nil {
						if span != nil {
							span.RecordError(fmt.Errorf("migration warning (non-fatal) for %s index: %w", columnName, err))
						}
					}
				}
				if span != nil {
					span.SetAttribute(fmt.Sprintf("migration_applied_%s", columnName), "true")
				}
			}
		}
	}

	// Migration: Add name column to sessions table
	checkQuery = `SELECT COUNT(*) FROM pragma_table_info('sessions') WHERE name='name'`
	if err := s.db.QueryRowContext(ctx, checkQuery).Scan(&columnCount); err == nil && columnCount == 0 {
		migration := `ALTER TABLE sessions ADD COLUMN name TEXT`
		if _, err := s.db.ExecContext(ctx, migration); err != nil {
			if span != nil {
				span.RecordError(fmt.Errorf("migration warning (non-fatal) for name: %w", err))
			}
		} else {
			if span != nil {
				span.SetAttribute("migration_applied_session_name", "true")
			}
		}
	}

	// Migration: Add session_id column to artifacts table for session-based namespacing
	checkQuery = `SELECT COUNT(*) FROM pragma_table_info('artifacts') WHERE name='session_id'`
	if err := s.db.QueryRowContext(ctx, checkQuery).Scan(&columnCount); err == nil && columnCount == 0 {
		// Add session_id column (nullable for backward compatibility)
		migration := `ALTER TABLE artifacts ADD COLUMN session_id TEXT REFERENCES sessions(id) ON DELETE CASCADE`
		if _, err := s.db.ExecContext(ctx, migration); err != nil {
			// Log but don't fail - column might already exist from another process
			if span != nil {
				span.RecordError(fmt.Errorf("migration warning (non-fatal) for session_id: %w", err))
			}
		} else {
			// Create index on session_id
			indexMigration := `CREATE INDEX IF NOT EXISTS idx_artifacts_session ON artifacts(session_id)`
			if _, err := s.db.ExecContext(ctx, indexMigration); err != nil {
				if span != nil {
					span.RecordError(fmt.Errorf("migration warning (non-fatal) for session_id index: %w", err))
				}
			}
			if span != nil {
				span.SetAttribute("migration_applied_artifacts_session_id", "true")
			}
		}
	}

	// Backfill FTS5 index for existing messages (one-time operation)
	// This is safe to run on every startup - it only fills if FTS5 is empty
	if err := s.backfillFTS5(ctx); err != nil {
		// Log warning but don't fail - FTS5 will populate on new messages
		if span != nil {
			span.RecordError(fmt.Errorf("fts5_backfill warning (non-fatal): %w", err))
		}
		// Also log to stderr for immediate visibility
		fmt.Fprintf(os.Stderr, "WARNING: FTS5 backfill failed (non-fatal): %v\n", err)
		fmt.Fprintf(os.Stderr, "         Semantic search may not find messages created before this session.\n")
		fmt.Fprintf(os.Stderr, "         New messages will be indexed automatically.\n")
	} else {
		// Log successful backfill
		var count int
		if err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM messages_fts5").Scan(&count); err == nil {
			if span != nil {
				span.SetAttribute("fts5_index_size", fmt.Sprintf("%d", count))
			}
			if count > 0 {
				fmt.Fprintf(os.Stderr, "FTS5 semantic search index ready (%d messages indexed)\n", count)
			}
		}
	}

	if span != nil {
		span.SetAttribute("tables_created", "3")
	}

	// idx_messages_task is created HERE, after the column pass, and not in the
	// static DDL block: on a fresh database task_id is in the CREATE TABLE, but
	// on a legacy upgrade the column arrives via the ALTER above — and the
	// static block runs before it, so a static CREATE INDEX failed the whole
	// initSchema on every pre-task_id database ("no such column"). Running it
	// unconditionally after the pass covers both paths; before this line the
	// index existed only on upgraded databases and the fresh-install timeline
	// read was a full table scan (11x slower at 200k rows). Partial: task_id is
	// NULL for most rows, so the NULL majority costs nothing to index.
	if _, err := s.db.ExecContext(ctx,
		"CREATE INDEX IF NOT EXISTS idx_messages_task ON messages(task_id, timestamp) WHERE task_id IS NOT NULL"); err != nil {
		return fmt.Errorf("failed to create idx_messages_task: %w", err)
	}

	// A row's turn and its turn's origin are derived at insert from the
	// session's latest turn, and a rewind selects by turn: both read by
	// (session_id, turn), after the pass that adds turn to legacy databases.
	if _, err := s.db.ExecContext(ctx,
		"CREATE INDEX IF NOT EXISTS idx_messages_session_turn ON messages(session_id, turn)"); err != nil {
		return fmt.Errorf("failed to create idx_messages_session_turn: %w", err)
	}

	// SessionsInRun reads the sessions of one run for one user
	// (WHERE run_id = ? AND user_id = ?). The index is made here, after the
	// pass that adds user_id and run_id to a database from before them, so a
	// new database and an upgraded one both have it. It has the name and the
	// columns of the Postgres index (migration 000034).
	if _, err := s.db.ExecContext(ctx,
		"CREATE INDEX IF NOT EXISTS idx_sessions_user_run ON sessions(user_id, run_id)"); err != nil {
		return fmt.Errorf("failed to create idx_sessions_user_run: %w", err)
	}

	return nil
}

// SaveSession persists a session to the database.
func (s *SessionStore) SaveSession(ctx context.Context, session *Session) error {
	ctx, span := s.tracer.StartSpan(ctx, "session_store.save_session")
	defer s.tracer.EndSpan(span)
	span.SetAttribute("session_id", session.ID)

	unlock := s.lockWrite(ctx)
	// Serialize context
	// StoredContext is Context plus the session's task list, if it has one.
	contextJSON, err := json.Marshal(session.StoredContext())
	if err != nil {
		unlock()
		span.RecordError(err)
		return fmt.Errorf("failed to marshal context: %w", err)
	}

	// The upsert is ownership-guarded: a conflicting row belonging to a
	// different user is left untouched (the DO UPDATE WHERE clause fails), so
	// a caller cannot overwrite another user's session by reusing its ID.
	query := `
		INSERT INTO sessions (id, name, agent_id, parent_session_id, context_json, created_at, updated_at, total_cost_usd, total_tokens, user_id, run_id, incarnation)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET
			name = excluded.name,
			agent_id = excluded.agent_id,
			parent_session_id = excluded.parent_session_id,
			context_json = excluded.context_json,
			updated_at = excluded.updated_at,
			total_cost_usd = excluded.total_cost_usd,
			total_tokens = excluded.total_tokens,
			-- run_id is set once at creation and never overwritten by later
			-- saves. The COALESCE keeps the existing value if the caller left
			-- session.RunID empty for a subsequent update.
			run_id = COALESCE(NULLIF(excluded.run_id, ''), sessions.run_id)
		WHERE sessions.user_id = excluded.user_id
	`

	// Handle NULL for empty optional fields (SQLite compatibility)
	var sessionName, agentID, parentSessionID interface{}
	if session.Name != "" {
		sessionName = session.Name
	}
	if session.AgentID != "" {
		agentID = session.AgentID
	}
	if session.ParentSessionID != "" {
		parentSessionID = session.ParentSessionID
	}

	// The authenticated context is authoritative for ownership: a caller
	// cannot claim another owner by presetting session.UserID. The struct
	// field is only the fallback for identity-less internal flows.
	owner := session.UserID
	if u := types.UserIDFromContext(ctx); u != "" {
		owner = u
	}
	if owner == "" {
		owner = types.DefaultUserID
	}

	_, err = s.runner(ctx).ExecContext(ctx, query,
		session.ID,
		sessionName,
		agentID,
		parentSessionID,
		string(contextJSON),
		session.CreatedAt.Unix(),
		session.UpdatedAt.Unix(),
		session.TotalCostUSD,
		session.TotalTokens,
		owner,
		session.RunID,
		session.Incarnation,
	)
	unlock()

	if err != nil {
		span.RecordError(err)
		return fmt.Errorf("failed to save session: %w", err)
	}

	if err := artifacts.SyncSessionArtifactMetadata(ctx, session); err != nil {
		span.RecordError(err)
		// Best-effort filesystem metadata. Outside WriteAtomically the row
		// is stored by now. Inside it (a fork) the transaction is not
		// committed yet, and the file is written while the transaction and
		// the store lock are held.
	}

	span.SetAttribute("cost_usd", fmt.Sprintf("%.4f", session.TotalCostUSD))
	span.SetAttribute("total_tokens", fmt.Sprintf("%d", session.TotalTokens))
	return nil
}

// CreateSessionIfAbsent inserts session's row when no row has its id and
// leaves an existing row unchanged (SessionRowCreator). It reports whether it
// inserted. Memory.ensurePendingSessionRow calls it before the session lease
// and the turn's first message save.
// The owner is the authenticated caller, as in SaveSession.
func (s *SessionStore) CreateSessionIfAbsent(ctx context.Context, session *Session) (bool, error) {
	ctx, span := s.tracer.StartSpan(ctx, "session_store.create_session_if_absent")
	defer s.tracer.EndSpan(span)
	span.SetAttribute("session_id", session.ID)

	contextJSON, err := json.Marshal(session.Context)
	if err != nil {
		span.RecordError(err)
		return false, fmt.Errorf("failed to marshal context: %w", err)
	}
	var agentID, parentSessionID interface{}
	if session.AgentID != "" {
		agentID = session.AgentID
	}
	if session.ParentSessionID != "" {
		parentSessionID = session.ParentSessionID
	}
	owner := session.UserID
	if u := types.UserIDFromContext(ctx); u != "" {
		owner = u
	}
	if owner == "" {
		owner = types.DefaultUserID
	}

	unlock := s.lockWrite(ctx)
	res, err := s.runner(ctx).ExecContext(ctx, `
		INSERT INTO sessions (id, agent_id, parent_session_id, context_json, created_at, updated_at, user_id, incarnation)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(id) DO NOTHING`,
		session.ID, agentID, parentSessionID, string(contextJSON),
		session.CreatedAt.Unix(), session.UpdatedAt.Unix(), owner, session.Incarnation)
	unlock()
	if err != nil {
		span.RecordError(err)
		return false, fmt.Errorf("failed to create session: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		span.RecordError(err)
		return false, fmt.Errorf("failed to create session: %w", err)
	}
	return n > 0, nil
}

var _ SessionRowCreator = (*SessionStore)(nil)

// LoadSession loads a session from the database.
func (s *SessionStore) LoadSession(ctx context.Context, sessionID string) (*Session, error) {
	ctx, span := s.tracer.StartSpan(ctx, "session_store.load_session")
	defer s.tracer.EndSpan(span)
	span.SetAttribute("session_id", sessionID)

	s.mu.RLock()
	defer s.mu.RUnlock()

	query := `
		SELECT id, name, agent_id, parent_session_id, context_json, created_at, updated_at, total_cost_usd, total_tokens, run_id,
		       COALESCE(incarnation, 0)
		FROM sessions
		WHERE id = ? AND user_id = ?
	`

	row := s.db.QueryRowContext(ctx, query, sessionID, storeUserID(ctx))

	var session Session
	var contextJSON string
	var createdAt, updatedAt int64
	var sessionName, agentID, parentSessionID sql.NullString

	err := row.Scan(
		&session.ID,
		&sessionName,
		&agentID,
		&parentSessionID,
		&contextJSON,
		&createdAt,
		&updatedAt,
		&session.TotalCostUSD,
		&session.TotalTokens,
		&session.RunID,
		&session.Incarnation,
	)

	// Populate optional fields from nullable database values
	if sessionName.Valid {
		session.Name = sessionName.String
	}
	if agentID.Valid {
		session.AgentID = agentID.String
	}
	if parentSessionID.Valid {
		session.ParentSessionID = parentSessionID.String
	}
	// The row matched the caller's identity predicate; record that owner.
	session.UserID = storeUserID(ctx)

	if err == sql.ErrNoRows {
		span.SetAttribute("found", "false")
		return nil, fmt.Errorf("%w: %s", ErrSessionNotFound, sessionID)
	}
	if err != nil {
		span.RecordError(err)
		return nil, fmt.Errorf("failed to load session: %w", err)
	}

	// Deserialize context
	if err := json.Unmarshal([]byte(contextJSON), &session.Context); err != nil {
		span.RecordError(err)
		return nil, fmt.Errorf("failed to unmarshal context: %w", err)
	}
	// The stored context also holds the session's task list; it goes back to
	// session.Tasks and leaves session.Context.
	if err := session.RestoreStoredContext(); err != nil {
		span.RecordError(err)
		return nil, err
	}

	session.CreatedAt = time.Unix(createdAt, 0)
	session.UpdatedAt = time.Unix(updatedAt, 0)

	// Load messages (caller already holds RLock, use lock-free variant)
	messages, err := s.loadMessagesLocked(ctx, sessionID)
	if err != nil {
		span.RecordError(err)
		return nil, fmt.Errorf("failed to load messages: %w", err)
	}
	session.Messages = messages

	span.SetAttribute("found", "true")
	span.SetAttribute("message_count", fmt.Sprintf("%d", len(messages)))
	return &session, nil
}

// SessionsInRun returns every session stamped with this run_id. Empty when
// nothing was stamped (which is every runID until the executor has walked at
// least one agent state) — that reads as "no cost yet", never as an error.
func (s *SessionStore) SessionsInRun(ctx context.Context, runID string) ([]string, error) {
	if runID == "" {
		return nil, nil
	}
	ctx, span := s.tracer.StartSpan(ctx, "session_store.sessions_in_run")
	defer s.tracer.EndSpan(span)
	span.SetAttribute("run_id", runID)

	s.mu.RLock()
	defer s.mu.RUnlock()
	rows, err := s.db.QueryContext(ctx,
		"SELECT id FROM sessions WHERE run_id = ? AND user_id = ?",
		runID, storeUserID(ctx))
	if err != nil {
		span.RecordError(err)
		return nil, fmt.Errorf("list sessions in run: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scan session id: %w", err)
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// StampRunID sets a session's run_id, once. Idempotent — if a session already
// has one, the update leaves it. What this makes possible: "cost of loop R"
// becomes SUM(messages) JOIN sessions ON run_id = R, without the runner or
// executor needing to know which sessions they created.
func (s *SessionStore) StampRunID(ctx context.Context, sessionID, runID string) error {
	if runID == "" {
		return nil
	}
	ctx, span := s.tracer.StartSpan(ctx, "session_store.stamp_run_id")
	defer s.tracer.EndSpan(span)
	span.SetAttribute("session_id", sessionID)
	span.SetAttribute("run_id", runID)

	s.mu.Lock()
	defer s.mu.Unlock()
	// Ownership guard: only stamp a session the caller owns. The WHERE also
	// requires an empty run_id, so a later run cannot rebind a phase-agent
	// session that already belongs to an earlier one — session_id is stable
	// across a spec's runs by design (sessionID keys by role, not by run),
	// but a bug elsewhere must not silently reassign it.
	_, err := s.db.ExecContext(ctx, `
		UPDATE sessions SET run_id = ?
		WHERE id = ? AND user_id = ? AND run_id = ''
	`, runID, sessionID, storeUserID(ctx))
	if err != nil {
		span.RecordError(err)
		return fmt.Errorf("stamp run_id: %w", err)
	}
	return nil
}

// SaveMessage persists a message to the database.
// The row's turn is derived at insert (HLD §4.5): turnStart — passed only by
// the Chat()-entry persist site, the only turn-incrementing event — adds 1 to
// the session's MAX(turn); every other site stamps MAX(turn) unchanged. The
// derived seq (messages.id) and turn are stamped back onto msg.
func (s *SessionStore) SaveMessage(ctx context.Context, sessionID string, msg *Message, turnStart bool) error {
	ctx, span := s.tracer.StartSpan(ctx, "session_store.save_message")
	defer s.tracer.EndSpan(span)
	span.SetAttribute("session_id", sessionID)
	span.SetAttribute("role", msg.Role)

	if err := s.requireOwnedSession(ctx, sessionID); err != nil {
		return err
	}

	defer s.lockWrite(ctx)()
	db := s.runner(ctx)

	// Serialize tool calls if present
	var toolCallsJSON *string
	if len(msg.ToolCalls) > 0 {
		data, err := json.Marshal(msg.ToolCalls)
		if err != nil {
			span.RecordError(err)
			return fmt.Errorf("failed to marshal tool calls: %w", err)
		}
		jsonStr := string(data)
		toolCallsJSON = &jsonStr
	}

	// Handle tool_use_id (for tool role messages)
	var toolUseID *string
	if msg.ToolUseID != "" {
		toolUseID = &msg.ToolUseID
	}

	// Serialize tool result if present
	var toolResultJSON *string
	if msg.ToolResult != nil {
		data, err := json.Marshal(msg.ToolResult)
		if err != nil {
			span.RecordError(err)
			return fmt.Errorf("failed to marshal tool result: %w", err)
		}
		jsonStr := string(data)
		toolResultJSON = &jsonStr
	}

	// A row that says who it is for keeps it. A row that does not is part of
	// the turn it is written in, and is for whoever that turn is for: it takes
	// the session_context of the turn's first row, derived at insert like the
	// turn itself. A turn's first row that says nothing is direct, and so is
	// a row written before the session's first turn (turn 0): it is in no
	// turn, so it has no turn's first row to take a context from, and must
	// not become shared because an earlier row outside any turn was.
	var sessionContext any = string(msg.SessionContext)
	switch {
	case msg.SessionContext != "":
	case turnStart:
		sessionContext = string(types.SessionContextDirect)
	default:
		sessionContext = nil
	}

	// Handle agent_id (nullable for backward compatibility)
	var agentID *string
	if msg.AgentID != "" {
		agentID = &msg.AgentID
	}

	// turn is derived at insert — no counter, no session state (HLD §4.5).
	turnIncrement := 0
	if turnStart {
		turnIncrement = 1
	}
	evicted := 0
	if msg.Evicted {
		evicted = 1
	}
	folded := 0
	if msg.Folded {
		folded = 1
	}

	// Attribute the message to the task claimed for this work, if any. An
	// explicit msg.TaskID wins; otherwise fall back to the ambient attribution
	// on the context. Both empty is the normal case and stores NULL — a message
	// written outside any task is not an error.
	taskIDValue := msg.TaskID
	if taskIDValue == "" {
		taskIDValue = task.TaskIDFromContext(ctx)
	}
	var taskID *string
	if taskIDValue != "" {
		taskID = &taskIDValue
	}

	query := `
		INSERT INTO messages (session_id, role, content, tool_calls_json, tool_use_id, tool_result_json, session_context, agent_id, task_id, timestamp, token_count, cost_usd, input_tokens, output_tokens, cache_read_tokens, cache_create_tokens, model, effort, cache_create_1h_tokens, cache_create_5m_tokens, thinking_tokens, thinking_content, stop_reason, evicted, folded, turn)
		VALUES (?, ?, ?, ?, ?, ?,
			COALESCE(?, (SELECT session_context FROM messages
				WHERE session_id = ? AND turn > 0 AND turn = (SELECT COALESCE(MAX(turn), 0) FROM messages WHERE session_id = ?)
				ORDER BY id LIMIT 1), 'direct'),
			?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?,
			(SELECT COALESCE(MAX(turn), 0) + ? FROM messages WHERE session_id = ?))
	`

	res, err := db.ExecContext(ctx, query,
		sessionID,
		msg.Role,
		msg.Content,
		toolCallsJSON,
		toolUseID,
		toolResultJSON,
		sessionContext,
		sessionID,
		sessionID,
		agentID,
		taskID,
		msg.Timestamp.Unix(),
		msg.TokenCount,
		msg.CostUSD,
		msg.InputTokens,
		msg.OutputTokens,
		msg.CacheReadTokens,
		msg.CacheCreateTokens,
		msg.Model,
		msg.Effort,
		msg.CacheCreate1hTokens,
		msg.CacheCreate5mTokens,
		msg.ThinkingTokens,
		msg.Thinking,
		msg.StopReason,
		evicted,
		folded,
		turnIncrement,
		sessionID,
	)

	if err != nil {
		span.RecordError(err)
		return fmt.Errorf("failed to save message: %w", err)
	}

	// Stamp the derived seq and turn onto the in-memory message (HLD §4.5).
	// The read-back runs under the store lock; a session is single-writer and
	// messages persist sequentially (the bundled SQLite, 3.33, predates
	// RETURNING, so the insert and the read-back are two statements).
	//
	// The row is written from here on (committed, or inside the transaction
	// ctx carries), so an error from here would tell the caller "not
	// written" for a written row: the agent would then move the
	// row's cost to another row (moveRefusedRowCost) and the stored rows would
	// hold it twice. So the read-back does not take the caller's cancellation,
	// and a read-back that still fails keeps the turn the caller stamped
	// (appendMessage derives it with the same arithmetic) and is logged, not
	// returned. An error from SaveMessage always means the row is not stored.
	seq, err := res.LastInsertId()
	if err != nil {
		// The SQLite driver reads the id from the connection and does not
		// fail here in practice. If it did, the row is stored with no id on
		// msg: storeOnLastRow then skips it as a target (it needs a seq), so
		// a later amount goes on an earlier stored row instead.
		span.RecordError(err)
		zap.L().Warn("message saved; its seq could not be read back",
			zap.String("session_id", sessionID), zap.Error(err))
		return nil
	}
	msg.ID = fmt.Sprintf("%d", seq)
	var turn int64
	var kind string
	if err := db.QueryRowContext(context.WithoutCancel(ctx), "SELECT turn, session_context FROM messages WHERE id = ?", seq).Scan(&turn, &kind); err != nil {
		span.RecordError(err)
		zap.L().Warn("message saved; its turn could not be read back, the caller's turn stands",
			zap.String("session_id", sessionID), zap.Int64("seq", seq), zap.Error(err))
	} else {
		msg.Turn = turn
		msg.SessionContext = types.SessionContext(kind)
	}

	span.SetAttribute("tokens", fmt.Sprintf("%d", msg.TokenCount))
	span.SetAttribute("cost_usd", fmt.Sprintf("%.4f", msg.CostUSD))
	return nil
}

// LoadMessages loads all messages for a session.
func (s *SessionStore) LoadMessages(ctx context.Context, sessionID string) ([]Message, error) {
	ctx, span := s.tracer.StartSpan(ctx, "session_store.load_messages")
	defer s.tracer.EndSpan(span)
	span.SetAttribute("session_id", sessionID)

	if owned, err := s.ownsSession(ctx, sessionID); err != nil {
		return nil, err
	} else if !owned {
		return nil, nil // unowned reads as missing by design
	}

	s.mu.RLock()
	defer s.mu.RUnlock()

	messages, err := s.loadMessagesLocked(ctx, sessionID)
	if err != nil {
		span.RecordError(err)
		return nil, err
	}

	span.SetAttribute("message_count", fmt.Sprintf("%d", len(messages)))
	return messages, nil
}

// loadMessagesLocked is the lock-free implementation of LoadMessages.
// The caller MUST hold s.mu.RLock (or s.mu.Lock) before calling this method.
// This avoids re-entrant RLock deadlocks when called from methods that already hold the lock
// (e.g., LoadSession).
func (s *SessionStore) loadMessagesLocked(ctx context.Context, sessionID string) ([]Message, error) {
	// Folded rows are filtered at the database read (HLD §5.2 step 4) — they
	// are never loaded into memory at all; the summary stands in for them.
	// Replay order is the seq (messages.id), which also removes the old
	// equal-timestamp nondeterminism of timestamp ordering.
	// The owner predicate is defense in depth: callers guard first, but this
	// helper must not become a cross-user read if a future caller forgets.
	query := `
		SELECT id, role, content, tool_calls_json, tool_use_id, tool_result_json, session_context, agent_id, task_id, timestamp, token_count, cost_usd, input_tokens, output_tokens, cache_read_tokens, cache_create_tokens, model, effort, cache_create_1h_tokens, cache_create_5m_tokens, thinking_tokens, thinking_content, stop_reason, evicted, folded, turn
		FROM messages
		WHERE session_id = ? AND folded = 0
		AND EXISTS (SELECT 1 FROM sessions WHERE id = messages.session_id AND user_id = ?)
		ORDER BY id ASC
	`

	rows, err := s.db.QueryContext(ctx, query, sessionID, storeUserID(ctx))
	if err != nil {
		return nil, fmt.Errorf("failed to query messages: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var messages []Message
	for rows.Next() {
		var msg Message
		var msgID int64
		var toolCallsJSON, toolUseID, toolResultJSON *string
		var sessionContext, agentID, taskID sql.NullString
		var timestamp int64
		var evicted, folded int

		err := rows.Scan(
			&msgID,
			&msg.Role,
			&msg.Content,
			&toolCallsJSON,
			&toolUseID,
			&toolResultJSON,
			&sessionContext,
			&agentID,
			&taskID,
			&timestamp,
			&msg.TokenCount,
			&msg.CostUSD,
			&msg.InputTokens,
			&msg.OutputTokens,
			&msg.CacheReadTokens,
			&msg.CacheCreateTokens,
			&msg.Model,
			&msg.Effort,
			&msg.CacheCreate1hTokens,
			&msg.CacheCreate5mTokens,
			&msg.ThinkingTokens,
			&msg.Thinking,
			&msg.StopReason,
			&evicted,
			&folded,
			&msg.Turn,
		)
		msg.Evicted = evicted != 0
		msg.Folded = folded != 0

		// Populate session_context from nullable database value
		if sessionContext.Valid {
			msg.SessionContext = types.SessionContext(sessionContext.String)
		} else {
			msg.SessionContext = types.SessionContextDirect // Default
		}

		// Populate agent_id from nullable database value (backward compatible)
		if agentID.Valid {
			msg.AgentID = agentID.String
		}
		// task_id is NULL for any message written outside a claimed task, which
		// is the common case.
		if taskID.Valid {
			msg.TaskID = taskID.String
		}
		// Messages carry no user_id column in SQLite; the owner predicate
		// above guarantees these rows belong to the context identity.
		msg.UserID = storeUserID(ctx)
		if err != nil {
			return nil, fmt.Errorf("failed to scan message: %w", err)
		}

		// Convert integer ID to string
		msg.ID = fmt.Sprintf("%d", msgID)
		msg.Timestamp = time.Unix(timestamp, 0)

		// Deserialize tool calls
		if toolCallsJSON != nil {
			if err := json.Unmarshal([]byte(*toolCallsJSON), &msg.ToolCalls); err != nil {
				return nil, fmt.Errorf("failed to unmarshal tool calls: %w", err)
			}
		}

		// Load tool_use_id
		if toolUseID != nil {
			msg.ToolUseID = *toolUseID
		}

		// Deserialize tool result
		if toolResultJSON != nil {
			if err := json.Unmarshal([]byte(*toolResultJSON), &msg.ToolResult); err != nil {
				return nil, fmt.Errorf("failed to unmarshal tool result: %w", err)
			}
		}

		messages = append(messages, msg)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("error iterating messages: %w", err)
	}

	return messages, nil
}

var _ CostStorage = (*SessionStore)(nil)

// SessionCost implements CostStorage: the sum of what every message of the
// session cost, the ones relief folded away included.
func (s *SessionStore) SessionCost(ctx context.Context, sessionID string) (float64, error) {
	ctx, span := s.tracer.StartSpan(ctx, "session_store.session_cost")
	defer s.tracer.EndSpan(span)
	span.SetAttribute("session_id", sessionID)

	if owned, err := s.ownsSession(ctx, sessionID); err != nil {
		return 0, err
	} else if !owned {
		return 0, nil // unowned reads as missing by design
	}

	s.mu.RLock()
	defer s.mu.RUnlock()

	var total float64
	err := s.db.QueryRowContext(ctx,
		`SELECT COALESCE(SUM(cost_usd), 0) FROM messages WHERE session_id = ?`, sessionID).Scan(&total)
	if err != nil {
		return 0, fmt.Errorf("failed to sum the session's cost: %w", err)
	}
	return total, nil
}

// ListMessagesBySeqRange is the by-seq span read backing recall (HLD §6):
// rows lo..hi inclusive for one session, seq (messages.id) ascending. Folded
// rows are included — a summary-cited span is exactly what recall retrieves.
func (s *SessionStore) ListMessagesBySeqRange(ctx context.Context, sessionID string, lo, hi int64) ([]Message, error) {
	ctx, span := s.tracer.StartSpan(ctx, "session_store.list_messages_by_seq_range")
	defer s.tracer.EndSpan(span)
	span.SetAttribute("session_id", sessionID)

	if owned, err := s.ownsSession(ctx, sessionID); err != nil {
		return nil, err
	} else if !owned {
		return nil, nil // unowned reads as missing by design
	}

	s.mu.RLock()
	defer s.mu.RUnlock()

	query := `
		SELECT id, role, content, tool_calls_json, tool_use_id, tool_result_json, session_context, agent_id, timestamp, token_count, cost_usd, input_tokens, output_tokens, cache_read_tokens, cache_create_tokens, model, effort, cache_create_1h_tokens, cache_create_5m_tokens, thinking_tokens, thinking_content, stop_reason, evicted, folded, turn
		FROM messages
		WHERE session_id = ? AND id BETWEEN ? AND ?
		ORDER BY id ASC
	`

	rows, err := s.db.QueryContext(ctx, query, sessionID, lo, hi)
	if err != nil {
		span.RecordError(err)
		return nil, fmt.Errorf("failed to query message span: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var messages []Message
	for rows.Next() {
		var msg Message
		var msgID int64
		var toolCallsJSON, toolUseID, toolResultJSON *string
		var sessionContext, agentID sql.NullString
		var timestamp int64
		var evicted, folded int

		if err := rows.Scan(
			&msgID,
			&msg.Role,
			&msg.Content,
			&toolCallsJSON,
			&toolUseID,
			&toolResultJSON,
			&sessionContext,
			&agentID,
			&timestamp,
			&msg.TokenCount,
			&msg.CostUSD,
			&msg.InputTokens,
			&msg.OutputTokens,
			&msg.CacheReadTokens,
			&msg.CacheCreateTokens,
			&msg.Model,
			&msg.Effort,
			&msg.CacheCreate1hTokens,
			&msg.CacheCreate5mTokens,
			&msg.ThinkingTokens,
			&msg.Thinking,
			&msg.StopReason,
			&evicted,
			&folded,
			&msg.Turn,
		); err != nil {
			span.RecordError(err)
			return nil, fmt.Errorf("failed to scan message: %w", err)
		}
		msg.Evicted = evicted != 0
		msg.Folded = folded != 0
		msg.ID = fmt.Sprintf("%d", msgID)
		msg.Timestamp = time.Unix(timestamp, 0)
		if sessionContext.Valid {
			msg.SessionContext = types.SessionContext(sessionContext.String)
		} else {
			msg.SessionContext = types.SessionContextDirect
		}
		if agentID.Valid {
			msg.AgentID = agentID.String
		}
		if toolCallsJSON != nil {
			if err := json.Unmarshal([]byte(*toolCallsJSON), &msg.ToolCalls); err != nil {
				return nil, fmt.Errorf("failed to unmarshal tool calls: %w", err)
			}
		}
		if toolUseID != nil {
			msg.ToolUseID = *toolUseID
		}
		if toolResultJSON != nil {
			if err := json.Unmarshal([]byte(*toolResultJSON), &msg.ToolResult); err != nil {
				return nil, fmt.Errorf("failed to unmarshal tool result: %w", err)
			}
		}
		messages = append(messages, msg)
	}

	if err := rows.Err(); err != nil {
		span.RecordError(err)
		return nil, fmt.Errorf("error iterating message span: %w", err)
	}

	span.SetAttribute("message_count", fmt.Sprintf("%d", len(messages)))
	return messages, nil
}

// LoadAgentSessions loads all sessions for a given agent.
// Returns sessions where agent_id matches the provided agentID.
func (s *SessionStore) LoadAgentSessions(ctx context.Context, agentID string) ([]string, error) {
	ctx, span := s.tracer.StartSpan(ctx, "session_store.load_agent_sessions")
	defer s.tracer.EndSpan(span)
	span.SetAttribute("agent_id", agentID)

	s.mu.RLock()
	defer s.mu.RUnlock()

	query := `
		SELECT id
		FROM sessions
		WHERE agent_id = ? AND user_id = ?
		ORDER BY updated_at DESC
	`

	rows, err := s.db.QueryContext(ctx, query, agentID, storeUserID(ctx))
	if err != nil {
		span.RecordError(err)
		return nil, fmt.Errorf("failed to query agent sessions: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var sessionIDs []string
	for rows.Next() {
		var sessionID string
		if err := rows.Scan(&sessionID); err != nil {
			span.RecordError(err)
			return nil, fmt.Errorf("failed to scan session ID: %w", err)
		}
		sessionIDs = append(sessionIDs, sessionID)
	}

	if err := rows.Err(); err != nil {
		span.RecordError(err)
		return nil, fmt.Errorf("error iterating sessions: %w", err)
	}

	span.SetAttribute("session_count", fmt.Sprintf("%d", len(sessionIDs)))
	return sessionIDs, nil
}

// LoadMessagesForAgent loads all messages for an agent across all its sessions.
// This includes messages from:
// - All sessions owned by this agent (agent_id = agentID)
// - Parent sessions (if agent has coordinator parent)
// Filters by session_context to include only relevant messages (coordinator, shared).
func (s *SessionStore) LoadMessagesForAgent(ctx context.Context, agentID string) ([]Message, error) {
	ctx, span := s.tracer.StartSpan(ctx, "session_store.load_messages_for_agent")
	defer s.tracer.EndSpan(span)
	span.SetAttribute("agent_id", agentID)

	s.mu.RLock()
	defer s.mu.RUnlock()

	// Query gets messages from:
	// 1. All sessions owned by this agent (all contexts)
	// 2. Parent sessions of sessions owned by this agent (coordinator, shared only)
	query := `
		SELECT DISTINCT m.id, m.role, m.content, m.tool_calls_json, m.tool_use_id,
		       m.tool_result_json, m.session_context, m.agent_id, m.timestamp, m.token_count, m.cost_usd,
		       m.input_tokens, m.output_tokens, m.cache_read_tokens, m.cache_create_tokens, m.model, m.effort, m.cache_create_1h_tokens, m.cache_create_5m_tokens, m.thinking_tokens, m.thinking_content, m.stop_reason,
		       m.evicted, m.turn, m.session_id
		FROM messages m
		WHERE m.folded = 0
		-- Every returned message must live in a session the caller owns: the
		-- branch subqueries scope the agent's own sessions, but a hostile
		-- parent_session_id link could otherwise pull a foreign parent's rows.
		AND m.session_id IN (SELECT id FROM sessions WHERE user_id = ?)
		AND ((
			-- Messages from sessions owned by this agent (all contexts)
			m.session_id IN (SELECT id FROM sessions WHERE agent_id = ? AND user_id = ?)
		) OR (
			-- Messages from parent sessions (coordinator and shared only)
			m.session_id IN (
				SELECT parent_session_id FROM sessions
				WHERE agent_id = ? AND parent_session_id IS NOT NULL AND user_id = ?
			)
			AND m.session_context IN ('coordinator', 'shared')
		))
		ORDER BY m.timestamp ASC, m.id ASC
	`

	uid := storeUserID(ctx)
	rows, err := s.db.QueryContext(ctx, query, uid, agentID, uid, agentID, uid)
	if err != nil {
		span.RecordError(err)
		return nil, fmt.Errorf("failed to query agent messages: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var messages []Message
	for rows.Next() {
		var msg Message
		var msgID int64
		var sessionID string
		var toolCallsJSON, toolUseID, toolResultJSON *string
		var sessionContext, agentID sql.NullString
		var timestamp int64
		var evicted int

		err := rows.Scan(
			&msgID,
			&msg.Role,
			&msg.Content,
			&toolCallsJSON,
			&toolUseID,
			&toolResultJSON,
			&sessionContext,
			&agentID,
			&timestamp,
			&msg.TokenCount,
			&msg.CostUSD,
			&msg.InputTokens,
			&msg.OutputTokens,
			&msg.CacheReadTokens,
			&msg.CacheCreateTokens,
			&msg.Model,
			&msg.Effort,
			&msg.CacheCreate1hTokens,
			&msg.CacheCreate5mTokens,
			&msg.ThinkingTokens,
			&msg.Thinking,
			&msg.StopReason,
			&evicted,
			&msg.Turn,
			&sessionID,
		)
		if err != nil {
			span.RecordError(err)
			return nil, fmt.Errorf("failed to scan message: %w", err)
		}
		msg.Evicted = evicted != 0

		// Populate fields
		msg.ID = fmt.Sprintf("%d", msgID)
		msg.Timestamp = time.Unix(timestamp, 0)

		if sessionContext.Valid {
			msg.SessionContext = types.SessionContext(sessionContext.String)
		} else {
			msg.SessionContext = types.SessionContextDirect
		}

		// Populate agent_id from nullable database value (backward compatible)
		if agentID.Valid {
			msg.AgentID = agentID.String
		}

		// Deserialize tool calls
		if toolCallsJSON != nil {
			if err := json.Unmarshal([]byte(*toolCallsJSON), &msg.ToolCalls); err != nil {
				span.RecordError(err)
				return nil, fmt.Errorf("failed to unmarshal tool calls: %w", err)
			}
		}

		// Load tool_use_id
		if toolUseID != nil {
			msg.ToolUseID = *toolUseID
		}

		// Deserialize tool result
		if toolResultJSON != nil {
			if err := json.Unmarshal([]byte(*toolResultJSON), &msg.ToolResult); err != nil {
				span.RecordError(err)
				return nil, fmt.Errorf("failed to unmarshal tool result: %w", err)
			}
		}

		messages = append(messages, msg)
	}

	if err := rows.Err(); err != nil {
		span.RecordError(err)
		return nil, fmt.Errorf("error iterating messages: %w", err)
	}

	span.SetAttribute("message_count", fmt.Sprintf("%d", len(messages)))
	return messages, nil
}

// LoadMessagesFromParentSession loads messages from the parent session of a given session.
// This is used by sub-agents to see coordinator instructions.
// Returns empty slice if session has no parent.
func (s *SessionStore) LoadMessagesFromParentSession(ctx context.Context, sessionID string) ([]Message, error) {
	ctx, span := s.tracer.StartSpan(ctx, "session_store.load_messages_from_parent")
	defer s.tracer.EndSpan(span)
	span.SetAttribute("session_id", sessionID)

	if owned, err := s.ownsSession(ctx, sessionID); err != nil {
		return nil, err
	} else if !owned {
		return nil, nil // unowned reads as missing by design
	}

	s.mu.RLock()
	defer s.mu.RUnlock()

	// First, get the parent_session_id. The parent must belong to the same
	// owner: parent_session_id is caller-supplied at save time, so a hostile
	// child linked to a foreign parent must read as parentless, not leak the
	// parent's conversation (mirrors the postgres store).
	var parentSessionID sql.NullString
	err := s.db.QueryRowContext(ctx, `
		SELECT c.parent_session_id FROM sessions c
		WHERE c.id = ? AND c.user_id = ?
		AND (c.parent_session_id IS NULL OR EXISTS (
			SELECT 1 FROM sessions p WHERE p.id = c.parent_session_id AND p.user_id = c.user_id
		))`, sessionID, storeUserID(ctx)).
		Scan(&parentSessionID)
	if err != nil {
		if err == sql.ErrNoRows {
			span.SetAttribute("has_parent", "false")
			return []Message{}, nil // No parent session
		}
		span.RecordError(err)
		return nil, fmt.Errorf("failed to query parent session: %w", err)
	}

	if !parentSessionID.Valid {
		span.SetAttribute("has_parent", "false")
		return []Message{}, nil // No parent session
	}

	span.SetAttribute("parent_session_id", parentSessionID.String)
	span.SetAttribute("has_parent", "true")

	// Load messages from parent session that are relevant to sub-agents. The
	// owner predicate repeats here as defense in depth on the read itself.
	query := `
		SELECT id, role, content, tool_calls_json, tool_use_id, tool_result_json,
		       session_context, agent_id, timestamp, token_count, cost_usd,
		       input_tokens, output_tokens, cache_read_tokens, cache_create_tokens, model, effort, cache_create_1h_tokens, cache_create_5m_tokens, thinking_tokens, thinking_content, stop_reason, evicted, turn
		FROM messages
		WHERE session_id = ? AND folded = 0
		AND session_context IN ('coordinator', 'shared')
		AND EXISTS (SELECT 1 FROM sessions WHERE id = messages.session_id AND user_id = ?)
		ORDER BY timestamp ASC, id ASC
	`

	rows, err := s.db.QueryContext(ctx, query, parentSessionID.String, storeUserID(ctx))
	if err != nil {
		span.RecordError(err)
		return nil, fmt.Errorf("failed to query parent messages: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var messages []Message
	for rows.Next() {
		var msg Message
		var msgID int64
		var toolCallsJSON, toolUseID, toolResultJSON *string
		var sessionContext, agentID sql.NullString
		var timestamp int64
		var evicted int

		err := rows.Scan(
			&msgID,
			&msg.Role,
			&msg.Content,
			&toolCallsJSON,
			&toolUseID,
			&toolResultJSON,
			&sessionContext,
			&agentID,
			&timestamp,
			&msg.TokenCount,
			&msg.CostUSD,
			&msg.InputTokens,
			&msg.OutputTokens,
			&msg.CacheReadTokens,
			&msg.CacheCreateTokens,
			&msg.Model,
			&msg.Effort,
			&msg.CacheCreate1hTokens,
			&msg.CacheCreate5mTokens,
			&msg.ThinkingTokens,
			&msg.Thinking,
			&msg.StopReason,
			&evicted,
			&msg.Turn,
		)
		if err != nil {
			span.RecordError(err)
			return nil, fmt.Errorf("failed to scan parent message: %w", err)
		}
		msg.Evicted = evicted != 0

		// Populate fields
		msg.ID = fmt.Sprintf("%d", msgID)
		msg.Timestamp = time.Unix(timestamp, 0)

		if sessionContext.Valid {
			msg.SessionContext = types.SessionContext(sessionContext.String)
		} else {
			msg.SessionContext = types.SessionContextDirect
		}

		// Populate agent_id from nullable database value (backward compatible)
		if agentID.Valid {
			msg.AgentID = agentID.String
		}

		// Deserialize tool calls
		if toolCallsJSON != nil {
			if err := json.Unmarshal([]byte(*toolCallsJSON), &msg.ToolCalls); err != nil {
				span.RecordError(err)
				return nil, fmt.Errorf("failed to unmarshal tool calls: %w", err)
			}
		}

		// Load tool_use_id
		if toolUseID != nil {
			msg.ToolUseID = *toolUseID
		}

		// Deserialize tool result
		if toolResultJSON != nil {
			if err := json.Unmarshal([]byte(*toolResultJSON), &msg.ToolResult); err != nil {
				span.RecordError(err)
				return nil, fmt.Errorf("failed to unmarshal tool result: %w", err)
			}
		}

		messages = append(messages, msg)
	}

	if err := rows.Err(); err != nil {
		span.RecordError(err)
		return nil, fmt.Errorf("error iterating parent messages: %w", err)
	}

	span.SetAttribute("message_count", fmt.Sprintf("%d", len(messages)))
	return messages, nil
}

// SaveToolExecution persists a tool execution to the database.
func (s *SessionStore) SaveToolExecution(ctx context.Context, sessionID string, exec ToolExecution) error {
	ctx, span := s.tracer.StartSpan(ctx, "session_store.save_tool_execution")
	defer s.tracer.EndSpan(span)
	span.SetAttribute("session_id", sessionID)
	span.SetAttribute("tool_name", exec.ToolName)

	if err := s.requireOwnedSession(ctx, sessionID); err != nil {
		return err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	// Serialize input
	inputJSON, err := json.Marshal(exec.Input)
	if err != nil {
		span.RecordError(err)
		return fmt.Errorf("failed to marshal input: %w", err)
	}

	// Serialize result
	var resultJSON *string
	if exec.Result != nil {
		data, err := json.Marshal(exec.Result)
		if err != nil {
			span.RecordError(err)
			return fmt.Errorf("failed to marshal result: %w", err)
		}
		jsonStr := string(data)
		resultJSON = &jsonStr
	}

	// Error message - check both Go error and result.Error
	var errMsg *string
	if exec.Error != nil {
		msg := exec.Error.Error()
		errMsg = &msg
	} else if exec.Result != nil && !exec.Result.Success && exec.Result.Error != nil {
		// MCP tools can fail without Go error - extract from result.Error
		msg := fmt.Sprintf("%s: %s", exec.Result.Error.Code, exec.Result.Error.Message)
		errMsg = &msg
	}

	// Execution time
	var execTimeMs *int64
	if exec.Result != nil {
		execTimeMs = &exec.Result.ExecutionTimeMs
	}

	// Audit decision — NULL unless an audit binding matched this call (SC-004:
	// only non-empty rows count as audit records).
	var admissionDecision *string
	if exec.AdmissionDecision != "" {
		admissionDecision = &exec.AdmissionDecision
	}

	query := `
		INSERT INTO tool_executions (session_id, tool_name, input_json, result_json, error, execution_time_ms, admission_decision, timestamp)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)
	`

	_, err = s.db.ExecContext(ctx, query,
		sessionID,
		exec.ToolName,
		string(inputJSON),
		resultJSON,
		errMsg,
		execTimeMs,
		admissionDecision,
		time.Now().Unix(),
	)

	if err != nil {
		span.RecordError(err)
		return fmt.Errorf("failed to save tool execution: %w", err)
	}

	if execTimeMs != nil {
		span.SetAttribute("execution_time_ms", fmt.Sprintf("%d", *execTimeMs))
	}
	// Success requires both no Go error AND result.Success == true
	success := exec.Error == nil && (exec.Result == nil || exec.Result.Success)
	span.SetAttribute("success", fmt.Sprintf("%t", success))
	return nil
}

// DeleteSession removes a session and all its associated data.
func (s *SessionStore) DeleteSession(ctx context.Context, sessionID string) error {
	ctx, span := s.tracer.StartSpan(ctx, "session_store.delete_session")
	defer s.tracer.EndSpan(span)
	span.SetAttribute("session_id", sessionID)

	s.mu.Lock()
	// CASCADE delete will remove messages, tool executions, and artifacts.
	// The owner predicate makes cross-user deletion a silent no-op.
	res, err := s.db.ExecContext(ctx, "DELETE FROM sessions WHERE id = ? AND user_id = ?", sessionID, storeUserID(ctx))
	if err != nil {
		s.mu.Unlock()
		span.RecordError(err)
		return fmt.Errorf("failed to delete session: %w", err)
	}
	// Filesystem cleanup and hooks fire only when an owned row was actually
	// deleted — otherwise a caller who merely knows a foreign session ID
	// would erase its artifact directory as a side effect of a no-op.
	if n, raErr := res.RowsAffected(); raErr == nil && n == 0 {
		s.mu.Unlock()
		span.SetAttribute("deleted", "false")
		return nil
	}

	// Copy hooks to avoid holding lock during callback execution
	hooks := make([]SessionCleanupHook, len(s.cleanupHooks))
	copy(hooks, s.cleanupHooks)
	s.mu.Unlock()

	// Clean up session artifact directory from filesystem
	// Database CASCADE handles artifact table rows
	loomDataDir := config.GetLoomDataDir()
	if loomDataDir != "" {
		sessionDir := filepath.Join(loomDataDir, "artifacts", "sessions", sessionID)
		if err := os.RemoveAll(sessionDir); err != nil {
			// Log error but don't fail deletion - database cleanup succeeded
			span.SetAttribute("artifact_cleanup_error", err.Error())
		} else {
			span.SetAttribute("artifact_directory_removed", sessionDir)
		}
	}

	// Execute cleanup hooks after successful deletion
	// These run outside the lock to prevent deadlocks and improve concurrency
	for _, hook := range hooks {
		hook(ctx, sessionID)
	}

	return nil
}

// ListSessions returns all session IDs.
func (s *SessionStore) ListSessions(ctx context.Context) ([]string, error) {
	ctx, span := s.tracer.StartSpan(ctx, "session_store.list_sessions")
	defer s.tracer.EndSpan(span)

	s.mu.RLock()
	defer s.mu.RUnlock()

	rows, err := s.db.QueryContext(ctx, "SELECT id FROM sessions WHERE user_id = ? ORDER BY updated_at DESC", storeUserID(ctx))
	if err != nil {
		span.RecordError(err)
		return nil, fmt.Errorf("failed to query sessions: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var sessionIDs []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			span.RecordError(err)
			return nil, fmt.Errorf("failed to scan session ID: %w", err)
		}
		sessionIDs = append(sessionIDs, id)
	}

	if err := rows.Err(); err != nil {
		span.RecordError(err)
		return nil, fmt.Errorf("error iterating sessions: %w", err)
	}

	span.SetAttribute("session_count", fmt.Sprintf("%d", len(sessionIDs)))
	return sessionIDs, nil
}

// FoldMessages writes summary version n (snapshot_type='fold', content = JSON
// {"n","text"}) and sets the region's folded flags in ONE transaction (HLD
// §5.4.6) — never a fold that evaporates on reload.
func (s *SessionStore) FoldMessages(ctx context.Context, sessionID string, seqs []int64, n int, text string) error {
	ctx, span := s.tracer.StartSpan(ctx, "session_store.fold_messages")
	defer s.tracer.EndSpan(span)
	span.SetAttribute("session_id", sessionID)
	span.SetAttribute("version", fmt.Sprintf("%d", n))

	if err := s.requireOwnedSession(ctx, sessionID); err != nil {
		return err
	}

	// Inside WriteAtomically the fold is part of that transaction, which
	// holds the store lock and commits or rolls back for it.
	tx := s.carriedTx(ctx)
	joined := tx != nil
	if !joined {
		s.mu.Lock()
		defer s.mu.Unlock()

		var err error
		tx, err = s.db.BeginTx(ctx, nil)
		if err != nil {
			span.RecordError(err)
			return fmt.Errorf("failed to begin fold transaction: %w", err)
		}
		defer func() { _ = tx.Rollback() }()
	}

	// The fold records the turn it is made in and the rows it folds, so a
	// rewind of that turn can remove it and restore what it folded.
	var turn int64
	if err := tx.QueryRowContext(ctx,
		"SELECT COALESCE(MAX(turn), 0) FROM messages WHERE session_id = ?", sessionID).Scan(&turn); err != nil {
		span.RecordError(err)
		return fmt.Errorf("failed to read the fold's turn: %w", err)
	}
	content, err := EncodeFoldRecord(n, text, seqs, turn)
	if err != nil {
		span.RecordError(err)
		return fmt.Errorf("failed to marshal fold snapshot: %w", err)
	}

	if _, err := tx.ExecContext(ctx,
		`INSERT INTO memory_snapshots (session_id, snapshot_type, content, token_count, created_at)
		 VALUES (?, 'fold', ?, ?, ?)`,
		sessionID, content, tokenFigure(len(text)), time.Now().Unix(),
	); err != nil {
		span.RecordError(err)
		return fmt.Errorf("failed to insert fold snapshot: %w", err)
	}

	if len(seqs) > 0 {
		query, args := seqUpdateQuery("UPDATE messages SET folded = 1 WHERE session_id = ? AND id IN", sessionID, seqs)
		if _, err := tx.ExecContext(ctx, query, args...); err != nil {
			span.RecordError(err)
			return fmt.Errorf("failed to set folded flags: %w", err)
		}
	}

	if !joined {
		if err := tx.Commit(); err != nil {
			span.RecordError(err)
			return fmt.Errorf("failed to commit fold transaction: %w", err)
		}
	}
	span.SetAttribute("rows", fmt.Sprintf("%d", len(seqs)))
	return nil
}

var _ ResultRewriter = (*SessionStore)(nil)

// RewriteToolResults implements ResultRewriter: the given tool rows of an owned
// session take content, in one statement.
func (s *SessionStore) RewriteToolResults(ctx context.Context, sessionID string, seqs []int64, content string) error {
	ctx, span := s.tracer.StartSpan(ctx, "session_store.rewrite_tool_results")
	defer s.tracer.EndSpan(span)
	span.SetAttribute("session_id", sessionID)
	if len(seqs) == 0 {
		return nil
	}
	if err := s.requireOwnedSession(ctx, sessionID); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	query, args := seqUpdateQuery("UPDATE messages SET content = ?, tool_result_json = NULL WHERE role = 'tool' AND session_id = ? AND id IN", sessionID, seqs)
	args = append([]interface{}{content}, args...)
	res, err := s.db.ExecContext(ctx, query, args...)
	if err != nil {
		span.RecordError(err)
		return fmt.Errorf("failed to rewrite tool results: %w", err)
	}
	if n, raErr := res.RowsAffected(); raErr == nil && n == 0 {
		return fmt.Errorf("%w: session %s, %d rows named", ErrNoToolResultsRewritten, sessionID, len(seqs))
	}
	return nil
}

var _ RowUsageAdder = (*SessionStore)(nil)

// AddRowUsage implements RowUsageAdder: the row seq of an owned session gets
// u's cost, total, output and thinking tokens added, in one statement. A row
// that is not there is an error, so the caller knows the amount is on no row.
func (s *SessionStore) AddRowUsage(ctx context.Context, sessionID string, seq int64, u Usage) error {
	ctx, span := s.tracer.StartSpan(ctx, "session_store.add_row_usage")
	defer s.tracer.EndSpan(span)
	span.SetAttribute("session_id", sessionID)
	if err := s.requireOwnedSession(ctx, sessionID); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	res, err := s.db.ExecContext(ctx,
		`UPDATE messages SET cost_usd = COALESCE(cost_usd, 0) + ?, token_count = COALESCE(token_count, 0) + ?,
		 output_tokens = output_tokens + ?, thinking_tokens = thinking_tokens + ?
		 WHERE session_id = ? AND id = ?`,
		u.CostUSD, u.TotalTokens, u.OutputTokens, u.ThinkingTokens, sessionID, seq)
	if err != nil {
		span.RecordError(err)
		return fmt.Errorf("failed to add usage to row %d: %w", seq, err)
	}
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		return fmt.Errorf("add usage: row %d of session %s not found", seq, sessionID)
	}
	return nil
}

// seqUpdateQuery builds "prefix (?, ?, …)" with sessionID + seqs as args.
func seqUpdateQuery(prefix, sessionID string, seqs []int64) (string, []interface{}) {
	placeholders := make([]string, len(seqs))
	args := make([]interface{}, 0, len(seqs)+1)
	args = append(args, sessionID)
	for i, seq := range seqs {
		placeholders[i] = "?"
		args = append(args, seq)
	}
	return prefix + " (" + strings.Join(placeholders, ", ") + ")", args
}

// SaveMemorySnapshot persists a memory snapshot (L2 summary) to the database.
// This is used by the swap layer to archive L2 summaries when they exceed the token limit.
func (s *SessionStore) SaveMemorySnapshot(ctx context.Context, sessionID, snapshotType, content string, tokenCount int) error {
	ctx, span := s.tracer.StartSpan(ctx, "session_store.save_memory_snapshot")
	defer s.tracer.EndSpan(span)
	span.SetAttribute("session_id", sessionID)
	span.SetAttribute("snapshot_type", snapshotType)
	span.SetAttribute("token_count", fmt.Sprintf("%d", tokenCount))

	if err := s.requireOwnedSession(ctx, sessionID); err != nil {
		return err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	query := `
		INSERT INTO memory_snapshots (session_id, snapshot_type, content, token_count, created_at)
		VALUES (?, ?, ?, ?, ?)
	`

	_, err := s.db.ExecContext(ctx, query,
		sessionID,
		snapshotType,
		content,
		tokenCount,
		time.Now().Unix(),
	)

	if err != nil {
		span.RecordError(err)
		return fmt.Errorf("failed to save memory snapshot: %w", err)
	}

	span.SetAttribute("content_length", fmt.Sprintf("%d", len(content)))
	return nil
}

// MemorySnapshot represents a saved memory snapshot (e.g., L2 summary).
type MemorySnapshot struct {
	ID           int
	SessionID    string
	SnapshotType string
	Content      string
	TokenCount   int
	CreatedAt    time.Time
}

// LoadMemorySnapshots retrieves memory snapshots for a session.
// Returns snapshots in chronological order (oldest first).
// Limit controls the maximum number of snapshots to return (0 = all).
func (s *SessionStore) LoadMemorySnapshots(ctx context.Context, sessionID string, snapshotType string, limit int) ([]MemorySnapshot, error) {
	ctx, span := s.tracer.StartSpan(ctx, "session_store.load_memory_snapshots")
	defer s.tracer.EndSpan(span)
	span.SetAttribute("session_id", sessionID)
	span.SetAttribute("snapshot_type", snapshotType)

	if owned, err := s.ownsSession(ctx, sessionID); err != nil {
		return nil, err
	} else if !owned {
		return nil, nil // unowned reads as missing by design
	}

	s.mu.RLock()
	defer s.mu.RUnlock()

	query := `
		SELECT id, session_id, snapshot_type, content, token_count, created_at
		FROM memory_snapshots
		WHERE session_id = ? AND snapshot_type = ?
		ORDER BY created_at ASC
	`

	// Add LIMIT clause if specified
	if limit > 0 {
		query += fmt.Sprintf(" LIMIT %d", limit)
	}

	rows, err := s.db.QueryContext(ctx, query, sessionID, snapshotType)
	if err != nil {
		span.RecordError(err)
		return nil, fmt.Errorf("failed to query memory snapshots: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var snapshots []MemorySnapshot
	for rows.Next() {
		var snapshot MemorySnapshot
		var createdAt int64

		err := rows.Scan(
			&snapshot.ID,
			&snapshot.SessionID,
			&snapshot.SnapshotType,
			&snapshot.Content,
			&snapshot.TokenCount,
			&createdAt,
		)
		if err != nil {
			span.RecordError(err)
			return nil, fmt.Errorf("failed to scan memory snapshot: %w", err)
		}

		snapshot.CreatedAt = time.Unix(createdAt, 0)
		snapshots = append(snapshots, snapshot)
	}

	if err := rows.Err(); err != nil {
		span.RecordError(err)
		return nil, fmt.Errorf("error iterating memory snapshots: %w", err)
	}

	span.SetAttribute("snapshot_count", fmt.Sprintf("%d", len(snapshots)))
	return snapshots, nil
}

// Close closes the database connection.
func (s *SessionStore) Close() error {
	return s.db.Close()
}

// RegisterCleanupHook registers a callback to be invoked when sessions are deleted.
// This enables decoupled cleanup operations (e.g., releasing shared memory references)
// without tight coupling between SessionStore and other components.
// Thread-safe: Can be called from multiple goroutines.
func (s *SessionStore) RegisterCleanupHook(hook SessionCleanupHook) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cleanupHooks = append(s.cleanupHooks, hook)
}

// GetStats returns database statistics for monitoring.
func (s *SessionStore) GetStats(ctx context.Context) (*Stats, error) {
	ctx, span := s.tracer.StartSpan(ctx, "session_store.get_stats")
	defer s.tracer.EndSpan(span)

	s.mu.RLock()
	defer s.mu.RUnlock()

	stats := &Stats{}

	// Every aggregate is scoped to the caller's own sessions: stats are a
	// per-tenant view, and global counts/costs would leak another user's
	// activity volume (the postgres twin scopes the same way).
	uid := storeUserID(ctx)

	// Count sessions
	err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM sessions WHERE user_id = ?", uid).Scan(&stats.SessionCount)
	if err != nil {
		span.RecordError(err)
		return nil, err
	}

	// Count messages
	err = s.db.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM messages WHERE session_id IN (SELECT id FROM sessions WHERE user_id = ?)", uid).
		Scan(&stats.MessageCount)
	if err != nil {
		span.RecordError(err)
		return nil, err
	}

	// Count tool executions
	err = s.db.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM tool_executions WHERE session_id IN (SELECT id FROM sessions WHERE user_id = ?)", uid).
		Scan(&stats.ToolExecutionCount)
	if err != nil {
		span.RecordError(err)
		return nil, err
	}

	// Sum costs
	err = s.db.QueryRowContext(ctx, "SELECT COALESCE(SUM(total_cost_usd), 0) FROM sessions WHERE user_id = ?", uid).Scan(&stats.TotalCostUSD)
	if err != nil {
		span.RecordError(err)
		return nil, err
	}

	// Sum tokens
	err = s.db.QueryRowContext(ctx, "SELECT COALESCE(SUM(total_tokens), 0) FROM sessions WHERE user_id = ?", uid).Scan(&stats.TotalTokens)
	if err != nil {
		span.RecordError(err)
		return nil, err
	}

	span.SetAttribute("sessions", fmt.Sprintf("%d", stats.SessionCount))
	span.SetAttribute("messages", fmt.Sprintf("%d", stats.MessageCount))
	span.SetAttribute("tool_executions", fmt.Sprintf("%d", stats.ToolExecutionCount))

	return stats, nil
}

// Stats holds database statistics.
type Stats struct {
	SessionCount       int
	MessageCount       int
	ToolExecutionCount int
	TotalCostUSD       float64
	TotalTokens        int
}

// backfillFTS5 populates the FTS5 index with existing messages.
// This is a one-time migration operation for databases created before FTS5 was added.
// Safe to run multiple times - only inserts if FTS5 is empty.
func (s *SessionStore) backfillFTS5(ctx context.Context) error {
	// Check if FTS5 already has data
	var count int
	if err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM messages_fts5").Scan(&count); err != nil {
		return fmt.Errorf("failed to check FTS5 count: %w", err)
	}

	if count > 0 {
		// Already backfilled
		return nil
	}

	// Backfill from messages table
	query := `
		INSERT INTO messages_fts5(message_id, session_id, role, content, timestamp)
		SELECT id, session_id, role, content, timestamp
		FROM messages
		WHERE content IS NOT NULL AND content != ''
	`

	_, err := s.db.ExecContext(ctx, query)
	if err != nil {
		return fmt.Errorf("failed to backfill FTS5: %w", err)
	}

	return nil
}

// SearchMessages searches message content using full-text search with BM25 ranking.
// For SQLite, this uses FTS5. For PostgreSQL, this uses tsvector/tsquery.
// Returns messages sorted by relevance (highest score first).
//
// Parameters:
//   - sessionID: Filter results to specific session (empty = all sessions)
//   - query: Natural language search query
//   - limit: Maximum number of results to return
//
// Returns messages ordered by relevance score.
func (s *SessionStore) SearchMessages(ctx context.Context, sessionID, query string, limit int) ([]Message, error) {
	ctx, span := s.tracer.StartSpan(ctx, "session_store.search_messages")
	defer s.tracer.EndSpan(span)

	span.SetAttribute("session_id", sessionID)
	span.SetAttribute("query", query)
	span.SetAttribute("limit", fmt.Sprintf("%d", limit))

	// Validate query - return empty results for invalid/empty queries
	if strings.TrimSpace(query) == "" {
		span.SetAttribute("query_validation", "empty_query")
		return []Message{}, nil
	}

	// Convert multi-word query to FTS5 OR query for semantic search
	// "SQL database optimization" -> "SQL OR database OR optimization"
	// This matches any document containing any of the search terms
	fts5Query := convertToFTS5Query(query)
	span.SetAttribute("fts5_query", fts5Query)

	s.mu.RLock()
	defer s.mu.RUnlock()

	// FTS5 MATCH query with BM25 ranking
	// bm25(messages_fts5) is FTS5's built-in BM25 ranking function (lower score = more relevant)
	// Note: FTS5 requires the actual table name in bm25(), not an alias
	var sqlQuery string
	var rows *sql.Rows
	var err error

	// Both branches scope results to sessions the caller owns: the FTS5 index
	// spans every user's messages, so an unscoped MATCH is a cross-user read.
	uid := storeUserID(ctx)
	if sessionID == "" {
		// Search across ALL sessions owned by the caller when sessionID is empty
		sqlQuery = `
			SELECT m.role, m.content, m.tool_calls_json,
			       m.tool_use_id, m.tool_result_json, m.timestamp, m.token_count, m.cost_usd,
			       m.input_tokens, m.output_tokens, m.cache_read_tokens, m.cache_create_tokens, m.model, m.effort, m.cache_create_1h_tokens, m.cache_create_5m_tokens, m.thinking_tokens, m.thinking_content, m.stop_reason
			FROM messages_fts5
			JOIN messages m ON messages_fts5.message_id = m.id
			JOIN sessions sess ON m.session_id = sess.id
			WHERE sess.user_id = ? AND messages_fts5.content MATCH ?
			ORDER BY bm25(messages_fts5)
			LIMIT ?
		`
		rows, err = s.db.QueryContext(ctx, sqlQuery, uid, fts5Query, limit)
	} else {
		// Search within specific session
		sqlQuery = `
			SELECT m.role, m.content, m.tool_calls_json,
			       m.tool_use_id, m.tool_result_json, m.timestamp, m.token_count, m.cost_usd,
			       m.input_tokens, m.output_tokens, m.cache_read_tokens, m.cache_create_tokens, m.model, m.effort, m.cache_create_1h_tokens, m.cache_create_5m_tokens, m.thinking_tokens, m.thinking_content, m.stop_reason
			FROM messages_fts5
			JOIN messages m ON messages_fts5.message_id = m.id
			JOIN sessions sess ON m.session_id = sess.id
			WHERE messages_fts5.session_id = ? AND sess.user_id = ? AND messages_fts5.content MATCH ?
			ORDER BY bm25(messages_fts5)
			LIMIT ?
		`
		rows, err = s.db.QueryContext(ctx, sqlQuery, sessionID, uid, fts5Query, limit)
	}
	if err != nil {
		span.RecordError(err)
		return nil, fmt.Errorf("FTS5 search failed: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var messages []Message
	for rows.Next() {
		var msg Message
		var toolCallsJSON, toolUseID, toolResultJSON *string
		var timestamp int64

		err := rows.Scan(
			&msg.Role,
			&msg.Content,
			&toolCallsJSON,
			&toolUseID,
			&toolResultJSON,
			&timestamp,
			&msg.TokenCount,
			&msg.CostUSD,
			&msg.InputTokens,
			&msg.OutputTokens,
			&msg.CacheReadTokens,
			&msg.CacheCreateTokens,
			&msg.Model,
			&msg.Effort,
			&msg.CacheCreate1hTokens,
			&msg.CacheCreate5mTokens,
			&msg.ThinkingTokens,
			&msg.Thinking,
			&msg.StopReason,
		)
		if err != nil {
			span.RecordError(err)
			return nil, fmt.Errorf("failed to scan message: %w", err)
		}

		msg.Timestamp = time.Unix(timestamp, 0)

		// Deserialize tool calls
		if toolCallsJSON != nil {
			if err := json.Unmarshal([]byte(*toolCallsJSON), &msg.ToolCalls); err != nil {
				span.RecordError(fmt.Errorf("failed to unmarshal tool_calls: %w", err))
			}
		}

		// Load tool_use_id
		if toolUseID != nil {
			msg.ToolUseID = *toolUseID
		}

		// Deserialize tool result
		if toolResultJSON != nil {
			if err := json.Unmarshal([]byte(*toolResultJSON), &msg.ToolResult); err != nil {
				span.RecordError(fmt.Errorf("failed to unmarshal tool_result: %w", err))
			}
		}

		messages = append(messages, msg)
	}

	if err := rows.Err(); err != nil {
		span.RecordError(err)
		return nil, fmt.Errorf("rows iteration error: %w", err)
	}

	span.SetAttribute("results_count", fmt.Sprintf("%d", len(messages)))
	return messages, nil
}

// convertToFTS5Query converts a natural language query into FTS5 MATCH syntax.
// Multi-word queries are converted to OR queries for semantic search flexibility.
// Example: "SQL database optimization" -> "SQL OR database OR optimization"
//
// This allows finding documents that contain ANY of the search terms,
// which is more suitable for semantic search than requiring ALL terms.

// SearchMessagesByAgent searches messages across all sessions for a given agent using full-text search.
// For SQLite, this uses FTS5. For PostgreSQL, this uses tsvector/tsquery.
// Uses BM25/rank scoring to return most relevant results first.
func (s *SessionStore) SearchMessagesByAgent(ctx context.Context, agentID, query string, limit int) ([]Message, error) {
	ctx, span := s.tracer.StartSpan(ctx, "session_store.search_messages_by_agent")
	defer s.tracer.EndSpan(span)

	span.SetAttribute("agent_id", agentID)
	span.SetAttribute("query", query)
	span.SetAttribute("limit", fmt.Sprintf("%d", limit))

	// Validate query - return empty results for invalid/empty queries
	if strings.TrimSpace(query) == "" {
		span.SetAttribute("query_validation", "empty_query")
		return []Message{}, nil
	}

	// Convert multi-word query to FTS5 OR query for semantic search
	fts5Query := convertToFTS5Query(query)
	span.SetAttribute("fts5_query", fts5Query)

	s.mu.RLock()
	defer s.mu.RUnlock()

	// FTS5 MATCH query with BM25 ranking, filtered by agent_id and scoped to
	// the caller's own sessions (the index spans every user's messages).
	sqlQuery := `
		SELECT m.role, m.content, m.tool_calls_json,
		       m.tool_use_id, m.tool_result_json, m.timestamp, m.token_count, m.cost_usd,
			       m.input_tokens, m.output_tokens, m.cache_read_tokens, m.cache_create_tokens, m.model, m.effort, m.cache_create_1h_tokens, m.cache_create_5m_tokens, m.thinking_tokens, m.thinking_content, m.stop_reason
		FROM messages_fts5
		JOIN messages m ON messages_fts5.message_id = m.id
		JOIN sessions s ON m.session_id = s.id
		WHERE s.agent_id = ? AND s.user_id = ? AND messages_fts5.content MATCH ?
		ORDER BY bm25(messages_fts5)
		LIMIT ?
	`

	rows, err := s.db.QueryContext(ctx, sqlQuery, agentID, storeUserID(ctx), fts5Query, limit)
	if err != nil {
		span.RecordError(err)
		return nil, fmt.Errorf("agent-scoped FTS5 search failed: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var messages []Message
	for rows.Next() {
		var msg Message
		var toolCallsJSON, toolUseID, toolResultJSON *string
		var timestamp int64

		err := rows.Scan(
			&msg.Role,
			&msg.Content,
			&toolCallsJSON,
			&toolUseID,
			&toolResultJSON,
			&timestamp,
			&msg.TokenCount,
			&msg.CostUSD,
			&msg.InputTokens,
			&msg.OutputTokens,
			&msg.CacheReadTokens,
			&msg.CacheCreateTokens,
			&msg.Model,
			&msg.Effort,
			&msg.CacheCreate1hTokens,
			&msg.CacheCreate5mTokens,
			&msg.ThinkingTokens,
			&msg.Thinking,
			&msg.StopReason,
		)
		if err != nil {
			span.RecordError(err)
			return nil, fmt.Errorf("failed to scan search result: %w", err)
		}

		msg.Timestamp = time.Unix(timestamp, 0)

		// Deserialize tool calls if present
		if toolCallsJSON != nil {
			if err := json.Unmarshal([]byte(*toolCallsJSON), &msg.ToolCalls); err != nil {
				span.RecordError(err)
				return nil, fmt.Errorf("failed to unmarshal tool calls: %w", err)
			}
		}

		// Load tool_use_id if present
		if toolUseID != nil {
			msg.ToolUseID = *toolUseID
		}

		// Deserialize tool result if present
		if toolResultJSON != nil {
			if err := json.Unmarshal([]byte(*toolResultJSON), &msg.ToolResult); err != nil {
				span.RecordError(err)
				return nil, fmt.Errorf("failed to unmarshal tool result: %w", err)
			}
		}

		messages = append(messages, msg)
	}

	if err := rows.Err(); err != nil {
		span.RecordError(err)
		return nil, fmt.Errorf("error iterating search results: %w", err)
	}

	span.SetAttribute("results_count", fmt.Sprintf("%d", len(messages)))
	return messages, nil
}

func convertToFTS5Query(query string) string {
	words := strings.Fields(strings.TrimSpace(query))
	if len(words) <= 1 {
		// Single word or empty - return as-is
		return query
	}

	// Join words with OR for FTS5 boolean query
	// FTS5 OR operator requires uppercase
	return strings.Join(words, " OR ")
}

// TruncateFrom removes every message from the given turn onward and reports how
// many rows went. It is the rewind primitive: undoing the last exchange rather
// than relieving it.
//
// Turn is the right unit because turn is derived at insert (SaveMessage) as
// MAX(turn) + 1 on the row that starts a turn and MAX(turn) otherwise, so one turn already
// groups a user message with every assistant message and tool call it caused.
// Deleting a turn therefore cannot leave a tool call without its result, or an
// assistant message answering a prompt that no longer exists — states the
// provider rejects outright.
//
// Deriving turn from MAX also means no counter has to be rewound: the next
// insert continues from the new maximum on its own.
//
// This is a real delete, not an eviction. Eviction and folding are relief —
// they shrink what a turn costs while keeping it in the history. A rewind is
// the user saying the exchange should not have happened, so the folds made
// during the undone turns go with them, every later fold too (each carries
// the one before), and the rows those folds folded that the rewind keeps are
// live again. A fold that does not record its turn, made during the undone
// turns, refuses the rewind with ErrRewindAcrossFold. All of it is one
// transaction.
//
// The caller must drop the in-memory copy of the session afterwards
// (Memory.DeleteSession); otherwise the next turn compiles the history this
// call just removed. Agent.RewindSession does both.
func (s *SessionStore) TruncateFrom(ctx context.Context, sessionID string, turn int) (int, error) {
	if err := s.requireOwnedSession(ctx, sessionID); err != nil {
		return 0, err
	}
	if turn <= 0 {
		return 0, fmt.Errorf("turn must be positive, got %d", turn)
	}
	ctx, span := s.tracer.StartSpan(ctx, "session_store.truncate_from")
	defer s.tracer.EndSpan(span)
	span.SetAttribute("session_id", sessionID)
	span.SetAttribute("turn", fmt.Sprintf("%d", turn))

	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("failed to begin rewind: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	// When the undone turns began: the time of their first row.
	var madeFrom int64
	err = tx.QueryRowContext(ctx,
		"SELECT timestamp FROM messages WHERE session_id = ? AND turn >= ? ORDER BY id LIMIT 1", sessionID, turn).Scan(&madeFrom)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("failed to read the rewound turns: %w", err)
	}

	// Folds made during the undone turns go, with every later one, and the
	// rows they folded that the rewind keeps are live again.
	rows, err := tx.QueryContext(ctx,
		"SELECT id, content, created_at FROM memory_snapshots WHERE session_id = ? AND snapshot_type = 'fold' ORDER BY id", sessionID)
	if err != nil {
		return 0, fmt.Errorf("failed to read folds: %w", err)
	}
	var ids []int64
	var folds []FoldRecord
	var made []int64
	for rows.Next() {
		var id, createdAt int64
		var content string
		if err := rows.Scan(&id, &content, &createdAt); err != nil {
			_ = rows.Close()
			return 0, fmt.Errorf("failed to read a fold: %w", err)
		}
		if r, ok := DecodeFoldRecord(content); ok {
			ids, folds, made = append(ids, id), append(folds, r), append(made, createdAt)
		}
	}
	if err := rows.Close(); err != nil {
		return 0, err
	}
	undo, err := FoldsToUndo(folds, made, int64(turn), madeFrom)
	if err != nil {
		return 0, err
	}
	var unfold []int64
	for _, i := range undo {
		if _, err := tx.ExecContext(ctx, "DELETE FROM memory_snapshots WHERE id = ?", ids[i]); err != nil {
			return 0, fmt.Errorf("failed to remove a fold: %w", err)
		}
		unfold = append(unfold, folds[i].Seqs...)
	}
	if len(unfold) > 0 {
		query, args := seqUpdateQuery("UPDATE messages SET folded = 0 WHERE session_id = ? AND id IN", sessionID, unfold)
		if _, err := tx.ExecContext(ctx, query, args...); err != nil {
			return 0, fmt.Errorf("failed to restore folded rows: %w", err)
		}
	}

	res, err := tx.ExecContext(ctx,
		"DELETE FROM messages WHERE session_id = ? AND turn >= ?", sessionID, turn)
	if err != nil {
		span.RecordError(err)
		return 0, fmt.Errorf("failed to truncate messages: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		span.RecordError(err)
		return 0, fmt.Errorf("failed to count truncated messages: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("failed to commit rewind: %w", err)
	}
	span.SetAttribute("rows", fmt.Sprintf("%d", n))
	span.SetAttribute("folds_removed", fmt.Sprintf("%d", len(undo)))
	return int(n), nil
}

// MaxTurn reports the highest turn number in a session, or 0 when it has no
// messages. A rewind needs it to name the turn to remove.
func (s *SessionStore) MaxTurn(ctx context.Context, sessionID string) (int, error) {
	if err := s.requireOwnedSession(ctx, sessionID); err != nil {
		return 0, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()

	var turn sql.NullInt64
	err := s.db.QueryRowContext(ctx,
		"SELECT MAX(turn) FROM messages WHERE session_id = ?", sessionID).Scan(&turn)
	if err != nil {
		return 0, fmt.Errorf("failed to read max turn: %w", err)
	}
	if !turn.Valid {
		return 0, nil
	}
	return int(turn.Int64), nil
}
