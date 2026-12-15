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
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/teradata-labs/loom/pkg/observability"
	"github.com/teradata-labs/loom/pkg/types"
)

// A fork starts from the context its parent works in: what the parent folded
// stays folded and the parent's summary is the fork's, so the fork is the
// parent's size, not the size of everything the parent ever said. Its own
// next fold builds on that summary, and the parent is left as it was.
func TestAForkStartsFromItsParentsFoldedContext(t *testing.T) {
	ctx := context.Background()
	store, err := NewSessionStore(filepath.Join(t.TempDir(), "sessions.db"), observability.NewNoOpTracer())
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	// The parent: eight turns of work, the first six folded under summary v2.
	require.NoError(t, store.SaveSession(ctx, &Session{ID: "parent", AgentID: "creator", Context: map[string]interface{}{}}))
	big := strings.Repeat("raw tool output ", 400)
	for turn := 1; turn <= 8; turn++ {
		k := strconv.Itoa(turn)
		require.NoError(t, store.SaveMessage(ctx, "parent", &Message{Role: "user", Content: "step " + k}, true))
		require.NoError(t, store.SaveMessage(ctx, "parent", &Message{Role: "assistant", Content: "working " + k,
			ToolCalls: []ToolCall{{ID: "c" + k, Name: "shell_execute"}}}, false))
		require.NoError(t, store.SaveMessage(ctx, "parent", &Message{Role: "tool", ToolUseID: "c" + k, Content: big}, false))
		require.NoError(t, store.SaveMessage(ctx, "parent", &Message{Role: "assistant", Content: "done " + k, CostUSD: 0.5}, false))
	}
	rows, err := store.ListMessagesBySeqRange(ctx, "parent", 0, 1<<62)
	require.NoError(t, err)
	var folded []int64
	for _, m := range rows {
		if m.Turn <= 6 && m.Role != "user" {
			seq, _ := strconv.ParseInt(m.ID, 10, 64)
			folded = append(folded, seq)
		}
	}
	require.NoError(t, store.FoldMessages(ctx, "parent", nil, 1, "summary v1"))
	require.NoError(t, store.FoldMessages(ctx, "parent", folded, 2, "summary v2: plan drafted, schema chosen"))

	a := NewAgent(&mockBackend{}, &mockToolCallingLLM{}, WithMemory(NewMemoryWithStore(store)), WithoutSelfCorrection())
	require.NoError(t, a.ForkSession(ctx, "parent", "fork"))

	load := func(id string) *SegmentedMemory {
		s := NewMemoryWithStore(store).GetOrCreateSessionWithAgent(ctx, id, "creator", "")
		require.NotNil(t, s)
		sm, ok := s.SegmentedMem.(*SegmentedMemory)
		require.True(t, ok)
		return sm
	}
	parent, fork := load("parent"), load("fork")

	shape := func(sm *SegmentedMemory) []string {
		var out []string
		for _, m := range sm.GetMessages() {
			out = append(out, m.Role+":"+m.Content)
		}
		return out
	}
	assert.Equal(t, shape(parent), shape(fork), "the fork holds exactly the rows the parent works with")
	assert.Equal(t, parent.summary, fork.summary, "the parent's newest summary is the fork's")
	assert.Equal(t, parent.GetTokenCount(), fork.GetTokenCount(), "the fork is the parent's size")
	assert.NotContains(t, strings.Join(shape(fork), "\n"), "working 3", "what the parent folded stays folded")

	forkRows, err := store.ListMessagesBySeqRange(ctx, "fork", 0, 1<<62)
	require.NoError(t, err)
	for _, m := range forkRows {
		assert.Zero(t, m.CostUSD, "what the parent's turns cost stays the parent's")
	}

	// The fork's own fold builds on the copied summary; the parent's is untouched.
	fork.SetProtectedRecentTurns(1)
	applied, _ := fork.ApplyFoldReply(ctx, "fork went on: tests written")
	require.True(t, applied)
	n, text, err := newestFold(ctx, store, "fork")
	require.NoError(t, err)
	assert.Equal(t, 3, n, "the fork's next summary follows the parent's v2")
	assert.Contains(t, text, "tests written")
	n, text, err = newestFold(ctx, store, "parent")
	require.NoError(t, err)
	assert.Equal(t, 2, n)
	assert.Equal(t, "summary v2: plan drafted, schema chosen", text)
}

// failingCopyStore is a session store whose SaveMessage fails once a number
// of messages have been written to one session: a copy that breaks halfway.
type failingCopyStore struct {
	*SessionStore
	session string
	allow   int
	written int
}

func (f *failingCopyStore) SaveMessage(ctx context.Context, sessionID string, msg *Message, turnStart bool) error {
	if sessionID == f.session {
		if f.written >= f.allow {
			return errors.New("the database went away")
		}
		f.written++
	}
	return f.SessionStore.SaveMessage(ctx, sessionID, msg, turnStart)
}

// forkParent writes a parent session of two whole turns, each with a tool
// call and its result.
func forkParent(t *testing.T, store *SessionStore, ctx context.Context) {
	t.Helper()
	require.NoError(t, store.SaveSession(ctx, &Session{ID: "parent", AgentID: "creator", Context: map[string]interface{}{}}),
		"save the parent session")
	for turn := 1; turn <= 2; turn++ {
		k := strconv.Itoa(turn)
		require.NoError(t, store.SaveMessage(ctx, "parent", &Message{Role: "user", Content: "step " + k}, true), "user row")
		require.NoError(t, store.SaveMessage(ctx, "parent", &Message{Role: "assistant", Content: "working " + k,
			ToolCalls: []ToolCall{{ID: "c" + k, Name: "shell_execute"}}}, false), "tool call row")
		require.NoError(t, store.SaveMessage(ctx, "parent", &Message{Role: "tool", ToolUseID: "c" + k, Content: "output " + k}, false), "tool result row")
		require.NoError(t, store.SaveMessage(ctx, "parent", &Message{Role: "assistant", Content: "done " + k}, false), "closing row")
	}
}

// A fork whose copy fails leaves nothing behind: no session row and no part
// of the history. The same fork can then be made again.
func TestAForkThatFailsLeavesNothingBehind(t *testing.T) {
	ctx := context.Background()
	store, err := NewSessionStore(filepath.Join(t.TempDir(), "sessions.db"), observability.NewNoOpTracer())
	require.NoError(t, err, "open the store")
	t.Cleanup(func() { _ = store.Close() })
	forkParent(t, store, ctx)

	failing := &failingCopyStore{SessionStore: store, session: "fork", allow: 3}
	a := NewAgent(&mockBackend{}, &mockToolCallingLLM{}, WithMemory(NewMemoryWithStore(failing)), WithoutSelfCorrection())
	require.Error(t, a.ForkSession(ctx, "parent", "fork"), "the copy must fail")

	left, err := store.LoadSession(ctx, "fork")
	if err == nil {
		assert.Nil(t, left, "a failed fork left its session row behind")
	}
	rows, err := store.ListMessagesBySeqRange(ctx, "fork", 0, 1<<62)
	require.NoError(t, err, "read what the failed fork left")
	assert.Empty(t, rows, "a failed fork left part of the history behind")

	// The fork can be made again, whole.
	failing.allow = 1 << 30
	require.NoError(t, a.ForkSession(ctx, "parent", "fork"), "a fork after a failed one must succeed")
	rows, err = store.ListMessagesBySeqRange(ctx, "fork", 0, 1<<62)
	require.NoError(t, err, "read the fork")
	assert.Len(t, rows, 8, "the second fork must hold the whole history")
}

// A fork happens once. When several agent objects fork one parent onto one
// target id at the same time, exactly one of them copies the parent. The
// others are refused as a fork onto an id that already has history is, and
// write nothing: the target holds the parent's rows once. Before the target
// was claimed in one statement, both callers passed the "is it empty" check
// and both copied, and the fork had every row twice.
func TestForksOntoOneTargetAtTheSameTimeCopyTheParentOnce(t *testing.T) {
	const (
		rounds  = 25
		callers = 4
		turns   = 10
	)
	ctx := context.Background()
	store, err := NewSessionStore(filepath.Join(t.TempDir(), "sessions.db"), observability.NewNoOpTracer())
	require.NoError(t, err, "open the store")
	t.Cleanup(func() { _ = store.Close() })
	require.NoError(t, store.SaveSession(ctx, &Session{ID: "parent", AgentID: "creator", Context: map[string]interface{}{}}),
		"save the parent session")
	for turn := 1; turn <= turns; turn++ {
		k := strconv.Itoa(turn)
		require.NoError(t, store.SaveMessage(ctx, "parent", &Message{Role: "user", Content: "step " + k}, true), "user row")
		require.NoError(t, store.SaveMessage(ctx, "parent", &Message{Role: "assistant", Content: "done " + k}, false), "reply row")
	}

	for round := 0; round < rounds; round++ {
		target := "fork-" + strconv.Itoa(round)
		agents := make([]*Agent, callers)
		for i := range agents {
			agents[i] = NewAgent(&mockBackend{}, &mockToolCallingLLM{}, WithMemory(NewMemoryWithStore(store)), WithoutSelfCorrection())
		}
		errs := make([]error, callers)
		start := make(chan struct{})
		var wg sync.WaitGroup
		for i := range agents {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				<-start
				errs[i] = agents[i].ForkSession(ctx, "parent", target)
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

// forkOutageStore is a session store that goes away part way through a fork.
// After `allow` writes to one session (message rows, summaries and the
// session's save), every write to that session fails, and so does its
// removal unless removable is set: the store is still away when the fork
// cleans up. cancel, when set, is called at the first refused write, as a
// caller that gives up does. The store answers again after up.
type forkOutageStore struct {
	*SessionStore
	session   string
	allow     int
	removable bool
	cancel    context.CancelFunc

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
func (o *forkOutageStore) refuse(sessionID string) error {
	if sessionID != o.session {
		return nil
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.isUp {
		return nil
	}
	if o.written >= o.allow {
		if o.cancel != nil {
			o.cancel()
		}
		return errors.New("the database went away")
	}
	o.written++
	return nil
}

func (o *forkOutageStore) SaveSession(ctx context.Context, session *Session) error {
	if err := o.refuse(session.ID); err != nil {
		return err
	}
	return o.SessionStore.SaveSession(ctx, session)
}

func (o *forkOutageStore) SaveMessage(ctx context.Context, sessionID string, msg *Message, turnStart bool) error {
	if err := o.refuse(sessionID); err != nil {
		return err
	}
	return o.SessionStore.SaveMessage(ctx, sessionID, msg, turnStart)
}

func (o *forkOutageStore) FoldMessages(ctx context.Context, sessionID string, seqs []int64, n int, text string) error {
	if err := o.refuse(sessionID); err != nil {
		return err
	}
	return o.SessionStore.FoldMessages(ctx, sessionID, seqs, n, text)
}

func (o *forkOutageStore) DeleteSession(ctx context.Context, sessionID string) error {
	o.mu.Lock()
	away := sessionID == o.session && !o.isUp && !o.removable
	o.mu.Unlock()
	if away {
		return errors.New("the database is still away")
	}
	return o.SessionStore.DeleteSession(ctx, sessionID)
}

// storedRowsOf counts what the store holds under a session id, whoever owns
// it: the session row, and the message, snapshot and tool rows that name it.
func storedRowsOf(t *testing.T, store *SessionStore, sessionID string) map[string]int {
	t.Helper()
	out := map[string]int{}
	for table, query := range map[string]string{
		"sessions":         "SELECT COUNT(*) FROM sessions WHERE id = ?",
		"messages":         "SELECT COUNT(*) FROM messages WHERE session_id = ?",
		"memory_snapshots": "SELECT COUNT(*) FROM memory_snapshots WHERE session_id = ?",
		"tool_executions":  "SELECT COUNT(*) FROM tool_executions WHERE session_id = ?",
	} {
		var n int
		require.NoError(t, store.db.QueryRow(query, sessionID).Scan(&n), "count the %s of %s", table, sessionID)
		out[table] = n
	}
	return out
}

// nothingStored is what storedRowsOf returns for an id that is free.
var nothingStored = map[string]int{"sessions": 0, "messages": 0, "memory_snapshots": 0, "tool_executions": 0}

// turnsOf is a session's rows in order, each with the turn the store gave it.
func turnsOf(t *testing.T, store *SessionStore, ctx context.Context, sessionID string) []string {
	t.Helper()
	rows, err := store.ListMessagesBySeqRange(ctx, sessionID, 0, 1<<62)
	require.NoError(t, err, "read the rows of %s", sessionID)
	out := make([]string, 0, len(rows))
	for _, m := range rows {
		out = append(out, strconv.FormatInt(m.Turn, 10)+" "+m.Role+":"+m.Content)
	}
	return out
}

// A fork that the store cuts off part way leaves nothing under its id, also
// when the store is still away for the removal: no session row, no copied
// row and no summary. The same fork is then made once the store answers, and
// it is what a fork that never failed is. Before the fork was one
// transaction, a removal that failed left the claimed row and a part of the
// history; a second fork onto the id was refused ("already has history"),
// and a turn in it would have run on half a conversation.
func TestAForkCutOffByAStoreOutageLeavesNothingAndCanBeMadeAgain(t *testing.T) {
	// The parent is five turns of two rows with two summaries, so a whole
	// fork is ten rows, two summaries and the session's save: 13 writes.
	tests := []struct {
		name string
		// allow is how many writes to the fork the store takes before it
		// goes away.
		allow int
		// cancelled is whether the caller's context is cancelled at the
		// first refused write.
		cancelled bool
	}{
		{name: "the store goes away before the first row", allow: 0},
		{name: "the store goes away after one row", allow: 1},
		{name: "the store goes away after nine writes", allow: 9},
		{name: "the store goes away before the last write", allow: 12},
		{name: "the caller gives up part way", allow: 4, cancelled: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store, ctx, _ := twiceFoldedParent(t)
			outage := &forkOutageStore{SessionStore: store, session: "fork", allow: tt.allow}
			forkCtx := ctx
			if tt.cancelled {
				var cancel context.CancelFunc
				forkCtx, cancel = context.WithCancel(ctx)
				t.Cleanup(cancel)
				outage.cancel = cancel
			}
			a := NewAgent(&mockBackend{}, &mockToolCallingLLM{}, WithMemory(NewMemoryWithStore(outage)), WithoutSelfCorrection())

			err := a.ForkSession(forkCtx, "parent", "fork")
			require.Error(t, err, "a fork the store cut off must fail")
			assert.ErrorContains(t, err, "the database went away", "the error must carry what the store answered")
			assert.Equal(t, nothingStored, storedRowsOf(t, store, "fork"), "a fork that was cut off left rows under its id")
			exists, err := a.SessionExists(ctx, "fork")
			require.NoError(t, err, "ask whether the cut-off fork exists")
			assert.False(t, exists, "a fork that was cut off must not read as a session")

			outage.up()
			require.NoError(t, a.ForkSession(ctx, "parent", "fork"), "the same fork must succeed once the store answers")
			require.NoError(t, a.ForkSession(ctx, "parent", "clean"), "a fork that never failed")
			assert.Equal(t, shapeOf(t, store, ctx, "clean"), shapeOf(t, store, ctx, "fork"), "the rows and summaries of the fork made again")
			assert.Equal(t, foldRowsOf(t, store, ctx, "clean"), foldRowsOf(t, store, ctx, "fork"), "the rows under each summary of the fork made again")
			assert.Equal(t, turnsOf(t, store, ctx, "clean"), turnsOf(t, store, ctx, "fork"), "the turns of the fork made again")
			assert.Equal(t, 1, storedRowsOf(t, store, "fork")["sessions"], "the fork made again has one session row")
			forked, err := store.LoadSession(ctx, "fork")
			require.NoError(t, err, "load the fork made again")
			require.NotNil(t, forked, "the fork made again loads")
			assert.Equal(t, "parent", forked.Context["forked_from"], "the fork made again names its parent")
		})
	}
}

// After a fork that the store cut off, several forks onto the same id at the
// same time still copy the parent once: exactly one succeeds and the others
// are refused as a fork onto an id that exists is. One more caller is cut
// off again at the same time; it fails, and it takes nothing from the fork
// that succeeds.
func TestForksAfterACutOffForkCopyTheParentOnce(t *testing.T) {
	const (
		rounds  = 10
		callers = 4
	)
	store, ctx, _ := twiceFoldedParent(t)
	want := []string(nil)
	for round := 0; round < rounds; round++ {
		target := "fork-" + strconv.Itoa(round)
		outage := &forkOutageStore{SessionStore: store, session: target, allow: 3 + round%8}
		failed := NewAgent(&mockBackend{}, &mockToolCallingLLM{}, WithMemory(NewMemoryWithStore(outage)), WithoutSelfCorrection())
		require.Error(t, failed.ForkSession(ctx, "parent", target), "round %d: the first fork must be cut off", round)
		outage.up()
		// The caller that is cut off again has a store of its own that
		// stays away.
		again := &forkOutageStore{SessionStore: store, session: target, allow: 1 + round%10}
		cutOff := NewAgent(&mockBackend{}, &mockToolCallingLLM{}, WithMemory(NewMemoryWithStore(again)), WithoutSelfCorrection())

		errs := make([]error, callers)
		var cutOffErr error
		start := make(chan struct{})
		var wg sync.WaitGroup
		for i := 0; i < callers; i++ {
			ag := NewAgent(&mockBackend{}, &mockToolCallingLLM{}, WithMemory(NewMemoryWithStore(outage)), WithoutSelfCorrection())
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				<-start
				errs[i] = ag.ForkSession(ctx, "parent", target)
			}(i)
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			cutOffErr = cutOff.ForkSession(ctx, "parent", target)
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
		got := turnsOf(t, store, ctx, target)
		if want == nil {
			require.NoError(t, failed.ForkSession(ctx, "parent", "clean"), "a fork that never failed")
			want = turnsOf(t, store, ctx, "clean")
		}
		assert.Equal(t, want, got, "round %d: the fork holds the parent's rows once, in order", round)
		assert.Equal(t, 2, foldCount(t, store, ctx, target), "round %d: the fork holds each summary once", round)
	}
}

// plainStore is a session store with none of the optional operations: the
// embedded interface hides them, as a store an embedder wrote may lack them.
type plainStore struct {
	SessionStorage
}

// A store that cannot make the fork one transaction keeps the separate
// writes, and a fork whose copy fails is removed with DeleteSession. When
// that removal fails too, the error says that a part of the fork may be left.
func TestAForkOnAStoreWithoutATransactionIsRemovedWithDeleteSession(t *testing.T) {
	tests := []struct {
		name string
		// stillAway is whether the store is away for the removal too.
		stillAway bool
	}{
		{name: "the removal succeeds"},
		{name: "the removal fails too", stillAway: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store, ctx, _ := twiceFoldedParent(t)
			outage := &forkOutageStore{SessionStore: store, session: "fork", allow: 4, removable: !tt.stillAway}
			plain := &plainStore{SessionStorage: outage}
			_, atomic := SessionStorage(plain).(AtomicSessionWriter)
			require.False(t, atomic, "the store under test must not offer a transaction")
			a := NewAgent(&mockBackend{}, &mockToolCallingLLM{}, WithMemory(NewMemoryWithStore(plain)), WithoutSelfCorrection())

			err := a.ForkSession(ctx, "parent", "fork")
			require.Error(t, err, "the copy must fail")
			assert.ErrorContains(t, err, "the database went away", "the error must carry what the store answered")
			if tt.stillAway {
				assert.ErrorContains(t, err, `the partial fork "fork" could not be removed`, "the error must say that a part of the fork may be left")
				assert.NotEqual(t, nothingStored, storedRowsOf(t, store, "fork"), "this store keeps the part the removal could not take")
				return
			}
			assert.NotContains(t, err.Error(), "could not be removed", "a removal that succeeded is not reported")
			assert.Equal(t, nothingStored, storedRowsOf(t, store, "fork"), "a removed fork left rows under its id")
		})
	}
}

// claimOnlyStore is a session store that can claim a session id in one
// statement and cannot make several writes one transaction: it offers
// SessionRowCreator and hides the other optional operations.
type claimOnlyStore struct {
	SessionStorage
	SessionRowCreator
}

// On a store without a transaction, several forks onto one id at the same
// time still copy the parent once. A fork that lost the claim made no row,
// so it removes nothing: the fork that won keeps every row it copied.
func TestForksOnAStoreWithoutATransactionCopyTheParentOnce(t *testing.T) {
	const (
		rounds  = 10
		callers = 4
	)
	store, ctx, _ := twiceFoldedParent(t)
	claimOnly := &claimOnlyStore{SessionStorage: store, SessionRowCreator: store}
	_, atomic := SessionStorage(claimOnly).(AtomicSessionWriter)
	require.False(t, atomic, "the store under test must not offer a transaction")
	want := []string(nil)
	for round := 0; round < rounds; round++ {
		target := "fork-" + strconv.Itoa(round)
		errs := make([]error, callers)
		start := make(chan struct{})
		var wg sync.WaitGroup
		for i := 0; i < callers; i++ {
			ag := NewAgent(&mockBackend{}, &mockToolCallingLLM{}, WithMemory(NewMemoryWithStore(claimOnly)), WithoutSelfCorrection())
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				<-start
				errs[i] = ag.ForkSession(ctx, "parent", target)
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
		if want == nil {
			a := NewAgent(&mockBackend{}, &mockToolCallingLLM{}, WithMemory(NewMemoryWithStore(claimOnly)), WithoutSelfCorrection())
			require.NoError(t, a.ForkSession(ctx, "parent", "clean"), "a fork with no other caller")
			want = turnsOf(t, store, ctx, "clean")
		}
		assert.Equal(t, want, turnsOf(t, store, ctx, target), "round %d: the fork that won keeps the parent's rows once, in order", round)
		assert.Equal(t, 2, foldCount(t, store, ctx, target), "round %d: the fork that won keeps each summary once", round)
	}
}

// A fork cannot take or change a session of another user. A fork onto an id
// that another user holds is refused and that session keeps its rows and its
// owner. A fork of a parent that another user owns is refused and leaves
// nothing under the target id.
func TestAForkCannotTakeOrChangeAnotherUsersSession(t *testing.T) {
	store, err := NewSessionStore(filepath.Join(t.TempDir(), "sessions.db"), observability.NewNoOpTracer())
	require.NoError(t, err, "open the store")
	t.Cleanup(func() { _ = store.Close() })
	alice := types.ContextWithUserID(context.Background(), "alice")
	bob := types.ContextWithUserID(context.Background(), "bob")
	for _, s := range []struct {
		ctx context.Context
		id  string
	}{{alice, "alice-parent"}, {alice, "alice-session"}, {bob, "bob-parent"}} {
		require.NoError(t, store.SaveSession(s.ctx, &Session{ID: s.id, AgentID: "creator", Context: map[string]interface{}{}}), "save %s", s.id)
		require.NoError(t, store.SaveMessage(s.ctx, s.id, &Message{Role: "user", Content: "step of " + s.id}, true), "user row of %s", s.id)
		require.NoError(t, store.SaveMessage(s.ctx, s.id, &Message{Role: "assistant", Content: "done in " + s.id}, false), "reply row of %s", s.id)
	}
	a := NewAgent(&mockBackend{}, &mockToolCallingLLM{}, WithMemory(NewMemoryWithStore(store)), WithoutSelfCorrection())
	ownerOf := func(id string) string {
		var owner string
		require.NoError(t, store.db.QueryRow("SELECT user_id FROM sessions WHERE id = ?", id).Scan(&owner), "read the owner of %s", id)
		return owner
	}

	before := turnsOf(t, store, alice, "alice-session")
	err = a.ForkSession(bob, "bob-parent", "alice-session")
	require.Error(t, err, "a fork onto another user's session must be refused")
	assert.ErrorContains(t, err, "already has history", "the refusal is the one of a fork onto an id that exists")
	assert.Equal(t, before, turnsOf(t, store, alice, "alice-session"), "the other user's session keeps its rows")
	assert.Equal(t, "alice", ownerOf("alice-session"), "the other user's session keeps its owner")
	assert.Equal(t, 2, storedRowsOf(t, store, "alice-session")["messages"], "nothing was copied into the other user's session")

	err = a.ForkSession(bob, "alice-parent", "bob-fork")
	require.Error(t, err, "a fork of another user's session must be refused")
	assert.Equal(t, nothingStored, storedRowsOf(t, store, "bob-fork"), "a refused fork left rows under its id")
}

// A fork taken while the parent's turn is in the middle of a tool call does
// not copy the call without its result: a history that ends in an unanswered
// tool call is one the provider rejects. The parent keeps its rows.
func TestAForkDoesNotCopyAToolCallWithoutItsResult(t *testing.T) {
	ctx := context.Background()
	store, err := NewSessionStore(filepath.Join(t.TempDir(), "sessions.db"), observability.NewNoOpTracer())
	require.NoError(t, err, "open the store")
	t.Cleanup(func() { _ = store.Close() })
	forkParent(t, store, ctx)
	// Turn 3 is running: two calls went out, one result is back.
	require.NoError(t, store.SaveMessage(ctx, "parent", &Message{Role: "user", Content: "step 3"}, true), "user row")
	require.NoError(t, store.SaveMessage(ctx, "parent", &Message{Role: "assistant", Content: "checking two things",
		ToolCalls: []ToolCall{{ID: "c3a", Name: "shell_execute"}, {ID: "c3b", Name: "shell_execute"}}}, false), "tool call row")
	require.NoError(t, store.SaveMessage(ctx, "parent", &Message{Role: "tool", ToolUseID: "c3a", Content: "output 3a"}, false), "one result row")

	a := NewAgent(&mockBackend{}, &mockToolCallingLLM{}, WithMemory(NewMemoryWithStore(store)), WithoutSelfCorrection())
	require.NoError(t, a.ForkSession(ctx, "parent", "fork"), "fork")

	rows, err := store.ListMessagesBySeqRange(ctx, "fork", 0, 1<<62)
	require.NoError(t, err, "read the fork")
	answered := map[string]bool{}
	for _, m := range rows {
		if m.Role == "tool" {
			answered[m.ToolUseID] = true
		}
	}
	called := map[string]bool{}
	for _, m := range rows {
		for _, c := range m.ToolCalls {
			called[c.ID] = true
			assert.True(t, answered[c.ID], "the fork holds tool call %s without its result", c.ID)
		}
	}
	for id := range answered {
		assert.True(t, called[id], "the fork holds the result of %s without its call", id)
	}
	var said []string
	for _, m := range rows {
		said = append(said, m.Role+":"+m.Content)
	}
	assert.Contains(t, said, "user:step 3", "what the person asked is kept")
	assert.Contains(t, said, "assistant:checking two things", "what the agent said is kept, without the calls")
	assert.Contains(t, said, "assistant:done 2", "the whole turns before are kept")

	parentRows, err := store.ListMessagesBySeqRange(ctx, "parent", 0, 1<<62)
	require.NoError(t, err, "read the parent")
	assert.Len(t, parentRows, 11, "the parent must be left as it was")
}
