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
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/llm"
	llmtypes "github.com/teradata-labs/loom/pkg/llm/types"
	"github.com/teradata-labs/loom/pkg/observability"
	"github.com/teradata-labs/loom/pkg/shuttle"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

// roleMockLLM is a configurable mock LLM provider for role-specific testing.
// Unlike the simple mockLLMProvider in registry_test.go, this mock supports
// configurable name/model to distinguish different role-specific providers.
type roleMockLLM struct {
	providerName string
	modelName    string
}

func (m *roleMockLLM) Chat(_ context.Context, _ []llmtypes.Message, _ []shuttle.Tool) (*llmtypes.LLMResponse, error) {
	return &llmtypes.LLMResponse{
		Content:    "Mock response from " + m.providerName,
		StopReason: "end_turn",
	}, nil
}

func (m *roleMockLLM) Name() string  { return m.providerName }
func (m *roleMockLLM) Model() string { return m.modelName }

// newRoleMockLLM creates a mock LLM provider with the given name and model.
func newRoleMockLLM(name, model string) *roleMockLLM {
	return &roleMockLLM{providerName: name, modelName: model}
}

// createRoleTestAgent creates a minimal Agent for role LLM testing.
// It uses NewAgent to ensure all internal state (tools, memory, config) is
// properly initialized, then applies optional WithXxxLLM options.
func createRoleTestAgent(mainLLM LLMProvider, opts ...Option) *Agent {
	return NewAgent(nil, mainLLM, opts...)
}

// ---------------------------------------------------------------------------
// TestGetLLMForRole_FallbackChain
// ---------------------------------------------------------------------------

func TestGetLLMForRole_FallbackChain(t *testing.T) {
	mainLLM := newRoleMockLLM("main", "main-model")
	judgeLLM := newRoleMockLLM("judge", "judge-model")
	orchestratorLLM := newRoleMockLLM("orchestrator", "orchestrator-model")
	classifierLLM := newRoleMockLLM("classifier", "classifier-model")
	compressorLLM := newRoleMockLLM("compressor", "compressor-model")

	tests := []struct {
		name     string
		opts     []Option
		role     loomv1.LLMRole
		wantName string
		wantDesc string
	}{
		// --- No role LLMs set: every role falls back to main ---
		{
			name:     "no role LLMs / AGENT returns main",
			opts:     nil,
			role:     loomv1.LLMRole_LLM_ROLE_AGENT,
			wantName: "main",
			wantDesc: "AGENT role with no overrides should return main LLM",
		},
		{
			name:     "no role LLMs / UNSPECIFIED returns main",
			opts:     nil,
			role:     loomv1.LLMRole_LLM_ROLE_UNSPECIFIED,
			wantName: "main",
			wantDesc: "UNSPECIFIED role with no overrides should return main LLM",
		},
		{
			name:     "no role LLMs / JUDGE returns main",
			opts:     nil,
			role:     loomv1.LLMRole_LLM_ROLE_JUDGE,
			wantName: "main",
			wantDesc: "JUDGE role with no overrides should fall back to main LLM",
		},
		{
			name:     "no role LLMs / ORCHESTRATOR returns main",
			opts:     nil,
			role:     loomv1.LLMRole_LLM_ROLE_ORCHESTRATOR,
			wantName: "main",
			wantDesc: "ORCHESTRATOR role with no overrides should fall back to main LLM",
		},
		{
			name:     "no role LLMs / CLASSIFIER returns main",
			opts:     nil,
			role:     loomv1.LLMRole_LLM_ROLE_CLASSIFIER,
			wantName: "main",
			wantDesc: "CLASSIFIER role with no overrides should fall back to main LLM",
		},
		{
			name:     "no role LLMs / COMPRESSOR returns main",
			opts:     nil,
			role:     loomv1.LLMRole_LLM_ROLE_COMPRESSOR,
			wantName: "main",
			wantDesc: "COMPRESSOR role with no overrides should fall back to main LLM",
		},

		// --- Single role LLM set: that role returns specific, others still main ---
		{
			name:     "only judge set / JUDGE returns judge",
			opts:     []Option{WithJudgeLLM(judgeLLM)},
			role:     loomv1.LLMRole_LLM_ROLE_JUDGE,
			wantName: "judge",
			wantDesc: "JUDGE role with judge override should return judge LLM",
		},
		{
			name:     "only judge set / ORCHESTRATOR returns main",
			opts:     []Option{WithJudgeLLM(judgeLLM)},
			role:     loomv1.LLMRole_LLM_ROLE_ORCHESTRATOR,
			wantName: "main",
			wantDesc: "ORCHESTRATOR role with only judge override should fall back to main",
		},
		{
			name:     "only judge set / CLASSIFIER returns main",
			opts:     []Option{WithJudgeLLM(judgeLLM)},
			role:     loomv1.LLMRole_LLM_ROLE_CLASSIFIER,
			wantName: "main",
			wantDesc: "CLASSIFIER role with only judge override should fall back to main",
		},
		{
			name:     "only judge set / COMPRESSOR returns main",
			opts:     []Option{WithJudgeLLM(judgeLLM)},
			role:     loomv1.LLMRole_LLM_ROLE_COMPRESSOR,
			wantName: "main",
			wantDesc: "COMPRESSOR role with only judge override should fall back to main",
		},
		{
			name:     "only judge set / AGENT returns main",
			opts:     []Option{WithJudgeLLM(judgeLLM)},
			role:     loomv1.LLMRole_LLM_ROLE_AGENT,
			wantName: "main",
			wantDesc: "AGENT role with only judge override should return main",
		},
		{
			name:     "only orchestrator set / ORCHESTRATOR returns orchestrator",
			opts:     []Option{WithOrchestratorLLM(orchestratorLLM)},
			role:     loomv1.LLMRole_LLM_ROLE_ORCHESTRATOR,
			wantName: "orchestrator",
			wantDesc: "ORCHESTRATOR role with orchestrator override should return orchestrator LLM",
		},
		{
			name:     "only classifier set / CLASSIFIER returns classifier",
			opts:     []Option{WithClassifierLLM(classifierLLM)},
			role:     loomv1.LLMRole_LLM_ROLE_CLASSIFIER,
			wantName: "classifier",
			wantDesc: "CLASSIFIER role with classifier override should return classifier LLM",
		},
		{
			name:     "only compressor set / COMPRESSOR returns compressor",
			opts:     []Option{WithCompressorLLM(compressorLLM)},
			role:     loomv1.LLMRole_LLM_ROLE_COMPRESSOR,
			wantName: "compressor",
			wantDesc: "COMPRESSOR role with compressor override should return compressor LLM",
		},

		// --- All role LLMs set: each returns its specific provider ---
		{
			name: "all set / JUDGE returns judge",
			opts: []Option{
				WithJudgeLLM(judgeLLM),
				WithOrchestratorLLM(orchestratorLLM),
				WithClassifierLLM(classifierLLM),
				WithCompressorLLM(compressorLLM),
			},
			role:     loomv1.LLMRole_LLM_ROLE_JUDGE,
			wantName: "judge",
			wantDesc: "With all roles set, JUDGE should return judge-specific LLM",
		},
		{
			name: "all set / ORCHESTRATOR returns orchestrator",
			opts: []Option{
				WithJudgeLLM(judgeLLM),
				WithOrchestratorLLM(orchestratorLLM),
				WithClassifierLLM(classifierLLM),
				WithCompressorLLM(compressorLLM),
			},
			role:     loomv1.LLMRole_LLM_ROLE_ORCHESTRATOR,
			wantName: "orchestrator",
			wantDesc: "With all roles set, ORCHESTRATOR should return orchestrator-specific LLM",
		},
		{
			name: "all set / CLASSIFIER returns classifier",
			opts: []Option{
				WithJudgeLLM(judgeLLM),
				WithOrchestratorLLM(orchestratorLLM),
				WithClassifierLLM(classifierLLM),
				WithCompressorLLM(compressorLLM),
			},
			role:     loomv1.LLMRole_LLM_ROLE_CLASSIFIER,
			wantName: "classifier",
			wantDesc: "With all roles set, CLASSIFIER should return classifier-specific LLM",
		},
		{
			name: "all set / COMPRESSOR returns compressor",
			opts: []Option{
				WithJudgeLLM(judgeLLM),
				WithOrchestratorLLM(orchestratorLLM),
				WithClassifierLLM(classifierLLM),
				WithCompressorLLM(compressorLLM),
			},
			role:     loomv1.LLMRole_LLM_ROLE_COMPRESSOR,
			wantName: "compressor",
			wantDesc: "With all roles set, COMPRESSOR should return compressor-specific LLM",
		},
		{
			name: "all set / AGENT still returns main",
			opts: []Option{
				WithJudgeLLM(judgeLLM),
				WithOrchestratorLLM(orchestratorLLM),
				WithClassifierLLM(classifierLLM),
				WithCompressorLLM(compressorLLM),
			},
			role:     loomv1.LLMRole_LLM_ROLE_AGENT,
			wantName: "main",
			wantDesc: "With all roles set, AGENT should still return main LLM",
		},
		{
			name: "all set / UNSPECIFIED still returns main",
			opts: []Option{
				WithJudgeLLM(judgeLLM),
				WithOrchestratorLLM(orchestratorLLM),
				WithClassifierLLM(classifierLLM),
				WithCompressorLLM(compressorLLM),
			},
			role:     loomv1.LLMRole_LLM_ROLE_UNSPECIFIED,
			wantName: "main",
			wantDesc: "With all roles set, UNSPECIFIED should still return main LLM",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ag := createRoleTestAgent(mainLLM, tt.opts...)
			got := ag.GetLLMForRole(tt.role)
			require.NotNil(t, got, tt.wantDesc)
			assert.Equal(t, tt.wantName, got.Name(), tt.wantDesc)
		})
	}
}

// ---------------------------------------------------------------------------
// TestGetLLMForRoleStrict
// ---------------------------------------------------------------------------

// TestGetLLMForRoleStrict pins the non-falling-back lookup: ok reports whether
// the role has an LLM of its own, so a caller (capability-leveling ladder
// resolution) can refuse to treat "not configured" as "use the main model".
func TestGetLLMForRoleStrict(t *testing.T) {
	mainLLM := newRoleMockLLM("main", "main-model")
	judgeLLM := newRoleMockLLM("judge", "judge-model")

	tests := []struct {
		name     string
		mainLLM  LLMProvider
		opts     []Option
		role     loomv1.LLMRole
		wantName string // empty means the lookup must report no LLM
	}{
		{
			name:     "role configured returns the role LLM",
			mainLLM:  mainLLM,
			opts:     []Option{WithJudgeLLM(judgeLLM)},
			role:     loomv1.LLMRole_LLM_ROLE_JUDGE,
			wantName: "judge",
		},
		{
			name:    "role not configured does not fall back to main",
			mainLLM: mainLLM,
			role:    loomv1.LLMRole_LLM_ROLE_JUDGE,
		},
		{
			name:    "another unconfigured role with a judge present",
			mainLLM: mainLLM,
			opts:    []Option{WithJudgeLLM(judgeLLM)},
			role:    loomv1.LLMRole_LLM_ROLE_ORCHESTRATOR,
		},
		{
			name:     "AGENT names the agent's own LLM",
			mainLLM:  mainLLM,
			role:     loomv1.LLMRole_LLM_ROLE_AGENT,
			wantName: "main",
		},
		{
			name:     "UNSPECIFIED names the agent's own LLM",
			mainLLM:  mainLLM,
			role:     loomv1.LLMRole_LLM_ROLE_UNSPECIFIED,
			wantName: "main",
		},
		{
			name:    "no main LLM leaves AGENT unresolved",
			mainLLM: nil,
			role:    loomv1.LLMRole_LLM_ROLE_AGENT,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ag := createRoleTestAgent(tt.mainLLM, tt.opts...)
			got, ok := ag.GetLLMForRoleStrict(tt.role)

			if tt.wantName == "" {
				assert.False(t, ok, "an unconfigured role must report no LLM")
				assert.Nil(t, got)
				return
			}
			require.True(t, ok)
			require.NotNil(t, got)
			assert.Equal(t, tt.wantName, got.Name())
		})
	}
}

// TestGetLLMForRoleStrictDiffersFromFallback states the difference between the
// two lookups on the one input that matters: an unconfigured role on an agent
// that does have a main LLM.
func TestGetLLMForRoleStrictDiffersFromFallback(t *testing.T) {
	ag := createRoleTestAgent(newRoleMockLLM("main", "main-model"))

	fallback := ag.GetLLMForRole(loomv1.LLMRole_LLM_ROLE_JUDGE)
	require.NotNil(t, fallback)
	assert.Equal(t, "main", fallback.Name(), "GetLLMForRole falls back to the main LLM")

	strict, ok := ag.GetLLMForRoleStrict(loomv1.LLMRole_LLM_ROLE_JUDGE)
	assert.False(t, ok, "GetLLMForRoleStrict reports the role as unconfigured")
	assert.Nil(t, strict)
}

// ---------------------------------------------------------------------------
// TestGetLLMModelForRole / TestGetLLMProviderNameForRole
// ---------------------------------------------------------------------------

func TestGetLLMModelForRole(t *testing.T) {
	mainLLM := newRoleMockLLM("main", "gpt-4")
	judgeLLM := newRoleMockLLM("judge", "claude-3-haiku")

	tests := []struct {
		name      string
		opts      []Option
		role      loomv1.LLMRole
		wantModel string
	}{
		{
			name:      "AGENT returns main model",
			opts:      nil,
			role:      loomv1.LLMRole_LLM_ROLE_AGENT,
			wantModel: "gpt-4",
		},
		{
			name:      "JUDGE with override returns judge model",
			opts:      []Option{WithJudgeLLM(judgeLLM)},
			role:      loomv1.LLMRole_LLM_ROLE_JUDGE,
			wantModel: "claude-3-haiku",
		},
		{
			name:      "JUDGE without override returns main model",
			opts:      nil,
			role:      loomv1.LLMRole_LLM_ROLE_JUDGE,
			wantModel: "gpt-4",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ag := createRoleTestAgent(mainLLM, tt.opts...)
			assert.Equal(t, tt.wantModel, ag.GetLLMModelForRole(tt.role))
		})
	}
}

func TestGetLLMProviderNameForRole(t *testing.T) {
	mainLLM := newRoleMockLLM("anthropic", "claude-3-opus")
	classifierLLM := newRoleMockLLM("ollama", "llama-3")

	tests := []struct {
		name         string
		opts         []Option
		role         loomv1.LLMRole
		wantProvider string
	}{
		{
			name:         "AGENT returns main provider name",
			opts:         nil,
			role:         loomv1.LLMRole_LLM_ROLE_AGENT,
			wantProvider: "anthropic",
		},
		{
			name:         "CLASSIFIER with override returns classifier provider",
			opts:         []Option{WithClassifierLLM(classifierLLM)},
			role:         loomv1.LLMRole_LLM_ROLE_CLASSIFIER,
			wantProvider: "ollama",
		},
		{
			name:         "CLASSIFIER without override falls back to main",
			opts:         nil,
			role:         loomv1.LLMRole_LLM_ROLE_CLASSIFIER,
			wantProvider: "anthropic",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ag := createRoleTestAgent(mainLLM, tt.opts...)
			assert.Equal(t, tt.wantProvider, ag.GetLLMProviderNameForRole(tt.role))
		})
	}
}

// ---------------------------------------------------------------------------
// TestGetLLMModelForRole_NilLLM
// ---------------------------------------------------------------------------

func TestGetLLMModelForRole_NilLLM(t *testing.T) {
	// Agent with nil main LLM -- GetLLMModelForRole should return "" not panic
	ag := NewAgent(nil, nil)
	assert.Equal(t, "", ag.GetLLMModelForRole(loomv1.LLMRole_LLM_ROLE_AGENT))
	assert.Equal(t, "", ag.GetLLMProviderNameForRole(loomv1.LLMRole_LLM_ROLE_JUDGE))
}

// ---------------------------------------------------------------------------
// TestSetLLMProviderForRole
// ---------------------------------------------------------------------------

func TestSetLLMProviderForRole(t *testing.T) {
	mainLLM := newRoleMockLLM("main", "main-model")
	judgeLLM := newRoleMockLLM("judge", "judge-model")
	orchestratorLLM := newRoleMockLLM("orchestrator", "orchestrator-model")
	classifierLLM := newRoleMockLLM("classifier", "classifier-model")
	compressorLLM := newRoleMockLLM("compressor", "compressor-model")

	tests := []struct {
		name     string
		role     loomv1.LLMRole
		provider LLMProvider
		// After setting, which role should we query to verify?
		queryRole loomv1.LLMRole
		wantName  string
	}{
		{
			name:      "set JUDGE provider",
			role:      loomv1.LLMRole_LLM_ROLE_JUDGE,
			provider:  judgeLLM,
			queryRole: loomv1.LLMRole_LLM_ROLE_JUDGE,
			wantName:  "judge",
		},
		{
			name:      "set ORCHESTRATOR provider",
			role:      loomv1.LLMRole_LLM_ROLE_ORCHESTRATOR,
			provider:  orchestratorLLM,
			queryRole: loomv1.LLMRole_LLM_ROLE_ORCHESTRATOR,
			wantName:  "orchestrator",
		},
		{
			name:      "set CLASSIFIER provider",
			role:      loomv1.LLMRole_LLM_ROLE_CLASSIFIER,
			provider:  classifierLLM,
			queryRole: loomv1.LLMRole_LLM_ROLE_CLASSIFIER,
			wantName:  "classifier",
		},
		{
			name:      "set COMPRESSOR provider",
			role:      loomv1.LLMRole_LLM_ROLE_COMPRESSOR,
			provider:  compressorLLM,
			queryRole: loomv1.LLMRole_LLM_ROLE_COMPRESSOR,
			wantName:  "compressor",
		},
		{
			name:      "set AGENT replaces main LLM",
			role:      loomv1.LLMRole_LLM_ROLE_AGENT,
			provider:  newRoleMockLLM("new-main", "new-main-model"),
			queryRole: loomv1.LLMRole_LLM_ROLE_AGENT,
			wantName:  "new-main",
		},
		{
			name:      "set UNSPECIFIED replaces main LLM",
			role:      loomv1.LLMRole_LLM_ROLE_UNSPECIFIED,
			provider:  newRoleMockLLM("via-unspecified", "via-unspecified-model"),
			queryRole: loomv1.LLMRole_LLM_ROLE_AGENT,
			wantName:  "via-unspecified",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ag := createRoleTestAgent(mainLLM)

			ag.SetLLMProviderForRole(tt.role, tt.provider)

			got := ag.GetLLMForRole(tt.queryRole)
			require.NotNil(t, got)
			assert.Equal(t, tt.wantName, got.Name())
		})
	}
}

// TestSetLLMProviderForRole_DoesNotAffectOtherRoles verifies that setting one
// role does not modify any other role's provider.
func TestSetLLMProviderForRole_DoesNotAffectOtherRoles(t *testing.T) {
	mainLLM := newRoleMockLLM("main", "main-model")
	judgeLLM := newRoleMockLLM("judge", "judge-model")

	ag := createRoleTestAgent(mainLLM)
	ag.SetLLMProviderForRole(loomv1.LLMRole_LLM_ROLE_JUDGE, judgeLLM)

	// Judge should be updated
	assert.Equal(t, "judge", ag.GetLLMForRole(loomv1.LLMRole_LLM_ROLE_JUDGE).Name())

	// All other roles should still fall back to main
	assert.Equal(t, "main", ag.GetLLMForRole(loomv1.LLMRole_LLM_ROLE_ORCHESTRATOR).Name())
	assert.Equal(t, "main", ag.GetLLMForRole(loomv1.LLMRole_LLM_ROLE_CLASSIFIER).Name())
	assert.Equal(t, "main", ag.GetLLMForRole(loomv1.LLMRole_LLM_ROLE_COMPRESSOR).Name())
	assert.Equal(t, "main", ag.GetLLMForRole(loomv1.LLMRole_LLM_ROLE_AGENT).Name())
}

// TestSetLLMProviderForRole_CompressorUpdatesMemory verifies that setting the
// COMPRESSOR role also calls Memory.SetLLMProvider so that the memory subsystem
// uses the dedicated compressor for conversation compression.
func TestSetLLMProviderForRole_CompressorUpdatesMemory(t *testing.T) {
	mainLLM := newRoleMockLLM("main", "main-model")
	compressorLLM := newRoleMockLLM("compressor", "compressor-model")

	ag := createRoleTestAgent(mainLLM)

	// Memory should exist (created by NewAgent -> NewMemory)
	require.NotNil(t, ag.memory, "Agent memory should be initialized by NewAgent")

	// NewAgent sets memory.llmProvider to the main LLM during construction
	// (see agent.go: a.memory.SetLLMProvider(a.llm) when no compressorLLM is set)
	require.NotNil(t, ag.memory.llmProvider,
		"Memory LLM provider should be set to main LLM after NewAgent")
	assert.Equal(t, "main", ag.memory.llmProvider.Name(),
		"Memory should initially use main LLM when no compressor is configured")

	// Set compressor role -- this should update memory to use the compressor
	ag.SetLLMProviderForRole(loomv1.LLMRole_LLM_ROLE_COMPRESSOR, compressorLLM)

	// Memory should now have the compressor LLM
	require.NotNil(t, ag.memory.llmProvider, "Memory LLM provider should be set after COMPRESSOR role update")
	assert.Equal(t, "compressor", ag.memory.llmProvider.Name(),
		"Memory should use the compressor-specific LLM, not main")
}

// TestSetLLMProviderForRole_AgentUpdatesMemoryConditionally verifies that
// setting AGENT/UNSPECIFIED role only updates memory if no dedicated compressor
// has been set.
func TestSetLLMProviderForRole_AgentUpdatesMemoryConditionally(t *testing.T) {
	mainLLM := newRoleMockLLM("main", "main-model")
	compressorLLM := newRoleMockLLM("compressor", "compressor-model")
	newMainLLM := newRoleMockLLM("new-main", "new-main-model")

	t.Run("no compressor set, AGENT updates memory", func(t *testing.T) {
		ag := createRoleTestAgent(mainLLM)
		require.NotNil(t, ag.memory)

		// No compressor set, so setting AGENT should update memory
		ag.SetLLMProviderForRole(loomv1.LLMRole_LLM_ROLE_AGENT, newMainLLM)

		require.NotNil(t, ag.memory.llmProvider)
		assert.Equal(t, "new-main", ag.memory.llmProvider.Name(),
			"With no compressor, AGENT role change should update memory LLM")
	})

	t.Run("compressor set, AGENT does NOT update memory", func(t *testing.T) {
		ag := createRoleTestAgent(mainLLM, WithCompressorLLM(compressorLLM))
		require.NotNil(t, ag.memory)

		// Memory was updated by WithCompressorLLM during construction
		// Note: WithCompressorLLM sets a.compressorLLM but does NOT call
		// memory.SetLLMProvider (that happens in SetLLMProviderForRole).
		// So we need to call SetLLMProviderForRole first to set up memory.
		ag.SetLLMProviderForRole(loomv1.LLMRole_LLM_ROLE_COMPRESSOR, compressorLLM)
		require.NotNil(t, ag.memory.llmProvider)
		assert.Equal(t, "compressor", ag.memory.llmProvider.Name())

		// Now set AGENT -- memory should NOT change because compressor is set
		ag.SetLLMProviderForRole(loomv1.LLMRole_LLM_ROLE_AGENT, newMainLLM)

		assert.Equal(t, "compressor", ag.memory.llmProvider.Name(),
			"With dedicated compressor, AGENT role change should NOT update memory LLM")
	})

	t.Run("UNSPECIFIED follows same logic as AGENT", func(t *testing.T) {
		ag := createRoleTestAgent(mainLLM)
		require.NotNil(t, ag.memory)

		ag.SetLLMProviderForRole(loomv1.LLMRole_LLM_ROLE_UNSPECIFIED, newMainLLM)
		require.NotNil(t, ag.memory.llmProvider)
		assert.Equal(t, "new-main", ag.memory.llmProvider.Name(),
			"UNSPECIFIED should update memory when no compressor is set")
	})
}

// ---------------------------------------------------------------------------
// TestGetAllRoleLLMs
// ---------------------------------------------------------------------------

func TestGetAllRoleLLMs(t *testing.T) {
	mainLLM := newRoleMockLLM("main", "main-model")
	judgeLLM := newRoleMockLLM("judge", "judge-model")
	orchestratorLLM := newRoleMockLLM("orchestrator", "orchestrator-model")
	classifierLLM := newRoleMockLLM("classifier", "classifier-model")
	compressorLLM := newRoleMockLLM("compressor", "compressor-model")

	tests := []struct {
		name      string
		opts      []Option
		wantRoles []loomv1.LLMRole
		wantCount int
	}{
		{
			name:      "no role LLMs -> only AGENT in map",
			opts:      nil,
			wantRoles: []loomv1.LLMRole{loomv1.LLMRole_LLM_ROLE_AGENT},
			wantCount: 1,
		},
		{
			name:      "judge set -> AGENT + JUDGE",
			opts:      []Option{WithJudgeLLM(judgeLLM)},
			wantRoles: []loomv1.LLMRole{loomv1.LLMRole_LLM_ROLE_AGENT, loomv1.LLMRole_LLM_ROLE_JUDGE},
			wantCount: 2,
		},
		{
			name: "judge + classifier -> AGENT + JUDGE + CLASSIFIER",
			opts: []Option{WithJudgeLLM(judgeLLM), WithClassifierLLM(classifierLLM)},
			wantRoles: []loomv1.LLMRole{
				loomv1.LLMRole_LLM_ROLE_AGENT,
				loomv1.LLMRole_LLM_ROLE_JUDGE,
				loomv1.LLMRole_LLM_ROLE_CLASSIFIER,
			},
			wantCount: 3,
		},
		{
			name: "all roles set -> 5 entries",
			opts: []Option{
				WithJudgeLLM(judgeLLM),
				WithOrchestratorLLM(orchestratorLLM),
				WithClassifierLLM(classifierLLM),
				WithCompressorLLM(compressorLLM),
			},
			wantRoles: []loomv1.LLMRole{
				loomv1.LLMRole_LLM_ROLE_AGENT,
				loomv1.LLMRole_LLM_ROLE_JUDGE,
				loomv1.LLMRole_LLM_ROLE_ORCHESTRATOR,
				loomv1.LLMRole_LLM_ROLE_CLASSIFIER,
				loomv1.LLMRole_LLM_ROLE_COMPRESSOR,
			},
			wantCount: 5,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ag := createRoleTestAgent(mainLLM, tt.opts...)
			result := ag.GetAllRoleLLMs()

			assert.Len(t, result, tt.wantCount, "Should have correct number of role LLMs")

			for _, role := range tt.wantRoles {
				_, exists := result[role]
				assert.True(t, exists, "Expected role %s to be present in map", role.String())
			}
		})
	}
}

// TestGetAllRoleLLMs_NilMainLLM verifies that GetAllRoleLLMs does not include
// the AGENT key when the main LLM is nil.
func TestGetAllRoleLLMs_NilMainLLM(t *testing.T) {
	ag := NewAgent(nil, nil)
	result := ag.GetAllRoleLLMs()

	_, hasAgent := result[loomv1.LLMRole_LLM_ROLE_AGENT]
	assert.False(t, hasAgent, "Nil main LLM should not be included in GetAllRoleLLMs")
	assert.Len(t, result, 0)
}

// TestGetAllRoleLLMs_VerifiesCorrectProviders checks that the returned map
// contains the exact providers that were configured.
func TestGetAllRoleLLMs_VerifiesCorrectProviders(t *testing.T) {
	mainLLM := newRoleMockLLM("main", "main-model")
	judgeLLM := newRoleMockLLM("judge", "judge-model")
	compressorLLM := newRoleMockLLM("compressor", "compressor-model")

	ag := createRoleTestAgent(mainLLM, WithJudgeLLM(judgeLLM), WithCompressorLLM(compressorLLM))
	result := ag.GetAllRoleLLMs()

	assert.Equal(t, "main", result[loomv1.LLMRole_LLM_ROLE_AGENT].Name())
	assert.Equal(t, "judge", result[loomv1.LLMRole_LLM_ROLE_JUDGE].Name())
	assert.Equal(t, "compressor", result[loomv1.LLMRole_LLM_ROLE_COMPRESSOR].Name())

	// Orchestrator and classifier should NOT be present
	_, hasOrch := result[loomv1.LLMRole_LLM_ROLE_ORCHESTRATOR]
	assert.False(t, hasOrch, "Orchestrator should not be in map when not set")
	_, hasCls := result[loomv1.LLMRole_LLM_ROLE_CLASSIFIER]
	assert.False(t, hasCls, "Classifier should not be in map when not set")
}

// ---------------------------------------------------------------------------
// TestWithRoleLLMOptions
// ---------------------------------------------------------------------------

func TestWithRoleLLMOptions(t *testing.T) {
	mainLLM := newRoleMockLLM("main", "main-model")

	tests := []struct {
		name        string
		optionFn    func(LLMProvider) Option
		provider    LLMProvider
		checkField  func(*Agent) LLMProvider
		description string
	}{
		{
			name:     "WithJudgeLLM sets judgeLLM field",
			optionFn: WithJudgeLLM,
			provider: newRoleMockLLM("judge", "judge-model"),
			checkField: func(a *Agent) LLMProvider {
				return a.judgeLLM
			},
			description: "WithJudgeLLM option should set the agent's judgeLLM field",
		},
		{
			name:     "WithOrchestratorLLM sets orchestratorLLM field",
			optionFn: WithOrchestratorLLM,
			provider: newRoleMockLLM("orchestrator", "orchestrator-model"),
			checkField: func(a *Agent) LLMProvider {
				return a.orchestratorLLM
			},
			description: "WithOrchestratorLLM option should set the agent's orchestratorLLM field",
		},
		{
			name:     "WithClassifierLLM sets classifierLLM field",
			optionFn: WithClassifierLLM,
			provider: newRoleMockLLM("classifier", "classifier-model"),
			checkField: func(a *Agent) LLMProvider {
				return a.classifierLLM
			},
			description: "WithClassifierLLM option should set the agent's classifierLLM field",
		},
		{
			name:     "WithCompressorLLM sets compressorLLM field",
			optionFn: WithCompressorLLM,
			provider: newRoleMockLLM("compressor", "compressor-model"),
			checkField: func(a *Agent) LLMProvider {
				return a.compressorLLM
			},
			description: "WithCompressorLLM option should set the agent's compressorLLM field",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ag := createRoleTestAgent(mainLLM, tt.optionFn(tt.provider))

			got := tt.checkField(ag)
			require.NotNil(t, got, tt.description)
			assert.Equal(t, tt.provider.Name(), got.Name(), tt.description)
			assert.Equal(t, tt.provider.Model(), got.Model(), tt.description)
		})
	}
}

// TestWithRoleLLMOptions_DoNotAffectMainLLM verifies that With*LLM options
// do not modify the main agent LLM.
func TestWithRoleLLMOptions_DoNotAffectMainLLM(t *testing.T) {
	mainLLM := newRoleMockLLM("main", "main-model")
	judgeLLM := newRoleMockLLM("judge", "judge-model")
	orchestratorLLM := newRoleMockLLM("orchestrator", "orchestrator-model")
	classifierLLM := newRoleMockLLM("classifier", "classifier-model")
	compressorLLM := newRoleMockLLM("compressor", "compressor-model")

	ag := createRoleTestAgent(mainLLM,
		WithJudgeLLM(judgeLLM),
		WithOrchestratorLLM(orchestratorLLM),
		WithClassifierLLM(classifierLLM),
		WithCompressorLLM(compressorLLM),
	)

	assert.Equal(t, "main", ag.llm.Name(), "Main LLM should not be modified by WithXxxLLM options")
	assert.Equal(t, "main-model", ag.llm.Model(), "Main LLM model should not be modified")
}

// ---------------------------------------------------------------------------
// TestRoleLLM_ConcurrentAccess (race detector test)
// ---------------------------------------------------------------------------

// TestRoleLLM_ConcurrentAccess exercises concurrent GetLLMForRole and
// SetLLMProviderForRole from multiple goroutines. This test is designed to
// catch data races and must always be run with -race.
func TestRoleLLM_ConcurrentAccess(t *testing.T) {
	mainLLM := newRoleMockLLM("main", "main-model")
	ag := createRoleTestAgent(mainLLM)

	roles := []loomv1.LLMRole{
		loomv1.LLMRole_LLM_ROLE_JUDGE,
		loomv1.LLMRole_LLM_ROLE_ORCHESTRATOR,
		loomv1.LLMRole_LLM_ROLE_CLASSIFIER,
		loomv1.LLMRole_LLM_ROLE_COMPRESSOR,
		loomv1.LLMRole_LLM_ROLE_AGENT,
		loomv1.LLMRole_LLM_ROLE_UNSPECIFIED,
	}

	const goroutines = 20
	const iterations = 100

	var wg sync.WaitGroup

	// Concurrent writers: set role-specific LLMs
	for i := 0; i < goroutines/2; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < iterations; j++ {
				role := roles[j%len(roles)]
				provider := newRoleMockLLM(
					"writer-"+string(rune('A'+id)),
					"model-"+string(rune('A'+id)),
				)
				ag.SetLLMProviderForRole(role, provider)
			}
		}(i)
	}

	// Concurrent readers: get role-specific LLMs
	for i := 0; i < goroutines/2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < iterations; j++ {
				role := roles[j%len(roles)]
				llm := ag.GetLLMForRole(role)
				// LLM should never be nil since main LLM is always set
				// (might change during concurrent writes to AGENT/UNSPECIFIED,
				// but GetLLMForRole returns main which was initially set)
				if llm != nil {
					_ = llm.Name()
					_ = llm.Model()
				}
			}
		}()
	}

	// Concurrent GetAllRoleLLMs calls
	for i := 0; i < goroutines/4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < iterations; j++ {
				result := ag.GetAllRoleLLMs()
				// Should always have at least 0 entries (main can be swapped)
				_ = len(result)
			}
		}()
	}

	// Concurrent model/provider name lookups
	for i := 0; i < goroutines/4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < iterations; j++ {
				role := roles[j%len(roles)]
				_ = ag.GetLLMModelForRole(role)
				_ = ag.GetLLMProviderNameForRole(role)
			}
		}()
	}

	wg.Wait()

	// If we get here without a data race, the test passes.
	// Verify the agent is still functional after all concurrent access.
	llm := ag.GetLLMForRole(loomv1.LLMRole_LLM_ROLE_AGENT)
	assert.NotNil(t, llm, "Agent LLM should still be accessible after concurrent operations")
}

// TestRoleLLM_ConcurrentSetAndGetSameRole exercises the specific scenario of
// concurrent reads and writes to the same role, which is the most likely path
// for a data race.
func TestRoleLLM_ConcurrentSetAndGetSameRole(t *testing.T) {
	mainLLM := newRoleMockLLM("main", "main-model")
	ag := createRoleTestAgent(mainLLM)

	const goroutines = 10
	const iterations = 200

	var wg sync.WaitGroup

	// All goroutines operate on JUDGE role to maximize contention
	for i := 0; i < goroutines; i++ {
		wg.Add(1)
		if i%2 == 0 {
			// Writer
			go func(id int) {
				defer wg.Done()
				for j := 0; j < iterations; j++ {
					provider := newRoleMockLLM("judge-writer", "model-v"+string(rune('0'+id)))
					ag.SetLLMProviderForRole(loomv1.LLMRole_LLM_ROLE_JUDGE, provider)
				}
			}(i)
		} else {
			// Reader
			go func() {
				defer wg.Done()
				for j := 0; j < iterations; j++ {
					llm := ag.GetLLMForRole(loomv1.LLMRole_LLM_ROLE_JUDGE)
					if llm != nil {
						_ = llm.Name()
					}
				}
			}()
		}
	}

	wg.Wait()
}

// ---------------------------------------------------------------------------
// TestSetLLMProviderForRole_OverwriteExisting
// ---------------------------------------------------------------------------

// TestSetLLMProviderForRole_OverwriteExisting verifies that calling
// SetLLMProviderForRole twice overwrites the previous value.
func TestSetLLMProviderForRole_OverwriteExisting(t *testing.T) {
	mainLLM := newRoleMockLLM("main", "main-model")
	ag := createRoleTestAgent(mainLLM)

	first := newRoleMockLLM("first-judge", "model-v1")
	second := newRoleMockLLM("second-judge", "model-v2")

	ag.SetLLMProviderForRole(loomv1.LLMRole_LLM_ROLE_JUDGE, first)
	assert.Equal(t, "first-judge", ag.GetLLMForRole(loomv1.LLMRole_LLM_ROLE_JUDGE).Name())

	ag.SetLLMProviderForRole(loomv1.LLMRole_LLM_ROLE_JUDGE, second)
	assert.Equal(t, "second-judge", ag.GetLLMForRole(loomv1.LLMRole_LLM_ROLE_JUDGE).Name())
}

// ---------------------------------------------------------------------------
// TestSetLLMProviderForRole_NilProvider
// ---------------------------------------------------------------------------

// TestSetLLMProviderForRole_NilProvider verifies that setting a role to nil
// causes that role to fall back to the main LLM again.
func TestSetLLMProviderForRole_NilProvider(t *testing.T) {
	mainLLM := newRoleMockLLM("main", "main-model")
	judgeLLM := newRoleMockLLM("judge", "judge-model")

	ag := createRoleTestAgent(mainLLM, WithJudgeLLM(judgeLLM))

	// Judge should currently return the judge-specific LLM
	assert.Equal(t, "judge", ag.GetLLMForRole(loomv1.LLMRole_LLM_ROLE_JUDGE).Name())

	// Setting to nil should cause fallback
	ag.SetLLMProviderForRole(loomv1.LLMRole_LLM_ROLE_JUDGE, nil)
	assert.Equal(t, "main", ag.GetLLMForRole(loomv1.LLMRole_LLM_ROLE_JUDGE).Name(),
		"After setting JUDGE to nil, should fall back to main LLM")
}

// ---------------------------------------------------------------------------
// TestGetLLMForRole_UnknownRoleValue
// ---------------------------------------------------------------------------

// TestGetLLMForRole_UnknownRoleValue verifies behavior with an undefined
// proto enum value. It should fall through to the main LLM.
func TestGetLLMForRole_UnknownRoleValue(t *testing.T) {
	mainLLM := newRoleMockLLM("main", "main-model")
	ag := createRoleTestAgent(mainLLM)

	// Use a role value not in the switch statement (e.g., 99)
	unknownRole := loomv1.LLMRole(99)
	got := ag.GetLLMForRole(unknownRole)
	require.NotNil(t, got, "Unknown role should fall back to main LLM")
	assert.Equal(t, "main", got.Name(), "Unknown role should return main LLM")
}

// ---------------------------------------------------------------------------
// TestRoleLLM_FullLifecycle
// ---------------------------------------------------------------------------

// TestRoleLLM_FullLifecycle exercises the complete lifecycle:
// create agent -> set roles -> verify -> overwrite -> verify -> clear -> verify.
func TestRoleLLM_FullLifecycle(t *testing.T) {
	mainLLM := newRoleMockLLM("main", "main-model")
	ag := createRoleTestAgent(mainLLM)

	// Step 1: Initially all roles return main
	for _, role := range []loomv1.LLMRole{
		loomv1.LLMRole_LLM_ROLE_JUDGE,
		loomv1.LLMRole_LLM_ROLE_ORCHESTRATOR,
		loomv1.LLMRole_LLM_ROLE_CLASSIFIER,
		loomv1.LLMRole_LLM_ROLE_COMPRESSOR,
	} {
		assert.Equal(t, "main", ag.GetLLMForRole(role).Name(),
			"Step 1: Role %s should return main initially", role.String())
	}

	// Step 2: Set all role-specific providers
	ag.SetLLMProviderForRole(loomv1.LLMRole_LLM_ROLE_JUDGE, newRoleMockLLM("judge-v1", "j-v1"))
	ag.SetLLMProviderForRole(loomv1.LLMRole_LLM_ROLE_ORCHESTRATOR, newRoleMockLLM("orch-v1", "o-v1"))
	ag.SetLLMProviderForRole(loomv1.LLMRole_LLM_ROLE_CLASSIFIER, newRoleMockLLM("cls-v1", "c-v1"))
	ag.SetLLMProviderForRole(loomv1.LLMRole_LLM_ROLE_COMPRESSOR, newRoleMockLLM("comp-v1", "co-v1"))

	assert.Equal(t, "judge-v1", ag.GetLLMForRole(loomv1.LLMRole_LLM_ROLE_JUDGE).Name())
	assert.Equal(t, "orch-v1", ag.GetLLMForRole(loomv1.LLMRole_LLM_ROLE_ORCHESTRATOR).Name())
	assert.Equal(t, "cls-v1", ag.GetLLMForRole(loomv1.LLMRole_LLM_ROLE_CLASSIFIER).Name())
	assert.Equal(t, "comp-v1", ag.GetLLMForRole(loomv1.LLMRole_LLM_ROLE_COMPRESSOR).Name())
	assert.Equal(t, "main", ag.GetLLMForRole(loomv1.LLMRole_LLM_ROLE_AGENT).Name())

	allLLMs := ag.GetAllRoleLLMs()
	assert.Len(t, allLLMs, 5, "Step 2: Should have all 5 role LLMs")

	// Step 3: Overwrite judge
	ag.SetLLMProviderForRole(loomv1.LLMRole_LLM_ROLE_JUDGE, newRoleMockLLM("judge-v2", "j-v2"))
	assert.Equal(t, "judge-v2", ag.GetLLMForRole(loomv1.LLMRole_LLM_ROLE_JUDGE).Name())
	assert.Equal(t, "j-v2", ag.GetLLMModelForRole(loomv1.LLMRole_LLM_ROLE_JUDGE))

	// Step 4: Clear orchestrator by setting to nil
	ag.SetLLMProviderForRole(loomv1.LLMRole_LLM_ROLE_ORCHESTRATOR, nil)
	assert.Equal(t, "main", ag.GetLLMForRole(loomv1.LLMRole_LLM_ROLE_ORCHESTRATOR).Name(),
		"Step 4: Cleared orchestrator should fall back to main")

	allLLMs = ag.GetAllRoleLLMs()
	assert.Len(t, allLLMs, 4, "Step 4: Should have 4 role LLMs (orchestrator cleared)")
	_, hasOrch := allLLMs[loomv1.LLMRole_LLM_ROLE_ORCHESTRATOR]
	assert.False(t, hasOrch, "Orchestrator should not be in map after clearing")
}

// ---------------------------------------------------------------------------
// trackingMockLLM: a mock LLM that tracks Chat invocations
// ---------------------------------------------------------------------------

// trackingMockLLM is a mock LLM that counts how many times Chat was called.
// Used to verify that the orchestrator's LLM classifier is rebuilt with the
// new provider after SetLLMProviderForRole(CLASSIFIER, ...).
type trackingMockLLM struct {
	providerName string
	modelName    string
	chatCalls    atomic.Int64
}

func (m *trackingMockLLM) Chat(_ context.Context, _ []llmtypes.Message, _ []shuttle.Tool) (*llmtypes.LLMResponse, error) {
	m.chatCalls.Add(1)
	// Return a valid JSON classification response so the LLM classifier parses it
	return &llmtypes.LLMResponse{
		Content:    `{"intent": "query", "confidence": 0.85}`,
		StopReason: "end_turn",
	}, nil
}

func (m *trackingMockLLM) Name() string  { return m.providerName }
func (m *trackingMockLLM) Model() string { return m.modelName }

// ---------------------------------------------------------------------------
// TestSetLLMProviderForRole_ClassifierPropagatesOrchestrator
// ---------------------------------------------------------------------------

// TestSetLLMProviderForRole_ClassifierPropagatesOrchestrator verifies that
// switching the CLASSIFIER role LLM at runtime also rebuilds and sets the
// intent classifier on the orchestrator, so ClassifyIntent uses the new LLM.
func TestSetLLMProviderForRole_ClassifierPropagatesOrchestrator(t *testing.T) {
	mainLLM := newRoleMockLLM("main", "main-model")

	t.Run("UseLLMClassifier=true: switching classifier rebuilds orchestrator intent classifier", func(t *testing.T) {
		ag := createRoleTestAgent(mainLLM, WithPatternConfig(&PatternConfig{
			Enabled:          true,
			UseLLMClassifier: true,
		}))

		require.NotNil(t, ag.orchestrator, "Agent should have an orchestrator")

		// Create a tracking mock so we can verify the orchestrator calls it
		newClassifier := &trackingMockLLM{
			providerName: "new-classifier-provider",
			modelName:    "new-classifier-model",
		}

		// Switch the classifier role -- this should rebuild the orchestrator's intent classifier
		ag.SetLLMProviderForRole(loomv1.LLMRole_LLM_ROLE_CLASSIFIER, newClassifier)

		// Verify the classifierLLM field was set
		assert.Equal(t, "new-classifier-provider", ag.GetLLMForRole(loomv1.LLMRole_LLM_ROLE_CLASSIFIER).Name())

		// Call ClassifyIntent on the orchestrator -- this should invoke the new LLM's Chat
		_, _ = ag.orchestrator.ClassifyIntent("show me the data", nil)

		assert.Greater(t, newClassifier.chatCalls.Load(), int64(0),
			"After switching CLASSIFIER role, the orchestrator should use the new LLM for intent classification")
	})

	t.Run("UseLLMClassifier=false: switching classifier does NOT update orchestrator", func(t *testing.T) {
		ag := createRoleTestAgent(mainLLM, WithPatternConfig(&PatternConfig{
			Enabled:          true,
			UseLLMClassifier: false,
		}))

		require.NotNil(t, ag.orchestrator, "Agent should have an orchestrator")

		newClassifier := &trackingMockLLM{
			providerName: "should-not-be-used",
			modelName:    "should-not-be-used-model",
		}

		// Switch the classifier role -- orchestrator should NOT be updated
		ag.SetLLMProviderForRole(loomv1.LLMRole_LLM_ROLE_CLASSIFIER, newClassifier)

		// Verify the field was set (even though orchestrator was not updated)
		assert.Equal(t, "should-not-be-used", ag.GetLLMForRole(loomv1.LLMRole_LLM_ROLE_CLASSIFIER).Name())

		// Call ClassifyIntent -- it should use the keyword-based default, not the LLM
		_, _ = ag.orchestrator.ClassifyIntent("show me the data", nil)

		assert.Equal(t, int64(0), newClassifier.chatCalls.Load(),
			"When UseLLMClassifier=false, orchestrator should NOT call the new classifier LLM")
	})

	t.Run("nil classifier does NOT update orchestrator even with UseLLMClassifier=true", func(t *testing.T) {
		ag := createRoleTestAgent(mainLLM, WithPatternConfig(&PatternConfig{
			Enabled:          true,
			UseLLMClassifier: true,
		}))

		require.NotNil(t, ag.orchestrator, "Agent should have an orchestrator")

		// Setting classifier to nil should NOT attempt to rebuild
		// (the code checks llm != nil before rebuilding)
		ag.SetLLMProviderForRole(loomv1.LLMRole_LLM_ROLE_CLASSIFIER, nil)

		// classifierLLM should be nil, fallback to main
		assert.Equal(t, "main", ag.GetLLMForRole(loomv1.LLMRole_LLM_ROLE_CLASSIFIER).Name(),
			"Nil classifier should fall back to main LLM")
	})
}

// ---------------------------------------------------------------------------
// Runtime model switch: memory follows the agent's model (E2)
// ---------------------------------------------------------------------------

// switchClient is a client for the model-switch tests. It reports the
// max_tokens it sends (llmtypes.MaxTokensReporter, as loom clients do) and,
// with toolTurns > 0, asks for the "rows" tool that many times per Chat
// sequence before it answers.
type switchClient struct {
	provider, model string
	sends           int
	toolTurns       int32
	calls           atomic.Int32
}

func (c *switchClient) Name() string   { return c.provider }
func (c *switchClient) Model() string  { return c.model }
func (c *switchClient) MaxTokens() int { return c.sends }
func (c *switchClient) Chat(_ context.Context, msgs []llmtypes.Message, _ []shuttle.Tool) (*llmtypes.LLMResponse, error) {
	n := c.calls.Add(1)
	if c.toolTurns > 0 && n%(c.toolTurns+1) != 0 {
		return &llmtypes.LLMResponse{
			ToolCalls: []llmtypes.ToolCall{{ID: "call-" + c.model + "-" + string(rune('a'+n%26)), Name: "rows", Input: map[string]interface{}{"i": n}}},
			Usage:     llmtypes.Usage{InputTokens: 10, OutputTokens: 5},
		}, nil
	}
	return &llmtypes.LLMResponse{Content: "done", StopReason: "end_turn", Usage: llmtypes.Usage{InputTokens: 10, OutputTokens: 5}}, nil
}

var _ llmtypes.MaxTokensReporter = (*switchClient)(nil)

// switchTestAgent builds an agent on base with a prompt registry (so NewAgent
// builds the LLM compressor), max_context_tokens 200000, a 150000 served
// window for the base model, and a reply reservation of 20000.
func switchTestAgent(t *testing.T, base LLMProvider, opts ...Option) *Agent {
	t.Helper()
	cfg := DefaultConfig()
	cfg.PatternConfig = DefaultPatternConfig()
	cfg.PatternConfig.UseLLMClassifier = false
	cfg.MaxContextTokens = 200000
	cfg.MaxModelContextTokens = 150000
	cfg.ReservedOutputTokens = 20000
	reg := &keyedPrompts{values: map[string]string{compactionPromptKey: "Summarise."}}
	all := append([]Option{WithConfig(cfg), WithPrompts(reg), WithMemory(NewMemory())}, opts...)
	ag := NewAgent(&mockBackend{}, base, all...)
	require.NotNil(t, ag.builtCompressor, "precondition: NewAgent built the LLM compressor")
	return ag
}

// compressorModel returns the client and served window of the memory's
// compressor (the one the agent built), or nil when it is another one.
func compressorModel(t *testing.T, c MemoryCompressor) (LLMProvider, int) {
	t.Helper()
	lc, ok := c.(*LLMCompressor)
	require.True(t, ok, "the compressor is the agent's LLMCompressor")
	caller, ok := lc.llmCaller.(*promptRegistryCompressor)
	require.True(t, ok, "the compressor calls through the prompt registry")
	return caller.llm, caller.servedWindow
}

// sessionLimits returns the window and reply reservation of a session.
func sessionLimits(t *testing.T, s *Session) (int, int) {
	t.Helper()
	sm, ok := s.SegmentedMem.(*SegmentedMemory)
	require.True(t, ok, "the session has segmented memory")
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	return sm.tokenBudget.MaxTokens, sm.tokenBudget.ReservedTokens
}

// Every switch path (SetLLMProvider, SetLLMProviderForRole for the agent
// role, SetActiveProvider) brings memory to the new model: the window is
// max_context_tokens capped at the new model's listed window, the reservation
// covers the new client's max_tokens, the compressor the agent built is
// rebuilt on the new client without the base model's served window, and a
// cached session and a new one agree. A switch back restores the configured
// limits and the served window.
func TestModelSwitch_MemoryFollowsTheNewModel(t *testing.T) {
	t.Parallel()
	switches := []struct {
		name string
		to   func(ag *Agent, to LLMProvider)
	}{
		{"SetLLMProvider", func(ag *Agent, to LLMProvider) { ag.SetLLMProvider(to) }},
		{"SetLLMProviderForRole agent", func(ag *Agent, to LLMProvider) {
			ag.SetLLMProviderForRole(loomv1.LLMRole_LLM_ROLE_AGENT, to)
		}},
		{"SetActiveProvider", func(ag *Agent, to LLMProvider) {
			name := to.Model()
			ag.mu.Lock()
			if ag.providerPool == nil {
				ag.providerPool = map[string]LLMProvider{}
			}
			ag.providerPool[name] = to
			ag.mu.Unlock()
			require.NoError(t, ag.SetActiveProvider(name), "the pool entry exists")
		}},
	}
	for _, sw := range switches {
		t.Run(sw.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			base := &switchClient{provider: "anthropic", model: "claude-switch-base", sends: 8000}
			small := &switchClient{provider: "ollama", model: "llama3.1:8b", sends: 16000}
			listed := modelWindow(small.provider, small.model, 0)
			require.Greater(t, listed, 0, "precondition: the small model is listed")
			require.Less(t, listed, 200000, "precondition: the small model's window is below max_context_tokens")

			ag := switchTestAgent(t, base)
			cached := ag.memory.GetOrCreateSession(ctx, "cached")
			w, r := sessionLimits(t, cached)
			assert.Equal(t, 200000, w, "construction window")
			assert.Equal(t, 20000, r, "construction reservation")
			llm, served := compressorModel(t, ag.memory.compressor)
			assert.Same(t, base, llm, "the compressor starts on the base model")
			assert.Equal(t, 150000, served, "the base model's served window")

			sw.to(ag, small)
			wantReserved := EffectiveOutputReservation(small.provider, small.model, small.sends, 0, listed)
			for _, s := range []*Session{cached, ag.memory.GetOrCreateSession(ctx, "new")} {
				w, r = sessionLimits(t, s)
				assert.Equal(t, listed, w, "session %s: the window follows the new model", s.ID)
				assert.Equal(t, wantReserved, r, "session %s: the reservation covers the new client's max_tokens", s.ID)
				sm := s.SegmentedMem.(*SegmentedMemory)
				sm.mu.RLock()
				sessComp, sessLLM := sm.compressor, sm.llmProvider
				sm.mu.RUnlock()
				llm, served = compressorModel(t, sessComp)
				assert.Same(t, small, llm, "session %s: the compressor is rebuilt on the new model", s.ID)
				assert.Zero(t, served, "session %s: the base model's served window does not apply to another model", s.ID)
				assert.Same(t, small, sessLLM, "session %s: reranking uses the new model", s.ID)
			}

			sw.to(ag, base)
			w, r = sessionLimits(t, cached)
			assert.Equal(t, 200000, w, "a switch back restores the configured window")
			assert.Equal(t, 20000, r, "a switch back restores the configured reservation")
			llm, served = compressorModel(t, ag.memory.compressor)
			assert.Same(t, base, llm, "the compressor is back on the base model")
			assert.Equal(t, 150000, served, "the served window applies to the base model again")
		})
	}
}

// A runtime model switch keeps the limits the Memory's owner set through
// Memory.SetContextLimits. An embedder may set them on the Memory alone and
// leave the agent Config at zero; the switch then wrote the Config's zeros,
// and the sessions fell back to the 200000/20000 defaults after any
// SetLLMProvider, even one to the same model (pre-PR review R8). A switch to
// the configured model restores the owner's pair, a switch to another model
// caps the owner's window at that model's listing, and a switch back
// restores the pair again.
func TestModelSwitch_KeepsTheLimitsSetOnMemory(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		// cfgWindow and cfgReserved are the agent Config's limits.
		cfgWindow, cfgReserved int
		// before, when set, is called on the Memory before NewAgent; after,
		// when set, on the agent's Memory after NewAgent.
		before, after func(m *Memory)
		// wantWindow and wantReserved are the limits on the configured model.
		wantWindow, wantReserved int
	}{
		{
			name:       "limits set on the Memory only, the Config at zero",
			before:     func(m *Memory) { m.SetContextLimits(128000, 30000) },
			wantWindow: 128000, wantReserved: 30000,
		},
		{
			name:      "limits set on the Memory after construction win over the Config",
			cfgWindow: 200000, cfgReserved: 20000,
			after:      func(m *Memory) { m.SetContextLimits(100000, 9000) },
			wantWindow: 100000, wantReserved: 9000,
		},
		{
			name:       "limits set on the Memory only, below the other model's listing",
			before:     func(m *Memory) { m.SetContextLimits(64000, 6000) },
			wantWindow: 64000, wantReserved: 6000,
		},
		{
			name:      "limits from the Config only",
			cfgWindow: 150000, cfgReserved: 12000,
			wantWindow: 150000, wantReserved: 12000,
		},
		{
			name:       "no limits anywhere: the memory defaults",
			wantWindow: 200000, wantReserved: 20000,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			base := &switchClient{provider: "anthropic", model: "claude-switch-base", sends: 8000}
			sameModel := &switchClient{provider: "anthropic", model: "claude-switch-base", sends: 8000}
			small := &switchClient{provider: "ollama", model: "mistral:7b", sends: 4000}
			listed := modelWindow(small.provider, small.model, 0)
			require.Greater(t, listed, 0, "precondition: the small model is listed")
			require.Less(t, listed, tt.wantWindow, "precondition: the small model's window is below the owner's window")
			// A model whose listing is above some of the owner windows and
			// below the 200000 default: the owner's window is the cap's input,
			// not the Config's and not the default.
			mid := &switchClient{provider: "ollama", model: "llama3.1:8b", sends: 4000}
			listedMid := modelWindow(mid.provider, mid.model, 0)
			require.Equal(t, 128000, listedMid, "precondition: the listing of the mid model")

			cfg := DefaultConfig()
			cfg.PatternConfig = DefaultPatternConfig()
			cfg.PatternConfig.UseLLMClassifier = false
			cfg.MaxContextTokens, cfg.ReservedOutputTokens = tt.cfgWindow, tt.cfgReserved
			mem := NewMemory()
			if tt.before != nil {
				tt.before(mem)
			}
			ag := NewAgent(&mockBackend{}, base, WithConfig(cfg), WithMemory(mem))
			if tt.after != nil {
				tt.after(ag.memory)
			}
			cached := ag.memory.GetOrCreateSession(ctx, "cached")

			check := func(step string, wantWindow, wantReserved int) {
				t.Helper()
				for _, s := range []*Session{cached, ag.memory.GetOrCreateSession(ctx, "new after "+step)} {
					w, r := sessionLimits(t, s)
					assert.Equal(t, wantWindow, w, "%s, session %s: the window", step, s.ID)
					assert.Equal(t, wantReserved, r, "%s, session %s: the reservation", step, s.ID)
				}
			}
			check("construction", tt.wantWindow, tt.wantReserved)

			ag.SetLLMProvider(base)
			check("a switch to the same client", tt.wantWindow, tt.wantReserved)

			ag.SetLLMProvider(sameModel)
			check("a switch to another client of the configured model", tt.wantWindow, tt.wantReserved)

			ag.SetLLMProvider(small)
			check("a switch to a smaller model", listed,
				EffectiveOutputReservation(small.provider, small.model, small.sends, 0, listed))

			midWindow := min(tt.wantWindow, listedMid)
			ag.SetLLMProvider(mid)
			check("a switch to a model listed above some owner windows", midWindow,
				EffectiveOutputReservation(mid.provider, mid.model, mid.sends, 0, midWindow))

			ag.SetLLMProvider(base)
			check("a switch back", tt.wantWindow, tt.wantReserved)
		})
	}
}

// Memory.SetContextLimits after a switch to another model sets the owner's
// pair, and the Memory derives from it what the switch would: the window
// capped at that model's listing and that model's reservation. It used to
// write the owner's window as it was, above the model's window, and to keep
// the reservation of the switch when given 0 (pre-PR review round 2, Q9). A
// switch back restores the pair that was set.
func TestModelSwitch_LimitsSetAfterASwitchFollowTheModelSwitchedTo(t *testing.T) {
	t.Parallel()
	small := &switchClient{provider: "ollama", model: "mistral:7b", sends: 4000}
	listed := modelWindow(small.provider, small.model, 0)
	require.Greater(t, listed, 0, "precondition: the small model is listed")
	require.Less(t, listed, 200000, "precondition: the small model's window is below the configured window")
	below := listed - 2000
	require.Greater(t, below, 20000, "precondition: a window below the listing still holds the configured reservation")

	tests := []struct {
		name string
		// window and reserved are set on the Memory after the switch.
		window, reserved int
		// wantWindow is the window on the model switched to.
		wantWindow int
		// wantBackReserved is the reservation after a switch back.
		wantBackReserved int
	}{
		{name: "a window above the model's listing, no reservation", window: 500000, wantWindow: listed, wantBackReserved: 20000},
		{name: "a window above the model's listing, with a reservation", window: 500000, reserved: 50000, wantWindow: listed, wantBackReserved: 50000},
		{name: "a window below the model's listing", window: below, wantWindow: below, wantBackReserved: 20000},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			base := &switchClient{provider: "anthropic", model: "claude-switch-base", sends: 8000}
			ag := switchTestAgent(t, base)

			ag.SetLLMProvider(small)
			ag.memory.SetContextLimits(tt.window, tt.reserved)

			w, r := sessionLimits(t, ag.memory.GetOrCreateSession(ctx, "after the limits were set"))
			assert.Equal(t, tt.wantWindow, w, "the window must be the owner's window capped at the listing of the model switched to")
			assert.Equal(t, EffectiveOutputReservation(small.provider, small.model, small.sends, 0, tt.wantWindow), r,
				"the reservation must be that of the model switched to, on the new window")

			ag.SetLLMProvider(base)
			w, r = sessionLimits(t, ag.memory.GetOrCreateSession(ctx, "after the switch back"))
			assert.Equal(t, tt.window, w, "a switch back must restore the window that was set")
			assert.Equal(t, tt.wantBackReserved, r, "a switch back must restore the owner's reservation")
		})
	}
}

// A Memory handed on to a new agent after its earlier agent switched models
// takes the new agent's limits as they are: the new agent runs on its
// configured client, and the rule of the earlier agent's switch no longer
// applies.
func TestNewAgent_AMemoryHandedOnAfterASwitchTakesTheOwnersLimits(t *testing.T) {
	t.Parallel()
	small := &switchClient{provider: "ollama", model: "mistral:7b", sends: 4000}
	listed := modelWindow(small.provider, small.model, 0)
	require.Greater(t, listed, 0, "precondition: the small model is listed")
	require.Less(t, listed, 150000, "precondition: the small model's window is below the second agent's window")

	tests := []struct {
		name                     string
		cfgWindow, cfgReserved   int
		wantWindow, wantReserved int
	}{
		{name: "the new agent sets limits", cfgWindow: 150000, cfgReserved: 12000, wantWindow: 150000, wantReserved: 12000},
		{name: "the new agent sets none: the pair set on the Memory", wantWindow: 200000, wantReserved: 20000},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			mem := NewMemory()
			first := switchTestAgent(t, &switchClient{provider: "anthropic", model: "claude-switch-base", sends: 8000}, WithMemory(mem))
			require.Same(t, mem, first.memory, "precondition: the agent uses the given Memory")
			first.SetLLMProvider(small)
			w, _ := sessionLimits(t, mem.GetOrCreateSession(ctx, "on the small model"))
			require.Equal(t, listed, w, "precondition: the Memory is on the small model")

			cfg := DefaultConfig()
			cfg.PatternConfig = DefaultPatternConfig()
			cfg.PatternConfig.UseLLMClassifier = false
			cfg.MaxContextTokens, cfg.ReservedOutputTokens = tt.cfgWindow, tt.cfgReserved
			NewAgent(&mockBackend{}, &switchClient{provider: "anthropic", model: "claude-switch-base", sends: 8000}, WithConfig(cfg), WithMemory(mem))

			w, r := sessionLimits(t, mem.GetOrCreateSession(ctx, "under the new agent"))
			assert.Equal(t, tt.wantWindow, w, "the window must be the owner's, not the one of the earlier agent's switch")
			assert.Equal(t, tt.wantReserved, r, "the reservation must be the owner's, not the one of the earlier agent's switch")
		})
	}
}

// A Memory handed on to a new agent after its earlier agent switched models
// gives the new agent the window and reply reservation of the new agent's own
// model: the same pair a new agent on that client gets with a new Memory.
// NewAgent drops the earlier switch (forgetModelSwitch) before it reads the
// Memory for the gateway window (applyGatewayBudgetWindow), which skips a
// Memory that has a window. In the other order the window of the earlier
// agent's switch made it skip, and a gateway agent on a model its endpoint
// lists at 64000 budgeted against the 200000 default.
func TestNewAgent_AMemoryHandedOnAfterASwitchTakesTheWindowOfTheNewAgentsModel(t *testing.T) {
	registerBudgetCatalog(t) // the package catalog lists budgetTestSmallModel at 128000
	small := &switchClient{provider: "ollama", model: "mistral:7b", sends: 4000}
	listed := modelWindow(small.provider, small.model, 0)
	require.Greater(t, listed, 0, "precondition: the model the first agent switches to is listed")
	require.Less(t, listed, defaultContextWindowTokens, "precondition: its window is below the memory default")

	gateway := func(model string, entry *loomv1.ModelInfo) func() LLMProvider {
		return func() LLMProvider {
			return &endpointLLM{namedLLM: namedLLM{provider: llm.ProviderVercelAIGateway, model: model}, entry: entry}
		}
	}
	tests := []struct {
		name string
		// client builds the new agent's client; it is called twice, so the
		// handed-on Memory and the new Memory get clients that are equal.
		client     func() LLMProvider
		wantWindow int
	}{
		{
			name:       "gateway model its endpoint lists below the default",
			client:     gateway(budgetTestSmallModel, &loomv1.ModelInfo{ContextWindow: 64_000}),
			wantWindow: 64_000,
		},
		{
			name:       "gateway model its endpoint lists above the default",
			client:     gateway(budgetTestLargeModel, &loomv1.ModelInfo{ContextWindow: budgetTestLargeWindow}),
			wantWindow: defaultContextWindowTokens,
		},
		{
			name:       "gateway model its endpoint does not list",
			client:     gateway(budgetTestUnknownModel, nil),
			wantWindow: defaultContextWindowTokens,
		},
		{
			name: "model of another provider",
			client: func() LLMProvider {
				return &switchClient{provider: "anthropic", model: "claude-switch-other", sends: 8000}
			},
			wantWindow: defaultContextWindowTokens,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			newConfig := func() *Config {
				cfg := DefaultConfig()
				cfg.PatternConfig = DefaultPatternConfig()
				cfg.PatternConfig.UseLLMClassifier = false
				return cfg
			}

			// What a new agent on this client gets with a new Memory.
			fresh := NewAgent(&mockBackend{}, tt.client(), WithConfig(newConfig()), WithMemory(NewMemory()))
			freshWindow, freshReserved := sessionLimits(t, fresh.memory.GetOrCreateSession(ctx, "new memory"))
			require.Equal(t, tt.wantWindow, freshWindow, "precondition: the window of a new agent on this model")

			// A Memory whose first agent switched to a model with a smaller
			// window, and so holds that switch's window.
			mem := NewMemory()
			first := NewAgent(&mockBackend{}, &switchClient{provider: "anthropic", model: "claude-switch-base", sends: 8000},
				WithConfig(newConfig()), WithMemory(mem))
			first.SetLLMProvider(small)
			w, _ := sessionLimits(t, mem.GetOrCreateSession(ctx, "on the first agent's small model"))
			require.Equal(t, listed, w, "precondition: the Memory holds the window of the first agent's switch")

			NewAgent(&mockBackend{}, tt.client(), WithConfig(newConfig()), WithMemory(mem))
			w, r := sessionLimits(t, mem.GetOrCreateSession(ctx, "under the new agent"))
			assert.Equal(t, freshWindow, w, "the window must be that of the new agent's model, not the one of the earlier agent's switch")
			assert.Equal(t, freshReserved, r, "the reservation must be that of the new agent's model")
		})
	}
}

// endpointSwitchClient is a switchClient on the Vercel AI Gateway that reads
// the catalog of its own endpoint, as vercelgateway.Client does.
type endpointSwitchClient struct {
	switchClient
	entry *loomv1.ModelInfo
}

func (c *endpointSwitchClient) CatalogModel() *loomv1.ModelInfo { return c.entry }

// registryBuiltAgent builds an agent on client as the registry does: the
// runtime Config comes from RegistryAgentConfig, with the client's provider,
// model and max_tokens and maxContextTokens as llm.max_context_tokens.
func registryBuiltAgent(t *testing.T, client LLMProvider, maxTokens, maxContextTokens int) *Agent {
	t.Helper()
	cfg := RegistryAgentConfig(&loomv1.AgentConfig{
		Name: "switch-window-agent",
		Llm: &loomv1.LLMConfig{
			Provider:         client.Name(),
			Model:            client.Model(),
			MaxTokens:        int32(maxTokens),        // #nosec G115 -- a test figure
			MaxContextTokens: int32(maxContextTokens), // #nosec G115 -- a test figure
		},
	}, nil)
	cfg.PatternConfig = DefaultPatternConfig()
	cfg.PatternConfig.UseLLMClassifier = false
	return NewAgent(&mockBackend{}, client, WithConfig(cfg), WithMemory(NewMemory()))
}

// One rule gives the window and the reply reservation of a Vercel AI Gateway
// model at construction and at a runtime switch (gatewayBudgetLimits): an
// agent switched to model M budgets as a new agent built on M does, and a
// switch back restores the pair of construction. The switch used to read the
// package catalog (modelWindow), which answers from whichever endpoint
// registered first, and to cap a window NewAgent had derived for the first
// model as if the operator had set it.
//
// One difference from construction: a window the operator did set
// (max_context_tokens) was chosen for the configured model, so a switch
// caps it at the window the target's endpoint lists. The agent then budgets
// as a new agent on the target with that capped window does. Without the
// cap a session on the target could outgrow the target's window before a
// fold starts.
//
// The rows on another provider hold only for a model that nothing lists
// below the default and a client that reports no max_tokens. For a model
// listed below the default, a switch caps the window at the listing and a
// new agent gets the default; that difference is not decided here.
func TestModelSwitch_AGatewayModelBudgetsAsANewAgentOnItDoes(t *testing.T) {
	// The package catalog lists budgetTestSmallModel at 128000. The clients
	// below answer from their own endpoint, so that figure must never show.
	registerBudgetCatalog(t)

	type target struct {
		name string
		// client builds a client of the model; it is called once for the new
		// agent and once for the agent that switches.
		client     func() LLMProvider
		maxTokens  int
		wantWindow int
		// listed is the window the client's own endpoint lists for the
		// model (0 = it lists none). A switch caps a configured window
		// at it.
		listed int
	}
	gateway := func(model string, entry *loomv1.ModelInfo, maxTokens int) func() LLMProvider {
		return func() LLMProvider {
			return &endpointSwitchClient{
				switchClient: switchClient{provider: llm.ProviderVercelAIGateway, model: model, sends: maxTokens},
				entry:        entry,
			}
		}
	}
	instrumented := func(inner func() LLMProvider) func() LLMProvider {
		return func() LLMProvider { return llm.NewInstrumentedProvider(inner(), observability.NewNoOpTracer()) }
	}
	targets := []target{
		{
			name:       "gateway model the endpoint lists with a smaller window",
			client:     gateway(budgetTestSmallModel, &loomv1.ModelInfo{ContextWindow: 64_000}, 0),
			wantWindow: 64_000,
			listed:     64_000,
		},
		{
			name:       "gateway model the endpoint lists with a smaller window, max_tokens set",
			client:     gateway(budgetTestSmallModel, &loomv1.ModelInfo{ContextWindow: 64_000}, 4096),
			maxTokens:  4096,
			wantWindow: 64_000,
			listed:     64_000,
		},
		{
			name:       "gateway model the endpoint lists with a smaller window, instrumented client",
			client:     instrumented(gateway(budgetTestSmallModel, &loomv1.ModelInfo{ContextWindow: 64_000}, 4096)),
			maxTokens:  4096,
			wantWindow: 64_000,
			listed:     64_000,
		},
		{
			name:       "gateway model the endpoint lists with a larger window",
			client:     gateway(budgetTestLargeModel, &loomv1.ModelInfo{ContextWindow: budgetTestLargeWindow}, 0),
			wantWindow: defaultContextWindowTokens,
			listed:     budgetTestLargeWindow,
		},
		{
			name:       "gateway model the endpoint lists with a larger window, max_tokens set",
			client:     gateway(budgetTestLargeModel, &loomv1.ModelInfo{ContextWindow: budgetTestLargeWindow}, 4096),
			maxTokens:  4096,
			wantWindow: defaultContextWindowTokens,
			listed:     budgetTestLargeWindow,
		},
		{
			// The package catalog lists this model at 128000 for another
			// endpoint; this endpoint does not list it.
			name:       "gateway model the endpoint does not list",
			client:     gateway(budgetTestSmallModel, nil, 0),
			wantWindow: defaultContextWindowTokens,
		},
		{
			name: "model of another provider that nothing lists below the default",
			client: func() LLMProvider {
				return &switchClient{provider: "anthropic", model: "claude-switch-other"}
			},
			wantWindow: defaultContextWindowTokens,
		},
	}
	bases := []struct {
		name   string
		client func() LLMProvider
		// maxContextTokens is llm.max_context_tokens of both agents.
		maxContextTokens int
		// wantWindow, when set, is the window of a new agent on every
		// target: at construction a configured window is used as is. A
		// switch caps it at the window the target's endpoint lists.
		wantWindow int
	}{
		{
			name: "from a model of another provider",
			client: func() LLMProvider {
				return &switchClient{provider: "anthropic", model: "claude-switch-base"}
			},
		},
		{
			// NewAgent derives 128000 for this model. It is not a setting:
			// the switch must not treat it as max_context_tokens.
			name:   "from a gateway model with a derived window",
			client: gateway(budgetTestSmallModel+"-base", &loomv1.ModelInfo{ContextWindow: 128_000}, 0),
		},
		{
			name:             "from a gateway model, max_context_tokens set",
			client:           gateway(budgetTestSmallModel+"-base", &loomv1.ModelInfo{ContextWindow: 128_000}, 0),
			maxContextTokens: 150_000,
			wantWindow:       150_000,
		},
	}
	for _, base := range bases {
		for _, tt := range targets {
			t.Run(base.name+"/"+tt.name, func(t *testing.T) {
				ctx := context.Background()
				wantWindow := tt.wantWindow
				if base.wantWindow > 0 {
					wantWindow = base.wantWindow
				}

				fresh := registryBuiltAgent(t, tt.client(), tt.maxTokens, base.maxContextTokens)
				freshWindow, freshReserved := sessionLimits(t, fresh.memory.GetOrCreateSession(ctx, "new agent"))
				require.Equal(t, wantWindow, freshWindow, "precondition: the window of a new agent on the model")
				if base.maxContextTokens > tt.listed && tt.listed > 0 {
					// The configured window is above the target's listing:
					// the switch caps it, and the pair is that of a new
					// agent on the target with the capped window.
					capped := registryBuiltAgent(t, tt.client(), tt.maxTokens, tt.listed)
					freshWindow, freshReserved = sessionLimits(t, capped.memory.GetOrCreateSession(ctx, "new agent, capped window"))
					require.Equal(t, tt.listed, freshWindow, "precondition: a new agent with the capped window budgets against it")
				}

				ag := registryBuiltAgent(t, base.client(), 0, base.maxContextTokens)
				cached := ag.memory.GetOrCreateSession(ctx, "cached")
				baseWindow, baseReserved := sessionLimits(t, cached)

				ag.SetLLMProvider(tt.client())
				for _, s := range []*Session{cached, ag.memory.GetOrCreateSession(ctx, "new after the switch")} {
					w, r := sessionLimits(t, s)
					assert.Equal(t, freshWindow, w, "session %s: the window after the switch must be that of a new agent on the model, a configured window capped at the listing", s.ID)
					assert.Equal(t, freshReserved, r, "session %s: the reservation after the switch must be that of a new agent on the model with that window", s.ID)
				}

				ag.SetLLMProvider(base.client())
				for _, s := range []*Session{cached, ag.memory.GetOrCreateSession(ctx, "new after the switch back")} {
					w, r := sessionLimits(t, s)
					assert.Equal(t, baseWindow, w, "session %s: a switch back must restore the window of construction", s.ID)
					assert.Equal(t, baseReserved, r, "session %s: a switch back must restore the reservation of construction", s.ID)
				}
			})
		}
	}
}

// The Memory of a gateway agent whose window NewAgent derived keeps, as its
// owner's limits, what the owner set: nothing at construction, and later
// the pair given to Memory.SetContextLimits. That pair is used as it is on
// the configured model. On another gateway model the window is the owner's
// window, capped at the window that model's endpoint lists, and a switch
// back restores the pair.
func TestModelSwitch_LimitsSetOnTheMemoryOfAGatewayAgentAreTheOwners(t *testing.T) {
	registerBudgetCatalog(t)
	ctx := context.Background()
	base := &endpointSwitchClient{
		switchClient: switchClient{provider: llm.ProviderVercelAIGateway, model: budgetTestSmallModel + "-base"},
		entry:        &loomv1.ModelInfo{ContextWindow: 128_000},
	}
	other := &endpointSwitchClient{
		switchClient: switchClient{provider: llm.ProviderVercelAIGateway, model: budgetTestSmallModel},
		entry:        &loomv1.ModelInfo{ContextWindow: 64_000},
	}
	ag := registryBuiltAgent(t, base, 0, 0)
	limits := func(step string) (int, int) {
		return sessionLimits(t, ag.memory.GetOrCreateSession(ctx, step))
	}

	w, r := limits("construction")
	require.Equal(t, 128_000, w, "precondition: NewAgent derived the catalog window")
	require.Equal(t, 12_800, r, "precondition: the reservation of the derived window")
	ag.memory.mu.RLock()
	ownerWindow := ag.memory.ownerMaxContextTokens
	ag.memory.mu.RUnlock()
	assert.Zero(t, ownerWindow, "the derived window must not become the owner's window")

	ag.memory.SetContextLimits(100_000, 9_000)
	w, r = limits("limits set on the Memory")
	assert.Equal(t, 100_000, w, "a window set on the Memory is used as it is")
	assert.Equal(t, 9_000, r, "a reservation set on the Memory is used as it is")

	// roomy lists more than the owner's window, other lists less.
	roomy := &endpointSwitchClient{
		switchClient: switchClient{provider: llm.ProviderVercelAIGateway, model: budgetTestLargeModel},
		entry:        &loomv1.ModelInfo{ContextWindow: budgetTestLargeWindow},
	}
	for _, tt := range []struct {
		step       string
		client     *endpointSwitchClient
		wantWindow int
		why        string
	}{
		{"on a gateway model listed above the owner's window", roomy, 100_000, "the owner's window is used as it is below the model's listing"},
		{"on a gateway model listed below the owner's window", other, 64_000, "the owner's window is capped at the model's listing"},
	} {
		fresh := registryBuiltAgent(t, &endpointSwitchClient{switchClient: switchClient{provider: tt.client.provider, model: tt.client.model}, entry: tt.client.entry}, 0, tt.wantWindow)
		_, freshReserved := sessionLimits(t, fresh.memory.GetOrCreateSession(ctx, "new agent with this window"))
		ag.SetLLMProvider(tt.client)
		w, r = limits(tt.step)
		assert.Equal(t, tt.wantWindow, w, tt.why)
		assert.Equal(t, freshReserved, r, "%s: the reservation is that of a new agent on the model with this window", tt.step)
	}

	ag.SetLLMProvider(base)
	w, r = limits("back on the configured model")
	assert.Equal(t, 100_000, w, "a switch back restores the window that was set")
	assert.Equal(t, 9_000, r, "a switch back restores the reservation that was set")
}

// Each switch of the agent's model writes one line, on the Memory's logger,
// with the agent, the model, and memory's window and reply reservation
// before and after. A switch used to log nothing, so a changed fold point
// could not be traced to it.
func TestModelSwitch_LogsTheModelAndTheLimits(t *testing.T) {
	t.Parallel()
	base := &switchClient{provider: "anthropic", model: "claude-switch-base", sends: 8000}
	small := &switchClient{provider: "ollama", model: "mistral:7b", sends: 4000}
	listed := modelWindow(small.provider, small.model, 0)
	require.Greater(t, listed, 0, "precondition: the small model is listed")
	ag := switchTestAgent(t, base, WithName("switch-logger"))
	core, logs := observer.New(zapcore.InfoLevel)
	ag.memory.SetLogger(zap.New(core))

	ag.SetLLMProvider(small)
	ag.SetLLMProvider(base)

	lines := logs.FilterMessageSnippet("agent model switched").All()
	require.Len(t, lines, 2, "one line for each switch")
	wantReserved := EffectiveOutputReservation(small.provider, small.model, small.sends, 0, listed)
	assert.Equal(t, map[string]interface{}{
		"agent": "switch-logger", "provider": "ollama", "model": "mistral:7b",
		"window_tokens_before": int64(200000), "window_tokens": int64(listed),
		"reserved_output_tokens_before": int64(20000), "reserved_output_tokens": int64(wantReserved),
	}, lines[0].ContextMap(), "the line of the switch to the small model")
	assert.Equal(t, map[string]interface{}{
		"agent": "switch-logger", "provider": "anthropic", "model": "claude-switch-base",
		"window_tokens_before": int64(listed), "window_tokens": int64(200000),
		"reserved_output_tokens_before": int64(wantReserved), "reserved_output_tokens": int64(20000),
	}, lines[1].ContextMap(), "the line of the switch back")
}

// Each switch of the compressor role writes one line, on the Memory's logger,
// with the agent, the model the fold compressor calls now, and the window it
// is served with. The switch changes the largest fold input and used to log
// nothing (pre-PR review round 2, R13).
func TestModelSwitch_CompressorRoleLogsTheModelAndTheServedWindow(t *testing.T) {
	t.Parallel()
	base := &switchClient{provider: "anthropic", model: "claude-switch-base"}
	dedicated := &switchClient{provider: "openai", model: "served-compressor"}
	other := &switchClient{provider: "anthropic", model: "claude-switch-other"}
	ag := switchTestAgent(t, base, WithName("compressor-logger"), WithCompressorLLM(dedicated), func(a *Agent) {
		a.config.CompressorMaxModelContextTokens = 30000
	})
	core, logs := observer.New(zapcore.InfoLevel)
	ag.memory.SetLogger(zap.New(core))

	ag.SetLLMProviderForRole(loomv1.LLMRole_LLM_ROLE_COMPRESSOR, other)
	ag.SetLLMProviderForRole(loomv1.LLMRole_LLM_ROLE_COMPRESSOR, dedicated)
	ag.SetLLMProviderForRole(loomv1.LLMRole_LLM_ROLE_COMPRESSOR, nil)

	lines := logs.FilterMessageSnippet("compressor model switched").All()
	require.Len(t, lines, 3, "one line for each switch of the compressor role")
	assert.Equal(t, map[string]interface{}{
		"agent": "compressor-logger", "provider": "anthropic", "model": "claude-switch-other",
		"dedicated": true, "served_window_tokens": int64(0), "compressor_rebuilt": true,
	}, lines[0].ContextMap(), "the line of the switch to another compressor model: its listing applies")
	assert.Equal(t, map[string]interface{}{
		"agent": "compressor-logger", "provider": "openai", "model": "served-compressor",
		"dedicated": true, "served_window_tokens": int64(30000), "compressor_rebuilt": true,
	}, lines[1].ContextMap(), "the line of the switch back to the configured compressor model")
	assert.Equal(t, map[string]interface{}{
		"agent": "compressor-logger", "provider": "anthropic", "model": "claude-switch-base",
		"dedicated": false, "served_window_tokens": int64(150000), "compressor_rebuilt": true,
	}, lines[2].ContextMap(), "the line of the switch to no dedicated compressor: the agent's own model and its served window")
	assert.Empty(t, logs.FilterMessageSnippet("agent model switched").All(), "a compressor switch is not an agent-model switch")
}

// A dedicated compressor LLM is not the agent's model: a switch of the
// agent's model leaves the compressor and memory's reranking provider as
// they are, and still moves the window.
func TestModelSwitch_DedicatedCompressorStays(t *testing.T) {
	t.Parallel()
	base := &switchClient{provider: "anthropic", model: "claude-switch-base"}
	dedicated := &switchClient{provider: "anthropic", model: "claude-switch-compressor"}
	small := &switchClient{provider: "ollama", model: "llama3.1:8b", sends: 16000}
	ag := switchTestAgent(t, base, WithCompressorLLM(dedicated))
	before := ag.memory.compressor
	s := ag.memory.GetOrCreateSession(context.Background(), "s")

	ag.SetLLMProvider(small)

	assert.Same(t, before, ag.memory.compressor, "the dedicated compressor is not rebuilt")
	llm, _ := compressorModel(t, ag.memory.compressor)
	assert.Same(t, dedicated, llm, "the compressor stays on its own model")
	assert.Same(t, dedicated, ag.memory.llmProvider, "reranking stays on the compressor model")
	w, _ := sessionLimits(t, s)
	assert.Equal(t, modelWindow(small.provider, small.model, 0), w, "the window follows the agent's model")
}

// A compressor an embedder set on the agent's memory is never replaced by a
// switch; only the one the agent built is.
func TestModelSwitch_EmbedderCompressorStays(t *testing.T) {
	t.Parallel()
	base := &switchClient{provider: "anthropic", model: "claude-switch-base"}
	ag := switchTestAgent(t, base)
	own := NewLLMCompressor(nil)
	ag.memory.SetCompressor(own)

	ag.SetLLMProvider(&switchClient{provider: "ollama", model: "llama3.1:8b"})

	assert.Same(t, own, ag.memory.compressor, "the embedder's compressor stays")
}

// A switch of the compressor role rebuilds the compressor on the new
// compressor model; clearing the role puts it back on the agent's model.
func TestModelSwitch_CompressorRoleRebuildsTheCompressor(t *testing.T) {
	t.Parallel()
	base := &switchClient{provider: "anthropic", model: "claude-switch-base"}
	dedicated := &switchClient{provider: "anthropic", model: "claude-switch-compressor"}
	ag := switchTestAgent(t, base)

	ag.SetLLMProviderForRole(loomv1.LLMRole_LLM_ROLE_COMPRESSOR, dedicated)
	llm, served := compressorModel(t, ag.memory.compressor)
	assert.Same(t, dedicated, llm, "the compressor runs on the new compressor model")
	assert.Zero(t, served, "a dedicated compressor has no served window")

	ag.SetLLMProviderForRole(loomv1.LLMRole_LLM_ROLE_COMPRESSOR, nil)
	llm, served = compressorModel(t, ag.memory.compressor)
	assert.Same(t, base, llm, "clearing the role puts the compressor on the agent's model")
	assert.Equal(t, 150000, served, "with the agent's served window")
}

// Switches while turns run and sessions are created: run with -race. Two
// switch goroutines race each other, so the end state must be one client's
// throughout: the agent's client, memory's compressor and reranking provider,
// and every session's window, including sessions created during the
// switches.
func TestModelSwitch_WhileATurnRuns(t *testing.T) {
	t.Parallel()
	base := &switchClient{provider: "anthropic", model: "claude-switch-base", toolTurns: 2}
	small := &switchClient{provider: "ollama", model: "llama3.1:8b", sends: 16000, toolTurns: 2}
	ag := switchTestAgent(t, base)
	ag.RegisterTool(&shuttle.MockTool{
		MockName: "rows",
		MockExecute: func(_ context.Context, _ map[string]interface{}) (*shuttle.Result, error) {
			return &shuttle.Result{Success: true, Data: "row 1\nrow 2"}, nil
		},
	})

	ctx := context.Background()
	var wg sync.WaitGroup
	stop := make(chan struct{})
	for g := 0; g < 2; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; ; i++ {
				select {
				case <-stop:
					return
				default:
				}
				if (i+g)%2 == 0 {
					ag.SetLLMProvider(small)
				} else {
					ag.SetLLMProvider(base)
				}
			}
		}(g)
	}
	var created sync.WaitGroup
	for i := 0; i < 20; i++ {
		created.Add(1)
		go func(i int) {
			defer created.Done()
			ag.memory.GetOrCreateSession(ctx, "made-"+string(rune('a'+i)))
		}(i)
	}
	for i := 0; i < 3; i++ {
		_, err := ag.Chat(ctx, "turn", "list the rows")
		require.NoError(t, err, "a turn runs while the model switches")
	}
	created.Wait()
	close(stop)
	wg.Wait()

	final := ag.currentLLM()
	want := 200000
	if final == LLMProvider(small) {
		want = modelWindow(small.provider, small.model, 0)
	}
	llm, _ := compressorModel(t, ag.memory.compressor)
	assert.Same(t, final, llm, "memory's compressor is on the agent's final client")
	assert.Same(t, final, ag.memory.llmProvider, "memory's reranking is on the agent's final client")
	ag.memory.mu.RLock()
	sessions := make([]*Session, 0, len(ag.memory.sessions))
	for _, s := range ag.memory.sessions {
		sessions = append(sessions, s)
	}
	ag.memory.mu.RUnlock()
	require.Len(t, sessions, 21, "the turn's session and the created ones")
	for _, s := range sessions {
		w, _ := sessionLimits(t, s)
		assert.Equal(t, want, w, "session %s has the final client's window", s.ID)
	}
}

// getOrCreate builds a new session from a snapshot, outside the lock. A
// switch that lands during that build must still reach the session: it is
// brought up to date before it is cached. The system prompt function runs
// inside the build, so the switch is made from there.
func TestModelSwitch_SessionBuiltAcrossASwitchTakesTheNewModel(t *testing.T) {
	t.Parallel()
	base := &switchClient{provider: "anthropic", model: "claude-switch-base"}
	small := &switchClient{provider: "ollama", model: "llama3.1:8b", sends: 16000}
	ag := switchTestAgent(t, base)
	var once sync.Once
	ag.memory.SetSystemPromptFunc(func(context.Context) string {
		once.Do(func() { ag.SetLLMProvider(small) })
		return "ROM"
	})

	s := ag.memory.GetOrCreateSession(context.Background(), "built-across")

	w, _ := sessionLimits(t, s)
	assert.Equal(t, modelWindow(small.provider, small.model, 0), w, "the session has the new model's window")
	sm := s.SegmentedMem.(*SegmentedMemory)
	sm.mu.RLock()
	comp := sm.compressor
	sm.mu.RUnlock()
	llm, _ := compressorModel(t, comp)
	assert.Same(t, small, llm, "the session's compressor is on the new model")
}

// compressor_llm.max_model_context_tokens describes the configured
// compressor model only: a compressor role switch to another model drops
// it, and a switch back applies it again.
func TestModelSwitch_CompressorServedWindowFollowsTheConfiguredCompressor(t *testing.T) {
	t.Parallel()
	base := &switchClient{provider: "anthropic", model: "claude-switch-base"}
	dedicated := &switchClient{provider: "openai", model: "served-compressor"}
	other := &switchClient{provider: "anthropic", model: "claude-switch-other"}
	ag := switchTestAgent(t, base, WithCompressorLLM(dedicated), func(a *Agent) {
		a.config.CompressorMaxModelContextTokens = 30000
	})
	llm, served := compressorModel(t, ag.memory.compressor)
	require.Same(t, dedicated, llm, "precondition: the dedicated compressor")
	assert.Equal(t, 30000, served, "the configured compressor's served window")

	ag.SetLLMProviderForRole(loomv1.LLMRole_LLM_ROLE_COMPRESSOR, other)
	_, served = compressorModel(t, ag.memory.compressor)
	assert.Zero(t, served, "another compressor model uses its listing")

	ag.SetLLMProviderForRole(loomv1.LLMRole_LLM_ROLE_COMPRESSOR, dedicated)
	_, served = compressorModel(t, ag.memory.compressor)
	assert.Equal(t, 30000, served, "the configured compressor model gets its served window again")
}
