// Copyright 2026 Teradata
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
package postgres

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/teradata-labs/loom/pkg/agent"
	"github.com/teradata-labs/loom/pkg/eventlog"
	llmtypes "github.com/teradata-labs/loom/pkg/llm/types"
	"github.com/teradata-labs/loom/pkg/shuttle"
)

// eventLogFixture is an event log store connected as an RLS-subject role (see
// rlsSubjectPool), plus the admin pool for seeding and cleanup. Tests against
// the superuser connection would pass whether or not the policies work.
type eventLogFixture struct {
	admin *pgxpool.Pool
	app   *pgxpool.Pool
	store *EventLogStore
}

func newEventLogFixture(t *testing.T) *eventLogFixture {
	t.Helper()
	admin := migratedAdminPool(t)
	app := rlsSubjectPool(t, admin)
	return &eventLogFixture{admin: admin, app: app, store: NewEventLogStore(app, nil)}
}

// session seeds a sessions row owned by a fresh user and returns that user's
// context and the session ID.
func (f *eventLogFixture) session(t *testing.T) (context.Context, string) {
	t.Helper()
	userID := "evtlog-user-" + uuid.NewString()
	sessionID := "evtlog-sess-" + uuid.NewString()
	_, err := f.admin.Exec(context.Background(),
		"INSERT INTO sessions (id, agent_id, user_id) VALUES ($1, 'agent-1', $2)", sessionID, userID)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = f.admin.Exec(context.Background(), "DELETE FROM sessions WHERE id = $1", sessionID)
	})
	return ContextWithUserID(context.Background(), userID), sessionID
}

func TestExecutionEventTables_RLSForced(t *testing.T) {
	admin := migratedAdminPool(t)
	requireForcedRLS(t, admin, "execution_events")
	requireForcedRLS(t, admin, "execution_leases")
}

func TestEventLogStore_RecordIntentThenResult_LoadEventsOrdered(t *testing.T) {
	f := newEventLogFixture(t)
	ctx, sessionID := f.session(t)

	require.NoError(t, f.store.RecordIntent(ctx, sessionID, 0, 0, eventlog.EventLLMCallIntent, "", []byte(`{"model":"test"}`)))
	require.NoError(t, f.store.RecordResult(ctx, sessionID, 0, 0, eventlog.EventLLMCallResult, "", []byte(`{"content":"hi"}`)))
	require.NoError(t, f.store.RecordIntent(ctx, sessionID, 0, 0, eventlog.EventToolCallIntent, "call-1", []byte(`{"tool_name":"search"}`)))

	events, err := f.store.LoadEvents(ctx, sessionID)
	require.NoError(t, err)
	require.Len(t, events, 3)
	require.Equal(t, eventlog.EventLLMCallIntent, events[0].EventType)
	require.Equal(t, eventlog.EventLLMCallResult, events[1].EventType)
	require.Equal(t, "call-1", events[2].ToolUseID)
}

func TestEventLogStore_RecordIntent_IdempotentOnRetry(t *testing.T) {
	f := newEventLogFixture(t)
	ctx, sessionID := f.session(t)

	for i := 0; i < 3; i++ {
		require.NoError(t, f.store.RecordIntent(ctx, sessionID, 0, 0, eventlog.EventToolCallIntent, "call-1", []byte(`{"a": 1}`)), "attempt %d", i)
	}
	events, err := f.store.LoadEvents(ctx, sessionID)
	require.NoError(t, err)
	require.Len(t, events, 1, "identical retries must leave one row")
}

// Two writers recording different calls at the same step and position must
// not have the second one silently dropped.
func TestEventLogStore_RecordIntent_DifferentPayloadConflicts(t *testing.T) {
	f := newEventLogFixture(t)
	ctx, sessionID := f.session(t)

	require.NoError(t, f.store.RecordIntent(ctx, sessionID, 3, 0, eventlog.EventToolCallIntent, "a", []byte(`{"tool_name":"one"}`)))
	err := f.store.RecordIntent(ctx, sessionID, 3, 0, eventlog.EventToolCallIntent, "b", []byte(`{"tool_name":"two"}`))
	require.True(t, errors.Is(err, eventlog.ErrEventConflict), "got %v, want ErrEventConflict", err)
}

func TestEventLogStore_NextStepIndex_ZeroThenIncrementing(t *testing.T) {
	f := newEventLogFixture(t)
	ctx, sessionID := f.session(t)

	next, err := f.store.NextStepIndex(ctx, sessionID)
	require.NoError(t, err)
	require.Equal(t, 0, next)

	require.NoError(t, f.store.RecordIntent(ctx, sessionID, 0, 0, eventlog.EventLLMCallIntent, "", []byte(`{}`)))
	require.NoError(t, f.store.RecordIntent(ctx, sessionID, 1, 0, eventlog.EventLLMCallIntent, "", []byte(`{}`)))
	next, err = f.store.NextStepIndex(ctx, sessionID)
	require.NoError(t, err)
	require.Equal(t, 2, next)
}

func TestEventLogStore_SessionLease(t *testing.T) {
	f := newEventLogFixture(t)

	t.Run("one holder at a time", func(t *testing.T) {
		ctx, sessionID := f.session(t)
		won, err := f.store.AcquireSessionLease(ctx, sessionID, "h1", time.Minute)
		require.NoError(t, err)
		require.True(t, won, "the session's owner must be able to take its lease")
		won, err = f.store.AcquireSessionLease(ctx, sessionID, "h2", time.Minute)
		require.NoError(t, err)
		require.False(t, won)
		won, err = f.store.AcquireSessionLease(ctx, sessionID, "h1", time.Minute)
		require.NoError(t, err)
		require.True(t, won, "the holder may re-acquire its own lease")
	})

	t.Run("concurrent acquires have exactly one winner", func(t *testing.T) {
		ctx, sessionID := f.session(t)
		const n = 8
		var wg sync.WaitGroup
		wins := make(chan string, n)
		for i := 0; i < n; i++ {
			holder := uuid.NewString()
			wg.Add(1)
			go func() {
				defer wg.Done()
				won, err := f.store.AcquireSessionLease(ctx, sessionID, holder, time.Minute)
				if err == nil && won {
					wins <- holder
				}
			}()
		}
		wg.Wait()
		close(wins)
		require.Len(t, wins, 1)
	})

	t.Run("expired lease is taken over and the old holder loses it", func(t *testing.T) {
		ctx, sessionID := f.session(t)
		won, err := f.store.AcquireSessionLease(ctx, sessionID, "h1", -time.Second)
		require.NoError(t, err)
		require.True(t, won)
		won, err = f.store.AcquireSessionLease(ctx, sessionID, "h2", time.Minute)
		require.NoError(t, err)
		require.True(t, won, "an expired lease must be reclaimable")
		held, err := f.store.RenewSessionLease(ctx, sessionID, "h1", time.Minute)
		require.NoError(t, err)
		require.False(t, held, "the old holder must learn it lost the lease")
	})

	t.Run("renewal keeps the lease past its first expiry", func(t *testing.T) {
		ctx, sessionID := f.session(t)
		won, err := f.store.AcquireSessionLease(ctx, sessionID, "h1", -time.Second)
		require.NoError(t, err)
		require.True(t, won)
		held, err := f.store.RenewSessionLease(ctx, sessionID, "h1", time.Minute)
		require.NoError(t, err)
		require.True(t, held)
		won, err = f.store.AcquireSessionLease(ctx, sessionID, "h2", time.Minute)
		require.NoError(t, err)
		require.False(t, won, "a renewed lease must not be taken over")
	})

	t.Run("only the holder releases", func(t *testing.T) {
		ctx, sessionID := f.session(t)
		_, err := f.store.AcquireSessionLease(ctx, sessionID, "h1", time.Minute)
		require.NoError(t, err)
		require.NoError(t, f.store.ReleaseSessionLease(ctx, sessionID, "h2"))
		won, err := f.store.AcquireSessionLease(ctx, sessionID, "h2", time.Minute)
		require.NoError(t, err)
		require.False(t, won, "a release by another holder must not clear the lease")
		require.NoError(t, f.store.ReleaseSessionLease(ctx, sessionID, "h1"))
		won, err = f.store.AcquireSessionLease(ctx, sessionID, "h2", time.Minute)
		require.NoError(t, err)
		require.True(t, won)
	})
}

func TestEventLogStore_Prune(t *testing.T) {
	f := newEventLogFixture(t)
	ctx, sessionID := f.session(t)

	for step := 0; step < 4; step++ {
		require.NoError(t, f.store.RecordIntent(ctx, sessionID, step, 0, eventlog.EventLLMCallIntent, "", []byte(`{}`)))
	}
	require.NoError(t, f.store.PruneResolvedStep(ctx, sessionID, 3))
	require.NoError(t, f.store.PruneStepsBefore(ctx, sessionID, 2))

	events, err := f.store.LoadEvents(ctx, sessionID)
	require.NoError(t, err)
	require.Len(t, events, 1)
	require.Equal(t, 2, events[0].StepIndex)
}

// TestEventLogStore_TenantIsolation covers the cross-tenant cases from review
// round 1: another user must not read, write, delete or lease events on a
// session it does not own.
func TestEventLogStore_TenantIsolation(t *testing.T) {
	f := newEventLogFixture(t)
	ctxA, sessionID := f.session(t)
	ctxB, _ := f.session(t) // user B, with a session of its own

	require.NoError(t, f.store.RecordIntent(ctxA, sessionID, 0, 0, eventlog.EventToolCallIntent, "c", []byte(`{"tool_name":"a","input":"secret"}`)))

	events, err := f.store.LoadEvents(ctxB, sessionID)
	require.NoError(t, err)
	require.Empty(t, events, "user B read user A's events")
	next, err := f.store.NextStepIndex(ctxB, sessionID)
	require.NoError(t, err)
	require.Equal(t, 0, next, "user B saw user A's step counter")

	err = f.store.RecordIntent(ctxB, sessionID, 5, 0, eventlog.EventToolCallIntent, "c", []byte(`{"tool_name":"b"}`))
	require.Error(t, err, "user B wrote an event into user A's session")

	require.NoError(t, f.store.PruneResolvedStep(ctxB, sessionID, 0))
	require.NoError(t, f.store.PruneStepsBefore(ctxB, sessionID, 10))
	eventsA, err := f.store.LoadEvents(ctxA, sessionID)
	require.NoError(t, err)
	require.Len(t, eventsA, 1, "user B's prunes deleted user A's events")

	_, err = f.store.AcquireSessionLease(ctxB, sessionID, "b", time.Minute)
	require.Error(t, err, "user B took a lease on user A's session")
	won, err := f.store.AcquireSessionLease(ctxA, sessionID, "a", time.Minute)
	require.NoError(t, err)
	require.True(t, won, "user A could not lease its own session")
	held, err := f.store.RenewSessionLease(ctxB, sessionID, "a", time.Minute)
	require.NoError(t, err)
	require.False(t, held, "user B renewed user A's lease")
	require.NoError(t, f.store.ReleaseSessionLease(ctxB, sessionID, "a"))
	held, err = f.store.RenewSessionLease(ctxA, sessionID, "a", time.Minute)
	require.NoError(t, err)
	require.True(t, held, "user B released user A's lease")

	// The policy itself, not only the store's WHERE clauses, hides A's rows.
	var visible int
	require.NoError(t, execInTx(ctxB, f.app, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, "SELECT count(*) FROM execution_events WHERE session_id = $1", sessionID).Scan(&visible)
	}))
	require.Zero(t, visible, "row-level security let user B see user A's events")
}

// pgOutageSessions is the Postgres session store with LoadSession,
// SessionExists and CreateSessionIfAbsent failing while down, as an
// unreachable database does.
type pgOutageSessions struct {
	*SessionStore
	down atomic.Bool
}

var errPGDown = errors.New("dial tcp: connection refused")

func (s *pgOutageSessions) LoadSession(ctx context.Context, id string) (*agent.Session, error) {
	if s.down.Load() {
		return nil, errPGDown
	}
	return s.SessionStore.LoadSession(ctx, id)
}

func (s *pgOutageSessions) SessionExists(ctx context.Context, id string) (bool, error) {
	if s.down.Load() {
		return false, errPGDown
	}
	return s.SessionStore.SessionExists(ctx, id)
}

func (s *pgOutageSessions) CreateSessionIfAbsent(ctx context.Context, session *agent.Session) (bool, error) {
	if s.down.Load() {
		return false, errPGDown
	}
	return s.SessionStore.CreateSessionIfAbsent(ctx, session)
}

// replyLLM answers every call with the same text.
type replyLLM struct{}

func (replyLLM) Chat(context.Context, []llmtypes.Message, []shuttle.Tool) (*llmtypes.LLMResponse, error) {
	return &llmtypes.LLMResponse{Content: "answered", Usage: llmtypes.Usage{InputTokens: 5, OutputTokens: 2}}, nil
}
func (replyLLM) Name() string  { return "pg-test" }
func (replyLLM) Model() string { return "pg-test-v1" }

// E7 on Postgres, under the caller's row-security context: a new session
// first seen during an outage has no row, and the lease row references it.
// Once the store answers, the next turn creates the row before the lease and
// runs. A session that has a row keeps its stored row unchanged.
func TestChat_ExecutionLogSessionFirstSeenInAnOutageRecovers_Postgres(t *testing.T) {
	f := newEventLogFixture(t)
	for _, tc := range []struct {
		name   string
		stored bool
	}{
		{"new session", false},
		{"stored session", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			userID := "e7-user-" + uuid.NewString()
			sessionID := "e7-sess-" + uuid.NewString()
			ctx := ContextWithUserID(context.Background(), userID)
			t.Cleanup(func() {
				_, _ = f.admin.Exec(context.Background(), "DELETE FROM sessions WHERE id = $1", sessionID)
			})
			sessions := NewSessionStore(f.app, nil, zap.NewNop())
			if tc.stored {
				require.NoError(t, sessions.SaveSession(ctx, &agent.Session{
					ID: sessionID, AgentID: "e7-agent", Name: "stored name",
					Context: map[string]interface{}{"kept": "yes"}, CreatedAt: time.Now(), UpdatedAt: time.Now(),
				}), "seed the stored row")
			}
			outage := &pgOutageSessions{SessionStore: sessions}
			outage.down.Store(true)
			cfg := agent.DefaultConfig()
			cfg.PatternConfig = agent.DefaultPatternConfig()
			cfg.PatternConfig.UseLLMClassifier = false
			ag := agent.NewAgent(nil, replyLLM{}, agent.WithConfig(cfg), agent.WithName("e7-agent"),
				agent.WithMemory(agent.NewMemoryWithStore(outage)), agent.WithEventLog(f.store))

			_, err := ag.Chat(ctx, sessionID, "first")
			require.Error(t, err, "a turn during the outage fails")

			outage.down.Store(false)
			resp, err := ag.Chat(ctx, sessionID, "after recovery")
			require.NoError(t, err, "the first turn after the store recovers runs")
			require.Equal(t, "answered", resp.Content, "the turn reached the model")

			got, err := sessions.LoadSession(ctx, sessionID)
			require.NoError(t, err, "the session row is readable by its owner")
			require.NotNil(t, got, "the session row exists")
			found := false
			for _, m := range got.Messages {
				found = found || m.Content == "after recovery"
			}
			require.True(t, found, "the turn's message is stored")
			if tc.stored {
				require.Equal(t, "yes", got.Context["kept"], "the stored row was not overwritten by the stand-in")
			}
		})
	}
}

// pgSaveBlipSessions is the Postgres session store whose next failSaves
// SaveSession calls fail, and whose CreateSessionIfAbsent fails while
// createDown is set, as a database that refuses writes for a while does.
// Reads pass through, so the load of a new session answers "not found".
type pgSaveBlipSessions struct {
	*SessionStore
	failSaves  atomic.Int32
	createDown atomic.Bool
}

func (s *pgSaveBlipSessions) SaveSession(ctx context.Context, session *agent.Session) error {
	if s.failSaves.Add(-1) >= 0 {
		return errPGDown
	}
	return s.SessionStore.SaveSession(ctx, session)
}

func (s *pgSaveBlipSessions) CreateSessionIfAbsent(ctx context.Context, session *agent.Session) (bool, error) {
	if s.createDown.Load() {
		return false, errPGDown
	}
	return s.SessionStore.CreateSessionIfAbsent(ctx, session)
}

// Pre-PR review R2 on Postgres, under the caller's row-security context: the
// first save of a new session failed, so the session was cached with no row,
// and with the execution log on every later turn failed on the session lease
// (its row references the session row). The session is now marked, and the
// turn creates the row before it takes the lease.
func TestChat_ExecutionLogNewSessionRecoversFromAFailedFirstSave_Postgres(t *testing.T) {
	f := newEventLogFixture(t)
	for _, tc := range []struct {
		name       string
		createDown bool // CreateSessionIfAbsent also fails during turn 1
		turn1Fails bool
	}{
		{name: "one failed save"},
		{name: "every write fails during turn 1", createDown: true, turn1Fails: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			userID := "r2-user-" + uuid.NewString()
			sessionID := "r2-sess-" + uuid.NewString()
			ctx := ContextWithUserID(context.Background(), userID)
			t.Cleanup(func() {
				_, _ = f.admin.Exec(context.Background(), "DELETE FROM sessions WHERE id = $1", sessionID)
			})
			sessions := NewSessionStore(f.app, nil, zap.NewNop())
			blip := &pgSaveBlipSessions{SessionStore: sessions}
			blip.failSaves.Store(1)
			blip.createDown.Store(tc.createDown)
			cfg := agent.DefaultConfig()
			cfg.PatternConfig = agent.DefaultPatternConfig()
			cfg.PatternConfig.UseLLMClassifier = false
			ag := agent.NewAgent(nil, replyLLM{}, agent.WithConfig(cfg), agent.WithName("r2-agent"),
				agent.WithMemory(agent.NewMemoryWithStore(blip)), agent.WithEventLog(f.store))

			_, err := ag.Chat(ctx, sessionID, "first")
			if tc.turn1Fails {
				require.Error(t, err, "turn 1 has no session row and is refused")
			} else {
				require.NoError(t, err, "turn 1 runs: the row is created before the lease")
			}

			// The store accepts writes again.
			blip.createDown.Store(false)
			blip.failSaves.Store(0)
			resp, err := ag.Chat(ctx, sessionID, "second")
			require.NoError(t, err, "the turn after the failed save runs")
			require.Equal(t, "answered", resp.Content, "the turn reached the model")
			_, err = ag.Chat(ctx, sessionID, "third")
			require.NoError(t, err, "a later turn runs too")

			got, err := sessions.LoadSession(ctx, sessionID)
			require.NoError(t, err, "the session row is readable by its owner")
			require.NotNil(t, got, "the session row exists")
			var contents []string
			for _, m := range got.Messages {
				contents = append(contents, m.Content)
			}
			require.Contains(t, contents, "second", "the message of the turn after the failed save is stored")
			require.Contains(t, contents, "third", "the message of the later turn is stored")
			var owner string
			require.NoError(t, f.admin.QueryRow(context.Background(),
				"SELECT user_id FROM sessions WHERE id = $1", sessionID).Scan(&owner), "the row is in the table")
			require.Equal(t, userID, owner, "the row belongs to the caller")
		})
	}
}

// The session lease with no execution log (agent.WithSessionLeases), on
// Postgres and under the caller's row-security context: every turn takes the
// lease, and the lease row references the session row. A new session whose
// row cannot be created is refused with an error that names the missing row,
// not with the foreign key failure of the lease statement. Once the store
// accepts writes, the turn creates the row before it takes the lease.
func TestChat_SessionLeaseWithoutExecutionLog_AMissingSessionRow_Postgres(t *testing.T) {
	f := newEventLogFixture(t)
	for _, tc := range []struct {
		name       string
		createDown bool // CreateSessionIfAbsent also fails during turn 1
		turn1Fails bool
	}{
		{name: "one failed save"},
		{name: "every write fails during turn 1", createDown: true, turn1Fails: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			userID := "lease-user-" + uuid.NewString()
			sessionID := "lease-sess-" + uuid.NewString()
			ctx := ContextWithUserID(context.Background(), userID)
			t.Cleanup(func() {
				_, _ = f.admin.Exec(context.Background(), "DELETE FROM sessions WHERE id = $1", sessionID)
			})
			sessions := NewSessionStore(f.app, nil, zap.NewNop())
			blip := &pgSaveBlipSessions{SessionStore: sessions}
			blip.failSaves.Store(1)
			blip.createDown.Store(tc.createDown)
			cfg := agent.DefaultConfig()
			cfg.PatternConfig = agent.DefaultPatternConfig()
			cfg.PatternConfig.UseLLMClassifier = false
			ag := agent.NewAgent(nil, replyLLM{}, agent.WithConfig(cfg), agent.WithName("lease-agent"),
				agent.WithMemory(agent.NewMemoryWithStore(blip)), agent.WithSessionLeases(f.store))

			_, err := ag.Chat(ctx, sessionID, "first")
			if tc.turn1Fails {
				require.Error(t, err, "turn 1 has no session row and is refused")
				require.ErrorIs(t, err, errPGDown, "the error must carry the store's own failure")
				require.ErrorContains(t, err, "creating the row of session "+sessionID, "the error must name the missing row")
				require.NotContains(t, err.Error(), "execution_leases", "the turn must be refused before the lease statement runs")
			} else {
				require.NoError(t, err, "turn 1 runs: the row is created before the lease")
			}

			// The store accepts writes again.
			blip.createDown.Store(false)
			blip.failSaves.Store(0)
			_, err = ag.Chat(ctx, sessionID, "second")
			require.NoError(t, err, "the turn after the failed save runs")

			got, err := sessions.LoadSession(ctx, sessionID)
			require.NoError(t, err, "the session row is readable by its owner")
			require.NotNil(t, got, "the session row exists")
			var stored []string
			for _, m := range got.Messages {
				stored = append(stored, m.Role+":"+m.Content)
			}
			want := []string{"user:first", "assistant:answered", "user:second", "assistant:answered"}
			if tc.turn1Fails {
				want = want[2:]
			}
			require.Equal(t, want, stored, "the stored messages must be those of the turns that ran")
			var owner string
			require.NoError(t, f.admin.QueryRow(context.Background(),
				"SELECT user_id FROM sessions WHERE id = $1", sessionID).Scan(&owner), "the row is in the table")
			require.Equal(t, userID, owner, "the row belongs to the caller")
			// Each turn that held the lease moved the count twice; the
			// refused turn held none, so it moved nothing.
			var turns int64
			require.NoError(t, f.admin.QueryRow(context.Background(),
				"SELECT turns FROM sessions WHERE id = $1", sessionID).Scan(&turns), "the row has a turn count")
			wantTurns := int64(4)
			if tc.turn1Fails {
				wantTurns = 2
			}
			require.Equal(t, wantTurns, turns, "the turn count must be two for each turn that took the lease")
		})
	}
}

// Pre-PR review round 2, R12 on Postgres, under the caller's row-security
// context and with no execution log: the first save of a new session failed,
// so the session had no row for the whole turn. Each message save of that
// turn failed the foreign key, and the turn's messages were never stored.
// The turn now creates the row before its first message save.
func TestChat_NoExecutionLogKeepsTheMessagesOfATurnWhoseFirstSaveFailed_Postgres(t *testing.T) {
	f := newEventLogFixture(t)
	userID := "r12-user-" + uuid.NewString()
	sessionID := "r12-sess-" + uuid.NewString()
	ctx := ContextWithUserID(context.Background(), userID)
	t.Cleanup(func() {
		_, _ = f.admin.Exec(context.Background(), "DELETE FROM sessions WHERE id = $1", sessionID)
	})
	sessions := NewSessionStore(f.app, nil, zap.NewNop())
	blip := &pgSaveBlipSessions{SessionStore: sessions}
	blip.failSaves.Store(1)
	cfg := agent.DefaultConfig()
	cfg.PatternConfig = agent.DefaultPatternConfig()
	cfg.PatternConfig.UseLLMClassifier = false
	ag := agent.NewAgent(nil, replyLLM{}, agent.WithConfig(cfg), agent.WithName("r12-agent"),
		agent.WithMemory(agent.NewMemoryWithStore(blip)))

	_, err := ag.Chat(ctx, sessionID, "first")
	require.NoError(t, err, "turn 1 runs")
	_, err = ag.Chat(ctx, sessionID, "second")
	require.NoError(t, err, "turn 2 runs")

	got, err := sessions.LoadSession(ctx, sessionID)
	require.NoError(t, err, "the session row is readable by its owner")
	require.NotNil(t, got, "the session row exists")
	var stored []string
	for _, m := range got.Messages {
		stored = append(stored, m.Role+":"+m.Content)
	}
	require.Equal(t, []string{"user:first", "assistant:answered", "user:second", "assistant:answered"}, stored,
		"the stored messages must be those of both turns")
	var owner string
	require.NoError(t, f.admin.QueryRow(context.Background(),
		"SELECT user_id FROM sessions WHERE id = $1", sessionID).Scan(&owner), "the row is in the table")
	require.Equal(t, userID, owner, "the row belongs to the caller")
}

// CreateSessionIfAbsent inserts a missing row for the caller and leaves an
// existing row unchanged, under row security.
func TestSessionStore_CreateSessionIfAbsent_Postgres(t *testing.T) {
	f := newEventLogFixture(t)
	sessions := NewSessionStore(f.app, nil, zap.NewNop())
	ctx, sessionID := f.session(t) // seeded row, owned by ctx's user
	_, err := f.admin.Exec(context.Background(), "UPDATE sessions SET name = 'kept' WHERE id = $1", sessionID)
	require.NoError(t, err)

	created, err := sessions.CreateSessionIfAbsent(ctx, &agent.Session{ID: sessionID, AgentID: "other", Context: map[string]interface{}{}, CreatedAt: time.Now(), UpdatedAt: time.Now()})
	require.NoError(t, err, "an existing row is not an error")
	require.False(t, created, "nothing was inserted over the existing row")
	got, err := sessions.LoadSession(ctx, sessionID)
	require.NoError(t, err)
	require.Equal(t, "kept", got.Name, "the existing row is unchanged")
	require.Equal(t, "agent-1", got.AgentID, "the existing row's agent is unchanged")

	newID := "e7-new-" + uuid.NewString()
	t.Cleanup(func() { _, _ = f.admin.Exec(context.Background(), "DELETE FROM sessions WHERE id = $1", newID) })
	created, err = sessions.CreateSessionIfAbsent(ctx, &agent.Session{ID: newID, AgentID: "a", Context: map[string]interface{}{}, CreatedAt: time.Now(), UpdatedAt: time.Now()})
	require.NoError(t, err, "a missing row is created")
	require.True(t, created, "the row was inserted")
	exists, err := sessions.SessionExists(ctx, newID)
	require.NoError(t, err)
	require.True(t, exists, "the caller sees the new row")
}

// The holder of a live lease is readable; an expired lease has none.
func TestEventLogStore_SessionLeaseHolder(t *testing.T) {
	f := newEventLogFixture(t)
	ctx, sessionID := f.session(t)

	holder, remaining, err := f.store.SessionLeaseHolder(ctx, sessionID)
	require.NoError(t, err)
	require.Empty(t, holder, "a session nobody holds has a holder")
	require.Zero(t, remaining)

	won, err := f.store.AcquireSessionLease(ctx, sessionID, "h1", time.Minute)
	require.NoError(t, err)
	require.True(t, won)
	holder, remaining, err = f.store.SessionLeaseHolder(ctx, sessionID)
	require.NoError(t, err)
	require.Equal(t, "h1", holder)
	require.Greater(t, remaining, 50*time.Second, "a lease taken for a minute reports less than most of it left")
	require.LessOrEqual(t, remaining, time.Minute)

	require.NoError(t, f.store.ReleaseSessionLease(ctx, sessionID, "h1"))
	won, err = f.store.AcquireSessionLease(ctx, sessionID, "h2", -time.Second)
	require.NoError(t, err)
	require.True(t, won)
	holder, remaining, err = f.store.SessionLeaseHolder(ctx, sessionID)
	require.NoError(t, err)
	require.Empty(t, holder, "an expired lease still names its holder")
	require.Zero(t, remaining, "an expired lease still has time left")
}
