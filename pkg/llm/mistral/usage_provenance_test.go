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

package mistral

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

func mistralClient(t *testing.T, contentType, body, model string) *Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", contentType)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	c := NewClient(Config{APIKey: "k", Model: model})
	c.openai = openai.NewClient(openai.Config{APIKey: "k", Model: model, Endpoint: srv.URL})
	return c
}

func body(usage string) string {
	b := `{"id":"1","model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]`
	if usage != "" {
		b += `,"usage":` + usage
	}
	return b + "}"
}

func TestCostProvenanceUsesMistralRates(t *testing.T) {
	tests := []struct {
		name          string
		model         string
		usage         string
		wantUnpriced  bool
		wantEstimated bool
	}{
		{"known model, no cache fields: the cost does not use them", "mistral-large-latest",
			`{"prompt_tokens":100,"completion_tokens":20,"total_tokens":120}`, false, false},
		{"unknown model: the large rate is a substitute", "no-such-model-738",
			`{"prompt_tokens":100,"completion_tokens":20,"total_tokens":120}`, true, true},
		{"no usage", "mistral-large-latest", "", true, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := mistralClient(t, "application/json", body(tt.usage), tt.model)
			resp, err := c.Chat(context.Background(), []llmtypes.Message{{Role: "user", Content: "hi"}}, nil)
			require.NoError(t, err)
			assert.Equal(t, tt.wantUnpriced, resp.Metadata[llm.MetadataCostUnpriced] == true)
			assert.Equal(t, tt.wantEstimated, resp.Metadata[llm.MetadataCostEstimated] == true)
			assert.InDelta(t, c.calculateCost(fullPromptTokens(resp.Usage), resp.Usage.OutputTokens), resp.Usage.CostUSD, 1e-15,
				"the cost is the Mistral rate on the same figures, as before")
			prov := llm.UsageProvenanceFrom(resp.Metadata)
			assert.Equal(t, llm.UsageUndeclared, prov.CacheRead, "the Mistral API defines no cache counter")
			assert.Equal(t, llm.UsageUndeclared, prov.CacheWrite)
		})
	}
}

func TestStreamCostProvenance(t *testing.T) {
	stream := "data: {\"id\":\"1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"a\"},\"finish_reason\":\"stop\"}]}\n\n" +
		"data: [DONE]\n\n"
	c := mistralClient(t, "text/event-stream", stream, "mistral-large-latest")
	resp, err := c.ChatStream(context.Background(), []llmtypes.Message{{Role: "user", Content: "hi"}}, nil, func(string) {})
	require.NoError(t, err)
	assert.Equal(t, llm.UsageEstimated, llm.UsageProvenanceFrom(resp.Metadata).Output)
	assert.Equal(t, true, resp.Metadata[llm.MetadataCostUnpriced], "a cost from the chunk-count estimate is unpriced")
	assert.Nil(t, resp.Metadata[llm.MetadataCostEstimated])
	assert.Greater(t, resp.Usage.CostUSD, 0.0, "the cost stays in types.Usage")
}
