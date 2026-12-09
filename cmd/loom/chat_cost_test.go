// Copyright 2026 Teradata
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package main

import (
	"testing"

	"github.com/stretchr/testify/assert"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
)

// The demo rehearsal's `loom chat` printed "Tokens: 93" next to $0.04: the
// line read total_tokens, which leaves out the prompt-cache buckets.
func TestCostLine_CountsPromptCache(t *testing.T) {
	cached := &loomv1.LLMCost{InputTokens: 3, OutputTokens: 90, TotalTokens: 93,
		CacheReadInputTokens: 8000, CacheCreationInputTokens: 412}
	assert.Equal(t, "[Cost: $0.040000 | Tokens: 8,505 (8,000 cache read, 412 cache write)]",
		costLine(0.04, false, cached))
	assert.Equal(t, "[Cost: $0.010000* | Tokens: 110] (* includes an estimate: a model had no published price)",
		costLine(0.01, true, &loomv1.LLMCost{InputTokens: 100, OutputTokens: 10, TotalTokens: 110}))
	assert.Empty(t, costLine(0.5, false, nil), "no tokens reported, no line")
}
