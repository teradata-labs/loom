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
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/shuttle"
)

// serverBuiltStubTool stands in for a tool only the server can construct
// (agent_management with the server's skill-write hook, or a tool that needs
// server config and an API key).
type serverBuiltStubTool struct{ name string }

func (s *serverBuiltStubTool) Name() string        { return s.name }
func (s *serverBuiltStubTool) Description() string { return "server-built stub" }
func (s *serverBuiltStubTool) InputSchema() *shuttle.JSONSchema {
	return &shuttle.JSONSchema{Type: "object"}
}
func (s *serverBuiltStubTool) Backend() string { return "" }
func (s *serverBuiltStubTool) Execute(context.Context, map[string]interface{}) (*shuttle.Result, error) {
	return &shuttle.Result{Success: true, Data: "server-built stub ran"}, nil
}

// TestRegistry_CreateAgent_ServerToolFactory pins that registry-built agents
// (workflow stages) receive tools.builtin entries only the server can build,
// and that an entry nobody can build is left out, so a call to it is an error
// rather than a fake tool call that runs nothing.
func TestRegistry_CreateAgent_ServerToolFactory(t *testing.T) {
	const tool = "server_only_tool" // unknown to builtin.ByName
	tests := []struct {
		name    string
		factory ServerToolFactory
		want    bool
	}{
		{name: "no factory drops server-built tool", factory: nil, want: false},
		{
			name: "factory builds declared tool",
			factory: func(n string) (shuttle.Tool, error) {
				if n == tool {
					return &serverBuiltStubTool{name: n}, nil
				}
				return nil, nil
			},
			want: true,
		},
		{
			name:    "factory error leaves the tool out",
			factory: func(string) (shuttle.Tool, error) { return nil, errors.New("API key is not set") },
			want:    false,
		},
		{
			name:    "factory declining the name leaves the tool out",
			factory: func(string) (shuttle.Tool, error) { return nil, nil },
			want:    false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			registry, _ := createTestRegistry(t)
			registry.SetServerToolFactory(tt.factory)

			cfg := createTestAgentConfig("scout")
			cfg.Tools = &loomv1.ToolsConfig{Builtin: []string{tool}}
			registry.RegisterConfig(cfg)

			ag, err := registry.CreateAgent(context.Background(), "scout")
			require.NoError(t, err)
			if tt.want {
				assert.Contains(t, ag.ListTools(), tool)
				res, err := ag.executor.Execute(context.Background(), tool, map[string]interface{}{})
				require.NoError(t, err)
				assert.True(t, res.Success)
				return
			}
			assert.NotContains(t, ag.ListTools(), tool)
			_, err = ag.executor.Execute(context.Background(), tool, map[string]interface{}{})
			require.Error(t, err, "an absent tool is an error, not a silent run")
			assert.Contains(t, err.Error(), "tool not found")
		})
	}
}

// TestRegistry_CreateAgent_ServerToolFactoryComesFirst pins the order: the
// factory sees every tools.builtin name, may replace a tool builtin.ByName
// also knows (agent_management with the server's hook), and a name it
// declines falls through to builtin.ByName unchanged.
func TestRegistry_CreateAgent_ServerToolFactoryComesFirst(t *testing.T) {
	registry, _ := createTestRegistry(t)
	var asked []string
	registry.SetServerToolFactory(func(n string) (shuttle.Tool, error) {
		asked = append(asked, n)
		if n == "agent_management" {
			return &serverBuiltStubTool{name: n}, nil
		}
		return nil, nil
	})

	cfg := createTestAgentConfig("writer")
	cfg.Tools = &loomv1.ToolsConfig{Builtin: []string{"file_write", "agent_management"}}
	registry.RegisterConfig(cfg)

	ag, err := registry.CreateAgent(context.Background(), "writer")
	require.NoError(t, err)
	assert.Equal(t, []string{"file_write", "agent_management"}, asked, "the factory is consulted for every name")
	assert.Subset(t, ag.ListTools(), []string{"file_write", "agent_management"})

	res, err := ag.executor.Execute(context.Background(), "agent_management", map[string]interface{}{})
	require.NoError(t, err)
	assert.Equal(t, "server-built stub ran", res.Data, "the server-built tool replaces the ByName one")

	// A declined name keeps its ByName tool: file_write with no path is the
	// real tool's own validation failure, not the stub.
	res, err = ag.executor.Execute(context.Background(), "file_write", map[string]interface{}{})
	if err == nil {
		assert.NotEqual(t, "server-built stub ran", res.Data)
	}
}
