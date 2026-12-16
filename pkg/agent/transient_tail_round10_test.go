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
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/teradata-labs/loom/pkg/llm"
	llmtypes "github.com/teradata-labs/loom/pkg/llm/types"
	"github.com/teradata-labs/loom/pkg/observability"
	"github.com/teradata-labs/loom/pkg/shuttle"
	"github.com/teradata-labs/loom/pkg/types"
)

// spansNamed returns the spans the tracer started with the given name.
func (tr *spanKeepingTracer) spansNamed(name string) []*observability.Span {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	var out []*observability.Span
	for _, sp := range tr.spans {
		if sp.Name == name {
			out = append(out, sp)
		}
	}
	return out
}

// attrOn reports the span's attribute and whether any span of that name holds it.
func attrOn(tr *spanKeepingTracer, spanName, key string) (interface{}, bool) {
	for _, sp := range tr.spansNamed(spanName) {
		if v, ok := sp.Attributes[key]; ok {
			return v, true
		}
	}
	return nil, false
}

// TestTransientTail_RepeatAfterAnotherValueIsCounted (round 10, F18): the
// budget looks at the turn's LATEST pinned tail only. With X then Y pinned, a
// sample of X pins a third note (the latest tail is Y), so it adds its bytes.
// Scanning past Y to the older X found a match and counted nothing, so a tail
// that alternates could grow past the cap unseen.
func TestTransientTail_RepeatAfterAnotherValueIsCounted(t *testing.T) {
	ctx := context.Background()
	sm := NewSegmentedMemory("ROM", 200000, 20000)
	sm.AddMessage(ctx, Message{Role: "user", Content: "q1", Turn: 1})
	x, y := strings.Repeat("x", 1000), strings.Repeat("y", 1000)
	sm.PinTurnNotes(TurnReminder{Tail: true, Text: x})
	sm.PinTurnNotes(TurnReminder{Tail: true, Text: y})
	require.Equal(t, 2000, sm.transientTailBudgetBytes(y), "the latest tail repeated adds nothing")
	assert.Equal(t, 3000, sm.transientTailBudgetBytes(x),
		"X after Y is a new note: 2000 pinned + 1000 sampled")
}

// TestTransientTail_LimitReadsModelUnderLock (round 10, F19): the window
// lookup reads the agent's model while a runtime model switch writes it under
// a.mu. Run under -race, an unlocked read of a.llm is reported here.
func TestTransientTail_LimitReadsModelUnderLock(t *testing.T) {
	cfg := DefaultConfig() // MaxModelContextTokens unset: the lookup reaches a.llm
	first := &mockToolCallingLLM{}
	second := &mockToolCallingLLM{}
	ag := NewAgent(&mockBackend{}, first, WithConfig(cfg))

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 500; i++ {
			if i%2 == 0 {
				ag.switchAgentLLM(second, nil)
			} else {
				ag.switchAgentLLM(first, nil)
			}
		}
	}()
	for i := 0; i < 500; i++ {
		_ = ag.transientTailLimitBytes()
	}
	wg.Wait()
}

// TestTransientTail_RejectionLandsOnLoopSpan (round 10, F20): the rejection
// attributes belong to the conversation-loop span, the span that failed.
func TestTransientTail_RejectionLandsOnLoopSpan(t *testing.T) {
	ctx := context.Background()
	sm := NewSegmentedMemory("ROM", 200000, 20000)
	sm.AddMessage(ctx, Message{Role: "user", Content: "q1", Turn: 1})
	tracer := &spanKeepingTracer{}
	llm := &recordingToolLLM{mockToolCallingLLM: &mockToolCallingLLM{responses: []mockLLMResponse{{content: "done"}}}}
	ag := tailBudgetAgent(t, llm, "s-tail-span-reject", sm, 100000,
		WithTracer(tracer),
		WithTransientTail(func(context.Context) string { return strings.Repeat("x", 50000) }))

	_, err := ag.Chat(ctx, "s-tail-span-reject", "go")
	require.ErrorIs(t, err, ErrTransientTailTooLarge)

	v, ok := attrOn(tracer, "agent.conversation_loop", "transient_tail.rejected")
	require.True(t, ok, "transient_tail.rejected must be set on the agent.conversation_loop span")
	assert.Equal(t, true, v)
	_, onChat := attrOn(tracer, "agent.chat", "transient_tail.rejected")
	assert.False(t, onChat, "and not on the parent chat span")
}

// TestTransientTail_ReliefSkipLandsOnLoopSpan (round 10, F20): the relief-skip
// attribute is set on the loop span too, on the synthesis send's refusal.
func TestTransientTail_ReliefSkipLandsOnLoopSpan(t *testing.T) {
	ctx := context.Background()
	sm := NewSegmentedMemory("ROM", 150000, 20000)
	sm.SetCompressor(&countingCompressor{})
	for i := 1; i <= 7; i++ {
		sm.AddMessage(ctx, Message{Role: "user", Content: fmt.Sprintf("question %d", i), Turn: 1})
		sm.AddMessage(ctx, Message{Role: "assistant", Content: fmt.Sprintf("answer %d", i), Turn: 1})
	}
	tail := denseHex(211 * 1024)
	tracer := &spanKeepingTracer{}
	llm := &tailReliefLLM{toolCalls: 1, refuseOnce: true}
	ag := tailBudgetAgent(t, llm, "s-tail-span-relief", sm, 4000000,
		WithTracer(tracer),
		WithTransientTail(func(context.Context) string { return tail }))
	ag.config.MaxTurns = 1
	ag.RegisterTool(namedStubTool{name: "probe"})

	_, err := ag.Chat(ctx, "s-tail-span-relief", "go")
	require.ErrorIs(t, err, ErrTransientTailTooLarge)

	v, ok := attrOn(tracer, "agent.conversation_loop", "transient_tail.relief_skipped")
	require.True(t, ok, "transient_tail.relief_skipped must be set on the agent.conversation_loop span")
	assert.Equal(t, true, v)
	_, onChat := attrOn(tracer, "agent.chat", "transient_tail.relief_skipped")
	assert.False(t, onChat)
}

// TestTransientTail_SynthesisPinEventLandsOnLoopSpan (round 10, F20): a tail
// the synthesis send pins as a new note emits transient_tail.added on the
// loop span, like the loop's own sends do.
func TestTransientTail_SynthesisPinEventLandsOnLoopSpan(t *testing.T) {
	n := 0
	tracer := &spanKeepingTracer{}
	llm := &recordingToolLLM{mockToolCallingLLM: &mockToolCallingLLM{
		responses: []mockLLMResponse{
			{toolCalls: []llmtypes.ToolCall{{ID: "c1", Name: "stub", Input: map[string]interface{}{}}}},
			{content: "done"},
		},
	}}
	ag := NewAgent(&mockBackend{}, llm,
		WithConfig(&Config{MaxTurns: 1, MaxToolExecutions: 10, MaxIterations: 10}),
		WithTracer(tracer),
		WithTransientTail(func(context.Context) string {
			n++
			return fmt.Sprintf("v%d", n)
		}))
	ag.RegisterTool(namedStubTool{name: "stub"})
	_, err := ag.Chat(context.Background(), "s-tail-span-synth", "go")
	require.NoError(t, err)

	onLoop := 0
	for _, sp := range tracer.spansNamed("agent.conversation_loop") {
		for _, ev := range sp.Events {
			if ev.Name == "transient_tail.added" {
				onLoop++
			}
		}
	}
	assert.Equal(t, 2, onLoop, "the loop call and the synthesis call each pinned a new value, both on the loop span")
	assert.Len(t, tracer.eventsNamed("transient_tail.added"), 2, "and nowhere else")
}

// refuseLoopLLM refuses every ordinary send as too long — a refusal at the
// loop's own send, not the synthesis send.
type refuseLoopLLM struct {
	mu    sync.Mutex
	calls int
}

func (l *refuseLoopLLM) Name() string  { return "mock" }
func (l *refuseLoopLLM) Model() string { return "mock-v1" }
func (l *refuseLoopLLM) Chat(_ context.Context, msgs []llmtypes.Message, _ []shuttle.Tool) (*llmtypes.LLMResponse, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.calls++
	if promptHas(msgs, "Context maintenance: summarise the work so far") {
		return &llmtypes.LLMResponse{Content: `{"summary": "state carried forward"}`}, nil
	}
	return nil, fmt.Errorf("API error (status 400): prompt is too long: %w", llm.ErrContextTooLong)
}

// TestTransientTail_LoopSendRefusalSkipsRelief (round 10, F21): the loop's
// own send, refused as too long with a tail that alone exceeds the relief
// target, must skip relief and fail the turn naming the tail — with every
// history row kept. Deleting the tailBlocksRelief call at the loop send turns
// this red.
func TestTransientTail_LoopSendRefusalSkipsRelief(t *testing.T) {
	ctx := context.Background()
	sm := NewSegmentedMemory("ROM", 150000, 20000)
	comp := &countingCompressor{}
	sm.SetCompressor(comp)
	for i := 1; i <= 7; i++ {
		sm.AddMessage(ctx, Message{Role: "user", Content: fmt.Sprintf("question %d", i), Turn: 1})
		sm.AddMessage(ctx, Message{Role: "assistant", Content: fmt.Sprintf("answer %d", i), Turn: 1})
	}
	tail := denseHex(211 * 1024)
	require.Greater(t, sm.tailTokens(tail), sm.reliefTargetTokens(pressureRecoveryPenalty),
		"fixture: the tail alone exceeds the relief target")

	refuser := &refuseLoopLLM{}
	ag := tailBudgetAgent(t, refuser, "s-tail-loop-refusal", sm, 4000000,
		WithTransientTail(func(context.Context) string { return tail }))

	_, err := ag.Chat(ctx, "s-tail-loop-refusal", "go")
	require.ErrorIs(t, err, ErrTransientTailTooLarge)
	assert.Contains(t, err.Error(), "no history was shed")
	assert.Zero(t, comp.calls, "relief must be skipped, not run")
	rows := 0
	for _, m := range sm.GetMessages() {
		if m.Turn == 1 {
			rows++
		}
	}
	assert.Equal(t, 14, rows, "every history row is kept")
}

// TestTransientTail_ScriptedReplayDoesNotSampleTheTail (round 10, Q13): a
// scripted replay turn (WithScriptedResponse) makes no provider call, so the
// caller's tail function is not run for it and cannot fail it.
func TestTransientTail_ScriptedReplayDoesNotSampleTheTail(t *testing.T) {
	ctx := context.Background()
	sm := NewSegmentedMemory("ROM", 200000, 20000)
	sm.AddMessage(ctx, Message{Role: "user", Content: "q1", Turn: 1})
	calls := 0
	llm := &recordingToolLLM{mockToolCallingLLM: &mockToolCallingLLM{responses: []mockLLMResponse{{content: "unused"}}}}
	ag := tailBudgetAgent(t, llm, "s-tail-scripted", sm, 100000,
		WithTransientTail(func(context.Context) string {
			calls++
			return strings.Repeat("x", 50000) // over the 20,000-byte budget
		}))

	resp, err := ag.Chat(WithScriptedResponse(ctx, "replayed answer"), "s-tail-scripted", "next")
	require.NoError(t, err, "a scripted replay must not fail on the tail")
	assert.Equal(t, "replayed answer", resp.Content)
	assert.Zero(t, calls, "the tail function is not run for a turn that makes no provider call")
	assert.Empty(t, llm.seen, "no provider call")
}

// TestTransientTail_CapFailureKeepsToolResults (round 10, Q14): a tail that
// changes on every call reaches the cumulative cap mid-turn, after tools ran.
// The turn fails with ErrTransientTailTooLarge, and every tool result the
// turn produced stays in the session — nothing already done is lost.
func TestTransientTail_CapFailureKeepsToolResults(t *testing.T) {
	ctx := context.Background()
	sm := NewSegmentedMemory("ROM", 200000, 20000)
	sm.AddMessage(ctx, Message{Role: "user", Content: "q1", Turn: 1})
	calls := 0
	llm := &recordingToolLLM{mockToolCallingLLM: &mockToolCallingLLM{responses: make([]mockLLMResponse, 40)}}
	for i := range llm.responses {
		llm.responses[i].toolCalls = []llmtypes.ToolCall{
			{ID: fmt.Sprintf("c%d", i), Name: "probe", Input: map[string]interface{}{}},
		}
	}
	ag := tailBudgetAgent(t, llm, "s-tail-q14", sm, 100000,
		WithTransientTail(func(context.Context) string {
			calls++
			return fmt.Sprintf("card %d %s", calls, strings.Repeat("y", 2040))
		}))
	ag.RegisterTool(namedStubTool{name: "probe"})

	_, err := ag.Chat(ctx, "s-tail-q14", "go")
	require.ErrorIs(t, err, ErrTransientTailTooLarge)

	toolRows := 0
	for _, r := range rolesOf(sm) {
		if r == "tool" {
			toolRows++
		}
	}
	assert.Equal(t, 9, toolRows, "the nine tool batches that ran before the cap are all in the session")
	assert.Equal(t, 9, len(llm.seen), "nine provider calls were made; the tenth sample was refused")
}

// TestSystemReminderProducersOpenWithTheConstant (round 10, F22): the prompt
// preview skips user messages that open with types.SystemReminderPrefix, so
// every producer of a harness reminder must open with exactly that constant.
func TestSystemReminderProducersOpenWithTheConstant(t *testing.T) {
	require.Equal(t, "<system-reminder>\n", types.SystemReminderPrefix, "the wire form the preview filter keys on")
	for name, got := range map[string]string{
		"summaryRowOpen":        summaryRowOpen("heading"),
		"systemReminderContent": systemReminderContent("note"),
		"foldInstruction":       foldInstruction,
	} {
		assert.True(t, strings.HasPrefix(got, types.SystemReminderPrefix), "%s must open with the constant", name)
	}
}
