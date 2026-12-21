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
package openai

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/teradata-labs/loom/pkg/llm"
	llmtypes "github.com/teradata-labs/loom/pkg/llm/types"
)

// wireForm names what a recorded request body carries to make the model
// think (llmtypes.ThinkingForm*): the thinking field, or the reasoning
// object.
func wireForm(body map[string]any) string {
	if thinking, ok := body["thinking"].(map[string]any); ok {
		if thinking["type"] == "adaptive" {
			return llmtypes.ThinkingFormAdaptive
		}
		return llmtypes.ThinkingFormBudget
	}
	if _, ok := body["reasoning"].(map[string]any); ok {
		return llmtypes.ThinkingFormReasoning
	}
	return llmtypes.ThinkingFormNone
}

// What the client reports (types.ThinkingSuppressionReporter) is what it
// sends, on every path that can carry a thinking level and on both request
// builders (Chat and ChatStream). Each row sends one plain request and one
// marked with llm.ContextSuppressThinking to a scripted server, and compares
// ThinkingForm and ThinkingOffWhenSuppressed with the two request bodies.
// The want columns are written by hand, so a report that follows a builder
// into a wrong answer fails too.
//
// The paths:
//   - direct OpenAI (a non-Claude model, no reasoning object): the client
//     sends no thinking field, no reasoning object and no reasoning_effort,
//     with a thinking level or without one. The mark removes nothing.
//   - the litellm path (a Claude-family model, no reasoning object): the
//     thinking field. The mark removes the enabled+budget form only.
//   - the Vercel AI Gateway Chat surface (the reasoning object): the mark
//     removes the object for a Claude-family model that does not take
//     adaptive thinking, and for no other model.
//
// The client has no Responses surface.
func TestTheThinkingReportIsWhatTheRequestCarries(t *testing.T) {
	withReasoningCatalog(t)
	tests := []struct {
		name      string
		model     string
		level     string
		maxTokens int
		object    bool // Config.ReasoningObject: the gateway Chat surface
		wantForm  string
		wantOff   bool
	}{
		{name: "direct OpenAI, a thinking level", model: "gpt-4o", level: "medium", maxTokens: 64000,
			wantForm: llmtypes.ThinkingFormNone},
		{name: "direct OpenAI, a reasoning model and a thinking level", model: "o3", level: "high", maxTokens: 64000,
			wantForm: llmtypes.ThinkingFormNone},
		{name: "direct OpenAI, no thinking level", model: "gpt-4o", maxTokens: 64000,
			wantForm: llmtypes.ThinkingFormNone},
		{name: "litellm path, Claude budget form", model: "claude-sonnet-4-5", level: "medium", maxTokens: 64000,
			wantForm: llmtypes.ThinkingFormBudget, wantOff: true},
		{name: "litellm path, Claude adaptive form", model: "claude-opus-5", level: "medium", maxTokens: 64000,
			wantForm: llmtypes.ThinkingFormAdaptive},
		{name: "litellm path, Claude budget form, max_tokens leaves no budget", model: "claude-sonnet-4-5", level: "medium", maxTokens: 1500,
			wantForm: llmtypes.ThinkingFormNone},
		{name: "litellm path, Claude, no thinking level", model: "claude-sonnet-4-5", maxTokens: 64000,
			wantForm: llmtypes.ThinkingFormNone},
		{name: "gateway Chat surface, Claude-family id that does not take adaptive thinking", model: "vertex/claude-sonnet-4.5", level: "medium", maxTokens: 64000, object: true,
			wantForm: llmtypes.ThinkingFormReasoning, wantOff: true},
		{name: "gateway Chat surface, Claude-family id that takes adaptive thinking", model: "vertex/claude-opus-5", level: "medium", maxTokens: 64000, object: true,
			wantForm: llmtypes.ThinkingFormReasoning},
		{name: "gateway Chat surface, a reasoning model that is not Claude", model: "openai/gpt-5", level: "high", maxTokens: 64000, object: true,
			wantForm: llmtypes.ThinkingFormReasoning},
		{name: "gateway Chat surface, a model that does not reason", model: "meta/llama-plain", level: "high", maxTokens: 64000, object: true,
			wantForm: llmtypes.ThinkingFormNone},
		{name: "gateway Chat surface, Claude-family id, no thinking level", model: "vertex/claude-sonnet-4.5", maxTokens: 64000, object: true,
			wantForm: llmtypes.ThinkingFormNone},
		{name: "gateway Chat surface, Claude-family id, level none", model: "vertex/claude-sonnet-4.5", level: "none", maxTokens: 64000, object: true,
			wantForm: llmtypes.ThinkingFormNone},
	}
	builders := []struct {
		name string
		send func(ctx context.Context, c *Client) error
	}{
		{name: "Chat", send: func(ctx context.Context, c *Client) error {
			_, err := c.Chat(ctx, []llmtypes.Message{{Role: "user", Content: "hi"}}, nil)
			return err
		}},
		{name: "ChatStream", send: func(ctx context.Context, c *Client) error {
			_, err := c.ChatStream(ctx, []llmtypes.Message{{Role: "user", Content: "hi"}}, nil, nil)
			return err
		}},
	}
	for _, tt := range tests {
		for _, b := range builders {
			t.Run(tt.name+"/"+b.name, func(t *testing.T) {
				var mu sync.Mutex
				var bodies []map[string]any
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					raw, _ := io.ReadAll(r.Body)
					var body map[string]any
					_ = json.Unmarshal(raw, &body)
					mu.Lock()
					bodies = append(bodies, body)
					mu.Unlock()
					if strings.Contains(string(raw), `"stream":true`) {
						w.Header().Set("Content-Type", "text/event-stream")
						_, _ = io.WriteString(w, `data: {"choices":[{"delta":{"content":"ok"},"finish_reason":"stop","index":0}],"usage":{"prompt_tokens":10,"completion_tokens":2,"total_tokens":12}}`+"\n\ndata: [DONE]\n\n")
						return
					}
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, plainResponse)
				}))
				t.Cleanup(srv.Close)

				c := NewClient(Config{APIKey: "k", Model: tt.model, Endpoint: srv.URL, MaxTokens: tt.maxTokens,
					ThinkingLevel: tt.level, ReasoningObject: tt.object, CatalogProvider: reasoningNS})
				require.NoError(t, b.send(context.Background(), c), "the plain request must reach the server")
				require.NoError(t, b.send(llm.ContextSuppressThinking(context.Background()), c), "the marked request must reach the server")
				mu.Lock()
				defer mu.Unlock()
				require.Len(t, bodies, 2, "the server must record the plain and the marked request")
				plain, marked := bodies[0], bodies[1]

				assert.Equal(t, wireForm(plain), c.ThinkingForm(), "ThinkingForm must name what the plain request carries")
				assert.Equal(t, tt.wantForm, wireForm(plain), "what the plain request carries for this path")

				removed := wireForm(plain) != llmtypes.ThinkingFormNone && wireForm(marked) == llmtypes.ThinkingFormNone
				assert.Equal(t, removed, c.ThinkingOffWhenSuppressed(), "ThinkingOffWhenSuppressed must say what the mark did to the request")
				assert.Equal(t, tt.wantOff, removed, "what the mark does to the request on this path")
				if !removed {
					assert.Equal(t, plain["thinking"], marked["thinking"], "the mark must not change a thinking field it does not remove")
					assert.Equal(t, plain["reasoning"], marked["reasoning"], "the mark must not change a reasoning object it does not remove")
				}
				for _, body := range bodies {
					assert.NotContains(t, body, "reasoning_effort", "the client sends no reasoning_effort")
					_, hasThinking := body["thinking"]
					_, hasReasoning := body["reasoning"]
					assert.False(t, hasThinking && hasReasoning, "a request carries a thinking field or a reasoning object, never both")
				}
			})
		}
	}
}
