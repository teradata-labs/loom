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
package server

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/agent"
	llmtypes "github.com/teradata-labs/loom/pkg/llm/types"
	"github.com/teradata-labs/loom/pkg/observability"
	"github.com/teradata-labs/loom/pkg/shuttle"
	"github.com/teradata-labs/loom/pkg/storage/postgres"
)

// sessionRPC is one RPC that resolves its session through findSessionOwner.
type sessionRPC struct {
	name string
	// createsMissing: the RPC starts a new session under an id the store
	// does not have (Weave and StreamWeave). The others answer NOT_FOUND.
	createsMissing bool
	call           func(ctx context.Context, srv *MultiAgentServer, sessionID string) error
}

// sessionRPCs lists every RPC that goes through findSessionOwner: Weave and
// StreamWeave call it, the other three call it through sessionAgent.
var sessionRPCs = []sessionRPC{
	{name: "Weave", createsMissing: true, call: func(ctx context.Context, srv *MultiAgentServer, id string) error {
		_, err := srv.Weave(ctx, &loomv1.WeaveRequest{Query: "one more question", SessionId: id})
		return err
	}},
	{name: "StreamWeave", createsMissing: true, call: func(ctx context.Context, srv *MultiAgentServer, id string) error {
		return srv.StreamWeave(&loomv1.WeaveRequest{Query: "one more question", SessionId: id}, &mockStreamWeaveServer{ctx: ctx})
	}},
	{name: "CompactSession", call: func(ctx context.Context, srv *MultiAgentServer, id string) error {
		_, err := srv.CompactSession(ctx, &loomv1.CompactSessionRequest{SessionId: id})
		return err
	}},
	{name: "ResumeSession", call: func(ctx context.Context, srv *MultiAgentServer, id string) error {
		_, err := srv.ResumeSession(ctx, &loomv1.ResumeSessionRequest{SessionId: id})
		return err
	}},
	{name: "ResolveExecutionGap", call: func(ctx context.Context, srv *MultiAgentServer, id string) error {
		_, err := srv.ResolveExecutionGap(ctx, &loomv1.ResolveExecutionGapRequest{
			SessionId: id, Outcome: loomv1.ExecutionGapOutcome_EXECUTION_GAP_OUTCOME_FAILED})
		return err
	}},
}

// userTurnsLLM answers every call and remembers how many user messages the
// last call carried, so a test can tell a turn that ran on the stored history
// from one that ran on an empty session.
type userTurnsLLM struct {
	mu        sync.Mutex
	userTurns int
}

func (l *userTurnsLLM) Chat(_ context.Context, msgs []llmtypes.Message, _ []shuttle.Tool) (*llmtypes.LLMResponse, error) {
	n := 0
	for _, m := range msgs {
		if m.Role == "user" {
			n++
		}
	}
	l.mu.Lock()
	l.userTurns = n
	l.mu.Unlock()
	return &llmtypes.LLMResponse{Content: "a reply"}, nil
}
func (l *userTurnsLLM) Name() string  { return "store-test" }
func (l *userTurnsLLM) Model() string { return "store-test-v1" }
func (l *userTurnsLLM) lastUserTurns() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.userTurns
}

// faultyStore wraps a real session store and fails its load or its existence
// probe on demand. It embeds the SessionStorage interface, so it has no
// ownership probe: it is a store that implements the interface and nothing
// more, as a store written outside this repo may.
type faultyStore struct {
	agent.SessionStorage
	loadFails, existsFails atomic.Bool
	// loadErr is the error a failing load returns.
	loadErr error
}

func (s *faultyStore) LoadSession(ctx context.Context, id string) (*agent.Session, error) {
	if s.loadFails.Load() {
		return nil, s.loadErr
	}
	return s.SessionStorage.LoadSession(ctx, id)
}

func (s *faultyStore) SessionExists(ctx context.Context, id string) (bool, error) {
	if s.existsFails.Load() {
		return false, errors.New("faulty store: the existence probe failed")
	}
	return s.SessionStorage.SessionExists(ctx, id)
}

// faultyProbeStore is faultyStore with the ownership probe of the store it
// wraps, as loom's SQLite and Postgres stores have.
type faultyProbeStore struct {
	*faultyStore
	probe      sessionOwnershipProbe
	probeFails atomic.Bool
}

func (s *faultyProbeStore) CallerOwnsSession(ctx context.Context, id string) (bool, error) {
	if s.probeFails.Load() {
		return false, errors.New("faulty store: the ownership probe failed")
	}
	return s.probe.CallerOwnsSession(ctx, id)
}

// storeFixture is one real session store, and the way to make one of its
// session rows unreadable and readable again.
type storeFixture struct {
	name   string
	store  agent.SessionStorage
	damage func(t *testing.T, sessionID string)
	repair func(t *testing.T, sessionID string)
	// id returns an id no other run of the test uses (the Postgres database
	// is shared between runs).
	id func(prefix string) string
}

// sqliteFixture is a SQLite store. A row is made unreadable the way the
// review did it: a context_json that does not parse.
func sqliteFixture(t *testing.T) storeFixture {
	t.Helper()
	path := filepath.Join(t.TempDir(), "sessions.db")
	store, err := agent.NewSessionStore(path, observability.NewNoOpTracer())
	require.NoError(t, err, "the SQLite store must open")
	t.Cleanup(func() { _ = store.Close() })
	side, err := agent.OpenDB(agent.DBConfig{Path: path})
	require.NoError(t, err, "a second connection to the SQLite file must open")
	t.Cleanup(func() { _ = side.Close() })
	set := func(t *testing.T, sessionID, contextJSON string) {
		t.Helper()
		res, err := side.Exec("UPDATE sessions SET context_json = ? WHERE id = ?", contextJSON, sessionID)
		require.NoError(t, err, "the session row must update")
		n, err := res.RowsAffected()
		require.NoError(t, err, "the update must report its rows")
		require.EqualValues(t, 1, n, "exactly one session row must change")
	}
	return storeFixture{
		name:   "sqlite",
		store:  store,
		damage: func(t *testing.T, id string) { t.Helper(); set(t, id, "{not json") },
		repair: func(t *testing.T, id string) { t.Helper(); set(t, id, "{}") },
		id:     func(prefix string) string { return prefix },
	}
}

// postgresFixture is a Postgres store on TEST_POSTGRES_URL (CI sets it; a
// local run without one skips). A row is made unreadable with a NULL
// total_cost_usd, which the load scans into a float64. The store connects as
// the test container's superuser, for which SessionExists sees every row.
func postgresFixture(t *testing.T) storeFixture {
	t.Helper()
	dsn := os.Getenv("TEST_POSTGRES_URL")
	if dsn == "" {
		t.Skip("TEST_POSTGRES_URL not set; skipping the PostgreSQL store")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err, "PostgreSQL must connect")
	t.Cleanup(pool.Close)
	migrator, err := postgres.NewMigrator(pool, observability.NewNoOpTracer())
	require.NoError(t, err, "the migrator must build")
	require.NoError(t, migrator.MigrateUp(ctx), "the migrations must run")

	run := fmt.Sprintf("%d", time.Now().UnixNano())
	t.Cleanup(func() {
		for _, table := range []string{"messages", "sessions"} {
			_, _ = pool.Exec(context.Background(), "DELETE FROM "+table+" WHERE user_id LIKE $1", "%-"+run)
		}
	})
	set := func(t *testing.T, sessionID string, cost *float64) {
		t.Helper()
		tag, err := pool.Exec(context.Background(), "UPDATE sessions SET total_cost_usd = $1 WHERE id = $2", cost, sessionID)
		require.NoError(t, err, "the session row must update")
		require.EqualValues(t, 1, tag.RowsAffected(), "exactly one session row must change")
	}
	zero := 0.0
	return storeFixture{
		name:   "postgres",
		store:  postgres.NewSessionStore(pool, observability.NewNoOpTracer(), nil),
		damage: func(t *testing.T, id string) { t.Helper(); set(t, id, nil) },
		repair: func(t *testing.T, id string) { t.Helper(); set(t, id, &zero) },
		id:     func(prefix string) string { return prefix + "-" + run },
	}
}

// newStoreProcess builds what one looms process holds over a store: an agent
// whose memory reads and writes the store, and the server that routes to it.
// A new one over the same store is the process after a restart: nothing is
// in memory, so every session is resolved from the store.
func newStoreProcess(t *testing.T, store agent.SessionStorage) (*MultiAgentServer, *agent.Agent, *userTurnsLLM) {
	t.Helper()
	// The LLM pattern classifier would consume a response.
	cfg := agent.DefaultConfig()
	cfg.PatternConfig = agent.DefaultPatternConfig()
	cfg.PatternConfig.UseLLMClassifier = false
	llm := &userTurnsLLM{}
	ag := agent.NewAgent(nil, llm,
		agent.WithConfig(cfg),
		agent.WithName("store-agent"),
		agent.WithMemory(agent.NewMemoryWithStore(store)),
	)
	srv := NewMultiAgentServer(map[string]*agent.Agent{"store-agent": ag}, store)
	srv.SetLogger(zaptest.NewLogger(t))
	srv.SetEnforceSessionOwnership(true)
	return srv, ag, llm
}

// isStoreUnavailable reports whether err is the one status findSessionOwner
// gives when the store cannot answer.
func isStoreUnavailable(err error) bool {
	return status.Code(err) == codes.Unavailable && status.Convert(err).Message() == agent.ErrSessionNotLoaded.Error()
}

// requireStoreUnavailable checks that err is that status, with its fixed
// message and nothing of the store's own error.
func requireStoreUnavailable(t *testing.T, err error, msg string) {
	t.Helper()
	require.Error(t, err, msg)
	assert.Equal(t, codes.Unavailable, status.Code(err), "%s: got %v", msg, err)
	assert.Equal(t, agent.ErrSessionNotLoaded.Error(), status.Convert(err).Message(),
		"%s: the status must carry the fixed message and no store detail", msg)
}

// requireSessionNotFound checks that err is the status a missing session gets.
func requireSessionNotFound(t *testing.T, err error, msg string) {
	t.Helper()
	require.Error(t, err, msg)
	assert.Equal(t, codes.NotFound, status.Code(err), "%s: got %v", msg, err)
	assert.Equal(t, "session not found", status.Convert(err).Message(), "%s: the status must not differ from a missing session", msg)
}

// On a looms server, a session the store cannot load is UNAVAILABLE for its
// owner, on every RPC that resolves a session, and a session of another user
// is NOT_FOUND whether its row can be read or not. The status never says
// whether another user's session exists: an unreadable row answers
// UNAVAILABLE to its owner only, and a store that answers nothing answers
// UNAVAILABLE for every id (the caller's own, another user's, a missing
// one). After the row is repaired the next call works, with the stored
// history. Runs on SQLite, and on Postgres when TEST_POSTGRES_URL is set.
func TestSessionRPCs_AStoreThatCannotLoadIsUnavailableToTheOwnerOnly(t *testing.T) {
	fixtures := []struct {
		name  string
		build func(t *testing.T) storeFixture
	}{
		{name: "sqlite", build: sqliteFixture},
		{name: "postgres", build: postgresFixture},
	}
	for _, f := range fixtures {
		t.Run(f.name, func(t *testing.T) {
			fx := f.build(t)
			probe, hasProbe := fx.store.(sessionOwnershipProbe)
			require.True(t, hasProbe, "loom's own stores must have the ownership probe")
			store := &faultyProbeStore{
				faultyStore: &faultyStore{SessionStorage: fx.store, loadErr: errors.New("faulty store: the load failed")},
				probe:       probe,
			}
			alice, bob := ctxFor(fx.id("alice")), ctxFor(fx.id("bob"))
			own, bobs := fx.id("s-own"), fx.id("s-bobs")

			// Two stored turns for alice and one for bob, then a restart.
			seed, _, _ := newStoreProcess(t, store)
			for _, q := range []string{"first question", "second question"} {
				_, err := seed.Weave(alice, &loomv1.WeaveRequest{Query: q, SessionId: own})
				require.NoError(t, err, "alice's seed turn must run")
			}
			_, err := seed.Weave(bob, &loomv1.WeaveRequest{Query: "bob's question", SessionId: bobs})
			require.NoError(t, err, "bob's seed turn must run")
			storedRows := func() int {
				rows, err := fx.store.LoadMessages(alice, own)
				require.NoError(t, err, "alice's stored messages must read")
				return len(rows)
			}
			// aliceTurns counts the turns stored in alice's session.
			aliceTurns := 2

			// each runs every RPC on a process of its own (a restart), so the
			// session is resolved from the store each time.
			each := func(t *testing.T, check func(t *testing.T, rpc sessionRPC, srv *MultiAgentServer, ag *agent.Agent, llm *userTurnsLLM)) {
				t.Helper()
				for _, rpc := range sessionRPCs {
					t.Run(rpc.name, func(t *testing.T) {
						srv, ag, llm := newStoreProcess(t, store)
						check(t, rpc, srv, ag, llm)
					})
				}
			}

			// What each RPC answers for a session the store can load. Compact,
			// resume and resolve are refused by the agent of this test (it has
			// no compressor and no execution log); the refusal shows that the
			// call reached the agent.
			type answer struct {
				code    codes.Code
				message string
			}
			healthy := map[string]answer{}
			t.Run("a session the store can load", func(t *testing.T) {
				each(t, func(t *testing.T, rpc sessionRPC, srv *MultiAgentServer, _ *agent.Agent, llm *userTurnsLLM) {
					err := rpc.call(alice, srv, own)
					healthy[rpc.name] = answer{code: status.Code(err), message: status.Convert(err).Message()}
					require.False(t, isStoreUnavailable(err), "a session the store can load must not be unavailable: %v", err)
					require.NotEqual(t, codes.NotFound, status.Code(err), "the owner's session must be found: %v", err)
					if rpc.createsMissing {
						require.NoError(t, err, "a turn on the owner's session must run")
						aliceTurns++
						assert.Equal(t, aliceTurns, llm.lastUserTurns(), "the turn must carry every stored question and the new one")
					}
				})
			})
			rowsBefore := storedRows()
			require.Positive(t, rowsBefore, "alice's turns must be stored")

			t.Run("another user's session is not found", func(t *testing.T) {
				each(t, func(t *testing.T, rpc sessionRPC, srv *MultiAgentServer, ag *agent.Agent, _ *userTurnsLLM) {
					requireSessionNotFound(t, rpc.call(alice, srv, bobs), "another user's session")
					_, held := ag.GetSession(bobs)
					assert.False(t, held, "another user's session must not be minted in memory")
				})
			})

			t.Run("a missing id answers as before", func(t *testing.T) {
				each(t, func(t *testing.T, rpc sessionRPC, srv *MultiAgentServer, _ *agent.Agent, _ *userTurnsLLM) {
					err := rpc.call(alice, srv, fx.id("s-missing-"+rpc.name))
					if rpc.createsMissing {
						require.NoError(t, err, "a turn under a new session id starts that session")
						return
					}
					requireSessionNotFound(t, err, "a missing session")
				})
			})

			t.Run("a store that answers nothing is unavailable for every id", func(t *testing.T) {
				store.loadFails.Store(true)
				store.probeFails.Store(true)
				store.existsFails.Store(true)
				t.Cleanup(func() {
					store.loadFails.Store(false)
					store.probeFails.Store(false)
					store.existsFails.Store(false)
				})
				ids := map[string]string{"the caller's own session": own, "another user's session": bobs, "a missing id": fx.id("s-never")}
				for kind, id := range ids {
					t.Run(kind, func(t *testing.T) {
						each(t, func(t *testing.T, rpc sessionRPC, srv *MultiAgentServer, ag *agent.Agent, _ *userTurnsLLM) {
							requireStoreUnavailable(t, rpc.call(alice, srv, id), kind+" during an outage")
							_, held := ag.GetSession(id)
							assert.False(t, held, "no session may be minted in memory during an outage")
						})
					})
				}
			})

			// From here alice's row is unreadable.
			fx.damage(t, own)

			t.Run("the owner's unreadable session is unavailable", func(t *testing.T) {
				each(t, func(t *testing.T, rpc sessionRPC, srv *MultiAgentServer, ag *agent.Agent, _ *userTurnsLLM) {
					requireStoreUnavailable(t, rpc.call(alice, srv, own), "the owner's unreadable session")
					_, held := ag.GetSession(own)
					assert.False(t, held, "no empty session may stand in for the unreadable one")
				})
				assert.Equal(t, rowsBefore, storedRows(), "a refused call must store nothing")
			})

			t.Run("another user's unreadable session is not found", func(t *testing.T) {
				each(t, func(t *testing.T, rpc sessionRPC, srv *MultiAgentServer, ag *agent.Agent, _ *userTurnsLLM) {
					requireSessionNotFound(t, rpc.call(bob, srv, own), "another user's unreadable session")
					_, held := ag.GetSession(own)
					assert.False(t, held, "another user's session must not be minted in memory")
				})
				assert.Equal(t, rowsBefore, storedRows(), "a refused call must store nothing")
			})

			fx.repair(t, own)

			t.Run("after the repair the next call works", func(t *testing.T) {
				each(t, func(t *testing.T, rpc sessionRPC, srv *MultiAgentServer, _ *agent.Agent, llm *userTurnsLLM) {
					err := rpc.call(alice, srv, own)
					assert.Equal(t, healthy[rpc.name], answer{code: status.Code(err), message: status.Convert(err).Message()},
						"the repaired session must answer as it did before the damage")
					if rpc.createsMissing {
						require.NoError(t, err, "a turn on the repaired session must run")
						aliceTurns++
						assert.Equal(t, aliceTurns, llm.lastUserTurns(), "the turn must carry every stored question and the new one")
					}
				})
			})
		})
	}
}

// A single failing query is no oracle either, and a store with no ownership
// probe keeps the earlier answers. Each case sets the faults of one store
// and gives the status for the caller's own session, another user's session
// and a missing id.
func TestFindSessionOwner_PartialFaultsAndStoresWithoutTheOwnershipProbe(t *testing.T) {
	const (
		ok          = "resolved"
		notFound    = "another user's or unverifiable: NOT_FOUND"
		absent      = "absent: safe to create"
		unavailable = "UNAVAILABLE"
	)
	hostNotFound := errors.New("host store: no such conversation")
	tests := []struct {
		name string
		// withProbe: the store has the ownership probe (loom's stores).
		withProbe                           bool
		loadFails, probeFails, existsFails  bool
		loadErr                             error
		wantOwn, wantForeign, wantMissingID string
	}{
		{name: "probe store, no fault", withProbe: true,
			wantOwn: ok, wantForeign: notFound, wantMissingID: absent},
		{name: "probe store, the load fails and both probes answer", withProbe: true, loadFails: true,
			wantOwn: unavailable, wantForeign: notFound, wantMissingID: absent},
		{name: "probe store, the load and the ownership probe fail", withProbe: true, loadFails: true, probeFails: true,
			wantOwn: unavailable, wantForeign: unavailable, wantMissingID: unavailable},
		{name: "probe store, the load answers and the existence probe fails", withProbe: true, existsFails: true,
			wantOwn: ok, wantForeign: unavailable, wantMissingID: unavailable},
		{name: "probe store, the load and the existence probe fail", withProbe: true, loadFails: true, existsFails: true,
			wantOwn: unavailable, wantForeign: unavailable, wantMissingID: unavailable},
		{name: "store with no probe, no fault",
			wantOwn: ok, wantForeign: notFound, wantMissingID: absent},
		{name: "store with no probe, the load fails: an existing row is not told from another user's", loadFails: true,
			wantOwn: notFound, wantForeign: notFound, wantMissingID: absent},
		{name: "store with no probe and its own not-found error", loadFails: true, loadErr: hostNotFound,
			wantOwn: notFound, wantForeign: notFound, wantMissingID: absent},
		{name: "store with no probe, the load and the existence probe fail", loadFails: true, existsFails: true,
			wantOwn: unavailable, wantForeign: unavailable, wantMissingID: unavailable},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fx := sqliteFixture(t)
			alice, bob := ctxFor("alice"), ctxFor("bob")
			require.NoError(t, fx.store.SaveSession(alice, &agent.Session{ID: "s-own", AgentID: "store-agent", Context: map[string]interface{}{}}),
				"alice's session must save")
			require.NoError(t, fx.store.SaveSession(bob, &agent.Session{ID: "s-bobs", AgentID: "store-agent", Context: map[string]interface{}{}}),
				"bob's session must save")

			loadErr := tt.loadErr
			if loadErr == nil {
				loadErr = errors.New("faulty store: the load failed")
			}
			base := &faultyStore{SessionStorage: fx.store, loadErr: loadErr}
			base.loadFails.Store(tt.loadFails)
			base.existsFails.Store(tt.existsFails)
			var store agent.SessionStorage = base
			if tt.withProbe {
				withProbe := &faultyProbeStore{faultyStore: base, probe: fx.store.(sessionOwnershipProbe)}
				withProbe.probeFails.Store(tt.probeFails)
				store = withProbe
			}
			_, isProbe := store.(sessionOwnershipProbe)
			require.Equal(t, tt.withProbe, isProbe, "the store must have the ownership probe only when the case says so")
			srv, _, _ := newStoreProcess(t, store)

			resolve := func(id string) string {
				ag, _, exists, accessible, err := srv.findSessionOwner(alice, id, postgres.UserIDFromContext(alice))
				switch {
				case err != nil:
					requireStoreUnavailable(t, err, "the only error findSessionOwner returns")
					assert.Nil(t, ag, "an unavailable store resolves no agent")
					return unavailable
				case exists && accessible:
					return ok
				case exists:
					return notFound
				default:
					return absent
				}
			}
			assert.Equal(t, tt.wantOwn, resolve("s-own"), "the caller's own session")
			assert.Equal(t, tt.wantForeign, resolve("s-bobs"), "another user's session")
			assert.Equal(t, tt.wantMissingID, resolve("s-missing"), "a missing id")
			if tt.wantForeign != tt.wantMissingID {
				assert.Equal(t, notFound, tt.wantForeign,
					"another user's session may differ from a missing id only as it did before: NOT_FOUND against safe-to-create")
			}
		})
	}
}

// A session lookup that fails because the request's own context ended is
// answered with that context's status, not as a store fault, and the answer
// is the same for the caller's own session, another user's and a missing id.
func TestSessionRPCs_AnEndedRequestContextIsNotAStoreFault(t *testing.T) {
	fx := sqliteFixture(t)
	alice, bob := ctxFor("alice"), ctxFor("bob")
	require.NoError(t, fx.store.SaveSession(alice, &agent.Session{ID: "s-own", AgentID: "store-agent", Context: map[string]interface{}{}}),
		"alice's session must save")
	require.NoError(t, fx.store.SaveSession(bob, &agent.Session{ID: "s-bobs", AgentID: "store-agent", Context: map[string]interface{}{}}),
		"bob's session must save")

	tests := []struct {
		name string
		ctx  func(t *testing.T) context.Context
		want codes.Code
	}{
		{name: "cancelled", want: codes.Canceled, ctx: func(*testing.T) context.Context {
			ctx, cancel := context.WithCancel(alice)
			cancel()
			return ctx
		}},
		{name: "deadline exceeded", want: codes.DeadlineExceeded, ctx: func(t *testing.T) context.Context {
			ctx, cancel := context.WithDeadline(alice, time.Now().Add(-time.Second))
			t.Cleanup(cancel)
			return ctx
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for kind, id := range map[string]string{"the caller's own session": "s-own", "another user's session": "s-bobs", "a missing id": "s-missing"} {
				for _, rpc := range sessionRPCs {
					srv, ag, _ := newStoreProcess(t, fx.store)
					err := rpc.call(tt.ctx(t), srv, id)
					assert.Equal(t, tt.want, status.Code(err), "%s, %s: got %v", rpc.name, kind, err)
					_, held := ag.GetSession(id)
					assert.False(t, held, "%s, %s: no session may be minted in memory", rpc.name, kind)
				}
			}
		})
	}
}
