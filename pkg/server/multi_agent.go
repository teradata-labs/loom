// Copyright © 2026 Teradata Corporation - All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package server

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"time"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/internal/version"
	"github.com/teradata-labs/loom/pkg/agent"
	"github.com/teradata-labs/loom/pkg/artifacts"
	"github.com/teradata-labs/loom/pkg/communication"
	"github.com/teradata-labs/loom/pkg/evals"
	"github.com/teradata-labs/loom/pkg/llm/factory"
	luastore "github.com/teradata-labs/loom/pkg/luasandbox/store"
	"github.com/teradata-labs/loom/pkg/mcp/manager"
	"github.com/teradata-labs/loom/pkg/metaagent"
	"github.com/teradata-labs/loom/pkg/metaagent/learning"
	"github.com/teradata-labs/loom/pkg/observability"
	"github.com/teradata-labs/loom/pkg/orchestration"
	"github.com/teradata-labs/loom/pkg/patterns"
	"github.com/teradata-labs/loom/pkg/prompts"
	"github.com/teradata-labs/loom/pkg/scheduler"
	"github.com/teradata-labs/loom/pkg/shuttle"
	"github.com/teradata-labs/loom/pkg/shuttle/builtin"
	"github.com/teradata-labs/loom/pkg/storage"
	"github.com/teradata-labs/loom/pkg/storage/backend"
	"github.com/teradata-labs/loom/pkg/storage/postgres"
	"github.com/teradata-labs/loom/pkg/task"
	"github.com/teradata-labs/loom/pkg/tls"
	toolregistry "github.com/teradata-labs/loom/pkg/tools/registry"
	"github.com/teradata-labs/loom/pkg/types"
	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"
)

// MultiAgentServer implements the LoomService gRPC server with support for multiple agents.
// It routes requests to the appropriate agent based on agent_id in the request.
type MultiAgentServer struct {
	// enforceOwnership selects the tenancy mode for session access: true on
	// authenticated deployments (blank identities are never wildcards),
	// false for explicit single-tenant compatibility.
	enforceOwnership bool

	loomv1.UnimplementedLoomServiceServer

	agents       map[string]*agent.Agent
	sessionStore agent.SessionStorage
	mu           sync.RWMutex

	// allowTimeOverride accepts WeaveRequest.occurred_at (replay/import arrival
	// times). Default false: client-supplied timestamps can poison temporal
	// grounding, so honoring them is an explicit operator decision
	// (server.allow_time_override). Set via SetAllowTimeOverride.
	allowTimeOverride bool

	// allowAssistantOverride accepts WeaveRequest.replay_assistant_message
	// (generation-free conversation replay — the caller supplies the
	// assistant's turn verbatim). Default false (server.allow_assistant_override).
	// Set via SetAllowAssistantOverride.
	allowAssistantOverride bool

	defaultAgentID     string                           // Agent to use when no agent_id specified
	patternBroadcaster *PatternEventBroadcaster         // Broadcasts pattern update events
	hotReloaders       map[string]*patterns.HotReloader // Hot-reloaders for each agent's patterns
	sharedMemory       *storage.SharedMemoryStore       // Shared memory singleton for all agents
	tlsManager         *tls.Manager                     // TLS manager for certificate management
	serverConfig       *loomv1.ServerConfig             // Server configuration (for GetServerConfig RPC)
	factory            *factory.ProviderFactory         // LLM provider factory for dynamic model switching
	modelRegistry      *factory.ModelRegistry           // Model registry for available models

	// Communication system (tri-modal: broadcast, point-to-point, shared memory)
	messageBus       *communication.MessageBus        // Broadcast bus for pub/sub
	messageQueue     *communication.MessageQueue      // Point-to-point async messaging queue
	sharedMemoryComm *communication.SharedMemoryStore // Shared memory with namespaces
	refStore         communication.ReferenceStore     // Reference store for large payloads
	commPolicy       *communication.PolicyManager     // Communication policy manager
	commLogger       *zap.Logger                      // Logger for communication operations

	// MCP Server Management
	mcpManager   *manager.Manager       // MCP server manager for runtime management
	toolRegistry *toolregistry.Registry // Tool registry for dynamic tool discovery (tool_search)
	configPath   string                 // Path to looms.yaml for persistence
	logger       *zap.Logger            // Logger for server operations

	// Artifact storage for file management
	artifactStore artifacts.ArtifactStore

	// Progress multiplexers for multi-turn conversations (weaver, mender, etc.)
	progressMultiplexers map[string]*metaagent.ProgressMultiplexer

	// Pending clarification questions for TUI/RPC answer routing
	pendingQuestions   map[string]*metaagent.Question
	pendingQuestionsMu sync.RWMutex

	// Clarification configuration
	clarificationChannelSendTimeoutMs int // Timeout for sending to answer channel (default: 100ms)

	// Workflow execution storage
	workflowStore *WorkflowStore

	// Agent registry for workflow execution
	registry *agent.Registry
	// spawnEnabled is the explicit opt-in path for programmatic embedders that
	// do not configure an agent registry.
	spawnEnabled map[string]bool

	// Workflow scheduler for cron-based execution
	scheduler *scheduler.Scheduler

	// Observability tracer for workflow and agent tracing
	tracer observability.Tracer

	// Local trace store for GetTrace RPC (the Tracer interface does not expose retrieval)
	traceStoreLocal *traceStore

	// Pending tool permission requests for HITL workflows (mirrors pendingQuestions pattern)
	pendingPermissions   map[string]*pendingPermission
	pendingPermissionsMu sync.RWMutex

	// Workflow sub-agent tracking for event-driven message notifications
	workflowSubAgents   map[string]*workflowSubAgentContext // "coordinatorSessionID:agentID" → context
	workflowSubAgentsMu sync.RWMutex

	// backgroundWorkerWG tracks every detached background goroutine that logs
	// through s.logger: the queue monitor, workflow coordinator/sub-agent
	// notification handlers, broadcast handlers, spawned-agent monitors and
	// message loops, and MCP tool re-indexers. Workers start only through
	// goWorker, which refuses admission once backgroundWorkerShutdown is set —
	// that makes ShutdownBackgroundWorkers' join a stable barrier instead of a
	// point a racing request could register a worker behind. Whoever owns the
	// logger's sink (a test's zaptest logger, process shutdown) must call
	// ShutdownBackgroundWorkers before tearing the sink down or the exit logs
	// race it.
	backgroundWorkerWG       sync.WaitGroup
	backgroundWorkerMu       sync.Mutex // orders WG.Add against backgroundWorkerShutdown
	backgroundWorkerShutdown bool       // set once by ShutdownBackgroundWorkers; closes admission

	// Spawned sub-agent tracking for lifecycle management
	spawnedAgents   map[string]*spawnedAgentContext // sessionID → spawned agent context
	spawnedAgentsMu sync.RWMutex

	// LLM concurrency control to prevent rate limiting
	llmSemaphore        chan struct{}    // Semaphore to limit concurrent LLM calls
	injectBusy          injectBusyPolicy // How long injected messages wait for a busy session (zero fields: defaults)
	weaveDedupe         *weaveDeduper    // Idempotency-key dedupe for Weave/StreamWeave (MCP 2026-07-28, D1)
	llmConcurrencyLimit int              // Max concurrent LLM calls (configurable)

	// Agent lifecycle state tracking (created_at, status, config, etc.)
	agentStates map[string]*agentState

	// UI App provider for ListUIApps/GetUIApp RPCs
	appProvider AppProvider

	// UI App compiler for CreateUIApp/UpdateUIApp RPCs
	appCompiler AppCompiler

	// luaScripts backs the Lua script RPCs; nil when tools.lua is disabled.
	luaScripts luastore.ScriptStore

	// Storage backend for health checks and migration RPCs
	storageBackend     backend.StorageBackend
	storageBackendType loomv1.StorageBackendType

	// Provider pool for ABTest and ListProviders RPCs.
	// singleServer is a Server wrapping the default agent and shared pool;
	// ABTest and ListProviders delegate to it to avoid code duplication.
	singleServer *Server

	// judgeServer holds the registered judge configurations for ABTest judge_id resolution.
	judgeServer *JudgeServer

	// patternTracker is wired into every agent's orchestrator for effectiveness metrics.
	patternTracker *learning.PatternEffectivenessTracker

	// taskManager for persistent workflow tracking via the task system (optional).
	taskManager *task.Manager

	// workflowEventLogRemedy ends a state machine's ErrNoEventLog refusal
	// (SetWorkflowEventLogRemedy); "" keeps the engine's default.
	workflowEventLogRemedy string

	// workflowPolicy is what this server allows the state machines that
	// ExecuteWorkflow and StreamWorkflow run (SetWorkflowPatternPolicy). Every
	// such machine is remote: createOrchestratorWithProgress clears Operator.
	workflowPolicy orchestration.PatternPolicy

	// workflowPrompts is the prompt registry the state-machine engine reads
	// its text from (SetWorkflowPrompts); nil uses the Go defaults.
	workflowPrompts prompts.PromptRegistry
}

// workflowSubAgentContext tracks a running workflow sub-agent for message notifications
type workflowSubAgentContext struct {
	agent               *agent.Agent
	sessionID           string
	workflowID          string
	notifyChan          chan struct{} // Channel to signal new messages
	cancelFunc          context.CancelFunc
	lastChecked         time.Time
	consecutiveFailures int // Track failures for exponential backoff

	// Broadcast bus auto-injection fields
	broadcastNotifyChan chan struct{}      // Aggregated notification signal
	broadcastCancelFunc context.CancelFunc // Cancel function for broadcast goroutine
	subscriptionIDs     []string           // Subscription IDs for cleanup
	subscriptionTopics  []string           // Topic names for logging
	notifyChannels      []chan struct{}    // Per-subscription notification channels
}

// spawnedAgentContext tracks a spawned sub-agent for lifecycle management
type spawnedAgentContext struct {
	parentSessionID    string             // Parent agent's session ID
	parentAgentID      string             // Parent agent's ID
	subAgentID         string             // Spawned agent's ID (may include workflow prefix)
	subSessionID       string             // Spawned agent's session ID
	workflowID         string             // Optional workflow namespace
	agent              *agent.Agent       // Agent instance
	spawnedAt          time.Time          // When the agent was spawned
	subscriptions      []string           // Topics subscribed to (topic names)
	subscriptionIDs    []string           // Subscription IDs for cleanup
	notifyChannels     []chan struct{}    // Notification channels for event-driven processing
	metadata           map[string]string  // Custom metadata
	cancelFunc         context.CancelFunc // Cancel function for session cleanup
	loopCancelFunc     context.CancelFunc // Cancel function for background loop
	autoDespawnTimeout time.Duration      // Inactivity timeout before auto-despawn
	// runCtx is the context the spawn's background work runs on: detached
	// from the spawning request's cancellation, carrying its tenant identity
	// — the property that lets a held tool call on a spawned agent reach the
	// tenant-scoped postgres HITL store.
	runCtx context.Context
}

// NewMultiAgentServer creates a new multi-agent LoomService server.
func NewMultiAgentServer(agents map[string]*agent.Agent, store agent.SessionStorage) *MultiAgentServer {
	// Transform agent map to use GUID keys for consistency with AddAgent/UpdateAgent
	guidAgents := make(map[string]*agent.Agent, len(agents))
	var defaultID string

	for nameOrGUID, ag := range agents {
		// Use agent's internal GUID as key
		agentGUID := ag.GetID()
		guidAgents[agentGUID] = ag

		// Track default agent
		if nameOrGUID == "default" {
			defaultID = agentGUID
		}
	}

	// If no "default" agent, use first agent as default
	if defaultID == "" {
		for guid := range guidAgents {
			defaultID = guid
			break
		}
	}

	// Default LLM concurrency limit: 5 (allows coordinator + multiple sub-agents)
	// Fully serialized (1) can cause deadlocks in workflow scenarios where
	// coordinator and sub-agents need to call LLMs concurrently
	// Can be configured via SetLLMConcurrencyLimit()
	defaultLLMConcurrency := 5

	return &MultiAgentServer{
		agents:                            guidAgents,
		sessionStore:                      store,
		defaultAgentID:                    defaultID,
		patternBroadcaster:                NewPatternEventBroadcaster(),
		hotReloaders:                      make(map[string]*patterns.HotReloader),
		sharedMemory:                      nil,                        // Set via ConfigureSharedMemory()
		tlsManager:                        nil,                        // Set via ConfigureTLS()
		serverConfig:                      nil,                        // Set via ConfigureTLS()
		factory:                           nil,                        // Set via SetProviderFactory()
		modelRegistry:                     factory.NewModelRegistry(), // Initialize with all models
		progressMultiplexers:              make(map[string]*metaagent.ProgressMultiplexer),
		pendingQuestions:                  make(map[string]*metaagent.Question),
		clarificationChannelSendTimeoutMs: 100,                // Default 100ms, can be configured via SetClarificationConfig()
		workflowStore:                     NewWorkflowStore(), // Initialize workflow execution store
		registry:                          nil,                // Set via SetAgentRegistry()
		spawnEnabled:                      make(map[string]bool),
		workflowSubAgents:                 make(map[string]*workflowSubAgentContext), // Initialize workflow sub-agent tracking
		spawnedAgents:                     make(map[string]*spawnedAgentContext),     // Initialize spawned sub-agent tracking
		llmConcurrencyLimit:               defaultLLMConcurrency,
		llmSemaphore:                      make(chan struct{}, defaultLLMConcurrency),
		weaveDedupe:                       newWeaveDeduper(),
		agentStates:                       make(map[string]*agentState),
		traceStoreLocal:                   newTraceStore(1 * time.Hour), // Eagerly initialize trace store for GetTrace RPC
	}
}

// ConfigureSharedMemory initializes shared memory for all agents with the given configuration.
// This should be called after NewMultiAgentServer() but before starting the server.
// All agents will share the same memory store, enabling efficient data passing between them.
func (s *MultiAgentServer) ConfigureSharedMemory(config *storage.Config) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	// Create shared memory store
	sharedMemory := storage.NewSharedMemoryStore(config)
	s.sharedMemory = sharedMemory

	// Inject shared memory into all agents
	for _, ag := range s.agents {
		ag.SetSharedMemory(sharedMemory)
	}

	return nil
}

// SetMCPManager injects the MCP manager for runtime management.
// This should be called after NewMultiAgentServer() to enable MCP server management.
func (s *MultiAgentServer) SetMCPManager(mgr *manager.Manager, configPath string, logger *zap.Logger) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.mcpManager = mgr
	s.configPath = configPath
	if logger == nil {
		logger = zap.NewNop()
	}
	s.logger = logger
}

// SetAllowTimeOverride configures whether WeaveRequest.occurred_at is honored
// (server.allow_time_override). See applyOccurredAt for the gate semantics.
// This should be called after NewMultiAgentServer(), before serving.
func (s *MultiAgentServer) SetAllowTimeOverride(allow bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.allowTimeOverride = allow
}

// SetAllowAssistantOverride configures whether
// WeaveRequest.replay_assistant_message is honored
// (server.allow_assistant_override). See applyReplayAssistant for the gate
// semantics. This should be called after NewMultiAgentServer(), before serving.
func (s *MultiAgentServer) SetAllowAssistantOverride(allow bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.allowAssistantOverride = allow
}

// SetLogger injects the logger for server operations.
// This should be called after NewMultiAgentServer() to enable logging.
func (s *MultiAgentServer) SetLogger(logger *zap.Logger) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if logger == nil {
		logger = zap.NewNop()
	}
	s.logger = logger
}

// SetToolRegistry injects the tool registry for dynamic tool discovery.
// This should be called after NewMultiAgentServer() to enable tool_search indexing of MCP tools.
func (s *MultiAgentServer) SetToolRegistry(registry *toolregistry.Registry) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.toolRegistry = registry
}

// SetAgentRegistry injects the agent registry for workflow execution.
// This should be called after NewMultiAgentServer() to enable ExecuteWorkflow RPC.
func (s *MultiAgentServer) SetAgentRegistry(registry *agent.Registry) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.registry = registry
}

// SetTaskManager injects the task manager for persistent workflow tracking.
// When set, workflow executions automatically create task boards with stage tasks.
func (s *MultiAgentServer) SetTaskManager(tm *task.Manager) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.taskManager = tm
}

// SetTracer injects an observability tracer for workflow and agent tracing.
// This should be called after NewMultiAgentServer() to enable observability.
// Also ensures traceStoreLocal is initialized so GetTrace RPC works.
func (s *MultiAgentServer) SetTracer(tracer observability.Tracer) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tracer = tracer
	// Ensure trace store is initialized for GetTrace RPC support.
	// NewMultiAgentServer already initializes it, but this is a safety net
	// for servers constructed without the constructor (e.g., tests).
	if s.traceStoreLocal == nil {
		s.traceStoreLocal = newTraceStore(1 * time.Hour)
	}
}

// ConfigureScheduler injects the workflow scheduler for cron-based execution.
// This should be called after NewMultiAgentServer() to enable schedule management RPCs.
func (s *MultiAgentServer) ConfigureScheduler(sched *scheduler.Scheduler) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.scheduler = sched
}

// SetLLMConcurrencyLimit configures the maximum number of concurrent LLM calls.
// This prevents rate limiting by serializing or limiting parallel LLM API calls.
//
// limit = 1: Fully serialized (safest for strict rate limits)
// limit = 2-5: Some parallelism while staying under quota
// limit > 5: Higher throughput, higher risk of rate limiting
//
// This should be called after NewMultiAgentServer() but before spawning workflow sub-agents.
func (s *MultiAgentServer) SetLLMConcurrencyLimit(limit int) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if limit < 1 {
		limit = 1 // Minimum 1 concurrent call
	}

	s.llmConcurrencyLimit = limit
	s.llmSemaphore = make(chan struct{}, limit)

	if s.logger != nil {
		s.logger.Info("LLM concurrency limit configured",
			zap.Int("limit", limit))
	}
}

// ClearAllSessions removes all in-memory sessions from every agent.
// Used by the benchmark server to free memory between scenarios.
func (s *MultiAgentServer) ClearAllSessions() {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, ag := range s.agents {
		ag.ClearAllSessions()
	}
}

// GetSharedMemory returns the shared memory store (for testing/inspection).
func (s *MultiAgentServer) SharedMemoryStore() *storage.SharedMemoryStore {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.sharedMemory
}

// SetServerConfig sets the server configuration (network, metadata, etc.).
// This should be called after NewMultiAgentServer() to populate GetServerConfig responses.
func (s *MultiAgentServer) SetServerConfig(config *loomv1.ServerConfig) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.serverConfig = config
}

// ConfigureTLS sets the TLS manager and merges TLS config into the server configuration.
// This should be called after SetServerConfig() if TLS is enabled.
func (s *MultiAgentServer) ConfigureTLS(manager *tls.Manager, config *loomv1.ServerConfig) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tlsManager = manager
	if s.serverConfig != nil {
		s.serverConfig.Tls = config.GetTls()
	} else {
		s.serverConfig = config
	}
}

// SetClarificationConfig sets the clarification question timeout configuration.
func (s *MultiAgentServer) SetClarificationConfig(channelSendTimeoutMs int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if channelSendTimeoutMs > 0 {
		s.clarificationChannelSendTimeoutMs = channelSendTimeoutMs
	}
}

// SetProviderFactory sets the LLM provider factory for dynamic model switching.
func (s *MultiAgentServer) SetProviderFactory(f *factory.ProviderFactory) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.factory = f
}

// getAgent retrieves an agent by ID, using default if not specified
// Supports both GUID (preferred) and name-based (deprecated) lookups
func (s *MultiAgentServer) getAgent(agentID string) (*agent.Agent, string, error) {
	// Use default if not specified
	if agentID == "" {
		agentID = s.defaultAgentID
	}

	// Try direct GUID lookup first (fast path)
	s.mu.RLock()
	ag, ok := s.agents[agentID]
	s.mu.RUnlock()

	if ok {
		return ag, agentID, nil
	}

	// Fallback 1: Try to resolve name to GUID via registry
	if s.registry != nil {
		info, err := s.registry.GetAgentInfo(agentID)
		if err == nil {
			resolvedGUID := info.ID

			s.mu.RLock()
			ag, ok = s.agents[resolvedGUID]
			s.mu.RUnlock()

			if ok {
				// Name-based addressing is a supported convenience (e.g. `loom chat
				// --agent <name>` and clients that pass an agent name); the server
				// resolves it to the GUID here. Log at Debug — it fires on every
				// name-addressed call (including every Dreambase weave), so Warn was
				// just noise, not an actionable deprecation.
				if s.logger != nil {
					s.logger.Debug("resolved agent name to GUID",
						zap.String("name", agentID),
						zap.String("guid", resolvedGUID),
						zap.String("caller", "getAgent"))
				}
				return ag, resolvedGUID, nil
			}
		}
	}

	// Fallback 2: If no registry, search by agent name directly in agents map
	// This provides backward compatibility for tests and direct usage without registry
	s.mu.RLock()
	for guid, agent := range s.agents {
		if agent.GetName() == agentID {
			s.mu.RUnlock()
			if s.logger != nil {
				s.logger.Warn("Agent accessed by name instead of GUID (deprecated, no registry)",
					zap.String("name", agentID),
					zap.String("guid", guid),
					zap.String("caller", "getAgent"))
			}
			return agent, guid, nil
		}
	}
	s.mu.RUnlock()

	// Not found - return error with available agents
	s.mu.RLock()
	available := make([]string, 0, len(s.agents))
	for id := range s.agents {
		available = append(available, id)
	}
	s.mu.RUnlock()

	return nil, "", status.Errorf(codes.NotFound, "agent not found: %s (available: %v)", agentID, available)
}

// agentAllowsSpawn returns true when the agent's config explicitly lists
// "manage_ephemeral_agents" in tools.builtin. This gates server-side
// injection so spawning is an opt-in capability, not a default for all agents.
func (s *MultiAgentServer) agentAllowsSpawn(agentID string) bool {
	s.mu.RLock()
	programmaticOptIn := s.spawnEnabled[agentID]
	s.mu.RUnlock()
	if programmaticOptIn {
		return true
	}
	if s.registry == nil {
		return false
	}
	// Resolve GUID → name if needed so GetConfig can find the config.
	name := agentID
	if info, err := s.registry.GetAgentInfo(agentID); err == nil {
		name = info.Name
	}
	cfg := s.registry.GetConfig(name)
	if cfg == nil || cfg.Tools == nil {
		return false
	}
	for _, b := range cfg.Tools.Builtin {
		if b == "manage_ephemeral_agents" {
			return true
		}
	}
	return false
}

// SetAgentSpawnEnabled explicitly controls ephemeral-agent spawning for an
// agent in programmatic servers that do not load YAML through AgentRegistry.
// Registry-backed servers should opt in with tools.builtin instead.
func (s *MultiAgentServer) SetAgentSpawnEnabled(agentID string, enabled bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if enabled {
		s.spawnEnabled[agentID] = true
	} else {
		delete(s.spawnEnabled, agentID)
	}
}

// findAgentBySession iterates all agents to find which one owns the given session.
// Returns the agent, its ID, and true if found. This is the same pattern used by
// GetSession(), DeleteSession(), and GetConversationHistory(). Sessions owned
// by a different user are invisible to the caller: wrong-owner lookups behave
// exactly like lookups of a session that does not exist.
func (s *MultiAgentServer) findAgentBySession(sessionID, callerUserID string) (*agent.Agent, string, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	for agentID, ag := range s.agents {
		if session, ok := ag.GetSession(sessionID); ok {
			if !s.sessionAccessibleBy(callerUserID, session) {
				continue
			}
			return ag, agentID, true
		}
	}
	return nil, "", false
}

// findSessionOwner locates the agent holding sessionID regardless of owner,
// reporting existence and accessibility separately so callers can
// distinguish does-not-exist (safe to create) from exists-but-foreign
// (must not be resumed, re-created, or fallen through to another agent).
// Weave, StreamWeave and sessionAgent (CompactSession, ResumeSession,
// ResolveExecutionGap) call it before they select an agent.
//
// Sessions that live only in the store — after a restart, after memory
// eviction, or not yet loaded by this process — count (round-3 finding 1):
// gating on memory alone would let whoever asks first mint a fresh
// in-memory session under a persisted id and squat it. The owner-scoped
// load resumes the caller's own session; when it misses, an unscoped
// existence probe distinguishes foreign (deny) from absent (safe to
// create).
//
// A non-nil err is the UNAVAILABLE status of errSessionStoreUnavailable: the
// store could not say whose the session is, or the session is the caller's
// own and the store cannot read it. (When the request's own context ended,
// it is that context's CANCELLED or DEADLINE_EXCEEDED status.) The caller
// returns it as it is, so the client retries and does not take the
// conversation as gone. The status must never tell a caller whether another
// user's session exists, so it is returned in two cases only:
//
//   - the store failed a query that does not depend on who owns the id (the
//     ownership probe or the existence probe failed): every id, the caller's
//     own, a foreign one and a missing one, gets the same answer;
//   - the load failed and the store's ownership probe (sessionOwnershipProbe,
//     a query scoped to the caller) says the row is the caller's own.
//
// A load that failed on a store with no ownership probe cannot be told from
// a foreign session, so an existing row stays "foreign" there (NOT_FOUND, as
// before), and a row that does not exist stays "safe to create".
func (s *MultiAgentServer) findSessionOwner(ctx context.Context, sessionID, callerUserID string) (ag *agent.Agent, agentID string, exists, accessible bool, err error) {
	s.mu.RLock()
	for id, candidate := range s.agents {
		if session, ok := candidate.GetSession(sessionID); ok {
			ok := s.sessionAccessibleBy(callerUserID, session)
			s.mu.RUnlock()
			if !ok {
				return nil, "", true, false, nil
			}
			return candidate, id, true, true, nil
		}
	}
	s.mu.RUnlock()

	if s.sessionStore == nil {
		return nil, "", false, false, nil
	}
	stored, loadErr := s.sessionStore.LoadSession(ctx, sessionID)
	if loadErr == nil && stored != nil {
		// The load is owner-scoped, so a hit is the caller's own persisted
		// session; route to its recorded agent when that agent is registered.
		// Stored sessions record the agent's config name, so resolution goes
		// through getAgent (GUID, registry, or name), never a raw map read.
		if stored.AgentID == "" {
			return nil, "", true, true, nil // unbound session: caller's own, route by request
		}
		ownerAg, resolvedID, aerr := s.getAgent(stored.AgentID)
		if aerr != nil {
			return nil, stored.AgentID, true, true, nil // owned, but its agent is not registered
		}
		return ownerAg, resolvedID, true, true, nil
	}
	if loadErr != nil && !errors.Is(loadErr, agent.ErrSessionNotFound) {
		// The load failed for a reason other than "no such session for this
		// caller". Ask the store, in a query scoped to the caller that reads
		// no session data, whether the row is the caller's own.
		if probe, ok := s.sessionStore.(sessionOwnershipProbe); ok {
			owned, probeErr := probe.CallerOwnsSession(ctx, sessionID)
			if probeErr != nil {
				return nil, "", false, false, s.sessionStoreUnavailable(ctx, sessionID, "the store answered neither the load nor the ownership probe", errors.Join(loadErr, probeErr))
			}
			if owned {
				return nil, "", false, false, s.sessionStoreUnavailable(ctx, sessionID, "the store cannot read the caller's own session", loadErr)
			}
		}
		// Not the caller's own, or a store that cannot say: the existence
		// probe decides, as it does for a load that missed.
	}
	existsUnscoped, existsErr := s.sessionStore.SessionExists(ctx, sessionID)
	if existsErr != nil {
		return nil, "", false, false, s.sessionStoreUnavailable(ctx, sessionID, "the store did not answer the existence probe", existsErr)
	}
	if existsUnscoped {
		// Foreign. Or, on a store with no ownership probe, a row whose load
		// failed and whose owner is unknown (fail closed): never creatable.
		return nil, "", true, false, nil
	}
	return nil, "", false, false, nil
}

// errSessionStoreUnavailable is the one status findSessionOwner returns when
// the session store cannot answer. The message is fixed and is the text of
// agent.ErrSessionNotLoaded, the refusal the agent gives for the same
// condition: it carries no store error and no session detail, so every case
// reads the same to the caller.
var errSessionStoreUnavailable = status.Error(codes.Unavailable, agent.ErrSessionNotLoaded.Error())

// sessionStoreUnavailable logs why findSessionOwner could not resolve
// sessionID, with the store's error, and returns the status for the caller
// to return: errSessionStoreUnavailable, logged at error level. A store
// query that failed because the request's own context ended is not a store
// fault: it is logged as a warning and answered with the context's status
// (CANCELLED or DEADLINE_EXCEEDED), which is the same for every session id.
func (s *MultiAgentServer) sessionStoreUnavailable(ctx context.Context, sessionID, reason string, cause error) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		if s.logger != nil {
			s.logger.Warn("session lookup stopped: the request context ended",
				zap.String("session_id", sessionID),
				zap.Error(ctxErr))
		}
		return status.FromContextError(ctxErr).Err()
	}
	if s.logger != nil {
		s.logger.Error("session store unavailable: the session RPC is refused as UNAVAILABLE",
			zap.String("session_id", sessionID),
			zap.String("reason", reason),
			zap.Error(cause))
	}
	return errSessionStoreUnavailable
}

// sessionAccessibleBy is the per-user isolation predicate shared by every
// session-scoped RPC.
//
// With ownership enforcement on (multi-tenant deployments: any deployment
// that authenticates callers), a blank identity is never a wildcard: an
// anonymous caller sees nothing and an unowned legacy session is not
// world-readable — cross-user access requires an exact owner match.
//
// Without enforcement (explicit single-tenant compatibility, the default
// for unauthenticated local deployments), the historical permissive
// behavior holds: identity-less callers see everything and pre-stamping
// sessions (UserID == "") stay reachable so upgrades do not strand them.
func (s *MultiAgentServer) sessionAccessibleBy(callerUserID string, session *agent.Session) bool {
	return s.ownerAccessibleBy(callerUserID, session.UserID)
}

// ownerAccessibleBy is sessionAccessibleBy's rule expressed over the owner id
// alone, so a caller that learned ownership without loading the session (an
// ownership probe) applies the identical policy rather than a copy of it.
func (s *MultiAgentServer) ownerAccessibleBy(callerUserID, ownerUserID string) bool {
	if s.enforceOwnership {
		return callerUserID != "" && ownerUserID == callerUserID
	}
	return callerUserID == "" || ownerUserID == "" || ownerUserID == callerUserID
}

// selfOwnedAccessible reports whether a caller may act on a session the store
// has already confirmed is the caller's OWN.
//
// It is ownerAccessibleBy with owner == caller, which collapses to the
// blank-identity rule: under enforcement an anonymous caller is not a wildcard
// even for a session nominally "its own", and without enforcement everything is
// permitted. Named rather than inlined because ownerAccessibleBy(id, id) reads
// as a tautology at the call site while actually carrying that rule.
func (s *MultiAgentServer) selfOwnedAccessible(callerUserID string) bool {
	return s.ownerAccessibleBy(callerUserID, callerUserID)
}

// sessionOwnershipProbe is an OPTIONAL session-store capability: it answers
// "is this session the caller's own?" without filtering soft-deleted rows,
// which the owner-scoped LoadSession cannot do.
//
// It is a capability rather than a SessionStorage method on purpose — that
// interface is implemented outside this repo, so adding a method to it would
// break those implementations. A store that does not implement this simply
// keeps the fail-closed behaviour below.
//
// findSessionOwner uses it for a second question: after a load that failed,
// is the unreadable row the caller's own? Only a store that answers it can
// have such a session reported as UNAVAILABLE and not as NOT_FOUND. The
// query must be scoped to the caller and must read no session data, so its
// answer never depends on what another user's row holds.
type sessionOwnershipProbe interface {
	CallerOwnsSession(ctx context.Context, sessionID string) (bool, error)
}

// The postgres store is the reason this capability exists — it is the backend
// that soft-deletes sessions. Asserting the match here means a signature drift
// fails the build instead of silently reverting the type assertion to false and
// locking owners out again. The SQLite store implements it for
// findSessionOwner.
var (
	_ sessionOwnershipProbe = (*postgres.SessionStore)(nil)
	_ sessionOwnershipProbe = (*agent.SessionStore)(nil)
)

// authorizeSessionScope authorizes a session id that arrived in a REQUEST
// rather than in the call context.
//
// The distinction is the whole point: a context session id is server-derived
// and therefore trusted, while a request field is the caller naming whose data
// to read. Handing the latter straight to the store would make session scope
// self-declared, so it runs the same per-user isolation predicate every other
// session-scoped RPC uses (sessionAccessibleBy) before it is allowed to select
// anything.
//
// Denial is reported as NotFound, matching DeleteSession: a caller must not be
// able to tell "exists but not yours" from "does not exist" by probing.
//
// An id that still cannot be resolved — no session store configured, an id the
// store has never seen, or one whose ownership no probe can establish — defers
// to the deployment's tenancy mode instead of a blanket allow or deny.
// Enforcing deployments fail closed, the same stance findSessionOwner takes on
// ids it cannot verify; single-tenant deployments stay permissive, which is the
// trust model they already document.
//
// Between the load and that fallback sits sessionOwnershipProbe, because a
// soft-deleted session reads as unresolvable while still belonging to the
// caller.
func (s *MultiAgentServer) authorizeSessionScope(ctx context.Context, sessionID string) error {
	if sessionID == "" {
		return nil
	}

	callerUserID := postgres.UserIDFromContext(ctx)

	s.mu.RLock()
	for _, ag := range s.agents {
		sess, ok := ag.GetSession(sessionID)
		if !ok {
			continue
		}
		accessible := s.sessionAccessibleBy(callerUserID, sess)
		s.mu.RUnlock()
		if !accessible {
			return status.Error(codes.NotFound, "session not found")
		}
		return nil
	}
	s.mu.RUnlock()

	if s.sessionStore != nil {
		// LoadSession is owner-scoped in both backends, so a hit is already
		// evidence the session is the caller's own. A miss is not: the SQLite
		// store reports it as an error and Postgres as a nil session, and
		// neither separates "belongs to someone else" from "no such id". So a
		// miss falls through to the tenancy decision below instead of
		// surfacing as a failure — turning an unknown session id into an
		// Internal error here would break filtering for every caller whose
		// session predates the session store.
		if stored, err := s.sessionStore.LoadSession(ctx, sessionID); err == nil && stored != nil {
			if !s.sessionAccessibleBy(callerUserID, stored) {
				return status.Error(codes.NotFound, "session not found")
			}
			return nil
		}
	}

	// A soft-deleted session is still the caller's own, but LoadSession filters
	// `deleted_at IS NULL`, so it reports the same miss as a foreign or unknown
	// id. Without this probe the fail-closed branch would refuse an owner the
	// FILTERED view of artifacts the store still hands them UNFILTERED, for the
	// entire soft-delete grace window — and "which files did this session
	// produce?" is the question this field exists to answer.
	//
	// The probe is owner-scoped, so a hit already means the owner IS the caller;
	// selfOwnedAccessible then applies the blank-identity rule to that fact
	// rather than restating it here.
	if probe, ok := s.sessionStore.(sessionOwnershipProbe); ok {
		owned, err := probe.CallerOwnsSession(ctx, sessionID)
		if err == nil && owned && s.selfOwnedAccessible(callerUserID) {
			return nil
		}
	}

	if s.enforceOwnership {
		return status.Error(codes.NotFound, "session not found")
	}
	return nil
}

// SetEnforceSessionOwnership selects the tenancy mode: pass true on
// deployments that authenticate callers so blank identities stop acting as
// ownership wildcards. Single-tenant compatibility is the explicit false.
func (s *MultiAgentServer) SetEnforceSessionOwnership(enforce bool) {
	s.enforceOwnership = enforce
}

// AddAgent adds a new agent to the server at runtime
func (s *MultiAgentServer) AddAgent(id string, ag *agent.Agent) {
	// Get agent's internal GUID - this is the stable identifier
	agentGUID := ag.GetID()

	s.mu.Lock()
	defer s.mu.Unlock()

	// Use agent's internal GUID as map key (stable across renames)
	s.agents[agentGUID] = ag

	// Set as default if no default exists
	if s.defaultAgentID == "" {
		s.defaultAgentID = agentGUID
	}

	// Log if provided ID doesn't match GUID
	if id != "" && id != agentGUID && s.logger != nil {
		s.logger.Debug("AddAgent called with ID that differs from agent's internal GUID",
			zap.String("provided_id", id),
			zap.String("agent_guid", agentGUID),
			zap.String("agent_name", ag.GetName()))
	}

	// Inject shared memory if configured (legacy storage package)
	if s.sharedMemory != nil {
		ag.SetSharedMemory(s.sharedMemory)
	}

	// Inject communication components if configured
	if s.refStore != nil {
		ag.SetReferenceStore(s.refStore)
	}
	if s.commPolicy != nil {
		ag.SetCommunicationPolicy(s.commPolicy)
	}

	// Inject communication tools if communication is configured
	if s.messageQueue != nil || s.messageBus != nil || s.sharedMemoryComm != nil {
		commTools := builtin.CommunicationTools(s.messageQueue, s.messageBus, s.sharedMemoryComm, agentGUID)
		ag.RegisterTools(commTools...)

		if s.commLogger != nil {
			s.commLogger.Debug("Communication tools injected into new agent",
				zap.String("agent_id", agentGUID),
				zap.String("agent_name", ag.GetName()),
				zap.Int("num_tools", len(commTools)))
		}
	}

	// Note: MessageBus, MessageQueue, and SharedMemoryComm are server-level singletons
	// accessed via gRPC RPCs, not directly injected into agents

	// Wire pattern effectiveness tracker so every pattern-guided turn records metrics
	if s.patternTracker != nil {
		ag.SetPatternTracker(s.patternTracker)
	}
}

// UpdateAgent replaces an existing agent with a new instance (for hot-reload).
// The new agent will inherit shared memory and communication configuration if set.
func (s *MultiAgentServer) UpdateAgent(id string, ag *agent.Agent) error {
	// Get agent's internal GUID - this is the stable identifier
	agentGUID := ag.GetID()

	// Prepare agent completely BEFORE acquiring lock to minimize critical section
	// This prevents deadlock when multiple agents are being reloaded concurrently

	// Inject shared memory if configured
	if s.sharedMemory != nil {
		ag.SetSharedMemory(s.sharedMemory)
	}

	// Inject communication components if configured
	if s.refStore != nil {
		ag.SetReferenceStore(s.refStore)
	}
	if s.commPolicy != nil {
		ag.SetCommunicationPolicy(s.commPolicy)
	}

	// Inject communication tools if communication is configured (use GUID)
	if s.messageQueue != nil || s.messageBus != nil || s.sharedMemoryComm != nil {
		commTools := builtin.CommunicationTools(s.messageQueue, s.messageBus, s.sharedMemoryComm, agentGUID)
		ag.RegisterTools(commTools...)

		if s.commLogger != nil {
			s.commLogger.Debug("Communication tools injected into updated agent",
				zap.String("agent_id", agentGUID),
				zap.String("agent_name", ag.GetName()),
				zap.Int("num_tools", len(commTools)))
		}
	}

	// Wire pattern effectiveness tracker for metrics collection
	if s.patternTracker != nil {
		ag.SetPatternTracker(s.patternTracker)
	}

	// Now acquire lock ONLY for the agent swap (minimal critical section)
	s.mu.Lock()
	defer s.mu.Unlock()

	// Check if agent exists using GUID
	old, ok := s.agents[agentGUID]
	if !ok {
		return fmt.Errorf("agent not found: %s (GUID: %s)", id, agentGUID)
	}

	// Carry the outgoing agent's approved set onto its replacement: the set is
	// session-keyed authorization state and sessions survive a reload, so a
	// swap that discarded it would deny statements a human already approved.
	ag.AdoptApprovedSet(old.ApprovedSet())

	// Atomic swap using GUID key
	s.agents[agentGUID] = ag

	return nil
}

// RemoveAgent removes an agent from the server
func (s *MultiAgentServer) RemoveAgent(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if _, ok := s.agents[id]; !ok {
		return fmt.Errorf("agent not found: %s", id)
	}

	delete(s.agents, id)

	// Update default if removed
	if s.defaultAgentID == id {
		for newDefault := range s.agents {
			s.defaultAgentID = newDefault
			break
		}
	}

	return nil
}

// GetAgentIDs returns available agent IDs (internal helper)
func (s *MultiAgentServer) GetAgentIDs() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()

	agents := make([]string, 0, len(s.agents))
	for id := range s.agents {
		agents = append(agents, id)
	}
	return agents
}

// ListAgents implements the gRPC ListAgents RPC method
func (s *MultiAgentServer) ListAgents(ctx context.Context, req *loomv1.ListAgentsRequest) (*loomv1.ListAgentsResponse, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	agents := make([]*loomv1.AgentInfo, 0, len(s.agents))
	for id, ag := range s.agents {
		// Count active sessions for this agent
		activeSessions := types.SafeInt32(len(ag.ListSessions()))

		// Create metadata with description
		metadata := make(map[string]string)
		if ag.GetDescription() != "" {
			metadata["description"] = ag.GetDescription()
		}

		agents = append(agents, &loomv1.AgentInfo{
			Id:             id,
			Name:           ag.GetName(),
			Status:         "running",
			ActiveSessions: activeSessions,
			Metadata:       metadata,
		})
	}

	return &loomv1.ListAgentsResponse{
		Agents:     agents,
		TotalCount: types.SafeInt32(len(agents)),
	}, nil
}

// Weave executes a user query using the specified agent.
func (s *MultiAgentServer) Weave(ctx context.Context, req *loomv1.WeaveRequest) (weaveResp *loomv1.WeaveResponse, weaveErr error) {
	if req.Query == "" {
		return nil, status.Error(codes.InvalidArgument, "query is required")
	}

	// Idempotency dedupe (MCP 2026-07-28, D1): a re-issued request carrying
	// the same key joins the original run instead of executing the turn twice.
	if key := incomingIdempotencyKey(ctx); key != "" {
		scope := dedupeScope(postgres.UserIDFromContext(ctx), key)
		entry, isOwner, admitted := s.weaveDedupe.begin(scope)
		switch {
		case !admitted:
			// Not deduplicable (oversized key or registry saturated): run
			// without dedupe — at-least-once, as for key-less requests.
		case !isOwner:
			return awaitDedupeResult(ctx, entry)
		default:
			// finishAndRelease: a canceled/deadline outcome is released, not
			// cached — the re-issue must re-execute, not join the failure.
			defer func() { s.weaveDedupe.finishAndRelease(ctx, scope, entry, weaveResp, weaveErr) }()
		}
	}

	// Replay/import support: validate occurred_at and thread it through the
	// context so persisted rows anchor at the conversation's historical time.
	ctx, err := applyOccurredAt(ctx, req, s.allowTimeOverride)
	if err != nil {
		return nil, err
	}
	// Generation-free replay: a scripted assistant turn substitutes for the LLM
	// call while the memory pipeline still runs (see applyReplayAssistant).
	ctx, err = applyReplayAssistant(ctx, req, s.allowAssistantOverride)
	if err != nil {
		return nil, err
	}

	// Get agent: if no agent_id specified but session_id is, look up which agent owns the session.
	// This fixes the bug where Weave(session_id=X) without agent_id falls through to the
	// default agent instead of the agent that created/owns the session.
	var ag *agent.Agent
	var agentID string
	sessionResumed := false

	// An existing session is resolved and authorized before ANY agent
	// selection: an inaccessible session must surface as not-found — never
	// fall through to the explicit or default agent, which would resume a
	// foreign session under whatever agent happens to hold it next.
	if req.SessionId != "" {
		ownerAg, ownerID, exists, accessible, ownerErr := s.findSessionOwner(ctx, req.SessionId, postgres.UserIDFromContext(ctx))
		if ownerErr != nil {
			return nil, ownerErr
		}
		if exists {
			if !accessible {
				return nil, status.Error(codes.NotFound, "session not found")
			}
			// A stored session bound to an agent this process no longer
			// registers must not silently resume under a different agent.
			if ownerAg == nil && ownerID != "" {
				return nil, status.Errorf(codes.FailedPrecondition, "session belongs to agent %q, which is not registered", ownerID)
			}
			sessionResumed = true
			ag, agentID = ownerAg, ownerID
			if req.AgentId != "" && ag != nil {
				if reqAg, _, aerr := s.getAgent(req.AgentId); aerr == nil && reqAg != ag {
					return nil, status.Error(codes.FailedPrecondition, "session belongs to a different agent")
				}
			}
			if s.logger != nil {
				s.logger.Info("Weave: routed to agent by session ownership",
					zap.String("session_id", req.SessionId),
					zap.String("agent_id", agentID))
			}
		}
	}

	// Fall back to explicit agent_id or default agent
	if ag == nil {
		ag, agentID, err = s.getAgent(req.AgentId)
		if err != nil {
			return nil, err
		}
	}

	// Get or create session
	sessionID := req.SessionId
	if sessionID == "" {
		sessionID = GenerateSessionID()
	}

	// Slot scheduling: install this turn's SlotInfo (origin from the
	// client's own report — gRPC metadata "loom-slot-origin"; a resumed
	// session classifies IN_FLIGHT from its first call). Installed on every
	// turn-executing entry point, unary and streaming alike.
	ctx = installTurnSlotInfo(ctx, sessionResumed, sessionID, req.GetAgentId())

	// Door admission (see enterTurnDoor): batch turns queue at the front
	// door when the active ceiling is reached; interactive turns bypass.
	// Without this, unary callers (MCP bridge, TUI, grpc-gateway) would
	// slip past max_active_conversations entirely.
	releaseDoor, doorErr := enterTurnDoor(ctx, s.logger)
	if doorErr != nil {
		return nil, doorErr
	}
	defer releaseDoor()

	// Add progress multiplexer to context if available for this agent
	s.mu.RLock()
	if pm, ok := s.progressMultiplexers[agentID]; ok {
		ctx = metaagent.WithProgress(ctx, pm)
	}
	s.mu.RUnlock()

	// Register manage_ephemeral_agents tool only when the agent config
	// explicitly opts in via tools.builtin. This prevents agents from
	// spawning sub-agents unless the operator has consciously enabled it.
	if s.agentAllowsSpawn(agentID) {
		toolNames := ag.ListTools()
		hasManageTool := false
		for _, name := range toolNames {
			if name == "manage_ephemeral_agents" {
				hasManageTool = true
				break
			}
		}
		if !hasManageTool {
			manageTool := builtin.NewManageEphemeralAgentsTool(s, sessionID, agentID)
			ag.RegisterTool(manageTool)
			if s.logger != nil {
				s.logger.Debug("Registered manage_ephemeral_agents tool for session",
					zap.String("session_id", sessionID),
					zap.String("agent_id", agentID))
			}
		}
	}

	// Spawn workflow sub-agents if this is a workflow coordinator
	if err := s.spawnWorkflowSubAgents(ctx, ag, agentID, sessionID); err != nil {
		s.logger.Warn("Failed to spawn workflow sub-agents (workflow may run with limited functionality)",
			zap.String("workflow", agentID),
			zap.Error(err))
	}

	// Start a trace span for the Weave operation if tracer is configured
	s.mu.RLock()
	tracer := s.tracer
	s.mu.RUnlock()

	var span *observability.Span
	if tracer != nil {
		ctx, span = tracer.StartSpan(ctx, "server.Weave",
			observability.WithAttribute(observability.AttrSessionID, sessionID),
			observability.WithAttribute("agent.id", agentID),
			observability.WithAttribute("query.length", len(req.Query)),
		)
	}

	// Reset context window if requested (before processing the message)
	if req.ResetContext {
		ag.ResetSessionContext(sessionID)
		if s.logger != nil {
			s.logger.Info("Context window reset before processing",
				zap.String("session_id", sessionID),
				zap.String("agent_id", agentID))
		}
	}

	// Execute agent chat
	resp, err := ag.Chat(ctx, sessionID, req.Query)
	if err != nil {
		if span != nil {
			span.RecordError(err)
			tracer.EndSpan(span)
			s.RecordTraceSpan(span)
		}
		return nil, wrapAgentError(err)
	}

	// End trace span and record it to the local store for GetTrace retrieval
	if span != nil {
		span.SetAttribute("response.length", len(resp.Content))
		span.SetAttribute("usage.input_tokens", resp.Usage.InputTokens)
		span.SetAttribute("usage.output_tokens", resp.Usage.OutputTokens)
		tracer.EndSpan(span)
		s.RecordTraceSpan(span)
	}

	// Build context state snapshot (after response, reflects post-conversation state)
	var contextState *loomv1.ContextState
	if cs := ag.GetContextState(sessionID); cs != nil {
		contextState = &loomv1.ContextState{
			ActivePattern:     cs.ActivePattern,
			ContextTokensUsed: cs.ContextTokensUsed,
			ContextTokensMax:  cs.ContextTokensMax,
			Rom:               cs.Rom,
			ToolsLoaded:       cs.ToolsLoaded,
		}
	}

	// Convert response to proto format
	return &loomv1.WeaveResponse{
		Text:         resp.Content,
		SessionId:    sessionID,
		AgentId:      agentID,
		ContextState: contextState,
		Cost: &loomv1.CostInfo{
			LlmCost: &loomv1.LLMCost{
				Provider:                 ag.GetLLMProviderName(),
				Model:                    ag.GetLLMModel(),
				InputTokens:              types.SafeInt32(resp.Usage.InputTokens),
				OutputTokens:             types.SafeInt32(resp.Usage.OutputTokens),
				CostUsd:                  resp.Usage.CostUSD,
				CacheReadInputTokens:     types.SafeInt32(resp.Usage.CacheReadInputTokens),
				CacheCreationInputTokens: types.SafeInt32(resp.Usage.CacheCreationInputTokens),
				CostEstimated:            resp.Usage.CostEstimated,
			},
			TotalCostUsd: resp.Usage.CostUSD,
		},
	}, nil
}

// StreamWeave streams agent execution progress.
func (s *MultiAgentServer) StreamWeave(req *loomv1.WeaveRequest, stream loomv1.LoomService_StreamWeaveServer) (weaveErr error) {
	// Validate query
	if req.Query == "" {
		return status.Error(codes.InvalidArgument, "query cannot be empty")
	}

	// Idempotency dedupe (MCP 2026-07-28, D1): duplicates join the original
	// run and receive only its terminal result as one COMPLETED event —
	// progress replay would be rebuilding the stream resumption the revision
	// deleted. dedupeFinal is set at the completion site below.
	var dedupeFinal *loomv1.WeaveResponse
	if key := incomingIdempotencyKey(stream.Context()); key != "" {
		scope := dedupeScope(postgres.UserIDFromContext(stream.Context()), key)
		entry, isOwner, admitted := s.weaveDedupe.begin(scope)
		switch {
		case !admitted:
			// Not deduplicable: run without dedupe (at-least-once).
		case !isOwner:
			joined, joinErr := awaitDedupeResult(stream.Context(), entry)
			if joinErr != nil {
				return joinErr
			}
			return stream.Send(completedProgressFromResponse(joined))
		default:
			defer func() {
				// Delivery failure is not an execution failure: once the run
				// completed (dedupeFinal set), its result stays joinable by
				// the re-issued request even when this stream's final Send
				// failed — that failure is exactly why a re-issue is coming.
				if dedupeFinal != nil {
					s.weaveDedupe.finishAndRelease(stream.Context(), scope, entry, dedupeFinal, nil)
					return
				}
				// A canceled/deadline outcome (the owner's stream died
				// mid-run) is released, not cached: the re-issue must
				// re-execute, not join a 10-minute cached cancellation.
				s.weaveDedupe.finishAndRelease(stream.Context(), scope, entry, nil, weaveErr)
			}()
		}
	}

	// Replay/import support: validate occurred_at and thread it through the
	// context used for the agent call (see applyOccurredAt).
	ctx, err := applyOccurredAt(stream.Context(), req, s.allowTimeOverride)
	if err != nil {
		return err
	}
	// Generation-free replay: a scripted assistant turn substitutes for the LLM
	// call while the memory pipeline still runs (see applyReplayAssistant).
	// Mirrors Weave — without this, a streaming replay would silently persist a
	// generated turn where the scripted one belongs.
	ctx, err = applyReplayAssistant(ctx, req, s.allowAssistantOverride)
	if err != nil {
		return err
	}

	// Get agent: if no agent_id specified but session_id is, look up which agent owns the session.
	var ag *agent.Agent
	var resolvedAgentID string
	sessionResumed := false

	// An existing session is resolved and authorized before ANY agent
	// selection — an inaccessible session is not-found, never a fallback to
	// the explicit or default agent (see Weave).
	if req.SessionId != "" {
		ownerAg, ownerID, exists, accessible, ownerErr := s.findSessionOwner(stream.Context(), req.SessionId, postgres.UserIDFromContext(stream.Context()))
		if ownerErr != nil {
			return ownerErr
		}
		if exists {
			if !accessible {
				return status.Error(codes.NotFound, "session not found")
			}
			// A stored session bound to an agent this process no longer
			// registers must not silently resume under a different agent.
			if ownerAg == nil && ownerID != "" {
				return status.Errorf(codes.FailedPrecondition, "session belongs to agent %q, which is not registered", ownerID)
			}
			sessionResumed = true
			ag, resolvedAgentID = ownerAg, ownerID
			if req.AgentId != "" && ag != nil {
				if reqAg, _, aerr := s.getAgent(req.AgentId); aerr == nil && reqAg != ag {
					return status.Error(codes.FailedPrecondition, "session belongs to a different agent")
				}
			}
			if s.logger != nil {
				s.logger.Info("StreamWeave: routed to agent by session ownership",
					zap.String("session_id", req.SessionId),
					zap.String("agent_id", resolvedAgentID))
			}
		}
	}

	if ag == nil {
		ag, resolvedAgentID, err = s.getAgent(req.AgentId)
		if err != nil {
			return err
		}
	}

	// Generate session ID if not provided
	sessionID := req.SessionId
	if sessionID == "" {
		sessionID = GenerateSessionID()
	}

	// Slot scheduling: install this turn's SlotInfo. Origin comes from the
	// client's own report (gRPC metadata "loom-slot-origin"): "interactive"
	// means a human at a terminal is waiting on this single turn. The stamp
	// is per-request — edge-triggered, never a conversation-lifetime mark. A
	// resumed session classifies IN_FLIGHT from its first call of the turn.
	ctx = installTurnSlotInfo(ctx, sessionResumed, sessionID, req.GetAgentId())

	// Door admission (see enterTurnDoor): batch turns queue at the front
	// door when the active ceiling is reached; interactive turns bypass.
	releaseDoor, doorErr := enterTurnDoor(ctx, s.logger)
	if doorErr != nil {
		return doorErr
	}
	defer releaseDoor()

	// Register manage_ephemeral_agents tool only when the agent config
	// explicitly opts in via tools.builtin. This prevents agents from
	// spawning sub-agents unless the operator has consciously enabled it.
	if s.agentAllowsSpawn(resolvedAgentID) {
		toolNames := ag.ListTools()
		hasManageTool := false
		for _, name := range toolNames {
			if name == "manage_ephemeral_agents" {
				hasManageTool = true
				break
			}
		}
		if !hasManageTool {
			manageTool := builtin.NewManageEphemeralAgentsTool(s, sessionID, resolvedAgentID)
			ag.RegisterTool(manageTool)
			if s.logger != nil {
				s.logger.Debug("Registered manage_ephemeral_agents tool for streaming session",
					zap.String("session_id", sessionID),
					zap.String("agent_id", resolvedAgentID))
			}
		}
	}

	// Spawn workflow sub-agents if this is a workflow coordinator
	if err := s.spawnWorkflowSubAgents(stream.Context(), ag, resolvedAgentID, sessionID); err != nil {
		s.logger.Warn("Failed to spawn workflow sub-agents (workflow may run with limited functionality)",
			zap.String("workflow", resolvedAgentID),
			zap.Error(err))
	}

	// NOTE: We do NOT deregister the coordinator here because:
	// - Sub-agents may still be processing in background
	// - Coordinator needs to stay registered to receive notifications when sub-agents respond
	// - Coordinator persists across multiple StreamWeave calls in the same session
	// - Cleanup happens on session timeout or explicit session end
	//
	// The coordinator's lifecycle is tied to the session, not to a single StreamWeave call.
	// This allows asynchronous workflow responses to trigger coordinator notifications
	// even after the coordinator has returned an initial response to the user.

	// Reset context window if requested (before processing the message)
	if req.ResetContext {
		ag.ResetSessionContext(sessionID)
		if s.logger != nil {
			s.logger.Info("Context window reset before streaming",
				zap.String("session_id", sessionID),
				zap.String("agent_id", resolvedAgentID))
		}
	}

	// Channel to receive agent result
	type agentResult struct {
		resp *agent.Response
		err  error
	}
	resultChan := make(chan agentResult, 1)

	// Channel to receive progress events
	progressChan := make(chan agent.ProgressEvent, 10)

	// Create progress callback that sends events to channel
	progressCallback := newProgressSender(progressChan, stream.Context().Done())

	// Execute agent with progress callback
	go func() {
		resp, err := ag.ChatWithProgress(ctx, sessionID, req.Query, progressCallback)
		resultChan <- agentResult{resp: resp, err: err}
		close(progressChan)
	}()

	// Stream progress events to client
	var finalResult *agentResult
	agentDone := false

	for !agentDone || progressChan != nil {
		select {
		case event, ok := <-progressChan:
			// Receive progress event from agent
			if !ok {
				// Channel closed, all progress events delivered
				progressChan = nil
				continue
			}

			// Convert agent progress to proto format.
			// Sanitize string fields: LLM streaming can produce invalid UTF-8
			// (e.g. multi-byte chars split across chunks), which proto3 rejects.
			protoProgress := &loomv1.WeaveProgress{
				Stage:          convertAgentStageToProto(event.Stage),
				Progress:       event.Progress,
				Message:        sanitizeUTF8(event.Message),
				ToolName:       event.ToolName,
				Timestamp:      event.Timestamp.Unix(),
				PartialContent: sanitizeUTF8(event.PartialContent),
				IsTokenStream:  event.IsTokenStream,
				TokenCount:     event.TokenCount,
				TtftMs:         event.TTFT,
			}

			// Include HITL request if present. The shared converter keeps this
			// stream's card identical to Weave's, context_json included — an
			// ask hold's joined reason travels there.
			if event.HITLRequest != nil {
				protoProgress.HitlRequest = convertHITLRequestToProto(event.HITLRequest)
			}

			// Include tool lifecycle fields if present
			applyToolLifecycleFields(protoProgress, event)
			applyToolInputStreamFields(protoProgress, event)

			// Send to client
			if err := stream.Send(protoProgress); err != nil {
				return err
			}

		case result := <-resultChan:
			// Agent finished - save result
			finalResult = &result
			agentDone = true
			// Continue to drain remaining progress events

		case <-stream.Context().Done():
			return status.Error(codes.Canceled, "client cancelled request")
		}
	}

	// Check final result
	if finalResult == nil {
		return status.Error(codes.Internal, "no result received from agent")
	}

	if finalResult.err != nil {
		// Send a FAILED progress event so the TUI can display the error message
		// before we return the gRPC error. Without this, the client stream ends
		// abruptly and the user sees zero content after many tool calls.
		errContent := sanitizeUTF8(fmt.Sprintf("Agent execution failed: %v", finalResult.err))
		failedProgress := &loomv1.WeaveProgress{
			Stage:          loomv1.ExecutionStage_EXECUTION_STAGE_FAILED,
			Progress:       100,
			Message:        errContent,
			Timestamp:      time.Now().Unix(),
			PartialContent: errContent,
		}
		// Best-effort: if resp has partial content from synthesis fallback, include it
		if finalResult.resp != nil && finalResult.resp.Content != "" {
			failedProgress.PartialContent = sanitizeUTF8(finalResult.resp.Content)
			failedProgress.Message = "Agent completed with errors"
		}
		_ = stream.Send(failedProgress)
		return wrapAgentError(finalResult.err)
	}

	// Send final completion event with result, cost, and context state
	resp := finalResult.resp

	// Build context state snapshot
	var contextState *loomv1.ContextState
	if cs := ag.GetContextState(sessionID); cs != nil {
		contextState = &loomv1.ContextState{
			ActivePattern:     cs.ActivePattern,
			ContextTokensUsed: cs.ContextTokensUsed,
			ContextTokensMax:  cs.ContextTokensMax,
			Rom:               cs.Rom,
			ToolsLoaded:       cs.ToolsLoaded,
		}
	}

	completionProgress := &loomv1.WeaveProgress{
		Stage:     loomv1.ExecutionStage_EXECUTION_STAGE_COMPLETED,
		Progress:  100,
		Message:   "Query completed successfully",
		Timestamp: time.Now().Unix(),
		PartialResult: &loomv1.ExecutionResult{
			Type:     "text",
			DataJson: sanitizeUTF8(resp.Content),
		},
		PartialContent: sanitizeUTF8(resp.Content),
		ContextState:   contextState,
		Cost: &loomv1.CostInfo{
			TotalCostUsd: resp.Usage.CostUSD,
			LlmCost: &loomv1.LLMCost{
				Provider:                 ag.GetLLMProviderName(),
				Model:                    ag.GetLLMModel(),
				InputTokens:              types.SafeInt32(resp.Usage.InputTokens),
				OutputTokens:             types.SafeInt32(resp.Usage.OutputTokens),
				CostUsd:                  resp.Usage.CostUSD,
				CacheReadInputTokens:     types.SafeInt32(resp.Usage.CacheReadInputTokens),
				CacheCreationInputTokens: types.SafeInt32(resp.Usage.CacheCreationInputTokens),
				CostEstimated:            resp.Usage.CostEstimated,
			},
		},
	}

	// Record the terminal result for idempotency joiners (D1 dedupe).
	dedupeFinal = &loomv1.WeaveResponse{
		Text:         sanitizeUTF8(resp.Content),
		SessionId:    sessionID,
		AgentId:      resolvedAgentID,
		ContextState: contextState,
		Cost:         completionProgress.Cost,
	}

	return stream.Send(completionProgress)
}

// spawnWorkflowSubAgents spawns background sub-agents for a workflow coordinator
// agentDisplayName resolves an agent's GUID to the name its peers know it by.
// send_message stamps the sender's GUID, but the team block names peers by
// name — so an unresolved GUID would arrive as a sender the recipient has never
// heard of, and with several workers in flight it could not tell which one
// answered. Falls back to the raw id when no name is registered.
func (s *MultiAgentServer) agentDisplayName(agentID string) string {
	if agentID == "" || s.registry == nil {
		return agentID
	}
	if info, err := s.registry.GetAgentInfo(agentID); err == nil && info.Name != "" {
		return info.Name
	}
	return agentID
}

// turnIdentityContext returns a context detached from the caller's
// cancellation and deadline that carries ONLY its tenant identity. Background
// worker goroutines must outlive the request context that spawned them, but
// the agent turns they drive still reach tenant-scoped stores — the postgres
// HITL store refuses any operation with no user id in context, which would
// instantly deny every held tool call on a background-driven turn. On a
// SQLite deployment the identity is empty and the context behaves exactly like
// context.Background().
func turnIdentityContext(ctx context.Context) context.Context {
	return postgres.ContextWithUserID(context.Background(), postgres.UserIDFromContext(ctx))
}

func (s *MultiAgentServer) spawnWorkflowSubAgents(ctx context.Context, coordinatorAgent *agent.Agent, coordinatorID, sessionID string) error {
	if s.logger != nil {
		s.logger.Debug("spawnWorkflowSubAgents called",
			zap.String("coordinator_id", coordinatorID),
			zap.String("session_id", sessionID))
	}

	// Check if this is a workflow coordinator by looking up its proto config in the registry
	if s.registry == nil {
		if s.logger != nil {
			s.logger.Debug("spawnWorkflowSubAgents: no registry available")
		}
		return nil // No registry available
	}

	// coordinatorID may be a GUID (from getAgent resolution) — resolve to name for config lookup
	protoConfig := s.registry.GetConfig(coordinatorID)
	if protoConfig == nil {
		// Try using the agent's actual name (GetName) since coordinatorID might be a GUID
		agentName := coordinatorAgent.GetName()
		if agentName != coordinatorID {
			protoConfig = s.registry.GetConfig(agentName)
			if protoConfig != nil {
				s.logger.Info("spawnWorkflowSubAgents: resolved GUID to agent name for config lookup",
					zap.String("guid", coordinatorID),
					zap.String("agent_name", agentName))
				coordinatorID = agentName // Use the name from here on
			}
		}
	}
	if protoConfig == nil {
		s.logger.Debug("spawnWorkflowSubAgents: protoConfig is nil",
			zap.String("coordinator_id", coordinatorID))
		return nil // Not a workflow agent
	}
	if protoConfig.Metadata == nil {
		s.logger.Debug("spawnWorkflowSubAgents: protoConfig.Metadata is nil",
			zap.String("coordinator_id", coordinatorID))
		return nil // Not a workflow agent
	}

	role, hasRole := protoConfig.Metadata["role"]
	workflowName, hasWorkflow := protoConfig.Metadata["workflow"]

	s.logger.Debug("spawnWorkflowSubAgents: checking role/workflow",
		zap.String("coordinator_id", coordinatorID),
		zap.Bool("has_role", hasRole),
		zap.String("role", role),
		zap.Bool("has_workflow", hasWorkflow),
		zap.String("workflow_name", workflowName))

	if !hasRole || role != "coordinator" || !hasWorkflow {
		s.logger.Debug("spawnWorkflowSubAgents: not a coordinator",
			zap.Bool("has_role", hasRole),
			zap.String("role", role),
			zap.Bool("has_workflow", hasWorkflow))
		return nil // Not a workflow coordinator
	}

	s.logger.Info("Detected workflow coordinator, initializing workflow",
		zap.String("coordinator", coordinatorID),
		zap.String("workflow", workflowName),
		zap.String("session", sessionID))

	// AUTO-WORKFLOW INITIALIZATION: Load workflow YAML to get communication topics
	// This enables auto-subscribe for coordinator and sub-agents
	homeDir, err := os.UserHomeDir()
	if err != nil {
		s.logger.Warn("Failed to get home directory for workflow auto-init", zap.Error(err))
		homeDir = os.Getenv("HOME")
	}
	workflowPath := filepath.Join(homeDir, ".loom", "workflows", workflowName+".yaml")

	// Extract workflow topic for auto-subscribe
	var workflowTopic string
	if _, statErr := os.Stat(workflowPath); statErr == nil { // #nosec -- workflowPath is filepath.Join(homeDir, ".loom", "workflows", name+".yaml")
		s.logger.Info("Loading workflow definition for auto-subscribe",
			zap.String("path", workflowPath))

		// Load workflow config
		workflowConfig, err := orchestration.LoadWorkflowConfigFromYAML(workflowPath)
		if err != nil {
			s.logger.Warn("Failed to load workflow config (coordinator will require manual subscribe)",
				zap.String("path", workflowPath),
				zap.Error(err))
		} else {
			// Extract communication topic from spec
			if commInterface, ok := workflowConfig.Spec["communication"]; ok {
				if commMap, ok := commInterface.(map[string]interface{}); ok {
					if topic, ok := commMap["topic"].(string); ok && topic != "" {
						workflowTopic = topic

						// Auto-subscribe coordinator to workflow topic
						s.logger.Info("Auto-subscribing coordinator to workflow topic",
							zap.String("coordinator", coordinatorID),
							zap.String("topic", topic))

						if s.messageBus != nil {
							_, err := s.messageBus.Subscribe(ctx, coordinatorID, topic, nil, 100)
							if err != nil {
								s.logger.Warn("Failed to auto-subscribe coordinator",
									zap.String("coordinator", coordinatorID),
									zap.String("topic", topic),
									zap.Error(err))
							} else {
								s.logger.Info("Successfully auto-subscribed coordinator",
									zap.String("coordinator", coordinatorID),
									zap.String("topic", topic))
							}
						}
					}
				}
			}

			// SPAWN SUB-AGENTS: Parse agents list from workflow and spawn them
			if agentsInterface, ok := workflowConfig.Spec["agents"]; ok {
				if agentsList, ok := agentsInterface.([]interface{}); ok {
					s.logger.Info("Spawning workflow sub-agents from workflow definition",
						zap.String("workflow", workflowName),
						zap.Int("num_agents", len(agentsList)))

					for _, agentInterface := range agentsList {
						if agentMap, ok := agentInterface.(map[string]interface{}); ok {
							agentName, _ := agentMap["agent"].(string)
							roleName, _ := agentMap["name"].(string)

							if agentName == "" {
								continue // Skip if no agent name specified
							}

							// Skip the coordinator itself (entrypoint)
							if roleName == "coordinator" || agentName == coordinatorID {
								continue
							}

							// Construct workflow-prefixed agent ID using role name (not agent config name)
							// This ensures IDs match what coordinator sends to: "workflow:role-name"
							nameForID := roleName
							if nameForID == "" {
								nameForID = agentName // fallback to agent config name
							}
							subAgentID := fmt.Sprintf("%s:%s", workflowName, nameForID)

							s.logger.Info("Spawning workflow sub-agent",
								zap.String("sub_agent_id", subAgentID),
								zap.String("agent_name", agentName),
								zap.String("role_name", roleName))

							// Spawn the sub-agent, passing base agent name for registry lookup
							if err := s.autoSpawnWorkflowSubAgent(ctx, subAgentID, agentName); err != nil {
								s.logger.Warn("Failed to spawn workflow sub-agent",
									zap.String("sub_agent_id", subAgentID),
									zap.Error(err))
							}
						}
					}
				}
			}
		}
	}

	// Find all sub-agents with matching workflow from registry
	// After PR #43, agents are keyed by GUID in s.agents map, so we must use registry
	var subAgentIDs []string
	if s.registry != nil {
		configs := s.registry.ListConfigs()
		for _, config := range configs {
			// Skip if not part of this workflow
			if config.Metadata["workflow"] != workflowName {
				continue
			}
			// Skip coordinator (we only want executor sub-agents)
			if config.Metadata["role"] == "coordinator" {
				continue
			}
			// Add sub-agent (format: workflow-name:agent-name)
			subAgentIDs = append(subAgentIDs, config.Name)
		}
	}

	// Fallback: search agents map for workflow-prefixed IDs (for tests without registry)
	if len(subAgentIDs) == 0 {
		s.mu.RLock()
		for _, ag := range s.agents {
			// Try registry config first if available
			if s.registry != nil {
				if config := s.registry.GetConfig(ag.GetName()); config != nil {
					// Check if this agent belongs to the workflow
					if config.Metadata["workflow"] == workflowName && config.Metadata["role"] != "coordinator" {
						subAgentIDs = append(subAgentIDs, config.Name)
					}
					continue
				}
			}
			// Legacy: check if agent name has workflow prefix
			// This handles test cases where agents aren't registered in registry
			agentName := ag.GetName()
			if agentName != coordinatorID && strings.HasPrefix(agentName, workflowName+":") {
				subAgentIDs = append(subAgentIDs, agentName)
			}
		}
		s.mu.RUnlock()
	}

	if len(subAgentIDs) == 0 {
		return fmt.Errorf("no sub-agents found for workflow '%s'", workflowName)
	}

	s.logger.Info("Found workflow sub-agents",
		zap.String("workflow", workflowName),
		zap.Strings("sub_agents", subAgentIDs))

	// Inject workflow communication context into coordinator
	coordinatorCommCtx := &agent.WorkflowCommunicationContext{
		WorkflowName: workflowName,
	}

	// Add subscribed topics (pub-sub)
	if workflowTopic != "" {
		coordinatorCommCtx.SubscribedTopics = []string{workflowTopic}
	}

	// Add available agents for point-to-point communication
	if len(subAgentIDs) > 0 {
		coordinatorCommCtx.AvailableAgents = subAgentIDs
	}

	coordinatorAgent.SetWorkflowCommunicationContext(coordinatorCommCtx)

	s.logger.Info("Injected workflow communication context into coordinator",
		zap.String("coordinator", coordinatorID),
		zap.Strings("subscribed_topics", coordinatorCommCtx.SubscribedTopics),
		zap.Strings("available_agents", coordinatorCommCtx.AvailableAgents))

	// Register coordinator for event-driven message notifications
	coordinatorNotifyChan := make(chan struct{}, 10)

	// Worker goroutines must outlive the request context, but the turns they
	// drive still reach tenant-scoped stores — the postgres HITL store refuses
	// any operation with no user id in context, which would deny every held
	// tool call in microseconds. So every detached worker context derives from
	// the spawning request's identity, never from a bare context.Background().
	turnIdentityCtx := turnIdentityContext(ctx)

	// Create context for coordinator notification handler lifecycle
	coordinatorCtx, coordinatorCancel := context.WithCancel(turnIdentityCtx) // #nosec -- intentional: background worker goroutine that must outlive request context

	// Use composite key: sessionID:agentID to allow multiple concurrent workflow sessions
	coordinatorKey := fmt.Sprintf("%s:%s", sessionID, coordinatorID)

	s.workflowSubAgentsMu.Lock()
	s.workflowSubAgents[coordinatorKey] = &workflowSubAgentContext{
		agent:       coordinatorAgent,
		sessionID:   sessionID,
		workflowID:  workflowName,
		notifyChan:  coordinatorNotifyChan,
		cancelFunc:  coordinatorCancel, // Store cancel func for cleanup on session end
		lastChecked: time.Now(),
	}
	s.workflowSubAgentsMu.Unlock()

	// DO NOT register coordinator channel with MessageQueue
	// Messages are auto-injected when the coordinator is notified by the monitor.
	// ONLY the message queue monitor (StartMessageQueueMonitor) detects pending
	// messages and triggers auto-injection via the event-driven goroutine below.

	s.logger.Info("Registered coordinator for event-driven message notifications (monitor-based)",
		zap.String("coordinator", coordinatorID))

	s.goWorker("coordinator-notification-handler", func() {
		defer func() {
			s.logger.Info("Coordinator notification handler stopped",
				zap.String("coordinator", coordinatorID))
		}()

		for {
			select {
			case <-coordinatorCtx.Done():
				return
			case <-coordinatorNotifyChan:
				// Coordinator has pending messages - retrieve and inject actual message content
				// This makes sub-agent responses visible in the session and triggers coordinator to process them

				// Dequeue message to get actual content
				queueMsg, err := s.messageQueue.Dequeue(turnIdentityCtx, coordinatorID) // #nosec -- intentional: background worker goroutine that must outlive request context
				if err != nil {
					s.logger.Warn("Failed to dequeue message for coordinator",
						zap.String("coordinator", coordinatorID),
						zap.Error(err))
					continue
				}

				if queueMsg == nil {
					// No message available (race condition)
					continue
				}

				// Extract message content from payload
				var messageContent string
				if queueMsg.Payload != nil {
					if valueData := queueMsg.Payload.GetValue(); valueData != nil {
						messageContent = string(valueData)
					} else if ref := queueMsg.Payload.GetReference(); ref != nil {
						// Handle reference-based payloads (resolve from reference store)
						messageContent = fmt.Sprintf("[Reference: %s]", ref.Id)
					}
				}

				if messageContent == "" {
					messageContent = "[Empty message]"
				}

				// Format as a message from the sub-agent
				// This will be stored in the session and visible via SubscribeToSession
				injectedPrompt := fmt.Sprintf("[MESSAGE FROM %s]:\n\n%s", s.agentDisplayName(queueMsg.FromAgent), messageContent)

				s.logger.Info("Injecting sub-agent response into coordinator session",
					zap.String("coordinator", coordinatorID),
					zap.String("from_agent", queueMsg.FromAgent),
					zap.String("message_type", queueMsg.MessageType),
					zap.Int("content_length", len(messageContent)))

				// Inject the actual message content into coordinator's session
				// This triggers the coordinator to process the sub-agent's response and generate a synthesis.
				// chatInjected holds an LLM slot only while Chat runs, and waits
				// out a session another turn is driving (the user's own turn on
				// the coordinator, or a lease left by a crashed process) for the
				// inject policy's total; a session still busy after that has
				// the message deferred below, not charged a delivery.
				s.logger.Info("Coordinator calling Chat() for sub-agent response",
					zap.String("coordinator", coordinatorID))
				err = s.chatInjected(coordinatorCtx, turnIdentityCtx, coordinatorAgent, sessionID, injectedPrompt, 0) // #nosec -- intentional: background worker goroutine that must outlive request context; carries tenant identity only
				s.logger.Info("Coordinator Chat() completed",
					zap.String("coordinator", coordinatorID),
					zap.Bool("has_error", err != nil))

				if injectNotDelivered(err) {
					// The prompt never reached the session. Acknowledging would
					// lose the sub-agent's reply for good; put it back so the
					// queue monitor offers it again: deferred without counting
					// when the session was busy, requeued under the queue's
					// retry limit otherwise.
					s.logger.Warn("Coordinator session unavailable; leaving sub-agent response for redelivery",
						zap.String("coordinator", coordinatorID),
						zap.String("from_agent", queueMsg.FromAgent),
						zap.String("message_id", queueMsg.ID),
						zap.Error(err))
					returnUndelivered(turnIdentityCtx, s.messageQueue, s.logger, queueMsg.ID, err) // #nosec -- intentional: background worker goroutine that must outlive request context
					continue
				}
				if err != nil {
					s.logger.Warn("Failed to inject sub-agent response to coordinator",
						zap.String("coordinator", coordinatorID),
						zap.String("from_agent", queueMsg.FromAgent),
						zap.Error(err))
				}

				// Acknowledge the message
				if ackErr := s.messageQueue.Acknowledge(turnIdentityCtx, queueMsg.ID); ackErr != nil { // #nosec -- intentional: background worker goroutine that must outlive request context
					s.logger.Warn("Failed to acknowledge message",
						zap.String("message_id", queueMsg.ID),
						zap.Error(ackErr))
				}
			}
		}
	})

	// Spawn each sub-agent in a background goroutine with long-lived context
	for _, subAgentID := range subAgentIDs {
		subAgent, _, err := s.getAgent(subAgentID)
		if err != nil {
			s.logger.Warn("Failed to get sub-agent",
				zap.String("sub_agent", subAgentID),
				zap.Error(err))
			continue
		}

		// Generate unique session ID for each sub-agent (not shared with coordinator)
		subAgentSessionID := GenerateSessionID()

		// Create context for sub-agent lifecycle
		subAgentCtx, cancel := context.WithCancel(turnIdentityCtx) // #nosec -- intentional: background worker goroutine that must outlive request context; carries tenant identity only

		// Create notification channel for event-driven message handling
		notifyChan := make(chan struct{}, 10) // Buffered to avoid blocking monitor

		// Use composite key: coordinatorSessionID:subAgentID to allow multiple concurrent workflow sessions
		// This prevents different workflow sessions from cancelling each other's sub-agents
		subAgentKey := fmt.Sprintf("%s:%s", sessionID, subAgentID)

		// Register sub-agent for message notifications
		// CRITICAL: Cancel any existing sub-agent with the same key first to prevent orphaned goroutines
		s.workflowSubAgentsMu.Lock()
		if existingCtx, exists := s.workflowSubAgents[subAgentKey]; exists {
			s.logger.Info("Cancelling existing sub-agent before spawning new one",
				zap.String("agent", subAgentID),
				zap.String("key", subAgentKey),
				zap.String("old_session", existingCtx.sessionID),
				zap.String("new_session", subAgentSessionID))
			existingCtx.cancelFunc() // Cancel the old goroutine
		}
		s.workflowSubAgents[subAgentKey] = &workflowSubAgentContext{
			agent:       subAgent,
			sessionID:   subAgentSessionID,
			workflowID:  workflowName,
			notifyChan:  notifyChan,
			cancelFunc:  cancel,
			lastChecked: time.Now(),
		}
		s.workflowSubAgentsMu.Unlock()

		// Register with message queue for event-driven notifications
		if s.messageQueue != nil {
			s.messageQueue.RegisterNotificationChannel(subAgentID, notifyChan)
		}

		// Inject workflow communication context into sub-agent
		commCtx := &agent.WorkflowCommunicationContext{
			WorkflowName: workflowName,
		}

		// Add subscribed topics (pub-sub)
		if workflowTopic != "" {
			commCtx.SubscribedTopics = []string{workflowTopic}
		}

		// Peers this worker can reach: the coordinator it answers to, first,
		// then its fellow workers. The coordinator is the address a worker
		// actually needs — without it a worker has nowhere to return its
		// result and the workflow stalls after the first delegation.
		availableAgents := []string{coordinatorID}
		for _, otherSubAgentID := range subAgentIDs {
			if otherSubAgentID != subAgentID {
				availableAgents = append(availableAgents, otherSubAgentID)
			}
		}
		commCtx.AvailableAgents = availableAgents

		subAgent.SetWorkflowCommunicationContext(commCtx)

		// Start sub-agent with notification channel (pass subAgentKey for deregistration)
		s.goWorker("workflow-sub-agent", func() {
			s.runWorkflowSubAgent(subAgentCtx, subAgent, subAgentID, subAgentKey, subAgentSessionID, workflowName, notifyChan)
		})

		// AUTO-SUBSCRIBE SUB-AGENT: Subscribe sub-agent to workflow topic for pub-sub communication
		// This allows sub-agents to receive broadcasts from coordinator and other sub-agents
		if s.messageBus != nil && workflowTopic != "" {
			s.logger.Info("Auto-subscribing sub-agent to workflow topic",
				zap.String("sub_agent", subAgentID),
				zap.String("topic", workflowTopic))

			subID, err := s.messageBus.Subscribe(ctx, subAgentID, workflowTopic, nil, 100)
			if err != nil {
				s.logger.Warn("Failed to auto-subscribe sub-agent",
					zap.String("sub_agent", subAgentID),
					zap.String("topic", workflowTopic),
					zap.Error(err))
			} else {
				s.logger.Info("Successfully auto-subscribed sub-agent",
					zap.String("sub_agent", subAgentID),
					zap.String("topic", workflowTopic))

				// Register broadcast notification channel for auto-injection
				broadcastNotifyChan := make(chan struct{}, 10)
				s.messageBus.RegisterNotificationChannel(subID.ID, broadcastNotifyChan)
				s.logger.Info("Registered broadcast notification channel for sub-agent",
					zap.String("sub_agent", subAgentID),
					zap.String("subscription_id", subID.ID))

				// Start broadcast notification handler for sub-agent
				s.goWorker("sub-agent-broadcast-handler", func() {
					s.runSubAgentBroadcastHandler(subAgentCtx, subAgentKey, subAgent, subAgentSessionID, subAgentID, subID.ID, broadcastNotifyChan)
				})
			}
		}
	}

	// NEW: Detect if coordinator has subscribed to any topics (for broadcast auto-injection)
	if s.messageBus != nil {
		coordinatorSubscriptions := s.messageBus.GetSubscriptionsByAgent(coordinatorID)

		if len(coordinatorSubscriptions) > 0 {
			s.logger.Info("Enabling broadcast auto-injection for coordinator",
				zap.String("coordinator", coordinatorID),
				zap.Int("subscription_count", len(coordinatorSubscriptions)))

			// Register notification channels for each subscription
			var subscriptionIDs, subscriptionTopics []string
			var notifyChannels []chan struct{}

			for _, sub := range coordinatorSubscriptions {
				notifyChan := make(chan struct{}, 10)
				s.messageBus.RegisterNotificationChannel(sub.ID, notifyChan)

				subscriptionIDs = append(subscriptionIDs, sub.ID)
				subscriptionTopics = append(subscriptionTopics, sub.Topic)
				notifyChannels = append(notifyChannels, notifyChan)
			}

			// Update context with broadcast fields
			var broadcastCtx context.Context
			s.workflowSubAgentsMu.Lock()
			if ctx, exists := s.workflowSubAgents[coordinatorKey]; exists {
				ctx.subscriptionIDs = subscriptionIDs
				ctx.subscriptionTopics = subscriptionTopics
				ctx.notifyChannels = notifyChannels

				var broadcastCancel context.CancelFunc
				broadcastCtx, broadcastCancel = context.WithCancel(turnIdentityCtx) // #nosec -- intentional: background worker goroutine that must outlive request context; carries tenant identity only
				ctx.broadcastCancelFunc = broadcastCancel
				ctx.broadcastNotifyChan = make(chan struct{}, 10)
			}
			s.workflowSubAgentsMu.Unlock()

			// Start broadcast notification goroutine
			s.goWorker("coordinator-broadcast-handler", func() {
				s.runCoordinatorBroadcastHandler(broadcastCtx, coordinatorKey,
					coordinatorAgent, sessionID, coordinatorID)
			})
		}
	}

	return nil
}

// runCoordinatorBroadcastHandler is an event-driven notification handler for broadcast messages.
// It monitors multiple subscription notification channels and processes broadcast messages
// when they arrive, injecting them into the coordinator's conversation.
func (s *MultiAgentServer) runCoordinatorBroadcastHandler(
	ctx context.Context,
	coordinatorKey string,
	coordinatorAgent *agent.Agent,
	sessionID string,
	coordinatorID string,
) {
	defer func() {
		if r := recover(); r != nil {
			s.logger.Error("Broadcast handler panic",
				zap.String("coordinator", coordinatorID),
				zap.Any("panic", r))
		}
		s.logger.Info("Broadcast handler stopped",
			zap.String("coordinator", coordinatorID))
	}()

	for {
		// Get notification channels from context
		s.workflowSubAgentsMu.RLock()
		workflowCtx, exists := s.workflowSubAgents[coordinatorKey]
		if !exists {
			s.workflowSubAgentsMu.RUnlock()
			return
		}
		notifyChannels := workflowCtx.notifyChannels
		subscriptionIDs := workflowCtx.subscriptionIDs
		s.workflowSubAgentsMu.RUnlock()

		if len(notifyChannels) == 0 {
			return
		}

		// Build dynamic select cases (context + notification channels)
		cases := make([]reflect.SelectCase, len(notifyChannels)+1)
		cases[0] = reflect.SelectCase{
			Dir:  reflect.SelectRecv,
			Chan: reflect.ValueOf(ctx.Done()),
		}
		for i, ch := range notifyChannels {
			cases[i+1] = reflect.SelectCase{
				Dir:  reflect.SelectRecv,
				Chan: reflect.ValueOf(ch),
			}
		}

		// Wait for notification
		chosen, _, _ := reflect.Select(cases)
		if chosen == 0 {
			return // Context canceled
		}

		// Log which subscription triggered
		if chosen > 0 && chosen <= len(subscriptionIDs) {
			s.logger.Debug("Broadcast notification received",
				zap.String("coordinator", coordinatorID),
				zap.String("subscription_id", subscriptionIDs[chosen-1]))
		}

		// Process messages from all subscriptions
		s.processCoordinatorBroadcastMessages(ctx, coordinatorKey,
			coordinatorAgent, sessionID, coordinatorID)
	}
}

// processCoordinatorBroadcastMessages drains broadcast messages from all coordinator
// subscriptions and injects them into the coordinator's conversation.
func (s *MultiAgentServer) processCoordinatorBroadcastMessages(
	ctx context.Context,
	coordinatorKey string,
	coordinatorAgent *agent.Agent,
	sessionID string,
	coordinatorID string,
) {
	// Get subscription IDs
	s.workflowSubAgentsMu.RLock()
	workflowCtx, exists := s.workflowSubAgents[coordinatorKey]
	if !exists {
		s.workflowSubAgentsMu.RUnlock()
		return
	}
	subscriptionIDs := workflowCtx.subscriptionIDs
	s.workflowSubAgentsMu.RUnlock()

	// Get subscription objects
	var subscriptions []*communication.Subscription
	for _, subID := range subscriptionIDs {
		if sub := s.messageBus.GetSubscription(subID); sub != nil {
			subscriptions = append(subscriptions, sub)
		}
	}

	// Non-blocking drain from all subscription channels
	type BroadcastMessage struct {
		msg   *loomv1.BusMessage
		topic string
	}
	var messages []BroadcastMessage

	for _, sub := range subscriptions {
		for {
			select {
			case msg := <-sub.Channel:
				messages = append(messages, BroadcastMessage{msg, sub.Topic})
			default:
				goto nextSubscription
			}
		}
	nextSubscription:
	}

	if len(messages) == 0 {
		s.logger.Debug("No broadcast messages to process",
			zap.String("coordinator", coordinatorID))
		return
	}

	s.logger.Info("Processing broadcast messages for coordinator",
		zap.String("coordinator", coordinatorID),
		zap.Int("message_count", len(messages)))

	// Inject each message
	for _, busMsg := range messages {
		msg := busMsg.msg

		// Skip self-messages
		if msg.FromAgent == coordinatorID {
			s.logger.Debug("Skipping self-message",
				zap.String("coordinator", coordinatorID),
				zap.String("message_id", msg.Id))
			continue
		}

		// Extract content
		var content string
		if msg.Payload != nil {
			if value := msg.Payload.GetValue(); value != nil {
				content = string(value)
			} else if ref := msg.Payload.GetReference(); ref != nil {
				content = fmt.Sprintf("[Reference: %s]", ref.Id)
			}
		}
		if content == "" {
			content = "[Empty message]"
		}

		// Format with topic and sender
		injectedPrompt := fmt.Sprintf(
			"[BROADCAST on topic '%s' FROM %s]:\n\n%s",
			busMsg.topic, msg.FromAgent, content)

		s.logger.Info("Injecting broadcast message into coordinator session",
			zap.String("coordinator", coordinatorID),
			zap.String("from_agent", msg.FromAgent),
			zap.String("topic", busMsg.topic),
			zap.Int("content_length", len(content)))

		// Inject message on a context carrying the worker's tenant identity but
		// not its cancellation, so a worker shutdown cannot kill a turn mid-flight
		// while tenant-scoped stores (the postgres HITL store) stay reachable.
		// A busy session (the user's turn on the coordinator) is waited out; the
		// LLM slot is held only while a Chat runs.
		err := s.chatInjected(ctx, turnIdentityContext(ctx), coordinatorAgent, sessionID, injectedPrompt, 30*time.Second)

		if injectNotDelivered(err) {
			if ctx.Err() != nil {
				s.logger.Info("Context canceled while delivering broadcast injection",
					zap.String("coordinator", coordinatorID))
				return
			}
			// A broadcast is not redelivered by a queue of its own, so a busy
			// one is put on the message queue.
			if errors.Is(err, agent.ErrSessionBusy) && s.messageQueue != nil {
				// Busy past the wait: queued, delivered when the session is
				// free, never charged a delivery for the busy refusals.
				if qErr := queueBroadcast(turnIdentityContext(ctx), s.messageQueue, coordinatorID, msg.FromAgent, busMsg.topic, content); qErr == nil {
					s.logger.Info("Broadcast queued: the coordinator's session is busy past the wait",
						zap.String("coordinator", coordinatorID),
						zap.String("from_agent", msg.FromAgent),
						zap.String("topic", busMsg.topic))
					continue
				} else {
					err = fmt.Errorf("%w; queueing it: %w", err, qErr)
				}
			}
			s.logger.Error("Broadcast message dropped: the coordinator's session stayed unavailable",
				zap.String("coordinator", coordinatorID),
				zap.String("from_agent", msg.FromAgent),
				zap.String("topic", busMsg.topic),
				zap.Error(err))
			continue
		}
		if err != nil {
			s.logger.Warn("Failed to inject broadcast message",
				zap.String("coordinator", coordinatorID),
				zap.String("from_agent", msg.FromAgent),
				zap.String("topic", busMsg.topic),
				zap.Error(err))
		} else {
			s.logger.Info("Successfully injected broadcast message",
				zap.String("coordinator", coordinatorID),
				zap.String("from_agent", msg.FromAgent),
				zap.String("topic", busMsg.topic))
		}
	}
}

// queueBroadcast hands a broadcast the session could not take now to the
// durable queue, so it is delivered when the session is free. A bus message,
// once read, cannot be put back on the bus, and a session busy with a long
// turn outlasts the inject policy's wait; dropping the broadcast then would
// lose it, so it joins the queue, where a busy session never uses up a
// message. The queued path renders it as a message from its sender; the
// topic rides in the text and the metadata.
func queueBroadcast(ctx context.Context, q *communication.MessageQueue, toAgent, fromAgent, topic, content string) error {
	return q.Enqueue(ctx, &communication.QueueMessage{
		ToAgent:     toAgent,
		FromAgent:   fromAgent,
		MessageType: "broadcast",
		Payload: &loomv1.MessagePayload{Data: &loomv1.MessagePayload_Value{
			Value: []byte(fmt.Sprintf("[BROADCAST on topic '%s']:\n\n%s", topic, content))}},
		Metadata: map[string]string{"topic": topic},
	})
}

// returnUndelivered puts a queued message the session did not hear back for
// the queue monitor to offer again. A session busy with another turn has not
// heard it: it is deferred, without counting against its retries, since a
// busy session is not a failed attempt; a busy session never uses up a
// message's retries. Any other reason the prompt never arrived counts as a
// delivery, and the queue's retry limit bounds how often that happens.
func returnUndelivered(ctx context.Context, q *communication.MessageQueue, logger *zap.Logger, id string, cause error) {
	if errors.Is(cause, agent.ErrSessionBusy) {
		if err := q.Defer(ctx, id); err != nil {
			logger.Error("Session busy and the message could not be deferred; it is lost",
				zap.String("message_id", id), zap.Error(err))
		}
		return
	}
	if err := q.Requeue(ctx, id); err != nil {
		logger.Error("Message could not be requeued and is lost",
			zap.String("message_id", id), zap.Error(err))
	}
}

// runSubAgentBroadcastHandler listens for broadcast notifications for a sub-agent
// and auto-injects messages into the sub-agent's conversation.
func (s *MultiAgentServer) runSubAgentBroadcastHandler(
	ctx context.Context,
	subAgentKey string,
	subAgent *agent.Agent,
	sessionID string,
	subAgentID string,
	subscriptionID string,
	notifyChan chan struct{},
) {
	defer func() {
		if r := recover(); r != nil {
			s.logger.Error("Sub-agent broadcast handler panic",
				zap.String("sub_agent", subAgentID),
				zap.Any("panic", r))
		}
		s.logger.Info("Sub-agent broadcast handler stopped",
			zap.String("sub_agent", subAgentID))
	}()

	for {
		// Wait for notification
		select {
		case <-ctx.Done():
			return // Context canceled
		case <-notifyChan:
			// Process messages
			s.processSubAgentBroadcastMessages(ctx, subAgentKey, subAgent, sessionID, subAgentID, subscriptionID)
		}
	}
}

// processSubAgentBroadcastMessages drains broadcast messages from the sub-agent's
// subscription and injects them into the sub-agent's conversation.
func (s *MultiAgentServer) processSubAgentBroadcastMessages(
	ctx context.Context,
	subAgentKey string,
	subAgent *agent.Agent,
	sessionID string,
	subAgentID string,
	subscriptionID string,
) {
	// Get subscription
	sub := s.messageBus.GetSubscription(subscriptionID)
	if sub == nil {
		s.logger.Warn("Subscription not found for sub-agent",
			zap.String("sub_agent", subAgentID),
			zap.String("subscription_id", subscriptionID))
		return
	}

	// Non-blocking drain from subscription channel
	var messages []*loomv1.BusMessage
	for {
		select {
		case msg := <-sub.Channel:
			messages = append(messages, msg)
		default:
			goto done
		}
	}
done:

	if len(messages) == 0 {
		s.logger.Debug("No broadcast messages to process for sub-agent",
			zap.String("sub_agent", subAgentID))
		return
	}

	s.logger.Info("Processing broadcast messages for sub-agent",
		zap.String("sub_agent", subAgentID),
		zap.Int("message_count", len(messages)))

	// Inject each message
	for _, msg := range messages {
		// Skip self-messages
		if msg.FromAgent == subAgentID {
			continue
		}

		// Extract content
		var content string
		if msg.Payload != nil {
			if value := msg.Payload.GetValue(); value != nil {
				content = string(value)
			} else if ref := msg.Payload.GetReference(); ref != nil {
				content = fmt.Sprintf("[Reference: %s]", ref.Id)
			}
		}
		if content == "" {
			content = "[Empty message]"
		}

		// Format with topic and sender
		injectedPrompt := fmt.Sprintf(
			"[BROADCAST on topic '%s' FROM %s]:\n\n%s",
			sub.Topic, msg.FromAgent, content)

		// Inject message on a context carrying the worker's tenant identity but
		// not its cancellation, and wait out a busy session (see
		// processCoordinatorBroadcastMessages).
		err := s.chatInjected(ctx, turnIdentityContext(ctx), subAgent, sessionID, injectedPrompt, 30*time.Second)

		if injectNotDelivered(err) {
			if ctx.Err() != nil {
				s.logger.Info("Context canceled while delivering broadcast injection",
					zap.String("sub_agent", subAgentID))
				return
			}
			if errors.Is(err, agent.ErrSessionBusy) && s.messageQueue != nil {
				if qErr := queueBroadcast(turnIdentityContext(ctx), s.messageQueue, subAgentID, msg.FromAgent, sub.Topic, content); qErr == nil {
					s.logger.Info("Broadcast queued: the sub-agent's session is busy past the wait",
						zap.String("sub_agent", subAgentID),
						zap.String("from_agent", msg.FromAgent),
						zap.String("topic", sub.Topic))
					continue
				} else {
					err = fmt.Errorf("%w; queueing it: %w", err, qErr)
				}
			}
			s.logger.Error("Broadcast message dropped: the sub-agent's session stayed unavailable",
				zap.String("sub_agent", subAgentID),
				zap.String("from_agent", msg.FromAgent),
				zap.String("topic", sub.Topic),
				zap.Error(err))
			continue
		}
		if err != nil {
			s.logger.Warn("Failed to inject broadcast message to sub-agent",
				zap.String("sub_agent", subAgentID),
				zap.String("from_agent", msg.FromAgent),
				zap.String("topic", sub.Topic),
				zap.Error(err))
		} else {
			s.logger.Info("Successfully injected broadcast message to sub-agent",
				zap.String("sub_agent", subAgentID),
				zap.String("from_agent", msg.FromAgent),
				zap.String("topic", sub.Topic))
		}
	}
}

// goWorker starts fn as a tracked background worker goroutine. Every detached
// goroutine that logs through s.logger must start here so that
// ShutdownBackgroundWorkers can join it before the logger's sink is torn
// down. Once shutdown has begun, admission is closed: goWorker returns false
// and fn never runs — otherwise a request racing shutdown could register a
// worker after the join had already completed. name identifies the worker in
// the refusal log.
func (s *MultiAgentServer) goWorker(name string, fn func()) bool {
	s.backgroundWorkerMu.Lock()
	if s.backgroundWorkerShutdown {
		s.backgroundWorkerMu.Unlock()
		s.logger.Debug("Background worker refused: shutdown in progress",
			zap.String("worker", name))
		return false
	}
	s.backgroundWorkerWG.Add(1)
	s.backgroundWorkerMu.Unlock()

	go func() { // #nosec G118 -- intentional: background worker goroutine that must outlive request context
		defer s.backgroundWorkerWG.Done()
		fn()
	}()
	return true
}

// ShutdownBackgroundWorkers closes worker admission, cancels every tracked
// background worker context, and blocks until all workers have exited or ctx
// is done, returning ctx.Err() in the latter case. Workers log on the way
// out, so call this before tearing down the logger's sink (a test's zaptest
// logger, process shutdown) — a sink that is gone first is a data race
// (observed as zaptest writes after test completion).
//
// Cancellation covers the workflow worker contexts (message + broadcast) and
// the spawned-agent contexts (monitor + loop); MCP re-indexers self-expire
// within 10s. Contexts owned by the caller — the queue monitor's, from
// StartMessageQueueMonitor — must be cancelled before calling, or the join
// blocks on them until ctx expires. Admission stays closed afterwards: the
// server cannot start background workers again.
func (s *MultiAgentServer) ShutdownBackgroundWorkers(ctx context.Context) error {
	s.backgroundWorkerMu.Lock()
	s.backgroundWorkerShutdown = true
	s.backgroundWorkerMu.Unlock()

	s.cancelBackgroundWorkers()

	done := make(chan struct{})
	go func() {
		s.backgroundWorkerWG.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// cancelBackgroundWorkers cancels every tracked workflow worker context
// (message + broadcast) and every spawned-agent context (monitor + loop)
// without waiting. ShutdownBackgroundWorkers pairs this with the WaitGroup
// join; when the queue monitor runs, its shutdown sweep already cancels the
// workflow workers.
func (s *MultiAgentServer) cancelBackgroundWorkers() {
	s.workflowSubAgentsMu.Lock()
	for _, wctx := range s.workflowSubAgents {
		if wctx.cancelFunc != nil {
			wctx.cancelFunc()
		}
		if wctx.broadcastCancelFunc != nil {
			wctx.broadcastCancelFunc()
		}
	}
	s.workflowSubAgentsMu.Unlock()

	s.spawnedAgentsMu.Lock()
	for _, sp := range s.spawnedAgents {
		if sp.loopCancelFunc != nil {
			sp.loopCancelFunc()
		}
		if sp.cancelFunc != nil {
			sp.cancelFunc()
		}
	}
	s.spawnedAgentsMu.Unlock()
}

// StartMessageQueueMonitor starts a background goroutine that monitors the message queue
// and notifies workflow sub-agents when they have pending messages (event-driven, not polling).
func (s *MultiAgentServer) StartMessageQueueMonitor(ctx context.Context) {
	if s.messageQueue == nil {
		s.logger.Warn("Message queue not configured, skipping queue monitor")
		return
	}

	s.logger.Info("Starting message queue monitor for event-driven agent notifications")

	s.goWorker("message-queue-monitor", func() {
		ticker := time.NewTicker(1 * time.Second) // Check queue every second (cheap, no LLM calls)
		defer ticker.Stop()

		// Cleanup all coordinators and sub-agents when monitor stops
		defer func() {
			s.workflowSubAgentsMu.Lock()
			defer s.workflowSubAgentsMu.Unlock()

			for agentID, subAgentCtx := range s.workflowSubAgents {
				// Cancel MessageQueue goroutine
				if subAgentCtx.cancelFunc != nil {
					subAgentCtx.cancelFunc()
				}

				// Cancel Broadcast goroutine
				if subAgentCtx.broadcastCancelFunc != nil {
					subAgentCtx.broadcastCancelFunc()
				}

				// Unregister broadcast notification channels
				if s.messageBus != nil && len(subAgentCtx.subscriptionIDs) > 0 {
					for _, subID := range subAgentCtx.subscriptionIDs {
						s.messageBus.UnregisterNotificationChannel(subID)
					}
				}

				// Unregister from message queue
				if s.messageQueue != nil {
					s.messageQueue.UnregisterNotificationChannel(agentID)
				}

				s.logger.Debug("Cleaned up workflow agent on shutdown",
					zap.String("agent", agentID))
			}

			// Clear the map
			s.workflowSubAgents = make(map[string]*workflowSubAgentContext)
		}()

		for {
			select {
			case <-ctx.Done():
				s.logger.Info("Message queue monitor stopped - cleaning up workflow agents")
				return
			case <-ticker.C:
				// Get agents with pending messages
				agentsWithMessages := s.messageQueue.GetAgentsWithPendingMessages(ctx)

				for _, agentID := range agentsWithMessages {
					// Check if this is a workflow sub-agent we're tracking
					// Since we now use composite keys (coordinatorSessionID:agentID), we need to find matching entries
					s.workflowSubAgentsMu.RLock()
					var matchingContexts []*workflowSubAgentContext
					for key, ctx := range s.workflowSubAgents {
						// Check if the key ends with ":agentID"
						if len(key) > len(agentID)+1 && key[len(key)-len(agentID)-1:] == ":"+agentID {
							matchingContexts = append(matchingContexts, ctx)
						}
					}
					s.workflowSubAgentsMu.RUnlock()

					if len(matchingContexts) > 0 {
						// Notify all matching sub-agents (different sessions may have same sub-agent)
						for _, subAgentCtx := range matchingContexts {
							select {
							case subAgentCtx.notifyChan <- struct{}{}:
								// Notified workflow agent
							default:
								// Channel full, agent already has pending notification
							}
						}
					} else {
						// WORKFLOW AUTO-SPAWN: Check if this is a workflow sub-agent that needs spawning
						// Format: "workflow-name:agent-id" (contains colon)
						if strings.Contains(agentID, ":") {
							// Try to spawn this workflow sub-agent
							if err := s.autoSpawnWorkflowSubAgent(ctx, agentID); err != nil {
								s.logger.Warn("Failed to auto-spawn workflow sub-agent",
									zap.String("agent", agentID),
									zap.Error(err))
							}
						}
					}
				}
			}
		}
	})
}

// autoSpawnWorkflowSubAgent automatically spawns a workflow sub-agent when the monitor detects
// pending messages for it. This handles the case where workflows are registered post-startup
// (e.g., by weaver) and messages arrive before the coordinator connects.
func (s *MultiAgentServer) autoSpawnWorkflowSubAgent(ctx context.Context, agentID string, baseAgentNames ...string) error {
	// Parse workflow name from agent ID (format: "workflow-name:role-name")
	parts := strings.SplitN(agentID, ":", 2)
	if len(parts) != 2 {
		return fmt.Errorf("invalid workflow agent ID format: %s", agentID)
	}
	workflowName := parts[0]
	roleName := parts[1]

	// Determine base agent name for registry lookup
	// If explicit base agent name provided, use it; otherwise fall back to role name
	baseAgentName := roleName
	if len(baseAgentNames) > 0 && baseAgentNames[0] != "" {
		baseAgentName = baseAgentNames[0]
	}

	s.logger.Info("Auto-spawning workflow sub-agent",
		zap.String("agent", agentID),
		zap.String("workflow", workflowName),
		zap.String("role_name", roleName),
		zap.String("base_agent", baseAgentName))

	// Try to get the agent from registry using the workflow-prefixed ID first
	subAgent, _, err := s.getAgent(agentID)
	if err != nil {
		// If not found with workflow prefix, try the base agent name
		s.logger.Debug("Agent not found with workflow prefix, trying base name",
			zap.String("workflow_prefixed", agentID),
			zap.String("base_name", baseAgentName))

		subAgent, _, err = s.getAgent(baseAgentName)
		if err != nil {
			// Last resort: search registry for agent with matching workflow metadata
			// This handles the case where the monitor auto-spawns without knowing the base agent name
			if s.registry != nil {
				configs := s.registry.ListConfigs()
				for _, config := range configs {
					if config.Metadata["workflow"] == workflowName && config.Metadata["role"] != "coordinator" {
						// Check if this agent's name matches the role name pattern
						// e.g., "dnd-world-builder" might be the agent for role "world-builder"
						if strings.HasSuffix(config.Name, roleName) || strings.Contains(config.Name, roleName) {
							s.logger.Info("Found matching agent in registry via workflow metadata search",
								zap.String("role_name", roleName),
								zap.String("found_agent", config.Name))
							subAgent, _, err = s.getAgent(config.Name)
							if err == nil {
								break
							}
						}
					}
				}
			}
			if subAgent == nil {
				return fmt.Errorf("failed to get agent (tried '%s', '%s', and registry search): %w", agentID, baseAgentName, err)
			}
		}
	}

	// Generate unique session ID for this sub-agent
	subAgentSessionID := GenerateSessionID()

	// Create notification channel
	notifyChan := make(chan struct{}, 10)

	// Create context for sub-agent lifecycle
	subAgentCtx, cancel := context.WithCancel(turnIdentityContext(ctx)) // #nosec -- intentional: background worker goroutine that must outlive request context; carries tenant identity only

	// Use special composite key for auto-spawned agents: "auto:agentID"
	// This allows us to track them separately from coordinator-spawned agents
	subAgentKey := fmt.Sprintf("auto:%s", agentID)

	// Register sub-agent for message notifications
	s.workflowSubAgentsMu.Lock()
	// Cancel any existing auto-spawned agent with the same key
	if existingCtx, exists := s.workflowSubAgents[subAgentKey]; exists {
		s.logger.Info("Cancelling existing auto-spawned sub-agent before re-spawning",
			zap.String("agent", agentID),
			zap.String("key", subAgentKey))
		existingCtx.cancelFunc()
	}
	s.workflowSubAgents[subAgentKey] = &workflowSubAgentContext{
		agent:       subAgent,
		sessionID:   subAgentSessionID,
		workflowID:  workflowName,
		notifyChan:  notifyChan,
		cancelFunc:  cancel,
		lastChecked: time.Now(),
	}
	s.workflowSubAgentsMu.Unlock()

	// Register with message queue for event-driven notifications
	if s.messageQueue != nil {
		s.messageQueue.RegisterNotificationChannel(agentID, notifyChan)
	}

	// Start sub-agent goroutine
	if !s.goWorker("auto-spawned-workflow-sub-agent", func() {
		s.runWorkflowSubAgent(subAgentCtx, subAgent, agentID, subAgentKey, subAgentSessionID, workflowName, notifyChan)
	}) {
		return fmt.Errorf("server is shutting down; refusing to auto-spawn workflow sub-agent %s", agentID)
	}

	return nil
}

// runWorkflowSubAgent runs a workflow sub-agent that processes messages from the coordinator.
// Uses event-driven notifications via notifyChan instead of polling.
// subAgentKey is the composite key "coordinatorSessionID:agentID" used for registration/deregistration.
func (s *MultiAgentServer) runWorkflowSubAgent(ctx context.Context, ag *agent.Agent, agentID, subAgentKey, sessionID, workflowName string, notifyChan <-chan struct{}) {
	s.logger.Info("Workflow sub-agent started (event-driven)",
		zap.String("agent", agentID),
		zap.String("key", subAgentKey),
		zap.String("workflow", workflowName),
		zap.String("session", sessionID))

	defer func() {
		// Deregister sub-agent when stopping (use composite key)
		s.workflowSubAgentsMu.Lock()
		delete(s.workflowSubAgents, subAgentKey)
		s.workflowSubAgentsMu.Unlock()

		// Unregister from message queue (use agent ID, not composite key)
		if s.messageQueue != nil {
			s.messageQueue.UnregisterNotificationChannel(agentID)
		}

		s.logger.Info("Workflow sub-agent stopped",
			zap.String("agent", agentID),
			zap.String("key", subAgentKey),
			zap.String("workflow", workflowName))
	}()

	// Wait for message notifications (event-driven, no polling!)
	// No initialization prompt needed - sub-agent has instructions in its system prompt
	for {
		select {
		case <-ctx.Done():
			return
		case <-notifyChan:
			// Received notification of pending message
			s.logger.Info("Workflow sub-agent notified of pending message",
				zap.String("agent", agentID))

			// Dequeue and inject pending queue messages. The LLM concurrency
			// slot (prevents rate limiting) is taken inside chatInjected, only
			// while a Chat runs.
			var err error
			if s.messageQueue != nil {
				var queuedMessages []string
				var messageIDs []string
				for {
					msg, deqErr := s.messageQueue.Dequeue(ctx, agentID)
					if deqErr != nil || msg == nil {
						break // No more messages
					}

					// Track message ID for later acknowledgment
					messageIDs = append(messageIDs, msg.ID)

					// Extract content from payload
					var content string
					if msg.Payload != nil {
						if value := msg.Payload.GetValue(); value != nil {
							content = string(value)
						} else if ref := msg.Payload.GetReference(); ref != nil {
							content = fmt.Sprintf("[Reference: %s]", ref.Id)
						}
					}
					if content == "" {
						content = "[Empty message]"
					}

					// Format with sender info. The label matches the one the
					// team block tells the agent to expect, so the cue it was
					// taught to recognise is the cue it receives.
					formatted := fmt.Sprintf(
						"[MESSAGE FROM %s]:\n\n%s",
						s.agentDisplayName(msg.FromAgent), content)
					queuedMessages = append(queuedMessages, formatted)
				}

				if len(queuedMessages) > 0 {
					// Inject all queued messages into the conversation
					allMessages := strings.Join(queuedMessages, "\n\n---\n\n")
					s.logger.Info("Sub-agent processing dequeued messages",
						zap.String("agent", agentID),
						zap.Int("message_count", len(queuedMessages)))

					// Use the parent context directly (no timeout) to allow sub-agent full time to process
					// The agent's own config has max_turns and timeout_seconds configured
					err = s.chatInjected(ctx, ctx, ag, sessionID, allMessages, 0)

					if injectNotDelivered(err) {
						// The prompt never reached the session (busy, or the
						// worker is stopping). The messages are in flight and
						// nothing else returns them, so put them back for the
						// queue monitor to offer again.
						requeueCtx := turnIdentityContext(ctx)
						for _, msgID := range messageIDs {
							returnUndelivered(requeueCtx, s.messageQueue, s.logger, msgID, err)
						}
						s.logger.Warn("Sub-agent session unavailable; left messages for redelivery",
							zap.String("agent", agentID),
							zap.Int("count", len(messageIDs)),
							zap.Error(err))
					}

					// Acknowledge all messages after successful processing
					if err == nil {
						for _, msgID := range messageIDs {
							if ackErr := s.messageQueue.Acknowledge(ctx, msgID); ackErr != nil {
								s.logger.Warn("Failed to acknowledge message",
									zap.String("agent", agentID),
									zap.String("message_id", msgID),
									zap.Error(ackErr))
							}
						}
						s.logger.Info("Acknowledged all processed messages",
							zap.String("agent", agentID),
							zap.Int("count", len(messageIDs)))
					}
				} else {
					s.logger.Debug("No queue messages to process",
						zap.String("agent", agentID))
				}
			} else {
				s.logger.Debug("Message queue not available",
					zap.String("agent", agentID))
			}

			s.logger.Info("Sub-agent Chat() completed",
				zap.String("agent", agentID),
				zap.Bool("has_error", err != nil))

			if err != nil {
				s.logger.Warn("Workflow sub-agent message check failed",
					zap.String("agent", agentID),
					zap.Error(err))

				// Increment failure counter and apply exponential backoff
				s.workflowSubAgentsMu.Lock()
				if subAgentCtx, exists := s.workflowSubAgents[subAgentKey]; exists {
					subAgentCtx.consecutiveFailures++
					failures := subAgentCtx.consecutiveFailures

					// Exponential backoff: 1s, 2s, 4s, 8s, 16s, 32s (capped at 32s)
					backoffSeconds := min(1<<(failures-1), 32)
					backoffDuration := time.Duration(backoffSeconds) * time.Second

					s.logger.Info("Applying exponential backoff after failure",
						zap.String("agent", agentID),
						zap.Int("consecutive_failures", failures),
						zap.Duration("backoff", backoffDuration))

					subAgentCtx.lastChecked = time.Now()
					s.workflowSubAgentsMu.Unlock()

					// Sleep with context cancellation support
					select {
					case <-time.After(backoffDuration):
						// Backoff completed
					case <-ctx.Done():
						// Context cancelled during backoff
						return
					}
				} else {
					s.workflowSubAgentsMu.Unlock()
				}
			} else {
				// Success - reset failure counter
				s.workflowSubAgentsMu.Lock()
				if subAgentCtx, exists := s.workflowSubAgents[subAgentKey]; exists {
					if subAgentCtx.consecutiveFailures > 0 {
						s.logger.Info("Sub-agent recovered after failures",
							zap.String("agent", agentID),
							zap.Int("previous_failures", subAgentCtx.consecutiveFailures))
						subAgentCtx.consecutiveFailures = 0
					}
					subAgentCtx.lastChecked = time.Now()
				}
				s.workflowSubAgentsMu.Unlock()
			}
		}
	}
}

// CreatePattern creates a new pattern at runtime for a specific agent.
func (s *MultiAgentServer) CreatePattern(ctx context.Context, req *loomv1.CreatePatternRequest) (*loomv1.CreatePatternResponse, error) {
	// Validate request
	if req.AgentId == "" {
		return &loomv1.CreatePatternResponse{
			Success: false,
			Error:   "agent_id is required",
		}, nil
	}
	if req.Name == "" {
		return &loomv1.CreatePatternResponse{
			Success: false,
			Error:   "pattern name is required",
		}, nil
	}
	if req.YamlContent == "" {
		return &loomv1.CreatePatternResponse{
			Success: false,
			Error:   "yaml_content is required",
		}, nil
	}

	// Get agent
	ag, _, err := s.getAgent(req.AgentId)
	if err != nil {
		return &loomv1.CreatePatternResponse{
			Success: false,
			Error:   fmt.Sprintf("agent not found: %v", err),
		}, nil
	}

	// Get agent's patterns directory
	patternsDir := ag.GetConfig().PatternsDir
	if patternsDir == "" {
		return &loomv1.CreatePatternResponse{
			Success: false,
			Error:   "agent does not have patterns_dir configured",
		}, nil
	}

	// Ensure patterns directory exists
	if err := os.MkdirAll(patternsDir, 0750); err != nil {
		return &loomv1.CreatePatternResponse{
			Success: false,
			Error:   fmt.Sprintf("failed to create patterns directory: %v", err),
		}, nil
	}

	// Write pattern file atomically
	// Step 1: Write to temp file
	patternFile := filepath.Join(patternsDir, req.Name+".yaml")
	tempFile := patternFile + ".tmp"

	if err := os.WriteFile(tempFile, []byte(req.YamlContent), 0600); err != nil {
		return &loomv1.CreatePatternResponse{
			Success: false,
			Error:   fmt.Sprintf("failed to write temp file: %v", err),
		}, nil
	}

	// Step 2: Atomic rename (replaces existing file if any)
	if err := os.Rename(tempFile, patternFile); err != nil {
		_ = os.Remove(tempFile) // Clean up temp file; best-effort
		return &loomv1.CreatePatternResponse{
			Success: false,
			Error:   fmt.Sprintf("failed to rename temp file: %v", err),
		}, nil
	}

	// Hot-reload will detect the new file automatically
	// But we can also trigger manual reload for immediate availability
	// (This requires the agent's orchestrator to expose the library)

	// Broadcast pattern creation event to all subscribers
	if s.patternBroadcaster != nil {
		s.patternBroadcaster.BroadcastPatternCreated(req.AgentId, req.Name, "", patternFile)
	}

	return &loomv1.CreatePatternResponse{
		Success:     true,
		PatternName: req.Name,
		FilePath:    patternFile,
	}, nil
}

// StreamPatternUpdates streams pattern update events to clients in real-time.
// Used by TUI and other clients to show live pattern changes without polling.
func (s *MultiAgentServer) StreamPatternUpdates(req *loomv1.StreamPatternUpdatesRequest, stream loomv1.LoomService_StreamPatternUpdatesServer) error {
	// Subscribe to pattern events
	eventCh := s.patternBroadcaster.Subscribe()
	defer s.patternBroadcaster.Unsubscribe(eventCh)

	// Stream events to client
	for {
		select {
		case event, ok := <-eventCh:
			if !ok {
				// Channel closed
				return nil
			}

			// Apply filters if specified
			if req.AgentId != "" && event.AgentId != req.AgentId {
				continue
			}
			if req.Category != "" && event.Category != req.Category {
				continue
			}

			// Send event to client
			if err := stream.Send(event); err != nil {
				return err
			}

		case <-stream.Context().Done():
			// Client disconnected
			return stream.Context().Err()
		}
	}
}

// StartHotReload initializes hot-reload watchers for all agents with pattern directories.
// Hot-reload events are automatically broadcast to clients via StreamPatternUpdates.
func (s *MultiAgentServer) StartHotReload(ctx context.Context, logger *zap.Logger) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if logger == nil {
		logger = zap.NewNop()
	}

	for agentID, ag := range s.agents {
		// Skip agents without pattern directories
		if ag.GetConfig().PatternsDir == "" {
			logger.Debug("Agent has no patterns directory, skipping hot-reload",
				zap.String("agent_id", agentID))
			continue
		}

		// Get the pattern library from agent's orchestrator
		orchestrator := ag.GetOrchestrator()
		if orchestrator == nil {
			logger.Warn("Agent has no orchestrator, skipping hot-reload",
				zap.String("agent_id", agentID))
			continue
		}

		library := orchestrator.GetLibrary()
		if library == nil {
			logger.Warn("Agent orchestrator has no library, skipping hot-reload",
				zap.String("agent_id", agentID))
			continue
		}

		// Create callback that broadcasts events
		callback := s.createHotReloadCallback(agentID, logger)

		// Create hot-reloader
		hotReloader, err := patterns.NewHotReloader(library, patterns.HotReloadConfig{
			Enabled:    true,
			DebounceMs: 500, // 500ms debounce for file changes
			Logger:     logger,
			OnUpdate:   callback,
		})
		if err != nil {
			logger.Error("Failed to create hot-reloader for agent",
				zap.String("agent_id", agentID),
				zap.Error(err))
			continue
		}

		// Start hot-reloader
		if err := hotReloader.Start(ctx); err != nil {
			logger.Error("Failed to start hot-reloader for agent",
				zap.String("agent_id", agentID),
				zap.Error(err))
			continue
		}

		s.hotReloaders[agentID] = hotReloader
		logger.Info("Hot-reload enabled for agent",
			zap.String("agent_id", agentID),
			zap.String("patterns_dir", ag.GetConfig().PatternsDir))
	}

	logger.Info("Hot-reload initialization complete",
		zap.Int("active_watchers", len(s.hotReloaders)))

	return nil
}

// StopHotReload stops all hot-reload watchers.
// Should be called during server shutdown.
func (s *MultiAgentServer) StopHotReload() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	for agentID, hotReloader := range s.hotReloaders {
		if err := hotReloader.Stop(); err != nil {
			// Log error but continue stopping others
			s.logger.Error("failed to stop hot-reloader for agent",
				zap.String("agent_id", agentID),
				zap.Error(err))
		}
	}

	// Clear the map
	s.hotReloaders = make(map[string]*patterns.HotReloader)

	return nil
}

// createHotReloadCallback creates a callback function that broadcasts pattern events.
func (s *MultiAgentServer) createHotReloadCallback(agentID string, logger *zap.Logger) patterns.PatternUpdateCallback {
	return func(eventType string, patternName string, filePath string, err error) {
		// Map hot-reload event types to broadcaster methods
		switch eventType {
		case "create":
			// Extract category from pattern if possible
			// For now, leave category empty - it will be populated when pattern is loaded
			s.patternBroadcaster.BroadcastPatternCreated(agentID, patternName, "", filePath)
			logger.Info("Pattern created",
				zap.String("agent_id", agentID),
				zap.String("pattern", patternName),
				zap.String("file", filePath))

		case "modify":
			s.patternBroadcaster.BroadcastPatternModified(agentID, patternName, "", filePath)
			logger.Info("Pattern modified",
				zap.String("agent_id", agentID),
				zap.String("pattern", patternName),
				zap.String("file", filePath))

		case "delete":
			s.patternBroadcaster.BroadcastPatternDeleted(agentID, patternName, "")
			logger.Info("Pattern deleted",
				zap.String("agent_id", agentID),
				zap.String("pattern", patternName))

		case "validation_failed":
			errMsg := ""
			if err != nil {
				errMsg = err.Error()
			}
			s.patternBroadcaster.BroadcastPatternValidationFailed(agentID, patternName, errMsg)
			logger.Error("Pattern validation failed",
				zap.String("agent_id", agentID),
				zap.String("pattern", patternName),
				zap.String("file", filePath),
				zap.Error(err))
		}
	}
}

// GetServerConfig returns the current server configuration.
func (s *MultiAgentServer) GetServerConfig(ctx context.Context, req *loomv1.GetServerConfigRequest) (*loomv1.ServerConfig, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	if s.serverConfig == nil {
		return &loomv1.ServerConfig{
			Tls: &loomv1.TLSConfig{
				Enabled: false,
			},
		}, nil
	}

	return s.serverConfig, nil
}

// GetTLSStatus returns the current TLS/certificate status.
func (s *MultiAgentServer) GetTLSStatus(ctx context.Context, req *loomv1.GetTLSStatusRequest) (*loomv1.TLSStatus, error) {
	s.mu.RLock()
	manager := s.tlsManager
	s.mu.RUnlock()

	if manager == nil {
		return &loomv1.TLSStatus{
			Enabled: false,
			Mode:    "",
		}, nil
	}

	tlsStatus, err := manager.Status(ctx)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to get TLS status: %v", err)
	}

	return tlsStatus, nil
}

// RenewCertificate manually triggers certificate renewal.
func (s *MultiAgentServer) RenewCertificate(ctx context.Context, req *loomv1.RenewCertificateRequest) (*loomv1.RenewCertificateResponse, error) {
	s.mu.RLock()
	manager := s.tlsManager
	s.mu.RUnlock()

	if manager == nil {
		return nil, status.Errorf(codes.FailedPrecondition, "TLS is not enabled")
	}

	// Trigger renewal (force=true if requested)
	if err := manager.Renew(ctx, req.Force); err != nil {
		return &loomv1.RenewCertificateResponse{
			Success: false,
			Error:   err.Error(),
		}, nil
	}

	return &loomv1.RenewCertificateResponse{
		Success: true,
		Error:   "",
	}, nil
}

// ConfigureLegacyCommunication initializes basic inter-agent communication with reference store and policy.
// Deprecated: Use ConfigureCommunication() from communication_handlers.go for tri-modal communication.
func (s *MultiAgentServer) ConfigureLegacyCommunication(refStore communication.ReferenceStore, policy *communication.PolicyManager) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.refStore = refStore
	s.commPolicy = policy

	// Inject communication components into all agents
	for _, ag := range s.agents {
		ag.SetReferenceStore(refStore)
		ag.SetCommunicationPolicy(policy)
	}

	return nil
}

// GetReferenceStore returns the reference store (for testing/inspection).
func (s *MultiAgentServer) GetReferenceStore() communication.ReferenceStore {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.refStore
}

// GetCommunicationPolicy returns the communication policy (for testing/inspection).
func (s *MultiAgentServer) GetCommunicationPolicy() *communication.PolicyManager {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.commPolicy
}

// ListAvailableModels lists all LLM models available to this server instance.
// Uses the provider factory to dynamically determine which models are actually available
// based on configured credentials and environment variables.
func (s *MultiAgentServer) ListAvailableModels(ctx context.Context, req *loomv1.ListAvailableModelsRequest) (*loomv1.ListAvailableModelsResponse, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	// Use factory to determine which models are actually available
	var models []*loomv1.ModelInfo
	if s.factory != nil {
		// Dynamic: only return models from configured providers
		models = s.modelRegistry.GetAvailableModels(s.factory)
	} else {
		// Fallback: return all models (legacy behavior)
		models = s.modelRegistry.GetAllModels()
	}

	// Apply provider filter if specified
	if req.ProviderFilter != "" {
		filtered := make([]*loomv1.ModelInfo, 0)
		for _, m := range models {
			if m.Provider == req.ProviderFilter {
				filtered = append(filtered, m)
			}
		}
		models = filtered
	}

	return &loomv1.ListAvailableModelsResponse{
		Models:     models,
		TotalCount: types.SafeInt32(len(models)),
	}, nil
}

// CreateSession creates a new conversation session for an agent.
func (s *MultiAgentServer) CreateSession(ctx context.Context, req *loomv1.CreateSessionRequest) (*loomv1.Session, error) {
	// Get agent (use agent_id if specified, otherwise default)
	ag, _, err := s.getAgent(req.AgentId)
	if err != nil {
		return nil, err
	}

	sessionID := GenerateSessionID()

	// Create session without sending a message to the LLM
	session := ag.CreateSession(ctx, sessionID, req.GetName())

	// Propagate user ID into the in-memory session so that GetSession and
	// ListSessions can enforce per-user isolation without a store round-trip.
	if userID := postgres.UserIDFromContext(ctx); userID != "" {
		session.UserID = userID
	}

	return ConvertSession(session), nil
}

// GetSession retrieves session details.
func (s *MultiAgentServer) GetSession(ctx context.Context, req *loomv1.GetSessionRequest) (*loomv1.Session, error) {
	if req.SessionId == "" {
		return nil, status.Error(codes.InvalidArgument, "session_id is required")
	}

	// Extract user ID for multi-tenant isolation (empty for single-tenant SQLite).
	callerUserID := postgres.UserIDFromContext(ctx)

	// Try to find the session in any agent
	s.mu.RLock()
	defer s.mu.RUnlock()

	for _, ag := range s.agents {
		session, ok := ag.GetSession(req.SessionId)
		if ok {
			// Wrong-owner is indistinguishable from not-found.
			if !s.sessionAccessibleBy(callerUserID, session) {
				continue
			}
			return ConvertSession(session), nil
		}
	}

	return nil, status.Error(codes.NotFound, "session not found")
}

// ListSessions lists all sessions across all agents.
func (s *MultiAgentServer) ListSessions(ctx context.Context, req *loomv1.ListSessionsRequest) (*loomv1.ListSessionsResponse, error) {
	if err := validateListSessionsRequest(req); err != nil {
		return nil, err
	}

	// Extract user ID for multi-tenant isolation (empty for single-tenant SQLite).
	callerUserID := postgres.UserIDFromContext(ctx)

	enrichDisk := listSessionsNeedsArtifactDisk(req)

	s.mu.RLock()
	var memSessions []*agent.Session
	for _, ag := range s.agents {
		sessions := ag.ListSessions()
		for _, sess := range sessions {
			if !s.sessionAccessibleBy(callerUserID, sess) {
				continue
			}
			memSessions = append(memSessions, sess)
		}
	}
	s.mu.RUnlock()

	allSessions := make([]*loomv1.Session, 0, len(memSessions))
	for _, sess := range memSessions {
		allSessions = append(allSessions, convertSession(sess, enrichDisk))
	}

	filtered := filterListSessions(allSessions, req)
	total := types.SafeInt32(len(filtered))
	paged := pageProtoSessions(filtered, req.GetOffset(), req.GetLimit())

	return &loomv1.ListSessionsResponse{
		Sessions:   paged,
		TotalCount: total,
	}, nil
}

// DeleteSession deletes a session.
func (s *MultiAgentServer) DeleteSession(ctx context.Context, req *loomv1.DeleteSessionRequest) (*loomv1.DeleteSessionResponse, error) {
	if req.SessionId == "" {
		return nil, status.Error(codes.InvalidArgument, "session_id is required")
	}

	callerUserID := postgres.UserIDFromContext(ctx)

	s.mu.RLock()
	var deleteAgent *agent.Agent
	for _, ag := range s.agents {
		session, ok := ag.GetSession(req.SessionId)
		if !ok {
			continue
		}
		if !s.sessionAccessibleBy(callerUserID, session) {
			continue
		}
		deleteAgent = ag
		break
	}
	s.mu.RUnlock()

	var stored *agent.Session
	if deleteAgent == nil && s.sessionStore != nil {
		var err error
		stored, err = s.sessionStore.LoadSession(ctx, req.SessionId)
		if err != nil {
			return nil, status.Errorf(codes.Internal, "load session: %v", err)
		}
		if stored == nil {
			return nil, status.Error(codes.NotFound, "session not found")
		}
		if !s.sessionAccessibleBy(callerUserID, stored) {
			return nil, status.Error(codes.NotFound, "session not found")
		}
	} else if deleteAgent == nil {
		return nil, status.Error(codes.NotFound, "session not found")
	}

	if err := artifacts.CompleteSessionArtifactMetadata(req.SessionId); err != nil {
		s.logger.Warn("session artifact metadata completion failed",
			zap.String("session_id", req.SessionId),
			zap.Error(err))
	}

	// NOTE: the lookup above runs under RLock and the delete below under a
	// separate Lock, so two concurrent DeleteSession calls for the same id can
	// both pass the lookup and reach here. The downstream operations
	// (CompleteSessionArtifactMetadata plus the idempotent agent/store deletes)
	// are safe to repeat; the only visible effect is that the losing call also
	// returns Success rather than NotFound.
	s.mu.Lock()
	if deleteAgent != nil {
		if _, ok := deleteAgent.GetSession(req.SessionId); ok {
			deleteAgent.DeleteSession(req.SessionId)
		}
	}
	s.cleanupSpawnedAgentsByParent(req.SessionId)
	if s.sessionStore != nil {
		if err := s.sessionStore.DeleteSession(ctx, req.SessionId); err != nil {
			s.logger.Warn("failed to delete session from persistent store",
				zap.String("session_id", req.SessionId),
				zap.Error(err))
		}
	}
	s.mu.Unlock()

	return &loomv1.DeleteSessionResponse{
		Success: true,
	}, nil
}

// GetConversationHistory retrieves conversation history.
func (s *MultiAgentServer) GetConversationHistory(ctx context.Context, req *loomv1.GetConversationHistoryRequest) (*loomv1.ConversationHistory, error) {
	if req.SessionId == "" {
		return nil, status.Error(codes.InvalidArgument, "session_id is required")
	}

	// Wrong-owner is indistinguishable from not-found; the store re-filters on
	// Postgres (RLS) and the SQLite store predicates by ctx identity, so this
	// in-memory check is the first gate, not the only one.
	callerUserID := postgres.UserIDFromContext(ctx)

	// Try to find the session in any agent to verify it exists
	s.mu.RLock()
	defer s.mu.RUnlock()

	for _, ag := range s.agents {
		session, ok := ag.GetSession(req.SessionId)
		if ok {
			if !s.sessionAccessibleBy(callerUserID, session) {
				continue
			}
			// Reload messages from database to ensure IDs are populated
			// (in-memory messages don't have database IDs until reloaded)
			messages, err := s.sessionStore.LoadMessages(ctx, req.SessionId)
			if err != nil {
				return nil, status.Errorf(codes.Internal, "failed to load messages: %v", err)
			}

			protoMessages := make([]*loomv1.Message, len(messages))
			for i, msg := range messages {
				protoMessages[i] = ConvertMessage(&msg)
			}

			return &loomv1.ConversationHistory{
				SessionId: req.SessionId,
				Messages:  protoMessages,
			}, nil
		}
	}

	return nil, status.Error(codes.NotFound, "session not found")
}

// ListTools lists all registered tools from the default agent.
// If req.Backend is specified, only tools for that backend are returned.
func (s *MultiAgentServer) ListTools(ctx context.Context, req *loomv1.ListToolsRequest) (*loomv1.ListToolsResponse, error) {
	// Get default agent's tools
	ag, _, err := s.getAgent("")
	if err != nil {
		return nil, err
	}

	// Get tools from agent's registry, optionally filtered by backend
	var tools []shuttle.Tool
	if req.Backend != "" {
		tools = ag.RegisteredToolsByBackend(req.Backend)
	} else {
		tools = ag.RegisteredTools()
	}

	protoTools := make([]*loomv1.ToolDefinition, len(tools))
	for i, tool := range tools {
		protoTools[i] = ConvertTool(tool)
	}

	return &loomv1.ListToolsResponse{
		Tools: protoTools,
	}, nil
}

// GetHealth performs a health check against each unique LLM provider, preferring
// each provider's lightweight HealthCheck (see pingProvider in health.go) over a
// real chat completion so transient LLM latency/rate limits don't falsely report
// a live agent as unhealthy. Providers are deduplicated across agents (many agents
// share the same provider) and checked concurrently, so latency is
// O(slowest_provider) not O(agents × latency). Returns per-provider status in the
// components map.
func (s *MultiAgentServer) GetHealth(ctx context.Context, req *loomv1.GetHealthRequest) (*loomv1.HealthStatus, error) {
	s.mu.RLock()
	agentsCopy := make(map[string]*agent.Agent, len(s.agents))
	for id, ag := range s.agents {
		agentsCopy[id] = ag
	}
	s.mu.RUnlock()

	// Deduplicate providers across all agents (56 agents may share 1-2 providers)
	type providerInfo struct {
		provider types.LLMProvider
		agents   []string
	}
	unique := make(map[string]*providerInfo)
	for agentID, ag := range agentsCopy {
		for _, llmProvider := range ag.GetAllRoleLLMs() {
			key := llmProvider.Name() + "/" + llmProvider.Model()
			if unique[key] == nil {
				unique[key] = &providerInfo{provider: llmProvider}
			}
			unique[key].agents = append(unique[key].agents, agentID)
		}
	}

	// Ping all unique providers concurrently
	type result struct {
		key     string
		healthy bool
		latency int64
		err     string
	}
	results := make(chan result, len(unique))

	for key, info := range unique {
		go func() {
			start := time.Now()
			checkCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			err := pingProvider(checkCtx, info.provider)
			cancel()
			latency := time.Since(start).Milliseconds()

			r := result{key: key, latency: latency, healthy: err == nil}
			if err != nil {
				r.err = err.Error()
			}
			results <- r
		}()
	}

	// Collect results
	components := make(map[string]*loomv1.ComponentHealth, len(unique))
	overallHealthy := true
	for range unique {
		r := <-results
		status := "healthy"
		if !r.healthy {
			status = "unhealthy"
			overallHealthy = false
		}
		components[r.key] = &loomv1.ComponentHealth{
			Status:    status,
			LastCheck: time.Now().Unix(),
			Error:     r.err,
			LatencyMs: r.latency,
		}
	}

	healthStatus := "healthy"
	if !overallHealthy {
		anyHealthy := false
		for _, c := range components {
			if c.Status == "healthy" {
				anyHealthy = true
				break
			}
		}
		if anyHealthy {
			healthStatus = "degraded"
		} else {
			healthStatus = "unhealthy"
		}
	}

	return &loomv1.HealthStatus{
		Status:     healthStatus,
		Version:    version.Get(),
		Components: components,
	}, nil
}

// SwitchModel switches the LLM provider/model for a specific agent.
// The agent is identified by agent_id in the request.
func (s *MultiAgentServer) SwitchModel(ctx context.Context, req *loomv1.SwitchModelRequest) (*loomv1.SwitchModelResponse, error) {
	// Pool-based switch by name — look up the provider in singleServer's pool and apply it
	// directly to the target agent.  We do NOT delegate to ss.SwitchModel because that would
	// always act on the default agent regardless of req.AgentId.
	if req.ProviderName != "" {
		s.mu.RLock()
		ss := s.singleServer
		s.mu.RUnlock()
		if ss == nil {
			return nil, status.Error(codes.FailedPrecondition, "provider pool not configured")
		}
		pool := ss.GetProviderPool()
		if pool == nil {
			return nil, status.Error(codes.FailedPrecondition, "provider pool not configured")
		}
		provider, ok := pool[req.ProviderName]
		if !ok {
			return nil, status.Errorf(codes.InvalidArgument, "provider %q not found in pool", req.ProviderName)
		}
		ag, _, err := s.getAgent(req.AgentId)
		if err != nil {
			return nil, err
		}
		previousModel := &loomv1.ModelInfo{
			Id:       ag.GetLLMModelForRole(req.Role),
			Name:     ag.GetLLMModelForRole(req.Role),
			Provider: ag.GetLLMProviderNameForRole(req.Role),
		}
		ag.SetLLMProviderForRole(req.Role, provider)
		ss.SetActiveProviderName(req.ProviderName)
		actualModel := ag.GetLLMModelForRole(req.Role)
		actualProvider := ag.GetLLMProviderNameForRole(req.Role)
		return &loomv1.SwitchModelResponse{
			Success:       true,
			PreviousModel: previousModel,
			NewModel: &loomv1.ModelInfo{
				Id:       actualModel,
				Name:     actualModel,
				Provider: actualProvider,
			},
			Message: fmt.Sprintf("Switched to provider pool entry %q", req.ProviderName),
		}, nil
	}

	// Legacy switch: require session_id, provider, and model.
	if req.SessionId == "" {
		return nil, status.Error(codes.InvalidArgument, "session_id is required (or use provider_name for pool-based switch)")
	}
	if req.Provider == "" {
		return nil, status.Error(codes.InvalidArgument, "provider is required (or use provider_name for pool-based switch)")
	}
	if req.Model == "" {
		return nil, status.Error(codes.InvalidArgument, "model is required (or use provider_name for pool-based switch)")
	}

	// Get the agent (uses agent_id from request, or default if not specified)
	ag, _, err := s.getAgent(req.AgentId)
	if err != nil {
		return nil, err
	}

	// Get previous model info using role-aware methods.
	// When req.Role is LLM_ROLE_UNSPECIFIED (0), these fall through to the main agent LLM.
	previousModel := &loomv1.ModelInfo{
		Id:       ag.GetLLMModelForRole(req.Role),
		Name:     ag.GetLLMModelForRole(req.Role),
		Provider: ag.GetLLMProviderNameForRole(req.Role),
	}

	// Check if factory is configured
	s.mu.RLock()
	factoryConfigured := s.factory != nil
	s.mu.RUnlock()

	if !factoryConfigured {
		return nil, status.Error(codes.FailedPrecondition, "model switching not available: provider factory not configured")
	}

	// Create new LLM provider using factory
	s.mu.RLock()
	newProviderIface, err := s.factory.CreateProvider(req.Provider, req.Model)
	s.mu.RUnlock()

	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "failed to create provider: %v", err)
	}

	// Type assert to agent.LLMProvider
	newProvider, ok := newProviderIface.(agent.LLMProvider)
	if !ok {
		return nil, status.Error(codes.Internal, "failed to cast provider to LLMProvider interface")
	}

	// Switch the agent's LLM provider for the specified role.
	// When req.Role is LLM_ROLE_UNSPECIFIED, SetLLMProviderForRole delegates to the main agent LLM.
	ag.SetLLMProviderForRole(req.Role, newProvider)

	// Verify the switch by checking the agent's current model for this role
	actualModel := ag.GetLLMModelForRole(req.Role)
	actualProvider := ag.GetLLMProviderNameForRole(req.Role)

	// Get new model info (use actual values from agent to verify)
	newModel := &loomv1.ModelInfo{
		Id:       actualModel,
		Name:     actualModel,
		Provider: actualProvider,
	}

	return &loomv1.SwitchModelResponse{
		PreviousModel: previousModel,
		NewModel:      newModel,
		Success:       true,
	}, nil
}

// SetProviderPool configures the named provider pool used by ListProviders and ABTest RPCs.
// It builds an internal *Server wrapping the default agent so that both RPCs can delegate
// to the same implementation used by the single-agent Server.
func (s *MultiAgentServer) SetProviderPool(pool map[string]agent.LLMProvider, active string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	// Fetch the default agent (under the lock we already hold).
	defaultAg := s.agents[s.defaultAgentID]

	// Build or update the delegate single-agent server.
	if s.singleServer == nil {
		s.singleServer = NewServer(defaultAg, s.sessionStore)
		if s.judgeServer != nil {
			s.singleServer.SetJudgeServer(s.judgeServer)
		}
	}
	s.singleServer.SetProviderPool(pool, active)
}

// SetEvalStore configures the evaluation store for persisting ABTest results.
// It propagates the store to the internal delegate server used for ABTest.
func (s *MultiAgentServer) SetEvalStore(store *evals.Store) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.singleServer == nil {
		// singleServer may not be set yet if SetProviderPool was not called.
		// We need the default agent to build it.  It is safe to read defaultAgentID
		// here because it is set in the constructor and never mutated after that.
		defaultAg := s.agents[s.defaultAgentID]
		s.singleServer = NewServer(defaultAg, s.sessionStore)
		if s.judgeServer != nil {
			s.singleServer.SetJudgeServer(s.judgeServer)
		}
	}
	s.singleServer.SetEvalStore(store)
}

// SetJudgeServer wires the JudgeServer for ABTest judge_id resolution.
// It propagates the judge server to singleServer if it has already been initialized.
func (s *MultiAgentServer) SetJudgeServer(js *JudgeServer) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.judgeServer = js
	if s.singleServer != nil {
		s.singleServer.SetJudgeServer(js)
	}
}

// ListProviders lists named providers in the pool configured via SetProviderPool.
func (s *MultiAgentServer) ListProviders(ctx context.Context, req *loomv1.ListProvidersRequest) (*loomv1.ListProvidersResponse, error) {
	s.mu.RLock()
	ss := s.singleServer
	s.mu.RUnlock()

	if ss == nil {
		// No pool configured: return empty response (consistent with Server.ListProviders).
		return &loomv1.ListProvidersResponse{}, nil
	}
	return ss.ListProviders(ctx, req)
}

// ABTest runs an A/B test across multiple named providers.
// Delegates to the internal single-agent Server so the implementation is shared.
func (s *MultiAgentServer) ABTest(req *loomv1.ABTestRequest, stream loomv1.LoomService_ABTestServer) error {
	s.mu.RLock()
	ss := s.singleServer
	s.mu.RUnlock()

	if ss == nil {
		return status.Error(codes.FailedPrecondition, "provider pool not configured; call SetProviderPool first")
	}
	return ss.ABTest(req, stream)
}

// SetProgressMultiplexer sets the progress multiplexer for an agent.
// This enables multi-turn conversations and progress event broadcasting.
func (s *MultiAgentServer) SetProgressMultiplexer(agentID string, pm *metaagent.ProgressMultiplexer) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.progressMultiplexers[agentID] = pm
}

// SetArtifactStore sets the artifact store for file management.
// This should be called after NewMultiAgentServer() to enable artifact operations.
func (s *MultiAgentServer) SetArtifactStore(store artifacts.ArtifactStore) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.artifactStore = store
}

// SetPatternTracker sets the pattern effectiveness tracker on the server.
// All existing and future agents (via AddAgent) will have their orchestrators
// wired to record metrics automatically.
func (s *MultiAgentServer) SetPatternTracker(tracker *learning.PatternEffectivenessTracker) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.patternTracker = tracker

	// Wire tracker into all existing agents
	for _, ag := range s.agents {
		ag.SetPatternTracker(tracker)
	}
}

// AnswerClarificationQuestion provides an answer to a clarification question asked by an agent.
func (s *MultiAgentServer) AnswerClarificationQuestion(ctx context.Context, req *loomv1.AnswerClarificationRequest) (*loomv1.AnswerClarificationResponse, error) {
	// Log RPC invocation with all request details
	if s.logger != nil {
		s.logger.Info("AnswerClarificationQuestion RPC invoked",
			zap.String("question_id", req.QuestionId),
			zap.String("session_id", req.SessionId),
			zap.String("agent_id", req.AgentId),
			zap.Int("answer_length", len(req.Answer)))
	}

	if req.QuestionId == "" {
		if s.logger != nil {
			s.logger.Warn("AnswerClarificationQuestion: validation failed - missing question_id",
				zap.String("session_id", req.SessionId))
		}
		return &loomv1.AnswerClarificationResponse{
			Success:  false,
			Error:    "question_id is required",
			Accepted: false,
		}, status.Error(codes.InvalidArgument, "question_id is required")
	}

	if req.Answer == "" {
		if s.logger != nil {
			s.logger.Warn("AnswerClarificationQuestion: validation failed - empty answer",
				zap.String("question_id", req.QuestionId),
				zap.String("session_id", req.SessionId))
		}
		return &loomv1.AnswerClarificationResponse{
			Success:  false,
			Error:    "answer cannot be empty",
			Accepted: false,
		}, status.Error(codes.InvalidArgument, "answer cannot be empty")
	}

	// Look up the pending question
	s.pendingQuestionsMu.Lock()
	question, exists := s.pendingQuestions[req.QuestionId]
	if !exists {
		s.pendingQuestionsMu.Unlock()
		if s.logger != nil {
			s.logger.Warn("AnswerClarificationQuestion: question not found",
				zap.String("question_id", req.QuestionId),
				zap.String("session_id", req.SessionId),
				zap.String("agent_id", req.AgentId))
		}
		return &loomv1.AnswerClarificationResponse{
			Success:  false,
			Error:    "question not found or already answered",
			Accepted: false,
		}, nil
	}
	// Remove from pending map immediately to prevent double-answer
	delete(s.pendingQuestions, req.QuestionId)
	s.pendingQuestionsMu.Unlock()

	// Send answer to the question's answer channel (non-blocking)
	if question.AnswerChan == nil {
		if s.logger != nil {
			s.logger.Error("AnswerClarificationQuestion: question has nil answer channel",
				zap.String("question_id", req.QuestionId),
				zap.String("session_id", req.SessionId))
		}
		return &loomv1.AnswerClarificationResponse{
			Success:  false,
			Error:    "question has no answer channel",
			Accepted: false,
		}, nil
	}

	// Try to send answer with panic recovery for closed channels
	return s.sendAnswerToChannel(ctx, question.AnswerChan, req)
}

// sendAnswerToChannel attempts to send answer to channel with panic recovery
func (s *MultiAgentServer) sendAnswerToChannel(ctx context.Context, answerChan chan<- string, req *loomv1.AnswerClarificationRequest) (resp *loomv1.AnswerClarificationResponse, err error) {
	// Protect against sending to closed channel (will panic)
	defer func() {
		if r := recover(); r != nil {
			// Channel was closed - this is expected if agent timed out
			if s.logger != nil {
				s.logger.Debug("Recovered from closed channel send",
					zap.String("question_id", req.QuestionId),
					zap.Any("panic", r))
			}
			resp = &loomv1.AnswerClarificationResponse{
				Success:  false,
				Error:    "answer channel closed or timeout",
				Accepted: false,
			}
			err = nil
		}
	}()

	select {
	case answerChan <- req.Answer:
		// Answer successfully sent
		if s.logger != nil {
			s.logger.Info("Clarification answer received via RPC",
				zap.String("question_id", req.QuestionId),
				zap.String("session_id", req.SessionId),
				zap.Int("answer_length", len(req.Answer)))
		}
		return &loomv1.AnswerClarificationResponse{
			Success:  true,
			Accepted: true,
		}, nil
	case <-time.After(time.Duration(s.clarificationChannelSendTimeoutMs) * time.Millisecond):
		// Channel full or timeout - answer not accepted
		if s.logger != nil {
			s.logger.Warn("AnswerClarificationQuestion: channel send timeout",
				zap.String("question_id", req.QuestionId),
				zap.String("session_id", req.SessionId),
				zap.Int("timeout_ms", s.clarificationChannelSendTimeoutMs))
		}
		return &loomv1.AnswerClarificationResponse{
			Success:  false,
			Error:    "answer channel closed or timeout",
			Accepted: false,
		}, nil
	case <-ctx.Done():
		if s.logger != nil {
			s.logger.Warn("AnswerClarificationQuestion: context cancelled",
				zap.String("question_id", req.QuestionId),
				zap.String("session_id", req.SessionId),
				zap.Error(ctx.Err()))
		}
		return &loomv1.AnswerClarificationResponse{
			Success:  false,
			Error:    "context cancelled",
			Accepted: false,
		}, status.Error(codes.Canceled, "context cancelled")
	}
}

// serverProgressListener is a progress listener that registers pending questions for TUI/RPC routing
type serverProgressListener struct {
	server *MultiAgentServer
	logger *zap.Logger
}

// OnProgress implements metaagent.ProgressListener
func (l *serverProgressListener) OnProgress(event *metaagent.ProgressEvent) {
	if event.Type == metaagent.EventQuestionAsked && event.Question != nil {
		// Register the question in the pending map
		l.server.pendingQuestionsMu.Lock()
		l.server.pendingQuestions[event.Question.ID] = event.Question
		l.server.pendingQuestionsMu.Unlock()

		if l.logger != nil {
			l.logger.Debug("Registered pending clarification question",
				zap.String("question_id", event.Question.ID),
				zap.String("prompt", event.Question.Prompt))
		}
	}

	// Cleanup orphaned questions when answered or timed out
	if event.Type == metaagent.EventQuestionAnswered {
		// Extract question ID from event details
		if questionID, ok := event.Details["question_id"].(string); ok && questionID != "" {
			l.server.pendingQuestionsMu.Lock()
			delete(l.server.pendingQuestions, questionID)
			l.server.pendingQuestionsMu.Unlock()

			if l.logger != nil {
				l.logger.Debug("Cleaned up answered/timed-out clarification question",
					zap.String("question_id", questionID))
			}
		}
	}
}

// RegisterServerProgressListener creates and registers a progress listener for the server.
// This listener tracks pending clarification questions for TUI/RPC answer routing.
func (s *MultiAgentServer) RegisterServerProgressListener(agentName string, logger *zap.Logger) {
	if logger == nil {
		logger = zap.NewNop()
	}

	listener := &serverProgressListener{
		server: s,
		logger: logger,
	}

	// Find the progress multiplexer for this agent
	s.mu.RLock()
	multiplexer, exists := s.progressMultiplexers[agentName]
	s.mu.RUnlock()

	if exists && multiplexer != nil {
		multiplexer.AddListener(listener)
		logger.Info("Server progress listener registered for clarification question tracking",
			zap.String("agent", agentName))
	} else {
		logger.Warn("No progress multiplexer found for agent",
			zap.String("agent", agentName))
	}
}

// Shutdown gracefully shuts down the server, closing all pending question channels.
// This should be called during server shutdown to notify waiting agents that no more
// answers will be received.
func (s *MultiAgentServer) Shutdown(ctx context.Context) error {
	s.pendingQuestionsMu.Lock()
	defer s.pendingQuestionsMu.Unlock()

	if s.logger != nil {
		s.logger.Info("Shutting down server, closing pending clarification questions",
			zap.Int("pending_count", len(s.pendingQuestions)))
	}

	// Close all pending question channels to notify waiting agents
	for id, question := range s.pendingQuestions {
		if question.AnswerChan != nil {
			close(question.AnswerChan)
			if s.logger != nil {
				s.logger.Debug("Closed pending question channel",
					zap.String("question_id", id))
			}
		}
		delete(s.pendingQuestions, id)
	}

	return nil
}

// ExecuteWorkflow executes a workflow pattern loaded from YAML or programmatically defined.
// This RPC enables automatic execution of multi-agent workflows.
// resolveWorkflowPattern returns the pattern to run: an inline req.Pattern when
// supplied, otherwise the saved workflow named req.WorkflowRef loaded from the
// registry's workflows directory. This lets a client run an existing workflow by
// name with just variables, instead of re-supplying the full pattern/YAML.
func (s *MultiAgentServer) resolveWorkflowPattern(req *loomv1.ExecuteWorkflowRequest, registry *agent.Registry) (*loomv1.WorkflowPattern, error) {
	if req.GetPattern() != nil {
		return req.GetPattern(), nil
	}
	ref := strings.TrimSpace(req.GetWorkflowRef())
	if ref == "" {
		return nil, status.Error(codes.InvalidArgument, "either pattern or workflow_ref is required")
	}
	if registry == nil {
		return nil, status.Error(codes.FailedPrecondition, "agent registry not configured")
	}
	// A workflow_ref is a bare name: LoadSavedWorkflow refuses path
	// separators and traversal, so it can only resolve inside the workflows
	// directory. A delegate state that names a workflow is resolved the same
	// way (orchestration.WorkflowsIn).
	pattern, err := orchestration.LoadSavedWorkflow(registry.WorkflowsDir(), ref)
	switch {
	case errors.Is(err, orchestration.ErrInvalidWorkflowName):
		return nil, status.Errorf(codes.InvalidArgument, "invalid workflow_ref %q: must be a bare workflow name", ref)
	case errors.Is(err, orchestration.ErrWorkflowNotFound):
		return nil, status.Errorf(codes.NotFound, "workflow %q not found (call ListWorkflows to see runnable workflows)", ref)
	case err != nil:
		return nil, status.Errorf(codes.Internal, "failed to load workflow %q: %v", ref, err)
	}
	return pattern, nil
}

// workflowFailure maps a workflow run that returned an error to its gRPC
// status. ExecuteWorkflow and StreamWorkflow call it with the run's error.
//
// A state machine whose dir is not in a folder the server allows
// (orchestration.ErrDirNotAllowed), or whose tool state names a tool the
// server does not let a remote workflow run
// (orchestration.ErrRemoteToolNotAllowed), is PermissionDenied: the caller may
// not do that here.
//
// A run that parked (orchestration.WorkflowSuspended: a gate, a cost
// ceiling, a transition bound, a word nothing routes, a step that could not
// run with no manager) is FailedPrecondition, as a parked session is
// (resumeStatus). It is not a failure of the server: the run stopped where a
// person must decide. This server keeps no checkpoint and has no resume
// path, so the status says where the run parked, that it cannot be resumed
// here, and how to run it so that it can (orchestration.ParkedRun). The
// caller must not send the run again as it is: it would run from its first
// state and park at the same place. The park is logged at Warn, with the
// execution id and the run id, and not as an error.
//
// A stopped child whose record is missing (orchestration.ErrChildRecordMissing)
// is FailedPrecondition: the run cannot go on until the record is there.
// Run records too large for a checkpoint (orchestration.ErrRecordsTooLarge)
// are FailedPrecondition too: the run failed where it would have parked, and
// the workflow must change (fewer children, or less in their variables)
// before it can get past that place. It is not ResourceExhausted. This
// server uses that code for "retry later" (wrapAgentError,
// isTransientOutcome), and this failure is deterministic: the same run sent
// again runs from its first state, costs the same again, and fails at the
// same bound.
//
// Any other workflow the engine refused before any state ran
// (orchestration.NotWalkable: for example a state machine whose agent has no
// event log) is FailedPrecondition, because the operator must change the
// server's configuration or the workflow; anything else is Internal.
func (s *MultiAgentServer) workflowFailure(executionID string, err error) error {
	if parked, ok := orchestration.ParkedRunOf(err); ok {
		if s.logger != nil {
			s.logger.Warn("Workflow parked; its checkpoint is not kept by this host, so the run cannot be resumed here",
				zap.String("execution_id", executionID),
				zap.String("workflow_id", parked.WorkflowID),
				zap.Strings("state_path", parked.StatePath),
				zap.String("reason", parked.Reason.String()),
				zap.String("park", parked.Where))
		}
		return status.Error(codes.FailedPrecondition, parked.NotKeptText())
	}
	if s.logger != nil {
		s.logger.Error("Workflow execution failed",
			zap.String("execution_id", executionID),
			zap.Error(err))
	}
	if errors.Is(err, orchestration.ErrDirNotAllowed) || errors.Is(err, orchestration.ErrRemoteToolNotAllowed) {
		return status.Errorf(codes.PermissionDenied, "workflow refused: %v", err)
	}
	if errors.Is(err, orchestration.ErrRecordsTooLarge) {
		return status.Errorf(codes.FailedPrecondition, "workflow execution failed: %v", err)
	}
	if errors.Is(err, orchestration.ErrChildRecordMissing) {
		return status.Errorf(codes.FailedPrecondition, "workflow cannot go on: %v", err)
	}
	var notWalkable *orchestration.NotWalkable
	if errors.As(err, &notWalkable) {
		return status.Errorf(codes.FailedPrecondition, "workflow cannot run: %v", err)
	}
	return status.Errorf(codes.Internal, "workflow execution failed: %v", err)
}

// workflowStoredError is the error text the workflow store keeps for a run
// that returned err. For a run that parked it says that the run parked,
// where, and that this host cannot resume it (orchestration.ParkedRun); for
// any other error it is the error's own text. The execution is stored as
// failed in both cases: the store has no state for a park, and no resume
// path would read one.
func workflowStoredError(err error) string {
	if parked, ok := orchestration.ParkedRunOf(err); ok {
		return parked.NotKeptText()
	}
	return err.Error()
}

// SetWorkflowEventLogRemedy sets the text that ends a state machine's
// ErrNoEventLog refusal on this server (orchestration.Config.EventLogRemedy).
// looms serve sets the config key that turns the execution log on. The text
// goes to the caller of ExecuteWorkflow, so it must not carry a path of the
// server's file system.
func (s *MultiAgentServer) SetWorkflowEventLogRemedy(remedy string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.workflowEventLogRemedy = remedy
}

// SetWorkflowPatternPolicy sets what this server allows the state machines of
// ExecuteWorkflow and StreamWorkflow: the folders a machine's dir may be in,
// and the tools a machine's tool states may run. looms serve fills it from the
// workflows section of looms.yaml. The server clears
// PatternPolicy.Operator whatever the caller passes: a pattern that arrives
// over RPC, or a saved workflow that an RPC caller's agent may have written,
// is not the operator's own.
func (s *MultiAgentServer) SetWorkflowPatternPolicy(policy orchestration.PatternPolicy) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.workflowPolicy = policy
}

// SetWorkflowPrompts sets the prompt registry that the state-machine engine
// of ExecuteWorkflow and StreamWorkflow reads its text from
// (orchestration.Config.Prompts). looms serve passes the registry of
// prompts.source; nil uses the engine's Go defaults.
func (s *MultiAgentServer) SetWorkflowPrompts(registry prompts.PromptRegistry) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.workflowPrompts = registry
}

// ListWorkflows returns the saved workflow definitions runnable by name via
// ExecuteWorkflow's workflow_ref.
func (s *MultiAgentServer) ListWorkflows(_ context.Context, _ *loomv1.ListWorkflowsRequest) (*loomv1.ListWorkflowsResponse, error) {
	s.mu.RLock()
	registry := s.registry
	s.mu.RUnlock()
	if registry == nil {
		return nil, status.Error(codes.FailedPrecondition, "agent registry not configured")
	}

	dir := registry.WorkflowsDir()
	files, err := filepath.Glob(filepath.Join(dir, "*.yaml"))
	if err != nil {
		return nil, status.Errorf(codes.Internal, "list workflows: %v", err)
	}
	resp := &loomv1.ListWorkflowsResponse{}
	for _, path := range files {
		cfg, err := orchestration.LoadWorkflowConfigFromYAML(path)
		if err != nil {
			// Skip unparseable files rather than failing the whole listing.
			if s.logger != nil {
				s.logger.Warn("skipping unparseable workflow file", zap.String("path", path), zap.Error(err))
			}
			continue
		}
		name := cfg.Metadata.Name
		if name == "" {
			name = strings.TrimSuffix(filepath.Base(path), ".yaml")
		}
		wfType, _ := cfg.Spec["type"].(string)
		resp.Workflows = append(resp.Workflows, &loomv1.WorkflowSummary{
			Name:        name,
			Description: cfg.Metadata.Description,
			Type:        wfType,
		})
	}
	return resp, nil
}

func (s *MultiAgentServer) ExecuteWorkflow(ctx context.Context, req *loomv1.ExecuteWorkflowRequest) (*loomv1.ExecuteWorkflowResponse, error) {
	s.mu.RLock()
	registry := s.registry
	s.mu.RUnlock()

	// Resolve the pattern: an inline pattern, or a saved workflow by name (workflow_ref).
	pattern, err := s.resolveWorkflowPattern(req, registry)
	if err != nil {
		return nil, err
	}
	if registry == nil {
		return nil, status.Error(codes.FailedPrecondition, "agent registry not configured")
	}

	// Generate execution ID
	executionID := GenerateSessionID() // Reuse session ID generation

	// Create workflow execution record
	exec := &WorkflowExecution{
		ExecutionID: executionID,
		Pattern:     pattern,
		StartTime:   time.Now(),
		Status:      WorkflowStatusRunning,
	}
	s.workflowStore.Store(exec)

	// Apply timeout if specified
	execCtx := ctx
	if req.TimeoutSeconds > 0 {
		var cancel context.CancelFunc
		execCtx, cancel = context.WithTimeout(ctx, time.Duration(req.TimeoutSeconds)*time.Second)
		defer cancel()
	}

	// Apply variable interpolation
	if len(req.Variables) > 0 {
		pattern = orchestration.InterpolateVariables(pattern, req.Variables)
	}

	// Execute workflow (no progress callback for synchronous execution)
	result, err := s.executeWorkflowInternalWithProgress(execCtx, executionID, pattern, registry, nil)
	if err != nil {
		// Update store with error
		if updateErr := s.workflowStore.UpdateStatus(executionID, WorkflowStatusFailed, workflowStoredError(err)); updateErr != nil && s.logger != nil {
			s.logger.Warn("Failed to update workflow status", zap.String("execution_id", executionID), zap.Error(updateErr))
		}
		return nil, s.workflowFailure(executionID, err)
	}

	// Store result
	if err := s.workflowStore.StoreResult(executionID, result); err != nil {
		if s.logger != nil {
			s.logger.Warn("Failed to store workflow result",
				zap.String("execution_id", executionID),
				zap.Error(err))
		}
	}

	return &loomv1.ExecuteWorkflowResponse{
		ExecutionId: executionID,
		Result:      result,
	}, nil
}

// executeWorkflowInternalWithProgress executes a workflow pattern using the orchestrator with optional progress callback.
func (s *MultiAgentServer) executeWorkflowInternalWithProgress(ctx context.Context, executionID string, pattern *loomv1.WorkflowPattern, registry *agent.Registry, progressCallback orchestration.WorkflowProgressCallback) (*loomv1.WorkflowResult, error) {
	// Extract agent IDs from pattern
	agentIDs := orchestration.ExtractAgentIDs(pattern)
	if len(agentIDs) == 0 {
		return nil, fmt.Errorf("no agents found in workflow pattern")
	}

	// Load agents from registry
	agents := make(map[string]*agent.Agent)
	for _, agentID := range agentIDs {
		ag, err := s.getOrLoadAgent(ctx, agentID, registry)
		if err != nil {
			return nil, fmt.Errorf("failed to load agent %s: %w", agentID, err)
		}
		agents[agentID] = ag
	}

	// Create orchestrator with progress callback
	tracer := s.tracer
	if tracer == nil {
		tracer = observability.NewNoOpTracer()
	}
	s.mu.RLock()
	remedy, texts, policy := s.workflowEventLogRemedy, s.workflowPrompts, s.workflowPolicy
	s.mu.RUnlock()
	orchestrator := createOrchestratorWithProgress(agents, registry, s.logger, tracer, progressCallback, s.taskManager, remedy, policy)
	orchestrator.SetPrompts(texts)

	// Execute pattern
	result, err := orchestrator.ExecutePattern(ctx, pattern)
	if err != nil {
		return nil, fmt.Errorf("orchestrator execution failed: %w", err)
	}

	return result, nil
}

// getOrLoadAgent retrieves an agent from the server or loads it from the registry.
func (s *MultiAgentServer) getOrLoadAgent(ctx context.Context, agentID string, registry *agent.Registry) (*agent.Agent, error) {
	// First check if agent is already loaded in server
	s.mu.RLock()
	ag, exists := s.agents[agentID]
	s.mu.RUnlock()

	if exists {
		return ag, nil
	}

	// Load from registry
	if registry == nil {
		return nil, fmt.Errorf("agent registry not configured")
	}

	ag, err := registry.GetAgent(ctx, agentID)
	if err != nil {
		return nil, fmt.Errorf("failed to get agent from registry: %w", err)
	}

	// Optionally cache in server for future use
	// (Uncomment if you want to cache loaded agents)
	// s.AddAgent(agentID, ag)

	return ag, nil
}

// StreamWorkflow executes a workflow and streams progress updates to the client.
// This provides real-time feedback during long-running multi-agent workflows.
func (s *MultiAgentServer) StreamWorkflow(req *loomv1.ExecuteWorkflowRequest, stream loomv1.LoomService_StreamWorkflowServer) error {
	s.mu.RLock()
	registry := s.registry
	s.mu.RUnlock()

	// Resolve the pattern: an inline pattern, or a saved workflow by name (workflow_ref).
	pattern, err := s.resolveWorkflowPattern(req, registry)
	if err != nil {
		return err
	}
	if registry == nil {
		return status.Error(codes.FailedPrecondition, "agent registry not configured")
	}

	// Generate execution ID
	executionID := GenerateSessionID()

	// Get pattern type for progress messages
	patternType := orchestration.GetPatternType(pattern)

	// Send initial progress
	if err := stream.Send(&loomv1.WorkflowProgress{
		ExecutionId: executionID,
		PatternType: patternType,
		Progress:    0,
		Message:     fmt.Sprintf("Starting %s workflow execution", patternType),
		Timestamp:   time.Now().Unix(),
	}); err != nil {
		return err
	}

	// Create workflow execution record
	exec := &WorkflowExecution{
		ExecutionID: executionID,
		Pattern:     req.Pattern,
		StartTime:   time.Now(),
		Status:      WorkflowStatusRunning,
	}
	s.workflowStore.Store(exec)

	// Apply timeout if specified
	execCtx := stream.Context()
	if req.TimeoutSeconds > 0 {
		var cancel context.CancelFunc
		execCtx, cancel = context.WithTimeout(stream.Context(), time.Duration(req.TimeoutSeconds)*time.Second)
		defer cancel()
	}

	// Apply variable interpolation
	if len(req.Variables) > 0 {
		pattern = orchestration.InterpolateVariables(pattern, req.Variables)
	}

	// Send loading agents progress
	if err := stream.Send(&loomv1.WorkflowProgress{
		ExecutionId: executionID,
		PatternType: patternType,
		Progress:    10,
		Message:     "Loading agents from registry",
		Timestamp:   time.Now().Unix(),
	}); err != nil {
		return err
	}

	// Channel for progress events from orchestrator
	progressChan := make(chan orchestration.WorkflowProgressEvent, 10)

	// Progress callback that sends events to channel
	progressCallback := func(event orchestration.WorkflowProgressEvent) {
		select {
		case progressChan <- event:
		case <-execCtx.Done():
			// Context cancelled, stop sending
		}
	}

	// Execute workflow in goroutine
	type workflowResult struct {
		result *loomv1.WorkflowResult
		err    error
	}
	resultChan := make(chan workflowResult, 1)

	go func() {
		result, err := s.executeWorkflowInternalWithProgress(execCtx, executionID, pattern, registry, progressCallback)
		resultChan <- workflowResult{result: result, err: err}
		close(progressChan) // Close progress channel when done
	}()

	// Stream progress events to client
	for {
		select {
		case event, ok := <-progressChan:
			// Receive real progress event from orchestrator
			if !ok {
				// Channel closed, continue to result
				progressChan = nil
				continue
			}

			// Convert orchestrator event to proto
			if err := stream.Send(&loomv1.WorkflowProgress{
				ExecutionId:    executionID,
				PatternType:    event.PatternType,
				Progress:       event.Progress,
				Message:        sanitizeUTF8(event.Message),
				CurrentAgentId: event.CurrentAgentID,
				Timestamp:      time.Now().Unix(),
				PartialResults: event.PartialResults,
			}); err != nil {
				return err
			}

		case result := <-resultChan:
			// Workflow completed
			if result.err != nil {
				// Update store with error
				if updateErr := s.workflowStore.UpdateStatus(executionID, WorkflowStatusFailed, workflowStoredError(result.err)); updateErr != nil && s.logger != nil {
					s.logger.Warn("Failed to update workflow status", zap.String("execution_id", executionID), zap.Error(updateErr))
				}

				// Send error progress. A run that parked did not fail: the
				// message says that it parked and where.
				message := fmt.Sprintf("Workflow failed: %v", result.err)
				if parked, ok := orchestration.ParkedRunOf(result.err); ok {
					message = parked.NotKeptText()
				}
				if err := stream.Send(&loomv1.WorkflowProgress{
					ExecutionId: executionID,
					PatternType: patternType,
					Progress:    0,
					Message:     sanitizeUTF8(message),
					Timestamp:   time.Now().Unix(),
				}); err != nil {
					return err
				}

				return s.workflowFailure(executionID, result.err)
			}

			// Store successful result
			if err := s.workflowStore.StoreResult(executionID, result.result); err != nil {
				if s.logger != nil {
					s.logger.Warn("Failed to store workflow result",
						zap.String("execution_id", executionID),
						zap.Error(err))
				}
			}

			// Send completion progress with results
			return stream.Send(&loomv1.WorkflowProgress{
				ExecutionId:    executionID,
				PatternType:    patternType,
				Progress:       100,
				Message:        "Workflow completed successfully",
				Timestamp:      time.Now().Unix(),
				PartialResults: result.result.AgentResults,
			})

		case <-stream.Context().Done():
			// Client disconnected
			if updateErr := s.workflowStore.UpdateStatus(executionID, WorkflowStatusCanceled, "client disconnected"); updateErr != nil && s.logger != nil {
				s.logger.Warn("Failed to update workflow status", zap.String("execution_id", executionID), zap.Error(updateErr))
			}
			return status.Error(codes.Canceled, "client cancelled request")
		}
	}
}

// createOrchestratorWithProgress creates an orchestrator with the given agents, configuration, and optional progress callback.
//
// A state machine's tool states run with the tools of the workflow's own
// agents (orchestration.AgentTools), and a delegate state that names a workflow
// finds it among the registry's saved workflows, as workflow_ref does.
// eventLogRemedy ends the refusal of an agent with no event log; "" keeps the
// engine's default. policy is what the server allows the machines it runs
// (SetWorkflowPatternPolicy); its Operator flag is cleared here, so a machine
// from an RPC caller is held to the remote tool list on every path.
func createOrchestratorWithProgress(agents map[string]*agent.Agent, registry *agent.Registry, logger *zap.Logger, tracer observability.Tracer, progressCallback orchestration.WorkflowProgressCallback, taskManager *task.Manager, eventLogRemedy string, policy orchestration.PatternPolicy) *orchestration.Orchestrator {
	if logger == nil {
		logger = zap.NewNop()
	}
	if tracer == nil {
		tracer = observability.NewNoOpTracer()
	}

	// Create orchestrator with configuration including progress callback
	orchestrator := orchestration.NewOrchestrator(orchestration.Config{
		Registry:         registry,
		LLMProvider:      nil,    // Orchestrator will use agents' LLM providers as needed
		Tracer:           tracer, // Use provided tracer for observability
		Logger:           logger,
		ProgressCallback: progressCallback, // Wire up progress callback
		TaskManager:      taskManager,      // Persistent workflow tracking
		EventLogRemedy:   eventLogRemedy,
		PatternPolicy:    remotePolicy(policy),
	})
	orchestrator.SetToolExecutor(orchestration.AgentTools(orchestrator))
	if registry != nil {
		orchestrator.SetWorkflowResolver(orchestration.WorkflowsIn(registry.WorkflowsDir()))
	}

	// Register all agents with orchestrator
	for id, ag := range agents {
		orchestrator.RegisterAgent(id, ag)
	}

	return orchestrator
}

// remotePolicy is policy with Operator cleared. createOrchestratorWithProgress
// calls it: every machine this server runs came from a remote caller.
func remotePolicy(policy orchestration.PatternPolicy) orchestration.PatternPolicy {
	policy.Operator = false
	policy.DirRoots = append([]string(nil), policy.DirRoots...)
	policy.RemoteTools = append([]string(nil), policy.RemoteTools...)
	return policy
}

// workflowExecutionToProto converts an internal WorkflowExecution to a proto WorkflowExecution message.
func workflowExecutionToProto(exec *WorkflowExecution) *loomv1.WorkflowExecution {
	return &loomv1.WorkflowExecution{
		Id:          exec.ExecutionID,
		Pattern:     exec.Pattern,
		Status:      string(exec.Status),
		Result:      exec.Result,
		StartedAt:   exec.StartTime.Unix(),
		CompletedAt: exec.EndTime.Unix(),
		Error:       exec.Error,
	}
}

// GetWorkflowExecution retrieves a specific workflow execution by ID.
// Returns NotFound if the execution doesn't exist.
func (s *MultiAgentServer) GetWorkflowExecution(ctx context.Context, req *loomv1.GetWorkflowExecutionRequest) (*loomv1.WorkflowExecution, error) {
	if req.ExecutionId == "" {
		return nil, status.Error(codes.InvalidArgument, "execution_id is required")
	}

	// Retrieve execution from store
	exec, err := s.workflowStore.Get(req.ExecutionId)
	if err != nil {
		return nil, status.Errorf(codes.NotFound, "workflow execution not found: %s", req.ExecutionId)
	}

	// Convert to proto message
	return workflowExecutionToProto(exec), nil
}

// ListWorkflowExecutions lists workflow executions with optional filtering.
// Supports filtering by status and pattern type.
func (s *MultiAgentServer) ListWorkflowExecutions(ctx context.Context, req *loomv1.ListWorkflowExecutionsRequest) (*loomv1.ListWorkflowExecutionsResponse, error) {
	// Get executions from store (filtered by status if provided)
	var statusFilter WorkflowStatus
	if req.StatusFilter != "" {
		statusFilter = WorkflowStatus(req.StatusFilter)
	}

	executions := s.workflowStore.List(statusFilter)

	// Apply pattern type filter if specified
	var filtered []*WorkflowExecution
	if req.PatternTypeFilter != "" {
		for _, exec := range executions {
			// Check if pattern type matches
			patternType := getPatternTypeFromPattern(exec.Pattern)
			if patternType == req.PatternTypeFilter {
				filtered = append(filtered, exec)
			}
		}
	} else {
		filtered = executions
	}

	// Convert to proto messages
	protoExecutions := make([]*loomv1.WorkflowExecution, 0, len(filtered))
	for _, exec := range filtered {
		protoExecutions = append(protoExecutions, workflowExecutionToProto(exec))
	}

	// Note: Pagination not implemented yet (page_size and page_token ignored)
	// For now, return all matching executions
	return &loomv1.ListWorkflowExecutionsResponse{
		Executions:    protoExecutions,
		NextPageToken: "", // No pagination yet
		TotalCount:    types.SafeInt32(len(protoExecutions)),
	}, nil
}

// getPatternTypeFromPattern extracts the pattern type name from a WorkflowPattern.
// Returns the oneof field name (e.g., "pipeline", "debate", "fork_join").
func getPatternTypeFromPattern(pattern *loomv1.WorkflowPattern) string {
	if pattern == nil {
		return ""
	}

	switch pattern.Pattern.(type) {
	case *loomv1.WorkflowPattern_Pipeline:
		return "pipeline"
	case *loomv1.WorkflowPattern_Debate:
		return "debate"
	case *loomv1.WorkflowPattern_ForkJoin:
		return "fork_join"
	case *loomv1.WorkflowPattern_Parallel:
		return "parallel"
	case *loomv1.WorkflowPattern_Conditional:
		return "conditional"
	case *loomv1.WorkflowPattern_Swarm:
		return "swarm"
	case *loomv1.WorkflowPattern_PairProgramming:
		return "pair_programming"
	case *loomv1.WorkflowPattern_TeacherStudent:
		return "teacher_student"
	case *loomv1.WorkflowPattern_Iterative:
		return "iterative"
	default:
		return ""
	}
}

// ScheduleWorkflow creates a new scheduled workflow via RPC.
// The schedule will be persisted in SQLite and executed automatically by the cron engine.
func (s *MultiAgentServer) ScheduleWorkflow(ctx context.Context, req *loomv1.ScheduleWorkflowRequest) (*loomv1.ScheduleWorkflowResponse, error) {
	// Validate request
	if req.WorkflowName == "" {
		return nil, status.Error(codes.InvalidArgument, "workflow_name is required")
	}
	if req.Pattern == nil {
		return nil, status.Error(codes.InvalidArgument, "pattern is required")
	}
	if req.Schedule == nil {
		return nil, status.Error(codes.InvalidArgument, "schedule is required")
	}
	if req.Schedule.Cron == "" {
		return nil, status.Error(codes.InvalidArgument, "schedule.cron is required")
	}

	// Check if scheduler is configured
	s.mu.RLock()
	sched := s.scheduler
	s.mu.RUnlock()

	if sched == nil {
		return nil, status.Error(codes.FailedPrecondition, "scheduler not configured")
	}

	// Generate schedule ID with nanosecond precision for uniqueness
	now := time.Now()
	scheduleID := fmt.Sprintf("rpc-%s-%d-%d", req.WorkflowName, now.Unix(), now.Nanosecond())

	// Create ScheduledWorkflow proto
	schedule := &loomv1.ScheduledWorkflow{
		Id:           scheduleID,
		WorkflowName: req.WorkflowName,
		YamlPath:     "", // Empty for RPC-created schedules
		Pattern:      req.Pattern,
		Schedule:     req.Schedule,
		CreatedAt:    time.Now().Unix(),
		UpdatedAt:    time.Now().Unix(),
	}

	// Add to scheduler
	if err := sched.AddSchedule(ctx, schedule); err != nil {
		return nil, status.Errorf(codes.Internal, "failed to add schedule: %v", err)
	}

	return &loomv1.ScheduleWorkflowResponse{
		ScheduleId: scheduleID,
		Schedule:   schedule,
	}, nil
}

// UpdateScheduledWorkflow updates an existing scheduled workflow.
// YAML-sourced schedules cannot be updated via RPC - they must be modified by editing the YAML file.
func (s *MultiAgentServer) UpdateScheduledWorkflow(ctx context.Context, req *loomv1.UpdateScheduledWorkflowRequest) (*loomv1.ScheduleWorkflowResponse, error) {
	if req.ScheduleId == "" {
		return nil, status.Error(codes.InvalidArgument, "schedule_id is required")
	}

	// Check if scheduler is configured
	s.mu.RLock()
	sched := s.scheduler
	s.mu.RUnlock()

	if sched == nil {
		return nil, status.Error(codes.FailedPrecondition, "scheduler not configured")
	}

	// Get existing schedule
	existing, err := sched.GetSchedule(ctx, req.ScheduleId)
	if err != nil {
		return nil, status.Errorf(codes.NotFound, "schedule not found: %v", err)
	}

	// Check if this is a YAML-sourced schedule
	if existing.YamlPath != "" {
		return nil, status.Error(codes.FailedPrecondition,
			"cannot update YAML-sourced schedules via RPC; edit the YAML file instead")
	}

	// Update fields if provided
	if req.Pattern != nil {
		existing.Pattern = req.Pattern
	}
	if req.Schedule != nil {
		existing.Schedule = req.Schedule
	}
	existing.UpdatedAt = time.Now().Unix()

	// Update in scheduler (removes old cron entry, adds new)
	if err := sched.UpdateSchedule(ctx, existing); err != nil {
		return nil, status.Errorf(codes.Internal, "failed to update schedule: %v", err)
	}

	return &loomv1.ScheduleWorkflowResponse{
		ScheduleId: req.ScheduleId,
		Schedule:   existing,
	}, nil
}

// GetScheduledWorkflow retrieves a scheduled workflow by ID.
func (s *MultiAgentServer) GetScheduledWorkflow(ctx context.Context, req *loomv1.GetScheduledWorkflowRequest) (*loomv1.ScheduledWorkflow, error) {
	if req.ScheduleId == "" {
		return nil, status.Error(codes.InvalidArgument, "schedule_id is required")
	}

	// Check if scheduler is configured
	s.mu.RLock()
	sched := s.scheduler
	s.mu.RUnlock()

	if sched == nil {
		return nil, status.Error(codes.FailedPrecondition, "scheduler not configured")
	}

	schedule, err := sched.GetSchedule(ctx, req.ScheduleId)
	if err != nil {
		return nil, status.Errorf(codes.NotFound, "schedule not found: %v", err)
	}

	return schedule, nil
}

// ListScheduledWorkflows lists all scheduled workflows.
// Can optionally filter to only enabled schedules.
func (s *MultiAgentServer) ListScheduledWorkflows(ctx context.Context, req *loomv1.ListScheduledWorkflowsRequest) (*loomv1.ListScheduledWorkflowsResponse, error) {
	// Check if scheduler is configured
	s.mu.RLock()
	sched := s.scheduler
	s.mu.RUnlock()

	if sched == nil {
		return nil, status.Error(codes.FailedPrecondition, "scheduler not configured")
	}

	schedules, err := sched.ListSchedules(ctx)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to list schedules: %v", err)
	}

	// Filter if requested
	if req.EnabledOnly {
		filtered := make([]*loomv1.ScheduledWorkflow, 0)
		for _, sched := range schedules {
			if sched.Schedule.Enabled {
				filtered = append(filtered, sched)
			}
		}
		schedules = filtered
	}

	// TODO: Implement pagination if needed (page_size, page_token)

	return &loomv1.ListScheduledWorkflowsResponse{
		Schedules: schedules,
	}, nil
}

// DeleteScheduledWorkflow deletes a scheduled workflow.
// YAML-sourced schedules cannot be deleted via RPC - they must be removed by deleting the YAML file.
func (s *MultiAgentServer) DeleteScheduledWorkflow(ctx context.Context, req *loomv1.DeleteScheduledWorkflowRequest) (*emptypb.Empty, error) {
	if req.ScheduleId == "" {
		return nil, status.Error(codes.InvalidArgument, "schedule_id is required")
	}

	// Check if scheduler is configured
	s.mu.RLock()
	sched := s.scheduler
	s.mu.RUnlock()

	if sched == nil {
		return nil, status.Error(codes.FailedPrecondition, "scheduler not configured")
	}

	// Check if this is a YAML-sourced schedule
	existing, err := sched.GetSchedule(ctx, req.ScheduleId)
	if err != nil {
		return nil, status.Errorf(codes.NotFound, "schedule not found: %v", err)
	}

	if existing.YamlPath != "" {
		return nil, status.Error(codes.FailedPrecondition,
			"cannot delete YAML-sourced schedules via RPC; remove the YAML file instead")
	}

	if err := sched.RemoveSchedule(ctx, req.ScheduleId); err != nil {
		return nil, status.Errorf(codes.Internal, "failed to delete schedule: %v", err)
	}

	return &emptypb.Empty{}, nil
}

// TriggerScheduledWorkflow manually triggers a scheduled workflow immediately.
// This bypasses the cron schedule and executes the workflow right away.
func (s *MultiAgentServer) TriggerScheduledWorkflow(ctx context.Context, req *loomv1.TriggerScheduledWorkflowRequest) (*loomv1.ExecuteWorkflowResponse, error) {
	if req.ScheduleId == "" {
		return nil, status.Error(codes.InvalidArgument, "schedule_id is required")
	}

	// Check if scheduler is configured
	s.mu.RLock()
	sched := s.scheduler
	s.mu.RUnlock()

	if sched == nil {
		return nil, status.Error(codes.FailedPrecondition, "scheduler not configured")
	}

	// Trigger workflow execution
	executionID, err := sched.TriggerNow(ctx, req.ScheduleId, req.SkipIfRunning, req.Variables)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to trigger workflow: %v", err)
	}

	return &loomv1.ExecuteWorkflowResponse{
		ExecutionId: executionID,
	}, nil
}

// PauseSchedule pauses a schedule without deleting it.
// The schedule will remain in the database but will not execute until resumed.
func (s *MultiAgentServer) PauseSchedule(ctx context.Context, req *loomv1.PauseScheduleRequest) (*emptypb.Empty, error) {
	if req.ScheduleId == "" {
		return nil, status.Error(codes.InvalidArgument, "schedule_id is required")
	}

	// Check if scheduler is configured
	s.mu.RLock()
	sched := s.scheduler
	s.mu.RUnlock()

	if sched == nil {
		return nil, status.Error(codes.FailedPrecondition, "scheduler not configured")
	}

	if err := sched.PauseSchedule(ctx, req.ScheduleId); err != nil {
		return nil, status.Errorf(codes.Internal, "failed to pause schedule: %v", err)
	}

	return &emptypb.Empty{}, nil
}

// CancelScheduledExecution stops a scheduled execution that is in flight.
//
// Pausing a schedule prevents future runs but leaves one already in flight
// alone, and max_execution_seconds only notices a stuck run once its deadline
// passes. This is the stop button in between.
//
// Scope: only executions the scheduler minted. An execution ID from
// ExecuteWorkflow or StreamWorkflow lives in the workflowStore namespace that
// GetWorkflowExecution reads, and returns NotFound here rather than being
// silently reported as already finished.
//
// No CLI or TUI surface invokes this yet: the schedule RPC family has no CLI
// commands at all, so wiring one up is a follow-up for the family rather than
// for this RPC alone.
func (s *MultiAgentServer) CancelScheduledExecution(ctx context.Context, req *loomv1.CancelScheduledExecutionRequest) (*loomv1.CancelScheduledExecutionResponse, error) {
	if req.ExecutionId == "" {
		return nil, status.Error(codes.InvalidArgument, "execution_id is required")
	}

	s.mu.RLock()
	sched := s.scheduler
	s.mu.RUnlock()

	if sched == nil {
		return nil, status.Error(codes.FailedPrecondition, "scheduler not configured")
	}

	outcome, err := sched.CancelExecution(ctx, req.ExecutionId, req.Reason)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to cancel execution: %v", err)
	}

	switch outcome {
	case scheduler.CancelOutcomeNotFound:
		// The scheduler has never heard of this ID, in flight or in history.
		// Saying "already finished" here would be a lie an operator acts on, so
		// name the namespace boundary instead.
		return nil, status.Errorf(codes.NotFound,
			"no scheduled execution %q, in flight or in history; execution IDs returned by "+
				"ExecuteWorkflow or StreamWorkflow are a different namespace and cannot be canceled here",
			req.ExecutionId)

	case scheduler.CancelOutcomeAlreadyFinished:
		// A successful no-op, not an error: an execution that reached its
		// verdict a moment before the request already gave the caller what they
		// asked for. Reporting an error here would make the UI apologize for a
		// race it won.
		return &loomv1.CancelScheduledExecutionResponse{
			Canceled: false,
			Message:  "execution already finished before the request; its recorded outcome stands",
		}, nil

	case scheduler.CancelOutcomeSignaled:
		return &loomv1.CancelScheduledExecutionResponse{
			Canceled: true,
			Message:  "cancellation signaled; the run stops at its next checkpoint and is recorded as canceled",
		}, nil

	default:
		// A new outcome the scheduler grew and this handler has not learned.
		// Mapping it onto one of the cases above would report a state that was
		// never observed, so fail loudly instead.
		return nil, status.Errorf(codes.Internal, "unhandled cancel outcome %v", outcome)
	}
}

// ResumeSchedule resumes a paused schedule.
// The schedule will start executing again according to its cron expression.
func (s *MultiAgentServer) ResumeSchedule(ctx context.Context, req *loomv1.ResumeScheduleRequest) (*emptypb.Empty, error) {
	if req.ScheduleId == "" {
		return nil, status.Error(codes.InvalidArgument, "schedule_id is required")
	}

	// Check if scheduler is configured
	s.mu.RLock()
	sched := s.scheduler
	s.mu.RUnlock()

	if sched == nil {
		return nil, status.Error(codes.FailedPrecondition, "scheduler not configured")
	}

	if err := sched.ResumeSchedule(ctx, req.ScheduleId); err != nil {
		return nil, status.Errorf(codes.Internal, "failed to resume schedule: %v", err)
	}

	return &emptypb.Empty{}, nil
}

// GetScheduleHistory returns execution history for a schedule.
// Includes the last N executions with their status, timing, and error information.
func (s *MultiAgentServer) GetScheduleHistory(ctx context.Context, req *loomv1.GetScheduleHistoryRequest) (*loomv1.GetScheduleHistoryResponse, error) {
	if req.ScheduleId == "" {
		return nil, status.Error(codes.InvalidArgument, "schedule_id is required")
	}

	// Check if scheduler is configured
	s.mu.RLock()
	sched := s.scheduler
	s.mu.RUnlock()

	if sched == nil {
		return nil, status.Error(codes.FailedPrecondition, "scheduler not configured")
	}

	limit := int(req.Limit)
	if limit == 0 {
		limit = 50 // Default limit
	}

	executions, err := sched.GetHistory(ctx, req.ScheduleId, limit)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to get history: %v", err)
	}

	return &loomv1.GetScheduleHistoryResponse{
		Executions: executions,
	}, nil
}

// isNewMessageUpdateRole reports whether a persisted message role should
// produce a SessionUpdate_NewMessage on the live WeaveProgress stream.
// skill_body and hygiene_injection are synthetic (agent-authored) content,
// not the literal end user, but a streaming consumer still needs to see
// them arrive in real time with their own role — the same way
// GetConversationHistory already returns them (server.go:547-567).
// Delegates the synthetic-role check to agent.IsSyntheticWireUserRole
// rather than re-declaring that two-string set here.
func isNewMessageUpdateRole(role string) bool {
	switch role {
	case "assistant", "user", "tool":
		return true
	default:
		return agent.IsSyntheticWireUserRole(role)
	}
}

// SubscribeToSession subscribes to real-time updates for a session.
// Streams updates when new messages arrive in the session conversation.
// This allows clients to receive asynchronous responses from workflow coordinators
// and sub-agents without polling.
func (s *MultiAgentServer) SubscribeToSession(req *loomv1.SubscribeToSessionRequest, stream loomv1.LoomService_SubscribeToSessionServer) error {
	if req.SessionId == "" {
		return status.Error(codes.InvalidArgument, "session_id is required")
	}

	ctx := stream.Context()

	s.logger.Info("Client subscribed to session updates",
		zap.String("session_id", req.SessionId),
		zap.String("agent_id", req.AgentId))

	// Verify session exists and is visible to the caller (wrong-owner is
	// indistinguishable from not-found).
	callerUserID := postgres.UserIDFromContext(ctx)
	s.mu.RLock()
	sessionExists := false
	for _, ag := range s.agents {
		if session, ok := ag.GetSession(req.SessionId); ok {
			if !s.sessionAccessibleBy(callerUserID, session) {
				continue
			}
			sessionExists = true
			break
		}
	}
	s.mu.RUnlock()

	if !sessionExists {
		return status.Error(codes.NotFound, "session not found")
	}

	// Track the last message count we've seen
	lastMessageCount := 0

	// Poll for new messages every 500ms (faster for better responsiveness)
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			s.logger.Debug("Session subscription cancelled",
				zap.String("session_id", req.SessionId),
				zap.Error(ctx.Err()))
			return ctx.Err()

		case <-ticker.C:
			// Load all messages from database
			messages, err := s.sessionStore.LoadMessages(ctx, req.SessionId)
			if err != nil {
				s.logger.Warn("Failed to load messages for subscription",
					zap.String("session_id", req.SessionId),
					zap.Error(err))
				continue
			}

			// Check if we have new messages
			if len(messages) <= lastMessageCount {
				continue // No new messages
			}

			// Send updates for new messages only
			for i := lastMessageCount; i < len(messages); i++ {
				msg := messages[i]

				// Determine agent ID: use message's agent_id if present, otherwise fall back to session's agent_id
				agentID := msg.AgentID
				if agentID == "" {
					// Fallback: use session's agent_id for backward compatibility with old messages
					s.mu.RLock()
					for _, ag := range s.agents {
						if sess, ok := ag.GetSession(req.SessionId); ok {
							agentID = sess.AgentID
							break
						}
					}
					s.mu.RUnlock()
				}
				// If still empty, use the requested agent ID as last resort
				if agentID == "" {
					agentID = req.AgentId
				}

				// Create session update
				update := &loomv1.SessionUpdate{
					SessionId: req.SessionId,
					AgentId:   agentID, // Use message's agent_id, or session's agent_id, or fallback to requested agent_id
					Timestamp: msg.Timestamp.Unix(),
				}

				// Populate based on message role
				if isNewMessageUpdateRole(msg.Role) {
					update.UpdateType = &loomv1.SessionUpdate_NewMessage{
						NewMessage: &loomv1.NewMessageUpdate{
							Role:             msg.Role,
							Content:          sanitizeUTF8(msg.Content),
							MessageTimestamp: msg.Timestamp.Unix(),
						},
					}

					// Send to client
					if err := stream.Send(update); err != nil {
						s.logger.Warn("Failed to send session update",
							zap.String("session_id", req.SessionId),
							zap.Error(err))
						return err
					}

					s.logger.Debug("Sent session update",
						zap.String("session_id", req.SessionId),
						zap.String("role", msg.Role),
						zap.Int("message_index", i))
				}
			}

			// Update last message count
			lastMessageCount = len(messages)
		}
	}
}
