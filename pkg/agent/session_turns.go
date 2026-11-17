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
	"errors"
	"fmt"
	"time"

	"go.uber.org/zap"
)

// A session can be reached by more than one agent object — a loop's step and
// the conversation a person is connected to — and each object holds the
// sessions it has loaded in memory. The session lease (session_lease.go) lets
// one turn at a time drive a session. The turn count below tells an object
// that its copy is older than the session: another object took a turn in it,
// or rewound it, since this object last saw it. The object then drops its copy
// and loads the session fresh.
//
// The count only grows. Every entry into the conversation loop that held the
// session (Chat, ResumeChat) counts one, and so does a rewind. A rewind
// followed by new turns therefore never brings the count back to a number an
// old copy saw.

// TurnCounter is a session store that counts the turns each session has had.
// It is optional: a store without it serves every turn, and an agent object
// then cannot tell that its copy of a session is stale. loom's SQLite and
// Postgres stores implement it.
type TurnCounter interface {
	// TurnCount reports how many turns the session has had. A session with no
	// row, or one the caller does not own, has had none.
	TurnCount(ctx context.Context, sessionID string) (int64, error)
	// CountTurn adds one to the session's count and reports the new count.
	// A session with no row is not counted and reports 0.
	CountTurn(ctx context.Context, sessionID string) (int64, error)
}

// turnCountTimeout bounds one call to the store for the turn count. A store
// that does not answer must not hold a turn that has not started, or one that
// has ended. A count that is not written leaves other objects with a copy they
// believe is current until the next counted turn.
var turnCountTimeout = 10 * time.Second

// TurnCount reports how many turns the session has had (TurnCounter).
func (s *SessionStore) TurnCount(ctx context.Context, sessionID string) (int64, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var n int64
	err := s.db.QueryRowContext(ctx,
		`SELECT turns FROM sessions WHERE id = ? AND user_id = ?`,
		sessionID, storeUserID(ctx)).Scan(&n)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("read the turn count of session %s: %w", sessionID, err)
	}
	return n, nil
}

// CountTurn adds one to the session's turn count (TurnCounter).
func (s *SessionStore) CountTurn(ctx context.Context, sessionID string) (int64, error) {
	// The SQLite library in use has no RETURNING, so the update and the read
	// are two statements. The store's mutex keeps a second CountTurn of this
	// store from running between them.
	s.mu.Lock()
	defer s.mu.Unlock()
	user := storeUserID(ctx)
	res, err := s.db.ExecContext(ctx,
		`UPDATE sessions SET turns = turns + 1 WHERE id = ? AND user_id = ?`, sessionID, user)
	if err != nil {
		return 0, fmt.Errorf("count a turn of session %s: %w", sessionID, err)
	}
	if rows, err := res.RowsAffected(); err != nil {
		return 0, fmt.Errorf("count a turn of session %s: %w", sessionID, err)
	} else if rows == 0 {
		return 0, nil
	}
	var n int64
	if err := s.db.QueryRowContext(ctx,
		`SELECT turns FROM sessions WHERE id = ? AND user_id = ?`, sessionID, user).Scan(&n); err != nil {
		return 0, fmt.Errorf("read the turn count of session %s: %w", sessionID, err)
	}
	return n, nil
}

var _ TurnCounter = (*SessionStore)(nil)

// freshCopy drops this object's copy of a session when the session has had a
// turn, or a rewind, that this object did not see, so the next
// GetOrCreateSessionWithAgent loads it from the store. It reports whether it
// dropped the copy. Chat, ResumeChat, ResumeSession, ResolveExecutionGap and
// CompactSession call it while they hold the session lease, so no other turn can change the
// count between the read and the turn. RewindSession reads the store under
// the lease and does not use the copy.
//
// A store that is not a TurnCounter, or a count that cannot be read, keeps the
// copy: the failure is logged, and the turn runs on what this object holds.
func (a *Agent) freshCopy(ctx context.Context, sessionID string) bool {
	counter, ok := a.memory.GetStore().(TurnCounter)
	if !ok || sessionID == "" {
		return false
	}
	readCtx, cancel := context.WithTimeout(ctx, turnCountTimeout)
	defer cancel()
	turns, err := counter.TurnCount(readCtx, sessionID)
	if err != nil {
		zap.L().Warn("session turn count not read; the copy in memory is used as it is",
			zap.String("session_id", sessionID), zap.Error(err))
		return false
	}
	if !a.memory.staleCopy(sessionID, turns) {
		a.memory.sawTurns(sessionID, turns)
		return false
	}
	a.memory.DeleteSession(sessionID)
	// The caller loads the session again while it holds the lease, so the
	// copy it loads is current as of this count.
	a.memory.sawTurns(sessionID, turns)
	return true
}

// countTurn counts one turn of a session in the store and records that this
// object's copy is current as of the new count. Chat, ResumeChat,
// ResumeSession and RewindSession defer it while they hold the session lease, so it runs before
// the lease is released, on every way out. CompactSession defers it the same
// way, but counts only a compaction that folded. It outlives a cancelled turn but
// keeps its values (the caller identity the store scopes by).
func (a *Agent) countTurn(ctx context.Context, sessionID string) {
	counter, ok := a.memory.GetStore().(TurnCounter)
	if !ok || sessionID == "" {
		return
	}
	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), turnCountTimeout)
	defer cancel()
	turns, err := counter.CountTurn(writeCtx, sessionID)
	if err != nil {
		zap.L().Error("session turn was not counted; another agent object may keep a stale copy until the next turn",
			zap.String("session_id", sessionID), zap.Error(err))
		return
	}
	if turns > 0 {
		a.memory.sawTurns(sessionID, turns)
	}
}
