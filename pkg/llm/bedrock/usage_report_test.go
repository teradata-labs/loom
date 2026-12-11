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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/teradata-labs/loom/pkg/llm"
	llmtypes "github.com/teradata-labs/loom/pkg/llm/types"
	"github.com/teradata-labs/loom/pkg/observability"
	observabilitystorage "github.com/teradata-labs/loom/pkg/observability/storage"
)

// finalDeltaBody is the stream of TestSDKChatStreamFinalDeltaInputAndCacheCounts.
// The final message_delta reports input_tokens 10, cache_read_input_tokens 3
// and cache_creation_input_tokens 0 (cumulative counts), after a message_start
// that carried no input or cache counts.
const finalDeltaBody = "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"x\",\"content\":[],\"usage\":{\"output_tokens\":1}}}\n\n" +
	"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n" +
	"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"hi\"}}\n\n" +
	"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n" +
	"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"input_tokens\":10,\"cache_read_input_tokens\":3,\"cache_creation_input_tokens\":0,\"output_tokens\":7}}\n\n" +
	"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"

// The SDK client takes only the output count from message_delta into
// types.Usage; the span must carry all three delta counts as reported, the
// explicit 0 included.
func TestSDKChatStreamFinalDeltaInputAndCacheCounts(t *testing.T) {
	srv := stubServer(t, "text/event-stream", finalDeltaBody)
	c := sdkClient(srv, pricedModel)
	tracer := observability.NewMockTracer()
	resp, err := llm.NewInstrumentedProvider(c, tracer).ChatStream(context.Background(),
		[]llmtypes.Message{{Role: "user", Content: "hi"}}, nil, func(string) {})
	require.NoError(t, err)

	assert.Equal(t, llm.UsageProvenance{Input: rep, Output: rep, Total: rep, CacheRead: rep, CacheWrite: rep},
		llm.UsageProvenanceFrom(resp.Metadata))
	span := tracer.GetSpanByName(observability.SpanLLMCompletion)
	require.NotNil(t, span)
	assert.Equal(t, 10, span.Attributes["llm.tokens.input"])
	assert.Equal(t, 3, span.Attributes["llm.tokens.cache_read"])
	require.Contains(t, span.Attributes, "llm.tokens.cache_write", "a reported 0 is recorded")
	assert.Equal(t, 0, span.Attributes["llm.tokens.cache_write"])
	assert.Equal(t, 7, span.Attributes["llm.tokens.output"])
	assert.Equal(t, 17, span.Attributes["llm.tokens.total"])
	for _, k := range []string{"input", "cache_read", "cache_write", "output", "total"} {
		assert.NotContains(t, span.Attributes, "llm.usage_unreported."+k)
	}

	// The same response's types.Usage and CostUSD: as before (input and cache
	// from message_start, output from message_delta).
	assert.Equal(t, 0, resp.Usage.InputTokens)
	assert.Equal(t, 0, resp.Usage.CacheReadInputTokens)
	assert.Equal(t, 0, resp.Usage.CacheCreationInputTokens)
	assert.Equal(t, 7, resp.Usage.OutputTokens)
	assert.Equal(t, 7, resp.Usage.TotalTokens)
	assert.InDelta(t, c.calculateCost(0, 7, 0, 0), resp.Usage.CostUSD, 1e-15)
	assert.Equal(t, true, resp.Metadata[llm.MetadataCostUnpriced], "the cost was computed from counts the provider did not report")
}

// The embedded store records the types.Usage total, as it did before usage
// provenance (7 here), while the span carries the reported 17.
func TestSDKChatStreamFinalDeltaEmbeddedStore(t *testing.T) {
	srv := stubServer(t, "text/event-stream", finalDeltaBody)
	c := sdkClient(srv, pricedModel)
	tracer, err := observability.NewEmbeddedTracer(&observability.EmbeddedConfig{StorageType: "memory"})
	require.NoError(t, err)
	defer func() { _ = tracer.Close() }()
	ctx := context.Background()
	store := tracer.GetStorage()
	require.NoError(t, store.CreateEval(ctx, &observabilitystorage.Eval{ID: "r738", Name: "r738", Suite: "test", Status: "running"}))
	tracer.SetEvalID("r738")

	resp, err := llm.NewInstrumentedProvider(c, tracer).ChatStream(ctx,
		[]llmtypes.Message{{Role: "user", Content: "hi"}}, nil, func(string) {})
	require.NoError(t, err)
	metrics, err := store.CalculateEvalMetrics(ctx, "r738")
	require.NoError(t, err)
	assert.Equal(t, int64(7), metrics.TotalTokens, "the stored total is types.Usage.TotalTokens")
	assert.Equal(t, 7, resp.Usage.TotalTokens)
}
