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

	llmtypes "github.com/teradata-labs/loom/pkg/llm/types"
)

// A rate the catalog lists is published and not flagged. A model id the
// catalog does not list falls back to the client's own table: a tier average
// is an estimated rate (flagged estimated and unpriced), and the default for an
// unknown model is a substitute (flagged estimated and unpriced). The numeric
// cost is unchanged in every case.
func TestCostRateProvenanceByModel(t *testing.T) {
	const usage = `{"promptTokenCount":100,"candidatesTokenCount":20,"totalTokenCount":120}`
	tests := []struct {
		model     string
		estimated bool
		unpriced  bool
	}{
		{"gemini-3-pro-preview", false, false}, // catalog: published
		{"gemini-2.5-pro", false, false},       // catalog: published
		{"gemini-2.5-flash", false, false},     // catalog: published
		{"gemini-3-pro", true, true},           // not in catalog: tier average, estimated
		{"no-such-model-738", true, true},      // not in catalog: default, substitute
	}
	for _, tt := range tests {
		t.Run(tt.model, func(t *testing.T) {
			c := geminiClient(t, "application/json", geminiBody(usage), tt.model)
			resp, err := c.Chat(context.Background(), []llmtypes.Message{{Role: "user", Content: "hi"}}, nil)
			require.NoError(t, err)
			assert.InDelta(t, c.calculateCost(100, 20), resp.Usage.CostUSD, 1e-15, "CostUSD is unchanged")
			if tt.unpriced {
				assert.Equal(t, true, resp.Metadata["llm.cost_unpriced"])
			} else {
				assert.NotContains(t, resp.Metadata, "llm.cost_unpriced")
			}
			if tt.estimated {
				assert.Equal(t, true, resp.Metadata["llm.cost_estimated"])
			} else {
				assert.NotContains(t, resp.Metadata, "llm.cost_estimated")
			}
		})
	}
}
