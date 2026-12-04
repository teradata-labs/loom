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
	"sync"

	"go.uber.org/zap"
)

// SessionStorage defines the backend-agnostic interface for session persistence.
// Implementations include SQLite (SessionStore) and PostgreSQL (postgres.SessionStore).
// All operations must be safe for concurrent use.
type SessionStorage interface {
	// Sessions
	SaveSession(ctx context.Context, session *Session) error
	// LoadSession returns the caller's session. A session that is not there,
	// or not the caller's, is (nil, nil) or an error that wraps
	// ErrSessionNotFound; the agent's reload (Memory.GetOrCreateSession)
	// then starts the session empty. Any other error is logged at error
	// level, and the session also starts empty in memory.
	//
	// The owner filter must be part of the query, before any row is read
	// into a Session: a row of another user must never be what makes the
	// load fail. The server (server.MultiAgentServer) answers UNAVAILABLE for
	// a load that failed only when the store also implements
	//
	//	CallerOwnsSession(ctx context.Context, sessionID string) (bool, error)
	//
	// and that query, scoped to the caller and reading no session data, says
	// the row is the caller's own. loom's SQLite and Postgres stores
	// implement it. Without it, a session whose load failed and whose row
	// exists is answered NOT_FOUND, as another user's session is.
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
	//
	// An error must not depend on who owns the id: the server answers
	// UNAVAILABLE for every id while SessionExists fails.
	SessionExists(ctx context.Context, sessionID string) (bool, error)

	// Messages
	//
	// SaveMessage derives the row's turn at insert (HLD §4.5): the turnStart
	// site — the Chat()-entry user message, the only turn-incrementing event —
	// computes turn = COALESCE(MAX(turn),0)+1 for the session; every other site
	// uses the same subquery without the +1. The store stamps the derived seq
	// and turn back onto msg.
	SaveMessage(ctx context.Context, sessionID string, msg *Message, turnStart bool) error

	// LoadMessages and LoadSession return the session's unfolded rows, seq
	// ascending, each assistant row with every call its tool_calls_json
	// holds. A store does not repair the rows after a fold: when a fold
	// keeps an assistant row for its words, the row's stored calls stay and
	// only their results are folded. The agent's reload
	// (Memory.GetOrCreateSession, dropFoldedCalls) reads the folded results
	// through ListMessagesBySeqRange and removes those calls itself, so every
	// SessionStorage gets the same context back.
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

	// Relief transaction (HLD §5.2 — write-once flags, one transaction per
	// operation):
	//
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

// CostStorage is the optional operation a store offers when it can sum what a
// session cost where the rows are kept, so a host shows a cost without loading
// the messages. loom's SQLite and Postgres stores implement it; use a type
// assertion:
//
//	if cs, ok := store.(CostStorage); ok {
//	    usd, err := cs.SessionCost(ctx, sessionID)
//	}
type CostStorage interface {
	// SessionCost is the sum of cost_usd over every message of the session,
	// the rows relief folded away included: a fold hides a row from the
	// model, not from the ledger. A session the caller does not own reads as
	// zero, as it reads as missing everywhere else.
	SessionCost(ctx context.Context, sessionID string) (float64, error)
}

// ResultRewriter is the optional operation a store offers to replace the
// content of tool result rows. It exists for one case: a step whose results
// together are too large for the context is answered by replacing them with a
// note the model can act on, and the stored rows must say what the model was
// sent. loom's SQLite and Postgres stores implement it; a row the caller does
// not own is left unchanged. A call that names rows but changes none returns
// an error wrapping ErrNoToolResultsRewritten, so the caller
// (SegmentedMemory.ReplaceInFlightResults) warns that memory and store now
// differ instead of taking the rewrite as done.
type ResultRewriter interface {
	RewriteToolResults(ctx context.Context, sessionID string, seqs []int64, content string) error
}

// SessionRowCreator is the optional operation a store offers to create a
// session's row only when none exists. CreateSessionIfAbsent inserts the row
// for session and leaves an existing row unchanged; it reports whether it
// inserted. Memory.ensurePendingSessionRow uses it at each entry into the
// conversation loop, before the session lease is taken and before the first
// message save (the lease row and the message rows reference the session
// row), so a stand-in is never saved over a row that another process created
// in the meantime. A store without it is checked with SessionExists, then
// loaded, and saved with SaveSession only when the session does not load;
// that leaves a short window for the race, between the load and the save.
// loom's SQLite and Postgres stores implement it; use a type assertion.
type SessionRowCreator interface {
	CreateSessionIfAbsent(ctx context.Context, session *Session) (bool, error)
}

// AtomicSessionWriter is the optional operation a store offers to make
// several session writes one transaction. WriteAtomically calls write once,
// on the calling goroutine. It commits what write wrote when write returns
// nil. It rolls all of it back when write returns an error, which it then
// returns, when write panics, and when the store is lost before the commit.
// Nothing that write wrote is visible to another caller before the commit.
//
// Agent.ForkSession uses it to claim the fork's id and copy the parent's
// rows and folds as one unit, so a fork that fails part way leaves no row
// and its id free. A store without it keeps the separate writes and removes
// a failed fork with DeleteSession.
//
// Inside write, and with the ctx write is given, CreateSessionIfAbsent,
// SaveSession, SaveMessage and FoldMessages belong to the transaction. No
// other operation is part of the contract, and write must not call one: the
// SQLite store holds its lock for the transaction, so an operation that
// takes the lock would wait for itself. The ctx is not for use after write
// returns or on another goroutine.
//
// The transaction belongs to the store that opened it, and only that store
// joins it. Another store that write hands the ctx to is not part of it,
// also when it is on the same database. loom's Postgres store joins by
// store and not by connection pool, and its SQLite store by store too: a
// HITL, event-log or task write made with the ctx is a transaction of its
// own. It commits by itself, it does not see the rows write has written,
// and the rollback of this transaction does not undo it. So write must not
// pass the ctx to another store and expect one unit.
//
// On loom's SQLite store the lock is held for all of write, so every session
// read and write on that store waits until a fork ends. The transaction
// also holds the write lock of the database file, from its first write (a
// fork's first statement, the claim of the id) until it ends. loom's SQLite
// backend (pkg/storage/backend) opens the event log, which holds the
// session lease, and the task, checkpoint and graph memory stores on the
// same file, each on a connection of its own with a busy timeout of 5 s. A
// write of any of them waits for the fork, and fails with "database is
// locked" when the fork holds the lock for more than 5 s. So while such a
// fork runs, a new turn of another session that the agent holds in memory
// fails when it takes its lease ("taking the session lease: acquire session
// lease: database is locked"). A turn that reads its session from the store
// first waits for the fork in that read. A read on the other connections
// does not wait: the file is in WAL mode.
//
// In this repository only the state machine engine forks
// (orchestration.StateMachineExecutor): on the first turn of an agent state
// in a run, when the state's spec names a parent (fork_of) or a run variable
// fork:<agent> names one, and that conversation exists. No host in this
// repository sets the variable, and no example workflow sets fork_of.
//
// Measured on
// 2026-12-02 (a SQLite file, no race detector, rows of about 0.6 KiB, an
// Apple M4 Pro laptop that ran other work at the time): a fork of a 500-row
// parent held the lock for about 0.3 s (0.25 s to 0.41 s), and a fork of a
// 5,000-row parent with no fold for about 3 s (2.9 s to 3.3 s). A reader of
// another session waited that long. A parent with a fold costs more: the
// fork folds the same rows, each folded row is an update of messages, and
// the update trigger of the search index (messages_fts5_update) scans that
// index for each one. A 5,000-row parent with 936 folded rows held the lock
// for 4.3 s to 6.2 s in a database with only the parent in it, and for
// 12.5 s to 13.2 s in a database with 35,000 other rows. loom's Postgres
// store takes no store lock; its transaction holds one connection.
//
// loom's SQLite and Postgres stores implement it; use a type assertion.
type AtomicSessionWriter interface {
	WriteAtomically(ctx context.Context, write func(ctx context.Context) error) error
}

// ErrSessionNotFound is the error a SessionStorage wraps when LoadSession
// finds no session with the id for the caller. Memory.GetOrCreateSession
// takes it as a new session and logs nothing. Any other load error is checked
// with SessionExists: no row is a new session too; a row, or no answer, is a
// failed load, logged and retried by the next turn.
var ErrSessionNotFound = errors.New("session not found")

// ErrSessionNotLoaded is returned by an operation that needs a session's
// stored history (Chat, CompactSession, ResumeSession, ResolveExecutionGap,
// ResumeChat) when the store failed to load the session
// and it is still served as an empty stand-in. Retry once the store answers.
var ErrSessionNotLoaded = errors.New("the session could not be loaded from the store")

// ErrNoToolResultsRewritten is the error a ResultRewriter wraps when it was
// given rows to rewrite and changed none of them: the caller does not own
// the session (for example a context without the owner's user id), or no
// given row is a tool result of the session. A reload then sends the stored
// results, not the note the model was sent.
var ErrNoToolResultsRewritten = errors.New("no tool result row was rewritten")

// RowUsageAdder is the optional operation a store offers to add what LLM
// calls cost to a row it already holds. It exists for one case: a turn that
// ends on an error after calls that the provider billed but no row holds yet
// (a fold call, which writes no row; a reply the loop asked again for). The
// agent then adds their cost to the turn's last stored row, so the session's
// rows still sum to what the provider billed and no new row is written. It
// adds the figures a carried row gets (carryFoldCost): cost_usd, token_count
// (TotalTokens), output_tokens and thinking_tokens; the input figures stay the
// row's own. loom's SQLite and Postgres stores implement it; a row the caller
// does not own is left unchanged and is an error. A store without it loses
// that amount from its rows, and the agent logs that once.
type RowUsageAdder interface {
	AddRowUsage(ctx context.Context, sessionID string, seq int64, u Usage) error
}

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

// The two interfaces below are optional, like SoftDeleteStorage: a
// SessionStorage may implement either, and a feature that needs one checks
// for it with a type assertion. loom's own stores implement both. A store
// that does not still serves every turn; only that feature is unavailable.

// RunAttribution binds sessions to the workflow run that created them, so the
// cost of a run is a sum over its sessions. The state-machine executor stamps
// each session it opens (Agent.StampSessionRunID).
type RunAttribution interface {
	// StampRunID binds a session to the run that created it, once. A caller
	// that stamps twice with different values keeps the first (the write
	// requires an empty run_id). Empty runID is a no-op.
	StampRunID(ctx context.Context, sessionID, runID string) error
	// SessionsInRun returns every session StampRunID bound to runID. Empty
	// for a runID no session was stamped with.
	SessionsInRun(ctx context.Context, runID string) ([]string, error)
}

// ToolHistory reads back what a session's tools did: which, how long, how much
// came back, and what failed, oldest first.
type ToolHistory interface {
	ToolExecutions(ctx context.Context, sessionID string) ([]ToolRecord, error)
}

// Rewinder removes exchanges that should not have happened. Distinct from
// relief, which shrinks what a turn costs while keeping it in the history.
type Rewinder interface {
	// TruncateFrom deletes every message from the given turn onward and
	// reports the row count. Turn is the unit because a turn groups a user
	// message with every call it caused, so a tool call is never orphaned.
	TruncateFrom(ctx context.Context, sessionID string, turn int) (int, error)
	// MaxTurn reports the highest turn in a session, 0 when it has none.
	MaxTurn(ctx context.Context, sessionID string) (int, error)
}

// Compile-time check: SessionStore (SQLite) implements SessionStorage.
var _ SessionStorage = (*SessionStore)(nil)

var _ Rewinder = (*SessionStore)(nil)
var _ RunAttribution = (*SessionStore)(nil)
var _ ToolHistory = (*SessionStore)(nil)

// warnOnce logs msg the first time key is seen in this process.
func warnOnce(key, msg string, fields ...zap.Field) {
	if _, done := warnedOnce.LoadOrStore(key, true); done {
		return
	}
	zap.L().Warn(msg, fields...)
}

var warnedOnce sync.Map
