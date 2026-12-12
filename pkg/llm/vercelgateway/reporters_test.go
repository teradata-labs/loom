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
package vercelgateway

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/teradata-labs/loom/pkg/llm"
	"github.com/teradata-labs/loom/pkg/types"
)

// wireThinkingForm names what a recorded request body carries to make the
// model think (types.ThinkingForm*): the thinking field of the Messages
// surface, or the reasoning object of the Chat surface.
func wireThinkingForm(body map[string]any) string {
	if thinking, ok := body["thinking"].(map[string]any); ok {
		if thinking["type"] == "adaptive" {
			return types.ThinkingFormAdaptive
		}
		return types.ThinkingFormBudget
	}
	if _, ok := body["reasoning"].(map[string]any); ok {
		return types.ThinkingFormReasoning
	}
	return types.ThinkingFormNone
}

// wireMaxTokens reads the output cap of a recorded request body, under the
// name its surface uses.
func wireMaxTokens(body map[string]any) float64 {
	if n, ok := body["max_tokens"].(float64); ok {
		return n
	}
	n, _ := body["max_completion_tokens"].(float64)
	return n
}

// What the gateway client reports (types.MaxTokensReporter and
// types.ThinkingSuppressionReporter) is what it sends. Each case sends one
// plain request and one marked with llm.ContextSuppressThinking to a fake
// gateway, and compares the reports with the two request bodies. The agent
// records the reports on the llm.thinking_suppressed span event and fits a
// step against the max_tokens figure, so a report that differs from the wire
// is a wrong trace or a wrong fit.
//
// A Claude-family id of a creator other than "anthropic" goes to the Chat
// surface, where its thinking travels in the reasoning object. The mark
// removes that object when the model does not take adaptive thinking.
func TestClient_ReportsWhatItSends(t *testing.T) {
	const sends = 64000
	tests := []struct {
		name          string
		model         string
		thinkingLevel string
		wantForm      string
		wantOff       bool
	}{
		{name: "Claude id, budget form", model: "anthropic/claude-sonnet-4.5", thinkingLevel: "medium", wantForm: types.ThinkingFormBudget, wantOff: true},
		{name: "Claude id, adaptive form", model: "anthropic/claude-opus-5", thinkingLevel: "medium", wantForm: types.ThinkingFormAdaptive, wantOff: false},
		{name: "Claude id, thinking off", model: "anthropic/claude-sonnet-4.5", thinkingLevel: "", wantForm: types.ThinkingFormNone, wantOff: false},
		{name: "non-Claude id the catalog does not know, with a thinking level", model: "openai/gpt-5-mini", thinkingLevel: "medium", wantForm: types.ThinkingFormNone, wantOff: false},
		{name: "Chat surface, Claude-family id that does not take adaptive thinking", model: "vertex/claude-sonnet-4.5", thinkingLevel: "medium", wantForm: types.ThinkingFormReasoning, wantOff: true},
		{name: "Chat surface, Claude-family id that takes adaptive thinking", model: "vertex/claude-opus-5", thinkingLevel: "medium", wantForm: types.ThinkingFormReasoning, wantOff: false},
		{name: "Chat surface, Claude-family id, thinking off", model: "vertex/claude-sonnet-4.5", thinkingLevel: "", wantForm: types.ThinkingFormNone, wantOff: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := &gateway{handler: okHandler}
			srv := g.start(t)
			c := newTestClient(t, srv.URL, tt.model, func(cfg *Config) {
				cfg.ThinkingLevel = tt.thinkingLevel
				cfg.MaxTokens = sends
			})

			_, err := c.Chat(context.Background(), hi, nil)
			require.NoError(t, err, "the plain request must reach the fake gateway")
			plain := g.last(t).Body
			_, err = c.Chat(llm.ContextSuppressThinking(context.Background()), hi, nil)
			require.NoError(t, err, "the marked request must reach the fake gateway")
			marked := g.last(t).Body

			assert.InDelta(t, wireMaxTokens(plain), float64(c.MaxTokens()), 0, "MaxTokens must be the output cap on the wire")
			assert.Equal(t, sends, c.MaxTokens(), "a configured max_tokens is sent as it is")

			assert.Equal(t, wireThinkingForm(plain), c.ThinkingForm(), "ThinkingForm must name what the plain request carries")
			assert.Equal(t, tt.wantForm, c.ThinkingForm(), "the thinking form of this model and level")

			wireOff := wireThinkingForm(plain) != types.ThinkingFormNone && wireThinkingForm(marked) == types.ThinkingFormNone
			assert.Equal(t, wireOff, c.ThinkingOffWhenSuppressed(), "ThinkingOffWhenSuppressed must say what the mark did to the request")
			assert.Equal(t, tt.wantOff, c.ThinkingOffWhenSuppressed(), "the suppression answer of this model and level")
			if !c.ThinkingOffWhenSuppressed() {
				assert.Equal(t, plain["thinking"], marked["thinking"], "a client that reports thinking_off=false must send the same thinking field with the mark")
				assert.Equal(t, plain["reasoning"], marked["reasoning"], "a client that reports thinking_off=false must send the same reasoning object with the mark")
			}
		})
	}
}
