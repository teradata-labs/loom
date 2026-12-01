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
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

// storedConfigRegistry opens a registry on dir (config directory and
// agents.db). Tests call it more than once on one dir to model a restart.
func storedConfigRegistry(t *testing.T, dir string, logger *zap.Logger) *Registry {
	t.Helper()
	r, err := NewRegistry(RegistryConfig{
		ConfigDir:   dir,
		DBPath:      filepath.Join(dir, "registry.db"),
		LLMProvider: &mockLLMProvider{},
		Logger:      logger,
	})
	require.NoError(t, err, "the registry must open")
	return r
}

// writeAgentFile writes one file under <dir>/agents.
func writeAgentFile(t *testing.T, dir, file, content string) string {
	t.Helper()
	agentsDir := filepath.Join(dir, "agents")
	require.NoError(t, os.MkdirAll(agentsDir, 0o750), "the agents directory must exist")
	path := filepath.Join(agentsDir, file)
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600), "the agent file must be written")
	return path
}

func configNames(r *Registry) []string {
	var names []string
	for _, c := range r.ListConfigs() {
		names = append(names, c.GetName())
	}
	return names
}

// TestRegistry_LoadAgents_FailedFileDoesNotServeStoredConfig is the upgrade
// scenario from the pre-PR review (R1): an earlier run stored the agent's
// config in agents.db, the file now fails to load, and the registry must not
// build the agent from the stored config. The agent keeps its GUID, and a
// fixed file is served again under it.
func TestRegistry_LoadAgents_FailedFileDoesNotServeStoredConfig(t *testing.T) {
	const good = "agent:\n  name: stored-agent\n  system_prompt: first prompt\n  memory:\n    type: memory\n"

	tests := []struct {
		name string
		// file is the file name under agents/.
		file string
		// broken replaces the file before the second registry opens.
		broken string
		// wantErrContains is a fragment of the load error that the log must carry.
		wantErrContains string
	}{
		{
			name:            "memory_compression value outside int32 (the name is read from the file)",
			file:            "any-file-name.yaml",
			broken:          "agent:\n  name: stored-agent\n  memory:\n    type: memory\n    memory_compression:\n      max_l1_messages: 9999999999\n",
			wantErrContains: "max_l1_messages",
		},
		{
			name:            "YAML syntax error (the name is the file stem)",
			file:            "stored-agent.yaml",
			broken:          "agent:\n  name: stored-agent\n  system_prompt: [unterminated\n",
			wantErrContains: "failed to parse YAML config",
		},
		{
			name:            "validation failure (the loader accepts the file)",
			file:            "any-file-name.yaml",
			broken:          "agent:\n  name: stored-agent\n  memory:\n    type: redis\n",
			wantErrContains: "unsupported memory type",
		},
		{
			name:            "k8s-style file (the name is metadata.name)",
			file:            "any-file-name.yaml",
			broken:          "apiVersion: loom/v1\nkind: Agent\nmetadata:\n  name: stored-agent\nspec:\n  memory:\n    type: memory\n    memory_compression:\n      workload_profile: fastest\n",
			wantErrContains: "workload_profile",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := writeAgentFile(t, dir, tc.file, good)

			// Run 1: the valid file is loaded and stored.
			r1 := storedConfigRegistry(t, dir, zap.NewNop())
			require.NoError(t, r1.LoadAgents(t.Context()), "run 1 must load")
			info1, err := r1.GetAgentInfo("stored-agent")
			require.NoError(t, err, "run 1 must register the agent")
			guid := info1.ID
			require.NoError(t, r1.Close(), "run 1 must close")

			// Run 2: the file is broken.
			require.NoError(t, os.WriteFile(path, []byte(tc.broken), 0o600), "the broken file must be written")
			core, logs := observer.New(zapcore.ErrorLevel)
			r2 := storedConfigRegistry(t, dir, zap.New(core))
			require.NotNil(t, r2.GetConfig("stored-agent"), "precondition: the stored config is loaded from agents.db")
			require.NoError(t, r2.LoadAgents(t.Context()), "LoadAgents reports a bad file in the log, not as an error")

			assert.Nil(t, r2.GetConfig("stored-agent"), "the stored config must not be served when the file fails")
			assert.NotContains(t, configNames(r2), "stored-agent", "ListConfigs must not list the agent (looms serve builds from it)")
			_, err = r2.CreateAgent(t.Context(), "stored-agent")
			assert.Error(t, err, "CreateAgent must fail for the agent")
			_, err = r2.GetAgent(t.Context(), "stored-agent")
			assert.Error(t, err, "GetAgent by name must fail for the agent")
			_, err = r2.GetAgent(t.Context(), guid)
			assert.Error(t, err, "GetAgent by GUID must fail for the agent")
			info2, err := r2.GetAgentInfo("stored-agent")
			require.NoError(t, err, "the agent must keep its registry entry")
			assert.Equal(t, guid, info2.ID, "the agent must keep its GUID")

			var found bool
			for _, e := range logs.All() {
				fields := e.ContextMap()
				if fields["agent"] != "stored-agent" || fields["stored_config_dropped"] != true {
					continue
				}
				found = true
				assert.Equal(t, path, fields["file"], "the log line must name the file")
				assert.Contains(t, fields["error"], tc.wantErrContains, "the log line must carry the load error")
				assert.Contains(t, e.Message, "stored by an earlier run is not used", "the log line must say the stored config is not used")
			}
			assert.True(t, found, "one error line must name the agent and say its stored config was dropped")
			require.NoError(t, r2.Close(), "run 2 must close")

			// Run 3: the file is fixed; the agent is served again with its GUID.
			fixed := "agent:\n  name: stored-agent\n  system_prompt: second prompt\n  memory:\n    type: memory\n"
			require.NoError(t, os.WriteFile(path, []byte(fixed), 0o600), "the fixed file must be written")
			r3 := storedConfigRegistry(t, dir, zap.NewNop())
			t.Cleanup(func() { _ = r3.Close() })
			require.NoError(t, r3.LoadAgents(t.Context()), "run 3 must load")
			cfg := r3.GetConfig("stored-agent")
			require.NotNil(t, cfg, "the fixed file must be served")
			assert.Equal(t, "second prompt", cfg.GetSystemPrompt(), "the served config must be the fixed file")
			ag, err := r3.GetAgent(t.Context(), "stored-agent")
			require.NoError(t, err, "the agent must build from the fixed file")
			assert.Equal(t, guid, ag.GetID(), "the agent must have the GUID of run 1")
		})
	}
}

// TestRegistry_LoadAgents_FailedFileThenReloadServesAgain covers the other way
// back: the operator fixes the file while the process runs and the file reload
// (the path WatchConfigs takes) registers the config under the same GUID.
func TestRegistry_LoadAgents_FailedFileThenReloadServesAgain(t *testing.T) {
	dir := t.TempDir()
	path := writeAgentFile(t, dir, "stored-agent.yaml", "agent:\n  name: stored-agent\n  memory:\n    type: memory\n")
	r1 := storedConfigRegistry(t, dir, zap.NewNop())
	require.NoError(t, r1.LoadAgents(t.Context()), "run 1 must load")
	info1, err := r1.GetAgentInfo("stored-agent")
	require.NoError(t, err, "run 1 must register the agent")
	require.NoError(t, r1.Close(), "run 1 must close")

	require.NoError(t, os.WriteFile(path, []byte("agent:\n  name: stored-agent\n  memory:\n    type: redis\n"), 0o600), "the broken file must be written")
	r2 := storedConfigRegistry(t, dir, zap.NewNop())
	t.Cleanup(func() { _ = r2.Close() })
	require.NoError(t, r2.LoadAgents(t.Context()), "run 2 must load")
	require.Nil(t, r2.GetConfig("stored-agent"), "the stored config must not be served")

	require.NoError(t, os.WriteFile(path, []byte("agent:\n  name: stored-agent\n  system_prompt: fixed\n  memory:\n    type: memory\n"), 0o600), "the fixed file must be written")
	r2.reloadAgentFile(t.Context(), path, "stored-agent")

	cfg := r2.GetConfig("stored-agent")
	require.NotNil(t, cfg, "the reload must register the fixed file")
	assert.Equal(t, "fixed", cfg.GetSystemPrompt(), "the served config must be the fixed file")
	ag, err := r2.GetAgent(t.Context(), "stored-agent")
	require.NoError(t, err, "the agent must build after the reload")
	assert.Equal(t, info1.ID, ag.GetID(), "the agent must have the GUID of run 1")
}

// TestRegistry_LoadAgents_KeepsConfigsThatHaveNoFailedFile pins what the rule
// must not drop: a stored agent with no file, a config that another file
// loaded, a config registered in this process, and a built agent.
func TestRegistry_LoadAgents_KeepsConfigsThatHaveNoFailedFile(t *testing.T) {
	t.Run("a stored agent with no file is still served", func(t *testing.T) {
		dir := t.TempDir()
		r1 := storedConfigRegistry(t, dir, zap.NewNop())
		r1.RegisterConfig(createTestAgentConfig("file-less"))
		_, err := r1.CreateAgent(t.Context(), "file-less")
		require.NoError(t, err, "run 1 must create and store the file-less agent")
		info1, err := r1.GetAgentInfo("file-less")
		require.NoError(t, err, "run 1 must register the agent")
		require.NoError(t, r1.Close(), "run 1 must close")

		// Another agent's file is broken; it must not touch the file-less one.
		writeAgentFile(t, dir, "other.yaml", "agent:\n  name: other\n  memory:\n    type: redis\n")
		r2 := storedConfigRegistry(t, dir, zap.NewNop())
		t.Cleanup(func() { _ = r2.Close() })
		require.NoError(t, r2.LoadAgents(t.Context()), "run 2 must load")

		require.NotNil(t, r2.GetConfig("file-less"), "a stored agent with no file must still be served")
		ag, err := r2.GetAgent(t.Context(), "file-less")
		require.NoError(t, err, "the file-less agent must build")
		assert.Equal(t, info1.ID, ag.GetID(), "the file-less agent must keep its GUID")
		assert.Nil(t, r2.GetConfig("other"), "the agent with the bad file has no config")
	})

	for _, order := range []struct {
		name, goodFile, badFile string
	}{
		{"the good file is read first", "a-good.yaml", "b-bad.yaml"},
		{"the bad file is read first", "b-good.yaml", "a-bad.yaml"},
	} {
		t.Run("a config loaded from one file is not dropped by another file with the same name: "+order.name, func(t *testing.T) {
			dir := t.TempDir()
			goodPath := writeAgentFile(t, dir, order.goodFile, "agent:\n  name: shared-name\n  system_prompt: from the good file\n  memory:\n    type: memory\n")
			r1 := storedConfigRegistry(t, dir, zap.NewNop())
			require.NoError(t, r1.LoadAgents(t.Context()), "run 1 must load")
			require.NoError(t, r1.Close(), "run 1 must close")

			writeAgentFile(t, dir, order.badFile, "agent:\n  name: shared-name\n  memory:\n    type: redis\n")
			r2 := storedConfigRegistry(t, dir, zap.NewNop())
			t.Cleanup(func() { _ = r2.Close() })
			require.NoError(t, r2.LoadAgents(t.Context()), "run 2 must load")

			cfg := r2.GetConfig("shared-name")
			require.NotNil(t, cfg, "the config from the good file must be served")
			assert.Equal(t, "from the good file", cfg.GetSystemPrompt(), "the served config must come from the good file")
			r2.mu.RLock()
			boundPath := r2.configPaths["shared-name"]
			r2.mu.RUnlock()
			assert.Equal(t, goodPath, boundPath, "the agent must stay bound to the good file")
		})
	}

	t.Run("a config registered in this process is not dropped", func(t *testing.T) {
		dir := t.TempDir()
		path := writeAgentFile(t, dir, "runtime.yaml", "agent:\n  name: runtime\n  memory:\n    type: memory\n")
		r1 := storedConfigRegistry(t, dir, zap.NewNop())
		require.NoError(t, r1.LoadAgents(t.Context()), "run 1 must load")
		require.NoError(t, r1.Close(), "run 1 must close")

		require.NoError(t, os.WriteFile(path, []byte("agent:\n  name: runtime\n  memory:\n    type: redis\n"), 0o600), "the broken file must be written")
		r2 := storedConfigRegistry(t, dir, zap.NewNop())
		t.Cleanup(func() { _ = r2.Close() })
		// The embedder replaces the stored config before LoadAgents runs.
		registered := createTestAgentConfig("runtime")
		r2.RegisterConfig(registered)
		require.NoError(t, r2.LoadAgents(t.Context()), "run 2 must load")
		assert.Same(t, registered, r2.GetConfig("runtime"), "a config registered in this process must stay")
	})

	t.Run("an agent already built from the stored config is not dropped", func(t *testing.T) {
		dir := t.TempDir()
		path := writeAgentFile(t, dir, "built.yaml", "agent:\n  name: built\n  memory:\n    type: memory\n")
		r1 := storedConfigRegistry(t, dir, zap.NewNop())
		require.NoError(t, r1.LoadAgents(t.Context()), "run 1 must load")
		require.NoError(t, r1.Close(), "run 1 must close")

		require.NoError(t, os.WriteFile(path, []byte("agent:\n  name: built\n  memory:\n    type: redis\n"), 0o600), "the broken file must be written")
		r2 := storedConfigRegistry(t, dir, zap.NewNop())
		t.Cleanup(func() { _ = r2.Close() })
		built, err := r2.CreateAgent(t.Context(), "built")
		require.NoError(t, err, "the agent must build from the stored config before LoadAgents")
		require.NoError(t, r2.LoadAgents(t.Context()), "run 2 must load")
		assert.NotNil(t, r2.GetConfig("built"), "the config of a built agent must stay, so config and agent match")
		got, err := r2.GetAgent(t.Context(), "built")
		require.NoError(t, err, "the built agent must still be served")
		assert.Same(t, built, got, "the built agent must be the same instance")
	})
}

// namedMockLLM is a mock provider that reports a provider name
// ValidateAgentConfig accepts; a workflow agent takes its llm block from the
// registry's provider.
type namedMockLLM struct {
	mockLLMProvider
	name string
}

func (m *namedMockLLM) Name() string { return m.name }

// TestRegistry_LoadWorkflows_FailedFileDoesNotServeStoredConfig is the same
// rule for workflow agents. A workflow file that fails to load drops the
// stored configs that file declared in an earlier run (they carry the file in
// their metadata); a workflow agent that fails validation drops its own. Both
// keep the GUIDs, and a stored agent with no file is still served.
func TestRegistry_LoadWorkflows_FailedFileDoesNotServeStoredConfig(t *testing.T) {
	const workflow = "apiVersion: loom/v1\nkind: Workflow\nmetadata:\n  name: review-flow\nspec:\n  type: pipeline\n  stages:\n    - agent_id: drafter\n      prompt_template: draft\n    - agent_id: checker\n      prompt_template: check\n"
	names := []string{"review-flow", "review-flow:drafter", "review-flow:checker"}

	tests := []struct {
		name string
		// broken replaces the workflow file before run 2; empty keeps it.
		broken string
		// run2Provider is the provider name of run 2. "mock" is not a
		// provider ValidateAgentConfig accepts, so every workflow agent
		// fails validation.
		run2Provider    string
		wantErrContains string
	}{
		{
			name:            "the workflow file does not parse",
			broken:          "apiVersion: loom/v1\nkind: Workflow\nmetadata:\n  name: review-flow\nspec:\n  type: [unterminated\n",
			run2Provider:    "anthropic",
			wantErrContains: "failed to parse workflow YAML",
		},
		{
			name:            "the workflow agents fail validation",
			run2Provider:    "mock",
			wantErrContains: "unsupported LLM provider",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			workflowsDir := filepath.Join(dir, "workflows")
			require.NoError(t, os.MkdirAll(workflowsDir, 0o750), "the workflows directory must exist")
			require.NoError(t, os.MkdirAll(filepath.Join(dir, "agents"), 0o750), "the agents directory must exist")
			path := filepath.Join(workflowsDir, "review-flow.yaml")
			require.NoError(t, os.WriteFile(path, []byte(workflow), 0o600), "the workflow file must be written")

			open := func(provider string, logger *zap.Logger) *Registry {
				r, err := NewRegistry(RegistryConfig{
					ConfigDir:   dir,
					DBPath:      filepath.Join(dir, "registry.db"),
					LLMProvider: &namedMockLLM{name: provider},
					Logger:      logger,
				})
				require.NoError(t, err, "the registry must open")
				return r
			}

			r1 := open("anthropic", zap.NewNop())
			require.NoError(t, r1.LoadAgents(t.Context()), "run 1 must load")
			guids := map[string]string{}
			for _, n := range names {
				info, err := r1.GetAgentInfo(n)
				require.NoError(t, err, "run 1 must register workflow agent %s", n)
				guids[n] = info.ID
			}
			// A file-less agent stored beside them must survive.
			r1.RegisterConfig(createTestAgentConfig("file-less"))
			_, err := r1.CreateAgent(t.Context(), "file-less")
			require.NoError(t, err, "run 1 must store the file-less agent")
			require.NoError(t, r1.Close(), "run 1 must close")

			if tc.broken != "" {
				require.NoError(t, os.WriteFile(path, []byte(tc.broken), 0o600), "the broken workflow must be written")
			}
			core, logs := observer.New(zapcore.ErrorLevel)
			r2 := open(tc.run2Provider, zap.New(core))
			t.Cleanup(func() { _ = r2.Close() })
			require.NotNil(t, r2.GetConfig("review-flow"), "precondition: the stored coordinator config is loaded from agents.db")
			require.NoError(t, r2.LoadAgents(t.Context()), "run 2 must load")

			for _, n := range names {
				assert.Nil(t, r2.GetConfig(n), "the stored config of %s must not be served when its workflow file fails", n)
				info, err := r2.GetAgentInfo(n)
				require.NoError(t, err, "%s must keep its registry entry", n)
				assert.Equal(t, guids[n], info.ID, "%s must keep its GUID", n)
			}
			assert.NotNil(t, r2.GetConfig("file-less"), "a stored agent with no file must still be served")

			droppedLines := logs.FilterField(zap.Bool("stored_config_dropped", true)).All()
			require.Len(t, droppedLines, len(names), "one error line for each dropped workflow agent")
			for _, e := range droppedLines {
				fields := e.ContextMap()
				assert.Contains(t, names, fields["agent"], "the log line must name a workflow agent")
				assert.Equal(t, path, fields["file"], "the log line must name the workflow file")
				assert.Contains(t, fields["error"], tc.wantErrContains, "the log line must carry the load error")
			}
		})
	}
}
