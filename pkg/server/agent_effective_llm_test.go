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

package server

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
)

func TestSetEffectiveLLM(t *testing.T) {
	tests := []struct {
		name, provider, model, wantDisplay string
	}{
		{"catalogued bedrock profile", "bedrock", "global.anthropic.claude-opus-5-5", "Claude Opus 5.5 (Bedrock, global)"},
		{"catalogued first-party model", "anthropic", "claude-opus-5-5", "Claude Opus 5.5"},
		{"azureopenai spelling is normalized", "azureopenai", "gpt-4o", ""},
		{"model not in the catalog", "bedrock", "global.anthropic.claude-sonnet-5-5", ""},
		{"no llm", "", "", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			info := &loomv1.AgentInfo{}
			setEffectiveLLM(info, tt.provider, tt.model)
			assert.Equal(t, tt.provider, info.GetEffectiveLlmProvider())
			assert.Equal(t, tt.model, info.GetEffectiveLlmModel())
			assert.Equal(t, tt.wantDisplay, info.GetEffectiveLlmDisplayName())
		})
	}
}

// An agent whose YAML sets no llm block inherits the server default; the
// effective fields must still name that model so clients can show it.
func TestListAgents_ReportsEffectiveLLMForInheritedModel(t *testing.T) {
	srv := newTestMultiAgentServer(t)
	resp, err := srv.ListAgents(context.Background(), &loomv1.ListAgentsRequest{})
	require.NoError(t, err)
	require.NotEmpty(t, resp.GetAgents())
	for _, a := range resp.GetAgents() {
		assert.Equal(t, "mock-llm", a.GetEffectiveLlmProvider(), a.GetName())
		assert.Equal(t, "mock-model", a.GetEffectiveLlmModel(), a.GetName())
		assert.Empty(t, a.GetConfig().GetLlm().GetModel(), "config.llm stays as configured")
	}
}
