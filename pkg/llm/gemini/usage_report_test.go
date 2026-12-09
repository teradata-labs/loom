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

// A stream whose usageMetadata reports promptTokenCount 9 and
// candidatesTokenCount 4 and no totalTokenCount. The client applies usage only
// from a chunk with a total, so types.Usage keeps its fallback (input 0, the
// chunk count as output and total); the span must carry the two reported
// counters and no total.
func TestChatStreamReportedInputAndOutputWithoutTotal(t *testing.T) {
	chunk := func(text, usage string) string {
		b := `{"candidates":[{"content":{"role":"model","parts":[{"text":"` + text + `"}]},"index":0}]`
		if usage != "" {
			b += `,"usageMetadata":` + usage
		}
		return "data: " + b + "}\n\n"
	}
	c := geminiClient(t, "text/event-stream",
		chunk("a", "")+chunk("b", `{"promptTokenCount":9,"candidatesTokenCount":4}`), "gemini-2.5-flash")
	tracer := observability.NewMockTracer()
	resp, err := llm.NewInstrumentedProvider(c, tracer).ChatStream(context.Background(),
		[]llmtypes.Message{{Role: "user", Content: "hi"}}, nil, func(string) {})
	require.NoError(t, err)

	span := tracer.GetSpanByName(observability.SpanLLMCompletion)
	require.NotNil(t, span)
	assert.Equal(t, 9, span.Attributes["llm.tokens.input"], "the reported input")
	assert.Equal(t, 4, span.Attributes["llm.tokens.output"], "the reported output")
	assert.NotContains(t, span.Attributes, "llm.tokens.total", "no total was reported, and Gemini's total includes parts the response does not give")
	assert.Equal(t, true, span.Attributes["llm.usage_unreported.total"])
	assert.NotContains(t, span.Attributes, "llm.usage_unreported.input")
	assert.NotContains(t, span.Attributes, "llm.usage_unreported.output")
	assert.NotContains(t, span.Attributes, "llm.usage_estimate.output")
	assert.Equal(t, 2, span.Attributes["llm.usage_estimate.total"], "types.Usage holds the chunk count as the total")
	assert.Equal(t, 2, span.Attributes[observability.AttrLLMUsageStoredTotal], "the store keeps types.Usage's chunk-count total")

	// The same response's types.Usage and CostUSD: as before.
	assert.Equal(t, 0, resp.Usage.InputTokens)
	assert.Equal(t, 2, resp.Usage.OutputTokens)
	assert.Equal(t, 2, resp.Usage.TotalTokens)
	assert.InDelta(t, c.calculateCost(0, 2), resp.Usage.CostUSD, 1e-15)
	assert.Equal(t, true, resp.Metadata[llm.MetadataCostUnpriced], "the cost was computed from the fallback, not the reported counts")
	assert.Nil(t, resp.Metadata[llm.MetadataCostEstimated])
}
