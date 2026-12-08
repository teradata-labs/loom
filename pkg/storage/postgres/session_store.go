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
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.uber.org/zap"

	"github.com/teradata-labs/loom/pkg/agent"
	"github.com/teradata-labs/loom/pkg/artifacts"
	"github.com/teradata-labs/loom/pkg/observability"
	"github.com/teradata-labs/loom/pkg/shuttle"
	"github.com/teradata-labs/loom/pkg/taskctx"
	"github.com/teradata-labs/loom/pkg/types"
)

// SessionStore implements agent.SessionStorage using PostgreSQL with pgx.
type SessionStore struct {
	pool         *pgxpool.Pool
	tracer       observability.Tracer
	logger       *zap.Logger
	mu           sync.RWMutex
	cleanupHooks []agent.SessionCleanupHook
}

// NewSessionStore creates a new PostgreSQL-backed session store.
// The logger parameter is optional; if nil, zap.NewNop() is used as a fallback.
func NewSessionStore(pool *pgxpool.Pool, tracer observability.Tracer, logger *zap.Logger) *SessionStore {
	if tracer == nil {
		tracer = observability.NewNoOpTracer()
	}
	if logger == nil {
		logger = zap.NewNop()
	}
	return &SessionStore{
		pool:   pool,
		tracer: tracer,
		logger: logger,
	}
}

// SaveSession persists a session to PostgreSQL using an upsert.
func (s *SessionStore) SaveSession(ctx context.Context, session *agent.Session) error {
	ctx, span := s.tracer.StartSpan(ctx, "pg_session_store.save_session")
	defer s.tracer.EndSpan(span)
	span.SetAttribute("session_id", session.ID)

	err := s.inTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		userID := UserIDFromContext(ctx)

		// StoredContext is Context plus the session's task list, if it has one.
		contextJSON, err := json.Marshal(session.StoredContext())
		if err != nil {
			span.RecordError(err)
			return fmt.Errorf("failed to marshal session context: %w", err)
		}

		_, err = tx.Exec(ctx, `
		INSERT INTO sessions (id, name, agent_id, user_id, parent_session_id, context_json, created_at, updated_at, total_cost_usd, total_tokens, run_id)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)
		ON CONFLICT (id) DO UPDATE SET
			name = EXCLUDED.name,
			agent_id = EXCLUDED.agent_id,
			parent_session_id = EXCLUDED.parent_session_id,
			context_json = EXCLUDED.context_json,
			updated_at = EXCLUDED.updated_at,
			total_cost_usd = EXCLUDED.total_cost_usd,
			total_tokens = EXCLUDED.total_tokens,
			-- run_id is set once at creation and never overwritten. NULLIF
			-- keeps the existing value if the caller left session.RunID empty.
			run_id = COALESCE(NULLIF(EXCLUDED.run_id, ''), sessions.run_id)`,
			session.ID,
			nullableString(session.Name),
			nullableString(session.AgentID),
			userID,
			nullableString(session.ParentSessionID),
			contextJSON,
			session.CreatedAt,
			session.UpdatedAt,
			session.TotalCostUSD,
			session.TotalTokens,
			session.RunID,
		)
		if err != nil {
			span.RecordError(err)
			return fmt.Errorf("failed to save session: %w", err)
		}
		return nil
	})
	if err != nil {
		return err
	}
	// The session's artifact metadata file (off unless
	// artifacts.session_metadata_enabled is set) is written after the row.
	// Outside WriteAtomically the row's transaction is committed by now, so
	// no transaction and no connection is held during the disk write.
	// Inside WriteAtomically (a fork) the transaction is still open: the
	// file is written before the commit, while the transaction and its
	// connection are held. A fork saves the session as its last write, so
	// that is one small file write per fork; a commit that fails after it
	// leaves the file of a session that does not exist (Agent.ForkSession).
	if syncErr := artifacts.SyncSessionArtifactMetadata(ctx, session); syncErr != nil {
		span.RecordError(syncErr)
		s.logger.Warn("session artifact metadata sync failed after the session row was written",
			zap.String("session_id", session.ID),
			zap.Error(syncErr),
		)
	}
	return nil
}

// CreateSessionIfAbsent inserts session's row when no row has its id and
// leaves an existing row unchanged (agent.SessionRowCreator). It reports
// whether it inserted. Memory.ensurePendingSessionRow calls it before the
// session lease and the turn's first message save, whose rows reference this
// one. It runs under the caller's row-security context; the owner is the
// authenticated caller.
func (s *SessionStore) CreateSessionIfAbsent(ctx context.Context, session *agent.Session) (bool, error) {
	ctx, span := s.tracer.StartSpan(ctx, "pg_session_store.create_session_if_absent")
	defer s.tracer.EndSpan(span)
	span.SetAttribute("session_id", session.ID)

	created := false
	err := s.inTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		contextJSON, err := json.Marshal(session.Context)
		if err != nil {
			return fmt.Errorf("failed to marshal session context: %w", err)
		}
		tag, err := tx.Exec(ctx, `
		INSERT INTO sessions (id, agent_id, user_id, parent_session_id, context_json, created_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
		ON CONFLICT (id) DO NOTHING`,
			session.ID,
			nullableString(session.AgentID),
			UserIDFromContext(ctx),
			nullableString(session.ParentSessionID),
			contextJSON,
			session.CreatedAt,
			session.UpdatedAt,
		)
		if err != nil {
			return fmt.Errorf("failed to create session: %w", err)
		}
		created = tag.RowsAffected() > 0
		return nil
	})
	if err != nil {
		span.RecordError(err)
		return false, err
	}
	return created, nil
}

var _ agent.SessionRowCreator = (*SessionStore)(nil)

// inTx runs fn in a transaction under the caller's row-security context.
// Every operation of this store calls it.
//
// Outside WriteAtomically it is execInTx on the store's pool: a transaction
// of its own, committed when fn returns nil.
//
// With a ctx that this store's WriteAtomically gave to its write function,
// fn runs in that transaction, and WriteAtomically commits or rolls back. A
// statement of fn that fails aborts the transaction, so nothing of it is
// committed. The transaction has the row-security context of the user who
// opened it; a ctx with another user is refused with errCarriedTxUser.
//
// The join is by store, not by pool. The transaction that a ctx carries
// belongs to the SessionStore that opened it. Another SessionStore, and
// every other store of this package (execInTx), does not join it, also when
// it is on the same pool.
func (s *SessionStore) inTx(ctx context.Context, fn func(ctx context.Context, tx pgx.Tx) error) error {
	carried, ok := ctx.Value(carriedTxKey{}).(*carriedTx)
	if !ok || carried.owner != s {
		return execInTx(ctx, s.pool, fn)
	}
	userID := UserIDFromContext(ctx)
	if userID == "" {
		return errNoUserID
	}
	if carried.userID != userID {
		return errCarriedTxUser
	}
	return fn(ctx, carried.tx)
}

// WriteAtomically runs write in one transaction (agent.AtomicSessionWriter),
// under the caller's row-security context. Every operation of this store
// that write calls with the ctx it is given runs in that transaction: all of
// it is committed when write returns nil, and rolled back when write returns
// an error or panics, or when the connection is lost. Agent.ForkSession
// calls it so that a fork is whole or not there, and its id stays free when
// the copy fails. A store call inside write with the context of another
// user is refused. The ctx is for the calling goroutine only: a pgx
// transaction is not safe for concurrent use.
//
// Only this store joins the transaction (inTx). Another store that write
// calls with the ctx, on the same pool or not, runs a transaction of its
// own: it commits by itself, it does not see what write has written, and a
// rollback here does not undo it. It also takes a second connection of the
// pool while this transaction holds one.
func (s *SessionStore) WriteAtomically(ctx context.Context, write func(ctx context.Context) error) error {
	ctx, span := s.tracer.StartSpan(ctx, "pg_session_store.write_atomically")
	defer s.tracer.EndSpan(span)

	err := s.inTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		return write(withCarriedTx(ctx, s, tx))
	})
	if err != nil {
		span.RecordError(err)
	}
	return err
}

var _ agent.AtomicSessionWriter = (*SessionStore)(nil)

// LoadSession retrieves a session and its messages from PostgreSQL.
// Returns (nil, nil) if the session does not exist or has been soft-deleted.
func (s *SessionStore) LoadSession(ctx context.Context, sessionID string) (*agent.Session, error) {
	ctx, span := s.tracer.StartSpan(ctx, "pg_session_store.load_session")
	defer s.tracer.EndSpan(span)
	span.SetAttribute("session_id", sessionID)

	var session *agent.Session
	err := s.inTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		userID := UserIDFromContext(ctx)

		var (
			sessionName     *string
			agentID         *string
			parentSessionID *string
			contextJSON     []byte
			createdAt       time.Time
			updatedAt       time.Time
			totalCost       float64
			totalTokens     int
		)

		var runID string
		scanErr := tx.QueryRow(ctx, `
		SELECT name, agent_id, parent_session_id, context_json, created_at, updated_at, total_cost_usd, total_tokens, run_id
		FROM sessions WHERE id = $1 AND user_id = $2 AND deleted_at IS NULL`,
			sessionID, userID,
		).Scan(&sessionName, &agentID, &parentSessionID, &contextJSON, &createdAt, &updatedAt, &totalCost, &totalTokens, &runID)
		if scanErr != nil {
			if scanErr == pgx.ErrNoRows {
				// Benign on the common path: a client-supplied session_id is looked
				// up before it exists, then GetOrCreateSession creates it. Logged at
				// Debug (not Warn) so it doesn't read as an RLS alarm on every new
				// session. A genuine RLS/user_id mismatch surfaces as repeated misses
				// for an id that was created — visible as functional failures, not here.
				s.logger.Debug("session not found on load; will be created if new",
					zap.String("session_id", sessionID),
					zap.String("operation", "LoadSession"),
				)
				return nil // session stays nil, commit is fine
			}
			span.RecordError(scanErr)
			return fmt.Errorf("failed to load session: %w", scanErr)
		}

		sess := &agent.Session{
			ID:           sessionID,
			UserID:       userID,
			CreatedAt:    createdAt,
			UpdatedAt:    updatedAt,
			TotalCostUSD: totalCost,
			TotalTokens:  totalTokens,
			RunID:        runID,
		}
		if sessionName != nil {
			sess.Name = *sessionName
		}
		if agentID != nil {
			sess.AgentID = *agentID
		}
		if parentSessionID != nil {
			sess.ParentSessionID = *parentSessionID
		}
		if len(contextJSON) > 0 {
			var contextMap map[string]interface{}
			if err := json.Unmarshal(contextJSON, &contextMap); err == nil {
				sess.Context = contextMap
			}
			// The stored context also holds the session's task list; it
			// goes back to sess.Tasks and leaves sess.Context.
			if err := sess.RestoreStoredContext(); err != nil {
				span.RecordError(err)
				return err
			}
		}

		// Load messages within the same transaction
		rows, err := tx.Query(ctx, `
		SELECT id, role, content, tool_calls_json, tool_use_id, tool_result_json, session_context, agent_id, task_id, timestamp, token_count, cost_usd, input_tokens, output_tokens, cache_read_tokens, cache_create_tokens, model, effort, cache_create_1h_tokens, cache_create_5m_tokens, thinking_tokens, thinking_content, stop_reason, evicted, folded, turn
		FROM messages
		WHERE session_id = $1 AND user_id = $2 AND deleted_at IS NULL AND folded = FALSE
		ORDER BY id ASC`,
			sessionID, userID,
		)
		if err != nil {
			span.RecordError(err)
			return fmt.Errorf("failed to load messages: %w", err)
		}
		defer rows.Close()

		messages, err := scanMessages(rows)
		if err != nil {
			span.RecordError(err)
			return fmt.Errorf("failed to load messages: %w", err)
		}
		// Set UserID on each message from the known user context
		for i := range messages {
			messages[i].UserID = userID
		}
		sess.Messages = messages

		session = sess
		return nil
	})
	if err != nil {
		return nil, err
	}
	return session, nil
}

// ListSessions returns all session IDs ordered by most recently updated.
// SessionExists reports whether any live session row has this id, regardless
// of owner (see SessionStorage: an authorization primitive for resume gates,
// not a data read — no session data is returned). Soft-deleted rows do not
// count: their ids are legitimately reusable.
func (s *SessionStore) SessionExists(ctx context.Context, sessionID string) (bool, error) {
	ctx, span := s.tracer.StartSpan(ctx, "pg_session_store.session_exists")
	defer s.tracer.EndSpan(span)

	var exists bool
	err := s.inTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx,
			"SELECT EXISTS(SELECT 1 FROM sessions WHERE id = $1 AND deleted_at IS NULL)", sessionID).
			Scan(&exists)
	})
	if err != nil {
		span.RecordError(err)
		return false, fmt.Errorf("failed to check session existence: %w", err)
	}
	return exists, nil
}

func (s *SessionStore) ListSessions(ctx context.Context) ([]string, error) {
	ctx, span := s.tracer.StartSpan(ctx, "pg_session_store.list_sessions")
	defer s.tracer.EndSpan(span)

	var ids []string
	err := s.inTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		userID := UserIDFromContext(ctx)
		rows, err := tx.Query(ctx, "SELECT id FROM sessions WHERE user_id = $1 AND deleted_at IS NULL ORDER BY updated_at DESC", userID)
		if err != nil {
			span.RecordError(err)
			return fmt.Errorf("failed to list sessions: %w", err)
		}
		defer rows.Close()

		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				span.RecordError(err)
				return fmt.Errorf("failed to scan session ID: %w", err)
			}
			ids = append(ids, id)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return ids, nil
}

// DeleteSession soft-deletes a session by setting deleted_at.
// Hard deletion happens via the purge_soft_deleted function after the grace period.
// Cleanup hooks run after the transaction commits successfully.
func (s *SessionStore) DeleteSession(ctx context.Context, sessionID string) error {
	ctx, span := s.tracer.StartSpan(ctx, "pg_session_store.delete_session")
	defer s.tracer.EndSpan(span)
	span.SetAttribute("session_id", sessionID)

	err := s.inTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		userID := UserIDFromContext(ctx)
		tag, err := tx.Exec(ctx, "UPDATE sessions SET deleted_at = NOW() WHERE id = $1 AND user_id = $2 AND deleted_at IS NULL", sessionID, userID)
		if err != nil {
			span.RecordError(err)
			return fmt.Errorf("failed to soft-delete session: %w", err)
		}
		if tag.RowsAffected() == 0 {
			s.logger.Warn("delete affected 0 rows (possible RLS denial or already deleted)",
				zap.String("session_id", sessionID),
				zap.String("operation", "DeleteSession"),
			)
		}
		return nil
	})
	if err != nil {
		return err
	}

	// Run cleanup hooks after successful commit
	s.mu.RLock()
	hooks := make([]agent.SessionCleanupHook, len(s.cleanupHooks))
	copy(hooks, s.cleanupHooks)
	s.mu.RUnlock()

	for _, hook := range hooks {
		hook(ctx, sessionID)
	}

	return nil
}

// LoadAgentSessions returns session IDs for a specific agent.
func (s *SessionStore) LoadAgentSessions(ctx context.Context, agentID string) ([]string, error) {
	ctx, span := s.tracer.StartSpan(ctx, "pg_session_store.load_agent_sessions")
	defer s.tracer.EndSpan(span)
	span.SetAttribute("agent_id", agentID)

	var ids []string
	err := s.inTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		userID := UserIDFromContext(ctx)
		rows, err := tx.Query(ctx,
			"SELECT id FROM sessions WHERE agent_id = $1 AND user_id = $2 AND deleted_at IS NULL ORDER BY updated_at DESC",
			agentID, userID,
		)
		if err != nil {
			span.RecordError(err)
			return fmt.Errorf("failed to load agent sessions: %w", err)
		}
		defer rows.Close()

		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				span.RecordError(err)
				return fmt.Errorf("failed to scan session ID: %w", err)
			}
			ids = append(ids, id)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return ids, nil
}

// SaveMessage persists a message to the messages table and updates the session timestamp atomically.
// SaveMessage persists a message row. The row's turn is derived at insert
// (HLD §4.5): turnStart — passed only by the Chat()-entry persist site — adds 1
// to the session's MAX(turn); every other site stamps MAX(turn) unchanged. The
// derived seq (messages.id) and turn are stamped back onto msg.
func (s *SessionStore) SaveMessage(ctx context.Context, sessionID string, msg *agent.Message, turnStart bool) error {
	ctx, span := s.tracer.StartSpan(ctx, "pg_session_store.save_message")
	defer s.tracer.EndSpan(span)
	span.SetAttribute("session_id", sessionID)
	span.SetAttribute("role", msg.Role)

	return s.inTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		userID := UserIDFromContext(ctx)

		// Serialize tool calls
		var toolCallsJSON []byte
		if len(msg.ToolCalls) > 0 {
			var err error
			toolCallsJSON, err = json.Marshal(msg.ToolCalls)
			if err != nil {
				span.RecordError(err)
				return fmt.Errorf("failed to marshal tool calls: %w", err)
			}
		}

		// Serialize tool result
		var toolResultJSON []byte
		if msg.ToolResult != nil {
			var err error
			toolResultJSON, err = json.Marshal(msg.ToolResult)
			if err != nil {
				span.RecordError(err)
				return fmt.Errorf("failed to marshal tool result: %w", err)
			}
		}

		// turn is derived at insert — no counter, no session state (HLD §4.5).
		turnIncrement := 0
		if turnStart {
			turnIncrement = 1
		}

		// task_id is stamped from the turn's ambient attribution, the same rule
		// the SQLite session store applies — before this, migration 000024
		// installed a column this store never wrote, and the whole
		// message-attribution half of the timeline was dead on Postgres while
		// the doc claimed stamping was implemented.
		taskIDValue := msg.TaskID
		if taskIDValue == "" {
			taskIDValue = taskctx.TaskIDFromContext(ctx)
		}

		// A row that says who it is for keeps it; one that does not takes the
		// session_context of its turn's first row, derived at insert like the
		// turn itself. A turn's first row that says nothing is direct, and so
		// is a row written before the session's first turn (turn 0), which
		// has no turn's first row to take a context from.
		var seq, turn int64
		var kind string
		err := tx.QueryRow(ctx, `
		INSERT INTO messages (session_id, user_id, role, content, tool_calls_json, tool_use_id, tool_result_json, session_context, agent_id, task_id, timestamp, token_count, cost_usd, input_tokens, output_tokens, cache_read_tokens, cache_create_tokens, model, effort, cache_create_1h_tokens, cache_create_5m_tokens, thinking_tokens, thinking_content, stop_reason, evicted, folded, turn)
		VALUES ($1, $2, $3, $4, $5, $6, $7,
			COALESCE(NULLIF($8, ''),
				CASE WHEN $27 = 0 THEN (SELECT m.session_context FROM messages m
					WHERE m.session_id = $1 AND m.turn > 0 AND m.turn = (SELECT COALESCE(MAX(turn), 0) FROM messages WHERE session_id = $1)
					ORDER BY m.id LIMIT 1) END,
				'direct'),
			$9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, $20, $21, $22, $23, $24, $25, $26,
			(SELECT COALESCE(MAX(turn), 0) + $27 FROM messages WHERE session_id = $1))
		RETURNING id, turn, session_context`,
			sessionID,
			userID,
			msg.Role,
			msg.Content,
			nullableBytes(toolCallsJSON),
			nullableString(msg.ToolUseID),
			nullableBytes(toolResultJSON),
			string(msg.SessionContext),
			nullableString(msg.AgentID),
			nullableString(taskIDValue),
			msg.Timestamp,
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
			msg.Evicted,
			msg.Folded,
			turnIncrement,
		).Scan(&seq, &turn, &kind)
		if err == nil {
			// RETURNING stamps these onto the in-memory message (HLD §4.5).
			msg.ID = fmt.Sprintf("%d", seq)
			msg.Turn = turn
			msg.SessionContext = types.SessionContext(kind)
		}
		if err != nil {
			var pgErr *pgconn.PgError
			if errors.As(err, &pgErr) && pgErr.Code == "23503" {
				s.logger.Warn("message insert FK violation (session not found for user, possible RLS denial)",
					zap.String("session_id", sessionID),
					zap.String("operation", "SaveMessage"),
					zap.String("pg_constraint", pgErr.ConstraintName),
				)
			}
			span.RecordError(err)
			return fmt.Errorf("failed to save message: %w", err)
		}

		// Update session's updated_at timestamp atomically within the same transaction
		_, err = tx.Exec(ctx, "UPDATE sessions SET updated_at = $1 WHERE id = $2 AND user_id = $3 AND deleted_at IS NULL", time.Now().UTC(), sessionID, userID)
		if err != nil {
			span.RecordError(err)
			return fmt.Errorf("failed to update session timestamp: %w", err)
		}

		return nil
	})
}

// LoadMessages retrieves all messages for a session ordered by timestamp.
func (s *SessionStore) LoadMessages(ctx context.Context, sessionID string) ([]agent.Message, error) {
	ctx, span := s.tracer.StartSpan(ctx, "pg_session_store.load_messages")
	defer s.tracer.EndSpan(span)
	span.SetAttribute("session_id", sessionID)

	var messages []agent.Message
	err := s.inTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		userID := UserIDFromContext(ctx)
		rows, err := tx.Query(ctx, `
		SELECT id, role, content, tool_calls_json, tool_use_id, tool_result_json, session_context, agent_id, task_id, timestamp, token_count, cost_usd, input_tokens, output_tokens, cache_read_tokens, cache_create_tokens, model, effort, cache_create_1h_tokens, cache_create_5m_tokens, thinking_tokens, thinking_content, stop_reason, evicted, folded, turn
		FROM messages
		WHERE session_id = $1 AND user_id = $2 AND deleted_at IS NULL AND folded = FALSE
		ORDER BY id ASC`,
			sessionID, userID,
		)
		if err != nil {
			span.RecordError(err)
			return fmt.Errorf("failed to load messages: %w", err)
		}
		defer rows.Close()

		messages, err = scanMessages(rows)
		return err
	})
	if err != nil {
		return nil, err
	}
	return messages, nil
}

// FoldMessages writes summary version n (snapshot_type='fold', content = JSON
// {"n","text"}) and sets the region's folded flags in ONE transaction (HLD
// §5.4.6) — never a fold that evaporates on reload.
func (s *SessionStore) FoldMessages(ctx context.Context, sessionID string, seqs []int64, n int, text string) error {
	ctx, span := s.tracer.StartSpan(ctx, "pg_session_store.fold_messages")
	defer s.tracer.EndSpan(span)
	span.SetAttribute("session_id", sessionID)
	span.SetAttribute("version", fmt.Sprintf("%d", n))

	return s.inTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		userID := UserIDFromContext(ctx)
		// The fold records the turn it is made in and the rows it folds, so a
		// rewind of that turn can remove it and restore what it folded.
		var turn int64
		if err := tx.QueryRow(ctx,
			"SELECT COALESCE(MAX(turn), 0) FROM messages WHERE session_id = $1 AND user_id = $2",
			sessionID, userID).Scan(&turn); err != nil {
			span.RecordError(err)
			return fmt.Errorf("failed to read the fold's turn: %w", err)
		}
		content, err := agent.EncodeFoldRecord(n, text, seqs, turn)
		if err != nil {
			span.RecordError(err)
			return fmt.Errorf("failed to marshal fold snapshot: %w", err)
		}
		if _, err := tx.Exec(ctx,
			`INSERT INTO memory_snapshots (session_id, user_id, snapshot_type, content, token_count, created_at)
			 VALUES ($1, $2, 'fold', $3, $4, $5)`,
			sessionID, userID, content, (len(text)+2)/3, time.Now().UTC(),
		); err != nil {
			span.RecordError(err)
			return fmt.Errorf("failed to insert fold snapshot: %w", err)
		}
		if len(seqs) > 0 {
			if _, err := tx.Exec(ctx,
				"UPDATE messages SET folded = TRUE WHERE session_id = $1 AND user_id = $2 AND id = ANY($3)",
				sessionID, userID, seqs,
			); err != nil {
				span.RecordError(err)
				return fmt.Errorf("failed to set folded flags: %w", err)
			}
		}
		return nil
	})
}

// ListMessagesBySeqRange is the by-seq span read backing recall (HLD §6):
// rows lo..hi inclusive for one session, seq (messages.id) ascending. Folded
// rows are included — a summary-cited span is exactly what recall retrieves.
func (s *SessionStore) ListMessagesBySeqRange(ctx context.Context, sessionID string, lo, hi int64) ([]agent.Message, error) {
	ctx, span := s.tracer.StartSpan(ctx, "pg_session_store.list_messages_by_seq_range")
	defer s.tracer.EndSpan(span)
	span.SetAttribute("session_id", sessionID)

	var messages []agent.Message
	err := s.inTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		userID := UserIDFromContext(ctx)
		rows, err := tx.Query(ctx, `
		SELECT id, role, content, tool_calls_json, tool_use_id, tool_result_json, session_context, agent_id, task_id, timestamp, token_count, cost_usd, input_tokens, output_tokens, cache_read_tokens, cache_create_tokens, model, effort, cache_create_1h_tokens, cache_create_5m_tokens, thinking_tokens, thinking_content, stop_reason, evicted, folded, turn
		FROM messages
		WHERE session_id = $1 AND user_id = $2 AND deleted_at IS NULL AND id BETWEEN $3 AND $4
		ORDER BY id ASC`,
			sessionID, userID, lo, hi,
		)
		if err != nil {
			span.RecordError(err)
			return fmt.Errorf("failed to query message span: %w", err)
		}
		defer rows.Close()

		messages, err = scanMessages(rows)
		return err
	})
	if err != nil {
		return nil, err
	}
	return messages, nil
}

// LoadMessagesForAgent retrieves all messages created by a specific agent.
func (s *SessionStore) LoadMessagesForAgent(ctx context.Context, agentID string) ([]agent.Message, error) {
	ctx, span := s.tracer.StartSpan(ctx, "pg_session_store.load_messages_for_agent")
	defer s.tracer.EndSpan(span)
	span.SetAttribute("agent_id", agentID)

	var messages []agent.Message
	err := s.inTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		userID := UserIDFromContext(ctx)
		rows, err := tx.Query(ctx, `
		SELECT m.id, m.role, m.content, m.tool_calls_json, m.tool_use_id, m.tool_result_json, m.session_context, m.agent_id, m.task_id, m.timestamp, m.token_count, m.cost_usd, m.input_tokens, m.output_tokens, m.cache_read_tokens, m.cache_create_tokens, m.model, m.effort, m.cache_create_1h_tokens, m.cache_create_5m_tokens, m.thinking_tokens, m.thinking_content, m.stop_reason, m.evicted, m.folded, m.turn
		FROM messages m
		JOIN sessions s ON m.session_id = s.id
		WHERE s.agent_id = $1 AND s.user_id = $2 AND s.deleted_at IS NULL AND m.deleted_at IS NULL
		  AND m.folded = FALSE
		ORDER BY m.timestamp ASC, m.id ASC`,
			agentID, userID,
		)
		if err != nil {
			span.RecordError(err)
			return fmt.Errorf("failed to load messages for agent: %w", err)
		}
		defer rows.Close()

		messages, err = scanMessages(rows)
		return err
	})
	if err != nil {
		return nil, err
	}
	return messages, nil
}

// LoadMessagesFromParentSession loads messages from the parent session of the given session.
func (s *SessionStore) LoadMessagesFromParentSession(ctx context.Context, sessionID string) ([]agent.Message, error) {
	ctx, span := s.tracer.StartSpan(ctx, "pg_session_store.load_messages_from_parent")
	defer s.tracer.EndSpan(span)
	span.SetAttribute("session_id", sessionID)

	var messages []agent.Message
	err := s.inTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		userID := UserIDFromContext(ctx)

		// First find the parent session (must be non-deleted and owned by the same user)
		var parentID *string
		scanErr := tx.QueryRow(ctx,
			"SELECT parent_session_id FROM sessions WHERE id = $1 AND user_id = $2 AND deleted_at IS NULL",
			sessionID, userID,
		).Scan(&parentID)
		if scanErr != nil {
			if scanErr == pgx.ErrNoRows {
				return nil // messages stays nil
			}
			span.RecordError(scanErr)
			return fmt.Errorf("failed to find parent session: %w", scanErr)
		}
		if parentID == nil || *parentID == "" {
			return nil // messages stays nil
		}

		// Load messages from parent session within the same transaction
		rows, err := tx.Query(ctx, `
		SELECT id, role, content, tool_calls_json, tool_use_id, tool_result_json, session_context, agent_id, task_id, timestamp, token_count, cost_usd, input_tokens, output_tokens, cache_read_tokens, cache_create_tokens, model, effort, cache_create_1h_tokens, cache_create_5m_tokens, thinking_tokens, thinking_content, stop_reason, evicted, folded, turn
		FROM messages
		WHERE session_id = $1 AND user_id = $2 AND deleted_at IS NULL
		  AND folded = FALSE
		ORDER BY timestamp ASC, id ASC`,
			*parentID, userID,
		)
		if err != nil {
			span.RecordError(err)
			return fmt.Errorf("failed to load messages: %w", err)
		}
		defer rows.Close()

		var scanMsgErr error
		messages, scanMsgErr = scanMessages(rows)
		return scanMsgErr
	})
	if err != nil {
		return nil, err
	}
	return messages, nil
}

// SearchMessages performs full-text search on messages within a session using tsvector.
func (s *SessionStore) SearchMessages(ctx context.Context, sessionID, query string, limit int) ([]agent.Message, error) {
	ctx, span := s.tracer.StartSpan(ctx, "pg_session_store.search_messages")
	defer s.tracer.EndSpan(span)
	span.SetAttribute("session_id", sessionID)
	span.SetAttribute("query", query)

	if limit <= 0 {
		limit = 20
	}

	var messages []agent.Message
	err := s.inTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		userID := UserIDFromContext(ctx)

		var (
			rows pgx.Rows
			err  error
		)
		if sessionID == "" {
			// Search across all sessions for this user
			rows, err = tx.Query(ctx, `
			SELECT id, role, content, tool_calls_json, tool_use_id, tool_result_json, session_context, agent_id, task_id, timestamp, token_count, cost_usd, input_tokens, output_tokens, cache_read_tokens, cache_create_tokens, model, effort, cache_create_1h_tokens, cache_create_5m_tokens, thinking_tokens, thinking_content, stop_reason, evicted, folded, turn
			FROM messages
			WHERE user_id = $1 AND deleted_at IS NULL AND content_search @@ websearch_to_tsquery('english', $2)
			ORDER BY ts_rank_cd(content_search, websearch_to_tsquery('english', $2)) DESC
			LIMIT $3`,
				userID, query, limit,
			)
		} else {
			rows, err = tx.Query(ctx, `
			SELECT id, role, content, tool_calls_json, tool_use_id, tool_result_json, session_context, agent_id, task_id, timestamp, token_count, cost_usd, input_tokens, output_tokens, cache_read_tokens, cache_create_tokens, model, effort, cache_create_1h_tokens, cache_create_5m_tokens, thinking_tokens, thinking_content, stop_reason, evicted, folded, turn
			FROM messages
			WHERE session_id = $1 AND user_id = $2 AND deleted_at IS NULL AND content_search @@ websearch_to_tsquery('english', $3)
			ORDER BY ts_rank_cd(content_search, websearch_to_tsquery('english', $3)) DESC
			LIMIT $4`,
				sessionID, userID, query, limit,
			)
		}
		if err != nil {
			span.RecordError(err)
			return fmt.Errorf("failed to search messages: %w", err)
		}
		defer rows.Close()

		messages, err = scanMessages(rows)
		return err
	})
	if err != nil {
		return nil, err
	}
	return messages, nil
}

// SearchMessagesByAgent performs full-text search on messages for an agent.
func (s *SessionStore) SearchMessagesByAgent(ctx context.Context, agentID, query string, limit int) ([]agent.Message, error) {
	ctx, span := s.tracer.StartSpan(ctx, "pg_session_store.search_messages_by_agent")
	defer s.tracer.EndSpan(span)
	span.SetAttribute("agent_id", agentID)
	span.SetAttribute("query", query)

	if limit <= 0 {
		limit = 20
	}

	var messages []agent.Message
	err := s.inTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		userID := UserIDFromContext(ctx)
		rows, err := tx.Query(ctx, `
		SELECT m.id, m.role, m.content, m.tool_calls_json, m.tool_use_id, m.tool_result_json, m.session_context, m.agent_id, m.task_id, m.timestamp, m.token_count, m.cost_usd, m.input_tokens, m.output_tokens, m.cache_read_tokens, m.cache_create_tokens, m.model, m.effort, m.cache_create_1h_tokens, m.cache_create_5m_tokens, m.thinking_tokens, m.thinking_content, m.stop_reason, m.evicted, m.folded, m.turn
		FROM messages m
		JOIN sessions s ON m.session_id = s.id
		WHERE s.agent_id = $1 AND s.user_id = $2 AND s.deleted_at IS NULL AND m.deleted_at IS NULL AND m.content_search @@ websearch_to_tsquery('english', $3)
		ORDER BY ts_rank_cd(m.content_search, websearch_to_tsquery('english', $3)) DESC
		LIMIT $4`,
			agentID, userID, query, limit,
		)
		if err != nil {
			span.RecordError(err)
			return fmt.Errorf("failed to search messages by agent: %w", err)
		}
		defer rows.Close()

		messages, err = scanMessages(rows)
		return err
	})
	if err != nil {
		return nil, err
	}
	return messages, nil
}

// ToolExecutions reads a session's tool calls, oldest first.
//
// The same read as the SQLite store's, and it has to exist here for the same
// reason every other pair does: a host that swaps the backend must not lose a
// view. Result size is measured in the query rather than fetched, because the
// result itself is already in the transcript and only its weight is news.
func (s *SessionStore) ToolExecutions(ctx context.Context, sessionID string) ([]agent.ToolRecord, error) {
	ctx, span := s.tracer.StartSpan(ctx, "pg_session_store.tool_executions")
	defer s.tracer.EndSpan(span)
	span.SetAttribute("session_id", sessionID)

	var out []agent.ToolRecord
	err := s.inTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
		SELECT tool_name, COALESCE(input_json::text, ''), COALESCE(error, ''),
		       COALESCE(execution_time_ms, 0),
		       COALESCE(LENGTH(result_json::text), 0),
		       COALESCE(admission_decision, ''), timestamp
		FROM tool_executions WHERE session_id = $1 AND user_id = $2 AND deleted_at IS NULL
		ORDER BY timestamp, id`, sessionID, UserIDFromContext(ctx))
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var rec agent.ToolRecord
			var ms int
			var at time.Time
			if err := rows.Scan(&rec.Tool, &rec.Input, &rec.Error, &ms,
				&rec.ResultBytes, &rec.Admission, &at); err != nil {
				return err
			}
			rec.Duration = time.Duration(ms) * time.Millisecond
			rec.At = at
			out = append(out, rec)
		}
		return rows.Err()
	})
	if err != nil {
		span.RecordError(err)
		return nil, err
	}
	return out, nil
}

// SaveToolExecution persists a tool execution record.
func (s *SessionStore) SaveToolExecution(ctx context.Context, sessionID string, exec agent.ToolExecution) error {
	ctx, span := s.tracer.StartSpan(ctx, "pg_session_store.save_tool_execution")
	defer s.tracer.EndSpan(span)
	span.SetAttribute("session_id", sessionID)
	span.SetAttribute("tool_name", exec.ToolName)

	return s.inTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		userID := UserIDFromContext(ctx)

		inputJSON, err := json.Marshal(exec.Input)
		if err != nil {
			span.RecordError(err)
			return fmt.Errorf("failed to marshal tool input: %w", err)
		}

		var resultJSON []byte
		if exec.Result != nil {
			resultJSON, err = json.Marshal(exec.Result)
			if err != nil {
				span.RecordError(err)
				return fmt.Errorf("failed to marshal tool result: %w", err)
			}
		}

		var errMsg *string
		if exec.Error != nil {
			msg := exec.Error.Error()
			errMsg = &msg
		} else if exec.Result != nil && exec.Result.Error != nil {
			errMsg = &exec.Result.Error.Message
		}

		// Audit decision — NULL unless an audit binding matched this call
		// (SC-004: only non-empty rows count as audit records).
		var admissionDecision *string
		if exec.AdmissionDecision != "" {
			admissionDecision = &exec.AdmissionDecision
		}

		_, err = tx.Exec(ctx, `
		INSERT INTO tool_executions (session_id, user_id, tool_name, input_json, result_json, error, execution_time_ms, admission_decision, timestamp)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`,
			sessionID,
			userID,
			exec.ToolName,
			inputJSON,
			nullableBytes(resultJSON),
			errMsg,
			0, // execution_time_ms not tracked in ToolExecution struct
			admissionDecision,
			time.Now().UTC(),
		)
		if err != nil {
			span.RecordError(err)
			return fmt.Errorf("failed to save tool execution: %w", err)
		}
		return nil
	})
}

// SaveMemorySnapshot persists a memory snapshot.
func (s *SessionStore) SaveMemorySnapshot(ctx context.Context, sessionID, snapshotType, content string, tokenCount int) error {
	ctx, span := s.tracer.StartSpan(ctx, "pg_session_store.save_memory_snapshot")
	defer s.tracer.EndSpan(span)
	span.SetAttribute("session_id", sessionID)
	span.SetAttribute("snapshot_type", snapshotType)

	return s.inTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		userID := UserIDFromContext(ctx)
		_, err := tx.Exec(ctx, `
		INSERT INTO memory_snapshots (session_id, user_id, snapshot_type, content, token_count, created_at)
		VALUES ($1, $2, $3, $4, $5, $6)`,
			sessionID, userID, snapshotType, content, tokenCount, time.Now().UTC(),
		)
		if err != nil {
			span.RecordError(err)
			return fmt.Errorf("failed to save memory snapshot: %w", err)
		}
		return nil
	})
}

// LoadMemorySnapshots retrieves memory snapshots for a session.
func (s *SessionStore) LoadMemorySnapshots(ctx context.Context, sessionID string, snapshotType string, limit int) ([]agent.MemorySnapshot, error) {
	ctx, span := s.tracer.StartSpan(ctx, "pg_session_store.load_memory_snapshots")
	defer s.tracer.EndSpan(span)
	span.SetAttribute("session_id", sessionID)
	span.SetAttribute("snapshot_type", snapshotType)

	var snapshots []agent.MemorySnapshot
	err := s.inTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		userID := UserIDFromContext(ctx)
		query := `
		SELECT id, session_id, snapshot_type, content, token_count, created_at
		FROM memory_snapshots
		WHERE session_id = $1 AND user_id = $2 AND snapshot_type = $3
		ORDER BY created_at ASC`

		args := []interface{}{sessionID, userID, snapshotType}
		if limit > 0 {
			query += " LIMIT $4"
			args = append(args, limit)
		}

		rows, err := tx.Query(ctx, query, args...)
		if err != nil {
			span.RecordError(err)
			return fmt.Errorf("failed to load memory snapshots: %w", err)
		}
		defer rows.Close()

		for rows.Next() {
			var snap agent.MemorySnapshot
			if err := rows.Scan(&snap.ID, &snap.SessionID, &snap.SnapshotType, &snap.Content, &snap.TokenCount, &snap.CreatedAt); err != nil {
				span.RecordError(err)
				return fmt.Errorf("failed to scan memory snapshot: %w", err)
			}
			snapshots = append(snapshots, snap)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return snapshots, nil
}

// RegisterCleanupHook adds a function to be called after successful session deletion.
func (s *SessionStore) RegisterCleanupHook(hook agent.SessionCleanupHook) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cleanupHooks = append(s.cleanupHooks, hook)
}

var _ agent.ResultRewriter = (*SessionStore)(nil)

// RewriteToolResults implements agent.ResultRewriter: the given tool rows of
// the caller's own session take content. Owner-scoped by user_id in the query,
// with RLS as the second fence.
func (s *SessionStore) RewriteToolResults(ctx context.Context, sessionID string, seqs []int64, content string) error {
	ctx, span := s.tracer.StartSpan(ctx, "pg_session_store.rewrite_tool_results")
	defer s.tracer.EndSpan(span)
	span.SetAttribute("session_id", sessionID)
	if len(seqs) == 0 {
		return nil
	}
	var affected int64
	err := s.inTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		tag, err := tx.Exec(ctx,
			`UPDATE messages SET content = $1, tool_result_json = NULL
			 WHERE role = 'tool' AND session_id = $2 AND user_id = $3 AND id = ANY($4)`,
			content, sessionID, UserIDFromContext(ctx), seqs)
		affected = tag.RowsAffected()
		return err
	})
	if err != nil {
		span.RecordError(err)
		return fmt.Errorf("failed to rewrite tool results: %w", err)
	}
	if affected == 0 {
		return fmt.Errorf("%w: session %s, %d rows named", agent.ErrNoToolResultsRewritten, sessionID, len(seqs))
	}
	return nil
}

var _ agent.RowUsageAdder = (*SessionStore)(nil)

// AddRowUsage implements agent.RowUsageAdder: the row seq of the caller's own
// session gets u's cost, total, output and thinking tokens added. Owner-scoped
// by user_id in the query, with RLS as the second fence. A row that is not
// there, or not the caller's, is an error.
func (s *SessionStore) AddRowUsage(ctx context.Context, sessionID string, seq int64, u agent.Usage) error {
	ctx, span := s.tracer.StartSpan(ctx, "pg_session_store.add_row_usage")
	defer s.tracer.EndSpan(span)
	span.SetAttribute("session_id", sessionID)
	var affected int64
	err := s.inTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		tag, err := tx.Exec(ctx,
			`UPDATE messages SET cost_usd = COALESCE(cost_usd, 0) + $1, token_count = COALESCE(token_count, 0) + $2,
			 output_tokens = output_tokens + $3, thinking_tokens = thinking_tokens + $4
			 WHERE session_id = $5 AND user_id = $6 AND id = $7`,
			u.CostUSD, u.TotalTokens, u.OutputTokens, u.ThinkingTokens, sessionID, UserIDFromContext(ctx), seq)
		affected = tag.RowsAffected()
		return err
	})
	if err != nil {
		span.RecordError(err)
		return fmt.Errorf("failed to add usage to row %d: %w", seq, err)
	}
	if affected == 0 {
		return fmt.Errorf("add usage: row %d of session %s not found", seq, sessionID)
	}
	return nil
}

var _ agent.CostStorage = (*SessionStore)(nil)

// SessionCost implements agent.CostStorage: the sum of cost_usd over every
// message of the session, folded rows included. The sum is the owner's, by
// the row's user_id as every read here is — RLS is the second fence, not the
// first, since a connection that bypasses it would otherwise sum every owner.
func (s *SessionStore) SessionCost(ctx context.Context, sessionID string) (float64, error) {
	ctx, span := s.tracer.StartSpan(ctx, "pg_session_store.session_cost")
	defer s.tracer.EndSpan(span)
	span.SetAttribute("session_id", sessionID)

	var total float64
	err := s.inTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx,
			`SELECT COALESCE(SUM(cost_usd), 0) FROM messages WHERE session_id = $1 AND user_id = $2 AND deleted_at IS NULL`,
			sessionID, UserIDFromContext(ctx)).Scan(&total)
	})
	if err != nil {
		span.RecordError(err)
		return 0, fmt.Errorf("failed to sum the session's cost: %w", err)
	}
	return total, nil
}

// GetStats returns aggregate statistics about stored sessions.
func (s *SessionStore) GetStats(ctx context.Context) (*agent.Stats, error) {
	ctx, span := s.tracer.StartSpan(ctx, "pg_session_store.get_stats")
	defer s.tracer.EndSpan(span)

	var stats agent.Stats
	err := s.inTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		userID := UserIDFromContext(ctx)

		if err := tx.QueryRow(ctx, "SELECT COUNT(*) FROM sessions WHERE user_id = $1 AND deleted_at IS NULL", userID).Scan(&stats.SessionCount); err != nil {
			span.RecordError(err)
			return fmt.Errorf("failed to count sessions: %w", err)
		}

		if err := tx.QueryRow(ctx, "SELECT COUNT(*) FROM messages WHERE user_id = $1 AND deleted_at IS NULL", userID).Scan(&stats.MessageCount); err != nil {
			span.RecordError(err)
			return fmt.Errorf("failed to count messages: %w", err)
		}

		if err := tx.QueryRow(ctx, "SELECT COUNT(*) FROM tool_executions WHERE user_id = $1", userID).Scan(&stats.ToolExecutionCount); err != nil {
			span.RecordError(err)
			return fmt.Errorf("failed to count tool executions: %w", err)
		}

		if err := tx.QueryRow(ctx, "SELECT COALESCE(SUM(total_cost_usd), 0), COALESCE(SUM(total_tokens), 0) FROM sessions WHERE user_id = $1 AND deleted_at IS NULL", userID).
			Scan(&stats.TotalCostUSD, &stats.TotalTokens); err != nil {
			span.RecordError(err)
			return fmt.Errorf("failed to sum costs/tokens: %w", err)
		}

		return nil
	})
	if err != nil {
		return nil, err
	}
	return &stats, nil
}

// Close is a no-op for the session store; the pool is managed by the backend.
func (s *SessionStore) Close() error {
	return nil
}

// SoftDeleteSession marks a session as deleted without removing data.
// This is the same as DeleteSession for PostgreSQL (already uses soft-delete).
func (s *SessionStore) SoftDeleteSession(ctx context.Context, sessionID string) error {
	return s.DeleteSession(ctx, sessionID)
}

// CallerOwnsSession reports whether sessionID belongs to the caller, counting
// soft-deleted sessions.
//
// This exists because DeleteSession is a soft delete while a session's
// artifacts outlive it: purge_soft_deleted reaps artifacts by their own
// deleted_at, and the artifacts.session_id CASCADE only fires on the later
// hard purge. LoadSession and SessionExists both filter `deleted_at IS NULL`,
// so during the grace window neither can tell an owner's just-deleted session
// from one that never existed — which would leave the owner able to list those
// artifacts unfiltered but not scoped to the session that produced them.
//
// Owner-scoped like every other read here, so a true result is proof of the
// caller's own ownership and never discloses a foreign session's existence.
// This is an authorization primitive, not a data read: it returns no session
// data (compare SessionStorage.SessionExists).
func (s *SessionStore) CallerOwnsSession(ctx context.Context, sessionID string) (bool, error) {
	ctx, span := s.tracer.StartSpan(ctx, "pg_session_store.caller_owns_session")
	defer s.tracer.EndSpan(span)
	span.SetAttribute("session_id", sessionID)

	var owns bool
	err := s.inTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		userID := UserIDFromContext(ctx)
		return tx.QueryRow(ctx,
			"SELECT EXISTS(SELECT 1 FROM sessions WHERE id = $1 AND user_id = $2)",
			sessionID, userID,
		).Scan(&owns)
	})
	if err != nil {
		span.RecordError(err)
		return false, fmt.Errorf("failed to check session ownership: %w", err)
	}
	span.SetAttribute("owns", owns)
	return owns, nil
}

// RestoreSession restores a soft-deleted session by clearing deleted_at.
func (s *SessionStore) RestoreSession(ctx context.Context, sessionID string) error {
	ctx, span := s.tracer.StartSpan(ctx, "pg_session_store.restore_session")
	defer s.tracer.EndSpan(span)
	span.SetAttribute("session_id", sessionID)

	return s.inTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		userID := UserIDFromContext(ctx)
		tag, err := tx.Exec(ctx,
			"UPDATE sessions SET deleted_at = NULL WHERE id = $1 AND user_id = $2 AND deleted_at IS NOT NULL",
			sessionID, userID,
		)
		if err != nil {
			span.RecordError(err)
			return fmt.Errorf("failed to restore session: %w", err)
		}
		if tag.RowsAffected() == 0 {
			return fmt.Errorf("session %s not found or not deleted", sessionID)
		}
		return nil
	})
}

// PurgeDeleted permanently removes all soft-deleted data older than the grace interval.
// graceInterval should be a PostgreSQL interval string like '30 days', '7 days', etc.
func (s *SessionStore) PurgeDeleted(ctx context.Context, graceInterval string) error {
	ctx, span := s.tracer.StartSpan(ctx, "pg_session_store.purge_deleted")
	defer s.tracer.EndSpan(span)
	span.SetAttribute("grace_interval", graceInterval)

	return s.inTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, "SELECT * FROM purge_soft_deleted($1::interval)", graceInterval)
		if err != nil {
			span.RecordError(err)
			return fmt.Errorf("failed to purge soft-deleted data: %w", err)
		}
		defer rows.Close()

		// Consume rows to complete the function call
		for rows.Next() {
			var tableName string
			var deletedCount int64
			if scanErr := rows.Scan(&tableName, &deletedCount); scanErr != nil {
				continue
			}
			span.SetAttribute("purged_"+tableName, fmt.Sprintf("%d", deletedCount))
		}
		return rows.Err()
	})
}

// Compile-time check: SessionStore implements SoftDeleteStorage.
var _ agent.SoftDeleteStorage = (*SessionStore)(nil)

// scanMessages extracts Message objects from pgx rows.
func scanMessages(rows pgx.Rows) ([]agent.Message, error) {
	var messages []agent.Message
	for rows.Next() {
		var (
			id                int64
			role              string
			content           *string
			toolCallsJSON     []byte
			toolUseID         *string
			toolResultJSON    []byte
			sessionCtx        *string
			msgAgentID        *string
			taskID            *string
			timestamp         time.Time
			tokenCount        int
			costUSD           float64
			inputTokens       int
			outputTokens      int
			cacheReadTokens   int
			cacheCreateTokens int
			model, effort     string
			cacheCreate1h     int
			cacheCreate5m     int
			thinkingTokens    int
			thinkingContent   string
			stopReason        string
			evicted           bool
			folded            bool
			turn              int64
		)

		if err := rows.Scan(&id, &role, &content, &toolCallsJSON, &toolUseID, &toolResultJSON, &sessionCtx, &msgAgentID, &taskID, &timestamp, &tokenCount, &costUSD, &inputTokens, &outputTokens, &cacheReadTokens, &cacheCreateTokens, &model, &effort, &cacheCreate1h, &cacheCreate5m, &thinkingTokens, &thinkingContent, &stopReason, &evicted, &folded, &turn); err != nil {
			return nil, fmt.Errorf("failed to scan message: %w", err)
		}

		msg := agent.Message{
			ID:                fmt.Sprintf("%d", id),
			Role:              role,
			Timestamp:         timestamp,
			TokenCount:        tokenCount,
			CostUSD:           costUSD,
			InputTokens:       inputTokens,
			OutputTokens:      outputTokens,
			CacheReadTokens:   cacheReadTokens,
			CacheCreateTokens: cacheCreateTokens,
			Model:             model,
			Effort:            effort,

			CacheCreate1hTokens: cacheCreate1h,
			CacheCreate5mTokens: cacheCreate5m,
			ThinkingTokens:      thinkingTokens,
			Thinking:            thinkingContent,
			StopReason:          stopReason,
			Evicted:             evicted,
			Folded:              folded,
			Turn:                turn,
		}

		if content != nil {
			msg.Content = *content
		}
		if toolUseID != nil {
			msg.ToolUseID = *toolUseID
		}
		if sessionCtx != nil {
			msg.SessionContext = types.SessionContext(*sessionCtx)
		}
		if msgAgentID != nil {
			msg.AgentID = *msgAgentID
		}
		// task_id is NULL for any message written outside a claimed task, which
		// is the normal case. Until this read-back existed the column was
		// write-only on Postgres: SaveMessage stamped it and no SELECT returned
		// it, so Message.TaskID was always "" here while SQLite populated it.
		if taskID != nil {
			msg.TaskID = *taskID
		}

		// Deserialize tool calls
		if len(toolCallsJSON) > 0 {
			if err := json.Unmarshal(toolCallsJSON, &msg.ToolCalls); err != nil {
				return nil, fmt.Errorf("failed to unmarshal tool calls: %w", err)
			}
		}

		// Deserialize tool result
		if len(toolResultJSON) > 0 {
			var result shuttle.Result
			if err := json.Unmarshal(toolResultJSON, &result); err != nil {
				return nil, fmt.Errorf("failed to unmarshal tool result: %w", err)
			}
			msg.ToolResult = &result
		}

		messages = append(messages, msg)
	}
	return messages, rows.Err()
}

// nullableString returns nil for empty strings, otherwise a pointer to the string.
func nullableString(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// nullableBytes returns nil for empty/nil byte slices.
func nullableBytes(b []byte) []byte {
	if len(b) == 0 {
		return nil
	}
	return b
}

// Compile-time check: SessionStore implements agent.SessionStorage.
var _ agent.SessionStorage = (*SessionStore)(nil)

// TruncateFrom deletes every message from the given turn onward and reports how
// many rows went, with the folds made during those turns (and every later
// fold); rows those folds folded that the rewind keeps are live again. See
// agent.SessionStore.TruncateFrom. A session in the trash is not rewound.
func (s *SessionStore) TruncateFrom(ctx context.Context, sessionID string, turn int) (int, error) {
	if turn <= 0 {
		return 0, fmt.Errorf("turn must be positive, got %d", turn)
	}
	ctx, span := s.tracer.StartSpan(ctx, "pg_session_store.truncate_from")
	defer s.tracer.EndSpan(span)
	span.SetAttribute("session_id", sessionID)
	span.SetAttribute("turn", fmt.Sprintf("%d", turn))

	var rows int
	err := s.inTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		userID := UserIDFromContext(ctx)
		// When the undone turns began: the time of their first row.
		var madeFrom time.Time
		err := tx.QueryRow(ctx,
			`SELECT m.timestamp FROM messages m
			 JOIN sessions s ON s.id = m.session_id AND s.deleted_at IS NULL
			 WHERE m.session_id = $1 AND m.user_id = $2 AND m.turn >= $3
			 ORDER BY m.id LIMIT 1`,
			sessionID, userID, turn).Scan(&madeFrom)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("failed to read the rewound turns: %w", err)
		}

		fr, err := tx.Query(ctx,
			`SELECT id, content, created_at FROM memory_snapshots
			 WHERE session_id = $1 AND user_id = $2 AND snapshot_type = 'fold' ORDER BY id`,
			sessionID, userID)
		if err != nil {
			return fmt.Errorf("failed to read folds: %w", err)
		}
		var ids []int64
		var folds []agent.FoldRecord
		var made []int64
		for fr.Next() {
			var id int64
			var content string
			var createdAt time.Time
			if err := fr.Scan(&id, &content, &createdAt); err != nil {
				fr.Close()
				return fmt.Errorf("failed to read a fold: %w", err)
			}
			if r, ok := agent.DecodeFoldRecord(content); ok {
				ids, folds, made = append(ids, id), append(folds, r), append(made, createdAt.UnixMicro())
			}
		}
		fr.Close()
		if err := fr.Err(); err != nil {
			return err
		}
		undo, err := agent.FoldsToUndo(folds, made, int64(turn), madeFrom.UnixMicro())
		if err != nil {
			return err
		}
		var unfold []int64
		for _, i := range undo {
			if _, err := tx.Exec(ctx, "DELETE FROM memory_snapshots WHERE id = $1 AND user_id = $2", ids[i], userID); err != nil {
				return fmt.Errorf("failed to remove a fold: %w", err)
			}
			unfold = append(unfold, folds[i].Seqs...)
		}
		if len(unfold) > 0 {
			if _, err := tx.Exec(ctx,
				"UPDATE messages SET folded = FALSE WHERE session_id = $1 AND user_id = $2 AND id = ANY($3)",
				sessionID, userID, unfold); err != nil {
				return fmt.Errorf("failed to restore folded rows: %w", err)
			}
		}
		tag, err := tx.Exec(ctx,
			"DELETE FROM messages WHERE session_id = $1 AND user_id = $2 AND turn >= $3",
			sessionID, userID, turn,
		)
		if err != nil {
			span.RecordError(err)
			return fmt.Errorf("failed to truncate messages: %w", err)
		}
		rows = int(tag.RowsAffected())
		return nil
	})
	if err != nil {
		return 0, err
	}
	span.SetAttribute("rows", fmt.Sprintf("%d", rows))
	return rows, nil
}

// MaxTurn reports the highest turn number in a session, or 0 when it has no
// messages.
func (s *SessionStore) MaxTurn(ctx context.Context, sessionID string) (int, error) {
	ctx, span := s.tracer.StartSpan(ctx, "pg_session_store.max_turn")
	defer s.tracer.EndSpan(span)
	span.SetAttribute("session_id", sessionID)

	var turn *int
	err := s.inTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx,
			`SELECT MAX(m.turn) FROM messages m
			 JOIN sessions s ON s.id = m.session_id AND s.deleted_at IS NULL
			 WHERE m.session_id = $1 AND m.user_id = $2 AND m.deleted_at IS NULL`,
			sessionID, UserIDFromContext(ctx),
		).Scan(&turn)
	})
	if err != nil {
		span.RecordError(err)
		return 0, fmt.Errorf("failed to read max turn: %w", err)
	}
	if turn == nil {
		return 0, nil
	}
	return *turn, nil
}

// Turns is how many turns the session has had; 0 for a session with no row.
func (s *SessionStore) Turns(ctx context.Context, sessionID string) (int64, error) {
	ctx, span := s.tracer.StartSpan(ctx, "pg_session_store.turns")
	defer s.tracer.EndSpan(span)

	var turns int64
	err := s.inTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		err := tx.QueryRow(ctx,
			`SELECT turns FROM sessions WHERE id = $1 AND user_id = $2 AND deleted_at IS NULL`,
			sessionID, UserIDFromContext(ctx)).Scan(&turns)
		if errors.Is(err, pgx.ErrNoRows) {
			turns = 0
			return nil
		}
		return err
	})
	if err != nil {
		span.RecordError(err)
		return 0, fmt.Errorf("read the turn count of session %s: %w", sessionID, err)
	}
	return turns, nil
}

// CountTurn counts one more turn for the session.
func (s *SessionStore) CountTurn(ctx context.Context, sessionID string) error {
	return s.inTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		tag, err := tx.Exec(ctx,
			`UPDATE sessions SET turns = turns + 1 WHERE id = $1 AND user_id = $2 AND deleted_at IS NULL`,
			sessionID, UserIDFromContext(ctx))
		if err != nil {
			return fmt.Errorf("count the turn of session %s: %w", sessionID, err)
		}
		if tag.RowsAffected() == 0 {
			return fmt.Errorf("session %s: %w", sessionID, agent.ErrTurnNotCounted)
		}
		return nil
	})
}

var _ agent.TurnCounter = (*SessionStore)(nil)
var _ agent.Rewinder = (*SessionStore)(nil)
var _ agent.RunAttribution = (*SessionStore)(nil)
var _ agent.ToolHistory = (*SessionStore)(nil)

// SessionsInRun returns every session stamped with this run_id. Same
// semantics as the SQLite backend.
func (s *SessionStore) SessionsInRun(ctx context.Context, runID string) ([]string, error) {
	if runID == "" {
		return nil, nil
	}
	ctx, span := s.tracer.StartSpan(ctx, "pg_session_store.sessions_in_run")
	defer s.tracer.EndSpan(span)

	var ids []string
	err := s.inTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx,
			"SELECT id FROM sessions WHERE run_id = $1 AND user_id = $2 AND deleted_at IS NULL",
			runID, UserIDFromContext(ctx))
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				return err
			}
			ids = append(ids, id)
		}
		return rows.Err()
	})
	if err != nil {
		span.RecordError(err)
		return nil, fmt.Errorf("list sessions in run: %w", err)
	}
	return ids, nil
}

// StampRunID sets a session's run_id, once. Same semantics as the SQLite
// backend: requires an empty run_id, so a later run cannot rebind a session an
// earlier one owns.
func (s *SessionStore) StampRunID(ctx context.Context, sessionID, runID string) error {
	if runID == "" {
		return nil
	}
	ctx, span := s.tracer.StartSpan(ctx, "pg_session_store.stamp_run_id")
	defer s.tracer.EndSpan(span)

	err := s.inTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx,
			"UPDATE sessions SET run_id = $1 WHERE id = $2 AND user_id = $3 AND run_id = '' AND deleted_at IS NULL",
			runID, sessionID, UserIDFromContext(ctx))
		return err
	})
	if err != nil {
		span.RecordError(err)
		return fmt.Errorf("stamp run_id: %w", err)
	}
	return nil
}
