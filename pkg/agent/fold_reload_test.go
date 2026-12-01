// Copyright 2026 Teradata
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package agent

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/teradata-labs/loom/pkg/observability"
	"github.com/teradata-labs/loom/pkg/shuttle"
)

// talkingCaller is a model that says something in the same message as every
// tool call, then answers once it has the result.
type talkingCaller struct {
	mu sync.Mutex
	n  int
}

func (m *talkingCaller) Name() string  { return "talking" }
func (m *talkingCaller) Model() string { return "talking-model" }
func (m *talkingCaller) Chat(_ context.Context, msgs []Message, _ []shuttle.Tool) (*LLMResponse, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.n++
	usage := Usage{InputTokens: 100, OutputTokens: 10}
	if msgs[len(msgs)-1].Role == "tool" {
		return &LLMResponse{Content: fmt.Sprintf("answer %d", m.n), StopReason: "end_turn", Usage: usage}, nil
	}
	return &LLMResponse{Content: "let me check", StopReason: "tool_use", Usage: usage,
		ToolCalls: []ToolCall{{ID: fmt.Sprintf("call-%d", m.n), Name: "rows", Input: map[string]interface{}{"i": m.n}}}}, nil
}

// storedAgent is an agent over the session store at dbPath; model carries the
// call numbering across agents built over the same store.
func storedAgent(t *testing.T, dbPath string, model *talkingCaller) (*Agent, *SessionStore) {
	t.Helper()
	store, err := NewSessionStore(dbPath, observability.NewNoOpTracer())
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	cfg := DefaultConfig()
	cfg.PatternConfig = DefaultPatternConfig()
	cfg.PatternConfig.UseLLMClassifier = false
	cfg.MaxContextTokens = 200000
	cfg.ReservedOutputTokens = 1000
	ag := NewAgent(&mockBackend{}, model, WithConfig(cfg), WithMemory(NewMemoryWithStore(store)))
	ag.RegisterTool(&shuttle.MockTool{
		MockName: "rows",
		MockExecute: func(context.Context, map[string]interface{}) (*shuttle.Result, error) {
			return &shuttle.Result{Success: true, Data: "id=1 name=widget"}, nil
		},
	})
	return ag, store
}

// contextShape is the compiled context reduced to what the model is sent of
// each row: its role, the call it answers, the calls it makes, its text.
func contextShape(msgs []Message) []string {
	var out []string
	for _, m := range msgs {
		var calls []string
		for _, c := range m.ToolCalls {
			calls = append(calls, c.ID)
		}
		out = append(out, fmt.Sprintf("%s|%s|%s|%s", m.Role, m.ToolUseID, strings.Join(calls, ","), m.Content))
	}
	return out
}

func loadedMemory(t *testing.T, dbPath, sessionID string) *SegmentedMemory {
	t.Helper()
	ag, _ := storedAgent(t, dbPath, &talkingCaller{})
	sm, ok := ag.memory.GetOrCreateSessionWithAgent(context.Background(), sessionID, ag.config.Name, "").SegmentedMem.(*SegmentedMemory)
	require.True(t, ok)
	return sm
}

// A fold keeps a recent assistant row for its words and removes its tool
// traffic. A session loaded from the store after the fold compiles the same
// context as the memory that folded: the call whose result was folded is not
// sent, and nothing tells the model it did not complete.
func TestASessionLoadedAfterAFoldCompilesTheSameContext(t *testing.T) {
	ctx := context.Background()
	db := filepath.Join(t.TempDir(), "s.db")
	ag, _ := storedAgent(t, db, &talkingCaller{})
	for i := 1; i <= 6; i++ {
		_, err := ag.Chat(ctx, "s-fold", fmt.Sprintf("question %d", i))
		require.NoError(t, err)
	}
	sess, ok := ag.GetSession("s-fold")
	require.True(t, ok)
	live := sess.SegmentedMem.(*SegmentedMemory)
	live.SetProtectedRecentTurns(6)
	applied, _ := live.ApplyFoldReply(ctx, "the work so far")
	require.True(t, applied, "the fold did not commit")

	want := contextShape(live.GetMessagesForLLM())
	require.Contains(t, strings.Join(want, "\n"), "assistant|||let me check", "the fixture has no kept row that lost its call")

	got := contextShape(loadedMemory(t, db, "s-fold").GetMessagesForLLM())
	assert.Equal(t, want, got, "a session loaded after the fold compiles a different context")
	assert.NotContains(t, strings.Join(got, "\n"), syntheticFailedResult, "a folded result is reported as a call that did not complete")
}

// A call that never finished has no result at all, folded or not: after a
// load it is still sent, answered by the synthetic failed result.
func TestAnUnfinishedCallKeepsItsStandInAfterALoad(t *testing.T) {
	ctx := context.Background()
	db := filepath.Join(t.TempDir(), "s.db")
	ag, store := storedAgent(t, db, &talkingCaller{})
	_, err := ag.Chat(ctx, "s-cut", "question 1")
	require.NoError(t, err)
	require.NoError(t, store.SaveMessage(ctx, "s-cut", &Message{Role: "user", Content: "question 2", Turn: 2}, true))
	require.NoError(t, store.SaveMessage(ctx, "s-cut", &Message{Role: "assistant", Content: "let me check", Turn: 2,
		ToolCalls: []ToolCall{{ID: "cut-short", Name: "rows", Input: map[string]interface{}{}}}}, false))

	got := strings.Join(contextShape(loadedMemory(t, db, "s-cut").GetMessagesForLLM()), "\n")
	assert.Contains(t, got, "assistant||cut-short|let me check", "the unfinished call was dropped")
	assert.Contains(t, got, "tool|cut-short||"+syntheticFailedResult, "the unfinished call has no stand-in result")
}

// rawRowStore is a SessionStorage with no reload repair of its own, as a
// host's own store is: LoadSession returns the stored unfolded rows as they
// are, with every call that tool_calls_json holds. Every other operation is
// the SQLite store's.
type rawRowStore struct {
	*SessionStore
}

func (s rawRowStore) LoadSession(ctx context.Context, sessionID string) (*Session, error) {
	sess, err := s.SessionStore.LoadSession(ctx, sessionID)
	if err != nil || sess == nil {
		return sess, err
	}
	rows, err := s.ListMessagesBySeqRange(ctx, sessionID, 1, 1<<62)
	if err != nil {
		return nil, err
	}
	sess.Messages = nil
	for _, m := range rows {
		if !m.Folded {
			sess.Messages = append(sess.Messages, m)
		}
	}
	return sess, nil
}

// The repair runs in the agent's reload, so it does not depend on the store:
// after a fold, a session reloaded from a store that returns the raw unfolded
// rows compiles the same context as the memory that folded.
func TestAReloadThroughAStoreWithNoRepairCompilesTheSameContext(t *testing.T) {
	ctx := context.Background()
	db := filepath.Join(t.TempDir(), "s.db")
	ag, store := storedAgent(t, db, &talkingCaller{})
	for i := 1; i <= 6; i++ {
		_, err := ag.Chat(ctx, "s-raw", fmt.Sprintf("question %d", i))
		require.NoError(t, err)
	}
	sess, ok := ag.GetSession("s-raw")
	require.True(t, ok)
	live := sess.SegmentedMem.(*SegmentedMemory)
	live.SetProtectedRecentTurns(6)
	applied, _ := live.ApplyFoldReply(ctx, "the work so far")
	require.True(t, applied, "the fold did not commit")
	want := contextShape(live.GetMessagesForLLM())
	require.Contains(t, strings.Join(want, "\n"), "assistant|||let me check", "the fixture has no kept row that lost its call")

	raw := rawRowStore{SessionStore: store}
	stored, err := raw.LoadSession(ctx, "s-raw")
	require.NoError(t, err)
	require.NotEmpty(t, callsWithNoLoadedResult(stored.Messages), "the raw store must return the calls of the folded results")

	cfg := DefaultConfig()
	cfg.PatternConfig = DefaultPatternConfig()
	cfg.PatternConfig.UseLLMClassifier = false
	cfg.MaxContextTokens = 200000
	cfg.ReservedOutputTokens = 1000
	fresh := NewAgent(&mockBackend{}, &talkingCaller{}, WithConfig(cfg), WithMemory(NewMemoryWithStore(raw)))
	reloaded, ok := fresh.memory.GetOrCreateSessionWithAgent(ctx, "s-raw", fresh.config.Name, "").SegmentedMem.(*SegmentedMemory)
	require.True(t, ok)
	got := contextShape(reloaded.GetMessagesForLLM())
	assert.Equal(t, want, got, "a reload through a store with no repair compiles a different context")
	assert.NotContains(t, strings.Join(got, "\n"), syntheticFailedResult, "a folded result is reported as a call that did not complete")
}

// callsWithNoLoadedResult is the test's own count of the calls in msgs that
// no row among them answers.
func callsWithNoLoadedResult(msgs []Message) []string {
	answered := map[string]bool{}
	for _, m := range msgs {
		if m.Role == "tool" {
			answered[m.ToolUseID] = true
		}
	}
	var ids []string
	for _, m := range msgs {
		for _, c := range m.ToolCalls {
			if !answered[c.ID] {
				ids = append(ids, c.ID)
			}
		}
	}
	return ids
}

// seqRowStore answers ListMessagesBySeqRange from a fixed list of stored rows
// (folded rows included, as the stores return them). dropFoldedCalls needs
// nothing else.
type seqRowStore struct {
	SessionStorage
	rows []Message
}

func (s seqRowStore) ListMessagesBySeqRange(_ context.Context, _ string, lo, hi int64) ([]Message, error) {
	var out []Message
	for _, m := range s.rows {
		var seq int64
		_, _ = fmt.Sscan(m.ID, &seq)
		if seq >= lo && seq <= hi {
			out = append(out, m)
		}
	}
	return out, nil
}

// callsOf lists the call IDs of each assistant row, by row ID, with "-" for
// an empty ID.
func callsOf(msgs []Message) map[string][]string {
	out := map[string][]string{}
	for _, m := range msgs {
		if m.Role != "assistant" {
			continue
		}
		calls := []string{}
		for _, c := range m.ToolCalls {
			id := c.ID
			if id == "" {
				id = "-"
			}
			calls = append(calls, id)
		}
		out[m.ID] = calls
	}
	return out
}

// Fold identity must not depend on unique tool-call IDs (E8). Gemini uses the
// function name as the ID, so IDs repeat in a session; Ollama before v0.12.10
// sends no ID. A result answers the nearest preceding call with its ID that
// is still unanswered, in row order, and a call is dropped on reload only
// when its own result is stored folded.
func TestDropFoldedCalls_PairsResultsByPosition(t *testing.T) {
	t.Parallel()
	asst := func(seq string, ids ...string) Message {
		m := Message{ID: seq, Role: "assistant", Content: "step " + seq}
		for _, id := range ids {
			m.ToolCalls = append(m.ToolCalls, ToolCall{ID: id, Name: "rows"})
		}
		return m
	}
	result := func(seq, id string, folded bool) Message {
		return Message{ID: seq, Role: "tool", ToolUseID: id, Content: "rows " + seq, Folded: folded}
	}
	user := Message{ID: "1", Role: "user", Content: "question"}
	for _, tc := range []struct {
		name string
		rows []Message
		want map[string][]string
	}{
		{
			name: "a later completed call with the same ID does not keep an earlier folded call",
			rows: []Message{user, asst("2", "rows"), result("3", "rows", true), asst("4", "rows"), result("5", "rows", false)},
			want: map[string][]string{"2": {}, "4": {"rows"}},
		},
		{
			name: "a folded result does not remove a later unfinished call with the same ID",
			rows: []Message{user, asst("2", "rows"), result("3", "rows", true), asst("4", "rows")},
			want: map[string][]string{"2": {}, "4": {"rows"}},
		},
		{
			name: "a folded call with no ID is dropped",
			rows: []Message{user, asst("2", ""), result("3", "", true), asst("4", "")},
			want: map[string][]string{"2": {}, "4": {"-"}},
		},
		{
			name: "unique IDs: the folded call is dropped and the unfinished one kept",
			rows: []Message{user, asst("2", "c1"), result("3", "c1", true), asst("4", "c2")},
			want: map[string][]string{"2": {}, "4": {"c2"}},
		},
		{
			name: "unique IDs: a call with a loaded result is kept",
			rows: []Message{user, asst("2", "c1"), result("3", "c1", false)},
			want: map[string][]string{"2": {"c1"}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var loaded []Message
			for _, m := range tc.rows {
				if !m.Folded {
					loaded = append(loaded, m)
				}
			}
			got := dropFoldedCalls(context.Background(), seqRowStore{rows: tc.rows}, "s", loaded)
			assert.Equal(t, tc.want, callsOf(got), "the calls kept on reload")
			assert.Len(t, got, len(loaded), "no row is removed, only calls")
		})
	}
}

// The compile answers every call of a batch that has no result with the
// synthetic failed result, also when two calls of the batch share an ID
// (Gemini's parallel calls of one function): one result answers one call.
func TestCompile_RepeatedCallIDsInABatchEachGetAResult(t *testing.T) {
	t.Parallel()
	sm := NewSegmentedMemory("ROM", 200000, 20000)
	ctx := context.Background()
	sm.AddMessage(ctx, Message{Role: "user", Content: "q", Turn: 1})
	sm.AddMessage(ctx, Message{Role: "assistant", Turn: 1, ToolCalls: []ToolCall{
		{ID: "rows", Name: "rows"}, {ID: "rows", Name: "rows"}}})
	sm.AddMessage(ctx, Message{Role: "tool", ToolUseID: "rows", Content: "first result", Turn: 1})

	var results []string
	for _, m := range sm.GetMessagesForLLM() {
		if m.Role == "tool" {
			results = append(results, m.Content)
		}
	}
	require.Len(t, results, 2, "each of the two calls has a result")
	assert.Equal(t, "first result", results[0], "the first call keeps its result")
	assert.Equal(t, syntheticFailedResult, results[1], "the second call gets the synthetic result")
}

// A skill load pair is found by position too: two manage_skills loads whose
// calls share an ID (Gemini) are two loads, each with its own confirmation.
func TestFoldedSkillLoads_RepeatedCallIDs(t *testing.T) {
	t.Parallel()
	load := func(name string) ToolCall {
		return ToolCall{ID: "manage_skills", Name: "manage_skills", Input: map[string]interface{}{"action": "load", "name": name}}
	}
	region := []Message{
		{Role: "assistant", Turn: 1, ToolCalls: []ToolCall{load("alpha")}},
		{Role: "tool", ToolUseID: "manage_skills", Content: "Skill loaded: alpha", Turn: 1},
		{Role: "assistant", Turn: 1, ToolCalls: []ToolCall{load("beta")}},
		{Role: "tool", ToolUseID: "manage_skills", Content: "Skill loaded: beta", Turn: 1},
	}
	assert.Equal(t, []string{"alpha", "beta"}, foldedSkillLoads(region, 2), "both loads are found")
}

// The restore re-fire pairs a load call with its confirmation by position as
// well: two loads whose calls share an ID re-activate both skills.
func TestReFireOnRestore_RepeatedCallIDs(t *testing.T) {
	t.Parallel()
	load := func(name string) ToolCall {
		return ToolCall{ID: "manage_skills", Name: "manage_skills", Input: map[string]interface{}{"action": "load", "name": name}}
	}
	msgs := []Message{
		{Role: "assistant", ToolCalls: []ToolCall{load("alpha")}},
		{Role: "tool", ToolUseID: "manage_skills", Content: "Skill loaded: alpha"},
		{Role: "assistant", ToolCalls: []ToolCall{load("beta")}},
		{Role: "tool", ToolUseID: "manage_skills", Content: "Skill loaded: beta"},
	}
	var got []string
	NewMemory().reFireOnRestore("s", msgs, func(_, name string) { got = append(got, name) }, nil)
	assert.Equal(t, []string{"alpha", "beta"}, got, "both loads are re-fired")
}

// The same pairing end to end on the SQLite store: Gemini-style repeated IDs
// and Ollama-style empty IDs, one result folded. The reload drops the call
// whose own result is folded and keeps the later calls with the same ID.
func TestReloadAfterAFold_RepeatedAndEmptyCallIDs(t *testing.T) {
	t.Parallel()
	for _, id := range []string{"rows", ""} {
		t.Run("id="+id, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			store, err := NewSessionStore(filepath.Join(t.TempDir(), "s.db"), observability.NewNoOpTracer())
			require.NoError(t, err)
			t.Cleanup(func() { _ = store.Close() })
			require.NoError(t, store.SaveSession(ctx, &Session{ID: "s", AgentID: "a", Context: map[string]interface{}{}}))
			call := []ToolCall{{ID: id, Name: "rows", Input: map[string]interface{}{}}}
			for _, m := range []*Message{
				{Role: "user", Content: "q1", Turn: 1},
				{Role: "assistant", Content: "first", ToolCalls: call, Turn: 1},
				{Role: "tool", ToolUseID: id, Content: "folded rows", Turn: 1},
				{Role: "user", Content: "q2", Turn: 2},
				{Role: "assistant", Content: "second", ToolCalls: call, Turn: 2},
				{Role: "tool", ToolUseID: id, Content: "kept rows", Turn: 2},
				{Role: "assistant", Content: "third", ToolCalls: call, Turn: 2},
			} {
				require.NoError(t, store.SaveMessage(ctx, "s", m, m.Role == "user"))
			}
			rows, err := store.ListMessagesBySeqRange(ctx, "s", 1, 1<<62)
			require.NoError(t, err)
			var foldSeq int64
			for _, r := range rows {
				if r.Content == "folded rows" {
					_, _ = fmt.Sscan(r.ID, &foldSeq)
				}
			}
			require.NotZero(t, foldSeq, "the first result was stored")
			require.NoError(t, store.FoldMessages(ctx, "s", []int64{foldSeq}, 1, "summary"))

			sess := NewMemoryWithStore(store).GetOrCreateSession(ctx, "s")
			kept := map[string]int{}
			for _, m := range sess.Messages {
				if m.Role == "assistant" {
					kept[m.Content] = len(m.ToolCalls)
				}
			}
			assert.Equal(t, map[string]int{"first": 0, "second": 1, "third": 1}, kept,
				"only the call whose own result is folded is dropped")
		})
	}
}

// foldGroupFixture builds a three-turn context whose assistant rows call
// tools with the given call id (unique ids when id is "unique"). It returns
// the rows and, for each assistant row with calls, the index of the row and
// of its results. The last assistant row and its results are the step in
// flight.
func foldGroupFixture(id string) (rows []Message, groups map[int][]int) {
	groups = map[int][]int{}
	seq := 0
	add := func(m Message) int {
		seq++
		m.ID = fmt.Sprintf("%d", seq)
		rows = append(rows, m)
		return len(rows) - 1
	}
	step := func(turn int64, text string, calls int) {
		var tc []ToolCall
		ids := make([]string, calls)
		for c := range ids {
			ids[c] = id
			if id == "unique" {
				ids[c] = fmt.Sprintf("call-%d-%d", seq, c)
			}
			tc = append(tc, ToolCall{ID: ids[c], Name: "rows", Input: map[string]interface{}{}})
		}
		a := add(Message{Role: "assistant", Content: text, ToolCalls: tc, Turn: turn})
		for c := range ids {
			r := add(Message{Role: "tool", ToolUseID: ids[c], Content: fmt.Sprintf("result %d of row %d", c, a), Turn: turn})
			groups[a] = append(groups[a], r)
		}
	}
	add(Message{Role: "user", Content: "q1", Turn: 1})
	step(1, "reading two tables", 2)
	step(1, "turn one done", 0)
	add(Message{Role: "user", Content: "q2", Turn: 2})
	step(2, "", 2)
	step(2, "one more table", 1)
	step(2, "turn two done", 0)
	add(Message{Role: "user", Content: "q3", Turn: 3})
	step(3, "", 2)
	step(3, "", 2) // the step in flight
	return rows, groups
}

// Neither fold marks only part of one assistant row's results as folded
// (pre-PR review Q5), whatever the call ids are: unique, repeated (Gemini
// uses the function name) or empty (Ollama before v0.12.10). The cuts are by
// position. The in-loop fold (foldSplitLocked) excises every tool row before
// the last assistant row and keeps every row from it on. The relief fold
// (foldLocked) cuts at a turn boundary or just before the last assistant
// row, and adjustCompressionBoundary only moves the cut to the index of an
// assistant row. A partial fold would leave dropFoldedCalls and the compile
// with a call batch that is half stored.
func TestFold_AnAssistantRowsResultsFoldTogether(t *testing.T) {
	t.Parallel()
	for _, id := range []string{"unique", "rows", ""} {
		t.Run("in-loop fold, call id "+fmt.Sprintf("%q", id), func(t *testing.T) {
			t.Parallel()
			for _, k := range []int{1, 2, 3, 16} {
				rows, groups := foldGroupFixture(id)
				sm := NewSegmentedMemory("ROM", 200000, 20000)
				sm.SetProtectedRecentTurns(k)
				sm.mu.Lock()
				sm.contextMessages = append([]Message(nil), rows...)
				_, excised := sm.foldSplitLocked()
				sm.mu.Unlock()

				gone := map[string]bool{}
				for _, m := range excised {
					gone[m.ID] = true
				}
				lastAssistant := -1
				for a := range groups {
					lastAssistant = max(lastAssistant, a)
				}
				for a, results := range groups {
					folded := 0
					for _, r := range results {
						if gone[rows[r].ID] {
							folded++
						}
					}
					want := len(results) // every earlier step's results fold
					if a == lastAssistant {
						want = 0 // the step in flight is kept whole
					}
					assert.Equal(t, want, folded,
						"k=%d: the results of assistant row %d must fold together (%d of %d folded)", k, a, folded, len(results))
				}
			}
		})

		t.Run("relief fold, call id "+fmt.Sprintf("%q", id), func(t *testing.T) {
			t.Parallel()
			for b := int64(0); b <= 3; b++ {
				rows, groups := foldGroupFixture(id)
				sm := NewSegmentedMemory("ROM", 200000, 20000)
				sm.mu.Lock()
				sm.contextMessages = append([]Message(nil), rows...)
				sm.foldLocked(context.Background(), b)
				left := map[string]bool{}
				for _, m := range sm.contextMessages {
					left[m.ID] = true
				}
				sm.mu.Unlock()

				for a, results := range groups {
					kept := 0
					for _, r := range results {
						if left[rows[r].ID] {
							kept++
						}
					}
					assert.Contains(t, []int{0, len(results)}, kept,
						"b=%d: the results of assistant row %d must fold together (%d of %d kept)", b, a, kept, len(results))
					assert.Equal(t, left[rows[a].ID], kept == len(results),
						"b=%d: assistant row %d and its results must be on the same side of the fold", b, a)
				}
			}
		})
	}
}
