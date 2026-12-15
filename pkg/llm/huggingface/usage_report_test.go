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

// The Qwen2.5-72B-Instruct rate is documented as an estimate ("Qwen 2.5 72B:
// $0.80 / $0.80 (estimated)"), not a published price. With every counter
// reported, its cost is flagged unpriced and estimated; CostUSD keeps the
// 0.80/0.80 figure it had.
func TestQwen72BEstimatedRateIsFlagged(t *testing.T) {
	body := `{"id":"1","model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],` +
		`"usage":{"prompt_tokens":100,"completion_tokens":20,"total_tokens":120}}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, body)
	}))
	defer srv.Close()
	const model = "Qwen/Qwen2.5-72B-Instruct"
	c := NewClient(Config{Token: "k", Model: model})
	c.openai = openai.NewClient(openai.Config{APIKey: "k", Model: model, Endpoint: srv.URL})
	resp, err := c.Chat(context.Background(), []llmtypes.Message{{Role: "user", Content: "hi"}}, nil)
	require.NoError(t, err)

	p := llm.UsageProvenanceFrom(resp.Metadata)
	assert.False(t, p.Missing(llm.UsageInput, llm.UsageOutput, llm.UsageTotal), "usage is complete")
	assert.Equal(t, true, resp.Metadata[llm.MetadataCostUnpriced], "an estimated rate is not a known price")
	assert.Equal(t, true, resp.Metadata[llm.MetadataCostEstimated], "the rate is an estimate")
	assert.InDelta(t, (100*0.80+20*0.80)/1_000_000, resp.Usage.CostUSD, 1e-15, "the numeric cost is unchanged")
}
