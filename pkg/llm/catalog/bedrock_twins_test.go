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

package catalog

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Every twin must resolve to a first-party row, add an ID the hand-written
// Bedrock rows don't already have, and appear exactly once in the catalog.
func TestBedrockClaudeTwins(t *testing.T) {
	cat := BuildCatalog()
	firstParty := map[string]bool{}
	for _, m := range cat["anthropic"] {
		firstParty[m.GetId()] = true
	}
	seen := map[string]int{}
	for _, m := range cat["bedrock"] {
		seen[m.GetId()]++
	}
	for _, tw := range bedrockClaudeTwins {
		assert.True(t, firstParty[tw.firstParty], "%s: twin %q is not an anthropic row", tw.id, tw.firstParty)
		assert.Equal(t, 1, seen[tw.id], "%s must appear exactly once in the bedrock catalog", tw.id)
	}
	for id, n := range seen {
		assert.Equal(t, 1, n, "bedrock catalog lists %s %d times", id, n)
	}
}

func TestBedrockClaudeTwins_MatchFirstParty(t *testing.T) {
	tests := []struct {
		id, firstParty, wantName string
	}{
		{"global.anthropic.claude-opus-5-5", "claude-opus-5-5", "Claude Opus 5.5 (Bedrock, global)"},
		{"us.anthropic.claude-opus-5-5", "claude-opus-5-5", "Claude Opus 5.5 (Bedrock)"},
		{"global.anthropic.claude-haiku-4-5-20251001-v1:0", "claude-haiku-4-5-20251001", "Claude Haiku 4.5 (Bedrock, global)"},
	}
	for _, tt := range tests {
		t.Run(tt.id, func(t *testing.T) {
			got := Lookup("bedrock", tt.id)
			want := Lookup("anthropic", tt.firstParty)
			require.NotNil(t, got, "bedrock lookup")
			require.NotNil(t, want, "first-party lookup")
			assert.Equal(t, tt.wantName, got.GetName())
			assert.Equal(t, "bedrock", got.GetProvider())
			assert.Equal(t, want.GetContextWindow(), got.GetContextWindow())
			assert.Equal(t, want.GetMaxOutputTokens(), got.GetMaxOutputTokens())
			assert.Equal(t, want.GetCostPer_1MInputUsd(), got.GetCostPer_1MInputUsd())
			assert.Equal(t, want.GetCostPer_1MOutputUsd(), got.GetCostPer_1MOutputUsd())
			assert.Equal(t, want.GetIsReasoning(), got.GetIsReasoning())
			assert.False(t, got.GetShowInDropdown())
		})
	}
}

// Adding the row must not change what a call costs: before it existed the
// price came from ClaudeFamilyPricing, and the two must agree.
func TestBedrockClaudeTwins_PricingUnchanged(t *testing.T) {
	for _, tw := range bedrockClaudeTwins {
		in, out, ok := RequestPricing("bedrock", tw.id, 1000)
		require.True(t, ok, tw.id)
		famIn, famOut, famOK := ClaudeFamilyPricing(tw.id)
		require.True(t, famOK, tw.id)
		assert.InDelta(t, famIn, in, 1e-9, "%s input price", tw.id)
		assert.InDelta(t, famOut, out, 1e-9, "%s output price", tw.id)
	}
}

func TestDisplayNameAndSupportsVision(t *testing.T) {
	tests := []struct {
		name, provider, model, wantName string
		wantVision, wantKnown           bool
	}{
		{"bedrock opus 5.5", "bedrock", "global.anthropic.claude-opus-5-5", "Claude Opus 5.5 (Bedrock, global)", true, true},
		{"first-party", "anthropic", "claude-opus-5-5", "Claude Opus 5.5", true, true},
		{"uncatalogued", "bedrock", "global.anthropic.claude-sonnet-5-5", "", false, false},
		{"empty", "", "", "", false, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.wantName, DisplayName(tt.provider, tt.model))
			v, k := SupportsVision(tt.provider, tt.model)
			assert.Equal(t, tt.wantVision, v)
			assert.Equal(t, tt.wantKnown, k)
		})
	}
}

func TestLabel(t *testing.T) {
	assert.Equal(t, "Claude Opus 5.5 (Bedrock, global)", Label("bedrock", "global.anthropic.claude-opus-5-5"))
	assert.Equal(t, "bedrock/global.anthropic.claude-sonnet-5-5", Label("bedrock", "global.anthropic.claude-sonnet-5-5"))
	assert.Equal(t, "some-model", Label("", "some-model"))
	assert.Equal(t, "", Label("", ""))
}
