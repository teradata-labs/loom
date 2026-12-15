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

package ollama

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

func TestChatUsageProvenance(t *testing.T) {
	rep, unrep := llm.UsageReported, llm.UsageUnreported
	tests := []struct {
		name      string
		final     string
		want      llm.UsageProvenance
		wantUsage llmtypes.Usage
	}{
		{"both counts", `{"model":"llama3.1","message":{"role":"assistant","content":""},"done":true,"prompt_eval_count":12,"eval_count":5}`,
			llm.UsageProvenance{Input: rep, Output: rep, Total: rep}, llmtypes.Usage{InputTokens: 12, OutputTokens: 5, TotalTokens: 17}},
		{"prompt from cache: prompt_eval_count omitted", `{"model":"llama3.1","message":{"role":"assistant","content":""},"done":true,"eval_count":5}`,
			llm.UsageProvenance{Input: unrep, Output: rep, Total: llm.UsageEstimated}, llmtypes.Usage{OutputTokens: 5, TotalTokens: 5}},
		{"output missing", `{"model":"llama3.1","message":{"role":"assistant","content":""},"done":true,"prompt_eval_count":12}`,
			llm.UsageProvenance{Input: rep, Output: unrep, Total: llm.UsageEstimated}, llmtypes.Usage{InputTokens: 12, TotalTokens: 12}},
		{"no counts", `{"model":"llama3.1","message":{"role":"assistant","content":""},"done":true}`,
			llm.UsageProvenance{Input: unrep, Output: unrep, Total: unrep}, llmtypes.Usage{}},
		{"zeros reported", `{"model":"llama3.1","message":{"role":"assistant","content":""},"done":true,"prompt_eval_count":0,"eval_count":0}`,
			llm.UsageProvenance{Input: rep, Output: rep, Total: rep}, llmtypes.Usage{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if mockShowResponse(w, r) {
					return
				}
				w.Header().Set("Content-Type", "application/x-ndjson")
				_, _ = io.WriteString(w, `{"model":"llama3.1","message":{"role":"assistant","content":"hi"},"done":false}`+"\n"+tt.final+"\n")
			}))
			defer srv.Close()
			c := NewClient(Config{Endpoint: srv.URL, Model: "llama3.1"})
			resp, err := c.Chat(context.Background(), []llmtypes.Message{{Role: "user", Content: "hi"}}, nil)
			require.NoError(t, err)
			assert.Equal(t, tt.want, llm.UsageProvenanceFrom(resp.Metadata), "Ollama has no cache counters")
			assert.Equal(t, tt.wantUsage, resp.Usage, "types.Usage is unchanged")
			assert.Nil(t, resp.Metadata[llm.MetadataCostUnpriced], "a local model is free: CostUSD 0 is a known zero")
			assert.Nil(t, resp.Metadata[llm.MetadataCostEstimated])
		})
	}
}
