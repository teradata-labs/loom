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
