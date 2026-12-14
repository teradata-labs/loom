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
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/agent"
	"github.com/teradata-labs/loom/pkg/mcp/manager"
	"github.com/teradata-labs/loom/pkg/mcp/protocol"
)

// twoToolMCPServer serves the tools "alpha" and "beta" over stateless
// (2026-07-28) streamable HTTP.
func twoToolMCPServer(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req protocol.Request
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.ID == nil {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		resp := protocol.Response{JSONRPC: protocol.JSONRPCVersion, ID: req.ID}
		switch req.Method {
		case "server/discover":
			res := &protocol.DiscoverResult{
				ResultType:        protocol.ResultTypeComplete,
				SupportedVersions: []string{protocol.Version20260728},
				CacheScope:        "public",
			}
			require.NoError(t, res.SetServerInfo(protocol.Implementation{Name: "two-tools", Version: "1"}))
			resp.Result, _ = json.Marshal(res)
		case "tools/list":
			resp.Result, _ = json.Marshal(protocol.ToolListResult{Tools: []protocol.Tool{
				{Name: "alpha", Description: "a", InputSchema: map[string]interface{}{"type": "object"}},
				{Name: "beta", Description: "b", InputSchema: map[string]interface{}{"type": "object"}},
			}})
		default:
			resp.Error = protocol.NewError(protocol.MethodNotFound, "method not found", nil)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func startTwoToolManager(t *testing.T) *manager.Manager {
	t.Helper()
	srv := twoToolMCPServer(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	mgr, err := manager.NewManager(manager.Config{
		Servers: map[string]manager.ServerConfig{
			"fake": {Enabled: true, Transport: "streamable-http", URL: srv.URL, Timeout: "10s", ToolFilter: manager.ToolFilter{All: true}},
		},
		ClientInfo: manager.ClientInfo{Name: "test", Version: "0.1.0"},
	}, zap.NewNop())
	require.NoError(t, err)
	require.NoError(t, mgr.Start(ctx))
	t.Cleanup(func() { _ = mgr.Stop() })
	return mgr
}

// An agent YAML entry with no tools list registers every tool of the server,
// as MCPToolConfig.tools documents and as the registry already did. Before
// this fix, serve's boot and reload paths registered nothing for it, so a
// model or a Lua script on such an agent saw none of the server's tools.
func TestRegisterYAMLMCPTools(t *testing.T) {
	mgr := startTwoToolManager(t)
	tests := []struct {
		name     string
		entries  []*loomv1.MCPToolConfig
		want     []string
		notWant  []string
		warnings int
	}{
		{name: "absent tools list registers all", entries: []*loomv1.MCPToolConfig{{Server: "fake"}},
			want: []string{"fake:alpha", "fake:beta"}},
		{name: "empty tools list registers all", entries: []*loomv1.MCPToolConfig{{Server: "fake", Tools: []string{}}},
			want: []string{"fake:alpha", "fake:beta"}},
		{name: "wildcard registers all", entries: []*loomv1.MCPToolConfig{{Server: "fake", Tools: []string{"*"}}},
			want: []string{"fake:alpha", "fake:beta"}},
		{name: "named tools register only those", entries: []*loomv1.MCPToolConfig{{Server: "fake", Tools: []string{"alpha"}}},
			want: []string{"fake:alpha"}, notWant: []string{"fake:beta"}},
		{name: "wildcard mixed with a name is a list of names", entries: []*loomv1.MCPToolConfig{{Server: "fake", Tools: []string{"*", "beta"}}},
			want: []string{"fake:beta"}, notWant: []string{"fake:alpha"}, warnings: 1},
		{name: "unknown tool is skipped with a warning", entries: []*loomv1.MCPToolConfig{{Server: "fake", Tools: []string{"gamma", "alpha"}}},
			want: []string{"fake:alpha"}, notWant: []string{"fake:beta"}, warnings: 1},
		{name: "unknown server is skipped with a warning", entries: []*loomv1.MCPToolConfig{{Server: "missing"}, {Server: "fake", Tools: []string{"beta"}}},
			want: []string{"fake:beta"}, notWant: []string{"fake:alpha"}, warnings: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			core, logs := observer.New(zapcore.DebugLevel)
			ag := agent.NewAgent(nil, nil)
			registerYAMLMCPTools(context.Background(), ag, tt.entries, mgr, zap.New(core), "  ")
			for _, n := range tt.want {
				assert.True(t, hasTool(ag, n), "want %s registered", n)
			}
			for _, n := range tt.notWant {
				assert.False(t, hasTool(ag, n), "want %s not registered", n)
			}
			assert.Len(t, logs.FilterLevelExact(zapcore.WarnLevel).All(), tt.warnings)
		})
	}
}

func TestRegisterYAMLMCPToolsWithoutAManagerDoesNothing(t *testing.T) {
	ag := agent.NewAgent(nil, nil)
	before := ag.ToolCount()
	registerYAMLMCPTools(context.Background(), ag, []*loomv1.MCPToolConfig{{Server: "fake"}}, nil, zap.NewNop(), "  ")
	assert.Equal(t, before, ag.ToolCount())
}
