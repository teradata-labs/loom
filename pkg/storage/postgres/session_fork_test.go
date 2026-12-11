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
	"errors"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/teradata-labs/loom/pkg/agent"
	"github.com/teradata-labs/loom/pkg/observability"
)

// forkTestAgent is an agent whose sessions are in store, with opts applied
// last. It makes no LLM call in these tests.
func forkTestAgent(store agent.SessionStorage, opts ...agent.Option) *agent.Agent {
	cfg := agent.DefaultConfig()
	cfg.PatternConfig = agent.DefaultPatternConfig()
	cfg.PatternConfig.UseLLMClassifier = false
	base := []agent.Option{agent.WithConfig(cfg), agent.WithName("fork-agent"),
		agent.WithMemory(agent.NewMemoryWithStore(store))}
	return agent.NewAgent(nil, replyLLM{}, append(base, opts...)...)
}

// forkTestCleanup removes the rows of the sessions ids when the test ends.
func forkTestCleanup(t *testing.T, admin *pgxpool.Pool, ids func() []string) {
	t.Helper()
	t.Cleanup(func() {
		bg := context.Background()
		for _, id := range ids() {
			_, _ = admin.Exec(bg, "DELETE FROM memory_snapshots WHERE session_id = $1", id)
			_, _ = admin.Exec(bg, "DELETE FROM messages WHERE session_id = $1", id)
			_, _ = admin.Exec(bg, "DELETE FROM sessions WHERE id = $1", id)
		}
	})
}

// A fork happens once on Postgres too, under the caller's row-security
// context. When several agent objects fork one parent onto one target id at
// the same time, exactly one copies the parent; the others are refused as a
// fork onto an id that already has history is, and the target holds the
// parent's rows once (SessionStore.CreateSessionIfAbsent claims the id).
func TestForksOntoOneTargetAtTheSameTimeCopyTheParentOnce_Postgres(t *testing.T) {
	const (
		rounds  = 10
		callers = 4
		turns   = 6
	)
	admin := migratedAdminPool(t)
	store := NewSessionStore(rlsSubjectPool(t, admin), observability.NewNoOpTracer(), zap.NewNop())
	userID := hrUniqueID("fork-user")
	parent := hrUniqueID("fork-parent")
	ids := []string{parent}
	forkTestCleanup(t, admin, func() []string { return ids })
	ctx := ContextWithUserID(context.Background(), userID)

	require.NoError(t, store.SaveSession(ctx, &agent.Session{ID: parent, AgentID: "creator", UserID: userID}), "save the parent session")
	for turn := 1; turn <= turns; turn++ {
		k := strconv.Itoa(turn)
		require.NoError(t, store.SaveMessage(ctx, parent, &agent.Message{Role: "user", Content: "step " + k}, true), "user row")
		require.NoError(t, store.SaveMessage(ctx, parent, &agent.Message{Role: "assistant", Content: "done " + k}, false), "reply row")
	}

	for round := 0; round < rounds; round++ {
		target := hrUniqueID("fork-target-" + strconv.Itoa(round))
		ids = append(ids, target)
		errs := make([]error, callers)
		start := make(chan struct{})
		var wg sync.WaitGroup
		for i := 0; i < callers; i++ {
			ag := forkTestAgent(store)
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				<-start
				errs[i] = ag.ForkSession(ctx, parent, target)
			}(i)
		}
		close(start)
		wg.Wait()

		forked := 0
		for i, e := range errs {
			if e == nil {
				forked++
				continue
			}
			assert.ErrorContains(t, e, "already has history", "round %d: caller %d must be refused as a fork onto an id that exists", round, i)
		}
		assert.Equal(t, 1, forked, "round %d: exactly one fork may copy the parent", round)
		rows, err := store.ListMessagesBySeqRange(ctx, target, 0, 1<<62)
		require.NoError(t, err, "round %d: read the fork", round)
		require.Equal(t, 2*turns, len(rows), "round %d: the fork holds the parent's rows once", round)
		for i, m := range rows {
			want := "step " + strconv.Itoa(i/2+1)
			if i%2 == 1 {
				want = "done " + strconv.Itoa(i/2+1)
			}
			require.Equal(t, want, m.Content, "round %d: row %d of the fork is in the parent's order", round, i)
		}
	}
}

// forkShape is what a session holds on the Postgres store: its live rows,
// its folded rows, and for each summary the rows it stands for.
type forkShape struct {
	Live   []string
	Folded []string
	Folds  map[string][]string
}

func forkShapeOf(t *testing.T, store *SessionStore, ctx context.Context, sessionID string) forkShape {
	t.Helper()
	rows, err := store.ListMessagesBySeqRange(ctx, sessionID, 0, 1<<62)
	require.NoError(t, err, "read the rows of %s", sessionID)
	shape := forkShape{Live: []string{}, Folded: []string{}, Folds: map[string][]string{}}
	content := make(map[int64]string, len(rows))
	for _, m := range rows {
		seq, perr := strconv.ParseInt(m.ID, 10, 64)
		require.NoError(t, perr, "a row id of %s", sessionID)
		content[seq] = m.Content
		if m.Folded {
			shape.Folded = append(shape.Folded, m.Content)
		} else {
			shape.Live = append(shape.Live, m.Content)
		}
	}
	snaps, err := store.LoadMemorySnapshots(ctx, sessionID, "fold", 0)
	require.NoError(t, err, "read the folds of %s", sessionID)
	for _, snap := range snaps {
		r, ok := agent.DecodeFoldRecord(snap.Content)
		require.True(t, ok, "a fold of %s decodes", sessionID)
		under := []string{}
		for _, seq := range r.Seqs {
			under = append(under, content[seq])
		}
		shape.Folds["v"+strconv.Itoa(r.N)] = under
	}
	return shape
}

// forkTestTwiceFoldedParent writes a parent session of five turns of two rows
// each that folded twice: turn one during turn three (v1), and turns two and
// three during turn four (v2).
func forkTestTwiceFoldedParent(t *testing.T, store *SessionStore, ctx context.Context, userID, parent string) {
	t.Helper()
	require.NoError(t, store.SaveSession(ctx, &agent.Session{ID: parent, AgentID: "creator", UserID: userID}), "save the parent session")
	seqs := map[int][]int64{}
	turn := func(k int) {
		for _, m := range []*agent.Message{
			{Role: "user", Content: "step " + strconv.Itoa(k)},
			{Role: "assistant", Content: "done " + strconv.Itoa(k)},
		} {
			require.NoError(t, store.SaveMessage(ctx, parent, m, m.Role == "user"), "a row of turn %d", k)
			seq, perr := strconv.ParseInt(m.ID, 10, 64)
			require.NoError(t, perr, "the row id of turn %d", k)
			seqs[k] = append(seqs[k], seq)
		}
	}
	turn(1)
	turn(2)
	turn(3)
	require.NoError(t, store.FoldMessages(ctx, parent, seqs[1], 1, "summary v1: step one"), "fold during turn three")
	turn(4)
	require.NoError(t, store.FoldMessages(ctx, parent, append(append([]int64{}, seqs[2]...), seqs[3]...), 2, "summary v2: steps one to three"),
		"fold during turn four")
	turn(5)
}

// A fork of a parent that folded twice holds both summaries on Postgres, each
// with the rows its parent's summary stands for, and a rewind of the fork
// leaves what the same rewind of the parent leaves. The parent folds turn one
// during turn three (v1) and turns two and three during turn four (v2).
func TestARewindOfAForkOfATwiceFoldedParentLeavesWhatItsParentKeeps_Postgres(t *testing.T) {
	tests := []struct {
		name string
		undo int
		want forkShape
	}{
		{
			name: "the turn after the second fold",
			undo: 1,
			want: forkShape{
				Live:   []string{"step 4", "done 4"},
				Folded: []string{"step 1", "done 1", "step 2", "done 2", "step 3", "done 3"},
				Folds:  map[string][]string{"v1": {"step 1", "done 1"}, "v2": {"step 2", "done 2", "step 3", "done 3"}},
			},
		},
		{
			name: "back to the turn of the second fold",
			undo: 2,
			want: forkShape{
				Live:   []string{"step 2", "done 2", "step 3", "done 3"},
				Folded: []string{"step 1", "done 1"},
				Folds:  map[string][]string{"v1": {"step 1", "done 1"}},
			},
		},
		{
			name: "back to the turn of the first fold",
			undo: 3,
			want: forkShape{
				Live:   []string{"step 1", "done 1", "step 2", "done 2"},
				Folded: []string{},
				Folds:  map[string][]string{},
			},
		},
	}
	admin := migratedAdminPool(t)
	pool := rlsSubjectPool(t, admin)
	store := NewSessionStore(pool, observability.NewNoOpTracer(), zap.NewNop())
	// A rewind needs the session lease (agent.ErrRewindWithoutLease).
	leases := NewEventLogStore(pool, nil)
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			userID := hrUniqueID("fork-fold-user")
			parent, fork := hrUniqueID("fork-fold-parent"), hrUniqueID("fork-fold-target")
			forkTestCleanup(t, admin, func() []string { return []string{parent, fork} })
			ctx := ContextWithUserID(context.Background(), userID)

			forkTestTwiceFoldedParent(t, store, ctx, userID, parent)

			ag := forkTestAgent(store, agent.WithSessionLeases(leases))
			require.NoError(t, ag.ForkSession(ctx, parent, fork), "fork the parent")
			require.Equal(t, forkShapeOf(t, store, ctx, parent), forkShapeOf(t, store, ctx, fork), "the fork starts as its parent is")

			for _, id := range []string{parent, fork} {
				undone, err := ag.RewindSession(ctx, id, tc.undo)
				require.NoError(t, err, "rewind %s", id)
				require.Equal(t, tc.undo, undone, "turns undone in %s", id)
			}
			assert.Equal(t, tc.want, forkShapeOf(t, store, ctx, parent), "the parent after the rewind")
			assert.Equal(t, tc.want, forkShapeOf(t, store, ctx, fork), "the fork after the same rewind")
		})
	}
}

// forkOutageStore is a session store that goes away part way through a fork.
// After `allow` writes to one session (message rows, summaries and the
// session's save), every write to that session fails, and so does its
// removal: the store is still away when the fork cleans up. With dropConn,
// the first refused write also closes the connection of the transaction the
// fork runs in, as a database that goes away does, so the rollback fails
// too. cancel, when set, is called at the first refused write, as a caller
// that gives up does. The store answers again after up.
type forkOutageStore struct {
	*SessionStore
	session  string
	allow    int
	dropConn bool
	cancel   context.CancelFunc

	mu      sync.Mutex
	written int
	isUp    bool
}

// up ends the outage.
func (o *forkOutageStore) up() {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.isUp = true
}

// refuse reports whether the store is away for a write to sessionID, and
// counts the write when it is not.
func (o *forkOutageStore) refuse(ctx context.Context, sessionID string) error {
	if sessionID != o.session {
		return nil
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.isUp {
		return nil
	}
	if o.written < o.allow {
		o.written++
		return nil
	}
	if carried, ok := ctx.Value(carriedTxKey{}).(*carriedTx); ok && o.dropConn {
		_ = carried.tx.Conn().Close(context.Background())
	}
	if o.cancel != nil {
		o.cancel()
	}
	return errors.New("the database went away")
}

func (o *forkOutageStore) SaveSession(ctx context.Context, session *agent.Session) error {
	if err := o.refuse(ctx, session.ID); err != nil {
		return err
	}
	return o.SessionStore.SaveSession(ctx, session)
}

func (o *forkOutageStore) SaveMessage(ctx context.Context, sessionID string, msg *agent.Message, turnStart bool) error {
	if err := o.refuse(ctx, sessionID); err != nil {
		return err
	}
	return o.SessionStore.SaveMessage(ctx, sessionID, msg, turnStart)
}

func (o *forkOutageStore) FoldMessages(ctx context.Context, sessionID string, seqs []int64, n int, text string) error {
	if err := o.refuse(ctx, sessionID); err != nil {
		return err
	}
	return o.SessionStore.FoldMessages(ctx, sessionID, seqs, n, text)
}

func (o *forkOutageStore) DeleteSession(ctx context.Context, sessionID string) error {
	o.mu.Lock()
	away := sessionID == o.session && !o.isUp
	o.mu.Unlock()
	if away {
		return errors.New("the database is still away")
	}
	return o.SessionStore.DeleteSession(ctx, sessionID)
}

// forkStoredRowsOf counts what the database holds under a session id,
// whoever owns it and also in the trash: the session row, and the message,
// snapshot and tool rows that name it. It reads as the admin role, which
// row security does not filter.
func forkStoredRowsOf(t *testing.T, admin *pgxpool.Pool, sessionID string) map[string]int {
	t.Helper()
	out := map[string]int{}
	for table, query := range map[string]string{
		"sessions":         "SELECT COUNT(*) FROM sessions WHERE id = $1",
		"messages":         "SELECT COUNT(*) FROM messages WHERE session_id = $1",
		"memory_snapshots": "SELECT COUNT(*) FROM memory_snapshots WHERE session_id = $1",
		"tool_executions":  "SELECT COUNT(*) FROM tool_executions WHERE session_id = $1",
	} {
		var n int
		require.NoError(t, admin.QueryRow(context.Background(), query, sessionID).Scan(&n), "count the %s of %s", table, sessionID)
		out[table] = n
	}
	return out
}

// forkNothingStored is what forkStoredRowsOf returns for an id that is free.
var forkNothingStored = map[string]int{"sessions": 0, "messages": 0, "memory_snapshots": 0, "tool_executions": 0}

// forkTurnsOf is a session's rows in order, each with the turn the store
// gave it.
func forkTurnsOf(t *testing.T, store *SessionStore, ctx context.Context, sessionID string) []string {
	t.Helper()
	rows, err := store.ListMessagesBySeqRange(ctx, sessionID, 0, 1<<62)
	require.NoError(t, err, "read the rows of %s", sessionID)
	out := make([]string, 0, len(rows))
	for _, m := range rows {
		out = append(out, strconv.FormatInt(m.Turn, 10)+" "+m.Role+":"+m.Content)
	}
	return out
}

// A fork that the database cuts off part way leaves nothing under its id on
// Postgres, under the caller's row-security context: no session row (live
// or in the trash), no copied row and no summary. That holds when the
// removal of the fork would fail too, and when the connection itself is
// lost so that not even a rollback reaches the database. The same fork is
// then made once the database answers, and it is what a fork that never
// failed is. Before the fork was one transaction, a failed fork was
// soft-deleted: its id stayed taken, its rows stayed, and a second fork onto
// the id was refused ("already has history") for ever.
func TestAForkCutOffByAStoreOutageLeavesNothingAndCanBeMadeAgain_Postgres(t *testing.T) {
	// The parent is five turns of two rows with two summaries, so a whole
	// fork is ten rows, two summaries and the session's save: 13 writes.
	tests := []struct {
		name string
		// allow is how many writes to the fork the store takes before it
		// goes away.
		allow int
		// dropConn is whether the connection of the fork is closed at the
		// first refused write.
		dropConn bool
		// cancelled is whether the caller's context is cancelled at the
		// first refused write.
		cancelled bool
	}{
		{name: "a write fails before the first row", allow: 0},
		{name: "a write fails after nine writes", allow: 9},
		{name: "the last write fails", allow: 12},
		{name: "the connection is lost part way", allow: 5, dropConn: true},
		{name: "the caller gives up part way", allow: 4, cancelled: true},
	}
	admin := migratedAdminPool(t)
	store := NewSessionStore(rlsSubjectPool(t, admin), observability.NewNoOpTracer(), zap.NewNop())
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			userID := hrUniqueID("fork-outage-user")
			parent, fork, clean := hrUniqueID("fork-outage-parent"), hrUniqueID("fork-outage-target"), hrUniqueID("fork-outage-clean")
			forkTestCleanup(t, admin, func() []string { return []string{parent, fork, clean} })
			ctx := ContextWithUserID(context.Background(), userID)
			forkTestTwiceFoldedParent(t, store, ctx, userID, parent)

			outage := &forkOutageStore{SessionStore: store, session: fork, allow: tt.allow, dropConn: tt.dropConn}
			forkCtx := ctx
			if tt.cancelled {
				var cancel context.CancelFunc
				forkCtx, cancel = context.WithCancel(ctx)
				t.Cleanup(cancel)
				outage.cancel = cancel
			}
			ag := forkTestAgent(outage)

			err := ag.ForkSession(forkCtx, parent, fork)
			require.Error(t, err, "a fork the database cut off must fail")
			assert.ErrorContains(t, err, "the database went away", "the error must carry what the store answered")
			assert.Equal(t, forkNothingStored, forkStoredRowsOf(t, admin, fork), "a fork that was cut off left rows under its id")
			exists, err := ag.SessionExists(ctx, fork)
			require.NoError(t, err, "ask whether the cut-off fork exists")
			assert.False(t, exists, "a fork that was cut off must not read as a session")

			outage.up()
			require.NoError(t, ag.ForkSession(ctx, parent, fork), "the same fork must succeed once the database answers")
			require.NoError(t, ag.ForkSession(ctx, parent, clean), "a fork that never failed")
			assert.Equal(t, forkShapeOf(t, store, ctx, clean), forkShapeOf(t, store, ctx, fork), "the rows and summaries of the fork made again")
			assert.Equal(t, forkTurnsOf(t, store, ctx, clean), forkTurnsOf(t, store, ctx, fork), "the turns of the fork made again")
			assert.Equal(t, forkShapeOf(t, store, ctx, parent), forkShapeOf(t, store, ctx, fork), "the fork made again is what its parent is")
			var live int
			require.NoError(t, admin.QueryRow(context.Background(),
				"SELECT COUNT(*) FROM sessions WHERE id = $1 AND user_id = $2 AND deleted_at IS NULL", fork, userID).Scan(&live),
				"count the live session rows of the fork made again")
			assert.Equal(t, 1, live, "the fork made again has one live session row, owned by the caller")
			forked, err := store.LoadSession(ctx, fork)
			require.NoError(t, err, "load the fork made again")
			require.NotNil(t, forked, "the fork made again loads")
			assert.Equal(t, parent, forked.Context["forked_from"], "the fork made again names its parent")
		})
	}
}

// After a fork that the database cut off, several forks onto the same id at
// the same time still copy the parent once on Postgres: exactly one
// succeeds, and the others wait for it and are refused as a fork onto an id
// that exists is. One more caller is cut off again at the same time; it
// fails, and it takes nothing from the fork that succeeds.
func TestForksAfterACutOffForkCopyTheParentOnce_Postgres(t *testing.T) {
	const (
		rounds  = 5
		callers = 4
	)
	admin := migratedAdminPool(t)
	store := NewSessionStore(rlsSubjectPool(t, admin), observability.NewNoOpTracer(), zap.NewNop())
	userID := hrUniqueID("fork-retry-user")
	parent := hrUniqueID("fork-retry-parent")
	ids := []string{parent}
	forkTestCleanup(t, admin, func() []string { return ids })
	ctx := ContextWithUserID(context.Background(), userID)
	forkTestTwiceFoldedParent(t, store, ctx, userID, parent)
	want := forkShapeOf(t, store, ctx, parent)

	for round := 0; round < rounds; round++ {
		target := hrUniqueID("fork-retry-target-" + strconv.Itoa(round))
		ids = append(ids, target)
		outage := &forkOutageStore{SessionStore: store, session: target, allow: 2 + 2*round, dropConn: round%2 == 1}
		require.Error(t, forkTestAgent(outage).ForkSession(ctx, parent, target), "round %d: the first fork must be cut off", round)
		outage.up()
		// The caller that is cut off again has a store of its own that
		// stays away.
		again := &forkOutageStore{SessionStore: store, session: target, allow: 1 + 2*round, dropConn: round%2 == 0}
		cutOff := forkTestAgent(again)

		errs := make([]error, callers)
		var cutOffErr error
		start := make(chan struct{})
		var wg sync.WaitGroup
		for i := 0; i < callers; i++ {
			ag := forkTestAgent(outage)
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				<-start
				errs[i] = ag.ForkSession(ctx, parent, target)
			}(i)
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			cutOffErr = cutOff.ForkSession(ctx, parent, target)
		}()
		close(start)
		wg.Wait()

		require.Error(t, cutOffErr, "round %d: the caller whose store is away must fail", round)
		forked := 0
		for i, e := range errs {
			if e == nil {
				forked++
				continue
			}
			assert.ErrorContains(t, e, "already has history", "round %d: caller %d must be refused as a fork onto an id that exists", round, i)
		}
		assert.Equal(t, 1, forked, "round %d: exactly one fork may copy the parent", round)
		assert.Equal(t, want, forkShapeOf(t, store, ctx, target), "round %d: the fork holds the parent's rows and summaries once", round)
	}
}

// A fork cannot take or change a session of another user on Postgres, under
// row security. A fork onto an id that another user holds is refused and
// that session keeps its rows and its owner. A fork of a parent that another
// user owns is refused and leaves nothing under the target id.
func TestAForkCannotTakeOrChangeAnotherUsersSession_Postgres(t *testing.T) {
	admin := migratedAdminPool(t)
	store := NewSessionStore(rlsSubjectPool(t, admin), observability.NewNoOpTracer(), zap.NewNop())
	aliceID, bobID := hrUniqueID("fork-alice"), hrUniqueID("fork-bob")
	alice := ContextWithUserID(context.Background(), aliceID)
	bob := ContextWithUserID(context.Background(), bobID)
	aliceParent, aliceSession := hrUniqueID("fork-alice-parent"), hrUniqueID("fork-alice-session")
	bobParent, bobFork := hrUniqueID("fork-bob-parent"), hrUniqueID("fork-bob-target")
	forkTestCleanup(t, admin, func() []string { return []string{aliceParent, aliceSession, bobParent, bobFork} })
	for _, s := range []struct {
		ctx    context.Context
		userID string
		id     string
	}{{alice, aliceID, aliceParent}, {alice, aliceID, aliceSession}, {bob, bobID, bobParent}} {
		require.NoError(t, store.SaveSession(s.ctx, &agent.Session{ID: s.id, AgentID: "creator", UserID: s.userID}), "save %s", s.id)
		require.NoError(t, store.SaveMessage(s.ctx, s.id, &agent.Message{Role: "user", Content: "step of " + s.id}, true), "user row of %s", s.id)
		require.NoError(t, store.SaveMessage(s.ctx, s.id, &agent.Message{Role: "assistant", Content: "done in " + s.id}, false), "reply row of %s", s.id)
	}
	ag := forkTestAgent(store)
	ownerOf := func(id string) string {
		var owner string
		require.NoError(t, admin.QueryRow(context.Background(), "SELECT user_id FROM sessions WHERE id = $1", id).Scan(&owner), "read the owner of %s", id)
		return owner
	}

	before := forkTurnsOf(t, store, alice, aliceSession)
	err := ag.ForkSession(bob, bobParent, aliceSession)
	require.Error(t, err, "a fork onto another user's session must be refused")
	assert.ErrorContains(t, err, "already has history", "the refusal is the one of a fork onto an id that exists")
	assert.Equal(t, before, forkTurnsOf(t, store, alice, aliceSession), "the other user's session keeps its rows")
	assert.Equal(t, aliceID, ownerOf(aliceSession), "the other user's session keeps its owner")
	assert.Equal(t, 2, forkStoredRowsOf(t, admin, aliceSession)["messages"], "nothing was copied into the other user's session")

	err = ag.ForkSession(bob, aliceParent, bobFork)
	require.Error(t, err, "a fork of another user's session must be refused")
	assert.Equal(t, forkNothingStored, forkStoredRowsOf(t, admin, bobFork), "a refused fork left rows under its id")
}

// A transaction that WriteAtomically opened has the row-security context of
// the user who opened it. A store call inside it with the context of
// another user is refused before it reaches the database, and writes
// nothing; the transaction's own user still writes, and all of it commits.
func TestATransactionIsNotJoinedWithAnotherUsersContext_Postgres(t *testing.T) {
	admin := migratedAdminPool(t)
	store := NewSessionStore(rlsSubjectPool(t, admin), observability.NewNoOpTracer(), zap.NewNop())
	aliceID, bobID := hrUniqueID("tx-alice"), hrUniqueID("tx-bob")
	alice := ContextWithUserID(context.Background(), aliceID)
	session, other := hrUniqueID("tx-alice-session"), hrUniqueID("tx-bob-session")
	forkTestCleanup(t, admin, func() []string { return []string{session, other} })
	require.NoError(t, store.SaveSession(alice, &agent.Session{ID: session, AgentID: "creator", UserID: aliceID}), "save the session")

	var asBob, asBobNew error
	err := store.WriteAtomically(alice, func(ctx context.Context) error {
		if err := store.SaveMessage(ctx, session, &agent.Message{Role: "user", Content: "from the owner"}, true); err != nil {
			return err
		}
		bob := ContextWithUserID(ctx, bobID)
		asBob = store.SaveMessage(bob, session, &agent.Message{Role: "user", Content: "from another user"}, false)
		_, asBobNew = store.CreateSessionIfAbsent(bob, &agent.Session{ID: other, AgentID: "creator", UserID: bobID})
		return nil
	})
	require.NoError(t, err, "the owner's transaction commits")
	assert.ErrorIs(t, asBob, errCarriedTxUser, "a write with another user's context inside the transaction must be refused")
	assert.ErrorIs(t, asBobNew, errCarriedTxUser, "a session of another user must not be created inside the transaction")
	assert.Equal(t, []string{"1 user:from the owner"}, forkTurnsOf(t, store, alice, session), "only the owner's row is in the session")
	assert.Equal(t, forkNothingStored, forkStoredRowsOf(t, admin, other), "the other user's session was not created")
}

// errForkTestRollback is what a write function of these tests returns to
// roll its transaction back.
var errForkTestRollback = errors.New("roll the transaction back")

// The transaction that WriteAtomically opens belongs to the session store
// that opened it. Before, the join was by pool: every store on the same pool
// that was handed the context ran in the fork's transaction, so a HITL
// request written with that context vanished when the fork rolled back, and
// committed only when the fork did.
//
// Now only the store that opened the transaction joins it. Another store on
// the same pool writes in a transaction of its own. Its write is committed
// when it returns, a rollback of the session store's transaction does not
// undo it, and it does not see the rows that transaction has not committed.
// The store that opened the transaction still joins it: its write is rolled
// back with the rest.
func TestAnotherStoreOnThePoolDoesNotJoinAWriteAtomicallyTransaction_Postgres(t *testing.T) {
	pool := migratedAdminPool(t)
	sessions := NewSessionStore(pool, observability.NewNoOpTracer(), zap.NewNop())
	userID := hrUniqueID("join-user")
	ctx := ContextWithUserID(context.Background(), userID)
	committed := hrUniqueID("join-committed")
	ids := []string{committed}
	forkTestCleanup(t, pool, func() []string { return ids })
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), "DELETE FROM human_requests WHERE user_id = $1", userID)
	})
	require.NoError(t, sessions.SaveSession(ctx, &agent.Session{ID: committed, AgentID: "creator", UserID: userID}),
		"a session that is committed before the transaction")

	hitl := NewHumanRequestStore(pool, observability.NewNoOpTracer())
	second := NewSessionStore(pool, observability.NewNoOpTracer(), zap.NewNop())

	tests := []struct {
		name string
		// write is the write made inside the transaction, with its context.
		// claimed is the id of the row the transaction itself wrote first.
		write func(t *testing.T, txCtx context.Context, claimed, id string)
		// stored reports whether the write is in the database.
		stored func(t *testing.T, id string) bool
		// wantStored is whether the write outlives the rollback.
		wantStored bool
	}{
		{
			name: "the HITL store on the same pool",
			write: func(t *testing.T, txCtx context.Context, _, id string) {
				require.NoError(t, hitl.Store(txCtx, pendingRequest(id, committed, time.Now().Add(time.Hour))),
					"store a request with the transaction's context")
			},
			stored: func(t *testing.T, id string) bool {
				got, err := hitl.Get(ctx, id)
				return err == nil && got != nil
			},
			wantStored: true,
		},
		{
			name: "a second session store on the same pool",
			write: func(t *testing.T, txCtx context.Context, claimed, id string) {
				seen, err := second.SessionExists(txCtx, claimed)
				require.NoError(t, err, "look for the transaction's row from the second store")
				assert.False(t, seen, "the second store must not see a row that the transaction has not committed")
				require.NoError(t, second.SaveSession(txCtx, &agent.Session{ID: id, AgentID: "creator", UserID: userID}),
					"save a session with the transaction's context")
			},
			stored: func(t *testing.T, id string) bool {
				exists, err := sessions.SessionExists(ctx, id)
				require.NoError(t, err, "look for the session")
				return exists
			},
			wantStored: true,
		},
		{
			name: "the store that opened the transaction",
			write: func(t *testing.T, txCtx context.Context, claimed, id string) {
				seen, err := sessions.SessionExists(txCtx, claimed)
				require.NoError(t, err, "look for the transaction's row from its own store")
				assert.True(t, seen, "the store that opened the transaction sees its own row")
				require.NoError(t, sessions.SaveSession(txCtx, &agent.Session{ID: id, AgentID: "creator", UserID: userID}),
					"save a session with the transaction's context")
			},
			stored: func(t *testing.T, id string) bool {
				exists, err := sessions.SessionExists(ctx, id)
				require.NoError(t, err, "look for the session")
				return exists
			},
			wantStored: false,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			claimed, written := hrUniqueID("join-claimed"), hrUniqueID("join-written")
			ids = append(ids, claimed, written)

			err := sessions.WriteAtomically(ctx, func(txCtx context.Context) error {
				made, err := sessions.CreateSessionIfAbsent(txCtx, &agent.Session{ID: claimed, AgentID: "creator", UserID: userID})
				if err != nil {
					return err
				}
				require.True(t, made, "the transaction claims its row")
				tc.write(t, txCtx, claimed, written)
				return errForkTestRollback
			})

			require.ErrorIs(t, err, errForkTestRollback, "the transaction is rolled back")
			exists, err := sessions.SessionExists(ctx, claimed)
			require.NoError(t, err, "look for the row of the transaction")
			assert.False(t, exists, "the rollback removes the row the transaction wrote")
			assert.Equal(t, tc.wantStored, tc.stored(t, written), "whether the write outlives the rollback")
		})
	}
}
