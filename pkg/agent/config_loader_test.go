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
package agent

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
)

func TestLoadAgentConfig(t *testing.T) {
	tests := []struct {
		name        string
		yamlContent string
		wantErr     bool
		errContains string
		validate    func(*testing.T, interface{})
	}{
		{
			name: "valid minimal config",
			yamlContent: `
agent:
  name: test_agent
  llm:
    provider: anthropic
    model: claude-3-5-sonnet-20241022
`,
			wantErr: false,
			validate: func(t *testing.T, v interface{}) {
				config := v.(*loomv1.AgentConfig)
				assert.Equal(t, "test_agent", config.Name)
				assert.Equal(t, "anthropic", config.Llm.Provider)
				assert.Equal(t, "claude-3-5-sonnet-20241022", config.Llm.Model)
				// Check defaults
				assert.Equal(t, int32(4096), config.Llm.MaxTokens)
				// Unset temperature stays 0: the server or provider default applies.
				assert.Equal(t, float32(0), config.Llm.Temperature)
			},
		},
		{
			name: "full config with all fields",
			yamlContent: `
agent:
  name: full_agent
  description: A fully configured agent
  llm:
    provider: bedrock
    model: anthropic.claude-v2
    temperature: 0.5
    max_tokens: 2048
    top_p: 0.9
    top_k: 50
    stop_sequences: ["STOP", "END"]
  system_prompt: You are a helpful assistant
  tools:
    mcp:
      - server: postgres
        tools: [query, schema]
    custom:
      - name: custom_tool
        implementation: /path/to/tool.so
    builtin:
      - calculator
      - web_search
  memory:
    type: sqlite
    path: /tmp/agent.db
    max_history: 100
  behavior:
    max_iterations: 20
    timeout_seconds: 600
    allow_code_execution: true
    allowed_domains:
      - example.com
      - api.example.org
  metadata:
    author: test
    version: "1.0"
`,
			wantErr: false,
			validate: func(t *testing.T, v interface{}) {
				config := v.(*loomv1.AgentConfig)
				assert.Equal(t, "full_agent", config.Name)
				assert.Equal(t, "A fully configured agent", config.Description)
				assert.Equal(t, "bedrock", config.Llm.Provider)
				assert.Equal(t, float32(0.5), config.Llm.Temperature)
				assert.Equal(t, int32(2048), config.Llm.MaxTokens)
				assert.Equal(t, "You are a helpful assistant", config.SystemPrompt)

				// Tools
				require.Len(t, config.Tools.Mcp, 1)
				assert.Equal(t, "postgres", config.Tools.Mcp[0].Server)
				assert.Equal(t, []string{"query", "schema"}, config.Tools.Mcp[0].Tools)

				require.Len(t, config.Tools.Custom, 1)
				assert.Equal(t, "custom_tool", config.Tools.Custom[0].Name)

				assert.Equal(t, []string{"calculator", "web_search"}, config.Tools.Builtin)

				// Memory
				assert.Equal(t, "sqlite", config.Memory.Type)
				assert.Equal(t, "/tmp/agent.db", config.Memory.Path)
				assert.Equal(t, int32(100), config.Memory.MaxHistory)

				// Behavior
				assert.Equal(t, int32(20), config.Behavior.MaxIterations)
				assert.Equal(t, int32(600), config.Behavior.TimeoutSeconds)
				assert.True(t, config.Behavior.AllowCodeExecution)
				assert.Equal(t, []string{"example.com", "api.example.org"}, config.Behavior.AllowedDomains)

				// Metadata
				assert.Equal(t, "test", config.Metadata["author"])
				assert.Equal(t, "1.0", config.Metadata["version"])
			},
		},
		{
			name: "config with environment variables",
			yamlContent: `
agent:
  name: ${AGENT_NAME}
  llm:
    provider: ${LLM_PROVIDER}
    model: ${LLM_MODEL}
`,
			wantErr: false,
			validate: func(t *testing.T, v interface{}) {
				config := v.(*loomv1.AgentConfig)
				assert.Equal(t, "env_test_agent", config.Name)
				assert.Equal(t, "anthropic", config.Llm.Provider)
				assert.Equal(t, "claude-3", config.Llm.Model)
			},
		},
		{
			name: "missing required field - name",
			yamlContent: `
agent:
  llm:
    provider: anthropic
    model: claude-3
`,
			wantErr:     true,
			errContains: "agent name is required",
		},
		{
			name: "missing required field - provider",
			yamlContent: `
agent:
  name: test
  llm:
    model: claude-3
`,
			wantErr:     true,
			errContains: "LLM provider is required",
		},
		{
			name: "missing required field - model",
			yamlContent: `
agent:
  name: test
  llm:
    provider: anthropic
`,
			wantErr:     true,
			errContains: "LLM model is required",
		},
		{
			name: "invalid YAML",
			yamlContent: `
agent:
  name: test
  llm: [invalid
`,
			wantErr:     true,
			errContains: "failed to parse YAML config",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Set up environment variables for the env var test
			if tt.name == "config with environment variables" {
				_ = os.Setenv("AGENT_NAME", "env_test_agent")
				_ = os.Setenv("LLM_PROVIDER", "anthropic")
				_ = os.Setenv("LLM_MODEL", "claude-3")
				defer func() {
					_ = os.Unsetenv("AGENT_NAME")
					_ = os.Unsetenv("LLM_PROVIDER")
					_ = os.Unsetenv("LLM_MODEL")
				}()
			}

			// Create temp file
			tmpDir := t.TempDir()
			configPath := filepath.Join(tmpDir, "agent.yaml")
			err := os.WriteFile(configPath, []byte(tt.yamlContent), 0644)
			require.NoError(t, err)

			// Load config
			config, err := LoadAgentConfig(configPath)

			if tt.wantErr {
				require.Error(t, err)
				if tt.errContains != "" {
					assert.Contains(t, err.Error(), tt.errContains)
				}
				return
			}

			require.NoError(t, err)
			require.NotNil(t, config)

			if tt.validate != nil {
				tt.validate(t, config)
			}
		})
	}
}

func TestValidateAgentConfig(t *testing.T) {
	tests := []struct {
		name        string
		config      *loomv1.AgentConfig
		wantErr     bool
		errContains string
	}{
		{
			name: "valid config",
			config: &loomv1.AgentConfig{
				Name: "test",
				Llm: &loomv1.LLMConfig{
					Provider:    "anthropic",
					Model:       "claude-3",
					Temperature: 0.7,
				},
			},
			wantErr: false,
		},
		{
			name: "missing name",
			config: &loomv1.AgentConfig{
				Llm: &loomv1.LLMConfig{
					Provider: "anthropic",
					Model:    "claude-3",
				},
			},
			wantErr:     true,
			errContains: "agent name is required",
		},
		{
			name: "nil LLM config",
			config: &loomv1.AgentConfig{
				Name: "test",
			},
			// LLM config is now optional - agent will use the provider passed to LoadAgentsFromConfig
			wantErr:     false,
			errContains: "",
		},
		{
			name: "invalid provider",
			config: &loomv1.AgentConfig{
				Name: "test",
				Llm: &loomv1.LLMConfig{
					Provider: "invalid",
					Model:    "model",
				},
			},
			wantErr:     true,
			errContains: "unsupported LLM provider",
		},
		{
			name: "valid providers",
			config: &loomv1.AgentConfig{
				Name: "test",
				Llm: &loomv1.LLMConfig{
					Provider: "bedrock",
					Model:    "model",
				},
			},
			wantErr: false,
		},
		{
			name: "temperature out of range - too low",
			config: &loomv1.AgentConfig{
				Name: "test",
				Llm: &loomv1.LLMConfig{
					Provider:    "anthropic",
					Model:       "model",
					Temperature: -0.1,
				},
			},
			wantErr:     true,
			errContains: "temperature must be between 0 and 1",
		},
		{
			name: "temperature out of range - too high",
			config: &loomv1.AgentConfig{
				Name: "test",
				Llm: &loomv1.LLMConfig{
					Provider:    "anthropic",
					Model:       "model",
					Temperature: 1.1,
				},
			},
			wantErr:     true,
			errContains: "temperature must be between 0 and 1",
		},
		{
			name: "invalid memory type",
			config: &loomv1.AgentConfig{
				Name: "test",
				Llm: &loomv1.LLMConfig{
					Provider: "anthropic",
					Model:    "model",
				},
				Memory: &loomv1.MemoryConfig{
					Type: "invalid",
				},
			},
			wantErr:     true,
			errContains: "unsupported memory type",
		},
		{
			name: "valid memory types",
			config: &loomv1.AgentConfig{
				Name: "test",
				Llm: &loomv1.LLMConfig{
					Provider: "anthropic",
					Model:    "model",
				},
				Memory: &loomv1.MemoryConfig{
					Type: "postgres",
				},
			},
			wantErr: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateAgentConfig(tt.config)

			if tt.wantErr {
				require.Error(t, err)
				if tt.errContains != "" {
					assert.Contains(t, err.Error(), tt.errContains)
				}
				return
			}

			require.NoError(t, err)
		})
	}
}

func TestValidateAgentConfig_AcceptsEverySupportedLLMProvider(t *testing.T) {
	providers := []string{
		"anthropic", "bedrock", "bedrock-mantle", "litellm", "ollama", "openai",
		"azure-openai", "azureopenai", "mistral", "gemini", "huggingface",
	}

	for _, provider := range providers {
		t.Run(provider, func(t *testing.T) {
			err := ValidateAgentConfig(&loomv1.AgentConfig{
				Name: "test-agent",
				Llm: &loomv1.LLMConfig{
					Provider: provider,
					Model:    "test-model",
				},
			})
			require.NoError(t, err)
		})
	}
}

func TestSaveAgentConfig(t *testing.T) {
	config := &loomv1.AgentConfig{
		Name:        "test_agent",
		Description: "Test agent",
		Rom:         "none",
		Llm: &loomv1.LLMConfig{
			Provider:    "anthropic",
			Model:       "claude-3",
			Temperature: 0.7,
			MaxTokens:   4096,
		},
		SystemPrompt: "You are a test assistant",
		Tools: &loomv1.ToolsConfig{
			Mcp: []*loomv1.MCPToolConfig{
				{
					Server: "postgres",
					Tools:  []string{"query"},
				},
			},
			Builtin: []string{"calculator"},
		},
		Memory: &loomv1.MemoryConfig{
			Type:       "sqlite",
			Path:       "/tmp/test.db",
			MaxHistory: 50,
		},
		Behavior: &loomv1.BehaviorConfig{
			MaxIterations:  10,
			TimeoutSeconds: 300,
		},
		Metadata: map[string]string{
			"author": "test",
		},
	}

	tmpDir := t.TempDir()
	configPath := filepath.Join(tmpDir, "saved_agent.yaml")

	// Save config
	err := SaveAgentConfig(config, configPath)
	require.NoError(t, err)

	// Verify file exists
	_, err = os.Stat(configPath)
	require.NoError(t, err)

	// Load it back and verify
	loadedConfig, err := LoadAgentConfig(configPath)
	require.NoError(t, err)

	assert.Equal(t, config.Name, loadedConfig.Name)
	assert.Equal(t, config.Description, loadedConfig.Description)
	assert.Equal(t, config.Llm.Provider, loadedConfig.Llm.Provider)
	assert.Equal(t, config.Llm.Model, loadedConfig.Llm.Model)
	assert.Equal(t, config.SystemPrompt, loadedConfig.SystemPrompt)
	assert.Equal(t, config.Rom, loadedConfig.Rom)
	assert.Equal(t, config.Memory.Type, loadedConfig.Memory.Type)
	assert.Equal(t, config.Metadata["author"], loadedConfig.Metadata["author"])
}

// TestLoadAgentConfig_FileNotFound tests error handling for missing files
func TestLoadAgentConfig_FileNotFound(t *testing.T) {
	_, err := LoadAgentConfig("/nonexistent/path/agent.yaml")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to read config file")
}

// TestExpandEnvVars tests environment variable expansion
func TestExpandEnvVars(t *testing.T) {
	_ = os.Setenv("TEST_VAR", "value")
	defer func() { _ = os.Unsetenv("TEST_VAR") }()

	// Test basic expansion
	result := expandEnvVars("prefix-${TEST_VAR}-suffix")
	assert.Equal(t, "prefix-value-suffix", result)

	// Test missing variable (expands to empty string)
	result = expandEnvVars("${NONEXISTENT}")
	assert.Equal(t, "", result)
}

// TestIntegerOverflowProtection tests that large values are rejected with proper errors
// This addresses GitHub security code scanning issue #438 (G115 - integer overflow)
func TestIntegerOverflowProtection(t *testing.T) {
	tests := []struct {
		name        string
		yamlContent string
		wantErr     bool
		errContains string
	}{
		{
			name: "valid max_tokens within range",
			yamlContent: `
agent:
  name: valid_test
  llm:
    provider: anthropic
    model: claude-3-5-sonnet-20241022
    max_tokens: 4096
`,
			wantErr: false,
		},
		{
			name: "max_tokens at int32 boundary (valid)",
			yamlContent: `
agent:
  name: boundary_test
  llm:
    provider: anthropic
    model: claude-3-5-sonnet-20241022
    max_tokens: 2147483647
`,
			wantErr: false,
		},
		{
			name: "max_tokens overflow - exceeds int32",
			yamlContent: `
agent:
  name: overflow_test
  llm:
    provider: anthropic
    model: claude-3-5-sonnet-20241022
    max_tokens: 2147483648
`,
			wantErr:     true,
			errContains: "invalid LLM config",
		},
		{
			name: "max_iterations overflow",
			yamlContent: `
agent:
  name: overflow_test
  llm:
    provider: anthropic
    model: claude-3-5-sonnet-20241022
  behavior:
    max_iterations: 2147483648
`,
			wantErr:     true,
			errContains: "invalid behavior config",
		},
		{
			name: "max_history overflow",
			yamlContent: `
agent:
  name: overflow_test
  llm:
    provider: anthropic
    model: claude-3-5-sonnet-20241022
  memory:
    type: memory
    max_history: 2147483648
`,
			wantErr:     true,
			errContains: "invalid memory config",
		},
		{
			name: "negative value below int32 minimum",
			yamlContent: `
agent:
  name: overflow_test
  llm:
    provider: anthropic
    model: claude-3-5-sonnet-20241022
    max_tokens: -2147483649
`,
			wantErr:     true,
			errContains: "invalid LLM config",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			config, err := LoadConfigFromString(tt.yamlContent)
			if tt.wantErr {
				require.Error(t, err, "expected error for overflow value")
				assert.Contains(t, err.Error(), tt.errContains)
				assert.Nil(t, config)
			} else {
				require.NoError(t, err)
				assert.NotNil(t, config)
			}
		})
	}
}

// TestRoleLLMConfigs tests loading, validation, and round-trip of role-specific LLM configs.
func TestRoleLLMConfigs(t *testing.T) {
	t.Run("load legacy format with all role LLMs", func(t *testing.T) {
		yamlContent := `
agent:
  name: multi_llm_agent
  llm:
    provider: anthropic
    model: claude-3-5-sonnet-20241022
  judge_llm:
    provider: anthropic
    model: claude-3-opus-20240229
    temperature: 0.3
    max_tokens: 2048
  orchestrator_llm:
    provider: bedrock
    model: anthropic.claude-v2
    temperature: 0.5
  classifier_llm:
    provider: ollama
    model: llama3
    max_tokens: 512
  compressor_llm:
    provider: openai
    model: gpt-4o-mini
    temperature: 0.2
    max_tokens: 1024
`
		config, err := LoadConfigFromString(yamlContent)
		require.NoError(t, err)
		require.NotNil(t, config)

		// Main LLM
		assert.Equal(t, "anthropic", config.Llm.Provider)
		assert.Equal(t, "claude-3-5-sonnet-20241022", config.Llm.Model)

		// Judge LLM
		require.NotNil(t, config.JudgeLlm)
		assert.Equal(t, "anthropic", config.JudgeLlm.Provider)
		assert.Equal(t, "claude-3-opus-20240229", config.JudgeLlm.Model)
		assert.Equal(t, float32(0.3), config.JudgeLlm.Temperature)
		assert.Equal(t, int32(2048), config.JudgeLlm.MaxTokens)

		// Orchestrator LLM
		require.NotNil(t, config.OrchestratorLlm)
		assert.Equal(t, "bedrock", config.OrchestratorLlm.Provider)
		assert.Equal(t, "anthropic.claude-v2", config.OrchestratorLlm.Model)
		assert.Equal(t, float32(0.5), config.OrchestratorLlm.Temperature)

		// Classifier LLM
		require.NotNil(t, config.ClassifierLlm)
		assert.Equal(t, "ollama", config.ClassifierLlm.Provider)
		assert.Equal(t, "llama3", config.ClassifierLlm.Model)
		assert.Equal(t, int32(512), config.ClassifierLlm.MaxTokens)

		// Compressor LLM
		require.NotNil(t, config.CompressorLlm)
		assert.Equal(t, "openai", config.CompressorLlm.Provider)
		assert.Equal(t, "gpt-4o-mini", config.CompressorLlm.Model)
		assert.Equal(t, float32(0.2), config.CompressorLlm.Temperature)
		assert.Equal(t, int32(1024), config.CompressorLlm.MaxTokens)
	})

	t.Run("load config with no role LLMs leaves them nil", func(t *testing.T) {
		yamlContent := `
agent:
  name: simple_agent
  llm:
    provider: anthropic
    model: claude-3-5-sonnet-20241022
`
		config, err := LoadConfigFromString(yamlContent)
		require.NoError(t, err)
		require.NotNil(t, config)

		assert.Nil(t, config.JudgeLlm)
		assert.Nil(t, config.OrchestratorLlm)
		assert.Nil(t, config.ClassifierLlm)
		assert.Nil(t, config.CompressorLlm)
	})

	t.Run("load config with only one role LLM", func(t *testing.T) {
		yamlContent := `
agent:
  name: judge_only_agent
  llm:
    provider: anthropic
    model: claude-3-5-sonnet-20241022
  judge_llm:
    provider: anthropic
    model: claude-3-opus-20240229
`
		config, err := LoadConfigFromString(yamlContent)
		require.NoError(t, err)

		require.NotNil(t, config.JudgeLlm)
		assert.Equal(t, "claude-3-opus-20240229", config.JudgeLlm.Model)
		assert.Nil(t, config.OrchestratorLlm)
		assert.Nil(t, config.ClassifierLlm)
		assert.Nil(t, config.CompressorLlm)
	})

	t.Run("role LLM validation - provider without model", func(t *testing.T) {
		yamlContent := `
agent:
  name: invalid_role_llm
  llm:
    provider: anthropic
    model: claude-3-5-sonnet-20241022
  judge_llm:
    provider: anthropic
`
		_, err := LoadConfigFromString(yamlContent)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "LLM model is required when provider is specified")
		assert.Contains(t, err.Error(), "judge_llm")
	})

	t.Run("role LLM validation - model without provider", func(t *testing.T) {
		yamlContent := `
agent:
  name: invalid_role_llm
  llm:
    provider: anthropic
    model: claude-3-5-sonnet-20241022
  compressor_llm:
    model: gpt-4o-mini
`
		_, err := LoadConfigFromString(yamlContent)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "LLM provider is required when model is specified")
		assert.Contains(t, err.Error(), "compressor_llm")
	})

	t.Run("role LLM with all LLMConfig fields", func(t *testing.T) {
		yamlContent := `
agent:
  name: full_role_llm_agent
  llm:
    provider: anthropic
    model: claude-3-5-sonnet-20241022
  judge_llm:
    provider: anthropic
    model: claude-3-opus-20240229
    temperature: 0.1
    max_tokens: 8192
    top_p: 0.95
    top_k: 40
    max_context_tokens: 100000
    reserved_output_tokens: 4096
    stop_sequences: ["STOP", "END"]
`
		config, err := LoadConfigFromString(yamlContent)
		require.NoError(t, err)
		require.NotNil(t, config.JudgeLlm)

		assert.Equal(t, "anthropic", config.JudgeLlm.Provider)
		assert.Equal(t, "claude-3-opus-20240229", config.JudgeLlm.Model)
		assert.Equal(t, float32(0.1), config.JudgeLlm.Temperature)
		assert.Equal(t, int32(8192), config.JudgeLlm.MaxTokens)
		assert.Equal(t, float32(0.95), config.JudgeLlm.TopP)
		assert.Equal(t, int32(40), config.JudgeLlm.TopK)
		assert.Equal(t, int32(100000), config.JudgeLlm.MaxContextTokens)
		assert.Equal(t, int32(4096), config.JudgeLlm.ReservedOutputTokens)
		assert.Equal(t, []string{"STOP", "END"}, config.JudgeLlm.StopSequences)
	})

	t.Run("role LLM integer overflow protection", func(t *testing.T) {
		yamlContent := `
agent:
  name: overflow_role_llm
  llm:
    provider: anthropic
    model: claude-3-5-sonnet-20241022
  classifier_llm:
    provider: ollama
    model: llama3
    max_tokens: 2147483648
`
		_, err := LoadConfigFromString(yamlContent)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "invalid classifier_llm config")
	})

	t.Run("k8s-style format with role LLMs", func(t *testing.T) {
		yamlContent := `
apiVersion: loom/v1
kind: Agent
metadata:
  name: k8s_multi_llm
spec:
  llm:
    provider: anthropic
    model: claude-3-5-sonnet-20241022
  judge_llm:
    provider: bedrock
    model: anthropic.claude-v2
    temperature: 0.2
  orchestrator_llm:
    provider: openai
    model: gpt-4
`
		config, err := LoadConfigFromString(yamlContent)
		require.NoError(t, err)
		require.NotNil(t, config)

		assert.Equal(t, "anthropic", config.Llm.Provider)

		require.NotNil(t, config.JudgeLlm)
		assert.Equal(t, "bedrock", config.JudgeLlm.Provider)
		assert.Equal(t, "anthropic.claude-v2", config.JudgeLlm.Model)
		assert.Equal(t, float32(0.2), config.JudgeLlm.Temperature)

		require.NotNil(t, config.OrchestratorLlm)
		assert.Equal(t, "openai", config.OrchestratorLlm.Provider)
		assert.Equal(t, "gpt-4", config.OrchestratorLlm.Model)

		assert.Nil(t, config.ClassifierLlm)
		assert.Nil(t, config.CompressorLlm)
	})

	t.Run("round-trip save and load with role LLMs", func(t *testing.T) {
		original := &loomv1.AgentConfig{
			Name: "roundtrip_agent",
			Llm: &loomv1.LLMConfig{
				Provider:    "anthropic",
				Model:       "claude-3-5-sonnet-20241022",
				Temperature: 0.7,
				MaxTokens:   4096,
			},
			JudgeLlm: &loomv1.LLMConfig{
				Provider:    "anthropic",
				Model:       "claude-3-opus-20240229",
				Temperature: 0.3,
				MaxTokens:   2048,
			},
			OrchestratorLlm: &loomv1.LLMConfig{
				Provider:    "bedrock",
				Model:       "anthropic.claude-v2",
				Temperature: 0.5,
			},
			// ClassifierLlm intentionally nil
			CompressorLlm: &loomv1.LLMConfig{
				Provider:    "openai",
				Model:       "gpt-4o-mini",
				Temperature: 0.2,
				MaxTokens:   1024,
			},
			Metadata: map[string]string{},
		}

		tmpDir := t.TempDir()
		configPath := filepath.Join(tmpDir, "roundtrip.yaml")

		err := SaveAgentConfig(original, configPath)
		require.NoError(t, err)

		loaded, err := LoadAgentConfig(configPath)
		require.NoError(t, err)

		// Main LLM
		assert.Equal(t, original.Llm.Provider, loaded.Llm.Provider)
		assert.Equal(t, original.Llm.Model, loaded.Llm.Model)

		// Judge LLM
		require.NotNil(t, loaded.JudgeLlm)
		assert.Equal(t, original.JudgeLlm.Provider, loaded.JudgeLlm.Provider)
		assert.Equal(t, original.JudgeLlm.Model, loaded.JudgeLlm.Model)
		assert.Equal(t, original.JudgeLlm.Temperature, loaded.JudgeLlm.Temperature)
		assert.Equal(t, original.JudgeLlm.MaxTokens, loaded.JudgeLlm.MaxTokens)

		// Orchestrator LLM
		require.NotNil(t, loaded.OrchestratorLlm)
		assert.Equal(t, original.OrchestratorLlm.Provider, loaded.OrchestratorLlm.Provider)
		assert.Equal(t, original.OrchestratorLlm.Model, loaded.OrchestratorLlm.Model)

		// Classifier LLM should be nil
		assert.Nil(t, loaded.ClassifierLlm)

		// Compressor LLM
		require.NotNil(t, loaded.CompressorLlm)
		assert.Equal(t, original.CompressorLlm.Provider, loaded.CompressorLlm.Provider)
		assert.Equal(t, original.CompressorLlm.Model, loaded.CompressorLlm.Model)
	})
}

// TestConvertLLMConfigYAMLToProto tests the helper function directly.
func TestConvertLLMConfigYAMLToProto(t *testing.T) {
	tests := []struct {
		name     string
		input    *LLMConfigYAML
		wantNil  bool
		wantErr  bool
		validate func(*testing.T, *loomv1.LLMConfig)
	}{
		{
			name:    "nil input returns nil",
			input:   nil,
			wantNil: true,
		},
		{
			name: "full config converts correctly",
			input: &LLMConfigYAML{
				Provider:              "anthropic",
				Model:                 "claude-3-opus",
				Temperature:           0.3,
				MaxTokens:             2048,
				TopP:                  0.95,
				TopK:                  40,
				MaxContextTokens:      100000,
				ReservedOutputTokens:  4096,
				MaxModelContextTokens: 32768,
				StopSequences:         []string{"STOP"},
			},
			validate: func(t *testing.T, cfg *loomv1.LLMConfig) {
				assert.Equal(t, "anthropic", cfg.Provider)
				assert.Equal(t, "claude-3-opus", cfg.Model)
				assert.Equal(t, float32(0.3), cfg.Temperature)
				assert.Equal(t, int32(2048), cfg.MaxTokens)
				assert.Equal(t, float32(0.95), cfg.TopP)
				assert.Equal(t, int32(40), cfg.TopK)
				assert.Equal(t, int32(100000), cfg.MaxContextTokens)
				assert.Equal(t, int32(4096), cfg.ReservedOutputTokens)
				assert.Equal(t, int32(32768), cfg.MaxModelContextTokens)
				assert.Equal(t, []string{"STOP"}, cfg.StopSequences)
			},
		},
		{
			name: "overflow in max_tokens",
			input: &LLMConfigYAML{
				Provider:  "anthropic",
				Model:     "claude-3",
				MaxTokens: 2147483648,
			},
			wantErr: true,
		},
		{
			name: "overflow in top_k",
			input: &LLMConfigYAML{
				Provider: "anthropic",
				Model:    "claude-3",
				TopK:     2147483648,
			},
			wantErr: true,
		},
		{
			name:  "empty config returns zero-value proto",
			input: &LLMConfigYAML{},
			validate: func(t *testing.T, cfg *loomv1.LLMConfig) {
				assert.Equal(t, "", cfg.Provider)
				assert.Equal(t, "", cfg.Model)
				assert.Equal(t, float32(0), cfg.Temperature)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := convertLLMConfigYAMLToProto(tt.input)
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)

			if tt.wantNil {
				assert.Nil(t, result)
				return
			}

			require.NotNil(t, result)
			if tt.validate != nil {
				tt.validate(t, result)
			}
		})
	}
}

// TestConvertProtoToLLMConfigYAML tests the reverse helper function.
func TestConvertProtoToLLMConfigYAML(t *testing.T) {
	tests := []struct {
		name     string
		input    *loomv1.LLMConfig
		wantNil  bool
		validate func(*testing.T, *LLMConfigYAML)
	}{
		{
			name:    "nil input returns nil",
			input:   nil,
			wantNil: true,
		},
		{
			name:    "empty provider returns nil",
			input:   &loomv1.LLMConfig{Model: "some-model"},
			wantNil: true,
		},
		{
			name: "full config converts correctly",
			input: &loomv1.LLMConfig{
				Provider:              "anthropic",
				Model:                 "claude-3-opus",
				Temperature:           0.3,
				MaxTokens:             2048,
				TopP:                  0.95,
				TopK:                  40,
				MaxContextTokens:      100000,
				ReservedOutputTokens:  4096,
				MaxModelContextTokens: 32768,
				StopSequences:         []string{"STOP"},
			},
			validate: func(t *testing.T, cfg *LLMConfigYAML) {
				assert.Equal(t, "anthropic", cfg.Provider)
				assert.Equal(t, "claude-3-opus", cfg.Model)
				assert.InDelta(t, 0.3, cfg.Temperature, 0.01)
				assert.Equal(t, 2048, cfg.MaxTokens)
				assert.InDelta(t, 0.95, cfg.TopP, 0.01)
				assert.Equal(t, 40, cfg.TopK)
				assert.Equal(t, 100000, cfg.MaxContextTokens)
				assert.Equal(t, 4096, cfg.ReservedOutputTokens)
				assert.Equal(t, 32768, cfg.MaxModelContextTokens)
				assert.Equal(t, []string{"STOP"}, cfg.StopSequences)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := convertProtoToLLMConfigYAML(tt.input)

			if tt.wantNil {
				assert.Nil(t, result)
				return
			}

			require.NotNil(t, result)
			if tt.validate != nil {
				tt.validate(t, result)
			}
		})
	}
}

func TestGraphMemoryConfig_YAMLRoundTrip(t *testing.T) {
	// Test k8s-style YAML with graph_memory config
	yamlContent := `
apiVersion: loom/v1
kind: Agent
metadata:
  name: graph-test
spec:
  system_prompt: "Test agent"
  memory:
    type: sqlite
    max_history: 200
    graph_memory:
      enabled: true
      context_budget_percent: 15
      max_context_tokens: 5000
      decay_rate: 0.99
      boost_amount: 0.1
      min_salience_threshold: 0.05
      max_recall_candidates: 100
      default_salience: 0.7
  config:
    max_turns: 50
`
	config, err := LoadConfigFromString(yamlContent)
	require.NoError(t, err)
	require.NotNil(t, config)

	// Verify graph memory config was parsed
	require.NotNil(t, config.Memory)
	require.NotNil(t, config.Memory.GraphMemory)

	gm := config.Memory.GraphMemory
	assert.True(t, gm.Enabled)
	assert.Equal(t, int32(15), gm.ContextBudgetPercent)
	assert.Equal(t, int32(5000), gm.MaxContextTokens)
	assert.InDelta(t, 0.99, float64(gm.DecayRate), 0.001)
	assert.InDelta(t, 0.1, float64(gm.BoostAmount), 0.001)
	assert.InDelta(t, 0.05, float64(gm.MinSalienceThreshold), 0.001)
	assert.Equal(t, int32(100), gm.MaxRecallCandidates)
	assert.InDelta(t, 0.7, float64(gm.DefaultSalience), 0.001)

	// Test round-trip: proto -> YAML -> proto
	yamlConfig := protoToYAML(config)
	require.NotNil(t, yamlConfig.Agent.Memory.GraphMemory)

	gmYAML := yamlConfig.Agent.Memory.GraphMemory
	require.NotNil(t, gmYAML.Enabled)
	assert.True(t, *gmYAML.Enabled)
	assert.Equal(t, 15, gmYAML.ContextBudgetPercent)
	assert.Equal(t, 5000, gmYAML.MaxContextTokens)
	assert.InDelta(t, 0.99, gmYAML.DecayRate, 0.001)
	assert.InDelta(t, 0.1, gmYAML.BoostAmount, 0.001)
	assert.InDelta(t, 0.05, gmYAML.MinSalienceThreshold, 0.001)
	assert.Equal(t, 100, gmYAML.MaxRecallCandidates)
	assert.InDelta(t, 0.7, gmYAML.DefaultSalience, 0.001)
}

func TestToolsDisabledConfigRoundTrip(t *testing.T) {
	for _, tt := range []struct {
		name string
		yaml string
	}{
		{"k8s", `
apiVersion: loom/v1
kind: Agent
metadata:
  name: no-tools
spec:
  tools:
    disabled: true
  memory:
    graph_memory:
      enabled: true
`},
		{"legacy", `
agent:
  name: no-tools
  tools:
    disabled: true
  memory:
    graph_memory:
      enabled: true
`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			config, err := LoadConfigFromString(tt.yaml)
			require.NoError(t, err)
			assert.True(t, config.GetTools().GetDisabled())
			assert.True(t, config.GetMemory().GetGraphMemory().GetEnabled())
			require.NoError(t, ValidateAgentConfig(config))

			path := filepath.Join(t.TempDir(), "agent.yaml")
			require.NoError(t, SaveAgentConfig(config, path))
			reloaded, err := LoadAgentConfig(path)
			require.NoError(t, err)
			assert.True(t, reloaded.GetTools().GetDisabled())
			assert.True(t, reloaded.GetMemory().GetGraphMemory().GetEnabled())
		})
	}

	config, err := LoadConfigFromString("agent:\n  name: default-tools\n")
	require.NoError(t, err)
	assert.False(t, config.GetTools().GetDisabled())
}

func TestToolsDisabledConfigRejectsConflicts(t *testing.T) {
	for _, tt := range []struct {
		name string
		yaml string
		want string
	}{
		{"k8s builtin", `
apiVersion: loom/v1
kind: Agent
metadata:
  name: invalid
spec:
  tools:
    disabled: true
    builtin: [web_search]
`, "tools.disabled cannot be combined"},
		{"k8s mcp", `
apiVersion: loom/v1
kind: Agent
metadata:
  name: invalid
spec:
  tools:
    disabled: true
    mcp:
      - server: example
        tools: [search]
`, "tools.disabled cannot be combined"},
		{"k8s custom", `
apiVersion: loom/v1
kind: Agent
metadata:
  name: invalid
spec:
  tools:
    disabled: true
    custom:
      - name: example
        implementation: /path/to/tool
`, "tools.disabled cannot be combined"},
		{"legacy builtin", `
agent:
  name: invalid
  tools:
    disabled: true
    builtin: [web_search]
`, "tools.disabled cannot be combined"},
		{"non-boolean", `
apiVersion: loom/v1
kind: Agent
metadata:
  name: invalid
spec:
  tools:
    disabled: "true"
`, "tools.disabled must be a boolean"},
		{"invalid builtin list", `
apiVersion: loom/v1
kind: Agent
metadata:
  name: invalid
spec:
  tools:
    disabled: true
    builtin: web_search
`, "tools.builtin must be a list"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, err := LoadConfigFromString(tt.yaml)
			require.ErrorContains(t, err, tt.want)
		})
	}
	config := &loomv1.AgentConfig{
		Name:  "invalid",
		Tools: &loomv1.ToolsConfig{Disabled: true, Builtin: []string{"web_search"}},
	}
	require.ErrorContains(t, ValidateAgentConfig(config), "tools.disabled cannot be combined")
}

func TestToolsDisabledConfigListValidation(t *testing.T) {
	for _, format := range []struct {
		name   string
		prefix string
	}{
		{"k8s", "apiVersion: loom/v1\nkind: Agent\nmetadata:\n  name: tools-validation\nspec:\n  tools:\n"},
		{"legacy", "agent:\n  name: tools-validation\n  tools:\n"},
	} {
		for _, policy := range []struct {
			name     string
			yaml     string
			disabled bool
		}{
			{"omitted", "", false},
			{"false", "    disabled: false\n", false},
			{"true", "    disabled: true\n", true},
		} {
			for _, field := range []struct {
				name      string
				populated string
			}{
				{"builtin", "[web_search]"},
				{"mcp", "[{server: example, tools: [search]}]"},
				{"custom", "[{name: example, implementation: /path/to/tool}]"},
			} {
				for _, value := range []struct {
					name string
					yaml string
					want string
				}{
					{"null", "null", ""},
					{"empty", "[]", ""},
					{"populated", field.populated, ""},
					{"scalar", "web_search", "tools." + field.name + " must be a list or null"},
					{"mapping", "{}", "tools." + field.name + " must be a list or null"},
				} {
					t.Run(format.name+"/"+policy.name+"/"+field.name+"/"+value.name, func(t *testing.T) {
						config, err := LoadConfigFromString(format.prefix + policy.yaml + "    " + field.name + ": " + value.yaml + "\n")
						want := value.want
						if policy.disabled && value.name == "populated" {
							want = "tools.disabled cannot be combined"
						}
						if want != "" {
							require.ErrorContains(t, err, want)
							return
						}
						require.NoError(t, err)
						assert.Equal(t, policy.disabled, config.GetTools().GetDisabled())
						if value.name == "populated" {
							assert.Equal(t, 1, len(config.GetTools().GetBuiltin())+len(config.GetTools().GetMcp())+len(config.GetTools().GetCustom()))
						} else {
							assert.Empty(t, config.GetTools().GetBuiltin())
							assert.Empty(t, config.GetTools().GetMcp())
							assert.Empty(t, config.GetTools().GetCustom())
						}
					})
				}
			}
		}
		for _, value := range []string{"\"true\"", "1", "null", "[]"} {
			t.Run(format.name+"/disabled-type/"+value, func(t *testing.T) {
				_, err := LoadConfigFromString(format.prefix + "    disabled: " + value + "\n")
				require.ErrorContains(t, err, "tools.disabled must be a boolean")
			})
		}
		t.Run(format.name+"/server-none-is-not-agent-policy", func(t *testing.T) {
			_, err := LoadConfigFromString(format.prefix + "    none: true\n")
			require.ErrorContains(t, err, "tools.none is a server setting; use tools.disabled for an agent")
		})
	}
}

func TestGraphMemoryConfig_LegacyYAML(t *testing.T) {
	// Test legacy format with graph_memory config
	yamlContent := `
agent:
  name: legacy-graph-test
  memory:
    type: sqlite
    graph_memory:
      enabled: true
      context_budget_percent: 10
`
	config, err := LoadConfigFromString(yamlContent)
	require.NoError(t, err)
	require.NotNil(t, config.Memory)
	require.NotNil(t, config.Memory.GraphMemory)
	assert.True(t, config.Memory.GraphMemory.Enabled)
	assert.Equal(t, int32(10), config.Memory.GraphMemory.ContextBudgetPercent)
}

func TestGraphMemoryConfig_NilWhenNotConfigured(t *testing.T) {
	yamlContent := `
agent:
  name: no-graph-test
  memory:
    type: sqlite
`
	config, err := LoadConfigFromString(yamlContent)
	require.NoError(t, err)
	require.NotNil(t, config.Memory)
	assert.Nil(t, config.Memory.GraphMemory)
}

func TestGraphMemoryConfig_OptOutDefaultEnabled(t *testing.T) {
	// When graph_memory section exists but enabled is not specified,
	// it should default to true (opt-out behavior).
	yamlContent := `
agent:
  name: opt-out-test
  memory:
    type: sqlite
    graph_memory:
      context_budget_percent: 20
`
	config, err := LoadConfigFromString(yamlContent)
	require.NoError(t, err)
	require.NotNil(t, config.Memory.GraphMemory)
	assert.True(t, config.Memory.GraphMemory.Enabled, "graph_memory should default to enabled (opt-out)")
	assert.Equal(t, int32(20), config.Memory.GraphMemory.ContextBudgetPercent)
}

func TestGraphMemoryConfig_OptOutExplicitDisable(t *testing.T) {
	// When enabled is explicitly set to false, graph memory should be disabled.
	yamlContent := `
agent:
  name: disabled-graph-test
  memory:
    type: sqlite
    graph_memory:
      enabled: false
`
	config, err := LoadConfigFromString(yamlContent)
	require.NoError(t, err)
	require.NotNil(t, config.Memory.GraphMemory)
	assert.False(t, config.Memory.GraphMemory.Enabled, "graph_memory should be disabled when explicitly set to false")
}

func TestDefaultGraphMemoryConfig(t *testing.T) {
	cfg := DefaultGraphMemoryConfig()
	require.NotNil(t, cfg)
	assert.True(t, cfg.Enabled)
	assert.Equal(t, int32(20), cfg.ContextBudgetPercent, "default budget percent should be 20")
	assert.Equal(t, int32(0), cfg.MaxContextTokens, "default max context tokens should be 0 (use percentage)")
	assert.InDelta(t, 0.95, float64(cfg.DecayRate), 0.001)
	assert.InDelta(t, 0.1, float64(cfg.BoostAmount), 0.001)
	assert.InDelta(t, 0.1, float64(cfg.MinSalienceThreshold), 0.001)
	assert.Equal(t, int32(50), cfg.MaxRecallCandidates)
	assert.InDelta(t, 0.5, float64(cfg.DefaultSalience), 0.001)
}
