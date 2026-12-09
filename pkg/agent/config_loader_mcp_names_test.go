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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestLoadConfig_MCPReferencesInToolList covers agents written the way weaver
// writes them: one flat tools list mixing builtins and "server:tool" MCP
// references. The MCP names used to land in Builtin, so the agent got no MCP
// tools at build time and had to find them with tool_search first
// (2026-12-08 dress rehearsal, td-analyst).
func TestLoadConfig_MCPReferencesInToolList(t *testing.T) {
	tests := []struct {
		name        string
		tools       string
		wantBuiltin []string
		wantMCP     map[string][]string
	}{
		{
			name: "flat list",
			tools: `  tools:
    - teradata:execute_query
    - shell_execute
    - teradata:list_tables
    - github:*
`,
			wantBuiltin: []string{"shell_execute"},
			wantMCP:     map[string][]string{"teradata": {"execute_query", "list_tables"}, "github": {"*"}},
		},
		{
			name: "builtin key of the map form",
			tools: `  tools:
    builtin:
      - teradata:describe_table
      - tool_search
    mcp:
      - server: teradata
        tools: [execute_query]
`,
			wantBuiltin: []string{"tool_search"},
			wantMCP:     map[string][]string{"teradata": {"execute_query", "describe_table"}},
		},
		{
			name: "names that are not server:tool stay builtin",
			tools: `  tools:
    - ":nothing"
    - "nothing:"
    - plain
`,
			wantBuiltin: []string{":nothing", "nothing:", "plain"},
			wantMCP:     map[string][]string{},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, err := LoadConfigFromString(`apiVersion: loom/v1
kind: Agent
metadata:
  name: td-analyst
spec:
  system_prompt: "Answer questions about the data."
` + tt.tools)
			require.NoError(t, err)
			require.NotNil(t, cfg.Tools)
			assert.Equal(t, tt.wantBuiltin, cfg.Tools.Builtin)
			got := map[string][]string{}
			for _, m := range cfg.Tools.Mcp {
				got[m.Server] = m.Tools
			}
			assert.Equal(t, tt.wantMCP, got)
		})
	}
}
