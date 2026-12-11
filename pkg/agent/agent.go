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
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/communication"
	"github.com/teradata-labs/loom/pkg/decision/sites"
	"github.com/teradata-labs/loom/pkg/eventlog"
	"github.com/teradata-labs/loom/pkg/fabric"
	"github.com/teradata-labs/loom/pkg/llm"
	mcpadapter "github.com/teradata-labs/loom/pkg/mcp/adapter"
	"github.com/teradata-labs/loom/pkg/memory"
	"github.com/teradata-labs/loom/pkg/metaagent/learning"
	"github.com/teradata-labs/loom/pkg/observability"
	"github.com/teradata-labs/loom/pkg/patterns"
	"github.com/teradata-labs/loom/pkg/prompts"
	"github.com/teradata-labs/loom/pkg/session"
	"github.com/teradata-labs/loom/pkg/shuttle"
	"github.com/teradata-labs/loom/pkg/shuttle/builtin"
	"github.com/teradata-labs/loom/pkg/skills"
	skillbinding "github.com/teradata-labs/loom/pkg/skills/binding"
	"github.com/teradata-labs/loom/pkg/skills/discovery"
	"github.com/teradata-labs/loom/pkg/skills/hygiene"
	skilltasks "github.com/teradata-labs/loom/pkg/skills/tasks"
	"github.com/teradata-labs/loom/pkg/storage"
	"github.com/teradata-labs/loom/pkg/task"
	"github.com/teradata-labs/loom/pkg/taskctx"
	"github.com/teradata-labs/loom/pkg/types"
	"go.uber.org/zap"
)

// progressCallbackKey is the context key for storing progress callbacks
type progressCallbackKey struct{}

// ContextWithProgressCallback stores a progress callback in the context
// so that nested operations (like tool executions) can emit progress events.
func ContextWithProgressCallback(ctx context.Context, callback ProgressCallback) context.Context {
	return context.WithValue(ctx, progressCallbackKey{}, callback)
}

// ContextWithoutProgressCallback drops whatever progress callback the context
// carries. Work that outlives the call it was started from must not stream
// into that caller's reply. It drops only the callback: the caller's
// cancellation, its tool-approval grant and its task attribution still ride on
// the context, and work meant to outlive its caller removes those too (for
// cancellation, context.WithoutCancel).
func ContextWithoutProgressCallback(ctx context.Context) context.Context {
	return context.WithValue(ctx, progressCallbackKey{}, nil)
}

// ProgressCallbackFromContext retrieves the progress callback from context.
// Returns nil if no callback is stored in the context.
func ProgressCallbackFromContext(ctx context.Context) ProgressCallback {
	if cb, ok := ctx.Value(progressCallbackKey{}).(ProgressCallback); ok {
		return cb
	}
	return nil
}

// NewAgent creates a new Agent instance.
//
// For comprehensive observability, pass instrumented LLM and executor:
//
//	llmProvider = llm.NewInstrumentedProvider(baseProvider, tracer)
//	// Then create agent with WithTracer(tracer)
//
// The agent will automatically use instrumented versions if provided,
// enabling end-to-end tracing of conversations, LLM calls, and tool executions.
func NewAgent(backend fabric.ExecutionBackend, llmProvider LLMProvider, opts ...Option) *Agent {
	// Generate unique ID for this agent instance
	agentID := uuid.New().String()

	a := &Agent{
		id:           agentID,
		backend:      backend,
		llm:          llmProvider,
		tools:        shuttle.NewRegistry(),
		memory:       NewMemory(),
		config:       DefaultConfig(),
		tracer:       observability.NewNoOpTracer(),
		prompts:      nil, // Will be set via options
		tokenCounter: GetTokenCounter(),

		sessionToolLedger: make(map[string]map[string]bool),
		scopedToolNames:   make(map[string]bool),
	}

	// Mutation-debug carrier: its closures read this agent's switch and turn
	// source at log time, so it is safe to wire before options finalize config.
	a.ctxDebug = a.newContextDebug()

	// Default shared memory threshold: 16384 bytes (storage.DefaultSharedMemoryThreshold —
	// the one threshold value of HLD §5.1).
	a.sharedMemoryThreshold = int64(storage.DefaultSharedMemoryThreshold)

	// Enable self-correction by default (guardrails + circuit breakers)
	// Users can opt-out via WithoutSelfCorrection() or provide custom implementations
	a.guardrails = fabric.NewGuardrailEngine()
	a.circuitBreakers = fabric.NewCircuitBreakerManager(fabric.DefaultCircuitBreakerConfig())

	// Apply options (may override defaults above)
	for _, opt := range opts {
		opt(a)
	}

	// Initialize pattern config with defaults if not set
	if a.config.PatternConfig == nil {
		a.config.PatternConfig = DefaultPatternConfig()
	}

	// Decision layer: resolve the configured decider against the LLMs the
	// options just installed. Off unless configured.
	a.initDecisionRouter()
	a.attachSkillRouteDecision()

	// Initialize automatic graph memory extraction if graph memory is enabled.
	if a.graphMemoryStore != nil && a.graphMemoryConfig != nil &&
		a.graphMemoryConfig.Enabled && a.graphMemoryConfig.EnableExtraction {
		a.enableGraphMemoryExtraction = true
		a.graphExtractionCadence = int(a.graphMemoryConfig.ExtractionCadence)
		if a.graphExtractionCadence <= 0 {
			a.graphExtractionCadence = 5
		}
		a.graphToolExecutionsSinceExtraction = 0

		// Conversation-turn-based extraction (fires on LLM responses, not just tool use).
		a.graphConversationExtractionCadence = int(a.graphMemoryConfig.ConversationExtractionCadence)
		a.graphTurnsSinceExtraction = 0
	}

	// Initialize pattern orchestrator
	patternLibrary := patterns.NewLibrary(nil, a.config.PatternsDir)
	a.orchestrator = patterns.NewOrchestrator(patternLibrary)

	// Initialize LLM classifier if configured
	// Use classifier role LLM if available, otherwise fall back to main LLM
	if a.config.PatternConfig.UseLLMClassifier && llmProvider != nil {
		classifierProvider := llmProvider
		if a.classifierLLM != nil {
			classifierProvider = a.classifierLLM
		}
		llmClassifierConfig := patterns.DefaultLLMClassifierConfig(classifierProvider)
		llmClassifier := patterns.NewLLMIntentClassifier(llmClassifierConfig)
		a.orchestrator.SetIntentClassifier(llmClassifier)
	}

	// Create executor with tool registry
	// Note: Pass instrumented executor via SetExecutor() if you want tool tracing
	a.executor = shuttle.NewExecutor(a.tools)
	// Route executor housekeeping logs (e.g. failed stale-index evictions)
	// through the process logger; zap.L() is a no-op unless the host installed
	// one via zap.ReplaceGlobals (cmd_serve does).
	a.executor.SetLogger(zap.L())

	// Set permission checker on executor if provided
	if a.permissionChecker != nil {
		a.executor.SetPermissionChecker(a.permissionChecker)
	}

	// Attach the admission hook chain if provided. A nil chain leaves the
	// executor as a pure pass-through.
	if a.admissionChain != nil {
		a.executor.SetAdmissionChain(a.admissionChain)
	}

	// Wire the caller-identity resolver so admission requests carry UserID.
	if a.identityResolver != nil {
		a.executor.SetIdentityResolver(a.identityResolver)
	}

	// Set up system prompt function for memory
	// This allows dynamic prompt loading from PromptRegistry
	// Context is threaded through for proper RLS user_id propagation in PostgreSQL.
	a.memory.SetSystemPromptFunc(func(ctx context.Context) string {
		return a.getSystemPrompt(ctx)
	})

	// This agent runs on its configured client: a Memory handed on from an
	// agent that switched models must not keep that switch's limits. This
	// runs before applyGatewayBudgetWindow, which skips a Memory that has a
	// window: it must read the window the Memory's owner set, not the one of
	// the earlier agent's switch.
	a.memory.forgetModelSwitch()

	// The limits as the agent's builder resolved them from the agent's
	// settings. The Memory keeps this pair as its owner's.
	ownerWindow, ownerReserved := a.config.MaxContextTokens, a.config.ReservedOutputTokens

	// A Vercel AI Gateway agent with no window configured budgets against
	// the model's listed window, not the memory's default.
	a.baseLimits = a.applyGatewayBudgetWindow()

	// Set context limits for memory (if configured)
	if ownerWindow > 0 || ownerReserved > 0 {
		a.memory.SetContextLimits(ownerWindow, ownerReserved)
	}
	// A window derived for the gateway model is that model's, not a setting:
	// the Memory derives it from the owner's pair, as it does after a
	// runtime model switch. A switch to another gateway model then starts
	// from what the operator set, and a switch back derives this pair again.
	if a.baseLimits != nil {
		a.memory.setLimitsRule(a.baseLimits)
	}

	// K — the recent turns of either role a fold keeps (HLD §5.1, §9).
	if a.config.ProtectedRecentTurns > 0 {
		a.memory.SetProtectedRecentTurns(a.config.ProtectedRecentTurns)
	}

	// Fold deactivates every skill whose manage_skills load pair lies inside
	// the folded region (HLD §4.5) — wired through the skills orchestrator's
	// existing deactivation path plus the per-session tool ledger.
	a.memory.SetSkillDeactivationHook(a.deactivateSkillForFold)

	// Initialize shared memory store for large tool results (#2: Persistent Global Storage)
	// Use global singleton so references work across agent instances and survive restarts.
	// The global store provides:
	// - Shared references across all agents (no per-instance isolation issues)
	// - Disk-backed persistence (survives restarts)
	// - LRU eviction to disk (survives memory pressure)
	a.sharedMemory = storage.GetGlobalSharedMemory(&storage.Config{
		MaxMemoryBytes:       500 * 1024 * 1024, // 500MB in-memory hot cache (increased for data-intensive workloads)
		CompressionThreshold: 1024 * 1024,       // Compress results >1MB
		TTLSeconds:           3600,              // 1 hour TTL (both memory and disk)
	})

	// Set shared memory on agent memory for coordination
	if a.memory != nil {
		a.memory.SetSharedMemory(a.sharedMemory)
		// Pass tracer to memory for error logging in swap operations
		a.memory.SetTracer(a.tracer)
		// Pass LLM provider to memory for semantic search reranking
		// Use dedicated compressor LLM if available, otherwise main LLM
		if a.compressorLLM != nil {
			a.memory.SetLLMProvider(a.compressorLLM)
		} else {
			a.memory.SetLLMProvider(a.llm)
		}

		// Default-on memory compression: wire an LLM-backed compressor so L2
		// compaction preserves decisions and approvals-with-scope via the
		// registry-sourced compaction prompt. Requires both an LLM (dedicated
		// compressor LLM preferred) and a prompt registry; without either, no
		// compressor is wired and the fold drops old turns with an
		// "(unsummarized)" marker instead of summarising them.
		compressorLLM := a.llm
		if a.compressorLLM != nil {
			compressorLLM = a.compressorLLM
		}
		if compressorLLM != nil && a.prompts != nil {
			caller := newPromptRegistryCompressor(compressorLLM, a.prompts)
			if a.compressorLLM == nil {
				// The compressor is the agent's own model: its served window
				// is the agent's. (No == on providers: a value-type provider
				// with a slice field panics when compared.)
				caller.servedWindow = a.config.MaxModelContextTokens
			} else {
				// A dedicated compressor model: its own served window
				// (compressor_llm.max_model_context_tokens), else its listing.
				caller.servedWindow = a.config.CompressorMaxModelContextTokens
			}
			a.builtCompressor = NewLLMCompressor(caller)
			a.memory.SetCompressor(a.builtCompressor)
		}
	}
	// The client the agent is built with: llm.max_model_context_tokens
	// describes its server, and a runtime switch back to it restores the
	// limits set on the Memory (switchLimitsLocked).
	if a.llm != nil {
		a.baseProvider, a.baseModel = a.llm.Name(), a.llm.Model()
	}
	if a.compressorLLM != nil {
		a.baseCompressorProvider, a.baseCompressorModel = a.compressorLLM.Name(), a.compressorLLM.Model()
	}

	// Set shared memory on executor so large tool results are stored in the same store
	// that GetToolResultTool retrieves from (fixes tool reference loop bug)
	if a.executor != nil && a.sharedMemory != nil {
		threshold := int64(storage.DefaultSharedMemoryThreshold)
		if a.sharedMemoryThreshold >= 0 {
			threshold = a.sharedMemoryThreshold
		}
		a.executor.SetSharedMemory(a.sharedMemory, threshold)

		// The approved-set accessor is a dedicated session-keyed membership
		// store (not the shared-memory cache): authorization state must not be
		// evictable and renders union rather than replace.
		a.executor.SetApprovedSet(shuttle.NewApprovedSet())
	}

	// The findings channel is retired: neither the record_finding tool nor automatic
	// extraction exists. Durable notes belong in the conversation or in the stores.

	// shell_execute is no longer auto-registered in NewAgent
	// Agents that need shell_execute must explicitly list it in config.Tools.Builtin
	// Registration happens in AgentRegistry.CreateAgent() based on config

	// Note: tool_search is registered by AgentRegistry when a global tool registry is available
	// Individual agents don't have access to the global tool registry during construction

	// query_tool_result pages a current-turn tool result whole and recall
	// retrieves summary-cited conversation spans (HLD §6). Both are registered by
	// default — their doors are printed by a cut result's tail and the summary's
	// citations respectively — through RegisterTool, so the WithoutBuiltinTool
	// suppression set is honoured.
	queryTool := shuttle.Tool(NewQueryToolResultTool(a))
	recallTool := shuttle.Tool(NewRecallTool(a))
	if a.prompts != nil {
		queryTool = shuttle.NewPromptAwareTool(queryTool, a.prompts, "tools.query_tool_result")
		recallTool = shuttle.NewPromptAwareTool(recallTool, a.prompts, "tools.recall")
	}
	a.RegisterTool(queryTool)
	a.RegisterTool(recallTool)

	// task_list: the session's working checklist. Opt-in (WithTaskList, or
	// "task_list" in the agent configuration's tools.builtin): an agent that
	// does not ask for it keeps the tool surface it had. Registered through
	// RegisterTool, so the WithoutBuiltinTool suppression set is honoured.
	// Its state lives on the session (types.TaskList), outside Messages, so
	// context relief cannot touch it.
	if a.taskListEnabled {
		taskTool := shuttle.Tool(NewTaskListTool(a))
		if a.prompts != nil {
			taskTool = shuttle.NewPromptAwareTool(taskTool, a.prompts, "tools.task_list")
		}
		a.RegisterTool(taskTool)
	}

	// Register graph_memory tool eagerly (not progressive disclosure).
	// Unlike conversation_memory which depends on runtime state (L2 swap events),
	// graph_memory only depends on graphMemoryStore + graphMemoryConfig — both known
	// at construction time. Registering here ensures the tool is in the LLM's tool
	// list from the very first conversation turn, matching the system prompt supplement
	// that references it. The post-loop calls in Chat/ChatWithProgress are harmless
	// no-ops since checkAndRegisterGraphMemoryTool early-returns if already registered.
	a.checkAndRegisterGraphMemoryTool()
	a.checkAndRegisterTaskBoardTool()
	a.checkAndRegisterManageSkillsTool()
	a.checkAndRegisterLoadPatternTool()
	a.checkAndRegisterDecideTool()

	// Auto-wire the skill task emitter when both the skill subsystem AND
	// the task subsystem are configured. The emitter is the bridge between
	// skill activations and task board entries (skills overhaul Phase 6).
	// Caller can preempt this by setting WithSkillTaskEmitter explicitly.
	if a.skillTaskEmitter == nil && a.skillOrchestrator != nil && a.taskManager != nil {
		a.skillTaskEmitter = skilltasks.NewEmitter(a.taskManager, a.taskDecomposer)
	}

	// Auto-wire the implicit task emitter whenever the task subsystem is
	// configured, mirroring the skill emitter above. Without this, implicit
	// recording only happened where a host explicitly passed
	// WithImplicitTaskEmitter — so registry-built agents, and every subagent
	// spawned through them, minted nothing.
	//
	// This wires the EMITTER, which is what registry-built agents lacked. It does
	// not make SUBAGENT_SPAWN fire: the runtime passes TOOL_CALL (dispatchOneCall)
	// and HUMAN_REQUEST (maybeParkBatch) and nothing else — task.RuntimeFiredTriggers
	// is the authoritative list — so SUBAGENT_SPAWN, SKILL_ACTIVATION and
	// WORKFLOW_STEP remain unused and no subagent-spawn task is minted from that
	// trigger. Said plainly because the previous wording read as though this
	// change had closed that too.
	//
	// The policy is resolved from the agent's OWN task board config. Passing nil
	// here — the hardcoded default — made every knob the proto advertises inert
	// on this path: mode, triggers, excluded_triggers and max_per_session were
	// all ignored, so `mode: DISABLED` still minted a task. A feature that
	// writes durable rows by default needs an off switch that works. It also
	// split one policy in two, because buildTaskContext resolves the real config
	// for ExcludedCreatedVia — emitter and renderer could disagree about the
	// same setting.
	//
	// Reading it here needs no reordering: options are applied at the top of
	// NewAgent, so taskBoardConfig is already final, and GetImplicitTasks is the
	// generated nil-safe getter. An agent that says nothing about tasks still
	// resolves to the opt-out default — recording on, capped per session, and
	// the resulting tasks excluded from the agent's own task queries so they
	// cost no context. A host that wants something the proto cannot express
	// passes WithImplicitTaskEmitter explicitly, which preempts this.
	//
	// Cost is bounded by construction: EnsureForTurn memoizes on
	// (session, turn) behind an in-memory check that runs before any query, so
	// this is at most one task minted per turn that calls a tool, and nothing
	// at all on turns that don't.
	if a.implicitTasks == nil && a.taskManager != nil {
		policy := task.ResolveImplicitPolicy(a.taskBoardConfig.GetImplicitTasks())
		if policy.Enabled && !policy.CanFire() {
			// Every knob parsed and validated, and nothing will ever be
			// recorded: the configured triggers are ones the runtime does not
			// fire yet. Said once, here, rather than discovered from an empty
			// board.
			zap.L().Warn("implicit_tasks is enabled but no configured trigger is fired by the runtime; nothing will be recorded",
				zap.String("agent", a.config.Name),
				zap.Strings("fired_by_runtime", triggerNames(task.RuntimeFiredTriggers())))
		}
		a.implicitTasks = task.NewImplicitEmitter(a.taskManager, policy, a.tracer, zap.L())
	}

	// Install the sticky-while-open-tasks checker on the orchestrator
	// when both the skill subsystem and the task subsystem are present.
	// Eviction will treat any active skill with non-DONE+non-CANCELLED
	// tasks for this (skill, session) pair as sticky, so in-flight work
	// is never abandoned mid-turn. (Skills overhaul deferred work C.)
	if a.skillOrchestrator != nil && a.taskManager != nil {
		taskMgr := a.taskManager
		a.skillOrchestrator.SetStickinessChecker(func(skillName, sessionID string) bool {
			open, err := taskMgr.HasOpenSkillTasks(context.Background(), skillName, sessionID)
			if err != nil {
				// Treat lookup failures as "not sticky" so eviction can
				// still proceed; logging is enough.
				zap.L().Debug("stickiness check failed",
					zap.String("skill", skillName),
					zap.String("session", sessionID),
					zap.Error(err))
				return false
			}
			return open
		})
	}

	// Construct the end-of-turn hygiene auditor + enforcer when both the
	// skill and task subsystems are wired. The auditor inspects tasks
	// emitted by currently-active skills via SkillIdempotencyKey; the
	// enforcer applies the resolved HygienePolicy from SkillsConfig.Hygiene
	// at end-of-turn (see runConversationLoop). Caller can preempt by
	// providing a non-nil pair via Option before NewAgent returns.
	if a.hygieneAuditor == nil && a.skillOrchestrator != nil && a.taskManager != nil {
		a.hygieneAuditor = hygiene.NewAuditor(
			a.taskManager,
			a.skillOrchestrator,
			hygiene.WithTracer(a.tracer),
			hygiene.WithLogger(zap.L()),
		)
	}
	if a.hygieneEnforcer == nil && a.taskManager != nil {
		a.hygieneEnforcer = hygiene.NewEnforcer(
			a.taskManager,
			hygiene.WithEnforcerTracer(a.tracer),
			hygiene.WithEnforcerLogger(zap.L()),
			hygiene.WithAgentID(a.GetID()),
		)
	}

	// Install an eviction callback that boosts graph memory salience for
	// entities related to the evicted skill. When a skill is evicted, its
	// related knowledge becomes more relevant (the agent just used it),
	// so touching those memories strengthens future retrieval. Zero LLM
	// calls — pure FTS search + TouchMemories.
	if a.skillOrchestrator != nil && a.graphMemoryStore != nil {
		store := a.graphMemoryStore
		agentName := a.graphMemoryKey()
		a.skillOrchestrator.SetOnSkillEviction(func(sessionID string, skill *skills.Skill, activeFor time.Duration) {
			ctx := context.Background()

			// Build search query from skill name + first 3 keywords.
			query := skill.Name
			keywords := skill.Trigger.Keywords
			if len(keywords) > 3 {
				keywords = keywords[:3]
			}
			for _, kw := range keywords {
				query += " " + kw
			}

			entities, err := store.SearchEntities(ctx, agentName, query, 5)
			if err != nil {
				zap.L().Debug("eviction salience boost: entity search failed",
					zap.String("skill", skill.Name),
					zap.String("session", sessionID),
					zap.Error(err))
				return
			}

			var memoryIDs []string
			for _, ent := range entities {
				memories, recallErr := store.Recall(ctx, memory.RecallOpts{
					AgentID:   agentName,
					EntityIDs: []string{ent.ID},
					Limit:     3,
				})
				if recallErr != nil {
					continue
				}
				for _, mem := range memories {
					memoryIDs = append(memoryIDs, mem.ID)
				}
			}

			if len(memoryIDs) == 0 {
				return
			}

			// Deduplicate.
			seen := make(map[string]struct{}, len(memoryIDs))
			deduped := memoryIDs[:0]
			for _, id := range memoryIDs {
				if _, exists := seen[id]; !exists {
					seen[id] = struct{}{}
					deduped = append(deduped, id)
				}
			}

			if touchErr := store.TouchMemories(ctx, deduped); touchErr != nil {
				zap.L().Debug("eviction salience boost: TouchMemories failed",
					zap.String("skill", skill.Name),
					zap.Error(touchErr))
				return
			}

			zap.L().Debug("eviction salience boost: touched memories",
				zap.String("skill", skill.Name),
				zap.String("session", sessionID),
				zap.Duration("active_for", activeFor),
				zap.Int("entity_count", len(entities)),
				zap.Int("memory_count", len(deduped)))
		})
	}

	// Wire restore re-fire: after a restart replay, the memory manager walks a
	// session's durable messages and calls back here to re-activate each loaded
	// skill (with its required tools) and re-register the disclosure tools
	// implied by durable error/large-result records, so a restored session
	// advertises the same tools and reports the same active skills as a live one.
	if a.memory != nil {
		a.memory.SetRestoreReFireHooks(a.reFireSkillActivation)
		a.memory.SetRestoreSkillResetHook(a.resetSessionSkills)
		a.memory.SetContextDebug(a.ctxDebug)
	}

	return a
}

// reFireSkillActivation re-activates a skill by name during restore replay:
// it pins the skill (no-evict) into the session and wires its required tools,
// mirroring a manage_skills load so a restored session's active skills and
// advertised tools match a live one. Called from the memory manager's restore
// walk for each durable load marker. A skill missing from the library is
// logged and skipped.
func (a *Agent) reFireSkillActivation(sessionID, skillName string) {
	// A restore can be the FIRST thing a fresh process does, before any turn has
	// run. Freeze the base set here too: re-firing wires the skill's required
	// tools, and with no base snapshot yet every one of them — including tools
	// that are base for all sessions — would be marked session-scoped and hidden
	// from every other session for the process's lifetime. captureBaseTools is
	// idempotent, so whichever of restore or the first turn arrives first wins,
	// and both run after the embedder's construction-time registration.
	a.captureBaseTools()
	if a.skillOrchestrator == nil {
		return
	}
	lib := a.skillOrchestrator.GetLibrary()
	if lib == nil {
		return
	}
	skill, err := lib.Load(skillName)
	if err != nil {
		zap.L().Warn("restore re-fire: skill not found; skipping",
			zap.String("skill", skillName),
			zap.String("session", sessionID),
			zap.Error(err))
		return
	}
	a.skillOrchestrator.ActivatePinned(sessionID, skill, "restore_replay", skillName, 1.0)
	a.enforceRequiredSkillTools(sessionID)
}

// Option is a functional option for configuring an Agent.
type Option func(*Agent)

// WithTracer sets the observability tracer.
func WithTracer(tracer observability.Tracer) Option {
	return func(a *Agent) {
		a.tracer = tracer
	}
}

// WithPrompts sets the prompt registry.
func WithPrompts(registry prompts.PromptRegistry) Option {
	return func(a *Agent) {
		a.prompts = registry
	}
}

// WithConfig replaces the entire agent configuration. Apply it before options
// that set individual configuration fields.
func WithConfig(config *Config) Option {
	return func(a *Agent) {
		if config == nil {
			return
		}
		// Identity fields that other options write (WithName, WithDescription,
		// WithSystemPrompt) survive a later WithConfig whose copy of them is
		// empty. Every registry- and CLI-built agent applied WithSystemPrompt
		// and then WithConfig with a fresh Config, and lost its system prompt;
		// agents configured to hold a stance answered on the merits instead.
		if prev := a.config; prev != nil {
			if config.Name == "" {
				config.Name = prev.Name
			}
			if config.Description == "" {
				config.Description = prev.Description
			}
			if config.SystemPrompt == "" {
				config.SystemPrompt = prev.SystemPrompt
			}
			if config.SystemPromptKey == "" {
				config.SystemPromptKey = prev.SystemPromptKey
			}
		}
		a.config = config
	}
}

// WithMemory sets a custom memory manager.
func WithMemory(memory *Memory) Option {
	return func(a *Agent) {
		a.memory = memory
	}
}

// WithSharedMemory sets the SharedMemoryStore for large tool result storage.
// This enables agents to store and reference large tool outputs efficiently.
func WithSharedMemory(sharedMemory interface{}) Option {
	return func(a *Agent) {
		if sm, ok := sharedMemory.(*storage.SharedMemoryStore); ok {
			a.sharedMemory = sm
		}
	}
}

// WithCompressionProfile sets the compression profile for memory management.
// This controls compression thresholds and batch sizes for conversation history.
func WithCompressionProfile(profile *CompressionProfile) Option {
	return func(a *Agent) {
		a.memory.SetCompressionProfile(profile)
	}
}

// WithPermissionChecker sets the permission checker for tool execution.
func WithPermissionChecker(checker *shuttle.PermissionChecker) Option {
	return func(a *Agent) {
		a.permissionChecker = checker
	}
}

// WithAdmissionHooks sets the admission hook chain consulted before every tool
// body runs. The chain carries the name-level permission check as its first
// hook; a nil chain leaves tool execution as a pure pass-through.
func WithAdmissionHooks(chain *shuttle.Chain) Option {
	return func(a *Agent) {
		a.admissionChain = chain
	}
}

// WithIdentityResolver sets the resolver that reads the caller identity
// (AdmissionRequest.UserID) from the call context. The value lookup is injected
// by the composition root because pkg/agent cannot import the storage layer
// that owns the user-id context key without an import cycle.
func WithIdentityResolver(resolver func(context.Context) string) Option {
	return func(a *Agent) {
		a.identityResolver = resolver
	}
}

// WithGuardrails enables pre-flight validation and error tracking.
func WithGuardrails(guardrails *fabric.GuardrailEngine) Option {
	return func(a *Agent) {
		a.guardrails = guardrails
	}
}

// WithCircuitBreakers enables failure isolation for tools.
func WithCircuitBreakers(breakers *fabric.CircuitBreakerManager) Option {
	return func(a *Agent) {
		a.circuitBreakers = breakers
	}
}

// WithoutSelfCorrection explicitly disables self-correction (guardrails + circuit breakers).
// By default, agents have self-correction enabled. Use this option to disable it.
// Note: This creates a marker guardrails/breakers that prevents default initialization.
func WithoutSelfCorrection() Option {
	return func(a *Agent) {
		// Set to a zero-capacity manager to signal "explicitly disabled"
		// This prevents the default initialization in NewAgent
		a.guardrails = nil
		a.circuitBreakers = nil
	}
}

// WithoutBuiltinTool suppresses the named builtin tool from surfacing to the
// LLM. The corresponding subsystem (e.g. the graph memory extractor, task
// manager, error store) keeps running — only the tool definition is hidden
// from the agent's tool list.
//
// Used by the server to enforce tools.minimal / tools.none policy without
// disabling subsystem wiring. Pass one name per call; call repeatedly to
// suppress multiple tools.
//
// Currently honoured for: graph_memory, task_board, query_tool_result,
// recall, manage_skills, load_pattern, task_list. Other tools either
// are registered eagerly by the caller (cmd_serve) and can be omitted there,
// or are not subject to suppression.
func WithoutBuiltinTool(name string) Option {
	return func(a *Agent) {
		if name == "" {
			return
		}
		if a.suppressedBuiltinTools == nil {
			a.suppressedBuiltinTools = make(map[string]bool)
		}
		a.suppressedBuiltinTools[name] = true
	}
}

// WithTaskList gives the agent the task_list tool: the session's working
// checklist, shown to the model on every step. It is opt-in. An agent built
// without it has the same tool surface as before task_list existed.
//
// An embedder passes it to NewAgent. The registry passes it for an agent
// whose configuration lists "task_list" in tools.builtin.
// WithoutBuiltinTool("task_list") still hides the tool.
func WithTaskList() Option {
	return func(a *Agent) {
		a.taskListEnabled = true
	}
}

// isBuiltinToolSuppressed reports whether the named tool has been suppressed
// via WithoutBuiltinTool. Read-only; safe under the agent's normal mutex
// discipline because the suppression map is set at construction and not
// mutated afterwards.
func (a *Agent) isBuiltinToolSuppressed(name string) bool {
	if len(a.suppressedBuiltinTools) == 0 {
		return false
	}
	return a.suppressedBuiltinTools[name]
}

// WithName sets the agent name in the configuration.
func WithName(name string) Option {
	return func(a *Agent) {
		a.config.Name = name
	}
}

// WithGraphMemoryAgentID sets the stable key for graph memory reads and writes
// (Config.GraphMemoryAgentID), so memories survive a rename of the agent.
func WithGraphMemoryAgentID(id string) Option {
	return func(a *Agent) {
		a.config.GraphMemoryAgentID = id
	}
}

// WithSystemPrompt sets the direct system prompt text.
func WithSystemPrompt(prompt string) Option {
	return func(a *Agent) {
		a.config.SystemPrompt = prompt
	}
}

// WithDescription sets the agent description.
func WithDescription(description string) Option {
	return func(a *Agent) {
		a.config.Description = description
	}
}

// WithROM sets the ROM identifier used to compose the system prompt.
func WithROM(rom string) Option {
	return func(a *Agent) {
		a.config.Rom = rom
	}
}

// WithMetadata sets a copy of the agent metadata.
func WithMetadata(metadata map[string]string) Option {
	return func(a *Agent) {
		a.config.Metadata = maps.Clone(metadata)
	}
}

// WithMessageQueue enables async agent-to-agent messaging.
// When set, agents can send/receive messages via the queue, enabling
// fire-and-forget, request-response, and acknowledgment-based communication.
func WithMessageQueue(queue *communication.MessageQueue) Option {
	return func(a *Agent) {
		a.messageQueue = queue
	}
}

// WithJudgeLLM sets the LLM provider for evaluation operations.
func WithJudgeLLM(llm LLMProvider) Option {
	return func(a *Agent) {
		a.judgeLLM = llm
	}
}

// WithOrchestratorLLM sets the LLM provider for fork-join merge/synthesis.
func WithOrchestratorLLM(llm LLMProvider) Option {
	return func(a *Agent) {
		a.orchestratorLLM = llm
	}
}

// WithClassifierLLM sets the LLM provider for intent classification.
func WithClassifierLLM(llm LLMProvider) Option {
	return func(a *Agent) {
		a.classifierLLM = llm
	}
}

// WithCompressorLLM sets the LLM provider for memory compression.
func WithCompressorLLM(llm LLMProvider) Option {
	return func(a *Agent) {
		a.compressorLLM = llm
	}
}

// WithPatternConfig sets pattern configuration.
func WithPatternConfig(cfg *PatternConfig) Option {
	return func(a *Agent) {
		a.config.PatternConfig = cfg
	}
}

// WithPatternInjection enables/disables pattern injection.
func WithPatternInjection(enabled bool) Option {
	return func(a *Agent) {
		if a.config.PatternConfig == nil {
			a.config.PatternConfig = DefaultPatternConfig()
		}
		a.config.PatternConfig.Enabled = enabled
	}
}

// WithSkillOrchestrator sets the skill orchestrator for skill activation and injection.
func WithSkillOrchestrator(orch *skills.Orchestrator) Option {
	return func(a *Agent) {
		a.skillOrchestrator = orch
	}
}

// WithSkillDiscovery wires the top-level Discovery. Skills are pulled by the
// model through manage_skills, so the conversation loop performs no discovery,
// matching or activation of its own; the wired Discovery is available to
// callers that drive it directly.
func WithSkillDiscovery(d *discovery.Discovery) Option {
	return func(a *Agent) {
		a.skillDiscovery = d
	}
}

// WithSkillTaskEmitter wires the skill task emitter. When set and the
// skill's EffectiveEmitTasks() returns true, freshly-activated skills
// materialize tasks onto the agent's task board. Requires that the
// agent's task manager is also configured.
func WithSkillTaskEmitter(e *skilltasks.Emitter) Option {
	return func(a *Agent) {
		a.skillTaskEmitter = e
	}
}

// WithEventLog enables the durable, tool-call-granularity execution log
// (issue #229) for crash-resumable conversation loops, and holds the session
// lease on that store. A nil store leaves recording disabled — every
// write-ahead call becomes a no-op, and ResumeSession is unavailable (returns
// ErrEventLogDisabled).
func WithEventLog(store eventlog.EventLogStore) Option {
	return func(a *Agent) {
		a.eventLog = store
		if store != nil {
			a.sessionLeases = store
		}
	}
}

// WithSessionLeases holds the session lease on store without recording
// events: one turn at a time per session, whichever process or agent object
// runs it. The lease is the lock the event log uses; a backend that has the
// log's tables has the lock, whether or not recording is on.
func WithSessionLeases(store eventlog.SessionLeaseStore) Option {
	return func(a *Agent) {
		if store != nil {
			a.sessionLeases = store
		}
	}
}

// HasEventLog reports whether the agent was built with an event log
// (WithEventLog). An agent built with one holds the session lease on the
// log's store (holdSessionLease), so two turns in one session are kept
// apart. The state-machine executor in pkg/orchestration calls it, and
// refuses a machine that names an agent without an event log.
func (a *Agent) HasEventLog() bool {
	return a.eventLog != nil
}

// captureBaseTools records the always-advertised tool set — every tool present
// before any event-driven (session-scoped) registration. Idempotent: the first
// call wins, so it must run before the first skill-required or progressive-
// disclosure registration of the agent's life (the top of runConversationLoop).
func (a *Agent) captureBaseTools() {
	a.baseToolsOnce.Do(func() {
		names := a.tools.List()
		a.mu.Lock()
		a.baseToolNames = make(map[string]bool, len(names))
		for _, n := range names {
			a.baseToolNames[n] = true
		}
		a.mu.Unlock()
	})
}

// registerSessionTool records name into sessionID's advertised set so the tool
// surfaces for THIS session on its next — and current, since the set is
// re-derived per provider call — turn. A base always-advertised name is not
// marked session-scoped, so a skill requiring a base tool never hides it from
// other sessions. This is the API D-A (manage_skills load) and D-restore
// (replay) use to advertise a tool into a single session.
func (a *Agent) registerSessionTool(sessionID string, name string) {
	if name == "" {
		return
	}
	if sessionID == "" {
		sessionID = a.GetID()
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.sessionToolLedger[sessionID] == nil {
		a.sessionToolLedger[sessionID] = make(map[string]bool)
	}
	a.sessionToolLedger[sessionID][name] = true
	if !a.baseToolNames[name] {
		a.scopedToolNames[name] = true
	}
}

// advertisedTools is the per-session tool projection offered on a provider call:
// every registered tool that is base (not session-scoped) or present in this
// session's ledger, with skill-excluded and permission-hidden tools removed and
// the result name-sorted for a deterministic order that is byte-stable across
// consecutive calls unless this session's own ledger changed. Re-derived per
// provider call so a mid-turn registration surfaces on the same turn.
func (a *Agent) advertisedTools(session *Session) []shuttle.Tool {
	all := a.tools.ListTools()

	sessionID := a.GetID()
	if session != nil && session.ID != "" {
		sessionID = session.ID
	}

	a.mu.RLock()
	ledger := a.sessionToolLedger[sessionID]
	out := make([]shuttle.Tool, 0, len(all))
	for _, t := range all {
		name := t.Name()
		if !a.scopedToolNames[name] || ledger[name] {
			out = append(out, t)
		}
	}
	a.mu.RUnlock()

	out = a.applySkillExcludedTools(out, session)
	out = a.applyPermissionToolFilter(out)

	sort.Slice(out, func(i, j int) bool {
		return out[i].Name() < out[j].Name()
	})
	return out
}

// enforceRequiredSkillTools auto-registers tools listed in active skills'
// SkillToolConfig.RequiredTools when they are available in the builtin
// catalog and not already registered. Tools that aren't builtin-known are
// logged at Warn so operators can see what's missing without breaking the
// turn — the agent continues with whatever tools ARE registered.
//
// MCP servers (SkillToolConfig.MCPServers) are not yet activated by skill
// activation; the field is parsed but not enforced. A future change can
// add an MCPManager hook here.
func (a *Agent) enforceRequiredSkillTools(sessionID string) {
	if a.skillOrchestrator == nil {
		return
	}
	active := a.skillOrchestrator.GetActiveSkills(sessionID)
	if len(active) == 0 {
		return
	}
	for _, as := range active {
		if as == nil || as.Skill == nil {
			continue
		}
		for _, name := range as.Skill.Tools.RequiredTools {
			if !a.tools.IsRegistered(name) {
				if tool := builtin.ByName(name); tool != nil {
					a.tools.Register(tool)
					zap.L().Debug("skill required tool auto-registered (builtin)",
						zap.String("skill", as.Skill.Name),
						zap.String("tool", name))
				} else if err := a.resolveSkillTool(name, as.Skill.Tools.MCPServers); err != nil {
					// A non-builtin (MCP/registry) tool that does not
					// resolve is logged and skipped; the turn continues
					// without it.
					zap.L().Warn("skill required tool not resolvable; skipping",
						zap.String("skill", as.Skill.Name),
						zap.String("tool", name),
						zap.Strings("mcp_servers", as.Skill.Tools.MCPServers),
						zap.Error(err))
					continue
				}
			}
			// Advertise the required tool into THIS session even when another
			// session registered the definition first. Base tools are ignored
			// by registerSessionTool, so requiring one never hides it elsewhere.
			a.registerSessionTool(sessionID, name)
		}
	}
}

// resetSessionSkills deactivates every active skill of a session, with the
// tools only those skills required, ahead of a reload's re-fire, which then
// re-activates exactly the skills loaded in the live history.
func (a *Agent) resetSessionSkills(sessionID string) {
	if a.skillOrchestrator == nil {
		return
	}
	for _, as := range a.skillOrchestrator.GetActiveSkills(sessionID) {
		if as != nil && as.Skill != nil && historyBackedActivation(as.TriggerType) {
			a.deactivateSkillForFold(sessionID, as.Skill.Name)
		}
	}
}

// historyBackedActivation is whether a skill activation has a manage_skills
// load row in the session's history behind it, so a reload re-fires it from
// that row: a load the model made, a slash command, or an earlier replay. An
// activation from elsewhere — the MCP bridge's API, a keyword or an
// always-on rule — has no row, and a reload leaves it in place.
func historyBackedActivation(triggerType string) bool {
	switch triggerType {
	case "manual_load", "slash_command", "restore_replay":
		return true
	}
	return false
}

// deactivateSkillForFold is fold's skill-deactivation path (HLD §4.5): when a
// skill's manage_skills load pair is folded, the skill is deactivated via the
// orchestrator's existing path and its required tools leave the session's
// advertised ledger — so they leave the provider tools parameter at the next
// compile. Re-loading the skill is the door back. A tool still required by a
// remaining active skill (or base) stays.
func (a *Agent) deactivateSkillForFold(sessionID, skillName string) {
	if a.skillOrchestrator == nil {
		return
	}
	var required []string
	for _, as := range a.skillOrchestrator.GetActiveSkills(sessionID) {
		if as != nil && as.Skill != nil && as.Skill.Name == skillName {
			required = as.Skill.Tools.RequiredTools
		}
	}

	a.skillOrchestrator.DeactivateSkill(sessionID, skillName)

	still := map[string]bool{}
	for _, as := range a.skillOrchestrator.GetActiveSkills(sessionID) {
		if as == nil || as.Skill == nil {
			continue
		}
		for _, n := range as.Skill.Tools.RequiredTools {
			still[n] = true
		}
	}
	a.mu.Lock()
	if ledger := a.sessionToolLedger[sessionID]; ledger != nil {
		for _, n := range required {
			if !still[n] {
				delete(ledger, n)
			}
		}
	}
	a.mu.Unlock()
}

// applySkillExcludedTools filters the input tool slice by removing any
// tool whose name appears in any active skill's
// SkillToolConfig.ExcludedTools. Multiple active skills' exclusions union;
// a tool excluded by ANY active skill is removed for this turn.
//
// The filter is per-turn (no permanent unregistration) so deactivating a
// skill restores its excluded tools on subsequent turns automatically.
func (a *Agent) applySkillExcludedTools(in []shuttle.Tool, session *Session) []shuttle.Tool {
	if a.skillOrchestrator == nil || session == nil {
		return in
	}
	sessionID := session.ID
	if sessionID == "" {
		sessionID = a.GetID()
	}
	active := a.skillOrchestrator.GetActiveSkills(sessionID)
	if len(active) == 0 {
		return in
	}
	excluded := make(map[string]bool)
	for _, as := range active {
		if as == nil || as.Skill == nil {
			continue
		}
		for _, name := range as.Skill.Tools.ExcludedTools {
			excluded[name] = true
		}
	}
	if len(excluded) == 0 {
		return in
	}
	out := make([]shuttle.Tool, 0, len(in))
	for _, tool := range in {
		if excluded[tool.Name()] {
			continue
		}
		out = append(out, tool)
	}
	return out
}

// applyPermissionToolFilter removes any tool the permission checker would never
// allow — hard-disabled tools, or approval-required tools when no approval
// mechanism is wired up — so the LLM is only offered tools it can actually
// execute. Without this the model "discovers" a disabled tool by calling it and
// eating a denial: a wasted turn, plus an intentional policy decision logged as
// a tool failure. The graph_memory/task_board subsystems keep functioning
// regardless of this filter; it only trims the tool names offered to the model
// (those names are still hidden if an explicit deny pattern matches them).
func (a *Agent) applyPermissionToolFilter(in []shuttle.Tool) []shuttle.Tool {
	if a.permissionChecker == nil {
		return in
	}
	out := make([]shuttle.Tool, 0, len(in))
	for _, tool := range in {
		if tool == nil || a.permissionChecker.Advertisable(tool.Name()) {
			out = append(out, tool)
		}
	}
	return out
}

// RegisterTool registers a tool with the agent. Honours the
// WithoutBuiltinTool suppression set: if the tool's name has been
// suppressed via that option, the registration is silently skipped so
// the LLM never sees the tool. Subsystems that drive the tool keep
// running — only the surface is hidden.
func (a *Agent) RegisterTool(tool shuttle.Tool) {
	if tool != nil && a.isBuiltinToolSuppressed(tool.Name()) {
		return
	}
	a.tools.Register(tool)
}

// RegisterTools registers multiple tools, honouring per-name suppression.
func (a *Agent) RegisterTools(tools ...shuttle.Tool) {
	for _, tool := range tools {
		a.RegisterTool(tool)
	}
}

// UnregisterTool unregisters a tool by name.
func (a *Agent) UnregisterTool(name string) {
	a.tools.Unregister(name)
}

// RegisterLazyTools registers tools that will only be added to the active tool set
// when trigger(userMessage) returns true. Safe to call concurrently.
func (a *Agent) RegisterLazyTools(tools []shuttle.Tool, trigger func(string) bool) {
	if len(tools) == 0 || trigger == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.lazyToolSets = append(a.lazyToolSets, lazyToolSet{tools: tools, trigger: trigger})
}

// evaluateLazyTools promotes any lazy tool sets whose trigger matches msg
// into the active registry. Idempotent — already-registered tools are skipped.
// Promoted tools are base (not session-scoped), so they advertise to every
// session. Called from the conversation loop before the per-turn tool projection.
func (a *Agent) evaluateLazyTools(msg string) {
	a.mu.RLock()
	sets := make([]lazyToolSet, len(a.lazyToolSets))
	copy(sets, a.lazyToolSets)
	a.mu.RUnlock()

	for _, set := range sets {
		// Short-circuit if all tools in this set are already registered.
		allRegistered := true
		for _, t := range set.tools {
			if !a.tools.IsRegistered(t.Name()) {
				allRegistered = false
				break
			}
		}
		if allRegistered {
			continue
		}
		if set.trigger(msg) {
			for _, t := range set.tools {
				if !a.tools.IsRegistered(t.Name()) {
					a.tools.Register(t)
				}
			}
		}
	}
}

// ToolCount returns the number of registered tools.
func (a *Agent) ToolCount() int {
	return a.tools.Count()
}

// ListTools returns a list of all registered tool names.
func (a *Agent) ListTools() []string {
	return a.tools.List()
}

// GetName returns the agent name from configuration.
func (a *Agent) GetName() string {
	return a.config.Name
}

// GetID returns the agent's unique identifier.
// Every agent instance has a UUID assigned by NewAgent().
// Registry-managed agents have stable GUIDs persisted to database.
func (a *Agent) GetID() string {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.id
}

// SetID sets the agent's ID (used by Registry for stable GUID assignment).
// This method allows external systems to set a stable GUID for the agent.
// IMPORTANT: This should only be called during agent initialization or hot-reload.
func (a *Agent) SetID(id string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.id = id
}

// SetToolRegistryForDynamicDiscovery configures the tool registry for dynamic tool discovery.
// When enabled, agents can use tools discovered via tool_search without explicit registration.
// MCP tools and builtin tools found in the registry will be dynamically registered when first used.
func (a *Agent) SetToolRegistryForDynamicDiscovery(toolRegistry shuttle.ToolRegistry, mcpManager shuttle.MCPManager) {
	if a.executor == nil {
		return
	}
	if toolRegistry != nil {
		a.executor.SetToolRegistry(toolRegistry)
	}
	if mcpManager != nil {
		a.executor.SetMCPManager(mcpManager)
	}
	// Always enable builtin tool provider for dynamic registration
	a.executor.SetBuiltinToolProvider(builtin.NewProvider())
}

// GetDescription returns the agent description from configuration.
func (a *Agent) GetDescription() string {
	return a.config.Description
}

// SetSkillMCPResolver installs a host resolver for skill-declared MCP tools.
// The host (e.g. the cloud runtime) owns MCP resolution — per-user auth,
// endpoint routing — which loom cannot perform itself. Safe to call after
// construction, once the host's accessible-server map is built. When unset,
// enforceRequiredSkillTools falls back to the executor's own resolver.
func (a *Agent) SetSkillMCPResolver(fn func(ctx context.Context, name string, servers []string) error) {
	a.skillMCPResolverMu.Lock()
	defer a.skillMCPResolverMu.Unlock()
	a.skillMCPResolver = fn
}

// skillMCPResolverFn reads the installed resolver under the lock. The host may
// install it after construction while turns are already running, so the field
// is never read bare.
func (a *Agent) skillMCPResolverFn() func(ctx context.Context, name string, servers []string) error {
	a.skillMCPResolverMu.RLock()
	defer a.skillMCPResolverMu.RUnlock()
	return a.skillMCPResolver
}

// resolveSkillTool mounts a non-builtin skill-required tool by name, bounded to
// the skill's declared mcp_servers. A host resolver, if installed, owns
// resolution; otherwise loom's executor resolves the tool from the dynamic tool
// registry. Uses a background context: resolution is an index lookup plus a
// cached MCP client, with no request-scoped cancellation to honor.
func (a *Agent) resolveSkillTool(name string, servers []string) error {
	if fn := a.skillMCPResolverFn(); fn != nil {
		return fn(context.Background(), name, servers)
	}
	if a.executor == nil {
		return fmt.Errorf("no skill tool resolver available")
	}
	_, err := a.executor.ResolveAndRegister(context.Background(), name, servers)
	return err
}

// GetConfig returns a copy of the agent configuration.
func (a *Agent) GetConfig() *Config {
	// Return a copy to prevent external modification
	configCopy := *a.config
	return &configCopy
}

// ContextState holds a snapshot of the agent's memory and context window state.
// Used to populate the proto ContextState message in WeaveResponse.
type ContextState struct {
	ActivePattern     string
	ContextTokensUsed int64
	ContextTokensMax  int64
	Rom               string
	ToolsLoaded       []string
}

// GetContextState returns a snapshot of the agent's memory and context window state
// for the given session. Returns nil if the session has no SegmentedMemory.
func (a *Agent) GetContextState(sessionID string) *ContextState {
	sess, ok := a.memory.GetSession(sessionID)
	if !ok || sess == nil {
		return nil
	}

	state := &ContextState{
		Rom:         a.config.Rom,
		ToolsLoaded: a.ListTools(),
	}

	if segMem, ok := sess.SegmentedMem.(*SegmentedMemory); ok && segMem != nil {
		state.ActivePattern = segMem.GetActivePattern()
		state.ContextTokensUsed = int64(segMem.GetTokenCount())
		state.ContextTokensMax = int64(segMem.GetTokenBudgetMax())
	}

	return state
}

// ContextUsage is how full a session's context is, for a meter: the context as
// it would be sent now, and G, the size at which it is folded (see
// SegmentedMemory.ContextUsage). ok is false for a session this agent does not
// hold in memory, which has no context to measure.
func (a *Agent) ContextUsage(sessionID string) (used, foldAt int, ok bool) {
	sess, found := a.memory.GetSession(sessionID)
	if !found {
		return 0, 0, false
	}
	segMem, held := sess.SegmentedMem.(*SegmentedMemory)
	if !held {
		return 0, 0, false
	}
	used, foldAt = segMem.ContextUsage()
	return used, foldAt, true
}

// ResetSessionContext clears the context window for a session, preserving ROM and
// registered tools. Returns true if the session was found and reset, false otherwise.
func (a *Agent) ResetSessionContext(sessionID string) bool {
	sess, ok := a.memory.GetSession(sessionID)
	if !ok || sess == nil {
		return false
	}

	if segMem, ok := sess.SegmentedMem.(*SegmentedMemory); ok && segMem != nil {
		segMem.ResetContext()
		return true
	}

	return false
}

// getSystemPrompt loads the system prompt from config or PromptRegistry.
// Priority: ROM + Config.SystemPrompt (if explicitly set) > ROM + PromptRegistry > Default
// ROM (Read-Only Memory) provides domain-specific knowledge loaded based on config.Rom
func (a *Agent) getSystemPrompt(ctx context.Context) string {
	// Load ROM content first (if configured)
	var romContent string
	if a.config != nil {
		// Get backend_path from metadata for auto-detection
		backendPath := ""
		if a.config.Metadata != nil {
			backendPath = a.config.Metadata["backend_path"]
		}

		// Load ROM based on config.Rom and backend_path
		romContent = LoadROMContent(a.config.Rom, backendPath)
	}

	// Resolve the base prompt from config, prompt registry, or fallback
	var basePrompt string

	// If agent has a custom system prompt in config, use it (takes priority)
	if a.config != nil && a.config.SystemPrompt != "" {
		if romContent != "" {
			basePrompt = romContent + "\n\n---\n\n" + a.config.SystemPrompt
		} else {
			basePrompt = a.config.SystemPrompt
		}
	}

	// Try loading from PromptRegistry as fallback
	if basePrompt == "" && a.prompts != nil {
		patternCount := 0
		if a.orchestrator != nil && a.orchestrator.GetLibrary() != nil {
			patternCount = len(a.orchestrator.GetLibrary().ListAll())
		}

		backendType := "meta-agent"
		if a.backend != nil {
			backendType = a.backend.Name()
		}
		vars := map[string]interface{}{
			"backend_type":       backendType,
			"tool_count":         a.tools.Count(),
			"pattern_count":      patternCount,
			"pattern_categories": "none",
		}

		// Check if streaming is supported by the LLM provider
		a.mu.RLock()
		currentLLM := a.llm
		a.mu.RUnlock()
		streamingSupported := types.SupportsStreaming(currentLLM)

		// Try streaming-specific prompt if supported
		if streamingSupported {
			prompt, err := a.prompts.Get(ctx, "agent.system_with_streaming", vars)
			if err == nil && prompt != "" {
				basePrompt = prompt
			}
		}

		if basePrompt == "" {
			// Try loading system prompt with patterns if pattern library is available
			prompt, err := a.prompts.Get(ctx, "agent.system", vars)
			if err == nil && prompt != "" {
				basePrompt = prompt
			}
		}

		if basePrompt == "" {
			// Fall back to basic system prompt
			prompt, err := a.prompts.Get(ctx, "agent.system_basic", vars)
			if err == nil && prompt != "" {
				basePrompt = prompt
			}
		}
	}

	// Fall back to config (second check for non-nil config without SystemPrompt already set)
	if basePrompt == "" && a.config.SystemPrompt != "" {
		if romContent != "" {
			basePrompt = romContent + "\n\n---\n\n" + a.config.SystemPrompt
		} else {
			basePrompt = a.config.SystemPrompt
		}
	}

	// If we have ROM but no system prompt, just use ROM
	if basePrompt == "" && romContent != "" {
		basePrompt = romContent
	}

	// Final fallback - minimal instruction
	if basePrompt == "" {
		basePrompt = `Use available tools to help the user accomplish their goals. Never fabricate data - only report what tools actually return.`
	}

	// Temporal grounding does NOT live here. A wall-clock anchor baked into the
	// ROM slot would freeze the model's "now" at session creation (warm sessions
	// span days; a DB-restored session would re-anchor to a different instant),
	// and — because ROM has its own cross-session cache breakpoint — a
	// per-session timestamp would defeat prompt-cache reuse across an agent's
	// sessions. Instead, each user turn carries its arrival time, rendered into
	// the compiled view only (see renderLocked): the newest user turn always
	// supplies current time, and inter-turn gaps stay visible.

	// Inject task context (current tasks, ready front, board stats).
	// Rendered once into ROM at session creation — the ROM slot is
	// byte-stable for the session, so this is a snapshot, not a live view.
	basePrompt += a.buildTaskContext(ctx)

	// Append task board tool instructions after the context block,
	// so the agent sees "here's your state" before "here's how to manage it".
	basePrompt += a.taskBoardPromptSupplement()

	// Append the static menu of bound skills. Rendered once here into ROM at
	// session creation, so it stays byte-stable for the whole session.
	basePrompt += a.skillMenuPromptSupplement()

	// Append the team block for a woven workflow participant. Empty for every
	// other agent — nothing outside weave attaches a workflow context.
	basePrompt += a.workflowCommPromptSupplement()

	// Append usage guidance from MCP servers whose tools this agent
	// registered (InitializeResult.instructions). The server owns its usage
	// contract; rendering it here means the guidance ships with the server,
	// not with per-agent prompt engineering. Session-stable: servers are
	// registered at agent construction, and instructions are fixed for the
	// life of a connection.
	basePrompt += a.mcpInstructionsPromptSupplement()

	return basePrompt
}

// workflowCommPromptSupplement renders the team block for an agent that weave
// attached a workflow communication context to: the peers it can reach and the
// mechanics of reaching them. Empty for every other agent — a standalone agent,
// a cloud workflow step and a plain spawned sub-agent all render nothing,
// because none of their paths attaches a context. Session-stable: the peer list
// is fixed for the life of the workflow, so this does not disturb the ROM slot's
// byte-stability.
func (a *Agent) workflowCommPromptSupplement() string {
	return formatWorkflowCommunicationInstructions(a.workflowCommContext)
}

// skillMenuPromptSupplement renders the agent's bound skills as a
// `name — description` menu. It names every bound skill without loading any
// skill body: a skill's instructions enter the conversation only when the agent
// calls manage_skills with the load action for that skill. Returns an empty
// string when no skill library is wired or when skills are disabled.
func (a *Agent) skillMenuPromptSupplement() string {
	if a.skillOrchestrator == nil {
		return ""
	}
	lib := a.skillOrchestrator.GetLibrary()
	if lib == nil {
		return ""
	}

	skillsConfig := a.config.SkillsConfig
	if skillsConfig == nil {
		skillsConfig = skills.DefaultSkillsConfig()
	}
	if !skillsConfig.Enabled {
		return ""
	}

	resolved, err := skillbinding.NewResolver(lib).Resolve(skillsConfig)
	if err != nil || len(resolved) == 0 {
		return ""
	}

	var b strings.Builder
	b.WriteString("\n\n---\n\n# Available skills\n\n")
	b.WriteString("Bound to this agent. Load with manage_skills to bring instructions into the conversation; until then, only the name + description below are in context.\n\n")
	listed := 0
	for _, rb := range resolved {
		if rb.Skill == nil {
			continue
		}
		// MANUAL skills are the user's to invoke, so they are not on the menu:
		// manage_skills(load) refuses them, and naming one here would only
		// invite the call that gets refused. The user's slash command activates
		// them directly (Agent.loadSkillFromSlashCommand).
		if isManualSkill(rb.Skill) {
			continue
		}
		listed++
		if rb.Skill.Description != "" {
			b.WriteString(fmt.Sprintf("- %s — %s\n", rb.Skill.Name, rb.Skill.Description))
		} else {
			b.WriteString(fmt.Sprintf("- %s\n", rb.Skill.Name))
		}
	}
	// An all-MANUAL binding set leaves a heading over an empty list, which reads
	// as a menu with nothing on it. Render nothing instead.
	if listed == 0 {
		return ""
	}
	return b.String()
}

// taskBoardPromptSupplement returns instructions for agents with task board enabled.
// Returns empty string when task board is not available.
func (a *Agent) taskBoardPromptSupplement() string {
	if a.taskManager == nil || a.taskBoardConfig == nil || !a.taskBoardConfig.Enabled {
		return ""
	}
	return `

---

TASK BOARD

You have a task_board tool for decomposing goals into dependency-tracked tasks and managing work via a kanban board.

Workflow:
1. decompose — Break a complex goal into a DAG of subtasks (specify strategy: backward, forward, or parallel)
2. ready — See what tasks have all dependencies satisfied and are available to work on
3. claim — Atomically claim a task to work on (prevents other agents from picking it up)
4. Work on the task using your other tools
5. update — Append progress notes, update approach as you learn more
6. close — Mark the task done with a completion reason
7. ready — Check what's unblocked next

Key actions: decompose, ready, claim, update, close, create, list, show, add_dep, board

Guidelines:
- For complex multi-step requests, use decompose before diving in
- Always claim a task before working on it
- Append structured notes at milestones: [STARTED], [PROGRESS], [KEY FINDING], [BLOCKED]
- Close tasks with a meaningful reason summarizing what was accomplished
- Use show to check dependencies and blocked/blocking relationships
- Tasks are domain-agnostic: research, analysis, writing, decisions — not just code`
}

// checkAndRegisterTaskBoardTool implements progressive disclosure for the task_board tool.
func (a *Agent) checkAndRegisterTaskBoardTool() {
	if a.isBuiltinToolSuppressed("task_board") {
		return
	}
	if a.tools.IsRegistered("task_board") {
		return
	}
	if a.taskManager == nil {
		return
	}
	if a.taskBoardConfig == nil || !a.taskBoardConfig.Enabled {
		return
	}

	tbTool := NewTaskBoardTool(a.taskManager, a.taskDecomposer, a.GetID(), a.currentLLM(), a.taskBoardConfig)
	a.tools.Register(tbTool)
}

// checkAndRegisterManageSkillsTool registers the manage_skills builtin whenever
// the skill orchestrator is wired. It is a base advertised tool (present from the
// first turn), so it is registered at construction. Idempotent: re-entry is a
// no-op once the tool is registered.
func (a *Agent) checkAndRegisterManageSkillsTool() {
	if a.isBuiltinToolSuppressed("manage_skills") {
		return
	}
	if a.tools.IsRegistered("manage_skills") {
		return
	}
	// Guard the library too, mirroring checkAndRegisterLoadPatternTool: load/list
	// nil-deref GetLibrary() otherwise (an orchestrator can be wired without one).
	if a.skillOrchestrator == nil || a.skillOrchestrator.GetLibrary() == nil {
		return
	}

	a.tools.Register(a.newManageSkillsTool())
}

// newManageSkillsTool builds the manage_skills tool with this agent's skill
// wiring. Two callers share it: the registration above, and the slash-command
// load (Agent.loadSkillFromSlashCommand), which drives the same load path the
// model uses so both routes activate, wire tools and emit tasks identically.
// Returns nil when the orchestrator or its library is missing.
func (a *Agent) newManageSkillsTool() *ManageSkillsTool {
	if a.skillOrchestrator == nil || a.skillOrchestrator.GetLibrary() == nil {
		return nil
	}
	tool := NewManageSkillsTool(
		a.skillOrchestrator,
		a.skillOrchestrator.GetLibrary(),
		a.permissionChecker,
		a.enforceRequiredSkillTools,
	)
	tool.ctxDebug = a.ctxDebug
	// Task emission on load. A method value, not the emitter itself, so the
	// wiring is independent of construction order: this runs before NewAgent
	// auto-wires a.skillTaskEmitter, and emitSkillTasksAsync reads that field
	// at call time. An agent with no emitter is a no-op at the same place.
	tool.emitSkillTasks = a.emitSkillTasksAsync
	return tool
}

// checkAndRegisterLoadPatternTool registers the load_pattern builtin whenever a
// pattern library is configured. It is a base advertised tool (present from the
// first turn), so it is registered at construction. Idempotent: re-entry is a
// no-op once the tool is registered.
func (a *Agent) checkAndRegisterLoadPatternTool() {
	if a.isBuiltinToolSuppressed("load_pattern") {
		return
	}
	if a.tools.IsRegistered("load_pattern") {
		return
	}
	if a.orchestrator == nil || a.orchestrator.GetLibrary() == nil {
		return
	}

	a.tools.Register(NewLoadPatternTool(a.orchestrator))
}

// buildTaskContext queries the task store and builds a compact context block
// for injection into the system prompt. Rebuilt from DB each turn, so it
// survives context compaction — the agent never forgets what it's working on.
// Returns empty string if task board is not enabled, budget is 0, or no tasks exist.
func (a *Agent) buildTaskContext(ctx context.Context) string {
	if a.taskManager == nil || a.taskBoardConfig == nil || !a.taskBoardConfig.Enabled {
		return ""
	}

	// context_budget_tokens = 0 means disable context injection (per proto doc).
	// Negative values also disable. Unset (proto default 0) disables; users must
	// explicitly set a positive value or rely on the default below.
	budgetTokens := int(a.taskBoardConfig.ContextBudgetTokens)
	if budgetTokens < 0 {
		return ""
	}
	if budgetTokens == 0 {
		budgetTokens = 500 // default when not explicitly set
	}

	boardID := a.taskBoardConfig.DefaultBoardId

	// Hide runtime-minted tasks from the agent's own view of its work.
	//
	// This is the guard on context growth. Implicit tasks are created once per
	// working turn, and this block is rebuilt into the system prompt EVERY
	// turn. Without the exclusion, a long conversation would inject a growing
	// list of its own past turns — most visibly through the "recent
	// completions" query below, whose three slots would be permanently occupied
	// by the last three turns' bookkeeping.
	//
	// Empty unless an operator sets implicit_tasks.agent_visible.
	excludeVia := task.ResolveImplicitPolicy(a.taskBoardConfig.GetImplicitTasks()).ExcludedCreatedVia()

	// Query current claimed tasks for this agent.
	claimed, _, err := a.taskManager.ListTasks(ctx, task.ListTasksOpts{
		AssigneeAgentID:   a.GetID(),
		Status:            loomv1.TaskStatus_TASK_STATUS_IN_PROGRESS,
		BoardID:           boardID,
		Limit:             5,
		ExcludeCreatedVia: excludeVia,
	})
	if err != nil {
		zap.L().Warn("task context: failed to list claimed tasks", zap.Error(err))
	}

	// Query ready front.
	ready, err := a.taskManager.GetReadyFront(ctx, boardID, task.ReadyFrontOpts{
		MaxResults:        5,
		ExcludeCreatedVia: excludeVia,
	})
	if err != nil {
		zap.L().Warn("task context: failed to get ready front", zap.Error(err))
	}

	// Query board stats with a single aggregate.
	//
	// This used to fetch up to 1000 full task rows — every column, several JSON
	// payloads each — only to increment per-status counters, on a path that runs
	// before every LLM call. It also truncated silently: a board with more than
	// 1000 tasks reported wrong numbers to the agent.
	counts, err := a.taskManager.CountByStatus(ctx, task.CountByStatusOpts{
		BoardID:           boardID,
		ExcludeCreatedVia: excludeVia,
	})
	if err != nil {
		zap.L().Warn("task context: failed to count board tasks", zap.Error(err))
	}
	total := counts.Total

	// Query recent completions (last 3 closed tasks for momentum/context).
	recentDone, _, _ := a.taskManager.ListTasks(ctx, task.ListTasksOpts{
		BoardID:           boardID,
		Status:            loomv1.TaskStatus_TASK_STATUS_DONE,
		Limit:             3,
		ExcludeCreatedVia: excludeVia,
	})

	// If no tasks exist anywhere, skip the context block entirely.
	if total == 0 && len(claimed) == 0 && len(ready) == 0 {
		return ""
	}

	// Stats come straight from the aggregate; no per-row loop.
	stats := map[string]int{
		"total": counts.Total,
		task.StatusName(loomv1.TaskStatus_TASK_STATUS_OPEN):        counts.Open,
		task.StatusName(loomv1.TaskStatus_TASK_STATUS_IN_PROGRESS): counts.InProgress,
		task.StatusName(loomv1.TaskStatus_TASK_STATUS_BLOCKED):     counts.Blocked,
		task.StatusName(loomv1.TaskStatus_TASK_STATUS_DONE):        counts.Done,
		task.StatusName(loomv1.TaskStatus_TASK_STATUS_DEFERRED):    counts.Deferred,
		task.StatusName(loomv1.TaskStatus_TASK_STATUS_CANCELLED):   counts.Cancelled,
	}

	var b strings.Builder
	b.WriteString("\n\n--- TASK CONTEXT ---\n")

	// Current tasks with dependency info.
	if len(claimed) > 0 {
		for _, t := range claimed {
			fmt.Fprintf(&b, "CURRENT TASK: [%s] %q (%s, %s)\n",
				truncateID(t.ID), t.Title, task.StatusName(t.Status), task.PriorityName(t.Priority))
			if t.Objective != "" {
				fmt.Fprintf(&b, "  Objective: %s\n", t.Objective)
			}
			if t.Approach != "" {
				fmt.Fprintf(&b, "  Approach: %s\n", t.Approach)
			}
			if t.Notes != "" {
				notes := t.Notes
				if len(notes) > 200 {
					notes = "..." + notes[len(notes)-200:]
				}
				fmt.Fprintf(&b, "  Notes: %s\n", notes)
			}
			// Show dependency info for current task.
			a.writeTaskDeps(&b, ctx, t.ID)
		}
	} else {
		b.WriteString("NO CURRENT TASK — use task_board ready to find work\n")
	}

	// Ready front
	if len(ready) > 0 {
		fmt.Fprintf(&b, "\nREADY FRONT (%d tasks):\n", len(ready))
		for _, t := range ready {
			effort := ""
			if t.EstimatedEffort != "" {
				effort = ", ~" + t.EstimatedEffort
			}
			fmt.Fprintf(&b, "  [%s] %q (%s%s)\n",
				truncateID(t.ID), t.Title, task.PriorityName(t.Priority), effort)
		}
	}

	// Recent completions
	if len(recentDone) > 0 {
		fmt.Fprintf(&b, "\nRECENT COMPLETIONS (%d):\n", len(recentDone))
		for _, t := range recentDone {
			fmt.Fprintf(&b, "  [%s] %q — %s\n", truncateID(t.ID), t.Title, t.CloseReason)
		}
	}

	// Board stats
	fmt.Fprintf(&b, "\nBOARD: %d total", stats["total"])
	if v := stats["IN_PROGRESS"]; v > 0 {
		fmt.Fprintf(&b, " | %d in_progress", v)
	}
	if v := stats["BLOCKED"]; v > 0 {
		fmt.Fprintf(&b, " | %d blocked", v)
	}
	if v := stats["DONE"]; v > 0 {
		fmt.Fprintf(&b, " | %d done", v)
	}
	if v := stats["OPEN"]; v > 0 {
		fmt.Fprintf(&b, " | %d open", v)
	}
	b.WriteString("\n")

	result := b.String()

	// Rough token budget enforcement (~4 chars per token).
	maxChars := budgetTokens * 4
	if len(result) > maxChars {
		result = result[:maxChars] + "\n[task context truncated]\n"
	}

	return result
}

// writeTaskDeps appends blocked-by and blocking info for a task to the builder.
func (a *Agent) writeTaskDeps(b *strings.Builder, ctx context.Context, taskID string) {
	deps, _ := a.taskManager.Store().GetDependencies(ctx, taskID)
	dependents, _ := a.taskManager.Store().GetDependents(ctx, taskID)

	blockedBy := []string{}
	for _, d := range deps {
		if d.Type == loomv1.TaskDependencyType_TASK_DEPENDENCY_TYPE_BLOCKS {
			blocker, err := a.taskManager.Store().GetTask(ctx, d.ToTaskID)
			if err == nil && !task.IsTerminal(blocker.Status) {
				blockedBy = append(blockedBy, fmt.Sprintf("[%s] %q", truncateID(blocker.ID), blocker.Title))
			}
		}
	}
	blocking := []string{}
	for _, d := range dependents {
		if d.Type == loomv1.TaskDependencyType_TASK_DEPENDENCY_TYPE_BLOCKS {
			blocked, err := a.taskManager.Store().GetTask(ctx, d.FromTaskID)
			if err == nil {
				blocking = append(blocking, fmt.Sprintf("[%s] %q", truncateID(blocked.ID), blocked.Title))
			}
		}
	}

	if len(blockedBy) > 0 {
		fmt.Fprintf(b, "  Blocked by: %s\n", strings.Join(blockedBy, ", "))
	} else {
		b.WriteString("  Blocked by: (none)\n")
	}
	if len(blocking) > 0 {
		fmt.Fprintf(b, "  Blocking: %s\n", strings.Join(blocking, ", "))
	}
}

// truncateID returns the first 8 chars of an ID for compact display.
func truncateID(id string) string {
	if len(id) <= 8 {
		return id
	}
	return id[:8]
}

// SetWorkflowCommunicationContext sets the workflow communication context for this agent.
// This context is used to inject dynamic communication instructions into the system prompt.
func (a *Agent) SetWorkflowCommunicationContext(ctx *WorkflowCommunicationContext) {
	a.workflowCommContext = ctx
}

// formatWorkflowCommunicationInstructions renders an agent's team block: the
// peers it can reach and the mechanics of reaching them. It is appended to the
// end of ROM at session creation (see workflowCommPromptSupplement) — weave
// attaches the context before the session exists, and the peer list is fixed
// for the life of the workflow, so the rendered block is byte-stable for the
// session.
//
// The reply rule is load-bearing: an agent's turn text is not delivered
// anywhere, so a received message travels back only when the agent calls
// send_message. Without that line a worker answers into nothing and the
// workflow stalls after its first delegation.
func formatWorkflowCommunicationInstructions(ctx *WorkflowCommunicationContext) string {
	if ctx == nil {
		return ""
	}

	var instructions strings.Builder

	// Pub-sub instructions (if subscribed to topics)
	if len(ctx.SubscribedTopics) > 0 {
		instructions.WriteString("🔔 WORKFLOW COMMUNICATION (PUB-SUB)\n")
		instructions.WriteString(fmt.Sprintf("Subscribed topics: %s\n", strings.Join(ctx.SubscribedTopics, ", ")))
		instructions.WriteString("→ To post: publish(topic=\"topic-name\", message=\"your message\")\n")
		instructions.WriteString("→ Incoming posts are marked \"[BROADCAST FROM agent]:\"\n")
		instructions.WriteString("→ Do NOT poll - you will be notified automatically\n\n")
	}

	// Point-to-point instructions (if available agents)
	if len(ctx.AvailableAgents) > 0 {
		instructions.WriteString("🔔 WORKFLOW COMMUNICATION (DIRECT MESSAGING)\n")
		instructions.WriteString(fmt.Sprintf("Available agents: %s\n", strings.Join(ctx.AvailableAgents, ", ")))
		instructions.WriteString("→ To send: send_message(to_agent=\"agent-id\", message=\"task description\")\n")
		instructions.WriteString("→ Incoming messages are marked \"[MESSAGE FROM agent]:\"\n")
		instructions.WriteString("→ When a message arrives, send your answer back to its sender with send_message — your reply text alone is not delivered\n")
		instructions.WriteString("→ Do NOT poll - you will be notified automatically\n")
	}

	if instructions.Len() == 0 {
		return ""
	}

	return "\n\n---\n\n" + strings.TrimRight(instructions.String(), "\n")
}

// getGuidanceMessage loads a guidance message from PromptRegistry or returns default.
// Used for user-facing messages like error recovery, max turns, etc.
func (a *Agent) getGuidanceMessage(ctx context.Context, key string, vars map[string]interface{}) string {
	// Try loading from PromptRegistry. The guidance files register their entries
	// under guidance.self_correction.<id> (prompts/guidance/self_correction.yaml),
	// so try that namespace too; the plain key stays first for callers that
	// register one directly. A rendered message that still holds a placeholder
	// (a variable the caller did not pass) is never shown: the fallback runs.
	if a.prompts != nil {
		for _, fullKey := range []string{"guidance." + key, "guidance.self_correction." + key} {
			msg, err := a.prompts.Get(ctx, fullKey, vars)
			if err == nil && msg != "" && !strings.Contains(msg, "{{") {
				return msg
			}
		}
	}

	// Fallbacks for common messages
	switch key {
	case "max_turns_reached":
		return "I apologize, but I've reached my processing limit. Please try rephrasing your request or breaking it into smaller steps."
	case "llm_call_failed":
		return "I encountered an error while processing your request. Please try again or rephrase your question."
	case "tool_execution_failed":
		if vars != nil {
			if errMsg, ok := vars["error"].(string); ok {
				return fmt.Sprintf("The tool execution failed: %s. Let me try a different approach.", errMsg)
			}
		}
		return "The tool execution failed. Let me try a different approach."
	case "repeated_tool_call":
		count, name := "several", "this tool"
		if c, ok := vars["count"].(string); ok && c != "" {
			count = c
		}
		if n, ok := vars["tool_name"].(string); ok && n != "" {
			name = n
		}
		return fmt.Sprintf("(note: this is call %s in a row to %s with identical arguments. Read this result before calling again: change the arguments, try a different approach, or finish. Calling again is fine when the data can change between calls, for example when polling a job that is still running.)", count, name)
	case "step_results_too_large":
		count := "these"
		if c, ok := vars["count"].(string); ok && c != "" {
			count = c
		}
		return fmt.Sprintf("These %s tool results, from one step, were together too large for the context, so they were removed. Each call ran: do not repeat an action that changed something. Call fewer tools at once, or narrow each call (a range, a filter, LIMIT), and continue.", count)
	case "step_results_too_large_at_synthesis":
		count := "these"
		if c, ok := vars["count"].(string); ok && c != "" {
			count = c
		}
		return fmt.Sprintf("These %s tool results, from the last step, were together too large for the context, so they were removed. Each call ran. Answer from what you had before them, and say which of these results you could not read.", count)
	default:
		return "An unexpected situation occurred. Please try again."
	}
}

// getErrorMessage loads an error message from PromptRegistry or returns default.
// Used for structured error messages with context variables.
// Format: errors.{category}.{type} (e.g., "errors.llm.timeout", "errors.tool_execution.invalid_input")
//
//nolint:unused // Infrastructure for future error message integration
func (a *Agent) getErrorMessage(ctx context.Context, category string, errorType string, vars map[string]interface{}) string {
	// Try loading from PromptRegistry
	if a.prompts != nil {
		fullKey := fmt.Sprintf("errors.%s.%s", category, errorType)
		msg, err := a.prompts.Get(ctx, fullKey, vars)
		if err == nil && msg != "" {
			return msg
		}
	}

	// Fallback to generic error message if PromptRegistry not available
	// These are minimal fallbacks - prefer PromptRegistry for detailed messages
	if vars != nil {
		if errMsg, ok := vars["error_message"].(string); ok {
			return errMsg
		}
		if errDetails, ok := vars["error_details"].(string); ok {
			return errDetails
		}
	}
	return fmt.Sprintf("Error in %s: %s", category, errorType)
}

// Chat processes a user message and returns a response.
// This is the main entry point for conversational interaction.
func (a *Agent) Chat(ctx context.Context, sessionID string, userMessage string) (*Response, error) {
	return a.chat(ctx, sessionID, userMessage, chatParams{
		spanName: "agent.chat",
	})
}

// ChatWithProgress is like Chat but supports streaming progress updates.
// The progressCallback will be called at key execution stages to report progress.
// This is used by StreamWeave to provide real-time feedback to clients.
func (a *Agent) ChatWithProgress(ctx context.Context, sessionID string, userMessage string, progressCallback ProgressCallback) (*Response, error) {
	return a.chat(ctx, sessionID, userMessage, chatParams{
		spanName:         "agent.chat_with_progress",
		progressCallback: progressCallback,
		reportProgress:   true,
	})
}

// ChatWithProgressAs is ChatWithProgress with the input message's own context
// stated rather than assumed.
//
// A turn's input is usually a person addressing this agent, which is `direct`.
// It is sometimes machinery: a report handed back by another agent is the next
// input, and recording that as `direct` would show it as something somebody
// said. The agent reads it either way; only what is shown changes.
func (a *Agent) ChatWithProgressAs(ctx context.Context, sessionID string, userMessage string, sessionContext types.SessionContext, progressCallback ProgressCallback) (*Response, error) {
	return a.chat(ctx, sessionID, userMessage, chatParams{
		spanName:         "agent.chat_with_progress",
		progressCallback: progressCallback,
		reportProgress:   true,
		sessionContext:   sessionContext,
	})
}

// ChatWithContentBlocks is like ChatWithProgress but the user turn carries
// multimodal content blocks (text and/or images) alongside the plain-text
// content. userMessage remains the canonical text (used for persistence,
// graph-memory extraction, and providers without multimodal support).
//
// When contentBlocks is non-empty, providers build the request from the blocks
// only — Content is not sent. To keep userMessage canonical, if contentBlocks
// contains no text block, userMessage is automatically prepended as one, so an
// image-only call still delivers the question text to the model. Callers that
// include their own text block are unaffected.
//
// progressCallback may be nil, in which case no progress events are emitted
// (equivalent to Chat).
func (a *Agent) ChatWithContentBlocks(ctx context.Context, sessionID string, userMessage string, contentBlocks []ContentBlock, progressCallback ProgressCallback) (*Response, error) {
	return a.chat(ctx, sessionID, userMessage, chatParams{
		spanName:            "agent.chat_with_content_blocks",
		contentBlocks:       contentBlocks,
		progressCallback:    progressCallback,
		reportProgress:      true,
		reportContentBlocks: true,
	})
}

// chatParams configures the shared conversation lifecycle behind Chat,
// ChatWithProgress, and ChatWithContentBlocks. Each public entry point sets only
// the fields it needs so its span and telemetry stay identical to the
// pre-refactor, hand-written form.
type chatParams struct {
	// spanName is the trace span name for this entry point.
	spanName string

	// contentBlocks, when present, is attached to the user turn so multimodal
	// content reaches providers that support it. nil for text-only entry points.
	contentBlocks []ContentBlock

	// progressCallback, when non-nil, is threaded into context so nested
	// operations (tools, backends, sub-agents) can report progress, and it
	// receives a StageFailed event if the conversation loop errors.
	progressCallback ProgressCallback

	// reportProgress adds the "has_progress" field to the conversation.started
	// event. Chat omits it; ChatWithProgress and ChatWithContentBlocks set it.
	reportProgress bool

	// reportContentBlocks adds the "message.content_blocks" span attribute and
	// the "content_blocks" started-event field. ChatWithContentBlocks only.
	reportContentBlocks bool

	// sessionContext is what the turn's own input message is recorded as. Empty
	// means `direct`: someone addressed this agent, which is every ordinary
	// turn. Another value marks an input that machinery produced rather than a
	// person, so a renderer showing a conversation can leave it out while the
	// agent still reads it as its input. The rest of the turn's rows inherit it.
	sessionContext types.SessionContext
}

// hasTextBlock reports whether any of the blocks is a text block.
func hasTextBlock(blocks []ContentBlock) bool {
	for _, b := range blocks {
		if b.Type == "text" {
			return true
		}
	}
	return false
}

// maxPreviewLen is the maximum number of runes recorded in span preview attributes
// to avoid bloating OTLP traces with large message bodies.
const maxPreviewLen = observability.DefaultMaxContentLength

// truncatePreview redacts credentials and PII before bounding s to maxPreviewLen
// runes, so sensitive values crossing the truncation edge do not leak fragments.
//
// Call it only for a span that IsRecording. Redacting runs every credential
// and PII pattern over the preview window, and the agent builds its spans
// also when tracing is off (NoOpTracer), where the result is dropped.
func truncatePreview(s string) string {
	return observability.RedactPreview(s)
}

// chat runs the full conversation lifecycle — span setup, user-message
// persistence, graph-memory kick-off, the conversation loop, and success/error
// telemetry — shared by the three public chat entry points. See chatParams for
// how each entry point tailors span name, multimodal content, and progress
// reporting.
func (a *Agent) chat(ctx context.Context, sessionID string, userMessage string, p chatParams) (_ *Response, retErr error) {
	// Providers build the request exclusively from ContentBlocks when present,
	// dropping Content — so an image-only block set would silently send the
	// image without the question text. Keep userMessage truly canonical by
	// prepending it as a text block when the caller didn't include one. This is
	// a no-op for callers that already carry their prompt in a text block.
	if len(p.contentBlocks) > 0 && !hasTextBlock(p.contentBlocks) && userMessage != "" {
		p.contentBlocks = append([]ContentBlock{{Type: "text", Text: userMessage}}, p.contentBlocks...)
	}

	// Inject session ID into context for tool access
	ctx = session.WithSessionID(ctx, sessionID)

	// Session-handle lifecycle (issue #345): MCP tools that mint session
	// handles get them auto-released when this conversation ends. Agent
	// discretion doesn't work — in a 3×64-agent live study, zero agents
	// released a handle — so the runtime owns the cleanup. A PARKED exit is
	// the exception: the turn is unfinished, so its handles park with it for
	// a same-process resume to adopt (pooled embedders drain the slot via
	// ReleaseParkedHandles instead — see park.go).
	ctx, handleCollector := mcpadapter.WithHandleCollector(ctx)
	turnParkedExit := false
	defer func() {
		if turnParkedExit {
			return
		}
		// The auto-release happens outside any tool result, so the ledger
		// learns about it here instead of through applyLeaseEvents — without
		// this the next turn would seed RESOURCE_HOLDER for handles this
		// conversation already gave back.
		a.leases.apply(sessionID, handleCollector.ReleaseAll(zap.L()), nil)
	}()

	// Start trace span — always created; NoOpTracer handles disabled case
	startTime := time.Now()
	ctx, span := a.tracer.StartSpan(ctx, p.spanName)
	defer a.tracer.EndSpan(span)

	// Set initial attributes
	span.SetAttribute(observability.AttrSessionID, sessionID)
	span.SetAttribute("message.length", len(userMessage))
	if span.IsRecording() {
		span.SetAttribute("message.preview", truncatePreview(userMessage))
	}
	if p.reportContentBlocks {
		span.SetAttribute("message.content_blocks", len(p.contentBlocks))
	}
	a.mu.RLock()
	currentLLM := a.llm
	a.mu.RUnlock()
	span.SetAttribute("llm.provider", currentLLM.Name())
	span.SetAttribute("llm.model", currentLLM.Model())
	span.SetAttribute("config.max_turns", a.config.MaxTurns)
	span.SetAttribute("config.max_tool_executions", a.config.MaxToolExecutions)

	// Record conversation started event
	startedEvent := map[string]interface{}{
		"session_id":     sessionID,
		"message_length": len(userMessage),
	}
	if p.reportContentBlocks {
		startedEvent["content_blocks"] = len(p.contentBlocks)
	}
	if p.reportProgress {
		startedEvent["has_progress"] = p.progressCallback != nil
	}
	span.AddEvent("conversation.started", startedEvent)

	// Get or create session with agent metadata for proper ReferenceStore namespacing
	session := a.memory.GetOrCreateSessionWithAgent(ctx, sessionID, a.config.Name, "")

	// With a session lease store, one holder at a time drives a session's
	// loop (session_lease.go): a concurrent turn, rewind or crash resume
	// would otherwise write the same history, and record events and dispatch
	// calls at the same steps. Taken after the session exists, because the
	// lease row references it.
	ctx, releaseLease, err := a.holdSessionLease(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	defer releaseLease()
	defer func() { retErr = leaseLostError(ctx, retErr) }()
	// Taking the lease drops this object's copy of the session when another
	// turn has made it stale (session_turns.go), so the copy is read again
	// here, under the lease; a copy that was current is the same object.
	session = a.memory.GetOrCreateSessionWithAgent(ctx, sessionID, a.config.Name, "")

	// The turn holder retries a session whose earlier load failed; any other
	// caller is served the cached stand-in, so it is never swapped mid-turn.
	session = a.memory.ReloadPendingSession(ctx, sessionID, a.config.Name)
	if a.memory.isLoadPlaceholder(session) {
		// The conversation is in the store, which cannot be read yet: a turn
		// run now would answer with no history and write into the stored
		// session. Nothing has been appended; the caller retries.
		err := fmt.Errorf("session %s: %w", sessionID, ErrSessionNotLoaded)
		span.RecordError(err)
		span.AddEvent("conversation.refused", map[string]interface{}{"reason": "session_not_loaded"})
		return nil, err
	}

	// A session holding backend leases from a previous turn starts this turn
	// in the RESOURCE_HOLDER class — the previous turn's SlotInfo died with
	// it, so the ledger re-marks the fresh one the server installed.
	a.seedLeaseHolding(ctx, sessionID)

	// Append-point park guard: a pending parked decision owns the session
	// tail, so a new user turn is refused BEFORE any turn-end side effect
	// (payload drop, user append) can bury the parked batch. Sits behind the
	// embedder's admission probe, which races a park landing mid-turn.
	if err := a.guardParkedTail(ctx, sessionID, session); err != nil {
		span.AddEvent("conversation.refused_parked", map[string]interface{}{
			"session_id": sessionID,
		})
		return nil, err
	}

	// Nothing is rewritten at the previous turn's end: every row renders the
	// same bytes on every call, and the fold is the only thing that changes
	// the context.

	// Add user message to history. ContentBlocks (when present) take precedence
	// over Content as providers build the request, so multimodal content reaches
	// the model; Content remains the canonical text for persistence and providers
	// without multimodal support.
	//
	// This is the Chat()-entry persist site — the only turn-incrementing event
	// (HLD §4.5) — hence turnStart=true.
	//
	// Content is the canonical, user-visible message body: it is persisted and
	// returned verbatim to clients.
	// Do NOT prepend a timestamp here — that leaks a "[Mon 2006-01-02 15:04 MST]"
	// prefix into every displayed user message. Arrival time is captured durably
	// in the Timestamp field; per-turn temporal grounding ("today", "this month")
	// is restored by rendering that Timestamp into the compiled view only
	// (renderLocked), never into the stored body.
	userMsg, _ := a.appendMessage(ctx, session, Message{
		Role:           "user",
		Content:        userMessage,
		ContentBlocks:  p.contentBlocks,
		AgentID:        a.GetID(), // Track which agent received this message
		SessionContext: p.sessionContext,
		Timestamp:      time.Now(),
	}, true)

	// A leading slash command is the user activating a skill. It runs here,
	// after their message is on the record and before the model reads the
	// conversation, so the skill's instructions are already in context for the
	// turn that asked for them — and, for a MANUAL skill, this is the only
	// route in. A message that names no known command is left alone.
	a.loadSkillFromSlashCommand(ctx, session, userMessage)

	// Graph memory extraction of this message starts in runConversationLoop,
	// after recall, so the turn's own facts are never recalled as past memory.

	// Store progressCallback in context so nested operations (tools, backends) can access it.
	// This enables sub-agent progress reporting (e.g., weaver's sub-agents).
	if p.progressCallback != nil {
		ctx = ContextWithProgressCallback(ctx, p.progressCallback)
	}

	// Install this turn's task binding.
	//
	// The runtime — not the model — decides whether a turn gets a task. The
	// binding is an empty slot now; it is filled deterministically on the first
	// qualifying event (see maybeRecordImplicitTask), so a turn that only talks
	// leaves no board row while a turn that does work always gets one. Nothing
	// here asks the agent's permission and nothing depends on the agent electing
	// to call task_board.
	//
	// It must be installed BEFORE agentCtx is built: writers that capture the
	// context before the task exists read through the binding, so they observe
	// the attribution as soon as it is set.
	ctx, taskBinding := taskctx.ContextWithBinding(ctx)
	turnIndex := userMsg.Turn

	// Create agent context (a nil progressCallback is fine — no events emitted)
	agentCtx := &agentContext{
		Context:          ctx,
		session:          session,
		tracer:           a.tracer,
		progressCallback: p.progressCallback,
		taskBinding:      taskBinding,
		turnIndex:        turnIndex,
		userMessage:      userMessage,
	}

	// Run conversation loop
	response, err := a.runConversationLoop(agentCtx)

	// Ledger-grounded lesson pass (PR #357): mine verified error→fix
	// transitions from the tool ledger. Runs at the end of every Chat()
	// call — i.e. per USER MESSAGE, not per conversation — because that is
	// where the ledger drains, so only within-turn transitions are
	// mineable. Runs regardless of outcome: a failed turn may still contain
	// verified intermediate fixes.
	if a.enableGraphMemoryExtraction {
		a.graphExtractionWG.Add(1)
		go func() {
			defer a.graphExtractionWG.Done()
			// Consumes the tool ledger AND the error-lane injection record
			// (outcome credit) — no synchronous clear here, or the async
			// pass would race with it and lose the credit evidence.
			a.extractLessonsAtEnd(context.WithoutCancel(ctx), sessionID)
		}()
	} else {
		// Error-triggered lesson tracking is per-conversation state.
		a.clearErrorLessonState(sessionID)
	}

	// Close the turn's recorded task, if the runtime recorded one. Deferred
	// until after the loop so the task spans the whole turn, and run even on
	// error — a turn that failed still finished, and leaving the row IN_PROGRESS
	// would misreport it as still running.
	//
	// A PARK is the exception, and the exception lives HERE, at the call site,
	// rather than inside completeImplicitTask. A parked turn has not finished:
	// it is waiting for a human, and the action they were asked to approve has
	// not run. Closing it here reported the opposite twice over — the row went
	// DONE, and implicitCloseReason reads TurnParkedError as a failure, so the
	// board said "Turn ended with an error." about work that had not started.
	// ResumeChat closes the turn when it actually terminates.
	//
	// Placing the exception at the call site is what preserves
	// completeImplicitTask's own rule that it releases the per-turn memo FIRST
	// and unconditionally. That rule is about its own early returns, which ask
	// whether there is a task to CLOSE and never whether the turn ended; a park
	// is the latter question, so the honest answer is not to call the function
	// at all. Withholding the memo is required in its own right: the memo is
	// what the resume rebinds through, so a turn that keeps running keeps its
	// entry until the turn that finishes releases it.
	var parkedHere *TurnParkedError
	if !errors.As(err, &parkedHere) {
		defer a.completeImplicitTask(ctx, taskBinding, session.ID, int(turnIndex), implicitCloseReason(response, err), err != nil)
	}

	a.checkAndRegisterGraphMemoryTool()
	a.checkAndRegisterTaskBoardTool()

	// Calculate total duration
	duration := time.Since(startTime)

	if err != nil {
		// A parked turn is a clean exit, not a failure: the batch's assistant
		// row and the grouped human request are durable, nothing executed,
		// and ResumeChat continues the turn when the decision arrives. Return
		// the typed terminal unwrapped so embedders detect it with errors.As.
		var parked *TurnParkedError
		if errors.As(err, &parked) {
			// The turn is unfinished — its handles park with it (see the
			// collector setup above) instead of being released out from
			// under the resume that will continue this same turn.
			turnParkedExit = true
			a.parkHandles(sessionID, handleCollector)
			span.AddEvent("conversation.parked", map[string]interface{}{
				"request_id":  parked.RequestID,
				"duration_ms": duration.Milliseconds(),
			})
			if perr := a.memory.PersistSession(ctx, session); perr != nil {
				zap.L().Warn("Failed to persist session at park",
					zap.String("session_id", sessionID),
					zap.Error(perr))
			}
			return nil, parked
		}

		span.Status = observability.Status{
			Code:    observability.StatusError,
			Message: err.Error(),
		}
		span.SetAttribute(observability.AttrErrorMessage, err.Error())
		span.AddEvent("conversation.failed", map[string]interface{}{
			"error":       err.Error(),
			"duration_ms": duration.Milliseconds(),
		})

		a.tracer.RecordMetric("agent.conversations.failed", 1, map[string]string{
			observability.AttrSessionID: sessionID,
		})

		// Emit failure event to the progress callback when one is registered.
		if p.progressCallback != nil {
			p.progressCallback(ProgressEvent{
				Stage:     StageFailed,
				Progress:  0,
				Message:   fmt.Sprintf("Execution failed: %v", err),
				Timestamp: time.Now(),
			})
		}

		a.persistAfterFailure(ctx, session, span)
		return nil, fmt.Errorf("conversation loop failed: %w", err)
	}

	// Add assistant response to history. The row stores rowUsage: the final
	// LLM call's Usage plus what earlier calls of the turn left unbilled;
	// intermediate tool-use turns already wrote their own rows, so
	// SUM(messages.cost) over the session equals the whole conversation's
	// cost. A turn a tool ended has no final call: its words and its cost were
	// stored with the call that ended it, and that step was pruned when its
	// rows proved durable. It writes no reply row, so no row was refused and
	// no cost is moved, and the finished-turn prune waits for a turn with a
	// reply row.
	replyPersisted := false
	if _, ended := response.Metadata["ended_by"]; !ended {
		row := response.rowUsage()
		stopReason, _ := response.Metadata["stop_reason"].(string)
		_, replyPersisted = a.appendMessage(ctx, session, Message{
			Role: "assistant",
			// Turn-ending message: thinking text rides for persistence; no blocks
			// are carried, as no later call of this turn replays them. (Settled
			// tool-loop messages keep theirs while the context before them is
			// unchanged: thinkingPrefix in context_compilation.go.)
			Content:           response.Content,
			Thinking:          response.Thinking,
			StopReason:        stopReason,
			AgentID:           a.GetID(), // Track which agent generated this response
			Timestamp:         time.Now(),
			TokenCount:        row.TotalTokens,
			CostUSD:           row.CostUSD,
			InputTokens:       row.InputTokens,
			OutputTokens:      row.OutputTokens,
			CacheReadTokens:   row.CacheReadInputTokens,
			CacheCreateTokens: row.CacheCreationInputTokens,

			CacheCreate1hTokens: row.CacheCreation1hInputTokens,
			CacheCreate5mTokens: row.CacheCreation5mInputTokens,
			ThinkingTokens:      row.ThinkingTokens,
			Effort:              row.Effort,
		}, false)
		if !replyPersisted {
			a.moveRefusedRowCost(ctx, session, row, span)
		}
	}
	a.pruneFinishedTurn(ctx, session.ID, replyPersisted)

	// Persist session
	if err := a.memory.PersistSession(ctx, session); err != nil {
		zap.L().Warn("Failed to persist session",
			zap.String("session_id", sessionID),
			zap.Error(err))
		span.RecordError(err)
	}

	// Record success metrics and span attributes
	span.Status = observability.Status{
		Code: observability.StatusOK,
	}

	// Capture conversation metrics
	turns := response.Metadata["turns"].(int)
	toolExecs := response.Metadata["tool_executions"].(int)

	span.SetAttribute("conversation.turns", turns)
	span.SetAttribute("conversation.tool_executions", toolExecs)
	span.SetAttribute("conversation.duration_ms", duration.Milliseconds())
	// Conversation-level figures are the TURN total (every LLM call), not
	// the final call's share — see Response.TurnUsage.
	span.SetAttribute("conversation.tokens.total", response.TurnUsage.TotalTokens)
	span.SetAttribute("conversation.tokens.input", response.TurnUsage.InputTokens)
	span.SetAttribute("conversation.tokens.output", response.TurnUsage.OutputTokens)
	span.SetAttribute("conversation.cost.usd", response.TurnUsage.CostUSD)
	span.SetAttribute("conversation.stop_reason", response.Metadata["stop_reason"])
	span.SetAttribute("response.length", len(response.Content))
	if span.IsRecording() {
		span.SetAttribute("response.preview", truncatePreview(response.Content))
	}

	// Check if we hit limits
	if maxTurnsHit, ok := response.Metadata["max_turns_hit"].(bool); ok && maxTurnsHit {
		span.SetAttribute("conversation.max_turns_hit", true)
	}
	if maxExecHit, ok := response.Metadata["max_exec_hit"].(bool); ok && maxExecHit {
		span.SetAttribute("conversation.max_executions_hit", true)
	}

	// Record completion event
	span.AddEvent("conversation.completed", map[string]interface{}{
		"duration_ms":     duration.Milliseconds(),
		"turns":           turns,
		"tool_executions": toolExecs,
		"cost_usd":        response.TurnUsage.CostUSD,
		"tokens":          response.TurnUsage.TotalTokens,
	})

	a.recordConversationMetrics(sessionID, response, duration)

	return response, nil
}

// recordConversationMetrics emits the six metrics that describe one completed
// conversation. Shared by chat() and ResumeChat so a turn that ended at a
// human decision and finished later is counted exactly like any other — those
// are the turns carrying human-approved actions, so they are the last ones
// that should be missing from the metrics backend.
func (a *Agent) recordConversationMetrics(sessionID string, response *Response, duration time.Duration) {
	turns, _ := response.Metadata["turns"].(int)
	toolExecs, _ := response.Metadata["tool_executions"].(int)

	a.tracer.RecordMetric(observability.MetricAgentConversations, 1, map[string]string{
		observability.AttrSessionID: sessionID,
		"status":                    "success",
	})

	a.tracer.RecordMetric(observability.MetricAgentConversationDuration, float64(duration.Milliseconds()), map[string]string{
		observability.AttrSessionID: sessionID,
	})

	a.tracer.RecordMetric("agent.turns.total", float64(turns), map[string]string{
		observability.AttrSessionID: sessionID,
	})

	a.tracer.RecordMetric("agent.tool_executions.total", float64(toolExecs), map[string]string{
		observability.AttrSessionID: sessionID,
	})

	// Agent-level cost/tokens describe the whole turn (every LLM call it
	// made), so they read TurnUsage; Usage is the final call's share only.
	a.tracer.RecordMetric("agent.cost.usd", response.TurnUsage.CostUSD, map[string]string{
		observability.AttrSessionID: sessionID,
	})

	a.tracer.RecordMetric("agent.tokens.total", float64(response.TurnUsage.TotalTokens), map[string]string{
		observability.AttrSessionID: sessionID,
	})
}

// unbilledWriteTimeout bounds the store write of billOnLastRow, which runs
// after the turn's own context may have ended.
const unbilledWriteTimeout = 5 * time.Second

// storeOnLastRow adds u to the turn's last stored row (RowUsageAdder) and
// reports whether the store took it, and why not when it did not: no store,
// no stored row in this turn, a store without RowUsageAdder, or a failed
// write. It returns that row. billOnLastRow and moveRefusedRowCost call it.
// The turn's user row is stored at its start, so a stored turn always has a
// last row. The write keeps the turn's values (the caller's identity for the
// store's row security) but not its cancellation, because the turn can end
// when its context does. A failed write logs at error level, a store without
// the operation logs once.
func (a *Agent) storeOnLastRow(ctx context.Context, session *Session, u Usage, span *observability.Span) (Message, bool, string) {
	turn := sessionCurrentTurn(session)
	last, found := session.FindMessage(func(m Message) bool {
		seq, err := strconv.ParseInt(m.ID, 10, 64)
		return m.Turn == turn && err == nil && seq > 0
	})
	switch {
	case a.memory == nil || !a.memory.HasStore():
		return last, false, "no store"
	case !found:
		zap.L().Warn("the cost of a call whose row is not stored is on no row: this turn has no stored row",
			zap.String("session_id", session.ID),
			zap.Int64("turn", turn),
			zap.Float64("cost_usd", u.CostUSD))
		return last, false, "no stored row in this turn"
	}
	seq, _ := strconv.ParseInt(last.ID, 10, 64)
	wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), unbilledWriteTimeout)
	defer cancel()
	err := a.memory.addRowUsage(wctx, session.ID, seq, u)
	switch {
	case errors.Is(err, errNoRowUsageAdder):
		warnOnce("RowUsageAdder", "the store has no RowUsageAdder; the cost of a call whose row is not stored is lost from the stored rows",
			zap.String("session_id", session.ID))
		return last, false, "the store cannot add usage to a row"
	case err != nil:
		zap.L().Error("the cost of a call whose row is not stored is on no row",
			zap.String("session_id", session.ID),
			zap.Int64("row", seq),
			zap.Float64("cost_usd", u.CostUSD),
			zap.Error(err))
		if span != nil {
			span.RecordError(err)
		}
		return last, false, "the store write failed"
	}
	return last, true, ""
}

// billOnLastRow puts u, what the turn's calls cost that no row holds, on the
// turn's last stored row (storeOnLastRow) and in the session's totals.
// runConversationLoop's deferred exit calls it when the turn ends on an error
// after such a call: a fold call, which writes no row, or a call whose row the
// loop never reached. No row is added, so a host's role check never sees a new
// role.
//
// The session's totals get u in every case: they say what the session cost.
// The in-memory copy of the row gets u only when the store took it. When it
// did not, that amount is on no stored row; the loop span's
// turn.unbilled_cost event says stored=false and why.
func (a *Agent) billOnLastRow(ctx context.Context, session *Session, u Usage, span *observability.Span) {
	if session == nil {
		return
	}
	last, stored, reason := a.storeOnLastRow(ctx, session, u, span)
	id := ""
	if stored {
		id = last.ID
	}
	session.AddRowUsage(id, u)
	if span != nil {
		span.SetAttribute("turn.unbilled_cost_stored", stored)
		span.AddEvent("turn.unbilled_cost", map[string]interface{}{
			"cost_usd": u.CostUSD, "total_tokens": u.TotalTokens, "stored": stored, "reason": reason})
	}
}

// moveRefusedRowCost is the answer to a billed row that the store refused:
// the row is in memory, and the session's total already counts its cost
// (Session.AddMessage), but no stored row holds it. The cost u goes on the
// turn's last stored row (storeOnLastRow) at once, so the stored rows and the
// session's total count each call once. The conversation loop calls it for a
// tool-calling row, and chat, ResumeChat and ResumeSession for the final row.
// The span (when given) gets a turn.refused_row_cost event that says whether
// the amount was stored.
func (a *Agent) moveRefusedRowCost(ctx context.Context, session *Session, u Usage, span *observability.Span) {
	if session == nil || u == (Usage{}) {
		return
	}
	_, stored, reason := a.storeOnLastRow(ctx, session, u, span)
	if span != nil {
		span.AddEvent("turn.refused_row_cost", map[string]interface{}{
			"cost_usd": u.CostUSD, "total_tokens": u.TotalTokens, "stored": stored, "reason": reason})
	}
}

// persistAfterFailure persists the session after a turn that ended on an
// error. chat, ResumeChat and ResumeSession call it on their failed exit. The
// turn's rows are already stored, and an error exit can add unbilled cost to
// them and to the session total (billOnLastRow), so the stored session total
// (sessions.total_cost_usd) must be written too, or it lags the rows until a
// later turn succeeds. It is best effort: it keeps the turn's values but not
// its cancellation (the turn may have ended because its context did), it has
// a short timeout, and a failure is logged; the caller returns the turn's
// own error either way.
//
// A turn that lost its session lease (sessionLeaseLost) does not write: the
// new holder owns the session now, and SaveSession is an absolute write of
// the session row (context, totals, name), so it would put this turn's stale
// copy over the new holder's. That turn logs at warn level and sets the span
// attribute session.persist_skipped=lease_lost. Dropping the cancellation
// stays right for an ordinary cancel: this process still holds the lease
// until the caller's deferred release.
func (a *Agent) persistAfterFailure(ctx context.Context, session *Session, span *observability.Span) {
	if a.memory == nil || session == nil {
		return
	}
	// The check and the write are not atomic: the renewal goroutine can
	// cancel ctx after this check, and the write below then still goes out,
	// because it drops ctx's cancellation. A time bound makes that gap safe.
	// holdSessionLease cancels ctx no later than margin = ttl - ttl/3 after
	// the start of the last renewal that held, and the store keeps the lease
	// until at least ttl after that start, so another process cannot acquire
	// it for ttl/3 after the cancel (40 s at eventlog.DefaultSessionLeaseTTL,
	// 2 min). A write that passes this check starts before the cancel and is
	// bounded by unbilledWriteTimeout (5 s), so it ends while this process
	// still holds the lease. A test pins unbilledWriteTimeout <
	// DefaultSessionLeaseTTL/3:
	// TestPersistAfterFailureWriteEndsBeforeTheLeaseCanExpire. The bound
	// assumes that the process is not suspended between the check and the
	// write; a stall longer than ttl/3 breaks every lease, not only this one.
	if leaseErr := sessionLeaseLost(ctx); leaseErr != nil {
		zap.L().Warn("the turn lost its session lease; the session is not persisted, so the new holder's row stays",
			zap.String("session_id", session.ID), zap.Error(leaseErr))
		if span != nil {
			span.SetAttribute("session.persist_skipped", "lease_lost")
		}
		return
	}
	pctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), unbilledWriteTimeout)
	defer cancel()
	if err := a.memory.PersistSession(pctx, session); err != nil {
		zap.L().Warn("the turn ended on an error, and the session could not be persisted",
			zap.String("session_id", session.ID), zap.Error(err))
		if span != nil {
			span.RecordError(err)
			span.SetAttribute("session.persist_failed", true)
		}
	}
}

// rowUsage is what the turn's final row stores: the final call's Usage with
// what the turn's earlier calls left unbilled carried on it. chat(),
// ResumeChat and ResumeSession write the final row with it.
func (r *Response) rowUsage() Usage {
	return carryFoldCost(r.Usage, r.unbilled)
}

// carryFoldCost is a call's usage with the cost of the calls before it that
// wrote no row (fold calls, a reply the loop asked again for) added: the money
// and the output, so a row's cost is what was spent to reach it. The input
// figures stay the call's own, which is the prompt it sent.
func carryFoldCost(u, fold Usage) Usage {
	u.CostUSD += fold.CostUSD
	u.OutputTokens += fold.OutputTokens
	u.TotalTokens += fold.TotalTokens
	u.ThinkingTokens += fold.ThinkingTokens
	return u
}

func addUsage(dst *Usage, u Usage) {
	// RateLimitTokens stays zero until some call sets it (so a turn of calls
	// that never set it still equals their plain sum); once any call does, it
	// carries every call's metered figure, falling back to TotalTokens for the
	// calls that did not. Computed before dst's TotalTokens is advanced.
	if dst.RateLimitTokens > 0 || u.RateLimitTokens > 0 {
		dst.RateLimitTokens = dst.ThroughputTokens() + u.ThroughputTokens()
	}
	dst.InputTokens += u.InputTokens
	dst.OutputTokens += u.OutputTokens
	dst.TotalTokens += u.TotalTokens
	dst.CacheReadInputTokens += u.CacheReadInputTokens
	dst.CacheCreationInputTokens += u.CacheCreationInputTokens
	dst.CacheCreation1hInputTokens += u.CacheCreation1hInputTokens
	dst.CacheCreation5mInputTokens += u.CacheCreation5mInputTokens
	dst.ThinkingTokens += u.ThinkingTokens
	dst.CostUSD += u.CostUSD
	dst.CostEstimated = dst.CostEstimated || u.CostEstimated
}

// observePromptUsage feeds a successful call's provider-reported prompt size
// into the session's relief calibration. The whole prompt is input + cache
// read + cache write (types.Usage). Call before appending the response, so the
// compiled context still matches what was sent.
func (a *Agent) observePromptUsage(session *Session, u Usage) {
	segMem, ok := session.SegmentedMem.(*SegmentedMemory)
	if !ok || segMem == nil {
		return
	}
	segMem.ObservePromptTokens(u.InputTokens + u.CacheReadInputTokens + u.CacheCreationInputTokens)
}

// appendMessage is the arrival seam (HLD §1): it stamps the message's turn,
// persists its durable row once (write rules §4; the store's RETURNING-derived
// seq and turn override the stamp), and appends the message to the session.
// turnStart is true only at the Chat() entry — the only turn-incrementing
// event (HLD §4.5). Persist failures are logged, never fatal.
//
// A tool result is bounded here, at the door, and nowhere else: above the
// threshold it enters as its first bytes plus the tail (§4.1). The whole of it
// is kept for this turn; when query_tool_result is registered the tail names
// the result's tool_use_id, and the agent pages the rest with it. What enters memory, what is stored and what the model is sent are
// then the same bytes, so nothing is ever cut, stubbed or re-rendered later —
// the context only grows, and the fold is the only thing that changes it.
func (a *Agent) appendMessage(ctx context.Context, session *Session, msg Message, turnStart bool) (Message, bool) {
	// A new turn frees the last turn's whole results: they are held for the
	// turn that produced them only.
	if turnStart && a.memory != nil {
		a.memory.dropWhole(session.ID)
	}
	// The whole of a bounded result is kept for this turn, out of the context,
	// for query_tool_result and for a host tool that stages it by id
	// (InTurnPayload, InTurnPayloadByToolUseID).
	var whole string
	if msg.Role == "tool" && a.memory != nil && !a.memory.exempt(toolNameOf(session, msg.ToolUseID)) {
		threshold := a.memory.thresholdOrDefault()
		// The tail names query_tool_result only when the agent can call it:
		// it is registered at construction unless suppressed.
		pageBy := ""
		if msg.ToolUseID != "" && a.tools != nil && a.tools.IsRegistered("query_tool_result") {
			pageBy = msg.ToolUseID
		}
		bounded := boundToolRow(msg.Content, threshold, pageBy)
		if bounded != msg.Content {
			whole = msg.Content
		}
		msg.Content = bounded
		// The raw result record is bounded with its content: the store drops a
		// record over the bound, and memory holds the same row the store does.
		if msg.ToolResult != nil {
			if raw, err := json.Marshal(msg.ToolResult); err != nil || len(raw) > threshold {
				msg.ToolResult = endsTurnRecord(msg.ToolResult)
			}
		}
	}
	// A replay/import override (WeaveRequest.occurred_at → WithOccurredAt)
	// anchors every row persisted during the call at the conversation's
	// historical time; without one, the caller-stamped wall clock stands.
	if at, ok := occurredAtFromContext(ctx); ok {
		msg.Timestamp = at
	}
	// A message an LLM call billed carries the model that answered. The
	// client is read under the lock (GetLLMModel): a runtime model switch
	// (SetLLMProvider) writes it while a turn writes rows.
	if msg.Model == "" && msg.OutputTokens > 0 {
		msg.Model = a.GetLLMModel()
	}

	// In-memory derivation, identical arithmetic to the store's subquery — the
	// only derivation for storeless sessions and unpersisted rows.
	t := sessionCurrentTurn(session)
	if turnStart {
		t++
	}
	msg.Turn = t
	// The turn's origin, derived as the store derives it: a row that names
	// none takes the origin of its turn's first row, and a turn's first row
	// that names none is direct. With a store, its read-back sets the same.
	if msg.SessionContext == "" {
		if turnStart {
			msg.SessionContext = types.SessionContextDirect
		} else {
			msg.SessionContext = turnOrigin(session, t)
		}
	}

	persisted := true
	if err := a.memory.PersistMessage(ctx, session.ID, &msg, turnStart); err != nil {
		persisted = false
		zap.L().Warn("Failed to persist message",
			zap.String("session_id", session.ID),
			zap.String("role", msg.Role),
			zap.Error(err))
	}

	if whole != "" {
		id, _ := strconv.ParseInt(msg.ID, 10, 64)
		a.memory.keepWhole(session.ID, msg.Turn, id, msg.ToolUseID, whole)
	}

	session.AddMessage(ctx, msg)
	return msg, persisted
}

// toolNameOf is the tool a result answers: the call with this id on the
// latest assistant row that made calls.
func toolNameOf(session *Session, toolUseID string) string {
	if session == nil || toolUseID == "" {
		return ""
	}
	var name string
	session.FindMessage(func(m Message) bool {
		for _, c := range m.ToolCalls {
			if c.ID == toolUseID {
				name = c.Name
				return true
			}
		}
		return false
	})
	return name
}

// ErrNotThisTurn is the typed miss for InTurnPayload: the id does not name a
// tool result of the session's current turn. Callers turn it into their own
// loud error and never guess: a result does not outlive its turn.
var ErrNotThisTurn = errors.New("not a current-turn in-memory payload")

// InTurnPayload returns the whole of message id's tool result iff it belongs
// to the session's current turn. The model saw it bounded; a host tool that
// stages it — into a sandbox, say — gets every byte. Any other case is
// ErrNotThisTurn.
func (a *Agent) InTurnPayload(sessionID string, messageID int64) (string, error) {
	session, ok := a.memory.GetSession(sessionID)
	if !ok || session == nil {
		return "", fmt.Errorf("%w: message %d", ErrNotThisTurn, messageID)
	}
	turn := sessionCurrentTurn(session)
	if whole, ok := a.memory.wholeOf(sessionID, turn, messageID); ok {
		return whole, nil
	}
	id := strconv.FormatInt(messageID, 10)
	if m, ok := session.FindMessage(func(m Message) bool {
		return m.Role == "tool" && m.ID == id && m.Turn == turn
	}); ok {
		return m.Content, nil
	}
	return "", fmt.Errorf("%w: message %d", ErrNotThisTurn, messageID)
}

// InTurnPayloadByToolUseID returns the whole of the tool result answering
// toolUseID iff it belongs to the session's current turn — the id the model
// sees on the result and in its truncation tail. Any other case is
// ErrNotThisTurn.
func (a *Agent) InTurnPayloadByToolUseID(sessionID, toolUseID string) (string, error) {
	session, ok := a.memory.GetSession(sessionID)
	if !ok || session == nil || toolUseID == "" {
		return "", fmt.Errorf("%w: tool_use_id %q", ErrNotThisTurn, toolUseID)
	}
	turn := sessionCurrentTurn(session)
	if whole, ok := a.memory.wholeOfUse(sessionID, turn, toolUseID); ok {
		return whole, nil
	}
	if m, ok := session.FindMessage(func(m Message) bool {
		return m.Role == "tool" && m.ToolUseID == toolUseID && m.Turn == turn
	}); ok {
		return m.Content, nil
	}
	return "", fmt.Errorf("%w: tool_use_id %q", ErrNotThisTurn, toolUseID)
}

// SetOffloadExemptTools names the tools whose results enter the conversation
// whole, for existing and future sessions: the arrival bound does not apply to
// them. The set replaces the previous one.
func (a *Agent) SetOffloadExemptTools(names []string) {
	if a.memory != nil {
		a.memory.SetOffloadExemptTools(names)
	}
}

// Response represents the agent's response to a user message.
type Response struct {
	// Content is the text response
	Content string

	// Usage is the token usage and cost of the FINAL LLM call of the turn —
	// the call that produced Content — and only that call's. The persisted
	// final row stores rowUsage: Usage plus what earlier calls left unbilled
	// (fold calls, a reply the loop asked again for). Each tool-calling row in
	// the loop carries its own call and what it carried.
	Usage Usage

	// unbilled is what the turn's earlier calls cost that no row holds: fold
	// calls, and a reply the loop asked again for. The final row carries it
	// (rowUsage), so the session's rows sum to TurnUsage; Usage does not.
	unbilled Usage

	// TurnUsage is the sum over EVERY successful LLM call the turn made —
	// the tool loop's calls, the empty-response and hygiene retries, and the
	// final synthesis — i.e. what the provider actually billed for this turn.
	// An embedder metering a turn must read this, not Usage: a turn that ran
	// N tool-loop iterations has N−1 calls that Usage does not represent.
	TurnUsage Usage

	// TurnLLMCalls is the number of successful LLM calls that TurnUsage sums:
	// every call of the conversation loop (tool-loop iterations, the
	// empty-response and hygiene retries, the final synthesis). A scripted
	// replay turn (WithScriptedResponse) makes no call and counts 0.
	// Orchestration reports it as the agent's LLM call count; one turn with N
	// tool-loop iterations is N+ calls, not one.
	//
	// Not counted, here or in TurnUsage: LLM calls made outside the
	// conversation loop's provider call. Examples are graph-memory recall
	// (extractSearchQuery, rerankMemories), graph-memory extraction and lesson
	// mining (both in the background), the memory compressor, segmented-memory
	// reranking, the skills router, and the pattern intent classifier and
	// reranker.
	TurnLLMCalls int

	// ToolExecutions contains tools that were executed
	ToolExecutions []ToolExecution

	// Metadata contains additional response information
	Metadata map[string]interface{}

	// Thinking contains the agent's internal reasoning process
	// (for models that support extended thinking)
	Thinking string
}

// TurnFailed is a turn that failed after its calls had spent something: the
// failure, what the turn spent before it, and how many successful LLM calls
// that spend is (counted as Response.TurnLLMCalls counts them).
type TurnFailed struct {
	Err   error
	Spent Usage
	Calls int
}

func (e *TurnFailed) Error() string { return e.Err.Error() }
func (e *TurnFailed) Unwrap() error { return e.Err }

// ToolExecution records a tool execution.
type ToolExecution struct {
	ToolName string
	Input    map[string]interface{}
	Result   *shuttle.Result
	Error    error

	// AdmissionDecision is the audit verdict ("allow"|"deny"|"ask") for a call
	// matched by an audit binding, stamped by the executor onto
	// Result.Metadata["admission.decision"]. Empty means the call was not
	// audited; empty rows are not counted as audit records (SC-004).
	AdmissionDecision string
}

// admissionDecisionOf reads the audit verdict the executor stamps onto a
// governed call's Result.Metadata["admission.decision"]. An ungoverned or
// unaudited call carries no such key, yielding "".
func admissionDecisionOf(result *shuttle.Result) string {
	if result == nil || result.Metadata == nil {
		return ""
	}
	if v, ok := result.Metadata["admission.decision"].(string); ok {
		return v
	}
	return ""
}

// emitProgress sends a progress event if a callback is configured.
// This is a helper to avoid nil checks everywhere.
func emitProgress(ctx Context, stage ExecutionStage, progress int32, message string, toolName string) {
	if callback := ctx.ProgressCallback(); callback != nil {
		callback(ProgressEvent{
			Stage:     stage,
			Progress:  progress,
			Message:   message,
			ToolName:  toolName,
			Timestamp: time.Now(),
		})
	}
}

// emitProgressWithHITL sends a progress event with HITL request information.
func emitProgressWithHITL(ctx Context, stage ExecutionStage, progress int32, message string, toolName string, hitlInfo *HITLRequestInfo) {
	if callback := ctx.ProgressCallback(); callback != nil {
		callback(ProgressEvent{
			Stage:       stage,
			Progress:    progress,
			Message:     message,
			ToolName:    toolName,
			Timestamp:   time.Now(),
			HITLRequest: hitlInfo,
		})
	}
}

// emitToolStarted sends a tool-started progress event.
func emitToolStarted(ctx Context, progress int32, toolCall ToolCall) {
	if callback := ctx.ProgressCallback(); callback != nil {
		callback(ProgressEvent{
			Stage:         StageToolExecution,
			Progress:      progress,
			Message:       fmt.Sprintf("Executing tool: %s", toolCall.Name),
			ToolName:      toolCall.Name,
			Timestamp:     time.Now(),
			IsToolStarted: true,
			ToolInput:     toolCall.Input,
			ToolCallID:    toolCall.ID,
		})
	}
}

// emitToolCompleted sends a tool-completed progress event.
func emitToolCompleted(ctx Context, progress int32, toolCall ToolCall, result *shuttle.Result, execErr error) {
	if callback := ctx.ProgressCallback(); callback != nil {
		var toolErr string
		toolSuccess := execErr == nil && (result == nil || result.Success)
		if execErr != nil {
			toolErr = execErr.Error()
		} else if result != nil && !result.Success && result.Error != nil {
			toolErr = result.Error.Message
		}

		var durationMs int64
		var data interface{}
		if result != nil {
			durationMs = result.ExecutionTimeMs
			data = result.Data
		}

		callback(ProgressEvent{
			Stage:           StageToolExecution,
			Progress:        progress,
			Message:         fmt.Sprintf("Tool completed: %s", toolCall.Name),
			ToolName:        toolCall.Name,
			Timestamp:       time.Now(),
			IsToolCompleted: true,
			ToolResult:      data,
			ToolError:       toolErr,
			ToolSuccess:     toolSuccess,
			ToolDurationMs:  durationMs,
			ToolCallID:      toolCall.ID,
		})
	}
}

// extractHITLInfo extracts HITL request details from contact_human tool input.
// Returns partial info even if some fields are missing (graceful degradation).
func extractHITLInfo(input map[string]interface{}) *HITLRequestInfo {
	info := &HITLRequestInfo{
		Context: make(map[string]interface{}),
	}

	// Extract required fields with type assertions
	if question, ok := input["question"].(string); ok {
		info.Question = question
	}

	// Extract optional fields
	if requestType, ok := input["request_type"].(string); ok {
		info.RequestType = requestType
	} else {
		info.RequestType = "input" // default
	}

	if priority, ok := input["priority"].(string); ok {
		info.Priority = priority
	} else {
		info.Priority = "normal" // default
	}

	// Extract timeout (may be float64 from JSON)
	if timeoutSec, ok := input["timeout_seconds"].(float64); ok {
		info.Timeout = time.Duration(timeoutSec) * time.Second
	} else {
		info.Timeout = 5 * time.Minute // default
	}

	// Extract context map if present
	if contextMap, ok := input["context"].(map[string]interface{}); ok {
		info.Context = contextMap
	}

	// Note: RequestID is not available at this point (generated by contact_human tool)
	// It will be filled in by the tool execution result

	return info
}

// The progress figures of the two stages a turn repeats. A turn's loop
// alternates between them, so each has a band of its own inside 0-100 and
// stays in it however long the turn runs: generation below the token-stream
// figure (50), tool execution above it and below the synthesis stage.
const (
	generationProgressBase int32 = 20 // before the first pass
	generationProgressStep int32 = 10 // for each loop pass
	generationProgressMax  int32 = 40 // held from the second pass on
	toolProgressBase       int32 = 50 // before the first tool execution
	toolProgressStep       int32 = 5  // for each tool execution of the turn
	toolProgressMax        int32 = 80 // held from the sixth execution on
)

// loopProgress is the progress figure of a stage on its n-th repeat within a
// turn: base plus step for each repeat, held at max. It never goes down as n
// grows and never leaves base..max, so a long turn cannot report a figure
// over 100 (before, the loop added step with no bound: 140 at pass 12).
// generationProgress and toolProgress are its two callers.
func loopProgress(base, step, max int32, n int) int32 {
	if n <= 0 || step <= 0 || max <= base {
		return base
	}
	if n >= int((max-base)/step)+1 {
		return max
	}
	return min(base+step*clampInt32(n), max)
}

// generationProgress is the progress figure of the LLM generation stage on
// loop pass pass (from 1): 30, then 40 for every later pass. The loop sends it
// with the pass's "Generating response" event, and a fold committed in that
// pass carries the same figure (foldNotice.announce).
func generationProgress(pass int) int32 {
	return loopProgress(generationProgressBase, generationProgressStep, generationProgressMax, pass)
}

// toolProgress is the progress figure of the tool execution stage when the
// turn has started executions tool calls: 50 plus 5 for each, held at 80.
// prepareCall and commitToolRow send it with a call's started and completed
// events.
func toolProgress(executions int) int32 {
	return loopProgress(toolProgressBase, toolProgressStep, toolProgressMax, executions)
}

// synthesisStageProgress is the completion percentage of the synthesis stage
// that ends a turn at its budget. A fold announced during that stage carries
// the same figure, so a progress indicator does not move.
const synthesisStageProgress int32 = 90

// runConversationLoop executes the LLM-driven conversation loop.
// This implements the core agent behavior: LLM generates tool calls,
// we execute them, feed results back to LLM, repeat until completion.
func (a *Agent) runConversationLoop(ctx Context) (retResp *Response, retErr error) {
	// Start trace span — always created; NoOpTracer handles disabled case
	_, span := ctx.Tracer().StartSpan(ctx, "agent.conversation_loop")
	defer ctx.Tracer().EndSpan(span)

	session := ctx.Session()

	// folds records the folds this turn committed, by the in-loop fold or by a
	// relief pass, and its unusable fold replies; a turn that ends with a
	// response reports them in Response.Metadata[MetadataAutoCompaction].
	var folds foldNotice
	defer func() {
		if retErr == nil {
			folds.record(retResp)
		}
	}()

	// A trace of a turn that did not fold says why: the switch is off.
	if a.autoFoldOff() {
		span.SetAttribute("fold.auto_disabled", true)
	}
	// unbilled is what the provider billed for calls that have no row yet: fold
	// calls, which write none, and a reply the loop asks again for. The next
	// row the loop writes carries it, so the session's rows sum to what the
	// turn spent. A turn that ends on an error writes no more rows, so the
	// amount goes on the turn's last stored row (billOnLastRow).
	var unbilled Usage
	defer func() {
		if retErr != nil && unbilled != (Usage{}) {
			a.billOnLastRow(ctx, session, unbilled, span)
		}
	}()

	// Freeze the base always-advertised set before any skill-required or
	// progressive-disclosure registration can scope a tool to a session, so a
	// base tool a skill later requires is never mistaken for session-scoped.
	a.captureBaseTools()

	turnCount := 0
	toolExecutionCount := 0
	var allToolExecutions []ToolExecution
	turnCalls := 0                              // count of the calls in turnUsage → Response.TurnLLMCalls
	emptyRetried := false                       // one-shot flag: retry empty LLM response at most once per conversation
	foldPending := false                        // in-loop fold: this call carries the fold instruction; its reply is the summary
	foldOffWarned := false                      // automatic fold off: the turn's first send above the usable window is logged once
	foldRetries := 0                            // unusable fold replies asked again once; then the step goes on unfolded
	foldRoundsFailed := 0                       // fold rounds that ended with two unusable replies; at the cap (SegmentedMemory.MaxFailedFoldRounds) the fold stays off for the turn
	hygieneRetries := 0                         // capped count of REQUIRE_FIX retries the end-of-turn auditor has triggered
	var hygieneLast *hygiene.EnforcementOutcome // last outcome, surfaced into Response.Metadata
	var prevToolNames []string                  // names advertised on this turn's previous provider call; nil before the first
	var turnUsage Usage                         // every LLM call of this turn, summed

	// A turn that fails part-way has still spent what its calls cost. The
	// error carries it, so whoever ran the turn can count it.
	defer func() {
		if retErr != nil && (turnUsage.CostUSD > 0 || turnUsage.TotalTokens > 0) {
			retErr = &TurnFailed{Err: retErr, Spent: turnUsage, Calls: turnCalls}
		}
	}()

	// Self-healing orchestrator (Tier 1 recovery).
	var recovery *recoveryOrchestrator
	if a.config.EnableSelfHealing {
		recovery = newRecoveryOrchestrator(a.config.RecoveryConfig, span)
	}

	// Debug: Print config values
	if os.Getenv("LOOM_DEBUG_BEDROCK") == "1" {
		fmt.Printf("\n=== CONVERSATION LOOP DEBUG ===\n")
		fmt.Printf("MaxTurns: %d\n", a.config.MaxTurns)
		fmt.Printf("MaxToolExecutions: %d\n", a.config.MaxToolExecutions)
		fmt.Printf("=== END DEBUG ===\n\n")
	}

	// Lazy tool disclosure: promote tools whose trigger matches the current user message.
	{
		msgs := session.GetMessages()
		for i := len(msgs) - 1; i >= 0; i-- {
			if msgs[i].Role == "user" && !IsSystemReminder(msgs[i]) {
				a.evaluateLazyTools(msgs[i].Content)
				break
			}
		}
	}

	// Recall graph memory for this turn (if enabled and available). The note
	// rides this turn's LLM calls as a <system-reminder> user message
	// (withReminder: pinned after the turn's user message for the rest of the
	// turn), never the stored session: it changes with every user message, and
	// as a system message it would land in the provider's system field at the
	// head of the request and miss the prompt cache on every call. A resumed
	// turn recalls again, since nothing of it was stored.
	memoryNote := a.graphMemoryNote(ctx, session)

	// Extract the incoming user message only after recall, in parallel with the LLM
	// call. A resume has no new user message, so it must not extract again.
	// WithoutCancel: the turn may return before extraction ends; its own timeout bounds it.
	if a.enableGraphMemoryExtraction && !isResumedTurn(ctx) {
		extractCtx := context.WithoutCancel(ctx)
		a.graphExtractionWG.Add(1)
		go func() {
			defer a.graphExtractionWG.Done()
			a.extractGraphMemoryAsync(extractCtx, session.ID)
		}()
	}

	// stepIndex is the durable execution-event-log step counter for this
	// invocation, read once at loop entry (see EventLogStore.NextStepIndex)
	// and advanced once per loop iteration (see thisStep below).
	stepIndex, stepErr := a.currentStepIndex(ctx, session.ID)
	if stepErr != nil {
		return nil, fmt.Errorf("reading the execution-event step counter: %w", stepErr)
	}

	// Conversation loop
	for turnCount < a.config.MaxTurns && toolExecutionCount < a.config.MaxToolExecutions {
		if leaseErr := sessionLeaseLost(ctx); leaseErr != nil {
			return nil, leaseErr
		}
		turnCount++

		// thisStep is captured once per iteration, before any branch
		// (continue/return/fall-through) can run, so exactly one step_index
		// is consumed per iteration regardless of which exit path it takes.
		// See the two `continue` statements below in the zero-tool-call
		// branch: neither reaches a loop-tail increment, so the increment
		// must happen here instead.
		thisStep := stepIndex
		stepIndex++

		// Record turn start on conversation_loop span
		span.AddEvent("turn.started", map[string]interface{}{
			"turn":                turnCount,
			"tool_executions":     toolExecutionCount,
			"max_turns":           a.config.MaxTurns,
			"max_tool_executions": a.config.MaxToolExecutions,
		})

		// Build messages for LLM (will use segmented memory if configured).
		messages := session.GetMessages()

		// === FEATURE INTEGRATION: Soft Reminders ===
		// Compute reminders if approaching limits (non-intrusive, doesn't remove
		// tools). Thresholds: 75% of max (but minimum of 10 tools / 8 turns).
		// The reminder is added at the provider call (withReminder): pinned as a
		// <system-reminder> user message for the rest of the turn, never onto
		// the ROM message (which would invalidate the ROM cache prefix at
		// exactly the high-pressure moment) and never persisted. Each budget
		// reminder is sent once per turn, on the first call that crosses its
		// threshold (TurnReminder): its count is the one at that call.
		reminders := []TurnReminder{{Kind: ReminderGraphMemory, Text: memoryNote}}
		if session.SegmentedMem != nil {
			// Check tool execution reminder
			toolReminder := buildSoftReminder(toolExecutionCount, a.config.MaxToolExecutions)
			// Check turn count reminder
			turnReminder := buildTurnReminder(turnCount, a.config.MaxTurns)

			reminders = append(reminders,
				TurnReminder{Kind: ReminderToolBudget, Text: toolReminder},
				TurnReminder{Kind: ReminderTurnBudget, Text: turnReminder})

			if toolReminder != "" || turnReminder != "" {
				span.AddEvent("soft_reminder.added", map[string]interface{}{
					"tool_count":        toolExecutionCount,
					"turn_count":        turnCount,
					"max_tools":         a.config.MaxToolExecutions,
					"max_turns":         a.config.MaxTurns,
					"tool_threshold":    int(float64(a.config.MaxToolExecutions) * 0.75),
					"turn_threshold":    int(float64(a.config.MaxTurns) * 0.75),
					"has_tool_reminder": toolReminder != "",
					"has_turn_reminder": turnReminder != "",
				})
			}
		}

		// The repeat-call note from the last tool batch is sent on this provider
		// call, and stays where it was sent for the rest of the turn (see
		// withReminder). It is an event note: a later batch's hint is sent too.
		// The orchestrator is per turn, so an unsent note cannot reach a later
		// turn.
		if note := recovery.takeRepeatHint(); note != "" {
			reminders = append(reminders, TurnReminder{Text: note})
		}

		// The task list (the opt-in task_list tool) goes first, as an event
		// note: it is rendered again for every provider call, so a list that
		// changed since the last pinned copy is sent again after the rows that
		// changed it, and an unchanged list is not repeated.
		if session.Tasks != nil {
			if block := session.Tasks.Render(taskListRenderBudget); block != "" {
				reminders = append([]TurnReminder{{Text: block}}, reminders...)
			}
		}

		// Emit LLM generation progress
		emitProgress(ctx, StageLLMGeneration, generationProgress(turnCount), fmt.Sprintf("Generating response (turn %d)", turnCount), "")

		// Re-derive the advertised tools for this provider call so a mid-turn
		// registration (skill load, progressive disclosure) surfaces on the
		// same turn. Circuit-breaker-disabled tools stay filtered across turns.
		tools := a.advertisedTools(session)
		tools = recovery.activeTools(tools)

		// KERNEL accounting (HLD §2; blueprint A6): the serialized bytes of the
		// advertised tool schemas — the provider tools parameter as built — are
		// part of the compiled artifact and feed releasePressure's estimate.
		// Recomputed per provider call, which covers every registration change.
		if segMem, ok := session.SegmentedMem.(*SegmentedMemory); ok && segMem != nil {
			a.setAdvertisedTools(segMem, tools)
			// The reminders known before relief runs: the recall note, the soft
			// reminders and the repeat hint. Reminders the turn already sent are
			// compiled or not sent again; the rest count as the pending tail
			// until sendChat pins them.
			segMem.SetTransientTail(reminders...)
		}

		// Mutation-debug: the per-session tool projection about to be advertised
		// on this provider call. No-op unless the context-dump switch is on.
		if a.contextDebugEnabled() {
			advertised := make([]string, 0, len(tools))
			for _, t := range tools {
				advertised = append(advertised, t.Name())
			}
			zap.L().Debug("context mutation: tool assembly",
				zap.String("session_id", session.ID),
				zap.Int("turn", turnCount),
				zap.Int("count", len(advertised)),
				zap.Strings("advertised", advertised))
		}

		// The in-loop fold sheds the settled past before a send: past G, the
		// next call carries the fold instruction and its reply is consumed as
		// the summary — the agent summarises itself on its own warm cache. The
		// step in flight is fitted to the window below (fitStepToWindow).
		// A prompt the provider still refuses as too long is answered where the
		// refusal happens: one relief pass and one resend, then the step's
		// results replaced and one more.
		// With the automatic fold off (Config.DisableAutoFold) no fold arms.
		if segMem, ok := session.SegmentedMem.(*SegmentedMemory); ok && segMem != nil && !a.autoFoldOff() && !foldPending && foldRetries < 2 && !foldRoundsExhausted(foldRoundsFailed, segMem.MaxFailedFoldRounds()) && !scriptedTurn(ctx) && segMem.NeedsFold() {
			foldPending = true
			armedAt := segMem.estimate()
			folds.armed(armedAt)
			zap.L().Info("inloopFold: armed",
				zap.String("session_id", session.ID),
				zap.Int("attempt", foldRetries+1),
				zap.Int("estimate_tokens", armedAt))
			span.AddEvent("fold.armed", map[string]interface{}{"turn": turnCount, "attempt": foldRetries + 1, "estimate_tokens": armedAt})
		}

		// With the automatic fold off nothing sheds before a send. A provider
		// that refuses an over-long prompt ends the turn with
		// context_exhausted; one that cuts the prompt to its window instead
		// (Ollama) answers from what is left and reports nothing. The first
		// send of the turn whose estimate is above the usable window is
		// logged, so the cause can be found. The line is the smaller of the
		// window the memory budgets against and the one the provider serves
		// (promptCeiling: max_model_context_tokens, else the model's listing):
		// an agent that states only the served window, with the memory at
		// its 200,000 default, is warned too.
		if segMem, ok := session.SegmentedMem.(*SegmentedMemory); ok && segMem != nil && !foldOffWarned && a.autoFoldOff() {
			ceiling, _, _ := a.promptCeiling(segMem)
			if estimate, usable, over := segMem.overUsableWindow(ceiling); over {
				foldOffWarned = true
				zap.L().Warn("automatic fold is off and the context estimate is above the usable window; a provider that does not refuse an over-long prompt cuts it",
					zap.String("agent", a.config.Name),
					zap.String("session_id", session.ID),
					zap.Int("estimate_tokens", estimate),
					zap.Int("usable_window_tokens", usable))
				span.AddEvent("fold.off_over_window", map[string]interface{}{"turn": turnCount, "estimate_tokens": estimate, "usable_window_tokens": usable})
			}
		}

		// withReminder adds the reminder notes — the graph memory recall note,
		// the turn's soft reminder and, with behavior.tool_change_note on, the
		// tool-set delta — to the messages of this send. With segmented memory
		// they are pinned (PinTurnNotes): sent as a <system-reminder> user
		// message after the turn's rows so far, and kept at that position for
		// the rest of the turn, so a later call never removes what an earlier
		// one sent before the model's thinking (the provider rejects a
		// replayed thinking block whose preceding messages changed). A
		// reminder the turn already sent is not sent again (TurnReminder).
		// Both the normal send and the recovery resend go through here.
		// Without segmented memory the notes ride a trailing message on a copy
		// (withSystemReminder).
		withReminder := func(msgs []Message, toolNote string) []Message {
			rs := append(reminders[:len(reminders):len(reminders)], TurnReminder{Text: toolNote})
			if segMem, ok := session.SegmentedMem.(*SegmentedMemory); ok && segMem != nil {
				segMem.PinTurnNotes(rs...)
				return session.GetMessages()
			}
			return withSystemReminder(msgs, reminderTexts(rs)...)
		}

		// sendChat is the one provider call of this iteration. With
		// behavior.tool_change_note on, the note is computed against the tools
		// this call sends. The baseline moves only when the call succeeds, so a
		// refused send is reported again by the resend instead of being swallowed.
		// A pending in-loop fold rides every send of this iteration, the
		// context-too-long resend included: its reply is the summary.
		// A fold call sends the settled context — everything before the
		// pending pair — and the fold instruction. The summary covers the
		// settled past and the fold keeps the pending pair whole, so the call
		// need not carry the step's results: it is the previous call's request
		// exactly, read whole from the cache, and a step that returned more
		// than the window holds can never reach a fold call.
		outgoing := func(toolNote string) []Message {
			if foldPending {
				if segMem, ok := session.SegmentedMem.(*SegmentedMemory); ok && segMem != nil {
					// No reminder is pinned on a fold call: one pinned here
					// would sit after the pending pair, outside the previous
					// request. The next send pins what is due.
					return append(segMem.SettledMessagesForLLM(),
						Message{Role: "user", Content: a.foldAsk(ctx)})
				}
			}
			return withReminder(messages, toolNote)
		}
		// A fold call's reply is the harness's, never the user's: it is sent
		// with no progress callback, so the summary is not streamed out.
		callCtx := Context(ctx)
		if foldPending {
			if ac, ok := ctx.(*agentContext); ok {
				quiet := *ac
				quiet.progressCallback = nil
				callCtx = &quiet
			}
		}
		sendChat := func(ts []shuttle.Tool) (*LLMResponse, error) {
			if !a.config.ToolChangeNote {
				msgs := outgoing("")
				return a.chatWithRetry(a.foldedTurnCtx(callCtx, session, msgs, span), msgs, ts)
			}
			note, names := a.toolChangeNote(prevToolNames, ts)
			if note != "" {
				span.AddEvent("tools.changed", map[string]interface{}{"note": note})
			}
			msgs := outgoing(note)
			resp, err := a.chatWithRetry(a.foldedTurnCtx(callCtx, session, msgs, span), msgs, ts)
			if err == nil {
				prevToolNames = names
			}
			return resp, err
		}

		// The step in flight must fit the provider's window (fitStepToWindow).
		// A fold call does not carry it.
		if !foldPending && !scriptedTurn(ctx) {
			// The same note the send carries (sendChat), so the count and the
			// send cannot drift.
			note, _ := a.toolChangeNote(prevToolNames, tools)
			// The turn's other reminders are the pending tail the count already
			// holds (SetTransientTail); the tool-change note is not among them.
			if a.fitStepToWindow(ctx, session, "step_results_too_large", len(note), span, turnCount) {
				messages = session.GetMessages()
			}
		}

		// Call LLM. The in-loop fold keeps the settled context under G, and the
		// check above keeps the step in flight inside the provider's window. The
		// provider refusal is a backstop: on a context-too-long, shed and resend
		// once, then replace the step's results; a refusal after that ends the
		// turn with the recoverable context_exhausted error.
		//
		// Generation-free replay (WeaveRequest.replay_assistant_message): when a
		// scripted assistant turn is threaded through the context, substitute it
		// for the provider call. Relief/compression (above), context compilation,
		// and graph extraction on the incoming user turn have all already run, so
		// the memory pipeline is exercised exactly as a live turn — only
		// generation is skipped. The scripted text carries no tool calls, so the
		// loop finalizes this turn at the no-tool-calls branch below. An empty
		// override is ignored (falls through to a normal provider call).
		var llmResp *LLMResponse
		var err error
		providerCalled := true // false for a scripted replay: no call to count
		if scripted, ok := scriptedResponseFromContext(ctx); ok && strings.TrimSpace(scripted) != "" {
			llmResp = &LLMResponse{Content: scripted, StopReason: "end_turn"}
			providerCalled = false
		} else {
			if intentErr := a.recordLLMIntent(ctx, session.ID, thisStep, len(messages), a.currentLLM().Model()); intentErr != nil {
				return nil, fmt.Errorf("recording LLM call intent: %w", intentErr)
			}
			llmResp, err = sendChat(tools)
			if err == nil {
				a.recordLLMResult(ctx, session.ID, thisStep, llmResp)
			}
		}
		if err != nil && errors.Is(err, llm.ErrContextTooLong) {
			if segMem, ok := session.SegmentedMem.(*SegmentedMemory); ok && segMem != nil {
				var estimate, target int
				if a.autoFoldOff() {
					// The relief pass is a fold, so with the automatic fold off
					// it does not run, and the same context is not sent again:
					// nothing has shortened it. A step in flight is still
					// replaced below; otherwise the turn ends with
					// context_exhausted, the error a refusal ended with before
					// the in-loop fold existed.
					estimate, target = segMem.pressureFigures(pressureRecoveryPenalty)
					zap.L().Warn("context too long: the automatic fold is off, no relief pass",
						zap.String("session_id", session.ID),
						zap.Int("estimate_tokens", estimate),
						zap.Int("target_tokens", target))
					span.AddEvent("turn.relief_skipped", map[string]interface{}{"turn": turnCount, "reason": "auto_fold_disabled", "at": "loop"})
				} else {
					beforeRelief := segMem.estimate()
					var shed bool
					shed, estimate, target = segMem.ReleasePressure(ctx, pressureRecoveryPenalty)
					zap.L().Info("context too long: relief pass complete, resending once",
						zap.String("session_id", session.ID),
						zap.Int("estimate_tokens", estimate),
						zap.Int("target_tokens", target))
					// A relief pass that shed committed a fold: it is counted
					// and announced like an in-loop fold.
					if shed {
						span.AddEvent("fold.relief_applied", map[string]interface{}{"turn": turnCount, "before_tokens": beforeRelief, "estimate_tokens": estimate})
						folds.armed(beforeRelief)
						folds.announce(ctx, generationProgress(turnCount), estimate)
					}
					// Relief can deactivate a skill whose load pair was folded
					// (HLD §4.5): its tools leave KERNEL. The resend is a recompile,
					// so recompute BOTH messages and the advertised tool set.
					messages = session.GetMessages()
					tools = a.advertisedTools(session)
					tools = recovery.activeTools(tools)
					if segMem2, ok := session.SegmentedMem.(*SegmentedMemory); ok && segMem2 != nil {
						a.setAdvertisedTools(segMem2, tools)
					}
					// Same logical step: a resend after ErrContextTooLong is the
					// same LLM call with a shorter context, so it reuses the
					// intent already recorded at thisStep (re-recording it with
					// the new message count would conflict) and records only
					// the result.
					llmResp, err = sendChat(tools)
					if err == nil {
						a.recordLLMResult(ctx, session.ID, thisStep, llmResp)
					}
				}
				// Still refused, and the step in flight has results: they are
				// what does not fit, and no relief may remove them. They are
				// replaced with a note saying so — each call ran; call fewer
				// at once, or narrower — and the model re-plans on one more
				// send, instead of the turn ending. A fold call sends no
				// results, so a refused fold call replaces none.
				if err != nil && errors.Is(err, llm.ErrContextTooLong) && !foldPending {
					if segMem3, ok := session.SegmentedMem.(*SegmentedMemory); ok && segMem3 != nil {
						if n := segMem3.InFlightResults(); n > 0 {
							note := a.getGuidanceMessage(ctx, "step_results_too_large", map[string]interface{}{"count": strconv.Itoa(n)})
							replaced := segMem3.ReplaceInFlightResults(ctx, note)
							zap.L().Warn("context too long: the step's results did not fit; replaced with a note, resending once",
								zap.String("session_id", session.ID),
								zap.Int("results", replaced))
							span.AddEvent("turn.step_results_replaced", map[string]interface{}{"turn": turnCount, "results": replaced})
							messages = session.GetMessages()
							llmResp, err = sendChat(tools)
							if err == nil {
								a.recordLLMResult(ctx, session.ID, thisStep, llmResp)
							}
						}
					}
				}
				if err != nil && errors.Is(err, llm.ErrContextTooLong) {
					endMsg := "context too long after relief: turn ends"
					if a.autoFoldOff() {
						endMsg = "context too long and the automatic fold is off: turn ends"
					}
					zap.L().Error(endMsg,
						zap.String("session_id", session.ID),
						zap.Int("estimate_tokens", estimate),
						zap.Int("target_tokens", target),
						zap.Error(err))
					return nil, recovery.buildRecoverableError("context_exhausted", err, "",
						map[string]any{"estimate": estimate, "target": target})
				}
			}
		}
		if err != nil {
			span.AddEvent("turn.llm_failed", map[string]interface{}{
				"turn":  turnCount,
				"error": err.Error(),
			})
			return nil, fmt.Errorf("LLM call failed: %w", err)
		}
		addUsage(&turnUsage, llmResp.Usage)
		if providerCalled {
			turnCalls++
		}
		// Calibration compares what a call billed with loom's count of the
		// context it sent. A fold call sends only the settled context, not the
		// compiled whole, so it is left out rather than skew the factor.
		if !foldPending {
			a.observePromptUsage(session, llmResp.Usage)
		}
		// Every call is unbilled until a row holds it. A fold call writes no
		// row. Any other call's row carries what the calls before it left
		// unbilled (carried; the prompt figures stay this call's own: they
		// measure what was sent). Every path that writes that row clears
		// unbilled; a path that writes none leaves it for the next row.
		var carried Usage
		if !foldPending {
			carried = unbilled
		}
		addUsage(&unbilled, llmResp.Usage)

		// Record LLM response on conversation_loop span
		llmEvent := map[string]interface{}{
			"turn":          turnCount,
			"stop_reason":   llmResp.StopReason,
			"tool_calls":    len(llmResp.ToolCalls),
			"input_tokens":  llmResp.Usage.InputTokens,
			"output_tokens": llmResp.Usage.OutputTokens,
			"total_tokens":  llmResp.Usage.TotalTokens,
			"cost_usd":      llmResp.Usage.CostUSD,
			"has_content":   llmResp.Content != "",
		}
		if llmResp.Thinking != "" {
			llmEvent["has_thinking"] = true
			llmEvent["thinking_length"] = len(llmResp.Thinking)
		}
		// Redact, then truncate. Truncating first exported the head of a
		// credential, card number or email address that crossed the cut: the
		// exporter redacts later, and the fragment no longer matches a
		// pattern. The limits (2000 and 500) and the "..." marker are
		// unchanged. Skipped for a span that is not exported, where the
		// redaction work would be thrown away.
		if span.IsRecording() {
			if llmResp.Thinking != "" {
				llmEvent["thinking"] = truncateString(observability.RedactWindow(llmResp.Thinking), 2000)
			}
			if llmResp.Content != "" {
				llmEvent["response_preview"] = truncateString(observability.RedactWindow(llmResp.Content), 500)
			}
		}
		// Include tool call names for quick scan
		if len(llmResp.ToolCalls) > 0 {
			toolNames := make([]string, 0, len(llmResp.ToolCalls))
			for _, tc := range llmResp.ToolCalls {
				toolNames = append(toolNames, tc.Name)
			}
			llmEvent["tool_names"] = strings.Join(toolNames, ", ")
		}
		span.AddEvent("turn.llm_response", llmEvent)

		// === OUTPUT TOKEN CIRCUIT BREAKER ===
		// Protects against the agent getting stuck in an infinite tool-call loop where
		// each turn hits the output token limit with truncated (incomplete) tool calls,
		// making no forward progress.
		//
		// IMPORTANT: Only count as a failure when the LLM hits max_tokens AND returns
		// truncated tool calls. A verbose text response (no tool calls) that hits the
		// token limit is a legitimate, complete response and must NOT increment the counter.
		if failureTracker, ok := session.FailureTracker.(*consecutiveFailureTracker); ok && failureTracker != nil {
			threshold := a.config.OutputTokenCBThreshold
			if threshold == 0 {
				threshold = 8 // Default if not configured
			}

			if llmResp.StopReason == "max_tokens" {
				// tools is this provider call's advertised set, so a call can be
				// checked against the schema it was advertised with: a tool that
				// takes no arguments is not mistaken for a truncated call, and a
				// call missing what its schema demands is not mistaken for a
				// complete one.
				toolState := classifyToolCalls(llmResp.ToolCalls, tools)
				hasEmptyToolCall := toolState == toolCallStateIncomplete

				switch {
				case threshold < 0:
					// CB disabled entirely — do nothing

				case len(llmResp.ToolCalls) > 0 && hasEmptyToolCall:
					// TRUE FAILURE: agent is stuck in agentic loop with truncated tool calls.
					// The tool calls cannot be executed because they are incomplete.
					exhaustionCount := failureTracker.recordOutputTokenExhaustion(hasEmptyToolCall)

					span.AddEvent("output_token.exhaustion", map[string]interface{}{
						"count":              exhaustionCount,
						"has_empty_toolcall": hasEmptyToolCall,
						"stop_reason":        llmResp.StopReason,
						"output_tokens":      llmResp.Usage.OutputTokens,
						"threshold":          threshold,
					})

					if err := failureTracker.checkOutputTokenCircuitBreaker(threshold); err != nil {
						span.AddEvent("output_token.circuit_breaker_triggered", map[string]interface{}{
							"exhaustion_count":   exhaustionCount,
							"has_empty_toolcall": hasEmptyToolCall,
							"threshold":          threshold,
						})
						span.RecordError(err)

						// The output-token CB error propagates on the existing
						// recoverable channel WITHOUT touching context — a CB
						// trip is not a context decision (blueprint A5).
						if recovery != nil {
							return nil, recovery.buildRecoverableError("output_token_circuit_breaker", err, "rewind_and_retry", map[string]any{"threshold": threshold})
						}
						return nil, fmt.Errorf("output token circuit breaker: %w", err)
					}

				case len(llmResp.ToolCalls) == 0:
					// NOT A FAILURE: the LLM returned a complete text response that hit the
					// token limit. This is a valid terminal response. Reset the counter so
					// prior verbose turns do not accumulate toward the CB threshold.
					failureTracker.clearOutputTokenExhaustion()

					span.AddEvent("output_token.text_response_cleared", map[string]interface{}{
						"stop_reason":   llmResp.StopReason,
						"output_tokens": llmResp.Usage.OutputTokens,
					})

				case toolState == toolCallStateComplete:
					// max_tokens, and every call carries everything its schema
					// demands. These calls are executable, so the turn IS
					// forward progress and the run of consecutive truncated
					// turns ends here — the same reasoning the zero-tool-call
					// branch above applies to a complete text response.
					//
					// This previously neither counted nor cleared, which made
					// outputTokenExhaustions a lifetime tally instead of the
					// consecutive count the threshold is documented against: a
					// session under sustained output pressure never got a
					// clearing turn, so truncated turns scattered among
					// productive ones still summed to the threshold and failed
					// the whole message. That is the same defect class as the
					// verbose-text-response regression this switch was
					// introduced to fix (see
					// TestOutputTokenCB_SessionAccumulation_Regression), in the
					// one branch that fix did not cover.
					//
					// Clearing is gated on COMPLETE rather than on "not
					// visibly empty": a malformed call reaches this switch with
					// a populated-looking input (the OpenAI and Azure clients
					// store an unparseable arguments string as {"_raw": ...}),
					// and treating that as progress would let an alternating
					// stream of broken calls reset the counter forever and
					// disarm the breaker on exactly the providers whose
					// truncation is most visible.
					failureTracker.clearOutputTokenExhaustion()

					span.AddEvent("output_token.complete_toolcall_cleared", map[string]interface{}{
						"stop_reason":     llmResp.StopReason,
						"tool_call_count": len(llmResp.ToolCalls),
					})

				default:
					// toolCallStateUnknown: max_tokens with calls whose
					// completeness cannot be established (an unadvertised tool,
					// or one advertising no schema). Don't count — there is no
					// evidence of truncation — but don't clear either, because
					// clearing asserts progress we cannot demonstrate. This is
					// the pre-existing conservative behavior of this branch.
					span.AddEvent("output_token.indeterminate_toolcall", map[string]interface{}{
						"stop_reason":        llmResp.StopReason,
						"tool_call_count":    len(llmResp.ToolCalls),
						"has_empty_toolcall": hasEmptyToolCall,
					})
				}
			} else {
				// Normal completion (end_turn, stop_sequence, etc.) — clear the counter.
				failureTracker.clearOutputTokenExhaustion()

				span.AddEvent("output_token.exhaustion_cleared", map[string]interface{}{
					"stop_reason": llmResp.StopReason,
				})
			}
		}

		// In-loop fold reply: consumed by the harness — parsed, applied,
		// never appended, never streamed onward, never returned. The loop
		// continues on the collapsed context. A reply that is not a summary —
		// malformed, or tool calls made without the step's results the fold
		// call left out — is discarded and asked again once; after two the
		// step goes on unfolded and the fold re-arms at the next seam.
		if foldPending {
			foldPending = false
			if segMem, ok := session.SegmentedMem.(*SegmentedMemory); ok && segMem != nil {
				if len(llmResp.ToolCalls) == 0 {
					if summary, okParse := parseFoldReply(llmResp.Content); okParse {
						if applied, estimate := segMem.ApplyFoldReply(ctx, summary); applied {
							foldRetries = 0
							// Counted and announced in one step, on the turn's
							// own callback (ctx; callCtx is the quiet one of
							// the fold call).
							folds.announce(ctx, generationProgress(turnCount), estimate)
							zap.L().Info("inloopFold: applied",
								zap.String("session_id", session.ID),
								zap.Int("estimate_tokens", estimate))
							span.AddEvent("fold.applied", map[string]interface{}{"turn": turnCount, "estimate_tokens": estimate})
							messages = session.GetMessages()
							tools = a.advertisedTools(session)
							tools = recovery.activeTools(tools)
							segMem.SetAdvertisedToolsBytes(advertisedToolsBytes(tools))
							continue
						}
					}
				}
				foldRetries++
				zap.L().Warn("inloopFold: reply unusable — asked again, or the step goes on unfolded",
					zap.String("session_id", session.ID),
					zap.Int("fold_retries", foldRetries),
					zap.Bool("tool_calls", len(llmResp.ToolCalls) > 0))
				span.AddEvent("fold.unusable", map[string]interface{}{"turn": turnCount, "fold_retries": foldRetries})
				folds.unusableReply()
				if foldRetries >= 2 {
					foldRoundsFailed++
					if foldRoundsExhausted(foldRoundsFailed, segMem.MaxFailedFoldRounds()) {
						// A model that cannot answer the fold ask would
						// otherwise spend two of every three loop passes on
						// it. The refusal path (ReleasePressure) still sheds
						// the context if the provider refuses a send.
						zap.L().Warn("inloopFold: disarmed for the rest of the turn; the model did not return a usable summary",
							zap.String("session_id", session.ID),
							zap.Int("failed_rounds", foldRoundsFailed))
						span.AddEvent("fold.disarmed", map[string]interface{}{"turn": turnCount, "failed_rounds": foldRoundsFailed})
					}
				}
				continue
			}
		} else {
			// A step that went on unfolded clears the count: the fold is asked
			// for again at the next seam.
			foldRetries = 0
		}

		// If LLM returned text (no tool calls), we're done — unless the response
		// is empty, in which case we retry once with a nudge message.
		if len(llmResp.ToolCalls) == 0 {
			// Zero tool calls means this step is fully resolved the instant
			// the LLM responds — there is no tool_call_intent to await a
			// result for. Prune here, before any of this branch's three
			// exits (two `continue` retries below, or the final `return`),
			// since none of them reach the loop-tail prune call. No tool rows
			// belong to this step, so there is nothing whose durability to
			// check.
			a.pruneStepIfResolved(ctx, session.ID, thisStep, true)
			if strings.TrimSpace(llmResp.Content) == "" && !emptyRetried {
				// One-shot retry: nudge the LLM to produce a response. The
				// empty reply itself is stored nowhere, so the thinking it
				// came with rides this row to the store; a provider is never
				// sent it.
				emptyRetried = true
				a.appendMessage(ctx, session, Message{
					Role:       roleEmptyResponseRetry,
					Content:    "Your previous response was empty. Please provide a response summarizing what you found or explaining what went wrong.",
					Thinking:   llmResp.Thinking,
					StopReason: llmResp.StopReason,
					AgentID:    a.GetID(),
					Timestamp:  time.Now(),
				}, false)
				continue // re-enter conversation loop for one more LLM call
			}

			content := llmResp.Content
			if strings.TrimSpace(content) == "" {
				// Already retried and still empty — use fallback.
				content = fmt.Sprintf("Completed %d tool executions across %d turns.", toolExecutionCount, turnCount)
			}

			// Record conversation completion on span
			span.AddEvent("conversation.completed", map[string]interface{}{
				"turns":           turnCount,
				"tool_executions": toolExecutionCount,
				"stop_reason":     llmResp.StopReason,
				"response_length": len(content),
				"total_tokens":    turnUsage.TotalTokens,
				"cost_usd":        turnUsage.CostUSD,
			})
			span.SetAttribute("conversation.turns", turnCount)
			span.SetAttribute("conversation.tool_executions", toolExecutionCount)
			span.SetAttribute("conversation.stop_reason", llmResp.StopReason)
			span.SetAttribute("conversation.total_tokens", turnUsage.TotalTokens)

			// End-of-turn hygiene check for skill-emitted tasks. Audits the
			// active skill's tasks and either injects a fixup message and
			// retries (REQUIRE_FIX), machine-repairs the board (AUTO_FIX), or
			// logs and continues (WARN_ONLY). See pkg/skills/hygiene.
			retry, outcome := a.runEndOfTurnHygiene(ctx, session, &hygieneRetries)
			if outcome != nil {
				hygieneLast = outcome
			}
			if retry {
				// runEndOfTurnHygiene already appended the synthetic hygiene_injection
				// message to the session and persisted it. Re-enter the
				// conversation loop so the LLM sees the fixup request.
				continue
			}

			meta := map[string]interface{}{
				"turns":           turnCount,
				"tool_executions": toolExecutionCount,
				"stop_reason":     llmResp.StopReason,
				"empty_retried":   emptyRetried,
			}
			addHygieneMeta(meta, hygieneLast)
			// The caller writes the final row (Response.rowUsage), which
			// carries what the calls before this one left unbilled.
			unbilled = Usage{}
			return &Response{
				Content:        content,
				Usage:          llmResp.Usage,
				unbilled:       carried,
				TurnUsage:      turnUsage,
				TurnLLMCalls:   turnCalls,
				ToolExecutions: allToolExecutions,
				Thinking:       llmResp.Thinking,
				Metadata:       meta,
			}, nil
		}

		// The row carries what the calls before this one left unbilled.
		// llmResp.Usage stays the call's own: both park paths report it as
		// TurnParkedError.Usage, the parking call's own usage.
		row := carryFoldCost(llmResp.Usage, carried)
		// Add assistant message with tool calls to history FIRST (required by Anthropic API)
		_, assistantPersisted := a.appendMessage(ctx, session, Message{
			Role:              "assistant",
			Content:           llmResp.Content,
			ToolCalls:         llmResp.ToolCalls,
			Thinking:          llmResp.Thinking,
			StopReason:        llmResp.StopReason,
			ThinkingBlocks:    llmResp.ThinkingBlocks,
			AgentID:           a.GetID(), // Track which agent generated this response
			TokenCount:        row.TotalTokens,
			CostUSD:           row.CostUSD,
			InputTokens:       row.InputTokens,
			OutputTokens:      row.OutputTokens,
			CacheReadTokens:   row.CacheReadInputTokens,
			CacheCreateTokens: row.CacheCreationInputTokens,

			CacheCreate1hTokens: row.CacheCreation1hInputTokens,
			CacheCreate5mTokens: row.CacheCreation5mInputTokens,
			ThinkingTokens:      row.ThinkingTokens,
			Effort:              row.Effort,
			Timestamp:           time.Now(),
		}, false)
		// The row holds this call's cost and what it carried, in memory and
		// in the session's total. A row the store refused moves that cost to
		// the turn's last stored row now, so it is counted once.
		unbilled = Usage{}
		if !assistantPersisted {
			a.moveRefusedRowCost(ctx, session, row, span)
		}

		// HITL park pre-scan (park.go): with park enabled and the batch's
		// assistant row durable, a batch needing a human decision ends the
		// turn HERE — before anything executes. A non-durable assistant row
		// skips parking (a request row must never strand against a missing
		// batch) and the batch dispatches inline, fail-closed.
		//
		// Durable means BOTH: a store exists, and the write to it did not
		// fail. PersistMessage returns nil when no store is configured, so
		// assistantPersisted alone reports success for a batch that was never
		// written anywhere — exactly the stranding this gate exists to stop.
		if a.hitlPark != nil && assistantPersisted && a.memory.HasStore() {
			if parkErr := a.maybeParkBatch(ctx, session, llmResp, turnUsage, tools); parkErr != nil {
				return nil, parkErr
			}
		}

		// Execute tool calls with per-turn cap and deduplication.
		// MaxIterations limits how many tool calls are executed from a single
		// LLM response. Excess calls get "turn_limit_exceeded" error results.
		// Identical calls (same name + input) within a turn reuse the first result.
		//
		// The per-call body lives in dispatchOneCall (shared verbatim with
		// ResumeChat's parked-batch completion); batchState carries the
		// loop-level counters it reads and writes.
		maxPerTurn := a.config.MaxIterations
		if maxPerTurn <= 0 {
			maxPerTurn = 10 // default
		}
		batchIDCount := make(map[string]int, len(llmResp.ToolCalls))
		for _, c := range llmResp.ToolCalls {
			batchIDCount[c.ID]++
		}
		st := &batchState{
			span:               span,
			turnCount:          turnCount,
			batchLen:           len(llmResp.ToolCalls),
			maxPerTurn:         maxPerTurn,
			toolExecutionCount: &toolExecutionCount,
			allToolExecutions:  &allToolExecutions,
			tools:              &tools,
			recovery:           recovery,
			turnDedup:          make(map[string]*shuttle.Result),
			stepIndex:          thisStep,
			parkableTail:       a.hitlPark != nil && assistantPersisted && a.memory.HasStore(),
			batchIDCount:       batchIDCount,
		}

		a.dispatchBatch(ctx, session, llmResp.ToolCalls, st)

		// Drain buffered text_body sidecars from this batch AFTER every
		// tool_result is in place. Order within the batch preserved so a
		// multi-load turn (rare but possible) still stamps its bodies in
		// call order.
		for _, sidecar := range st.pendingSidecars {
			// Sidecars never advance the turn and hold no special status beyond
			// that (HLD §4.5).
			a.appendMessage(ctx, session, sidecar, false)
		}

		// Resource-await park (park_resource.go): calls held during dispatch
		// end the turn HERE, after every other call's row and sidecar landed.
		// It runs before the lesson lane so the park sees the batch tail
		// exactly as it did before lessons existed; a parked turn ends here
		// and re-queries the lesson partition on resume instead.
		if parkErr := a.maybeParkResourceBatch(ctx, session, st, llmResp); parkErr != nil {
			return nil, parkErr
		}

		// Error-triggered lesson recall: failures in this batch re-query the
		// lesson partition with the error text, so a lesson whose trigger is
		// the error itself (invisible to the conversation-start lane, which
		// matches task wording) lands right before the model's retry turn.
		// A batch that ended the turn (EndsTurnKey) has no retry: the model
		// is not asked again in this turn, so a lesson appended here would
		// reach no request of the turn and surface in the next one instead.
		if len(st.errTexts) > 0 && st.endedBy == "" {
			a.injectErrorLessons(ctx, session, st.errTexts)
		}

		// This step's batch finished dispatching inline (the common, non-crash
		// path), so the step is NORMALLY fully resolved and carries no further
		// replay value. A step that ended in an ExecutionGap or a parked HITL
		// batch never reaches this line (the loop returns/parks earlier), so
		// its events are correctly retained.
		//
		// "Normally" is the whole point: this line is also reached when the
		// MaxToolExecutions break above stopped the per-call loop partway
		// through the batch, so not every call got a row — and any of the
		// fail-open result/persist writes inside dispatchOneCall can have
		// silently failed. Whether the step is actually resolved is therefore
		// not knowable from here, which is why pruneStepIfResolved verifies
		// intent↔result pairing against the log itself before deleting
		// anything rather than trusting this call site. It also needs the
		// batch's rows to be durable: if the assistant message or a tool row
		// failed to persist, a resume after a crash reads a session without
		// them and must find this step's events to avoid re-running a call.
		a.pruneStepIfResolved(ctx, session.ID, thisStep, assistantPersisted && !st.rowNotPersisted)
		if st.endedBy != "" {
			// A tool that ends the turn hands the work on, and the work goes on
			// elsewhere: like a park, the other exit where work continues, the
			// turn runs no end-of-turn hygiene pass, which would treat its
			// live tasks as abandoned.
			meta := map[string]interface{}{
				"turns":           turnCount,
				"tool_executions": toolExecutionCount,
				"stop_reason":     llmResp.StopReason,
				"ended_by":        st.endedBy,
			}
			span.SetAttribute("conversation.turns", turnCount)
			span.SetAttribute("conversation.tool_executions", toolExecutionCount)
			span.SetAttribute("conversation.stop_reason", llmResp.StopReason)
			span.SetAttribute("conversation.ended_by", st.endedBy)
			return &Response{
				Content:        llmResp.Content,
				Usage:          llmResp.Usage,
				TurnUsage:      turnUsage,
				TurnLLMCalls:   turnCalls,
				ToolExecutions: allToolExecutions,
				Thinking:       llmResp.Thinking,
				Metadata:       meta,
			}, nil
		}
	}

	// If we hit max turns/executions, make one final LLM call to synthesize results
	// This ensures the agent provides meaningful output instead of a generic error message
	emitProgress(ctx, StageSynthesis, synthesisStageProgress, "Synthesizing tool execution results", "")
	resp, err := a.synthesizeFinalResponse(ctx, session, span, memoryNote, turnCount, toolExecutionCount, allToolExecutions, turnUsage, turnCalls, unbilled, &folds)
	if err == nil {
		unbilled = Usage{} // the final row carries it (synthesizeFinalResponse)
	}
	return resp, err
}

// batchState carries the loop-level state the per-call dispatch body reads
// and writes: whole-loop budgets and records by pointer, per-batch dedup,
// per-batch sidecar buffer, and the span/counters the body's events cite.
type batchState struct {
	span       *observability.Span
	turnCount  int
	batchLen   int
	maxPerTurn int

	toolExecutionCount *int
	allToolExecutions  *[]ToolExecution
	tools              *[]shuttle.Tool
	recovery           *recoveryOrchestrator
	// noProjection is set by the resume path when the parked batch carries
	// no record of the tools its provider call advertised. Calls then get no
	// projection on their context, so a script engine refuses to run
	// instead of trusting the resume-time set.
	noProjection bool

	turnToolCount   int
	turnDedup       map[string]*shuttle.Result
	pendingSidecars []Message
	// endedBy names a tool whose result ended the turn: the model is not
	// asked for anything more once it is in place.
	endedBy string

	stepIndex int // the execution-event-log step this batch's calls are recorded under
	// stepErr is set when stepIndex could not be resolved. No call may be
	// recorded under a guessed step, and an unrecorded call must not run, so
	// every dispatch fails its intent with this error.
	stepErr error

	// rowNotPersisted is set when a tool row for a call in this batch failed to
	// persist (appendMessage is fail-open). The step's events are then the
	// only durable record of that call, so the step must not be pruned.
	rowNotPersisted bool

	// errTexts: tool-error messages from this batch, buffered for the
	// error-triggered lesson lane (graph_memory_lessons.go). It rides on
	// batchState rather than the loop because dispatchOneCall — which fills
	// it — is shared with ResumeChat's parked-batch completion.
	errTexts []string

	// Resource-await park (park_resource.go). parkableTail mirrors the
	// pre-scan's durability gate and is set ONLY by the conversation loop —
	// the resume path leaves it false, so completions never nest a resource
	// park. batchIDCount guards descriptor bindability; awaitHeld carries the
	// calls whose rows are withheld for maybeParkResourceBatch.
	parkableTail bool
	batchIDCount map[string]int
	awaitHeld    []heldAwait

	// barrierReason is set by dispatchBatch (flag on) for a call it dispatches
	// alone; prepareCall records it on that call's tool span. Empty adds no
	// dispatch attributes.
	barrierReason string
}

// addHygieneMeta surfaces an end-of-turn hygiene outcome in a response's
// metadata; a nil outcome adds nothing.
func addHygieneMeta(meta map[string]interface{}, o *hygiene.EnforcementOutcome) {
	if o == nil {
		return
	}
	meta["hygiene_policy"] = o.Policy.String()
	meta["hygiene_violations_found"] = o.ViolationsFound
	meta["hygiene_by_kind"] = o.ViolationsByKind
	meta["hygiene_resolved"] = o.Resolved
	meta["hygiene_hitl_spawned"] = o.HITLSpawned
	if o.FallthroughReason != "" {
		meta["hygiene_fallthrough"] = o.FallthroughReason
	}
}

// endsTurnRecord is what is kept of a result record too large to store: the
// word that it ended the turn, when it did. A resumed turn reads that word
// from the stored row, so it must outlive the record it came in.
func endsTurnRecord(r *shuttle.Result) *shuttle.Result {
	if r == nil || r.Metadata == nil {
		return nil
	}
	if ends, _ := r.Metadata[EndsTurnKey].(bool); !ends {
		return nil
	}
	return &shuttle.Result{Success: r.Success, Metadata: map[string]interface{}{EndsTurnKey: true}}
}

// turnOrigin is the origin of turn t: the one its first row carries, or ""
// when the session holds no row of the turn.
func turnOrigin(session *Session, t int64) types.SessionContext {
	for _, m := range rawSessionMessages(session) {
		if m.Turn == t {
			return m.SessionContext
		}
	}
	return ""
}

// errTurnUndone is why a parked request is closed by a rewind.
var errTurnUndone = errors.New("the turn that raised this request was undone")

// retireUndoneParks closes the session's pending parked requests after a
// rewind removed the turn that raised them: the request is closed, its parked
// handles are released and its task is settled, as for any parked turn that
// can no longer be resumed. Approvals already given for the turns that remain
// are not touched.
func (a *Agent) retireUndoneParks(ctx context.Context, sessionID string) {
	if a.hitlPark == nil {
		return
	}
	reqs, err := a.hitlPark.store.ListBySession(ctx, sessionID)
	if err != nil {
		zap.L().Error("rewind: listing the session's requests failed; a parked request of an undone turn may still hold the session",
			zap.String("session_id", sessionID), zap.Error(err))
		return
	}
	for _, r := range reqs {
		if r == nil || r.RequestType != "parked" || r.Status != "pending" {
			continue
		}
		a.abandonParkedRequest(ctx, r, errTurnUndone)
	}
}

// EndsTurnKey is the result metadata a tool sets to end the turn it ran in.
// The turn's reply is then the words the model said alongside the call, which
// may be none, and nothing is generated after it: for a tool that hands
// something off, where anything said afterwards would be said to nobody.
const EndsTurnKey = "end_turn"

// dispatchOneCall runs one call of a tool batch through the full per-call
// ceremony — caps, dedup, progress emits, spans, execution with
// self-correction, recovery, persistence, failure tracking, the tool row,
// and sidecar buffering. The body is the conversation loop's original batch
// body, moved verbatim; ResumeChat's parked-batch completion calls the same
// function so the two paths cannot drift.
//
// The ceremony is three phases: prepareCall (caps, dedup, counters, progress,
// span), runCall (the tool execution itself) and settleCall (everything that
// touches session-shared state). prepareCall and settleCall must stay
// sequential and in call order; runCall may overlap other calls only if the
// caller knows those calls are independent (see runTool).
func (a *Agent) dispatchOneCall(ctx Context, session *Session, toolCall ToolCall, i int, st *batchState) {
	pc, finished := a.prepareCall(ctx, session, toolCall, i, st)
	if finished {
		return
	}
	var result *shuttle.Result
	var err error
	if pc.intentErr == nil {
		result, err = a.runCall(ctx, pc, session.ID)
	}
	a.settleCall(ctx, session, pc, st, result, err)
}

// preparedCall is one call that passed the per-turn cap and dedup checks: the
// call, its batch index, its dedup key, and the open tool span that settleCall
// ends. intentErr is set when the call's intent could not be recorded; the
// call must then not run, and settleCall commits its error row.
type preparedCall struct {
	call      ToolCall
	index     int
	dedupKey  string
	toolSpan  *observability.Span
	intentErr error
	// projection is the advertised tool set runCall attaches to the call's
	// context; noProjection means attach none (a resumed batch with no
	// recorded projection), so a script engine fails closed.
	projection   []shuttle.Tool
	noProjection bool
}

// prepareCall is the sequential front half of dispatchOneCall: the per-turn
// cap row, the dedup replay row, the two counter increments, the
// contact_human / implicit-task / tool-started-progress block, the tool span
// and the intent record. finished is true when the call needs nothing more:
// a row was already committed (cap or dedup), or the session lease is lost
// (no row); pc is then nil and the caller must not run the call. Otherwise
// the caller runs pc unless pc.intentErr is set, then settles it.
func (a *Agent) prepareCall(ctx Context, session *Session, toolCall ToolCall, i int, st *batchState) (pc *preparedCall, finished bool) {
	span := st.span

	// After the session lease is lost, another process may be dispatching
	// this batch, so this one must not start the call. Returning before the
	// intent and the tool row leaves the call "never attempted", which is how
	// the new holder's resume will see it.
	if sessionLeaseLost(ctx) != nil {
		return nil, true
	}

	// Per-turn cap: skip remaining calls with an error result
	if st.turnToolCount >= st.maxPerTurn {
		a.appendMessage(ctx, session, Message{
			Role:      "tool",
			Content:   fmt.Sprintf("turn_limit_exceeded — per-turn tool call limit (%d) reached. Synthesize a response from the results you have.", st.maxPerTurn),
			ToolUseID: toolCall.ID,
			ToolResult: &shuttle.Result{
				Success: false,
				Error: &shuttle.Error{
					Code:    "turn_limit_exceeded",
					Message: fmt.Sprintf("per-turn tool call limit (%d) reached — call %d of %d skipped", st.maxPerTurn, i+1, st.batchLen),
				},
			},
			AgentID:   a.GetID(),
			Timestamp: time.Now(),
		}, false)
		*st.toolExecutionCount++
		return nil, true
	}

	// Deduplication: compute canonical key from tool name + sorted JSON input
	dedupKey := toolCall.Name + "|" + canonicalJSON(toolCall.Input)
	if cachedResult, ok := st.turnDedup[dedupKey]; ok {
		a.appendMessage(ctx, session, Message{
			Role:       "tool",
			Content:    a.formatToolResult(ctx, session.ID, toolCall.Name, cachedResult, nil) + "\n(deduplicated — reused result from identical call in this turn)",
			ToolUseID:  toolCall.ID,
			ToolResult: cachedResult,
			AgentID:    a.GetID(),
			Timestamp:  time.Now(),
		}, false)
		*st.allToolExecutions = append(*st.allToolExecutions, ToolExecution{
			ToolName: toolCall.Name,
			Input:    toolCall.Input,
			Result:   cachedResult,
		})
		*st.toolExecutionCount++
		st.turnToolCount++
		return nil, true
	}

	st.turnToolCount++
	*st.toolExecutionCount++

	// Check if this is a HITL request (contact_human tool)
	if toolCall.Name == "contact_human" {
		// Record this turn's task before the human is asked, on the trigger that
		// names what is happening. This is the NON-PARKED path — a registered
		// in-turn resolver answers inside the turn, so maybeParkBatch never ran
		// and its HUMAN_REQUEST emission never fired. Without this, a supported
		// HITL configuration never fires the default HUMAN_REQUEST trigger at
		// all, and a turn whose FIRST action asks a human records nothing — the
		// same first-action gap the park path had. No race with the TOOL_CALL
		// emission below: that is the other branch of this if, and the emitter
		// memoizes per turn regardless.
		a.maybeRecordImplicitTask(ctx, loomv1.ImplicitTaskTrigger_IMPLICIT_TASK_TRIGGER_HUMAN_REQUEST)

		// Extract HITL request details from tool input
		hitlInfo := extractHITLInfo(toolCall.Input)

		// Add instrumentation for HITL request
		span.AddEvent("hitl.request_detected", map[string]interface{}{
			"question":     hitlInfo.Question,
			"request_type": hitlInfo.RequestType,
			"priority":     hitlInfo.Priority,
			"timeout":      hitlInfo.Timeout.String(),
		})
		span.SetAttribute("hitl.active", true)
		span.SetAttribute("hitl.question", hitlInfo.Question)
		span.SetAttribute("hitl.request_type", hitlInfo.RequestType)
		span.SetAttribute("hitl.priority", hitlInfo.Priority)

		// Emit HITL-specific progress event
		emitProgressWithHITL(ctx, StageHumanInTheLoop, hitlStageProgress, "Waiting for human response", toolCall.Name, hitlInfo)
	} else {
		// Record this turn's task before the tool runs, so the tool's own
		// message rows are already attributable. Fixed rule, not a model
		// decision; a no-op after the first call in a turn.
		//
		// Stays on the non-HITL branch after #382 moved this body into
		// dispatchOneCall: a turn that parks at a human decision records its
		// task from the HUMAN_REQUEST trigger instead, so emitting here too
		// would race the two triggers for the same turn's first mint.
		a.maybeRecordImplicitTask(ctx, loomv1.ImplicitTaskTrigger_IMPLICIT_TASK_TRIGGER_TOOL_CALL)
		// Emit tool-started progress event
		emitToolStarted(ctx, toolProgress(*st.toolExecutionCount), toolCall)
	}

	// Execute tool with tracing — always created
	_, toolSpan := ctx.Tracer().StartSpan(ctx, "agent.tool_execution")
	toolSpan.SetAttribute("tool_name", toolCall.Name)
	if st.barrierReason != "" {
		toolSpan.SetAttribute("dispatch.parallel", false)
		toolSpan.SetAttribute("dispatch.barrier_reason", st.barrierReason)
	}

	intentErr := st.stepErr
	if intentErr == nil {
		intentErr = a.recordToolIntent(ctx, session.ID, st.stepIndex, i, toolCall)
	}
	// A failed intent is returned on the prepared call, not committed here: the
	// call must not run, and settleCall commits its error row so that a group
	// member's row still lands after the rows of the members before it.
	//
	// The call's context will record the tools this provider call advertised
	// (after recovery filtering), so a script engine never re-derives a wider
	// set. On resume st.tools is the requesting call's recorded projection,
	// narrowed by the resume-time set (completeParkedBatch); with no record
	// the call gets no projection and a script engine fails closed. Read here,
	// in the sequential front half, so a parallel group sees the same set.
	pc = &preparedCall{call: toolCall, index: i, dedupKey: dedupKey, toolSpan: toolSpan, intentErr: intentErr, noProjection: st.noProjection}
	if !st.noProjection && st.tools != nil {
		pc.projection = *st.tools
	}
	return pc, false
}

// settleUnrecordedCall commits the row of a call whose intent could not be
// recorded. Same treatment as an LLM-intent failure: the call never runs. The
// batch loop has no per-call error return, so this synthesizes a tool-result
// error like the turn_limit_exceeded path does, and the turn continues instead
// of the whole conversation loop failing on one event-log hiccup.
func (a *Agent) settleUnrecordedCall(ctx Context, session *Session, pc *preparedCall, st *batchState) {
	toolCall := pc.call
	result := &shuttle.Result{
		Success: false,
		Error:   &shuttle.Error{Code: "event_log_intent_failed", Message: pc.intentErr.Error()},
	}
	// Traced like any failed call, so the span is not read as a success.
	addToolExecutionEvent(st, pc, result, nil)
	endToolSpan(ctx, pc.toolSpan, result, nil)
	a.appendMessage(ctx, session, Message{
		Role:       "tool",
		Content:    fmt.Sprintf("event_log_intent_failed — could not durably record this call before executing it: %v. Not executed.", pc.intentErr),
		ToolUseID:  toolCall.ID,
		ToolResult: result,
		AgentID:    a.id,
		Timestamp:  time.Now(),
	}, false)
	*st.allToolExecutions = append(*st.allToolExecutions, ToolExecution{ToolName: toolCall.Name, Input: toolCall.Input, Error: pc.intentErr})
	// No *st.toolExecutionCount++ here: prepareCall already advanced the
	// counter before the intent check. A call that never ran must consume
	// exactly one unit of the MaxToolExecutions budget, not two.
}

// runCall is the execution middle of dispatchOneCall: the circuit breaker and
// the executor call, and nothing else. It must not touch the session, the
// batch state, the lease ledger, guardrails, the failure tracker, the dedup
// cache or the transcript — settleCall owns all of those. See runTool for the
// shared state executor.Execute can still reach.
func (a *Agent) runCall(ctx Context, pc *preparedCall, sessionID string) (*shuttle.Result, error) {
	callCtx := ctx
	if !pc.noProjection {
		callCtx = withAdvertisedProjection(ctx, pc.projection)
	}
	return a.runTool(callCtx, pc.call.Name, pc.call.Input, sessionID)
}

// settleCall is the sequential back half of dispatchOneCall: lease events and
// guardrails bookkeeping, tier-1 circuit-breaker recovery, the span events,
// ending the tool span, the resource-await hold, and the committed tool row.
// Calls must be settled in call order. A call whose intent was not recorded
// (pc.intentErr) was never run; it settles as its error row alone.
func (a *Agent) settleCall(ctx Context, session *Session, pc *preparedCall, st *batchState, result *shuttle.Result, err error) {
	if pc.intentErr != nil {
		a.settleUnrecordedCall(ctx, session, pc, st)
		return
	}
	span := st.span
	toolCall := pc.call
	i := pc.index
	toolSpan := pc.toolSpan

	a.settleExecution(ctx, session.ID, toolCall.Name, toolCall.Input, result, err)
	a.recordToolResult(ctx, session.ID, st.stepIndex, i, toolCall.ID, result, err)

	// Tier 1: if tool CB fired, disable tool and inject synthetic result.
	if err != nil && strings.Contains(err.Error(), "circuit breaker open") && st.recovery != nil {
		_, syntheticResult := st.recovery.recoverToolCB(ctx, toolCall.Name, st.tools)
		result = syntheticResult
		err = nil
	}

	addToolExecutionEvent(st, pc, result, err)

	// Add instrumentation for HITL completion
	if toolCall.Name == "contact_human" {
		if err != nil {
			span.AddEvent("hitl.request_failed", map[string]interface{}{
				"error": err.Error(),
			})
		} else if result != nil {
			// Extract response status from result
			status := "unknown"
			if result.Data != nil {
				if dataMap, ok := result.Data.(map[string]interface{}); ok {
					if s, ok := dataMap["status"].(string); ok {
						status = s
					}
				}
			}
			span.AddEvent("hitl.request_completed", map[string]interface{}{
				"status":            status,
				"execution_time_ms": result.ExecutionTimeMs,
			})
			span.SetAttribute("hitl.status", status)
		}
	}

	endToolSpan(ctx, toolSpan, result, err)

	// Resource-await hold (park_resource.go): a successful result asking to be
	// awaited is withheld from the transcript — no execution record, no tool
	// row — so the batch tail stays rowless for the park that follows the
	// batch loop. Every refusal path falls through to the normal commit.
	if a.maybeHoldForResourceAwait(ctx, session, toolCall, i, st, result, err) {
		return
	}

	a.commitToolRow(ctx, session, toolCall, st, result, err, toolSpan)
}

// addToolExecutionEvent records a settled call on the conversation loop span.
func addToolExecutionEvent(st *batchState, pc *preparedCall, result *shuttle.Result, err error) {
	toolEvent := map[string]interface{}{
		"turn":      st.turnCount,
		"tool_name": pc.call.Name,
		"success":   err == nil && (result == nil || result.Success),
		"index":     pc.index + 1,
		"total":     st.batchLen,
	}
	if err != nil {
		toolEvent["error"] = err.Error()
	} else if result != nil && !result.Success && result.Error != nil {
		toolEvent["error"] = result.Error.Message
	}
	if result != nil {
		toolEvent["execution_time_ms"] = result.ExecutionTimeMs
	}
	st.span.AddEvent("turn.tool_execution", toolEvent)
}

// endToolSpan records a settled call's outcome on its tool span and ends it.
func endToolSpan(ctx Context, toolSpan *observability.Span, result *shuttle.Result, err error) {
	if err != nil {
		toolSpan.RecordError(err)
	} else if result != nil && !result.Success && result.Error != nil {
		toolSpan.RecordError(fmt.Errorf("%s: %s", result.Error.Code, result.Error.Message))
		toolSpan.SetAttribute("error.code", result.Error.Code)
		toolSpan.SetAttribute("error.message", result.Error.Message)
	}
	toolSpan.SetAttribute("success", fmt.Sprintf("%t", err == nil && (result == nil || result.Success)))
	if result != nil {
		toolSpan.SetAttribute("execution_time_ms", fmt.Sprintf("%d", result.ExecutionTimeMs))
	}
	ctx.Tracer().EndSpan(toolSpan)
}

// commitToolRow is the commit tail of dispatchOneCall — execution record,
// dedup cache, persistence, failure tracking, the tool row, and sidecar
// buffering — extracted so the resource-await un-hold path (a park row that
// failed to persist) can commit a withheld result identically, just later.
// toolSpan may be nil on that deferred path; the span ended with the original
// dispatch.
func (a *Agent) commitToolRow(ctx Context, session *Session, toolCall ToolCall, st *batchState, result *shuttle.Result, err error, toolSpan *observability.Span) {
	span := st.span
	dedupKey := toolCall.Name + "|" + canonicalJSON(toolCall.Input)

	// Record execution
	execution := ToolExecution{
		ToolName:          toolCall.Name,
		Input:             toolCall.Input,
		Result:            result,
		Error:             err,
		AdmissionDecision: admissionDecisionOf(result),
	}
	*st.allToolExecutions = append(*st.allToolExecutions, execution)

	// Cache result for dedup (only cache successful results or tool errors —
	// not Go-level errors which may be transient).
	if result != nil {
		st.turnDedup[dedupKey] = result
	}

	// Emit tool-completed progress event
	emitToolCompleted(ctx, toolProgress(*st.toolExecutionCount), toolCall, result, err)

	// Persist tool execution
	if persistErr := a.memory.PersistToolExecution(ctx, session.ID, execution); persistErr != nil {
		// Log but don't fail
		if toolSpan != nil {
			toolSpan.RecordError(persistErr)
		}
	}

	// === FEATURE INTEGRATION: Consecutive Failure Tracking ===
	var escalationMsg string
	if failureTracker, ok := session.FailureTracker.(*consecutiveFailureTracker); ok && failureTracker != nil && session.SegmentedMem != nil {
		if err != nil {
			// Track failure
			errorType := extractErrorType(result)
			if errorType == "" && result != nil && result.Error != nil && result.Error.Message != "" {
				errorType = "execution_error"
			} else if errorType == "" {
				errorType = "unknown_error"
			}

			failureCount := failureTracker.record(toolCall.Name, toolCall.Input, errorType)
			escalationMsg = failureTracker.getEscalationMessage(failureCount, 2)

			if escalationMsg != "" {
				span.AddEvent("failure.escalated", map[string]interface{}{
					"tool":          toolCall.Name,
					"failure_count": failureCount,
				})
			}
		} else {
			// Clear failures on success
			failureTracker.clear(toolCall.Name, toolCall.Input)

			span.AddEvent("failure.cleared", map[string]interface{}{
				"tool": toolCall.Name,
			})
		}
	}

	// Format tool result with escalation if needed
	formattedResult := a.formatToolResult(ctx, session.ID, toolCall.Name, result, err)
	if escalationMsg != "" {
		formattedResult = formatToolResultWithEscalation(formattedResult, err, escalationMsg)
	}

	// Advisory note after repeated identical calls (the call itself already ran).
	// The note goes to the next provider call only, never into this row: a row
	// that carries it stops parsing as JSON or tabular data, and it would be
	// stored and replayed in later turns. A failed call gets no note; "failed"
	// is the same test the success metric below uses, since a tool-reported
	// failure arrives with err == nil.
	toolOK := err == nil && (result == nil || result.Success)
	if n, hint := st.recovery.noteToolCall(dedupKey); hint && toolOK {
		msg := a.getGuidanceMessage(ctx, "repeated_tool_call", map[string]interface{}{
			"count": strconv.Itoa(n), "tool_name": toolCall.Name,
		})
		st.recovery.setRepeatHint(strings.Join(strings.Fields(msg), " "))
		span.AddEvent("recovery.repeat_hint", map[string]interface{}{"tool_name": toolCall.Name, "count": n})
	}

	if result != nil && result.Metadata != nil {
		if ends, _ := result.Metadata[EndsTurnKey].(bool); ends {
			st.endedBy = toolCall.Name
		}
	}

	// Add tool result to conversation
	if _, persisted := a.appendMessage(ctx, session, Message{
		Role:       "tool",
		Content:    formattedResult,
		ToolUseID:  toolCall.ID, // Store ID for Bedrock/Anthropic format conversion
		ToolResult: result,
		AgentID:    a.GetID(), // Track which agent executed this tool
		Timestamp:  time.Now(),
	}, false); !persisted {
		st.rowNotPersisted = true
	}

	// Mining ledger (graph_memory_lessons.go): record the execution now,
	// before compilation can evict this turn.
	a.recordToolLedger(session.ID, toolCall, result)

	// Collect failure text for error-triggered lesson recall (injected AFTER
	// the whole batch — never between a tool_use and its tool_result).
	if result != nil && result.Error != nil && result.Error.Message != "" {
		st.errTexts = append(st.errTexts, result.Error.Message)
	}

	// If the tool signaled a text_body sidecar (e.g. manage_skills(load)
	// — the skill body belongs under the user-instruction slot, not the
	// tool-result data slot), BUFFER it. Sidecars from an entire tool
	// batch are appended AFTER every tool_result in the batch, so
	// tool_use↔tool_result adjacency is preserved (Anthropic pairing).
	if result != nil && result.Metadata != nil {
		if textBody, ok := result.Metadata["text_body"].(string); ok && textBody != "" {
			st.pendingSidecars = append(st.pendingSidecars, Message{
				Role:      roleSkillBody,
				Content:   textBody,
				AgentID:   a.GetID(),
				Timestamp: time.Now(),
			})
		}
	}

	// === AUTOMATIC GRAPH MEMORY EXTRACTION ===
	// After each tool execution, check if we should extract graph memories.
	// Skip when the tool IS graph_memory — explicit use is higher quality.
	if a.enableGraphMemoryExtraction && toolCall.Name != "graph_memory" {
		a.graphToolExecutionsSinceExtraction++
		if a.graphToolExecutionsSinceExtraction >= a.graphExtractionCadence {
			a.graphExtractionWG.Add(1)
			go func() {
				defer a.graphExtractionWG.Done()
				a.extractGraphMemoryAsync(ctx, session.ID)
			}()
			a.graphToolExecutionsSinceExtraction = 0
		}
	}
}

// synthesizeFinalResponse makes the final tool-free LLM call after the
// conversation loop exhausts its turn/execution budget, so the agent yields
// meaningful output instead of a generic limit error. runConversationLoop
// calls it with the loop's open span, which gets the events of this send, and
// with unbilled: what the loop's calls cost that no row holds yet (a fold call
// on the last pass). The returned Response holds it (rowUsage), so the final
// row holds it, on the synthesis fallback too; Usage stays the synthesis
// call's own. folds is the turn's notice: a relief pass of this send that
// sheds is counted in it and announced (foldNotice.announce); nil skips that.
func (a *Agent) synthesizeFinalResponse(ctx Context, session *Session, span *observability.Span, memoryNote string, turnCount, toolExecutionCount int, allToolExecutions []ToolExecution, turnUsage Usage, turnCalls int, unbilled Usage, folds *foldNotice) (*Response, error) {
	// Add a synthesis request to the conversation
	// Include explicit format instructions since they may have been compressed in context
	synthesisPrompt := "You must provide your final answer NOW with whatever information you have gathered so far. Summarize your findings: what actions were taken, what results were produced, and any remaining steps the user would need to complete manually. Be concise and actionable. You MUST respond with text — do not return an empty response."
	a.appendMessage(ctx, session, Message{
		Role:      roleSynthesisPrompt,
		Content:   synthesisPrompt,
		AgentID:   a.GetID(), // Track which agent created this synthesis request
		Timestamp: time.Now(),
	}, false)

	// Make final LLM call WITHOUT tools to force synthesis. It reaches here
	// exactly when the loop ran out of budget — the turn is at its largest —
	// so it gets the same handling as a loop send: advertise no tool bytes
	// (this call carries none), and on a provider refusal shed and resend once.
	segMem, _ := session.SegmentedMem.(*SegmentedMemory)
	if segMem != nil {
		a.setAdvertisedTools(segMem, nil)
		segMem.SetTransientTail(TurnReminder{Kind: ReminderGraphMemory, Text: memoryNote})
	}
	// The loop ends here when the last step used up the tool budget, so this
	// send can carry that step's results: the same check as a loop send.
	a.fitStepToWindow(ctx, session, "step_results_too_large_at_synthesis", 0, span, turnCount)
	// The recall note was pinned by the loop's first call; pinning again is a
	// no-op then, and pins it here when the loop never sent it.
	synthesisMessages := func() []Message {
		if segMem != nil {
			segMem.PinTurnNotes(TurnReminder{Kind: ReminderGraphMemory, Text: memoryNote})
			return session.GetMessages()
		}
		return withSystemReminder(session.GetMessages(), memoryNote)
	}
	sendSynthesis := func() (*LLMResponse, error) {
		msgs := synthesisMessages()
		return a.chatWithRetry(a.foldedTurnCtx(ctx, session, msgs, span), msgs, nil)
	}
	finalResp, err := sendSynthesis()
	// With the automatic fold off there is no relief pass here either: the
	// refusal falls through to the guidance message below.
	if err != nil && errors.Is(err, llm.ErrContextTooLong) && segMem != nil && a.autoFoldOff() {
		zap.L().Warn("context too long at synthesis: the automatic fold is off, no relief pass",
			zap.String("session_id", session.ID))
		// The same event the loop adds when it skips its relief pass.
		if span != nil {
			span.AddEvent("turn.relief_skipped", map[string]interface{}{"turn": turnCount, "reason": "auto_fold_disabled", "at": "synthesis"})
		}
	}
	if err != nil && errors.Is(err, llm.ErrContextTooLong) && segMem != nil && !a.autoFoldOff() {
		beforeRelief := segMem.estimate()
		shed, estimate, target := segMem.ReleasePressure(ctx, pressureRecoveryPenalty)
		zap.L().Info("context too long at synthesis: relief pass complete, resending once",
			zap.String("session_id", session.ID),
			zap.Int("estimate_tokens", estimate),
			zap.Int("target_tokens", target))
		// A relief pass that shed committed a fold: the turn's notice counts
		// it and the host is told, at the synthesis stage's own figure.
		if shed && folds != nil {
			if span != nil {
				span.AddEvent("fold.relief_applied", map[string]interface{}{"turn": turnCount, "before_tokens": beforeRelief, "estimate_tokens": estimate, "at": "synthesis"})
			}
			folds.armed(beforeRelief)
			folds.announce(ctx, synthesisStageProgress, estimate)
		}
		finalResp, err = sendSynthesis()
	}
	if err == nil {
		a.observePromptUsage(session, finalResp.Usage)
	}
	if err != nil {
		// Only fall back to guidance message if synthesis fails
		maxTurnsMessage := a.getGuidanceMessage(ctx, "max_turns_reached", nil)
		return &Response{
			Content:        maxTurnsMessage,
			Usage:          Usage{},
			unbilled:       unbilled,  // no call answered; the row still carries what the loop's calls cost
			TurnUsage:      turnUsage, // the loop's calls were still billed
			TurnLLMCalls:   turnCalls,
			ToolExecutions: allToolExecutions,
			Metadata: map[string]interface{}{
				"turns":           turnCount,
				"tool_executions": toolExecutionCount,
				"max_turns_hit":   turnCount >= a.config.MaxTurns,
				"max_exec_hit":    toolExecutionCount >= a.config.MaxToolExecutions,
				"synthesis_error": err.Error(),
			},
		}, nil
	}

	// Return synthesized response — fall back to a brief summary if LLM returned empty
	content := finalResp.Content
	if strings.TrimSpace(content) == "" {
		content = fmt.Sprintf("Completed %d tool executions across %d turns.", toolExecutionCount, turnCount)
	}

	addUsage(&turnUsage, finalResp.Usage)
	turnCalls++
	return &Response{
		Content:        content,
		Usage:          finalResp.Usage,
		unbilled:       unbilled,
		TurnUsage:      turnUsage,
		TurnLLMCalls:   turnCalls,
		ToolExecutions: allToolExecutions,
		Thinking:       finalResp.Thinking,
		Metadata: map[string]interface{}{
			"turns":           turnCount + 1, // Include synthesis turn
			"tool_executions": toolExecutionCount,
			"max_turns_hit":   turnCount >= a.config.MaxTurns,
			"max_exec_hit":    toolExecutionCount >= a.config.MaxToolExecutions,
			"synthesized":     true,
			"stop_reason":     finalResp.StopReason,
		},
	}, nil
}

// advertisedToolsBytes measures the serialized bytes of the advertised tool
// schemas as they ride the provider tools parameter (name + description +
// input schema JSON).
// advertisedToolsDigest is a digest of the advertised tool schemas in the
// order they are sent: what a settled thinking block's fingerprint is bound
// to besides the model and the messages (SetRequestIdentity).
func advertisedToolsDigest(tools []shuttle.Tool) [sha256.Size]byte {
	h := sha256.New()
	for _, t := range tools {
		writeField(h, t.Name())
		writeField(h, t.Description())
		schema := ""
		if s := t.InputSchema(); s != nil {
			if b, err := json.Marshal(s); err == nil {
				schema = string(b)
			}
		}
		writeField(h, schema)
	}
	var sum [sha256.Size]byte
	h.Sum(sum[:0])
	return sum
}

// setAdvertisedTools records the tools a provider call sends on the session's
// segmented memory: their schema bytes for the relief estimate, and with the
// model ID the request identity settled thinking is bound to.
func (a *Agent) setAdvertisedTools(segMem *SegmentedMemory, tools []shuttle.Tool) {
	segMem.SetAdvertisedToolsBytes(advertisedToolsBytes(tools))
	model := ""
	if client := a.currentLLM(); client != nil {
		model = client.Model()
	}
	if segMem.SetRequestIdentity(model, advertisedToolsDigest(tools)) {
		zap.L().Info("the tool list or the model changed between two calls of a turn; dropped the turn's thinking blocks before sending",
			zap.String("model", model),
			zap.Int("tools", len(tools)))
	}
}

func advertisedToolsBytes(tools []shuttle.Tool) int {
	bytes := 0
	for _, t := range tools {
		bytes += len(t.Name()) + len(t.Description())
		if schema := t.InputSchema(); schema != nil {
			if b, err := json.Marshal(schema); err == nil {
				bytes += len(b)
			}
		}
	}
	return bytes
}

// autoFoldOff reports whether this agent's Config turns the automatic fold off
// (Config.DisableAutoFold; memory_compression.disable_auto_fold for a registry
// agent). The conversation loop asks it where the in-loop fold would arm and
// where a provider refusal would run the relief pass, and
// synthesizeFinalResponse asks it for its own relief pass. Nothing else reads
// the switch: fitStepToWindow, CompactSession and the session load do not.
func (a *Agent) autoFoldOff() bool {
	return a.config != nil && a.config.DisableAutoFold
}

// foldedTurnCtx returns the context for one provider call of the conversation
// loop or of the synthesis send. It is ctx, except in a turn that a fold has
// rewritten: a committed fold drops the thinking blocks of the rows it keeps
// (SegmentedMemory.dropThinkingLocked), so the turn in flight then sends a
// tool-calling assistant message with no block. The enabled+budget thinking
// form refuses that message while thinking is on, which would end the turn
// on the first send after the fold. Such a send goes out with thinking off
// (llm.ContextSuppressThinking, which only that form reads, as a thinking
// field or as the gateway's reasoning object for the same models; an adaptive
// model accepts the message and keeps thinking). The next turn has thinking on
// again. This is the same answer providerCtx gives a turn rebuilt from the
// store; the trigger here is the fold, not a resume. A tool list or model
// that changed between two calls of the turn drops the turn's blocks the same
// way (SegmentedMemory.SetRequestIdentity), as does a provider's refusal of a
// block (SegmentedMemory.DropThinking), and such a turn is sent the same way.
// Each marked send is recorded on span (the loop span, which the synthesis
// send also gets) as llm.thinking_suppressed with the reason the blocks went
// ("fold", "tools_or_model_changed" or "provider_refusal"), the thinking form the client
// sends ("form") and whether the mark turned thinking off ("thinking_off"),
// and in a debug log, so a trace that shows thinking stop in the middle of a
// turn says why.
func (a *Agent) foldedTurnCtx(ctx Context, session *Session, messages []Message, span *observability.Span) Context {
	segMem, ok := session.SegmentedMem.(*SegmentedMemory)
	if !ok || segMem == nil || !segMem.FoldedThisTurn() || !rebuiltToolTurn(messages) {
		return ctx
	}
	reason := segMem.ThinkingDropReason()
	zap.L().Debug("thinking is off for this send: the turn's thinking blocks were dropped",
		zap.String("session_id", session.ID),
		zap.String("reason", reason))
	if span != nil {
		// The client says what it sends (types.ThinkingSuppressionReporter):
		// "form" is the thinking field or reasoning object of the unmarked
		// request, as its builder writes it, and thinking_off is true only
		// when the mark removes an enabled+budget field or a reasoning
		// object. Both come from the one client
		// read here, so a SetLLMProvider in between cannot mix two clients
		// in one event. A provider that does not report (Gemini, Ollama,
		// Mistral and others never read the mark) is recorded as form
		// "unknown" with thinking_off false.
		a.mu.RLock()
		client := a.llm
		a.mu.RUnlock()
		form, off := types.ThinkingFormUnknown, false
		if r, ok := client.(types.ThinkingSuppressionReporter); ok {
			form, off = r.ThinkingForm(), r.ThinkingOffWhenSuppressed()
		}
		span.AddEvent("llm.thinking_suppressed", map[string]interface{}{
			"reason":       reason,
			"form":         form,
			"thinking_off": off,
		})
	}
	if ac, ok := ctx.(*agentContext); ok {
		off := *ac
		off.Context = llm.ContextSuppressThinking(ac.Context)
		return &off
	}
	return thinkingOffContext{Context: ctx, values: llm.ContextSuppressThinking(ctx)}
}

// thinkingOffContext is a Context whose values come from values: the same
// session, tracer, progress callback, deadline and cancellation as the Context
// it wraps, with the thinking-suppression mark added. foldedTurnCtx uses it
// for a Context implementation it cannot copy.
type thinkingOffContext struct {
	Context
	values context.Context
}

// Value returns the value for key from the marked context, so the provider
// clients see the suppression mark and every value of the wrapped Context.
func (c thinkingOffContext) Value(key any) any { return c.values.Value(key) }

// wireMaxTokens is the max_tokens the agent's client sends, which
// fitStepToWindow reserves. The client in use is asked first
// (types.MaxTokensReporter): an agent on a provider pool entry, and an
// agent after a runtime model switch (SetLLMProvider), run on a client that
// was not built from the agent's config, so Config.MaxTokens is not that
// client's figure. Reserving less than the client sends lets through a step
// the provider then refuses, which ends the turn on a provider that does not
// label the refusal. A client that does not report (an embedder's own
// provider) leaves Config.MaxTokens. Returns 0 when neither states one.
// fitStepToWindow passes the client it read, so one send's figures all
// come from one client.
func (a *Agent) wireMaxTokens(client LLMProvider) int {
	if r, ok := client.(types.MaxTokensReporter); ok {
		if n := r.MaxTokens(); n > 0 {
			return n
		}
	}
	return a.config.MaxTokens
}

// fitStepToWindow keeps the step in flight inside the provider's window.
// Overflow can come only from it: everything before it was in a send the
// provider accepted, each result is bounded at arrival, and the model sets how
// many there are. The send — with extraBytes for what it adds past memory — is
// counted (StepSendCount) against the provider's ceiling (ProviderPromptCeiling:
// the served window, else the listed one; max_context_tokens only when
// nothing lists the model), less the reply reservation; past it the results
// are replaced with the note named by noteKey, as on a refusal. Every provider
// is covered, whether or not it labels its refusal. Reports whether it
// replaced them.
// promptCeiling is the largest prompt the provider accepts for the client in
// use (ProviderPromptCeiling), with that client's provider and model. It is 0
// when no window is known: a model nothing lists, with no window configured,
// has no ceiling, because the memory's default window is loom's own figure
// and not the provider's.
//
// The reply reservation is the max_tokens the client sends: the provider
// accepts the prompt up to its window less that. The client in use states it
// (wireMaxTokens), else the builder's figure stands. When neither states
// one, it is the fold's reservation, the larger of the config's and the
// memory's. The client and its served window are read once: a runtime model
// switch must not give the caller one model's max_tokens and another's
// window.
func (a *Agent) promptCeiling(segMem *SegmentedMemory) (ceiling int, provider, model string) {
	a.mu.RLock()
	client := a.llm
	servedWindow := a.servedWindowLocked(client)
	a.mu.RUnlock()
	reserved := a.wireMaxTokens(client)
	if reserved <= 0 {
		reserved = a.config.ReservedOutputTokens
		if r := segMem.ReservedOutputTokens(); r > reserved {
			reserved = r
		}
	}
	if client != nil {
		provider, model = client.Name(), client.Model()
	}
	return ProviderPromptCeiling(provider, model, reserved, a.config.MaxContextTokens, servedWindow), provider, model
}

func (a *Agent) fitStepToWindow(ctx Context, session *Session, noteKey string, extraBytes int, span *observability.Span, turnCount int) bool {
	segMem, ok := session.SegmentedMem.(*SegmentedMemory)
	if !ok || segMem == nil {
		return false
	}
	n := segMem.InFlightResults()
	if n == 0 {
		return false
	}
	ceiling, provider, model := a.promptCeiling(segMem)
	count := segMem.StepSendCount(extraBytes, ceiling, unsampledStepCalibration(provider, model))
	if ceiling <= 0 || count <= ceiling {
		return false
	}
	replaced := segMem.ReplaceInFlightResults(ctx, a.getGuidanceMessage(ctx, noteKey, map[string]interface{}{"count": strconv.Itoa(n)}))
	zap.L().Warn("the step's results do not fit the provider's window; replaced with a note before the send",
		zap.String("session_id", session.ID),
		zap.Int("results", replaced),
		zap.Int("count_tokens", count),
		zap.Int("ceiling_tokens", ceiling))
	if span != nil {
		span.AddEvent("turn.step_results_replaced", map[string]interface{}{"turn": turnCount, "results": replaced, "before_send": true})
	}
	return true
}

// toolChangeNote is the behavior.tool_change_note text a send of ts carries
// after a turn's previous successful call advertised prev, and ts's names.
// The note is "" when the option is off or before the turn's first call (nil prev).
func (a *Agent) toolChangeNote(prev []string, ts []shuttle.Tool) (string, []string) {
	if a.config == nil || !a.config.ToolChangeNote {
		return "", nil
	}
	names := make([]string, 0, len(ts))
	for _, t := range ts {
		names = append(names, t.Name())
	}
	if prev == nil {
		return "", names
	}
	return toolDeltaNote(prev, names), names
}

// toolDeltaNote describes how the advertised tool names changed between two
// provider calls: "" when the sets match (order-insensitive), else the sorted
// added and removed names.
func toolDeltaNote(prev, cur []string) string {
	had := make(map[string]bool, len(prev))
	for _, n := range prev {
		had[n] = true
	}
	has := make(map[string]bool, len(cur))
	for _, n := range cur {
		has[n] = true
	}
	var added, removed []string
	for _, n := range cur {
		if !had[n] {
			added = append(added, n)
		}
	}
	for _, n := range prev {
		if !has[n] {
			removed = append(removed, n)
		}
	}
	if len(added) == 0 && len(removed) == 0 {
		return ""
	}
	sort.Strings(added)
	sort.Strings(removed)
	var parts []string
	if len(added) > 0 {
		parts = append(parts, "Tools added: "+toolNoteList(added)+".")
	}
	if len(removed) > 0 {
		parts = append(parts, "Tools removed: "+toolNoteList(removed)+".")
	}
	return strings.Join(parts, " ")
}

// toolNoteMaxNames bounds the names one side of the note lists, so a skill that
// brings up an MCP server with a hundred tools cannot make the note a hundred
// names long.
const toolNoteMaxNames = 10

// toolNoteList joins names, then counts the ones past toolNoteMaxNames.
func toolNoteList(names []string) string {
	if len(names) <= toolNoteMaxNames {
		return strings.Join(names, ", ")
	}
	return fmt.Sprintf("%s, and %d more", strings.Join(names[:toolNoteMaxNames], ", "), len(names)-toolNoteMaxNames)
}

// canonicalJSON serializes a map to a deterministic JSON string for deduplication.
// Go's encoding/json.Marshal sorts map keys, making the output canonical.
func canonicalJSON(input map[string]interface{}) string {
	b, err := json.Marshal(input)
	if err != nil {
		return fmt.Sprintf("%v", input) // fallback
	}
	return string(b)
}

// contextWithValue wraps a Context to add a key-value pair while preserving the Context interface.
type contextWithValue struct {
	Context
	key interface{}
	val interface{}
}

// Value returns the value associated with this context for key, or delegates to parent.
func (c *contextWithValue) Value(key interface{}) interface{} {
	if key == c.key {
		return c.val
	}
	return c.Context.Value(key)
}

// toolBreakerOpenError is the error runTool returns when the tool's circuit
// breaker rejected the call before it ran. The message is what recovery
// matches on; the type lets settleExecution skip the bookkeeping that only
// applies to an executed call.
type toolBreakerOpenError struct {
	tool  string
	cause error
}

func (e *toolBreakerOpenError) Error() string {
	return fmt.Sprintf("circuit breaker open for tool %s: %v", e.tool, e.cause)
}

func (e *toolBreakerOpenError) Unwrap() error { return e.cause }

// runTool executes one tool call: context wrapping plus the optional circuit
// breaker (failure isolation) and the executor call. It touches no session,
// batch-state, lease-ledger, guardrails, failure-tracker or transcript state.
// executor.Execute itself can still reach shared state: the admission
// approved-set (order-dependent: a render call followed by a gated call in
// one batch relies on the render being recorded first), dynamic tool
// registration, the shared-memory store, and a half-open breaker admits every
// concurrent request. A caller that runs calls concurrently must do so only
// for calls it knows are independent.
func (a *Agent) runTool(ctx Context, toolName string, input map[string]interface{}, sessionID string) (*shuttle.Result, error) {
	var result *shuttle.Result
	var err error

	// CRITICAL FIX: Add session_id and agent_id to context for tools that need it
	// Tools like recall_conversation, search_conversation, clear_recalled_context, and agent_management
	// expect session_id and agent_id to be available in context
	// Wrap the context to add both while preserving the Context interface
	ctxWithSession := &contextWithValue{
		Context: ctx,
		key:     "session_id",
		val:     sessionID,
	}
	ctxWithAgent := &contextWithValue{
		Context: ctxWithSession,
		key:     "agent_id",
		val:     a.config.Name,
	}

	// Execute with circuit breaker if enabled
	if a.circuitBreakers != nil {
		breaker := a.circuitBreakers.GetBreaker(a.executor.CanonicalToolName(toolName))
		cbErr := breaker.Execute(func() error {
			result, err = a.executor.Execute(ctxWithAgent, toolName, input)
			return err
		})

		// If circuit breaker itself failed (breaker open), return that error
		if cbErr != nil && err == nil {
			return nil, &toolBreakerOpenError{tool: toolName, cause: cbErr}
		}
	} else {
		// No circuit breaker - execute directly
		result, err = a.executor.Execute(ctxWithAgent, toolName, input)
	}

	return result, err
}

// settleExecution is the session-shared bookkeeping for an executed tool
// result: lease events and guardrails error tracking. It must run sequentially
// and in call order. A call the breaker rejected never ran, so it is skipped.
func (a *Agent) settleExecution(ctx Context, sessionID, toolName string, input map[string]interface{}, result *shuttle.Result, err error) {
	var breakerOpen *toolBreakerOpenError
	if errors.As(err, &breakerOpen) {
		return
	}

	// Backend-declared lease events ride the result's metadata: fold them
	// into the session's ledger and the turn's scheduler class. This is the
	// one seam every executed tool result passes through (the loop's dedup
	// path replays cached results without re-executing, so replayed events
	// are never double-applied).
	a.applyLeaseEvents(ctx, sessionID, result)

	// Decision layer shadow (plan Phase 1, site tool.failure_kind): classify
	// this result in the background and record it against what the Success
	// flag and InferErrorType say. Brake-only by design once live; today it
	// only records.
	a.shadowFailureKind(ctx, sessionID, toolName, input, result, err)

	// If execution succeeded and guardrails enabled, clear error record
	if err == nil && result != nil && result.Success && a.guardrails != nil {
		a.guardrails.ClearErrorRecord(sessionID)
	}

	// If execution failed and guardrails enabled, track error
	if (err != nil || (result != nil && !result.Success)) && a.guardrails != nil {
		errorAnalysis := a.analyzeError(result, err)
		query := ""
		if sql, ok := input["sql"].(string); ok {
			query = sql
		}
		_ = a.guardrails.HandleErrorWithAnalysis(ctx, sessionID, query, errorAnalysis)
	}
}

// analyzeError converts execution error into ErrorAnalysisInfo for self-correction.
func (a *Agent) analyzeError(result *shuttle.Result, err error) *fabric.ErrorAnalysisInfo {
	if err != nil {
		return &fabric.ErrorAnalysisInfo{
			ErrorType:   "execution_error",
			Summary:     err.Error(),
			Suggestions: []string{"Check tool input parameters", "Verify tool is properly configured"},
		}
	}

	if result == nil {
		return &fabric.ErrorAnalysisInfo{
			ErrorType:   "unknown_error",
			Summary:     "Tool execution returned nil result",
			Suggestions: []string{},
		}
	}

	if result.Error == nil {
		return &fabric.ErrorAnalysisInfo{
			ErrorType:   "unknown_error",
			Summary:     "Tool execution failed without error details",
			Suggestions: []string{},
		}
	}

	// Use result.Error for detailed analysis
	errorMsg := result.Error.Message
	errorCode := result.Error.Code

	// Backend should classify errors, but we provide a fallback
	errorType := fabric.InferErrorType(errorCode, errorMsg)

	return &fabric.ErrorAnalysisInfo{
		ErrorType:   errorType,
		Summary:     fmt.Sprintf("[%s] %s", errorCode, errorMsg),
		Suggestions: []string{}, // Backend-specific suggestions would go here
	}
}

// formatToolResult formats a tool execution result for inclusion in conversation.
// Uses the error submission channel pattern: stores full errors in SQLite and provides
// error references to the LLM, allowing the agent to fetch full details on demand.
// checkAndRegisterGraphMemoryTool implements progressive disclosure for the graph_memory tool.
// Registers the tool immediately if a graph memory store is configured and enabled.
//
// The graph memory SUBSYSTEM (store + extractor) runs whenever
// graphMemoryStore is non-nil and graphMemoryConfig.Enabled is true — the
// server can suppress the TOOL surface here without disabling the subsystem.
func (a *Agent) checkAndRegisterGraphMemoryTool() {
	if a.isBuiltinToolSuppressed("graph_memory") {
		return
	}
	if a.tools.IsRegistered("graph_memory") {
		return
	}
	if a.graphMemoryStore == nil {
		return
	}
	if a.graphMemoryConfig != nil && !a.graphMemoryConfig.Enabled {
		return
	}

	tool := shuttle.Tool(NewGraphMemoryTool(a.graphMemoryStore, a.graphMemoryKey()))
	a.tools.Register(tool)
}

// graphMemoryKey is the agent ID that keys graph memory reads and writes.
// GraphMemoryAgentID wins when set; otherwise the agent Name (unchanged behaviour).
func (a *Agent) graphMemoryKey() string {
	if a.config.GraphMemoryAgentID != "" {
		return a.config.GraphMemoryAgentID
	}
	return a.config.Name
}

// applyGatewayBudgetWindow sets config.MaxContextTokens, and the reply
// reservation that follows from it, for an agent whose LLM is the Vercel AI
// Gateway and whose llm.max_context_tokens is unset (gatewayBudgetLimits has
// the rule). NewAgent calls it once, before it hands the limits to memory.
// The window then reaches the fold (SegmentedMemory) and the graph-memory
// budget, as a configured max_context_tokens does.
//
// When it derives a window, it returns the rule that derives the same pair
// from the limits the Memory's owner set: NewAgent gives the rule to the
// Memory, and switchLimitsLocked returns it for a switch back to this model.
// It returns nil when it derives nothing.
//
// When the catalog has no entry for the model, it logs a warning that names
// the model and leaves the config alone, so the memory's default window
// applies as before. Construction never fails here.
func (a *Agent) applyGatewayBudgetWindow() func(ownerWindow, ownerReserved int) (window, reserved int) {
	if a.config.MaxContextTokens > 0 || a.llm == nil {
		return nil
	}
	// A memory manager handed in with its own window (WithMemory) is not given
	// a catalog window: it was set on purpose. (A config that sets only
	// reserved_output_tokens still reaches SetContextLimits(0, reserved) in
	// NewAgent, which resets the window to the default; that is unchanged from
	// before the gateway budget.)
	if a.memory != nil && a.memory.contextWindow() > 0 {
		return nil
	}
	provider, model := a.llm.Name(), a.llm.Model()
	var listed *loomv1.ModelInfo
	if llm.IsVercelAIGateway(provider) {
		listed = gatewayCatalogEntry(a.llm, provider, model)
	}
	served, maxTokens := a.config.MaxModelContextTokens, a.config.MaxTokens
	window, reserved, src := gatewayBudgetLimits(provider, model, listed, a.config.MaxContextTokens, a.config.ReservedOutputTokens, served, maxTokens)
	switch src {
	case budgetWindowServed, budgetWindowCatalog:
		// WithConfig keeps the pointer it is given, so the caller may share
		// this config with another agent. Write the derived pair to a copy
		// that only this agent holds.
		cfg := *a.config
		a.config = &cfg
		a.config.MaxContextTokens = window
		a.config.ReservedOutputTokens = reserved
		zap.L().Info("vercel-ai-gateway: context window resolved",
			zap.String("agent", a.config.Name),
			zap.String("model", model),
			zap.Int("max_context_tokens", window),
			zap.Int("reserved_output_tokens", a.config.ReservedOutputTokens),
			zap.String("source", string(src)))
		// The catalog entry, the served window and max_tokens are those of
		// this construction. The rule reads no agent state: the Memory
		// calls it under its lock.
		return func(ownerWindow, ownerReserved int) (int, int) {
			w, r, _ := gatewayBudgetLimits(provider, model, listed, ownerWindow, ownerReserved, served, maxTokens)
			return w, r
		}
	case budgetWindowCatalogMiss:
		zap.L().Warn("vercel-ai-gateway: the model catalog has no context window for the model; budgeting against the default window (set llm.max_context_tokens to the model's window)",
			zap.String("agent", a.config.Name),
			zap.String("model", model),
			zap.Int("default_window", defaultContextWindowTokens))
	}
	return nil
}

// graphMemoryTokenBudget returns the token budget for graph memory context injection.
// Follows the same pattern as SegmentedMemory's L1 budget.
func (a *Agent) graphMemoryTokenBudget() int {
	if a.graphMemoryConfig == nil {
		return 0
	}
	if a.graphMemoryConfig.MaxContextTokens > 0 {
		return int(a.graphMemoryConfig.MaxContextTokens)
	}
	pct := a.graphMemoryConfig.ContextBudgetPercent
	if pct == 0 {
		pct = 10 // default 10%
	}
	if a.config.MaxContextTokens > 0 {
		return a.config.MaxContextTokens * int(pct) / 100
	}
	// Default: 200K context → 10% = 20K tokens
	return 200000 * int(pct) / 100
}

// FlushGraphMemoryExtraction blocks until all in-flight async graph memory
// extractions have completed. Call this before querying graph memory to
// ensure recently ingested content has been fully extracted.
func (a *Agent) FlushGraphMemoryExtraction() {
	a.graphExtractionWG.Wait()
}

// withSystemReminder returns msgs with the non-empty notes appended as one
// trailing user message wrapped in <system-reminder> tags (a copy; msgs is
// not changed), or msgs itself when there are none.
//
// USER role, never system: providers and gateways fold system-role messages
// into the system prompt at the HEAD of the request (Anthropic's "system"
// field), where a note that changes with every request would invalidate
// every cached segment after it. A trailing user message stays in place,
// after the till-NOW breakpoint, outside every cached segment. The tag marks
// it as harness state, not a user ask.
func withSystemReminder(msgs []Message, notes ...string) []Message {
	content := systemReminderContent(notes...)
	if content == "" {
		return msgs
	}
	out := make([]Message, len(msgs), len(msgs)+1)
	copy(out, msgs)
	return append(out, Message{Role: "user", Content: content})
}

// IsSystemReminder reports whether m is a reminder message (withSystemReminder,
// PinTurnNotes) rather than something the user wrote. The compiled view of a
// session holds the current turn's pinned reminders until the next turn, so a
// reader that shows the conversation leaves these rows out.
func IsSystemReminder(m Message) bool {
	return m.Role == "user" && strings.HasPrefix(m.Content, "<system-reminder>\n")
}

// systemReminderContent is the content of the message withSystemReminder
// appends for notes, or "" when every note is empty.
func systemReminderContent(notes ...string) string {
	var parts []string
	for _, note := range notes {
		if note = strings.TrimSpace(note); note != "" {
			parts = append(parts, note)
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return "<system-reminder>\n" + strings.Join(parts, "\n\n") + "\n</system-reminder>"
}

// graphMemoryContextMarker opens the graph memory recall note.
const graphMemoryContextMarker = "[Graph Memory Context]"

// graphMemoryNote queries graph memory for the current topic and returns the
// relevant memories as a note for this turn's LLM calls, or "" when there are
// none. The note is never added to the stored session; it is pinned for the
// rest of the turn only (PinTurnNotes).
func (a *Agent) graphMemoryNote(ctx context.Context, session *types.Session) string {
	if a.graphMemoryStore == nil || a.graphMemoryConfig == nil || !a.graphMemoryConfig.Enabled {
		return ""
	}
	// The recall path had zero observability: every gate below returned
	// silently, which is how a fleet ran with recall dead and nobody knew
	// (az512h). One span, outcome always set.
	ctx, span := a.tracer.StartSpan(ctx, "graph_memory.recall")
	defer a.tracer.EndSpan(span)
	// Which memory partition this recall queries; differs from the agent name
	// when GraphMemoryAgentID is set.
	span.SetAttribute("graph_memory.agent_key", a.graphMemoryKey())
	outcome := "unknown"
	defer func() { span.SetAttribute("recall.outcome", outcome) }()

	// Wait for any in-flight extractions to finish before querying.
	// This ensures recently ingested content is available for recall.
	a.graphExtractionWG.Wait()

	budget := a.graphMemoryTokenBudget()
	if budget <= 0 {
		outcome = "no_budget"
		return ""
	}

	// Get the last user message.
	var userMessage string
	msgs := session.GetMessages()
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role == "user" && msgs[i].Content != "" && !IsSystemReminder(msgs[i]) {
			userMessage = msgs[i].Content
			break
		}
	}
	if userMessage == "" {
		outcome = "no_user_message"
		return ""
	}

	// Use LLM to distill the user message into a search query for memory recall.
	// "What was the first issue I had with my new car after its first service?"
	// becomes something like "first issue with new car after first service".
	searchQuery, querySource := a.extractSearchQuery(ctx, userMessage)
	// Provenance answers the question this whole path exists to answer: did
	// the LLM side-call actually run, or did every agent in the fleet fall
	// back to keywords because the token pipe was saturated?
	span.SetAttribute("recall.query_source", querySource)
	if searchQuery == "" {
		outcome = "no_query"
		return ""
	}
	if span.IsRecording() {
		span.SetAttribute("recall.query", truncatePreview(searchQuery))
	}

	// Gather candidate memories from multiple sources.
	seen := make(map[string]bool)
	var candidates []*memory.Memory

	// A store error must never masquerade as an honest miss. az512h could not
	// tell "nothing matched" from "every MATCH was a syntax error" because
	// both surfaced as zero candidates and no recorded error.
	storeFailed := false

	// Entity-scoped recall: search entities, get their neighborhoods.
	entities, err := a.graphMemoryStore.SearchEntities(ctx, a.graphMemoryKey(), searchQuery, 5)
	if err != nil {
		storeFailed = true
		span.RecordError(fmt.Errorf("graph memory recall: search entities: %w", err))
	}
	for _, e := range entities {
		recall, ctxErr := a.graphMemoryStore.ContextFor(ctx, memory.ContextForOpts{
			AgentID:    a.graphMemoryKey(),
			EntityName: e.Name,
			Topic:      searchQuery,
			MaxTokens:  budget,
		})
		if ctxErr != nil {
			storeFailed = true
			span.RecordError(fmt.Errorf("graph memory recall: context for entity %q: %w", e.Name, ctxErr))
			continue
		}
		if recall == nil {
			continue
		}
		for _, sm := range recall.Memories {
			if sm.Memory != nil && !seen[sm.Memory.ID] {
				seen[sm.Memory.ID] = true
				candidates = append(candidates, sm.Memory)
			}
		}
	}

	// Multi-hop recall via user entity: traverse 2 hops from the user node
	// to surface memories connected through shared relationships (e.g.,
	// user → ATTENDED → event_a, user → ATTENDED → event_b). This catches
	// facts that keyword search misses because they use different terms.
	candidates = append(candidates, a.multiHopRecall(ctx, seen, budget)...)

	// Unscoped recall: broad FTS5 search across all memories.
	memories, recallErr := a.graphMemoryStore.Recall(ctx, memory.RecallOpts{
		AgentID:   a.graphMemoryKey(),
		Query:     searchQuery,
		Limit:     50,
		MaxTokens: budget,
	})
	if recallErr != nil {
		storeFailed = true
		span.RecordError(fmt.Errorf("graph memory recall: unscoped recall: %w", recallErr))
	}
	for _, m := range memories {
		if !seen[m.ID] {
			seen[m.ID] = true
			candidates = append(candidates, m)
		}
	}

	// Recorded even when candidates were found, so a partial store failure is
	// visible instead of being hidden behind a successful injection.
	span.SetAttribute("recall.store_error", storeFailed)
	span.SetAttribute("recall.candidates", len(candidates))

	// Dedicated lesson lane (PR #357): verified working knowledge rides
	// regardless of the echo-memory ranking below. Fleet-shared only when
	// GraphMemoryConfig.fleet_lesson_sharing is opted in; private otherwise.
	// No probation here — nothing scores what a conversation-start injection
	// leads to, so a demoted lesson offered here would be cost without
	// evidence (see fleetLessons). Queried BEFORE the no-candidates return:
	// an agent that mostly does tool work can hold lessons and no ordinary
	// memory that matches, and its lessons must still reach the first request.
	lessons := a.fleetLessons(ctx, searchQuery, budget, false)
	span.SetAttribute("recall.lessons", len(lessons))
	if len(candidates) == 0 && len(lessons) == 0 {
		if storeFailed {
			// Distinct from no_candidates: the store failed, this is not a miss.
			outcome = "store_error"
		} else {
			outcome = "no_candidates"
		}
		return ""
	}

	// LLM re-rank: ask the LLM which candidates are actually relevant
	// (no candidates, no call — rerankMemories returns nil).
	relevant := a.rerankMemories(ctx, userMessage, candidates)
	if len(relevant) == 0 && len(lessons) == 0 {
		outcome = "rerank_none"
		return ""
	}
	// recall.injected is the total the block carries; the two breakdowns
	// split it the way lesson.injected / lesson.injected_verified /
	// lesson.injected_probation split the error-time lane.
	span.SetAttribute("recall.injected", len(relevant)+len(lessons))
	span.SetAttribute("recall.injected_memories", len(relevant))
	span.SetAttribute("recall.injected_lessons", len(lessons))

	var sb strings.Builder
	if len(lessons) > 0 {
		sb.WriteString(a.lessonPrompt(ctx, lessonPromptHeadingStart))
		sb.WriteString("\n")
		for _, m := range lessons {
			sb.WriteString("- ")
			sb.WriteString(m.Content)
			sb.WriteString("\n")
		}
		sb.WriteString("\n")
	}
	if len(relevant) > 0 {
		sb.WriteString("Relevant memories from past conversations:\n\n")
	}
	for _, m := range relevant {
		sb.WriteString("- ")
		if m.EventDate != "" {
			// Surface the absolute date first so the answering LLM can order
			// facts lexicographically without re-resolving relative phrases
			// embedded in content.
			sb.WriteString("[")
			sb.WriteString(m.EventDate)
			sb.WriteString("] ")
		}
		sb.WriteString(m.Content)
		sb.WriteString("\n")
	}

	outcome = "injected"
	return graphMemoryContextMarker + "\n" + strings.TrimRight(sb.String(), "\n")
}

// multiHopRecall finds the user entity and traverses 2 hops outward to collect
// memories from connected entities. This surfaces facts that keyword search misses —
// e.g., "days between Holi and St. Mary's mass" requires both events, which are
// connected through the user entity but use different vocabulary.
func (a *Agent) multiHopRecall(ctx context.Context, seen map[string]bool, budget int) []*memory.Memory {
	if a.graphMemoryStore == nil {
		return nil
	}

	agentID := a.graphMemoryKey()

	// Find the user entity (marked with is_user:true during extraction).
	userEntity := a.findUserEntity(ctx, agentID)
	if userEntity == nil {
		return nil
	}

	// Traverse 2 hops from the user entity in both directions.
	edges, err := a.graphMemoryStore.Neighbors(ctx, userEntity.ID, "", "both", 2)
	if err != nil || len(edges) == 0 {
		return nil
	}

	// Collect unique neighbor entity IDs (excluding user itself).
	neighborIDs := make(map[string]bool)
	for _, edge := range edges {
		if edge.SourceID != userEntity.ID {
			neighborIDs[edge.SourceID] = true
		}
		if edge.TargetID != userEntity.ID {
			neighborIDs[edge.TargetID] = true
		}
	}

	// Recall memories scoped to these neighbor entities.
	var entityIDs []string
	for id := range neighborIDs {
		entityIDs = append(entityIDs, id)
	}

	memories, err := a.graphMemoryStore.Recall(ctx, memory.RecallOpts{
		AgentID:   agentID,
		EntityIDs: entityIDs,
		Limit:     30,
		MaxTokens: budget,
	})
	if err != nil {
		return nil
	}

	var result []*memory.Memory
	for _, m := range memories {
		if !seen[m.ID] {
			seen[m.ID] = true
			result = append(result, m)
		}
	}

	return result
}

// findUserEntity locates the entity marked as the human user (is_user:true).
// Caches the result for the agent's lifetime to avoid repeated lookups.
func (a *Agent) findUserEntity(ctx context.Context, agentID string) *memory.Entity {
	// Check person entities for is_user property.
	entities, _, err := a.graphMemoryStore.ListEntities(ctx, agentID, "person", 20, 0)
	if err != nil {
		return nil
	}
	for _, e := range entities {
		if strings.Contains(e.PropertiesJSON, `"is_user":true`) ||
			strings.Contains(e.PropertiesJSON, `"is_user": true`) {
			return e
		}
	}
	return nil
}

// rerankMemories selects the most relevant memories for a user message from a
// pool of FTS5 candidates (site recall.rerank).
//
// With a live band, the decider answers first and, when the band says to act,
// its per-candidate relevance is the result and the generative rerank is
// skipped. Otherwise the existing LLM rerank decides and the decider's answer
// (already obtained on a live band, obtained in the background on a shadow
// band) is recorded against it as shadow rows.
func (a *Agent) rerankMemories(ctx context.Context, userMessage string, candidates []*memory.Memory) []*memory.Memory {
	sessionID := sessionIDFromContext(ctx)
	if kept, acted, req, out, notActed := a.liveRerank(ctx, sessionID, sites.SiteRecallRerank, userMessage, candidates); acted {
		// Live: nothing to compare against; the row records what was acted
		// on, with each candidate's provenance as its subject. Candidates
		// kept without acting on their answer are recorded as FALLBACK.
		a.recordDecisionAsync(ctx, sessionID, req, out, sites.RerankActedReferences(len(candidates), memorySubjects(candidates), notActed))
		return kept
	} else if req != nil {
		// Live band, but the decider did not clear it: the LLM decides and
		// the answer already in hand is recorded against it.
		kept := a.rerankMemoriesLLM(ctx, userMessage, candidates)
		a.recordDecisionAsync(ctx, sessionID, req, out,
			sites.RerankReferenceSubjects(len(candidates), keptIndexes(candidates, kept), sites.ReferenceSourceLLMRerank, memorySubjects(candidates)))
		return kept
	}
	kept := a.rerankMemoriesLLM(ctx, userMessage, candidates)
	if a.decisionRouter != nil && len(candidates) > 0 {
		a.shadowRerank(ctx, sessionID, sites.SiteRecallRerank, userMessage, candidates, kept, sites.ReferenceSourceLLMRerank)
	}
	return kept
}

// rerankMemoriesLLM is the generative rerank: a numbered candidate list and a
// "return only the numbers" instruction. Returns only the memories the LLM
// deems relevant; on any failure it returns every candidate.
func (a *Agent) rerankMemoriesLLM(ctx context.Context, userMessage string, candidates []*memory.Memory) []*memory.Memory {
	if len(candidates) == 0 {
		return nil
	}

	rerankCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()

	// Build numbered list of candidates.
	var sb strings.Builder
	sb.WriteString("User message:\n")
	if len(userMessage) > 500 {
		sb.WriteString(userMessage[:500])
	} else {
		sb.WriteString(userMessage)
	}
	sb.WriteString("\n\nCandidate memories:\n")
	for i, m := range candidates {
		sb.WriteString(fmt.Sprintf("%d. %s\n", i+1, m.Content))
	}
	sb.WriteString("\nReturn ONLY the numbers of memories that are relevant to the user's message, ")
	sb.WriteString("comma-separated. Example: 1,3,7\n")
	sb.WriteString("If none are relevant, return: none")

	llmProvider := a.compressorOrAgentLLM()

	resp, err := llmProvider.Chat(rerankCtx, []types.Message{
		{Role: "user", Content: sb.String()},
	}, nil)
	if err != nil {
		// On failure, return all candidates (no worse than before).
		return candidates
	}

	// Parse the response — extract numbers.
	response := strings.TrimSpace(resp.Content)
	if strings.EqualFold(response, "none") {
		return nil
	}

	var result []*memory.Memory
	for _, part := range strings.Split(response, ",") {
		part = strings.TrimSpace(part)
		var idx int
		if _, err := fmt.Sscanf(part, "%d", &idx); err == nil {
			if idx >= 1 && idx <= len(candidates) {
				result = append(result, candidates[idx-1])
			}
		}
	}

	if len(result) == 0 {
		// LLM returned something we couldn't parse — fall back to all candidates.
		return candidates
	}
	return result
}

// extractSearchQuery uses the LLM to distill a user message into a concise
// search query for memory recall. Returns a natural language query like
// "car GPS malfunction after March service" — not searchQuery, not the raw prompt.
//
// The second return value is the query's provenance: "llm" when the side-call
// answered, "keyword" when it errored or came back empty and the query came
// from keywordSearchQuery instead. It lands on the recall span so a trace can
// tell a starved side-call apart from a working one.
func (a *Agent) extractSearchQuery(ctx context.Context, userMessage string) (query, source string) {
	extractCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	prompt := fmt.Sprintf(
		"Distill this message into a concise search query for looking up relevant memories. "+
			"Return ONLY the search query, nothing else. Strip away instructions, "+
			"framing, and filler — just the core topic the user is asking about.\n\n"+
			"Message: %s\n\nSearch query:", userMessage)

	// Use compressor LLM if available (cheaper/faster), otherwise main LLM.
	llmProvider := a.compressorOrAgentLLM()

	resp, err := llmProvider.Chat(extractCtx, []types.Message{
		{Role: "user", Content: prompt},
	}, nil)
	if err != nil {
		// Under fleet load this side-call starves: az512h measured it timing
		// out for all 512 agents at a saturated token pipe, silently
		// disabling recall for the whole run. Degrade to a keyword query —
		// OR-joined content words are what the distillation would produce.
		return keywordSearchQuery(userMessage), "keyword"
	}

	query = strings.TrimSpace(resp.Content)
	if idx := strings.IndexByte(query, '\n'); idx > 0 {
		query = query[:idx]
	}
	if query == "" {
		return keywordSearchQuery(userMessage), "keyword"
	}
	return query, "llm"
}

// searchQueryStopwords are filler words dropped by keywordSearchQuery; what
// remains are the content words worth matching against memory.
//
// The list holds only words that carry no discriminating power on their own.
// Temporal and interrogative words are NOT filler here — "first", "when",
// "what", "which", "who", "why" are precisely what separates one remembered
// event from another ("the FIRST issue after the service"), and the exemplar
// query in extractSearchQuery's own doc comment leans on "first". Dropping
// them was throwing away the discriminator and keeping the noise. "call" and
// "only" went the same way: both are content words in the domains this recalls
// over (a tool call, the only failing run).
var searchQueryStopwords = map[string]bool{
	"the": true, "and": true, "for": true, "with": true, "from": true,
	"that": true, "this": true, "then": true, "them": true, "your": true,
	"you": true, "are": true, "was": true, "were": true, "have": true,
	"has": true, "had": true, "not": true, "but": true, "all": true,
	"any": true, "can": true, "will": true, "must": true, "should": true,
	"please": true, "also": true, "into": true, "onto": true, "each": true,
	"every": true, "how": true,
}

// minSearchTermRunes is the shortest token keywordSearchQuery keeps. It is 2,
// not 3, to match fts5Barewords in pkg/storage/sqlite: the store's sanitizer
// is the last filter every query passes through, so any threshold above its
// own only drops terms the store would have happily matched — two-character
// discriminators like "v2", "AI", "S3", "PE" or a table alias. Aligned, the
// two filters agree on what a term is; a term that survives here survives
// there. Short function words admitted by the lower floor are harmless: the
// store OR-joins the terms and BM25 ranks common words down.
const minSearchTermRunes = 2

// keywordSearchQuery is the LLM-free fallback for memory recall: the user
// message's distinct content words (lowercased barewords, minSearchTermRunes
// runes or longer, minus stopwords), capped at twelve. The store OR-joins and
// sanitizes them for FTS5, so this can never be a MATCH syntax error.
//
// The accepted rune set mirrors fts5Barewords, codepoints above 127 included:
// restricting it to ASCII would reduce a Cyrillic, Greek, or CJK message to an
// empty fallback query, which disables recall for exactly the conversations
// this fallback exists to keep alive.
func keywordSearchQuery(userMessage string) string {
	seen := make(map[string]bool)
	var words []string
	var cur strings.Builder
	runes := 0
	nonASCII := false
	flush := func() {
		w := cur.String()
		short := runes < minSearchTermRunes && !nonASCII
		cur.Reset()
		runes = 0
		nonASCII = false
		if len(words) >= 12 || short || searchQueryStopwords[w] || seen[w] {
			return
		}
		seen[w] = true
		words = append(words, w)
	}
	for _, r := range strings.ToLower(userMessage) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '_' || r > 127 {
			cur.WriteRune(r)
			runes++
			if r > 127 {
				nonASCII = true
			}
		} else {
			flush()
		}
		if len(words) >= 12 {
			break
		}
	}
	flush()
	return strings.Join(words, " ")
}

func (a *Agent) formatToolResult(ctx Context, sessionID string, toolName string, result *shuttle.Result, err error) string {
	// Arrival appends (HLD §1): the result enters the in-memory message WHOLE.
	// Nothing is examined, sized, flagged, or transformed at arrival — bounding
	// happens once, at persist (write rules §4), and large-result offload is a
	// pure render condition of ContextCompilation (§5.2), not an arrival event.
	_ = ctx
	_ = sessionID
	_ = toolName

	// An error result is a result that failed — same rule, no separate error
	// store (HLD §4.1).
	if err != nil {
		return fmt.Sprintf("Error: %v", err)
	}

	if !result.Success {
		if result.Error != nil {
			return fmt.Sprintf("Tool error: %s - %s", result.Error.Code, result.Error.Message)
		}
		return "Tool execution failed"
	}

	if result.Data != nil {
		// Render a string result verbatim; marshal a composite result as JSON.
		// A Go map must never be rendered with %v.
		switch v := result.Data.(type) {
		case string:
			return v
		default:
			if b, marshalErr := json.Marshal(v); marshalErr == nil {
				return string(b)
			}
			return fmt.Sprintf("[unserializable result: %v]", result.Data)
		}
	}

	return "Success"
}

// GetSession retrieves a session by ID.
func (a *Agent) GetSession(sessionID string) (*Session, bool) {
	return a.memory.GetSession(sessionID)
}

// ListSessions returns all active sessions.
func (a *Agent) ListSessions() []*Session {
	return a.memory.ListSessions()
}

// DeleteSession removes a session.
func (a *Agent) DeleteSession(sessionID string) {
	a.memory.DeleteSession(sessionID)
	// Drop the session's recorded approvals alongside its other per-session
	// state: the approved set is bounded by live sessions only because every
	// retirement path frees its buckets.
	if as := a.executor.ApprovedSet(); as != nil {
		as.ForgetSession(sessionID)
	}
	// Drop the session's advertised-tool ledger too, or it grows unbounded on a
	// long-running multi-session server. scopedToolNames is process-global (a
	// name is scoped once any session scopes it) and is intentionally not pruned.
	a.mu.Lock()
	delete(a.sessionToolLedger, sessionID)
	a.mu.Unlock()
	// Retire the session's resource leases: a leaked ledger entry on a
	// deleted session would pin RESOURCE_HOLDER priority forever.
	a.leases.forget(sessionID)
	// Drop the implicit emitter's per-session state — its cap counter, any
	// remaining per-turn memo, and its board entry. Like the approved set
	// above, those maps stay bounded by live sessions only because every
	// retirement path frees them. No nil guard: ForgetSession is
	// nil-receiver-safe, and a.implicitTasks is nil until a task manager is
	// wired.
	a.implicitTasks.ForgetSession(sessionID)
	// Drop the lesson miner's per-session state (ledger, history-coverage
	// marker, error-lane injection record) for the same reason.
	a.forgetLessonSession(sessionID)
	// Release the session's decision-layer budget accounting, which is
	// likewise bounded by live sessions only because retirement frees it.
	a.decisionRouter.ForgetSession(sessionID)
}

// StampSessionRunID binds a session to the loop run that created it. Idempotent:
// once set the value stays. Empty runID is a no-op. Errors are surfaced but the
// caller usually only warns — the accounting roll-up degrades to missing this
// session, and the walk itself is not affected.
func (a *Agent) StampSessionRunID(ctx context.Context, sessionID, runID string) error {
	store, ok := a.memory.GetStore().(RunAttribution)
	if !ok {
		return nil
	}
	return store.StampRunID(ctx, sessionID, runID)
}

// SessionExists reports whether this session has any history, in memory or in
// durable storage.
//
// GetSession answers only from the in-memory map, which is empty in a freshly
// built process. Callers that decide behaviour from "has this conversation
// happened before" — resuming a long-running workflow, choosing a first-entry
// prompt over a re-entry one — must consult storage too, or every cold start
// silently looks like a first entry.
func (a *Agent) SessionExists(ctx context.Context, sessionID string) (bool, error) {
	if _, ok := a.memory.GetSession(sessionID); ok {
		return true, nil
	}
	store := a.memory.GetStore()
	if store == nil {
		return false, nil
	}
	return store.SessionExists(ctx, sessionID)
}

// SessionHasUserTurnWithPrefix reports whether the session's live history holds
// a user message that starts with prefix.
//
// "Live" means not folded into the session summary: a message folded away is no
// longer in front of the model, so a caller asking "does this conversation
// still hold what I sent it" must not count it. Storage is the authority when
// there is one — its read already leaves folded rows out — so a freshly built
// process answers the same as the one that wrote the history. Without storage
// the in-memory session is all there is.
//
// Embedder API: no code in this repository calls it; it is kept for hosts that
// embed loom. TestSessionHasUserTurnWithPrefix_ReadsTheLiveHistory pins
// the contract.
func (a *Agent) SessionHasUserTurnWithPrefix(ctx context.Context, sessionID, prefix string) (bool, error) {
	var msgs []Message
	if store := a.memory.GetStore(); store != nil {
		loaded, err := store.LoadMessages(ctx, sessionID)
		if err != nil {
			return false, err
		}
		msgs = loaded
	} else if sess, ok := a.memory.GetSession(sessionID); ok {
		// The rows as appended, not the rendered context window: the window
		// puts each user turn's arrival time in front of its words, and the
		// prefix is the caller's words.
		msgs = rawSessionMessages(sess)
	}
	for _, m := range msgs {
		if m.Role == "user" && !m.Folded && strings.HasPrefix(m.Content, prefix) {
			return true, nil
		}
	}
	return false, nil
}

// ForkSession starts a new conversation that remembers everything another one
// has said, and leaves the other untouched.
//
// A seat that continues someone else's thinking — a lead planning from the
// design the architect just finished — is worth more warm than cold: it does not
// re-read what its parent already worked out, and it holds the reasons, not only
// the documents. The fork is a copy of the parent's messages under a new id, so
// the two diverge from the first turn after it and neither can see the other.
//
// What the parent's turns cost is the parent's: the copied rows carry no cost
// and no usage, or every roll-up that sums a run's messages would bill the same
// tokens twice.
//
// The fork starts from the context the parent works in, not from its raw
// history: folded rows stay folded and the parent's newest summary is the
// fork's. Unfolding them would hand the fork everything the parent had already
// put behind it, and its first call would be a fold.
//
// The fork records every fold of the parent as the parent did: after the rows
// of the turn that fold was made in, and with the rows that fold folded
// (planForkFolds). A rewind of the fork (RewindSession) then treats each
// copied summary as a rewind of the parent treats the original. It keeps a
// summary while the turn it was written in stays, and otherwise removes it
// and makes the rows it folded, which the rewind keeps, live again. A parent
// that folded more than once keeps its older summary, and the rows under it,
// through a rewind that removes only the newer one; so does the fork. A fold
// of the parent that records no turn is copied only when it is the parent's
// newest, and is recorded after the last copied row, so a rewind of the fork
// into the copied turns removes it. A summary recorded with no turn and no
// rows would outlast a rewind that removed the rows it stands for.
//
// The parent's rows and folds are read as they were at one moment
// (forkSource): a fold or a rewind of the parent during the read is read
// again, and a parent that keeps changing refuses the fork with
// ErrForkParentChanged.
//
// It is an error to fork onto an id that already has history; a fork happens
// once, on the turn that would otherwise mint. The target id is claimed in
// one statement (SessionRowCreator.CreateSessionIfAbsent, on loom's SQLite
// and Postgres stores), so of several forks onto one id at the same time
// exactly one copies the parent. The others get the same error as a fork
// onto an id that exists, and write nothing. A store without that operation
// is checked and then saved, which leaves a short window for two forks.
//
// A fork is whole or it is not there. On a store that offers
// AtomicSessionWriter (loom's SQLite and Postgres stores) the claim, the
// copied rows, the copied folds and the session's save are one transaction
// (writeFork). A copy that fails part way, a caller that gives up and a
// store that goes away all roll it back: no row is left, the id is free, and
// the same fork can be made again. Nothing has to be removed, so nothing is
// left when a removal would fail. Until the commit no other caller sees the
// fork, and a second fork onto the id waits for the first and is then
// refused or, when the first rolled back, makes the fork.
//
// A store without that operation gets the same writes one by one, and a
// copy that fails is removed with SessionStorage.DeleteSession
// (removeFailedFork). What that leaves is the store's matter: a store whose
// DeleteSession keeps the row keeps the id taken, and when the removal fails
// too the error says that a part of the fork may be left.
//
// And the fork's history is one a provider accepts: a tool call the parent
// has not answered yet (the parent's turn is running, or parked) is not
// copied without its result; see forkableHistory.
//
// Embedder API: in this repository only the state-machine engine calls it,
// for a seat a host gave a `fork:<agent>` run variable; a host may also call
// it directly. The tests in fork_session_test.go pin the contract.
func (a *Agent) ForkSession(ctx context.Context, fromID, toID string) error {
	store := a.memory.GetStore()
	if store == nil {
		return fmt.Errorf("session storage is not configured")
	}
	if exists, err := a.SessionExists(ctx, toID); err != nil {
		return err
	} else if exists {
		return fmt.Errorf("session %q already has history; a fork happens once", toID)
	}
	parent, err := store.LoadSession(ctx, fromID)
	if err != nil {
		return fmt.Errorf("load fork parent %q: %w", fromID, err)
	}
	if parent == nil {
		return fmt.Errorf("fork parent %q does not exist", fromID)
	}
	history, folds, err := forkSource(ctx, store, fromID)
	if err != nil {
		return err
	}

	now := time.Now()
	fork := &Session{
		ID:        toID,
		AgentID:   a.GetName(),
		UserID:    types.UserIDFromContext(ctx),
		Messages:  []Message{},
		Context:   map[string]interface{}{"forked_from": fromID},
		CreatedAt: now,
		UpdatedAt: now,
	}
	history = forkableHistory(history)

	if atomic, ok := store.(AtomicSessionWriter); ok {
		// One transaction: a failure at any write rolls back the claim and
		// every copied row, so there is nothing to remove afterwards.
		return atomic.WriteAtomically(ctx, func(ctx context.Context) error {
			_, err := writeFork(ctx, store, fork, fromID, history, folds)
			return err
		})
	}
	// The store cannot make the writes one unit. A copy that fails must not
	// leave a part of a conversation behind under the fork's id: a turn in
	// it would run on half a history. Only a row this call made is removed.
	claimed, err := writeFork(ctx, store, fork, fromID, history, folds)
	if err != nil && claimed {
		return a.removeFailedFork(ctx, store, fromID, toID, err)
	}
	return err
}

// writeFork makes the writes of a fork: it claims fork's id, copies history
// and folds (the parent's rows and fold records, from forkSource and
// forkableHistory) under it, and saves the session. ForkSession calls it
// inside AtomicSessionWriter.WriteAtomically when the store offers that, and
// directly otherwise. The first result reports whether this call made the
// fork's row: a caller outside a transaction removes the fork only then.
func writeFork(ctx context.Context, store SessionStorage, fork *Session, fromID string, history []Message, folds []FoldRecord) (bool, error) {
	toID := fork.ID
	// Claim the target in one statement. A check and a save are two steps:
	// two forks onto one id could both pass the check and both copy the
	// parent. CreateSessionIfAbsent inserts the row or does nothing, so
	// exactly one caller gets the id. The others are refused as a fork onto
	// an id that exists is, and they write nothing. A store without it (an
	// embedder's) keeps ForkSession's check and a save, and the window
	// between them.
	if creator, ok := store.(SessionRowCreator); ok {
		created, err := creator.CreateSessionIfAbsent(ctx, fork)
		if err != nil {
			return false, fmt.Errorf("create fork %q: %w", toID, err)
		}
		if !created {
			return false, fmt.Errorf("session %q already has history; a fork happens once", toID)
		}
	} else if err := store.SaveSession(ctx, fork); err != nil {
		return false, fmt.Errorf("create fork %q: %w", toID, err)
	}
	// From here the fork has a row, and the row is this call's own.

	// The store stamps a fold with the session's latest turn when the fold is
	// written, so each fold is written when the copy has reached the turn
	// the parent's fold was made in: after the last row of that turn, and not
	// before the last row it folds (planForkFolds). Until then the fork's
	// folded rows have no summary. Nothing reads the fork before ForkSession
	// returns, and a copy that fails is rolled back or removed whole.
	plan := planForkFolds(history, folds)
	forkIDs := make([]string, len(history))
	writeFolds := func(after int) error {
		for _, f := range plan[after] {
			seqs := make([]int64, 0, len(f.rows))
			for _, i := range f.rows {
				// The store stamped the copy's row id. The fold names its
				// rows by id, so a copy with no usable id cannot be recorded.
				seq, perr := strconv.ParseInt(forkIDs[i], 10, 64)
				if perr != nil {
					return fmt.Errorf("copy message %d of %q into fork: the store returned no row id for a folded row (%q)", i+1, fromID, forkIDs[i])
				}
				seqs = append(seqs, seq)
			}
			if err := store.FoldMessages(ctx, toID, seqs, f.n, f.text); err != nil {
				return fmt.Errorf("copy summary %d of %q into fork: %w", f.n, fromID, err)
			}
		}
		return nil
	}
	// A fold that no copied row belongs under stands alone, before the rows.
	if err := writeFolds(-1); err != nil {
		return true, err
	}
	var turn int64
	for i := range history {
		msg := history[i]
		turnStart := msg.Turn > turn
		turn = msg.Turn
		msg.ID = ""
		msg.CostUSD = 0
		msg.InputTokens, msg.OutputTokens = 0, 0
		msg.CacheReadTokens, msg.CacheCreateTokens = 0, 0
		msg.CacheCreate1hTokens, msg.CacheCreate5mTokens, msg.ThinkingTokens = 0, 0, 0
		if err := store.SaveMessage(ctx, toID, &msg, turnStart); err != nil {
			return true, fmt.Errorf("copy message %d of %q into fork: %w", i+1, fromID, err)
		}
		forkIDs[i] = msg.ID
		if err := writeFolds(i); err != nil {
			return true, err
		}
	}
	// The save a new session gets: it writes the claimed row again, with
	// what the store keeps beside the row (loom's stores: the session's
	// artifact metadata file, when the host enabled it). It is the last
	// write, so a copy that fails has put nothing beside the row; only a
	// commit that fails after it can leave that file without a session, and
	// the same fork made again writes it anew. On a store with a session row
	// creator the claim made the row; a store without one saved the session
	// to claim it and is not saved twice.
	if _, ok := store.(SessionRowCreator); ok {
		fork.UpdatedAt = time.Now()
		if err := store.SaveSession(ctx, fork); err != nil {
			return true, fmt.Errorf("save fork %q: %w", toID, err)
		}
	}
	return true, nil
}

// ErrForkParentChanged is the refusal of a fork whose parent was folded or
// rewound during every read of it (forkSource). Nothing was written; the
// fork can be made again.
var ErrForkParentChanged = errors.New("the fork's parent was folded or rewound while it was read")

// forkReadAttempts bounds how often forkSource reads a parent whose folds
// change while it is read. A fold or a rewind is one statement of one turn,
// so a second read almost always finds the parent at rest.
const forkReadAttempts = 3

// forkSource reads what ForkSession copies from its parent: the parent's
// rows and its folds, as they were at one moment.
//
// The rows and the folds are separate reads of the store, and the fork holds
// no lease on the parent: a fork of a parent whose turn is running is
// allowed (forkableHistory), and an agent may have no lease store. So the
// folds are read before and after the rows. A fold and a rewind each change
// the fold records and the rows in one transaction, and each changes the set
// of fold records (a fold adds a record, a rewind that changes folded rows
// removes one). When the two fold reads agree, no fold and no such rewind
// was committed between them, so the rows agree with the folds. When they
// differ, all three are read again, up to forkReadAttempts times; after that
// the fork is refused with ErrForkParentChanged. Without this, a fold or a
// rewind between the reads gave the fork a summary beside the rows it
// stands for, or folded rows with no summary. Not seen: a fold that is made
// and then undone by a rewind, both between the two fold reads.
//
// A row appended between the reads is not a difference: the fork copies the
// rows it read.
func forkSource(ctx context.Context, store SessionStorage, fromID string) ([]Message, []FoldRecord, error) {
	for attempt := 1; attempt <= forkReadAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		before, err := store.LoadMemorySnapshots(ctx, fromID, "fold", 0)
		if err != nil {
			return nil, nil, fmt.Errorf("read fork parent %q summary: %w", fromID, err)
		}
		history, err := store.ListMessagesBySeqRange(ctx, fromID, 0, math.MaxInt64)
		if err != nil {
			return nil, nil, fmt.Errorf("read fork parent %q: %w", fromID, err)
		}
		after, err := store.LoadMemorySnapshots(ctx, fromID, "fold", 0)
		if err != nil {
			return nil, nil, fmt.Errorf("read fork parent %q summary: %w", fromID, err)
		}
		if sameSnapshots(before, after) {
			folds := make([]FoldRecord, 0, len(after))
			for _, snap := range after {
				if r, ok := DecodeFoldRecord(snap.Content); ok {
					folds = append(folds, r)
				}
			}
			return history, folds, nil
		}
		zap.L().Info("fork: the parent's folds changed while it was read; reading it again",
			zap.String("parent_session_id", fromID),
			zap.Int("attempt", attempt),
			zap.Int("attempts", forkReadAttempts))
	}
	return nil, nil, fmt.Errorf("fork parent %q: %w (%d reads)", fromID, ErrForkParentChanged, forkReadAttempts)
}

// sameSnapshots reports whether two reads of a session's snapshots hold the
// same records: the same ids with the same content, in any order.
func sameSnapshots(a, b []MemorySnapshot) bool {
	if len(a) != len(b) {
		return false
	}
	content := make(map[int]string, len(a))
	for _, snap := range a {
		content[snap.ID] = snap.Content
	}
	for _, snap := range b {
		if c, ok := content[snap.ID]; !ok || c != snap.Content {
			return false
		}
	}
	return true
}

// forkFold is one fold ForkSession writes into a fork: a fold of the parent,
// with the copied rows the fork records under it.
type forkFold struct {
	n    int
	text string
	// rows are indexes into the copied history: the rows the parent's fold
	// names, and the folded rows no fold of the parent names that are given
	// to this fold.
	rows []int
}

// planForkFolds decides which folds of the parent a fork copies, and after
// which copied row each one is written. ForkSession calls it with the rows
// it copies (after forkableHistory) and the parent's folds. The result maps
// the index of a row in history to the folds written after that row, in
// order of version; -1 holds the folds written before any row.
//
// A fold that records its turn is copied with its own turn and its own rows.
// It is written after the last row of a turn up to the turn it was made in,
// and not before the last row it names. The store stamps a fold with the
// session's latest turn when it is written, so the copy records the turn
// the copied rows have at that point. A rewind of the fork then removes each
// fold when the same rewind of the parent removes the original, and makes
// only that fold's rows live again.
//
// A fold that records no turn (written before folds recorded it) is copied
// only when it is the parent's newest fold. It cannot be placed, so it is
// written after the last row; a rewind of the fork into the copied turns
// removes it. An older fold of that kind is not copied: the folds after it
// carry its summary.
//
// A folded row that no copied fold names (a row such an older fold folded)
// is recorded under the first fold written at or after it, so a rewind that
// removes that fold makes the row live again. A folded row with no fold
// written at or after it stays folded, as it is in the parent.
func planForkFolds(history []Message, folds []FoldRecord) map[int][]forkFold {
	plan := make(map[int][]forkFold)
	if len(folds) == 0 {
		return plan
	}
	newest := folds[0].N
	for _, f := range folds {
		newest = max(newest, f.N)
	}
	indexOf := make(map[int64]int, len(history))
	for i, m := range history {
		if seq, err := strconv.ParseInt(m.ID, 10, 64); err == nil {
			indexOf[seq] = i
		}
	}
	type placedFold struct {
		after int
		fold  forkFold
	}
	var placed []placedFold
	named := make(map[int]bool)
	for _, f := range folds {
		after := -1
		switch {
		case f.Turn != nil:
			for i, m := range history {
				if m.Turn <= *f.Turn {
					after = i
				}
			}
		case f.N == newest:
			after = len(history) - 1
		default:
			continue
		}
		fold := forkFold{n: f.N, text: f.Text}
		for _, seq := range f.Seqs {
			i, copied := indexOf[seq]
			if !copied || named[i] {
				continue
			}
			named[i] = true
			fold.rows = append(fold.rows, i)
			after = max(after, i)
		}
		placed = append(placed, placedFold{after: after, fold: fold})
	}
	sort.SliceStable(placed, func(a, b int) bool {
		if placed[a].after != placed[b].after {
			return placed[a].after < placed[b].after
		}
		return placed[a].fold.n < placed[b].fold.n
	})
	for i, m := range history {
		if !m.Folded || named[i] {
			continue
		}
		for k := range placed {
			if placed[k].after >= i {
				placed[k].fold.rows = append(placed[k].fold.rows, i)
				break
			}
		}
	}
	for _, pf := range placed {
		plan[pf.after] = append(plan[pf.after], pf.fold)
	}
	return plan
}

// removeFailedFork removes the row and the rows of a fork whose copy failed
// with cause, and returns cause. ForkSession calls it only on a store
// without AtomicSessionWriter, where the copy is not one transaction, and
// only for a fork whose row this call made. The removal runs also when ctx
// is the reason the copy failed, so it has its own bounded context. When the
// removal fails too, the error it returns says so and still wraps cause.
func (a *Agent) removeFailedFork(ctx context.Context, store SessionStorage, fromID, toID string, cause error) error {
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), forkCleanupTimeout)
	defer cancel()
	if delErr := store.DeleteSession(cleanupCtx, toID); delErr != nil {
		zap.L().Error("fork: a failed fork could not be removed",
			zap.String("session_id", toID),
			zap.String("parent_session_id", fromID),
			zap.Error(delErr))
		return fmt.Errorf("%w (the partial fork %q could not be removed: %v)", cause, toID, delErr)
	}
	return cause
}

// forkCleanupTimeout bounds the removal of a fork whose copy failed.
const forkCleanupTimeout = 10 * time.Second

// forkableHistory is the part of a parent's history a fork copies. ForkSession
// calls it on the rows it read. It leaves out a tool call without its result.
// An assistant message whose calls are not all answered loses its calls, and
// the results that did come back for that message are left out with them; the
// message's own text is kept, and a message that was only calls is left out.
// A history that ends in an unanswered call is one a provider rejects.
func forkableHistory(history []Message) []Message {
	answered := make(map[string]bool)
	for _, m := range history {
		if m.Role == "tool" && m.ToolUseID != "" {
			answered[m.ToolUseID] = true
		}
	}
	dropped := make(map[string]bool)
	out := make([]Message, 0, len(history))
	for _, m := range history {
		if m.Role == "assistant" && len(m.ToolCalls) > 0 {
			whole := true
			for _, call := range m.ToolCalls {
				if !answered[call.ID] {
					whole = false
					break
				}
			}
			if !whole {
				for _, call := range m.ToolCalls {
					dropped[call.ID] = true
				}
				if strings.TrimSpace(m.Content) == "" {
					continue
				}
				m.ToolCalls = nil
			}
		}
		if m.Role == "tool" && dropped[m.ToolUseID] {
			continue
		}
		out = append(out, m)
	}
	return out
}

// ApprovedSet returns the executor's approved-set accessor; nil until one is
// wired.
func (a *Agent) ApprovedSet() shuttle.ApprovedSetAccessor {
	return a.executor.ApprovedSet()
}

// AdoptApprovedSet hands this agent an existing approved-set accessor. The
// hot-reload path carries the outgoing agent's set onto its replacement so
// live sessions' recorded approvals survive the swap — an agent rebuild is an
// operator action on the agent, not on its sessions, and must not falsify an
// approval a human already gave. A nil accessor is ignored.
func (a *Agent) AdoptApprovedSet(s shuttle.ApprovedSetAccessor) {
	if s != nil {
		a.executor.SetApprovedSet(s)
	}
}

// ClearAllSessions removes all sessions from memory.
// Used by the benchmark server to free memory between scenarios.
func (a *Agent) ClearAllSessions() {
	// Every retirement path frees the sessions' approved-set buckets — the
	// set's growth is bounded by live sessions only if this sibling of
	// DeleteSession retires them too.
	if as := a.executor.ApprovedSet(); as != nil {
		for _, s := range a.memory.ListSessions() {
			as.ForgetSession(s.ID)
		}
	}
	// The implicit emitter's per-session maps are bounded the same way, so this
	// sibling of DeleteSession must retire them too. Also before ClearAll: after
	// it ListSessions is empty and there is no id left to free by.
	//
	// The nil check is not for safety — ForgetSession is nil-receiver-safe — it
	// avoids walking every live session to no purpose when no task manager is
	// wired and there is nothing to free.
	if a.implicitTasks != nil {
		for _, s := range a.memory.ListSessions() {
			a.implicitTasks.ForgetSession(s.ID)
		}
	}
	a.memory.ClearAll()
	a.mu.Lock()
	a.sessionToolLedger = make(map[string]map[string]bool)
	a.mu.Unlock()
	a.leases.reset()
	a.decisionRouter.ForgetAllSessions()
}

// CreateSession creates a new session without sending a message to the LLM.
// Use this for session initialization; use Chat() for actual conversations.
// ctx carries user identity for RLS-scoped storage access.
// name is an optional human-readable session name.
func (a *Agent) CreateSession(ctx context.Context, sessionID, name string) *Session {
	// Use GetOrCreateSessionWithAgent to properly set agent_id in session metadata
	// This is critical for ReferenceStore namespacing and workflow sub-agent communication
	session := a.memory.GetOrCreateSessionWithAgent(ctx, sessionID, a.config.Name, "")
	if name != "" && session.Name == "" {
		session.Name = name
		// Persist updated name to store (PersistSession leaves the stored
		// row alone while the session is a failed-load placeholder).
		_ = a.memory.PersistSession(ctx, session)
	}
	return session
}

// RegisteredTools returns all registered tools.
func (a *Agent) RegisteredTools() []shuttle.Tool {
	return a.tools.ListTools()
}

// HasTool reports whether a tool of this name is registered with the agent.
// A host that lends the agent's tools to a state machine
// (orchestration.AgentTools) calls it to find the agent that owns a tool.
func (a *Agent) HasTool(name string) bool {
	_, ok := a.tools.Get(name)
	return ok
}

// ToolApprovalRequiredCode is the error code of the result ExecuteTool gives
// for a call that needs a person's approval. It is the code a Lua script gets
// for the same refusal (luasandbox.CodeApprovalRequired).
const ToolApprovalRequiredCode = "approval_required"

// executeToolLateAskReason is the deny reason of the grant ExecuteTool runs
// the tool under. The chain gives it to a hook that asks for an approval only
// at the call, after Preflight said the call needs none. ExecuteTool does not
// look for this text in a result: it asks the grant (shuttle.AskGrant.Used).
const executeToolLateAskReason = "this call needs a person's approval, and a call made outside a conversation turn cannot ask for one"

// toolApprovalRemedy is the Suggestion of the refusal ExecuteTool gives for a
// call that needs a person's approval. It names the narrow route first: an
// agent state, whose tool call the model makes in a session. It says what
// that route costs: looms serve gives the chain the blocking resolver
// (shuttle.NewHITLAskResolver) and does not park the turn (no host in this
// repository calls WithHITLPark), so the agent state's call holds the run
// until a person answers or the approval timeout ends. It does not say
// to allow the tool for one agent, because loom has no such setting. On looms
// serve one admission chain serves every agent: a tools.hooks binding has a
// tool scope and a parameter matcher and no agent, so a change to it changes
// the approval for every agent. tools.permissions.allowed_tools is
// server-wide too, and it does not answer a hook that asks (the chain
// combines Deny over Ask over Allow).
const toolApprovalRemedy = "make the step an agent state: the model's call then asks for the approval in a session, where a person can answer it. " +
	"On looms serve that call holds the run until a person answers (looms hitl respond) or tools.permissions.timeout_seconds ends (300 s when unset). " +
	"Loom has no setting that allows a tool for one agent. " +
	"On looms serve the rule that asks is server-wide (a tools.hooks binding has a tool scope and a parameter matcher, and no agent): to remove or narrow it removes the approval for every agent. " +
	"tools.permissions.allowed_tools is server-wide too and does not answer a hook that asks"

// ExecuteTool runs one registered tool outside a conversation turn, through
// the agent's own executor. A state machine's tool states, edge hooks and
// computed destinations call it (orchestration.AgentTools). The call goes
// through the same admission chain, permission checker and approved set as a
// tool call the model makes, so a state machine's tool state cannot do what
// the agent's model cannot do. No turn is running, so the turn's bookkeeping
// (circuit breaker, guardrails, transcript, lease events) does not apply.
//
// The model did not make this call, so it does not go through
// Executor.Execute, which matches a name by suffix and registers tools on
// demand. The tool is taken by its exact registered name; a name that is not
// registered when the call starts is an error.
//
// A call that needs a person's approval is refused at once, with a result
// whose error code is ToolApprovalRequiredCode. It never goes to the blocking
// approval resolver: a held call blocks the run and its caller until a person
// answers or the approval timeout ends (tools.permissions.timeout_seconds on
// looms serve, 300 s when unset). The refusal at once is a choice, not a
// limit of the store. The resolver would store the request with an empty
// session id, and a person could answer it: on the SQLite backend of looms
// serve the request is in $LOOM_DATA_DIR/hitl.db, `looms hitl list` without
// --session lists every pending request, and `looms hitl respond` answers
// one. An approval that ctx carries for another call (shuttle.AskGrant) does
// not cover this call. A denied call is refused with the result the executor
// gives every denied call (permission_denied). Both refusals are results,
// not errors, and the tool does not run. The state machine handles a refused
// tool as a step that could not run: the step escalates to its manager, or
// the run parks at that state (SUSPEND_REASON_ERROR) with the refusal as its
// error. It reads the two codes to tell a refusal from a call that failed,
// which takes the `error` route of a tool state that routes on its status
// (orchestration.refusalOf).
func (a *Agent) ExecuteTool(ctx context.Context, name string, params map[string]interface{}) (*shuttle.Result, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	tool, ok := a.tools.Get(name)
	if !ok {
		return nil, fmt.Errorf("agent %q has no tool %q", a.config.Name, name)
	}

	ctx, span := a.tracer.StartSpan(ctx, "agent.execute_tool")
	defer a.tracer.EndSpan(span)
	span.SetAttribute(observability.AttrToolName, name)

	// An approval granted for an enclosing call never covers this call.
	callCtx := shuttle.ContextWithoutAskGrant(ctx)

	// Preflight first, so a call that needs a person is refused and never
	// waits for one. A Deny is left to ExecuteWithTool, which gives the same
	// result and audit stamp as for any denied call.
	if dec := a.executor.Preflight(callCtx, name, params); dec.Kind == shuttle.Ask {
		span.SetAttribute("admission.decision", ToolApprovalRequiredCode)
		return a.approvalRequired(name, dec.Reason), nil
	}

	// Execute under a deny grant: if a hook answers Ask now (state changed
	// since Preflight), the chain resolves it from the grant at once instead
	// of calling the blocking resolver.
	grant := &shuttle.AskGrant{Approved: false, Reason: executeToolLateAskReason}
	res, err := a.executor.ExecuteWithTool(shuttle.ContextWithAskGrant(callCtx, grant), tool, params)
	if err != nil {
		span.RecordError(err)
		return res, err
	}
	// The grant says whether the chain answered an Ask from it. That is the
	// late request for an approval, and nothing else is: a Deny of a hook
	// and a refusal the tool itself returns keep their own result, whatever
	// their text. The tool body never sees the grant (the executor hides it),
	// so a call the tool makes cannot use it.
	if grant.Used() {
		span.SetAttribute("admission.decision", ToolApprovalRequiredCode)
		return a.approvalRequired(name, ""), nil
	}
	return res, nil
}

// approvalRequired is the result ExecuteTool gives for a call to the tool
// name that needs a person's approval. why is the reason the asking hooks
// gave, or empty. It logs the refusal with the agent and the tool; the
// parameters are not logged.
func (a *Agent) approvalRequired(name, why string) *shuttle.Result {
	msg := fmt.Sprintf("tool %q needs a person's approval, and a call made outside a conversation turn cannot ask for one", name)
	if why != "" {
		msg += " (" + why + ")"
	}
	zap.L().Warn("A tool call made outside a conversation turn was refused: it needs a person's approval",
		zap.String("agent", a.config.Name),
		zap.String("tool", name),
		zap.String("reason", why))
	return &shuttle.Result{
		Success: false,
		Error: &shuttle.Error{
			Code:       ToolApprovalRequiredCode,
			Message:    msg,
			Suggestion: toolApprovalRemedy,
			Retryable:  false,
		},
	}
}

// RegisteredToolsByBackend returns all tools registered for a specific backend.
// Pass empty string to get backend-agnostic tools.
func (a *Agent) RegisteredToolsByBackend(backend string) []shuttle.Tool {
	return a.tools.ListByBackend(backend)
}

// GetGuardrails returns the guardrail engine for pre-flight validation (may be nil if not enabled).
func (a *Agent) GetGuardrails() *fabric.GuardrailEngine {
	return a.guardrails
}

// GetCircuitBreakers returns the circuit breaker manager for failure isolation (may be nil if not enabled).
func (a *Agent) GetCircuitBreakers() *fabric.CircuitBreakerManager {
	return a.circuitBreakers
}

// GetOrchestrator returns the pattern orchestrator for intent classification.
func (a *Agent) GetOrchestrator() *patterns.Orchestrator {
	return a.orchestrator
}

// SetPatternTracker wires a PatternEffectivenessTracker into this agent's
// orchestrator so that every pattern-guided turn records metrics to the
// pattern_effectiveness table. Safe to call with nil (no-op).
func (a *Agent) SetPatternTracker(tracker *learning.PatternEffectivenessTracker) {
	if a.orchestrator != nil && tracker != nil {
		a.orchestrator.WithTracker(tracker)
	}
}

// GetLLMProviderName returns the name of the LLM provider (e.g., "anthropic", "bedrock", "ollama").
func (a *Agent) GetLLMProviderName() string {
	a.mu.RLock()
	llm := a.llm
	a.mu.RUnlock()
	if llm == nil {
		return ""
	}
	return llm.Name()
}

// GetLLMModel returns the model identifier (e.g., "claude-3-5-sonnet-20241022").
func (a *Agent) GetLLMModel() string {
	a.mu.RLock()
	llm := a.llm
	a.mu.RUnlock()
	if llm == nil {
		return ""
	}
	return llm.Model()
}

// SetLLMProvider switches the main LLM provider for this agent.
// This allows mid-session model switching while preserving conversation context.
// The new provider will be used for all future LLM calls in all sessions.
// Memory follows the new model (switchAgentLLM): its window and reply
// reservation, and, when no dedicated compressor LLM is set, its reranking
// provider and the compressor the agent built.
func (a *Agent) SetLLMProvider(llm LLMProvider) {
	a.switchAgentLLM(llm, nil)
}

// currentLLM returns the agent's client under the read lock. A runtime model
// switch replaces the client while a turn runs, so the turn reads it through
// here, once per use, and never reads a.llm without the lock.
func (a *Agent) currentLLM() LLMProvider {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.llm
}

// compressorOrAgentLLM returns the dedicated compressor LLM, else the agent's
// client, under the read lock. Memory reranking, query distillation and the
// graph-memory extractors use it.
func (a *Agent) compressorOrAgentLLM() LLMProvider {
	a.mu.RLock()
	defer a.mu.RUnlock()
	if a.compressorLLM != nil {
		return a.compressorLLM
	}
	return a.llm
}

// isBaseClientLocked reports whether client is the provider and model the
// agent was built with. The caller holds a.mu.
func (a *Agent) isBaseClientLocked(client LLMProvider) bool {
	return client != nil && client.Name() == a.baseProvider && client.Model() == a.baseModel
}

// servedWindowLocked is llm.max_model_context_tokens for client when client
// is the model the agent was built with, else 0: the setting describes the
// configured server, and another model's server is not known, so its listing
// applies. The caller holds a.mu.
func (a *Agent) servedWindowLocked(client LLMProvider) int {
	if a.config.MaxModelContextTokens > 0 && a.isBaseClientLocked(client) {
		return a.config.MaxModelContextTokens
	}
	return 0
}

// switchLimitsLocked returns the rule that gives memory's window and reply
// reservation for client. The rule takes the limits the Memory's owner set
// with Memory.SetContextLimits (0 = not set): NewAgent applies the agent
// Config's max_context_tokens and reserved_output_tokens through it, and an
// embedder may set limits on the Memory alone and leave the Config at zero.
// Memory.applyModelUpdate calls the rule under the Memory's lock, so the
// rule reads no agent state and takes no lock of the agent or the Memory.
// It reads the model catalog (EffectiveOutputReservation) under the
// catalog's own read lock, which is a leaf lock.
//
// For the client the agent was built with, the rule is the one of
// construction. That is the owner's pair unchanged: a switch to the
// configured model never changes what the owner set, and a zero stays "not
// set" (the memory applies its defaults). When NewAgent derived a window for
// a Vercel AI Gateway model, it is the rule that derived it (baseLimits).
//
// For another client on the Vercel AI Gateway, the rule is the one of
// construction too (gatewayBudgetLimits), on the catalog of the client's own
// endpoint (gatewayCatalogEntry), with one difference: a window the owner
// set is first capped at the window that endpoint lists for the model. The
// owner chose it for the configured model, and an uncapped window above the
// model's own would let a session outgrow the model before a fold starts.
// With no window set, or one at or below the listing, the agent budgets as
// a new agent on that model does. The reservation the rule starts from is
// the one the agent's builder resolves for a new agent on the model
// (EffectiveOutputReservation with the max_tokens the client reports,
// types.MaxTokensReporter).
// max_model_context_tokens describes the configured server and is not
// applied.
//
// For another client on any other provider, the window is the owner's window
// (or the memory default) capped at the window the model is listed with
// (modelWindow), and the reservation is EffectiveOutputReservation on that
// window with the max_tokens the client reports. This is not what a new
// agent on that model gets: with no max_context_tokens, NewAgent gives every
// model of these providers the memory default.
//
// In both cases of another client, the owner's reservation was sized for
// the configured model and is not applied. The caller holds a.mu.
func (a *Agent) switchLimitsLocked(client LLMProvider) func(ownerWindow, ownerReserved int) (window, reserved int) {
	identity := func(ownerWindow, ownerReserved int) (int, int) {
		return ownerWindow, ownerReserved
	}
	if client == nil {
		return identity
	}
	if a.isBaseClientLocked(client) {
		if a.baseLimits != nil {
			return a.baseLimits
		}
		return identity
	}
	provider, model := client.Name(), client.Model()
	sends := 0
	if r, ok := client.(types.MaxTokensReporter); ok {
		sends = r.MaxTokens()
	}
	if llm.IsVercelAIGateway(provider) {
		listed := gatewayCatalogEntry(client, provider, model)
		listedWindow := 0
		if listed != nil {
			listedWindow = int(listed.ContextWindow)
		}
		return func(ownerWindow, _ int) (int, int) {
			// The owner chose the window for the configured model, so it is
			// capped at the window this model's endpoint lists, as on the
			// other providers below.
			if listedWindow > 0 && ownerWindow > listedWindow {
				ownerWindow = listedWindow
			}
			builder := EffectiveOutputReservation(provider, model, sends, 0, ownerWindow)
			window, reserved, _ := gatewayBudgetLimits(provider, model, listed, ownerWindow, builder, 0, sends)
			return window, reserved
		}
	}
	listed := modelWindow(provider, model, 0)
	return func(ownerWindow, _ int) (int, int) {
		window := ownerWindow
		if window <= 0 {
			window = defaultContextWindowTokens
		}
		if listed > 0 && listed < window {
			window = listed
		}
		return window, EffectiveOutputReservation(provider, model, sends, 0, window)
	}
}

// rebuiltCompressorLocked returns a compressor like the one NewAgent built,
// on llm, with servedWindow, or nil when the agent built none (no prompt
// registry, or no LLM at construction) or llm is nil. The caller holds a.mu.
func (a *Agent) rebuiltCompressorLocked(llm LLMProvider, servedWindow int) MemoryCompressor {
	if a.builtCompressor == nil || llm == nil || a.prompts == nil {
		return nil
	}
	caller := newPromptRegistryCompressor(llm, a.prompts)
	caller.servedWindow = servedWindow
	return NewLLMCompressor(caller)
}

// switchAgentLLM is the one path of every runtime switch of the agent's own
// model: SetLLMProvider, SetLLMProviderForRole for the agent role, and
// SetActiveProvider (activeName set). It sets the client, then brings memory
// to the new model: the window and reservation (switchLimitsLocked) and,
// when no dedicated compressor LLM is set, the reranking provider and the
// compressor the agent built, rebuilt on the new client. A dedicated
// compressor stays as it is.
//
// modelSwitchMu serializes switches, so two cannot interleave. Memory is
// called after a.mu is released: memory calls back into the agent (the
// system prompt) while it holds its own lock. Memory changes each session in
// one critical section; a turn's next LLM call uses the new client.
func (a *Agent) switchAgentLLM(llm LLMProvider, activeName *string) {
	a.modelSwitchMu.Lock()
	defer a.modelSwitchMu.Unlock()

	a.mu.Lock()
	a.llm = llm
	if activeName != nil {
		a.activeProviderName = *activeName
	}
	u := memoryModelUpdate{limits: a.switchLimitsLocked(llm)}
	if a.compressorLLM == nil {
		u.llm = llm
		if c := a.rebuiltCompressorLocked(llm, a.servedWindowLocked(llm)); c != nil {
			u.replaces, u.compressor = a.builtCompressor, c
			a.builtCompressor = c
		}
	}
	mem := a.memory
	name := a.config.Name
	a.mu.Unlock()

	if mem == nil {
		return
	}
	change := mem.applyModelUpdate(u)
	provider, model := "", ""
	if llm != nil {
		provider, model = llm.Name(), llm.Model()
	}
	// One line for each switch: what the agent runs on now, and what the
	// fold and the step check budget against before and after.
	mem.log().Info("agent model switched; memory follows the new model",
		zap.String("agent", name),
		zap.String("provider", provider),
		zap.String("model", model),
		zap.Int("window_tokens_before", change.windowBefore),
		zap.Int("window_tokens", change.window),
		zap.Int("reserved_output_tokens_before", change.reservedBefore),
		zap.Int("reserved_output_tokens", change.reserved))
}

// switchCompressorLLM sets the dedicated compressor LLM (nil clears it, and
// the agent's own model compresses again) and rebuilds the compressor the
// agent built on it. Memory's window stays: it follows the agent's model.
// SetLLMProviderForRole calls it for the compressor role. It writes one line
// on the Memory's logger with the model and the compressor's served window.
func (a *Agent) switchCompressorLLM(llm LLMProvider) {
	a.modelSwitchMu.Lock()
	defer a.modelSwitchMu.Unlock()

	a.mu.Lock()
	a.compressorLLM = llm
	target, served := llm, 0
	if llm != nil && a.config.CompressorMaxModelContextTokens > 0 &&
		llm.Name() == a.baseCompressorProvider && llm.Model() == a.baseCompressorModel {
		// The configured compressor model again: its served window applies.
		served = a.config.CompressorMaxModelContextTokens
	}
	if target == nil {
		target, served = a.llm, a.servedWindowLocked(a.llm)
	}
	u := memoryModelUpdate{llm: target}
	if c := a.rebuiltCompressorLocked(target, served); c != nil {
		u.replaces, u.compressor = a.builtCompressor, c
		a.builtCompressor = c
	}
	rebuilt := u.compressor != nil
	mem := a.memory
	name := a.config.Name
	a.mu.Unlock()

	if mem == nil {
		return
	}
	mem.applyModelUpdate(u)
	provider, model := "", ""
	if target != nil {
		provider, model = target.Name(), target.Model()
	}
	// One line for each switch, like the agent-model switch: the model the
	// fold compressor calls now, and the window it is served with, which
	// bounds every fold input (0 = the model's listing).
	mem.log().Info("compressor model switched",
		zap.String("agent", name),
		zap.String("provider", provider),
		zap.String("model", model),
		zap.Bool("dedicated", llm != nil),
		zap.Int("served_window_tokens", served),
		zap.Bool("compressor_rebuilt", rebuilt))
}

// GetLLMForRole returns the LLM provider for a specific role.
// Fallback chain: role-specific LLM -> main agent LLM.
func (a *Agent) GetLLMForRole(role loomv1.LLMRole) LLMProvider {
	a.mu.RLock()
	defer a.mu.RUnlock()

	switch role {
	case loomv1.LLMRole_LLM_ROLE_JUDGE:
		if a.judgeLLM != nil {
			return a.judgeLLM
		}
	case loomv1.LLMRole_LLM_ROLE_ORCHESTRATOR:
		if a.orchestratorLLM != nil {
			return a.orchestratorLLM
		}
	case loomv1.LLMRole_LLM_ROLE_CLASSIFIER:
		if a.classifierLLM != nil {
			return a.classifierLLM
		}
	case loomv1.LLMRole_LLM_ROLE_COMPRESSOR:
		if a.compressorLLM != nil {
			return a.compressorLLM
		}
	case loomv1.LLMRole_LLM_ROLE_AGENT, loomv1.LLMRole_LLM_ROLE_UNSPECIFIED:
		// Fall through to return main LLM
	}
	return a.llm
}

// GetLLMForRoleStrict returns the LLM explicitly configured for a role and
// reports whether one exists. Unlike GetLLMForRole it does not fall back to the
// main agent LLM, so a caller can tell "this role has its own model" from "this
// role would be served by the agent's own model".
//
// It exists for capability-leveling ladder resolution: a ladder rung naming a
// role is asking for a different model than the primary, and silently resolving
// it to the primary's own LLM would build a ladder whose rungs are all the same
// model — escalation that spends a call and cannot improve anything. Callers
// wanting the fallback should keep using GetLLMForRole.
//
// AGENT and UNSPECIFIED name the agent's own LLM rather than a role LLM, so
// they resolve to the main LLM when one is set.
func (a *Agent) GetLLMForRoleStrict(role loomv1.LLMRole) (LLMProvider, bool) {
	a.mu.RLock()
	defer a.mu.RUnlock()

	var llm LLMProvider
	switch role {
	case loomv1.LLMRole_LLM_ROLE_JUDGE:
		llm = a.judgeLLM
	case loomv1.LLMRole_LLM_ROLE_ORCHESTRATOR:
		llm = a.orchestratorLLM
	case loomv1.LLMRole_LLM_ROLE_CLASSIFIER:
		llm = a.classifierLLM
	case loomv1.LLMRole_LLM_ROLE_COMPRESSOR:
		llm = a.compressorLLM
	case loomv1.LLMRole_LLM_ROLE_AGENT, loomv1.LLMRole_LLM_ROLE_UNSPECIFIED:
		llm = a.llm
	}
	return llm, llm != nil
}

// SetLLMProviderForRole sets the LLM provider for a specific role.
// For COMPRESSOR role, also updates memory's LLM provider and rebuilds the
// compressor the agent built (switchCompressorLLM).
// For AGENT/UNSPECIFIED role, takes the SetLLMProvider path (switchAgentLLM).
func (a *Agent) SetLLMProviderForRole(role loomv1.LLMRole, llm LLMProvider) {
	switch role {
	case loomv1.LLMRole_LLM_ROLE_COMPRESSOR:
		a.switchCompressorLLM(llm)
		return
	case loomv1.LLMRole_LLM_ROLE_AGENT, loomv1.LLMRole_LLM_ROLE_UNSPECIFIED:
		a.switchAgentLLM(llm, nil)
		return
	case loomv1.LLMRole_LLM_ROLE_JUDGE, loomv1.LLMRole_LLM_ROLE_ORCHESTRATOR, loomv1.LLMRole_LLM_ROLE_CLASSIFIER:
	}

	a.mu.Lock()
	defer a.mu.Unlock()

	switch role {
	case loomv1.LLMRole_LLM_ROLE_JUDGE:
		a.judgeLLM = llm
	case loomv1.LLMRole_LLM_ROLE_ORCHESTRATOR:
		a.orchestratorLLM = llm
	case loomv1.LLMRole_LLM_ROLE_CLASSIFIER:
		a.classifierLLM = llm
		// Update the orchestrator's intent classifier if pattern classification is enabled
		if a.orchestrator != nil && a.config.PatternConfig.UseLLMClassifier && llm != nil {
			llmClassifierConfig := patterns.DefaultLLMClassifierConfig(llm)
			llmClassifier := patterns.NewLLMIntentClassifier(llmClassifierConfig)
			a.orchestrator.SetIntentClassifier(llmClassifier)
		}
	case loomv1.LLMRole_LLM_ROLE_COMPRESSOR, loomv1.LLMRole_LLM_ROLE_AGENT, loomv1.LLMRole_LLM_ROLE_UNSPECIFIED:
		// Handled above, through the model-switch path.
	}
}

// GetLLMModelForRole returns the model identifier for a specific role's LLM.
func (a *Agent) GetLLMModelForRole(role loomv1.LLMRole) string {
	llm := a.GetLLMForRole(role)
	if llm == nil {
		return ""
	}
	return llm.Model()
}

// GetLLMProviderNameForRole returns the provider name for a specific role's LLM.
func (a *Agent) GetLLMProviderNameForRole(role loomv1.LLMRole) string {
	llm := a.GetLLMForRole(role)
	if llm == nil {
		return ""
	}
	return llm.Name()
}

// GetAllRoleLLMs returns all configured role-specific LLM providers (non-nil only).
// Always includes the main agent LLM. Used for health checks and diagnostics.
func (a *Agent) GetAllRoleLLMs() map[loomv1.LLMRole]LLMProvider {
	a.mu.RLock()
	defer a.mu.RUnlock()

	result := make(map[loomv1.LLMRole]LLMProvider)
	if a.llm != nil {
		result[loomv1.LLMRole_LLM_ROLE_AGENT] = a.llm
	}
	if a.judgeLLM != nil {
		result[loomv1.LLMRole_LLM_ROLE_JUDGE] = a.judgeLLM
	}
	if a.orchestratorLLM != nil {
		result[loomv1.LLMRole_LLM_ROLE_ORCHESTRATOR] = a.orchestratorLLM
	}
	if a.classifierLLM != nil {
		result[loomv1.LLMRole_LLM_ROLE_CLASSIFIER] = a.classifierLLM
	}
	if a.compressorLLM != nil {
		result[loomv1.LLMRole_LLM_ROLE_COMPRESSOR] = a.compressorLLM
	}
	return result
}

// SetSharedMemoryThreshold configures the byte bound above which a tool result
// enters truncated, and the tool executor's large-parameter threshold.
// The arrival bound takes positive values only and otherwise keeps the bound
// it has (storage.DefaultSharedMemoryThreshold unless set): it is
// unconditional, so no input disables it. For the executor (unchanged): -1 is the default, 0 stores
// every tool parameter by reference, >0 only those over N bytes.
func (a *Agent) SetSharedMemoryThreshold(threshold int64) {
	a.sharedMemoryThreshold = threshold
	if a.executor != nil && a.sharedMemory != nil {
		eff := int64(storage.DefaultSharedMemoryThreshold)
		if threshold >= 0 {
			eff = threshold
		}
		a.executor.SetSharedMemory(a.sharedMemory, eff)
	}
	// The arrival bound takes positive values only; anything else keeps the
	// bound it has (Memory.SetThresholdBytes ignores it).
	if a.memory != nil {
		a.memory.SetThresholdBytes(threshold)
	}
}

// SetSharedMemory configures shared memory for this agent.
// This injects the shared memory store into:
// - The agent itself (for formatToolResult to store large results)
// - All existing sessions' segmented memory
// - The tool executor for automatic large result handling
// - Future sessions created by this agent
// - Re-registers GetToolResultTool with the new store
func (a *Agent) SetSharedMemory(sharedMemory *storage.SharedMemoryStore) {
	// Set on agent itself (CRITICAL: used by formatToolResult and GetToolResultTool registration)
	a.sharedMemory = sharedMemory

	// Inject into tool executor
	if a.executor != nil {
		threshold := int64(storage.DefaultSharedMemoryThreshold)
		if a.sharedMemoryThreshold >= 0 {
			threshold = a.sharedMemoryThreshold
		}
		a.executor.SetSharedMemory(sharedMemory, threshold)

		// The approved-set accessor is a dedicated session-keyed membership
		// store (not the shared-memory cache): authorization state must not be
		// evictable and renders union rather than replace. Create it only when
		// absent — replacing an existing set would silently discard live
		// sessions' recorded approvals.
		if a.executor.ApprovedSet() == nil {
			a.executor.SetApprovedSet(shuttle.NewApprovedSet())
		}
	}

	// Inject into memory manager (which handles all sessions)
	if a.memory != nil {
		a.memory.SetSharedMemory(sharedMemory)
	}

}

// SetReferenceStore configures the reference store for inter-agent communication.
// This enables Send/Receive methods for agent-to-agent messaging.
func (a *Agent) SetReferenceStore(store communication.ReferenceStore) {
	a.refStore = store
}

// SetCommunicationPolicy configures the communication policy manager.
// This determines when to use references vs values in inter-agent communication.
func (a *Agent) SetCommunicationPolicy(policy *communication.PolicyManager) {
	a.commPolicy = policy
}

// truncateString truncates a string to maxLen characters with ellipsis.
// Used for span attributes to avoid huge trace payloads.
func truncateString(s string, maxLen int) string {
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen] + "..."
}

// WithReferenceStore enables inter-agent communication via reference store.
// When set, agents can send/receive messages using value or reference semantics.
func WithReferenceStore(store communication.ReferenceStore) Option {
	return func(a *Agent) {
		a.refStore = store
	}
}

// WithCommunicationPolicy sets the policy for determining reference vs value communication.
func WithCommunicationPolicy(policy *communication.PolicyManager) Option {
	return func(a *Agent) {
		a.commPolicy = policy
	}
}

// WithGraphMemoryStore sets the graph-backed episodic memory store.
func WithGraphMemoryStore(store memory.GraphMemoryStore, config *loomv1.GraphMemoryConfig) Option {
	return func(a *Agent) {
		a.graphMemoryStore = store
		a.graphMemoryConfig = config
	}
}

// WithTaskBoard sets the task manager, decomposer, and config for task decomposition and kanban.
func WithTaskBoard(manager *task.Manager, decomposer *task.Decomposer, config *loomv1.TaskBoardConfig) Option {
	return func(a *Agent) {
		a.taskManager = manager
		a.taskDecomposer = decomposer
		a.taskBoardConfig = config
	}
}

// WithEmbedder sets the vector embedding provider for semantic memory search.
func WithEmbedder(embedder memory.Embedder) Option {
	return func(a *Agent) {
		a.embedder = embedder
	}
}

// GetProviderPool returns the named provider pool (nil if not configured).
func (a *Agent) GetProviderPool() map[string]LLMProvider {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.providerPool
}

// GetActiveProviderName returns the currently active provider name.
func (a *Agent) GetActiveProviderName() string {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.activeProviderName
}

// SetActiveProvider switches to a named provider from the pool.
// Returns an error if the name is not in the pool or not in the allowed list.
func (a *Agent) SetActiveProvider(name string) error {
	a.mu.RLock()
	provider, err := a.poolProviderLocked(name)
	a.mu.RUnlock()
	if err != nil {
		return err
	}
	a.switchAgentLLM(provider, &name)
	return nil
}

// poolProviderLocked returns the pool entry name, or an error when there is
// no pool, the name is not in it, or the allowed list excludes it.
// SetActiveProvider calls it. The caller holds a.mu.
func (a *Agent) poolProviderLocked(name string) (LLMProvider, error) {
	if a.providerPool == nil {
		return nil, fmt.Errorf("provider pool not configured")
	}
	provider, ok := a.providerPool[name]
	if !ok {
		return nil, fmt.Errorf("provider %q not found in pool", name)
	}
	// Check allowed list if restricted
	if len(a.allowedProviders) > 0 {
		allowed := false
		for _, ap := range a.allowedProviders {
			if ap == name {
				allowed = true
				break
			}
		}
		if !allowed {
			return nil, fmt.Errorf("provider %q not in allowed providers list", name)
		}
	}
	return provider, nil
}

// SetProviderPool configures the named provider pool and optional active provider.
func (a *Agent) SetProviderPool(pool map[string]LLMProvider, active string, allowed []string) error {
	a.mu.Lock()
	a.providerPool = pool
	a.allowedProviders = allowed
	a.mu.Unlock()

	if active != "" {
		return a.SetActiveProvider(active)
	}
	return nil
}

// WithImplicitTaskEmitter enables deterministic, runtime-driven task recording.
//
// With this set, the runtime records a task the first time a turn does something
// worth recording — a tool call today — instead of waiting for the model to
// decide it wants one. That is the difference between a board users can rely on
// and a board that fills only when an LLM remembers to ask.
//
// Independent of WithTaskBoard: an agent can record tasks for the timeline while
// never seeing the task_board tool, which is the common configuration.
func WithImplicitTaskEmitter(e *task.ImplicitEmitter) Option {
	return func(a *Agent) {
		a.implicitTasks = e
	}
}

// implicitCloseReason summarises how a turn ended, for the recorded task's
// close reason. Kept short: this is a board-row caption, not a log line.
func implicitCloseReason(resp *Response, err error) string {
	if err != nil {
		return "Turn ended with an error."
	}
	if resp != nil && resp.Metadata != nil {
		if n, ok := resp.Metadata["tool_executions"].(int); ok && n > 0 {
			if n == 1 {
				return "Turn completed — 1 tool call."
			}
			return fmt.Sprintf("Turn completed — %d tool calls.", n)
		}
	}
	return "Turn completed."
}

// triggerNames renders trigger enums as their bare YAML names for log lines.
func triggerNames(trs []loomv1.ImplicitTaskTrigger) []string {
	out := make([]string, 0, len(trs))
	for _, tr := range trs {
		out = append(out, strings.ToLower(strings.TrimPrefix(tr.String(), "IMPLICIT_TASK_TRIGGER_")))
	}
	return out
}

// ErrRewindUnsupported is RewindSession on a session store that does not
// implement Rewinder.
var ErrRewindUnsupported = errors.New("session storage does not support rewind")

// ErrRewindWithoutLease is RewindSession on an agent with no session lease
// store (WithSessionLeases, or the one WithEventLog brings). Nothing then
// keeps a rewind and a running turn apart, so the rewind is refused before it
// removes anything.
var ErrRewindWithoutLease = errors.New("rewind needs a session lease store: without one a running turn is not kept out")

// RewindSession undoes the last n turns of a conversation and reports how many
// turns it actually removed, which is fewer than asked when the session is
// shorter than that.
//
// Both halves are required and neither is sufficient. Deleting the rows alone
// leaves the loaded session in memory still holding them, so the next turn
// compiles history that no longer exists on disk; dropping the in-memory
// session alone makes the next access reload the very messages the user asked
// to remove. Doing both means the reload sees the truncated history, which is
// why the memory eviction is not an optimisation here but the point.
//
// A rewind holds the session lease like a turn: while a turn runs in the
// session it is refused with ErrSessionBusy, so it never cuts under a turn
// that would write its result back on top of the rewind. It counts as a
// turn, so every other agent object holding the session reloads it.
//
// The lease is what makes that true, so an agent with no session lease store
// cannot rewind: the call returns ErrRewindWithoutLease and removes nothing.
// Without the lease a turn running in the session would write its rows on
// top of the rewound history, under the turn number the rewind freed.
//
// A parked request of an undone turn is closed after the turns are removed.
// If the request store fails then, the rewind has still happened and is
// reported as done; the failure is logged, and the request stops holding the
// session when it expires or is closed with `looms hitl expire`.
func (a *Agent) RewindSession(ctx context.Context, sessionID string, turns int) (int, error) {
	if turns <= 0 {
		return 0, fmt.Errorf("turns must be positive, got %d", turns)
	}
	store, ok := a.memory.GetStore().(Rewinder)
	if !ok {
		return 0, ErrRewindUnsupported
	}
	if a.leaseStore() == nil {
		return 0, ErrRewindWithoutLease
	}
	// A session with no row has no history to undo, and must get none from
	// this: the lease row would reference a session that does not exist.
	exists, err := a.memory.GetStore().SessionExists(ctx, sessionID)
	if err != nil {
		return 0, err
	}
	if !exists {
		return 0, nil
	}
	// A rewind is a turn in the session's history like any other: it takes
	// the session lease, so it never cuts under a running turn and is refused
	// as busy while one runs, and it counts as a turn, so every other object
	// holding the session reloads it.
	ctx, releaseLease, err := a.holdSessionLease(ctx, sessionID)
	if err != nil {
		return 0, err
	}
	defer releaseLease()

	ctx, span := a.tracer.StartSpan(ctx, "agent.rewind_session")
	defer a.tracer.EndSpan(span)
	span.SetAttribute("session.id", sessionID)
	span.SetAttribute("rewind.turns_asked", turns)

	maxTurn, err := store.MaxTurn(ctx, sessionID)
	if err != nil {
		return 0, err
	}
	if maxTurn == 0 {
		return 0, nil
	}
	from := maxTurn - turns + 1
	if from < 1 {
		from = 1
	}
	if _, err := store.TruncateFrom(ctx, sessionID, from); err != nil {
		return 0, err
	}
	// A turn waiting for a person's decision is the session's last turn, so it
	// is among the turns just undone: its request is closed with it. Left
	// pending, it would refuse every later turn of the session, and nothing
	// could answer it, because the batch it asked about is gone.
	a.retireUndoneParks(ctx, sessionID)
	// The loaded copy is now stale. Dropping it makes the next access reload
	// the truncated history from the store.
	//
	// Only the loaded copy: retiring the whole session here would also discard
	// its recorded approvals, leases and in-turn databases, and a rewind of one
	// exchange must not revoke permission a human gave for the turns that
	// remain.
	a.memory.DeleteSession(sessionID)
	undone := maxTurn - from + 1
	span.SetAttribute("rewind.from_turn", from)
	span.SetAttribute("rewind.turns_undone", undone)
	zap.L().Info("session rewound",
		zap.String("session_id", sessionID),
		zap.Int("from_turn", from),
		zap.Int("turns_undone", undone))
	return undone, nil
}
