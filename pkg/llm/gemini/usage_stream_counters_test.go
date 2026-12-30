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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/teradata-labs/loom/pkg/llm"
	llmtypes "github.com/teradata-labs/loom/pkg/llm/types"
	"github.com/teradata-labs/loom/pkg/observability"
)

// Per-counter streaming cases (issue #738 criteria 1 and 2). Gemini applies a
// usage object to types.Usage only from a chunk that has a total, so the
// types.Usage columns are the client's own fallback where the total is absent.
func TestChatStreamUsageProvenancePerCounter(t *testing.T) {
	tests := []struct {
		name      string
		usage     string
		prov      llm.UsageProvenance
		wantIn    int
		wantOut   int
		wantTot   int
		wantCache *int // span llm.tokens.cache_read when reported
		typesIn   int
		typesOut  int
		typesTot  int
	}{
		{
			name:   "all counters reported: input and total exclude the cache read, as the client counts them",
			usage:  `{"promptTokenCount":9,"candidatesTokenCount":4,"totalTokenCount":13,"cachedContentTokenCount":2}`,
			prov:   llm.UsageProvenance{Input: rep, Output: rep, Total: rep, CacheRead: rep},
			wantIn: 7, wantOut: 4, wantTot: 11, wantCache: intp(2),
			typesIn: 7, typesOut: 4, typesTot: 11,
		},
		{
			name:    "input missing alone",
			usage:   `{"candidatesTokenCount":4,"totalTokenCount":13,"cachedContentTokenCount":2}`,
			prov:    llm.UsageProvenance{Input: unrep, Output: rep, Total: rep, CacheRead: rep},
			wantOut: 4, wantTot: 13, wantCache: intp(2),
			typesIn: 0, typesOut: 4, typesTot: 13,
		},
		{
			name:   "output missing alone",
			usage:  `{"promptTokenCount":9,"totalTokenCount":13,"cachedContentTokenCount":2}`,
			prov:   llm.UsageProvenance{Input: rep, Output: unrep, Total: rep, CacheRead: rep},
			wantIn: 7, wantTot: 11, wantCache: intp(2),
			typesIn: 7, typesOut: 0, typesTot: 11,
		},
		{
			name:   "cache read missing alone",
			usage:  `{"promptTokenCount":9,"candidatesTokenCount":4,"totalTokenCount":13}`,
			prov:   llm.UsageProvenance{Input: rep, Output: rep, Total: rep, CacheRead: unrep},
			wantIn: 9, wantOut: 4, wantTot: 13,
			typesIn: 9, typesOut: 4, typesTot: 13,
		},
		{
			name:   "explicit zero input and cache read are reported",
			usage:  `{"promptTokenCount":0,"candidatesTokenCount":4,"totalTokenCount":4,"cachedContentTokenCount":0}`,
			prov:   llm.UsageProvenance{Input: rep, Output: rep, Total: rep, CacheRead: rep},
			wantIn: 0, wantOut: 4, wantTot: 4, wantCache: intp(0),
			typesIn: 0, typesOut: 4, typesTot: 4,
		},
		{
			// Gemini's total also counts thinking and tool-use prompt tokens,
			// which the response does not give separately, so the sum of the
			// reported input and output is not the total: it stays estimated.
			name:   "total missing alone: input and output reported, total not synthesized",
			usage:  `{"promptTokenCount":9,"candidatesTokenCount":4,"cachedContentTokenCount":2}`,
			prov:   llm.UsageProvenance{Input: rep, Output: rep, Total: est, CacheRead: rep},
			wantIn: 7, wantOut: 4, wantTot: 0, wantCache: intp(2),
			typesIn: 0, typesOut: 2, typesTot: 2, // the two-chunk fallback, as before
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			chunk := func(text, usage string) string {
				b := `{"candidates":[{"content":{"role":"model","parts":[{"text":"` + text + `"}]},"index":0}]`
				if usage != "" {
					b += `,"usageMetadata":` + usage
				}
				return "data: " + b + "}\n\n"
			}
			c := geminiClient(t, "text/event-stream", chunk("a", "")+chunk("b", tt.usage), "gemini-2.5-flash")
			tracer := observability.NewMockTracer()
			resp, err := llm.NewInstrumentedProvider(c, tracer).ChatStream(context.Background(),
				[]llmtypes.Message{{Role: "user", Content: "hi"}}, nil, func(string) {})
			require.NoError(t, err)

			got := llm.UsageProvenanceFrom(resp.Metadata)
			assert.Equal(t, tt.prov.Input, got.Input, "input")
			assert.Equal(t, tt.prov.Output, got.Output, "output")
			assert.Equal(t, tt.prov.Total, got.Total, "total")
			assert.Equal(t, tt.prov.CacheRead, got.CacheRead, "cache read")

			span := tracer.GetSpanByName(observability.SpanLLMCompletion)
			require.NotNil(t, span)
			spanCheck := func(key string, src llm.UsageSource, v int) {
				if src == rep {
					assert.Equal(t, v, span.Attributes["llm.tokens."+key], "span llm.tokens."+key)
				} else {
					assert.NotContains(t, span.Attributes, "llm.tokens."+key)
					assert.Equal(t, true, span.Attributes["llm.usage_unreported."+key])
				}
			}
			spanCheck("input", got.Input, tt.wantIn)
			spanCheck("output", got.Output, tt.wantOut)
			spanCheck("total", got.Total, tt.wantTot)
			if tt.wantCache != nil {
				spanCheck("cache_read", got.CacheRead, *tt.wantCache)
			}

			// types.Usage keeps the values it had before provenance.
			assert.Equal(t, tt.typesIn, resp.Usage.InputTokens, "types.Usage input")
			assert.Equal(t, tt.typesOut, resp.Usage.OutputTokens, "types.Usage output")
			assert.Equal(t, tt.typesTot, resp.Usage.TotalTokens, "types.Usage total")
		})
	}
}

func intp(v int) *int { return &v }

// A stream whose later usageMetadata chunk omits a counter must merge, not
// replace: the counter the earlier chunk reported stays reported (mirrors the
// Anthropic stream). The old code replaced the whole report with the last
// chunk, which un-reported the prompt and cache counts.
func TestChatStreamMergesUsageAcrossChunks(t *testing.T) {
	chunk := func(text, usage string) string {
		b := `{"candidates":[{"content":{"role":"model","parts":[{"text":"` + text + `"}]},"index":0}]`
		if usage != "" {
			b += `,"usageMetadata":` + usage
		}
		return "data: " + b + "}\n\n"
	}
	body := chunk("a", `{"promptTokenCount":9,"totalTokenCount":13,"cachedContentTokenCount":2}`) +
		chunk("b", `{"candidatesTokenCount":4}`)
	c := geminiClient(t, "text/event-stream", body, "gemini-2.5-flash")
	tracer := observability.NewMockTracer()
	resp, err := llm.NewInstrumentedProvider(c, tracer).ChatStream(context.Background(),
		[]llmtypes.Message{{Role: "user", Content: "hi"}}, nil, func(string) {})
	require.NoError(t, err)
	assert.Equal(t, llm.UsageProvenance{Input: rep, Output: rep, Total: rep, CacheRead: rep},
		llm.UsageProvenanceFrom(resp.Metadata))
}
