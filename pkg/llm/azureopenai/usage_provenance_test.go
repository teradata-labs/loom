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

package azureopenai

import (
	"context"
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

func azureClient(t *testing.T, contentType, body, model string) *Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", contentType)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	c, err := NewClient(Config{Endpoint: srv.URL, DeploymentID: "dep-738", APIKey: "k", ModelName: model})
	require.NoError(t, err)
	return c
}

func azureBody(usage string) string {
	b := `{"id":"1","model":"gpt-4o","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]`
	if usage != "" {
		b += `,"usage":` + usage
	}
	return b + "}"
}

func TestChatUsageProvenancePerCounter(t *testing.T) {
	tests := []struct {
		name         string
		usage        string
		want         llm.UsageProvenance
		wantUsage    llmtypes.Usage
		wantUnpriced bool
	}{
		{"all reported", `{"prompt_tokens":100,"completion_tokens":20,"total_tokens":120}`,
			llm.UsageProvenance{Input: rep, Output: rep, Total: rep},
			llmtypes.Usage{InputTokens: 100, OutputTokens: 20, TotalTokens: 120}, false},
		{"no usage", "", llm.UsageProvenance{Input: unrep, Output: unrep, Total: unrep}, llmtypes.Usage{}, true},
		{"input missing", `{"completion_tokens":20,"total_tokens":20}`,
			llm.UsageProvenance{Input: unrep, Output: rep, Total: rep}, llmtypes.Usage{OutputTokens: 20, TotalTokens: 20}, true},
		{"output missing", `{"prompt_tokens":100,"total_tokens":100}`,
			llm.UsageProvenance{Input: rep, Output: unrep, Total: rep}, llmtypes.Usage{InputTokens: 100, TotalTokens: 100}, true},
		{"total missing", `{"prompt_tokens":100,"completion_tokens":20}`,
			llm.UsageProvenance{Input: rep, Output: rep, Total: unrep}, llmtypes.Usage{InputTokens: 100, OutputTokens: 20}, false},
		{"zeros reported", `{"prompt_tokens":0,"completion_tokens":0,"total_tokens":0}`,
			llm.UsageProvenance{Input: rep, Output: rep, Total: rep}, llmtypes.Usage{}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := azureClient(t, "application/json", azureBody(tt.usage), "gpt-4o")
			resp, err := c.Chat(context.Background(), []llmtypes.Message{{Role: "user", Content: "hi"}}, nil)
			require.NoError(t, err)
			assert.Equal(t, tt.want, llm.UsageProvenanceFrom(resp.Metadata), "Azure parses no cache fields, so it declares none")
			want := tt.wantUsage
			want.CostUSD = c.calculateCost(want.InputTokens, want.OutputTokens)
			assert.Equal(t, want, resp.Usage, "types.Usage is unchanged")
			if tt.wantUnpriced {
				assert.Equal(t, true, resp.Metadata[llm.MetadataCostUnpriced])
			} else {
				assert.Nil(t, resp.Metadata[llm.MetadataCostUnpriced])
			}
		})
	}
}

func TestChatUnknownDeploymentIsSubstituteRate(t *testing.T) {
	c := azureClient(t, "application/json", azureBody(`{"prompt_tokens":100,"completion_tokens":20,"total_tokens":120}`), "no-such-model-738")
	resp, err := c.Chat(context.Background(), []llmtypes.Message{{Role: "user", Content: "hi"}}, nil)
	require.NoError(t, err)
	assert.Equal(t, true, resp.Metadata[llm.MetadataCostUnpriced])
	assert.Equal(t, true, resp.Metadata[llm.MetadataCostEstimated], "the gpt-4o rate is a substitute")
	assert.InDelta(t, (100*2.50+20*10.0)/1_000_000, resp.Usage.CostUSD, 1e-15)
}

func TestChatStreamWithoutUsageChunk(t *testing.T) {
	body := "data: {\"id\":\"1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"a\"}}]}\n\n" +
		"data: {\"id\":\"1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"b\"}}]}\n\n" +
		"data: {\"id\":\"1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"c\"},\"finish_reason\":\"stop\"}]}\n\n" +
		"data: [DONE]\n\n"
	c := azureClient(t, "text/event-stream", body, "gpt-4o")
	resp, err := c.ChatStream(context.Background(), []llmtypes.Message{{Role: "user", Content: "hi"}}, nil, func(string) {})
	require.NoError(t, err)
	assert.Equal(t, llm.UsageProvenance{Input: unrep, Output: est, Total: est}, llm.UsageProvenanceFrom(resp.Metadata))
	// types.Usage keeps the chunk-count estimate and the output-only cost it had.
	assert.Equal(t, 0, resp.Usage.InputTokens)
	assert.Equal(t, 3, resp.Usage.OutputTokens)
	assert.Equal(t, 3, resp.Usage.TotalTokens)
	assert.InDelta(t, c.calculateCost(0, 3), resp.Usage.CostUSD, 1e-15)
	assert.Greater(t, resp.Usage.CostUSD, 0.0, "the call does not become free")
	assert.Equal(t, true, resp.Metadata[llm.MetadataCostUnpriced], "a cost from an estimate is unpriced")
	assert.Nil(t, resp.Metadata[llm.MetadataCostEstimated])
}

func TestChatStreamReportedZeros(t *testing.T) {
	body := "data: {\"id\":\"1\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n" +
		"data: {\"id\":\"1\",\"choices\":[],\"usage\":{\"prompt_tokens\":0,\"completion_tokens\":0,\"total_tokens\":0}}\n\n" +
		"data: [DONE]\n\n"
	c := azureClient(t, "text/event-stream", body, "gpt-4o")
	resp, err := c.ChatStream(context.Background(), []llmtypes.Message{{Role: "user", Content: "hi"}}, nil, func(string) {})
	require.NoError(t, err)
	assert.Equal(t, llm.UsageProvenance{Input: rep, Output: rep, Total: rep}, llm.UsageProvenanceFrom(resp.Metadata))
	assert.Nil(t, resp.Metadata[llm.MetadataCostUnpriced])
}

func TestChatStreamWithUsageChunk(t *testing.T) {
	body := "data: {\"id\":\"1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"a\"},\"finish_reason\":\"stop\"}]}\n\n" +
		"data: {\"id\":\"1\",\"choices\":[],\"usage\":{\"prompt_tokens\":9,\"completion_tokens\":4,\"total_tokens\":13}}\n\n" +
		"data: [DONE]\n\n"
	c := azureClient(t, "text/event-stream", body, "gpt-4o")
	resp, err := c.ChatStream(context.Background(), []llmtypes.Message{{Role: "user", Content: "hi"}}, nil, func(string) {})
	require.NoError(t, err)
	assert.Equal(t, llm.UsageProvenance{Input: rep, Output: rep, Total: rep}, llm.UsageProvenanceFrom(resp.Metadata))
	assert.Equal(t, 13, resp.Usage.TotalTokens)
	assert.Nil(t, resp.Metadata[llm.MetadataCostUnpriced])
}
