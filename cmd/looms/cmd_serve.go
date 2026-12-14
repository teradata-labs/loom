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
	cryptotls "crypto/tls"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/viper"
	"github.com/teradata-labs/loom/embedded"
	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/internal/sqlitedriver"
	"github.com/teradata-labs/loom/pkg/agent"
	"github.com/teradata-labs/loom/pkg/artifacts"
	"github.com/teradata-labs/loom/pkg/communication"
	loomconfig "github.com/teradata-labs/loom/pkg/config"
	"github.com/teradata-labs/loom/pkg/decision"
	"github.com/teradata-labs/loom/pkg/embedding"
	"github.com/teradata-labs/loom/pkg/evals"
	"github.com/teradata-labs/loom/pkg/eventlog"
	"github.com/teradata-labs/loom/pkg/fabric"
	fabricfactory "github.com/teradata-labs/loom/pkg/fabric/factory"
	"github.com/teradata-labs/loom/pkg/feed"
	"github.com/teradata-labs/loom/pkg/llm"
	"github.com/teradata-labs/loom/pkg/llm/anthropic"
	"github.com/teradata-labs/loom/pkg/llm/azureopenai"
	"github.com/teradata-labs/loom/pkg/llm/bedrock"
	"github.com/teradata-labs/loom/pkg/llm/bedrockmantle"
	"github.com/teradata-labs/loom/pkg/llm/chatgpt"
	"github.com/teradata-labs/loom/pkg/llm/factory"
	"github.com/teradata-labs/loom/pkg/llm/gemini"
	"github.com/teradata-labs/loom/pkg/llm/huggingface"
	"github.com/teradata-labs/loom/pkg/llm/litellm"
	"github.com/teradata-labs/loom/pkg/llm/mistral"
	"github.com/teradata-labs/loom/pkg/llm/ollama"
	"github.com/teradata-labs/loom/pkg/llm/openai"
	llmscheduler "github.com/teradata-labs/loom/pkg/llm/scheduler"
	"github.com/teradata-labs/loom/pkg/llm/vercelgateway"
	"github.com/teradata-labs/loom/pkg/luasandbox"
	"github.com/teradata-labs/loom/pkg/mcp/apps"
	"github.com/teradata-labs/loom/pkg/mcp/manager"
	"github.com/teradata-labs/loom/pkg/memory"
	"github.com/teradata-labs/loom/pkg/metaagent/learning"
	"github.com/teradata-labs/loom/pkg/observability"
	"github.com/teradata-labs/loom/pkg/orchestration"
	"github.com/teradata-labs/loom/pkg/prompts"
	"github.com/teradata-labs/loom/pkg/scheduler"
	"github.com/teradata-labs/loom/pkg/sentinel/assistant"
	"github.com/teradata-labs/loom/pkg/server"
	"github.com/teradata-labs/loom/pkg/shuttle"
	"github.com/teradata-labs/loom/pkg/shuttle/builtin"
	"github.com/teradata-labs/loom/pkg/skills"
	skillindex "github.com/teradata-labs/loom/pkg/skills/index"
	"github.com/teradata-labs/loom/pkg/storage"
	"github.com/teradata-labs/loom/pkg/storage/backend"
	"github.com/teradata-labs/loom/pkg/storage/postgres"
	sqlitestore "github.com/teradata-labs/loom/pkg/storage/sqlite"
	"github.com/teradata-labs/loom/pkg/task"
	"github.com/teradata-labs/loom/pkg/tls"
	toolregistry "github.com/teradata-labs/loom/pkg/tools/registry"
	"github.com/teradata-labs/loom/pkg/tui/components"
	"github.com/teradata-labs/loom/pkg/types"
	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/reflection"
)

var serveCmd = &cobra.Command{
	Use:   "serve",
	Short: "Start the Loom gRPC server",
	Long: `Start the Loom Server with gRPC API.

The server will:
- Initialize the agent with configured LLM provider
- Set up session persistence with SQLite
- Enable observability (if configured)
- Listen for gRPC requests on the specified port

Press Ctrl+C to gracefully shutdown.`,
	Run: runServe,
}

func init() {
	rootCmd.AddCommand(serveCmd)
}

// toolsMinimalActive reports whether the five always-on auto-injected tools
// (shell_execute, workspace, tool_search, graph_memory, task_board) should
// be suppressed. tools.none is a stricter superset that also suppresses
// communication and UI app tools — it implies tools.minimal semantics here.
func toolsMinimalActive() bool {
	return viper.GetBool("tools.minimal") || viper.GetBool("tools.none")
}

// toolsNoneActive reports whether NO tools should be auto-injected. Agents
// loaded under this mode get only what their YAML explicitly lists.
func toolsNoneActive() bool {
	return viper.GetBool("tools.none")
}

// builtinToolsToSuppress returns the names of agent-side builtin tools that
// should NOT surface to the LLM under the current tools.minimal / tools.none
// policy. Subsystems for these tools (the graph memory extractor, task
// manager, error store, communication queues, shared memory) are wired
// regardless — this controls only what the model sees in its tool list.
//
//	tools.minimal=true → suppress graph_memory, task_board
//	                    (the two progressive-disclosure tools that previously
//	                    over-coupled to subsystem wiring)
//	tools.none=true    → also suppress the retrieval tools
//	                    (query_tool_result, recall) and the agent-coupling tools
//	                    wired by MultiAgentServer.prepareAgent /
//	                    UpdateAgent (send_message, publish,
//	                    shared_memory_read, shared_memory_write).
//	                    Net effect: the agent's tool list is exactly what
//	                    its YAML declared.
func builtinToolsToSuppress() []string {
	if !toolsMinimalActive() {
		return nil
	}
	suppressed := []string{"graph_memory", "task_board"}
	if toolsNoneActive() {
		suppressed = append(suppressed,
			// Retrieval tools registered by default at agent construction.
			"query_tool_result",
			"recall",
			// Communication + presentation tools wired by builtin.CommunicationTools,
			// which MultiAgentServer.prepareAgent / UpdateAgent register on every
			// agent regardless of how the agent was loaded.
			"send_message",
			"publish",
			"shared_memory_read",
			"shared_memory_write",
			"top_n_query",
			"group_by_query",
			// manage_ephemeral_agents is intentionally NOT suppressed here: it is a
			// per-session opt-in tool (agent declares it in spec.tools). Suppressing
			// it under tools.none would silently break agents that explicitly request it.
		)
	}
	return suppressed
}

// newServedAgent applies the same tool policy when loading or reloading an
// agent. Server tools.none keeps explicitly declared tools; per-agent
// tools.disabled prevents every registration, including later server wiring.
func newServedAgent(cfg *loomv1.AgentConfig, backend fabric.ExecutionBackend, provider agent.LLMProvider, opts ...agent.Option) *agent.Agent {
	for _, name := range builtinToolsToSuppress() {
		opts = append(opts, agent.WithoutBuiltinTool(name))
	}
	if cfg.GetTools().GetDisabled() {
		opts = append(opts, agent.WithoutTools())
	}
	return agent.NewAgent(backend, provider, opts...)
}

// registerYAMLBuiltinTools registers tools declared in cfg.Tools.Builtin onto
// ag. Single source of truth for tool-name → registration-path policy, used by
// both the static loader (cold start) and the agent-config hot-reload watcher.
// Keeping both call sites on this helper prevents the two paths from drifting
// (which silently dropped YAML-declared shell_execute on hot reload under
// tools.minimal/none — see PR review feedback).
//
// Two categories of YAML-declared tool names get filtered:
//
//  1. autoRegisteredTools (shell_execute, workspace, tool_search) — added by
//     dedicated auto-registration paths when those paths are enabled. The
//     YAML mention is a duplicate. When tools.minimal/none has disabled the
//     auto path, the YAML mention IS honoured (fall through and register).
//
//  2. otherMechanismTools — wired through their own subsystems (memory/swap,
//     communication, presentation, UI app, visualization, HITL). They cannot
//     be constructed from builtin.ByName alone because they need subsystem
//     references. The YAML mention is metadata only; logged at debug so the
//     skip is traceable rather than silent.
//
// agent_management gets the post-write hook so create_skill / update_skill
// rebuild the skill router on the next chat turn.
//
// contact_human registration is intentionally not done here — see
// registerContactHumanFromYAML, which needs the shared HITL store.
//
// indent controls the leading spaces on log lines so each call site keeps
// its existing log indentation. agentManagementLogTag distinguishes the
// boot-time log line from the hot-reload one.
func registerYAMLBuiltinTools(
	ag *agent.Agent,
	cfg *loomv1.AgentConfig,
	registry *agent.Registry,
	logger *zap.Logger,
	indent string,
	agentManagementLogTag string,
	promptRegistry prompts.PromptRegistry,
) {
	if cfg.GetTools().GetDisabled() || cfg.Tools == nil || len(cfg.Tools.Builtin) == 0 {
		return
	}

	autoRegisteredTools := map[string]bool{
		"shell_execute": true, // Auto-registered when !tools.minimal/none
		"workspace":     true, // Auto-registered when !tools.minimal/none
		"tool_search":   true, // Auto-registered when !tools.minimal/none and toolRegistry available
	}
	otherMechanismTools := map[string]string{
		"delegate_to_agent":               "coordination subsystem",
		"send_message":                    "communication subsystem (MessageQueue)",
		"shared_memory_write":             "communication subsystem (SharedMemoryStore)",
		"shared_memory_read":              "communication subsystem (SharedMemoryStore)",
		"top_n_query":                     "presentation subsystem",
		"group_by_query":                  "presentation subsystem",
		"generate_visualization":          "visualization subsystem",
		"generate_workflow_visualization": "visualization subsystem",
		"create_ui_app":                   "UI app subsystem (AppCompiler/AppProvider)",
		"list_component_types":            "UI app subsystem (AppCompiler/AppProvider)",
		"update_ui_app":                   "UI app subsystem (AppCompiler/AppProvider)",
		"delete_ui_app":                   "UI app subsystem (AppCompiler/AppProvider)",
		"contact_human":                   "HITL store (registerContactHumanFromYAML)",
		"run_lua":                         "Lua subsystem (tools.lua.enabled, registerLuaTools)",
		"manage_lua_scripts":              "Lua subsystem (saved scripts; not available yet)",
	}

	logger.Info(indent+"Registering builtin tools", zap.Int("count", len(cfg.Tools.Builtin)))
	for _, toolName := range cfg.Tools.Builtin {
		if subsystem, ok := otherMechanismTools[toolName]; ok {
			// Subsystem-wired tool. The YAML mention is metadata only; the
			// actual registration (if any) happens via the named subsystem.
			// Logged at debug so the skip is traceable instead of silent —
			// without this, a user wondering why their YAML's send_message
			// "doesn't work" gets no signal from the boot log.
			logger.Debug(indent+"YAML lists subsystem-wired tool; skipping YAML registration",
				zap.String("name", toolName),
				zap.String("wired_via", subsystem))
			continue
		}
		// Auto-registered tools are skipped here only when the auto-registration
		// path will actually run. Under tools.minimal/none, fall through and
		// register via the YAML-declared path so explicit declarations are
		// honoured. This is the fix the cold-start path got in PR #193; the
		// hot-reload path used to short-circuit on toolName=="shell_execute"
		// unconditionally and silently dropped the YAML tool on reload.
		if autoRegisteredTools[toolName] && !toolsMinimalActive() {
			continue
		}

		// Tools that need server wiring come from newServerBuiltTool, the
		// constructor registry-built agents use too (serverToolFactory). A
		// configuration error is logged and the YAML mention skipped.
		tool, err := newServerBuiltTool(toolName, registry, promptRegistry, logger, agentManagementLogTag)
		if err != nil {
			logger.Warn(indent+"  "+toolName+" not registered", zap.Error(err))
			continue
		}
		if tool == nil {
			tool = builtin.ByName(toolName)
		}
		if tool != nil {
			ag.RegisterTool(tool)
			logger.Info(indent+"  Tool registered", zap.String("name", toolName))
		} else {
			logger.Warn(indent+"  Unknown builtin tool", zap.String("name", toolName))
		}
	}
}

// newServerBuiltTool builds the tools.builtin entries that need server wiring
// and so cannot come from builtin.ByName as declared: phoenix_list_traces,
// phoenix_list_spans, ask_phoenix_assistant, and agent_management, whose
// skill-write hook reloads the registry's skill routers. It returns (nil, nil)
// for any other name, and an error when it builds the name but cannot
// configure it. The serve paths (registerYAMLBuiltinTools) and registry-built
// agents (serverToolFactory) both go through it so they cannot drift.
func newServerBuiltTool(name string, registry *agent.Registry, promptRegistry prompts.PromptRegistry, logger *zap.Logger, agentManagementLogTag string) (shuttle.Tool, error) {
	switch {
	case isPhoenixReadTool(name):
		// Read-only Phoenix tools; need only sentinel.phoenix.base_url and the key.
		return newPhoenixReadTool(name, config)
	case name == assistant.ToolName:
		// Needs the server's Phoenix client; built from sentinel.phoenix.
		return newPhoenixAssistantTool(config, promptRegistry, logger)
	case name == "agent_management" && registry != nil:
		hook := func(skillName, filePath string) {
			reloaded, failed := registry.ReloadAllSkillRouters(context.Background())
			logger.Info(agentManagementLogTag+": skill write triggered router reload",
				zap.String("skill", skillName),
				zap.String("file", filePath),
				zap.Int("reloaded", reloaded),
				zap.Int("failed", failed))
		}
		return builtin.NewAgentManagementTool(builtin.WithSkillWriteHook(hook)), nil
	default:
		return nil, nil
	}
}

// serverToolFactory adapts newServerBuiltTool for agent.Registry, so the
// agents the registry builds (workflow stages, RPC-created agents) get the
// same server-built tools as the agents looms serve loads at boot.
func serverToolFactory(registry *agent.Registry, promptRegistry prompts.PromptRegistry, logger *zap.Logger, agentManagementLogTag string) agent.ServerToolFactory {
	return func(name string) (shuttle.Tool, error) {
		return newServerBuiltTool(name, registry, promptRegistry, logger, agentManagementLogTag)
	}
}

// serveAgentConfig is the agent.Config both serve paths (startup and hot
// reload) start from: delegated to agent.RegistryAgentConfig so registry,
// startup, and hot-reload builds share a single source of truth for
// DefaultConfig(), behavior limits, pattern config, context limits, skills
// config, and metadata-encoded behavior flags.
func serveAgentConfig(cfg *loomv1.AgentConfig, tracing bool) *agent.Config {
	agentCfg := agent.RegistryAgentConfig(cfg, agent.ResolveSkillsConfig(cfg))
	agentCfg.EnableTracing = tracing
	return agentCfg
}

// createPermissionChecker creates a PermissionChecker based on configuration.
// Returns nil if tool permissions are not configured.
func createPermissionChecker(config *Config, logger *zap.Logger) *shuttle.PermissionChecker {
	if config.Tools.Permissions.YOLO || config.Tools.Permissions.RequireApproval || len(config.Tools.Permissions.AllowedTools) > 0 || len(config.Tools.Permissions.DisabledTools) > 0 {
		if config.Tools.Permissions.RequireApproval && !config.Tools.Permissions.YOLO {
			logger.Warn("Interactive tool approval is unavailable. Only allowlisted tools can run, regardless of default_action")
		}
		logger.Info("Tool permissions configuration",
			zap.Bool("yolo", config.Tools.Permissions.YOLO),
			zap.Bool("require_approval", config.Tools.Permissions.RequireApproval),
			zap.Int("allowed_tools", len(config.Tools.Permissions.AllowedTools)),
			zap.Int("disabled_tools", len(config.Tools.Permissions.DisabledTools)),
			zap.String("default_action", config.Tools.Permissions.DefaultAction),
			zap.Int("timeout_seconds", config.Tools.Permissions.TimeoutSeconds))

		return shuttle.NewPermissionChecker(shuttle.PermissionConfig{
			RequireApproval: config.Tools.Permissions.RequireApproval,
			YOLO:            config.Tools.Permissions.YOLO,
			AllowedTools:    config.Tools.Permissions.AllowedTools,
			DisabledTools:   config.Tools.Permissions.DisabledTools,
			DefaultAction:   config.Tools.Permissions.DefaultAction,
			TimeoutSeconds:  config.Tools.Permissions.TimeoutSeconds,
		})
	}
	return nil
}

// createAdmissionChain builds the admission chain from the permission checker
// and the tools.hooks bindings. It returns nil (a pure pass-through) when there
// is neither a permission checker nor any binding. Each built binding is logged
// once (kind, scope, matcher) so a governed write/dispatch path is visible in
// the serve log and an uncovered one is detectable (L-Cfg-2). A malformed
// binding is an error, aborting serve (fail-closed, L-Cfg-1).
func createAdmissionChain(config *Config, deps shuttle.ChainDeps, logger *zap.Logger) (*shuttle.Chain, error) {
	bindings := config.Tools.Hooks.Bindings
	if deps.Perm == nil && len(bindings) == 0 {
		return nil, nil
	}

	for i, b := range bindings {
		logger.Info("Admission hook binding",
			zap.Int("index", i),
			zap.String("kind", b.Kind),
			zap.String("scope", b.Scope),
			zap.String("matcher", describeMatcher(b.Matcher)))
	}

	chain, err := shuttle.BuildChainFromConfig(config.Tools.Hooks, deps)
	if err != nil {
		return nil, err
	}
	return chain, nil
}

// describeMatcher renders a binding's matcher for the coverage log. An empty
// matcher governs every call to the scoped tool and is shown as "*".
func describeMatcher(m shuttle.MatcherSpec) string {
	if m.ParamPath == "" && m.Op == "" && m.Value == "" {
		return "*"
	}
	return fmt.Sprintf("%s %s %q", m.ParamPath, m.Op, m.Value)
}

// createPromptRegistry creates a PromptRegistry based on configuration.
// Returns nil if prompts are not configured (agents will use hardcoded fallbacks).
func createPromptRegistry(config *Config, logger *zap.Logger) (prompts.PromptRegistry, error) {
	if config.Prompts.Source == "" {
		logger.Info("No prompts configuration found, agents will use hardcoded fallbacks")
		return nil, nil
	}

	logger.Info("Prompts configuration",
		zap.String("source", config.Prompts.Source),
		zap.String("file_dir", config.Prompts.FileDir),
		zap.Int("cache_size", config.Prompts.CacheSize),
		zap.Bool("enable_reload", config.Prompts.EnableReload))

	switch config.Prompts.Source {
	case "file":
		logger.Info("Using FileRegistry for prompts", zap.String("dir", config.Prompts.FileDir))
		registry := prompts.NewFileRegistry(config.Prompts.FileDir)
		if err := registry.Reload(context.Background()); err != nil {
			return nil, fmt.Errorf("failed to load prompts from %s: %w", config.Prompts.FileDir, err)
		}
		return registry, nil

	default:
		return nil, fmt.Errorf("unknown prompts.source: %s (must be 'file')", config.Prompts.Source)
	}
}

// initializeAgentsMap creates an empty agents map.
// All agents are now loaded from $LOOM_DATA_DIR/agents/ directory via the registry system.
// This function simply initializes the map that will be populated by the registry.
func initializeAgentsMap() map[string]*agent.Agent {
	return make(map[string]*agent.Agent)
}

// providerPoolSetter is an optional interface that server types may implement to accept
// a named provider pool. It is checked via type assertion so that cmd_serve.go compiles
// regardless of whether the server has been updated to support provider pools yet.
type providerPoolSetter interface {
	SetProviderPool(pool map[string]agent.LLMProvider, active string)
}

// evalStoreSetter is an optional interface that server types may implement to accept an
// evals store. It is checked via type assertion so that cmd_serve.go compiles regardless
// of whether the server-side SetEvalStore method has been added yet.
type evalStoreSetter interface {
	SetEvalStore(store *evals.Store)
}

// judgeServerSetter is an optional interface for wiring the JudgeServer into the main service.
type judgeServerSetter interface {
	SetJudgeServer(js *server.JudgeServer)
}

// registrySubsystemSink is the subset of *agent.Registry that receives the
// server-level subsystems. Extracted so wireRegistrySubsystems is unit-testable
// with a spy.
type registrySubsystemSink interface {
	SetTaskManager(manager *task.Manager, decomposer *task.Decomposer)
	SetGraphMemoryStore(store memory.GraphMemoryStore, embedder memory.Embedder)
	SetSuppressedBuiltinTools(names []string)
	GraphMemoryEnabledFor(nameOrID string) bool
	SetDecisionShadowStore(store decision.ShadowStore)
}

// resolveJudgeFallback picks the judge's fallback LLM: the pool's active
// provider when one is configured and names a real pool entry, else the
// server's default provider — so judge evaluations work identically on
// pooled and single-provider servers. A misspelled active_provider falls
// back instead of handing the judge a nil provider.
func resolveJudgeFallback(pool map[string]agent.LLMProvider, active string, fallback agent.LLMProvider) agent.LLMProvider {
	if p, ok := pool[active]; ok && p != nil {
		return p
	}
	return fallback
}

// wireRegistrySubsystems injects the server-level subsystems (task manager,
// graph-memory store, tool-surface policy) into the agent registry so that
// registry-built agents — gRPC-created, config-hot-reloaded, or benchmark
// --isolate temp agents — receive them.
//
// This MUST run independently of whether a provider pool is configured. These
// injections previously lived inside the `providerPool != nil` branch of the
// serve wiring, so a single-provider server silently gave every registry-built
// agent a nil graph-memory store (no extraction, no cross-session recall), a
// nil task manager, and no tool-surface policy. The per-agent YAML flags
// (memory.graph_memory.enabled, memory.task_board.enabled) still gate behavior;
// these calls only make the subsystems reachable.
func wireRegistrySubsystems(
	reg registrySubsystemSink,
	taskManager *task.Manager,
	taskDecomposer *task.Decomposer,
	graphMemoryStore memory.GraphMemoryStore,
	memoryEmbedder memory.Embedder,
	suppressed []string,
	decisionShadowStore decision.ShadowStore,
	logger *zap.Logger,
) {
	if decisionShadowStore != nil {
		reg.SetDecisionShadowStore(decisionShadowStore)
		logger.Info("Decision shadow store injected into agent registry")
	}
	if taskManager != nil {
		reg.SetTaskManager(taskManager, taskDecomposer)
		logger.Info("Task manager injected into agent registry",
			zap.Bool("decomposer_present", taskDecomposer != nil))
	}
	if graphMemoryStore != nil {
		reg.SetGraphMemoryStore(graphMemoryStore, memoryEmbedder)
		logger.Info("Graph memory store injected into agent registry",
			zap.Bool("embedder_present", memoryEmbedder != nil))
		if taskManager != nil {
			// The task manager is server-wide; graph memory is opted out per
			// agent. Route its completion-memory writes through the registry's
			// per-agent view so `graph_memory.enabled: false` is honored.
			taskManager.SetGraphMemoryPolicy(reg.GraphMemoryEnabledFor)
			logger.Info("Task-completion memory gated on per-agent graph memory setting")
		}
	}
	if len(suppressed) > 0 {
		reg.SetSuppressedBuiltinTools(suppressed)
		logger.Info("Suppressed builtin tools propagated to agent registry",
			zap.Strings("tools", suppressed))
	}
}

// buildProviderPool constructs a named provider pool from the server configuration.
// Each entry in cfg.Providers is created by instantiating a per-entry ProviderFactory
// buildRateLimiterConfig converts the YAML-sourced LLMRateLimitConfig into the
// llm package's RateLimiterConfig. Rate limiting is always enabled unless
// cfg.Disabled is true. Zero numeric fields fall back to provider defaults
// via NewRateLimiter()'s zero-value backfill logic.
func buildRateLimiterConfig(cfg LLMRateLimitConfig, logger *zap.Logger) llm.RateLimiterConfig {
	rc := llm.RateLimiterConfig{
		Enabled: !cfg.Disabled,
		Logger:  logger,
	}
	if cfg.RequestsPerSecond > 0 {
		rc.RequestsPerSecond = cfg.RequestsPerSecond
	}
	if cfg.TokensPerMinute > 0 {
		rc.TokensPerMinute = cfg.TokensPerMinute
	}
	if cfg.BurstCapacity > 0 {
		rc.BurstCapacity = cfg.BurstCapacity
	}
	if cfg.MinDelayMs > 0 {
		rc.MinDelay = time.Duration(cfg.MinDelayMs) * time.Millisecond
	}
	if cfg.MaxRetries > 0 {
		rc.MaxRetries = cfg.MaxRetries
	}
	if cfg.RetryBackoffMs > 0 {
		rc.RetryBackoff = time.Duration(cfg.RetryBackoffMs) * time.Millisecond
	}
	if cfg.QueueTimeoutSeconds > 0 {
		rc.QueueTimeout = time.Duration(cfg.QueueTimeoutSeconds) * time.Second
	}
	return rc
}

// that carries that entry's credentials so they do not bleed across entries.
// The shared factory f is accepted for API consistency with the caller but is not
// used directly — each entry builds its own factory to isolate credentials.
// Returns nil, nil if no providers are configured.
// inheritCredentials returns a copy of dst with any empty credential fields filled
// from src. This lets pool entries omit API keys that are already resolved via
// keyring/env for the main LLM — same provider = same credentials by default.
func inheritCredentials(dst, src LLMConfig) LLMConfig {
	if dst.AnthropicAPIKey == "" {
		dst.AnthropicAPIKey = src.AnthropicAPIKey
	}
	if dst.BedrockAccessKeyID == "" {
		dst.BedrockAccessKeyID = src.BedrockAccessKeyID
	}
	if dst.BedrockSecretAccessKey == "" {
		dst.BedrockSecretAccessKey = src.BedrockSecretAccessKey
	}
	if dst.BedrockSessionToken == "" {
		dst.BedrockSessionToken = src.BedrockSessionToken
	}
	if dst.BedrockBearerToken == "" {
		dst.BedrockBearerToken = src.BedrockBearerToken
	}
	if dst.BedrockProfile == "" {
		dst.BedrockProfile = src.BedrockProfile
	}
	// An entry that sets its own bedrock_region keeps it for bedrock-mantle
	// too: the main LLM's bedrock_mantle_region is inherited only when the
	// entry sets neither region, so an explicit entry setting always wins.
	if dst.BedrockMantleRegion == "" && dst.BedrockRegion == "" {
		dst.BedrockMantleRegion = src.BedrockMantleRegion
	}
	if dst.BedrockRegion == "" {
		dst.BedrockRegion = src.BedrockRegion
	}
	if dst.BedrockMantleEndpoint == "" {
		dst.BedrockMantleEndpoint = src.BedrockMantleEndpoint
	}
	if dst.BedrockMantleAPIKey == "" {
		dst.BedrockMantleAPIKey = src.BedrockMantleAPIKey
	}
	// An entry that selects OIDC does not take the main LLM's API key: the key
	// would win over the token.
	if dst.VercelGatewayAPIKey == "" && !dst.VercelGatewayOIDC {
		dst.VercelGatewayAPIKey = src.VercelGatewayAPIKey
	}
	if dst.VercelGatewayEndpoint == "" {
		dst.VercelGatewayEndpoint = src.VercelGatewayEndpoint
	}
	// OIDC is the gateway credential when the main LLM uses it: an entry with
	// neither its own key nor its own OIDC setting takes the main LLM's.
	if dst.VercelGatewayAPIKey == "" && !dst.VercelGatewayOIDC {
		dst.VercelGatewayOIDC = src.VercelGatewayOIDC
		if dst.VercelGatewayOIDCTokenFile == "" {
			dst.VercelGatewayOIDCTokenFile = src.VercelGatewayOIDCTokenFile
		}
	}
	if dst.OllamaEndpoint == "" {
		dst.OllamaEndpoint = src.OllamaEndpoint
	}
	if dst.OpenAIAPIKey == "" {
		dst.OpenAIAPIKey = src.OpenAIAPIKey
	}
	if dst.AzureOpenAIAPIKey == "" {
		dst.AzureOpenAIAPIKey = src.AzureOpenAIAPIKey
	}
	if dst.AzureOpenAIEntraToken == "" {
		dst.AzureOpenAIEntraToken = src.AzureOpenAIEntraToken
	}
	if dst.AzureOpenAIEndpoint == "" {
		dst.AzureOpenAIEndpoint = src.AzureOpenAIEndpoint
	}
	if dst.MistralAPIKey == "" {
		dst.MistralAPIKey = src.MistralAPIKey
	}
	if dst.GeminiAPIKey == "" {
		dst.GeminiAPIKey = src.GeminiAPIKey
	}
	if dst.HuggingFaceToken == "" {
		dst.HuggingFaceToken = src.HuggingFaceToken
	}
	return dst
}

// resolveBedrockCredentials returns the explicit AWS credentials to pass to the
// Bedrock client. When a named profile is configured the caller should let the
// AWS SDK resolve credentials from the profile chain — returning empty strings
// here prevents explicit key/secret values (including ambient env vars) from
// overriding the profile. Without a profile the fields are expanded for
// ${ENV_VAR} placeholders and returned directly; ambient env vars that are not
// referenced in the config fields are not injected.
func resolveBedrockCredentials(cfg LLMConfig) (accessKeyID, secretAccessKey, sessionToken string) {
	if cfg.BedrockProfile != "" {
		return "", "", ""
	}
	return loomconfig.ExpandEnvPlaceholders(cfg.BedrockAccessKeyID),
		loomconfig.ExpandEnvPlaceholders(cfg.BedrockSecretAccessKey),
		loomconfig.ExpandEnvPlaceholders(cfg.BedrockSessionToken)
}

// resolveBedrockMantleAPIKey returns the Bedrock API key for the bedrock-mantle
// provider: llm.bedrock_mantle_api_key with ${ENV_VAR} placeholders expanded,
// or BEDROCK_MANTLE_API_KEY when the config field is empty. An empty result
// selects SigV4 signing from the AWS credential chain.
func resolveBedrockMantleAPIKey(cfg LLMConfig) string {
	if key := loomconfig.ExpandEnvPlaceholders(cfg.BedrockMantleAPIKey); key != "" {
		return key
	}
	return os.Getenv("BEDROCK_MANTLE_API_KEY")
}

// withMantleEnvFallback applies the environment to a bedrock-mantle client
// built for agent YAML under `looms serve`, as the agent registry does. The
// region is llm.bedrock_mantle_region when the operator set it, else
// BEDROCK_MANTLE_REGION, else AWS_REGION, else what mantleConfigFrom resolved
// (llm.bedrock_region, which has a built-in default, so the environment must
// be read before it). The endpoint is BEDROCK_MANTLE_ENDPOINT when
// llm.bedrock_mantle_endpoint is empty. The API key already falls back to
// BEDROCK_MANTLE_API_KEY in resolveBedrockMantleAPIKey.
func withMantleEnvFallback(mcfg bedrockmantle.Config, cfg LLMConfig) bedrockmantle.Config {
	if cfg.BedrockMantleRegion == "" {
		if region := os.Getenv("BEDROCK_MANTLE_REGION"); region != "" {
			mcfg.Region = region
		} else if region := os.Getenv("AWS_REGION"); region != "" {
			mcfg.Region = region
		}
	}
	if mcfg.Endpoint == "" {
		mcfg.Endpoint = os.Getenv("BEDROCK_MANTLE_ENDPOINT")
	}
	return mcfg
}

// mantleConfigFrom builds the bedrockmantle.Config shared by every looms path
// that constructs a bedrock-mantle client: the region (llm.bedrock_mantle_region,
// else llm.bedrock_region), the endpoint with ${ENV_VAR} placeholders expanded,
// the API key from resolveBedrockMantleAPIKey, the Bedrock SigV4 credentials
// and profile, and the model, max tokens and temperature from cfg. Callers set
// the fields their path overrides (Model, MaxTokens, Temperature, Timeout,
// RateLimiterConfig).
func mantleConfigFrom(cfg LLMConfig) bedrockmantle.Config {
	accessKeyID, secretAccessKey, sessionToken := resolveBedrockCredentials(cfg)
	return bedrockmantle.Config{
		Region:          mantleRegion(cfg),
		Endpoint:        loomconfig.ExpandEnvPlaceholders(cfg.BedrockMantleEndpoint),
		APIKey:          resolveBedrockMantleAPIKey(cfg),
		AccessKeyID:     accessKeyID,
		SecretAccessKey: secretAccessKey,
		SessionToken:    sessionToken,
		Profile:         cfg.BedrockProfile,
		Model:           cfg.BedrockMantleModel,
		MaxTokens:       cfg.MaxTokens,
		Temperature:     cfg.Temperature,
	}
}

func buildProviderPool(cfg *Config, _ *factory.ProviderFactory, logger *zap.Logger) (map[string]agent.LLMProvider, error) {
	if len(cfg.Providers) == 0 {
		return nil, nil
	}

	pool := make(map[string]agent.LLMProvider, len(cfg.Providers))
	for _, entry := range cfg.Providers {
		if entry.Name == "" {
			return nil, fmt.Errorf("provider pool entry has empty name")
		}

		// Inherit resolved credentials from cfg.LLM for any fields not set in the pool entry.
		// This lets pool entries omit API keys that are already resolved via keyring/env for the
		// main LLM (pool entries that share the same provider don't need to repeat the key).
		entryLLM := inheritCredentials(entry.LLM, cfg.LLM)

		// Create each pool entry directly (not via factory) so rate limiting is wired in.
		provider, err := createProviderWithRateLimit(entryLLM, logger)
		if err != nil {
			return nil, fmt.Errorf("failed to create provider %q: %w", entry.Name, err)
		}

		pool[entry.Name] = provider
		logger.Info("Provider pool entry created",
			zap.String("name", entry.Name),
			zap.String("backend", entry.LLM.Provider))
	}

	return pool, nil
}

// createProviderWithRateLimit creates an LLM provider from a server LLMConfig,
// always enabling rate limiting (unless cfg.RateLimit.Disabled is true).
// This is used for both the default server provider and pool entries.
func createProviderWithRateLimit(cfg LLMConfig, logger *zap.Logger) (agent.LLMProvider, error) {
	rlCfg := buildRateLimiterConfig(cfg.RateLimit, logger)

	// Resolve API keys: prefer explicit config, fall back to environment variables.
	apiKey := func(explicit, envKey string) string {
		if explicit != "" {
			return explicit
		}
		return os.Getenv(envKey)
	}

	switch cfg.Provider {
	case "anthropic":
		key := apiKey(cfg.AnthropicAPIKey, "ANTHROPIC_API_KEY")
		if key == "" {
			return nil, fmt.Errorf("anthropic API key not configured (set llm.anthropic_api_key or ANTHROPIC_API_KEY)")
		}
		return anthropic.NewClient(anthropic.Config{
			APIKey:            key,
			Model:             cfg.AnthropicModel,
			MaxTokens:         cfg.MaxTokens,
			Temperature:       cfg.Temperature,
			Timeout:           time.Duration(cfg.Timeout) * time.Second,
			RateLimiterConfig: rlCfg,
		}), nil

	case "bedrock":
		// NewClientForModel routes Anthropic Claude models to the streaming +
		// caching SDK client and others to the Converse client (single source of
		// truth for Bedrock client selection — see bedrock.NewClientForModel).
		accessKeyID, secretAccessKey, sessionToken := resolveBedrockCredentials(cfg)
		client, err := bedrock.NewClientForModel(bedrock.Config{
			Region:            cfg.BedrockRegion,
			AccessKeyID:       accessKeyID,
			SecretAccessKey:   secretAccessKey,
			SessionToken:      sessionToken,
			BearerToken:       cfg.BedrockBearerToken,
			Profile:           cfg.BedrockProfile,
			ModelID:           cfg.BedrockModelID,
			MaxTokens:         cfg.MaxTokens,
			Temperature:       cfg.Temperature,
			RateLimiterConfig: rlCfg,
		})
		if err != nil {
			return nil, fmt.Errorf("bedrock: %w", err)
		}
		return client, nil

	case bedrockmantle.ProviderName:
		// Mantle shares the Bedrock SigV4 credential fields; a Bedrock API key
		// (bearer) is opt-in. The region falls back to llm.bedrock_region.
		mcfg := mantleConfigFrom(cfg)
		mcfg.Timeout = time.Duration(cfg.Timeout) * time.Second
		mcfg.RateLimiterConfig = rlCfg
		client, err := bedrockmantle.NewClientForModel(mcfg)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", bedrockmantle.ProviderName, err)
		}
		return client, nil

	case vercelgateway.ProviderName, vercelgateway.ProviderAlias:
		gc := vercelGatewayConfigFrom(cfg)
		gc.RateLimiterConfig = rlCfg
		client, err := vercelgateway.NewClient(gc)
		if err != nil {
			return nil, err
		}
		// The gateway catalog prices and sizes gateway ids; fetched once per
		// endpoint, on the first client built for it.
		ensureVercelGatewayCatalog(client.BaseURL(), logger)
		return client, nil

	case "ollama":
		endpoint := cfg.OllamaEndpoint
		if endpoint == "" {
			endpoint = os.Getenv("OLLAMA_ENDPOINT")
		}
		if endpoint == "" {
			endpoint = "http://localhost:11434"
		}
		return ollama.NewClient(ollama.Config{
			Endpoint:          endpoint,
			Model:             cfg.OllamaModel,
			MaxTokens:         cfg.MaxTokens,
			Temperature:       cfg.Temperature,
			Timeout:           time.Duration(cfg.Timeout) * time.Second,
			RateLimiterConfig: rlCfg,
		}), nil

	case chatgpt.ProviderName:
		return chatgpt.NewClient(chatgpt.Config{Profile: cfg.ChatGPTProfile, Model: cfg.ChatGPTModel, Timeout: time.Duration(cfg.Timeout) * time.Second})
	case "openai":
		key := apiKey(cfg.OpenAIAPIKey, "OPENAI_API_KEY")
		if key == "" {
			return nil, fmt.Errorf("openai API key not configured (set llm.openai_api_key or OPENAI_API_KEY)")
		}
		return openai.NewClient(openai.Config{
			APIKey:            key,
			Model:             cfg.OpenAIModel,
			MaxTokens:         cfg.MaxTokens,
			Temperature:       cfg.Temperature,
			Timeout:           time.Duration(cfg.Timeout) * time.Second,
			RateLimiterConfig: rlCfg,
		}), nil

	case "azure-openai", "azureopenai":
		key := apiKey(cfg.AzureOpenAIAPIKey, "AZURE_OPENAI_API_KEY")
		entraToken := apiKey(cfg.AzureOpenAIEntraToken, "AZURE_OPENAI_ENTRA_TOKEN")
		endpoint := cfg.AzureOpenAIEndpoint
		if endpoint == "" {
			endpoint = os.Getenv("AZURE_OPENAI_ENDPOINT")
		}
		if endpoint == "" {
			return nil, fmt.Errorf("azure openai endpoint not configured")
		}
		deploymentID := cfg.AzureOpenAIDeploymentID
		if deploymentID == "" {
			deploymentID = os.Getenv("AZURE_OPENAI_DEPLOYMENT_ID")
		}
		client, err := azureopenai.NewClient(azureopenai.Config{
			Endpoint:          endpoint,
			DeploymentID:      deploymentID,
			APIKey:            key,
			EntraToken:        entraToken,
			MaxTokens:         cfg.MaxTokens,
			Temperature:       cfg.Temperature,
			Timeout:           time.Duration(cfg.Timeout) * time.Second,
			RateLimiterConfig: rlCfg,
		})
		if err != nil {
			return nil, fmt.Errorf("azure-openai: %w", err)
		}
		return client, nil

	case "mistral":
		key := apiKey(cfg.MistralAPIKey, "MISTRAL_API_KEY")
		if key == "" {
			return nil, fmt.Errorf("mistral API key not configured (set llm.mistral_api_key or MISTRAL_API_KEY)")
		}
		return mistral.NewClient(mistral.Config{
			APIKey:            key,
			Model:             cfg.MistralModel,
			MaxTokens:         cfg.MaxTokens,
			Temperature:       cfg.Temperature,
			Timeout:           time.Duration(cfg.Timeout) * time.Second,
			RateLimiterConfig: rlCfg,
		}), nil

	case "gemini":
		key := apiKey(cfg.GeminiAPIKey, "GEMINI_API_KEY")
		if key == "" {
			return nil, fmt.Errorf("gemini API key not configured (set llm.gemini_api_key or GEMINI_API_KEY)")
		}
		return gemini.NewClient(gemini.Config{
			APIKey:            key,
			Model:             cfg.GeminiModel,
			MaxTokens:         cfg.MaxTokens,
			Temperature:       cfg.Temperature,
			Timeout:           time.Duration(cfg.Timeout) * time.Second,
			RateLimiterConfig: rlCfg,
		}), nil

	case "huggingface":
		key := apiKey(cfg.HuggingFaceToken, "HUGGINGFACE_API_KEY")
		if key == "" {
			key = os.Getenv("HUGGINGFACE_TOKEN") // backward compat
		}
		if key == "" {
			return nil, fmt.Errorf("huggingface token not configured (set llm.huggingface_token or HUGGINGFACE_API_KEY)")
		}
		return huggingface.NewClient(huggingface.Config{
			Token:             key,
			Model:             cfg.HuggingFaceModel,
			MaxTokens:         cfg.MaxTokens,
			Temperature:       cfg.Temperature,
			Timeout:           time.Duration(cfg.Timeout) * time.Second,
			RateLimiterConfig: rlCfg,
		}), nil

	case "litellm":
		endpoint := loomconfig.ExpandEnvPlaceholders(cfg.LiteLLMEndpoint)
		if endpoint == "" {
			endpoint = os.Getenv("LITELLM_ENDPOINT")
		}
		if endpoint == "" {
			endpoint = os.Getenv("LITELLM_BASE_URL") // injected by avmo-tera-cloud runtime pods
		}
		key := apiKey(loomconfig.ExpandEnvPlaceholders(cfg.LiteLLMAPIKey), "LITELLM_API_KEY")
		extraHeaders := make(map[string]string, len(cfg.LiteLLMExtraHeaders))
		for k, v := range cfg.LiteLLMExtraHeaders {
			extraHeaders[k] = loomconfig.ExpandEnvPlaceholders(v)
		}
		return litellm.NewClient(litellm.Config{
			Endpoint:          endpoint,
			APIKey:            key,
			Model:             loomconfig.ExpandEnvPlaceholders(cfg.LiteLLMModel),
			ExtraHeaders:      extraHeaders,
			MaxTokens:         cfg.MaxTokens,
			Temperature:       cfg.Temperature,
			Timeout:           time.Duration(cfg.Timeout) * time.Second,
			RateLimiterConfig: rlCfg,
		}), nil

	default:
		return nil, fmt.Errorf("unsupported LLM provider: %s", cfg.Provider)
	}
}

// llmRoleDisplayName returns a short, human-readable name for an LLM role enum.
func llmRoleDisplayName(role loomv1.LLMRole) string {
	switch role {
	case loomv1.LLMRole_LLM_ROLE_AGENT:
		return "agent"
	case loomv1.LLMRole_LLM_ROLE_JUDGE:
		return "judge"
	case loomv1.LLMRole_LLM_ROLE_ORCHESTRATOR:
		return "orchestrator"
	case loomv1.LLMRole_LLM_ROLE_CLASSIFIER:
		return "classifier"
	case loomv1.LLMRole_LLM_ROLE_COMPRESSOR:
		return "compressor"
	default:
		return "unknown"
	}
}

// getDefaultModelForProvider returns the default model ID for the configured provider.
func getDefaultModelForProvider(cfg *Config) string {
	switch cfg.LLM.Provider {
	case "anthropic":
		if cfg.LLM.AnthropicModel != "" {
			return cfg.LLM.AnthropicModel
		}
		return "claude-sonnet-4-5-20250929"
	case "bedrock":
		if cfg.LLM.BedrockModelID != "" {
			return cfg.LLM.BedrockModelID
		}
		return "us.anthropic.claude-sonnet-4-5-20250929-v1:0"
	case bedrockmantle.ProviderName:
		if cfg.LLM.BedrockMantleModel != "" {
			return cfg.LLM.BedrockMantleModel
		}
		return bedrockmantle.DefaultModel
	case "ollama":
		if cfg.LLM.OllamaModel != "" {
			return cfg.LLM.OllamaModel
		}
		return "llama3.2"
	case chatgpt.ProviderName:
		return cfg.LLM.ChatGPTModel
	case "openai":
		if cfg.LLM.OpenAIModel != "" {
			return cfg.LLM.OpenAIModel
		}
		return "gpt-4o"
	case "azure-openai", "azureopenai":
		// Azure uses deployment ID, not model ID
		return cfg.LLM.AzureOpenAIDeploymentID
	case "mistral":
		if cfg.LLM.MistralModel != "" {
			return cfg.LLM.MistralModel
		}
		return "mistral-large-latest"
	case "gemini":
		if cfg.LLM.GeminiModel != "" {
			return cfg.LLM.GeminiModel
		}
		return "gemini-3-flash-preview"
	case "huggingface":
		if cfg.LLM.HuggingFaceModel != "" {
			return cfg.LLM.HuggingFaceModel
		}
		return "meta-llama/Llama-3.1-70B-Instruct"
	case "litellm":
		if cfg.LLM.LiteLLMModel != "" {
			return cfg.LLM.LiteLLMModel
		}
		return litellm.DefaultModel
	case vercelgateway.ProviderName, vercelgateway.ProviderAlias:
		// No default model: Validate requires llm.vercel_gateway_model.
		return cfg.LLM.VercelGatewayModel
	default:
		return ""
	}
}

// agentLLMProviderFor returns the provider an agent's own llm block names, or
// serverDefault when the agent has none. Startup and hot reload both use it, so
// a model change in an agent's YAML takes effect without a restart.
func agentLLMProviderFor(agentLLM *loomv1.LLMConfig, serverDefault agent.LLMProvider, config *Config, logger *zap.Logger) (agent.LLMProvider, error) {
	if agentLLM == nil || agentLLM.Provider == "" {
		logger.Info("    Using server default LLM")
		return serverDefault, nil
	}
	logger.Info("    Agent has custom LLM configuration",
		zap.String("provider", agentLLM.Provider),
		zap.String("model", agentLLM.Model))
	p, err := createLLMProviderFromProtoConfig(agentLLM, config, logger)
	if err != nil {
		return nil, err
	}
	logger.Info("    Using custom LLM",
		zap.String("provider", agentLLM.Provider),
		zap.String("model", agentLLM.Model))
	return p, nil
}

// createLLMProviderFromProtoConfig creates an LLM provider from proto LLMConfig.
// Uses server config for credentials and agent config for provider/model overrides.
func createLLMProviderFromProtoConfig(protoConfig *loomv1.LLMConfig, serverConfig *Config, logger *zap.Logger) (agent.LLMProvider, error) {
	if protoConfig == nil || protoConfig.Provider == "" {
		return nil, fmt.Errorf("proto LLM config is nil or missing provider")
	}

	// Get temperature (use proto config if set, otherwise server default)
	temperature := serverConfig.LLM.Temperature
	if protoConfig.Temperature > 0 {
		temperature = float64(protoConfig.Temperature)
	}

	// Get max tokens (use proto config if set, otherwise server default)
	maxTokens := serverConfig.LLM.MaxTokens
	if protoConfig.MaxTokens > 0 {
		maxTokens = int(protoConfig.MaxTokens)
	}

	timeout := time.Duration(serverConfig.LLM.Timeout) * time.Second

	// Rate limiting must be attached on THIS path too: a client built without
	// it is unthrottled and retry-less (429 retry lives inside the limiter),
	// which produced the 512-agent thundering-herd outage of issue #348.
	rlCfg := agent.BuildRateLimiterConfig(protoConfig.RateLimit, logger)

	switch protoConfig.Provider {
	case "anthropic":
		model := protoConfig.Model
		if model == "" {
			model = serverConfig.LLM.AnthropicModel
		}
		// Use server config API key, or fall back to environment variable
		apiKey := serverConfig.LLM.AnthropicAPIKey
		if apiKey == "" {
			apiKey = os.Getenv("ANTHROPIC_API_KEY")
		}
		if apiKey == "" {
			return nil, errMissingLLMKey("anthropic", "llm.anthropic_api_key", "ANTHROPIC_API_KEY")
		}
		return anthropic.NewClient(anthropic.Config{
			APIKey:            apiKey,
			Model:             model,
			MaxTokens:         maxTokens,
			Temperature:       temperature,
			Timeout:           timeout,
			RateLimiterConfig: rlCfg,
		}), nil

	case "bedrock":
		modelID := protoConfig.Model
		if modelID == "" {
			modelID = serverConfig.LLM.BedrockModelID
		}
		// NewClientForModel routes Anthropic Claude models to the streaming +
		// caching SDK client and others to the Converse client (single source of
		// truth for Bedrock client selection — see bedrock.NewClientForModel).
		return bedrock.NewClientForModel(bedrock.Config{
			Region:            serverConfig.LLM.BedrockRegion,
			AccessKeyID:       serverConfig.LLM.BedrockAccessKeyID,
			SecretAccessKey:   serverConfig.LLM.BedrockSecretAccessKey,
			SessionToken:      serverConfig.LLM.BedrockSessionToken,
			BearerToken:       serverConfig.LLM.BedrockBearerToken,
			Profile:           serverConfig.LLM.BedrockProfile,
			ModelID:           modelID,
			MaxTokens:         maxTokens,
			Temperature:       temperature,
			RateLimiterConfig: rlCfg,
		})

	case bedrockmantle.ProviderName:
		mcfg := withMantleEnvFallback(mantleConfigFrom(serverConfig.LLM), serverConfig.LLM)
		if protoConfig.Model != "" {
			mcfg.Model = protoConfig.Model
		}
		mcfg.MaxTokens = maxTokens
		mcfg.Temperature = temperature
		mcfg.Timeout = timeout
		mcfg.RateLimiterConfig = rlCfg
		client, err := bedrockmantle.NewClientForModel(mcfg)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", bedrockmantle.ProviderName, err)
		}
		return client, nil

	case vercelgateway.ProviderName, vercelgateway.ProviderAlias:
		// Credentials and endpoint come from the server; the agent YAML picks
		// the model and may replace the server's routing.
		gc := applyProtoGatewayOverrides(vercelGatewayConfigFrom(serverConfig.LLM), protoConfig)
		gc.MaxTokens = maxTokens
		gc.Temperature = temperature
		if timeout > 0 {
			gc.Timeout = timeout
		}
		gc.RateLimiterConfig = rlCfg
		client, err := vercelgateway.NewClient(gc)
		if err != nil {
			return nil, err
		}
		ensureVercelGatewayCatalog(client.BaseURL(), logger)
		return client, nil

	case "ollama":
		model := protoConfig.Model
		if model == "" {
			model = serverConfig.LLM.OllamaModel
		}
		return ollama.NewClient(ollama.Config{
			Endpoint:          configOrEnv(serverConfig.LLM.OllamaEndpoint, "OLLAMA_ENDPOINT"),
			Model:             model,
			MaxTokens:         maxTokens,
			Temperature:       temperature,
			Timeout:           timeout,
			Seed:              protoConfig.Seed,
			RateLimiterConfig: rlCfg,
		}), nil

	case chatgpt.ProviderName:
		model := protoConfig.Model
		if model == "" {
			model = serverConfig.LLM.ChatGPTModel
		}
		return chatgpt.NewClient(chatgpt.Config{Profile: serverConfig.LLM.ChatGPTProfile, Model: model, Timeout: timeout})
	case "openai":
		model := protoConfig.Model
		if model == "" {
			model = serverConfig.LLM.OpenAIModel
		}
		// Use server config API key, or fall back to environment variable
		apiKey := serverConfig.LLM.OpenAIAPIKey
		if apiKey == "" {
			apiKey = os.Getenv("OPENAI_API_KEY")
		}
		if apiKey == "" {
			return nil, errMissingLLMKey("openai", "llm.openai_api_key", "OPENAI_API_KEY")
		}
		return openai.NewClient(openai.Config{
			APIKey:            apiKey,
			Model:             model,
			MaxTokens:         maxTokens,
			Temperature:       temperature,
			Timeout:           timeout,
			RateLimiterConfig: rlCfg,
		}), nil

	case "azure-openai", "azureopenai":
		deploymentID := protoConfig.Model
		if deploymentID == "" {
			deploymentID = serverConfig.LLM.AzureOpenAIDeploymentID
		}
		// Env fallbacks for parity with the anthropic/openai branches and the
		// registry path — without them an env-only key fails this path and
		// silently changes which construction path (and rate-limit behavior)
		// an agent gets (issue #348).
		azEndpoint := serverConfig.LLM.AzureOpenAIEndpoint
		if azEndpoint == "" {
			azEndpoint = os.Getenv("AZURE_OPENAI_ENDPOINT")
		}
		azAPIKey := serverConfig.LLM.AzureOpenAIAPIKey
		if azAPIKey == "" {
			azAPIKey = os.Getenv("AZURE_OPENAI_API_KEY")
		}
		azEntraToken := serverConfig.LLM.AzureOpenAIEntraToken
		if azEntraToken == "" {
			azEntraToken = os.Getenv("AZURE_OPENAI_ENTRA_TOKEN")
		}
		cfg := azureopenai.Config{
			Endpoint:          azEndpoint,
			DeploymentID:      deploymentID,
			APIKey:            azAPIKey,
			EntraToken:        azEntraToken,
			MaxTokens:         maxTokens,
			Temperature:       temperature,
			Timeout:           timeout,
			RateLimiterConfig: rlCfg,
		}
		if llmscheduler.Enabled() {
			// Feed provider ratelimit telemetry into this scope's scheduler.
			cfg.CapacityObserver = llmscheduler.Default().For(
				"azure-openai|"+azEndpoint+"|"+deploymentID, llmscheduler.Config{})
		}
		return azureopenai.NewClient(cfg)

	case "mistral":
		model := protoConfig.Model
		if model == "" {
			model = serverConfig.LLM.MistralModel
		}
		mistralKey := configOrEnv(serverConfig.LLM.MistralAPIKey, "MISTRAL_API_KEY")
		if mistralKey == "" {
			return nil, errMissingLLMKey("mistral", "llm.mistral_api_key", "MISTRAL_API_KEY")
		}
		return mistral.NewClient(mistral.Config{
			APIKey:            mistralKey,
			Model:             model,
			MaxTokens:         maxTokens,
			Temperature:       temperature,
			Timeout:           timeout,
			RateLimiterConfig: rlCfg,
		}), nil

	case "gemini":
		model := protoConfig.Model
		if model == "" {
			model = serverConfig.LLM.GeminiModel
		}
		geminiKey := configOrEnv(serverConfig.LLM.GeminiAPIKey, "GEMINI_API_KEY")
		if geminiKey == "" {
			return nil, errMissingLLMKey("gemini", "llm.gemini_api_key", "GEMINI_API_KEY")
		}
		return gemini.NewClient(gemini.Config{
			APIKey:            geminiKey,
			Model:             model,
			MaxTokens:         maxTokens,
			Temperature:       temperature,
			Timeout:           timeout,
			RateLimiterConfig: rlCfg,
		}), nil

	case "huggingface":
		model := protoConfig.Model
		if model == "" {
			model = serverConfig.LLM.HuggingFaceModel
		}
		hfToken := configOrEnv(serverConfig.LLM.HuggingFaceToken, "HUGGINGFACE_API_KEY", "HUGGINGFACE_TOKEN")
		if hfToken == "" {
			return nil, errMissingLLMKey("huggingface", "llm.huggingface_token", "HUGGINGFACE_API_KEY")
		}
		return huggingface.NewClient(huggingface.Config{
			Token:             hfToken,
			Model:             model,
			MaxTokens:         maxTokens,
			Temperature:       temperature,
			Timeout:           timeout,
			RateLimiterConfig: rlCfg,
		}), nil

	case "litellm":
		model := protoConfig.Model
		if model == "" {
			model = serverConfig.LLM.LiteLLMModel
		}
		// Endpoint and API key are frequently injected via environment
		// variables (e.g. avmo-tera-cloud runtime pods set LITELLM_BASE_URL /
		// LITELLM_API_KEY) rather than the config file, and Viper's
		// AutomaticEnv does not bind nested secret keys that are absent from
		// the config. Fall back to the environment so agent-config-driven
		// providers get the same credentials as the primary LLM.
		endpoint := loomconfig.ExpandEnvPlaceholders(serverConfig.LLM.LiteLLMEndpoint)
		if endpoint == "" {
			endpoint = os.Getenv("LITELLM_ENDPOINT")
		}
		if endpoint == "" {
			endpoint = os.Getenv("LITELLM_BASE_URL")
		}
		apiKey := loomconfig.ExpandEnvPlaceholders(serverConfig.LLM.LiteLLMAPIKey)
		if apiKey == "" {
			apiKey = os.Getenv("LITELLM_API_KEY")
		}
		extraHeaders := make(map[string]string, len(serverConfig.LLM.LiteLLMExtraHeaders))
		for k, v := range serverConfig.LLM.LiteLLMExtraHeaders {
			extraHeaders[k] = loomconfig.ExpandEnvPlaceholders(v)
		}
		return litellm.NewClient(litellm.Config{
			Endpoint:          endpoint,
			APIKey:            apiKey,
			Model:             loomconfig.ExpandEnvPlaceholders(model),
			ExtraHeaders:      extraHeaders,
			MaxTokens:         maxTokens,
			Temperature:       temperature,
			Timeout:           timeout,
			RateLimiterConfig: rlCfg,
		}), nil

	default:
		return nil, fmt.Errorf("unsupported LLM provider: %s (supported: anthropic, bedrock, bedrock-mantle, ollama, openai, azure-openai, mistral, gemini, huggingface, litellm, vercel-ai-gateway)", protoConfig.Provider)
	}
}

// runtimeAgentLLMConfig is the server config the registry builds runtime-
// created and rebuilt agents' LLMs with. Their location settings keep the
// precedence the registry had before it used serve's builder (owner's
// decision, 2026-11-16): OLLAMA_ENDPOINT, AWS_REGION and AWS_PROFILE, when
// set, win over llm.ollama_endpoint, llm.bedrock_region and
// llm.bedrock_profile. Credentials keep config first, then env. It returns a
// copy; config is not modified.
func runtimeAgentLLMConfig(config *Config) *Config {
	cp := *config
	if v := os.Getenv("OLLAMA_ENDPOINT"); v != "" {
		cp.LLM.OllamaEndpoint = v
	}
	if v := os.Getenv("AWS_REGION"); v != "" {
		cp.LLM.BedrockRegion = v
	}
	if v := os.Getenv("AWS_PROFILE"); v != "" {
		cp.LLM.BedrockProfile = v
	}
	return &cp
}

// errMissingLLMKey is the build error for a provider with no credential, so a
// keyless client is never handed out: it would only fail with a 401 on its
// first call. A role LLM then falls back to the agent's main LLM (for
// providers that allow it), as on the registry's own construction path.
func errMissingLLMKey(provider, configKey, env string) error {
	return fmt.Errorf("%s API key not configured (set %s or %s)", provider, configKey, env)
}

// configOrEnv returns explicit (with ${VAR} placeholders expanded) when set,
// else the first non-empty of envs. It gives createLLMProviderFromProtoConfig
// the same env fallbacks the registry's construction path has, so an agent
// built through either path sees an env-only key.
func configOrEnv(explicit string, envs ...string) string {
	if v := loomconfig.ExpandEnvPlaceholders(explicit); v != "" {
		return v
	}
	for _, e := range envs {
		if v := os.Getenv(e); v != "" {
			return v
		}
	}
	return ""
}

// customLLMFallbackAllowed reports whether `looms serve` may run an agent role
// (the primary or any role LLM) on a substitute LLM when the provider the
// agent YAML declares for that role cannot be built. It is
// agent.LLMProviderAllowsFallback, the rule the registry applies too: false
// for bedrock-mantle and vercel-ai-gateway, true for every other provider.
func customLLMFallbackAllowed(provider string) bool {
	return agent.LLMProviderAllowsFallback(provider)
}

// resolveAgentRoleLLM returns the LLM an agent role runs on: the role's own
// llm block when it names a provider, otherwise def (the server default).
// When the role's provider cannot be built, it returns def for providers that
// allow a fallback (logged at warn) and an error for providers that do not
// (customLLMFallbackAllowed). The cold-start loop and the hot-reload callback
// both resolve through it, so the two paths cannot drift apart again.
func resolveAgentRoleLLM(roleCfg *loomv1.LLMConfig, def agent.LLMProvider, config *Config, logger *zap.Logger) (agent.LLMProvider, error) {
	if roleCfg == nil || roleCfg.Provider == "" {
		logger.Info("    Using server default LLM")
		return def, nil
	}
	logger.Info("    Agent has custom LLM configuration",
		zap.String("provider", roleCfg.Provider),
		zap.String("model", roleCfg.Model))
	custom, err := createLLMProviderFromProtoConfig(roleCfg, config, logger)
	if err != nil {
		if !customLLMFallbackAllowed(roleCfg.Provider) {
			return nil, fmt.Errorf("provider %s does not allow a fallback LLM: %w", roleCfg.Provider, err)
		}
		logger.Warn("    Failed to create custom LLM provider, using server default",
			zap.Error(err))
		return def, nil
	}
	logger.Info("    Using custom LLM",
		zap.String("provider", roleCfg.Provider),
		zap.String("model", roleCfg.Model))
	return custom, nil
}

// agentLLMSet is the LLMs a looms serve agent runs on. A role field is nil
// when the YAML declares no such role, or when the declared one failed to
// build and its provider allows falling back to the primary.
type agentLLMSet struct {
	primary, judge, orchestrator, classifier, compressor agent.LLMProvider
}

// roleLLMError names the role whose provider failed to build and allows no
// fallback.
type roleLLMError struct {
	role string
	cfg  *loomv1.LLMConfig
	err  error
}

func (e *roleLLMError) Error() string {
	return fmt.Sprintf("%s: provider %s does not allow a fallback LLM: %v", e.role, e.cfg.GetProvider(), e.err)
}

func (e *roleLLMError) Unwrap() error { return e.err }

// resolveAgentLLMs resolves an agent's primary and role LLMs (judge_llm,
// orchestrator_llm, classifier_llm, compressor_llm) for looms serve, at cold
// start and on hot reload alike: each role's own block when it names a
// provider, the server default for an unset primary, and a *roleLLMError when
// a role's provider cannot be built and allows no fallback
// (customLLMFallbackAllowed). judge_llm and orchestrator_llm were not built
// at all under serve before; YAML agents silently ran those roles on the
// primary.
func resolveAgentLLMs(cfg *loomv1.AgentConfig, def agent.LLMProvider, config *Config, logger *zap.Logger) (agentLLMSet, error) {
	var set agentLLMSet
	primary, err := resolveAgentRoleLLM(cfg.GetLlm(), def, config, logger)
	if err != nil {
		return set, fmt.Errorf("llm: %w", err)
	}
	set.primary = primary
	role := func(name string, rc *loomv1.LLMConfig) (agent.LLMProvider, error) {
		if rc == nil || rc.Provider == "" {
			return nil, nil
		}
		p, err := createLLMProviderFromProtoConfig(rc, config, logger)
		if err != nil {
			if !customLLMFallbackAllowed(rc.Provider) {
				return nil, &roleLLMError{role: name, cfg: rc, err: err}
			}
			logger.Warn("    Failed to create role LLM, the primary is used",
				zap.String("role", name), zap.String("provider", rc.Provider), zap.String("model", rc.Model), zap.Error(err))
			return nil, nil
		}
		logger.Info("    Role LLM configured",
			zap.String("role", name), zap.String("provider", rc.Provider), zap.String("model", rc.Model))
		return p, nil
	}
	for _, r := range []struct {
		name string
		cfg  *loomv1.LLMConfig
		dst  *agent.LLMProvider
	}{
		{"judge_llm", cfg.GetJudgeLlm(), &set.judge},
		{"orchestrator_llm", cfg.GetOrchestratorLlm(), &set.orchestrator},
		{"classifier_llm", cfg.GetClassifierLlm(), &set.classifier},
		{"compressor_llm", cfg.GetCompressorLlm(), &set.compressor},
	} {
		p, err := role(r.name, r.cfg)
		if err != nil {
			return set, err
		}
		*r.dst = p
	}
	return set, nil
}

// instrumented wraps each resolved LLM with tracing (when tracer is set) and
// returns the primary, the classifier (nil when none) and the agent options
// that install the role LLMs.
func (s agentLLMSet) instrumented(tracer observability.Tracer) (primary, classifier agent.LLMProvider, opts []agent.Option) {
	wrap := func(p agent.LLMProvider) agent.LLMProvider {
		if p == nil || tracer == nil {
			return p
		}
		return llm.NewInstrumentedProvider(p, tracer)
	}
	primary = wrap(s.primary)
	if j := wrap(s.judge); j != nil {
		opts = append(opts, agent.WithJudgeLLM(j))
	}
	if o := wrap(s.orchestrator); o != nil {
		opts = append(opts, agent.WithOrchestratorLLM(o))
	}
	if c := wrap(s.classifier); c != nil {
		classifier = c
		opts = append(opts, agent.WithClassifierLLM(c))
	}
	if c := wrap(s.compressor); c != nil {
		opts = append(opts, agent.WithCompressorLLM(c))
	}
	return primary, classifier, opts
}

// compressionThenBackend resolves an agent's memory_compression block and
// then opens its execution backend: the file that metadata backend_path
// names (relative to configDir), or the mock backend when none is named or
// the file fails to load. The `looms serve` start-up agent loop and the
// hot-reload callback call it; open is fabricfactory.LoadFromYAML there.
//
// The order is the contract. A block that does not resolve returns an error
// before anything is opened, so the caller that skips the agent or refuses
// the reload has no backend to close. Before, both callers opened the
// backend first and left it open. The profile is nil when the config has no
// block.
func compressionThenBackend(
	cfg *loomv1.AgentConfig,
	configDir string,
	open func(path string) (fabric.ExecutionBackend, error),
	logger *zap.Logger,
) (*agent.CompressionProfile, fabric.ExecutionBackend, error) {
	var profile *agent.CompressionProfile
	if mc := cfg.GetMemory().GetMemoryCompression(); mc != nil {
		resolved, err := agent.ResolveCompressionProfile(mc)
		if err != nil {
			return nil, nil, fmt.Errorf("memory_compression: %w", err)
		}
		profile = &resolved
	}

	backendPath := cfg.GetMetadata()["backend_path"]
	if backendPath == "" {
		return profile, &mockBackend{}, nil
	}
	// Resolve relative paths against $LOOM_DATA_DIR
	if !filepath.IsAbs(backendPath) {
		backendPath = filepath.Join(configDir, backendPath)
	}
	logger.Info("Loading agent backend",
		zap.String("agent", cfg.GetName()),
		zap.String("path", backendPath))
	backend, err := open(backendPath)
	if err != nil {
		logger.Warn("Failed to load agent backend; using the mock backend",
			zap.String("agent", cfg.GetName()),
			zap.String("path", backendPath),
			zap.Error(err))
		return profile, &mockBackend{}, nil
	}
	return profile, backend, nil
}

// skipAgentForUnbuildableLLM is called by the `looms serve` startup agent loop
// when customLLMFallbackAllowed refuses a fallback. It logs the refusal at error
// level, so the operator sees that the agent did not start, and closes the
// agent's execution backend, which the loop opened before it built the LLMs.
// The caller then skips the agent.
func skipAgentForUnbuildableLLM(logger *zap.Logger, agentName, role string, llmCfg *loomv1.LLMConfig, backend fabric.ExecutionBackend, buildErr error) {
	logger.Error("    Skipping agent: its LLM provider cannot be built and the provider does not allow a fallback LLM",
		zap.String("name", agentName),
		zap.String("role", role),
		zap.String("provider", llmCfg.GetProvider()),
		zap.String("model", llmCfg.GetModel()),
		zap.Error(buildErr))
	if backend == nil {
		return
	}
	if err := backend.Close(); err != nil {
		logger.Warn("    Failed to close backend of skipped agent",
			zap.String("name", agentName),
			zap.Error(err))
	}
}

// exportConfigToEnv exports certain config values as environment variables
// so that builtin tools can access them without requiring explicit parameters.
func exportConfigToEnv(cfg *Config) {
	// Export web search API keys if configured
	if cfg.Tools.WebSearch.BraveAPIKey != "" {
		// #nosec G104 -- os.Setenv rarely fails, and we can continue without it
		_ = os.Setenv("BRAVE_API_KEY", cfg.Tools.WebSearch.BraveAPIKey)
	}
	if cfg.Tools.WebSearch.TavilyAPIKey != "" {
		// #nosec G104 -- os.Setenv rarely fails, and we can continue without it
		_ = os.Setenv("TAVILY_API_KEY", cfg.Tools.WebSearch.TavilyAPIKey)
	}
	if cfg.Tools.WebSearch.SerpAPIKey != "" {
		// #nosec G104 -- os.Setenv rarely fails, and we can continue without it
		_ = os.Setenv("SERPAPI_KEY", cfg.Tools.WebSearch.SerpAPIKey)
	}
	// Safe mode for the file tools. Only set when asked: the env var is also
	// the direct switch for a library embedding, and writing "false" here
	// would override a caller that set it before start.
	if cfg.Tools.Permissions.SafeFiles {
		// #nosec G104 -- os.Setenv rarely fails, and we can continue without it
		_ = os.Setenv("LOOM_FILE_SAFE_MODE", "true")
	}
}

// buildServerAuthConfig converts the viper auth config into the server package's
// AuthConfig (decoupled from viper). "optional" mode maps to Required=false.
func buildServerAuthConfig(config *Config, logger *zap.Logger) server.AuthConfig {
	sb := config.Server.Auth.Supabase
	var secret []byte
	if sb.JWTSecret != "" {
		secret = []byte(sb.JWTSecret)
	}
	return server.AuthConfig{
		Required:    config.Server.Auth.Mode != "optional",
		HS256Secret: secret,
		JWKSURL:     sb.JWKSURL,
		Audience:    sb.Audience,
		Issuer:      sb.Issuer,
		Logger:      logger,
	}
}

func runServe(cmd *cobra.Command, args []string) {
	// Validate configuration
	if err := config.Validate(); err != nil {
		log.Fatalf("Configuration validation failed: %v", err)
	}

	artifacts.SetSessionMetadataEnabled(config.Artifacts.SessionMetadataEnabled)

	// LLM slot scheduler enablement must precede EVERY LLM client
	// construction: clients attach their CapacityObserver at build time,
	// and agents are loaded well before gRPC service registration.
	llmscheduler.SetEnabled(config.LLM.SchedulerEnabled)
	llmscheduler.SetDoorLimits(config.LLM.MaxActiveConversations, config.LLM.MaxDoorQueue)

	// Export config values to environment variables for tools
	exportConfigToEnv(config)

	// Create production logger (stack traces only for ERROR level)
	zapConfig := zap.NewProductionConfig()

	// Parse and set log level from config
	logLevel := zap.InfoLevel // default
	if config.Logging.Level != "" {
		if err := logLevel.UnmarshalText([]byte(config.Logging.Level)); err != nil {
			log.Printf("Invalid log level %q, using INFO: %v", config.Logging.Level, err)
		}
	}
	zapConfig.Level = zap.NewAtomicLevelAt(logLevel)

	// Configure log output file if specified
	if config.Logging.File != "" {
		zapConfig.OutputPaths = []string{config.Logging.File}
		zapConfig.ErrorOutputPaths = []string{config.Logging.File}
	}

	logger, err := zapConfig.Build(zap.AddStacktrace(zap.ErrorLevel))
	if err != nil {
		log.Fatalf("Failed to create logger: %v", err)
	}
	defer func() { _ = logger.Sync() }()

	// Replace the zap global so library packages that log via zap.L()
	// (Agent.emitSkillTasksAsync, skill required-tool warnings, task context
	// errors, etc.) reach the same sink as the structured server logger.
	// Without this, those diagnostics go to the default Nop and silently
	// disappear — which is what hid the original skill task emission wiring
	// gap during initial diagnosis.
	zap.ReplaceGlobals(logger)

	host := config.Server.bindHost()
	if !config.Server.Auth.Enabled {
		logger.Warn("Authentication disabled. Local single-user mode trusts callers on this machine", zap.String("host", host))
	} else if !isLoopbackHost(host) {
		logger.Warn("Listening beyond loopback with TLS and required JWT authentication", zap.String("host", host))
	}

	// The scheduler registry's logger must be installed BEFORE any agent or
	// LLM client is constructed: scopes are created lazily at client build
	// time, and Registry.SetLogger only affects schedulers created after the
	// call — installing it at gRPC registration (as before) left every
	// boot-created scope logging calibration events into a no-op.
	if config.LLM.SchedulerEnabled {
		llmscheduler.Default().SetLogger(logger)
	}

	logger.Info("Starting Loom Server", zap.String("version", rootCmd.Version), zap.String("commit", gitCommit))

	// Show actual config file used (not just the --config flag)
	configFileUsed := viper.ConfigFileUsed()
	if configFileUsed != "" {
		logger.Info("Config file loaded", zap.String("path", configFileUsed))
	} else {
		logger.Info("No config file found", zap.String("searched", "$LOOM_DATA_DIR/looms.yaml, ./looms.yaml, /etc/loom/looms.yaml"))
		logger.Info("Using defaults + environment variables")
	}

	// One database: fold the files older versions kept beside loom.db
	// (hitl.db, scheduler.db, loom.db.tools, observability.db) into it before
	// any store opens. A failed fold keeps the legacy files and is retried on
	// the next start; their rows are never deleted unverified.
	if config.Storage.Migration.AutoMigrate {
		var report strings.Builder
		folded, foldErr := config.consolidateLegacyStores(context.Background(), &report, sqlitestore.ConsolidateOptions{})
		if foldErr != nil {
			logger.Error("Failed to fold legacy database files into the main database; they are kept and the next start retries",
				zap.Error(foldErr), zap.String("report", report.String()))
		} else if len(folded) > 0 {
			logger.Info("Folded legacy database files into the main database",
				zap.String("database", config.resolveStoragePath()), zap.String("report", report.String()))
		}
	}

	// Create tracer based on mode
	var tracer observability.Tracer

	applyOTLPEnvOverride(&config.Observability, logger)

	observability.SetPreviewMaxChars(config.Observability.PreviewMaxChars)
	if config.Observability.Enabled {
		mode := config.Observability.Mode
		if mode == "" {
			// Derive mode from whichever endpoint is configured.
			// OTel takes priority so that otlp_endpoint alone activates otel mode
			// without requiring an explicit mode: otel in the config (matches
			// what Config.Validate() documents).
			if config.Observability.OTLPEndpoint != "" {
				mode = "otel"
			} else if config.Observability.HawkEndpoint != "" {
				mode = "service"
			} else {
				mode = "embedded"
			}
		}

		switch mode {
		case "embedded":
			storageType := config.Observability.StorageType
			if storageType == "" {
				storageType = "memory"
			}

			flushInterval := 30 * time.Second
			if config.Observability.FlushInterval != "" {
				if duration, err := time.ParseDuration(config.Observability.FlushInterval); err == nil {
					flushInterval = duration
				}
			}

			// Eval runs live in the main database (observability.sqlite_path is
			// folded into it); only an encrypted install keeps the separate file.
			obsSQLitePath := config.Observability.SQLitePath
			if storageType == "sqlite" {
				obsSQLitePath = config.storePath(obsSQLitePath)
			}
			logger.Info("Observability enabled with embedded storage",
				zap.String("storage_type", storageType),
				zap.String("sqlite_path", obsSQLitePath))
			embeddedTracer, err := observability.NewEmbeddedTracer(&observability.EmbeddedConfig{
				StorageType:   storageType,
				SQLitePath:    obsSQLitePath,
				FlushInterval: flushInterval,
				Logger:        logger,
			})
			if err != nil {
				logger.Warn("Failed to create embedded tracer, using no-op tracer", zap.Error(err))
				tracer = observability.NewNoOpTracer()
			} else {
				tracer = embeddedTracer
			}

		case "service":
			logger.Info("Observability enabled with service export",
				zap.String("provider", config.Observability.Provider),
				zap.String("endpoint", config.Observability.HawkEndpoint))

			hawkTracer, err := observability.NewHawkTracer(observability.HawkConfig{
				Endpoint: config.Observability.HawkEndpoint,
				APIKey:   config.Observability.HawkAPIKey,
			})
			if err != nil {
				logger.Warn("Failed to create Hawk tracer, using no-op tracer", zap.Error(err))
				tracer = observability.NewNoOpTracer()
			} else {
				tracer = hawkTracer
			}

		case "otel":
			logger.Info("Observability enabled with OTLP export",
				zap.String("endpoint", config.Observability.OTLPEndpoint))
			otelTracer, err := observability.NewOTelTracer(observability.OTelConfig{
				Endpoint:       config.Observability.OTLPEndpoint,
				Headers:        config.Observability.OTLPHeaders,
				Insecure:       config.Observability.OTLPInsecure,
				ServiceName:    otlpServiceName("looms"),
				ServiceVersion: rootCmd.Version,
				Privacy: observability.PrivacyConfig{
					RedactCredentials: true,
					RedactPII:         true,
				},
				SpanFilter: observability.SpanFilterConfig{
					IncludePrefixes: config.Observability.OTLPIncludeSpans,
				},
			})
			if err != nil {
				logger.Warn("Failed to create OTLP tracer, using no-op tracer", zap.Error(err))
				tracer = observability.NewNoOpTracer()
			} else {
				tracer = otelTracer
			}

		case "none":
			logger.Info("Observability disabled by mode=none")
			tracer = observability.NewNoOpTracer()

		default:
			logger.Warn("Unknown observability mode, using no-op tracer", zap.String("mode", mode))
			tracer = observability.NewNoOpTracer()
		}
	} else {
		logger.Info("Observability disabled (use --observability=true to enable)")
		tracer = observability.NewNoOpTracer()
	}
	// Every component below gets this one tracer. Wrapping it lets the
	// server's local trace store see every ended span, so GetTrace returns a
	// request's whole span tree; the configured backend still receives each
	// span once, unchanged. baseTracer keeps the unwrapped tracer for the
	// OTLP flush at shutdown.
	baseTracer := tracer
	tracer = observability.NewSinkTracer(tracer)

	// Create storage backend (unified store factory)
	storageCfg := config.BuildProtoStorageConfig()
	logger.Info("Storage backend configuration",
		zap.String("backend", config.Storage.Backend),
		zap.String("sqlite_path", config.resolveStoragePath()))
	storageBackend, err := backend.NewStorageBackend(context.Background(), storageCfg, tracer)
	if err != nil {
		logger.Fatal("Failed to create storage backend", zap.Error(err))
	}
	defer func() { _ = storageBackend.Close() }()

	// Run auto-migrations if configured
	if config.Storage.Migration.AutoMigrate {
		if err := storageBackend.Migrate(context.Background()); err != nil {
			logger.Fatal("Failed to run storage migrations", zap.Error(err))
		}
		logger.Info("Storage migrations completed")
	}

	// Extract individual stores from backend
	store := storageBackend.SessionStorage()

	// Durable execution log (opt-in, execution_log.enabled). Every agent built
	// below records it, so `loom sessions resume` can finish a turn a crash
	// interrupted. Enabled on a backend without support is a startup error,
	// not a silent no-op: resume would then refuse every turn.
	var executionLog eventlog.EventLogStore
	if config.ExecutionLog.Enabled {
		elp, ok := storageBackend.(backend.EventLogProvider)
		if !ok || elp.EventLogStore() == nil {
			logger.Fatal("execution_log.enabled is set, but the storage backend does not provide an execution log")
		}
		executionLog = elp.EventLogStore()
		logger.Info("Execution log enabled: agents record write-ahead events for crash resume")
	}

	// Native trajectory capture is independent of the crash recovery WAL.
	var trajectoryRecorder *eventlog.NativeRecorder
	if project := os.Getenv("LOOM_TRAJECTORY_CAPTURE_PROJECT"); project != "" {
		provider, ok := storageBackend.(backend.TrajectoryProvider)
		if !ok || !config.Server.Auth.Enabled || config.Server.Auth.Mode == "optional" {
			logger.Fatal("native trajectory capture requires supported storage and required JWT authentication")
		}
		trajectoryRecorder, err = eventlog.NewNativeRecorder(provider.TrajectoryStore(), project, os.Getenv("LOOM_TRAJECTORY_PROJECT_BINDINGS"))
		if err != nil {
			logger.Fatal("invalid native trajectory capture configuration", zap.Error(err))
		}
	}
	// Extract graph memory store if available (optional interface)
	var graphMemoryStore memory.GraphMemoryStore
	if gmp, ok := storageBackend.(backend.GraphMemoryProvider); ok {
		graphMemoryStore = gmp.GraphMemoryStore()
	}

	// Extract the typed-decision shadow store if available (optional
	// interface). Agents with a decision provider configured persist their
	// shadow comparisons here; `loom decision report` reads them.
	var decisionShadowStore decision.ShadowStore
	if dsp, ok := storageBackend.(backend.DecisionShadowProvider); ok {
		decisionShadowStore = dsp.DecisionShadowStore()
	}

	// Extract feed store if available (optional interface).
	var feedLedger *feed.Ledger
	if fp, ok := storageBackend.(backend.FeedProvider); ok {
		if fs := fp.FeedStore(); fs != nil {
			feedLedger = feed.NewLedger(fs)
		}
	}

	// Extract task store if available (optional interface)
	var taskManager *task.Manager
	var taskDecomposer *task.Decomposer
	if tsp, ok := storageBackend.(backend.TaskStoreProvider); ok {
		ts := tsp.TaskStore()
		if ts != nil {
			taskManager = task.NewManager(ts, nil, tracer, logger.Named("task"))
			taskDecomposer = task.NewDecomposer(taskManager, tracer, logger.Named("task.decompose"))
			// Wire graph memory for auto-creating memories on task completion.
			if graphMemoryStore != nil {
				taskManager.SetGraphMemory(graphMemoryStore)
			}
		}
	}

	logger.Info("Storage backend initialized",
		zap.String("backend", config.Storage.Backend),
		zap.Bool("graph_memory_available", graphMemoryStore != nil),
		zap.Bool("task_store_available", taskManager != nil))

	// Create memory embedder from config (optional).
	var memoryEmbedder memory.Embedder
	if config.Embedding.Enabled && graphMemoryStore != nil {
		switch config.Embedding.Provider {
		case "openai", "":
			apiKey := config.Embedding.APIKey
			if apiKey == "" {
				apiKey = config.LLM.OpenAIAPIKey
			}
			if apiKey == "" {
				apiKey = os.Getenv("OPENAI_API_KEY")
			}
			if apiKey != "" {
				model := config.Embedding.Model
				if model == "" {
					model = "text-embedding-3-small"
				}
				memoryEmbedder = embedding.NewOpenAIEmbedder(embedding.OpenAIConfig{
					APIKey:     apiKey,
					Model:      model,
					Dimensions: config.Embedding.Dimensions,
				})
				logger.Info("Memory embedder initialized",
					zap.String("provider", "openai"),
					zap.String("model", model))
			} else {
				logger.Warn("Embedding enabled but no OpenAI API key found (set embedding.api_key, llm.openai_api_key, or OPENAI_API_KEY)")
			}
		case vercelgateway.ProviderName, vercelgateway.ProviderAlias:
			emb, err := newVercelGatewayEmbedder(config)
			if err != nil {
				logger.Warn("Embedding enabled but the Vercel AI Gateway embedder cannot be built", zap.Error(err))
			} else {
				memoryEmbedder = emb
				logger.Info("Memory embedder initialized",
					zap.String("provider", vercelgateway.ProviderName),
					zap.String("model", emb.Model()))
			}
		default:
			logger.Warn("Unknown embedding provider", zap.String("provider", config.Embedding.Provider))
		}
	}

	// Initialize artifacts directory
	loomDataDir := loomconfig.GetLoomDataDir()
	artifactsDir := filepath.Join(loomDataDir, "artifacts")
	if err := os.MkdirAll(artifactsDir, 0750); err != nil {
		logger.Fatal("Failed to create artifacts directory", zap.Error(err))
	}
	logger.Info("Artifacts directory initialized", zap.String("path", artifactsDir))

	// Initialize scratchpad directory for agent notes and research
	scratchpadDir := filepath.Join(loomDataDir, "scratchpad")
	if err := os.MkdirAll(scratchpadDir, 0750); err != nil {
		logger.Fatal("Failed to create scratchpad directory", zap.Error(err))
	}
	logger.Info("Scratchpad directory initialized", zap.String("path", scratchpadDir))

	// Initialize the HITL (Human-in-the-Loop) request store. This row is
	// AUTHORIZATION state — it decides whether a held tool call executes — so it
	// must live in the configured storage backend: under Postgres that store is
	// tenant-scoped (user_id RLS), replicated with the rest of the data, and
	// inside the transactional/backup boundary. On SQLite it is the same
	// human_requests table in loom.db (shared with the CLI's hitl list/respond);
	// only an encrypted install keeps the standalone node-local hitl.db.
	// hitlStoreDesc travels to every log line that names where holds live, so
	// the operator's evidence always points at the store the server writes.
	var hitlStore shuttle.HumanRequestStore
	var hitlStoreDesc string
	if config.Storage.Backend == "postgres" {
		hitlStore = storageBackend.HumanRequestStore()
		hitlStoreDesc = "postgres (storage backend)"
		logger.Info("HITL request store initialized on the storage backend",
			zap.String("backend", config.Storage.Backend))
	} else if config.singleDatabase() {
		hitlStore = storageBackend.HumanRequestStore()
		hitlStoreDesc = config.resolveStoragePath()
		logger.Info("HITL request store initialized on the storage backend", zap.String("path", hitlStoreDesc))
	} else {
		hitlDBPath := config.hitlSQLitePath()
		sqliteHITL, err := shuttle.NewSQLiteHumanRequestStore(shuttle.SQLiteConfig{
			Path:   hitlDBPath,
			Tracer: tracer,
		})
		if err != nil {
			logger.Fatal("Failed to create HITL request store", zap.Error(err))
		}
		defer func() { _ = sqliteHITL.Close() }()
		hitlStore = sqliteHITL
		hitlStoreDesc = hitlDBPath
		logger.Info("HITL request store initialized", zap.String("path", hitlDBPath))
	}

	// Copy documentation from docs to loom data directory
	docsDestDir := filepath.Join(loomDataDir, "documentation")
	// Try to find the docs source directory (might be in current dir or parent dir)
	var docsSourceDir string
	possiblePaths := []string{
		"docs",
		filepath.Join("..", "docs"),
	}
	for _, path := range possiblePaths {
		if info, err := os.Stat(path); err == nil && info.IsDir() {
			docsSourceDir = path
			break
		}
	}

	if docsSourceDir != "" {
		// Copy the docs directory
		if err := copyDir(docsSourceDir, docsDestDir); err != nil {
			logger.Warn("Failed to copy documentation", zap.Error(err))
		} else {
			logger.Info("Documentation copied",
				zap.String("source", docsSourceDir),
				zap.String("dest", docsDestDir))
		}
	} else {
		logger.Warn("Documentation source not found, skipping copy")
	}

	// Copy examples directory to loom data directory
	examplesDestDir := filepath.Join(loomDataDir, "examples")
	// Try to find the examples source directory
	var examplesSourceDir string
	possibleExamplesPaths := []string{
		"examples",
		filepath.Join(".", "examples"),
		filepath.Join(filepath.Dir(os.Args[0]), "..", "examples"),
	}
	for _, path := range possibleExamplesPaths {
		if info, err := os.Stat(path); err == nil && info.IsDir() { // #nosec -- paths constructed from hardcoded filepath.Join patterns
			examplesSourceDir = path
			break
		}
	}

	if examplesSourceDir != "" {
		// Copy the examples directory
		if err := copyDir(examplesSourceDir, examplesDestDir); err != nil {
			logger.Warn("Failed to copy examples", zap.Error(err))
		} else {
			logger.Info("Examples copied",
				zap.String("source", examplesSourceDir),
				zap.String("dest", examplesDestDir))
		}
	} else {
		logger.Warn("Examples source not found, skipping copy")
	}

	skillsDir := filepath.Join(loomDataDir, "skills")
	if config.SkipEmbeddedAgents {
		logger.Info("Skipping embedded agent/skill installation (skip_embedded_agents=true)")
	} else {
		// Copy default weaver and guide agents + bundled skills to loom data directory
		// (skipped when skip_embedded_agents is set — e.g. runtime pods that serve only the deployed agent)
		agentsDir := filepath.Join(loomDataDir, "agents")
		weaverDestPath := filepath.Join(agentsDir, "weaver.yaml")
		if _, err := os.Stat(weaverDestPath); os.IsNotExist(err) {
			// Ensure agents directory exists
			if err := os.MkdirAll(agentsDir, 0750); err != nil {
				logger.Warn("Failed to create agents directory", zap.Error(err))
			}

			// Get weaver from embedded files
			weaverData := embedded.GetWeaver()
			logger.Info("Using embedded weaver.yaml")

			// Write to destination
			if err := os.WriteFile(weaverDestPath, weaverData, 0600); err != nil {
				logger.Warn("Failed to copy weaver.yaml to agents directory", zap.Error(err))
			} else {
				logger.Info("Weaver agent installed",
					zap.String("source", "embedded"),
					zap.String("dest", weaverDestPath),
					zap.Int("size", len(weaverData)))
			}
		} else {
			logger.Debug("Weaver agent already exists", zap.String("path", weaverDestPath))
		}

		// Copy default guide agent to loom data directory (if not exists)
		guideDestPath := filepath.Join(agentsDir, "guide.yaml")
		if _, err := os.Stat(guideDestPath); os.IsNotExist(err) {
			// Ensure agents directory exists
			if err := os.MkdirAll(agentsDir, 0750); err != nil {
				logger.Warn("Failed to create agents directory", zap.Error(err))
			}

			// Get guide from embedded files
			guideData := embedded.GetGuide()
			logger.Info("Using embedded guide.yaml")

			// Write to destination
			if err := os.WriteFile(guideDestPath, guideData, 0600); err != nil {
				logger.Warn("Failed to copy guide.yaml to agents directory", zap.Error(err))
			} else {
				logger.Info("Guide agent installed",
					zap.String("source", "embedded"),
					zap.String("dest", guideDestPath),
					zap.Int("size", len(guideData)))
			}
		} else {
			logger.Debug("Guide agent already exists", zap.String("path", guideDestPath))
		}

		// Deploy bundled weaver skills (if not exists). One block per skill so
		// users can delete an individual file to opt out without losing the
		// others.
		weaverBundledSkills := []struct {
			name string
			data []byte
		}{
			{name: "weaver-creation.yaml", data: embedded.GetWeaverCreationSkill()},
			{name: "weaver-presets.yaml", data: embedded.GetWeaverPresetsSkill()},
			{name: "weaver-templates.yaml", data: embedded.GetWeaverTemplatesSkill()},
			{name: "weaver-from-scratch.yaml", data: embedded.GetWeaverFromScratchSkill()},
		}
		for _, s := range weaverBundledSkills {
			path := filepath.Join(skillsDir, s.name)
			if _, err := os.Stat(path); os.IsNotExist(err) {
				if err := os.MkdirAll(skillsDir, 0750); err != nil {
					logger.Warn("Failed to create skills directory", zap.Error(err))
				}
				if err := os.WriteFile(path, s.data, 0600); err != nil {
					logger.Warn("Failed to deploy weaver skill",
						zap.String("name", s.name), zap.Error(err))
				} else {
					logger.Info("Weaver skill installed",
						zap.String("name", s.name),
						zap.String("dest", path),
						zap.Int("size", len(s.data)))
				}
			} else {
				logger.Debug("Weaver skill already exists",
					zap.String("name", s.name), zap.String("path", path))
			}
		}

		// Create agent guide in loom data directory (visible to agents)
		agentGuidePath := filepath.Join(loomDataDir, "START_HERE.md")
		if _, err := os.Stat(agentGuidePath); os.IsNotExist(err) {
			agentGuide := embedded.GetStartHere()
			if err := os.WriteFile(agentGuidePath, agentGuide, 0600); err != nil {
				logger.Warn("Failed to create agent guide", zap.Error(err))
			} else {
				logger.Info("Agent guide created", zap.String("path", agentGuidePath))
			}
		}
	} // end skip_embedded_agents else block

	// Get artifact store from storage backend
	artifactStore := storageBackend.ArtifactStore()
	logger.Info("Artifact store initialized")

	// Start artifact watcher for hot-reload
	var artifactWatcher *artifacts.Watcher
	if config.Artifacts.HotReload {
		artifactWatcher, err = artifacts.NewWatcher(artifactStore, artifacts.WatcherConfig{
			Enabled:    true,
			DebounceMs: 500,
			Logger:     logger,
			OnCreate: func(artifact *artifacts.Artifact, event string) {
				logger.Info("Artifact detected",
					zap.String("name", artifact.Name),
					zap.String("source", string(artifact.Source)),
					zap.String("content_type", artifact.ContentType))
			},
		})
		if err != nil {
			logger.Warn("Failed to create artifact watcher", zap.Error(err))
		} else {
			ctx := context.Background()
			go func() {
				if err := artifactWatcher.WithTracer(tracer).Start(ctx); err != nil {
					logger.Warn("Artifact watcher error", zap.Error(err))
				}
			}()
			logger.Info("Artifact hot-reload enabled", zap.String("directory", artifactsDir))
		}
	}

	// Note: We pass the store to agents, and each agent creates its own memory instance
	// to avoid sharing the system prompt function across agents.
	// (memory := agent.NewMemoryWithStore(store) would be shared)

	// Create LLM provider with rate limiting always enabled.
	// Rate limit parameters come from config.LLM.RateLimit (loom.yaml); zeros use provider defaults.
	llmProvider, err := createProviderWithRateLimit(config.LLM, logger)
	if err != nil {
		logger.Fatal("Failed to create LLM provider",
			zap.String("provider", config.LLM.Provider),
			zap.Error(err))
	}
	logger.Info("LLM provider created with rate limiting",
		zap.String("provider", config.LLM.Provider),
		zap.Float64("temperature", config.LLM.Temperature),
		zap.Int("max_tokens", config.LLM.MaxTokens),
		zap.Bool("rate_limit_disabled", config.LLM.RateLimit.Disabled))

	// Initialize MCP manager (always, to allow dynamic server addition via TUI/gRPC)
	var mcpManager *mcpManager
	logger.Info("Initializing MCP manager", zap.Int("configured_servers", len(config.MCP.Servers)))
	mcpManager, err = initializeMCPManager(config, logger)
	if err != nil {
		logger.Warn("Failed to initialize MCP manager", zap.Error(err))
		logger.Warn("Agents will not have access to MCP tools")
		mcpManager = nil // Ensure it's nil on failure
	} else {
		logger.Info("MCP manager initialized successfully", zap.Int("servers_started", len(config.MCP.Servers)))
	}

	// Create tool registry for dynamic tool discovery
	var toolRegistry *toolregistry.Registry
	{
		toolDBPath := config.Database.Path + ".tools"
		if config.Database.Path == "" {
			toolDBPath = filepath.Join(loomconfig.GetLoomDataDir(), "tools.db")
		}
		toolDBPath = config.storePath(toolDBPath)

		// Create builtin indexer
		builtinIndexer := toolregistry.NewBuiltinIndexer(tracer)

		// Create MCP indexer if MCP manager is available
		var indexers []toolregistry.Indexer
		indexers = append(indexers, builtinIndexer)
		// Search results only surface MCP tools whose server currently
		// exists; with no manager, no MCP tool is servable at all (#334).
		liveMCPServers := func() []string { return nil }
		if mcpManager != nil {
			mgr := mcpManager.GetManager()
			mcpIndexer := toolregistry.NewMCPIndexer(mgr, tracer)
			indexers = append(indexers, mcpIndexer)
			liveMCPServers = func() []string {
				return enabledMCPServerNames(mgr, logger)
			}
		}

		var err error
		toolRegistry, err = toolregistry.New(toolregistry.Config{
			DBPath:         toolDBPath,
			LLM:            llmProvider,
			Tracer:         tracer,
			Logger:         logger,
			Indexers:       indexers,
			LiveMCPServers: liveMCPServers,
		})
		if err != nil {
			logger.Warn("Failed to create tool registry", zap.Error(err))
		} else {
			// Index all tools
			ctx := context.Background()
			resp, err := toolRegistry.IndexAll(ctx)
			if err != nil {
				logger.Warn("Failed to index tools", zap.Error(err))
			} else {
				logger.Info("Tool registry initialized",
					zap.Int32("builtin_tools", resp.BuiltinCount),
					zap.Int32("mcp_tools", resp.McpCount),
					zap.Int32("total_tools", resp.TotalCount),
					zap.Int32("pruned_stale_tools", resp.PrunedCount),
					zap.Int64("duration_ms", resp.DurationMs))
			}
		}
	}

	// Create LLM provider factory for dynamic model switching
	providerFactory := factory.NewProviderFactory(factory.FactoryConfig{
		DefaultProvider: config.LLM.Provider,
		DefaultModel:    getDefaultModelForProvider(config),

		// Anthropic
		AnthropicAPIKey: config.LLM.AnthropicAPIKey,
		AnthropicModel:  config.LLM.AnthropicModel,

		// Bedrock
		BedrockRegion:          config.LLM.BedrockRegion,
		BedrockAccessKeyID:     config.LLM.BedrockAccessKeyID,
		BedrockSecretAccessKey: config.LLM.BedrockSecretAccessKey,
		BedrockSessionToken:    config.LLM.BedrockSessionToken,
		BedrockBearerToken:     config.LLM.BedrockBearerToken,
		BedrockProfile:         config.LLM.BedrockProfile,
		BedrockModelID:         config.LLM.BedrockModelID,

		// Bedrock Mantle (SigV4 credentials are the Bedrock fields above)
		BedrockMantleRegion:   mantleRegion(config.LLM),
		BedrockMantleEndpoint: config.LLM.BedrockMantleEndpoint,
		BedrockMantleAPIKey:   config.LLM.BedrockMantleAPIKey,
		BedrockMantleModel:    config.LLM.BedrockMantleModel,

		// Ollama
		OllamaEndpoint: config.LLM.OllamaEndpoint,
		OllamaModel:    config.LLM.OllamaModel,

		// OpenAI
		ChatGPTProfile: config.LLM.ChatGPTProfile,
		ChatGPTModel:   config.LLM.ChatGPTModel,
		OpenAIAPIKey:   config.LLM.OpenAIAPIKey,
		OpenAIModel:    config.LLM.OpenAIModel,

		// Azure OpenAI
		AzureOpenAIEndpoint:     config.LLM.AzureOpenAIEndpoint,
		AzureOpenAIDeploymentID: config.LLM.AzureOpenAIDeploymentID,
		AzureOpenAIAPIKey:       config.LLM.AzureOpenAIAPIKey,
		AzureOpenAIEntraToken:   config.LLM.AzureOpenAIEntraToken,

		// Mistral
		MistralAPIKey: config.LLM.MistralAPIKey,
		MistralModel:  config.LLM.MistralModel,

		// Gemini
		GeminiAPIKey: config.LLM.GeminiAPIKey,
		GeminiModel:  config.LLM.GeminiModel,

		// HuggingFace
		HuggingFaceToken: config.LLM.HuggingFaceToken,
		HuggingFaceModel: config.LLM.HuggingFaceModel,

		// LiteLLM
		LiteLLMEndpoint:     config.LLM.LiteLLMEndpoint,
		LiteLLMAPIKey:       config.LLM.LiteLLMAPIKey,
		LiteLLMModel:        config.LLM.LiteLLMModel,
		LiteLLMExtraHeaders: config.LLM.LiteLLMExtraHeaders,

		// Vercel AI Gateway (API key already resolved through the env chain)
		VercelGateway: vercelGatewayConfigFrom(config.LLM),

		// Common settings
		MaxTokens:       config.LLM.MaxTokens,
		Temperature:     config.LLM.Temperature,
		Timeout:         config.LLM.Timeout,
		TimeoutExplicit: config.LLM.Timeout != 0,
	})
	logger.Info("LLM provider factory created for dynamic model switching")

	// Create PromptRegistry (if configured)
	promptRegistry, err := createPromptRegistry(config, logger)
	if err != nil {
		logger.Fatal("Failed to create prompt registry", zap.Error(err))
	}
	if promptRegistry != nil {
		logger.Info("PromptRegistry created successfully")
	}

	// Create PermissionChecker (if configured)
	permissionChecker := createPermissionChecker(config, logger)

	// Build the admission chain: the name-level permission check folded in as the
	// first hook, then the library policies from tools.hooks. A malformed binding
	// aborts startup so a path is never left silently ungoverned (fail-closed).
	// An `ask` decision defers to the HITL store — the same SQLite store
	// contact_human uses — so a human resolves the approval out of band. Timeout
	// mirrors tools.permissions; the poll interval matches ContactHumanConfig (1s).
	// The ask hold window falls back to the resolver's default (300s) when no
	// tools.permissions block sets a timeout — a zero here would otherwise make
	// every ask binding deny instantly with "approval timed out".
	askTimeout := time.Duration(config.Tools.Permissions.TimeoutSeconds) * time.Second
	askResolver := shuttle.NewHITLAskResolver(
		hitlStore,
		askTimeout,
		time.Second,
		hitlNotifier(),
	)
	// Jailed shell mode (tools.shell_execute.mode: jailed): pin programs, run
	// the self-test, and install the runner before any agent registers
	// shell_execute. A failure aborts startup rather than fall back to bash.
	commandPolicy, err := setupShellJail(context.Background(), config, loomconfig.GetLoomDataDir(), logger)
	if err != nil {
		logger.Fatal("Failed to start the jailed shell", zap.Error(err))
	}

	admissionChain, err := createAdmissionChain(config, shuttle.ChainDeps{
		Perm:          permissionChecker,
		Ask:           askResolver,
		Custom:        shuttle.ProcessCustomHookRegistry(),
		CommandPolicy: commandPolicy,
	}, logger)
	if err != nil {
		logger.Fatal("Failed to build admission chain", zap.Error(err))
	}

	// run_lua wiring (tools.lua, off by default): one policy and one run gate
	// for the whole server, sized from the process memory limit. A malformed
	// tool pattern aborts startup, like a malformed hook binding.
	luaRT, err := newLuaRuntime(config.Tools.Lua, luaGuards{
		YOLO:          config.Tools.Permissions.YOLO,
		HookBindings:  len(config.Tools.Hooks.Bindings),
		ShellGoverned: scriptShellGoverned(config),
	}, luasandbox.ProcessMemoryLimit(), loomconfig.GetLoomDataDir(), logger)
	if err != nil {
		logger.Fatal("Invalid tools.lua configuration", zap.Error(err))
	}
	if luaRT != nil {
		for _, w := range luaRT.warnings {
			logger.Warn("tools.lua", zap.String("detail", w))
		}
		logger.Info("Lua scripts enabled (run_lua)",
			zap.Int("run_slots", luaRT.slots),
			zap.Int("runs_per_agent", luaRT.perKey),
			zap.Uint64("memory_bytes_per_run", luaRT.runMem),
			zap.Bool("save_enabled", luaRT.scripts.SaveEnabled),
			zap.Bool("publish_as_tool_enabled", luaRT.scripts.PublishEnabled))
		for _, loadErr := range luaRT.store.LoadErrors() {
			logger.Warn("Skipped a saved Lua script that could not be loaded", zap.Error(loadErr))
		}
	}

	// Initialize empty agents map - all agents loaded from $LOOM_DATA_DIR/agents/ via registry below
	agents := initializeAgentsMap()
	// Proto configs of the statically loaded agents, keyed like agents, so the
	// server can report them from GetAgent/ListAgents (SetAgentConfig below).
	staticAgentConfigs := make(map[string]*loomv1.AgentConfig)
	logger.Info("Agents will be loaded from $LOOM_DATA_DIR/agents/ directory via registry system")

	// Also load agents from $LOOM_DATA_DIR/agents/ directory (created by meta-agent)
	// Keep registry alive for hot-reload
	var registry *agent.Registry
	configDir := loomconfig.GetLoomDataDir()
	dbPath := config.Database.Path
	if dbPath == "" {
		dbPath = filepath.Join(configDir, "agents.db")
	}

	// Create registry to load meta-agent generated configs
	// MCPManager is required for agents that declare MCP tools in their config
	var mcpMgrForRegistry *manager.Manager
	if mcpManager != nil {
		mcpMgrForRegistry = mcpManager.GetManager()
	}
	registry, err = agent.NewRegistry(agent.RegistryConfig{
		ConfigDir:   configDir,
		DBPath:      dbPath,
		MCPManager:  mcpMgrForRegistry,
		LLMProvider: llmProvider,
		MaxTokens:   config.LLM.MaxTokens,
		// Agents created or rebuilt at runtime build their own LLM the way
		// the startup path does: server credentials and endpoints, then env.
		LLMProviderBuilder: func(c *loomv1.LLMConfig) (agent.LLMProvider, error) {
			return createLLMProviderFromProtoConfig(c, runtimeAgentLLMConfig(config), logger)
		},
		Logger:       logger,
		Tracer:       tracer,
		ToolRegistry: toolRegistry,
		SessionStore: store,
		// Governance travels to EVERY agent build path: the registry builds
		// agents at runtime-create and hot-reload, and an agent rebuilt without
		// the chain would silently become ungoverned (C-007).
		PermissionChecker:  permissionChecker,
		AdmissionChain:     admissionChain,
		RunLuaTool:         luaRT.registryOptions(),
		LuaScripts:         luaRT.scriptsRegistryOptions(),
		IdentityResolver:   postgres.UserIDFromContext,
		EventLogStore:      executionLog,
		TrajectoryRecorder: trajectoryRecorder,
	})
	if err != nil {
		logger.Warn("Failed to create agent registry", zap.Error(err))
	} else {
		// Agents the registry builds (workflow stages, RPC-created agents)
		// get the tools only the server can wire, as the agents loaded at
		// boot do. Installed before any agent is built.
		registry.SetServerToolFactory(serverToolFactory(registry, promptRegistry, logger, "agent_management (registry)"))
		ctx := context.Background()
		if err := registry.LoadAgents(ctx); err != nil {
			logger.Warn("Failed to load agents from registry", zap.Error(err))
		} else {
			// Get configs from registry
			configs := registry.ListConfigs()
			logger.Info("Found agents from $LOOM_DATA_DIR/agents/", zap.Int("count", len(configs)))

			// Create agents from loaded configs
			for _, cfg := range configs {
				cfg = agent.WithServerMaxTokens(cfg, config.LLM.MaxTokens)
				if _, exists := agents[cfg.Name]; exists {
					logger.Info("  Skipping agent (already loaded from looms.yaml)", zap.String("name", cfg.Name))
					continue
				}

				logger.Info("  Loading agent from registry",
					zap.String("name", cfg.Name),
					zap.Int("system_prompt_len", len(cfg.SystemPrompt)))

				// Resolve the memory_compression block, then load the backend
				// from backend_path if specified. A block that does not
				// resolve skips the agent; it must not run on defaults the
				// operator did not set. It is checked before the backend is
				// opened, so a skipped agent leaves no backend open.
				profile, backend, compressionErr := compressionThenBackend(cfg, configDir, fabricfactory.LoadFromYAML, logger)
				if compressionErr != nil {
					logger.Error("    Invalid memory_compression block; skipping agent",
						zap.String("agent", cfg.Name),
						zap.Error(compressionErr))
					continue
				}

				// Create memory instance for this agent
				// All agents share the global session store (sessions are isolated by agent_id)
				memory := agent.NewMemoryWithStore(store)

				// Configure memory compression if specified
				if profile != nil {
					memory.SetCompressionProfile(profile)
					logger.Info("    Compression profile configured",
						zap.String("profile", profile.Name),
						zap.Int("max_l1_tokens", profile.MaxL1Tokens),
						zap.Int("warning_threshold", profile.WarningThresholdPercent))
				}

				// Set context limits on memory if specified. The reservation
				// covers the request's real max_tokens (HLD §5.1 "usable") so
				// the relief marks stay below the provider's refusal line.
				if cfg.Llm != nil {
					if cfg.Llm.MaxContextTokens > 0 || cfg.Llm.ReservedOutputTokens > 0 {
						memory.SetContextLimits(
							int(cfg.Llm.MaxContextTokens),
							agent.EffectiveOutputReservation(
								cfg.Llm.Provider, cfg.Llm.Model,
								int(cfg.Llm.MaxTokens), int(cfg.Llm.ReservedOutputTokens),
								int(cfg.Llm.MaxContextTokens)))
					}
				}

				// Inject tracer into memory for observability
				memory.SetTracer(tracer)

				// Create agent from config
				agentOpts := []agent.Option{
					agent.WithName(cfg.Name),
					agent.WithTracer(tracer),
					agent.WithMemory(memory),
					// Note: SharedMemory added via registry.SetSharedMemory() after it's created
				}

				if cfg.Description != "" {
					agentOpts = append(agentOpts, agent.WithDescription(cfg.Description))
				}

				if cfg.SystemPrompt != "" {
					agentOpts = append(agentOpts, agent.WithSystemPrompt(cfg.SystemPrompt))
				}

				agentCfg := serveAgentConfig(cfg, config.Observability.Enabled)

				// Set PatternsDir from metadata or the server-level default.
				// Patterns are enabled by default (DefaultPatternConfig), so all agents
				// need a patterns directory to find filesystem patterns.
				if pd, ok := cfg.Metadata["patterns_dir"]; ok && pd != "" {
					agentCfg.PatternsDir = pd
				} else if config.PatternsDir != "" {
					agentCfg.PatternsDir = config.PatternsDir
				} else {
					agentCfg.PatternsDir = filepath.Join(loomconfig.GetLoomDataDir(), "patterns")
				}

				agentOpts = append(agentOpts, agent.WithConfig(agentCfg))

				// Wire graph memory SUBSYSTEM whenever a store is available and
				// the agent didn't explicitly disable it in YAML. The TOOL
				// surface is gated separately via WithoutBuiltinTool below —
				// tools.minimal/none never disables the extractor itself, so
				// background entity extraction keeps running (via compressor_llm
				// when declared) even when the tool is hidden from the LLM.

				// Decision layer: the agent resolves its configured decider
				// against its own LLMs after options apply; a nil config is
				// off. Same wiring as registry.buildAgent.
				agentOpts = append(agentOpts, agent.WithDecisionConfig(cfg.GetDecision(), decisionShadowStore))

				if graphMemoryStore != nil {
					gmCfg := cfg.Memory.GetGraphMemory()
					explicitlyDisabled := gmCfg != nil && !gmCfg.Enabled
					if !explicitlyDisabled {
						if gmCfg == nil {
							gmCfg = agent.DefaultGraphMemoryConfig()
						}
						agentOpts = append(agentOpts, agent.WithGraphMemoryStore(graphMemoryStore, gmCfg))
						if memoryEmbedder != nil {
							agentOpts = append(agentOpts, agent.WithEmbedder(memoryEmbedder))
						}
						logger.Info("    Graph memory subsystem enabled",
							zap.Int32("budget_percent", gmCfg.ContextBudgetPercent),
							zap.Bool("vector_search", memoryEmbedder != nil),
							zap.Bool("tool_surface", !toolsMinimalActive()))
					} else {
						logger.Info("    Graph memory explicitly disabled by agent YAML")
					}
				}

				// Wire task subsystem. The manager is always wired so skills-overhaul
				// task emission and the sticky-while-open-tasks checker work for every
				// agent. The per-agent memory.task_board.enabled flag gates only tool
				// surfacing (task_board builtin, kanban prompt, in-context summary);
				// the manager subsystem runs regardless. tools.minimal/none gates ONLY
				// the tool surface via WithoutBuiltinTool below — the task manager
				// keeps emitting and tracking tasks.
				if taskManager != nil {
					tbCfg := cfg.Memory.GetTaskBoard()
					if tbCfg == nil {
						tbCfg = &loomv1.TaskBoardConfig{Enabled: false}
					}
					agentOpts = append(agentOpts, agent.WithTaskBoard(taskManager, taskDecomposer, tbCfg))
					if tbCfg.Enabled {
						logger.Info("    Task board subsystem enabled",
							zap.Bool("tool_surface", !toolsMinimalActive()))
					}
				}

				// Add PermissionChecker if configured
				if permissionChecker != nil {
					agentOpts = append(agentOpts, agent.WithPermissionChecker(permissionChecker))
				}

				// Attach the admission chain and, unconditionally, the identity
				// resolver so AdmissionRequest.UserID is populated for every
				// deployment. A nil chain leaves tool execution a pass-through.
				agentOpts = append(agentOpts, agent.WithAdmissionHooks(admissionChain))
				agentOpts = append(agentOpts, agent.WithIdentityResolver(postgres.UserIDFromContext))
				agentOpts = append(agentOpts, agent.WithEventLog(executionLog), agent.WithTrajectoryRecorder(trajectoryRecorder))

				// Determine LLM provider for this agent
				// If agent has specific LLM config, use it; otherwise use server default
				// The agent's own llm and role LLMs (judge, orchestrator,
				// classifier, compressor), resolved by the same function as hot
				// reload. Role LLMs route auxiliary work to a separate provider,
				// critical when the primary is a single-slot local model. A role
				// whose provider allows no fallback skips the agent.
				agentLLMs, err := resolveAgentLLMs(cfg, llmProvider, config, logger)
				if err != nil {
					var re *roleLLMError
					if errors.As(err, &re) {
						skipAgentForUnbuildableLLM(logger, cfg.Name, re.role, re.cfg, backend, re.err)
					} else {
						skipAgentForUnbuildableLLM(logger, cfg.Name, "llm", cfg.Llm, backend, err)
					}
					continue
				}
				agentLLMProvider, staticClassifierLLM, roleOpts := agentLLMs.instrumented(tracer)
				agentOpts = append(agentOpts, roleOpts...)

				// Wire skills (orchestrator + Discovery + hierarchical router)
				// via the shared agent.BuildSkillsOptions helper. This is the
				// single source of truth used by both this static-YAML loader
				// and registry.buildAgent (dynamic gRPC-created agents). Must
				// run AFTER agentLLMProvider is finalized so the router can
				// fall back to it when no override/classifier is configured.
				if agentCfg.SkillsConfig != nil && agentCfg.SkillsConfig.Enabled {
					if registry != nil {
						agentOpts = append(agentOpts,
							registry.BuildSkillsOptions(agentCfg.SkillsConfig, staticClassifierLLM, agentLLMProvider, cfg.Name)...)
					} else {
						agentOpts = append(agentOpts,
							agent.BuildSkillsOptions(agent.SkillsWiringDeps{
								SkillsConfig:  agentCfg.SkillsConfig,
								ClassifierLLM: staticClassifierLLM,
								PrimaryLLM:    agentLLMProvider,
								AgentName:     cfg.Name,
								Tracer:        tracer,
								Logger:        logger,
							})...)
					}
				}

				ag := newServedAgent(cfg, backend, agentLLMProvider, agentOpts...)

				// Always register shell_execute and workspace for all agents,
				// unless tools.minimal=true (--minimal-tools) is set, in which
				// case the agent only sees what its YAML declares.
				if !toolsMinimalActive() && !cfg.GetTools().GetDisabled() {
					var shellTool shuttle.Tool
					if cfg.Name == "weaver" {
						weaverBaseDir := filepath.Join(loomDataDir, "examples", "reference")
						shellTool = builtin.NewShellExecuteTool(weaverBaseDir)
						logger.Info("    Auto-registered shell_execute tool (baseDir: LOOM_DATA_DIR/examples/reference)")
					} else {
						shellTool = builtin.NewShellExecuteTool("")
						logger.Info("    Auto-registered shell_execute tool")
					}
					ag.RegisterTool(shellTool)

					workspaceTool := builtin.NewWorkspaceTool(artifactStore)
					ag.RegisterTool(workspaceTool)
					logger.Info("    Auto-registered workspace tool")
				} else {
					logger.Info("    tools.minimal=true: skipping auto-registration of shell_execute and workspace")
				}

				// Register builtin tools declared in YAML. Shared with the
				// hot-reload path via registerYAMLBuiltinTools so the two
				// paths cannot drift.
				registerYAMLBuiltinTools(ag, cfg, registry, logger, "    ", "agent_management", promptRegistry)
				registerLuaTools(ag, cfg, luaRT, logger, "    ")

				// Register contact_human tool with the shared HITL store (if listed in builtin tools)
				if cfg.Tools != nil {
					for _, toolName := range cfg.Tools.Builtin {
						if toolName == "contact_human" {
							humanTool := shuttle.NewContactHumanTool(shuttle.ContactHumanConfig{
								Store:    hitlStore,
								Notifier: hitlNotifier(),
								Tracer:   tracer,
								Logger:   logger,
							})
							ag.RegisterTool(humanTool)
							logger.Info("    Auto-registered contact_human tool (shared HITL store)",
								zap.String("store", hitlStoreDesc))
							break
						}
					}
				}

				// Register MCP tools if specified and MCP manager available
				if cfg.Tools != nil && len(cfg.Tools.Mcp) > 0 && mcpManager != nil {
					registerYAMLMCPTools(context.Background(), ag, cfg.Tools.Mcp, mcpManager.GetManager(), logger, "    ")
				}

				// Register tool_search and enable dynamic tool registration if tool registry available.
				// Suppressed by tools.minimal=true so the LLM cannot discover or auto-load tools.
				if toolRegistry != nil && !toolsMinimalActive() {
					// Per-agent: the agent's decision layer (if any) travels
					// with its own SearchTool, never with the shared registry.
					searchTool := toolregistry.NewSearchTool(toolRegistry, ag.SearchToolOptions()...)
					// Hide tools the permission policy would refuse, so the model
					// never discovers (then calls) a disabled tool via tool_search.
					if permissionChecker != nil {
						searchTool.SetToolFilter(permissionChecker.Advertisable)
					}
					ag.RegisterTool(searchTool)
					logger.Info("    Registered tool_search for dynamic discovery")

					// Enable dynamic tool registration for discovered MCP tools
					var mcpMgrAdapter shuttle.MCPManager
					if mcpManager != nil {
						mcpMgrAdapter = toolregistry.NewShuttleMCPManager(mcpManager.GetManager())
					}
					ag.SetToolRegistryForDynamicDiscovery(toolRegistry, mcpMgrAdapter)
					logger.Info("    Enabled dynamic tool registration")
				}

				// Get agent GUID from registry
				var agentGUID string
				if registry != nil {
					if info, err := registry.GetAgentInfo(cfg.Name); err == nil {
						agentGUID = info.ID
						// Set stable GUID on agent object to override ephemeral UUID
						ag.SetID(agentGUID)
						logger.Info("    Agent loaded successfully",
							zap.String("name", cfg.Name),
							zap.String("id", agentGUID),
							zap.Int("tool_count", ag.ToolCount()))
					} else {
						logger.Warn("    Failed to get agent GUID from registry",
							zap.String("name", cfg.Name),
							zap.Error(err))
						agentGUID = ag.GetID() // Use agent's internal GUID as fallback
					}
				} else {
					agentGUID = ag.GetID() // Use agent's internal GUID if no registry
				}

				// Store agent with GUID as key for stable references
				agents[agentGUID] = ag
				staticAgentConfigs[agentGUID] = cfg
			}
		}
		// DO NOT close registry - keep it alive for hot-reload
	}

	logger.Info("Total agents loaded", zap.Int("count", len(agents)))

	// Create TLS manager if enabled
	var tlsManager *tls.Manager
	if config.Server.TLS.Enabled {
		logger.Info("TLS enabled", zap.String("mode", config.Server.TLS.Mode))

		// Convert config to proto format
		tlsConfig := &loomv1.TLSConfig{
			Enabled: true,
			Mode:    config.Server.TLS.Mode,
		}

		// Add mode-specific config
		switch config.Server.TLS.Mode {
		case "manual":
			tlsConfig.Manual = &loomv1.ManualTLSConfig{
				CertFile:          config.Server.TLS.Manual.CertFile,
				KeyFile:           config.Server.TLS.Manual.KeyFile,
				CaFile:            config.Server.TLS.Manual.CAFile,
				RequireClientCert: config.Server.TLS.Manual.RequireClientCert,
			}
			logger.Info("  Manual TLS configuration",
				zap.String("cert", config.Server.TLS.Manual.CertFile),
				zap.String("key", config.Server.TLS.Manual.KeyFile))

		case "letsencrypt":
			tlsConfig.Letsencrypt = &loomv1.LetsEncryptConfig{
				Domains:           config.Server.TLS.LetsEncrypt.Domains,
				Email:             config.Server.TLS.LetsEncrypt.Email,
				AcmeDirectoryUrl:  config.Server.TLS.LetsEncrypt.ACMEDirectoryURL,
				HttpChallengePort: int32(config.Server.TLS.LetsEncrypt.HTTPChallengePort),
				CacheDir:          config.Server.TLS.LetsEncrypt.CacheDir,
				AutoRenew:         config.Server.TLS.LetsEncrypt.AutoRenew,
				RenewBeforeDays:   int32(config.Server.TLS.LetsEncrypt.RenewBeforeDays),
				AcceptTos:         config.Server.TLS.LetsEncrypt.AcceptTOS,
			}
			logger.Info("  Let's Encrypt configuration",
				zap.Strings("domains", config.Server.TLS.LetsEncrypt.Domains),
				zap.String("email", config.Server.TLS.LetsEncrypt.Email),
				zap.String("acme", config.Server.TLS.LetsEncrypt.ACMEDirectoryURL))

		case "self-signed":
			tlsConfig.SelfSigned = &loomv1.SelfSignedConfig{
				Hostnames:    config.Server.TLS.SelfSigned.Hostnames,
				IpAddresses:  config.Server.TLS.SelfSigned.IPAddresses,
				ValidityDays: int32(config.Server.TLS.SelfSigned.ValidityDays),
				Organization: config.Server.TLS.SelfSigned.Organization,
			}
			logger.Info("  Self-signed configuration", zap.Strings("hostnames", config.Server.TLS.SelfSigned.Hostnames))
			if len(config.Server.TLS.SelfSigned.IPAddresses) > 0 {
				logger.Info("  IP addresses", zap.Strings("ips", config.Server.TLS.SelfSigned.IPAddresses))
			}

		default:
			logger.Fatal("Unsupported TLS mode",
				zap.String("mode", config.Server.TLS.Mode),
				zap.String("supported", "manual, letsencrypt, or self-signed"))
		}

		var err error
		tlsManager, err = tls.NewManager(tlsConfig)
		if err != nil {
			logger.Fatal("Failed to create TLS manager", zap.Error(err))
		}

		// Start TLS manager (background renewal, etc.)
		ctx := context.Background()
		if err := tlsManager.Start(ctx); err != nil {
			logger.Fatal("Failed to start TLS manager", zap.Error(err))
		}

		// Get TLS status
		status, err := tlsManager.Status(ctx)
		if err != nil {
			logger.Warn("Failed to get TLS status", zap.Error(err))
		} else if status.Certificate != nil {
			logger.Info("  Certificate issuer", zap.String("issuer", status.Certificate.Issuer))
			if len(status.Certificate.Domains) > 0 {
				logger.Info("  Certificate domains", zap.Strings("domains", status.Certificate.Domains))
			}
			expiresAt := time.Unix(status.Certificate.ExpiresAt, 0)
			logger.Info("  Certificate expires",
				zap.String("date", expiresAt.Format("2006-01-02")),
				zap.Int32("days_until_expiry", status.Certificate.DaysUntilExpiry))
		}
	} else {
		logger.Info("TLS disabled")
	}

	// Configure user ID interceptor for multi-tenancy
	userIDCfg := server.UserIDConfig{
		RequireUserID: true, // default: strict mode
		DefaultUserID: "",
		Logger:        logger,
	}
	if storageCfg.GetPostgres() != nil {
		pgCfg := storageCfg.GetPostgres()
		userIDCfg.RequireUserID = pgCfg.GetRequireUserId()
		userIDCfg.DefaultUserID = pgCfg.GetDefaultUserId()
	} else {
		// SQLite mode: single-tenant only.
		//
		// SQLite does not support Row Level Security (RLS), so multi-tenant
		// user isolation is not available. All sessions share a single
		// "default-user" identity. This means:
		//   - RequireUserID is forced to false (user ID headers are ignored)
		//   - All data is accessible to all callers
		//   - There is no per-user data isolation
		//
		// For multi-tenant deployments with per-user data isolation,
		// use the PostgreSQL storage backend which supports RLS.
		// See: docs/reference/sqlite-guidance.md (Multi-Tenancy Limitations)
		userIDCfg.RequireUserID = false
		userIDCfg.DefaultUserID = "default-user"
		logger.Warn("SQLite backend does not support user ID requirement; require_user_id ignored")
	}

	// Build the interceptor chain. When Supabase-JWT auth is enabled it runs
	// first and establishes the user identity from the token's subject; the
	// legacy user-id interceptor then defers to that identity (see extractUserID).
	// When auth is disabled, only the legacy interceptor runs (unchanged behavior).
	var hitlHTTPAuthenticator *server.Authenticator
	unaryInterceptors := make([]grpc.UnaryServerInterceptor, 0, 2)
	streamInterceptors := make([]grpc.StreamServerInterceptor, 0, 2)
	var trajectoryAuth *server.Authenticator
	if feedLedger != nil {
		unaryInterceptors = append(unaryInterceptors, server.FeedAuditInterceptor(feedLedger))
	}
	if config.Server.Auth.Enabled {
		authr, err := server.NewAuthenticator(context.Background(), buildServerAuthConfig(config, logger))
		if err != nil {
			logger.Fatal("failed to initialize Supabase-JWT authenticator", zap.Error(err))
		}
		hitlHTTPAuthenticator = authr
		trajectoryAuth = authr
		unaryInterceptors = append(unaryInterceptors, authr.UnaryServerInterceptor())
		streamInterceptors = append(streamInterceptors, authr.StreamServerInterceptor())
		logger.Info("Supabase-JWT authentication enabled",
			zap.String("mode", config.Server.Auth.Mode),
			zap.Bool("hs256", config.Server.Auth.Supabase.JWTSecret != ""),
			zap.Bool("jwks", config.Server.Auth.Supabase.JWKSURL != ""),
		)
	}
	unaryInterceptors = append(unaryInterceptors, server.UserIDUnaryInterceptor(userIDCfg))
	streamInterceptors = append(streamInterceptors, server.UserIDStreamInterceptor(userIDCfg))

	var trajectoryService *server.TrajectoryService
	if bindings := os.Getenv("LOOM_TRAJECTORY_PROJECT_BINDINGS"); bindings != "" {
		provider, ok := storageBackend.(backend.TrajectoryProvider)
		if !ok || trajectoryAuth == nil {
			logger.Fatal("trajectory archive requires supported storage and JWT authentication")
		}
		var err error
		trajectoryService, err = server.NewTrajectoryService(provider.TrajectoryStore(), trajectoryAuth, bindings)
		if err != nil {
			logger.Fatal("invalid trajectory project bindings", zap.Error(err))
		}
	}

	// Create gRPC server with optional TLS and the interceptor chain.
	var grpcServer *grpc.Server
	serverOpts := []grpc.ServerOption{
		grpc.ChainUnaryInterceptor(unaryInterceptors...),
		grpc.ChainStreamInterceptor(streamInterceptors...),
	}
	if trajectoryService != nil {
		serverOpts = append(serverOpts, grpc.MaxRecvMsgSize(16<<20), grpc.MaxSendMsgSize(16<<20))
	}
	if tlsManager != nil {
		creds := credentials.NewTLS(tlsManager.TLSConfig())
		serverOpts = append(serverOpts, grpc.Creds(creds))
		grpcServer = grpc.NewServer(serverOpts...)
		logger.Info("gRPC server TLS credentials applied")
	} else {
		grpcServer = grpc.NewServer(serverOpts...)
	}
	loomService := server.NewMultiAgentServer(agents, store)
	loomService.SetTrajectoryRecorder(trajectoryRecorder)
	for guid, cfg := range staticAgentConfigs {
		loomService.SetAgentConfig(guid, cfg)
	}
	// Authenticated deployments are multi-tenant: blank identities must not
	// act as session-ownership wildcards. Unauthenticated deployments keep
	// the explicit single-tenant compatibility mode.
	loomService.SetEnforceSessionOwnership(config.Server.Auth.Enabled)
	loomv1.RegisterLoomServiceServer(grpcServer, loomService)
	if trajectoryService != nil {
		loomv1.RegisterTrajectoryServiceServer(grpcServer, trajectoryService)
	}

	// LLM slot scheduler observability/admin surface (enablement and the
	// registry logger were both installed at startup, before any LLM client
	// construction).
	if config.LLM.SchedulerEnabled {
		logger.Info("LLM slot scheduler enabled")
	}
	loomv1.RegisterLLMSchedulerServiceServer(grpcServer, llmscheduler.NewService(llmscheduler.Default()))

	// Register TaskService for gRPC task management and TUI streaming.
	// Bus wired later via SetBus (two-phase init, bus not yet created).
	var taskService *server.TaskServiceImpl
	if taskManager != nil {
		taskService = server.NewTaskServiceImpl(taskManager, nil, logger)
		loomv1.RegisterTaskServiceServer(grpcServer, taskService)
		logger.Info("Task service registered")
	}

	// Durable traces: spans the GetTrace store admits are also written to the
	// Loom database (one pipeline), GetTrace reads it for traces no longer in
	// memory, and TraceStoreService lists them under the same owner rule.
	if tdp, ok := storageBackend.(backend.TraceDBProvider); ok {
		if tdb := tdp.TraceDB(); tdb != nil {
			loomService.SetTraceDB(tdb)
			defer loomService.CloseTraceDB()
			// Repair live traces older builds stored with no usage or owner.
			// The owner fix applies only where callers get a default user.
			if bf, ok := tdb.(interface {
				BackfillLiveTraces(context.Context, string) (int, error)
			}); ok {
				owner := ""
				if !userIDCfg.RequireUserID {
					owner = userIDCfg.DefaultUserID
					if owner == "" {
						owner = "default-user"
					}
				}
				if n, err := bf.BackfillLiveTraces(context.Background(), owner); err != nil {
					logger.Warn("Could not backfill live traces", zap.Error(err))
				} else if n > 0 {
					logger.Info("Backfilled live traces", zap.Int("traces", n))
				}
			}
			loomv1.RegisterTraceStoreServiceServer(grpcServer, server.NewTraceStoreService(loomService, tdb))
			logger.Info("Trace store service registered; traces are persisted in the Loom database")
		}
	}

	// Register WorkspaceService and NotesService: Loom Desktop's projects,
	// intents, work items, experiments, UI state and notes, kept in the Loom
	// database (SQLite backend). Clients reach that data only through these.
	if wsp, ok := storageBackend.(backend.WorkspaceStoreProvider); ok {
		if ws := wsp.WorkspaceStore(); ws != nil {
			workspaceService, notesService := server.NewWorkspaceServices(ws, logger.Named("workspace"))
			loomv1.RegisterWorkspaceServiceServer(grpcServer, workspaceService)
			loomv1.RegisterNotesServiceServer(grpcServer, notesService)
			logger.Info("Workspace and notes services registered")
		}
	}

	// Register FeedService for the durable project event log.
	if feedLedger != nil {
		feedService := server.NewFeedServiceImpl(feedLedger, logger)
		loomv1.RegisterFeedServiceServer(grpcServer, feedService)
		logger.Info("Feed service registered")
	}

	// Register GraphMemoryService for graph-backed episodic memory management.
	if graphMemoryStore != nil {
		graphMemoryServer := server.NewGraphMemoryServer(graphMemoryStore, logger)
		loomv1.RegisterGraphMemoryServiceServer(grpcServer, graphMemoryServer)
		logger.Info("Graph memory service registered")
	}

	// Register JudgeService for multi-judge LLM evaluation capabilities.
	judgeServer := server.NewJudgeServer(tracer, logger)
	loomv1.RegisterJudgeServiceServer(grpcServer, judgeServer)
	logger.Info("Judge service registered")

	// Register SkillsImportService — the gRPC surface for the skills
	// importer (BulkImportSkills streaming + AddSkill + ClassifySkill).
	// Peer service alongside MultiAgentServer per the "keep skills as
	// separate as possible" architectural decision.
	//
	// The classifier provider is read from LOOM_CLASSIFY_PROVIDER /
	// LOOM_CLASSIFY_MODEL plus the provider's standard creds (same env
	// vars the CLI's --classify flag uses). When unset, the server
	// boots without a classifier; classify=true requests fail with
	// FAILED_PRECONDITION rather than silently degrading.
	{
		var classifyLLM types.LLMProvider
		if cprov := os.Getenv("LOOM_CLASSIFY_PROVIDER"); cprov != "" {
			cmodel := os.Getenv("LOOM_CLASSIFY_MODEL")
			cfgFactory := factory.NewProviderFactory(factory.FactoryConfig{
				DefaultProvider: cprov,
				DefaultModel:    cmodel,
				Temperature:     0.0,
			})
			rawLLM, err := cfgFactory.CreateProvider(cprov, cmodel)
			if err != nil {
				logger.Warn("SkillsImportService: classify provider construction failed; classify=true requests will fail",
					zap.String("provider", cprov),
					zap.Error(err))
			} else if llm, ok := rawLLM.(types.LLMProvider); ok {
				classifyLLM = llm
				logger.Info("SkillsImportService: classify provider configured",
					zap.String("provider", cprov),
					zap.String("model", cmodel))
			}
		}

		// Read-only skills library shared with the importer service.
		// Same skills_dir every agent reads from.
		importLibOpts := []skills.LibraryOption{skills.WithSearchPaths(skillsDir)}
		if tracer != nil {
			importLibOpts = append(importLibOpts, skills.WithTracer(tracer))
		}
		importLib := skills.NewLibrary(importLibOpts...)

		// Persisted index store backed by the registry's SQLite DB.
		// Same store the per-agent routers SaveIndex into; reading
		// LatestIndex here gives the importer the live router's view.
		importStore := skillindex.NewSQLStore(registry.DB(), skillindex.DialectSQLite)

		importServer, err := server.NewSkillsImportServer(server.SkillsImportServerConfig{
			Registry:      registry,
			Store:         importStore,
			SkillLib:      importLib,
			DefaultOutDir: skillsDir,
			Classify:      classifyLLM,
			Tracer:        tracer,
			Logger:        logger,
		})
		if err != nil {
			logger.Error("SkillsImportService registration failed",
				zap.Error(err))
		} else {
			loomv1.RegisterSkillsImportServiceServer(grpcServer, importServer)
			logger.Info("SkillsImportService registered")
		}
	}

	// Register AdminService if the storage backend supports admin operations (PostgreSQL only).
	// SQLite backends do not provide multi-tenant admin and are silently skipped.
	if adminProvider, ok := storageBackend.(backend.AdminStorageProvider); ok {
		// Validate that the admin connection has appropriate privileges (e.g., BYPASSRLS).
		// This is a best-effort check; failures are logged but do not block startup.
		if err := adminProvider.ValidateAdminPermissions(context.Background()); err != nil {
			logger.Warn("Admin permission validation failed (admin may still work if RLS policies allow)",
				zap.Error(err),
			)
		}

		adminToken := os.Getenv("LOOM_ADMIN_TOKEN")
		if adminToken == "" {
			if !config.Server.InsecureAdmin {
				logger.Error("LOOM_ADMIN_TOKEN not set and server.insecure_admin is not enabled; skipping admin service registration. " +
					"Set LOOM_ADMIN_TOKEN or set server.insecure_admin=true in config to run admin endpoints without authentication")
			} else {
				logger.Warn("LOOM_ADMIN_TOKEN not set and insecure_admin is enabled; admin endpoints are unprotected")
				adminServer := server.NewAdminServer(adminProvider.AdminStorage(), adminToken)
				if adminServer != nil {
					loomv1.RegisterAdminServiceServer(grpcServer, adminServer)
					logger.Info("Admin service registered (PostgreSQL multi-tenant admin enabled, WARNING: no authentication)")
				}
			}
		} else {
			adminServer := server.NewAdminServer(adminProvider.AdminStorage(), adminToken)
			if adminServer != nil {
				loomv1.RegisterAdminServiceServer(grpcServer, adminServer)
				logger.Info("Admin service registered (PostgreSQL multi-tenant admin enabled)")
			}
		}
	} else {
		logger.Info("Admin service not registered (only available with PostgreSQL backend)")
	}

	// Set storage backend for health checks and migration RPCs
	loomService.SetStorageBackend(storageBackend)
	loomService.SetStorageBackendType(storageCfg.Backend)
	logger.Info("Storage backend configured on server for health checks and migration RPCs")

	// Set logger for server operations
	loomService.SetLogger(logger)

	// Honor WeaveRequest.occurred_at only when the operator opted in —
	// replay/import arrival times are rejected otherwise (see applyOccurredAt).
	loomService.SetAllowTimeOverride(config.Server.AllowTimeOverride)
	if config.Server.AllowTimeOverride {
		logger.Info("Arrival-time override enabled (server.allow_time_override): WeaveRequest.occurred_at will be honored")
	}

	// Honor WeaveRequest.replay_assistant_message only when the operator opted
	// in — generation-free replay writes caller-supplied assistant turns, so it
	// has its own switch, separate from allow_time_override (see
	// applyReplayAssistant).
	loomService.SetAllowAssistantOverride(config.Server.AllowAssistantOverride)
	if config.Server.AllowAssistantOverride {
		logger.Info("Assistant override enabled (server.allow_assistant_override): WeaveRequest.replay_assistant_message will be honored")
	}

	// Set provider factory for dynamic model switching
	loomService.SetProviderFactory(providerFactory)
	logger.Info("Provider factory configured on server for model switching")

	// Wire provider pool from config.
	// The pool is optional: only the two SetProviderPool calls are inherently
	// pool features. Everything else below runs regardless, so a
	// single-provider server still gets its eval store and judge (the
	// regression this hoisting fixes).
	providerPool, poolErr := buildProviderPool(config, providerFactory, logger)
	if poolErr != nil {
		logger.Warn("Failed to build provider pool from config; pool-based features will be unavailable",
			zap.String("reason", "provider pool configuration error; check LLM provider settings"),
			zap.Error(poolErr))
		providerPool = nil
	}
	if providerPool != nil {
		if pps, ok := interface{}(loomService).(providerPoolSetter); ok {
			pps.SetProviderPool(providerPool, config.ActiveProvider)
			logger.Info("Provider pool configured on server",
				zap.Int("providers", len(providerPool)),
				zap.String("active", config.ActiveProvider))
		}
		// Inject the pool into the agent registry so per-agent pool references resolve.
		if registry != nil {
			registry.SetProviderPool(providerPool)
			logger.Info("Provider pool injected into agent registry",
				zap.Int("providers", len(providerPool)))
		}
		// NOTE: the task-manager, graph-memory, tool-surface, eval-store, and
		// judge wiring all moved OUT of this pool-gated branch to the
		// unconditional blocks after it — they must run whenever their
		// subsystems exist, not only when a provider pool is configured.
	}

	// Inject server subsystems into the agent registry UNCONDITIONALLY (not gated
	// on a provider pool) so registry-built agents on a single-provider server
	// still receive the graph-memory store, task manager, and tool-surface
	// policy. See wireRegistrySubsystems for the regression this guards.
	if registry != nil {
		wireRegistrySubsystems(registry, taskManager, taskDecomposer,
			graphMemoryStore, memoryEmbedder, builtinToolsToSuppress(), decisionShadowStore, logger)
	}

	// Wire the eval store for ABTest result persistence — pool-independent.
	if ess, ok := interface{}(loomService).(evalStoreSetter); ok {
		evalDBPath := config.Database.Path
		if evalDBPath == "" {
			evalDBPath = "./evals.db"
		}
		if store, storeErr := evals.NewStore(evalDBPath); storeErr != nil {
			logger.Warn("Failed to create eval store; ABTest results will not be persisted",
				zap.Error(storeErr))
		} else {
			ess.SetEvalStore(store)
			logger.Info("Eval store configured for ABTest persistence", zap.String("path", evalDBPath))
		}
	}
	// Wire judgeServer into loomService so ABTest can resolve judge_id —
	// pool-independent: without a pool the server's default provider judges,
	// so single-provider servers get working evaluations too.
	judgeServer.SetProviderPool(providerPool, resolveJudgeFallback(providerPool, config.ActiveProvider, llmProvider))
	if jss, ok := interface{}(loomService).(judgeServerSetter); ok {
		jss.SetJudgeServer(judgeServer)
		logger.Info("Judge server wired into loom service for ABTest judge_id resolution")
	}

	// Set agent registry for workflow execution
	if registry != nil {
		loomService.SetAgentRegistry(registry)
		logger.Info("Agent registry configured on server for workflow execution")
	}

	// Wire task manager into server for persistent workflow tracking
	if taskManager != nil {
		loomService.SetTaskManager(taskManager)
		logger.Info("Task manager configured on server for workflow tracking")
	}

	// Set clarification timeouts from config
	if config.Server.Clarification.ChannelSendTimeoutMs > 0 {
		loomService.SetClarificationConfig(config.Server.Clarification.ChannelSendTimeoutMs)
		logger.Info("Clarification timeout configured",
			zap.Int("channel_send_timeout_ms", config.Server.Clarification.ChannelSendTimeoutMs))
	}

	// Set LLM concurrency limit. Bounds in-flight LLM calls across the whole
	// server: 1 fully serialises (recommended for a single local Ollama slot),
	// higher values allow parallelism for workflows with many subagents.
	llmConcurrency := config.LLM.ConcurrencyLimit
	if llmConcurrency < 1 {
		llmConcurrency = 2
	}
	loomService.SetLLMConcurrencyLimit(llmConcurrency)
	logger.Info("LLM concurrency limit configured", zap.Int("limit", llmConcurrency))

	// Set observability tracer for workflow and agent tracing
	if tracer != nil {
		loomService.SetTracer(tracer)
		logger.Info("Observability tracer configured on server for workflow tracing")
	}

	// Register embedded MCP UI apps for gRPC access (ListUIApps/GetUIApp RPCs)
	uiRegistry := apps.NewUIResourceRegistry()
	if err := apps.RegisterEmbeddedApps(uiRegistry); err != nil {
		logger.Error("Failed to register some embedded UI apps", zap.Error(err))
	}
	if uiRegistry.Count() > 0 {
		loomService.SetAppProvider(uiRegistry)
		logger.Info("UI apps registered for gRPC", zap.Int("count", uiRegistry.Count()))
	}

	// Saved Lua scripts over RPC (ListLuaScripts/GetLuaScript/SaveLuaScript/
	// DeleteLuaScript); left unset, they return FailedPrecondition.
	if luaRT != nil {
		loomService.SetLuaScriptStore(luaRT.store)
	}

	// Wire up the UI app compiler for dynamic app creation (CreateUIApp/UpdateUIApp RPCs)
	appCompiler, err := apps.NewCompiler()
	if err != nil {
		logger.Error("Failed to create UI app compiler", zap.Error(err))
	} else {
		loomService.SetAppCompiler(appCompiler)
		logger.Info("UI app compiler ready for dynamic app creation")
	}

	// Configure tri-modal communication (inter-agent messaging)
	logger.Info("Initializing tri-modal communication system")
	var (
		messageBus   *communication.MessageBus
		messageQueue *communication.MessageQueue
		sharedMemory *communication.SharedMemoryStore
	)
	{
		commConfig := communication.FactoryConfig{
			Store: communication.StoreConfig{
				Backend: config.Communication.Store.Backend,
				Path:    config.Communication.Store.Path,
			},
			GC: communication.GCConfig{
				Enabled:  config.Communication.GC.Enabled,
				Strategy: config.Communication.GC.Strategy,
				Interval: config.Communication.GC.Interval,
			},
			AutoPromote: communication.AutoPromoteConfigParams{
				Enabled:   config.Communication.AutoPromote.Enabled,
				Threshold: config.Communication.AutoPromote.Threshold,
			},
			Policies: communication.PoliciesConfig{
				AlwaysReference: config.Communication.Policies.AlwaysReference,
				AlwaysValue:     config.Communication.Policies.AlwaysValue,
			},
		}

		// Create reference store
		refStore, err := communication.NewReferenceStoreFromConfig(commConfig)
		if err != nil {
			logger.Fatal("Failed to create reference store", zap.Error(err))
		}

		// Create policy manager
		policyManager := communication.NewPolicyManagerFromConfig(commConfig)

		// Create tri-modal communication components
		// 1. Broadcast Bus for pub/sub
		messageBus = communication.NewMessageBus(refStore, policyManager, tracer, logger)
		logger.Info("Broadcast bus initialized")

		// Wire message bus into task manager for event publishing (two-phase init).
		if taskManager != nil {
			taskManager.SetBus(messageBus)
		}
		// Wire message bus into task service for streaming task updates to TUI.
		if taskService != nil {
			taskService.SetBus(messageBus)
		}

		// 2. Message Queue for point-to-point async messaging
		queuePath := config.Communication.Store.Path
		if queuePath == "" {
			queuePath = config.Database.Path // Fallback to main database
		}
		messageQueue, err = communication.NewMessageQueue(queuePath, tracer, logger)
		if err != nil {
			logger.Fatal("Failed to create message queue", zap.Error(err))
		}
		logger.Info("Message queue initialized", zap.String("path", queuePath))

		// Set agent validator to prevent messages being sent to non-existent agents
		if registry != nil {
			messageQueue.SetAgentValidator(func(agentID string) bool {
				return registry.GetConfig(agentID) != nil
			})
			logger.Info("Agent validator enabled for message queue")
		}

		// 3. Shared Memory for namespace-isolated data sharing
		sharedMemory, err = communication.NewSharedMemoryStore(tracer, logger)
		if err != nil {
			logger.Fatal("Failed to create shared memory communication", zap.Error(err))
		}
		logger.Info("Shared memory communication initialized")

		// Configure server with tri-modal system
		if err := loomService.ConfigureCommunication(messageBus, messageQueue, sharedMemory, refStore, policyManager, logger); err != nil {
			logger.Fatal("Failed to configure tri-modal communication", zap.Error(err))
		}

		logger.Info("Tri-modal communication system enabled",
			zap.String("backend", config.Communication.Store.Backend),
			zap.String("store_path", config.Communication.Store.Path),
			zap.Bool("auto_promote", config.Communication.AutoPromote.Enabled),
			zap.Int64("threshold_kb", config.Communication.AutoPromote.Threshold/1024),
			zap.Int("gc_interval_sec", config.Communication.GC.Interval))
	}

	// Get global SharedMemoryStore for tool results (different from communication SharedMemoryStore)
	// Configure with reasonable defaults: 500MB memory, compress >1MB objects, 1 hour TTL
	globalSharedMem := storage.GetGlobalSharedMemory(&storage.Config{
		MaxMemoryBytes:       500 * 1024 * 1024, // 500MB
		CompressionThreshold: 1 * 1024 * 1024,   // 1MB
		TTLSeconds:           3600,              // 1 hour
	})

	// Configure registry with SharedMemoryStore if it exists
	if registry != nil {
		registry.SetSharedMemory(globalSharedMem)
		logger.Info("SharedMemoryStore configured for agent registry")
	}

	// Inject SharedMemoryStore into already-loaded agents
	for name, ag := range agents {
		ag.SetSharedMemory(globalSharedMem)
		logger.Info("SharedMemoryStore injected into agent", zap.String("agent", name))
	}

	// Inject MCP manager into multi-agent server if available
	if mcpManager != nil {
		configPath := filepath.Join(loomconfig.GetLoomDataDir(), "looms.yaml")
		loomService.SetMCPManager(mcpManager.GetManager(), configPath, logger)
		logger.Info("MCP manager injected into multi-agent server")
	}

	// Inject tool registry into multi-agent server for dynamic tool discovery
	if toolRegistry != nil {
		loomService.SetToolRegistry(toolRegistry)
		logger.Info("Tool registry injected into multi-agent server - MCP tools will auto-index on add")
	}

	// Inject artifact store into multi-agent server
	loomService.SetArtifactStore(artifactStore)
	logger.Info("Artifact store injected into multi-agent server - gRPC endpoints enabled")

	// Initialize LearningAgent (self-improvement system)
	logger.Info("Initializing LearningAgent (self-improvement system)")
	var learningAgent *learning.LearningAgent
	var learningService *server.LearningService
	var patternTracker *learning.PatternEffectivenessTracker
	{
		// 1. Open database connection for learning agent
		learningDBPath := config.Database.Path
		if learningDBPath == "" {
			learningDBPath = filepath.Join(loomconfig.GetLoomDataDir(), "learning.db")
		}
		// busy_timeout rides in the DSN so every pooled connection waits on
		// lock contention instead of failing instantly with SQLITE_BUSY.
		learningDB, err := sql.Open("sqlite3", sqlitedriver.DSN(learningDBPath, sqlitedriver.Options{BusyTimeoutMS: 5000}))
		if err != nil {
			logger.Fatal("Failed to open database for learning agent", zap.Error(err))
		}
		defer func() { _ = learningDB.Close() }()

		// 2. Initialize self-improvement schema
		ctx := context.Background()
		if err := learning.InitSelfImprovementSchema(ctx, learningDB, tracer); err != nil {
			logger.Fatal("Failed to initialize self-improvement schema", zap.Error(err))
		}
		logger.Info("  Self-improvement schema initialized")

		// 3. Create metrics collector
		collector, err := learning.NewMetricsCollector(learningDBPath, tracer)
		if err != nil {
			logger.Fatal("Failed to create metrics collector", zap.Error(err))
		}
		defer func() { _ = collector.Close() }()
		logger.Info("  Metrics collector created")

		// 4. Create learning engine
		engine := learning.NewLearningEngine(collector, tracer)
		logger.Info("  Learning engine created")

		// 5. Create pattern effectiveness tracker (with MessageBus)
		tracker := learning.NewPatternEffectivenessTracker(
			learningDB,
			tracer,
			messageBus,
			1*time.Hour,   // windowSize
			5*time.Minute, // flushInterval
		)
		patternTracker = tracker // hoist for agent wiring below
		if err := tracker.Start(ctx); err != nil {
			logger.Fatal("Failed to start pattern effectiveness tracker", zap.Error(err))
		}
		logger.Info("  Pattern effectiveness tracker created and started")

		// 6. Create learning agent
		// Check for YAML config file first (declarative preferred)
		var learningConfig *loomv1.LearningAgentConfig
		if config.Learning.ConfigPath != "" {
			// Load from explicit config path
			loadedConfig, warnings, err := learning.LoadLearningAgentConfig(config.Learning.ConfigPath)
			if err != nil {
				logger.Fatal("Failed to load learning agent config", zap.String("path", config.Learning.ConfigPath), zap.Error(err))
			}
			learningConfig = loadedConfig
			for _, w := range warnings {
				logger.Warn("Learning agent config warning", zap.String("warning", w))
			}
			logger.Info("  Loaded LearningAgentConfig from YAML", zap.String("path", config.Learning.ConfigPath))
		} else if config.Learning.ConfigDir != "" {
			// Try to load from config directory
			configs, err := learning.LoadLearningAgentConfigs(config.Learning.ConfigDir)
			if err != nil {
				logger.Warn("Failed to load learning agent configs from directory", zap.String("dir", config.Learning.ConfigDir), zap.Error(err))
			} else if len(configs) > 0 {
				learningConfig = configs[0] // Use first config found
				logger.Info("  Loaded LearningAgentConfig from directory",
					zap.String("dir", config.Learning.ConfigDir),
					zap.String("name", learningConfig.Name),
					zap.Int("total_configs", len(configs)))
			}
		}

		// Create learning agent from config or inline settings
		if learningConfig != nil {
			// Use declarative YAML config
			learningAgent, err = learning.NewLearningAgentFromConfig(
				learningDB,
				tracer,
				engine,
				tracker,
				learningConfig,
			)
			if err != nil {
				logger.Fatal("Failed to create learning agent from config", zap.Error(err))
			}
			logger.Info("  LearningAgent created from declarative config",
				zap.String("name", learningConfig.Name),
				zap.String("autonomy", learningConfig.AutonomyLevel.String()),
				zap.String("analysis_interval", learningConfig.AnalysisInterval),
				zap.Strings("domains", learningConfig.Domains))
		} else {
			// Fall back to inline config from looms.yaml
			autonomyLevel := learning.AutonomyManual
			switch config.Learning.AutonomyLevel {
			case "human_approval":
				autonomyLevel = learning.AutonomyHumanApproval
			case "full":
				autonomyLevel = learning.AutonomyFull
			}

			analysisInterval := 1 * time.Hour
			if config.Learning.AnalysisInterval != "" {
				if parsed, err := time.ParseDuration(config.Learning.AnalysisInterval); err == nil {
					analysisInterval = parsed
				}
			}

			learningAgent, err = learning.NewLearningAgent(
				learningDB,
				tracer,
				engine,
				tracker,
				autonomyLevel,
				analysisInterval,
			)
			if err != nil {
				logger.Fatal("Failed to create learning agent", zap.Error(err))
			}
			logger.Info("  LearningAgent created from inline config",
				zap.String("autonomy", config.Learning.AutonomyLevel),
				zap.Duration("analysis_interval", analysisInterval))
		}

		// 7. Create gRPC service wrapper
		learningService = server.NewLearningService(learningAgent)
		logger.Info("  LearningService wrapper created")

		// 8. Register with gRPC server
		loomv1.RegisterLearningAgentServiceServer(grpcServer, learningService)
		logger.Info("  LearningAgentService registered with gRPC")

		// 9. Start autonomous analysis loop
		if err := learningAgent.Start(ctx); err != nil {
			logger.Fatal("Failed to start learning agent", zap.Error(err))
		}
		logger.Info("  LearningAgent analysis loop started")
	}
	logger.Info("LearningAgent initialization complete")

	// Wire pattern effectiveness tracker into the multi-agent server.
	// This wires the tracker into all existing agents' orchestrators and ensures
	// any agent added later (via hot-reload or CreateAgent RPC) also gets it.
	if patternTracker != nil {
		loomService.SetPatternTracker(patternTracker)
		logger.Info("Pattern effectiveness tracking enabled for all agents",
			zap.Int("agents", len(agents)))
	}

	// Initialize workflow scheduler
	var workflowScheduler *scheduler.Scheduler
	if config.Scheduler.Enabled {
		logger.Info("Initializing workflow scheduler")

		ctx := context.Background()

		workflowDir := config.Scheduler.WorkflowDir
		if workflowDir == "" {
			workflowDir = filepath.Join(loomconfig.GetLoomDataDir(), "workflows")
		}

		schedulerDBPath := config.Scheduler.DBPath
		if schedulerDBPath == "" {
			schedulerDBPath = filepath.Join(loomconfig.GetLoomDataDir(), "scheduler.db")
		}
		schedulerDBPath = config.storePath(schedulerDBPath)

		// Create orchestrator for workflow execution
		workflowOrchestrator := orchestration.NewOrchestrator(orchestration.Config{
			Registry:     registry,
			Tracer:       tracer,
			Logger:       logger,
			MessageBus:   messageBus,
			SharedMemory: sharedMemory,
			TaskManager:  taskManager, // persistent workflow tracking (nil = disabled)
		})

		// Create and start scheduler
		var err error
		workflowScheduler, err = scheduler.NewScheduler(ctx, scheduler.Config{
			WorkflowDir:  workflowDir,
			DBPath:       schedulerDBPath,
			Orchestrator: workflowOrchestrator,
			Registry:     registry,
			Tracer:       tracer,
			Logger:       logger,
			HotReload:    config.Scheduler.HotReload,
		})
		if err != nil {
			logger.Fatal("Failed to create workflow scheduler", zap.Error(err))
		}

		if err := workflowScheduler.Start(ctx); err != nil {
			logger.Fatal("Failed to start workflow scheduler", zap.Error(err))
		}

		logger.Info("Workflow scheduler started",
			zap.String("workflow_dir", workflowDir),
			zap.Bool("hot_reload", config.Scheduler.HotReload))

		// Register shutdown handler
		defer func() {
			shutdownCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			if err := workflowScheduler.Stop(shutdownCtx); err != nil {
				logger.Error("Scheduler shutdown error", zap.Error(err))
			}
		}()

		// Wire scheduler to multi-agent server for RPC access
		loomService.ConfigureScheduler(workflowScheduler)
		logger.Info("Scheduler configured on server for RPC access")
	}
	logger.Info("Workflow scheduler initialization complete")

	// Always set server config so GetServerConfig RPC returns network info.
	// The TUI "Browse Apps" command uses Network.HttpAddress to build app URLs.
	{
		grpcAddr := net.JoinHostPort(host, strconv.Itoa(config.Server.Port))
		httpAddr := ""
		httpEnabled := config.Server.HTTPPort > 0
		if httpEnabled {
			httpAddr = net.JoinHostPort(host, strconv.Itoa(config.Server.HTTPPort))
		}
		loomService.SetServerConfig(&loomv1.ServerConfig{
			Name: "looms",
			Network: &loomv1.NetworkConfig{
				GrpcAddress: grpcAddr,
				HttpAddress: httpAddr,
				HttpEnabled: httpEnabled,
			},
		})
	}

	// Configure TLS if enabled
	if tlsManager != nil {
		// Build TLS proto config
		tlsProtoConfig := &loomv1.TLSConfig{
			Enabled: true,
			Mode:    config.Server.TLS.Mode,
		}

		// Add mode-specific TLS config
		switch config.Server.TLS.Mode {
		case "manual":
			tlsProtoConfig.Manual = &loomv1.ManualTLSConfig{
				CertFile:          config.Server.TLS.Manual.CertFile,
				KeyFile:           config.Server.TLS.Manual.KeyFile,
				CaFile:            config.Server.TLS.Manual.CAFile,
				RequireClientCert: config.Server.TLS.Manual.RequireClientCert,
			}
		case "letsencrypt":
			tlsProtoConfig.Letsencrypt = &loomv1.LetsEncryptConfig{
				Domains:           config.Server.TLS.LetsEncrypt.Domains,
				Email:             config.Server.TLS.LetsEncrypt.Email,
				AcmeDirectoryUrl:  config.Server.TLS.LetsEncrypt.ACMEDirectoryURL,
				HttpChallengePort: int32(config.Server.TLS.LetsEncrypt.HTTPChallengePort),
				CacheDir:          config.Server.TLS.LetsEncrypt.CacheDir,
				AutoRenew:         config.Server.TLS.LetsEncrypt.AutoRenew,
				RenewBeforeDays:   int32(config.Server.TLS.LetsEncrypt.RenewBeforeDays),
				AcceptTos:         config.Server.TLS.LetsEncrypt.AcceptTOS,
			}
		case "self-signed":
			tlsProtoConfig.SelfSigned = &loomv1.SelfSignedConfig{
				Hostnames:    config.Server.TLS.SelfSigned.Hostnames,
				IpAddresses:  config.Server.TLS.SelfSigned.IPAddresses,
				ValidityDays: int32(config.Server.TLS.SelfSigned.ValidityDays),
				Organization: config.Server.TLS.SelfSigned.Organization,
			}
		}

		loomService.ConfigureTLS(tlsManager, &loomv1.ServerConfig{
			Tls: tlsProtoConfig,
		})
	}

	// Configure shared memory if enabled
	if config.SharedMemory.Enabled {
		storageConfig := &storage.Config{
			MaxMemoryBytes:       config.SharedMemory.MaxMemoryBytes,
			CompressionThreshold: config.SharedMemory.CompressionThreshold,
			TTLSeconds:           config.SharedMemory.TTLSeconds,
		}

		// Configure disk overflow if enabled
		if config.SharedMemory.DiskOverflow {
			overflow, err := storage.NewDiskOverflowManager(&storage.DiskOverflowConfig{
				CachePath:   config.SharedMemory.DiskCachePath,
				MaxDiskSize: config.SharedMemory.MaxDiskBytes,
				TTLSeconds:  config.SharedMemory.TTLSeconds,
			})
			if err != nil {
				logger.Warn("Failed to create disk overflow manager", zap.Error(err))
			} else {
				storageConfig.OverflowHandler = overflow
			}
		}

		if err := loomService.ConfigureSharedMemory(storageConfig); err != nil {
			logger.Fatal("Failed to configure shared memory", zap.Error(err))
		}

		stats := loomService.SharedMemoryStore().Stats()
		logger.Info("Shared memory enabled",
			zap.Int64("max_mb", config.SharedMemory.MaxMemoryBytes/(1024*1024)),
			zap.Int64("threshold_kb", config.SharedMemory.ThresholdBytes/1024),
			zap.Int64("compression_mb", config.SharedMemory.CompressionThreshold/(1024*1024)))
		if config.SharedMemory.DiskOverflow {
			logger.Info("Disk overflow enabled",
				zap.String("path", config.SharedMemory.DiskCachePath),
				zap.Int64("max_gb", config.SharedMemory.MaxDiskBytes/(1024*1024*1024)))
		}
		_ = stats // For future metrics logging
	}

	// Register communication tools with all loaded agents
	// This ensures agents loaded from YAML configs get pub/sub tools.
	// tools.none=true skips this so a stripped-down local agent only sees
	// what its YAML declares.
	if !toolsNoneActive() {
		logger.Info("Registering communication tools with loaded agents...")
		for agentID, ag := range agents {
			commTools := builtin.CommunicationTools(messageQueue, messageBus, sharedMemory, agentID)
			ag.RegisterTools(commTools...)
			logger.Info("  Communication tools registered",
				zap.String("agent", agentID),
				zap.Int("num_tools", len(commTools)))
		}
	} else {
		logger.Info("Communication tools suppressed by tools.none")
	}

	// Register UI app tools with all loaded agents using lazy disclosure:
	// tools are only promoted into the active tool set when ContainsUIIntent fires.
	// tools.none=true skips this for the same reason as communication tools.
	if appCompiler != nil && uiRegistry != nil && !toolsNoneActive() {
		logger.Info("Registering UI app tools for lazy disclosure with loaded agents...")
		for agentID, ag := range agents {
			uiAppTools := server.UIAppTools(appCompiler, uiRegistry)
			ag.RegisterLazyTools(uiAppTools, server.ContainsUIIntent)
			logger.Info("  UI app tools registered for lazy disclosure",
				zap.String("agent", agentID),
				zap.Int("num_tools", len(uiAppTools)))
		}
	} else if toolsNoneActive() {
		logger.Info("UI app tools suppressed by tools.none")
	}

	// Enable reflection if configured
	if config.Server.EnableReflection {
		reflection.Register(grpcServer)
		logger.Info("gRPC reflection enabled")
	}

	// Start hot-reload watchers for pattern libraries
	ctx := context.Background()
	if err := loomService.StartHotReload(ctx, nil); err != nil {
		logger.Warn("Failed to start hot-reload", zap.Error(err))
		// Continue anyway - hot-reload is not critical for server startup
	}

	// Start agent config hot-reload watcher
	if registry != nil {
		// Set reload callback to update running agents
		registry.SetReloadCallback(func(name string, guid string, agentConfig *loomv1.AgentConfig) error {
			agentConfig = agent.WithServerMaxTokens(agentConfig, config.LLM.MaxTokens)
			logger.Info("Reloading agent in server",
				zap.String("agent", name),
				zap.String("guid", guid))

			// Resolve the memory_compression block, then load the backend
			// from backend_path if specified. A block that does not resolve
			// fails the reload: the running agent keeps its old config
			// rather than switching to the defaults. It is checked before
			// the backend is opened, so a refused reload leaves no backend
			// open.
			profile, backend, err := compressionThenBackend(agentConfig, configDir, fabricfactory.LoadFromYAML, logger)
			if err != nil {
				logger.Error("  Invalid memory_compression block; reload refused",
					zap.String("agent", name),
					zap.Error(err))
				return fmt.Errorf("agent %s: %w", name, err)
			}

			cfg := serveAgentConfig(agentConfig, config.Observability.Enabled)

			// Set PatternsDir from metadata or the server-level default.
			if pd, ok := agentConfig.Metadata["patterns_dir"]; ok && pd != "" {
				cfg.PatternsDir = pd
			} else if config.PatternsDir != "" {
				cfg.PatternsDir = config.PatternsDir
			} else {
				cfg.PatternsDir = filepath.Join(loomconfig.GetLoomDataDir(), "patterns")
			}

			// Create memory instance for this agent
			memory := agent.NewMemoryWithStore(store)

			// Configure memory compression if specified
			if profile != nil {
				memory.SetCompressionProfile(profile)
				logger.Info("  Compression profile configured",
					zap.String("profile", profile.Name),
					zap.Int("max_l1_tokens", profile.MaxL1Tokens),
					zap.Int("warning_threshold", profile.WarningThresholdPercent))
			}

			// Set context limits on memory if specified. The reservation
			// covers the request's real max_tokens (HLD §5.1 "usable") so the
			// relief marks stay below the provider's refusal line.
			if agentConfig.Llm != nil {
				if agentConfig.Llm.MaxContextTokens > 0 || agentConfig.Llm.ReservedOutputTokens > 0 {
					memory.SetContextLimits(
						int(agentConfig.Llm.MaxContextTokens),
						agent.EffectiveOutputReservation(
							agentConfig.Llm.Provider, agentConfig.Llm.Model,
							int(agentConfig.Llm.MaxTokens), int(agentConfig.Llm.ReservedOutputTokens),
							int(agentConfig.Llm.MaxContextTokens)))
				}
			}

			// Inject tracer into memory for observability
			memory.SetTracer(tracer)

			// Create agent options
			agentOpts := []agent.Option{
				agent.WithTracer(tracer),
				agent.WithMemory(memory),
				agent.WithSharedMemory(globalSharedMem), // Use global storage SharedMemoryStore, not communication one
				agent.WithConfig(cfg),
			}

			// Wire graph memory SUBSYSTEM (mirrors the static-loader path).
			// tools.minimal/none never disables the extractor; tool surfacing
			// is gated separately via WithoutBuiltinTool below.

			// Decision layer, as at startup (hot-reload path).
			agentOpts = append(agentOpts, agent.WithDecisionConfig(agentConfig.GetDecision(), decisionShadowStore))

			if graphMemoryStore != nil {
				gmCfg := agentConfig.GetMemory().GetGraphMemory()
				explicitlyDisabled := gmCfg != nil && !gmCfg.Enabled
				if !explicitlyDisabled {
					if gmCfg == nil {
						gmCfg = agent.DefaultGraphMemoryConfig()
					}
					agentOpts = append(agentOpts, agent.WithGraphMemoryStore(graphMemoryStore, gmCfg))
					if memoryEmbedder != nil {
						agentOpts = append(agentOpts, agent.WithEmbedder(memoryEmbedder))
					}
					logger.Info("    Graph memory subsystem enabled (hot-reload)",
						zap.Int32("budget_percent", gmCfg.ContextBudgetPercent),
						zap.Bool("vector_search", memoryEmbedder != nil),
						zap.Bool("tool_surface", !toolsMinimalActive()))
				} else {
					logger.Info("    Graph memory explicitly disabled by agent YAML (hot-reload)")
				}
			}

			// Wire task subsystem. Manager always wired (skills emission
			// unconditional); per-agent flag gates only tool surfacing.
			// tools.minimal/none gates ONLY the tool surface via
			// WithoutBuiltinTool below — the manager keeps emitting/tracking.
			if taskManager != nil {
				tbCfg := agentConfig.GetMemory().GetTaskBoard()
				if tbCfg == nil {
					tbCfg = &loomv1.TaskBoardConfig{Enabled: false}
				}
				agentOpts = append(agentOpts, agent.WithTaskBoard(taskManager, taskDecomposer, tbCfg))
				if tbCfg.Enabled {
					logger.Info("    Task board subsystem enabled (hot-reload)",
						zap.Bool("tool_surface", !toolsMinimalActive()))
				}
			}

			// Add PermissionChecker if configured
			if permissionChecker != nil {
				agentOpts = append(agentOpts, agent.WithPermissionChecker(permissionChecker))
			}

			// Attach the admission chain and, unconditionally, the identity
			// resolver so AdmissionRequest.UserID is populated for every
			// deployment. A nil chain leaves tool execution a pass-through.
			agentOpts = append(agentOpts, agent.WithAdmissionHooks(admissionChain))
			agentOpts = append(agentOpts, agent.WithIdentityResolver(postgres.UserIDFromContext))
			agentOpts = append(agentOpts, agent.WithEventLog(executionLog), agent.WithTrajectoryRecorder(trajectoryRecorder))

			// The agent's own llm and role LLMs, resolved exactly as on the
			// cold-start path. This used to rebuild every reloaded agent on the
			// server default LLM, dropping a per-agent provider (and a gateway's
			// routing policy) on the first edit. A provider that refuses a
			// fallback refuses the reload; the running agent stays as it was,
			// and the backend opened for the new one is closed.
			reloadLLMs, err := resolveAgentLLMs(agentConfig, llmProvider, config, logger)
			if err != nil {
				if backend != nil {
					if cerr := backend.Close(); cerr != nil {
						logger.Warn("    Failed to close backend of refused reload", zap.String("agent", name), zap.Error(cerr))
					}
				}
				return fmt.Errorf("agent %s: %w", name, err)
			}
			// instrumented wraps local copies: reassigning the captured server
			// default here added one more tracing layer on every reload.
			reloadLLM, reloadClassifierLLM, roleOpts := reloadLLMs.instrumented(tracer)
			agentOpts = append(agentOpts, roleOpts...)

			// Wire skills (orchestrator + Discovery + hierarchical router) via
			// the shared BuildSkillsOptions helper, matching the cold-start path.
			if cfg.SkillsConfig != nil && cfg.SkillsConfig.Enabled {
				if registry != nil {
					agentOpts = append(agentOpts,
						registry.BuildSkillsOptions(cfg.SkillsConfig, reloadClassifierLLM, reloadLLM, agentConfig.Name)...)
				} else {
					agentOpts = append(agentOpts,
						agent.BuildSkillsOptions(agent.SkillsWiringDeps{
							SkillsConfig:  cfg.SkillsConfig,
							ClassifierLLM: reloadClassifierLLM,
							PrimaryLLM:    reloadLLM,
							AgentName:     agentConfig.Name,
							Tracer:        tracer,
							Logger:        logger,
						})...)
				}
			}

			// Create new agent
			newAgent := agent.NewAgent(backend, reloadLLM, agentOpts...)

			// Wire pattern effectiveness tracker for metrics collection
			if patternTracker != nil {
				newAgent.SetPatternTracker(patternTracker)
			}

			// Set stable GUID from registry if provided
			// This ensures the agent maintains the same ID across hot-reloads
			if guid != "" {
				newAgent.SetID(guid)
				logger.Debug("  Set stable GUID on agent", zap.String("guid", guid))
			}

			// Always register shell_execute and workspace for all agents,
			// unless tools.minimal=true (--minimal-tools) is set, in which
			// case the agent only sees what its YAML declares.
			if !toolsMinimalActive() && !agentConfig.GetTools().GetDisabled() {
				var shellTool shuttle.Tool
				if agentConfig.Name == "weaver" {
					weaverBaseDir := filepath.Join(loomDataDir, "examples", "reference")
					shellTool = builtin.NewShellExecuteTool(weaverBaseDir)
					logger.Info("  Auto-registered shell_execute tool (baseDir: LOOM_DATA_DIR/examples/reference)")
				} else {
					shellTool = builtin.NewShellExecuteTool("")
					logger.Info("  Auto-registered shell_execute tool")
				}
				newAgent.RegisterTool(shellTool)

				workspaceTool := builtin.NewWorkspaceTool(artifactStore)
				newAgent.RegisterTool(workspaceTool)
				logger.Info("  Auto-registered workspace tool")
			} else {
				logger.Info("  tools.minimal=true: skipping auto-registration of shell_execute and workspace")
			}

			// Register builtin tools declared in YAML. Shared with the
			// cold-start path via registerYAMLBuiltinTools so the two paths
			// cannot drift — this previously short-circuited unconditionally
			// on toolName=="shell_execute" and silently dropped YAML-declared
			// shell_execute on hot reload under tools.minimal/none.
			registerYAMLBuiltinTools(newAgent, agentConfig, registry, logger, "  ", "agent_management (reload)", promptRegistry)
			registerLuaTools(newAgent, agentConfig, luaRT, logger, "  ")

			// Register contact_human tool with shared HITL store (if listed in builtin tools)
			if agentConfig.Tools != nil {
				for _, toolName := range agentConfig.Tools.Builtin {
					if toolName == "contact_human" {
						humanTool := shuttle.NewContactHumanTool(shuttle.ContactHumanConfig{
							Store:    hitlStore,
							Notifier: hitlNotifier(),
							Tracer:   tracer,
							Logger:   logger,
						})
						newAgent.RegisterTool(humanTool)
						logger.Info("  Auto-registered contact_human tool (shared HITL store)",
							zap.String("store", hitlStoreDesc))
						break
					}
				}
			}

			// Register MCP tools if specified and MCP manager available
			if agentConfig.Tools != nil && len(agentConfig.Tools.Mcp) > 0 && mcpManager != nil {
				registerYAMLMCPTools(context.Background(), newAgent, agentConfig.Tools.Mcp, mcpManager.GetManager(), logger, "  ")
			}

			// Register tool_search and enable dynamic tool registration if tool registry available.
			// Suppressed by tools.minimal=true so the LLM cannot discover or auto-load tools.
			if toolRegistry != nil && !toolsMinimalActive() {
				// Per-agent decision layer, as at startup.
				searchTool := toolregistry.NewSearchTool(toolRegistry, newAgent.SearchToolOptions()...)
				if permissionChecker != nil {
					searchTool.SetToolFilter(permissionChecker.Advertisable)
				}
				newAgent.RegisterTool(searchTool)
				logger.Info("  Registered tool_search for dynamic discovery")

				// Enable dynamic tool registration for discovered MCP tools
				var mcpMgrAdapter shuttle.MCPManager
				if mcpManager != nil {
					mcpMgrAdapter = toolregistry.NewShuttleMCPManager(mcpManager.GetManager())
				}
				newAgent.SetToolRegistryForDynamicDiscovery(toolRegistry, mcpMgrAdapter)
				logger.Info("  Enabled dynamic tool registration")
			}

			// Register UI app tools for hot-reloaded agents using lazy disclosure
			if appCompiler != nil && uiRegistry != nil && !toolsNoneActive() {
				uiAppTools := server.UIAppTools(appCompiler, uiRegistry)
				newAgent.RegisterLazyTools(uiAppTools, server.ContainsUIIntent)
				logger.Info("  UI app tools registered for lazy disclosure", zap.Int("num_tools", len(uiAppTools)))
			}

			// Check if agent already exists in server (by GUID)
			existingAgents := loomService.GetAgentIDs()
			agentExists := false
			// Use GUID for comparison (agents map is keyed by GUID now)
			agentGUIDToUse := guid
			if agentGUIDToUse == "" {
				// Fallback to agent's internal GUID if not provided
				agentGUIDToUse = newAgent.GetID()
			}
			for _, id := range existingAgents {
				if id == agentGUIDToUse {
					agentExists = true
					break
				}
			}

			// Add or update agent in server (using GUID)
			if agentExists {
				// Hot-reload: update existing agent
				if err := loomService.UpdateAgent(agentGUIDToUse, newAgent); err != nil {
					return fmt.Errorf("failed to update agent in server: %w", err)
				}
				loomService.SetAgentConfig(agentGUIDToUse, agentConfig)
				logger.Info("  Agent reloaded in server successfully",
					zap.String("agent", name),
					zap.String("guid", agentGUIDToUse))
			} else {
				// New agent from metaagent: add to server
				loomService.AddAgent(agentGUIDToUse, newAgent)
				loomService.SetAgentConfig(agentGUIDToUse, agentConfig)
				logger.Info("  Agent added to server successfully",
					zap.String("agent", name),
					zap.String("guid", agentGUIDToUse))
			}

			return nil
		})

		go func() {
			watchCtx, watchCancel := context.WithCancel(context.Background())
			defer watchCancel()

			if err := registry.WatchConfigs(watchCtx); err != nil {
				logger.Warn("Agent config watcher stopped", zap.Error(err))
			}
		}()
		logger.Info("Agent config hot-reload enabled (watching $LOOM_DATA_DIR/agents/ and $LOOM_DATA_DIR/workflows/)")
	}

	// --- Preflight health check: validate all LLM providers before accepting connections ---
	// Providers are deduplicated across agents and checked concurrently, so startup time is
	// O(slowest_provider) rather than O(agents × latency). Critical for large deployments.
	logger.Info("Running LLM provider preflight health check...",
		zap.Int("agents", len(agents)))
	{
		// Log all configured providers before pinging them
		for agentID, ag := range agents {
			agentName := ag.GetName()
			if agentName == "" {
				agentName = agentID
			}
			for role, llmProv := range ag.GetAllRoleLLMs() {
				logger.Info("LLM provider configured",
					zap.String("agent", agentName),
					zap.String("role", llmRoleDisplayName(role)),
					zap.String("provider", llmProv.Name()),
					zap.String("model", llmProv.Model()))
			}
		}

		preflightCtx, preflightCancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer preflightCancel()

		failures, err := server.CheckProviders(preflightCtx, agents)
		if err != nil {
			logger.Fatal("LLM provider preflight check failed", zap.Error(err))
		}
		failedAgents := server.AgentsFailingPreflight(failures)
		switch {
		case len(failures) == 0:
			logger.Info("All LLM provider preflight checks passed",
				zap.Int("agents_checked", len(agents)))
		case len(failedAgents) == len(agents):
			// Nothing could serve a request: most likely the server's own
			// credentials or default model are wrong.
			logger.Fatal("LLM provider preflight check failed",
				zap.Error(server.ValidateProviders(preflightCtx, agents)))
		default:
			// One agent's bad model must not take the others down. Remove the
			// failing agents from the server; fixing an agent's YAML re-adds
			// it through hot reload.
			for _, f := range failures {
				logger.Error("LLM provider preflight check failed; disabling the agents that use it",
					zap.String("provider", f.Provider),
					zap.Strings("agents", f.AgentIDs),
					zap.Error(f.Err))
			}
			for _, id := range failedAgents {
				name, serverID := id, id
				if ag, ok := agents[id]; ok {
					if ag.GetName() != "" {
						name = ag.GetName()
					}
					if ag.GetID() != "" {
						serverID = ag.GetID() // the server keys agents by their GUID
					}
				}
				if rmErr := loomService.RemoveAgent(serverID); rmErr != nil {
					logger.Warn("Failed to disable agent", zap.String("agent", name), zap.Error(rmErr))
					continue
				}
				logger.Error("Agent disabled until its LLM config is fixed",
					zap.String("agent", name), zap.String("id", id))
			}
			logger.Info("LLM provider preflight checks passed for the other agents",
				zap.Int("agents_serving", len(agents)-len(failedAgents)),
				zap.Int("agents_disabled", len(failedAgents)))
		}
	}

	// Start server
	addr := net.JoinHostPort(host, strconv.Itoa(config.Server.Port))
	lis, err := net.Listen("tcp", addr)
	if err != nil {
		logger.Fatal("Failed to listen", zap.String("address", addr), zap.Error(err))
	}

	// Print animated logo
	fmt.Println()
	fmt.Println(components.StaticColored("v" + rootCmd.Version))
	fmt.Println()
	logger.Info("Server listening", zap.String("address", addr))

	// Start HTTP server with SSE support (if enabled)
	var httpSrv *server.HTTPServer
	if config.Server.HTTPPort > 0 {
		httpAddr := net.JoinHostPort(host, strconv.Itoa(config.Server.HTTPPort))

		// Convert config CORS settings to server CORS config
		corsConfig := server.CORSConfig{
			Enabled:          config.Server.CORS.Enabled,
			AllowedOrigins:   config.Server.CORS.AllowedOrigins,
			AllowedMethods:   config.Server.CORS.AllowedMethods,
			AllowedHeaders:   config.Server.CORS.AllowedHeaders,
			ExposedHeaders:   config.Server.CORS.ExposedHeaders,
			AllowCredentials: config.Server.CORS.AllowCredentials,
			MaxAge:           config.Server.CORS.MaxAge,
		}

		// Validate CORS configuration
		if corsConfig.Enabled {
			hasWildcard := false
			for _, origin := range corsConfig.AllowedOrigins {
				if origin == "*" {
					hasWildcard = true
					break
				}
			}

			// Security validation: wildcard + credentials is invalid
			if hasWildcard && corsConfig.AllowCredentials {
				logger.Fatal("CORS configuration error: cannot use wildcard origins with allow_credentials=true",
					zap.Strings("allowed_origins", corsConfig.AllowedOrigins),
					zap.Bool("allow_credentials", corsConfig.AllowCredentials))
			}

			// Security warning for production
			if hasWildcard {
				logger.Warn("CORS configured with wildcard origins - this is INSECURE for production!",
					zap.String("recommendation", "Set server.cors.allowed_origins to specific domains in production"))
			} else {
				logger.Info("CORS enabled with restricted origins",
					zap.Strings("allowed_origins", corsConfig.AllowedOrigins))
			}
		}

		httpSrv = server.NewHTTPServerWithCORS(loomService, httpAddr, addr, logger, corsConfig)
		// The SSE weave stream bypasses the gRPC interceptors; give it the same
		// default identity, so its sessions and traces belong to the same user.
		if !userIDCfg.RequireUserID {
			def := userIDCfg.DefaultUserID
			if def == "" {
				def = "default-user"
			}
			httpSrv.SetDefaultUserID(def)
		}
		if trajectoryService != nil {
			httpSrv.EnableTrajectories()
		}
		// The SSE weave stream reaches the service directly and bypasses the
		// gRPC interceptor chain, so give it the same authenticator (nil when
		// auth is disabled keeps the legacy behavior).
		httpSrv.SetAuthenticator(trajectoryAuth)

		// Wire the shared HITL stored-request store so held approvals can be
		// answered over HTTP (POST /v1/human-requests/{id}:respond) — the
		// same store `looms hitl` and contact_human share.
		if hitlStore != nil {
			httpSrv.SetHumanRequestStore(hitlStore)
		}
		// This handler bypasses gRPC interceptors. PostgreSQL holds require
		// the verified JWT identity to enforce RLS; a shared operator token
		// MUST NOT bypass tenant isolation. SQLite is explicitly single-tenant
		// and uses a separate opt-in operator secret instead.
		if config.Storage.Backend == "postgres" {
			if hitlHTTPAuthenticator != nil {
				httpSrv.SetHumanRequestAuthenticator(hitlHTTPAuthenticator)
				logger.Info("HITL HTTP responses enabled with JWT and PostgreSQL tenant RLS")
			} else {
				logger.Warn("HITL HTTP responses disabled: PostgreSQL requires JWT authentication")
			}
		} else if raw := os.Getenv("LOOM_HITL_HTTP_OPERATORS"); raw != "" {
			var operators map[string]string
			if err := json.Unmarshal([]byte(raw), &operators); err != nil {
				logger.Warn("HITL HTTP responses disabled: invalid operator configuration")
			} else if err := httpSrv.SetHumanRequestOperators(operators); err != nil {
				logger.Warn("HITL HTTP responses disabled: invalid operator credentials")
			} else {
				logger.Info("HITL HTTP responses enabled for named single-tenant operators")
				if os.Getenv("LOOM_HTTP_SKILLS_IMPORT_ENABLED") == "1" && hitlHTTPAuthenticator == nil {
					httpSrv.EnableSkillsImportHTTP()
					logger.Info("HTTP skills import enabled for named single-tenant operators")
				}
			}
		} else {
			logger.Info("HITL HTTP responses disabled; configure LOOM_HITL_HTTP_OPERATORS to opt in")
		}
		scheme := "http"
		if tlsManager != nil {
			scheme = "https"
			httpSrv.SetTLSConfig(tlsManager.TLSConfig())
			clientTLS, err := tlsManager.GatewayClientTLSConfig(host)
			if err != nil {
				logger.Fatal("failed to configure gateway TLS", zap.Error(err))
			}
			if manual := config.Server.TLS.Manual; manual.RequireClientCert {
				pair, err := cryptotls.LoadX509KeyPair(manual.GatewayClientCertFile, manual.GatewayClientKeyFile)
				if err != nil {
					logger.Fatal("failed to load gateway client credentials", zap.Error(err))
				}
				clientTLS.Certificates = []cryptotls.Certificate{pair}
			}
			httpSrv.SetGatewayTransportCredentials(credentials.NewTLS(clientTLS))
		}

		// Wire UI apps to HTTP endpoint for browser access
		if uiRegistry != nil && uiRegistry.Count() > 0 {
			httpSrv.SetAppHTMLProvider(uiRegistry)
			logger.Info("UI apps available via HTTP",
				zap.String("url", fmt.Sprintf("%s://%s/apps/", scheme, httpAddr)))
		}

		go func() {
			logger.Info("Starting HTTP/SSE server", zap.String("address", httpAddr))
			if err := httpSrv.Start(context.Background()); err != nil {
				logger.Error("HTTP server failed", zap.Error(err))
			}
		}()

		// Wait a moment for HTTP server to start
		time.Sleep(100 * time.Millisecond)
		logger.Info("HTTP/REST+SSE endpoints available",
			zap.String("sse_endpoint", fmt.Sprintf("%s://%s/v1/weave:stream", scheme, httpAddr)),
			zap.String("health_endpoint", fmt.Sprintf("%s://%s/health", scheme, httpAddr)))
	}

	// Start soft-delete cleanup goroutine if storage supports it (PostgreSQL)
	var softDeleteCleaner *storage.SoftDeleteCleaner
	if sds, ok := store.(storage.Purger); ok {
		softDeleteCfg := config.Storage.Postgres.SoftDelete
		if softDeleteCfg.Enabled {
			softDeleteCleaner = storage.StartSoftDeleteCleanup(
				sds,
				softDeleteCfg.GracePeriodSeconds,
				softDeleteCfg.CleanupIntervalSeconds,
				logger,
			)
		}
	}

	logger.Info("Ready to weave!")

	// Start message queue monitor for event-driven workflow agent notifications
	monitorCtx, cancelMonitor := context.WithCancel(context.Background())
	defer cancelMonitor()
	loomService.StartMessageQueueMonitor(monitorCtx)

	// Handle graceful shutdown
	go func() {
		sigch := make(chan os.Signal, 1)
		signal.Notify(sigch, os.Interrupt, syscall.SIGTERM)
		<-sigch
		logger.Info("Shutting down gracefully... (press Ctrl+C again to force)")

		// Start a goroutine to listen for second Ctrl+C (force shutdown)
		go func() {
			<-sigch
			logger.Warn("Force shutdown requested")
			os.Exit(1)
		}()

		// Stop message queue monitor first (prevents new work from starting)
		cancelMonitor()
		logger.Info("Message queue monitor cancelled")

		// Cancel and join background worker goroutines (queue monitor, workflow
		// notification/broadcast handlers, spawned-agent monitors and message
		// loops, MCP re-indexers) so none log after the logger is torn down.
		// This also closes worker admission, so a request racing shutdown
		// cannot register a worker behind the join. Bounded: a worker
		// mid-LLM-call may take a moment to observe cancellation.
		workerCtx, cancelWorkerWait := context.WithTimeout(context.Background(), 10*time.Second)
		if err := loomService.ShutdownBackgroundWorkers(workerCtx); err != nil {
			logger.Warn("Timed out waiting for background workers; continuing shutdown",
				zap.Error(err))
		} else {
			logger.Info("Background workers stopped")
		}
		cancelWorkerWait()

		// Stop HTTP server
		if httpSrv != nil {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if err := httpSrv.Stop(ctx); err != nil {
				logger.Warn("Error stopping HTTP server", zap.Error(err))
			} else {
				logger.Info("HTTP server stopped")
			}
		}

		// Stop hot-reload watchers
		if err := loomService.StopHotReload(); err != nil {
			logger.Warn("Error stopping hot-reload", zap.Error(err))
		}

		// Close agent registry (stops config watcher)
		if registry != nil {
			if err := registry.Close(); err != nil {
				logger.Warn("Error closing registry", zap.Error(err))
			}
		}

		// Stop soft-delete cleanup goroutine
		if softDeleteCleaner != nil {
			softDeleteCleaner.Stop()
			logger.Info("Soft-delete cleanup stopped")
		}

		// Stop artifact watcher
		if artifactWatcher != nil {
			if err := artifactWatcher.Stop(); err != nil {
				logger.Warn("Error stopping artifact watcher", zap.Error(err))
			} else {
				logger.Info("Artifact watcher stopped")
			}
		}

		// Close tool registry
		if toolRegistry != nil {
			if err := toolRegistry.Close(); err != nil {
				logger.Warn("Error closing tool registry", zap.Error(err))
			} else {
				logger.Info("Tool registry closed")
			}
		}

		// Stop pattern tracker (flushes remaining buffered metrics)
		if patternTracker != nil {
			ctx := context.Background()
			if err := patternTracker.Stop(ctx); err != nil {
				logger.Warn("Error stopping pattern tracker", zap.Error(err))
			} else {
				logger.Info("Pattern effectiveness tracker stopped (final flush complete)")
			}
		}

		// Stop LearningAgent
		if learningAgent != nil {
			ctx := context.Background()
			if err := learningAgent.Stop(ctx); err != nil {
				logger.Warn("Error stopping learning agent", zap.Error(err))
			} else {
				logger.Info("LearningAgent stopped")
			}
		}

		// Stop tri-modal communication system
		if messageBus != nil {
			if err := messageBus.Close(); err != nil {
				logger.Warn("Error closing message bus", zap.Error(err))
			} else {
				logger.Info("Message bus closed")
			}
		}
		if messageQueue != nil {
			if err := messageQueue.Close(); err != nil {
				logger.Warn("Error closing message queue", zap.Error(err))
			} else {
				logger.Info("Message queue closed")
			}
		}
		if sharedMemory != nil {
			if err := sharedMemory.Close(); err != nil {
				logger.Warn("Error closing shared memory communication", zap.Error(err))
			} else {
				logger.Info("Shared memory communication closed")
			}
		}

		// Stop MCP manager (close MCP server connections)
		if mcpManager != nil {
			if err := mcpManager.GetManager().Stop(); err != nil {
				logger.Warn("Error stopping MCP manager", zap.Error(err))
			} else {
				logger.Info("MCP manager stopped")
			}
		}

		// Stop TLS manager
		if tlsManager != nil {
			logger.Info("Stopping TLS manager...")
			ctx := context.Background()
			if err := tlsManager.Stop(ctx); err != nil {
				logger.Warn("Error stopping TLS manager", zap.Error(err))
			} else {
				logger.Info("TLS manager stopped")
			}
		}

		// Graceful stop with timeout (10 seconds max)
		// After timeout, force stop to prevent hanging indefinitely
		logger.Info("Stopping gRPC server (waiting for active RPCs to complete)...")
		done := make(chan struct{})
		go func() {
			grpcServer.GracefulStop()
			close(done)
		}()

		select {
		case <-done:
			logger.Info("gRPC server stopped gracefully")
		case <-time.After(10 * time.Second):
			logger.Warn("gRPC server graceful stop timeout after 10s, forcing shutdown")
			grpcServer.Stop() // Force stop
		}

		// Flush and drain any buffered OTLP spans before exit.
		// Must happen after gRPC stop so in-flight requests have landed their spans.
		type otelShutdownable interface {
			Flush(context.Context) error
			Shutdown(context.Context) error
		}
		if otel, ok := baseTracer.(otelShutdownable); ok {
			flushCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			if err := otel.Flush(flushCtx); err != nil {
				logger.Warn("Error flushing OTLP tracer", zap.Error(err))
			}
			if err := otel.Shutdown(flushCtx); err != nil {
				logger.Warn("Error shutting down OTLP tracer", zap.Error(err))
			} else {
				logger.Info("OTLP tracer flushed and shut down")
			}
		}

		logger.Info("Shutdown complete")
	}()

	if err := grpcServer.Serve(lis); err != nil {
		logger.Fatal("Failed to serve", zap.Error(err))
	}
}

// mockBackend is a temporary backend for testing.
type mockBackend struct{}

func (m *mockBackend) Name() string {
	return "mock"
}

func (m *mockBackend) ExecuteQuery(ctx context.Context, query string) (*fabric.QueryResult, error) {
	return &fabric.QueryResult{
		Type: "rows",
		Columns: []fabric.Column{
			{Name: "result", Type: "string"},
		},
		Rows: []map[string]interface{}{
			{"result": "Mock backend - not implemented yet"},
		},
		RowCount: 1,
	}, nil
}

func (m *mockBackend) GetSchema(ctx context.Context, resource string) (*fabric.Schema, error) {
	return &fabric.Schema{
		Name:   resource,
		Type:   "table",
		Fields: []fabric.Field{},
	}, nil
}

func (m *mockBackend) GetMetadata(ctx context.Context, resource string) (map[string]interface{}, error) {
	return map[string]interface{}{}, nil
}

func (m *mockBackend) ListResources(ctx context.Context, filters map[string]string) ([]fabric.Resource, error) {
	return []fabric.Resource{}, nil
}

func (m *mockBackend) Capabilities() *fabric.Capabilities {
	return fabric.NewCapabilities()
}

func (m *mockBackend) Close() error {
	return nil
}

func (m *mockBackend) Ping(ctx context.Context) error {
	return nil
}

func (m *mockBackend) ExecuteCustomOperation(ctx context.Context, op string, params map[string]interface{}) (interface{}, error) {
	return nil, fmt.Errorf("operation %s not supported by mock backend", op)
}

// mcpManager holds MCP manager instance for tool registration.
type mcpManager struct {
	manager *manager.Manager
}

// GetManager returns the underlying MCP manager instance.
func (m *mcpManager) GetManager() *manager.Manager {
	return m.manager
}

// initializeMCPManager initializes and starts all configured MCP servers.
func initializeMCPManager(config *Config, logger *zap.Logger) (*mcpManager, error) {
	if logger == nil {
		logger = zap.NewNop()
	}

	// Build MCP manager config
	mcpConfig := manager.Config{
		Servers: make(map[string]manager.ServerConfig),
	}

	for serverName, serverConfig := range config.MCP.Servers {
		logger.Debug("Processing MCP server from config",
			zap.String("name", serverName),
			zap.String("transport", serverConfig.Transport),
			zap.String("url", serverConfig.URL),
			zap.Bool("enabled_in_config", serverConfig.Enabled))

		// Default transport to stdio if not specified
		transport := serverConfig.Transport
		if transport == "" {
			transport = "stdio"
		}

		enabled := serverConfig.Enabled
		// Enabled defaults are handled by fixMCPEnabledDefault in config loading:
		// servers without explicit "enabled: false" in YAML default to true.

		mcpConfig.Servers[serverName] = manager.ServerConfig{
			Command:          serverConfig.Command,
			Args:             serverConfig.Args,
			Env:              serverConfig.Env,
			Transport:        transport,
			URL:              loomconfig.ExpandEnvPlaceholders(serverConfig.URL),
			Headers:          expandMCPHeaders(serverConfig.Headers),
			EnableSessions:   serverConfig.EnableSessions,
			EnableResumption: serverConfig.EnableResumption,
			MaxResponseBytes: serverConfig.MaxResponseBytes,
			TrustAnnotations: serverConfig.TrustAnnotations,
			Enabled:          enabled,
			ToolFilter: manager.ToolFilter{
				All: true, // Register all tools from this server
			},
		}
	}

	// Create and start MCP manager
	mcpMgr, err := manager.NewManager(mcpConfig, logger)
	if err != nil {
		return nil, fmt.Errorf("failed to create MCP manager: %w", err)
	}

	ctx := context.Background()
	if err := mcpMgr.Start(ctx); err != nil {
		return nil, fmt.Errorf("failed to start MCP servers: %w", err)
	}

	return &mcpManager{
		manager: mcpMgr,
	}, nil
}

func expandMCPHeaders(headers map[string]string) map[string]string {
	if len(headers) == 0 {
		return headers
	}
	expanded := make(map[string]string, len(headers))
	for key, value := range headers {
		expanded[key] = loomconfig.ExpandEnvPlaceholders(value)
	}
	return expanded
}

// enabledMCPServerNames returns the names of the manager's servers that are
// enabled in configuration, connected or not. Disabled servers are excluded:
// their stale index rows would pass the search liveness filter, yet their
// tools can never execute, so surfacing them only misleads agents (#334).
// Skipped servers are logged so filtered-out tools stay traceable.
func enabledMCPServerNames(mgr *manager.Manager, logger *zap.Logger) []string {
	servers := mgr.ListServers()
	names := make([]string, 0, len(servers))
	var skipped []string
	for _, s := range servers {
		if !s.Enabled {
			skipped = append(skipped, s.Name)
			continue
		}
		names = append(names, s.Name)
	}
	if len(skipped) > 0 && logger != nil {
		logger.Debug("Excluding disabled MCP servers from tool search",
			zap.Strings("disabled_servers", skipped))
	}
	return names
}

// copyDir recursively copies a directory tree from src to dst.
func copyDir(src, dst string) error {
	// Get source directory info
	srcInfo, err := os.Stat(src) // #nosec -- src is from controlled internal directory copy
	if err != nil {
		return fmt.Errorf("failed to stat source: %w", err)
	}

	// Create destination directory
	if err := os.MkdirAll(dst, srcInfo.Mode()); err != nil { // #nosec -- permissions inherited from source directory
		return fmt.Errorf("failed to create destination: %w", err)
	}

	// Read source directory contents
	entries, err := os.ReadDir(src)
	if err != nil {
		return fmt.Errorf("failed to read source directory: %w", err)
	}

	// Copy each entry
	for _, entry := range entries {
		srcPath := filepath.Join(src, entry.Name())
		dstPath := filepath.Join(dst, entry.Name())

		if entry.IsDir() {
			// Recursively copy subdirectory
			if err := copyDir(srcPath, dstPath); err != nil {
				return err
			}
		} else {
			// Copy file
			if err := copyFile(srcPath, dstPath); err != nil {
				return err
			}
		}
	}

	return nil
}

// copyFile copies a single file from src to dst.
func copyFile(src, dst string) error {
	// Read source file
	data, err := os.ReadFile(src) // #nosec -- src is from controlled internal directory copy
	if err != nil {
		return fmt.Errorf("failed to read source file: %w", err)
	}

	// Get source file info for permissions
	srcInfo, err := os.Stat(src) // #nosec -- src path from controlled internal directory copy
	if err != nil {
		return fmt.Errorf("failed to stat source file: %w", err)
	}

	// Write destination file
	if err := os.WriteFile(dst, data, srcInfo.Mode()); err != nil { // #nosec -- dst path and permissions from controlled internal copy operation
		return fmt.Errorf("failed to write destination file: %w", err)
	}

	return nil
}
