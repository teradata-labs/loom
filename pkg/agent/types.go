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
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/communication"
	"github.com/teradata-labs/loom/pkg/decision"
	"github.com/teradata-labs/loom/pkg/eventlog"
	"github.com/teradata-labs/loom/pkg/fabric"
	mcpadapter "github.com/teradata-labs/loom/pkg/mcp/adapter"
	"github.com/teradata-labs/loom/pkg/memory"
	"github.com/teradata-labs/loom/pkg/observability"
	"github.com/teradata-labs/loom/pkg/patterns"
	"github.com/teradata-labs/loom/pkg/prompts"
	"github.com/teradata-labs/loom/pkg/shuttle"
	"github.com/teradata-labs/loom/pkg/skills"
	"github.com/teradata-labs/loom/pkg/skills/discovery"
	"github.com/teradata-labs/loom/pkg/skills/hygiene"
	skillindex "github.com/teradata-labs/loom/pkg/skills/index"
	skilltasks "github.com/teradata-labs/loom/pkg/skills/tasks"
	"github.com/teradata-labs/loom/pkg/storage"
	"github.com/teradata-labs/loom/pkg/task"
	"github.com/teradata-labs/loom/pkg/taskctx"
	"github.com/teradata-labs/loom/pkg/types"
)

// MCPClientRef holds a reference to an MCP client for cleanup
type MCPClientRef struct {
	Client     interface{ Close() error } // MCP client with Close method
	ServerName string
}

// lazyToolSet groups tools that are registered only when trigger(userMsg) returns true.
type lazyToolSet struct {
	tools   []shuttle.Tool
	trigger func(string) bool
}

// Agent is the core conversation agent that orchestrates LLM calls, tool execution,
// and backend interactions. It's designed to be backend-agnostic and work with
// any ExecutionBackend implementation (SQL databases, REST APIs, documents, etc.).
type Agent struct {
	// Unique agent identifier (UUID v4)
	// Registry-managed agents have stable GUIDs persisted to database
	// Standalone agents get ephemeral UUIDs from NewAgent
	id string

	// Mutex for thread-safe access to agent fields
	mu sync.RWMutex

	// Backend for executing domain-specific operations
	backend fabric.ExecutionBackend

	// Tool registry for available tools
	tools *shuttle.Registry

	// Tool executor
	executor *shuttle.Executor

	// Permission checker for tool execution
	permissionChecker *shuttle.PermissionChecker

	// Admission hook chain consulted before every tool body runs
	admissionChain *shuttle.Chain

	// hitlPark, when non-nil, enables HITL park-and-resume: a batch needing a
	// human decision ends the turn (TurnParkedError) instead of holding it.
	hitlPark *hitlParkConfig

	// eventLog, when non-nil, enables the durable, tool-call-granularity
	// execution log (issue #229) for crash-resumable conversation loops. Nil
	// disables it: every write-ahead call becomes a no-op, and ResumeSession
	// is unavailable (returns ErrEventLogDisabled).
	eventLog eventlog.EventLogStore

	// messageLabeler, when set (WithMessageLabeler), runs where a message
	// enters a session's context — arrival or the restore replay — and its
	// result is stored on the message. Label values are opaque.
	messageLabeler func(*Message) map[string]string

	// labelJoin, when set (WithLabelJoin), joins the labels of the messages a
	// compaction summary replaces, applied pairwise in context order. Nil uses
	// the default join (per key, every distinct value sorted and
	// comma-joined). A join must not modify its inputs.
	labelJoin func(a, b map[string]string) map[string]string

	// unknownOutcome decides what ResumeSession does with a call whose intent
	// is recorded but whose result is not. The zero value stops with an
	// ExecutionGap, as before.
	unknownOutcome UnknownOutcomePolicy

	// leaseTTL overrides eventlog.DefaultSessionLeaseTTL for the session lease
	// (session_lease.go). Zero uses the default; tests set it short.
	leaseTTL time.Duration

	// resourceAwait, when non-nil (WithResourceAwait), enables resource-await
	// park: a successful tool result carrying AwaitResource ends the turn
	// parked until the named resource reaches a terminal state. Requires
	// hitlPark (the same durable-row machinery finishes the turn).
	resourceAwait ResourceAwaitHandler

	// parkedHandles holds the MCP session-handle collector of each session's
	// parked turn, so a same-process resume adopts its handles instead of
	// finding them released. One slot per session; guardParkedTail now
	// admits a new turn once a park LAPSES, so a second park can overwrite the
	// slot — abandonParkedRequest releases before closing a dead turn's row. Pooled embedders — a fresh Agent per call, where
	// adoption can never happen — drain the slot explicitly at each park via
	// ReleaseParkedHandles, keeping call-scoped semantics with no leak.
	// sessionLocks serializes resumes per session inside this process, so two
	// deliveries of one decision cannot both execute its batch.
	sessionLocksMu sync.Mutex
	sessionLocks   map[string]*sync.Mutex

	parkedHandlesMu sync.Mutex
	parkedHandles   map[string]*mcpadapter.HandleCollector

	// Resolves the caller identity (AdmissionRequest.UserID) from the call
	// context; injected here because pkg/shuttle cannot import the storage
	// layer that owns the user-id context key without a cycle
	identityResolver func(context.Context) string

	// Memory manager for conversation history
	memory *Memory

	// LLM provider for generating responses
	llm LLMProvider

	// Role-specific LLM providers (nil = fallback to main llm)
	judgeLLM        LLMProvider // For evaluation operations
	orchestratorLLM LLMProvider // For merge/synthesis in fork-join orchestration
	classifierLLM   LLMProvider // For intent classification / pattern selection
	compressorLLM   LLMProvider // For memory compression / semantic search reranking

	// Model switch state (switchAgentLLM and switchCompressorLLM in
	// agent.go). modelSwitchMu serializes the switches, so two of them
	// cannot leave the client of one and the memory state of the other.
	// builtCompressor is the compressor NewAgent
	// built (on compressorLLM, else on llm); a switch rebuilds it, and never
	// a compressor an embedder set. baseProvider and baseModel name the
	// client the agent was built with: Config.MaxModelContextTokens describes
	// that client's server only. The last three are guarded by mu.
	modelSwitchMu   sync.Mutex
	builtCompressor MemoryCompressor
	baseProvider    string
	baseModel       string
	// baseLimits is the rule that derived the window and reply reservation
	// of the client the agent was built with, when NewAgent derived them
	// for a Vercel AI Gateway model (applyGatewayBudgetWindow); nil when
	// the owner's limits apply as they are. A switch back to that client
	// applies it again (switchLimitsLocked). Set once, in NewAgent.
	baseLimits func(ownerWindow, ownerReserved int) (window, reserved int)
	// baseCompressorProvider and baseCompressorModel name the dedicated
	// compressor the agent was built with (empty without one):
	// Config.CompressorMaxModelContextTokens describes that model only.
	baseCompressorProvider string
	baseCompressorModel    string

	// Decision layer (pkg/decision). decisionCfg and decisionShadowStore come
	// from WithDecisionConfig; initDecisionRouter builds decisionRouter and
	// decisionRecorder from them after options are applied. decisionWG tracks
	// background shadow evaluations so tests and shutdown can wait.
	decisionCfg         *loomv1.DecisionConfig
	decisionShadowStore decision.ShadowStore
	decisionRouter      *decision.Router
	decisionRecorder    *decision.ShadowRecorder
	decisionWG          sync.WaitGroup
	// skillRouteRouters are the skill routers BuildSkillsOptions built for
	// this agent; attachSkillRouteDecision gives them decisionRouter.
	skillRouteRouters []*skillindex.Router

	// Tracer for observability
	tracer observability.Tracer

	// Prompt registry for loading prompts
	prompts prompts.PromptRegistry

	// Config holds agent configuration
	config *Config

	// Optional self-correction components (injected via options)
	guardrails      *fabric.GuardrailEngine
	circuitBreakers *fabric.CircuitBreakerManager

	// Pattern orchestration
	orchestrator *patterns.Orchestrator

	// Skill orchestration. The skillOrchestrator owns the activation lifecycle;
	// skills enter the conversation only through manage_skills, never by prompt
	// injection. The discovery component (when present) composes binding
	// resolution, the hierarchical PageIndex router and the FTS5 fallback for
	// callers that drive it directly — the conversation loop does not.
	skillOrchestrator *skills.Orchestrator
	skillDiscovery    *discovery.Discovery
	// skillMCPResolver, when set, resolves a skill-declared required tool by
	// name (bounded to the skill's declared mcp_servers) and mounts it onto the
	// agent. It lets a host runtime own MCP resolution — per-user auth, endpoint
	// routing — that loom cannot perform itself. When nil, enforcement falls
	// back to the executor's own dynamic resolver (ResolveAndRegister).
	skillMCPResolver   func(ctx context.Context, name string, servers []string) error
	skillMCPResolverMu sync.RWMutex
	// skillTaskEmitter materializes tasks for newly-activated skills onto
	// the agent's task board. nil means skill activations do not emit tasks.
	// Driven from the manage_skills load path via Agent.emitSkillTasksAsync.
	skillTaskEmitter *skilltasks.Emitter
	// skillTaskEmits counts the detached emit goroutines still in flight, so
	// they can be joined without polling. See Agent.emitSkillTasksAsync.
	skillTaskEmits sync.WaitGroup

	// End-of-turn hygiene enforcement for skill-emitted tasks. Constructed
	// when both skillOrchestrator and taskManager are present; runs at the
	// conversation-loop return path to audit IN_PROGRESS / BLOCKED /
	// OPEN-unstarted tasks left dirty by an active skill.
	hygieneAuditor  *hygiene.Auditor
	hygieneEnforcer *hygiene.Enforcer

	// Inter-agent communication (optional)
	refStore     communication.ReferenceStore // Reference storage for agent-to-agent communication
	commPolicy   *communication.PolicyManager // Communication policy manager
	messageQueue *communication.MessageQueue  // Message queue for async agent-to-agent communication

	// MCP client tracking for cleanup (lazy initialized)
	mcpClients map[string]MCPClientRef

	// Server-level usage guidance from MCP servers whose tools this agent
	// registered (InitializeResult.instructions), keyed by server name.
	// Rendered into the system prompt by mcpInstructionsPromptSupplement.
	mcpServerInstructions map[string]string

	// Dynamic tool discovery for MCP servers (lazy tool loading)
	dynamicDiscovery *DynamicToolDiscovery

	// Shared memory store for large tool results (prevents context overflow)
	sharedMemory *storage.SharedMemoryStore

	// Configurable shared memory threshold for large tool results.
	// -1 = use storage.DefaultSharedMemoryThreshold; 0 = always reference; >0 = byte threshold
	sharedMemoryThreshold int64

	// Token counter for accurate token estimation
	tokenCounter *TokenCounter

	// Workflow communication context (injected dynamically for workflow agents)
	workflowCommContext *WorkflowCommunicationContext

	// Provider pool support
	providerPool       map[string]LLMProvider // name → provider (nil = pool not configured)
	activeProviderName string                 // currently active provider name (empty = use llm field)
	allowedProviders   []string               // empty = all pool providers allowed

	// Lazy tool sets: registered only when trigger(userMessage) returns true.
	// Guarded by a.mu.
	lazyToolSets []lazyToolSet

	// suppressedBuiltinTools blocks agent-internal registrations (graph_memory,
	// task_board, manage_skills, load_pattern) and the retrieval tools
	// (query_tool_result, recall) from surfacing to the LLM. Subsystems
	// themselves (extractor, task manager) keep running.
	//
	// Populated by WithoutBuiltinTool options. The server (cmd/looms) is
	// the single source of truth for which tools should be surfaced —
	// agent code only consults this map.
	suppressedBuiltinTools map[string]bool

	// Per-session advertised-tool projection. The shared tools Registry is the
	// definition store (what CAN exist); advertisement is scoped per session so
	// one session's event never changes another's tool list.
	//
	// sessionToolLedger maps a session ID to the set of tool names THIS
	// session's own events registered (skill required_tools, progressive-
	// disclosure error/query tools). scopedToolNames is the union of every
	// session-scoped name across all sessions: a name in this set is advertised
	// to a session ONLY when that session's ledger holds it. baseToolNames is
	// the always-advertised set captured once, before any event-driven
	// registration, so a base tool a skill happens to require is not mistaken
	// for a session-scoped tool. Base tools never enter scopedToolNames, so the
	// projection can never drop one. Guarded by a.mu.
	sessionToolLedger map[string]map[string]bool
	scopedToolNames   map[string]bool
	baseToolNames     map[string]bool
	baseToolsOnce     sync.Once

	// Per-session resource-lease ledger: the scarce backend resources each
	// session's conversation currently holds, tracked from backend-declared
	// lease events on tool results and mirrored onto the LLM slot scheduler's
	// RESOURCE_HOLDER class. Self-guarded (own mutex); zero value ready.
	// Retired with the session, like sessionToolLedger. See lease_ledger.go.
	leases leaseLedger

	// Graph-backed episodic memory (optional).
	graphMemoryStore  memory.GraphMemoryStore
	graphMemoryConfig *loomv1.GraphMemoryConfig
	embedder          memory.Embedder // vector embeddings for semantic search (optional)

	// Task decomposition and kanban (optional).
	taskManager     *task.Manager
	taskDecomposer  *task.Decomposer
	taskBoardConfig *loomv1.TaskBoardConfig

	// implicitTasks records a task per working turn, deterministically, without
	// the model electing to call task_board. Nil disables implicit recording.
	//
	// Separate from taskBoardConfig on purpose: that flag governs whether the
	// AGENT sees the board, this governs whether the RUNTIME records one. A
	// board that only fills when a model remembers to ask is a board users
	// cannot rely on.
	implicitTasks *task.ImplicitEmitter

	// Graph memory automatic extraction (mirrors finding extraction pattern).
	enableGraphMemoryExtraction        bool
	graphExtractionCadence             int
	graphToolExecutionsSinceExtraction int
	graphExtractionWG                  sync.WaitGroup // tracks in-flight async extractions
	// toolLedgerMu guards toolLedgers: per-session tool-execution ledgers
	// for the lesson miner (graph_memory_lessons.go). Recorded at execution
	// time so mining is immune to context compilation evicting early turns
	// from the compiled message view.
	toolLedgerMu sync.Mutex
	toolLedgers  map[string][]minedEvent
	// lessonCoveredSessions (also guarded by toolLedgerMu) marks the
	// sessions whose history the lesson miner must not walk again: every
	// session that recorded a ledger in this process, and every session the
	// whole-history fallback already mined. Freed by DeleteSession.
	lessonCoveredSessions map[string]struct{}
	// errorLessonMu guards errorLessonState: per-session tracking for
	// error-triggered lesson recall (graph_memory_lessons.go) — which
	// lessons were already injected and how many injections have fired.
	errorLessonMu    sync.Mutex
	errorLessonState map[string]*errorLessonSession
	// lessonTrials counts error-lane lesson recalls; every
	// lessonRetrialInterval-th one carries a demoted lesson so demotion
	// stays reversible (graph_memory_lessons.go).
	lessonTrials atomic.Uint64

	// Conversation-turn-based graph extraction (fires on LLM responses, not tool use).
	graphConversationExtractionCadence int // 0 = disabled
	graphTurnsSinceExtraction          int

	// Debug context-dump sink. Lazily constructed on the first provider call
	// that has dumping enabled; stays nil on the production path. See
	// context_dump.go.
	contextDump     *contextDumper
	contextDumpOnce sync.Once

	// Per-mutation debug carrier injected into the memory and skill components.
	// Shares the context-dump switch; a no-op on the production path. See
	// context_debug.go.
	ctxDebug *contextDebug

	// Time source of the throttle-patience budget and its waits (see
	// throttlePatience in llm_retry.go). Nil means the real clock; tests set
	// a fake so a 10-minute budget runs without real sleeps.
	throttleClock throttleClock
}

// WorkflowCommunicationContext contains dynamic workflow communication info injected into prompts
type WorkflowCommunicationContext struct {
	// Subscribed topics for pub-sub communication
	SubscribedTopics []string

	// Available agents for point-to-point communication (workflow:agent format)
	AvailableAgents []string

	// Workflow name (for constructing agent IDs)
	WorkflowName string
}

// Config holds agent configuration.
type Config struct {
	// Name is the agent name (used for identification and logging)
	Name string

	// GraphMemoryAgentID is the stable key for graph memory reads and writes.
	// Empty means Name (unchanged behaviour). Use an ID that survives renames;
	// the agent's own ID is a fresh UUID per instance and would lose memory on restart.
	GraphMemoryAgentID string

	// Description is a human-readable description of the agent's purpose
	Description string

	// MaxTurns is the maximum number of conversation turns before forcing completion
	MaxTurns int

	// MaxToolExecutions is the maximum number of tool executions per conversation
	MaxToolExecutions int

	// MaxIterations caps tool calls executed per single LLM response (per-turn).
	// When the LLM emits more tool calls than this limit in one response, only
	// MaxIterations are executed; the rest receive "turn_limit_exceeded" errors.
	// 0 = use default (10).
	MaxIterations int

	// SystemPrompt is the direct system prompt text (takes precedence over SystemPromptKey)
	SystemPrompt string

	// SystemPromptKey is the key for loading the system prompt from promptio
	SystemPromptKey string

	// ROM identifier for domain-specific knowledge ("TD", "teradata", "auto", or "")
	Rom string

	// Metadata for agent configuration (includes backend_path for ROM auto-detection)
	Metadata map[string]string

	// EnableTracing enables observability tracing
	EnableTracing bool

	// PatternsDir is the directory containing pattern YAML files (optional)
	PatternsDir string

	// Backend configuration
	BackendConfig map[string]interface{}

	// Retry configuration for LLM calls
	Retry RetryConfig

	// MaxContextTokens is the window loom budgets against: the fold keeps the
	// settled conversation under the profile's threshold of it. It may sit
	// below the model's window (0 = the model's window).
	MaxContextTokens int

	// MaxModelContextTokens is the window the model is served with, when it
	// is below the model's listed window (a vLLM --max-model-len, an Ollama
	// num_ctx). Less the reply reservation, it is the ceiling a step in flight
	// is fitted to before the send (0 = the model's listed window).
	MaxModelContextTokens int

	// CompressorMaxModelContextTokens is MaxModelContextTokens for the
	// dedicated compressor model (compressor_llm.max_model_context_tokens):
	// the window it is served with when below its listing. The compressor's
	// largest input (CompressorWindow) is it less the client's max_tokens,
	// so a fold chunks to it (0 = the compressor model's listed window).
	CompressorMaxModelContextTokens int

	// ReservedOutputTokens is the number of tokens reserved for model output (0 = use defaults, typically 10%)
	ReservedOutputTokens int

	// MaxTokens is the max_tokens the agent's client sends. The provider
	// accepts a prompt up to its window less this, so it is what a step in
	// flight is fitted against before the send; the fold keeps its own, wider
	// reservation (0 = not stated, the fold's reservation is used).
	MaxTokens int

	// ProtectedRecentTurns is K: what a fold keeps of the recent thread. The
	// in-loop fold keeps the last K turns, user messages and assistant steps
	// alike, before the pending one; the pressure ladder behind it keeps the
	// newest K user turns, then K/2 … 1. 0 = default (16).
	ProtectedRecentTurns int

	// DisableAutoFold turns the automatic fold off. The zero value keeps it
	// on. A registry agent takes it from
	// memory.memory_compression.disable_auto_fold (RegistryAgentConfig); a Go
	// embedder sets it here. The conversation loop reads it (autoFoldOff):
	// when true the loop does not arm the in-loop fold at the start mark and
	// runs no relief pass after a provider refuses a prompt as too long, so
	// that turn ends with the recoverable context_exhausted error. The
	// failed-round cap (max_failed_fold_rounds) then has nothing to count.
	// The step check (fitStepToWindow), a requested compaction
	// (CompactSession) and the load of a session that already holds folds do
	// not read it.
	DisableAutoFold bool

	// PatternConfig controls pattern injection (nil = use defaults)
	PatternConfig *PatternConfig

	// SkillsConfig controls skill activation and injection (nil = use defaults)
	SkillsConfig *skills.SkillsConfig

	// Automatic finding extraction configuration
	EnableFindingExtraction bool // Whether to enable automatic finding extraction (default: true)
	ExtractionCadence       int  // Number of tool executions between extractions (default: 3)
	MaxFindings             int  // Maximum findings to keep in cache (default: 50)

	// OutputTokenCBThreshold is the number of consecutive turns where the LLM
	// hits the output token limit AND returns truncated tool calls before the
	// circuit breaker fires. 0 uses the default (8). -1 disables the CB entirely.
	OutputTokenCBThreshold int

	// EnableSelfHealing enables Tier 1 automatic recovery (context trimming,
	// tool disabling) before errors propagate to the caller. Default: true.
	EnableSelfHealing bool

	// RecoveryConfig holds tunables for the self-healing orchestrator.
	// Nil uses DefaultRecoveryConfig().
	RecoveryConfig *RecoveryConfig

	// ToolChangeNote adds a transient note to a provider call whose advertised
	// tools differ from the previous successful call of the same turn. Default
	// false; the YAML key is behavior.tool_change_note.
	ToolChangeNote bool

	// ParallelReadTools runs consecutive concurrency-safe tool calls of one
	// model response in parallel (at most maxParallelReads at once); rows still
	// commit in call order. Default false; the YAML key is
	// behavior.parallel_read_tools. See dispatchBatch.
	ParallelReadTools bool

	// Debug holds opt-in diagnostic switches, all off by default.
	Debug DebugConfig
}

// DebugConfig holds opt-in diagnostic switches. Every field defaults to its
// zero value (off) so the production path stays untouched unless a switch is
// explicitly set.
type DebugConfig struct {
	// ContextDump enables one un-redacted dump record per provider call,
	// capturing the compiled (messages, tools) about to be dispatched. Written
	// only to a local per-run sink, never to zap/Hawk. Off by default; also
	// enabled via the LOOM_DEBUG_CONTEXT_DUMP environment variable.
	ContextDump bool
}

// PatternConfig holds pattern injection configuration
type PatternConfig struct {
	// Enabled controls whether pattern injection is active
	Enabled bool

	// MinConfidence is the minimum confidence threshold (0.0-1.0)
	MinConfidence float64

	// MaxPatternsPerTurn limits patterns injected per conversation turn
	MaxPatternsPerTurn int

	// EnableTracking enables pattern effectiveness metrics
	EnableTracking bool

	// UseLLMClassifier enables LLM-based intent classification (default: false, uses keyword-based)
	UseLLMClassifier bool
}

// RetryConfig configures exponential backoff retry logic for LLM calls
type RetryConfig struct {
	// MaxRetries is the maximum number of retry attempts (0 = no retries)
	MaxRetries int

	// InitialDelay is the initial delay before the first retry
	InitialDelay time.Duration

	// MaxDelay is the maximum delay between retries
	MaxDelay time.Duration

	// Multiplier is the exponential backoff multiplier (e.g., 2.0 for doubling)
	Multiplier float64

	// Enabled enables retry logic
	Enabled bool
}

// DefaultConfig returns a Config with sensible defaults.
func DefaultConfig() *Config {
	return &Config{
		MaxTurns:          25,
		MaxToolExecutions: 50,
		MaxIterations:     10,
		SystemPromptKey:   "agent.system.base",
		EnableTracing:     true,
		EnableSelfHealing: true,
		BackendConfig:     make(map[string]interface{}),
		Retry: RetryConfig{
			Enabled:      true,
			MaxRetries:   3,
			InitialDelay: 100 * time.Millisecond,
			MaxDelay:     5 * time.Second,
			Multiplier:   2.0,
		},
	}
}

// DefaultPatternConfig returns defaults for pattern injection (enabled by default)
func DefaultPatternConfig() *PatternConfig {
	return &PatternConfig{
		Enabled:            true, // Enabled by default for v1.0.0
		MinConfidence:      0.50, // Balanced confidence threshold (was 0.75)
		MaxPatternsPerTurn: 1,    // Single pattern per turn
		EnableTracking:     true, // Track effectiveness
		UseLLMClassifier:   true, // Use LLM-based intent classifier (more accurate than keyword matching)
	}
}

// ValidatePatternConfig validates pattern configuration
func ValidatePatternConfig(cfg *PatternConfig) error {
	if cfg == nil {
		return nil
	}

	if cfg.MinConfidence < 0.0 || cfg.MinConfidence > 1.0 {
		return fmt.Errorf("min_confidence must be 0.0-1.0, got: %.2f", cfg.MinConfidence)
	}

	if cfg.MaxPatternsPerTurn < 0 || cfg.MaxPatternsPerTurn > 5 {
		return fmt.Errorf("max_patterns_per_turn must be 0-5, got: %d", cfg.MaxPatternsPerTurn)
	}

	return nil
}

// Type aliases for backward compatibility with code that imports pkg/agent.
// These types are now defined in pkg/types to break import cycles.
type Message = types.Message
type ContentBlock = types.ContentBlock
type ThinkingBlock = types.ThinkingBlock
type ToolCall = types.ToolCall
type Usage = types.Usage
type LLMResponse = types.LLMResponse
type LLMProvider = types.LLMProvider
type Session = types.Session
type Context = types.Context
type ProgressCallback = types.ProgressCallback
type ProgressEvent = types.ProgressEvent
type HITLRequestInfo = types.HITLRequestInfo
type ExecutionStage = types.ExecutionStage

// Re-export ExecutionStage constants for backward compatibility
const (
	StagePatternSelection = types.StagePatternSelection
	StageSchemaDiscovery  = types.StageSchemaDiscovery
	StageLLMGeneration    = types.StageLLMGeneration
	StageToolExecution    = types.StageToolExecution
	StageSynthesis        = types.StageSynthesis
	StageHumanInTheLoop   = types.StageHumanInTheLoop
	StageGuardrailCheck   = types.StageGuardrailCheck
	StageSelfCorrection   = types.StageSelfCorrection
	StageCompleted        = types.StageCompleted
	StageFailed           = types.StageFailed
	StageContextFold      = types.StageContextFold
)

// agentContext implements Context
type agentContext struct {
	context.Context
	session          *Session
	tracer           observability.Tracer
	progressCallback ProgressCallback

	// taskBinding is this turn's lazily-filled task attribution slot. Nil when
	// implicit task recording is off or no store is wired.
	taskBinding *taskctx.Binding
	// turnIndex is the session turn this conversation belongs to, taken from
	// the turn the store derived for the opening user message.
	turnIndex int64
	// userMessage seeds an implicit task's title, so a board reads as work
	// rather than as a numbered log.
	userMessage string
}

func (c *agentContext) Session() *Session {
	return c.session
}

func (c *agentContext) Tracer() observability.Tracer {
	return c.tracer
}

func (c *agentContext) ProgressCallback() ProgressCallback {
	return c.progressCallback
}

// TaskBinding returns this turn's lazily-filled task attribution slot.
func (c *agentContext) TaskBinding() *taskctx.Binding { return c.taskBinding }

// TurnIndex returns the session turn this conversation belongs to.
func (c *agentContext) TurnIndex() int64 { return c.turnIndex }

// UserMessage returns the turn's opening user message.
func (c *agentContext) UserMessage() string { return c.userMessage }
