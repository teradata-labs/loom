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
	"os"
	"path/filepath"
	"testing"

	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/teradata-labs/loom/pkg/orchestration"
)

// The workflows section has neutral defaults: a state machine's dir is held
// to LOOM_DATA_DIR (an empty dir_roots), and a workflow that looms serve runs
// may run no tool in a tool state (an empty remote_tool_state_tools).
func TestWorkflows_DefaultsAreNeutral(t *testing.T) {
	viper.Reset()
	setDefaults()

	assert.Empty(t, viper.GetStringSlice("workflows.dir_roots"), "workflows.dir_roots must default to empty (LOOM_DATA_DIR only)")
	assert.Empty(t, viper.GetStringSlice("workflows.remote_tool_state_tools"), "workflows.remote_tool_state_tools must default to empty (no tool)")

	var empty WorkflowsConfig
	served := empty.patternPolicy("/etc/loom/looms.yaml", false)
	assert.False(t, served.Operator, "looms serve never marks its workflows as the operator's")
	assert.Empty(t, served.DirRoots, "no dir_roots means LOOM_DATA_DIR only")
	assert.Empty(t, served.RemoteTools, "no tool is listed by default")
	assert.Contains(t, served.DirRootsRemedy, "workflows.dir_roots in /etc/loom/looms.yaml", "the dir refusal names the key and the file")
	assert.Contains(t, served.RemoteToolsRemedy, "workflows.remote_tool_state_tools in /etc/loom/looms.yaml", "the tool refusal names the key and the file")
	assert.False(t, empty.patternPolicy("", true).Operator, "the install's policy marks no workflow as the operator's; looms workflow run decides that per file")
	assert.True(t, runPolicy(empty, "", true).Operator, "looms workflow run trusts a file that workflowFileTrusted trusts")
	assert.False(t, runPolicy(empty, "", false).Operator, "looms workflow run does not trust a file that workflowFileTrusted does not")
	assert.Contains(t, runPolicy(empty, "/etc/loom/looms.yaml", false).RemoteToolsRemedy, "--trust", "the CLI's tool refusal names --trust")
	assert.Contains(t, runPolicy(empty, "/etc/loom/looms.yaml", false).RemoteToolsRemedy,
		"looms serve reads the same key: a tool listed there may also run in the tool states of every workflow a remote caller of looms serve sends",
		"the CLI's tool refusal says that the key also opens the tool to looms serve's remote callers")
	assert.NotContains(t, served.RemoteToolsRemedy, "--trust", "serve's tool refusal does not name a CLI flag")
	assert.False(t, orchestration.PatternPolicy{}.Operator, "the zero policy is not the operator's")
}

// The workflows section decodes from looms.yaml.
func TestWorkflows_LoadFromYAML(t *testing.T) {
	viper.Reset()
	cfgPath := filepath.Join(t.TempDir(), "looms.yaml")
	require.NoError(t, os.WriteFile(cfgPath, []byte(`workflows:
  dir_roots:
    - /srv/loom/runs
  remote_tool_state_tools:
    - publish
    - "repo:*"
`), 0o600), "write the config file")

	cfg, err := LoadConfig(cfgPath)
	require.NoError(t, err, "load the config")
	assert.Equal(t, []string{"/srv/loom/runs"}, cfg.Workflows.DirRoots, "dir_roots decodes")
	assert.Equal(t, []string{"publish", "repo:*"}, cfg.Workflows.RemoteToolStateTools, "remote_tool_state_tools decodes")
	p := cfg.Workflows.patternPolicy(cfgPath, false)
	assert.Equal(t, []string{"/srv/loom/runs"}, p.DirRoots, "the policy has the folders")
	assert.Equal(t, []string{"publish", "repo:*"}, p.RemoteTools, "the policy has the tools")
}
