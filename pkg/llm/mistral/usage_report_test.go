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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/teradata-labs/loom/pkg/llm"
	llmtypes "github.com/teradata-labs/loom/pkg/llm/types"
)

// The wrapped OpenAI-compatible stream reports completion_tokens and
// prompt_tokens without total_tokens; its chunk-count fallback puts 1 in
// types.Usage.OutputTokens. Mistral recomputes the cost from that figure, so
// the cost is flagged unpriced, and the reported output stays in the metadata.
func TestStreamReportedOutputWithoutTotalCostIsUnpriced(t *testing.T) {
	stream := "data: {\"id\":\"1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"a\"},\"finish_reason\":\"stop\"}]}\n\n" +
		"data: {\"id\":\"1\",\"choices\":[],\"usage\":{\"prompt_tokens\":9,\"completion_tokens\":4}}\n\n" +
		"data: [DONE]\n\n"
	c := mistralClient(t, "text/event-stream", stream, "mistral-large-latest")
	resp, err := c.ChatStream(context.Background(), []llmtypes.Message{{Role: "user", Content: "hi"}}, nil, func(string) {})
	require.NoError(t, err)

	v, ok := llm.ReportedUsageValue(resp.Usage, resp.Metadata, llm.UsageOutput)
	assert.True(t, ok)
	assert.Equal(t, 4, v, "the reported output")
	assert.Equal(t, 1, resp.Usage.OutputTokens, "types.Usage keeps the chunk-count fallback")
	assert.InDelta(t, c.calculateCost(fullPromptTokens(resp.Usage), resp.Usage.OutputTokens), resp.Usage.CostUSD, 1e-15)
	assert.Equal(t, true, resp.Metadata[llm.MetadataCostUnpriced], "the cost was computed from the fallback output")
	assert.Nil(t, resp.Metadata[llm.MetadataCostEstimated])
}
