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

package server

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/agent"
)

// A server with no registry builds an agent from the request's config. The
// config must reach the agent: before, only the name, description, system
// prompt, ROM and metadata did, the behavior and memory keys were dropped,
// and the RPC answered success all the same.
func TestCreateAgentFromConfig_NoRegistry_TheConfigReachesTheAgent(t *testing.T) {
	defaults := agent.DefaultConfig()
	tests := []struct {
		name            string
		config          *loomv1.AgentConfig
		wantMaxTurns    int
		wantMaxTools    int
		wantFoldOff     bool
		wantWindow      int
		wantSelfHealing bool
	}{
		{
			name: "the fold switch and the limits are set",
			config: &loomv1.AgentConfig{
				Name:         "direct-set",
				Description:  "built with no registry",
				SystemPrompt: "Answer the question.",
				Rom:          "TD",
				Metadata:     map[string]string{"team": "data", "_enable_self_healing": "false"},
				Llm:          &loomv1.LLMConfig{MaxContextTokens: 64000},
				Behavior:     &loomv1.BehaviorConfig{MaxTurns: 3, MaxToolExecutions: 7, MaxIterations: 4},
				Memory: &loomv1.MemoryConfig{Type: "memory", MemoryCompression: &loomv1.MemoryCompressionConfig{
					DisableAutoFold: true,
				}},
			},
			wantMaxTurns: 3, wantMaxTools: 7, wantFoldOff: true, wantWindow: 64000, wantSelfHealing: false,
		},
		{
			name:         "nothing set: the defaults, and the fold on",
			config:       &loomv1.AgentConfig{Name: "direct-default"},
			wantMaxTurns: defaults.MaxTurns, wantMaxTools: defaults.MaxToolExecutions, wantFoldOff: false, wantWindow: 0, wantSelfHealing: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := newTestMultiAgentServer(t) // no registry
			require.Nil(t, srv.registry, "the fixture has a registry; the test must take the direct path")

			info, err := srv.CreateAgentFromConfig(context.Background(), &loomv1.CreateAgentRequest{Config: tt.config})
			require.NoError(t, err, "CreateAgentFromConfig failed")
			ag, _, err := srv.getAgent(info.GetId())
			require.NoError(t, err, "the created agent is not on the server")
			cfg := ag.GetConfig()

			assert.Equal(t, tt.wantMaxTurns, cfg.MaxTurns, "behavior.max_turns on the agent")
			assert.Equal(t, tt.wantMaxTools, cfg.MaxToolExecutions, "behavior.max_tool_executions on the agent")
			assert.Equal(t, tt.wantFoldOff, cfg.DisableAutoFold, "memory_compression.disable_auto_fold on the agent")
			assert.Equal(t, tt.wantWindow, cfg.MaxContextTokens, "llm.max_context_tokens on the agent")
			assert.Equal(t, tt.wantSelfHealing, cfg.EnableSelfHealing, "the self-healing switch on the agent")

			// What the path carried before, it still carries.
			assert.Equal(t, tt.config.Name, cfg.Name, "name")
			assert.Equal(t, tt.config.Description, cfg.Description, "description")
			assert.Equal(t, tt.config.SystemPrompt, cfg.SystemPrompt, "system prompt")
			assert.Equal(t, tt.config.Rom, cfg.Rom, "ROM")
			assert.Equal(t, tt.config.Metadata["team"], cfg.Metadata["team"], "metadata")
			assert.Equal(t, defaults.SystemPromptKey, cfg.SystemPromptKey, "the default system prompt key")
			assert.Equal(t, defaults.Retry, cfg.Retry, "the default LLM retry settings")
		})
	}
}

// ReloadAgent with a config, on a server with no registry, builds the
// replacement the same way: the new limits and the switch reach it.
func TestReloadAgent_NoRegistry_TheConfigReachesTheAgent(t *testing.T) {
	srv := newTestMultiAgentServer(t)
	require.Nil(t, srv.registry, "the fixture has a registry; the test must take the direct path")
	ctx := context.Background()

	info, err := srv.CreateAgentFromConfig(ctx, &loomv1.CreateAgentRequest{Config: &loomv1.AgentConfig{Name: "direct-reload"}})
	require.NoError(t, err, "CreateAgentFromConfig failed")
	ag, _, err := srv.getAgent(info.GetId())
	require.NoError(t, err, "the created agent is not on the server")
	require.False(t, ag.GetConfig().DisableAutoFold, "the agent started with the fold off")

	_, err = srv.ReloadAgent(ctx, &loomv1.ReloadAgentRequest{AgentId: info.GetId(), Config: &loomv1.AgentConfig{
		Name:     "direct-reload",
		Behavior: &loomv1.BehaviorConfig{MaxTurns: 5},
		Memory: &loomv1.MemoryConfig{Type: "memory", MemoryCompression: &loomv1.MemoryCompressionConfig{
			DisableAutoFold: true,
		}},
	}})
	require.NoError(t, err, "ReloadAgent failed")
	reloaded, _, err := srv.getAgent(info.GetId())
	require.NoError(t, err, "the reloaded agent is not on the server")
	require.NotSame(t, ag, reloaded, "the reload did not build a new agent")
	cfg := reloaded.GetConfig()
	assert.Equal(t, 5, cfg.MaxTurns, "behavior.max_turns on the reloaded agent")
	assert.True(t, cfg.DisableAutoFold, "memory_compression.disable_auto_fold on the reloaded agent")
	assert.Equal(t, "direct-reload", cfg.Name, "name of the reloaded agent")
}
