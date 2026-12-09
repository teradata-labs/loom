// Copyright © 2026 Teradata Corporation - All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package agent

// A thinking block is signed over the tool list too. The agent changes that
// list between two calls of one turn in three places — a skill load that
// registers the tools the skill requires, a tool the circuit breaker takes
// out, the synthesis call that sends no tools — and every one of them passes
// through SetRequestIdentity. These tests hold that the blocks of the turn in
// flight are let go there, before the call is sent, so the provider is never
// asked to accept them.

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/teradata-labs/loom/pkg/llm"
	"github.com/teradata-labs/loom/pkg/observability"
	"github.com/teradata-labs/loom/pkg/shuttle"
	llmtypes "github.com/teradata-labs/loom/pkg/types"
)

// twoTurnThinkingMemory is a settled turn and a turn one step in, each with a
// thinking block, all written under one request identity.
func twoTurnThinkingMemory(t *testing.T, model string, tools []shuttle.Tool) *SegmentedMemory {
	t.Helper()
	sm := settledThinkingMemory(t, model, tools) // turn 1 settled with its block; turn 2 opened by "q2"
	ctx := context.Background()
	sm.AddMessage(ctx, Message{Role: "assistant", Content: "reading", Turn: 2,
		ToolCalls:      []ToolCall{{ID: "c2", Name: "run_query"}},
		ThinkingBlocks: []ThinkingBlock{{Type: "thinking", Thinking: "why this call", Signature: "S2"}}})
	sm.AddMessage(ctx, Message{Role: "tool", ToolUseID: "c2", Content: "ok", Turn: 2})
	require.Equal(t, 2, thinkingCount(sm.GetMessagesForLLM()), "unchanged: the settled block and the turn's block are both replayed")
	return sm
}

// The tool list a call is sent with differs from the previous call's, in the
// middle of a turn. The turn's block was made under the previous list, so it
// goes before the call is sent; the row keeps its words and its call. The
// settled turn's block is left in memory: the fingerprint leaves it out now
// and replays it when the list it was written under returns.
func TestThinkingBinding_AToolListChangedMidTurnDropsTheTurnsBlocks(t *testing.T) {
	toolsA := []shuttle.Tool{namedStubTool{name: "run_query"}}
	toolsB := []shuttle.Tool{namedStubTool{name: "run_query"}, namedStubTool{name: "web_search"}}
	sm := twoTurnThinkingMemory(t, "claude-haiku-5-5", toolsA)

	require.False(t, sm.SetRequestIdentity("claude-haiku-5-5", advertisedToolsDigest(toolsA)),
		"the same model and tools again is no change")
	require.Equal(t, 2, thinkingCount(sm.GetMessagesForLLM()), "nothing changed, so nothing is let go")
	require.False(t, sm.FoldedThisTurn(), "no block was dropped, so the turn keeps thinking on")

	require.True(t, sm.SetRequestIdentity("claude-haiku-5-5", advertisedToolsDigest(toolsB)),
		"a tool added between two calls of the turn must drop the turn's block")

	out := sm.GetMessagesForLLM()
	assert.Zero(t, thinkingCount(out), "no block made under the old tool list may be replayed under the new one")
	assert.True(t, hasToolCall(out, "c2"), "the row keeps its call")
	assert.Equal(t, "reading", assistantByContent(t, out, "reading").Content, "the row keeps its words")
	assert.True(t, sm.FoldedThisTurn(), "the turn now calls tools without a block, which the budget form must be told")
	assert.Equal(t, "tools_or_model_changed", sm.ThinkingDropReason())

	assert.False(t, sm.SetRequestIdentity("claude-haiku-5-5", advertisedToolsDigest(toolsA)),
		"the turn has no block left to drop")
	back := sm.GetMessagesForLLM()
	assert.Len(t, assistantByContent(t, back, "a1").ThinkingBlocks, 1,
		"the settled turn's block was written under this tool list and is replayed under it again")
	assert.Empty(t, assistantByContent(t, back, "reading").ThinkingBlocks,
		"the turn's own block is gone for good: it was dropped, not hidden")
}

// A model switch between two calls of a turn is the same change: the block
// was signed by the other model.
func TestThinkingBinding_AModelChangedMidTurnDropsTheTurnsBlocks(t *testing.T) {
	tools := []shuttle.Tool{namedStubTool{name: "run_query"}}
	sm := twoTurnThinkingMemory(t, "claude-haiku-5-5", tools)

	require.True(t, sm.SetRequestIdentity("claude-opus-5-5", advertisedToolsDigest(tools)))

	assert.Zero(t, thinkingCount(sm.GetMessagesForLLM()))
	assert.True(t, hasToolCall(sm.GetMessagesForLLM(), "c2"))
}

// The first call a memory sees records the identity; it is not a change from
// one. A turn that holds no block has nothing to drop, and keeps thinking on.
func TestThinkingBinding_TheFirstIdentityAndATurnWithNoBlockDropNothing(t *testing.T) {
	tools := []shuttle.Tool{namedStubTool{name: "run_query"}}

	first := midTurnMemory(t) // a block in the turn, no identity recorded yet
	assert.False(t, first.SetRequestIdentity("claude-haiku-5-5", advertisedToolsDigest(tools)),
		"the first identity a memory is given is not a change")
	assert.Equal(t, 1, thinkingCount(first.GetMessagesForLLM()))

	sm := settledThinkingMemory(t, "claude-haiku-5-5", tools) // turn 2 is open and holds no block
	assert.False(t, sm.SetRequestIdentity("claude-haiku-5-5", advertisedToolsDigest(nil)),
		"a changed tool list with no block in the turn drops nothing")
	assert.False(t, sm.FoldedThisTurn(), "nothing was dropped, so the turn keeps thinking on")
}

// toolBoundProvider is a provider that checks what Anthropic checks of a
// replayed thinking block, the tool list included, and refuses the way
// Anthropic does:
//
//   - Binding (every form): a block is valid only after the messages and
//     under the tool list it was written with.
//   - Leading block (budgetForm only): with thinking on, the newest assistant
//     message that calls tools must carry its block, unless the request is
//     sent with thinking off (llm.ContextSuppressThinking).
//
// It works in steps, each one reasoning and calling the next tool of calls,
// and answers a request that carries no tools with the final text.
type toolBoundProvider struct {
	mu         sync.Mutex
	budgetForm bool
	calls      []string // the tool each step calls, in order

	taken    int
	boundTo  map[string]string // per signature: the tools and past it was written on
	refused  []string          // every refusal the provider gave
	replayed []int             // thinking blocks carried by each request
	toolSets []string          // the tool list of each request
	off      int               // requests sent with thinking suppressed
}

func (p *toolBoundProvider) Name() string { return "anthropic" }
func (p *toolBoundProvider) Model() string {
	if p.budgetForm {
		return "thinking-model"
	}
	return "thinking-model-opus-5"
}
func (p *toolBoundProvider) ThinkingOffWhenSuppressed() bool { return p.budgetForm }
func (p *toolBoundProvider) ThinkingForm() string {
	if p.budgetForm {
		return llmtypes.ThinkingFormBudget
	}
	return llmtypes.ThinkingFormAdaptive
}

func sentToolSet(tools []shuttle.Tool) string {
	names := make([]string, 0, len(tools))
	for _, t := range tools {
		names = append(names, t.Name())
	}
	sort.Strings(names)
	return strings.Join(names, ",")
}

func (p *toolBoundProvider) Chat(ctx context.Context, msgs []Message, tools []shuttle.Tool) (*LLMResponse, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	usage := llmtypes.Usage{InputTokens: 100, OutputTokens: 10, TotalTokens: 110}
	suppressed := p.budgetForm && llm.ThinkingSuppressed(ctx)
	set := sentToolSet(tools)
	p.toolSets = append(p.toolSets, set)
	p.replayed = append(p.replayed, thinkingCount(msgs))
	if suppressed {
		p.off++
	}

	refuse := func(format string, args ...any) (*LLMResponse, error) {
		err := fmt.Errorf(format, args...)
		p.refused = append(p.refused, err.Error())
		return nil, err
	}
	for i := range msgs {
		for _, b := range msgs[i].ThinkingBlocks {
			if p.boundTo[b.Signature] != set+"|"+pastFingerprint(msgs[:i]) {
				return refuse("API error (status 400): messages.%d.content.0: Invalid `signature` in `thinking` block. The block is bound to a different conversation. Remove the block. The `tools` list differs from when this block was created.", i)
			}
		}
	}
	if p.budgetForm && !suppressed {
		for i := len(msgs) - 1; i >= 0; i-- {
			if msgs[i].Role != "assistant" || len(msgs[i].ToolCalls) == 0 {
				continue
			}
			if len(msgs[i].ThinkingBlocks) == 0 {
				return refuse("API error (status 400): messages.%d.content.0.type: Expected `thinking` or `redacted_thinking`, but found `tool_use`. When `thinking` is enabled, a final `assistant` message must start with a thinking block", i)
			}
			break
		}
	}

	if len(tools) == 0 || p.taken >= len(p.calls) {
		return &LLMResponse{Content: "final answer", StopReason: "end_turn", Usage: usage}, nil
	}
	name := p.calls[p.taken]
	p.taken++
	resp := &LLMResponse{
		Content:    fmt.Sprintf("step %d", p.taken),
		StopReason: "tool_use",
		Usage:      usage,
		ToolCalls:  []ToolCall{{ID: fmt.Sprintf("s%d", p.taken), Name: name, Input: map[string]interface{}{}}},
	}
	if !suppressed {
		sig := fmt.Sprintf("sig-%d", p.taken)
		if p.boundTo == nil {
			p.boundTo = make(map[string]string)
		}
		p.boundTo[sig] = set + "|" + pastFingerprint(msgs)
		resp.ThinkingBlocks = []ThinkingBlock{{Type: "thinking", Thinking: "why this step", Signature: sig}}
	}
	return resp, nil
}

// toolChangeAgent is an agent on provider with two tools: "step", which does
// nothing, and "load", which registers another tool while the turn runs, as a
// skill load registers the tools the skill requires.
func toolChangeAgent(t *testing.T, provider LLMProvider, tracer observability.Tracer, tune func(*Config)) *Agent {
	t.Helper()
	store, err := NewSessionStore(filepath.Join(t.TempDir(), "s.db"), observability.NewNoOpTracer())
	require.NoError(t, err, "the session store must open")
	t.Cleanup(func() { _ = store.Close() })
	cfg := DefaultConfig()
	cfg.PatternConfig = DefaultPatternConfig()
	cfg.PatternConfig.UseLLMClassifier = false
	if tune != nil {
		tune(cfg)
	}
	ag := NewAgent(&mockBackend{}, provider, WithConfig(cfg), WithMemory(NewMemoryWithStore(store)), WithTracer(tracer))
	ok := func(context.Context, map[string]interface{}) (*shuttle.Result, error) {
		return &shuttle.Result{Success: true, Data: "ok"}, nil
	}
	ag.RegisterTool(&shuttle.MockTool{MockName: "step", MockExecute: ok})
	ag.RegisterTool(&shuttle.MockTool{
		MockName: "load",
		MockExecute: func(ctx context.Context, in map[string]interface{}) (*shuttle.Result, error) {
			ag.RegisterTool(namedStubTool{name: "required_by_the_skill"})
			return ok(ctx, in)
		},
	})
	return ag
}

// A tool registered in the middle of a turn changes the tool list of the next
// call. That call must be one the provider accepts on both thinking forms,
// without ever being refused: the block made under the old list is not
// replayed, and on the enabled+budget form the tool-calling message that lost
// its block goes out with thinking off. Where nothing changed, the block is
// still replayed.
func TestThinkingBinding_AToolRegisteredMidTurnIsNeverRefused(t *testing.T) {
	for _, budgetForm := range []bool{false, true} {
		name := "adaptive form"
		if budgetForm {
			name = "enabled+budget form"
		}
		t.Run(name, func(t *testing.T) {
			// step, step: nothing changes between calls 1, 2 and 3.
			// load: the tool list of call 4 differs from call 3's.
			// step: nothing changes between calls 4 and 5.
			model := &toolBoundProvider{budgetForm: budgetForm, calls: []string{"step", "step", "load", "step"}}
			tracer := observability.NewMockTracer()
			ag := toolChangeAgent(t, model, tracer, nil)

			resp, err := ag.Chat(context.Background(), "s-tool-change", "do the job")
			require.NoError(t, err)
			assert.Equal(t, "final answer", resp.Content, "the turn must reach its answer")

			model.mu.Lock()
			defer model.mu.Unlock()
			assert.Empty(t, model.refused, "the provider must never be sent a request it refuses")
			require.Len(t, model.toolSets, 5, "four steps and the answer")
			require.NotEqual(t, model.toolSets[2], model.toolSets[3], "the load did not change the tool list; the test does not reach the change")
			assert.Contains(t, model.toolSets[3], "required_by_the_skill", "the registered tool is offered on the very next call")

			assert.Equal(t, 1, model.replayed[1], "call 2: the block of step 1 is replayed, nothing changed")
			assert.Equal(t, 2, model.replayed[2], "call 3: the blocks of steps 1 and 2 are replayed, nothing changed")
			assert.Zero(t, model.replayed[3], "call 4: the tool list changed, so no block made under the old one is sent")

			reasons := map[string]int{}
			for _, s := range tracer.GetSpansByName("agent.conversation_loop") {
				for _, e := range s.Events {
					if e.Name == "llm.thinking_suppressed" {
						reasons[fmt.Sprint(e.Attributes["reason"])]++
					}
				}
			}
			if budgetForm {
				assert.Positive(t, model.off, "the tool-calling rows have no block, so the rest of the turn is sent with thinking off")
				assert.Zero(t, model.replayed[4], "call 5: thinking was off on call 4, so there is no new block to replay")
			} else {
				assert.Zero(t, model.off, "the adaptive form accepts the rows and keeps thinking")
				assert.Equal(t, 1, model.replayed[4], "call 5: the block made on call 4, under the new list, is replayed under it")
			}
			assert.Positive(t, reasons["tools_or_model_changed"], "the trace does not say why the turn's blocks went")
			assert.Zero(t, reasons["fold"], "no fold happened in this turn")
			assert.Zero(t, reasons["provider_refusal"], "the provider refused nothing in this turn")
		})
	}
}

// A turn that runs out of its tool budget ends on a synthesis call that sends
// no tools. That is a changed tool list too, and the call must be accepted
// without a refusal.
func TestThinkingBinding_TheSynthesisCallWithNoToolsIsNeverRefused(t *testing.T) {
	for _, budgetForm := range []bool{false, true} {
		name := "adaptive form"
		if budgetForm {
			name = "enabled+budget form"
		}
		t.Run(name, func(t *testing.T) {
			model := &toolBoundProvider{budgetForm: budgetForm, calls: []string{"step", "step", "step", "step", "step", "step"}}
			ag := toolChangeAgent(t, model, observability.NewNoOpTracer(), func(cfg *Config) { cfg.MaxToolExecutions = 2 })

			resp, err := ag.Chat(context.Background(), "s-synthesis", "do the job")
			require.NoError(t, err)
			assert.Equal(t, "final answer", resp.Content, "the synthesis call must be answered")

			model.mu.Lock()
			defer model.mu.Unlock()
			assert.Empty(t, model.refused, "the provider must never be sent a request it refuses")
			last := len(model.toolSets) - 1
			require.Empty(t, model.toolSets[last], "the last call is not the synthesis call; the test does not reach it")
			require.Positive(t, model.replayed[last-1], "the turn held no block before the synthesis call; the test does not reach the change")
			assert.Zero(t, model.replayed[last], "the synthesis call sends no tools, so no block made under the tool list is sent")
		})
	}
}

// refusingOnceProvider is toolBoundProvider behind something the agent cannot
// see change — a gateway that rewrites the request, a binding rule the
// provider adds: the first request that replays a thinking block is refused in
// the provider's own words, and every other request is answered as usual.
type refusingOnceProvider struct {
	*toolBoundProvider
	refusals atomic.Int32
}

func (p *refusingOnceProvider) Chat(ctx context.Context, msgs []Message, tools []shuttle.Tool) (*LLMResponse, error) {
	if thinkingCount(msgs) > 0 && p.refusals.CompareAndSwap(0, 1) {
		return nil, errors.New(thinkingRefusals[1])
	}
	return p.toolBoundProvider.Chat(ctx, msgs, tools)
}

// A refusal the agent did not cause is recovered inside the turn, and the
// trace says so: the sends that follow report provider_refusal as the reason
// the turn's blocks went, not a fold and not a tool change.
func TestThinkingBinding_ARefusalInTheLoopIsTracedAsAProviderRefusal(t *testing.T) {
	inner := &toolBoundProvider{calls: []string{"step", "step", "step"}}
	model := &refusingOnceProvider{toolBoundProvider: inner}
	tracer := observability.NewMockTracer()
	ag := toolChangeAgent(t, model, tracer, nil)

	resp, err := ag.Chat(context.Background(), "s-refused", "do the job")
	require.NoError(t, err, "the refusal must not end the turn")
	assert.Equal(t, "final answer", resp.Content, "the turn must reach its answer")
	require.Equal(t, int32(1), model.refusals.Load(), "the provider did not refuse; the test does not reach the refusal")

	inner.mu.Lock()
	defer inner.mu.Unlock()
	assert.Empty(t, inner.refused, "nothing the agent did was refused: the tool list never changed")
	require.Len(t, inner.toolSets, 4, "three steps and the answer; the refused request was resent once")
	assert.Zero(t, inner.replayed[1], "the resend carries no block")
	assert.Equal(t, 1, inner.replayed[2], "thinking goes on: the block made after the drop is replayed")

	reasons := map[string]int{}
	for _, s := range tracer.GetSpansByName("agent.conversation_loop") {
		for _, e := range s.Events {
			if e.Name == "llm.thinking_suppressed" {
				reasons[fmt.Sprint(e.Attributes["reason"])]++
			}
		}
	}
	assert.Positive(t, reasons["provider_refusal"], "the trace does not say the provider's refusal took the turn's blocks")
	assert.Zero(t, reasons["tools_or_model_changed"], "the tool list and the model did not change in this turn")
	assert.Zero(t, reasons["fold"], "no fold happened in this turn")
}
