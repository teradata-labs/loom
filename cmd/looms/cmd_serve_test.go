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
package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/agent"
	"github.com/teradata-labs/loom/pkg/fabric"
	"github.com/teradata-labs/loom/pkg/llm/litellm"
	llmtypes "github.com/teradata-labs/loom/pkg/llm/types"
	"github.com/teradata-labs/loom/pkg/shuttle"
	"go.uber.org/zap"
)

func TestResolveBedrockCredentialsProfileIgnoresAmbientCredentials(t *testing.T) {
	t.Setenv("AWS_ACCESS_KEY_ID", "ambient-access")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "ambient-secret")
	t.Setenv("AWS_SESSION_TOKEN", "ambient-session")

	accessKeyID, secretAccessKey, sessionToken := resolveBedrockCredentials(LLMConfig{BedrockProfile: "selected-profile"})
	require.Empty(t, accessKeyID)
	require.Empty(t, secretAccessKey)
	require.Empty(t, sessionToken)
}

func TestResolveBedrockCredentialsPreservesExplicitCredentials(t *testing.T) {
	t.Setenv("BEDROCK_ACCESS", "explicit$access")
	t.Setenv("AWS_SESSION_TOKEN", "ambient-session")

	accessKeyID, secretAccessKey, sessionToken := resolveBedrockCredentials(LLMConfig{
		BedrockAccessKeyID:     "${BEDROCK_ACCESS}",
		BedrockSecretAccessKey: "explicit-secret",
	})
	require.Equal(t, "explicit$access", accessKeyID)
	require.Equal(t, "explicit-secret", secretAccessKey)
	require.Empty(t, sessionToken)
}

func TestServeLiteLLMConstructorsExpandEnvironment(t *testing.T) {
	receivedHeaders := make(chan http.Header, 2)
	receivedModels := make(chan string, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Model string `json:"model"`
		}
		require.NoError(t, json.NewDecoder(r.Body).Decode(&request))
		receivedHeaders <- r.Header.Clone()
		receivedModels <- request.Model
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"choices": []map[string]interface{}{{
				"message":       map[string]string{"role": "assistant", "content": "ok"},
				"finish_reason": "stop",
			}},
		})
	}))
	defer server.Close()
	t.Setenv("SERVE_LITELLM_URL", server.URL)
	t.Setenv("SERVE_LITELLM_TOKEN", "expanded-token")
	t.Setenv("SERVE_LITELLM_MODEL", "expanded-model")

	tests := []struct {
		name   string
		create func() (interface{}, error)
	}{
		{
			name: "static server config",
			create: func() (interface{}, error) {
				return createProviderWithRateLimit(LLMConfig{
					Provider:            "litellm",
					LiteLLMEndpoint:     "${SERVE_LITELLM_URL}",
					LiteLLMExtraHeaders: map[string]string{"X-Tenant": "${SERVE_LITELLM_TOKEN}"},
					LiteLLMModel:        "${SERVE_LITELLM_MODEL}",
					RateLimit:           LLMRateLimitConfig{Disabled: true},
				}, zap.NewNop())
			},
		},
		{
			name: "proto agent config",
			create: func() (interface{}, error) {
				return createLLMProviderFromProtoConfig(
					&loomv1.LLMConfig{Provider: "litellm"},
					&Config{LLM: LLMConfig{
						LiteLLMEndpoint:     "${SERVE_LITELLM_URL}",
						LiteLLMExtraHeaders: map[string]string{"X-Tenant": "${SERVE_LITELLM_TOKEN}"},
						LiteLLMModel:        "${SERVE_LITELLM_MODEL}",
					}},
					zap.NewNop(),
				)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			raw, err := tt.create()
			require.NoError(t, err)
			client, ok := raw.(*litellm.Client)
			require.True(t, ok)
			response, err := client.Chat(context.Background(), []llmtypes.Message{{Role: "user", Content: "ping"}}, nil)
			require.NoError(t, err)
			assert.Equal(t, "ok", response.Content)
			assert.Equal(t, "expanded-token", (<-receivedHeaders).Get("X-Tenant"))
			assert.Equal(t, "expanded-model", <-receivedModels)
		})
	}
}

func TestInitializeMCPManager(t *testing.T) {
	// Skip these tests - they require real MCP server binaries and are integration tests
	t.Skip("Integration test - requires real MCP server binaries. " +
		"These tests try to start actual MCP processes which hang if binaries don't exist. " +
		"Run manually with real MCP servers for integration testing.")

	tests := []struct {
		name          string
		config        *Config
		wantErr       bool
		wantServerCnt int
	}{
		{
			name: "no servers configured",
			config: &Config{
				MCP: MCPConfig{
					Servers: map[string]MCPServerConfig{},
				},
			},
			wantErr:       false,
			wantServerCnt: 0,
		},
		{
			name: "nil servers map",
			config: &Config{
				MCP: MCPConfig{
					Servers: nil,
				},
			},
			wantErr:       false,
			wantServerCnt: 0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			logger := zap.NewNop()
			manager, err := initializeMCPManager(tt.config, logger)

			if tt.wantErr {
				require.Error(t, err)
				return
			}

			require.NoError(t, err)
			require.NotNil(t, manager)
			// Verify correct number of servers via ServerNames()
			serverNames := manager.GetManager().ServerNames()
			assert.Equal(t, tt.wantServerCnt, len(serverNames))

			// Verify each server is tracked
			for serverName := range tt.config.MCP.Servers {
				found := false
				for _, name := range serverNames {
					if name == serverName {
						found = true
						break
					}
				}
				assert.True(t, found, "Server %s should be tracked", serverName)
			}
		})
	}
}

func TestInitializeMCPManager_LogsServerInfo(t *testing.T) {
	// Skip - integration test requiring real MCP server binaries
	t.Skip("Integration test - requires real MCP server binaries")
}

func TestInitializeMCPManager_HandlesNilLogger(t *testing.T) {
	// Skip - integration test requiring real MCP server binaries
	t.Skip("Integration test - requires real MCP server binaries")
}

func TestExpandMCPHeaders(t *testing.T) {
	t.Setenv("MCP_TOKEN", "secret$value")

	tests := []struct {
		name   string
		input  map[string]string
		expect map[string]string
	}{
		{name: "nil map", input: nil, expect: nil},
		{name: "empty map", input: map[string]string{}, expect: map[string]string{}},
		{
			name:   "placeholder expanded once",
			input:  map[string]string{"Authorization": "Bearer ${MCP_TOKEN}"},
			expect: map[string]string{"Authorization": "Bearer secret$value"},
		},
		{
			name:   "unset placeholder is preserved",
			input:  map[string]string{"X-Key": "${UNSET_VAR_12345}"},
			expect: map[string]string{"X-Key": "${UNSET_VAR_12345}"},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			assert.Equal(t, test.expect, expandMCPHeaders(test.input))
		})
	}
}

// behavior.parallel_read_tools reaches the agent.Config both serve paths
// (startup and hot reload) build through serveAgentConfig.
func TestServeAgentConfig_ParallelReadTools(t *testing.T) {
	build := func(behavior string) *loomv1.AgentConfig {
		cfg, err := agent.LoadConfigFromString(`
agent:
  name: serve_parallel
  llm:
    provider: anthropic
    model: claude-3-5-sonnet-20241022
  behavior:
    max_turns: 7
` + behavior)
		require.NoError(t, err)
		return cfg
	}

	on := serveAgentConfig(build("    parallel_read_tools: true\n"), false)
	assert.True(t, on.ParallelReadTools)
	assert.Equal(t, 7, on.MaxTurns)
	assert.Equal(t, 50, on.MaxToolExecutions)
	assert.False(t, serveAgentConfig(build(""), false).ParallelReadTools)
	assert.False(t, serveAgentConfig(build("    parallel_read_tools: false\n"), false).ParallelReadTools)
}

// An agent registered with no max_tokens sends the server's llm.max_tokens, so
// that is its reply reservation, not the model's listed output size; one that
// names a provider and sets its own reserves its own.
func TestServeAgentConfig_ReservesTheMaxTokensItsClientSends(t *testing.T) {
	build := func(maxTokens int32) *loomv1.AgentConfig {
		return &loomv1.AgentConfig{Name: "reserve", Llm: &loomv1.LLMConfig{
			Provider: "anthropic", Model: "claude-sonnet-4-5-20250929", MaxTokens: maxTokens,
		}}
	}
	reserved := func(maxTokens int32) int {
		return serveAgentConfig(agent.WithServerMaxTokens(build(maxTokens), 4096), false).ReservedOutputTokens
	}
	assert.Equal(t, 4096, reserved(0))
	assert.Equal(t, 16000, reserved(16000))
}

func TestServeAgentConfig_RuntimeConfigParity(t *testing.T) {
	skillsDir := t.TempDir()
	cfgProto, err := agent.LoadConfigFromString(`
agent:
  name: serve_parity
  description: Serve runtime config parity test
  system_prompt: Verify concrete runtime fields.
  rom: TD
  llm:
    provider: anthropic
    model: claude-3-5-sonnet-20241022
    max_tokens: 4096
    max_context_tokens: 180000
    reserved_output_tokens: 8192
  behavior:
    max_iterations: 18
    max_turns: 14
    max_tool_executions: 35
    output_token_cb_threshold: 6
    enable_self_healing: false
    tool_change_note: true
    patterns:
      enabled: true
      min_confidence: 0.8
      max_patterns_per_turn: 4
      enable_tracking: true
      use_llm_classifier: true
    skills:
      enabled: true
      disabled_skills:
        - alpha
      skills_dir: ` + filepath.ToSlash(skillsDir) + `
`)
	require.NoError(t, err)

	serveCfg := serveAgentConfig(cfgProto, true)
	defaults := agent.DefaultConfig()

	assert.Equal(t, "serve_parity", serveCfg.Name)
	assert.Equal(t, "Serve runtime config parity test", serveCfg.Description)
	assert.Equal(t, "Verify concrete runtime fields.", serveCfg.SystemPrompt)
	assert.Equal(t, "TD", serveCfg.Rom)
	assert.True(t, serveCfg.EnableTracing)
	assert.Equal(t, defaults.Retry, serveCfg.Retry)
	assert.True(t, serveCfg.Retry.Enabled)
	assert.Equal(t, 18, serveCfg.MaxIterations)
	assert.Equal(t, 14, serveCfg.MaxTurns)
	assert.Equal(t, 35, serveCfg.MaxToolExecutions)
	assert.Equal(t, 6, serveCfg.OutputTokenCBThreshold)
	assert.False(t, serveCfg.EnableSelfHealing)
	assert.True(t, serveCfg.ToolChangeNote)
	require.NotNil(t, serveCfg.PatternConfig)
	assert.True(t, serveCfg.PatternConfig.Enabled)
	assert.InDelta(t, 0.8, serveCfg.PatternConfig.MinConfidence, 0.0001)
	assert.Equal(t, 4, serveCfg.PatternConfig.MaxPatternsPerTurn)
	assert.True(t, serveCfg.PatternConfig.EnableTracking)
	assert.True(t, serveCfg.PatternConfig.UseLLMClassifier)
	require.NotNil(t, serveCfg.SkillsConfig)
	assert.True(t, serveCfg.SkillsConfig.Enabled)
	assert.Equal(t, []string{"alpha"}, serveCfg.SkillsConfig.DisabledSkills) //nolint:staticcheck // SA1019: verify legacy disabled_skills round-trip
	assert.Equal(t, filepath.ToSlash(skillsDir), serveCfg.SkillsConfig.SkillsDir)
	assert.Equal(t, 180000, serveCfg.MaxContextTokens)
	assert.Equal(t, agent.EffectiveOutputReservation("anthropic", "claude-3-5-sonnet-20241022", 4096, 8192, 180000), serveCfg.ReservedOutputTokens)
}

// With the default config (tools.permissions.yolo) serve attaches an admission
// chain holding only the permission hook. That chain is order-independent, so
// it does not force parallel_read_tools back to sequential dispatch.
func TestServeDefaultAdmissionChain_OrderIndependent(t *testing.T) {
	viper.Reset()
	cfgPath := filepath.Join(t.TempDir(), "looms.yaml")
	require.NoError(t, os.WriteFile(cfgPath, []byte("server:\n  port: 60051\n"), 0o644))
	config, err := LoadConfig(cfgPath)
	require.NoError(t, err)

	perm := createPermissionChecker(config, zap.NewNop())
	require.NotNil(t, perm, "the yolo default yields a permission checker")
	chain, err := createAdmissionChain(config, shuttle.ChainDeps{Perm: perm}, zap.NewNop())
	require.NoError(t, err)
	require.NotNil(t, chain, "serve attaches a chain by default")
	assert.True(t, chain.OrderIndependent())
}

// openedBackend stands for a backend that the opener returned, so a test
// can tell it from the mock backend the server falls back to.
type openedBackend struct{ mockBackend }

// TestCompressionThenBackend_ResolvesTheBlockBeforeItOpensTheBackend pins the
// order that keeps a skipped agent (start) and a refused reload from leaking
// an execution backend: the memory_compression block is resolved first, and
// a block that does not resolve returns before the backend is opened.
// (Pre-PR review R6: both callers opened the backend and then skipped or
// returned without closing it.)
func TestCompressionThenBackend_ResolvesTheBlockBeforeItOpensTheBackend(t *testing.T) {
	const configDir = "/data/loom"
	// A path that is absolute on every OS: "/etc/loom/pg.yaml" has no drive
	// on Windows, is not absolute there, and is joined to the config dir.
	absBackend := filepath.Join(t.TempDir(), "pg.yaml")
	require.True(t, filepath.IsAbs(absBackend), "precondition: the path is absolute on this OS")
	badBlock := &loomv1.MemoryCompressionConfig{WarningThresholdPercent: 90, CriticalThresholdPercent: 50}
	goodBlock := &loomv1.MemoryCompressionConfig{WorkloadProfile: loomv1.WorkloadProfile_WORKLOAD_PROFILE_DATA_INTENSIVE}

	tests := []struct {
		name        string
		block       *loomv1.MemoryCompressionConfig
		backendPath string
		openErr     error
		wantErr     string // empty: no error
		wantOpens   []string
		wantProfile string // empty: no profile
		wantMock    bool   // the returned backend is the mock backend
	}{
		{
			name:        "a block that does not resolve opens nothing",
			block:       badBlock,
			backendPath: "backends/pg.yaml",
			wantErr:     "memory_compression",
		},
		{
			name:        "a valid block, then the backend (relative path)",
			block:       goodBlock,
			backendPath: "backends/pg.yaml",
			wantOpens:   []string{filepath.Join(configDir, "backends/pg.yaml")},
			wantProfile: "data_intensive",
		},
		{
			name:        "no block, an absolute backend path",
			backendPath: absBackend,
			wantOpens:   []string{absBackend},
		},
		{
			name:     "no backend_path uses the mock backend",
			block:    goodBlock,
			wantMock: true, wantProfile: "data_intensive",
		},
		{
			name:        "a backend that fails to load falls back to the mock backend",
			backendPath: "backends/missing.yaml",
			openErr:     errors.New("no such file"),
			wantOpens:   []string{filepath.Join(configDir, "backends/missing.yaml")},
			wantMock:    true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := &loomv1.AgentConfig{Name: "ordered", Memory: &loomv1.MemoryConfig{MemoryCompression: tt.block}}
			if tt.backendPath != "" {
				cfg.Metadata = map[string]string{"backend_path": tt.backendPath}
			}
			opened := &openedBackend{}
			var opens []string
			open := func(path string) (fabric.ExecutionBackend, error) {
				opens = append(opens, path)
				if tt.openErr != nil {
					return nil, tt.openErr
				}
				return opened, nil
			}

			profile, backend, err := compressionThenBackend(cfg, configDir, open, zap.NewNop())

			assert.Equal(t, tt.wantOpens, opens, "the backend files that were opened")
			if tt.wantErr != "" {
				require.Error(t, err, "a block that does not resolve must fail")
				assert.Contains(t, err.Error(), tt.wantErr, "the error must name the block")
				assert.Nil(t, backend, "no backend is returned, so the caller has nothing to close")
				assert.Nil(t, profile, "no profile is returned")
				return
			}
			require.NoError(t, err, "a config with a valid block must not fail")
			if tt.wantProfile == "" {
				assert.Nil(t, profile, "a config with no block has no profile")
			} else {
				require.NotNil(t, profile, "the resolved profile is returned")
				assert.Equal(t, tt.wantProfile, profile.Name, "the resolved profile")
			}
			if tt.wantMock {
				assert.IsType(t, &mockBackend{}, backend, "the mock backend is used")
			} else {
				assert.Same(t, opened, backend, "the opened backend is returned")
			}
		})
	}
}
