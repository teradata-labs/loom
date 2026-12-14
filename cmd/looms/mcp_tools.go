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

	"go.uber.org/zap"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/agent"
	"github.com/teradata-labs/loom/pkg/mcp/manager"
)

// registerYAMLMCPTools registers an agent YAML's tools.mcp entries on an agent
// built by serve's own loops (cold start and hot reload). An entry with no
// tools list, or exactly ["*"], registers every tool of its server
// (agent.MCPRegistersAllTools, the same rule the registry applies); otherwise
// only the named tools are registered. A server or tool that cannot be
// registered is logged and skipped, so one bad entry does not stop the agent
// from loading.
//
// indent keeps each call site's existing log indentation.
func registerYAMLMCPTools(ctx context.Context, ag *agent.Agent, entries []*loomv1.MCPToolConfig, mgr *manager.Manager, logger *zap.Logger, indent string) {
	if len(entries) == 0 || mgr == nil {
		return
	}
	logger.Info(indent+"Registering MCP tools", zap.Int("count", len(entries)))
	for _, entry := range entries {
		if agent.MCPRegistersAllTools(entry.Tools) {
			before := ag.ToolCount()
			if err := ag.RegisterMCPServer(ctx, mgr, entry.Server); err != nil {
				logger.Warn(indent+"  Failed to register MCP server",
					zap.String("server", entry.Server),
					zap.Error(err))
				continue
			}
			after := ag.ToolCount()
			logger.Info(indent+"  MCP server registered",
				zap.String("server", entry.Server),
				zap.String("tools", "all"),
				zap.Int("tools_added", after-before),
				zap.Int("total_tools", after))
			continue
		}
		for _, toolName := range entry.Tools {
			if err := ag.RegisterMCPTool(ctx, mgr, entry.Server, toolName); err != nil {
				logger.Warn(indent+"  Failed to register MCP tool",
					zap.String("server", entry.Server),
					zap.String("tool", toolName),
					zap.Error(err))
				continue
			}
			logger.Info(indent+"  MCP tool registered",
				zap.String("server", entry.Server),
				zap.String("tool", toolName))
		}
	}
}
