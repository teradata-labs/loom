// Copyright © 2026 Teradata Corporation - All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package agent

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/fsnotify/fsnotify"
	"github.com/google/uuid"
	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/artifacts"
	"github.com/teradata-labs/loom/pkg/decision"
	"github.com/teradata-labs/loom/pkg/eventlog"
	"github.com/teradata-labs/loom/pkg/llm"
	"github.com/teradata-labs/loom/pkg/llm/anthropic"
	"github.com/teradata-labs/loom/pkg/llm/azureopenai"
	"github.com/teradata-labs/loom/pkg/llm/bedrock"
	"github.com/teradata-labs/loom/pkg/llm/bedrockmantle"
	"github.com/teradata-labs/loom/pkg/llm/gemini"
	"github.com/teradata-labs/loom/pkg/llm/huggingface"
	"github.com/teradata-labs/loom/pkg/llm/litellm"
	"github.com/teradata-labs/loom/pkg/llm/mistral"
	"github.com/teradata-labs/loom/pkg/llm/ollama"
	"github.com/teradata-labs/loom/pkg/llm/openai"
	"github.com/teradata-labs/loom/pkg/llm/scheduler"
	"github.com/teradata-labs/loom/pkg/llm/vercelgateway"
	"github.com/teradata-labs/loom/pkg/mcp/manager"
	"github.com/teradata-labs/loom/pkg/memory"
	"github.com/teradata-labs/loom/pkg/observability"
	"github.com/teradata-labs/loom/pkg/shuttle"
	"github.com/teradata-labs/loom/pkg/shuttle/builtin"
	"github.com/teradata-labs/loom/pkg/skills"
	skillbinding "github.com/teradata-labs/loom/pkg/skills/binding"
	skilldiscovery "github.com/teradata-labs/loom/pkg/skills/discovery"
	skillindex "github.com/teradata-labs/loom/pkg/skills/index"
	"github.com/teradata-labs/loom/pkg/task"
	toolregistry "github.com/teradata-labs/loom/pkg/tools/registry"
	"go.uber.org/zap"
	"google.golang.org/protobuf/proto"
)

// ErrAgentChanged is returned when an agent's registry entry changes while a
// reload is in progress.
var ErrAgentChanged = errors.New("agent changed while reloading")

// ReloadCallback is called when an agent config changes.
// It receives the agent name, agent GUID, and new configuration.
// The GUID is the stable identifier that should be used for agent registration.
type ReloadCallback func(name string, guid string, config *loomv1.AgentConfig) error

// Registry manages agent configurations and instances.
// It provides centralized agent lifecycle management, hot-reloading, and persistence.
type Registry struct {
	mu           sync.RWMutex
	configDir    string
	db           *sql.DB
	agents       map[string]*Agent // Map of agent name -> Agent instance
	configs      map[string]*loomv1.AgentConfig
	configPaths  map[string]string             // Map of agent name -> source YAML path
	agentInfo    map[string]*AgentInstanceInfo // Map of agent GUID -> AgentInstanceInfo
	agentsByName map[string]string             // Map of agent name -> GUID for lookup
	logger       *zap.Logger
	watcher      *fsnotify.Watcher
	mcpMgr       *manager.Manager
	llmProvider  LLMProvider
	// llmBuilder, when set, builds a per-agent provider (RegistryConfig.LLMProviderBuilder).
	llmBuilder   func(*loomv1.LLMConfig) (LLMProvider, error)
	maxTokens    int // the server's llm.max_tokens (WithServerMaxTokens)
	tracer       observability.Tracer
	sessionStore SessionStorage         // For persistent agent session traces
	toolRegistry *toolregistry.Registry // Tool search registry for dynamic tool discovery
	sharedMemory interface{}            // SharedMemoryStore for large tool result storage
	onReload     ReloadCallback         // Callback when config changes

	// storedConfigs holds the configs loadAgentsFromDB read from agents.db in
	// this process, by agent name. dropStoredConfigLocked compares it with
	// configs by identity, so only a config an earlier run stored is dropped
	// when the agent's file fails to load. It is nil after the first
	// LoadAgents returned (endStartupLoad): the drop is a start-up rule.
	storedConfigs map[string]*loomv1.AgentConfig

	// storedSources holds, by agent name, the source file that agents.db
	// records for the agent's stored config (the source_file column), in the
	// form sourceFileKey returns. loadAgentsFromDB fills it, and every good
	// load of a file updates it together with the column. rejectAgentFile and
	// rejectWorkflowFile match a failed file to its stored config by it. An
	// agent with no file, and a row written before the column existed, have
	// no entry. It is nil after the first LoadAgents returned, like
	// storedConfigs; the column is still written.
	storedSources map[string]string

	// Agent dependencies (injected by server)
	permissionChecker *shuttle.PermissionChecker   // For permission validation
	admissionChain    *shuttle.Chain               // Admission hook chain for tool-call admission
	identityResolver  func(context.Context) string // Resolves AdmissionRequest.UserID from the call context
	eventLog          eventlog.EventLogStore       // Attached to every agent built from config; nil leaves recording off
	sessionLeases     eventlog.SessionLeaseStore   // The session lock, held whether or not recording is on
	artifactStore     interface{}                  // artifacts.Store for workspace tool
	runLuaTool        *RunLuaToolOptions           // run_lua wiring; nil when tools.lua is disabled
	luaScripts        *LuaScriptsOptions           // saved-script wiring; nil without a script store

	// providerPool is the server-level named provider pool injected by cmd_serve.go.
	// Agents can reference pool entries by name in their LLM config (e.g., provider: "fast").
	// Protected by mu (RW lock shared with the rest of the registry state).
	providerPool map[string]LLMProvider

	// wiredSkills tracks every router subsystem wired through
	// BuildSkillsOptions on this registry instance. Populated via the
	// OnWired callback in SkillsWiringDeps so static-YAML agents (built
	// in cmd_serve.go) and dynamic gRPC-created agents (built in
	// buildAgent) both register here uniformly.
	//
	// ReloadAllSkillRouters iterates this list to push the latest
	// persisted index onto every running router after an AddSkill /
	// ClassifySkill / BulkImportSkills RPC writes a new index version.
	//
	// Protected by mu.
	wiredSkills []WiredSkillSubsystem

	// taskManager + taskDecomposer are the server-level task subsystem
	// handles injected by cmd_serve.go. When set, every agent built through
	// buildAgent gets WithTaskBoard wired so the skill task emitter can fire
	// on a manage_skills load. The agent's per-config
	// memory.task_board.enabled flag controls only tool surfacing
	// (task_board builtin + kanban prompt supplement + in-context
	// injection) — emission (on a new skill activation) and the
	// sticky-while-open-tasks checker are wired whenever a manager is
	// present. Protected by mu.
	taskManager    *task.Manager
	taskDecomposer *task.Decomposer

	// graphMemoryStore + graphMemoryEmbedder are the server-level graph
	// memory subsystem handles injected by cmd_serve.go. When set, every
	// agent built through buildAgent gets WithGraphMemoryStore wired so
	// the extractor and recall paths run. The per-agent
	// memory.graph_memory.enabled flag in YAML can opt out for that
	// specific agent. tools.minimal/none on the server controls only
	// tool surfacing — see suppressedBuiltinTools below. Protected by mu.
	graphMemoryStore    memory.GraphMemoryStore
	graphMemoryEmbedder memory.Embedder

	// decisionShadowStore is the server-level store for typed-decision shadow
	// rows (pkg/decision). Every agent built through buildAgent receives it
	// with its DecisionConfig; nil means shadows are traced but not persisted.
	decisionShadowStore decision.ShadowStore

	// suppressedBuiltinTools is the server-level tool-surface policy. Each
	// agent built through buildAgent receives WithoutBuiltinTool for every
	// entry. Subsystems (extractor, task manager, error store) keep running
	// regardless. Set by SetSuppressedBuiltinTools. Protected by mu.
	suppressedBuiltinTools []string
}

// AgentInstanceInfo tracks runtime information about an agent instance
type AgentInstanceInfo struct {
	ID             string
	Name           string
	Status         string // "running", "stopped", "error", "initializing"
	CreatedAt      time.Time
	UpdatedAt      time.Time
	ActiveSessions int
	TotalMessages  int64
	Error          string
}

// RegistryConfig configures the agent registry
type RegistryConfig struct {
	ConfigDir   string
	DBPath      string
	MCPManager  *manager.Manager
	LLMProvider LLMProvider
	// LLMProviderBuilder, when set, builds the provider for an agent whose
	// llm block names a provider that is not a pool entry, instead of the
	// registry's environment-only construction. looms serve sets it to the
	// same builder its startup path uses, so an agent created or rebuilt at
	// runtime gets the server's credentials, endpoints and gateway routing,
	// not only what the environment holds.
	LLMProviderBuilder func(*loomv1.LLMConfig) (LLMProvider, error)
	Logger             *zap.Logger
	Tracer             observability.Tracer
	SessionStore       SessionStorage         // For persistent agent session traces
	ToolRegistry       *toolregistry.Registry // Tool search registry for dynamic tool discovery

	// MaxTokens is the server's llm.max_tokens: the max_tokens of an agent
	// that sets none of its own (WithServerMaxTokens).
	MaxTokens int

	// EventLogStore, when set, is attached to every agent built from config
	// (WithEventLog), so each records the durable execution log that
	// ResumeSession needs. Nil leaves recording off.
	EventLogStore eventlog.EventLogStore
	// SessionLeaseStore is the session lock: held on every entry into the
	// conversation loop, whether or not EventLogStore records. Nil, with a
	// nil EventLogStore, runs turns with no session lock.
	SessionLeaseStore eventlog.SessionLeaseStore

	// Agent dependencies (injected by server)
	PermissionChecker *shuttle.PermissionChecker   // For permission validation
	AdmissionChain    *shuttle.Chain               // Admission hook chain for tool-call admission
	IdentityResolver  func(context.Context) string // Resolves AdmissionRequest.UserID from the call context
	ArtifactStore     interface{}                  // artifacts.Store for workspace tool

	// RunLuaTool, when set, makes run_lua available to agents that list it in
	// tools.builtin (the server sets it only when tools.lua.enabled). nil
	// leaves run_lua unregistered even when listed.
	RunLuaTool *RunLuaToolOptions

	// LuaScripts, when set (with RunLuaTool), wires saved scripts into
	// agents: manage_lua_scripts when listed, and a lua_<name> tool for each
	// published script attached to the agent or named by a lua:// custom
	// tool.
	LuaScripts *LuaScriptsOptions

	// Database encryption (opt-in for enterprise deployments)
	EncryptDatabase bool   // Enable SQLCipher encryption
	EncryptionKey   string // Encryption key (or use LOOM_DB_KEY env var)
}

// NewRegistry creates a new agent registry
func NewRegistry(config RegistryConfig) (*Registry, error) {
	if config.Logger == nil {
		config.Logger = zap.NewNop()
	}

	// Ensure config directories exist
	if err := ensureDir(filepath.Join(config.ConfigDir, "agents")); err != nil {
		return nil, fmt.Errorf("failed to create agents directory: %w", err)
	}
	if err := ensureDir(filepath.Join(config.ConfigDir, "workflows")); err != nil {
		return nil, fmt.Errorf("failed to create workflows directory: %w", err)
	}

	// Open SQLite database with optional encryption
	db, err := OpenDB(DBConfig{
		Path:            config.DBPath,
		EncryptDatabase: config.EncryptDatabase,
		EncryptionKey:   config.EncryptionKey,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to open registry database: %w", err)
	}

	// Initialize database schema
	if err := initRegistryDB(db); err != nil {
		return nil, errors.Join(
			fmt.Errorf("failed to initialize registry database: %w", err),
			db.Close(),
		)
	}

	// Create file watcher
	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		return nil, errors.Join(
			fmt.Errorf("failed to create file watcher: %w", err),
			db.Close(),
		)
	}

	r := &Registry{
		configDir:         config.ConfigDir,
		db:                db,
		agents:            make(map[string]*Agent),
		configs:           make(map[string]*loomv1.AgentConfig),
		configPaths:       make(map[string]string),
		storedConfigs:     make(map[string]*loomv1.AgentConfig),
		storedSources:     make(map[string]string),
		agentInfo:         make(map[string]*AgentInstanceInfo),
		agentsByName:      make(map[string]string),
		logger:            config.Logger,
		watcher:           watcher,
		mcpMgr:            config.MCPManager,
		llmProvider:       config.LLMProvider,
		llmBuilder:        config.LLMProviderBuilder,
		maxTokens:         config.MaxTokens,
		tracer:            config.Tracer,
		sessionStore:      config.SessionStore,
		toolRegistry:      config.ToolRegistry,
		permissionChecker: config.PermissionChecker,
		admissionChain:    config.AdmissionChain,
		identityResolver:  config.IdentityResolver,
		eventLog:          config.EventLogStore,
		sessionLeases:     config.SessionLeaseStore,
		artifactStore:     config.ArtifactStore,
		runLuaTool:        config.RunLuaTool,
		luaScripts:        config.LuaScripts,
	}

	// Load existing agents from database to restore GUIDs
	if err := r.loadAgentsFromDB(); err != nil {
		config.Logger.Warn("Failed to load agents from database", zap.Error(err))
	}

	return r, nil
}

// SetProviderPool injects a server-level named provider pool into the registry.
// Agents whose LLM config names a pool entry (e.g., provider: "fast") will receive
// the corresponding pre-built LLMProvider instead of constructing a new one.
// This must be called before agents are loaded or created to take effect.
// It is safe to call concurrently with other registry operations.
func (r *Registry) SetProviderPool(pool map[string]LLMProvider) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.providerPool = pool
	r.logger.Info("Provider pool configured in registry",
		zap.Int("providers", len(pool)))
}

// SetTaskManager injects the server-level task subsystem into the registry.
// Every agent subsequently built through buildAgent will receive WithTaskBoard
// so the skills-overhaul task emitter is reachable. The per-agent
// memory.task_board.enabled flag continues to gate tool/context surfacing
// (task_board builtin, kanban prompt supplement, in-context task summary),
// but task emission itself becomes always-on whenever a manager is wired —
// matching the overhaul-doc invariant that skill activations always produce
// trackable work.
//
// Safe to call concurrently with other registry operations. Must be called
// before agents are loaded or created to take effect for those agents.
func (r *Registry) SetTaskManager(manager *task.Manager, decomposer *task.Decomposer) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.taskManager = manager
	r.taskDecomposer = decomposer
	r.logger.Info("Task manager configured in registry",
		zap.Bool("decomposer_present", decomposer != nil))
}

// SetGraphMemoryStore injects the server-level graph memory subsystem into
// the registry. Every agent built through buildAgent will receive
// WithGraphMemoryStore so the extractor and recall paths run. The per-agent
// memory.graph_memory.enabled flag in YAML can opt out for a specific agent.
//
// tools.minimal / tools.none on the server control only TOOL surfacing via
// SetSuppressedBuiltinTools — they do NOT disable the subsystem here.
//
// Safe to call concurrently with other registry operations. Must be called
// before agents are loaded or created to take effect for those agents.
func (r *Registry) SetGraphMemoryStore(store memory.GraphMemoryStore, embedder memory.Embedder) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.graphMemoryStore = store
	r.graphMemoryEmbedder = embedder
	r.logger.Info("Graph memory store configured in registry",
		zap.Bool("store_present", store != nil),
		zap.Bool("embedder_present", embedder != nil))
}

// SetDecisionShadowStore configures the server-level decision shadow store.
// Agents built afterwards persist their shadow comparisons to it.
func (r *Registry) SetDecisionShadowStore(store decision.ShadowStore) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.decisionShadowStore = store
	r.logger.Info("Decision shadow store configured in registry",
		zap.Bool("store_present", store != nil))
}

// SetSuppressedBuiltinTools configures the server-level tool-surface policy.
// Every agent built through buildAgent receives WithoutBuiltinTool(name) for
// each name in the slice. Subsystems are unaffected.
//
// Safe to call concurrently with other registry operations. Must be called
// before agents are loaded or created to take effect for those agents.
func (r *Registry) SetSuppressedBuiltinTools(names []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.suppressedBuiltinTools = append(r.suppressedBuiltinTools[:0], names...)
	r.logger.Info("Suppressed builtin tools configured in registry",
		zap.Strings("tools", r.suppressedBuiltinTools))
}

// LoadAgents loads all agent configurations from the agents directory and workflows.
//
// The first call is the start-up load: a file that fails to load or validate
// drops the config that an earlier run stored for its agent (rejectAgentFile).
// A later call is a runtime reload (the .reload trigger of WatchConfigs) and
// drops nothing: by then the server has built and serves its agents from the
// registered configs, also with agent.NewAgent, which the registry does not
// see, so a failed file must leave the config of a running agent in place.
func (r *Registry) LoadAgents(ctx context.Context) error {
	defer r.endStartupLoad()

	// Load regular agents (recursively scan subdirectories)
	agentsDir := filepath.Join(r.configDir, "agents")

	var files []string
	err := filepath.WalkDir(agentsDir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		// Skip directories, only collect .yaml files
		if !d.IsDir() && (filepath.Ext(path) == ".yaml" || filepath.Ext(path) == ".yml") {
			files = append(files, path)
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("failed to walk agent configs: %w", err)
	}

	r.logger.Info("Loading agent configs", zap.String("dir", agentsDir), zap.Int("count", len(files)))

	// A failed file is matched to a stored config after every agent and
	// workflow file was tried, not where it fails: the match reads the source files that the
	// good loads of this pass record, so it must not depend on the order in
	// which the directory lists the files (an agent moved from b.yaml into a
	// broken a.yaml, with b.yaml now declaring another agent).
	var rejected []func()
	for _, file := range files {
		config, err := LoadAgentConfig(file)
		if err != nil {
			// The name is empty when the file cannot say it.
			declared, _ := declaredAgentName(file)
			rejected = append(rejected, func() {
				r.rejectAgentFile(ctx, "Failed to load agent config", file, declared, err)
			})
			continue
		}

		if err := ValidateAgentConfig(config); err != nil {
			rejected = append(rejected, func() {
				r.rejectAgentFile(ctx, "Invalid agent config", file, config.Name, err)
			})
			continue
		}

		r.mu.Lock()
		r.configs[config.Name] = config
		r.configPaths[config.Name] = file

		// Ensure agent has a GUID in the database
		// Check if agent already exists (loaded from DB)
		existingGUID, exists := r.agentsByName[config.Name]
		if exists {
			// Agent exists, update config in database
			info := r.agentInfo[existingGUID]
			info.UpdatedAt = time.Now()
			r.mu.Unlock()
			if err := r.persistAgentInfo(info, config); err != nil {
				r.logger.Warn("Failed to update agent config in database",
					zap.String("name", config.Name),
					zap.String("id", existingGUID),
					zap.Error(err))
			} else {
				r.logger.Info("Updated agent config",
					zap.String("name", config.Name),
					zap.String("id", existingGUID),
					zap.String("provider", config.Llm.Provider),
					zap.String("model", config.Llm.Model))
			}
		} else {
			// Agent doesn't exist, create new entry with GUID
			agentID := uuid.New().String()
			info := &AgentInstanceInfo{
				ID:        agentID,
				Name:      config.Name,
				Status:    "loaded", // Config loaded but agent not yet instantiated
				CreatedAt: time.Now(),
				UpdatedAt: time.Now(),
			}
			r.agentInfo[agentID] = info
			r.agentsByName[config.Name] = agentID
			r.mu.Unlock()

			if err := r.persistAgentInfo(info, config); err != nil {
				r.logger.Warn("Failed to persist agent info",
					zap.String("name", config.Name),
					zap.String("id", agentID),
					zap.Error(err))
			} else {
				r.logger.Info("Loaded agent config",
					zap.String("name", config.Name),
					zap.String("id", agentID),
					zap.String("provider", config.Llm.Provider),
					zap.String("model", config.Llm.Model))
			}
		}
		// Note: Lock released above in both branches

		// The row now holds this file's config; record the file on it.
		r.recordSourceFile(ctx, file, []string{config.Name}, nil)
	}

	// Load workflows
	if err := r.LoadWorkflows(ctx); err != nil {
		r.logger.Warn("Failed to load workflows", zap.Error(err))
	}

	// After the workflows too: a workflow file's good load also moves a
	// record (a coordinator renamed in its workflow file, with a broken
	// agent file now declaring the old name).
	for _, reject := range rejected {
		reject()
	}

	return nil
}

// How a failed file was matched to a stored config (the matched_by log field).
const (
	// matchedByFile: agents.db records the file as the source of the config.
	matchedByFile = "file"
	// matchedByDeclaredName: the file names the agent.
	matchedByDeclaredName = "declared_name"
	// matchedByFileName: the file does not parse, no row records it, and the
	// file name without the extension is an agent with no recorded file.
	matchedByFileName = "file_name"
	// matchedByWorkflowFile: a row with no recorded file whose stored config
	// names the workflow file in Metadata["workflow_file"].
	matchedByWorkflowFile = "workflow_file"
)

// failedFileMatch is one stored agent that a failed file is matched to, and
// how (a matchedBy* value).
type failedFileMatch struct {
	name string
	by   string
}

// sourceFileKey returns the form in which the registry records and compares
// the source file of a stored config: the path relative to the config
// directory, with forward slashes, when the file is inside it, and the
// absolute path otherwise. A relative record still matches when the data
// directory moves, and when the directory is given once as a relative path
// and once as an absolute path.
func (r *Registry) sourceFileKey(file string) string {
	abs, err := filepath.Abs(file)
	if err != nil {
		abs = filepath.Clean(file)
	}
	dir, err := filepath.Abs(r.configDir)
	if err != nil {
		dir = filepath.Clean(r.configDir)
	}
	if rel, err := filepath.Rel(dir, abs); err == nil && filepath.IsLocal(rel) {
		return filepath.ToSlash(rel)
	}
	return abs
}

// sourceFileExists reports whether the file that key records (a
// sourceFileKey value) is present for this registry. An empty key is no file.
// A file whose state cannot be read counts as present, so a guess does not
// drop the agent it belongs to.
func (r *Registry) sourceFileExists(key string) bool {
	if key == "" {
		return false
	}
	path := key
	if !filepath.IsAbs(path) {
		path = filepath.Join(r.configDir, filepath.FromSlash(key))
	}
	_, err := os.Stat(path)
	return !errors.Is(err, fs.ErrNotExist)
}

// storedAgentsOfFileLocked returns the stored agents whose recorded source
// file is key, sorted by name. Must be called with r.mu held.
func (r *Registry) storedAgentsOfFileLocked(key string) []failedFileMatch {
	var matches []failedFileMatch
	for name, recorded := range r.storedSources {
		if recorded == key {
			matches = append(matches, failedFileMatch{name: name, by: matchedByFile})
		}
	}
	sort.Slice(matches, func(i, j int) bool { return matches[i].name < matches[j].name })
	return matches
}

// declaredMatch returns the match for the agent that the failed file with
// key names, and whether there is one to add to the matches by file. There is
// none when the agent has no stored config, when its row already records
// this file (the match by file has it), and when its row records another
// file that exists: that file is the agent's source, and a name is not
// enough to take its config away.
func (r *Registry) declaredMatch(key, declared string) (failedFileMatch, bool) {
	if declared == "" {
		return failedFileMatch{}, false
	}
	r.mu.RLock()
	_, stored := r.storedConfigs[declared]
	recorded := r.storedSources[declared]
	r.mu.RUnlock()
	if !stored || recorded == key || r.sourceFileExists(recorded) {
		return failedFileMatch{}, false
	}
	return failedFileMatch{name: declared, by: matchedByDeclaredName}, true
}

// endStartupLoad ends the start-up phase: it releases the configs and source
// files read from agents.db, which only the start-up drop compares against.
// LoadAgents defers it, so it runs when the first LoadAgents returns, with
// its LoadWorkflows done. After it, rejectAgentFile, rejectWorkflowFile and
// rejectWorkflowAgent find no stored config and only log the failure.
func (r *Registry) endStartupLoad() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.storedConfigs = nil
	r.storedSources = nil
}

// rejectAgentFile records that the agent file failed to load or validate.
// LoadAgents calls it. It drops a stored config at start-up only (see
// LoadAgents). The file is the operator's declared config,
// so a config that an earlier run stored in agents.db must not serve in its
// place: before, the registry logged one error line and the agent ran on the
// stored config (the previous prompt, or the defaults for a block the file
// now gets wrong).
//
// declared is the agent name the file states, or empty when it cannot be
// read. The file is matched to: every stored agent whose row records this
// file as its source (matchedByFile), and the agent it names
// (matchedByDeclaredName, see declaredMatch). Only when neither gives an
// agent and the name cannot be read, the file name without the extension is
// tried, and only for an agent whose row records no file (matchedByFileName):
// that is a row from a version that did not record the file. One error line
// for each match names the agent, the file, the load error, how the file was
// matched, and whether a stored config was dropped.
func (r *Registry) rejectAgentFile(ctx context.Context, msg, file, declared string, loadErr error) {
	key := r.sourceFileKey(file)
	stem := strings.TrimSuffix(filepath.Base(file), filepath.Ext(file))

	r.mu.RLock()
	matches := r.storedAgentsOfFileLocked(key)
	_, stemStored := r.storedConfigs[stem]
	stemRecorded := r.storedSources[stem]
	r.mu.RUnlock()

	fallback := declared
	if m, ok := r.declaredMatch(key, declared); ok {
		matches = append(matches, m)
	} else if declared == "" {
		fallback = stem
		if len(matches) == 0 && stemStored && stemRecorded == "" {
			matches = append(matches, failedFileMatch{name: stem, by: matchedByFileName})
		}
	}
	r.dropMatched(ctx, msg, file, key, matches, fallback, loadErr)
}

// rejectWorkflowFile records that the workflow file failed to load at
// start-up. LoadWorkflows calls it. A file that does not load cannot say
// which agents it declares, so it is matched to the stored agents whose row
// records it (matchedByFile) and, for a row that records no file (written by
// a version without the record), to the stored configs that name it in
// Metadata["workflow_file"] (matchedByWorkflowFile). Both sides of that
// comparison go through sourceFileKey.
func (r *Registry) rejectWorkflowFile(ctx context.Context, file string, loadErr error) {
	key := r.sourceFileKey(file)

	r.mu.RLock()
	matches := r.storedAgentsOfFileLocked(key)
	var unrecorded []failedFileMatch
	for name, stored := range r.storedConfigs {
		if r.storedSources[name] != "" {
			continue
		}
		if from := stored.GetMetadata()["workflow_file"]; from != "" && r.sourceFileKey(from) == key {
			unrecorded = append(unrecorded, failedFileMatch{name: name, by: matchedByWorkflowFile})
		}
	}
	r.mu.RUnlock()
	sort.Slice(unrecorded, func(i, j int) bool { return unrecorded[i].name < unrecorded[j].name })

	r.dropMatched(ctx, "Failed to load workflow agents", file, key, append(matches, unrecorded...), "", loadErr)
}

// rejectWorkflowAgent records that agent name, which the loaded workflow file
// declares, failed validation at start-up. LoadWorkflows calls it. Only that
// agent is matched: the other agents of the file are judged one by one.
func (r *Registry) rejectWorkflowAgent(ctx context.Context, file, name string, loadErr error) {
	key := r.sourceFileKey(file)

	r.mu.RLock()
	recorded := r.storedSources[name]
	r.mu.RUnlock()

	var matches []failedFileMatch
	if recorded == key {
		matches = append(matches, failedFileMatch{name: name, by: matchedByFile})
	} else if m, ok := r.declaredMatch(key, name); ok {
		matches = append(matches, m)
	}
	r.dropMatched(ctx, "Invalid workflow agent config", file, key, matches, name, loadErr)
}

// dropMatched drops the stored config of each match of the failed file and
// writes the error lines. A row that was matched by a name, not by its
// recorded file, and whose config was dropped gets the file recorded
// (key), so the next start matches it by file; without that, a row that never
// loaded on this version would look like an agent with no file. With no
// match, one line names fallback (the agent the file states, or its file
// name; empty for a workflow file) and says that nothing was dropped.
func (r *Registry) dropMatched(ctx context.Context, msg, file, key string, matches []failedFileMatch, fallback string, loadErr error) {
	if len(matches) == 0 {
		fields := []zap.Field{
			zap.String("file", file),
			zap.Bool("stored_config_dropped", false),
			zap.Error(loadErr),
		}
		if fallback != "" {
			fields = append(fields, zap.String("agent", fallback))
		}
		r.logger.Error(msg, fields...)
		return
	}

	dropped := make([]bool, len(matches))
	r.mu.Lock()
	for i, m := range matches {
		dropped[i] = r.dropStoredConfigLocked(m.name)
		// A drop means the start-up maps are still there.
		if dropped[i] && m.by != matchedByFile {
			r.storedSources[m.name] = key
		}
	}
	r.mu.Unlock()

	for i, m := range matches {
		line := msg
		if dropped[i] {
			line += "; the config stored by an earlier run is not used"
			if m.by != matchedByFile {
				if err := r.writeSourceFile(ctx, key, []string{m.name}, nil); err != nil {
					r.logger.Warn("Failed to record the source file of a stored agent config",
						zap.String("agent", m.name),
						zap.String("file", file),
						zap.Error(err))
				}
			}
		}
		r.logger.Error(line,
			zap.String("agent", m.name),
			zap.String("file", file),
			zap.String("matched_by", m.by),
			zap.Bool("stored_config_dropped", dropped[i]),
			zap.Error(loadErr))
	}
}

// dropStoredConfigLocked removes the config of agent name when it is the one
// loadAgentsFromDB read from agents.db in this process, and reports whether it
// did. It keeps a config that another file loaded (configPaths), one that
// RegisterConfig or a reload put there in this process (not the stored
// object), and one a built agent runs on, so config and agent stay matched.
// agentInfo, agentsByName, the database row and the recorded source file
// stay: the agent keeps its GUID for when the file is fixed. Must be called
// with r.mu held for writing.
func (r *Registry) dropStoredConfigLocked(name string) bool {
	stored, ok := r.storedConfigs[name]
	if !ok || r.configs[name] != stored {
		return false
	}
	if r.configPaths[name] != "" {
		return false
	}
	if _, built := r.agents[name]; built {
		return false
	}
	delete(r.configs, name)
	delete(r.storedConfigs, name)
	return true
}

// recordSourceFile records file as the source of the stored configs of the
// agents in loaded, in agents.db (the source_file column) and in
// storedSources. These paths call it: LoadAgents, LoadWorkflows, the reload
// of an agent file and ForceReload, and CreateAgent for a config bound to a
// file. The hot reload of a workflow file does not (it does not write the
// row either); its agents keep the record of the last start. A start-up that finds the file broken then
// knows which stored config must not serve, whatever the file is named and
// whether or not it parses.
//
// It also clears the record from every other row that names the file, except
// the rows of alsoDeclared (agents the file declares that did not register,
// for example a workflow agent that failed validation). Such a row is an
// agent the file declared on an earlier load and does not now, so a later
// failure of the file is not about it.
func (r *Registry) recordSourceFile(ctx context.Context, file string, loaded, alsoDeclared []string) {
	key := r.sourceFileKey(file)
	keep := make(map[string]bool, len(loaded))
	for _, name := range loaded {
		keep[name] = true
	}
	for _, name := range alsoDeclared {
		keep[name] = true
	}

	r.mu.Lock()
	// nil after start-up: only the column is written then.
	if r.storedSources != nil {
		for name, recorded := range r.storedSources {
			if recorded == key && !keep[name] {
				delete(r.storedSources, name)
			}
		}
		for _, name := range loaded {
			r.storedSources[name] = key
		}
	}
	r.mu.Unlock()

	if err := r.writeSourceFile(ctx, key, loaded, keep); err != nil {
		r.logger.Warn("Failed to record the source file of a stored agent config",
			zap.Strings("agents", loaded),
			zap.String("file", file),
			zap.Error(err))
	}
}

// writeSourceFile sets source_file to key on the agents.db rows of the agents
// in set, in one transaction. With a non-nil keep it first clears the column
// on every other row that holds key and is not in keep. A name with no row
// changes nothing. Every statement is a write, so the transaction takes the
// write lock at its first statement and waits for another writer (the DSN
// sets busy_timeout) instead of failing on a lock upgrade.
func (r *Registry) writeSourceFile(ctx context.Context, key string, set []string, keep map[string]bool) error {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("failed to begin the source file update: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if keep != nil {
		clearStale := `UPDATE agents SET source_file = '' WHERE source_file = ?`
		args := []any{key}
		if len(keep) > 0 {
			clearStale += ` AND name NOT IN (` + strings.TrimSuffix(strings.Repeat("?,", len(keep)), ",") + `)` // #nosec G202 -- the added text is literal "?" placeholders; the names are parameters
			for name := range keep {
				args = append(args, name)
			}
		}
		if _, err := tx.ExecContext(ctx, clearStale, args...); err != nil {
			return fmt.Errorf("failed to clear the source file %s from the rows it no longer declares: %w", key, err)
		}
	}
	for _, name := range set {
		if _, err := tx.ExecContext(ctx, `UPDATE agents SET source_file = ? WHERE name = ?`, key, name); err != nil {
			return fmt.Errorf("failed to set the source file of agent %s: %w", name, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("failed to commit the source file update: %w", err)
	}
	return nil
}

// WorkflowsDir returns the directory holding saved workflow YAML definitions
// ($LOOM_DATA_DIR/workflows). Used by the server to resolve workflow_ref (run a
// saved workflow by name) and to list runnable workflows.
func (r *Registry) WorkflowsDir() string {
	return filepath.Join(r.configDir, "workflows")
}

// LoadWorkflows loads workflow files and registers their coordinator agents.
// LoadAgents calls it. The stored-config drop for a failed workflow file
// applies until the first LoadAgents returned, as for agent files.
func (r *Registry) LoadWorkflows(ctx context.Context) error {
	workflowsDir := filepath.Join(r.configDir, "workflows")

	var files []string
	err := filepath.WalkDir(workflowsDir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		// Skip directories, only collect .yaml files
		if !d.IsDir() && (filepath.Ext(path) == ".yaml" || filepath.Ext(path) == ".yml") {
			files = append(files, path)
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("failed to walk workflow configs: %w", err)
	}

	if len(files) == 0 {
		r.logger.Debug("No workflow files found", zap.String("dir", workflowsDir))
		return nil
	}

	r.logger.Info("Loading workflow configs", zap.String("dir", workflowsDir), zap.Int("count", len(files)))

	// As in LoadAgents, a failed file or agent is matched after every
	// workflow file was tried, so the match does not depend on file order.
	var rejected []func()
	for _, file := range files {
		configs, err := LoadWorkflowAgents(file, r.llmProvider)
		if err != nil {
			rejected = append(rejected, func() { r.rejectWorkflowFile(ctx, file, err) })
			continue
		}

		// Register all agents from this workflow
		var loaded, refused []string
		for _, config := range configs {
			if err := ValidateAgentConfig(config); err != nil {
				refused = append(refused, config.Name)
				rejected = append(rejected, func() { r.rejectWorkflowAgent(ctx, file, config.Name, err) })
				continue
			}
			loaded = append(loaded, config.Name)

			// Check if agent already loaded from database (via loadAgentsFromDB)
			r.mu.RLock()
			agentID, exists := r.agentsByName[config.Name]
			r.mu.RUnlock()

			var info *AgentInstanceInfo
			if exists {
				// Agent already exists in memory (loaded from DB), use its GUID
				r.mu.RLock()
				info = r.agentInfo[agentID]
				r.mu.RUnlock()
				info.UpdatedAt = time.Now()

				r.mu.Lock()
				r.configs[config.Name] = config
				r.mu.Unlock()
			} else {
				// New workflow agent, generate GUID
				agentID = uuid.New().String()
				info = &AgentInstanceInfo{
					ID:        agentID,
					Name:      config.Name,
					Status:    "initializing",
					CreatedAt: time.Now(),
					UpdatedAt: time.Now(),
				}

				r.mu.Lock()
				r.configs[config.Name] = config
				r.agentInfo[agentID] = info
				r.agentsByName[config.Name] = agentID
				r.mu.Unlock()
			}

			// Persist to database (upsert: create new or update existing)
			if err := r.persistAgentInfo(info, config); err != nil {
				r.logger.Warn("Failed to persist workflow agent info",
					zap.String("name", config.Name),
					zap.String("id", agentID),
					zap.Error(err))
			}

			r.logger.Info("Loaded workflow agent",
				zap.String("name", config.Name),
				zap.String("id", agentID),
				zap.String("role", config.Metadata["role"]),
				zap.String("workflow", config.Metadata["workflow"]),
				zap.String("workflow_file", file))
		}

		// The rows now hold this file's configs; record the file on them.
		r.recordSourceFile(ctx, file, loaded, refused)
	}
	for _, reject := range rejected {
		reject()
	}

	return nil
}

// RegisterConfig registers an agent configuration in the registry
// This is used by the meta-agent factory to add dynamically generated configs
func (r *Registry) RegisterConfig(config *loomv1.AgentConfig) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.configs[config.Name] = config
}

// CreateAgent instantiates an agent from its configuration
func (r *Registry) CreateAgent(ctx context.Context, name string) (*Agent, error) {
	r.mu.RLock()
	config, exists := r.configs[name]
	r.mu.RUnlock()

	if !exists {
		return nil, fmt.Errorf("agent configuration not found: %s", name)
	}

	// Check if agent already exists
	r.mu.RLock()
	_, running := r.agents[name]
	r.mu.RUnlock()

	if running {
		return nil, fmt.Errorf("agent %s is already running", name)
	}

	r.logger.Info("Creating agent", zap.String("name", name))

	// Build agent - it gets an ephemeral UUID from NewAgent
	agent, err := r.buildAgent(ctx, config)
	if err != nil {
		return nil, fmt.Errorf("failed to build agent: %w", err)
	}

	// Check if agent exists in DB (has stable GUID)
	r.mu.RLock()
	existingGUID, hasStableGUID := r.agentsByName[name]
	r.mu.RUnlock()

	var agentID string
	if hasStableGUID {
		// Use stable GUID from database - override ephemeral UUID
		agentID = existingGUID
		agent.SetID(agentID)
		r.logger.Info("Using existing stable GUID",
			zap.String("name", name),
			zap.String("id", agentID))
	} else {
		// New agent - use UUID from NewAgent as stable GUID
		agentID = agent.GetID()
		r.logger.Info("Assigned new stable GUID",
			zap.String("name", name),
			zap.String("id", agentID))
	}

	// Create agent info with stable GUID
	info := &AgentInstanceInfo{
		ID:        agentID,
		Name:      name,
		Status:    "stopped",
		CreatedAt: time.Now(),
		UpdatedAt: time.Now(),
	}

	// Persist to database
	if err := r.persistAgentInfo(info, config); err != nil {
		return nil, fmt.Errorf("failed to persist agent info: %w", err)
	}

	// Store agent and info in memory
	r.mu.Lock()
	r.agents[name] = agent
	r.agentInfo[agentID] = info
	r.agentsByName[name] = agentID
	boundFile := r.configPaths[name]
	r.mu.Unlock()

	// A config that a file reload registered before the agent had a row is
	// stored here for the first time; record its file with it.
	if boundFile != "" {
		r.recordSourceFile(ctx, boundFile, []string{name}, nil)
	}

	r.logger.Info("Agent created successfully",
		zap.String("name", name),
		zap.String("id", agentID))

	return agent, nil
}

// WithServerMaxTokens returns config with llm.max_tokens set to what the
// agent's client sends on a server whose llm.max_tokens is serverMaxTokens:
// the agent's own when it names a provider and sets one, otherwise the
// server's. An agent that names no provider runs on the server's client, so
// the server's replaces whatever it states. Every build of an agent starts
// here, so the client that is built and the reply reservation read one
// number. config is not modified; with no server figure it is returned as is.
func WithServerMaxTokens(config *loomv1.AgentConfig, serverMaxTokens int) *loomv1.AgentConfig {
	if config == nil || serverMaxTokens <= 0 {
		return config
	}
	if llm := config.GetLlm(); llm.GetProvider() != "" && llm.GetMaxTokens() > 0 {
		return config
	}
	resolved := proto.Clone(config).(*loomv1.AgentConfig)
	if resolved.Llm == nil {
		resolved.Llm = &loomv1.LLMConfig{}
	}
	resolved.Llm.MaxTokens = int32(serverMaxTokens) // #nosec G115 -- a token count from config
	return resolved
}

// RegistryAgentConfig builds the runtime Config of a registry agent:
// DefaultConfig (LLM retry, self-healing, iteration limit), the behavior
// limits and pattern config when the config has a behavior block, LLM context
// limits, the fold switch (memory_compression.disable_auto_fold), the agent's
// self-healing switch and its skills config (from
// skillsConfig or resolved from config). WithConfig replaces the whole Config,
// so a bare literal here would turn LLM retries off for every agent built with
// a behavior block.
func RegistryAgentConfig(config *loomv1.AgentConfig, skillsConfig *skills.SkillsConfig) *Config {
	agentConfig := DefaultConfig()
	if config == nil {
		agentConfig.SkillsConfig = skillsConfig
		return agentConfig
	}
	agentConfig.Name = config.Name
	agentConfig.Description = config.Description
	agentConfig.SystemPrompt = config.SystemPrompt
	agentConfig.Rom = config.Rom
	agentConfig.Metadata = maps.Clone(config.Metadata)
	if b := config.Behavior; b != nil {
		if b.MaxIterations != 0 {
			agentConfig.MaxIterations = int(b.MaxIterations)
		}
		if b.MaxToolExecutions != 0 {
			agentConfig.MaxToolExecutions = int(b.MaxToolExecutions)
		}
		if b.MaxTurns != 0 {
			agentConfig.MaxTurns = int(b.MaxTurns)
		}
		agentConfig.OutputTokenCBThreshold = int(b.GetOutputTokenCbThreshold())
		if agentConfig.OutputTokenCBThreshold == 0 {
			agentConfig.OutputTokenCBThreshold = 8
		}
		if pc := b.Patterns; pc != nil {
			patternCfg := DefaultPatternConfig()
			patternCfg.Enabled = pc.Enabled
			patternCfg.EnableTracking = pc.EnableTracking
			patternCfg.UseLLMClassifier = pc.UseLlmClassifier
			if pc.MinConfidence > 0 {
				patternCfg.MinConfidence = float64(pc.MinConfidence)
			}
			if pc.MaxPatternsPerTurn > 0 {
				patternCfg.MaxPatternsPerTurn = int(pc.MaxPatternsPerTurn)
			}
			agentConfig.PatternConfig = patternCfg
		}
	}
	if config.Llm != nil {
		if config.Llm.MaxContextTokens > 0 {
			agentConfig.MaxContextTokens = int(config.Llm.MaxContextTokens)
		}
		agentConfig.ReservedOutputTokens = EffectiveOutputReservation(
			config.Llm.Provider, config.Llm.Model,
			int(config.Llm.MaxTokens), int(config.Llm.ReservedOutputTokens),
			int(config.Llm.MaxContextTokens),
		)
		agentConfig.MaxModelContextTokens = int(config.Llm.MaxModelContextTokens)
		agentConfig.MaxTokens = int(config.Llm.MaxTokens)
	}
	if c := config.GetCompressorLlm(); c.GetProvider() != "" {
		agentConfig.CompressorMaxModelContextTokens = int(c.GetMaxModelContextTokens())
	}
	// The fold switch is read here, from the agent's config, and not from the
	// compression profile: a registry agent with no session store builds no
	// profile, and the switch must reach its Config all the same.
	agentConfig.DisableAutoFold = config.GetMemory().GetMemoryCompression().GetDisableAutoFold()
	agentConfig.EnableSelfHealing = config.Metadata["_enable_self_healing"] != "false"
	agentConfig.ToolChangeNote = config.Metadata["_tool_change_note"] == "true"
	ApplyMetadataBehavior(agentConfig, config.Metadata)
	agentConfig.RecoveryConfig = repeatHintRecoveryConfig(config.Metadata)
	if skillsConfig == nil {
		skillsConfig = ResolveSkillsConfig(config)
	}
	agentConfig.SkillsConfig = skillsConfig
	return agentConfig
}

// ResolveSkillsConfig returns the agent's skills config: the YAML form
// stashed in metadata, else the proto field when it is enabled, else nil.
func ResolveSkillsConfig(config *loomv1.AgentConfig) *skills.SkillsConfig {
	if config == nil {
		return nil
	}
	if sc := ExtractSkillsConfig(config.Metadata); sc != nil {
		return sc
	}
	if config.Skills != nil && config.Skills.Enabled {
		return &skills.SkillsConfig{
			Enabled:              config.Skills.Enabled,
			EnabledSkills:        config.Skills.EnabledSkills,
			DisabledSkills:       config.Skills.DisabledSkills,
			MinAutoConfidence:    float64(config.Skills.MinAutoConfidence),
			MaxConcurrentSkills:  int(config.Skills.MaxConcurrentSkills),
			SkillsDir:            config.Skills.SkillsDir,
			ContextBudgetPercent: int(config.Skills.ContextBudgetPercent),
		}
	}
	return nil
}

// resolveSkillsConfig returns the agent's skills config: the YAML form
// stashed in metadata, else the proto field when it is enabled, else nil.
func (r *Registry) resolveSkillsConfig(config *loomv1.AgentConfig) *skills.SkillsConfig {
	sc := ResolveSkillsConfig(config)
	if sc != nil && config != nil && len(config.Metadata) > 0 && config.Metadata["_skills_config"] != "" {
		r.logger.Debug("skills config extracted from metadata",
			zap.Bool("enabled", sc.Enabled),
			zap.String("skills_dir", sc.SkillsDir),
			zap.Int("max_concurrent", sc.MaxConcurrentSkills))
	}
	return sc
}

// buildAgent creates an agent instance from proto configuration
func (r *Registry) buildAgent(ctx context.Context, config *loomv1.AgentConfig) (*Agent, error) {
	config = WithServerMaxTokens(config, r.maxTokens)

	// Decision layer config is validated here as well as in
	// ValidateAgentConfig: RegisterConfig accepts a config without
	// validating it, and an agent-chosen decider endpoint must fail the
	// build rather than be dropped quietly.
	if err := decision.ValidateConfig(config.GetDecision()); err != nil {
		return nil, fmt.Errorf("agent %q: %w", config.GetName(), err)
	}

	// Create LLM provider from config.
	//
	// AgentConfig.ActiveProvider is the named-pool selector for the primary
	// LLM. When the agent supplies no inline llm.provider but does name an
	// active_provider, synthesize an LLMConfig that points createLLMProvider
	// at the matching pool entry. Without this, an agent posting only
	// active_provider silently falls through to the registry's default
	// provider — see the skills-overhaul E2E regression where every dynamic
	// agent ran on the server-default model regardless of the named selector.
	llmCfg := resolvePrimaryLLMConfig(config)
	llmProvider, err := r.createLLMProvider(llmCfg)
	if err != nil {
		return nil, fmt.Errorf("failed to create LLM provider: %w", err)
	}

	// Wrap LLM provider with instrumentation for observability
	if r.tracer != nil {
		llmProvider = llm.NewInstrumentedProvider(llmProvider, r.tracer)
	}

	// WithConfig replaces the whole runtime Config, so apply field options after it.
	skillsConfig := r.resolveSkillsConfig(config)
	opts := []Option{
		WithConfig(RegistryAgentConfig(config, skillsConfig)),
		WithName(config.Name),
	}

	// Create role-specific LLM providers (graceful degradation: warn on error,
	// fall back to the main LLM), except for providers that refuse a fallback
	// (LLMProviderAllowsFallback), which fail the build.
	if config.JudgeLlm != nil && config.JudgeLlm.Provider != "" {
		judgeLLM, err := r.createLLMProvider(config.JudgeLlm)
		if err != nil {
			if !LLMProviderAllowsFallback(config.JudgeLlm.Provider) {
				return nil, fmt.Errorf("judge_llm: provider %s does not allow a fallback LLM: %w", config.JudgeLlm.Provider, err)
			}
			r.logger.Warn("Failed to create judge LLM provider, falling back to main LLM",
				zap.String("agent", config.Name),
				zap.String("provider", config.JudgeLlm.Provider),
				zap.String("model", config.JudgeLlm.Model),
				zap.Error(err))
		} else {
			if r.tracer != nil {
				judgeLLM = llm.NewInstrumentedProvider(judgeLLM, r.tracer)
			}
			opts = append(opts, WithJudgeLLM(judgeLLM))
		}
	}
	if config.OrchestratorLlm != nil && config.OrchestratorLlm.Provider != "" {
		orchLLM, err := r.createLLMProvider(config.OrchestratorLlm)
		if err != nil {
			if !LLMProviderAllowsFallback(config.OrchestratorLlm.Provider) {
				return nil, fmt.Errorf("orchestrator_llm: provider %s does not allow a fallback LLM: %w", config.OrchestratorLlm.Provider, err)
			}
			r.logger.Warn("Failed to create orchestrator LLM provider, falling back to main LLM",
				zap.String("agent", config.Name),
				zap.String("provider", config.OrchestratorLlm.Provider),
				zap.String("model", config.OrchestratorLlm.Model),
				zap.Error(err))
		} else {
			if r.tracer != nil {
				orchLLM = llm.NewInstrumentedProvider(orchLLM, r.tracer)
			}
			opts = append(opts, WithOrchestratorLLM(orchLLM))
		}
	}
	// classifierLLM is captured at function scope so the skills router can
	// use it as a default for hierarchical-discovery routing decisions when
	// no router_model_override is set.
	var classifierLLM LLMProvider
	if config.ClassifierLlm != nil && config.ClassifierLlm.Provider != "" {
		classLLM, err := r.createLLMProvider(config.ClassifierLlm)
		if err != nil {
			if !LLMProviderAllowsFallback(config.ClassifierLlm.Provider) {
				return nil, fmt.Errorf("classifier_llm: provider %s does not allow a fallback LLM: %w", config.ClassifierLlm.Provider, err)
			}
			r.logger.Warn("Failed to create classifier LLM provider, falling back to main LLM",
				zap.String("agent", config.Name),
				zap.String("provider", config.ClassifierLlm.Provider),
				zap.String("model", config.ClassifierLlm.Model),
				zap.Error(err))
		} else {
			if r.tracer != nil {
				classLLM = llm.NewInstrumentedProvider(classLLM, r.tracer)
			}
			classifierLLM = classLLM
			opts = append(opts, WithClassifierLLM(classLLM))
		}
	}
	if config.CompressorLlm != nil && config.CompressorLlm.Provider != "" {
		compLLM, err := r.createLLMProvider(config.CompressorLlm)
		if err != nil {
			if !LLMProviderAllowsFallback(config.CompressorLlm.Provider) {
				return nil, fmt.Errorf("compressor_llm: provider %s does not allow a fallback LLM: %w", config.CompressorLlm.Provider, err)
			}
			r.logger.Warn("Failed to create compressor LLM provider, falling back to main LLM",
				zap.String("agent", config.Name),
				zap.String("provider", config.CompressorLlm.Provider),
				zap.String("model", config.CompressorLlm.Model),
				zap.Error(err))
		} else {
			if r.tracer != nil {
				compLLM = llm.NewInstrumentedProvider(compLLM, r.tracer)
			}
			opts = append(opts, WithCompressorLLM(compLLM))
		}
	}

	// Set system prompt if provided
	if config.SystemPrompt != "" {
		opts = append(opts, WithSystemPrompt(config.SystemPrompt))
	}

	// Set description if provided
	if config.Description != "" {
		opts = append(opts, WithDescription(config.Description))
	}

	if config.Rom != "" {
		opts = append(opts, WithROM(config.Rom))
	}
	if len(config.Metadata) > 0 {
		opts = append(opts, WithMetadata(config.Metadata))
	}

	// Apply pattern config from YAML/proto if provided.
	// Start from Go defaults, then overlay non-zero proto values. Bool fields
	// are applied directly since the YAML parser already merged user values
	// with sensible defaults before populating the proto message.
	if config.Behavior != nil && config.Behavior.Patterns != nil {
		pc := config.Behavior.Patterns
		patternCfg := DefaultPatternConfig()
		patternCfg.Enabled = pc.Enabled
		patternCfg.EnableTracking = pc.EnableTracking
		patternCfg.UseLLMClassifier = pc.UseLlmClassifier
		if pc.MinConfidence > 0 {
			patternCfg.MinConfidence = float64(pc.MinConfidence)
		}
		if pc.MaxPatternsPerTurn > 0 {
			patternCfg.MaxPatternsPerTurn = int(pc.MaxPatternsPerTurn)
		}
		opts = append(opts, WithPatternConfig(patternCfg))
	}

	// Set tracer if provided
	if r.tracer != nil {
		opts = append(opts, WithTracer(r.tracer))
	}

	// Create skills orchestrator if configured (metadata from YAML, or the
	// proto field from the gRPC API; resolved above for the runtime Config).
	if skillsConfig != nil && skillsConfig.Enabled {
		opts = append(opts, r.BuildSkillsOptions(skillsConfig, classifierLLM, llmProvider, config.Name)...)
	}

	// Wire the task subsystem whenever the registry has a manager, so the skill
	// task emitter is reachable for every agent built through this path. It
	// fires on a manage_skills load, for a skill that was not already active
	// for the session, on a goroutine detached from the turn
	// (Agent.emitSkillTasksAsync). The per-agent memory.task_board.enabled flag
	// continues to gate *tool surfacing* downstream
	// (Agent.checkAndRegisterTaskBoardTool, taskBoardPromptSupplement,
	// buildTaskContext) — emission needs only a manager and an activation.
	//
	// We synthesize a disabled TaskBoardConfig when the agent did not
	// declare one, so a.taskBoardConfig is never nil. That keeps the
	// emitter's boardID fallback (skill_task_board_id -> default_board_id
	// -> "") well-defined and avoids requiring agents to opt-in to receive
	// skill-emitted tasks.
	r.mu.RLock()
	taskMgr := r.taskManager
	taskDec := r.taskDecomposer
	gmStore := r.graphMemoryStore
	gmEmbedder := r.graphMemoryEmbedder
	shadowStore := r.decisionShadowStore
	suppressedTools := append([]string(nil), r.suppressedBuiltinTools...)
	r.mu.RUnlock()

	// Decision layer: the agent resolves the configured decider against its
	// own LLMs after options apply; nil config means off.
	opts = append(opts, WithDecisionConfig(config.GetDecision(), shadowStore))
	if taskMgr != nil {
		tbCfg := config.GetMemory().GetTaskBoard()
		if tbCfg == nil {
			tbCfg = &loomv1.TaskBoardConfig{Enabled: false}
		}
		opts = append(opts, WithTaskBoard(taskMgr, taskDec, tbCfg))
	}

	// Wire graph memory SUBSYSTEM when the server has registered a store
	// and the agent didn't explicitly disable it in YAML. tools.minimal /
	// tools.none gates only TOOL surfacing — the extractor runs regardless
	// and routes through the agent's compressor_llm when declared.
	if gmStore != nil {
		gmCfg := config.GetMemory().GetGraphMemory()
		explicitlyDisabled := gmCfg != nil && !gmCfg.Enabled
		if !explicitlyDisabled {
			if gmCfg == nil {
				gmCfg = DefaultGraphMemoryConfig()
			}
			opts = append(opts, WithGraphMemoryStore(gmStore, gmCfg))
			if gmEmbedder != nil {
				opts = append(opts, WithEmbedder(gmEmbedder))
			}
		}
	}

	// Apply server-level tool-surface policy. WithoutBuiltinTool hides a
	// tool from the LLM's tool list without disabling its subsystem.
	for _, name := range suppressedTools {
		opts = append(opts, WithoutBuiltinTool(name))
	}

	// task_list is opt-in: an agent gets it when its configuration lists it
	// in tools.builtin. It is built with the agent, so it is not one of
	// builtin.ByName's tools; the option makes NewAgent register it.
	if config.Tools != nil && slices.Contains(config.Tools.Builtin, "task_list") {
		opts = append(opts, WithTaskList())
	}

	// Create memory with session storage for trace persistence
	var memory *Memory
	var sessionStore SessionStorage
	// Whether the agent's sessions are in the registry's store, which is
	// where the session lease store's database is.
	inRegistryStore := true

	// A store this call opens for the agent (a per-agent SQLite file) is
	// closed when the build fails after it: an agent that is not built must
	// not leave its database file open. The registry's shared store is not
	// this call's to close.
	var ownedStore SessionStorage
	built := false
	defer func() {
		if built || ownedStore == nil {
			return
		}
		if cerr := ownedStore.Close(); cerr != nil {
			r.logger.Warn("Failed to close the session store of an agent that was not built",
				zap.String("agent", config.Name),
				zap.Error(cerr))
		}
	}()

	// Check if per-agent memory configuration is provided
	if config.Memory != nil && config.Memory.Type != "" {
		// Create per-agent session store based on config
		var err error
		sessionStore, err = r.createSessionStore(config.Memory)
		if err != nil {
			r.logger.Warn("Failed to create per-agent session store, using registry default",
				zap.String("agent", config.Name),
				zap.Error(err))
			sessionStore = r.sessionStore
		} else {
			// Only the postgres type is the registry's store; the others
			// are the agent's own file, or no store at all.
			inRegistryStore = config.Memory.Type == "postgres"
			if sessionStore != nil && sessionStore != r.sessionStore {
				ownedStore = sessionStore
			}
		}
	} else {
		// Use registry's default session store
		sessionStore = r.sessionStore
	}

	// With an event log, the session lease row references the session row
	// (holdSessionLease), so an agent that keeps its sessions in memory only
	// would fail every turn when it takes the lease. Such an agent stores
	// its sessions in the registry's session store, the store the event log
	// shares. The event log already writes every LLM and tool call to that
	// database, so this adds no new place where the conversation is kept.
	if sessionStore == nil && r.eventLog != nil {
		if r.sessionStore != nil {
			r.logger.Info("Agent asks for in-memory sessions; the event log needs stored sessions, so the registry's session store is used",
				zap.String("agent", config.Name))
			sessionStore = r.sessionStore
			inRegistryStore = true
		} else {
			r.logger.Warn("Agent has an event log but no session store; every turn will fail to take the session lease",
				zap.String("agent", config.Name))
		}
	}

	if sessionStore != nil {
		memory = NewMemoryWithStore(sessionStore)

		// Configure memory compression if specified
		if config.Memory != nil && config.Memory.MemoryCompression != nil {
			profile, err := ResolveCompressionProfile(config.Memory.MemoryCompression)
			if err != nil {
				r.logger.Error("Invalid memory_compression block; agent not built",
					zap.String("agent", config.Name),
					zap.Error(err))
				return nil, fmt.Errorf("agent %s: memory_compression: %w", config.Name, err)
			}
			memory.SetCompressionProfile(&profile)
			r.logger.Info("Compression profile configured",
				zap.String("agent", config.Name),
				zap.String("profile", profile.Name),
				zap.Int("max_l1_tokens", profile.MaxL1Tokens),
				zap.Int("warning_threshold", profile.WarningThresholdPercent))
		}

		// Set context limits on memory if specified. The reservation is
		// resolved against the request's real max_tokens (§5.1 "usable"), not
		// taken from config alone — the marks must never sit above the
		// provider's refusal line.
		if config.Llm != nil {
			if config.Llm.MaxContextTokens > 0 || config.Llm.ReservedOutputTokens > 0 {
				memory.SetContextLimits(
					int(config.Llm.MaxContextTokens),
					EffectiveOutputReservation(
						config.Llm.Provider, config.Llm.Model,
						int(config.Llm.MaxTokens), int(config.Llm.ReservedOutputTokens),
						int(config.Llm.MaxContextTokens)))
			}
		}

		// Set tracer if provided
		if r.tracer != nil {
			memory.SetTracer(r.tracer)
		}

		opts = append(opts, WithMemory(memory))
	}

	// Set SharedMemory if available for large tool result storage
	if r.sharedMemory != nil {
		opts = append(opts, WithSharedMemory(r.sharedMemory))
	}

	// Inject server dependencies if available
	if r.permissionChecker != nil {
		opts = append(opts, WithPermissionChecker(r.permissionChecker))
	}
	if r.admissionChain != nil {
		opts = append(opts, WithAdmissionHooks(r.admissionChain))
	}
	if r.identityResolver != nil {
		opts = append(opts, WithIdentityResolver(r.identityResolver))
	}
	if r.eventLog != nil {
		opts = append(opts, WithEventLog(r.eventLog))
	}
	// The lease row references the session's row, so the lease is held only
	// for an agent whose sessions are in the registry's store. An agent with
	// its own memory store runs its turns unlocked.
	if r.sessionLeases != nil && sessionStore != nil && inRegistryStore {
		opts = append(opts, WithSessionLeases(r.sessionLeases))
	}

	// Create agent with configuration
	agent := NewAgent(
		nil, // Backend optional with MCP tools
		llmProvider,
		opts...,
	)

	// Configure shared memory threshold from config
	if config.Memory != nil && config.Memory.SharedMemoryThresholdBytes != 0 {
		agent.SetSharedMemoryThreshold(config.Memory.SharedMemoryThresholdBytes)
	}

	// Register workspace tool if artifactStore is available
	if r.artifactStore != nil {
		// Type assert to artifacts.ArtifactStore
		if artifactStore, ok := r.artifactStore.(artifacts.ArtifactStore); ok {
			workspaceTool := shuttle.Tool(builtin.NewWorkspaceTool(artifactStore))
			// Wrap with PromptAwareTool for externalized descriptions
			if agent.prompts != nil {
				workspaceTool = shuttle.NewPromptAwareTool(workspaceTool, agent.prompts, "tools.workspace")
			}
			agent.RegisterTool(workspaceTool)
			r.logger.Debug("Registered workspace tool",
				zap.String("agent", config.Name))
		} else {
			r.logger.Warn("artifactStore does not implement artifacts.ArtifactStore interface",
				zap.String("agent", config.Name))
		}
	}

	// shell_execute is no longer auto-registered
	// Agents that need shell_execute must explicitly list it in config.Tools.Builtin

	// Register MCP tools if configured
	hasMCP := config.Tools != nil && len(config.Tools.Mcp) > 0
	if hasMCP && r.mcpMgr != nil {
		if err := r.registerMCPTools(ctx, agent, config.Tools.Mcp); err != nil {
			return nil, fmt.Errorf("failed to register MCP tools: %w", err)
		}
		r.logger.Debug("MCP tools registered for agent",
			zap.String("agent", config.Name),
			zap.Int("tool_count", len(agent.tools.ListTools())))
	}

	// Register builtin tools based on config (file_write, http_request, grpc_call, etc.)
	// Only register tools explicitly listed in config.Tools.Builtin
	// Pass agent's PromptRegistry for externalized tool descriptions
	if config.Tools != nil && len(config.Tools.Builtin) > 0 {
		// Filter builtin tools based on config
		for _, toolName := range config.Tools.Builtin {
			// The server constructs this tool later with request-scoped session
			// and agent identifiers when the configuration explicitly opts in.
			if toolName == "manage_ephemeral_agents" {
				continue
			}
			if toolName == RunLuaToolName {
				r.registerRunLua(agent, config.Name)
				continue
			}
			if toolName == ManageLuaScriptsToolName {
				continue // registered with the saved-script tools below
			}
			tool := builtin.ByName(toolName)
			if tool != nil {
				// Wrap with PromptAwareTool if prompts registry available
				if agent.prompts != nil {
					key := fmt.Sprintf("tools.%s", toolName)
					tool = shuttle.NewPromptAwareTool(tool, agent.prompts, key)
				}
				agent.RegisterTool(tool)
			} else {
				// Tool not found in builtin, might be a special tool (get_tool_result, etc.)
				// or tool_search - these are registered separately
				r.logger.Debug("Skipping non-builtin tool (may be registered separately)",
					zap.String("tool", toolName),
					zap.String("agent", config.Name))
			}
		}
	}
	// No backward compatibility: empty/missing tools section = zero tools (only workspace auto-registered)

	// Register tool_search for dynamic tool discovery (if tool registry is available AND explicitly requested in config)
	if r.toolRegistry != nil {
		// Check if tool_search is explicitly requested in config
		shouldRegisterToolSearch := false
		if config.Tools != nil && len(config.Tools.Builtin) > 0 {
			for _, toolName := range config.Tools.Builtin {
				if toolName == "tool_search" {
					shouldRegisterToolSearch = true
					break
				}
			}
		}
		// No backward compatibility: tool_search must be explicitly listed in config

		if shouldRegisterToolSearch {
			// The agent's own decision layer (if any) travels with its
			// SearchTool; the shared tool registry holds no router.
			st := toolregistry.NewSearchTool(r.toolRegistry, agent.SearchToolOptions()...)
			// Hide tools the agent's permission policy would refuse, so the model
			// never discovers (and then calls) a disabled tool via tool_search.
			// Read lazily so it reflects the checker regardless of wiring order.
			st.SetToolFilter(func(name string) bool {
				return agent.permissionChecker == nil || agent.permissionChecker.Advertisable(name)
			})
			searchTool := shuttle.Tool(st)
			// Wrap with PromptAwareTool for externalized descriptions
			if agent.prompts != nil {
				searchTool = shuttle.NewPromptAwareTool(searchTool, agent.prompts, "tools.tool_search")
			}
			agent.RegisterTool(searchTool)
			r.logger.Debug("Registered tool_search for agent",
				zap.String("agent", config.Name))
		}

		// Enable dynamic tool registration for discovered MCP tools
		// This allows agents to use tools found via tool_search without explicit config
		// Wrap the MCP manager to satisfy the shuttle.MCPManager interface
		var mcpMgrAdapter shuttle.MCPManager
		if r.mcpMgr != nil {
			mcpMgrAdapter = toolregistry.NewShuttleMCPManager(r.mcpMgr)
		}
		agent.SetToolRegistryForDynamicDiscovery(r.toolRegistry, mcpMgrAdapter)
		r.logger.Debug("Enabled dynamic tool registration for agent",
			zap.String("agent", config.Name))
	}

	// Register custom tools from config
	if config.Tools != nil && len(config.Tools.Custom) > 0 {
		if err := r.registerCustomTools(ctx, agent, config.Tools.Custom); err != nil {
			r.logger.Warn("Failed to register some custom tools",
				zap.String("agent", config.Name),
				zap.Error(err))
		}
	}

	// Filter registered tools to only those specified in config
	// This handles special tools (get_tool_result, recall_conversation, etc.)
	// that are auto-registered by NewAgent() but should respect the config filter
	if config.Tools != nil && len(config.Tools.Builtin) > 0 {
		allowedTools := make(map[string]bool)
		for _, toolName := range config.Tools.Builtin {
			allowedTools[toolName] = true
			// Handle tool name variations (get_error_detail vs get_error_details)
			if toolName == "get_error_detail" {
				allowedTools["get_error_details"] = true
			}
		}
		// decision.expose_tool is how a config asks for the decide builtin;
		// it would be inert if this filter removed the tool it registers.
		if config.GetDecision().GetExposeTool() {
			allowedTools[DecideToolName] = true
		}

		// Get list of currently registered tools
		registeredTools := agent.ListTools()
		for _, toolName := range registeredTools {
			// Skip MCP and custom tools (they're filtered by their own registration logic)
			// Only filter builtin/framework tools
			if !allowedTools[toolName] && !r.isMCPTool(toolName, config) && !r.isCustomTool(toolName, config) {
				agent.UnregisterTool(toolName)
				r.logger.Debug("Unregistered tool not in config.Tools.Builtin",
					zap.String("tool", toolName),
					zap.String("agent", config.Name))
			}
		}
	}

	// Saved Lua scripts register last, after the builtin filter above:
	// lua_<name> tools come from attachments, not from tools.builtin.
	r.registerLuaScripts(ctx, agent, config)

	built = true
	return agent, nil
}

// isMCPTool checks if a tool name belongs to an MCP tool.
// MCP tools use format "serverName:toolName" (e.g., "vantage-mcp:teradata_execute_sql").
func (r *Registry) isMCPTool(toolName string, config *loomv1.AgentConfig) bool {
	if config.Tools == nil || len(config.Tools.Mcp) == 0 {
		return false
	}
	for _, mcpConfig := range config.Tools.Mcp {
		prefix := mcpConfig.Server + ":"
		if strings.HasPrefix(toolName, prefix) {
			return true
		}
	}
	return false
}

// isCustomTool checks if a tool name belongs to a custom tool defined in config.
func (r *Registry) isCustomTool(toolName string, config *loomv1.AgentConfig) bool {
	if config.Tools == nil || len(config.Tools.Custom) == 0 {
		return false
	}
	for _, customTool := range config.Tools.Custom {
		if customTool.Name == toolName {
			return true
		}
	}
	return false
}

// resolvePrimaryLLMConfig returns the LLMConfig that should drive the agent's
// primary LLM. The inline AgentConfig.Llm wins; when its provider is empty
// AgentConfig.ActiveProvider is folded in so a pool-name-only agent config
// resolves the same way an inline {provider: "<pool-name>"} would. The
// returned value is always non-nil so callers can dereference Provider safely.
func resolvePrimaryLLMConfig(config *loomv1.AgentConfig) *loomv1.LLMConfig {
	if config == nil {
		return &loomv1.LLMConfig{}
	}
	if config.Llm == nil {
		if config.ActiveProvider == "" {
			return &loomv1.LLMConfig{}
		}
		return &loomv1.LLMConfig{Provider: config.ActiveProvider}
	}
	if config.Llm.Provider != "" || config.ActiveProvider == "" {
		return config.Llm
	}
	// Clone so we don't mutate the caller's proto. Direct struct copy is
	// unsafe — generated protos embed sync.Mutex via MessageState.
	merged, _ := proto.Clone(config.Llm).(*loomv1.LLMConfig)
	merged.Provider = config.ActiveProvider
	return merged
}

// createLLMProvider creates an LLM provider from configuration.
// Resolution order:
//  1. If config.Provider names a pool entry (injected via SetProviderPool), use it.
//  2. If a registry-level default LLMProvider is set and no per-agent provider is
//     named, use the default.
//  3. Otherwise construct a new provider from the standard provider type names
//     ("anthropic", "bedrock", etc.).
func (r *Registry) createLLMProvider(config *loomv1.LLMConfig) (LLMProvider, error) {
	// Check the named provider pool first.
	// This allows agent configs to reference a pre-built pool entry by name
	// (e.g., provider: "fast") rather than repeating full credentials inline.
	if config.Provider != "" {
		r.mu.RLock()
		pool := r.providerPool
		r.mu.RUnlock()

		if pool != nil {
			if poolProvider, found := pool[config.Provider]; found {
				r.logger.Debug("Using provider pool entry",
					zap.String("name", config.Provider))
				return poolProvider, nil
			}
		}
	}

	// If a default provider is configured and no per-agent provider specified, use it
	if r.llmProvider != nil && config.Provider == "" {
		r.logger.Debug("Using default LLM provider")
		return r.llmProvider, nil
	}

	// Create per-agent provider
	if config.Provider == "" {
		return nil, fmt.Errorf("no LLM provider specified in config")
	}
	if r.llmBuilder != nil {
		return r.llmBuilder(config)
	}

	r.logger.Info("Creating per-agent LLM provider",
		zap.String("provider", config.Provider),
		zap.String("model", config.Model))

	rlCfg := r.buildRateLimiterConfig(config.RateLimit)

	switch config.Provider {
	case "anthropic":
		apiKey := os.Getenv("ANTHROPIC_API_KEY")
		if apiKey == "" {
			return nil, fmt.Errorf("ANTHROPIC_API_KEY environment variable not set")
		}
		return anthropic.NewClient(anthropic.Config{
			APIKey:            apiKey,
			Model:             config.Model,
			MaxTokens:         int(config.MaxTokens),
			Temperature:       float64(config.Temperature),
			RateLimiterConfig: rlCfg,
		}), nil

	case "bedrock":
		region := os.Getenv("AWS_REGION")
		if region == "" {
			region = "us-west-2"
		}
		profile := os.Getenv("AWS_PROFILE")
		if profile == "" {
			profile = "default"
		}
		return bedrock.NewClientForModel(bedrock.Config{
			Region:            region,
			Profile:           profile,
			ModelID:           config.Model,
			MaxTokens:         int(config.MaxTokens),
			Temperature:       float64(config.Temperature),
			RateLimiterConfig: rlCfg,
		})

	case "bedrock-mantle":
		// Bedrock API key is opt-in via BEDROCK_MANTLE_API_KEY; without it every
		// request is SigV4-signed from the default AWS credential chain
		// (AWS_PROFILE, env keys, SSO, IAM role).
		region := os.Getenv("BEDROCK_MANTLE_REGION")
		if region == "" {
			region = os.Getenv("AWS_REGION")
		}
		client, err := bedrockmantle.NewClientForModel(bedrockmantle.Config{
			Region:            region,
			Endpoint:          os.Getenv("BEDROCK_MANTLE_ENDPOINT"),
			APIKey:            os.Getenv("BEDROCK_MANTLE_API_KEY"),
			Model:             config.Model,
			MaxTokens:         int(config.MaxTokens),
			Temperature:       float64(config.Temperature),
			RateLimiterConfig: rlCfg,
		})
		if err != nil {
			return nil, err
		}
		return client, nil

	case llm.ProviderVercelAIGateway, llm.ProviderVercelAIGatewayAlias:
		// Credentials from the environment, as for every provider on this path:
		// LOOM_LLM_VERCEL_GATEWAY_API_KEY, then AI_GATEWAY_API_KEY; the
		// endpoint from VERCEL_AI_GATEWAY_ENDPOINT (empty = global host).
		client, err := vercelgateway.NewClient(vercelgateway.Config{
			Endpoint:          os.Getenv("VERCEL_AI_GATEWAY_ENDPOINT"),
			APIKey:            vercelgateway.ResolveAPIKey(""),
			Model:             config.Model,
			MaxTokens:         int(config.MaxTokens),
			Temperature:       float64(config.Temperature),
			Routing:           vercelgateway.RoutingFromProto(config.GatewayRouting),
			RateLimiterConfig: rlCfg,
		})
		if err != nil {
			return nil, err
		}
		return client, nil

	case "ollama":
		endpoint := os.Getenv("OLLAMA_ENDPOINT")
		if endpoint == "" {
			endpoint = "http://localhost:11434"
		}
		return ollama.NewClient(ollama.Config{
			Endpoint:          endpoint,
			Model:             config.Model,
			MaxTokens:         int(config.MaxTokens),
			Temperature:       float64(config.Temperature),
			Seed:              config.Seed,
			RateLimiterConfig: rlCfg,
		}), nil

	case "openai":
		apiKey := os.Getenv("OPENAI_API_KEY")
		if apiKey == "" {
			return nil, fmt.Errorf("OPENAI_API_KEY environment variable not set")
		}
		return openai.NewClient(openai.Config{
			APIKey:            apiKey,
			Model:             config.Model,
			MaxTokens:         int(config.MaxTokens),
			Temperature:       float64(config.Temperature),
			RateLimiterConfig: rlCfg,
		}), nil

	case "litellm":
		endpoint := os.Getenv("LITELLM_ENDPOINT")
		if endpoint == "" {
			endpoint = os.Getenv("LITELLM_BASE_URL")
		}
		return litellm.NewClient(litellm.Config{
			Endpoint:          endpoint,
			APIKey:            os.Getenv("LITELLM_API_KEY"),
			Model:             config.Model,
			MaxTokens:         int(config.MaxTokens),
			Temperature:       float64(config.Temperature),
			RateLimiterConfig: rlCfg,
		}), nil

	case "azure-openai", "azureopenai":
		apiKey := os.Getenv("AZURE_OPENAI_API_KEY")
		if apiKey == "" {
			return nil, fmt.Errorf("AZURE_OPENAI_API_KEY environment variable not set")
		}
		endpoint := os.Getenv("AZURE_OPENAI_ENDPOINT")
		if endpoint == "" {
			return nil, fmt.Errorf("AZURE_OPENAI_ENDPOINT environment variable not set")
		}
		azCfg := azureopenai.Config{
			APIKey:            apiKey,
			Endpoint:          endpoint,
			DeploymentID:      config.Model,
			MaxTokens:         int(config.MaxTokens),
			Temperature:       float64(config.Temperature),
			RateLimiterConfig: rlCfg,
		}
		if scheduler.Enabled() {
			azCfg.CapacityObserver = scheduler.Default().For(
				"azure-openai|"+endpoint+"|"+config.Model, scheduler.Config{})
		}
		return azureopenai.NewClient(azCfg)

	case "mistral":
		apiKey := os.Getenv("MISTRAL_API_KEY")
		if apiKey == "" {
			return nil, fmt.Errorf("MISTRAL_API_KEY environment variable not set")
		}
		return mistral.NewClient(mistral.Config{
			APIKey:            apiKey,
			Model:             config.Model,
			MaxTokens:         int(config.MaxTokens),
			Temperature:       float64(config.Temperature),
			RateLimiterConfig: rlCfg,
		}), nil

	case "gemini":
		apiKey := os.Getenv("GEMINI_API_KEY")
		if apiKey == "" {
			return nil, fmt.Errorf("GEMINI_API_KEY environment variable not set")
		}
		return gemini.NewClient(gemini.Config{
			APIKey:            apiKey,
			Model:             config.Model,
			MaxTokens:         int(config.MaxTokens),
			Temperature:       float64(config.Temperature),
			RateLimiterConfig: rlCfg,
		}), nil

	case "huggingface":
		apiKey := os.Getenv("HUGGINGFACE_API_KEY")
		if apiKey == "" {
			apiKey = os.Getenv("HUGGINGFACE_TOKEN") // backward compat
		}
		if apiKey == "" {
			return nil, fmt.Errorf("HUGGINGFACE_API_KEY environment variable not set")
		}
		return huggingface.NewClient(huggingface.Config{
			Token:             apiKey,
			Model:             config.Model,
			MaxTokens:         int(config.MaxTokens),
			Temperature:       float64(config.Temperature),
			RateLimiterConfig: rlCfg,
		}), nil

	default:
		return nil, fmt.Errorf("unsupported LLM provider: %s", config.Provider)
	}
}

// buildRateLimiterConfig converts the proto LLMRateLimitConfig to the llm package config.
// When proto config is nil, returns enabled-by-default config (zero fields → provider defaults).
// When proto config has disabled=true, returns a disabled rate limiter config.
// Non-zero numeric fields override the provider defaults set by NewRateLimiter().
func (r *Registry) buildRateLimiterConfig(proto *loomv1.LLMRateLimitConfig) llm.RateLimiterConfig {
	return BuildRateLimiterConfig(proto, r.logger)
}

// BuildRateLimiterConfig converts the proto LLMRateLimitConfig to the llm
// package config. Exported so every client-construction path (the agent
// registry and looms' custom-LLM path) applies identical rate-limit
// semantics — a client built without this is unthrottled and, because 429
// retry lives inside the limiter, also retry-less (issue #348).
func BuildRateLimiterConfig(proto *loomv1.LLMRateLimitConfig, logger *zap.Logger) llm.RateLimiterConfig {
	cfg := llm.RateLimiterConfig{
		Enabled: true,
		Logger:  logger,
		// All numeric fields left at zero → NewRateLimiter() fills them from DefaultRateLimiterConfig()
	}

	if proto == nil {
		return cfg
	}

	if proto.Disabled {
		cfg.Enabled = false
		return cfg
	}

	if proto.RequestsPerSecond > 0 {
		cfg.RequestsPerSecond = proto.RequestsPerSecond
	}
	if proto.TokensPerMinute > 0 {
		cfg.TokensPerMinute = proto.TokensPerMinute
	}
	if proto.BurstCapacity > 0 {
		// Clamp BurstCapacity so that later calculations (e.g., queueCap = BurstCapacity*2)
		// cannot overflow an int on any supported platform.
		maxInt := int64(int(^uint(0) >> 1))
		maxSafeBurst := maxInt / 2
		burst := int64(proto.BurstCapacity)
		if burst > maxSafeBurst {
			burst = maxSafeBurst
		}
		cfg.BurstCapacity = int(burst)
	}
	if proto.MinDelayMs > 0 {
		cfg.MinDelay = time.Duration(proto.MinDelayMs) * time.Millisecond
	}
	if proto.MaxRetries > 0 {
		cfg.MaxRetries = int(proto.MaxRetries)
	}
	if proto.RetryBackoffMs > 0 {
		cfg.RetryBackoff = time.Duration(proto.RetryBackoffMs) * time.Millisecond
	}
	if proto.QueueTimeoutSeconds > 0 {
		cfg.QueueTimeout = time.Duration(proto.QueueTimeoutSeconds) * time.Second
	}

	return cfg
}

// registerMCPTools registers MCP tools for an agent
func (r *Registry) registerMCPTools(ctx context.Context, agent *Agent, mcpConfigs []*loomv1.MCPToolConfig) error {
	for _, mcpConfig := range mcpConfigs {
		// Check if we should register all tools (empty list or wildcard "*")
		shouldRegisterAll := len(mcpConfig.Tools) == 0 ||
			(len(mcpConfig.Tools) == 1 && mcpConfig.Tools[0] == "*")

		if shouldRegisterAll {
			// Register all tools from server
			if err := agent.RegisterMCPServer(ctx, r.mcpMgr, mcpConfig.Server); err != nil {
				r.logger.Error("Failed to register MCP server",
					zap.String("server", mcpConfig.Server),
					zap.Error(err))
				return err
			}
		} else {
			// Register specific tools
			for _, toolName := range mcpConfig.Tools {
				if err := agent.RegisterMCPTool(ctx, r.mcpMgr, mcpConfig.Server, toolName); err != nil {
					r.logger.Error("Failed to register MCP tool",
						zap.String("server", mcpConfig.Server),
						zap.String("tool", toolName),
						zap.Error(err))
					return err
				}
			}
		}
	}
	return nil
}

// createSessionStore creates a session store based on memory configuration.
// Supports per-agent memory isolation with different storage backends.
func (r *Registry) createSessionStore(memConfig *loomv1.MemoryConfig) (SessionStorage, error) {
	switch memConfig.Type {
	case "memory", "":
		// In-memory storage - return nil to use in-memory sessions
		return nil, nil

	case "sqlite":
		// SQLite file-based storage
		dbPath := memConfig.Path
		if dbPath == "" {
			return nil, fmt.Errorf("memory.path required for sqlite storage")
		}

		// Expand ~ to home directory
		if strings.HasPrefix(dbPath, "~/") {
			home, err := os.UserHomeDir()
			if err != nil {
				return nil, fmt.Errorf("failed to get home directory: %w", err)
			}
			dbPath = filepath.Join(home, dbPath[2:])
		}

		// Create parent directory if needed
		dir := filepath.Dir(dbPath)
		if err := os.MkdirAll(dir, 0750); err != nil {
			return nil, fmt.Errorf("failed to create memory directory: %w", err)
		}

		// Create session store with encryption config
		// TODO: Add per-agent encryption config in proto if needed
		// For now, per-agent stores inherit encryption from env var
		store, err := NewSessionStoreWithConfig(DBConfig{
			Path:            dbPath,
			EncryptDatabase: false, // Opt-in per agent via config
			EncryptionKey:   "",    // Use LOOM_DB_KEY env var if encryption enabled
		}, r.tracer)
		if err != nil {
			return nil, fmt.Errorf("failed to create session store: %w", err)
		}

		r.logger.Info("Created per-agent session store",
			zap.String("type", "sqlite"),
			zap.String("path", dbPath))

		return store, nil

	case "postgres":
		// PostgreSQL storage: use the shared session store from the storage backend
		if r.sessionStore != nil {
			r.logger.Info("Using shared PostgreSQL session store for agent")
			return r.sessionStore, nil
		}
		return nil, fmt.Errorf("postgres session store requires SessionStore in RegistryConfig")

	default:
		return nil, fmt.Errorf("unsupported memory type: %s (use 'memory', 'sqlite', or 'postgres')", memConfig.Type)
	}
}

// registerCustomTools registers custom tools from configuration.
// Custom tools can be loaded from Go plugins or other dynamic sources.
func (r *Registry) registerCustomTools(ctx context.Context, agent *Agent, customConfigs []*loomv1.CustomToolConfig) error {
	for _, customConfig := range customConfigs {
		if customConfig.Name == "" {
			r.logger.Warn("Skipping custom tool with empty name")
			continue
		}
		if _, ok := LuaScriptFromImplementation(customConfig.Implementation); ok {
			continue // a saved Lua script; registered by registerLuaScripts
		}

		// Log that custom tool loading is not yet fully implemented
		// In the future, this could:
		// 1. Load Go plugins from customConfig.Implementation path
		// 2. Parse tool definitions from JSON/YAML files
		// 3. Connect to external tool servers
		r.logger.Warn("Custom tool configuration detected but dynamic tool loading not yet implemented",
			zap.String("tool", customConfig.Name),
			zap.String("implementation", customConfig.Implementation))

		// For now, we skip custom tools - users should use MCP servers or builtin tools
		// Future implementation would load and register the tool here
	}

	return nil
}

// StartAgent starts a stopped agent by name or GUID
func (r *Registry) StartAgent(ctx context.Context, nameOrID string) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	// Try GUID lookup first
	info, exists := r.agentInfo[nameOrID]
	if !exists {
		// Fall back to name lookup
		agentID, nameExists := r.agentsByName[nameOrID]
		if !nameExists {
			return fmt.Errorf("agent not found: %s", nameOrID)
		}
		info, exists = r.agentInfo[agentID]
		if !exists {
			return fmt.Errorf("agent not found: %s", nameOrID)
		}
	}

	if info.Status == "running" {
		return fmt.Errorf("agent %s is already running", info.Name)
	}

	info.Status = "running"
	info.UpdatedAt = time.Now()

	r.logger.Info("Agent started",
		zap.String("name", info.Name),
		zap.String("id", info.ID))

	return nil
}

// StopAgent stops a running agent by name or GUID
func (r *Registry) StopAgent(ctx context.Context, nameOrID string) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	// Try GUID lookup first
	info, exists := r.agentInfo[nameOrID]
	if !exists {
		// Fall back to name lookup
		agentID, nameExists := r.agentsByName[nameOrID]
		if !nameExists {
			return fmt.Errorf("agent not found: %s", nameOrID)
		}
		info, exists = r.agentInfo[agentID]
		if !exists {
			return fmt.Errorf("agent not found: %s", nameOrID)
		}
	}

	if info.Status != "running" {
		return fmt.Errorf("agent %s is not running", info.Name)
	}

	info.Status = "stopped"
	info.UpdatedAt = time.Now()

	r.logger.Info("Agent stopped",
		zap.String("name", info.Name),
		zap.String("id", info.ID))

	return nil
}

// RemoveAgentRuntime removes the in-memory agent instance from the registry
// without deleting database records or config files. This is used during
// agent reload to clear the "already running" check before recreating.
func (r *Registry) RemoveAgentRuntime(name string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.agents, name)
}

// GetAgent returns a running agent instance by name or GUID
func (r *Registry) GetAgent(ctx context.Context, nameOrID string) (*Agent, error) {
	// First try direct name lookup
	r.mu.RLock()
	agent, exists := r.agents[nameOrID]
	_, hasConfig := r.configs[nameOrID]
	r.mu.RUnlock()

	if exists {
		return agent, nil
	}

	if hasConfig {
		// Lazily create agent from config
		return r.CreateAgent(ctx, nameOrID)
	}

	// Not found by name - try GUID lookup
	r.mu.RLock()
	info, guidExists := r.agentInfo[nameOrID]
	r.mu.RUnlock()

	if !guidExists {
		return nil, fmt.Errorf("agent not found: %s", nameOrID)
	}

	// Found by GUID - try to get by name
	name := info.Name
	r.mu.RLock()
	agent, exists = r.agents[name]
	_, hasConfig = r.configs[name]
	r.mu.RUnlock()

	if exists {
		return agent, nil
	}

	if hasConfig {
		// Lazily create agent from config
		return r.CreateAgent(ctx, name)
	}

	return nil, fmt.Errorf("agent not found or not running: %s", nameOrID)
}

// CreateEphemeralAgent creates a temporary agent based on a role.
// This implements the collaboration.AgentFactory interface.
// The agent is NOT registered and caller must manage its lifecycle.
//
// Ephemeral agents receive stable GUIDs for tracking and observability,
// but are NOT persisted to the database since they're temporary.
func (r *Registry) CreateEphemeralAgent(ctx context.Context, role string) (*Agent, error) {
	agentName := fmt.Sprintf("ephemeral-%s", role)

	// For now, create a basic agent with the default LLM provider
	// TODO: Look up role-specific ephemeral policies from configs
	// TODO: Apply template configuration from policy
	// TODO: Track ephemeral agent spawns and costs

	if r.llmProvider == nil {
		return nil, fmt.Errorf("cannot create ephemeral agent: no LLM provider configured")
	}

	// Create basic agent - it gets an ephemeral UUID from NewAgent
	agent := NewAgent(
		nil, // Backend optional
		r.llmProvider,
		WithName(agentName),
		WithDescription(fmt.Sprintf("Ephemeral agent for role: %s", role)),
	)

	// Ephemeral agents keep their NewAgent UUID (not persisted to DB)
	agentID := agent.GetID()

	r.logger.Info("Creating ephemeral agent",
		zap.String("role", role),
		zap.String("id", agentID),
		zap.String("name", agentName))

	// Track ephemeral agent in memory (not persisted to DB)
	// This allows GetAgentInfo to work with ephemeral agents
	info := &AgentInstanceInfo{
		ID:        agentID,
		Name:      agentName,
		Status:    "running",
		CreatedAt: time.Now(),
		UpdatedAt: time.Now(),
	}

	r.mu.Lock()
	r.agentInfo[agentID] = info
	r.agentsByName[agentName] = agentID
	// Note: NOT adding to r.agents map since caller manages lifecycle
	r.mu.Unlock()

	r.logger.Info("Ephemeral agent created",
		zap.String("role", role),
		zap.String("id", agentID),
		zap.String("name", agentName))

	return agent, nil
}

// GetAgentInfo returns information about an agent by name or GUID.
// Supports both stable GUID lookups and legacy name-based lookups.
func (r *Registry) GetAgentInfo(nameOrID string) (*AgentInstanceInfo, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	// Try GUID lookup first
	info, exists := r.agentInfo[nameOrID]
	if exists {
		return info, nil
	}

	// Fall back to name lookup
	agentID, exists := r.agentsByName[nameOrID]
	if exists {
		info, exists = r.agentInfo[agentID]
		if exists {
			return info, nil
		}
	}

	return nil, fmt.Errorf("agent not found: %s", nameOrID)
}

// GetAgentByID returns information about an agent by GUID only.
// Use this when you specifically need GUID-based lookup without name fallback.
func (r *Registry) GetAgentByID(id string) (*AgentInstanceInfo, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	info, exists := r.agentInfo[id]
	if !exists {
		return nil, fmt.Errorf("agent not found with ID: %s", id)
	}

	return info, nil
}

// ListAgents returns all registered agents
func (r *Registry) ListAgents() []*AgentInstanceInfo {
	r.mu.RLock()
	defer r.mu.RUnlock()

	infos := make([]*AgentInstanceInfo, 0, len(r.agentInfo))
	for _, info := range r.agentInfo {
		infos = append(infos, info)
	}

	return infos
}

// ListConfigs returns all loaded agent configurations (including non-instantiated agents)
func (r *Registry) ListConfigs() []*loomv1.AgentConfig {
	r.mu.RLock()
	defer r.mu.RUnlock()

	configs := make([]*loomv1.AgentConfig, 0, len(r.configs))
	for _, config := range r.configs {
		configs = append(configs, config)
	}

	return configs
}

// GetConfig returns the config for a specific agent by name
func (r *Registry) GetConfig(name string) *loomv1.AgentConfig {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.configs[name]
}

// GraphMemoryEnabledFor reports whether graph memory is enabled for the agent
// identified by GUID or name. Mirrors the server's subsystem wiring rule: on
// unless the YAML explicitly sets memory.graph_memory.enabled: false. Unknown
// agents (not registered, or ephemeral) resolve to the default-on behavior.
func (r *Registry) GraphMemoryEnabledFor(nameOrID string) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()

	name := nameOrID
	if info, ok := r.agentInfo[nameOrID]; ok {
		name = info.Name
	}
	cfg, ok := r.configs[name]
	if !ok || cfg == nil {
		return true
	}
	gm := cfg.GetMemory().GetGraphMemory()
	return gm == nil || gm.Enabled
}

// DeleteAgent removes an agent by name or GUID
func (r *Registry) DeleteAgent(ctx context.Context, nameOrID string, force bool) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	// Try GUID lookup first
	info, exists := r.agentInfo[nameOrID]
	if !exists {
		// Fall back to name lookup
		agentID, nameExists := r.agentsByName[nameOrID]
		if !nameExists {
			return fmt.Errorf("agent not found: %s", nameOrID)
		}
		info, exists = r.agentInfo[agentID]
		if !exists {
			return fmt.Errorf("agent not found: %s", nameOrID)
		}
	}

	// Check if agent is running
	if info.Status == "running" && !force {
		return fmt.Errorf("agent %s is running, use force=true to delete", info.Name)
	}

	// Remove from runtime
	configPath := r.agentConfigPathLocked(info.Name)
	delete(r.agents, info.Name)
	delete(r.agentInfo, info.ID)
	delete(r.agentsByName, info.Name)
	delete(r.configs, info.Name)
	delete(r.configPaths, info.Name)
	delete(r.storedConfigs, info.Name)
	delete(r.storedSources, info.Name)

	// Delete from database
	_, err := r.db.Exec("DELETE FROM agents WHERE id = ?", info.ID)
	if err != nil {
		r.logger.Warn("Failed to delete agent from database",
			zap.String("id", info.ID),
			zap.Error(err))
	}

	// Delete config file
	if err := removeFile(configPath); err != nil {
		r.logger.Warn("Failed to delete config file",
			zap.String("path", configPath),
			zap.Error(err))
	}

	r.logger.Info("Agent deleted",
		zap.String("name", info.Name),
		zap.String("id", info.ID))

	return nil
}

// agentConfigPathLocked returns the recorded source path for name, or the
// default agents/<name>.yaml path when none was recorded. Must be called with
// r.mu held.
func (r *Registry) agentConfigPathLocked(name string) string {
	if p := r.configPaths[name]; p != "" {
		return p
	}
	return filepath.Join(r.configDir, "agents", name+".yaml")
}

// agentForConfigPathLocked returns the agent name bound to path, if any.
// Must be called with r.mu held.
func (r *Registry) agentForConfigPathLocked(path string) (string, bool) {
	cleaned := filepath.Clean(path)
	for agentName, recordedPath := range r.configPaths {
		if filepath.Clean(recordedPath) == cleaned {
			return agentName, true
		}
	}
	return "", false
}

// OwnsRuntimeAgent reports whether the registry built the active agent instance.
func (r *Registry) OwnsRuntimeAgent(ag *Agent) bool {
	if ag == nil {
		return false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.agents[ag.GetName()] == ag
}

// ReloadAgent hot-reloads an agent's configuration by name or GUID
func (r *Registry) ReloadAgent(ctx context.Context, nameOrID string) error {
	r.mu.RLock()

	// Try GUID lookup first
	info, exists := r.agentInfo[nameOrID]
	if !exists {
		// Fall back to name lookup
		agentID, nameExists := r.agentsByName[nameOrID]
		if !nameExists {
			r.mu.RUnlock()
			return fmt.Errorf("agent not found: %s", nameOrID)
		}
		info, exists = r.agentInfo[agentID]
		if !exists {
			r.mu.RUnlock()
			return fmt.Errorf("agent not found: %s", nameOrID)
		}
	}
	configPath := r.agentConfigPathLocked(info.Name)
	r.mu.RUnlock()

	// Reload config from file
	config, err := LoadAgentConfig(configPath)
	if err != nil {
		return fmt.Errorf("failed to reload config: %w", err)
	}

	return r.reloadAgentWithConfig(ctx, nameOrID, config)
}

// reloadAgentWithConfig validates config and atomically rebuilds and replaces
// the registered agent identified by nameOrID.
func (r *Registry) reloadAgentWithConfig(ctx context.Context, nameOrID string, config *loomv1.AgentConfig) error {
	r.mu.RLock()
	info, exists := r.agentInfo[nameOrID]
	if !exists {
		agentID, nameExists := r.agentsByName[nameOrID]
		if !nameExists {
			r.mu.RUnlock()
			return fmt.Errorf("agent not found: %s", nameOrID)
		}
		info, exists = r.agentInfo[agentID]
		if !exists {
			r.mu.RUnlock()
			return fmt.Errorf("agent not found: %s", nameOrID)
		}
	}
	name, id := info.Name, info.ID
	wasRunning := info.Status == "running"
	previousAgent := r.agents[name]
	previousConfig := r.configs[name]
	r.mu.RUnlock()

	if err := ValidateAgentConfig(config); err != nil {
		return fmt.Errorf("invalid config: %w", err)
	}
	if config.Name != name {
		return fmt.Errorf("reloaded config name %q differs from agent %q", config.Name, name)
	}

	var replacement *Agent
	if previousAgent != nil || wasRunning {
		var err error
		replacement, err = r.buildAgent(ctx, config)
		if err != nil {
			return fmt.Errorf("failed to rebuild agent: %w", err)
		}
		replacement.SetID(id)
	}

	r.mu.Lock()
	current, exists := r.agentInfo[id]
	if !exists || current.Name != name || r.agentsByName[name] != id ||
		r.agents[name] != previousAgent || r.configs[name] != previousConfig {
		r.mu.Unlock()
		return fmt.Errorf("agent %q: %w", name, ErrAgentChanged)
	}
	if current.Status == "running" && replacement == nil {
		r.mu.Unlock()
		return fmt.Errorf("agent %q is running without a runtime instance", name)
	}
	r.configs[name] = config
	current.UpdatedAt = time.Now()
	if replacement != nil {
		r.agents[name] = replacement
	}
	r.mu.Unlock()

	r.logger.Info("Agent config reloaded",
		zap.String("name", name),
		zap.String("id", id))

	return nil
}

// SetReloadCallback sets the callback function to be called when an agent config changes.
// The callback receives the agent name and new configuration, and should update the running agent.
func (r *Registry) SetReloadCallback(cb ReloadCallback) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.onReload = cb
}

// HasReloadCallback reports whether file reloads are handled by the host server.
func (r *Registry) HasReloadCallback() bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.onReload != nil
}

// SetSharedMemory sets the SharedMemoryStore for agents created by this registry.
// This must be called after registry creation if agents need access to shared memory
// for large tool result storage.
func (r *Registry) SetSharedMemory(sharedMemory interface{}) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sharedMemory = sharedMemory
}

// ForceReload manually triggers a reload for the specified agent.
// This bypasses the file watcher and directly calls the reload callback.
// Useful for programmatic reloads (e.g., after metaagent creates an agent) or
// when file watchers are unreliable (e.g., macOS fsnotify issues).
func (r *Registry) ForceReload(ctx context.Context, name string) error {
	r.mu.RLock()
	if info, exists := r.agentInfo[name]; exists {
		name = info.Name
	}
	configPath := r.agentConfigPathLocked(name)
	callback := r.onReload
	r.mu.RUnlock()

	// Load config from file
	config, err := LoadAgentConfig(configPath)
	if err != nil {
		return fmt.Errorf("failed to load config: %w", err)
	}

	// Validate config
	if err := ValidateAgentConfig(config); err != nil {
		return fmt.Errorf("invalid config: %w", err)
	}
	if config.Name != name {
		return fmt.Errorf("reloaded config name %q differs from agent %q", config.Name, name)
	}

	// Without a host callback the registry rebuilds the agent itself and
	// commits the config together with the rebuilt agent.
	if callback == nil {
		if err := r.reloadAgentWithConfig(ctx, name, config); err != nil {
			return fmt.Errorf("failed to reload agent: %w", err)
		}
		r.mu.Lock()
		r.configPaths[name] = configPath
		r.mu.Unlock()
		r.recordSourceFile(ctx, configPath, []string{name}, nil)
		return nil
	}

	// Get agent GUID for callback
	agentGUID := ""
	if info, err := r.GetAgentInfo(name); err == nil {
		agentGUID = info.ID
	} else {
		r.logger.Warn("Could not get GUID for force-reload callback",
			zap.String("agent", name),
			zap.Error(err))
	}

	if err := callback(name, agentGUID, config); err != nil {
		return fmt.Errorf("reload callback failed: %w", err)
	}
	// Record the config only once the callback has replaced the agent, so a
	// failed reload leaves the config that matches the agent still running.
	r.mu.Lock()
	r.configs[name] = config
	r.configPaths[name] = configPath
	r.mu.Unlock()
	r.recordSourceFile(ctx, configPath, []string{name}, nil)
	r.logger.Info("Agent force-reloaded successfully", zap.String("agent", name))
	return nil
}

// WatchConfigs watches for config file changes and auto-reloads agents.
//
// Note: fsnotify behavior varies by platform. On Darwin (macOS), the underlying
// FSEvents/kqueue implementation may not reliably detect file modifications in all cases.
// The callback mechanism is solid, but file change detection may require investigation
// or alternative approaches (e.g., polling, explicit reload triggers) on macOS.
func (r *Registry) WatchConfigs(ctx context.Context) error {
	agentsDir := filepath.Join(r.configDir, "agents")
	if err := r.watcher.Add(agentsDir); err != nil {
		return fmt.Errorf("failed to watch agents directory: %w", err)
	}

	// Also watch workflows directory
	workflowsDir := filepath.Join(r.configDir, "workflows")
	if err := os.MkdirAll(workflowsDir, 0750); err != nil {
		r.logger.Warn("Failed to create workflows directory", zap.Error(err))
	} else if err := r.watcher.Add(workflowsDir); err != nil {
		r.logger.Warn("Failed to watch workflows directory", zap.Error(err))
	} else {
		r.logger.Info("Started watching workflow configs", zap.String("dir", workflowsDir))
	}

	r.logger.Info("Started watching agent configs", zap.String("dir", agentsDir))

	for {
		select {
		case event, ok := <-r.watcher.Events:
			if !ok {
				return nil
			}

			// Handle both file creation and modification events
			if event.Op&(fsnotify.Write|fsnotify.Create) != 0 {
				filename := filepath.Base(event.Name)

				// Check if this is the .reload trigger file
				if filename == ".reload" {
					r.logger.Info("Reload trigger detected, scanning for new agents")

					// Rescan directory for all config files
					if err := r.LoadAgents(ctx); err != nil {
						r.logger.Error("Failed to reload agents", zap.Error(err))
						continue
					}

					// Call reload callback for each newly discovered agent
					r.mu.RLock()
					callback := r.onReload
					configs := make(map[string]*loomv1.AgentConfig)
					for name, config := range r.configs {
						configs[name] = config
					}
					r.mu.RUnlock()

					if callback != nil {
						for name, config := range configs {
							// Get agent GUID for callback
							agentGUID := ""
							if info, err := r.GetAgentInfo(name); err == nil {
								agentGUID = info.ID
							}

							if err := callback(name, agentGUID, config); err != nil {
								r.logger.Debug("Agent already loaded or callback failed",
									zap.String("agent", name),
									zap.String("guid", agentGUID),
									zap.Error(err))
							}
						}
					}
					continue
				}

				// Skip directories and non-YAML files
				ext := filepath.Ext(filename)
				if ext != ".yaml" && ext != ".yml" {
					continue
				}

				// Check if it's a directory (fsnotify can trigger for directories)
				info, err := os.Stat(event.Name)
				if err != nil || info.IsDir() {
					continue
				}

				// Config file changed
				name := filename[:len(filename)-len(ext)] // Remove .yaml/.yml extension

				r.logger.Info("Config file changed, reloading",
					zap.String("file", event.Name),
					zap.String("agent", name))

				// Determine if this is a workflow or agent config
				workflowsDir := filepath.Join(r.configDir, "workflows")
				isWorkflow := strings.Contains(event.Name, workflowsDir)

				if isWorkflow {
					// Load workflow agents
					configs, err := LoadWorkflowAgents(event.Name, r.llmProvider)
					if err != nil {
						r.logger.Error("Failed to load workflow file",
							zap.String("workflow", name),
							zap.Error(err))
						continue
					}

					// Register and reload all agents from this workflow
					r.mu.RLock()
					callback := r.onReload
					r.mu.RUnlock()

					for _, config := range configs {
						// Validate config
						if err := ValidateAgentConfig(config); err != nil {
							r.logger.Error("Invalid workflow agent config",
								zap.String("workflow", name),
								zap.String("agent", config.Name),
								zap.Error(err))
							continue
						}

						// Call reload callback if set
						if callback != nil {
							// Get agent GUID for callback
							agentGUID := ""
							if info, err := r.GetAgentInfo(config.Name); err == nil {
								agentGUID = info.ID
							}

							if err := callback(config.Name, agentGUID, config); err != nil {
								r.logger.Error("Workflow agent reload callback failed",
									zap.String("workflow", name),
									zap.String("agent", config.Name),
									zap.String("guid", agentGUID),
									zap.Error(err))
							} else {
								r.mu.Lock()
								r.configs[config.Name] = config
								r.mu.Unlock()
								r.logger.Info("Workflow agent reloaded successfully",
									zap.String("workflow", name),
									zap.String("agent", config.Name),
									zap.String("guid", agentGUID))
							}
						} else {
							if _, err := r.GetAgentInfo(config.Name); err != nil {
								r.mu.Lock()
								r.configs[config.Name] = config
								r.mu.Unlock()
								continue
							}
							// Fallback to internal reload if no callback set:
							// commits the config together with the rebuilt agent.
							if err := r.reloadAgentWithConfig(ctx, config.Name, config); err != nil {
								r.logger.Error("Failed to reload workflow agent",
									zap.String("workflow", name),
									zap.String("agent", config.Name),
									zap.Error(err))
							}
						}
					}
				} else {
					r.reloadAgentFile(ctx, event.Name, name)
				}
			}

		case err, ok := <-r.watcher.Errors:
			if !ok {
				return nil
			}
			r.logger.Error("Watcher error", zap.Error(err))

		case <-ctx.Done():
			r.logger.Info("Stopping config watcher")
			return nil
		}
	}
}

// reloadAgentFile applies a changed agent YAML file. The registry config is
// updated only after the reload succeeds (by the host's reload callback, or by
// reloadAgentWithConfig, which commits the config together with the rebuilt
// agent), so a failed reload leaves the config that matches the agent still
// running. A file for an agent that is not registered yet only records its
// config, which CreateAgent builds from.
func (r *Registry) reloadAgentFile(ctx context.Context, path, name string) {
	config, err := LoadAgentConfig(path)
	if err != nil {
		r.logger.Error("Failed to load config file",
			zap.String("agent", name),
			zap.Error(err))
		return
	}

	if err := ValidateAgentConfig(config); err != nil {
		r.logger.Error("Invalid agent config",
			zap.String("agent", name),
			zap.Error(err))
		return
	}

	r.mu.RLock()
	boundAgent, hasBoundAgent := r.agentForConfigPathLocked(path)
	boundPathForConfigName := r.configPaths[config.Name]
	_, stemRegistered := r.configs[name]
	if !stemRegistered {
		_, stemRegistered = r.agentsByName[name]
	}
	_, configNameRegistered := r.configs[config.Name]
	if !configNameRegistered {
		_, configNameRegistered = r.agentsByName[config.Name]
	}
	callback := r.onReload
	r.mu.RUnlock()

	boundFileExists := false
	if boundPathForConfigName != "" && filepath.Clean(boundPathForConfigName) != filepath.Clean(path) {
		_, statErr := os.Stat(boundPathForConfigName)
		boundFileExists = statErr == nil
	}

	if hasBoundAgent {
		if config.Name != boundAgent {
			r.logger.Error("Agent config name differs from registered agent for file",
				zap.String("file", path),
				zap.String("agent", boundAgent),
				zap.String("config_name", config.Name))
			return
		}
		name = boundAgent
	} else if boundFileExists {
		r.logger.Error("Agent config name is already bound to another file",
			zap.String("file", path),
			zap.String("bound_file", boundPathForConfigName),
			zap.String("config_name", config.Name))
		return
	} else if config.Name != name && stemRegistered && !configNameRegistered {
		r.logger.Error("Agent config name differs from its file name",
			zap.String("file", path),
			zap.String("agent", name),
			zap.String("config_name", config.Name))
		return
	} else {
		name = config.Name
	}

	if callback == nil {
		if _, err := r.GetAgentInfo(name); err != nil {
			// No row yet: CreateAgent records the file when it stores one.
			r.mu.Lock()
			r.configs[name] = config
			r.configPaths[name] = path
			r.mu.Unlock()
			return
		}
		if err := r.reloadAgentWithConfig(ctx, name, config); err != nil {
			r.logger.Error("Failed to reload agent",
				zap.String("agent", name),
				zap.Error(err))
			return
		}
		r.mu.Lock()
		r.configPaths[name] = path
		r.mu.Unlock()
		r.recordSourceFile(ctx, path, []string{name}, nil)
		return
	}

	// Get agent GUID for callback
	agentGUID := ""
	info, err := r.GetAgentInfo(name)
	if err == nil {
		// Agent exists in database, use its stable GUID
		agentGUID = info.ID
	} else {
		// Agent is NEW (just created), generate and persist stable GUID
		r.logger.Info("New agent detected, generating stable GUID",
			zap.String("agent", name))

		// Generate new stable GUID
		agentGUID = uuid.New().String()

		// Create agent info
		now := time.Now()
		newInfo := &AgentInstanceInfo{
			ID:             agentGUID,
			Name:           name,
			Status:         "initializing",
			CreatedAt:      now,
			UpdatedAt:      now,
			ActiveSessions: 0,
			TotalMessages:  0,
		}

		// Persist to database BEFORE callback
		// This ensures GetAgentInfo will work correctly for subsequent operations
		if err := r.persistAgentInfo(newInfo, config); err != nil {
			r.logger.Error("Failed to persist new agent info",
				zap.String("agent", name),
				zap.String("guid", agentGUID),
				zap.Error(err))
			// Continue anyway with the GUID we generated
		} else {
			r.logger.Info("New agent persisted to registry",
				zap.String("agent", name),
				zap.String("guid", agentGUID))

			// Update in-memory maps so GetAgentInfo can find it
			r.mu.Lock()
			r.agentInfo[agentGUID] = newInfo
			r.agentsByName[name] = agentGUID
			r.mu.Unlock()
		}
	}

	if err := callback(name, agentGUID, config); err != nil {
		r.logger.Error("Reload callback failed",
			zap.String("agent", name),
			zap.String("guid", agentGUID),
			zap.Error(err))
		return
	}
	r.mu.Lock()
	r.configs[name] = config
	r.configPaths[name] = path
	r.mu.Unlock()
	r.recordSourceFile(ctx, path, []string{name}, nil)
	r.logger.Info("Agent reloaded successfully",
		zap.String("agent", name),
		zap.String("guid", agentGUID))
}

// persistAgentInfo persists agent info to the database.
// This ensures agents have stable GUIDs that survive restarts.
func (r *Registry) persistAgentInfo(info *AgentInstanceInfo, config *loomv1.AgentConfig) error {
	configJSON, err := json.Marshal(config)
	if err != nil {
		return fmt.Errorf("failed to marshal agent config: %w", err)
	}

	// Use INSERT ... ON CONFLICT(name) to handle name-based upserts
	// This preserves GUID stability: if agent name exists, keep its GUID
	query := `
		INSERT INTO agents (id, name, config_json, status, created_at, updated_at, active_sessions, total_messages)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(name) DO UPDATE SET
			config_json = excluded.config_json,
			status = excluded.status,
			updated_at = excluded.updated_at
	`

	_, err = r.db.Exec(query,
		info.ID,
		info.Name,
		string(configJSON),
		info.Status,
		info.CreatedAt.Unix(),
		info.UpdatedAt.Unix(),
		info.ActiveSessions,
		info.TotalMessages,
	)

	return err
}

// loadAgentsFromDB loads previously created agents from the database.
// This is called during registry initialization to restore agent GUIDs.
func (r *Registry) loadAgentsFromDB() error {
	rows, err := r.db.Query(`
		SELECT id, name, config_json, status, created_at, updated_at, active_sessions, total_messages, source_file
		FROM agents
	`)
	if err != nil {
		return fmt.Errorf("failed to query agents: %w", err)
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var info AgentInstanceInfo
		var configJSON, sourceFile string
		var createdAt, updatedAt int64

		err := rows.Scan(
			&info.ID,
			&info.Name,
			&configJSON,
			&info.Status,
			&createdAt,
			&updatedAt,
			&info.ActiveSessions,
			&info.TotalMessages,
			&sourceFile,
		)
		if err != nil {
			r.logger.Warn("Failed to scan agent row", zap.Error(err))
			continue
		}

		info.CreatedAt = time.Unix(createdAt, 0)
		info.UpdatedAt = time.Unix(updatedAt, 0)

		// Load config from JSON
		var config loomv1.AgentConfig
		if err := json.Unmarshal([]byte(configJSON), &config); err != nil {
			r.logger.Warn("Failed to unmarshal agent config",
				zap.String("agent", info.Name),
				zap.Error(err))
			continue
		}

		// Store in registry maps
		r.agentInfo[info.ID] = &info
		r.agentsByName[info.Name] = info.ID
		r.configs[info.Name] = &config
		r.storedConfigs[info.Name] = &config
		if sourceFile != "" {
			r.storedSources[info.Name] = sourceFile
		}

		r.logger.Debug("Loaded agent from database",
			zap.String("name", info.Name),
			zap.String("id", info.ID))
	}

	return rows.Err()
}

// Close closes the registry and cleans up resources
func (r *Registry) Close() error {
	return errors.Join(r.watcher.Close(), r.db.Close())
}

// WaitDecisionShadows blocks until every registered agent's in-flight
// decision shadow evaluations have been recorded. Shadows run in background
// goroutines detached from the turn that produced them, so a short-lived
// process (looms workflow run) calls this before exit or it loses the rows
// its last turn produced. A long-lived server never needs to.
func (r *Registry) WaitDecisionShadows() {
	r.mu.RLock()
	agents := make([]*Agent, 0, len(r.agents))
	for _, a := range r.agents {
		if a != nil {
			agents = append(agents, a)
		}
	}
	r.mu.RUnlock()
	for _, a := range agents {
		a.WaitDecisionShadows()
	}
}

// DB returns the registry's underlying SQLite handle. Exported so peer
// services (e.g., the SkillsImportService) can construct their own
// index.Store without re-opening the file. Read-only intent: callers
// should not Close it; lifecycle is owned by Registry.
func (r *Registry) DB() *sql.DB {
	return r.db
}

// BuildSkillsOptions is a Registry-bound convenience wrapper around the
// free-function BuildSkillsOptions; it forwards r.tracer, r.logger,
// r.providerPool, and r.db so in-tree callers (buildAgent, cmd/looms/cmd_serve.go)
// don't have to plumb those manually. Also wires OnWired so the registry
// tracks every router subsystem for ReloadAllSkillRouters.
//
// External callers that don't hold a *Registry (loom-cloud, avmo-tera-cloud)
// should call the free-function form directly with their own SkillsWiringDeps.
func (r *Registry) BuildSkillsOptions(
	skillsConfig *skills.SkillsConfig,
	classifierLLM LLMProvider,
	primaryLLM LLMProvider,
	agentName string,
) []Option {
	return BuildSkillsOptions(SkillsWiringDeps{
		SkillsConfig:   skillsConfig,
		ClassifierLLM:  classifierLLM,
		PrimaryLLM:     primaryLLM,
		AgentName:      agentName,
		Tracer:         r.tracer,
		Logger:         r.logger,
		ProviderPool:   r.providerPool,
		IndexStoreDB:   r.db,
		WarmIndexAsync: r.warmSkillIndex,
		OnWired:        r.RegisterWiredSkillSubsystem,
	})
}

// RegisterWiredSkillSubsystem records a router subsystem the registry
// owns for the lifetime of the process. Called via the OnWired callback
// in SkillsWiringDeps. Safe for concurrent use.
//
// External callers (loom-cloud, avmo-tera-cloud) that hold their own
// *Registry can wire this method into SkillsWiringDeps.OnWired to gain
// the same hot-reload semantics that the loom server has.
func (r *Registry) RegisterWiredSkillSubsystem(w WiredSkillSubsystem) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.wiredSkills = append(r.wiredSkills, w)
}

// ReloadAllSkillRouters rebuilds the persisted index from each wired
// library and SetTrees the result onto each wired router. Used by the
// SkillsImportService after AddSkill / ClassifySkill / BulkImportSkills
// writes new YAMLs so running agents see the new tree without a server
// restart.
//
// Behavior per wired subsystem:
//
//  1. InvalidateCache on the library so it re-reads YAMLs from disk.
//  2. Build a fresh index using the wired Builder against the now-fresh
//     library catalog.
//  3. Persist the new index to the wired Store (when non-nil).
//  4. SetTree the new tree onto the wired Router.
//
// Errors from individual subsystems are logged and the iteration
// continues — a transient build failure on one agent doesn't block
// reloads on others. Returns the count of successfully reloaded
// subsystems and the count of failed ones.
//
// Safe for concurrent use; takes a read lock on r.mu so concurrent
// agent registrations don't race the iteration.
func (r *Registry) ReloadAllSkillRouters(ctx context.Context) (reloaded, failed int) {
	r.mu.RLock()
	wired := append([]WiredSkillSubsystem(nil), r.wiredSkills...)
	r.mu.RUnlock()

	for _, w := range wired {
		if err := r.reloadOneSkillRouter(ctx, w); err != nil {
			r.logger.Warn("Skill router reload failed",
				zap.String("agent", w.AgentName),
				zap.Error(err))
			failed++
			continue
		}
		reloaded++
	}
	return reloaded, failed
}

// reloadOneSkillRouter is the per-subsystem reload helper used by
// ReloadAllSkillRouters. Split out for testability and to keep the
// loop body small.
func (r *Registry) reloadOneSkillRouter(ctx context.Context, w WiredSkillSubsystem) error {
	if w.Library == nil || w.Builder == nil || w.Router == nil {
		return fmt.Errorf("wired subsystem for agent %q is incomplete", w.AgentName)
	}
	w.Library.InvalidateCache()
	idx, err := w.Builder.Build(ctx, w.Library)
	if err != nil {
		return fmt.Errorf("build index: %w", err)
	}
	if idx == nil {
		return fmt.Errorf("build returned nil index")
	}
	if w.Store != nil {
		if err := w.Store.SaveIndex(ctx, idx); err != nil {
			// Non-fatal: in-process router still serves the freshly-built
			// tree. We just lose the cold-start optimization for next boot.
			r.logger.Warn("Skill index persist failed during reload",
				zap.String("agent", w.AgentName),
				zap.String("index_id", idx.ID),
				zap.Error(err))
		}
	}
	w.Router.SetTree(skillindex.NewTree(idx))
	r.logger.Info("Skill router reloaded",
		zap.String("agent", w.AgentName),
		zap.String("index_id", idx.ID),
		zap.Int("nodes", len(idx.Nodes)))
	return nil
}

// SkillsWiringDeps is the explicit dependency bundle for skills wiring.
// External repos (loom-cloud, avmo-tera-cloud) call BuildSkillsOptions with
// this struct directly so they can stay decoupled from the Registry type.
//
// Required fields:
//   - SkillsConfig: per-agent skills config; helper returns nil when
//     SkillsConfig == nil || !SkillsConfig.Enabled.
//   - PrimaryLLM: the agent's main LLM, used as the router's final fallback.
//
// Optional fields:
//   - ClassifierLLM: pre-built classifier provider, second router preference.
//   - AgentName: log attribution; defaults to "" if unset.
//   - Tracer: observability tracer; defaults to no-op via the underlying
//     skills library when nil.
//   - Logger: zap logger; defaults to a no-op zap logger when nil.
//   - ProviderPool: named-provider pool consulted only when
//     SkillsConfig.RouterModelOverride is set.
//   - IndexStoreDB: SQLite DB for index persistence; when nil, the router
//     still works but loses cold-start warm-up across restarts.
//   - WarmIndexAsync: optional override for the background warm-up function;
//     primarily used by the Registry to reuse its existing warmSkillIndex
//     method. When nil, the helper defaults to a built-in warm-up.
//   - OnWired: optional callback fired synchronously after the router
//     subsystem is constructed (router + library + builder + store all
//     non-nil). Used by the Registry to track every wired router so
//     ReloadAllSkillRouters can iterate them on AddSkill / ClassifySkill.
//     Not fired when the router subsystem is disabled (router LLM
//     unresolvable, EffectiveRouterEnabled false). Free-function callers
//     who don't care about post-import refresh leave this nil.
type SkillsWiringDeps struct {
	SkillsConfig   *skills.SkillsConfig
	ClassifierLLM  LLMProvider
	PrimaryLLM     LLMProvider
	AgentName      string
	Tracer         observability.Tracer
	Logger         *zap.Logger
	ProviderPool   map[string]LLMProvider
	IndexStoreDB   *sql.DB
	WarmIndexAsync func(lib *skills.Library, builder *skillindex.Builder, store skillindex.Store, router *skillindex.Router)
	OnWired        func(WiredSkillSubsystem)
}

// WiredSkillSubsystem is the bundle of skills handles a single agent's
// router was constructed with. Stored on the Registry so the import
// service can call ReloadAllSkillRouters after writes.
//
// AgentName is the agent the wiring belongs to (for logging).
// Library is the skills.Library serving this agent's catalog.
// Builder + Store + Router together drive index rebuilds that
// SetTree onto Router so the running agent picks up the new tree.
type WiredSkillSubsystem struct {
	AgentName string
	Library   *skills.Library
	Builder   *skillindex.Builder
	Store     skillindex.Store
	Router    *skillindex.Router
}

// BuildSkillsOptions assembles the agent.Options that wire the skills
// subsystem (orchestrator + Discovery + hierarchical router) onto an Agent.
//
// This is the single source of truth for skills wiring across the loom
// ecosystem (loom, loom-cloud, avmo-tera-cloud). Callers in those repos
// should append the returned options to their existing agent.Option slice
// when constructing an Agent.
//
// Side effect: when the router is enabled and a routerLLM is resolvable,
// this kicks off a background goroutine that builds and persists the
// hierarchical skill index. The goroutine outlives the caller's context;
// a SetTree on the router upgrades Discovery from FTS5-only to router-first.
//
// Returns nil when skills are not configured or disabled.
func BuildSkillsOptions(deps SkillsWiringDeps) []Option {
	if deps.SkillsConfig == nil || !deps.SkillsConfig.Enabled {
		return nil
	}

	logger := deps.Logger
	if logger == nil {
		logger = zap.NewNop()
	}

	logger.Info("Creating skills orchestrator",
		zap.String("agent", deps.AgentName),
		zap.String("skills_dir", deps.SkillsConfig.SkillsDir),
		zap.Int("max_concurrent", deps.SkillsConfig.MaxConcurrentSkills))

	libOpts := []skills.LibraryOption{}
	if deps.SkillsConfig.SkillsDir != "" {
		libOpts = append(libOpts, skills.WithSearchPaths(deps.SkillsConfig.SkillsDir))
	}
	if deps.Tracer != nil {
		libOpts = append(libOpts, skills.WithTracer(deps.Tracer))
	}
	skillLib := skills.NewLibrary(libOpts...)

	orchOpts := []skills.OrchestratorOption{
		skills.WithOrchestratorTracer(deps.Tracer),
		skills.WithOrchestratorLogger(logger),
	}
	if deps.SkillsConfig.MaxConcurrentSkills > 0 {
		orchOpts = append(orchOpts, skills.WithMaxConcurrentSkills(deps.SkillsConfig.MaxConcurrentSkills))
	}
	skillOrch := skills.NewOrchestrator(skillLib, orchOpts...)

	out := []Option{WithSkillOrchestrator(skillOrch)}

	bindingResolver := skillbinding.NewResolver(skillLib)

	// Resolve the LLM provider for the hierarchical router. Priority:
	//   1. SkillsConfig.RouterModelOverride name in providerPool
	//   2. ClassifierLLM
	//   3. PrimaryLLM
	var routerLLM LLMProvider
	if deps.SkillsConfig.EffectiveRouterEnabled() {
		if deps.SkillsConfig.RouterModelOverride != "" && deps.ProviderPool != nil {
			if pooled, ok := deps.ProviderPool[deps.SkillsConfig.RouterModelOverride]; ok {
				routerLLM = pooled
				logger.Info("Skills router: using pooled provider override",
					zap.String("agent", deps.AgentName),
					zap.String("provider", deps.SkillsConfig.RouterModelOverride))
			} else {
				logger.Warn("Skills router: router_model_override not found in pool; falling back",
					zap.String("agent", deps.AgentName),
					zap.String("override", deps.SkillsConfig.RouterModelOverride))
			}
		}
		if routerLLM == nil && deps.ClassifierLLM != nil {
			routerLLM = deps.ClassifierLLM
		}
		if routerLLM == nil {
			routerLLM = deps.PrimaryLLM
		}
	}

	discOpts := []skilldiscovery.Option{
		skilldiscovery.WithTracer(deps.Tracer),
		skilldiscovery.WithLogger(logger),
	}

	if deps.SkillsConfig.EffectiveRouterEnabled() && routerLLM != nil {
		skillCache := skillindex.NewCache(
			skillindex.WithDefaultTTL(routerCacheTTL(deps.SkillsConfig)),
		)

		builderOpts := []skillindex.BuilderOption{
			skillindex.WithLLM(routerLLM),
			skillindex.WithBuilderModel(routerLLM.Model()),
		}
		if deps.Tracer != nil {
			builderOpts = append(builderOpts, skillindex.WithBuilderTracer(deps.Tracer))
		}
		builderOpts = append(builderOpts, skillindex.WithBuilderLogger(logger))
		indexBuilder := skillindex.NewBuilder(builderOpts...)

		// SQLStore persists the skill index across restarts; nil DB skips
		// persistence (router still works, just loses cold-start warm-up).
		var indexStore skillindex.Store
		if deps.IndexStoreDB != nil {
			indexStore = skillindex.NewSQLStore(deps.IndexStoreDB, skillindex.DialectSQLite)
		}

		routerOpts := []skillindex.RouterOption{
			skillindex.WithRouterLLM(routerLLM),
			skillindex.WithRouterCache(skillCache),
		}
		if deps.Tracer != nil {
			routerOpts = append(routerOpts, skillindex.WithRouterTracer(deps.Tracer))
		}
		routerOpts = append(routerOpts, skillindex.WithRouterLogger(logger))
		if deps.SkillsConfig.RouterMaxCandidates > 0 {
			routerOpts = append(routerOpts, skillindex.WithRouterMaxCandidates(deps.SkillsConfig.RouterMaxCandidates))
		}
		skillRouter := skillindex.NewRouter(skillLib, routerOpts...)

		discOpts = append(discOpts,
			skilldiscovery.WithRouter(skillRouter),
			skilldiscovery.WithCache(skillCache),
		)
		// skill.route: this router belongs to this agent. The agent's
		// decision router does not exist yet (NewAgent builds it after the
		// options run), so hand the skill router to the agent and let it
		// attach its own decision layer then (Agent.attachSkillRouteDecision).
		out = append(out, withSkillRouteDecision(skillRouter))

		// context.Background is intentional inside warm: the index build
		// outlives the caller. A cancelled boot must not abandon a
		// half-built tree.
		warm := deps.WarmIndexAsync
		if warm == nil {
			warm = func(lib *skills.Library, b *skillindex.Builder, s skillindex.Store, rt *skillindex.Router) {
				warmSkillIndexDefault(lib, b, s, rt, logger)
			}
		}
		if indexStore != nil {
			go warm(skillLib, indexBuilder, indexStore, skillRouter)
		} else {
			// No persistence; build once in the background and SetTree.
			go func() {
				idx, err := indexBuilder.Build(context.Background(), skillLib)
				if err != nil {
					logger.Warn("Skill index build failed; router will fall back to FTS5",
						zap.Error(err))
					return
				}
				if idx == nil {
					return
				}
				skillRouter.SetTree(skillindex.NewTree(idx))
				logger.Info("Skill router warmed (in-memory only; no persistence DB)",
					zap.String("index_id", idx.ID),
					zap.Int("nodes", len(idx.Nodes)))
			}()
		}

		// Notify the caller that a complete router subsystem is wired
		// for this agent. The Registry uses this to track every running
		// router so ReloadAllSkillRouters can iterate them after an
		// import or reclassification.
		if deps.OnWired != nil {
			deps.OnWired(WiredSkillSubsystem{
				AgentName: deps.AgentName,
				Library:   skillLib,
				Builder:   indexBuilder,
				Store:     indexStore,
				Router:    skillRouter,
			})
		}
	}

	disc := skilldiscovery.New(skillLib, bindingResolver, discOpts...)
	out = append(out, WithSkillDiscovery(disc))
	return out
}

// warmSkillIndexDefault is the standalone warm-up used when the helper is
// called without a Registry-bound override. It mirrors Registry.warmSkillIndex
// but writes its log lines via the supplied logger.
func warmSkillIndexDefault(
	lib *skills.Library,
	builder *skillindex.Builder,
	store skillindex.Store,
	router *skillindex.Router,
	logger *zap.Logger,
) {
	ctx := context.Background()
	if existing, err := store.LatestIndex(ctx); err == nil && existing != nil {
		router.SetTree(skillindex.NewTree(existing))
		logger.Debug("Skill router warmed from persisted index",
			zap.String("index_id", existing.ID),
			zap.Int("nodes", len(existing.Nodes)))
	}
	idx, err := builder.Build(ctx, lib)
	if err != nil {
		logger.Warn("Skill index build failed; router will fall back to FTS5",
			zap.Error(err))
		return
	}
	if idx == nil {
		return
	}
	if err := store.SaveIndex(ctx, idx); err != nil {
		logger.Warn("Skill index persist failed (router still active in process)",
			zap.String("index_id", idx.ID),
			zap.Error(err))
	}
	router.SetTree(skillindex.NewTree(idx))
	logger.Info("Skill router warmed from fresh build",
		zap.String("index_id", idx.ID),
		zap.Int("nodes", len(idx.Nodes)))
}

// warmSkillIndex runs in a goroutine kicked off by buildAgent for each
// agent that has the hierarchical skill router enabled. It attempts to
// load a previously-built index from the store first (cold-start fast
// path), then unconditionally rebuilds in the background and SetTrees.
//
// Errors are logged but never bubble up: a failed build leaves the router
// without a tree, which causes Discovery to fall through to FTS5. That's
// the same fallback the registry would have produced if the router weren't
// wired at all, so a degraded build is no worse than the v1.2.0 baseline.
func (r *Registry) warmSkillIndex(
	lib *skills.Library,
	builder *skillindex.Builder,
	store skillindex.Store,
	router *skillindex.Router,
) {
	ctx := context.Background()

	// Cold-start: try to load a previously-built index. This lets the
	// router serve queries immediately on subsequent boots without waiting
	// for an LLM summary pass.
	if existing, err := store.LatestIndex(ctx); err == nil && existing != nil {
		router.SetTree(skillindex.NewTree(existing))
		r.logger.Debug("Skill router warmed from persisted index",
			zap.String("index_id", existing.ID),
			zap.Int("nodes", len(existing.Nodes)))
	}

	// Unconditionally rebuild to pick up any YAML changes that landed
	// since the persisted snapshot. The Builder's deterministic-summary
	// fallback means this completes even when the LLM is unavailable.
	idx, err := builder.Build(ctx, lib)
	if err != nil {
		r.logger.Warn("Skill index build failed; router will fall back to FTS5",
			zap.Error(err))
		return
	}
	if idx == nil {
		return
	}

	if err := store.SaveIndex(ctx, idx); err != nil {
		// Not fatal — the in-process router still serves the freshly-built
		// tree. We just lose the cold-start optimization for next boot.
		r.logger.Warn("Skill index persist failed (router still active in process)",
			zap.String("index_id", idx.ID),
			zap.Error(err))
	}
	router.SetTree(skillindex.NewTree(idx))
	r.logger.Info("Skill router warmed from fresh build",
		zap.String("index_id", idx.ID),
		zap.Int("nodes", len(idx.Nodes)))
}

// routerCacheTTL resolves the per-session router decision cache TTL for a
// given SkillsConfig, falling back to a sensible default. Centralised so
// the same value is used by Cache construction and any external observers.
func routerCacheTTL(c *skills.SkillsConfig) time.Duration {
	if c == nil || c.RouterCacheTTLSeconds <= 0 {
		return 300 * time.Second
	}
	return time.Duration(c.RouterCacheTTLSeconds) * time.Second
}

// initRegistryDB initializes the SQLite registry database schema
func initRegistryDB(db *sql.DB) error {
	schema := `
	CREATE TABLE IF NOT EXISTS agents (
		id TEXT PRIMARY KEY,
		name TEXT NOT NULL UNIQUE,
		config_json TEXT NOT NULL,
		status TEXT NOT NULL,
		created_at INTEGER NOT NULL,
		updated_at INTEGER NOT NULL,
		active_sessions INTEGER DEFAULT 0,
		total_messages INTEGER DEFAULT 0,
		source_file TEXT NOT NULL DEFAULT ''
	);

	CREATE INDEX IF NOT EXISTS idx_agents_status ON agents(status);
	`

	if _, err := db.Exec(schema); err != nil {
		return err
	}
	return ensureAgentsSourceFileColumn(db)
}

// ensureAgentsSourceFileColumn adds the source_file column to an agents table
// that a version without it created. initRegistryDB calls it. source_file is
// the file the row's config was last loaded from, as sourceFileKey writes it;
// it is empty for an agent with no file and for every row of such a table
// until the file loads again.
func ensureAgentsSourceFileColumn(db *sql.DB) error {
	const hasColumn = `SELECT COUNT(*) FROM pragma_table_info('agents') WHERE name = 'source_file'`

	var count int
	if err := db.QueryRow(hasColumn).Scan(&count); err != nil {
		return fmt.Errorf("failed to read the agents table columns: %w", err)
	}
	if count > 0 {
		return nil
	}
	_, alterErr := db.Exec(`ALTER TABLE agents ADD COLUMN source_file TEXT NOT NULL DEFAULT ''`)
	if alterErr == nil {
		return nil
	}
	// Another process that opened the same database may have added the
	// column between the check and the ALTER.
	if err := db.QueryRow(hasColumn).Scan(&count); err == nil && count > 0 {
		return nil
	}
	return fmt.Errorf("failed to add the source_file column to the agents table: %w", alterErr)
}

// Helper functions

func ensureDir(path string) error {
	return os.MkdirAll(path, 0750)
}

func removeFile(path string) error {
	// Best effort file removal - ignore if doesn't exist
	err := os.Remove(path)
	if os.IsNotExist(err) {
		return nil
	}
	return err
}

// registerRunLua registers run_lua on an agent whose config lists it. It
// stays unregistered when the server has Lua disabled, when the agent
// suppresses it, and when the agent has no admission guard at all (fail
// closed); each case is logged with its reason.
func (r *Registry) registerRunLua(ag *Agent, agentName string) {
	if r.runLuaTool == nil {
		r.logger.Info("run_lua listed but tools.lua.enabled is false; not registered",
			zap.String("agent", agentName))
		return
	}
	err := ag.RegisterRunLuaTool(*r.runLuaTool)
	switch {
	case err == nil:
		r.logger.Info("Registered run_lua", zap.String("agent", agentName))
	case errors.Is(err, ErrLuaNoGuards):
		r.logger.Warn("run_lua not registered: the agent has no admission chain and no permission checker, "+
			"so scripts would run unguarded; configure tools.hooks or tools.permissions",
			zap.String("agent", agentName))
	case errors.Is(err, ErrLuaToolSuppressed):
		r.logger.Info("run_lua suppressed on this agent; not registered", zap.String("agent", agentName))
	default:
		r.logger.Warn("run_lua not registered", zap.String("agent", agentName), zap.Error(err))
	}
}

// LuaScriptFromImplementation returns the script name of a lua://<name>
// custom-tool implementation.
func LuaScriptFromImplementation(impl string) (string, bool) {
	name, ok := strings.CutPrefix(impl, "lua://")
	if !ok || name == "" {
		return "", false
	}
	return name, true
}

// luaCustomScripts returns the script names an agent config's lua:// custom
// tools name.
func luaCustomScripts(config *loomv1.AgentConfig) []string {
	if config == nil || config.Tools == nil {
		return nil
	}
	var out []string
	for _, c := range config.Tools.Custom {
		if name, ok := LuaScriptFromImplementation(c.GetImplementation()); ok {
			out = append(out, name)
		}
	}
	return out
}

// registerLuaScripts wires saved scripts into a registry-built agent and logs
// what it registered and skipped.
func (r *Registry) registerLuaScripts(ctx context.Context, ag *Agent, config *loomv1.AgentConfig) {
	wantManage := false
	if config.Tools != nil {
		for _, n := range config.Tools.Builtin {
			if n == ManageLuaScriptsToolName {
				wantManage = true
			}
		}
	}
	custom := luaCustomScripts(config)
	if r.luaScripts == nil || r.runLuaTool == nil {
		if wantManage || len(custom) > 0 {
			r.logger.Info("Saved Lua scripts are not available (tools.lua disabled or no script store); "+
				"manage_lua_scripts and lua:// tools not registered", zap.String("agent", config.Name))
		}
		return
	}
	rep := ag.RegisterLuaScriptTools(ctx, *r.luaScripts, wantManage, custom)
	for _, name := range rep.Registered {
		r.logger.Info("Registered Lua script tool", zap.String("agent", config.Name), zap.String("tool", name))
	}
	for name, reason := range rep.Skipped {
		r.logger.Warn("Lua script tool not registered", zap.String("agent", config.Name),
			zap.String("tool", name), zap.String("reason", reason))
	}
}
