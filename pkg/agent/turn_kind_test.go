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
	"testing"

	"github.com/teradata-labs/loom/pkg/observability"
	llmtypes "github.com/teradata-labs/loom/pkg/types"
)

func kindStore(t *testing.T) (*SessionStore, context.Context) {
	t.Helper()
	store, err := NewSessionStore(t.TempDir()+"/kind.db", observability.NewNoOpTracer())
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	ctx := context.Background()
	if err := store.SaveSession(ctx, &Session{ID: "conv"}); err != nil {
		t.Fatal(err)
	}
	return store, ctx
}

func stored(t *testing.T, store *SessionStore, ctx context.Context, session string) []Message {
	t.Helper()
	msgs, err := store.LoadMessages(ctx, session)
	if err != nil {
		t.Fatal(err)
	}
	return msgs
}

// Every row of a turn is for whoever the turn is for: a row that does not say
// takes the session_context of its turn's first row, and the in-memory
// message is stamped with what was stored. A row that says keeps it, and a
// turn that says nothing is direct.
func TestARowIsForWhoeverItsTurnIsFor(t *testing.T) {
	store, ctx := kindStore(t)
	write := func(role string, kind llmtypes.SessionContext, start bool) *Message {
		m := &Message{Role: role, Content: role + " words", SessionContext: kind}
		if err := store.SaveMessage(ctx, "conv", m, start); err != nil {
			t.Fatal(err)
		}
		return m
	}
	write("user", "", true)                   // turn 1: the person
	write("assistant", "", false)             // Tera answers
	write("user", "loop:run-1@7", true)       // turn 2: a loop stopped
	thinking := write("assistant", "", false) // Tera works on it
	write("tool", "", false)                  // a tool result
	write("assistant", "coordinator", false)  // a row that says who it is for
	write("user", "speak", true)              // turn 3: Tera speaks to the person
	write("assistant", "", false)             // what Tera says
	write("user", "", true)                   // turn 4: the person again
	write("assistant", "", false)

	want := []llmtypes.SessionContext{"direct", "direct",
		"loop:run-1@7", "loop:run-1@7", "loop:run-1@7", "coordinator",
		"speak", "speak", "direct", "direct"}
	got := stored(t, store, ctx, "conv")
	if len(got) != len(want) {
		t.Fatalf("stored %d rows, want %d", len(got), len(want))
	}
	for i, m := range got {
		if m.SessionContext != want[i] {
			t.Errorf("row %d (%s, turn %d) is %q, want %q", i+1, m.Role, m.Turn, m.SessionContext, want[i])
		}
	}
	if thinking.SessionContext != "loop:run-1@7" {
		t.Errorf("the in-memory message was not stamped: %q", thinking.SessionContext)
	}
}

// A row written before the session's first turn is in no turn. When it says
// nothing it is direct, also when an earlier row outside any turn was shared:
// only a turn's first row gives its context to the rows after it, and a
// shared row is one other sessions are shown.
func TestARowOutsideAnyTurnIsDirect(t *testing.T) {
	store, ctx := kindStore(t)
	write := func(role string, kind llmtypes.SessionContext, start bool) {
		if err := store.SaveMessage(ctx, "conv", &Message{Role: role, Content: role + " words", SessionContext: kind}, start); err != nil {
			t.Fatal(err)
		}
	}
	write("user", "shared", false) // turn 0: a row that says it is shared
	write("assistant", "", false)  // turn 0: says nothing
	write("user", "shared", true)  // turn 1: a turn that is shared
	write("assistant", "", false)  // takes the turn's context
	want := []llmtypes.SessionContext{"shared", "direct", "shared", "shared"}
	got := stored(t, store, ctx, "conv")
	if len(got) != len(want) {
		t.Fatalf("stored %d rows, want %d", len(got), len(want))
	}
	for i, m := range got {
		if m.SessionContext != want[i] {
			t.Errorf("row %d (%s, turn %d) is %q, want %q", i+1, m.Role, m.Turn, m.SessionContext, want[i])
		}
	}
}

// A turn started with a stated origin is written, every row of it, with that
// origin: what the agent says, the tools it calls and what they return. The
// person's own turn afterwards is direct, as before.
func TestATurnStartedAsSomethingIsThatThroughout(t *testing.T) {
	store, ctx := kindStore(t)
	llm := &mockToolCallingLLM{responses: []mockLLMResponse{
		{content: "Let me check.", toolCalls: []llmtypes.ToolCall{{ID: "c1", Name: "calculator", Input: map[string]interface{}{"expression": "1+1"}}}},
		{content: "It is 2."},
		{content: "Hello."},
	}}
	cfg := DefaultConfig()
	cfg.PatternConfig = DefaultPatternConfig()
	cfg.PatternConfig.UseLLMClassifier = false
	ag := NewAgent(&mockBackend{}, llm, WithConfig(cfg), WithMemory(NewMemoryWithStore(store)))
	ag.RegisterTool(&mockCalculatorTool{})

	if _, err := ag.ChatWithProgressAs(ctx, "conv", "The loop stopped: what is 1+1?", "loop:run-1@7", nil); err != nil {
		t.Fatal(err)
	}
	loopTurn := stored(t, store, ctx, "conv")
	if len(loopTurn) < 3 {
		t.Fatalf("the loop's turn stored %d rows", len(loopTurn))
	}
	roles := map[string]bool{}
	for _, m := range loopTurn {
		roles[m.Role] = true
		if m.SessionContext != "loop:run-1@7" {
			t.Errorf("a %s row of the loop's turn is %q", m.Role, m.SessionContext)
		}
	}
	if !roles["assistant"] || !roles["tool"] {
		t.Fatalf("the turn did not store the agent's work: %v", roles)
	}

	if _, err := ag.Chat(ctx, "conv", "hi"); err != nil {
		t.Fatal(err)
	}
	for _, m := range stored(t, store, ctx, "conv")[len(loopTurn):] {
		if m.SessionContext != "direct" {
			t.Errorf("a %s row of the person's turn is %q", m.Role, m.SessionContext)
		}
	}
}

// Without a store there is no insert to derive it: the rows of a turn still
// carry the turn's origin, and a turn that names none is direct.
func TestATurnsRowsCarryItsOriginWithoutAStore(t *testing.T) {
	a := NewAgent(nil, &gatedLLM{}, WithName("manager"))
	ctx := context.Background()
	if _, err := a.ChatWithProgressAs(ctx, "s1", "the loop stopped", "loop:run-1@7", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Chat(ctx, "s1", "and now me"); err != nil {
		t.Fatal(err)
	}
	sess, _ := a.GetSession("s1")
	want := map[int64]llmtypes.SessionContext{1: "loop:run-1@7", 2: llmtypes.SessionContextDirect}
	rows := 0
	for _, m := range rawSessionMessages(sess) {
		rows++
		if m.SessionContext != want[m.Turn] {
			t.Fatalf("turn %d %s row carries origin %q, want %q", m.Turn, m.Role, m.SessionContext, want[m.Turn])
		}
	}
	if rows < 4 {
		t.Fatalf("fixture: %d rows, want the request and reply of two turns", rows)
	}
}

// One insert derives a row's session_context from its turn and stores its
// thinking text and its stop reason. A reply that says nothing of who it is
// for takes its turn's context and is read back with both; the reply of the
// next turn has its own.
func TestARowThatTakesItsTurnsContextKeepsItsThinkingAndStopReason(t *testing.T) {
	store, ctx := kindStore(t)
	write := func(m *Message, start bool) *Message {
		if err := store.SaveMessage(ctx, "conv", m, start); err != nil {
			t.Fatal(err)
		}
		return m
	}
	write(&Message{Role: "user", Content: "a loop stopped", SessionContext: "loop:run-1@7"}, true)
	reply := write(&Message{Role: "assistant", Content: "looking", Thinking: "why it stopped", StopReason: "tool_use"}, false)
	write(&Message{Role: "user", Content: "hello"}, true)
	write(&Message{Role: "assistant", Content: "hi", Thinking: "a greeting", StopReason: "end_turn"}, false)

	if reply.SessionContext != "loop:run-1@7" || reply.Turn != 1 {
		t.Errorf("the in-memory reply was stamped %q, turn %d", reply.SessionContext, reply.Turn)
	}
	got := stored(t, store, ctx, "conv")
	if len(got) != 4 {
		t.Fatalf("stored %d rows, want 4", len(got))
	}
	for _, want := range []struct {
		row            int
		kind           llmtypes.SessionContext
		turn           int64
		thinking, stop string
	}{
		{0, "loop:run-1@7", 1, "", ""},
		{1, "loop:run-1@7", 1, "why it stopped", "tool_use"},
		{2, "direct", 2, "", ""},
		{3, "direct", 2, "a greeting", "end_turn"},
	} {
		m := got[want.row]
		if m.SessionContext != want.kind || m.Turn != want.turn || m.Thinking != want.thinking || m.StopReason != want.stop {
			t.Errorf("row %d (%s) is context %q, turn %d, thinking %q, stop reason %q; want %q, %d, %q, %q",
				want.row+1, m.Role, m.SessionContext, m.Turn, m.Thinking, m.StopReason,
				want.kind, want.turn, want.thinking, want.stop)
		}
	}
}
