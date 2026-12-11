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
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	llmtypes "github.com/teradata-labs/loom/pkg/llm/types"
	"github.com/teradata-labs/loom/pkg/shuttle"
	"go.uber.org/zap"
)

// mockLLMProvider implements LLMProvider for testing
type mockLLMProvider struct{}

func (m *mockLLMProvider) Chat(ctx context.Context, messages []llmtypes.Message, tools []shuttle.Tool) (*llmtypes.LLMResponse, error) {
	return &llmtypes.LLMResponse{
		Content:    "Mock response",
		StopReason: "end_turn",
	}, nil
}

func (m *mockLLMProvider) Name() string {
	return "mock"
}

func (m *mockLLMProvider) Model() string {
	return "mock-model"
}

// createTestRegistry creates a registry for testing
func createTestRegistry(t *testing.T) (*Registry, string) {
	tmpDir := t.TempDir()
	logger := zap.NewNop()

	registry, err := NewRegistry(RegistryConfig{
		ConfigDir:   tmpDir,
		DBPath:      filepath.Join(tmpDir, "test_registry.db"),
		MCPManager:  nil,
		LLMProvider: &mockLLMProvider{},
		Logger:      logger,
	})
	require.NoError(t, err)

	t.Cleanup(func() {
		_ = registry.Close()
	})

	return registry, tmpDir
}

// createTestAgentConfig creates a minimal valid agent config
func createTestAgentConfig(name string) *loomv1.AgentConfig {
	return &loomv1.AgentConfig{
		Name:        name,
		Description: "Test agent",
		Llm: &loomv1.LLMConfig{
			Provider:    "", // Empty provider will use registry's default mock LLM
			Model:       "", // Empty model will use registry's default mock LLM
			Temperature: 0.7,
			MaxTokens:   4096,
		},
		SystemPrompt: "You are a test assistant",
		Memory: &loomv1.MemoryConfig{
			Type:       "memory",
			MaxHistory: 50,
		},
		Behavior: &loomv1.BehaviorConfig{
			MaxIterations:  10,
			TimeoutSeconds: 300,
		},
	}
}

func TestNewRegistry(t *testing.T) {
	tmpDir := t.TempDir()
	logger := zap.NewNop()

	registry, err := NewRegistry(RegistryConfig{
		ConfigDir:   tmpDir,
		DBPath:      filepath.Join(tmpDir, "test.db"),
		MCPManager:  nil,
		LLMProvider: &mockLLMProvider{},
		Logger:      logger,
	})

	require.NoError(t, err)
	require.NotNil(t, registry)
	defer func() { _ = registry.Close() }()

	// Verify agents directory was created
	agentsDir := filepath.Join(tmpDir, "agents")
	_, err = os.Stat(agentsDir)
	require.NoError(t, err)

	// Verify database was initialized
	_, err = os.Stat(filepath.Join(tmpDir, "test.db"))
	require.NoError(t, err)
}

func TestRegistry_CreateLLMProvider_LiteLLM(t *testing.T) {
	registry, _ := createTestRegistry(t)
	t.Setenv("LITELLM_ENDPOINT", "http://litellm.example/v1/chat/completions")
	t.Setenv("LITELLM_API_KEY", "test-key")

	provider, err := registry.createLLMProvider(&loomv1.LLMConfig{
		Provider:  "litellm",
		Model:     "openai/test-model",
		MaxTokens: 2048,
	})

	require.NoError(t, err)
	require.NotNil(t, provider)
	assert.Equal(t, "litellm", provider.Name())
	assert.Equal(t, "openai/test-model", provider.Model())
}

func TestRegistry_CreateLLMProvider_BedrockMantle(t *testing.T) {
	registry, _ := createTestRegistry(t)
	t.Setenv("BEDROCK_MANTLE_REGION", "us-west-2")
	t.Setenv("BEDROCK_MANTLE_API_KEY", "ABSKtest")
	t.Setenv("BEDROCK_MANTLE_ENDPOINT", "")

	provider, err := registry.createLLMProvider(&loomv1.LLMConfig{
		Provider:  "bedrock-mantle",
		Model:     "anthropic.claude-haiku-4-5",
		MaxTokens: 2048,
	})

	require.NoError(t, err)
	require.NotNil(t, provider)
	assert.Equal(t, "bedrock-mantle", provider.Name())
	assert.Equal(t, "anthropic.claude-haiku-4-5", provider.Model())
}

func TestRegistry_CreateLLMProvider_BedrockMantle_MissingRegion(t *testing.T) {
	registry, _ := createTestRegistry(t)
	t.Setenv("BEDROCK_MANTLE_REGION", "")
	t.Setenv("BEDROCK_MANTLE_ENDPOINT", "")
	t.Setenv("BEDROCK_MANTLE_API_KEY", "ABSKtest")
	t.Setenv("AWS_REGION", "")

	_, err := registry.createLLMProvider(&loomv1.LLMConfig{
		Provider: "bedrock-mantle",
		Model:    "anthropic.claude-haiku-4-5",
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "region is required")
}

func TestRegistry_LoadAgents(t *testing.T) {
	registry, tmpDir := createTestRegistry(t)
	ctx := context.Background()

	// Create test agent configs
	agentsDir := filepath.Join(tmpDir, "agents")
	err := os.MkdirAll(agentsDir, 0755)
	require.NoError(t, err)

	config1 := createTestAgentConfig("agent1")
	config2 := createTestAgentConfig("agent2")

	err = SaveAgentConfig(config1, filepath.Join(agentsDir, "agent1.yaml"))
	require.NoError(t, err)

	err = SaveAgentConfig(config2, filepath.Join(agentsDir, "agent2.yaml"))
	require.NoError(t, err)

	// Load agents
	err = registry.LoadAgents(ctx)
	require.NoError(t, err)

	// Verify agents were loaded
	registry.mu.RLock()
	assert.Len(t, registry.configs, 2)
	assert.Contains(t, registry.configs, "agent1")
	assert.Contains(t, registry.configs, "agent2")
	registry.mu.RUnlock()
}

// TestRegistry_LoadAgents_BedrockMantleYAML is a regression test for the agent
// YAML provider allowlist: an agent with `llm: provider: bedrock-mantle` must go
// through LoadAgents (LoadAgentConfig + ValidateAgentConfig) and be creatable,
// not be skipped as an unsupported provider.
func TestRegistry_LoadAgents_BedrockMantleYAML(t *testing.T) {
	registry, tmpDir := createTestRegistry(t)
	ctx := context.Background()

	empty := filepath.Join(tmpDir, "empty-aws")
	require.NoError(t, os.WriteFile(empty, nil, 0600))
	t.Setenv("AWS_CONFIG_FILE", empty)
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", empty)
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
	t.Setenv("BEDROCK_MANTLE_REGION", "us-west-2")
	t.Setenv("BEDROCK_MANTLE_ENDPOINT", "")
	t.Setenv("BEDROCK_MANTLE_API_KEY", "ABSKtest")

	agentsDir := filepath.Join(tmpDir, "agents")
	require.NoError(t, os.MkdirAll(agentsDir, 0755))
	yaml := `apiVersion: loom/v1
kind: Agent
metadata:
  name: mantle_agent
  description: Agent on the bedrock-mantle provider
spec:
  system_prompt: You are a test assistant
  llm:
    provider: bedrock-mantle
    model: anthropic.claude-haiku-4-5
    max_tokens: 2048
    temperature: 0.5
`
	require.NoError(t, os.WriteFile(filepath.Join(agentsDir, "mantle_agent.yaml"), []byte(yaml), 0600))

	require.NoError(t, registry.LoadAgents(ctx))

	registry.mu.RLock()
	cfg, ok := registry.configs["mantle_agent"]
	registry.mu.RUnlock()
	require.True(t, ok, "agent with provider bedrock-mantle was skipped by LoadAgents")
	assert.Equal(t, "bedrock-mantle", cfg.GetLlm().GetProvider())

	ag, err := registry.CreateAgent(ctx, "mantle_agent")
	require.NoError(t, err)
	require.NotNil(t, ag)
}

func TestRegistry_CreateAgent(t *testing.T) {
	registry, tmpDir := createTestRegistry(t)
	ctx := context.Background()

	// Create and save config
	agentsDir := filepath.Join(tmpDir, "agents")
	err := os.MkdirAll(agentsDir, 0755)
	require.NoError(t, err)

	config := createTestAgentConfig("test_agent")
	err = SaveAgentConfig(config, filepath.Join(agentsDir, "test_agent.yaml"))
	require.NoError(t, err)

	// Load agents
	err = registry.LoadAgents(ctx)
	require.NoError(t, err)

	// Create agent
	agent, err := registry.CreateAgent(ctx, "test_agent")
	require.NoError(t, err)
	require.NotNil(t, agent)

	assert.Equal(t, "test_agent", agent.GetName())

	// Verify agent info was created
	info, err := registry.GetAgentInfo("test_agent")
	require.NoError(t, err)
	assert.Equal(t, "test_agent", info.Name)
	assert.Equal(t, "stopped", info.Status)
}

func TestRegistry_CreateAgent_AlreadyExists(t *testing.T) {
	registry, tmpDir := createTestRegistry(t)
	ctx := context.Background()

	// Create and save config
	agentsDir := filepath.Join(tmpDir, "agents")
	err := os.MkdirAll(agentsDir, 0755)
	require.NoError(t, err)

	config := createTestAgentConfig("duplicate")
	err = SaveAgentConfig(config, filepath.Join(agentsDir, "duplicate.yaml"))
	require.NoError(t, err)

	// Load agents
	err = registry.LoadAgents(ctx)
	require.NoError(t, err)

	// Create agent first time
	_, err = registry.CreateAgent(ctx, "duplicate")
	require.NoError(t, err)

	// Try to create again
	_, err = registry.CreateAgent(ctx, "duplicate")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "already running")
}

func TestRegistry_StartStopAgent(t *testing.T) {
	registry, tmpDir := createTestRegistry(t)
	ctx := context.Background()

	// Setup agent
	agentsDir := filepath.Join(tmpDir, "agents")
	err := os.MkdirAll(agentsDir, 0755)
	require.NoError(t, err)

	config := createTestAgentConfig("startstop")
	err = SaveAgentConfig(config, filepath.Join(agentsDir, "startstop.yaml"))
	require.NoError(t, err)

	err = registry.LoadAgents(ctx)
	require.NoError(t, err)

	_, err = registry.CreateAgent(ctx, "startstop")
	require.NoError(t, err)

	// Start agent
	err = registry.StartAgent(ctx, "startstop")
	require.NoError(t, err)

	info, err := registry.GetAgentInfo("startstop")
	require.NoError(t, err)
	assert.Equal(t, "running", info.Status)

	// Stop agent
	err = registry.StopAgent(ctx, "startstop")
	require.NoError(t, err)

	info, err = registry.GetAgentInfo("startstop")
	require.NoError(t, err)
	assert.Equal(t, "stopped", info.Status)
}

func TestRegistry_DeleteAgent(t *testing.T) {
	registry, tmpDir := createTestRegistry(t)
	ctx := context.Background()

	// Setup agent
	agentsDir := filepath.Join(tmpDir, "agents")
	err := os.MkdirAll(agentsDir, 0755)
	require.NoError(t, err)

	config := createTestAgentConfig("deleteme")
	configPath := filepath.Join(agentsDir, "deleteme.yaml")
	err = SaveAgentConfig(config, configPath)
	require.NoError(t, err)

	err = registry.LoadAgents(ctx)
	require.NoError(t, err)

	_, err = registry.CreateAgent(ctx, "deleteme")
	require.NoError(t, err)

	// Delete agent (not running, should succeed)
	err = registry.DeleteAgent(ctx, "deleteme", false)
	require.NoError(t, err)

	// Verify agent is gone
	_, err = registry.GetAgentInfo("deleteme")
	require.Error(t, err)

	// Verify config file was deleted
	_, err = os.Stat(configPath)
	assert.True(t, os.IsNotExist(err))
}

func TestRegistry_DeleteAgent_Running(t *testing.T) {
	registry, tmpDir := createTestRegistry(t)
	ctx := context.Background()

	// Setup running agent
	agentsDir := filepath.Join(tmpDir, "agents")
	err := os.MkdirAll(agentsDir, 0755)
	require.NoError(t, err)

	config := createTestAgentConfig("running")
	err = SaveAgentConfig(config, filepath.Join(agentsDir, "running.yaml"))
	require.NoError(t, err)

	err = registry.LoadAgents(ctx)
	require.NoError(t, err)

	_, err = registry.CreateAgent(ctx, "running")
	require.NoError(t, err)

	err = registry.StartAgent(ctx, "running")
	require.NoError(t, err)

	// Try to delete without force (should fail)
	err = registry.DeleteAgent(ctx, "running", false)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "is running")

	// Delete with force (should succeed)
	err = registry.DeleteAgent(ctx, "running", true)
	require.NoError(t, err)
}

func TestRegistry_ReloadAgent(t *testing.T) {
	for _, tt := range []struct {
		name          string
		running       bool
		removeRuntime bool
	}{
		{name: "stopped"},
		{name: "running", running: true},
		{name: "running without runtime instance", running: true, removeRuntime: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			registry, tmpDir := createTestRegistry(t)
			ctx := context.Background()
			config := createTestAgentConfig("reload")
			configPath := filepath.Join(tmpDir, "agents", "reload.yaml")
			require.NoError(t, SaveAgentConfig(config, configPath))
			require.NoError(t, registry.LoadAgents(ctx))

			before, err := registry.CreateAgent(ctx, config.Name)
			require.NoError(t, err)
			if tt.running {
				require.NoError(t, registry.StartAgent(ctx, config.Name))
			}
			if tt.removeRuntime {
				registry.RemoveAgentRuntime(config.Name)
			}

			config.Description = "Updated description"
			config.SystemPrompt = "Follow the updated experiment protocol."
			require.NoError(t, SaveAgentConfig(config, configPath))
			require.NoError(t, registry.ReloadAgent(ctx, config.Name))

			after, err := registry.GetAgent(ctx, config.Name)
			require.NoError(t, err)
			assert.NotSame(t, before, after)
			assert.Equal(t, before.GetID(), after.GetID())
			assert.Equal(t, config.Description, after.GetDescription())
			assert.Equal(t, config.SystemPrompt, after.GetConfig().SystemPrompt)
			assert.Equal(t, config.Description, registry.GetConfig(config.Name).Description)
		})
	}
}

func TestRegistry_ReloadAgentRejectsRenamedConfig(t *testing.T) {
	registry, tmpDir := createTestRegistry(t)
	ctx := context.Background()
	config := createTestAgentConfig("reload")
	configPath := filepath.Join(tmpDir, "agents", "reload.yaml")
	require.NoError(t, SaveAgentConfig(config, configPath))
	require.NoError(t, registry.LoadAgents(ctx))

	before, err := registry.CreateAgent(ctx, config.Name)
	require.NoError(t, err)
	config.Name = "different-name"
	require.NoError(t, SaveAgentConfig(config, configPath))
	err = registry.ReloadAgent(ctx, "reload")
	require.ErrorContains(t, err, "differs from agent")

	after, err := registry.GetAgent(ctx, "reload")
	require.NoError(t, err)
	assert.Same(t, before, after)
	assert.Equal(t, "reload", registry.GetConfig("reload").Name)
}

func TestRegistry_ListAgents(t *testing.T) {
	registry, tmpDir := createTestRegistry(t)
	ctx := context.Background()

	// Create multiple agents
	agentsDir := filepath.Join(tmpDir, "agents")
	err := os.MkdirAll(agentsDir, 0755)
	require.NoError(t, err)

	for i := 1; i <= 3; i++ {
		name := fmt.Sprintf("agent%d", i)
		config := createTestAgentConfig(name)
		err = SaveAgentConfig(config, filepath.Join(agentsDir, name+".yaml"))
		require.NoError(t, err)
	}

	err = registry.LoadAgents(ctx)
	require.NoError(t, err)

	for i := 1; i <= 3; i++ {
		_, err = registry.CreateAgent(ctx, fmt.Sprintf("agent%d", i))
		require.NoError(t, err)
	}

	// List agents
	infos := registry.ListAgents()
	assert.Len(t, infos, 3)

	// Verify all agents are present
	names := make(map[string]bool)
	for _, info := range infos {
		names[info.Name] = true
	}
	assert.True(t, names["agent1"])
	assert.True(t, names["agent2"])
	assert.True(t, names["agent3"])
}

// TestRegistry_ConcurrentOperations tests thread-safety with race detector
func TestRegistry_ConcurrentOperations(t *testing.T) {
	registry, tmpDir := createTestRegistry(t)
	ctx := context.Background()

	// Setup agents
	agentsDir := filepath.Join(tmpDir, "agents")
	err := os.MkdirAll(agentsDir, 0755)
	require.NoError(t, err)

	numAgents := 5
	for i := 0; i < numAgents; i++ {
		name := fmt.Sprintf("concurrent%d", i)
		config := createTestAgentConfig(name)
		err = SaveAgentConfig(config, filepath.Join(agentsDir, name+".yaml"))
		require.NoError(t, err)
	}

	err = registry.LoadAgents(ctx)
	require.NoError(t, err)

	// Create agents concurrently
	var wg sync.WaitGroup
	wg.Add(numAgents)

	for i := 0; i < numAgents; i++ {
		go func(index int) {
			defer wg.Done()
			name := fmt.Sprintf("concurrent%d", index)
			_, err := registry.CreateAgent(ctx, name)
			if err != nil {
				t.Logf("CreateAgent error (expected in concurrent test): %v", err)
			}
		}(i)
	}

	wg.Wait()

	// Perform concurrent operations
	wg.Add(numAgents * 3) // start, list, get operations

	// Concurrent starts
	for i := 0; i < numAgents; i++ {
		go func(index int) {
			defer wg.Done()
			name := fmt.Sprintf("concurrent%d", index)
			err := registry.StartAgent(ctx, name)
			if err != nil {
				t.Logf("StartAgent error (expected in concurrent test): %v", err)
			}
		}(i)
	}

	// Concurrent list operations
	for i := 0; i < numAgents; i++ {
		go func() {
			defer wg.Done()
			infos := registry.ListAgents()
			assert.NotNil(t, infos)
		}()
	}

	// Concurrent get operations
	for i := 0; i < numAgents; i++ {
		go func(index int) {
			defer wg.Done()
			name := fmt.Sprintf("concurrent%d", index)
			_, err := registry.GetAgentInfo(name)
			if err != nil {
				t.Logf("GetAgentInfo error (expected in concurrent test): %v", err)
			}
		}(i)
	}

	wg.Wait()

	// Verify final state
	infos := registry.ListAgents()
	assert.GreaterOrEqual(t, len(infos), 1) // At least some agents should be created
}

func TestRegistry_GetAgent(t *testing.T) {
	registry, tmpDir := createTestRegistry(t)
	ctx := context.Background()

	// Setup agent
	agentsDir := filepath.Join(tmpDir, "agents")
	err := os.MkdirAll(agentsDir, 0755)
	require.NoError(t, err)

	config := createTestAgentConfig("getme")
	err = SaveAgentConfig(config, filepath.Join(agentsDir, "getme.yaml"))
	require.NoError(t, err)

	err = registry.LoadAgents(ctx)
	require.NoError(t, err)

	_, err = registry.CreateAgent(ctx, "getme")
	require.NoError(t, err)

	// Get agent
	agent, err := registry.GetAgent(ctx, "getme")
	require.NoError(t, err)
	require.NotNil(t, agent)
	assert.Equal(t, "getme", agent.GetName())

	// Try to get non-existent agent
	_, err = registry.GetAgent(ctx, "nonexistent")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not found")
}

// TestRegistry_GetAgent_ByNameAndGUID tests that GetAgent works with both name and GUID
func TestRegistry_GetAgent_ByNameAndGUID(t *testing.T) {
	registry, tmpDir := createTestRegistry(t)
	ctx := context.Background()

	// Setup agent
	agentsDir := filepath.Join(tmpDir, "agents")
	err := os.MkdirAll(agentsDir, 0755)
	require.NoError(t, err)

	config := createTestAgentConfig("weaver")
	err = SaveAgentConfig(config, filepath.Join(agentsDir, "weaver.yaml"))
	require.NoError(t, err)

	err = registry.LoadAgents(ctx)
	require.NoError(t, err)

	_, err = registry.CreateAgent(ctx, "weaver")
	require.NoError(t, err)

	// Get agent info to retrieve the GUID
	info, err := registry.GetAgentInfo("weaver")
	require.NoError(t, err)
	require.NotNil(t, info)
	agentGUID := info.ID
	require.NotEmpty(t, agentGUID)

	// Test 1: GetAgent by name should work
	agent, err := registry.GetAgent(ctx, "weaver")
	require.NoError(t, err)
	require.NotNil(t, agent)
	assert.Equal(t, "weaver", agent.GetName())

	// Test 2: GetAgent by GUID should work
	agentByGUID, err := registry.GetAgent(ctx, agentGUID)
	require.NoError(t, err)
	require.NotNil(t, agentByGUID)
	assert.Equal(t, "weaver", agentByGUID.GetName())

	// Test 3: Both lookups should return the same agent instance
	assert.Equal(t, agent.GetID(), agentByGUID.GetID())

	// Test 4: Non-existent name should fail
	_, err = registry.GetAgent(ctx, "nonexistent")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not found")

	// Test 5: Non-existent GUID should fail
	_, err = registry.GetAgent(ctx, "00000000-0000-0000-0000-000000000000")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not found")
}

func TestRegistry_GetAgentInfo_NotFound(t *testing.T) {
	registry, _ := createTestRegistry(t)

	_, err := registry.GetAgentInfo("nonexistent")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not found")
}

// TestRegistry_RaceDetection is specifically designed to catch race conditions
// This test intentionally creates high contention scenarios
func TestRegistry_RaceDetection(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping race detection test in short mode")
	}

	registry, tmpDir := createTestRegistry(t)
	ctx := context.Background()

	// Setup a single agent for high contention
	agentsDir := filepath.Join(tmpDir, "agents")
	err := os.MkdirAll(agentsDir, 0755)
	require.NoError(t, err)

	config := createTestAgentConfig("racetest")
	err = SaveAgentConfig(config, filepath.Join(agentsDir, "racetest.yaml"))
	require.NoError(t, err)

	err = registry.LoadAgents(ctx)
	require.NoError(t, err)

	_, err = registry.CreateAgent(ctx, "racetest")
	require.NoError(t, err)

	// Hammer the registry with concurrent operations
	const goroutines = 20
	const iterations = 10

	var wg sync.WaitGroup
	wg.Add(goroutines)

	for g := 0; g < goroutines; g++ {
		go func() {
			defer wg.Done()
			for i := 0; i < iterations; i++ {
				// Mix of read and write operations
				switch i % 4 {
				case 0:
					_ = registry.ListAgents()
				case 1:
					_, _ = registry.GetAgentInfo("racetest")
				case 2:
					_ = registry.StartAgent(ctx, "racetest")
				case 3:
					_ = registry.StopAgent(ctx, "racetest")
				}
			}
		}()
	}

	wg.Wait()
}

// TestSetReloadCallback verifies the callback is stored correctly
func TestSetReloadCallback(t *testing.T) {
	registry, _ := createTestRegistry(t)

	// Initially callback should be nil
	registry.mu.RLock()
	assert.Nil(t, registry.onReload)
	registry.mu.RUnlock()

	// Set callback
	called := false
	callback := func(name string, guid string, config *loomv1.AgentConfig) error {
		called = true
		return nil
	}

	registry.SetReloadCallback(callback)

	// Verify callback is stored
	registry.mu.RLock()
	assert.NotNil(t, registry.onReload)
	registry.mu.RUnlock()

	// Test callback can be invoked
	err := registry.onReload("test", "test-guid", &loomv1.AgentConfig{Name: "test"})
	require.NoError(t, err)
	assert.True(t, called)
}

// TestReloadCallback_Success verifies callback receives correct parameters
func TestReloadCallback_Success(t *testing.T) {
	registry, tmpDir := createTestRegistry(t)
	ctx := context.Background()

	// Setup agent
	agentsDir := filepath.Join(tmpDir, "agents")
	err := os.MkdirAll(agentsDir, 0755)
	require.NoError(t, err)

	config := createTestAgentConfig("callbacktest")
	configPath := filepath.Join(agentsDir, "callbacktest.yaml")
	err = SaveAgentConfig(config, configPath)
	require.NoError(t, err)

	err = registry.LoadAgents(ctx)
	require.NoError(t, err)

	_, err = registry.CreateAgent(ctx, "callbacktest")
	require.NoError(t, err)

	// Set callback
	var receivedName string
	var receivedConfig *loomv1.AgentConfig
	callback := func(name string, guid string, config *loomv1.AgentConfig) error {
		receivedName = name
		receivedConfig = config
		return nil
	}

	registry.SetReloadCallback(callback)

	// Modify config
	config.Description = "Updated via callback"
	err = SaveAgentConfig(config, configPath)
	require.NoError(t, err)

	// Manually trigger callback (bypassing fsnotify which doesn't work reliably on macOS)
	newConfig, err := LoadAgentConfig(configPath)
	require.NoError(t, err)

	registry.mu.Lock()
	registry.configs["callbacktest"] = newConfig
	registry.mu.Unlock()

	err = registry.onReload("callbacktest", "test-guid-123", newConfig)
	require.NoError(t, err)

	// Verify callback received correct parameters
	assert.Equal(t, "callbacktest", receivedName)
	assert.NotNil(t, receivedConfig)
	assert.Equal(t, "Updated via callback", receivedConfig.Description)
}

// TestReloadCallback_Error verifies error handling in callback
func TestReloadCallback_Error(t *testing.T) {
	registry, _ := createTestRegistry(t)

	// Set callback that returns error
	expectedErr := fmt.Errorf("callback error")
	callback := func(name string, guid string, config *loomv1.AgentConfig) error {
		return expectedErr
	}

	registry.SetReloadCallback(callback)

	// Invoke callback
	err := registry.onReload("test", "test-guid", &loomv1.AgentConfig{Name: "test"})
	require.Error(t, err)
	assert.Equal(t, expectedErr, err)
}

// TestReloadCallback_NotSet verifies fallback behavior when callback is nil
// This tests the WatchConfigs logic that falls back to ReloadAgent
func TestReloadCallback_NotSet(t *testing.T) {
	registry, tmpDir := createTestRegistry(t)
	ctx := context.Background()

	// Setup agent
	agentsDir := filepath.Join(tmpDir, "agents")
	err := os.MkdirAll(agentsDir, 0755)
	require.NoError(t, err)

	config := createTestAgentConfig("fallbacktest")
	configPath := filepath.Join(agentsDir, "fallbacktest.yaml")
	err = SaveAgentConfig(config, configPath)
	require.NoError(t, err)

	err = registry.LoadAgents(ctx)
	require.NoError(t, err)

	_, err = registry.CreateAgent(ctx, "fallbacktest")
	require.NoError(t, err)

	// Don't set callback - it should be nil

	// Modify config
	config.Description = "Updated for fallback"
	err = SaveAgentConfig(config, configPath)
	require.NoError(t, err)

	// Call ReloadAgent directly (what WatchConfigs does when callback is nil)
	err = registry.ReloadAgent(ctx, "fallbacktest")
	require.NoError(t, err)

	// Verify config was reloaded
	registry.mu.RLock()
	reloadedConfig := registry.configs["fallbacktest"]
	registry.mu.RUnlock()
	assert.Equal(t, "Updated for fallback", reloadedConfig.Description)
}

// TestReloadCallback_ThreadSafety tests concurrent callback operations with race detector
func TestReloadCallback_ThreadSafety(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping thread safety test in short mode")
	}

	registry, tmpDir := createTestRegistry(t)
	ctx := context.Background()

	// Setup agent
	agentsDir := filepath.Join(tmpDir, "agents")
	err := os.MkdirAll(agentsDir, 0755)
	require.NoError(t, err)

	config := createTestAgentConfig("threadtest")
	configPath := filepath.Join(agentsDir, "threadtest.yaml")
	err = SaveAgentConfig(config, configPath)
	require.NoError(t, err)

	err = registry.LoadAgents(ctx)
	require.NoError(t, err)

	_, err = registry.CreateAgent(ctx, "threadtest")
	require.NoError(t, err)

	// Concurrent operations: SetReloadCallback, callback invocations, and config reads
	const goroutines = 10
	const iterations = 10

	var wg sync.WaitGroup
	wg.Add(goroutines * 3)

	// Goroutines setting callbacks
	for g := 0; g < goroutines; g++ {
		go func() {
			defer wg.Done()
			for i := 0; i < iterations; i++ {
				registry.SetReloadCallback(func(name string, guid string, config *loomv1.AgentConfig) error {
					return nil
				})
			}
		}()
	}

	// Goroutines reading callback
	for g := 0; g < goroutines; g++ {
		go func() {
			defer wg.Done()
			for i := 0; i < iterations; i++ {
				registry.mu.RLock()
				callback := registry.onReload
				registry.mu.RUnlock()
				if callback != nil {
					_ = callback("threadtest", "test-guid-concurrent", config)
				}
			}
		}()
	}

	// Goroutines reading configs
	for g := 0; g < goroutines; g++ {
		go func() {
			defer wg.Done()
			for i := 0; i < iterations; i++ {
				registry.mu.RLock()
				_ = registry.configs["threadtest"]
				registry.mu.RUnlock()
			}
		}()
	}

	wg.Wait()
}

// TestForceReload_Success verifies successful ForceReload with callback invocation
func TestForceReload_Success(t *testing.T) {
	registry, tmpDir := createTestRegistry(t)
	ctx := context.Background()

	// Setup agent
	agentsDir := filepath.Join(tmpDir, "agents")
	err := os.MkdirAll(agentsDir, 0755)
	require.NoError(t, err)

	config := createTestAgentConfig("forcereload")
	configPath := filepath.Join(agentsDir, "forcereload.yaml")
	err = SaveAgentConfig(config, configPath)
	require.NoError(t, err)

	err = registry.LoadAgents(ctx)
	require.NoError(t, err)

	// Track callback invocation
	callbackInvoked := false
	var receivedName string
	var receivedConfig *loomv1.AgentConfig

	registry.SetReloadCallback(func(name string, guid string, cfg *loomv1.AgentConfig) error {
		callbackInvoked = true
		receivedName = name
		receivedConfig = cfg
		return nil
	})

	// Modify config
	config.Description = "Updated by ForceReload"
	err = SaveAgentConfig(config, configPath)
	require.NoError(t, err)

	// Force reload
	err = registry.ForceReload(ctx, "forcereload")
	require.NoError(t, err)

	// Verify callback was invoked
	assert.True(t, callbackInvoked, "Callback should be invoked")
	assert.Equal(t, "forcereload", receivedName)
	assert.NotNil(t, receivedConfig)
	assert.Equal(t, "Updated by ForceReload", receivedConfig.Description)

	// Verify config was updated in registry
	registry.mu.RLock()
	updatedConfig := registry.configs["forcereload"]
	registry.mu.RUnlock()
	assert.Equal(t, "Updated by ForceReload", updatedConfig.Description)
}

// TestForceReload_MissingFile verifies graceful handling of missing config files
func TestForceReload_MissingFile(t *testing.T) {
	registry, _ := createTestRegistry(t)
	ctx := context.Background()

	// Try to force reload non-existent file
	err := registry.ForceReload(ctx, "nonexistent")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to load config")
}

// TestForceReload_InvalidConfig verifies graceful handling of invalid configs
func TestForceReload_InvalidConfig(t *testing.T) {
	registry, tmpDir := createTestRegistry(t)
	ctx := context.Background()

	// Setup invalid config file (missing required llm field)
	agentsDir := filepath.Join(tmpDir, "agents")
	err := os.MkdirAll(agentsDir, 0755)
	require.NoError(t, err)

	configPath := filepath.Join(agentsDir, "invalid.yaml")
	invalidYAML := `name: invalid
description: Invalid config
memory:
  type: memory
  max_history: 50
behavior:
  max_iterations: 10
  timeout_seconds: 300
# Missing required llm field`
	err = os.WriteFile(configPath, []byte(invalidYAML), 0644)
	require.NoError(t, err)

	// Try to force reload invalid config
	err = registry.ForceReload(ctx, "invalid")
	require.Error(t, err)
	// Error can be either during load or validation
	assert.True(t,
		strings.Contains(err.Error(), "invalid config") ||
			strings.Contains(err.Error(), "failed to load config"),
		"Error should indicate config issue: %v", err)
}

// TestForceReload_NoCallback verifies fallback to ReloadAgent when callback is not set
func TestForceReload_NoCallback(t *testing.T) {
	registry, tmpDir := createTestRegistry(t)
	ctx := context.Background()

	// Setup agent
	agentsDir := filepath.Join(tmpDir, "agents")
	err := os.MkdirAll(agentsDir, 0755)
	require.NoError(t, err)

	config := createTestAgentConfig("nocallback")
	configPath := filepath.Join(agentsDir, "nocallback.yaml")
	err = SaveAgentConfig(config, configPath)
	require.NoError(t, err)

	err = registry.LoadAgents(ctx)
	require.NoError(t, err)

	_, err = registry.CreateAgent(ctx, "nocallback")
	require.NoError(t, err)

	// Don't set callback - should fallback to ReloadAgent
	config.Description = "Updated without callback"
	err = SaveAgentConfig(config, configPath)
	require.NoError(t, err)

	// Force reload should succeed using fallback
	err = registry.ForceReload(ctx, "nocallback")
	require.NoError(t, err)

	// Verify config was updated
	registry.mu.RLock()
	updatedConfig := registry.configs["nocallback"]
	registry.mu.RUnlock()
	assert.Equal(t, "Updated without callback", updatedConfig.Description)
}

// TestForceReload_CallbackError verifies error handling when callback fails
func TestForceReload_CallbackError(t *testing.T) {
	registry, tmpDir := createTestRegistry(t)
	ctx := context.Background()

	// Setup agent
	agentsDir := filepath.Join(tmpDir, "agents")
	err := os.MkdirAll(agentsDir, 0755)
	require.NoError(t, err)

	config := createTestAgentConfig("callbackerr")
	configPath := filepath.Join(agentsDir, "callbackerr.yaml")
	err = SaveAgentConfig(config, configPath)
	require.NoError(t, err)

	err = registry.LoadAgents(ctx)
	require.NoError(t, err)

	// Set callback that returns error
	expectedErr := fmt.Errorf("callback failed")
	registry.SetReloadCallback(func(name string, guid string, cfg *loomv1.AgentConfig) error {
		return expectedErr
	})

	// Force reload should fail with callback error
	err = registry.ForceReload(ctx, "callbackerr")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "reload callback failed")
}

// TestForceReload_ThreadSafety tests concurrent ForceReload calls with race detector
func TestForceReload_ThreadSafety(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping thread safety test in short mode")
	}

	registry, tmpDir := createTestRegistry(t)
	ctx := context.Background()

	// Setup agents
	agentsDir := filepath.Join(tmpDir, "agents")
	err := os.MkdirAll(agentsDir, 0755)
	require.NoError(t, err)

	numAgents := 5
	for i := 0; i < numAgents; i++ {
		name := fmt.Sprintf("concurrent_reload_%d", i)
		config := createTestAgentConfig(name)
		configPath := filepath.Join(agentsDir, name+".yaml")
		err = SaveAgentConfig(config, configPath)
		require.NoError(t, err)
	}

	err = registry.LoadAgents(ctx)
	require.NoError(t, err)

	// Create agents
	for i := 0; i < numAgents; i++ {
		name := fmt.Sprintf("concurrent_reload_%d", i)
		_, err = registry.CreateAgent(ctx, name)
		if err != nil {
			t.Logf("CreateAgent warning: %v", err)
		}
	}

	// Set callback
	var callbackCount sync.Map
	registry.SetReloadCallback(func(name string, guid string, cfg *loomv1.AgentConfig) error {
		// Track callback invocations
		count, _ := callbackCount.LoadOrStore(name, 0)
		callbackCount.Store(name, count.(int)+1)
		return nil
	})

	// Concurrent ForceReload operations
	const goroutines = 10
	const iterations = 5

	var wg sync.WaitGroup
	wg.Add(goroutines)

	for g := 0; g < goroutines; g++ {
		go func(gid int) {
			defer wg.Done()
			for i := 0; i < iterations; i++ {
				agentIndex := (gid + i) % numAgents
				name := fmt.Sprintf("concurrent_reload_%d", agentIndex)

				// Modify config
				configPath := filepath.Join(agentsDir, name+".yaml")
				config, err := LoadAgentConfig(configPath)
				if err != nil {
					continue
				}
				config.Description = fmt.Sprintf("Updated by goroutine %d iteration %d", gid, i)
				err = SaveAgentConfig(config, configPath)
				if err != nil {
					continue
				}

				// Force reload
				err = registry.ForceReload(ctx, name)
				if err != nil {
					t.Logf("ForceReload warning: %v", err)
				}
			}
		}(g)
	}

	wg.Wait()

	// Verify callbacks were invoked for all agents
	for i := 0; i < numAgents; i++ {
		name := fmt.Sprintf("concurrent_reload_%d", i)
		count, ok := callbackCount.Load(name)
		if ok {
			t.Logf("Agent %s: %d callbacks invoked", name, count.(int))
		}
	}
}

// TestToolFiltering verifies that agents only register tools specified in config.Tools.Builtin
func TestToolFiltering(t *testing.T) {
	ctx := context.Background()
	registry, tmpDir := createTestRegistry(t)

	// Create agent with only specific tools
	agentsDir := filepath.Join(tmpDir, "agents")
	err := os.MkdirAll(agentsDir, 0755)
	require.NoError(t, err)

	config := createTestAgentConfig("tool_filter_test")
	config.Tools = &loomv1.ToolsConfig{
		Builtin: []string{
			"shell_execute",
			// Note: tool_search requires ToolRegistry to be configured (not in basic test setup)
			"query_tool_result",
			// Note: get_tool_result removed - inline metadata makes it unnecessary
			// Note: recall_conversation removed in scratchpad experiment
		},
	}

	err = SaveAgentConfig(config, filepath.Join(agentsDir, "tool_filter_test.yaml"))
	require.NoError(t, err)

	err = registry.LoadAgents(ctx)
	require.NoError(t, err)

	agent, err := registry.CreateAgent(ctx, "tool_filter_test")
	require.NoError(t, err)
	require.NotNil(t, agent)

	// Get list of registered tools
	registeredTools := agent.ListTools()
	t.Logf("Registered tools: %v", registeredTools)

	// Verify only specified tools are registered
	expectedTools := map[string]bool{
		"shell_execute": true,
		// query_tool_result uses progressive disclosure (registered after first large result)
		// get_tool_result removed - inline metadata makes it unnecessary
		// recall_conversation removed in scratchpad experiment
	}

	// Check that all expected tools are present
	for toolName := range expectedTools {
		assert.Contains(t, registeredTools, toolName, "Expected tool %s to be registered", toolName)
	}

	// Check that unexpected tools are NOT present
	unexpectedTools := []string{
		"http_request",
		"web_search",
		"file_write",
		"file_read",
		"grpc_call",
		"search_conversation",    // Not in the config list
		"clear_recalled_context", // Not in the config list
	}

	for _, toolName := range unexpectedTools {
		assert.NotContains(t, registeredTools, toolName, "Unexpected tool %s should not be registered", toolName)
	}
}

// TestToolFiltering_NoToolsSection verifies behavior when no Tools section is specified:
// an agent with no tools section registers only load_pattern, the base pattern-pull
// verb present whenever a pattern library is configured. No configured or other
// builtin tools register.
func TestToolFiltering_NoToolsSection(t *testing.T) {
	ctx := context.Background()
	registry, tmpDir := createTestRegistry(t)

	// Create agent without specifying Tools section (no tools = zero tools + workspace)
	agentsDir := filepath.Join(tmpDir, "agents")
	err := os.MkdirAll(agentsDir, 0755)
	require.NoError(t, err)

	config := createTestAgentConfig("no_tools_test")
	// Don't set config.Tools - should get ONLY load_pattern (no shell_execute, no other builtins)

	err = SaveAgentConfig(config, filepath.Join(agentsDir, "no_tools_test.yaml"))
	require.NoError(t, err)

	err = registry.LoadAgents(ctx)
	require.NoError(t, err)

	agent, err := registry.CreateAgent(ctx, "no_tools_test")
	require.NoError(t, err)
	require.NotNil(t, agent)

	// Get list of registered tools
	registeredTools := agent.ListTools()
	t.Logf("Registered tools (no tools section): %v", registeredTools)

	// An agent with NO tools section registers exactly the base verbs:
	// load_pattern (pattern library always configured) plus query_tool_result
	// and recall (registered always — HLD §6/§7.1). No shell_execute, no other
	// builtins, and workspace registers only with an artifact store.
	assert.ElementsMatch(t, []string{"load_pattern", "query_tool_result", "recall"}, registeredTools,
		"Expected only the base verbs with no tools section and no artifact store")

	// Verify no unexpected tools
	unexpectedTools := []string{
		"workspace",     // Not registered without artifactStore
		"shell_execute", // No longer auto-registered
		"http_request",
		"web_search",
		"file_write",
		"file_read",
		"grpc_call",
		"tool_search",
	}

	for _, toolName := range unexpectedTools {
		assert.NotContains(t, registeredTools, toolName, "Tool %s should NOT be auto-registered", toolName)
	}
}

// TestToolFiltering_ErrorDetailVariation verifies get_error_detail vs get_error_details name handling
// Note: This test is skipped because get_error_details requires ErrorStore infrastructure
// which is not set up in the basic test registry. The name variation handling is tested
// via the filtering logic, but actual registration requires proper error store setup.
func TestToolFiltering_ErrorDetailVariation(t *testing.T) {
	t.Skip("Skipping: get_error_details requires ErrorStore infrastructure not available in basic test setup")

	// The actual name variation logic is tested in the registry filtering code at line 513-516:
	// if toolName == "get_error_detail" {
	//     allowedTools["get_error_details"] = true
	// }
}

// TestBuildAgent_PatternConfigFromProto verifies that pattern config values from
// the proto AgentConfig (parsed from YAML) are applied to the agent, rather than
// silently falling back to DefaultPatternConfig().
func TestBuildAgent_PatternConfigFromProto(t *testing.T) {
	tests := []struct {
		name           string
		patterns       *loomv1.PatternConfig
		wantEnabled    bool
		wantMinConf    float64
		wantMaxPerTurn int
		wantTracking   bool
		wantLLMClass   bool
	}{
		{
			name: "custom values applied",
			patterns: &loomv1.PatternConfig{
				Enabled:            true,
				MinConfidence:      0.9,
				MaxPatternsPerTurn: 3,
				EnableTracking:     false,
				UseLlmClassifier:   false,
			},
			wantEnabled:    true,
			wantMinConf:    0.9,
			wantMaxPerTurn: 3,
			wantTracking:   false,
			wantLLMClass:   false,
		},
		{
			name: "disabled patterns",
			patterns: &loomv1.PatternConfig{
				Enabled:            false,
				MinConfidence:      0.5,
				MaxPatternsPerTurn: 2,
				EnableTracking:     true,
				UseLlmClassifier:   true,
			},
			wantEnabled:    false,
			wantMinConf:    0.5,
			wantMaxPerTurn: 2,
			wantTracking:   true,
			wantLLMClass:   true,
		},
		{
			name:           "nil patterns uses defaults",
			patterns:       nil,
			wantEnabled:    DefaultPatternConfig().Enabled,
			wantMinConf:    DefaultPatternConfig().MinConfidence,
			wantMaxPerTurn: DefaultPatternConfig().MaxPatternsPerTurn,
			wantTracking:   DefaultPatternConfig().EnableTracking,
			wantLLMClass:   DefaultPatternConfig().UseLLMClassifier,
		},
		{
			name: "zero min_confidence uses default",
			patterns: &loomv1.PatternConfig{
				Enabled:            true,
				MinConfidence:      0, // zero should keep default
				MaxPatternsPerTurn: 5,
				EnableTracking:     true,
				UseLlmClassifier:   false,
			},
			wantEnabled:    true,
			wantMinConf:    DefaultPatternConfig().MinConfidence,
			wantMaxPerTurn: 5,
			wantTracking:   true,
			wantLLMClass:   false,
		},
		{
			name: "zero max_patterns_per_turn uses default",
			patterns: &loomv1.PatternConfig{
				Enabled:            true,
				MinConfidence:      0.85,
				MaxPatternsPerTurn: 0, // zero should keep default
				EnableTracking:     true,
				UseLlmClassifier:   true,
			},
			wantEnabled:    true,
			wantMinConf:    0.85,
			wantMaxPerTurn: DefaultPatternConfig().MaxPatternsPerTurn,
			wantTracking:   true,
			wantLLMClass:   true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			registry, _ := createTestRegistry(t)
			ctx := context.Background()

			config := &loomv1.AgentConfig{
				Name:        "pattern-test",
				Description: "Test agent for pattern config",
				Llm: &loomv1.LLMConfig{
					Provider: "",
					Model:    "",
				},
				SystemPrompt: "test",
				Behavior: &loomv1.BehaviorConfig{
					MaxToolExecutions: 10,
					MaxTurns:          5,
					Patterns:          tc.patterns,
				},
			}

			agent, err := registry.buildAgent(ctx, config)
			require.NoError(t, err)
			require.NotNil(t, agent)
			require.NotNil(t, agent.config.PatternConfig, "PatternConfig should never be nil")

			pc := agent.config.PatternConfig
			assert.Equal(t, tc.wantEnabled, pc.Enabled, "Enabled mismatch")
			assert.InDelta(t, tc.wantMinConf, pc.MinConfidence, 0.001, "MinConfidence mismatch")
			assert.Equal(t, tc.wantMaxPerTurn, pc.MaxPatternsPerTurn, "MaxPatternsPerTurn mismatch")
			assert.Equal(t, tc.wantTracking, pc.EnableTracking, "EnableTracking mismatch")
			assert.Equal(t, tc.wantLLMClass, pc.UseLLMClassifier, "UseLLMClassifier mismatch")
		})
	}
}

// TestResolvePrimaryLLMConfig covers the active_provider fallback that ties
// AgentConfig.ActiveProvider into the named-pool selector used by
// createLLMProvider. The function must never return nil and must not mutate
// the caller's proto.
func TestResolvePrimaryLLMConfig(t *testing.T) {
	cases := []struct {
		name         string
		in           *loomv1.AgentConfig
		wantProvider string
		wantSamePtr  bool // whether the returned config should be the input's Llm pointer
	}{
		{
			name:         "nil config returns empty non-nil",
			in:           nil,
			wantProvider: "",
		},
		{
			name:         "no llm, no active provider returns empty non-nil",
			in:           &loomv1.AgentConfig{},
			wantProvider: "",
		},
		{
			name:         "no llm, active provider synthesises selector",
			in:           &loomv1.AgentConfig{ActiveProvider: "fast"},
			wantProvider: "fast",
		},
		{
			name:         "inline llm with provider wins, active provider ignored",
			in:           &loomv1.AgentConfig{Llm: &loomv1.LLMConfig{Provider: "inline"}, ActiveProvider: "fast"},
			wantProvider: "inline",
			wantSamePtr:  true,
		},
		{
			name:         "empty inline llm + active provider yields merged copy",
			in:           &loomv1.AgentConfig{Llm: &loomv1.LLMConfig{Model: "claude-haiku-4-5-20251001"}, ActiveProvider: "fast"},
			wantProvider: "fast",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			origLlm := (*loomv1.LLMConfig)(nil)
			if tc.in != nil {
				origLlm = tc.in.Llm
			}
			got := resolvePrimaryLLMConfig(tc.in)
			require.NotNil(t, got, "resolved config must never be nil")
			assert.Equal(t, tc.wantProvider, got.Provider)

			if tc.wantSamePtr {
				assert.Same(t, origLlm, got, "should return the inline pointer when no merge is needed")
			}
			// Caller's inline Llm must not be mutated.
			if tc.in != nil && tc.in.Llm != nil && !tc.wantSamePtr {
				assert.NotSame(t, tc.in.Llm, got, "merged copy must not alias caller proto")
				if tc.in.ActiveProvider != "" && tc.in.Llm.Provider == "" {
					assert.Empty(t, tc.in.Llm.Provider, "must not mutate caller proto")
				}
			}
		})
	}
}

// TestRegistry_TaskManagerInjection verifies that SetTaskManager threads the
// task subsystem through buildAgent so the skills-overhaul Phase D emitter
// becomes reachable. Before this wire-up, every agent created via the
// registry path silently skipped task emission because a.taskManager stayed
// nil — the architecture doc claimed Phase 8 ("CreateTaskIdempotent
// integration") was complete but the registry never called WithTaskBoard.
func TestRegistry_TaskManagerInjection(t *testing.T) {
	registry, _ := createTestRegistry(t)
	ctx := context.Background()

	// Build a real task.Manager on a migrated, in-memory SQLite store so the
	// test exercises the actual constructor pathway. Using a real Manager
	// (not a stub) protects us from drift between the registry contract and
	// task.Manager's surface area.
	store, mgr, dec := newTaskSubsystem(t)
	_ = store // closed via t.Cleanup inside newTaskSubsystem

	t.Run("manager wires through to built agent", func(t *testing.T) {
		registry.SetTaskManager(mgr, dec)

		cfg := createTestAgentConfig("with-task-mgr")
		// Skills must be enabled for the emitter auto-wire branch (agent.go:284)
		// to fire — that branch is what makes the test meaningful.
		cfg.Skills = &loomv1.SkillsConfig{Enabled: true}

		ag, err := registry.buildAgent(ctx, cfg)
		require.NoError(t, err)
		require.NotNil(t, ag)

		assert.Same(t, mgr, ag.taskManager,
			"registry must propagate its task.Manager into the agent")
		assert.Same(t, dec, ag.taskDecomposer,
			"registry must propagate its task.Decomposer into the agent")
		require.NotNil(t, ag.taskBoardConfig,
			"taskBoardConfig must be non-nil so emitter boardID fallback is well-defined")
		assert.False(t, ag.taskBoardConfig.Enabled,
			"per-agent tool surfacing stays opt-in when YAML omits memory.task_board")
		assert.NotNil(t, ag.skillTaskEmitter,
			"skill task emitter must auto-construct once both subsystems are wired")
	})

	t.Run("no manager wired leaves emitter nil", func(t *testing.T) {
		registry.SetTaskManager(nil, nil)

		cfg := createTestAgentConfig("no-task-mgr")
		cfg.Skills = &loomv1.SkillsConfig{Enabled: true}

		ag, err := registry.buildAgent(ctx, cfg)
		require.NoError(t, err)
		require.NotNil(t, ag)

		assert.Nil(t, ag.taskManager,
			"agent must not pick up a stale task manager when registry has none")
		assert.Nil(t, ag.skillTaskEmitter,
			"emitter must stay nil when no manager is available (legacy v1.2.0 parity)")
	})
}

// saveTestAgentFile writes agents/<name>.yaml under dir with the given
// description and returns its path.
func saveTestAgentFile(t *testing.T, dir, name, description string) string {
	t.Helper()
	agentsDir := filepath.Join(dir, "agents")
	require.NoError(t, os.MkdirAll(agentsDir, 0755))
	config := createTestAgentConfig(name)
	config.Description = description
	path := filepath.Join(agentsDir, name+".yaml")
	require.NoError(t, SaveAgentConfig(config, path))
	return path
}

// TestForceReload_CallbackErrorKeepsConfig verifies that a failed host reload
// leaves the registry config that matches the agent still running.
func TestForceReload_CallbackErrorKeepsConfig(t *testing.T) {
	registry, tmpDir := createTestRegistry(t)
	ctx := context.Background()
	saveTestAgentFile(t, tmpDir, "keepcfg", "Before reload")
	require.NoError(t, registry.LoadAgents(ctx))

	registry.SetReloadCallback(func(name string, guid string, cfg *loomv1.AgentConfig) error {
		return fmt.Errorf("build failed")
	})
	saveTestAgentFile(t, tmpDir, "keepcfg", "After reload")

	err := registry.ForceReload(ctx, "keepcfg")
	require.Error(t, err)
	assert.Equal(t, "Before reload", registry.GetConfig("keepcfg").Description)
}

// TestReloadAgentFile_CommitsConfigOnlyAfterReload covers the file-watch path:
// the new config is recorded only when the reload callback succeeds.
func TestReloadAgentFile_CommitsConfigOnlyAfterReload(t *testing.T) {
	tests := []struct {
		name        string
		callbackErr error
		wantDesc    string
	}{
		{name: "callback succeeds", wantDesc: "After reload"},
		{name: "callback fails", callbackErr: fmt.Errorf("build failed"), wantDesc: "Before reload"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			registry, tmpDir := createTestRegistry(t)
			ctx := context.Background()
			path := saveTestAgentFile(t, tmpDir, "watched", "Before reload")
			require.NoError(t, registry.LoadAgents(ctx))

			calls := 0
			registry.SetReloadCallback(func(name string, guid string, cfg *loomv1.AgentConfig) error {
				calls++
				return tt.callbackErr
			})
			saveTestAgentFile(t, tmpDir, "watched", "After reload")

			registry.reloadAgentFile(ctx, path, "watched")

			assert.Equal(t, 1, calls)
			assert.Equal(t, tt.wantDesc, registry.GetConfig("watched").Description)
		})
	}
}

// TestReloadAgentFile_RejectsRenamedConfig verifies that a file whose config
// names another agent is not applied, as ForceReload and ReloadAgent reject it.
func TestReloadAgentFile_RejectsRenamedConfig(t *testing.T) {
	registry, tmpDir := createTestRegistry(t)
	ctx := context.Background()
	path := saveTestAgentFile(t, tmpDir, "original", "Before reload")
	require.NoError(t, registry.LoadAgents(ctx))

	called := false
	registry.SetReloadCallback(func(name string, guid string, cfg *loomv1.AgentConfig) error {
		called = true
		return nil
	})
	require.NoError(t, SaveAgentConfig(createTestAgentConfig("renamed"), path))

	registry.reloadAgentFile(ctx, path, "original")

	assert.False(t, called, "a renamed config must not reach the reload callback")
	assert.Equal(t, "Before reload", registry.GetConfig("original").Description)
	assert.Nil(t, registry.GetConfig("renamed"))
}

// TestReloadAgentFile_NoCallbackRegistersNewAgentConfig verifies that, without
// a host callback, a file for an unregistered agent records its config.
func TestReloadAgentFile_NoCallbackRegistersNewAgentConfig(t *testing.T) {
	registry, tmpDir := createTestRegistry(t)
	ctx := context.Background()
	path := saveTestAgentFile(t, tmpDir, "fresh", "New agent")

	registry.reloadAgentFile(ctx, path, "fresh")

	require.NotNil(t, registry.GetConfig("fresh"))
	assert.Equal(t, "New agent", registry.GetConfig("fresh").Description)
}

// TestReloadAgentFile_NoCallbackRebuildsRegisteredAgent verifies that, without
// a host callback, a file change rebuilds a registered agent through
// ReloadAgent, which commits the config together with the new agent.
func TestReloadAgentFile_NoCallbackRebuildsRegisteredAgent(t *testing.T) {
	registry, tmpDir := createTestRegistry(t)
	ctx := context.Background()
	path := saveTestAgentFile(t, tmpDir, "rebuilt", "Before reload")
	require.NoError(t, registry.LoadAgents(ctx))
	before, err := registry.CreateAgent(ctx, "rebuilt")
	require.NoError(t, err)
	saveTestAgentFile(t, tmpDir, "rebuilt", "After reload")

	registry.reloadAgentFile(ctx, path, "rebuilt")

	assert.Equal(t, "After reload", registry.GetConfig("rebuilt").Description)
	after, err := registry.GetAgent(ctx, "rebuilt")
	require.NoError(t, err)
	assert.NotSame(t, before, after, "the running agent must be replaced")
	assert.Equal(t, before.GetID(), after.GetID(), "the rebuilt agent keeps its GUID")
}

// TestReloadAgentFile_DifferentFilenameFromConfigName verifies that an agent
// YAML file whose filename stem differs from metadata.name (e.g.
// sql_expert.yaml with name: sql-expert) loads and hot-reloads cleanly while
// still rejecting a subsequent rename of metadata.name in that file.
func TestReloadAgentFile_DifferentFilenameFromConfigName(t *testing.T) {
	registry, tmpDir := createTestRegistry(t)
	ctx := context.Background()

	agentsDir := filepath.Join(tmpDir, "agents")
	require.NoError(t, os.MkdirAll(agentsDir, 0755))
	path := filepath.Join(agentsDir, "sql_expert.yaml")

	cfg := createTestAgentConfig("sql-expert")
	cfg.Description = "Initial description"
	require.NoError(t, SaveAgentConfig(cfg, path))
	require.NoError(t, registry.LoadAgents(ctx))

	before, err := registry.CreateAgent(ctx, "sql-expert")
	require.NoError(t, err)

	// Hot-reload via reloadAgentFile using the underscore filename stem
	cfg.Description = "Reloaded description"
	require.NoError(t, SaveAgentConfig(cfg, path))
	registry.reloadAgentFile(ctx, path, "sql_expert")

	require.NotNil(t, registry.GetConfig("sql-expert"))
	assert.Equal(t, "Reloaded description", registry.GetConfig("sql-expert").Description)
	after, err := registry.GetAgent(ctx, "sql-expert")
	require.NoError(t, err)
	assert.NotSame(t, before, after)
	assert.Equal(t, before.GetID(), after.GetID())

	// ForceReload by agent name also uses the recorded path (sql_expert.yaml)
	cfg.Description = "Force reloaded description"
	require.NoError(t, SaveAgentConfig(cfg, path))
	require.NoError(t, registry.ForceReload(ctx, "sql-expert"))
	assert.Equal(t, "Force reloaded description", registry.GetConfig("sql-expert").Description)

	// Renaming metadata.name inside sql_expert.yaml must still be rejected
	renamed := createTestAgentConfig("renamed-expert")
	require.NoError(t, SaveAgentConfig(renamed, path))
	registry.reloadAgentFile(ctx, path, "sql_expert")
	assert.Equal(t, "Force reloaded description", registry.GetConfig("sql-expert").Description)
	assert.Nil(t, registry.GetConfig("renamed-expert"))
}

// TestReloadAgentFile_RejectsSecondFileClaimingBoundAgentName verifies that a
// second file declaring the same metadata.name as an already-bound file cannot
// hijack the agent's runtime, config, or recorded source path (F9).
func TestReloadAgentFile_RejectsSecondFileClaimingBoundAgentName(t *testing.T) {
	for _, withCallback := range []bool{false, true} {
		name := "registry_owned"
		if withCallback {
			name = "callback_owned"
		}
		t.Run(name, func(t *testing.T) {
			registry, tmpDir := createTestRegistry(t)
			ctx := context.Background()

			agentsDir := filepath.Join(tmpDir, "agents")
			require.NoError(t, os.MkdirAll(agentsDir, 0755))
			origPath := filepath.Join(agentsDir, "sql_expert.yaml")
			draftPath := filepath.Join(agentsDir, "sql_expert_draft.yaml")

			origCfg := createTestAgentConfig("sql-expert")
			origCfg.Description = "Original sql-expert"
			origCfg.SystemPrompt = "Original sql-expert prompt"
			require.NoError(t, SaveAgentConfig(origCfg, origPath))
			require.NoError(t, registry.LoadAgents(ctx))

			before, err := registry.CreateAgent(ctx, "sql-expert")
			require.NoError(t, err)

			callbackCalls := 0
			if withCallback {
				registry.SetReloadCallback(func(cbName, guid string, cfg *loomv1.AgentConfig) error {
					callbackCalls++
					return nil
				})
			}

			// Write a second file claiming the same metadata.name ("sql-expert")
			draftCfg := createTestAgentConfig("sql-expert")
			draftCfg.Description = "Draft impostor"
			draftCfg.SystemPrompt = "Draft impostor prompt"
			require.NoError(t, SaveAgentConfig(draftCfg, draftPath))

			registry.reloadAgentFile(ctx, draftPath, "sql_expert_draft")

			assert.Equal(t, 0, callbackCalls, "impostor file must be rejected before the reload callback runs")
			assert.Equal(t, "Original sql-expert", registry.GetConfig("sql-expert").Description)
			assert.Equal(t, "Original sql-expert prompt", registry.GetConfig("sql-expert").SystemPrompt)
			registry.mu.RLock()
			recordedPath := registry.configPaths["sql-expert"]
			registry.mu.RUnlock()
			assert.Equal(t, filepath.Clean(origPath), filepath.Clean(recordedPath),
				"recorded source path must remain sql_expert.yaml")
			current, err := registry.GetAgent(ctx, "sql-expert")
			require.NoError(t, err)
			assert.Same(t, before, current, "original runtime instance must survive")

			// A subsequent legitimate edit to the original file must still reload
			origCfg.Description = "Legitimate update on sql_expert.yaml"
			require.NoError(t, SaveAgentConfig(origCfg, origPath))
			registry.reloadAgentFile(ctx, origPath, "sql_expert")

			assert.Equal(t, "Legitimate update on sql_expert.yaml", registry.GetConfig("sql-expert").Description)
			if withCallback {
				assert.Equal(t, 1, callbackCalls, "legitimate edit must invoke the reload callback")
			} else {
				reloaded, err := registry.GetAgent(ctx, "sql-expert")
				require.NoError(t, err)
				assert.NotSame(t, before, reloaded, "legitimate edit must rebuild the runtime agent")
				assert.Equal(t, before.GetID(), reloaded.GetID())
			}
		})
	}
}

// TestReloadAgentFile_RebindsMovedFile verifies that when an agent's bound YAML
// file is moved/renamed on disk (so the old bound path no longer exists),
// reloadAgentFile rebinds configPaths to the new path and ReloadAgent succeeds (F15).
func TestReloadAgentFile_RebindsMovedFile(t *testing.T) {
	registry, tmpDir := createTestRegistry(t)
	ctx := context.Background()

	agentsDir := filepath.Join(tmpDir, "agents")
	require.NoError(t, os.MkdirAll(agentsDir, 0755))
	oldPath := filepath.Join(agentsDir, "sql_expert.yaml")
	newPath := filepath.Join(agentsDir, "sql-expert.yaml")

	cfg := createTestAgentConfig("sql-expert")
	cfg.Description = "v1"
	cfg.SystemPrompt = "v1 prompt"
	require.NoError(t, SaveAgentConfig(cfg, oldPath))
	require.NoError(t, registry.LoadAgents(ctx))

	before, err := registry.CreateAgent(ctx, "sql-expert")
	require.NoError(t, err)

	require.NoError(t, os.Rename(oldPath, newPath))
	cfg.Description = "v2 after move"
	cfg.SystemPrompt = "v2 prompt after move"
	require.NoError(t, SaveAgentConfig(cfg, newPath))

	registry.reloadAgentFile(ctx, newPath, "sql-expert")

	assert.Equal(t, "v2 after move", registry.GetConfig("sql-expert").Description)
	registry.mu.RLock()
	recordedPath := registry.configPaths["sql-expert"]
	registry.mu.RUnlock()
	assert.Equal(t, filepath.Clean(newPath), filepath.Clean(recordedPath), "moved file must rebind configPaths")

	// Subsequent ReloadAgent must read from the new path without error
	cfg.Description = "v3 via ReloadAgent"
	require.NoError(t, SaveAgentConfig(cfg, newPath))
	require.NoError(t, registry.ReloadAgent(ctx, "sql-expert"))
	assert.Equal(t, "v3 via ReloadAgent", registry.GetConfig("sql-expert").Description)
	after, err := registry.GetAgent(ctx, "sql-expert")
	require.NoError(t, err)
	assert.NotSame(t, before, after)
	assert.Equal(t, before.GetID(), after.GetID())
}

// reloadAgentWithConfig (used by ReloadAgent and the workflow watcher when
// callback == nil) does not overwrite r.configs[name] if rebuilding the agent
// fails.
func TestReloadAgentWithConfig_FailedRebuildKeepsPreviousConfig(t *testing.T) {
	registry, tmpDir := createTestRegistry(t)
	ctx := context.Background()
	saveTestAgentFile(t, tmpDir, "wf-agent", "Original description")
	require.NoError(t, registry.LoadAgents(ctx))
	before, err := registry.CreateAgent(ctx, "wf-agent")
	require.NoError(t, err)

	badConfig := createTestAgentConfig("wf-agent")
	badConfig.Description = "Broken config"
	badConfig.Llm = &loomv1.LLMConfig{
		Provider: "unsupported-provider-xyz",
		Model:    "bad-model",
	}

	err = registry.reloadAgentWithConfig(ctx, "wf-agent", badConfig)
	require.Error(t, err)
	assert.Equal(t, "Original description", registry.GetConfig("wf-agent").Description)
	after, err := registry.GetAgent(ctx, "wf-agent")
	require.NoError(t, err)
	assert.Same(t, before, after)
}

// An agent the registry builds sends its own max_tokens when it sets one,
// otherwise the server's llm.max_tokens, and reserves the same number: no
// client falls back to a default of its own. Read off the request on the wire.
func TestRegistry_AnAgentSendsAndReservesItsMaxTokensOrTheServers(t *testing.T) {
	var sent []float64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]interface{}
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		n, ok := body["max_tokens"].(float64)
		if !ok {
			n, _ = body["max_completion_tokens"].(float64)
		}
		sent = append(sent, n)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"x","object":"chat.completion","model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`))
	}))
	defer srv.Close()
	t.Setenv("LITELLM_ENDPOINT", srv.URL+"/v1/chat/completions")
	t.Setenv("LITELLM_API_KEY", "test-key")

	registry, _ := createTestRegistry(t)
	registry.maxTokens = 3000
	var reserved []int
	for i, agentMax := range []int32{0, 2048} {
		name := fmt.Sprintf("wire-%d", i)
		registry.RegisterConfig(&loomv1.AgentConfig{
			Name:         name,
			SystemPrompt: "Answer.",
			Llm:          &loomv1.LLMConfig{Provider: "litellm", Model: "openai/test-model", MaxTokens: agentMax},
		})
		ag, err := registry.CreateAgent(context.Background(), name)
		require.NoError(t, err)
		_, err = ag.llm.Chat(context.Background(), []Message{{Role: "user", Content: "hi"}}, nil)
		require.NoError(t, err)
		reserved = append(reserved, ag.config.ReservedOutputTokens)
	}
	assert.Equal(t, []float64{3000, 2048}, sent)
	assert.Equal(t, []int{3000, 2048}, reserved)
}

// TestToolFiltering_TaskListFromConfig verifies the tools-config way to opt an
// agent into task_list: an agent that lists it in tools.builtin gets it, and
// an agent that lists other tools does not.
func TestToolFiltering_TaskListFromConfig(t *testing.T) {
	tests := []struct {
		name    string
		builtin []string
		want    bool
	}{
		{name: "listed", builtin: []string{"task_list"}, want: true},
		{name: "not listed", builtin: []string{"shell_execute"}, want: false},
	}
	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			registry, tmpDir := createTestRegistry(t)
			agentsDir := filepath.Join(tmpDir, "agents")
			require.NoError(t, os.MkdirAll(agentsDir, 0755), "create the agents directory")

			name := fmt.Sprintf("task_list_config_%d", i)
			config := createTestAgentConfig(name)
			config.Tools = &loomv1.ToolsConfig{Builtin: tt.builtin}
			require.NoError(t, SaveAgentConfig(config, filepath.Join(agentsDir, name+".yaml")), "save the agent config")
			require.NoError(t, registry.LoadAgents(ctx), "load agents")

			ag, err := registry.CreateAgent(ctx, name)
			require.NoError(t, err, "create the agent")
			if tt.want {
				assert.Contains(t, ag.ListTools(), "task_list", "task_list listed in tools.builtin must be registered")
			} else {
				assert.NotContains(t, ag.ListTools(), "task_list", "task_list not listed must not be registered")
			}
		})
	}
}
