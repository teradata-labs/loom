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

package bedrock

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/option"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime"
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

// pricedModel is a catalogued Bedrock Claude model; unpricedModel is not.
const (
	pricedModel   = DefaultBedrockModelID
	unpricedModel = "us.vendor.no-such-model-738-v1:0"
)

func stubServer(t *testing.T, contentType, body string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", contentType)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// runtimeClient returns a Bedrock runtime client that sends every request to
// srv. The SDK honors the bearer-token environment variable and then requires
// HTTPS, so it is cleared here to keep the test's HTTP stub on a plain port.
func runtimeClient(t *testing.T, srv *httptest.Server) *bedrockruntime.Client {
	t.Helper()
	t.Setenv("AWS_BEARER_TOKEN_BEDROCK", "")
	return bedrockruntime.New(bedrockruntime.Options{
		Region:       "us-east-1",
		BaseEndpoint: aws.String(srv.URL),
		Credentials:  credentials.NewStaticCredentialsProvider("AKID", "SECRET", ""),
	})
}

func invokeBody(usage string) string {
	b := `{"id":"m1","type":"message","role":"assistant","model":"x","stop_reason":"end_turn","content":[{"type":"text","text":"hi"}]`
	if usage != "" {
		b += `,"usage":` + usage
	}
	return b + "}"
}

func TestInvokeModelUsageProvenance(t *testing.T) {
	tests := []struct {
		name         string
		model        string
		usage        string
		want         llm.UsageProvenance
		wantUnpriced bool
	}{
		{"all reported", pricedModel, `{"input_tokens":10,"output_tokens":20,"cache_read_input_tokens":0,"cache_creation_input_tokens":0}`,
			llm.UsageProvenance{Input: rep, Output: rep, Total: rep, CacheRead: rep, CacheWrite: rep}, false},
		{"no usage", pricedModel, "",
			llm.UsageProvenance{Input: unrep, Output: unrep, Total: unrep, CacheRead: unrep, CacheWrite: unrep}, true},
		{"cache reported", pricedModel, `{"input_tokens":10,"output_tokens":20,"cache_read_input_tokens":500,"cache_creation_input_tokens":30}`,
			llm.UsageProvenance{Input: rep, Output: rep, Total: rep, CacheRead: rep, CacheWrite: rep}, false},
		{"input missing", pricedModel, `{"output_tokens":20,"cache_read_input_tokens":0,"cache_creation_input_tokens":0}`,
			llm.UsageProvenance{Input: unrep, Output: rep, Total: est, CacheRead: rep, CacheWrite: rep}, true},
		{"cache read missing", pricedModel, `{"input_tokens":10,"output_tokens":20,"cache_creation_input_tokens":0}`,
			llm.UsageProvenance{Input: rep, Output: rep, Total: rep, CacheRead: unrep, CacheWrite: rep}, false},
		{"all zero", pricedModel, `{"input_tokens":0,"output_tokens":0,"cache_read_input_tokens":0,"cache_creation_input_tokens":0}`,
			llm.UsageProvenance{Input: rep, Output: rep, Total: rep, CacheRead: rep, CacheWrite: rep}, false},
		{"output missing", pricedModel, `{"input_tokens":10,"cache_read_input_tokens":0,"cache_creation_input_tokens":0}`,
			llm.UsageProvenance{Input: rep, Output: unrep, Total: est, CacheRead: rep, CacheWrite: rep}, true},
		{"cache write missing", pricedModel, `{"input_tokens":10,"output_tokens":20,"cache_read_input_tokens":0}`,
			llm.UsageProvenance{Input: rep, Output: rep, Total: rep, CacheRead: rep, CacheWrite: unrep}, false},
		{"uncatalogued model has no rate", unpricedModel, `{"input_tokens":10,"output_tokens":20,"cache_read_input_tokens":0,"cache_creation_input_tokens":0}`,
			llm.UsageProvenance{Input: rep, Output: rep, Total: rep, CacheRead: rep, CacheWrite: rep}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := stubServer(t, "application/json", invokeBody(tt.usage))
			c := &Client{client: runtimeClient(t, srv), modelID: tt.model, maxTokens: 64, temperature: 1.0}
			resp, err := c.Chat(context.Background(), []llmtypes.Message{{Role: "user", Content: "hi"}}, nil)
			require.NoError(t, err)
			// types.Usage carries the cache counts on this path, so the span
			// declares each cache counter as the response gave it.
			assert.Equal(t, tt.want, llm.UsageProvenanceFrom(resp.Metadata))
			if tt.wantUnpriced {
				assert.Equal(t, true, resp.Metadata[llm.MetadataCostUnpriced])
			} else {
				assert.Nil(t, resp.Metadata[llm.MetadataCostUnpriced])
			}
			assert.Nil(t, resp.Metadata[llm.MetadataCostEstimated], "Bedrock never substitutes a rate")
			var raw bedrockUsage
			if tt.usage != "" {
				require.NoError(t, json.Unmarshal([]byte(tt.usage), &raw))
			}
			// types.Usage on this path is what it is on main: the input,
			// output and cache counts, and a cost that prices them.
			assert.Equal(t, llmtypes.Usage{
				InputTokens: raw.InputTokens, OutputTokens: raw.OutputTokens, TotalTokens: raw.InputTokens + raw.OutputTokens,
				CostUSD:                  bedrockClaudeCost(tt.model, raw.InputTokens, raw.OutputTokens, raw.CacheReadInputTokens, raw.CacheCreationInputTokens),
				CacheReadInputTokens:     raw.CacheReadInputTokens,
				CacheCreationInputTokens: raw.CacheCreationInputTokens,
			}, resp.Usage, "types.Usage is unchanged")
		})
	}
}

func converseBody(usage string) string {
	b := `{"output":{"message":{"role":"assistant","content":[{"text":"hi"}]}},"stopReason":"end_turn","metrics":{"latencyMs":1}`
	if usage != "" {
		b += `,"usage":` + usage
	}
	return b + "}"
}

func TestConverseUsageProvenance(t *testing.T) {
	tests := []struct {
		name         string
		usage        string
		want         llm.UsageProvenance
		wantUsage    llmtypes.Usage
		wantUnpriced bool
	}{
		{"all reported", `{"inputTokens":10,"outputTokens":20,"totalTokens":30,"cacheReadInputTokens":0,"cacheWriteInputTokens":0}`,
			llm.UsageProvenance{Input: rep, Output: rep, Total: rep, CacheRead: rep, CacheWrite: rep},
			llmtypes.Usage{InputTokens: 10, OutputTokens: 20, TotalTokens: 30}, false},
		{"input missing", `{"outputTokens":20,"totalTokens":30,"cacheReadInputTokens":0,"cacheWriteInputTokens":0}`,
			llm.UsageProvenance{Input: unrep, Output: rep, Total: rep, CacheRead: rep, CacheWrite: rep},
			llmtypes.Usage{OutputTokens: 20, TotalTokens: 30}, true},
		{"output missing", `{"inputTokens":10,"totalTokens":30,"cacheReadInputTokens":0,"cacheWriteInputTokens":0}`,
			llm.UsageProvenance{Input: rep, Output: unrep, Total: rep, CacheRead: rep, CacheWrite: rep},
			llmtypes.Usage{InputTokens: 10, TotalTokens: 30}, true},
		{"total missing", `{"inputTokens":10,"outputTokens":20,"cacheReadInputTokens":0,"cacheWriteInputTokens":0}`,
			llm.UsageProvenance{Input: rep, Output: rep, Total: unrep, CacheRead: rep, CacheWrite: rep},
			llmtypes.Usage{InputTokens: 10, OutputTokens: 20}, false},
		{"cache read missing", `{"inputTokens":10,"outputTokens":20,"totalTokens":30,"cacheWriteInputTokens":0}`,
			llm.UsageProvenance{Input: rep, Output: rep, Total: rep, CacheRead: unrep, CacheWrite: rep},
			llmtypes.Usage{InputTokens: 10, OutputTokens: 20, TotalTokens: 30}, false},
		{"all zero", `{"inputTokens":0,"outputTokens":0,"totalTokens":0,"cacheReadInputTokens":0,"cacheWriteInputTokens":0}`,
			llm.UsageProvenance{Input: rep, Output: rep, Total: rep, CacheRead: rep, CacheWrite: rep},
			llmtypes.Usage{}, false},
		{"no cache members", `{"inputTokens":10,"outputTokens":20,"totalTokens":30}`,
			llm.UsageProvenance{Input: rep, Output: rep, Total: rep, CacheRead: unrep, CacheWrite: unrep},
			llmtypes.Usage{InputTokens: 10, OutputTokens: 20, TotalTokens: 30}, false},
		{"no usage", "",
			llm.UsageProvenance{Input: unrep, Output: unrep, Total: unrep, CacheRead: unrep, CacheWrite: unrep},
			llmtypes.Usage{}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := stubServer(t, "application/json", converseBody(tt.usage))
			c := &Client{client: runtimeClient(t, srv), modelID: pricedModel, maxTokens: 64, temperature: 1.0, useConverse: true}
			resp, err := c.Chat(context.Background(), []llmtypes.Message{{Role: "user", Content: "hi"}}, nil)
			require.NoError(t, err)
			assert.Equal(t, tt.want, llm.UsageProvenanceFrom(resp.Metadata))
			got := resp.Usage
			got.CostUSD = 0
			assert.Equal(t, tt.wantUsage, got, "types.Usage is unchanged")
			if tt.usage != "" {
				u := resp.Usage
				assert.InDelta(t, bedrockClaudeCost(pricedModel, u.InputTokens, u.OutputTokens, u.CacheReadInputTokens, u.CacheCreationInputTokens),
					u.CostUSD, 1e-15, "the cost is computed as before")
			}
			assert.Equal(t, tt.wantUnpriced, resp.Metadata[llm.MetadataCostUnpriced] == true)
		})
	}
}

func TestUncataloguedModelHasNoRate(t *testing.T) {
	t.Run("converse", func(t *testing.T) {
		srv := stubServer(t, "application/json", converseBody(`{"inputTokens":10,"outputTokens":20,"totalTokens":30,"cacheReadInputTokens":0,"cacheWriteInputTokens":0}`))
		c := &Client{client: runtimeClient(t, srv), modelID: unpricedModel, maxTokens: 64, temperature: 1.0, useConverse: true}
		resp, err := c.Chat(context.Background(), []llmtypes.Message{{Role: "user", Content: "hi"}}, nil)
		require.NoError(t, err)
		assert.Equal(t, true, resp.Metadata[llm.MetadataCostUnpriced])
		assert.Nil(t, resp.Metadata[llm.MetadataCostEstimated])
		assert.Equal(t, 0.0, resp.Usage.CostUSD)
	})
	t.Run("sdk", func(t *testing.T) {
		srv := stubServer(t, "application/json", invokeBody(`{"input_tokens":10,"output_tokens":20,"cache_read_input_tokens":0,"cache_creation_input_tokens":0}`))
		resp, err := sdkClient(srv, unpricedModel).Chat(context.Background(), []llmtypes.Message{{Role: "user", Content: "hi"}}, nil)
		require.NoError(t, err)
		assert.Equal(t, true, resp.Metadata[llm.MetadataCostUnpriced])
		assert.Nil(t, resp.Metadata[llm.MetadataCostEstimated])
		assert.Equal(t, 0.0, resp.Usage.CostUSD)
	})
}

func sdkClient(srv *httptest.Server, model string) *SDKClient {
	return &SDKClient{
		client:  anthropic.NewClient(option.WithBaseURL(srv.URL), option.WithAPIKey("test-key")),
		modelID: model, maxTokens: 64, temperature: 1.0,
	}
}

func TestSDKChatUsageProvenance(t *testing.T) {
	tests := []struct {
		name         string
		usage        string
		want         llm.UsageProvenance
		wantUnpriced bool
	}{
		{"all reported", `{"input_tokens":10,"output_tokens":20,"cache_read_input_tokens":0,"cache_creation_input_tokens":0}`,
			llm.UsageProvenance{Input: rep, Output: rep, Total: rep, CacheRead: rep, CacheWrite: rep}, false},
		{"cache fields null", `{"input_tokens":10,"output_tokens":20,"cache_read_input_tokens":null,"cache_creation_input_tokens":null}`,
			llm.UsageProvenance{Input: rep, Output: rep, Total: rep, CacheRead: unrep, CacheWrite: unrep}, false},
		{"input missing", `{"output_tokens":20,"cache_read_input_tokens":0,"cache_creation_input_tokens":0}`,
			llm.UsageProvenance{Input: unrep, Output: rep, Total: est, CacheRead: rep, CacheWrite: rep}, true},
		{"output missing", `{"input_tokens":10,"cache_read_input_tokens":0,"cache_creation_input_tokens":0}`,
			llm.UsageProvenance{Input: rep, Output: unrep, Total: est, CacheRead: rep, CacheWrite: rep}, true},
		{"no usage", "",
			llm.UsageProvenance{Input: unrep, Output: unrep, Total: unrep, CacheRead: unrep, CacheWrite: unrep}, true},
		{"all zero", `{"input_tokens":0,"output_tokens":0,"cache_read_input_tokens":0,"cache_creation_input_tokens":0}`,
			llm.UsageProvenance{Input: rep, Output: rep, Total: rep, CacheRead: rep, CacheWrite: rep}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := stubServer(t, "application/json", invokeBody(tt.usage))
			resp, err := sdkClient(srv, pricedModel).Chat(context.Background(), []llmtypes.Message{{Role: "user", Content: "hi"}}, nil)
			require.NoError(t, err)
			assert.Equal(t, tt.want, llm.UsageProvenanceFrom(resp.Metadata))
			assert.Equal(t, tt.wantUnpriced, resp.Metadata[llm.MetadataCostUnpriced] == true)
			u := resp.Usage
			assert.InDelta(t, bedrockClaudeCost(pricedModel, u.InputTokens, u.OutputTokens, u.CacheReadInputTokens, u.CacheCreationInputTokens),
				u.CostUSD, 1e-15)
		})
	}
}

func TestSDKChatStreamUsageProvenance(t *testing.T) {
	stream := func(startUsage, deltaUsage string) string {
		return "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"x\",\"content\":[],\"usage\":" + startUsage + "}}\n\n" +
			"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n" +
			"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"hi\"}}\n\n" +
			"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n" +
			"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":" + deltaUsage + "}\n\n" +
			"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
	}
	t.Run("all reported", func(t *testing.T) {
		srv := stubServer(t, "text/event-stream", stream(
			`{"input_tokens":10,"output_tokens":1,"cache_read_input_tokens":0,"cache_creation_input_tokens":0}`, `{"output_tokens":7}`))
		resp, err := sdkClient(srv, pricedModel).ChatStream(context.Background(), []llmtypes.Message{{Role: "user", Content: "hi"}}, nil, nil)
		require.NoError(t, err)
		assert.Equal(t, llm.UsageProvenance{Input: rep, Output: rep, Total: rep, CacheRead: rep, CacheWrite: rep},
			llm.UsageProvenanceFrom(resp.Metadata))
		assert.Equal(t, 17, resp.Usage.TotalTokens)
		assert.Nil(t, resp.Metadata[llm.MetadataCostUnpriced])
	})
	t.Run("delta without output count", func(t *testing.T) {
		srv := stubServer(t, "text/event-stream", stream(
			`{"input_tokens":10,"cache_read_input_tokens":0,"cache_creation_input_tokens":0}`, `{}`))
		resp, err := sdkClient(srv, pricedModel).ChatStream(context.Background(), []llmtypes.Message{{Role: "user", Content: "hi"}}, nil, nil)
		require.NoError(t, err)
		assert.Equal(t, llm.UsageProvenance{Input: rep, Output: unrep, Total: llm.UsageEstimated, CacheRead: rep, CacheWrite: rep},
			llm.UsageProvenanceFrom(resp.Metadata))
		assert.Equal(t, 0, resp.Usage.OutputTokens, "types.Usage is unchanged: no output count, no estimate")
		assert.Equal(t, true, resp.Metadata[llm.MetadataCostUnpriced])
	})
}
