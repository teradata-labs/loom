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

package huggingface

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/teradata-labs/loom/pkg/llm"
	"github.com/teradata-labs/loom/pkg/llm/openai"
	llmtypes "github.com/teradata-labs/loom/pkg/llm/types"
)

func TestCostProvenanceUsesHuggingFaceRates(t *testing.T) {
	tests := []struct {
		name          string
		model         string
		usage         string
		wantUnpriced  bool
		wantEstimated bool
	}{
		{"tabled model", "meta-llama/Llama-3.1-8B-Instruct", `{"prompt_tokens":100,"completion_tokens":20,"total_tokens":120}`, false, false},
		{"untabled model: the 1/1 rate is a substitute", "no-such/model-738", `{"prompt_tokens":100,"completion_tokens":20,"total_tokens":120}`, true, true},
		{"no usage", "meta-llama/Llama-3.1-8B-Instruct", "", true, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := `{"id":"1","model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]`
			if tt.usage != "" {
				b += `,"usage":` + tt.usage
			}
			b += "}"
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, b)
			}))
			defer srv.Close()
			c := NewClient(Config{Token: "k", Model: tt.model})
			c.openai = openai.NewClient(openai.Config{APIKey: "k", Model: tt.model, Endpoint: srv.URL})
			resp, err := c.Chat(context.Background(), []llmtypes.Message{{Role: "user", Content: "hi"}}, nil)
			require.NoError(t, err)
			assert.Equal(t, tt.wantUnpriced, resp.Metadata[llm.MetadataCostUnpriced] == true)
			assert.Equal(t, tt.wantEstimated, resp.Metadata[llm.MetadataCostEstimated] == true)
			assert.InDelta(t, c.calculateCost(fullPromptTokens(resp.Usage), resp.Usage.OutputTokens), resp.Usage.CostUSD, 1e-15)
			assert.Equal(t, llm.UsageUndeclared, llm.UsageProvenanceFrom(resp.Metadata).CacheRead, "no cache counter declared")
		})
	}
}
