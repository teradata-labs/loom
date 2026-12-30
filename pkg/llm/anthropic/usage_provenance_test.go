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

package anthropic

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

func serveBody(t *testing.T, contentType, body string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", contentType)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func messageBody(usage string) string {
	b := `{"id":"m1","type":"message","role":"assistant","model":"claude-sonnet-4-5-20250929","stop_reason":"end_turn","content":[{"type":"text","text":"hi"}]`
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
		wantUnpriced bool
	}{
		{"all reported", `{"input_tokens":10,"output_tokens":20,"cache_read_input_tokens":5,"cache_creation_input_tokens":3}`,
			llm.UsageProvenance{Input: rep, Output: rep, Total: rep, CacheRead: rep, CacheWrite: rep}, false},
		{"no usage", "", llm.UsageProvenance{Input: unrep, Output: unrep, Total: unrep, CacheRead: unrep, CacheWrite: unrep}, true},
		{"input missing: total is the client sum", `{"output_tokens":20,"cache_read_input_tokens":0,"cache_creation_input_tokens":0}`,
			llm.UsageProvenance{Input: unrep, Output: rep, Total: est, CacheRead: rep, CacheWrite: rep}, true},
		{"output missing: total is the client sum", `{"input_tokens":10,"cache_read_input_tokens":0,"cache_creation_input_tokens":0}`,
			llm.UsageProvenance{Input: rep, Output: unrep, Total: est, CacheRead: rep, CacheWrite: rep}, true},
		{"cache read missing", `{"input_tokens":10,"output_tokens":20,"cache_creation_input_tokens":0}`,
			llm.UsageProvenance{Input: rep, Output: rep, Total: rep, CacheRead: unrep, CacheWrite: rep}, false},
		{"cache write null", `{"input_tokens":10,"output_tokens":20,"cache_read_input_tokens":0,"cache_creation_input_tokens":null}`,
			llm.UsageProvenance{Input: rep, Output: rep, Total: rep, CacheRead: rep, CacheWrite: unrep}, false},
		{"all zero", `{"input_tokens":0,"output_tokens":0,"cache_read_input_tokens":0,"cache_creation_input_tokens":0}`,
			llm.UsageProvenance{Input: rep, Output: rep, Total: rep, CacheRead: rep, CacheWrite: rep}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := serveBody(t, "application/json", messageBody(tt.usage))
			c := NewClient(Config{APIKey: "k", Endpoint: srv.URL, Model: "claude-sonnet-4-5-20250929"})
			resp, err := c.Chat(context.Background(), []llmtypes.Message{{Role: "user", Content: "hi"}}, nil)
			require.NoError(t, err)
			assert.Equal(t, tt.want, llm.UsageProvenanceFrom(resp.Metadata))

			var u Usage
			if tt.usage != "" {
				require.NoError(t, json.Unmarshal([]byte(tt.usage), &u))
			}
			assert.Equal(t, llmtypes.Usage{
				InputTokens: u.InputTokens, OutputTokens: u.OutputTokens, TotalTokens: u.InputTokens + u.OutputTokens,
				CacheReadInputTokens: u.CacheReadInputTokens, CacheCreationInputTokens: u.CacheCreationInputTokens,
				CostUSD: c.calculateCost(u.InputTokens, u.OutputTokens, u.CacheReadInputTokens, u.CacheCreationInputTokens),
			}, resp.Usage, "types.Usage is unchanged")
			if tt.wantUnpriced {
				assert.Equal(t, true, resp.Metadata[llm.MetadataCostUnpriced])
			} else {
				assert.Nil(t, resp.Metadata[llm.MetadataCostUnpriced])
			}
			assert.Nil(t, resp.Metadata[llm.MetadataCostEstimated])
		})
	}
}

func TestChatUnknownModelIsSubstituteRate(t *testing.T) {
	srv := serveBody(t, "application/json", messageBody(`{"input_tokens":10,"output_tokens":20,"cache_read_input_tokens":0,"cache_creation_input_tokens":0}`))
	c := NewClient(Config{APIKey: "k", Endpoint: srv.URL, Model: "no-such-model-738"})
	resp, err := c.Chat(context.Background(), []llmtypes.Message{{Role: "user", Content: "hi"}}, nil)
	require.NoError(t, err)
	assert.Equal(t, true, resp.Metadata[llm.MetadataCostUnpriced])
	assert.Equal(t, true, resp.Metadata[llm.MetadataCostEstimated], "the Sonnet 4 rate is a substitute")
	assert.InDelta(t, (10*3.0+20*15.0)/1_000_000, resp.Usage.CostUSD, 1e-15, "the substitute cost stays")
}

func sse(events ...string) string {
	out := ""
	for _, e := range events {
		out += "event: x\ndata: " + e + "\n\n"
	}
	return out
}

func TestChatStreamUsageProvenance(t *testing.T) {
	text := []string{
		`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"a"}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"b"}}`,
		`{"type":"content_block_stop","index":0}`,
	}
	tests := []struct {
		name      string
		start     string
		delta     string
		want      llm.UsageProvenance
		wantUsage llmtypes.Usage
	}{
		{"usage in start and delta",
			`{"type":"message_start","message":{"id":"m","model":"x","usage":{"input_tokens":10,"output_tokens":1,"cache_read_input_tokens":4,"cache_creation_input_tokens":0}}}`,
			`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":7}}`,
			llm.UsageProvenance{Input: rep, Output: rep, Total: rep, CacheRead: rep, CacheWrite: rep},
			llmtypes.Usage{InputTokens: 10, OutputTokens: 7, TotalTokens: 17, CacheReadInputTokens: 4}},
		{"no usage anywhere: chunk count estimated",
			`{"type":"message_start","message":{"id":"m","model":"x"}}`,
			`{"type":"message_delta","delta":{"stop_reason":"end_turn"}}`,
			llm.UsageProvenance{Input: unrep, Output: est, Total: est, CacheRead: unrep, CacheWrite: unrep},
			llmtypes.Usage{OutputTokens: 2, TotalTokens: 2}},
		{"cut off after message_start: its output_tokens is not taken",
			`{"type":"message_start","message":{"id":"m","model":"x","usage":{"input_tokens":10,"output_tokens":1,"cache_read_input_tokens":0,"cache_creation_input_tokens":0}}}`,
			`{"type":"message_delta","delta":{"stop_reason":"end_turn"}}`,
			llm.UsageProvenance{Input: rep, Output: est, Total: est, CacheRead: rep, CacheWrite: rep},
			llmtypes.Usage{InputTokens: 10, OutputTokens: 2, TotalTokens: 12}},
		{"gateway: cache counts only in provider metadata",
			`{"type":"message_start","message":{"id":"m","model":"x","usage":{"input_tokens":0,"output_tokens":0}}}`,
			`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"input_tokens":10,"output_tokens":7},"provider_metadata":{"anthropic":{"usage":{"cache_read_input_tokens":4,"cache_creation_input_tokens":2}}}}`,
			llm.UsageProvenance{Input: rep, Output: rep, Total: rep, CacheRead: rep, CacheWrite: rep},
			llmtypes.Usage{InputTokens: 10, OutputTokens: 7, TotalTokens: 17, CacheReadInputTokens: 4, CacheCreationInputTokens: 2}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			events := append([]string{tt.start}, text...)
			events = append(events, tt.delta, `{"type":"message_stop"}`)
			srv := serveBody(t, "text/event-stream", sse(events...))
			c := NewClient(Config{APIKey: "k", Endpoint: srv.URL, Model: "claude-sonnet-4-5-20250929"})
			resp, err := c.ChatStream(context.Background(), []llmtypes.Message{{Role: "user", Content: "hi"}}, nil, func(string) {})
			require.NoError(t, err)
			assert.Equal(t, tt.want, llm.UsageProvenanceFrom(resp.Metadata))
			got := resp.Usage
			got.CostUSD = 0
			assert.Equal(t, tt.wantUsage, got, "types.Usage keeps the values it had")
			assert.InDelta(t, c.calculateCost(tt.wantUsage.InputTokens, tt.wantUsage.OutputTokens,
				tt.wantUsage.CacheReadInputTokens, tt.wantUsage.CacheCreationInputTokens), resp.Usage.CostUSD, 1e-15)
			if tt.want.Output == est {
				assert.Equal(t, true, resp.Metadata[llm.MetadataCostUnpriced])
				assert.Nil(t, resp.Metadata[llm.MetadataCostEstimated])
			} else {
				assert.Nil(t, resp.Metadata[llm.MetadataCostUnpriced])
			}
		})
	}
}
