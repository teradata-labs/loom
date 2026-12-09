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
)

// sdkCountersBody is an Anthropic-shaped SDK stream. startUsage is the usage
// object of message_start and deltaUsage the usage object of message_delta;
// an empty string omits that usage object.
func sdkCountersBody(startUsage, deltaUsage string) string {
	start := `{"type":"message_start","message":{"id":"m","type":"message","role":"assistant","model":"x","content":[]`
	if startUsage != "" {
		start += `,"usage":` + startUsage
	}
	start += `}}`
	delta := `{"type":"message_delta","delta":{"stop_reason":"end_turn"}`
	if deltaUsage != "" {
		delta += `,"usage":` + deltaUsage
	}
	delta += `}`
	return "event: message_start\ndata: " + start + "\n\n" +
		"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n" +
		"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"hi\"}}\n\n" +
		"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n" +
		"event: message_delta\ndata: " + delta + "\n\n" +
		"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
}

// Per-counter streaming cases (issue #738 criteria 1 and 2) for the Bedrock
// SDK client: each case sets which counters the stream carries, and checks the
// provenance, the span attributes, and the types.Usage the client returns.
func TestSDKChatStreamUsageProvenancePerCounter(t *testing.T) {
	const (
		fullStart = `{"input_tokens":10,"output_tokens":1,"cache_read_input_tokens":3,"cache_creation_input_tokens":2}`
		fullDelta = `{"output_tokens":7}`
		noInput   = `{"output_tokens":1,"cache_read_input_tokens":3,"cache_creation_input_tokens":2}`
		noCacheRd = `{"input_tokens":10,"output_tokens":1,"cache_creation_input_tokens":2}`
		noCacheWr = `{"input_tokens":10,"output_tokens":1,"cache_read_input_tokens":3}`
		zeroStart = `{"input_tokens":0,"output_tokens":1,"cache_read_input_tokens":0,"cache_creation_input_tokens":0}`
	)
	tests := []struct {
		name     string
		start    string
		delta    string
		prov     llm.UsageProvenance
		spanIn   int
		spanOut  int
		spanTot  int
		spanCRd  int
		spanCWr  int
		typesIn  int
		typesOut int
		typesTot int
		typesCRd int
		typesCWr int
	}{
		{
			name:  "all counters reported",
			start: fullStart, delta: fullDelta,
			prov:   llm.UsageProvenance{Input: rep, Output: rep, Total: rep, CacheRead: rep, CacheWrite: rep},
			spanIn: 10, spanOut: 7, spanTot: 17, spanCRd: 3, spanCWr: 2,
			typesIn: 10, typesOut: 7, typesTot: 17, typesCRd: 3, typesCWr: 2,
		},
		{
			// The total is the sum of the reported input and output (the SDK
			// has no total field), so it is estimated with one part missing.
			name:  "input missing alone",
			start: noInput, delta: fullDelta,
			prov:    llm.UsageProvenance{Input: unrep, Output: rep, Total: est, CacheRead: rep, CacheWrite: rep},
			spanOut: 7, spanCRd: 3, spanCWr: 2,
			typesIn: 0, typesOut: 7, typesTot: 7, typesCRd: 3, typesCWr: 2,
		},
		{
			name:  "cache read missing alone",
			start: noCacheRd, delta: fullDelta,
			prov:   llm.UsageProvenance{Input: rep, Output: rep, Total: rep, CacheRead: unrep, CacheWrite: rep},
			spanIn: 10, spanOut: 7, spanTot: 17, spanCWr: 2,
			typesIn: 10, typesOut: 7, typesTot: 17, typesCWr: 2,
		},
		{
			name:  "cache write missing alone",
			start: noCacheWr, delta: fullDelta,
			prov:   llm.UsageProvenance{Input: rep, Output: rep, Total: rep, CacheRead: rep, CacheWrite: unrep},
			spanIn: 10, spanOut: 7, spanTot: 17, spanCRd: 3,
			typesIn: 10, typesOut: 7, typesTot: 17, typesCRd: 3,
		},
		{
			// message_start's output count is not used: only message_delta
			// reports output on this path, so a stream without it leaves the
			// counter unreported.
			name:  "output missing alone",
			start: fullStart, delta: "",
			prov:   llm.UsageProvenance{Input: rep, Output: unrep, Total: est, CacheRead: rep, CacheWrite: rep},
			spanIn: 10, spanCRd: 3, spanCWr: 2,
			typesIn: 10, typesOut: 0, typesTot: 10, typesCRd: 3, typesCWr: 2,
		},
		{
			name:  "explicit zero input and cache counts are reported",
			start: zeroStart, delta: fullDelta,
			prov:   llm.UsageProvenance{Input: rep, Output: rep, Total: rep, CacheRead: rep, CacheWrite: rep},
			spanIn: 0, spanOut: 7, spanTot: 7, spanCRd: 0, spanCWr: 0,
			typesIn: 0, typesOut: 7, typesTot: 7,
		},
		{
			name:    "no usage at all: nothing reported, and the SDK path has no chunk-count fallback, so types.Usage stays 0",
			prov:    llm.UsageProvenance{Input: unrep, Output: unrep, Total: unrep, CacheRead: unrep, CacheWrite: unrep},
			typesIn: 0, typesOut: 0, typesTot: 0,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := stubServer(t, "text/event-stream", sdkCountersBody(tt.start, tt.delta))
			c := sdkClient(srv, pricedModel)
			tracer := observability.NewMockTracer()
			resp, err := llm.NewInstrumentedProvider(c, tracer).ChatStream(context.Background(),
				[]llmtypes.Message{{Role: "user", Content: "hi"}}, nil, func(string) {})
			require.NoError(t, err)

			got := llm.UsageProvenanceFrom(resp.Metadata)
			assert.Equal(t, tt.prov, got)

			span := tracer.GetSpanByName(observability.SpanLLMCompletion)
			require.NotNil(t, span)
			check := func(key string, src llm.UsageSource, v int) {
				if src == rep {
					assert.Equal(t, v, span.Attributes["llm.tokens."+key], "span llm.tokens."+key)
				} else {
					assert.NotContains(t, span.Attributes, "llm.tokens."+key)
					assert.Equal(t, true, span.Attributes["llm.usage_unreported."+key])
				}
			}
			check("input", got.Input, tt.spanIn)
			check("total", got.Total, tt.spanTot)
			check("output", got.Output, tt.spanOut)
			check("cache_read", got.CacheRead, tt.spanCRd)
			check("cache_write", got.CacheWrite, tt.spanCWr)

			// types.Usage keeps the values the client returned before provenance.
			assert.Equal(t, tt.typesIn, resp.Usage.InputTokens, "types.Usage input")
			assert.Equal(t, tt.typesOut, resp.Usage.OutputTokens, "types.Usage output")
			assert.Equal(t, tt.typesCRd, resp.Usage.CacheReadInputTokens, "types.Usage cache read")
			assert.Equal(t, tt.typesCWr, resp.Usage.CacheCreationInputTokens, "types.Usage cache write")
			assert.Equal(t, tt.typesTot, resp.Usage.TotalTokens, "types.Usage total")
		})
	}
}
