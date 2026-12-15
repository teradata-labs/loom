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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/teradata-labs/loom/pkg/llm"
	llmtypes "github.com/teradata-labs/loom/pkg/llm/types"
	"github.com/teradata-labs/loom/pkg/observability"
)

// Per-counter streaming cases (issue #738 criteria 1 and 2): each case sends
// one usage chunk with the given usage object, and checks the provenance per
// counter, the span attributes, and that types.Usage is what the client
// returned before provenance.
func TestChatStreamUsageProvenancePerCounter(t *testing.T) {
	tests := []struct {
		name     string
		usage    string
		prov     llm.UsageProvenance
		wantIn   int
		wantOut  int
		wantTot  int
		typesOut int // types.Usage output when it differs from the reported one (chunk-count fallback); 0 means wantOut
		typesTot int // types.Usage total when it differs from the reported one; 0 means wantTot
	}{
		{
			name:  "all counters reported",
			usage: `{"prompt_tokens":9,"completion_tokens":4,"total_tokens":13}`,
			prov:  llm.UsageProvenance{Input: rep, Output: rep, Total: rep}, wantIn: 9, wantOut: 4, wantTot: 13,
		},
		{
			name:  "input missing alone",
			usage: `{"completion_tokens":4,"total_tokens":13}`,
			prov:  llm.UsageProvenance{Input: unrep, Output: rep, Total: rep}, wantOut: 4, wantTot: 13,
		},
		{
			name:  "output missing alone",
			usage: `{"prompt_tokens":9,"total_tokens":13}`,
			prov:  llm.UsageProvenance{Input: rep, Output: unrep, Total: rep}, wantIn: 9, wantTot: 13,
		},
		{
			name:  "total missing alone: both parts reported, so the sum is reported",
			usage: `{"prompt_tokens":9,"completion_tokens":4}`,
			prov:  llm.UsageProvenance{Input: rep, Output: rep, Total: rep}, wantIn: 9, wantOut: 4, wantTot: 13,
			typesOut: 1, typesTot: 1,
		},
		{
			name:  "explicit zero input is reported",
			usage: `{"prompt_tokens":0,"completion_tokens":4,"total_tokens":4}`,
			prov:  llm.UsageProvenance{Input: rep, Output: rep, Total: rep}, wantIn: 0, wantOut: 4, wantTot: 4,
		},
		{
			name:  "explicit zero output is reported",
			usage: `{"prompt_tokens":9,"completion_tokens":0,"total_tokens":9}`,
			prov:  llm.UsageProvenance{Input: rep, Output: rep, Total: rep}, wantIn: 9, wantOut: 0, wantTot: 9,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			body := "data: {\"id\":\"1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"a\"},\"finish_reason\":\"stop\"}]}\n\n" +
				"data: {\"id\":\"1\",\"choices\":[],\"usage\":" + tt.usage + "}\n\n" +
				"data: [DONE]\n\n"
			c := azureClient(t, "text/event-stream", body, "gpt-4o")
			tracer := observability.NewMockTracer()
			resp, err := llm.NewInstrumentedProvider(c, tracer).ChatStream(context.Background(),
				[]llmtypes.Message{{Role: "user", Content: "hi"}}, nil, func(string) {})
			require.NoError(t, err)

			got := llm.UsageProvenanceFrom(resp.Metadata)
			assert.Equal(t, tt.prov.Input, got.Input, "input")
			assert.Equal(t, tt.prov.Output, got.Output, "output")
			assert.Equal(t, tt.prov.Total, got.Total, "total")

			span := tracer.GetSpanByName(observability.SpanLLMCompletion)
			require.NotNil(t, span)
			for _, c := range []struct {
				key string
				rep llm.UsageSource
				v   int
			}{{"input", got.Input, tt.wantIn}, {"output", got.Output, tt.wantOut}, {"total", got.Total, tt.wantTot}} {
				if c.rep == rep {
					assert.Equal(t, c.v, span.Attributes["llm.tokens."+c.key], "span llm.tokens."+c.key)
				} else {
					assert.NotContains(t, span.Attributes, "llm.tokens."+c.key)
					assert.Equal(t, true, span.Attributes["llm.usage_unreported."+c.key])
				}
			}

			// types.Usage keeps the values it had before provenance.
			wantTypesOut, wantTypesTot := tt.wantOut, tt.wantTot
			if tt.typesOut != 0 {
				wantTypesOut = tt.typesOut
			}
			if tt.typesTot != 0 {
				wantTypesTot = tt.typesTot
			}
			assert.Equal(t, tt.wantIn, resp.Usage.InputTokens)
			assert.Equal(t, wantTypesOut, resp.Usage.OutputTokens)
			assert.Equal(t, wantTypesTot, resp.Usage.TotalTokens)
		})
	}
}
