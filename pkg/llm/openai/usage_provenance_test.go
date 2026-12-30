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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/teradata-labs/loom/pkg/llm"
	llmtypes "github.com/teradata-labs/loom/pkg/llm/types"
)

const (
	rep   = llm.UsageReported
	unrep = llm.UsageUnreported
	est   = llm.UsageEstimated
	undec = llm.UsageUndeclared
)

func serve(t *testing.T, contentType, body string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", contentType)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func unaryBody(usage string) string {
	b := `{"id":"c1","object":"chat.completion","model":"gpt-4o","choices":[{"index":0,"message":{"role":"assistant","content":"hi"},"finish_reason":"stop"}]`
	if usage != "" {
		b += `,"usage":` + usage
	}
	return b + "}"
}

// expectedUsage is the types.Usage the client produced before usage
// provenance, from the same usage object: provenance must not change it.
func expectedUsage(c *Client, usage string) llmtypes.Usage {
	var u ChatCompletionUsage
	if usage != "" {
		_ = json.Unmarshal([]byte(usage), &u)
	}
	return llmtypes.Usage{
		InputTokens:              u.UncachedPromptTokens(),
		OutputTokens:             u.CompletionTokens,
		TotalTokens:              u.UncachedTotalTokens(),
		CacheReadInputTokens:     u.CacheRead(),
		CacheCreationInputTokens: u.CacheCreationInputTokens,
		RateLimitTokens:          u.MeteredTokens(),
		CostUSD:                  c.calculateCost(u.PromptTokens, u.CompletionTokens, u.CacheRead(), u.CacheCreationInputTokens),
	}
}

func TestChatUsageProvenancePerCounter(t *testing.T) {
	tests := []struct {
		name         string
		usage        string
		want         llm.UsageProvenance
		wantUnpriced bool
	}{
		{"all reported", `{"prompt_tokens":100,"completion_tokens":20,"total_tokens":120,"prompt_tokens_details":{"cached_tokens":40}}`,
			llm.UsageProvenance{Input: rep, Output: rep, Total: rep, CacheRead: rep}, false},
		{"no usage", "", llm.UsageProvenance{Input: unrep, Output: unrep, Total: unrep, CacheRead: unrep}, true},
		{"usage null", "null", llm.UsageProvenance{Input: unrep, Output: unrep, Total: unrep, CacheRead: unrep}, true},
		{"input missing", `{"completion_tokens":20,"total_tokens":120,"prompt_tokens_details":{"cached_tokens":0}}`,
			llm.UsageProvenance{Input: unrep, Output: rep, Total: rep, CacheRead: rep}, true},
		{"output missing", `{"prompt_tokens":100,"total_tokens":120,"prompt_tokens_details":{"cached_tokens":0}}`,
			llm.UsageProvenance{Input: rep, Output: unrep, Total: rep, CacheRead: rep}, true},
		{"total missing", `{"prompt_tokens":100,"completion_tokens":20,"prompt_tokens_details":{"cached_tokens":0}}`,
			llm.UsageProvenance{Input: rep, Output: rep, Total: unrep, CacheRead: rep}, false},
		{"cache read missing", `{"prompt_tokens":100,"completion_tokens":20,"total_tokens":120}`,
			llm.UsageProvenance{Input: rep, Output: rep, Total: rep, CacheRead: unrep}, false},
		{"cache read null", `{"prompt_tokens":100,"completion_tokens":20,"total_tokens":120,"prompt_tokens_details":{"cached_tokens":null}}`,
			llm.UsageProvenance{Input: rep, Output: rep, Total: rep, CacheRead: unrep}, false},
		{"input zero", `{"prompt_tokens":0,"completion_tokens":20,"total_tokens":20,"prompt_tokens_details":{"cached_tokens":0}}`,
			llm.UsageProvenance{Input: rep, Output: rep, Total: rep, CacheRead: rep}, false},
		{"output zero", `{"prompt_tokens":100,"completion_tokens":0,"total_tokens":100,"prompt_tokens_details":{"cached_tokens":0}}`,
			llm.UsageProvenance{Input: rep, Output: rep, Total: rep, CacheRead: rep}, false},
		{"total zero", `{"prompt_tokens":0,"completion_tokens":0,"total_tokens":0,"prompt_tokens_details":{"cached_tokens":0}}`,
			llm.UsageProvenance{Input: rep, Output: rep, Total: rep, CacheRead: rep}, false},
		{"cache read via litellm field", `{"prompt_tokens":100,"completion_tokens":20,"total_tokens":120,"cache_read_input_tokens":30,"cache_creation_input_tokens":10}`,
			llm.UsageProvenance{Input: rep, Output: rep, Total: rep, CacheRead: rep, CacheWrite: rep}, false},
		{"cache write zero", `{"prompt_tokens":100,"completion_tokens":20,"total_tokens":120,"cache_read_input_tokens":0,"cache_creation_input_tokens":0}`,
			llm.UsageProvenance{Input: rep, Output: rep, Total: rep, CacheRead: rep, CacheWrite: rep}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := serve(t, "application/json", unaryBody(tt.usage))
			c := NewClient(Config{APIKey: "k", Model: "gpt-4o", Endpoint: srv.URL})
			resp, err := c.Chat(context.Background(), []llmtypes.Message{{Role: "user", Content: "hi"}}, nil)
			require.NoError(t, err)
			assert.Equal(t, tt.want, llm.UsageProvenanceFrom(resp.Metadata))
			assert.Equal(t, expectedUsage(c, tt.usage), resp.Usage, "types.Usage is unchanged")
			if tt.wantUnpriced {
				assert.Equal(t, true, resp.Metadata[llm.MetadataCostUnpriced], "a cost computed from an unreported counter is unpriced")
			} else {
				assert.Nil(t, resp.Metadata[llm.MetadataCostUnpriced])
			}
			assert.Nil(t, resp.Metadata[llm.MetadataCostEstimated])
		})
	}
}

func TestChatCostProvenanceByRate(t *testing.T) {
	full := `{"prompt_tokens":100,"completion_tokens":20,"total_tokens":120,"prompt_tokens_details":{"cached_tokens":0}}`
	t.Run("uncatalogued model priced at the gpt-4o guess is a substitute rate", func(t *testing.T) {
		srv := serve(t, "application/json", unaryBody(full))
		c := NewClient(Config{APIKey: "k", Model: "no-such-model-738", Endpoint: srv.URL})
		resp, err := c.Chat(context.Background(), []llmtypes.Message{{Role: "user", Content: "hi"}}, nil)
		require.NoError(t, err)
		assert.Equal(t, true, resp.Metadata[llm.MetadataCostUnpriced])
		assert.Equal(t, true, resp.Metadata[llm.MetadataCostEstimated])
		assert.Greater(t, resp.Usage.CostUSD, 0.0, "the substitute cost stays in types.Usage")
	})
	t.Run("ReportUnpriced with a median estimate is a substitute rate", func(t *testing.T) {
		srv := serve(t, "application/json", unaryBody(full))
		c := NewClient(Config{APIKey: "k", Model: "no-such-vendor-738/model", Endpoint: srv.URL, ReportUnpriced: true})
		resp, err := c.Chat(context.Background(), []llmtypes.Message{{Role: "user", Content: "hi"}}, nil)
		require.NoError(t, err)
		assert.Equal(t, true, resp.Metadata[llm.MetadataCostUnpriced])
		assert.Equal(t, true, resp.Metadata[llm.MetadataCostEstimated])
		assert.True(t, resp.Usage.CostEstimated)
	})
	t.Run("ReportUnpriced with no priced catalog model has no rate", func(t *testing.T) {
		srv := serve(t, "application/json", unaryBody(full))
		c := NewClient(Config{APIKey: "k", Model: "no-such-vendor-738/model", Endpoint: srv.URL, ReportUnpriced: true,
			CatalogProvider: "no-such-catalog-738"})
		resp, err := c.Chat(context.Background(), []llmtypes.Message{{Role: "user", Content: "hi"}}, nil)
		require.NoError(t, err)
		assert.Equal(t, true, resp.Metadata[llm.MetadataCostUnpriced])
		assert.Nil(t, resp.Metadata[llm.MetadataCostEstimated])
		assert.Equal(t, 0.0, resp.Usage.CostUSD)
	})
	t.Run("a gateway-reported cost is not flagged", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("x-litellm-response-cost", "0.25")
			_, _ = io.WriteString(w, unaryBody(""))
		}))
		t.Cleanup(srv.Close)
		c := NewClient(Config{APIKey: "k", Model: "gpt-4o", Endpoint: srv.URL})
		resp, err := c.Chat(context.Background(), []llmtypes.Message{{Role: "user", Content: "hi"}}, nil)
		require.NoError(t, err)
		assert.Nil(t, resp.Metadata[llm.MetadataCostUnpriced])
		assert.InDelta(t, 0.25, resp.Usage.CostUSD, 1e-12)
	})
}

func streamBody(usageChunk string) string {
	b := "data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"a\"}}]}\n\n" +
		"data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"b\"}}]}\n\n" +
		"data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"c\"},\"finish_reason\":\"stop\"}]}\n\n"
	if usageChunk != "" {
		b += "data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"choices\":[],\"usage\":" + usageChunk + "}\n\n"
	}
	return b + "data: [DONE]\n\n"
}

func TestChatStreamUsageProvenance(t *testing.T) {
	tests := []struct {
		name         string
		usage        string
		want         llm.UsageProvenance
		wantUsage    llmtypes.Usage // tokens only; cost checked separately
		wantUnpriced bool
	}{
		{"usage chunk", `{"prompt_tokens":100,"completion_tokens":20,"total_tokens":120,"prompt_tokens_details":{"cached_tokens":40}}`,
			llm.UsageProvenance{Input: rep, Output: rep, Total: rep, CacheRead: rep},
			llmtypes.Usage{InputTokens: 60, OutputTokens: 20, TotalTokens: 80, CacheReadInputTokens: 40, RateLimitTokens: 120}, false},
		{"no usage chunk: chunk count estimated", "",
			llm.UsageProvenance{Input: unrep, Output: est, Total: est, CacheRead: unrep},
			llmtypes.Usage{OutputTokens: 3, TotalTokens: 3}, true},
		{"input missing in the usage chunk", `{"completion_tokens":20,"total_tokens":120,"prompt_tokens_details":{"cached_tokens":0}}`,
			llm.UsageProvenance{Input: unrep, Output: rep, Total: rep, CacheRead: rep},
			llmtypes.Usage{OutputTokens: 20, TotalTokens: 120, RateLimitTokens: 120}, true},
		{"output missing in the usage chunk", `{"prompt_tokens":100,"total_tokens":120,"prompt_tokens_details":{"cached_tokens":0}}`,
			llm.UsageProvenance{Input: rep, Output: unrep, Total: rep, CacheRead: rep},
			llmtypes.Usage{InputTokens: 100, TotalTokens: 120, RateLimitTokens: 120}, true},
		{"cache read missing in the usage chunk", `{"prompt_tokens":100,"completion_tokens":20,"total_tokens":120}`,
			llm.UsageProvenance{Input: rep, Output: rep, Total: rep, CacheRead: unrep},
			llmtypes.Usage{InputTokens: 100, OutputTokens: 20, TotalTokens: 120, RateLimitTokens: 120}, false},
		// The fallback writes the chunk count over the reported output in
		// types.Usage; the output stays reported (with 20, checked below). The
		// total is the sum of the reported input and output, so it is reported.
		{"usage chunk without total: fallback, total is the reported sum", `{"prompt_tokens":100,"completion_tokens":20,"prompt_tokens_details":{"cached_tokens":0}}`,
			llm.UsageProvenance{Input: rep, Output: rep, Total: rep, CacheRead: rep},
			llmtypes.Usage{InputTokens: 100, OutputTokens: 3, TotalTokens: 3, RateLimitTokens: 120}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := serve(t, "text/event-stream", streamBody(tt.usage))
			c := NewClient(Config{APIKey: "k", Model: "gpt-4o", Endpoint: srv.URL})
			resp, err := c.ChatStream(context.Background(), []llmtypes.Message{{Role: "user", Content: "hi"}}, nil, func(string) {})
			require.NoError(t, err)
			assert.Equal(t, tt.want, llm.UsageProvenanceFrom(resp.Metadata))
			got := resp.Usage
			got.CostUSD = 0
			assert.Equal(t, tt.wantUsage, got, "types.Usage keeps the values it had, chunk-count estimate included")
			var raw ChatCompletionUsage
			if tt.usage != "" {
				require.NoError(t, json.Unmarshal([]byte(tt.usage), &raw))
			}
			assert.InDelta(t, c.calculateCost(raw.PromptTokens, resp.Usage.OutputTokens, raw.CacheRead(), 0), resp.Usage.CostUSD, 1e-15,
				"the cost is computed as before, from the same figures")
			if v, ok := llm.ReportedUsageValue(resp.Usage, resp.Metadata, llm.UsageOutput); ok {
				assert.Equal(t, raw.CompletionTokens, v, "the reported output is what the usage chunk sent")
			}
			if tt.wantUnpriced {
				assert.Equal(t, true, resp.Metadata[llm.MetadataCostUnpriced])
				assert.Nil(t, resp.Metadata[llm.MetadataCostEstimated], "a cost from an estimate is unpriced, not estimated")
			} else {
				assert.Nil(t, resp.Metadata[llm.MetadataCostUnpriced])
			}
		})
	}
}

// A usage chunk that reports zeros, with no streamed text: the chunk-count
// fallback puts no count in, so the zeros stay reported.
func TestChatStreamReportedZeros(t *testing.T) {
	body := "data: {\"id\":\"c1\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n" +
		"data: {\"id\":\"c1\",\"choices\":[],\"usage\":{\"prompt_tokens\":0,\"completion_tokens\":0,\"total_tokens\":0,\"prompt_tokens_details\":{\"cached_tokens\":0}}}\n\n" +
		"data: [DONE]\n\n"
	srv := serve(t, "text/event-stream", body)
	c := NewClient(Config{APIKey: "k", Model: "gpt-4o", Endpoint: srv.URL})
	resp, err := c.ChatStream(context.Background(), []llmtypes.Message{{Role: "user", Content: "hi"}}, nil, func(string) {})
	require.NoError(t, err)
	assert.Equal(t, llm.UsageProvenance{Input: rep, Output: rep, Total: rep, CacheRead: rep}, llm.UsageProvenanceFrom(resp.Metadata))
	assert.Nil(t, resp.Metadata[llm.MetadataCostUnpriced])
}

func TestConvertResponseBuiltInCodeDeclaresNothing(t *testing.T) {
	resp := &ChatCompletionResponse{Usage: ChatCompletionUsage{PromptTokens: 1, CompletionTokens: 1, TotalTokens: 2}}
	assert.Equal(t, llm.UsageProvenance{}, resp.UsageProvenance())
	assert.Equal(t, undec, resp.UsageProvenance().Input)
}
