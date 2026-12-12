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
	"math/rand"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	llmtypes "github.com/teradata-labs/loom/pkg/llm/types"
	"github.com/teradata-labs/loom/pkg/shuttle"
)

// tailBudgetAgent mirrors reliefSeamAgent with the served window set, so the
// transient-tail size budget (a fraction of the model's context window) is
// deterministic in the test.
func tailBudgetAgent(t *testing.T, llm interface {
	Chat(context.Context, []llmtypes.Message, []shuttle.Tool) (*llmtypes.LLMResponse, error)
	Name() string
	Model() string
}, sessionID string, sm *SegmentedMemory, maxModelContextTokens int, opts ...Option) *Agent {
	t.Helper()
	cfg := DefaultConfig()
	cfg.PatternConfig = DefaultPatternConfig()
	cfg.PatternConfig.UseLLMClassifier = false
	cfg.MaxModelContextTokens = maxModelContextTokens
	ag := NewAgent(&mockBackend{}, llm, append([]Option{WithConfig(cfg)}, opts...)...)
	session := ag.memory.GetOrCreateSession(context.Background(), sessionID)
	session.SegmentedMem = sm
	return ag
}

// denseHex builds n bytes of deterministic hex text: tokenizers spend a token
// every ~2-3 hex characters, so the byte length converts to tokens at close to
// the estimate's worst case. Used where a test needs a tail whose token count
// is a known fraction of its byte length.
func denseHex(n int) string {
	rng := rand.New(rand.NewSource(42))
	const hexDigits = "0123456789abcdef"
	b := make([]byte, n)
	for i := range b {
		b[i] = hexDigits[rng.Intn(len(hexDigits))]
	}
	return string(b)
}

// rolesOf lists the roles currently in the memory, in order.
func rolesOf(sm *SegmentedMemory) []string {
	var out []string
	for _, m := range sm.GetMessages() {
		out = append(out, m.Role)
	}
	return out
}

// TestTransientTail_OversizedTailFailsTheTurnBeforeAnyCall: a sampled tail
// over the size budget (10% of the model's context window, at the estimate's
// own bytes-per-token factor) fails the turn with ErrTransientTailTooLarge
// naming the tail's size and the limit — before any provider call, with the
// session history untouched.
func TestTransientTail_OversizedTailFailsTheTurnBeforeAnyCall(t *testing.T) {
	ctx := context.Background()
	sm := NewSegmentedMemory("ROM", 200000, 20000)
	sm.AddMessage(ctx, Message{Role: "user", Content: "q1", Turn: 1})

	tail := strings.Repeat("x", 50000) // 50 KB
	// 100,000-token window: the budget is 10,000 tokens = 20,000 bytes.
	llm := &recordingToolLLM{mockToolCallingLLM: &mockToolCallingLLM{
		responses: []mockLLMResponse{{content: "done"}},
	}}
	ag := tailBudgetAgent(t, llm, "s-tail-big", sm, 100000,
		WithTransientTail(func(context.Context) string { return tail }))

	_, err := ag.Chat(ctx, "s-tail-big", "go")
	require.Error(t, err, "an oversized tail must fail the turn")
	assert.ErrorIs(t, err, ErrTransientTailTooLarge)
	assert.Contains(t, err.Error(), "50000", "the error names the tail's size")
	assert.Contains(t, err.Error(), "20000", "the error names the limit")

	assert.Len(t, llm.seen, 0, "no provider call is made")

	// History untouched: only the turn's own user row joined the session.
	roles := rolesOf(sm)
	assert.NotContains(t, roles, "assistant", "no assistant row was added")
	assert.NotContains(t, roles, "tool", "no tool row was added")
	assert.Contains(t, roles, "user")
}

// TestTransientTail_ConstantTailPassesEveryTurn: the budget is per turn. A
// constant tail that fits the cap on turn 1 must fit it again on turn 2:
// turnTailPinnedBytes still holds turn 1's pinned bytes when turn 2's first
// check runs (PinTurnNotes resets it at the turn's first pin, which runs
// after the check), so the check must budget the current turn only — without
// that, turn 2 counts the same tail twice and fails with
// ErrTransientTailTooLarge.
func TestTransientTail_ConstantTailPassesEveryTurn(t *testing.T) {
	ctx := context.Background()
	sm := NewSegmentedMemory("ROM", 200000, 20000)
	sm.AddMessage(ctx, Message{Role: "user", Content: "q1", Turn: 1})

	// A constant 12,000-byte card: half of the 20,000-byte budget (10% of a
	// 100,000-token window at the estimate's own bytes-per-token factor).
	tail := strings.Repeat("x", 12000)
	llm := &recordingToolLLM{mockToolCallingLLM: &mockToolCallingLLM{
		responses: []mockLLMResponse{{content: "done"}, {content: "done"}},
	}}
	ag := tailBudgetAgent(t, llm, "s-tail-two-turns", sm, 100000,
		WithTransientTail(func(context.Context) string { return tail }))

	_, err := ag.Chat(ctx, "s-tail-two-turns", "go")
	require.NoError(t, err, "turn 1 passes: 12,000 of the 20,000 bytes")

	_, err = ag.Chat(ctx, "s-tail-two-turns", "go again")
	require.NoError(t, err,
		"turn 2 must budget from the current turn only: the same tail fits again")
	assert.Len(t, llm.seen, 2, "both turns reached the provider")
}

// TestTransientTail_PerTurnAccumulationHitsTheCap: the budget covers every
// tail value pinned in the turn, so a card that changes on every call
// accumulates note by note until the sampled value no longer fits under the
// cap — the turn then fails with ErrTransientTailTooLarge, and the failing
// sample made no provider call.
func TestTransientTail_PerTurnAccumulationHitsTheCap(t *testing.T) {
	ctx := context.Background()
	sm := NewSegmentedMemory("ROM", 200000, 20000)
	sm.AddMessage(ctx, Message{Role: "user", Content: "q1", Turn: 1})

	// A 2 KB card that changes every call: each distinct value pins one
	// 2,048-byte note. The budget for a 100,000-token window is 20,000
	// bytes, so the 10th distinct value (20,480 bytes pinned) must fail.
	calls := 0
	llm := &recordingToolLLM{mockToolCallingLLM: &mockToolCallingLLM{
		responses: make([]mockLLMResponse, 40),
	}}
	for i := range llm.responses {
		llm.responses[i].toolCalls = []llmtypes.ToolCall{
			{ID: fmt.Sprintf("c%d", i), Name: "probe", Input: map[string]interface{}{}},
		}
	}
	ag := tailBudgetAgent(t, llm, "s-tail-accum", sm, 100000,
		WithTransientTail(func(context.Context) string {
			calls++
			return fmt.Sprintf("card %d %s", calls, strings.Repeat("y", 2040))
		}))
	ag.RegisterTool(namedStubTool{name: "probe"})

	_, err := ag.Chat(ctx, "s-tail-accum", "go")
	require.Error(t, err, "accumulating past the cap must fail the turn")
	assert.ErrorIs(t, err, ErrTransientTailTooLarge)
	assert.Contains(t, err.Error(), "transient tail")

	// Nine calls carried nine distinct values; the tenth sample was refused
	// before any send.
	assert.Equal(t, 9, len(llm.seen),
		"the failing sample made no provider call")
}

// TestTransientTail_ReliefSkippedWhenTailAloneExceedsTarget: after a
// context-too-long refusal, relief sheds settled history to make room for
// text it can never drop. When the tail alone already exceeds the relief
// target, that trade is hopeless: relief is skipped, every history row is
// kept, and the turn fails with ErrTransientTailTooLarge naming the tail.
func TestTransientTail_ReliefSkippedWhenTailAloneExceedsTarget(t *testing.T) {
	ctx := context.Background()
	// usable = 150,000 - 20,000 = 130,000 tokens: start mark 117,000 (the
	// 14 short rows plus the pending tail stay under it, so no in-loop fold
	// arms), recovery release mark 40% = 52,000.
	sm := NewSegmentedMemory("ROM", 150000, 20000)
	comp := &countingCompressor{}
	sm.SetCompressor(comp)
	for i := 1; i <= 7; i++ {
		sm.AddMessage(ctx, Message{Role: "user", Content: fmt.Sprintf("question %d", i), Turn: 1})
		sm.AddMessage(ctx, Message{Role: "assistant", Content: fmt.Sprintf("answer %d", i), Turn: 1})
	}

	// The reviewed refusal case: a 211 KB tail. It fits the sample budget of
	// the 4,000,000-token served window (10% = 800,000 bytes), reaches the
	// provider, and the provider refuses the synthesis send as too long.
	tail := denseHex(211 * 1024)
	require.Len(t, tail, 216064)

	llm := &tailReliefLLM{toolCalls: 1, refuseOnce: true}
	ag := tailBudgetAgent(t, llm, "s-tail-relief-skip", sm, 4000000,
		WithTransientTail(func(context.Context) string { return tail }))
	ag.config.MaxTurns = 1
	ag.RegisterTool(namedStubTool{name: "probe"})

	// Fixture invariant: the tail alone exceeds the relief target, which is
	// what makes the relief pass hopeless.
	target := sm.reliefTargetTokens(pressureRecoveryPenalty)
	tailTok := sm.tailTokens(tail)
	require.Greater(t, tailTok, target,
		"fixture: the tail (%d tokens) must exceed the relief target (%d tokens)", tailTok, target)

	_, err := ag.Chat(ctx, "s-tail-relief-skip", "go")
	require.Error(t, err, "the turn fails: relief cannot make room for the tail")
	assert.ErrorIs(t, err, ErrTransientTailTooLarge)
	assert.Contains(t, err.Error(), "216064", "the error names the tail's size")

	assert.Zero(t, comp.calls, "relief must be skipped, not run")

	rows := 0
	for _, m := range sm.GetMessages() {
		if m.Turn == 1 {
			rows++
		}
	}
	assert.Equal(t, 14, rows, "every history row is kept: nothing was shed")
}
