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
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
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
			for _, n := range names {
				assert.Equal(t, "workflows/review-flow.yaml", sourceFileOfRow(t, r2, n), "%s must keep the record of its workflow file, so the next start matches by file", n)
			}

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

// sourceFileOfRow returns the source_file column of the agents.db row of
// agent name.
func sourceFileOfRow(t *testing.T, r *Registry, name string) string {
	t.Helper()
	var source string
	require.NoError(t,
		r.db.QueryRowContext(t.Context(), `SELECT source_file FROM agents WHERE name = ?`, name).Scan(&source),
		"agent %s must have a row with a source_file column", name)
	return source
}

// asPreviousSchema rewrites the registry database in dir to the schema of the
// version before source_file: the same rows, without the column.
func asPreviousSchema(t *testing.T, dir string) {
	t.Helper()
	db, err := OpenDB(DBConfig{Path: filepath.Join(dir, "registry.db")})
	require.NoError(t, err, "the registry database must open")
	// The table is rebuilt with the CREATE TABLE of that version: the SQLite
	// in the cgo build has no ALTER TABLE DROP COLUMN.
	_, err = db.ExecContext(t.Context(), `
		CREATE TABLE agents_previous (
			id TEXT PRIMARY KEY,
			name TEXT NOT NULL UNIQUE,
			config_json TEXT NOT NULL,
			status TEXT NOT NULL,
			created_at INTEGER NOT NULL,
			updated_at INTEGER NOT NULL,
			active_sessions INTEGER DEFAULT 0,
			total_messages INTEGER DEFAULT 0
		);
		INSERT INTO agents_previous
			SELECT id, name, config_json, status, created_at, updated_at, active_sessions, total_messages FROM agents;
		DROP TABLE agents;
		ALTER TABLE agents_previous RENAME TO agents;
		CREATE INDEX IF NOT EXISTS idx_agents_status ON agents(status);
	`)
	require.NoError(t, err, "the agents table must be rebuilt without the column")
	var count int
	require.NoError(t,
		db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM pragma_table_info('agents') WHERE name = 'source_file'`).Scan(&count),
		"the table columns must be readable")
	require.Zero(t, count, "precondition: the database has the previous schema")
	require.NoError(t, db.Close(), "the registry database must close")
}

// droppedBy returns how the error line that says agent's stored config was
// dropped matched the file (the matched_by field), or "" with no such line.
func droppedBy(logs *observer.ObservedLogs, agent string) string {
	for _, e := range logs.All() {
		fields := e.ContextMap()
		if fields["agent"] == agent && fields["stored_config_dropped"] == true {
			by, _ := fields["matched_by"].(string)
			return by
		}
	}
	return ""
}

// errorLogRegistry opens a registry on dir that keeps its error lines.
func errorLogRegistry(t *testing.T, dir string) (*Registry, *observer.ObservedLogs) {
	t.Helper()
	core, logs := observer.New(zapcore.ErrorLevel)
	r := storedConfigRegistry(t, dir, zap.New(core))
	t.Cleanup(func() { _ = r.Close() })
	return r, logs
}

const (
	unparseableAgent = "agent:\n  name: %s\n  system_prompt: [unterminated\n"
	invalidAgent     = "agent:\n  name: %s\n  memory:\n    type: redis\n"
	goodAgent        = "agent:\n  name: %s\n  system_prompt: first prompt\n  memory:\n    type: memory\n"
)

// TestRegistry_LoadAgents_FailedFileIsMatchedByItsRecordedFile covers R10 of
// the second pre-PR review: a file that does not parse cannot say its agent,
// and its file name is often not the agent name. After one good load on this
// code the row records the file, so the failed file drops its own agent and
// no other.
func TestRegistry_LoadAgents_FailedFileIsMatchedByItsRecordedFile(t *testing.T) {
	t.Run("a file that does not parse, with a file name that is not the agent name", func(t *testing.T) {
		dir := t.TempDir()
		path := writeAgentFile(t, dir, "my-file.yaml", fmt.Sprintf(goodAgent, "stored-agent"))
		r1 := storedConfigRegistry(t, dir, zap.NewNop())
		require.NoError(t, r1.LoadAgents(t.Context()), "run 1 must load")
		assert.Equal(t, "agents/my-file.yaml", sourceFileOfRow(t, r1, "stored-agent"), "a good load must record the file, relative to the config directory")
		require.NoError(t, r1.Close(), "run 1 must close")

		require.NoError(t, os.WriteFile(path, fmt.Appendf(nil, unparseableAgent, "stored-agent"), 0o600), "the broken file must be written")
		r2, logs := errorLogRegistry(t, dir)
		require.NotNil(t, r2.GetConfig("stored-agent"), "precondition: the stored config is loaded from agents.db")
		require.NoError(t, r2.LoadAgents(t.Context()), "run 2 must load")

		assert.Nil(t, r2.GetConfig("stored-agent"), "the stored config must not be served when its recorded file fails")
		assert.Equal(t, matchedByFile, droppedBy(logs, "stored-agent"), "the error line must name the agent and say it was matched by its recorded file")
	})

	t.Run("a file that declares another agent does not hide the file-less agent with its file name", func(t *testing.T) {
		dir := t.TempDir()
		path := writeAgentFile(t, dir, "notes.yaml", fmt.Sprintf(goodAgent, "helper"))
		r1 := storedConfigRegistry(t, dir, zap.NewNop())
		require.NoError(t, r1.LoadAgents(t.Context()), "run 1 must load")
		r1.RegisterConfig(createTestAgentConfig("notes"))
		_, err := r1.CreateAgent(t.Context(), "notes")
		require.NoError(t, err, "run 1 must store the file-less agent")
		assert.Empty(t, sourceFileOfRow(t, r1, "notes"), "an agent with no file records no file")
		require.NoError(t, r1.Close(), "run 1 must close")

		require.NoError(t, os.WriteFile(path, fmt.Appendf(nil, unparseableAgent, "helper"), 0o600), "the broken file must be written")
		r2, logs := errorLogRegistry(t, dir)
		require.NoError(t, r2.LoadAgents(t.Context()), "run 2 must load")

		assert.NotNil(t, r2.GetConfig("notes"), "the file-less agent must still be served")
		assert.Nil(t, r2.GetConfig("helper"), "the agent of the broken file must not be served")
		assert.Equal(t, matchedByFile, droppedBy(logs, "helper"), "the error line must name the agent of the broken file")
		assert.Empty(t, droppedBy(logs, "notes"), "no error line may say the file-less agent was dropped")
	})
}

// TestRegistry_LoadAgents_DatabaseFromThePreviousSchema covers the first start
// on a database that has no source_file column. The column is added. A failed
// file is matched by the name it declares, then by its file name, and the
// file is recorded on the row at that drop, so the next start matches by
// file. A file that does not parse and whose file name is not the agent name
// matches nothing on that first start; the docs state this.
func TestRegistry_LoadAgents_DatabaseFromThePreviousSchema(t *testing.T) {
	tests := []struct {
		name string
		file string
		// broken replaces the file before the first start on this schema.
		broken string
		// wantBy is how the first start must match; empty means that the
		// stored config must stay.
		wantBy string
	}{
		{
			name:   "the name the file declares",
			file:   "any-file.yaml",
			broken: invalidAgent,
			wantBy: matchedByDeclaredName,
		},
		{
			name:   "the file name, for a file that does not parse",
			file:   "legacy-agent.yaml",
			broken: unparseableAgent,
			wantBy: matchedByFileName,
		},
		{
			name:   "a file that does not parse and has another file name matches nothing",
			file:   "any-file.yaml",
			broken: unparseableAgent,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := writeAgentFile(t, dir, tc.file, fmt.Sprintf(goodAgent, "legacy-agent"))
			r1 := storedConfigRegistry(t, dir, zap.NewNop())
			require.NoError(t, r1.LoadAgents(t.Context()), "run 1 must load")
			require.NoError(t, r1.Close(), "run 1 must close")
			asPreviousSchema(t, dir)

			require.NoError(t, os.WriteFile(path, fmt.Appendf(nil, tc.broken, "legacy-agent"), 0o600), "the broken file must be written")
			r2, logs := errorLogRegistry(t, dir)
			require.Empty(t, sourceFileOfRow(t, r2, "legacy-agent"), "precondition: the column is added and the row records no file")
			require.NoError(t, r2.LoadAgents(t.Context()), "run 2 must load")

			if tc.wantBy == "" {
				assert.NotNil(t, r2.GetConfig("legacy-agent"), "nothing ties the file to the agent, so its stored config stays")
				assert.Empty(t, sourceFileOfRow(t, r2, "legacy-agent"), "no file is recorded without a match")
				assert.Equal(t, 1, logs.FilterField(zap.Bool("stored_config_dropped", false)).Len(), "one error line must say that nothing was dropped")
				return
			}
			assert.Nil(t, r2.GetConfig("legacy-agent"), "the stored config must not be served")
			assert.Equal(t, tc.wantBy, droppedBy(logs, "legacy-agent"), "the error line must say how the file was matched")
			assert.Equal(t, "agents/"+tc.file, sourceFileOfRow(t, r2, "legacy-agent"), "the file must be recorded on the row at the drop")
			require.NoError(t, r2.Close(), "run 2 must close")

			// Run 3: the file does not parse; the record of run 2 matches it.
			require.NoError(t, os.WriteFile(path, fmt.Appendf(nil, unparseableAgent, "legacy-agent"), 0o600), "the broken file must be written")
			r3, logs3 := errorLogRegistry(t, dir)
			require.NoError(t, r3.LoadAgents(t.Context()), "run 3 must load")
			assert.Nil(t, r3.GetConfig("legacy-agent"), "the stored config must not be served on the next start")
			assert.Equal(t, matchedByFile, droppedBy(logs3, "legacy-agent"), "the next start must match by the recorded file")
		})
	}
}

// workflowRegistry opens a registry on dir whose provider has the given name
// (a workflow agent takes its llm block from the registry's provider).
func workflowRegistry(t *testing.T, dir, provider string, logger *zap.Logger) *Registry {
	t.Helper()
	r, err := NewRegistry(RegistryConfig{
		ConfigDir:   dir,
		DBPath:      filepath.Join(dir, "registry.db"),
		LLMProvider: &namedMockLLM{name: provider},
		Logger:      logger,
	})
	require.NoError(t, err, "the registry must open")
	return r
}

const (
	reviewWorkflow            = "apiVersion: loom/v1\nkind: Workflow\nmetadata:\n  name: review-flow\nspec:\n  type: pipeline\n  stages:\n    - agent_id: drafter\n      prompt_template: draft\n    - agent_id: checker\n      prompt_template: check\n"
	unparseableReviewWorkflow = "apiVersion: loom/v1\nkind: Workflow\nmetadata:\n  name: review-flow\nspec:\n  type: [unterminated\n"
)

// TestRegistry_FailedFileInAMovedConfigDirectory covers the record's form (and
// Q6 of the second pre-PR review): the file is recorded relative to the
// config directory, so a data directory that moved between two starts still
// matches. A database from the previous schema has only the absolute
// workflow_file of the old directory, which matches in the same directory
// and not in a moved one.
func TestRegistry_FailedFileInAMovedConfigDirectory(t *testing.T) {
	reviewAgents := []string{"review-flow", "review-flow:checker", "review-flow:drafter"}

	tests := []struct {
		name           string
		previousSchema bool
		move           bool
		// wantAgentBy and wantWorkflowBy are how the agent file and the
		// workflow file must match; empty means the stored configs stay.
		wantAgentBy, wantWorkflowBy string
	}{
		{name: "moved directory", move: true, wantAgentBy: matchedByFile, wantWorkflowBy: matchedByFile},
		{name: "previous schema, same directory", previousSchema: true, wantAgentBy: matchedByFileName, wantWorkflowBy: matchedByWorkflowFile},
		{name: "previous schema, moved directory", previousSchema: true, move: true, wantAgentBy: matchedByFileName},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			dir := filepath.Join(root, "data-a")
			writeAgentFile(t, dir, "moved-agent.yaml", fmt.Sprintf(goodAgent, "moved-agent"))
			require.NoError(t, os.MkdirAll(filepath.Join(dir, "workflows"), 0o750), "the workflows directory must exist")
			require.NoError(t, os.WriteFile(filepath.Join(dir, "workflows", "review-flow.yaml"), []byte(reviewWorkflow), 0o600), "the workflow file must be written")

			r1 := workflowRegistry(t, dir, "anthropic", zap.NewNop())
			require.NoError(t, r1.LoadAgents(t.Context()), "run 1 must load")
			for _, n := range reviewAgents {
				assert.Equal(t, "workflows/review-flow.yaml", sourceFileOfRow(t, r1, n), "a good load must record the workflow file on %s", n)
			}
			require.NoError(t, r1.Close(), "run 1 must close")
			if tc.previousSchema {
				asPreviousSchema(t, dir)
			}
			if tc.move {
				moved := filepath.Join(root, "data-b")
				require.NoError(t, os.Rename(dir, moved), "the data directory must move")
				dir = moved
			}

			require.NoError(t, os.WriteFile(filepath.Join(dir, "agents", "moved-agent.yaml"), fmt.Appendf(nil, unparseableAgent, "moved-agent"), 0o600), "the broken agent file must be written")
			require.NoError(t, os.WriteFile(filepath.Join(dir, "workflows", "review-flow.yaml"), []byte(unparseableReviewWorkflow), 0o600), "the broken workflow file must be written")
			core, logs := observer.New(zapcore.ErrorLevel)
			r2 := workflowRegistry(t, dir, "anthropic", zap.New(core))
			t.Cleanup(func() { _ = r2.Close() })
			require.NoError(t, r2.LoadAgents(t.Context()), "run 2 must load")

			assert.Nil(t, r2.GetConfig("moved-agent"), "the agent of the broken file must not be served")
			assert.Equal(t, tc.wantAgentBy, droppedBy(logs, "moved-agent"), "the agent file must be matched as expected")
			for _, n := range reviewAgents {
				assert.Equal(t, tc.wantWorkflowBy, droppedBy(logs, n), "the workflow file must be matched to %s as expected", n)
				if tc.wantWorkflowBy == "" {
					assert.NotNil(t, r2.GetConfig(n), "%s has only the path of the old directory, so its stored config stays", n)
					continue
				}
				assert.Nil(t, r2.GetConfig(n), "the stored config of %s must not be served", n)
				assert.Equal(t, "workflows/review-flow.yaml", sourceFileOfRow(t, r2, n), "the workflow file must be recorded on %s", n)
			}
		})
	}
}

// TestRegistry_LoadAgents_ARecordedFileLimitsTheNameMatch pins what a record
// protects and when it is released: an agent whose recorded file exists is
// not dropped by a name or by a file name; a record whose file is gone gives
// way to the file that names the agent; and a file that now declares another
// agent releases the agent it declared before.
func TestRegistry_LoadAgents_ARecordedFileLimitsTheNameMatch(t *testing.T) {
	t.Run("another file that names the agent does not drop it", func(t *testing.T) {
		dir := t.TempDir()
		writeAgentFile(t, dir, "b-good.yaml", fmt.Sprintf(goodAgent, "shared-name"))
		r1 := storedConfigRegistry(t, dir, zap.NewNop())
		require.NoError(t, r1.LoadAgents(t.Context()), "run 1 must load")
		require.NoError(t, r1.Close(), "run 1 must close")

		// a-bad.yaml is read before b-good.yaml.
		writeAgentFile(t, dir, "a-bad.yaml", fmt.Sprintf(invalidAgent, "shared-name"))
		r2, logs := errorLogRegistry(t, dir)
		require.NoError(t, r2.LoadAgents(t.Context()), "run 2 must load")

		assert.NotNil(t, r2.GetConfig("shared-name"), "the agent must be served from its own file")
		assert.Empty(t, droppedBy(logs, "shared-name"), "a name alone must not drop an agent whose recorded file exists")
		assert.Equal(t, "agents/b-good.yaml", sourceFileOfRow(t, r2, "shared-name"), "the record must stay on the agent's own file")
	})

	t.Run("a file name does not drop it", func(t *testing.T) {
		dir := t.TempDir()
		writeAgentFile(t, dir, "z-file.yaml", fmt.Sprintf(goodAgent, "a-agent"))
		r1 := storedConfigRegistry(t, dir, zap.NewNop())
		require.NoError(t, r1.LoadAgents(t.Context()), "run 1 must load")
		require.NoError(t, r1.Close(), "run 1 must close")

		// a-agent.yaml is read before z-file.yaml and cannot say its agent.
		writeAgentFile(t, dir, "a-agent.yaml", fmt.Sprintf(unparseableAgent, "someone-else"))
		r2, logs := errorLogRegistry(t, dir)
		require.NoError(t, r2.LoadAgents(t.Context()), "run 2 must load")

		assert.NotNil(t, r2.GetConfig("a-agent"), "the agent must be served from its own file")
		assert.Empty(t, droppedBy(logs, "a-agent"), "a file name must not drop an agent that records a file")
	})

	t.Run("a record whose file is gone gives way to the file that names the agent", func(t *testing.T) {
		dir := t.TempDir()
		oldPath := writeAgentFile(t, dir, "old.yaml", fmt.Sprintf(goodAgent, "renamed-file"))
		r1 := storedConfigRegistry(t, dir, zap.NewNop())
		require.NoError(t, r1.LoadAgents(t.Context()), "run 1 must load")
		require.NoError(t, r1.Close(), "run 1 must close")

		require.NoError(t, os.Remove(oldPath), "the old file must be removed")
		writeAgentFile(t, dir, "new.yaml", fmt.Sprintf(invalidAgent, "renamed-file"))
		r2, logs := errorLogRegistry(t, dir)
		require.NoError(t, r2.LoadAgents(t.Context()), "run 2 must load")

		assert.Nil(t, r2.GetConfig("renamed-file"), "the stored config must not be served")
		assert.Equal(t, matchedByDeclaredName, droppedBy(logs, "renamed-file"), "the file must be matched by the name it declares")
		assert.Equal(t, "agents/new.yaml", sourceFileOfRow(t, r2, "renamed-file"), "the new file must be recorded on the row")
	})

	t.Run("a record released in this start does not protect the agent from the file that names it", func(t *testing.T) {
		dir := t.TempDir()
		path := writeAgentFile(t, dir, "a-x.yaml", fmt.Sprintf(goodAgent, "before"))
		r1 := storedConfigRegistry(t, dir, zap.NewNop())
		require.NoError(t, r1.LoadAgents(t.Context()), "run 1 must load")
		require.NoError(t, r1.Close(), "run 1 must close")

		// a-x.yaml is read first and now declares another agent; b-y.yaml
		// then names the first agent and fails.
		require.NoError(t, os.WriteFile(path, fmt.Appendf(nil, goodAgent, "after"), 0o600), "the file must be rewritten")
		writeAgentFile(t, dir, "b-y.yaml", fmt.Sprintf(invalidAgent, "before"))
		r2, logs := errorLogRegistry(t, dir)
		require.NoError(t, r2.LoadAgents(t.Context()), "run 2 must load")

		assert.Nil(t, r2.GetConfig("before"), "the stored config must not be served: the file that names the agent fails")
		assert.Equal(t, matchedByDeclaredName, droppedBy(logs, "before"), "the file must be matched by the name it declares")
		assert.Equal(t, "agents/b-y.yaml", sourceFileOfRow(t, r2, "before"), "the file that names the agent must be recorded on the row")
	})

	t.Run("a file that now declares another agent releases the one it declared before", func(t *testing.T) {
		dir := t.TempDir()
		path := writeAgentFile(t, dir, "x.yaml", fmt.Sprintf(goodAgent, "before"))
		r1 := storedConfigRegistry(t, dir, zap.NewNop())
		require.NoError(t, r1.LoadAgents(t.Context()), "run 1 must load")
		require.NoError(t, r1.Close(), "run 1 must close")

		require.NoError(t, os.WriteFile(path, fmt.Appendf(nil, goodAgent, "after"), 0o600), "the file must be rewritten")
		r2 := storedConfigRegistry(t, dir, zap.NewNop())
		require.NoError(t, r2.LoadAgents(t.Context()), "run 2 must load")
		assert.Empty(t, sourceFileOfRow(t, r2, "before"), "the file no longer declares the first agent, so its record is cleared")
		assert.Equal(t, "agents/x.yaml", sourceFileOfRow(t, r2, "after"), "the file is recorded on the agent it declares now")
		require.NoError(t, r2.Close(), "run 2 must close")

		require.NoError(t, os.WriteFile(path, fmt.Appendf(nil, unparseableAgent, "after"), 0o600), "the broken file must be written")
		r3, logs := errorLogRegistry(t, dir)
		require.NoError(t, r3.LoadAgents(t.Context()), "run 3 must load")
		assert.Nil(t, r3.GetConfig("after"), "the agent the file declares now must not be served")
		assert.NotNil(t, r3.GetConfig("before"), "the agent the file declared before has no file and is still served")
		assert.Empty(t, droppedBy(logs, "before"), "no error line may say the released agent was dropped")
	})
}

// TestRegistry_RecordsTheSourceFileWhenAFileIsBoundAtRuntime covers the paths
// other than LoadAgents that register a config from a file. Each one must
// record the file on the row, or the next start cannot match a broken file to
// the config that this run stored.
func TestRegistry_RecordsTheSourceFileWhenAFileIsBoundAtRuntime(t *testing.T) {
	accept := func(string, string, *loomv1.AgentConfig) error { return nil }

	tests := []struct {
		name string
		// storedFirst stores the agent with no file before the file exists.
		storedFirst bool
		callback    ReloadCallback
		bind        func(t *testing.T, r *Registry, path string)
	}{
		{
			name:        "file reload of a stored agent, rebuilt by the registry",
			storedFirst: true,
			bind:        func(t *testing.T, r *Registry, path string) { r.reloadAgentFile(t.Context(), path, "bound") },
		},
		{
			name:        "file reload of a stored agent, through the host callback",
			storedFirst: true,
			callback:    accept,
			bind:        func(t *testing.T, r *Registry, path string) { r.reloadAgentFile(t.Context(), path, "bound") },
		},
		{
			name:     "file reload of a new agent, through the host callback",
			callback: accept,
			bind:     func(t *testing.T, r *Registry, path string) { r.reloadAgentFile(t.Context(), path, "bound") },
		},
		{
			name: "file reload of a new agent, then CreateAgent",
			bind: func(t *testing.T, r *Registry, path string) {
				r.reloadAgentFile(t.Context(), path, "bound")
				_, err := r.CreateAgent(t.Context(), "bound")
				require.NoError(t, err, "the agent must build from the reloaded file")
			},
		},
		{
			name:        "ForceReload, rebuilt by the registry",
			storedFirst: true,
			bind: func(t *testing.T, r *Registry, _ string) {
				require.NoError(t, r.ForceReload(t.Context(), "bound"), "the force reload must succeed")
			},
		},
		{
			name:        "ForceReload, through the host callback",
			storedFirst: true,
			callback:    accept,
			bind: func(t *testing.T, r *Registry, _ string) {
				require.NoError(t, r.ForceReload(t.Context(), "bound"), "the force reload must succeed")
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			r := storedConfigRegistry(t, dir, zap.NewNop())
			t.Cleanup(func() { _ = r.Close() })
			if tc.callback != nil {
				r.SetReloadCallback(tc.callback)
			}
			if tc.storedFirst {
				r.RegisterConfig(createTestAgentConfig("bound"))
				_, err := r.CreateAgent(t.Context(), "bound")
				require.NoError(t, err, "the agent must be stored with no file")
				require.Empty(t, sourceFileOfRow(t, r, "bound"), "precondition: the row records no file")
			}

			path := writeAgentFile(t, dir, "bound.yaml", fmt.Sprintf(goodAgent, "bound"))
			tc.bind(t, r, path)

			assert.Equal(t, "agents/bound.yaml", sourceFileOfRow(t, r, "bound"), "the bound file must be recorded on the row")
		})
	}
}

// TestRegistry_sourceFileKey pins the recorded form of a source file.
func TestRegistry_sourceFileKey(t *testing.T) {
	root := t.TempDir()
	outside := filepath.Join(root, "elsewhere", "x.yaml")

	tests := []struct {
		name      string
		configDir string
		file      string
		want      string
	}{
		{"a file in the config directory", filepath.Join(root, "data"), filepath.Join(root, "data", "agents", "x.yaml"), "agents/x.yaml"},
		{"a file in a subdirectory", filepath.Join(root, "data"), filepath.Join(root, "data", "agents", "team", "x.yaml"), "agents/team/x.yaml"},
		{"a path that is not clean", filepath.Join(root, "data"), filepath.Join(root, "data", "workflows", "..", "agents", "x.yaml"), "agents/x.yaml"},
		{"a file outside the config directory keeps its absolute path", filepath.Join(root, "data"), outside, outside},
		{"a sibling directory with the same prefix is outside", filepath.Join(root, "data"), filepath.Join(root, "data-b", "agents", "x.yaml"), filepath.Join(root, "data-b", "agents", "x.yaml")},
		{"a relative config directory and an absolute file", "data", "", "agents/x.yaml"},
		{"an absolute config directory and a relative file", "", filepath.Join("data", "agents", "x.yaml"), "agents/x.yaml"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Chdir(root)
			cwd, err := os.Getwd()
			require.NoError(t, err, "the working directory must be readable")
			configDir, file := tc.configDir, tc.file
			if configDir == "" {
				configDir = filepath.Join(cwd, "data")
			}
			if file == "" {
				file = filepath.Join(cwd, "data", "agents", "x.yaml")
			}
			r := &Registry{configDir: configDir}
			assert.Equal(t, tc.want, r.sourceFileKey(file), "the recorded form of the file")
		})
	}
}

// TestRegistry_LoadAgents_DropsAStoredConfigOnlyAtStartUp covers R11 of the
// second pre-PR review. LoadAgents runs again at runtime (the .reload trigger
// of WatchConfigs). By then looms serve has built its agents from the
// registered configs with agent.NewAgent, which the registry does not see, so
// a file that fails at runtime must not remove the config of a served agent.
// The drop applies to the first LoadAgents only; a restart applies it again.
func TestRegistry_LoadAgents_DropsAStoredConfigOnlyAtStartUp(t *testing.T) {
	reviewAgents := []string{"review-flow", "review-flow:checker", "review-flow:drafter"}

	tests := []struct {
		name string
		// store prepares run 1.
		store func(t *testing.T, dir string, r *Registry)
		// breakFile makes a file fail after the start-up load of run 2.
		breakFile func(t *testing.T, dir string)
		// served are the agents whose config must stay.
		served []string
	}{
		{
			name: "an agent with no file, then a failing file that names it",
			store: func(t *testing.T, _ string, r *Registry) {
				r.RegisterConfig(createTestAgentConfig("file-less"))
				_, err := r.CreateAgent(t.Context(), "file-less")
				require.NoError(t, err, "run 1 must store the file-less agent")
			},
			breakFile: func(t *testing.T, dir string) {
				writeAgentFile(t, dir, "file-less.yaml", fmt.Sprintf(invalidAgent, "file-less"))
			},
			served: []string{"file-less"},
		},
		{
			name: "an agent whose file no longer exists, then a failing file that names it",
			store: func(t *testing.T, dir string, r *Registry) {
				path := writeAgentFile(t, dir, "first.yaml", fmt.Sprintf(goodAgent, "moved"))
				require.NoError(t, r.LoadAgents(t.Context()), "run 1 must load")
				require.NoError(t, os.Remove(path), "the file must be removed before run 2")
			},
			breakFile: func(t *testing.T, dir string) {
				writeAgentFile(t, dir, "second.yaml", fmt.Sprintf(invalidAgent, "moved"))
			},
			served: []string{"moved"},
		},
		{
			name: "an agent with no file, then a file with its name that does not parse",
			store: func(t *testing.T, _ string, r *Registry) {
				r.RegisterConfig(createTestAgentConfig("file-less"))
				_, err := r.CreateAgent(t.Context(), "file-less")
				require.NoError(t, err, "run 1 must store the file-less agent")
			},
			breakFile: func(t *testing.T, dir string) {
				writeAgentFile(t, dir, "file-less.yaml", fmt.Sprintf(unparseableAgent, "file-less"))
			},
			served: []string{"file-less"},
		},
		{
			name: "workflow agents whose file no longer exists, then the file again and broken",
			store: func(t *testing.T, dir string, r *Registry) {
				path := filepath.Join(dir, "workflows", "review-flow.yaml")
				require.NoError(t, os.WriteFile(path, []byte(reviewWorkflow), 0o600), "the workflow file must be written")
				require.NoError(t, r.LoadAgents(t.Context()), "run 1 must load")
				require.NoError(t, os.Remove(path), "the workflow file must be removed before run 2")
			},
			breakFile: func(t *testing.T, dir string) {
				path := filepath.Join(dir, "workflows", "review-flow.yaml")
				require.NoError(t, os.WriteFile(path, []byte(unparseableReviewWorkflow), 0o600), "the broken workflow file must be written")
			},
			served: reviewAgents,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			r1 := workflowRegistry(t, dir, "anthropic", zap.NewNop())
			tc.store(t, dir, r1)
			require.NoError(t, r1.Close(), "run 1 must close")

			core, logs := observer.New(zapcore.ErrorLevel)
			r2 := workflowRegistry(t, dir, "anthropic", zap.New(core))
			require.NoError(t, r2.LoadAgents(t.Context()), "the start-up load must succeed")
			for _, n := range tc.served {
				require.NotNil(t, r2.GetConfig(n), "precondition: %s is served from its stored config after the start-up load", n)
			}

			tc.breakFile(t, dir)
			require.NoError(t, r2.LoadAgents(t.Context()), "the runtime load (the .reload trigger) must succeed")

			for _, n := range tc.served {
				assert.NotNil(t, r2.GetConfig(n), "the config of %s, which the server may be running, must stay after a runtime load", n)
			}
			assert.Zero(t, logs.FilterField(zap.Bool("stored_config_dropped", true)).Len(), "no error line may say a stored config was dropped at runtime")
			assert.Equal(t, 1, logs.FilterField(zap.Bool("stored_config_dropped", false)).Len(), "one error line must report the failed file")
			require.NoError(t, r2.Close(), "run 2 must close")

			// A restart is a start-up again: the failed file drops the config.
			core3, logs3 := observer.New(zapcore.ErrorLevel)
			r3 := workflowRegistry(t, dir, "anthropic", zap.New(core3))
			t.Cleanup(func() { _ = r3.Close() })
			require.NoError(t, r3.LoadAgents(t.Context()), "run 3 must load")
			for _, n := range tc.served {
				assert.Nil(t, r3.GetConfig(n), "the next start must not serve the stored config of %s", n)
			}
			assert.Equal(t, len(tc.served), logs3.FilterField(zap.Bool("stored_config_dropped", true)).Len(), "the next start must report each dropped config")
		})
	}
}

// TestRegistry_LoadAgents_FailedFileMatchDoesNotDependOnFileOrder pins that a
// failed file is matched after every file was tried. Agent x was loaded from
// b.yaml; it then moves into a file that fails, and b.yaml declares agent y.
// The record of x still names b.yaml until b.yaml loads again, so a match
// made where the file fails kept x's stored config when the failed file
// sorted before b.yaml, and dropped it when it sorted after.
func TestRegistry_LoadAgents_FailedFileMatchDoesNotDependOnFileOrder(t *testing.T) {
	for _, failed := range []string{"a.yaml", "c.yaml"} {
		t.Run("failed file "+failed, func(t *testing.T) {
			dir := t.TempDir()
			bPath := writeAgentFile(t, dir, "b.yaml", "agent:\n  name: x\n  system_prompt: old prompt\n  memory:\n    type: memory\n")
			r1 := storedConfigRegistry(t, dir, zap.NewNop())
			require.NoError(t, r1.LoadAgents(t.Context()))
			require.Contains(t, configNames(r1), "x", "the first run serves x from b.yaml")
			require.NoError(t, r1.Close())

			require.NoError(t, os.WriteFile(bPath, []byte("agent:\n  name: y\n  system_prompt: y\n  memory:\n    type: memory\n"), 0o600))
			writeAgentFile(t, dir, failed, "agent:\n  name: x\n  memory:\n    type: redis\n")

			r2, logs := errorLogRegistry(t, dir)
			require.NoError(t, r2.LoadAgents(t.Context()))
			assert.NotContains(t, configNames(r2), "x", "x's file fails, so its stored config must not serve")
			assert.Contains(t, configNames(r2), "y", "b.yaml now serves y")
			assert.Equal(t, matchedByDeclaredName, droppedBy(logs, "x"), "x is matched by the name its failed file declares")
		})
	}
}

// TestRegistry_LoadAgents_AFailedFileDoesNotClaimADropWhenAnotherFileServesTheAgent
// pins the error line of a failed file whose agent another file of the same
// start loads: nothing stored is dropped, whichever file comes first, and
// the line says so.
func TestRegistry_LoadAgents_AFailedFileDoesNotClaimADropWhenAnotherFileServesTheAgent(t *testing.T) {
	for _, good := range []string{"0.yaml", "z.yaml"} {
		t.Run("good file "+good, func(t *testing.T) {
			dir := t.TempDir()
			mPath := writeAgentFile(t, dir, "m.yaml", "agent:\n  name: x\n  system_prompt: old prompt\n  memory:\n    type: memory\n")
			r1 := storedConfigRegistry(t, dir, zap.NewNop())
			require.NoError(t, r1.LoadAgents(t.Context()))
			require.NoError(t, r1.Close())

			require.NoError(t, os.WriteFile(mPath, []byte("agent:\n  name: x\n  memory:\n    type: redis\n"), 0o600))
			writeAgentFile(t, dir, good, "agent:\n  name: x\n  system_prompt: new prompt\n  memory:\n    type: memory\n")

			r2, logs := errorLogRegistry(t, dir)
			require.NoError(t, r2.LoadAgents(t.Context()))
			require.Contains(t, configNames(r2), "x", "the good file serves x")
			assert.Equal(t, "new prompt", r2.GetConfig("x").GetSystemPrompt(), "x runs on the good file's config")

			var lines int
			for _, e := range logs.All() {
				fields := e.ContextMap()
				if fields["agent"] != "x" {
					continue
				}
				lines++
				assert.Equal(t, false, fields["stored_config_dropped"], "no stored config was dropped: %s", e.Message)
				assert.NotContains(t, e.Message, "is not used", "the line must not claim a drop")
			}
			assert.Equal(t, 1, lines, "one error line names x")
		})
	}
}

// TestRegistry_LoadAgents_AFailedAgentFileIsMatchedAfterTheWorkflowsLoad pins
// that a failed agent file is judged after the workflow files were tried
// too. The coordinator review-flow was loaded from a workflow file; the
// workflow is then renamed to review-flow2 and a broken agent file declares
// review-flow. The record of review-flow names the workflow file until that
// file loads again, so judged before LoadWorkflows it kept its stored config.
func TestRegistry_LoadAgents_AFailedAgentFileIsMatchedAfterTheWorkflowsLoad(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "workflows"), 0o750))
	wPath := filepath.Join(dir, "workflows", "w.yaml")
	require.NoError(t, os.WriteFile(wPath, []byte(reviewWorkflow), 0o600))
	writeAgentFile(t, dir, "other.yaml", "agent:\n  name: other\n  system_prompt: o\n  memory:\n    type: memory\n")
	r1 := workflowRegistry(t, dir, "anthropic", zap.NewNop())
	require.NoError(t, r1.LoadAgents(t.Context()))
	require.Contains(t, configNames(r1), "review-flow", "the first run serves the coordinator from the workflow file")
	require.NoError(t, r1.Close())

	renamed := strings.Replace(reviewWorkflow, "name: review-flow", "name: review-flow2", 1)
	require.NoError(t, os.WriteFile(wPath, []byte(renamed), 0o600))
	writeAgentFile(t, dir, "rf.yaml", "agent:\n  name: review-flow\n  memory:\n    type: redis\n")

	core, logs := observer.New(zapcore.ErrorLevel)
	r2 := workflowRegistry(t, dir, "anthropic", zap.New(core))
	defer func() { _ = r2.Close() }()
	require.NoError(t, r2.LoadAgents(t.Context()))
	assert.Contains(t, configNames(r2), "review-flow2", "the workflow file serves the renamed coordinator")
	assert.NotContains(t, configNames(r2), "review-flow", "the agent file that declares review-flow fails, so its stored config must not serve")
	assert.Equal(t, matchedByDeclaredName, droppedBy(logs, "review-flow"), "review-flow is matched by the name the failed file declares")
}

// TestRegistry_LoadWorkflows_AFailedWorkflowFileIsMatchedAfterEveryFile pins
// the order rule for workflow files: a.yaml held the workflow and no longer
// parses, and b.yaml, which sorts after it, declares the same agents. b.yaml
// serves them, so nothing stored is dropped and no error line claims a drop.
// Judged where a.yaml fails, its agents were dropped first.
func TestRegistry_LoadWorkflows_AFailedWorkflowFileIsMatchedAfterEveryFile(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "workflows"), 0o750))
	aPath := filepath.Join(dir, "workflows", "a.yaml")
	require.NoError(t, os.WriteFile(aPath, []byte(reviewWorkflow), 0o600))
	r1 := workflowRegistry(t, dir, "anthropic", zap.NewNop())
	require.NoError(t, r1.LoadAgents(t.Context()))
	require.NoError(t, r1.Close())

	require.NoError(t, os.WriteFile(aPath, []byte(unparseableReviewWorkflow), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "workflows", "b.yaml"), []byte(reviewWorkflow), 0o600))

	core, logs := observer.New(zapcore.ErrorLevel)
	r2 := workflowRegistry(t, dir, "anthropic", zap.New(core))
	defer func() { _ = r2.Close() }()
	require.NoError(t, r2.LoadAgents(t.Context()))
	assert.Contains(t, configNames(r2), "review-flow", "b.yaml serves the workflow's agents")
	require.NotEmpty(t, logs.All(), "the failed a.yaml is reported")
	for _, e := range logs.All() {
		assert.Equal(t, false, e.ContextMap()["stored_config_dropped"], "b.yaml serves the agents: %s %v", e.Message, e.ContextMap()["agent"])
	}
}
