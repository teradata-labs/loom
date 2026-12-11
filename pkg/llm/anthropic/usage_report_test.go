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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/teradata-labs/loom/pkg/llm"
	llmtypes "github.com/teradata-labs/loom/pkg/llm/types"
	"github.com/teradata-labs/loom/pkg/observability"
	observabilitystorage "github.com/teradata-labs/loom/pkg/observability/storage"
)

// laterInputOnlyDeltaEvents is the stream of
// TestChatStreamLaterInputOnlyDeltaKeepsReportedOutput: a text block with
// textChunks deltas, then a message_delta reporting output_tokens 7, then a
// later message_delta reporting only input_tokens.
func laterInputOnlyDeltaEvents(textChunks int) []string {
	events := []string{
		`{"type":"message_start","message":{"id":"m","model":"x","usage":{"input_tokens":10,"output_tokens":1,"cache_read_input_tokens":0,"cache_creation_input_tokens":0}}}`,
		`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
	}
	for i := 0; i < textChunks; i++ {
		events = append(events, `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"a"}}`)
	}
	return append(events,
		`{"type":"content_block_stop","index":0}`,
		`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":7}}`,
		`{"type":"message_delta","usage":{"input_tokens":10}}`,
		`{"type":"message_stop"}`)
}

// A message_delta reports output_tokens 7, then a later message_delta reports
// only input_tokens. The client writes each delta's output_tokens into
// types.Usage, so the later delta leaves 0 there and the chunk-count fallback
// takes over; the span must keep the reported 7.
func TestChatStreamLaterInputOnlyDeltaKeepsReportedOutput(t *testing.T) {
	for _, textChunks := range []int{0, 2} {
		t.Run(map[int]string{0: "zero text chunks", 2: "two text chunks"}[textChunks], func(t *testing.T) {
			srv := serveBody(t, "text/event-stream", sse(laterInputOnlyDeltaEvents(textChunks)...))
			c := NewClient(Config{APIKey: "k", Endpoint: srv.URL, Model: "claude-sonnet-4-5-20250929"})
			tracer := observability.NewMockTracer()
			resp, err := llm.NewInstrumentedProvider(c, tracer).ChatStream(context.Background(),
				[]llmtypes.Message{{Role: "user", Content: "hi"}}, nil, func(string) {})
			require.NoError(t, err)

			span := tracer.GetSpanByName(observability.SpanLLMCompletion)
			require.NotNil(t, span)
			assert.Equal(t, 7, span.Attributes["llm.tokens.output"], "the earlier reported output")
			assert.Equal(t, 10, span.Attributes["llm.tokens.input"])
			assert.Equal(t, 17, span.Attributes["llm.tokens.total"], "total of the reported input and output")
			assert.NotContains(t, span.Attributes, "llm.usage_unreported.output")
			assert.NotContains(t, span.Attributes, "llm.usage_estimate.output")
			assert.Equal(t, llm.UsageReported, llm.UsageProvenanceFrom(resp.Metadata).Output)

			// The same response's types.Usage and CostUSD: as before.
			assert.Equal(t, 10, resp.Usage.InputTokens)
			assert.Equal(t, textChunks, resp.Usage.OutputTokens, "types.Usage keeps what the client wrote: 0, then the chunk count")
			assert.Equal(t, 10+textChunks, resp.Usage.TotalTokens)
			assert.InDelta(t, c.calculateCost(10, textChunks, 0, 0), resp.Usage.CostUSD, 1e-15)
			assert.Equal(t, true, resp.Metadata[llm.MetadataCostUnpriced], "the cost was computed from a figure the provider did not report")
			assert.Nil(t, resp.Metadata[llm.MetadataCostEstimated])
		})
	}
}

// The embedded store records the types.Usage total, as it did before usage
// provenance (10 or 12 here), while the span carries the reported 17.
func TestChatStreamLaterInputOnlyDeltaEmbeddedStore(t *testing.T) {
	for _, textChunks := range []int{0, 2} {
		t.Run(map[int]string{0: "zero text chunks", 2: "two text chunks"}[textChunks], func(t *testing.T) {
			srv := serveBody(t, "text/event-stream", sse(laterInputOnlyDeltaEvents(textChunks)...))
			c := NewClient(Config{APIKey: "k", Endpoint: srv.URL, Model: "claude-sonnet-4-5-20250929"})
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
			assert.Equal(t, int64(10+textChunks), metrics.TotalTokens, "the stored total is types.Usage.TotalTokens")
			assert.Equal(t, 10+textChunks, resp.Usage.TotalTokens)
		})
	}
}
