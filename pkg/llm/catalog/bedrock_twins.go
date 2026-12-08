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
	"google.golang.org/protobuf/proto"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
)

// bedrockClaudeTwin names a Bedrock inference-profile ID and the first-party
// Anthropic row it serves. Bedrock bills Claude at the first-party card (the
// regional premium is applied separately by BedrockEndpointMultiplier), and the
// context window and output cap are the model's own, so the row is derived
// from its twin rather than copied by hand: the numbers cannot drift.
type bedrockClaudeTwin struct {
	id         string // Bedrock inference-profile ID, as `aws bedrock list-inference-profiles` reports it
	firstParty string // Id of the "anthropic" row it serves
}

// bedrockClaudeTwins lists Bedrock profiles that are not hand-written rows in
// BuildCatalog. Checked against `aws bedrock list-inference-profiles` in
// us-west-2 on 2026-12-08. Profiles whose model has no first-party row yet
// (claude-fable-5-2, claude-opus-4-8, claude-sonnet-5-5, claude-haiku-5-5) are
// left out on purpose: a row needs the model's real context window and price,
// and pricing still resolves for them through ClaudeFamilyPricing.
var bedrockClaudeTwins = []bedrockClaudeTwin{
	{id: "global.anthropic.claude-fable-5-1", firstParty: "claude-fable-5-1"},
	{id: "us.anthropic.claude-fable-5-1", firstParty: "claude-fable-5-1"},
	{id: "global.anthropic.claude-opus-5-5", firstParty: "claude-opus-5-5"},
	{id: "us.anthropic.claude-opus-5-5", firstParty: "claude-opus-5-5"},
	{id: "global.anthropic.claude-opus-4-7", firstParty: "claude-opus-4-7"},
	{id: "us.anthropic.claude-opus-4-7", firstParty: "claude-opus-4-7"},
	{id: "global.anthropic.claude-opus-4-6-v1", firstParty: "claude-opus-4-6"},
	{id: "global.anthropic.claude-sonnet-4-6", firstParty: "claude-sonnet-4-6"},
	{id: "us.anthropic.claude-sonnet-4-6", firstParty: "claude-sonnet-4-6"},
	{id: "global.anthropic.claude-opus-4-5-20251101-v1:0", firstParty: "claude-opus-4-5-20251101"},
	{id: "global.anthropic.claude-sonnet-4-5-20250929-v1:0", firstParty: "claude-sonnet-4-5-20250929"},
	{id: "global.anthropic.claude-haiku-4-5-20251001-v1:0", firstParty: "claude-haiku-4-5-20251001"},
}

// bedrockClaudeTwinRows derives one "bedrock" row per entry in
// bedrockClaudeTwins from the given first-party rows. An entry whose twin is
// missing is skipped (TestBedrockClaudeTwins fails on it, so it cannot ship).
func bedrockClaudeTwinRows(firstParty []*loomv1.ModelInfo) []*loomv1.ModelInfo {
	byID := make(map[string]*loomv1.ModelInfo, len(firstParty))
	for _, m := range firstParty {
		byID[m.GetId()] = m
	}
	rows := make([]*loomv1.ModelInfo, 0, len(bedrockClaudeTwins))
	for _, tw := range bedrockClaudeTwins {
		src, ok := byID[tw.firstParty]
		if !ok {
			continue
		}
		row := proto.Clone(src).(*loomv1.ModelInfo)
		row.Id = tw.id
		row.Provider = "bedrock"
		row.ShowInDropdown = false
		if isGlobalBedrockProfile(tw.id) {
			row.Name = src.GetName() + " (Bedrock, global)"
		} else {
			row.Name = src.GetName() + " (Bedrock)"
		}
		rows = append(rows, row)
	}
	return rows
}

func isGlobalBedrockProfile(id string) bool {
	const prefix = "global."
	return len(id) >= len(prefix) && id[:len(prefix)] == prefix
}
