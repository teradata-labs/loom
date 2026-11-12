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
	"errors"
)

// SessionStorage defines the backend-agnostic interface for session persistence.
// Implementations include SQLite (SessionStore) and PostgreSQL (postgres.SessionStore).
// All operations must be safe for concurrent use.
type SessionStorage interface {
	// Sessions
	SaveSession(ctx context.Context, session *Session) error
	LoadSession(ctx context.Context, sessionID string) (*Session, error)
	ListSessions(ctx context.Context) ([]string, error)
	DeleteSession(ctx context.Context, sessionID string) error
	LoadAgentSessions(ctx context.Context, agentID string) ([]string, error)
	// SessionExists reports whether any session row has this id, regardless
	// of owner. It is an authorization primitive, not a data read: resume
	// gates use it to distinguish exists-but-foreign (must deny) from absent
	// (safe to create) — an owner-scoped read cannot tell those apart, and
	// treating foreign as absent would let a caller squat another user's
	// session id with a fresh session under their own identity.
	SessionExists(ctx context.Context, sessionID string) (bool, error)

	// Messages
	//
	// SaveMessage derives the row's turn at insert (HLD §4.5): the turnStart
	// site — the Chat()-entry user message, the only turn-incrementing event —
	// computes turn = COALESCE(MAX(turn),0)+1 for the session; every other site
	// uses the same subquery without the +1. The store stamps the derived seq
	// and turn back onto msg.
	SaveMessage(ctx context.Context, sessionID string, msg *Message, turnStart bool) error
	LoadMessages(ctx context.Context, sessionID string) ([]Message, error)

	// ListMessagesBySeqRange is the by-seq span read backing recall (HLD §6):
	// rows lo..hi inclusive, session-filtered, seq ascending, folded included
	// (a summary-cited span is exactly what recall retrieves).
	ListMessagesBySeqRange(ctx context.Context, sessionID string, lo, hi int64) ([]Message, error)
	LoadMessagesForAgent(ctx context.Context, agentID string) ([]Message, error)
	LoadMessagesFromParentSession(ctx context.Context, sessionID string) ([]Message, error)

	// Search (backend-agnostic: FTS5 for SQLite, tsvector for PostgreSQL)
	SearchMessages(ctx context.Context, sessionID, query string, limit int) ([]Message, error)
	SearchMessagesByAgent(ctx context.Context, agentID, query string, limit int) ([]Message, error)

	// Tool executions
	SaveToolExecution(ctx context.Context, sessionID string, exec ToolExecution) error

	// Relief transactions (HLD §5.2 — write-once flags, one transaction per
	// operation, set only inside releasePressure):
	//
	// MarkEvicted is kept for implementations written against it. Nothing in
	// loom calls it: a tool result is bounded once at arrival and never evicted
	// afterwards, so loom's own stores implement it as a no-op.
	MarkEvicted(ctx context.Context, sessionID string, seqs []int64) error
	// FoldMessages writes summary version n (snapshot_type='fold', content =
	// JSON {"n","text"}) and sets the region's folded flags in ONE transaction
	// (HLD §5.4.6) — a fold never stands in memory without its row.
	FoldMessages(ctx context.Context, sessionID string, seqs []int64, n int, text string) error

	// Memory snapshots
	SaveMemorySnapshot(ctx context.Context, sessionID, snapshotType, content string, tokenCount int) error
	LoadMemorySnapshots(ctx context.Context, sessionID string, snapshotType string, limit int) ([]MemorySnapshot, error)

	// Lifecycle
	RegisterCleanupHook(hook SessionCleanupHook)
	GetStats(ctx context.Context) (*Stats, error)
	Close() error
}

// The interfaces below are optional: a SessionStorage may implement any of
// them, and a feature that needs one checks for it with a type assertion, as
// with SoftDeleteStorage. loom's own stores implement all of them. A store
// that does not still serves every turn; only that feature is unavailable.

// RunAttribution binds sessions to the loop run that created them, so the cost
// of a run is a sum over its sessions.
type RunAttribution interface {
	// StampRunID binds a session to the loop run that created it, once. A
	// caller that stamps twice with different values keeps the first (the
	// write requires an empty run_id). Empty runID is a no-op.
	StampRunID(ctx context.Context, sessionID, runID string) error
	// SessionsInRun returns every session StampRunID bound to runID. Empty
	// for a runID no session was stamped with.
	SessionsInRun(ctx context.Context, runID string) ([]string, error)
}

// ConversationRouting records which run holds a conversation.
type ConversationRouting interface {
	// Holding is read on every message that arrives: when it names a run,
	// delivery goes there. "" means nobody, so the conversation's own agent
	// answers. It is set only on a conversation's root session, and only by
	// the router: a second writer would put the conversation in two places.
	SetHolding(ctx context.Context, sessionID, runID string) error
	Holding(ctx context.Context, sessionID string) (string, error)
}

// ToolHistory reads back what a session's tools did: which, how long, how much
// came back, and what failed, oldest first.
type ToolHistory interface {
	ToolExecutions(ctx context.Context, sessionID string) ([]ToolRecord, error)
}

// Rewinder removes exchanges that should not have happened. Distinct from
// relief, which shrinks what a turn costs while keeping it in the history.
// Agent.RewindSession is the caller; it holds the session's turn claim while
// it calls TruncateFrom.
type Rewinder interface {
	// TruncateFrom removes every message from the given turn onward and
	// reports how many message rows went. Turn is the unit because a turn
	// groups a user message with every call it caused, so a tool call is
	// never orphaned. In one transaction it:
	//
	//   - refuses with ErrRewindCrossesFold when a row to remove is folded,
	//     and removes nothing;
	//   - keeps what the removed rows billed: one row for each model and
	//     effort carries their summed cost and tokens, with session_context
	//     types.SessionContextRewound, folded (so no conversation load
	//     returns it) and turn 0 (so it is in no turn and no later rewind
	//     removes it);
	//   - deletes the tool executions recorded in the removed turns;
	//   - deletes the messages.
	TruncateFrom(ctx context.Context, sessionID string, turn int) (int, error)
	// MaxTurn reports the highest turn in a session, 0 when it has none.
	MaxTurn(ctx context.Context, sessionID string) (int, error)
}

// ErrRewindCrossesFold is a rewind refused because a turn it would remove
// holds folded messages. A fold's summary describes those messages; removing
// them would leave a summary of exchanges the history no longer holds.
// Rewinder.TruncateFrom returns it, and Agent.RewindSession passes it on.
var ErrRewindCrossesFold = errors.New("rewind crosses a fold")

// RewoundUsageContent is the content of the row that keeps the usage of
// rewound turns (see Rewinder.TruncateFrom). Both of loom's stores write it.
const RewoundUsageContent = "[usage of rewound turns]"

// SoftDeleteStorage defines optional soft-delete operations.
// Not all backends support soft-delete (SQLite does hard delete).
// Use type assertion to check if a SessionStorage supports soft-delete:
//
//	if sds, ok := store.(SoftDeleteStorage); ok {
//	    sds.RestoreSession(ctx, sessionID)
//	}
type SoftDeleteStorage interface {
	// SoftDeleteSession marks a session as deleted without removing data.
	// The session can be restored with RestoreSession.
	SoftDeleteSession(ctx context.Context, sessionID string) error

	// RestoreSession restores a soft-deleted session.
	RestoreSession(ctx context.Context, sessionID string) error

	// PurgeDeleted permanently removes all soft-deleted data older than the grace period.
	PurgeDeleted(ctx context.Context, graceInterval string) error
}

// Compile-time check: SessionStore (SQLite) implements SessionStorage.
var _ SessionStorage = (*SessionStore)(nil)
var _ RunAttribution = (*SessionStore)(nil)
var _ ConversationRouting = (*SessionStore)(nil)
var _ ToolHistory = (*SessionStore)(nil)
var _ Rewinder = (*SessionStore)(nil)
