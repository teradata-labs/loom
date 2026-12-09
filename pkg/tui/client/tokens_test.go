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
package client

import (
	"testing"

	"github.com/stretchr/testify/assert"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
)

func TestTurnTokens_CountsPromptCache(t *testing.T) {
	tests := []struct {
		name      string
		cost      *loomv1.LLMCost
		prompt    int64
		turn      int64
		formatted string
	}{
		{name: "nil", cost: nil, formatted: ""},
		{name: "no cache", cost: &loomv1.LLMCost{InputTokens: 1200, OutputTokens: 34, TotalTokens: 1234},
			prompt: 1200, turn: 1234, formatted: "1,234"},
		// The demo rehearsal's guide turn: $0.04 shown with "Tokens: 93".
		{name: "cache read and write", cost: &loomv1.LLMCost{InputTokens: 3, OutputTokens: 90, TotalTokens: 93,
			CacheReadInputTokens: 8000, CacheCreationInputTokens: 412},
			prompt: 8415, turn: 8505, formatted: "8,505 (8,000 cache read, 412 cache write)"},
		{name: "cache read only", cost: &loomv1.LLMCost{InputTokens: 5, OutputTokens: 5, CacheReadInputTokens: 1000},
			prompt: 1005, turn: 1010, formatted: "1,010 (1,000 cache read)"},
		{name: "cache write only", cost: &loomv1.LLMCost{InputTokens: 5, OutputTokens: 5, CacheCreationInputTokens: 2000000},
			prompt: 2000005, turn: 2000010, formatted: "2,000,010 (2,000,000 cache write)"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.prompt, PromptTokens(tt.cost))
			assert.Equal(t, tt.turn, TurnTokens(tt.cost))
			assert.Equal(t, tt.formatted, FormatTurnTokens(tt.cost))
		})
	}
}

func TestGroupDigits(t *testing.T) {
	for in, want := range map[int64]string{0: "0", 7: "7", 999: "999", 1000: "1,000", 123456: "123,456", -1234: "-1,234"} {
		assert.Equal(t, want, groupDigits(in), "%d", in)
	}
}
