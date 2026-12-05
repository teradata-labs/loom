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

	"go.uber.org/zap"
)

// A session can be reached by more than one agent object — a loop's step and
// the conversation a person is connected to — and by more than one process.
// The session lease (session_lease.go) lets one turn at a time run in it. An
// agent object holds each session it has loaded in memory; the turn count says
// how many turns the session has had, so an object whose copy is from fewer
// turns ago — another object or process took one since — drops it and loads
// fresh. A store without the counter runs with copies trusted as they are.
//
// The count belongs to the lease. An agent with no lease store neither reads
// nor moves it, and never drops a copy (holdSessionLease).

// TurnCounter is a session store that counts a session's turns.
type TurnCounter interface {
	// Turns is the session's turn count; 0 for a session with no row yet.
	// It moves whenever a turn in the session begins or ends, so two reads
	// that agree mean no turn ran between them.
	Turns(ctx context.Context, sessionID string) (int64, error)
	// CountTurn moves the session's turn count by one. A session with no row
	// the caller owns is not counted, and CountTurn says so with
	// ErrTurnNotCounted: its first turn's persist gives it the row.
	CountTurn(ctx context.Context, sessionID string) error
}

// ErrTurnNotCounted is CountTurn's answer for a session that has no row to
// count on. The store's count did not move, so the caller must not record
// one that did.
var ErrTurnNotCounted = errors.New("the session has no row to count the turn on")

// beginTurnCount reads the session's turn count as a turn begins and drops
// this object's copy of the session when it is from another count. It
// returns the count the turn began at.
func (a *Agent) beginTurnCount(ctx context.Context, sessionID string) int64 {
	store := a.turnCounter()
	if store == nil {
		return 0
	}
	turns, err := store.Turns(ctx, sessionID)
	if err != nil {
		zap.L().Warn("could not read the session's turn count; keeping this copy",
			zap.String("session_id", sessionID), zap.Error(err))
		return 0
	}
	if turns == 0 {
		// No turn has run in the session, so no copy of it can be behind:
		// a session this object just created is current as it stands.
		a.memory.sawTurns(sessionID, 0)
		return 0
	}
	if a.memory.staleCopy(sessionID, turns) {
		a.memory.DeleteSession(sessionID)
	}
	return turns
}

// endTurnCount counts the turn as it ends and records the count this object's
// copy of the session is current as of. holdSessionLease's release calls it,
// with the lease still held.
// began is the count the session had before this write: the count
// beginTurnCount read, plus one when the turn was also counted at the lease
// take. ownTake says that the take's count landed.
//
// The end count landed: the copy is current as of began+1.
//
// The end count did not land (a store outage that began during the turn) and
// the take's count did: the store holds began, which this object's own take
// produced, and the object's memory still says the count from before the
// take. The copy is recorded as current as of began. Otherwise the object's
// next turn would read its own take as another holder's turn, drop the copy
// and load the session from the store, without the rows of this turn that
// the store refused and that only the copy holds. A turn another holder
// runs before then moves the stored count past began, so the copy is still
// dropped when it is stale.
//
// Neither count landed: nothing is recorded, and the stored count did not
// move. A copy the object held before the turn keeps the count it had, so it
// is kept. A
// copy that beginTurnCount dropped as stale and the turn loaded again has no
// recorded count: the object's next turn loads the session again, without
// the rows of this turn that the store refused.
//
// A session with no row is not counted at either end (ErrTurnNotCounted), so
// nothing is recorded for it and no recorded count is one the store does not
// hold.
func (a *Agent) endTurnCount(ctx context.Context, sessionID string, began int64, ownTake bool) {
	switch {
	case a.countTurn(ctx, sessionID):
		a.memory.sawTurns(sessionID, began+1)
	case ownTake && a.memory != nil:
		// countTurn logged the failure; this line says what was done about it.
		zap.L().Info("the turn's end count did not land; this copy of the session is kept as of the count taken with the lease",
			zap.String("session_id", sessionID), zap.Int64("turns", began))
		a.memory.sawTurns(sessionID, began)
	}
}

// countTurn counts one more turn for the session and reports whether the
// count landed.
func (a *Agent) countTurn(ctx context.Context, sessionID string) bool {
	store := a.turnCounter()
	if store == nil {
		return false
	}
	err := store.CountTurn(ctx, sessionID)
	switch {
	case err == nil:
		return true
	case errors.Is(err, ErrTurnNotCounted):
		// The ordinary state of a session before its first persist, not a
		// store failure.
		zap.L().Debug("the session has no row yet; its turn is not counted",
			zap.String("session_id", sessionID))
	default:
		zap.L().Warn("could not count the session's turn",
			zap.String("session_id", sessionID), zap.Error(err))
	}
	return false
}

// turnCounter is the session store's counter, or nil for an agent without a
// memory or with a store that does not count.
func (a *Agent) turnCounter() TurnCounter {
	if a.memory == nil {
		return nil
	}
	store, ok := a.memory.GetStore().(TurnCounter)
	if !ok {
		return nil
	}
	return store
}

func (s *SessionStore) Turns(ctx context.Context, sessionID string) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var turns int64
	err := s.db.QueryRowContext(ctx,
		`SELECT turns FROM sessions WHERE id = ? AND user_id = ?`,
		sessionID, storeUserID(ctx)).Scan(&turns)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("read the turn count of session %s: %w", sessionID, err)
	}
	return turns, nil
}

func (s *SessionStore) CountTurn(ctx context.Context, sessionID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	res, err := s.db.ExecContext(ctx,
		`UPDATE sessions SET turns = turns + 1 WHERE id = ? AND user_id = ?`,
		sessionID, storeUserID(ctx))
	if err != nil {
		return fmt.Errorf("count the turn of session %s: %w", sessionID, err)
	}
	counted, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("count the turn of session %s: %w", sessionID, err)
	}
	if counted == 0 {
		return fmt.Errorf("session %s: %w", sessionID, ErrTurnNotCounted)
	}
	return nil
}

var _ TurnCounter = (*SessionStore)(nil)
