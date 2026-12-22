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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	llmtypes "github.com/teradata-labs/loom/pkg/llm/types"
)

// namedToolLLM is a tool-calling mock that reports a given provider and model.
type namedToolLLM struct {
	*mockToolCallingLLM
	provider, model string
}

func (n namedToolLLM) Name() string  { return n.provider }
func (n namedToolLLM) Model() string { return n.model }

// max_model_context_tokens describes the model the agent was built with. After
// a runtime switch the cap follows the new model's listing, in both directions,
// and an agent switched to a model has the cap of one built on it.
func TestTransientTail_CapFollowsAModelSwitch(t *testing.T) {
	build := func(served int, llm LLMProvider) *Agent {
		cfg := DefaultConfig()
		cfg.MaxModelContextTokens = served
		return NewAgent(&mockBackend{}, llm, WithConfig(cfg))
	}
	model := func(name string) namedToolLLM {
		return namedToolLLM{&mockToolCallingLLM{responses: []mockLLMResponse{{content: "done"}}}, "ollama", name}
	}
	large, small := model("llama3.1"), model("llama3")
	largeListed := build(0, large).transientTailLimitBytes()
	smallListed := build(0, small).transientTailLimitBytes()
	require.Greater(t, largeListed, smallListed)

	ag := build(200_000, large)
	require.Equal(t, 40_000, ag.transientTailLimitBytes(), "the served window holds for the model the agent was built with")
	ag.SetLLMProvider(small)
	assert.Equal(t, smallListed, ag.transientTailLimitBytes(), "large to small")
	ag.SetLLMProvider(large)
	assert.Equal(t, 40_000, ag.transientTailLimitBytes(), "and back")

	ag = build(4_096, small)
	ag.SetLLMProvider(large)
	assert.Equal(t, largeListed, ag.transientTailLimitBytes(), "small to large")

	// Through a turn: the oversized tail never reaches the smaller model.
	cfg := DefaultConfig()
	cfg.MaxModelContextTokens = 200_000
	ag = NewAgent(&mockBackend{}, large, WithConfig(cfg),
		WithTransientTail(func(context.Context) string { return strings.Repeat("x", 30_000) }))
	ag.SetLLMProvider(small)
	_, err := ag.Chat(context.Background(), "s-switch", "go")
	require.ErrorIs(t, err, ErrTransientTailTooLarge)
	assert.Zero(t, small.currentIdx, "no provider call was made")
}

// fn runs for a fold call too, because the fold decision counts its value, but
// a fold call does not send it. Every other call carries its own fresh value.
func TestTransientTail_FoldCallRunsFnAndDropsTheValue(t *testing.T) {
	model := &foldingStream{steps: 12}
	calls := 0
	ag, _ := foldingAgentOn(t, model, nil, nil, WithTransientTail(func(context.Context) string {
		calls++
		return fmt.Sprintf("card-%03d", calls)
	}))
	_, err := ag.Chat(context.Background(), "s-fold-tail", "do the job")
	require.NoError(t, err)

	require.Positive(t, model.folds, "the turn folded")
	require.Equal(t, len(model.sent), calls, "fn runs once per call, fold calls included")
	for i, msgs := range model.sent {
		assert.Equal(t, !model.foldAt[i], hasText(msgs, fmt.Sprintf("card-%03d", i+1)), "call %d, fold=%v", i, model.foldAt[i])
	}
}

// State that changes while a fold call runs reaches the very next call: the
// value is sampled again after the fold, not held over from before it.
func TestTransientTail_ChangeDuringFoldReachesTheNextCall(t *testing.T) {
	model := &foldingStream{steps: 12}
	ag, _ := foldingAgentOn(t, model, nil, nil, WithTransientTail(func(context.Context) string {
		model.mu.Lock()
		defer model.mu.Unlock()
		if model.folds > 0 {
			return "STEER: stop after this step"
		}
		return ""
	}))
	_, err := ag.Chat(context.Background(), "s-fold-steer", "do the job")
	require.NoError(t, err)
	for i := range model.sent {
		if model.foldAt[i] {
			require.Less(t, i+1, len(model.sent))
			assert.True(t, hasText(model.sent[i+1], "STEER: stop after this step"))
			return
		}
	}
	t.Fatal("the turn never folded")
}

func hasText(msgs []llmtypes.Message, text string) bool {
	for _, m := range msgs {
		if strings.Contains(m.Content, text) {
			return true
		}
	}
	return false
}
