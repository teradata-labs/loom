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

package gemini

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
)

func geminiClient(t *testing.T, contentType, body, model string) *Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", contentType)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	c := NewClient(Config{APIKey: "k", Model: model})
	c.httpClient.Transport = &mockTransport{baseURL: srv.URL, original: http.DefaultTransport}
	return c
}

func geminiBody(usage string) string {
	b := `{"candidates":[{"content":{"role":"model","parts":[{"text":"hi"}]},"finishReason":"STOP","index":0}]`
	if usage != "" {
		b += `,"usageMetadata":` + usage
	}
	return b + "}"
}

func TestChatUsageProvenancePerCounter(t *testing.T) {
	tests := []struct {
		name         string
		usage        string
		want         llm.UsageProvenance
		wantUnpriced bool
	}{
		{"all reported", `{"promptTokenCount":100,"candidatesTokenCount":20,"totalTokenCount":120,"cachedContentTokenCount":40}`,
			llm.UsageProvenance{Input: rep, Output: rep, Total: rep, CacheRead: rep}, false},
		{"no usage", "", llm.UsageProvenance{Input: unrep, Output: unrep, Total: unrep, CacheRead: unrep}, true},
		{"cache count omitted: cost does not depend on it", `{"promptTokenCount":100,"candidatesTokenCount":20,"totalTokenCount":120}`,
			llm.UsageProvenance{Input: rep, Output: rep, Total: rep, CacheRead: unrep}, false},
		{"output missing", `{"promptTokenCount":100,"totalTokenCount":100}`,
			llm.UsageProvenance{Input: rep, Output: unrep, Total: rep, CacheRead: unrep}, true},
		{"input missing", `{"candidatesTokenCount":20,"totalTokenCount":20}`,
			llm.UsageProvenance{Input: unrep, Output: rep, Total: rep, CacheRead: unrep}, true},
		{"total missing", `{"promptTokenCount":100,"candidatesTokenCount":20}`,
			llm.UsageProvenance{Input: rep, Output: rep, Total: unrep, CacheRead: unrep}, false},
		{"zeros reported", `{"promptTokenCount":0,"candidatesTokenCount":0,"totalTokenCount":0,"cachedContentTokenCount":0}`,
			llm.UsageProvenance{Input: rep, Output: rep, Total: rep, CacheRead: rep}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := geminiClient(t, "application/json", geminiBody(tt.usage), "gemini-2.5-flash")
			resp, err := c.Chat(context.Background(), []llmtypes.Message{{Role: "user", Content: "hi"}}, nil)
			require.NoError(t, err)
			assert.Equal(t, tt.want, llm.UsageProvenanceFrom(resp.Metadata))
			var u UsageMetadata
			if tt.usage != "" {
				require.NoError(t, json.Unmarshal([]byte(tt.usage), &u))
			}
			assert.Equal(t, llmtypes.Usage{
				InputTokens: u.UncachedPromptTokens(), OutputTokens: u.CandidatesTokenCount, TotalTokens: u.UncachedTotalTokens(),
				RateLimitTokens: u.MeteredTokens(), CostUSD: c.calculateCost(u.PromptTokenCount, u.CandidatesTokenCount),
				CacheReadInputTokens: u.CachedContentTokenCount,
			}, resp.Usage, "types.Usage is unchanged")
			if tt.wantUnpriced {
				assert.Equal(t, true, resp.Metadata[llm.MetadataCostUnpriced])
			} else {
				assert.Nil(t, resp.Metadata[llm.MetadataCostUnpriced])
			}
		})
	}
}

func TestChatUnknownModelIsSubstituteRate(t *testing.T) {
	c := geminiClient(t, "application/json", geminiBody(`{"promptTokenCount":100,"candidatesTokenCount":20,"totalTokenCount":120}`), "no-such-model-738")
	resp, err := c.Chat(context.Background(), []llmtypes.Message{{Role: "user", Content: "hi"}}, nil)
	require.NoError(t, err)
	assert.Equal(t, true, resp.Metadata[llm.MetadataCostUnpriced])
	assert.Equal(t, true, resp.Metadata[llm.MetadataCostEstimated], "the 2.5 Flash rate is a substitute")
}

func TestChatStreamUsageProvenance(t *testing.T) {
	chunk := func(text, usage string) string {
		b := `{"candidates":[{"content":{"role":"model","parts":[{"text":"` + text + `"}]},"index":0}]`
		if usage != "" {
			b += `,"usageMetadata":` + usage
		}
		return "data: " + b + "}\n\n"
	}
	t.Run("no usage: chunk count estimated", func(t *testing.T) {
		c := geminiClient(t, "text/event-stream", chunk("a", "")+chunk("b", ""), "gemini-2.5-flash")
		resp, err := c.ChatStream(context.Background(), []llmtypes.Message{{Role: "user", Content: "hi"}}, nil, func(string) {})
		require.NoError(t, err)
		assert.Equal(t, llm.UsageProvenance{Input: unrep, Output: est, Total: est, CacheRead: unrep}, llm.UsageProvenanceFrom(resp.Metadata))
		assert.Equal(t, 2, resp.Usage.OutputTokens, "the chunk count stays in types.Usage")
		assert.InDelta(t, c.calculateCost(0, 2), resp.Usage.CostUSD, 1e-15)
		assert.Equal(t, true, resp.Metadata[llm.MetadataCostUnpriced])
	})
	t.Run("reported zeros", func(t *testing.T) {
		c := geminiClient(t, "text/event-stream",
			"data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[]},\"finishReason\":\"STOP\",\"index\":0}],"+
				"\"usageMetadata\":{\"promptTokenCount\":0,\"candidatesTokenCount\":0,\"totalTokenCount\":0,\"cachedContentTokenCount\":0}}\n\n",
			"gemini-2.5-flash")
		resp, err := c.ChatStream(context.Background(), []llmtypes.Message{{Role: "user", Content: "hi"}}, nil, func(string) {})
		require.NoError(t, err)
		assert.Equal(t, llm.UsageProvenance{Input: rep, Output: rep, Total: rep, CacheRead: rep}, llm.UsageProvenanceFrom(resp.Metadata))
		assert.Equal(t, 0, resp.Usage.TotalTokens)
		assert.Nil(t, resp.Metadata[llm.MetadataCostUnpriced])
	})
	t.Run("usage on the last chunk", func(t *testing.T) {
		c := geminiClient(t, "text/event-stream",
			chunk("a", "")+chunk("b", `{"promptTokenCount":9,"candidatesTokenCount":4,"totalTokenCount":13}`), "gemini-2.5-flash")
		resp, err := c.ChatStream(context.Background(), []llmtypes.Message{{Role: "user", Content: "hi"}}, nil, func(string) {})
		require.NoError(t, err)
		assert.Equal(t, llm.UsageProvenance{Input: rep, Output: rep, Total: rep, CacheRead: unrep}, llm.UsageProvenanceFrom(resp.Metadata))
		assert.Equal(t, 13, resp.Usage.TotalTokens)
		assert.Nil(t, resp.Metadata[llm.MetadataCostUnpriced])
	})
}
