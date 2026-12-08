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

package chat

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/teradata-labs/loom/internal/tui/components/chat/sidebar"
)

func TestFindAgentAndCurrentAgentModel(t *testing.T) {
	agents := []sidebar.AgentInfo{
		{ID: "82814143-51d4-4654-8de1-ff41dae676a8", Name: "weaver", ModelInfo: "Claude Opus 5.5 (Bedrock, global)", Provider: "bedrock", Model: "global.anthropic.claude-opus-5-5"},
		{ID: "daa0176f-f382-471d-adb4-78de00163a16", Name: "td-analyst", ModelInfo: "bedrock/some-new-model"},
	}
	tests := []struct {
		name, current, wantLabel string
		wantFound                bool
	}{
		{"by name (--thread weaver)", "weaver", "Claude Opus 5.5 (Bedrock, global)", true},
		{"by id", "daa0176f-f382-471d-adb4-78de00163a16", "bedrock/some-new-model", true},
		{"unknown agent", "guide", "", false},
		{"no agent yet", "", "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ag, ok := findAgent(agents, tt.current)
			assert.Equal(t, tt.wantFound, ok)
			assert.Equal(t, tt.wantLabel, ag.ModelInfo)
			assert.Equal(t, tt.wantLabel, currentAgentModel(agents, tt.current))
		})
	}
}
