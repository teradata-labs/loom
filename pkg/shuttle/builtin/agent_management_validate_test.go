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

package builtin

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/teradata-labs/loom/pkg/config"
	"github.com/teradata-labs/loom/pkg/session"
)

const validAgentYAML = `apiVersion: loom/v1
kind: Agent
metadata:
  name: td-analyst
spec:
  system_prompt: "Answer questions about the data."
  tools: []
`

// TestAgentManagementTool_ValidateByName covers validate called the way a
// model calls it after saving a config: by name and type, with no content.
// In the 2026-12-08 dress rehearsal weaver sent
// {"action":"validate","name":"td-analyst","type":"agent"} and got
// "content parameter is required", because content was not in the schema.
func TestAgentManagementTool_ValidateByName(t *testing.T) {
	t.Setenv("LOOM_DATA_DIR", t.TempDir())
	agentsDir := config.GetLoomSubDir("agents")
	require.NoError(t, os.MkdirAll(agentsDir, 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(agentsDir, "td-analyst.yaml"), []byte(validAgentYAML), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(agentsDir, "broken.yaml"), []byte("invalid: [yaml"), 0o600))

	tool := NewAgentManagementTool()
	ctx := session.WithAgentID(context.Background(), "weaver")

	tests := []struct {
		name        string
		params      map[string]interface{}
		wantSuccess bool
		wantValid   bool
		wantCode    string // error code when the call itself is refused
		wantPath    bool   // the result names the file it checked
	}{
		{
			name:        "saved agent by name",
			params:      map[string]interface{}{"name": "td-analyst"},
			wantSuccess: true, wantValid: true, wantPath: true,
		},
		{
			name:        "saved agent by name with .yaml",
			params:      map[string]interface{}{"name": "td-analyst.yaml"},
			wantSuccess: true, wantValid: true, wantPath: true,
		},
		{
			name:      "saved file that does not parse",
			params:    map[string]interface{}{"name": "broken"},
			wantValid: false, wantPath: true,
		},
		{
			name:        "content wins over name",
			params:      map[string]interface{}{"name": "broken", "content": validAgentYAML},
			wantSuccess: true, wantValid: true,
		},
		{
			name:     "no such agent",
			params:   map[string]interface{}{"name": "missing"},
			wantCode: "FILE_NOT_FOUND",
		},
		{
			name:     "name that escapes the folder",
			params:   map[string]interface{}{"name": "../secrets"},
			wantCode: "INVALID_PARAMS",
		},
		{
			name:     "neither content nor name",
			params:   map[string]interface{}{},
			wantCode: "INVALID_PARAMS",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			params := map[string]interface{}{"action": "validate", "type": "agent"}
			for k, v := range tt.params {
				params[k] = v
			}

			result, err := tool.Execute(ctx, params)
			require.NoError(t, err)

			if tt.wantCode != "" {
				require.NotNil(t, result.Error, "validate should be refused")
				assert.False(t, result.Success)
				assert.Equal(t, tt.wantCode, result.Error.Code, result.Error.Message)
				return
			}

			require.Nil(t, result.Error, "validate should run")
			assert.Equal(t, tt.wantSuccess, result.Success)
			data, ok := result.Data.(map[string]interface{})
			require.True(t, ok)
			assert.Equal(t, tt.wantValid, data["valid"])
			if tt.wantPath {
				assert.Equal(t, tt.params["name"], data["name"])
				assert.NotEmpty(t, data["path"])
			} else {
				assert.NotContains(t, data, "path")
			}
		})
	}
}

// TestAgentManagementTool_SchemaAdvertisesValidateContent checks that the
// schema names the content parameter validate reads. Without it a model
// cannot learn how to send YAML to validate.
func TestAgentManagementTool_SchemaAdvertisesValidateContent(t *testing.T) {
	schema := NewAgentManagementTool().InputSchema()
	require.NotNil(t, schema)
	prop, ok := schema.Properties["content"]
	require.True(t, ok, "schema should list content")
	assert.Equal(t, "string", prop.Type)
	assert.Contains(t, prop.Description, "validate")
}
