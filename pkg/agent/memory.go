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
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"sync"
	"time"
	"weak"

	"github.com/teradata-labs/loom/pkg/observability"
	"github.com/teradata-labs/loom/pkg/storage"
	"github.com/teradata-labs/loom/pkg/types"
	"go.uber.org/zap"
)

// SystemPromptFunc is a function that returns the system prompt for a new session.
// It can be used to dynamically load prompts from a PromptRegistry or other source.
// Accepts context.Context to enable proper context propagation (e.g., for RLS user_id in PostgreSQL).
type SystemPromptFunc func(ctx context.Context) string

// MemoryObserver is called when messages are added to sessions.
// This enables real-time updates across multiple sessions viewing the same agent's memory.
type MemoryObserver interface {
	// OnMessageAdded is called when a message is added to any session for this agent
	OnMessageAdded(agentID string, sessionID string, msg Message)
}

// MemoryObserverFunc is a function adapter for MemoryObserver.
type MemoryObserverFunc func(agentID string, sessionID string, msg Message)

// OnMessageAdded implements MemoryObserver.
func (f MemoryObserverFunc) OnMessageAdded(agentID string, sessionID string, msg Message) {
	f(agentID, sessionID, msg)
}

// Memory manages conversation sessions and history.
// Supports optional persistent storage via SessionStorage interface.
type Memory struct {
	mu              sync.RWMutex
	sessions        map[string]*Session
	projectSessions map[string]ProjectSessionRecord
	// reloadPending holds the ids of cached sessions that were created empty
	// because the store failed to load them. The next ReloadPendingSession
	// call (a turn start, under the session lease) retries the load instead
	// of serving the empty session for the rest of the process life.
	// Guarded by mu; nil until first used.
	reloadPending map[string]bool
	// standIns marks every session object created empty after a failed load,
	// by identity, for as long as anything holds it. A turn may still hold a
	// stand-in after another caller replaced it in the cache (no session lease
	// without an execution log), and a save of it must still be skipped.
	// Weak keys: a stand-in nothing references is pruned. Guarded by mu.
	standIns map[weak.Pointer[Session]]struct{}
	// rowPending holds the ids of cached sessions that are new (the store
	// answered that there is no such session) and whose first save failed,
	// so the store has no row for them. They are real sessions, not
	// stand-ins: turns run on them and saves write them. The session lease
	// row and the message rows reference the session row, so
	// ensurePendingSessionRow creates the row before the lease is taken and
	// before the turn's first message save; a PersistSession save that
	// succeeds also clears the mark. Guarded by mu; nil until first used.
	rowPending           map[string]bool
	store                SessionStorage             // Optional persistent storage (SQLite, PostgreSQL, etc.)
	sharedMemory         *storage.SharedMemoryStore // Optional shared memory for large data
	systemPromptFunc     SystemPromptFunc           // Optional function to generate system prompts
	tracer               observability.Tracer       // Optional tracer for observability
	logger               *zap.Logger                // Structured logger for storage errors
	llmProvider          LLMProvider                // Optional LLM provider for semantic search reranking
	maxContextTokens     int                        // Context window size for new sessions (0 = use defaults)
	reservedOutputTokens int                        // Reserved tokens for output (0 = use defaults)
	compressionProfile   *CompressionProfile        // Optional compression profile for new sessions (nil = use defaults)
	compressor           MemoryCompressor           // Optional LLM compressor for L2 compaction (nil = fold drops with an "(unsummarized)" marker)
	thresholdBytes       int64                      // Offload / row / page bound in bytes (0 = default; HLD §5.1)
	exemptTools          map[string]bool            // Tools whose results enter whole: the arrival bound does not apply to them
	turnPayloads         map[string]turnPayloads    // Per session: whole bytes of this turn's bounded tool results, by message id

	// Real-time observers for cross-session updates
	// Map of agentID -> list of observers
	observers   map[string][]MemoryObserver
	observersMu sync.RWMutex

	// Restore re-fire hooks (set by the agent layer, which owns the skill
	// orchestrator and the per-session tool ledger). After a restart replay,
	// the restore walk calls these to reconstruct a session's runtime state
	// from its durable messages. nil hooks disable the corresponding re-fire.
	restoreActivateSkill func(sessionID, skillName string) // re-activate a loaded skill + wire its required tools

	// Per-mutation debug carrier, forwarded to each SegmentedMemory this manager
	// builds and read by the restore re-fire pass. nil or off is a no-op.
	ctxDebug *contextDebug

	// skillDeactivation is forwarded to each SegmentedMemory (fold's skill
	// deactivation path, HLD §4.5).
	skillDeactivation func(sessionID, skillName string)

	// protectedRecentTurns is K (HLD §5.1), forwarded to each SegmentedMemory.
	protectedRecentTurns int

	// ownerMaxContextTokens and ownerReservedOutputTokens are the limits the
	// Memory's owner set through SetContextLimits (NewAgent applies the agent
	// Config's limits through it too). maxContextTokens and
	// reservedOutputTokens are what sessions use: the owner's values, until a
	// limits rule derives the values of the agent's model from them. A
	// runtime model switch sets one (applyModelUpdate), and NewAgent sets one
	// when it derives the window of a Vercel AI Gateway model
	// (setLimitsRule). The rule computes its values from these, so it never
	// erases what the owner set, and a switch back restores it. Guarded by
	// mu.
	ownerMaxContextTokens     int
	ownerReservedOutputTokens int

	// limitsRule is the rule of the last runtime model switch
	// (memoryModelUpdate.limits), or the one NewAgent set for a derived
	// gateway window (setLimitsRule): it gives the window and reply
	// reservation of the model the Memory is on now from the owner's pair.
	// SetContextLimits applies it to a new pair, so limits set later follow
	// the model the agent is on. nil when neither set one, and after
	// forgetModelSwitch: the owner's pair then applies as it is. Guarded by
	// mu, and called under it, so it takes no lock of the Memory or the
	// agent. The rules read the model catalog under the catalog's own read
	// lock, which is a leaf lock.
	limitsRule func(ownerWindow, ownerReserved int) (window, reserved int)

	// modelGen counts the changes to what a session takes from the agent's
	// model (llmProvider, compressor, maxContextTokens,
	// reservedOutputTokens). getOrCreate builds a session from a snapshot
	// outside the lock; a session built across a change is brought up to
	// date before it is cached. Guarded by mu.
	modelGen uint64
}

// memoryModelUpdate is what a runtime model switch changes in a Memory.
// Agent.switchAgentLLM and the compressor role switch build it. A nil llm
// or compressor keeps the current one; compressor replaces the current one
// only where the current one is replaces (the compressor the agent built),
// so a compressor an embedder set is never replaced.
//
// limits, when set, gives the window and reply reservation of the new model
// from the limits the Memory's owner set (0 = not set). applyModelUpdate
// calls it under the Memory's lock, so it must not take a lock of the
// Memory or the agent (the catalog's read lock, a leaf lock, is taken); nil
// keeps the limits.
type memoryModelUpdate struct {
	llm        LLMProvider
	compressor MemoryCompressor
	replaces   MemoryCompressor
	limits     func(ownerWindow, ownerReserved int) (window, reserved int)
}

// memoryLimitsChange is the window and reply reservation of a Memory before
// and after a model update, as sessions apply them (normalizeContextLimits).
// applyModelUpdate returns it for the caller's log line.
type memoryLimitsChange struct {
	windowBefore, reservedBefore int
	window, reserved             int
}

// applyModelUpdate applies u to the Memory and to every cached session.
// Each session changes in one critical section (adoptModel), and new
// sessions take the new values. It holds mu for the whole update, so a
// session cannot be cached between the Memory's change and the sessions'.
// It returns the limits before and after, which are equal when u sets none.
func (m *Memory) applyModelUpdate(u memoryModelUpdate) memoryLimitsChange {
	var heading, caveat string
	if u.compressor != nil {
		heading, caveat = compressorFraming(u.compressor)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	var change memoryLimitsChange
	change.windowBefore, change.reservedBefore = normalizeContextLimits(m.maxContextTokens, m.reservedOutputTokens)
	if u.llm != nil {
		m.llmProvider = u.llm
	}
	newCompressor := u.compressor
	if newCompressor != nil {
		// Interface ==: the types differ (no panic) unless the current one is
		// also the agent's own *LLMCompressor.
		if m.compressor == u.replaces {
			m.compressor = newCompressor
		} else {
			newCompressor = nil
		}
	}
	setLimits := u.limits != nil
	if setLimits {
		m.limitsRule = u.limits
		m.maxContextTokens, m.reservedOutputTokens = u.limits(m.ownerMaxContextTokens, m.ownerReservedOutputTokens)
	}
	m.modelGen++
	for _, session := range m.sessions {
		segMem, ok := session.SegmentedMem.(*SegmentedMemory)
		if !ok || segMem == nil {
			continue
		}
		segMem.adoptModel(u.llm, newCompressor, heading, caveat, setLimits, m.maxContextTokens, m.reservedOutputTokens)
	}
	change.window, change.reserved = normalizeContextLimits(m.maxContextTokens, m.reservedOutputTokens)
	return change
}

// NewMemory creates a new in-memory session manager.
// Uses zap.L() (the global logger) by default, so storage errors are visible
// if a global logger has been configured (e.g., via zap.ReplaceGlobals).
// If no global logger is configured, zap.L() returns a no-op logger.
// Call SetLogger() to inject an explicit logger instance.
func NewMemory() *Memory {
	return &Memory{
		sessions:  make(map[string]*Session),
		store:     nil,
		logger:    zap.L(),
		observers: make(map[string][]MemoryObserver),
	}
}

// NewMemoryWithStore creates a memory manager with persistent storage.
// Uses zap.L() (the global logger) by default, so storage errors are visible
// if a global logger has been configured (e.g., via zap.ReplaceGlobals).
// If no global logger is configured, zap.L() returns a no-op logger.
// Call SetLogger() to inject an explicit logger instance.
func NewMemoryWithStore(store SessionStorage) *Memory {
	return &Memory{
		sessions:  make(map[string]*Session),
		store:     store,
		logger:    zap.L(),
		observers: make(map[string][]MemoryObserver),
	}
}

// SetLogger sets the structured logger for storage error reporting.
func (m *Memory) SetLogger(logger *zap.Logger) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.logger = logger
}

// log returns the logger set with SetLogger, or the global logger when none
// is set. The session-row and lease paths log through it, so an embedder that
// gave the Memory a logger sees those lines in it.
func (m *Memory) log() *zap.Logger {
	m.mu.RLock()
	logger := m.logger
	m.mu.RUnlock()
	if logger == nil {
		return zap.L()
	}
	return logger
}

// markRowPending records that session, a new session, has no stored row
// because its save failed. getOrCreate calls it. The mark is set only while
// session is the cached one for its id.
func (m *Memory) markRowPending(session *Session) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.sessions[session.ID] != session {
		return
	}
	if m.rowPending == nil {
		m.rowPending = make(map[string]bool)
	}
	m.rowPending[session.ID] = true
}

// clearRowPending removes the mark of markRowPending: the store has the row.
func (m *Memory) clearRowPending(sessionID string) {
	m.mu.RLock()
	marked := m.rowPending[sessionID]
	m.mu.RUnlock()
	if !marked {
		return
	}
	m.mu.Lock()
	delete(m.rowPending, sessionID)
	m.mu.Unlock()
}

// SetSystemPromptFunc sets a function to generate system prompts for new sessions.
// This allows dynamic prompt loading from PromptRegistry or other sources.
func (m *Memory) SetSystemPromptFunc(fn SystemPromptFunc) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.systemPromptFunc = fn
}

// SetContextLimits sets the context window size and output reservation for new sessions.
// If maxContextTokens is 0, defaults will be used (200K for backwards compatibility).
// If reservedOutputTokens is 0, it will be calculated as 10% of maxContextTokens.
//
// The Memory remembers these as its owner's limits. A runtime model switch
// of the agent computes the new model's limits from them and a switch back
// to the configured model restores them (Agent.switchLimitsLocked).
//
// The pair is always the owner's setting for the configured model. When the
// agent is on another model after a runtime switch, new sessions do not get
// the pair as it is: they get what that switch derives from it (the window
// capped at the model's listed window, and that model's reservation), and
// the next switch derives from the pair again.
func (m *Memory) SetContextLimits(maxContextTokens, reservedOutputTokens int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.modelGen++
	m.ownerMaxContextTokens = maxContextTokens
	// 0 means "unset" — it must not erase a reservation an earlier caller
	// computed. Agent construction re-applies these limits from its config, and
	// a zero there would silently drop the reserve back to window/10, putting
	// the relief marks above the provider's refusal line (HLD §5.1 "usable").
	if reservedOutputTokens > 0 {
		m.ownerReservedOutputTokens = reservedOutputTokens
	}
	if m.limitsRule != nil {
		// The Memory is on the model of a runtime switch. The owner's window
		// as it is can be above that model's window, and the reservation in
		// use is that model's, not the owner's.
		m.maxContextTokens, m.reservedOutputTokens = m.limitsRule(m.ownerMaxContextTokens, m.ownerReservedOutputTokens)
		return
	}
	m.maxContextTokens = maxContextTokens
	if reservedOutputTokens > 0 {
		m.reservedOutputTokens = reservedOutputTokens
	}
}

// setLimitsRule sets rule as the Memory's limits rule and gives new sessions
// what it derives from the owner's limits. NewAgent calls it when the window
// of the agent's model is derived (a Vercel AI Gateway model with no
// max_context_tokens, Agent.applyGatewayBudgetWindow): the owner's pair then
// stays what the owner set, and limits set later pass through the rule, as
// after a runtime model switch. Cached sessions keep their limits, as with
// SetContextLimits. rule is called under the Memory's lock, so it must not
// take a lock.
func (m *Memory) setLimitsRule(rule func(ownerWindow, ownerReserved int) (window, reserved int)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.limitsRule = rule
	m.maxContextTokens, m.reservedOutputTokens = rule(m.ownerMaxContextTokens, m.ownerReservedOutputTokens)
	m.modelGen++
}

// forgetModelSwitch drops the limits rule (of a runtime model switch, or of
// an earlier agent's derived gateway window) and gives new sessions the
// owner's limits again. NewAgent calls it: a new agent runs on its
// configured client, so a Memory handed on from an agent that switched
// models must not keep that switch's limits, and limits the new agent sets
// must not pass through an earlier agent's rule. It does nothing on a Memory
// that has no rule.
func (m *Memory) forgetModelSwitch() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.limitsRule == nil {
		return
	}
	m.limitsRule = nil
	m.maxContextTokens, m.reservedOutputTokens = m.ownerMaxContextTokens, m.ownerReservedOutputTokens
	m.modelGen++
}

// contextWindow returns the window set for new sessions, 0 when none is set.
func (m *Memory) contextWindow() int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.maxContextTokens
}

// SetCompressionProfile sets the compression profile for new sessions.
// This controls compression behavior (thresholds, batch sizes) for memory management.
// If profile is nil, balanced profile defaults will be used.
func (m *Memory) SetCompressionProfile(profile *CompressionProfile) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.compressionProfile = profile
}

// SetRestoreReFireHooks wires the callback the restore replay uses to rebuild
// a session's runtime state from its durable messages: activateSkill re-fires a
// load marker (no-evict activation + required-tool wiring). The agent layer
// supplies it because it touches the skill orchestrator and the per-session
// tool ledger. Disclosure re-fire is deleted (HLD §8): refs never survive a
// turn, so there is nothing to re-advertise on restore, and the error store is
// gone.
func (m *Memory) SetRestoreReFireHooks(activateSkill func(sessionID, skillName string)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.restoreActivateSkill = activateSkill
}

// SetContextDebug injects the per-mutation debug carrier. It is forwarded to
// every SegmentedMemory this manager builds and read by the restore re-fire
// pass, so compaction and re-fire logs share the agent's context-dump switch.
func (m *Memory) SetContextDebug(cd *contextDebug) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ctxDebug = cd
}

// SetThresholdBytes sets the one threshold value (HLD §5.1: compile-time offload
// bound, persist-time row bound, retrieval page bound) for existing and future
// sessions.
func (m *Memory) SetThresholdBytes(bytes int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if bytes <= 0 {
		return
	}
	if bytes < minThreshold {
		bytes = minThreshold // the §4.1 tail alone needs room; see minThreshold
	}
	m.thresholdBytes = bytes
	for _, session := range m.sessions {
		if segMem, ok := session.SegmentedMem.(*SegmentedMemory); ok && segMem != nil {
			segMem.SetThreshold(bytes)
		}
	}
}

// SetOffloadExemptTools names the tools whose results enter the conversation
// whole: the arrival bound does not apply to them. It is for a tool whose whole
// output is the point of the call — a reference the model reads inline in the
// turn that asked. The set replaces the previous one. A stored row is bounded
// by the store regardless.
func (m *Memory) SetOffloadExemptTools(names []string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.exemptTools = make(map[string]bool, len(names))
	for _, n := range names {
		if n != "" {
			m.exemptTools[n] = true
		}
	}
}

func (m *Memory) exempt(tool string) bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.exemptTools[tool]
}

// turnPayloads is one session's whole tool results for the turn in hand.
type turnPayloads struct {
	turn  int64
	whole map[int64]string
	byUse map[string]string // the same bytes by tool_use_id, the id the model sees
}

// keepWhole records a bounded tool result's whole bytes under its message id
// (when the store assigned one) and its tool_use_id (when it has one), for
// this turn only: a later turn's first record replaces the set.
func (m *Memory) keepWhole(sessionID string, turn, id int64, toolUseID, content string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.turnPayloads == nil {
		m.turnPayloads = map[string]turnPayloads{}
	}
	tp := m.turnPayloads[sessionID]
	if tp.whole == nil || tp.turn != turn {
		tp = turnPayloads{turn: turn, whole: map[int64]string{}, byUse: map[string]string{}}
	}
	if id > 0 {
		tp.whole[id] = content
	}
	if toolUseID != "" {
		tp.byUse[toolUseID] = content
	}
	m.turnPayloads[sessionID] = tp
}

// dropWhole frees a session's whole results: a new turn has started, and a
// result does not outlive its turn.
func (m *Memory) dropWhole(sessionID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.turnPayloads, sessionID)
}

// wholeOfUse is a tool result's whole bytes by tool_use_id if it is one of turn's.
func (m *Memory) wholeOfUse(sessionID string, turn int64, toolUseID string) (string, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	tp, ok := m.turnPayloads[sessionID]
	if !ok || tp.turn != turn {
		return "", false
	}
	content, ok := tp.byUse[toolUseID]
	return content, ok
}

// wholeOf is a tool result's whole bytes if it is one of turn's.
func (m *Memory) wholeOf(sessionID string, turn, id int64) (string, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	tp, ok := m.turnPayloads[sessionID]
	if !ok || tp.turn != turn {
		return "", false
	}
	content, ok := tp.whole[id]
	return content, ok
}

// thresholdOrDefault returns the configured threshold, else the default bound.
// Never below minThreshold: this value is the persist-time row bound, and a
// smaller one cannot hold stored = core + tail ≤ threshold (§4.1).
func (m *Memory) thresholdOrDefault() int {
	if m.thresholdBytes > 0 {
		if m.thresholdBytes < minThreshold {
			return minThreshold
		}
		return int(m.thresholdBytes)
	}
	return int(storage.DefaultSharedMemoryThreshold)
}

// sessionCurrentTurn returns T — the session's current turn number — derived as
// max(Turn) over the session's messages (HLD §5.1; no counter, no session state).
func sessionCurrentTurn(session *Session) int64 {
	if session == nil {
		return 0
	}
	if segMem, ok := session.SegmentedMem.(*SegmentedMemory); ok && segMem != nil {
		return segMem.CurrentTurn()
	}
	var t int64
	for _, m := range session.GetMessages() {
		if m.Turn > t {
			t = m.Turn
		}
	}
	return t
}

// GetOrCreateSession gets an existing session or creates a new one.
// If persistent storage is configured, attempts to load from database first.
// ctx is threaded through to storage operations to enable RLS user isolation.
func (m *Memory) GetOrCreateSession(ctx context.Context, sessionID string) *Session {
	return m.GetOrCreateSessionWithAgent(ctx, sessionID, "", "")
}

// GetOrCreateSessionWithAgent gets an existing session or creates a new one with agent metadata.
// This is used for multi-agent workflows where sub-agents need to access parent sessions.
// ctx is threaded through to storage operations to enable RLS user isolation.
// Parameters:
//   - ctx: Context with user identity for RLS-scoped storage access
//   - sessionID: Unique session identifier
//   - agentID: Agent identity (e.g., "coordinator", "analyzer-sub-agent")
//   - parentSessionID: Parent session ID (for sub-agents to access coordinator session)
//
// On a storage failure it logs the error and returns nil. Call
// GetOrCreateSessionWithAgentChecked to receive the error.
func (m *Memory) GetOrCreateSessionWithAgent(ctx context.Context, sessionID, agentID, parentSessionID string) *Session {
	session, err := m.getOrCreate(ctx, sessionID, agentID, parentSessionID, false, true, false, false, "")
	if err != nil && session == nil {
		zap.L().Error("failed to load or create session", zap.String("session_id", sessionID), zap.Error(err))
	}
	return session
}

// GetOrCreateSessionWithAgentChecked returns storage errors to the caller and
// fails closed: when the store cannot load the session, cannot say whether it
// exists, or cannot create its row, no session is returned or cached. The
// load error wraps ErrSessionNotLoaded and the store's error.
func (m *Memory) GetOrCreateSessionWithAgentChecked(ctx context.Context, sessionID, agentID, parentSessionID string) (*Session, error) {
	return m.getOrCreateSessionWithAgent(ctx, sessionID, agentID, parentSessionID)
}

func (m *Memory) getOrCreateSessionWithAgent(ctx context.Context, sessionID, agentID, parentSessionID string) (*Session, error) {
	return m.loadOrCreateSessionWithAgent(ctx, sessionID, agentID, parentSessionID, true, "")
}

// turnSession is the session a turn starts on (Chat, CompactSession), before
// the session lease. A store that cannot load the session refuses the turn
// and caches nothing. A new session whose first save fails is still served:
// ensurePendingSessionRow creates its row before the lease and the first
// message save.
func (m *Memory) turnSession(ctx context.Context, sessionID, agentID string) (*Session, error) {
	return m.getOrCreate(ctx, sessionID, agentID, "", false, true, true, false, "")
}

func (m *Memory) loadOrCreateSessionWithAgent(ctx context.Context, sessionID, agentID, parentSessionID string, create bool, name string) (*Session, error) {
	return m.getOrCreate(ctx, sessionID, agentID, parentSessionID, false, create, true, true, name)
}

// ReloadPendingSession is GetOrCreateSessionWithAgent for the caller that holds
// the session's turn (after holdSessionLease). It also retries the load of a
// session whose earlier load failed (reloadPending): a success replaces the
// cached empty stand-in with the stored session. Only the turn holder retries,
// so a session is never swapped out from under a running turn, and the stored
// rows it loads include everything the previous turn saved.
func (m *Memory) ReloadPendingSession(ctx context.Context, sessionID, agentID string) *Session {
	session, _ := m.reloadPendingSessionChecked(ctx, sessionID, agentID, true)
	return session
}

// reloadPendingSessionChecked is ReloadPendingSession with the error. create
// false is for a turn that must find the session (a resume): a session the
// store does not have is ErrSessionNotFound, and no row is created. A session
// that still cannot be loaded is returned as its stand-in, when there is one,
// with an error that wraps ErrSessionNotLoaded.
func (m *Memory) reloadPendingSessionChecked(ctx context.Context, sessionID, agentID string, create bool) (*Session, error) {
	m.mu.RLock()
	pending := m.reloadPending[sessionID]
	cached := m.sessions[sessionID]
	store := m.store
	m.mu.RUnlock()
	if pending && cached != nil && store != nil {
		// Probe the store without holding mu: during an outage the load (and
		// its timeout) must not stall every other session of this Memory. Only
		// a store that answers takes the lock and replaces the stand-in.
		if _, err := store.LoadSession(ctx, sessionID); err != nil && !errors.Is(err, ErrSessionNotFound) &&
			!loadErrorMeansMissing(ctx, store, sessionID) {
			zap.L().Warn("reload: the store still cannot load the session; it stays an empty stand-in",
				zap.String("session_id", sessionID), zap.Error(err))
			// What is cached now: another caller may have replaced the
			// stand-in while the probe waited on the store.
			m.mu.RLock()
			current := m.sessions[sessionID]
			m.mu.RUnlock()
			notLoaded := fmt.Errorf("load session %s: %w: %w", sessionID, ErrSessionNotLoaded, err)
			if current != nil {
				return current, notLoaded
			}
			return cached, notLoaded
		}
	}
	return m.getOrCreate(ctx, sessionID, agentID, "", true, create, false, false, "")
}

// getOrCreate is the one path that serves a session: from the cache, from the
// store, or new. retry is true for the caller that holds the session's turn
// (ReloadPendingSession): a session whose earlier load failed is loaded again.
// create is false for a caller that must find the session (a resume, a
// project session): a session the store does not have is ErrSessionNotFound,
// and no row is created. name is given to a session created here.
//
// strict and strictCreate are the contract of the calls that return an error
// (GetOrCreateSessionWithAgentChecked sets both). With strict, a store that
// cannot load the session gives no session, and nothing is cached. With
// strictCreate, a store that cannot say whether the session exists, or cannot
// create its row, gives no session either. Without them a session is always
// served: a failed load gives an empty stand-in that no turn runs on and the
// next turn loads again, and a failed first save is marked and retried
// (rowPending). A turn (turnSession) is strict about the load only: it runs
// on a new session whose first save failed, and the row is created before
// the session's next write.
//
// The error is nil for a session that can be used. A session whose load
// failed is returned as the cached empty stand-in together with an error that
// wraps ErrSessionNotLoaded and the store's error; with strict, with create
// false, or in a project execution, no stand-in is made and the session is nil.
func (m *Memory) getOrCreate(ctx context.Context, sessionID, agentID, parentSessionID string, retry, create, strict, strictCreate bool, name string) (*Session, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// A strict caller is never served a stand-in: it loads the session again.
	retry = retry || strict
	m.mu.RLock()
	projectStore := m.store
	m.mu.RUnlock()
	if err := AuthorizeProjectExecution(ctx, projectStore, sessionID); err != nil {
		return nil, err
	}
	projectRecord, projectScoped := ProjectExecution(ctx)
	validProjectSession := func(session *Session) bool {
		return !projectScoped || (session.AgentID == projectRecord.AgentID &&
			session.ParentSessionID == projectRecord.ParentSessionID &&
			session.UserID == types.UserIDOrDefault(ctx))
	}
	validCachedProjectSession := func(session *Session) bool {
		return validProjectSession(session) && (!projectScoped || m.projectSessions[sessionID] == projectRecord)
	}
	accessible := func(session *Session) bool {
		owner := session.UserID
		if owner == "" {
			owner = types.DefaultUserID
		}
		return owner == types.UserIDOrDefault(ctx)
	}
	var loadErr error
	// Fast path: read-lock check for existing session (most common case in
	// multi-turn conversations). No write lock needed if session already exists
	// and doesn't need metadata updates.
	m.mu.RLock()
	if session, ok := m.sessions[sessionID]; ok {
		if !validCachedProjectSession(session) {
			m.mu.RUnlock()
			return nil, ErrProjectSessionConflict
		}
		if !accessible(session) {
			m.mu.RUnlock()
			return nil, fmt.Errorf("%w: %s", ErrSessionNotFound, sessionID)
		}
		needsUpdate := (retry && m.reloadPending[sessionID]) ||
			(agentID != "" && session.AgentID == "") ||
			(parentSessionID != "" && session.ParentSessionID == "") ||
			session.SegmentedMem == nil ||
			session.FailureTracker == nil
		if !needsUpdate {
			m.mu.RUnlock()
			return session, nil
		}
	}
	m.mu.RUnlock()

	// Slow path: need to create or update. Read Memory config under read lock
	// first (to snapshot configuration), then build the session without any lock.
	m.mu.RLock()
	store := m.store
	sharedMem := m.sharedMemory
	sysFn := m.systemPromptFunc
	tracer := m.tracer
	llmProv := m.llmProvider
	maxCtx := m.maxContextTokens
	reservedOut := m.reservedOutputTokens
	compProfile := m.compressionProfile
	compressor := m.compressor
	thresholdBytes := m.thresholdBytes
	logger := m.logger
	ctxDebug := m.ctxDebug
	skillDeactivation := m.skillDeactivation
	protectedTurns := m.protectedRecentTurns
	gen := m.modelGen
	m.mu.RUnlock()

	// Check write-lock path: existing session that needs metadata update
	m.mu.Lock()
	// What the sessions take from the agent's model may have changed since
	// the snapshot (a runtime model switch): the paths below that build a
	// session under this lock read the current values.
	llmProv, compressor = m.llmProvider, m.compressor
	maxCtx, reservedOut = m.maxContextTokens, m.reservedOutputTokens
	gen = m.modelGen

	// Double-check: another goroutine may have created it while we waited for the write lock.
	// Defensive: also ensure SegmentedMem/FailureTracker are present — in the common
	// case they already are (ensureSessionMemory is a no-op), but this protects against
	// edge cases where a cached session has been stripped of these fields.
	cached, hasCached := m.sessions[sessionID]
	if hasCached {
		if !validCachedProjectSession(cached) {
			m.mu.Unlock()
			return nil, ErrProjectSessionConflict
		}
		if !accessible(cached) {
			m.mu.Unlock()
			return nil, fmt.Errorf("%w: %s", ErrSessionNotFound, sessionID)
		}
	}
	if session := cached; hasCached && !(retry && m.reloadPending[sessionID]) {
		m.updateSessionMetadata(session, agentID, parentSessionID, store, ctx, logger)
		m.ensureSessionMemory(session, sessionID, sysFn, compProfile, maxCtx, reservedOut,
			sharedMem, store, tracer, llmProv, compressor, ctx)
		if session.FailureTracker == nil {
			session.FailureTracker = newConsecutiveFailureTracker()
		}
		m.mu.Unlock()
		return session, nil
	}

	// Try loading from persistent store (still under write lock to prevent
	// duplicate loads, but store.LoadSession is typically fast for cache misses).
	// A cached session reaches here only when an earlier load failed: the
	// load is tried again, and a success replaces the empty session.
	loadFailed := false
	if store != nil {
		session, err := store.LoadSession(ctx, sessionID)
		// A strict caller takes any error but ErrSessionNotFound as a failed
		// read: it does not ask the store again whether the row exists.
		if err != nil && !strict && !errors.Is(err, ErrSessionNotFound) && loadErrorMeansMissing(ctx, store, sessionID) {
			// A store that does not wrap ErrSessionNotFound (a host store with
			// its own not-found error) and has no row for the id: a new
			// session, created and saved below as before.
			err = ErrSessionNotFound
		}
		if err != nil && !errors.Is(err, ErrSessionNotFound) {
			// A store that failed is not a new session: the session is served
			// as an empty stand-in, which no turn runs on. Say so, so a refused
			// turn can be traced to the failed read. The next turn tries the
			// load again.
			loadFailed = true
			loadErr = err
			zap.L().Error("reload: the store could not load the session; it is served as an empty stand-in, the next turn loads it again",
				zap.String("session_id", sessionID), zap.Bool("retry", hasCached), zap.Error(err))
		}
		if err == nil && session != nil {
			if !validProjectSession(session) {
				m.mu.Unlock()
				return nil, ErrProjectSessionConflict
			}
			if m.reloadPending[sessionID] {
				zap.L().Info("reload: the store loaded the session after an earlier failed load; the stand-in is replaced",
					zap.String("session_id", sessionID))
			}
			delete(m.reloadPending, sessionID)
			session.Messages = dropFoldedCalls(ctx, store, sessionID, session.Messages)
			m.updateSessionMetadata(session, agentID, parentSessionID, store, ctx, logger)
			// Sessions loaded from DB don't have SegmentedMem/FailureTracker
			// (they aren't persisted). Recreate them so compression and error
			// tracking continue to work across restarts.
			needsReplay := session.SegmentedMem == nil
			m.ensureSessionMemory(session, sessionID, sysFn, compProfile, maxCtx, reservedOut,
				sharedMem, store, tracer, llmProv, compressor, ctx)
			if session.FailureTracker == nil {
				session.FailureTracker = newConsecutiveFailureTracker()
			}
			// Reload is a read (HLD §8): the rows come back already filtered
			// folded=false and seq-ordered; ReplayMessages is a pure bulk
			// append; the newest 'fold' snapshot is the summary. No compaction,
			// no compressor calls on load — live and restored are the same read
			// of the same rows.
			var restoreSnapshot []Message
			var replayInto *SegmentedMemory
			var activateSkill func(sessionID, skillName string)
			if needsReplay {
				if segMem, ok := session.SegmentedMem.(*SegmentedMemory); ok {
					replayInto = segMem
				}
				restoreSnapshot = make([]Message, len(session.Messages))
				copy(restoreSnapshot, session.Messages)
				activateSkill = m.restoreActivateSkill
			}
			if replayInto != nil {
				replayInto.ReplayMessages(ctx, restoreSnapshot)
				n, text, err := newestFold(ctx, store, sessionID)
				if err != nil {
					m.mu.Unlock()
					return nil, fmt.Errorf("load session summary: %w", err)
				}
				if n > 0 {
					replayInto.setSummary(n, text)
				}
			}
			m.sessions[sessionID] = session
			if projectScoped {
				if m.projectSessions == nil {
					m.projectSessions = make(map[string]ProjectSessionRecord)
				}
				m.projectSessions[sessionID] = projectRecord
			}
			m.mu.Unlock()

			// Restore re-fire runs after replay and outside the lock,
			// reconstructing skill activations from the durable snapshot.
			if activateSkill != nil {
				m.reFireOnRestore(sessionID, restoreSnapshot, activateSkill, ctxDebug)
			}
			return session, nil
		}
		if loadFailed {
			if projectScoped || !create || strict {
				// A caller that must find the session gets no stand-in.
				m.mu.Unlock()
				return nil, fmt.Errorf("load session %s: %w: %w", sessionID, ErrSessionNotLoaded, loadErr)
			}
		} else {
			// The store answered: it has no such session for this caller.
			if projectScoped {
				m.mu.Unlock()
				return nil, fmt.Errorf("%w: %s", ErrProjectSessionNotFound, sessionID)
			}
			if !create {
				m.mu.Unlock()
				return nil, fmt.Errorf("%w: %s", ErrSessionNotFound, sessionID)
			}
			if strictCreate && !hasCached {
				// A row the caller cannot load is another caller's session.
				exists, existsErr := store.SessionExists(ctx, sessionID)
				if existsErr != nil {
					m.mu.Unlock()
					return nil, fmt.Errorf("check session existence: %w", existsErr)
				}
				if exists {
					m.mu.Unlock()
					return nil, fmt.Errorf("%w: %s", ErrSessionNotFound, sessionID)
				}
			}
		}
	}
	if !create && !hasCached {
		m.mu.Unlock()
		return nil, fmt.Errorf("%w: %s", ErrSessionNotFound, sessionID)
	}

	if hasCached {
		// The retry of a failed load: still failing, keep serving the
		// stand-in; or the store now
		// says the session does not exist, so the cached one is the session.
		if loadFailed {
			m.mu.Unlock()
			return cached, fmt.Errorf("load session %s: %w: %w", sessionID, ErrSessionNotLoaded, loadErr)
		}
		// The store answered that there is no such session: the stand-in
		// is the session from now on. Clear its mark and create its row,
		// which was never saved (messages need it).
		delete(m.reloadPending, sessionID)
		delete(m.standIns, weak.Make(cached))
		m.mu.Unlock()
		if store != nil {
			if err := store.SaveSession(ctx, cached); err != nil {
				// The same state as a failed first save of a new session:
				// cached with no row. Same logger, same level.
				m.log().Error("reload: the store has no such session, and creating its row failed; its row is created before the session's next write, or by the next save",
					zap.String("session_id", sessionID), zap.Error(err))
				m.markRowPending(cached)
			}
		}
		return cached, nil
	}

	// Not found in cache or store. Release the lock so other goroutines
	// working on different sessions aren't blocked while we build the
	// SegmentedMemory (which involves tiktoken calls).
	m.mu.Unlock()

	// Build SegmentedMemory OUTSIDE any lock — this is the expensive part.
	romContent := "Use available tools to help the user accomplish their goals. Never fabricate data - only report what tools actually return."
	if sysFn != nil {
		romContent = sysFn(ctx)
	}

	var segMem *SegmentedMemory
	if compProfile != nil {
		segMem = NewSegmentedMemoryWithCompression(romContent, maxCtx, reservedOut, *compProfile)
	} else {
		segMem = NewSegmentedMemory(romContent, maxCtx, reservedOut)
	}

	// Inject dependencies
	if sharedMem != nil {
		segMem.SetSharedMemory(sharedMem)
	}
	if store != nil {
		segMem.SetSessionStore(store, sessionID)
	}
	if tracer != nil {
		segMem.SetTracer(tracer)
	}
	if llmProv != nil {
		segMem.SetLLMProvider(llmProv)
	}
	if compressor != nil {
		segMem.SetCompressor(compressor)
	}
	if thresholdBytes > 0 {
		segMem.SetThreshold(thresholdBytes)
	}
	segMem.SetContextDebug(ctxDebug)
	segMem.SetSkillDeactivationHook(skillDeactivation)
	if protectedTurns > 0 {
		segMem.SetProtectedRecentTurns(protectedTurns)
	}

	session := &Session{
		ID:      sessionID,
		Name:    name,
		AgentID: agentID,
		// Ownership is stamped at creation from the authenticated context so
		// every RPC path (Chat, Weave, StreamWeave, workflows) produces owned
		// sessions; empty on identity-less single-tenant deployments.
		UserID:          types.UserIDFromContext(ctx),
		ParentSessionID: parentSessionID,
		Messages:        []Message{},
		Context:         make(map[string]interface{}),
		CreatedAt:       time.Now(),
		UpdatedAt:       time.Now(),
		Incarnation:     time.Now().UnixNano(),
		SegmentedMem:    segMem,
		FailureTracker:  newConsecutiveFailureTracker(),
	}

	// Insert fully-built session under write lock.
	// Double-check: another goroutine may have created the same session
	// while we were building SegmentedMemory.
	m.mu.Lock()
	for {
		if existing, ok := m.sessions[sessionID]; ok {
			// Another goroutine beat us — use theirs, discard ours.
			m.mu.Unlock()
			if !accessible(existing) {
				return nil, fmt.Errorf("%w: %s", ErrSessionNotFound, sessionID)
			}
			return existing, nil
		}
		if m.modelGen == gen {
			break
		}
		// The agent's model changed while the session was built from the
		// snapshot: it takes the current values before anyone can see it.
		// The compressor's framing text is a prompt-registry lookup, so it
		// is resolved without mu, as applyModelUpdate does; the generation
		// is then checked again.
		nowLLM, nowCompressor := m.llmProvider, m.compressor
		nowWindow, nowReserved := m.maxContextTokens, m.reservedOutputTokens
		gen = m.modelGen
		m.mu.Unlock()
		segMem.SetLLMProvider(nowLLM)
		var heading, caveat string
		if nowCompressor != nil {
			heading, caveat = compressorFraming(nowCompressor)
		}
		segMem.adoptModel(nil, nowCompressor, heading, caveat, true, nowWindow, nowReserved)
		m.mu.Lock()
	}
	if strictCreate && store != nil {
		// The row is inserted before the session is visible, and never
		// written over: a store with CreateSessionIfAbsent answers whether
		// this call made the row.
		var err error
		inserted := true
		if creator, ok := store.(AtomicSessionCreator); ok {
			inserted, err = creator.CreateSessionIfAbsent(ctx, session)
		} else {
			err = store.SaveSession(ctx, session)
		}
		if err != nil {
			m.mu.Unlock()
			return nil, fmt.Errorf("save new session: %w", err)
		}
		if !inserted {
			// The store has a row the load did not return: the session was
			// created elsewhere since, or it is not this caller's.
			m.mu.Unlock()
			return m.getOrCreate(ctx, sessionID, agentID, parentSessionID, retry, false, strict, strictCreate, "")
		}
		m.sessions[sessionID] = session
		m.mu.Unlock()
		return session, nil
	}
	m.sessions[sessionID] = session
	if loadFailed {
		if m.reloadPending == nil {
			m.reloadPending = make(map[string]bool)
		}
		m.reloadPending[sessionID] = true
		m.markStandInLocked(session)
	}
	m.mu.Unlock()

	// Persist to store if configured (outside lock). Not after a failed
	// load: the session most likely exists in the store, and an empty
	// placeholder must not overwrite its row.
	if store != nil && !loadFailed {
		if err := store.SaveSession(ctx, session); err != nil {
			// The session is cached with no stored row. Say so and mark it:
			// the session lease (with the execution log on) and the message
			// rows need the row. Without the mark every later turn failed on
			// the lease, and without the lease this turn's messages were not
			// stored.
			m.log().Error("the first save of a new session failed; its row is created before the session's next write, or by the next save",
				zap.String("session_id", sessionID), zap.Error(err))
			m.markRowPending(session)
		}
	}

	if loadFailed {
		return session, fmt.Errorf("load session %s: %w: %w", sessionID, ErrSessionNotLoaded, loadErr)
	}
	return session, nil
}

// reFireOnRestore reconstructs a restored session's runtime state from its
// durable messages. It walks the durable snapshot (never the compacted L1/L2,
// where load markers are gone) and, via the injected hook, re-activates each
// loaded skill with its required tools. It performs activation and tool
// advertisement only — no conversation message, no task — so a replayed
// session advertises the same tools and reports the same active skills as a
// live one.
func (m *Memory) reFireOnRestore(sessionID string, messages []Message,
	activateSkill func(sessionID, skillName string),
	ctxDebug *contextDebug,
) {
	// The durable re-fire key (HLD §8, blueprint A8): an assistant row's
	// tool_calls entry with name=manage_skills, input.action=load, paired by
	// position (pairToolResults: tool-call IDs repeat on Gemini) with a tool
	// row whose content starts with "Skill loaded: " — the confirmation
	// manage_skills already emits. This key survives cloud persistence, which
	// never stores ToolResult metadata.
	loadsReactivated := 0
	refired := make(map[string]bool)
	if activateSkill != nil {
		for _, p := range pairToolResults(messages) {
			name := skillLoadName(messages[p.row].ToolCalls[p.call])
			if name == "" || refired[name] || !strings.HasPrefix(messages[p.result].Content, "Skill loaded: ") {
				continue
			}
			refired[name] = true
			activateSkill(sessionID, name)
			loadsReactivated++
		}
	}

	// Mutation-debug: the runtime state this restore pass reconstructed.
	// No-op unless the context-dump switch is on.
	if ctxDebug.on() {
		zap.L().Debug("context mutation: restore re-fire",
			zap.String("session_id", sessionID),
			zap.Int("turn", ctxDebug.turn(sessionID)),
			zap.Int("loads_reactivated", loadsReactivated))
	}
}

// errNoRowUsageAdder is addRowUsage's answer for a store without
// RowUsageAdder.
var errNoRowUsageAdder = errors.New("the store cannot add usage to a row: it has no RowUsageAdder")

// addRowUsage adds u to row seq of the session through the store's
// RowUsageAdder. Agent.billOnLastRow calls it when a turn ends on an error
// with cost that no row holds. A store without the operation answers
// errNoRowUsageAdder.
func (m *Memory) addRowUsage(ctx context.Context, sessionID string, seq int64, u Usage) error {
	adder, ok := m.store.(RowUsageAdder)
	if !ok {
		return errNoRowUsageAdder
	}
	return adder.AddRowUsage(ctx, sessionID, seq, u)
}

// dropFoldedCalls removes, from the assistant rows of a session read from the
// store, each tool call whose result row is stored folded. GetOrCreateSession
// calls it on reload, before the rows are replayed.
//
// The in-loop fold keeps the last turns' words and removes their tool
// traffic: in memory the kept assistant rows lose their calls
// (foldSplitLocked), and in the store their results are flagged folded, but
// the rows keep tool_calls_json. The reload read leaves folded rows out, so
// without this step the compile gave each such call the synthetic "did not
// complete" result, which tells the model to run again a call that ran. The
// reload then sends what the live session sends.
//
// A call with no stored result (the process stopped before the result was
// written) is kept: the compile gives it the synthetic result, which is the
// re-run door. The extra read runs only when a loaded call has no loaded
// result, and starts at the first such row. A read that fails leaves the rows
// as they are and logs; the synthetic results then stand.
func dropFoldedCalls(ctx context.Context, store SessionStorage, sessionID string, msgs []Message) []Message {
	// Calls with no loaded result, paired by position (pairToolResults):
	// tool-call IDs repeat (Gemini) or are empty (older Ollama), so a result
	// answers one call, not every call that shares its ID.
	answered := make(map[[2]int]bool)
	for _, p := range pairToolResults(msgs) {
		answered[[2]int{p.row, p.call}] = true
	}
	var lo int64 = math.MaxInt64
	for i := range msgs {
		if msgs[i].Role != "assistant" {
			continue
		}
		for j := range msgs[i].ToolCalls {
			if answered[[2]int{i, j}] {
				continue
			}
			if seq, err := strconv.ParseInt(msgs[i].ID, 10, 64); err == nil && seq < lo {
				lo = seq
			}
		}
	}
	if lo == math.MaxInt64 {
		return msgs // every call has its result, or no row has a durable seq
	}
	rows, err := store.ListMessagesBySeqRange(ctx, sessionID, lo, math.MaxInt64)
	if err != nil {
		zap.L().Warn("reload: cannot read the folded results; calls without a loaded result are sent as not completed",
			zap.String("session_id", sessionID), zap.Error(err))
		return msgs
	}
	// The stored rows, folded ones included, paired the same way: a call is
	// dropped when its own result is stored folded. Keyed by the assistant
	// row's seq and the call's index, which are the same in msgs and rows.
	type callKey struct {
		seq  string
		call int
	}
	folded := make(map[callKey]bool)
	for _, p := range pairToolResults(rows) {
		if rows[p.result].Folded {
			folded[callKey{rows[p.row].ID, p.call}] = true
		}
	}
	if len(folded) == 0 {
		return msgs
	}
	out := make([]Message, len(msgs))
	copy(out, msgs)
	for i := range out {
		if out[i].Role != "assistant" || len(out[i].ToolCalls) == 0 {
			continue
		}
		var calls []ToolCall
		changed := false
		for j, c := range out[i].ToolCalls {
			if folded[callKey{out[i].ID, j}] && !answered[[2]int{i, j}] {
				changed = true
				continue
			}
			calls = append(calls, c)
		}
		if changed {
			out[i].ToolCalls = calls
		}
	}
	return out
}

// loadSummary installs the newest 'fold' summary version from the snapshot
// table (HLD §4.6, §8).
func (m *Memory) loadSummary(ctx context.Context, store SessionStorage, sessionID string, segMem *SegmentedMemory) {
	if store == nil || segMem == nil {
		return
	}
	n, text, err := newestFold(ctx, store, sessionID)
	if err != nil {
		m.logger.Warn("Failed to load summary versions",
			zap.String("session_id", sessionID),
			zap.Error(err))
		return
	}
	if n > 0 {
		segMem.setSummary(n, text)
	}
}

// newestFold is a session's newest summary version: rows are {"n","text"}
// JSON under snapshot_type='fold', and the newest is max(n). n is 0 when the
// session never folded.
func newestFold(ctx context.Context, store SessionStorage, sessionID string) (int, string, error) {
	snapshots, err := store.LoadMemorySnapshots(ctx, sessionID, "fold", 0)
	if err != nil {
		return 0, "", err
	}
	bestN, bestText := 0, ""
	for _, snap := range snapshots {
		var v struct {
			N    int    `json:"n"`
			Text string `json:"text"`
		}
		if err := json.Unmarshal([]byte(snap.Content), &v); err != nil {
			continue
		}
		if v.N > bestN {
			bestN, bestText = v.N, v.Text
		}
	}
	return bestN, bestText, nil
}

// SetProtectedRecentTurns configures K (config ProtectedRecentTurns) — the
// recent turns of either role the in-loop fold keeps, the user turns the
// pressure ladder starts from — for existing and future sessions.
func (m *Memory) SetProtectedRecentTurns(k int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if k <= 0 {
		return
	}
	m.protectedRecentTurns = k
	for _, session := range m.sessions {
		if segMem, ok := session.SegmentedMem.(*SegmentedMemory); ok && segMem != nil {
			segMem.SetProtectedRecentTurns(k)
		}
	}
}

// SetSkillDeactivationHook wires the skills orchestrator's deactivation path
// into every session's memory (existing and future): fold deactivates skills
// whose manage_skills load pair lies inside the folded region (HLD §4.5).
func (m *Memory) SetSkillDeactivationHook(fn func(sessionID, skillName string)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.skillDeactivation = fn
	for _, session := range m.sessions {
		if segMem, ok := session.SegmentedMem.(*SegmentedMemory); ok && segMem != nil {
			segMem.SetSkillDeactivationHook(fn)
		}
	}
}

// updateSessionMetadata updates agent/parent metadata if not already set (must hold m.mu write lock or session-specific lock).
func (m *Memory) updateSessionMetadata(session *Session, agentID, parentSessionID string, store SessionStorage, ctx context.Context, logger *zap.Logger) {
	updated := false
	if agentID != "" && session.AgentID == "" {
		session.AgentID = agentID
		updated = true
	}
	if parentSessionID != "" && session.ParentSessionID == "" {
		session.ParentSessionID = parentSessionID
		updated = true
	}
	if updated && store != nil {
		if err := store.SaveSession(ctx, session); err != nil {
			logger.Warn("Failed to persist session metadata",
				zap.String("session_id", session.ID),
				zap.Error(err))
		}
	}
}

// ensureSessionMemory initializes SegmentedMemory if nil (must hold m.mu write lock or session-specific lock).
func (m *Memory) ensureSessionMemory(session *Session, sessionID string,
	sysFn SystemPromptFunc, compProfile *CompressionProfile,
	maxCtx, reservedOut int,
	sharedMem *storage.SharedMemoryStore, store SessionStorage,
	tracer observability.Tracer, llmProv LLMProvider, compressor MemoryCompressor,
	ctx context.Context,
) {
	if session.SegmentedMem != nil {
		return
	}

	romContent := "Use available tools to help the user accomplish their goals. Never fabricate data - only report what tools actually return."
	if sysFn != nil {
		romContent = sysFn(ctx)
	}

	if compProfile != nil {
		session.SegmentedMem = NewSegmentedMemoryWithCompression(romContent, maxCtx, reservedOut, *compProfile)
	} else {
		session.SegmentedMem = NewSegmentedMemory(romContent, maxCtx, reservedOut)
	}

	if segMem, ok := session.SegmentedMem.(*SegmentedMemory); ok {
		if sharedMem != nil {
			segMem.SetSharedMemory(sharedMem)
		}
		if store != nil {
			segMem.SetSessionStore(store, sessionID)
		}
		if tracer != nil {
			segMem.SetTracer(tracer)
		}
		if llmProv != nil {
			segMem.SetLLMProvider(llmProv)
		}
		if compressor != nil {
			segMem.SetCompressor(compressor)
		}
		// m.mu is held by the caller, so m.thresholdBytes is read safely here.
		if m.thresholdBytes > 0 {
			segMem.SetThreshold(m.thresholdBytes)
		}
		segMem.SetContextDebug(m.ctxDebug)
		segMem.SetSkillDeactivationHook(m.skillDeactivation)
		if m.protectedRecentTurns > 0 {
			segMem.SetProtectedRecentTurns(m.protectedRecentTurns)
		}
	}
}

// GetSession retrieves a session by ID.
func (m *Memory) GetSession(sessionID string) (*Session, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	session, ok := m.sessions[sessionID]
	return session, ok
}

// DeleteSession removes a session.
func (m *Memory) DeleteSession(sessionID string) {
	m.mu.Lock()
	defer m.mu.Unlock()

	delete(m.sessions, sessionID)
	delete(m.projectSessions, sessionID)
	delete(m.turnPayloads, sessionID)
	delete(m.reloadPending, sessionID)
	delete(m.rowPending, sessionID)
}

// ListSessions returns all active sessions.
func (m *Memory) ListSessions() []*Session {
	m.mu.RLock()
	defer m.mu.RUnlock()

	sessions := make([]*Session, 0, len(m.sessions))
	for _, session := range m.sessions {
		sessions = append(sessions, session)
	}

	return sessions
}

// CountSessions returns the number of active sessions.
func (m *Memory) CountSessions() int {
	m.mu.RLock()
	defer m.mu.RUnlock()

	return len(m.sessions)
}

// ClearAll removes all sessions from memory (does not affect persistent store).
func (m *Memory) ClearAll() {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.sessions = make(map[string]*Session)
	m.projectSessions = nil
	m.turnPayloads = nil
}

// HasStore reports whether a persistent session store is configured. Every
// Persist* method is a silent no-op returning nil without one, so a caller
// that needs a message to be DURABLE — not merely "persisted without error" —
// has to ask this separately. The HITL park pre-scan is the case: it may only
// raise a durable request row for a batch that will still exist after a
// restart.
func (m *Memory) HasStore() bool { return m.store != nil }

// PersistSession saves a session to persistent storage if configured.
func (m *Memory) PersistSession(ctx context.Context, session *Session) error {
	if m.store == nil {
		return nil // No-op if no store configured
	}
	if m.isLoadPlaceholder(session) {
		// The store failed to load this session, so the cached session is an
		// empty stand-in: saving it would overwrite the stored row's name,
		// context and totals. Its messages are still saved row by row; the
		// next turn's ReloadPendingSession loads the real session again.
		zap.L().Info("persist: the session was not loaded from the store; its row is left as stored",
			zap.String("session_id", session.ID))
		return nil
	}
	if err := m.store.SaveSession(ctx, session); err != nil {
		return err
	}
	// A new session whose first save failed has its row now.
	m.clearRowPending(session.ID)
	return nil
}

// loadErrorMeansMissing asks the store whether a session it failed to load
// exists at all. Only a definite "no row" makes the failure a missing session:
// a session that exists, or a store that cannot answer, is a failed load.
// On the SQLite store SessionExists counts rows of any owner, so another
// user's session is a failed load here too. The Postgres store answers under
// the caller's row security, so there another user's session reads as
// missing; it is still never created over, because the row's id is taken
// (CreateSessionIfAbsent and SaveSession insert nothing over it).
func loadErrorMeansMissing(ctx context.Context, store SessionStorage, sessionID string) bool {
	exists, err := store.SessionExists(ctx, sessionID)
	return err == nil && !exists
}

// ensurePendingSessionRow creates the stored row of a cached session that has
// none, in two cases. Agent.holdSessionLease calls it at every entry into the
// conversation loop, with or without the execution log. With the log, the
// lease row references the session row: without the row no turn could take
// the lease, and the session stayed wedged. Without the log, the message rows
// reference it: every message save of the turn failed on the foreign key, and
// the turn's messages were never stored.
//
// A stand-in (an earlier load failed, reloadPending): a new session first
// seen during an outage has no row, and no turn could retry the load
// (ReloadPendingSession). The stand-in stays marked; the turn that then holds
// the lease reloads the session and replaces the stand-in with the stored
// one.
//
// A new session whose first save failed (rowPending): the session is real
// and has no row. The mark is cleared when the row exists.
//
// Both cases ask the store with SessionExists, the cheap check, not with a
// full load (the lease holder loads the session once, afterwards). A row
// that exists is left alone. A store that cannot answer is left alone for a
// stand-in (the lease attempt reports it) and is an error for a session
// with no row. Only "no row" creates one, with
// SessionRowCreator.CreateSessionIfAbsent when the store has it, so nothing
// is written over a row. A store without it is saved with SaveSession, which
// does write over a row; on that path only, the session is loaded first and
// nothing is saved when it loads, so a SessionExists that wrongly answered
// "no row" costs a load and not the stored session.
//
// On the SQLite store SessionExists counts rows of any owner, so an id that
// another user owns is never taken as missing. The Postgres store answers
// under the caller's row security: such an id reads as missing,
// CreateSessionIfAbsent then inserts nothing (the id is taken), and the
// lease table's policy refuses the lease. With the execution log, no turn
// can run on the session meanwhile: none can hold its lease while its row is
// missing.
func (m *Memory) ensurePendingSessionRow(ctx context.Context, sessionID string) error {
	m.mu.RLock()
	pending := m.reloadPending[sessionID]
	noRow := m.rowPending[sessionID]
	cached := m.sessions[sessionID]
	store := m.store
	m.mu.RUnlock()
	if (!pending && !noRow) || cached == nil || store == nil {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// Ask without the lock, as ReloadPendingSession does.
	exists, err := store.SessionExists(ctx, sessionID)
	if err != nil {
		if noRow {
			return fmt.Errorf("checking the row of session %s: %w", sessionID, err)
		}
		return nil // The store still cannot answer; the lease attempt reports it.
	}
	if exists {
		m.clearRowPending(sessionID)
		return nil // The row is there; the lease can be taken.
	}
	// Copy what the row needs under the lock: the session is shared.
	m.mu.RLock()
	row := &Session{
		ID: cached.ID, AgentID: cached.AgentID, UserID: cached.UserID,
		ParentSessionID: cached.ParentSessionID, Context: map[string]interface{}{},
		CreatedAt: cached.CreatedAt, UpdatedAt: cached.UpdatedAt, Incarnation: cached.Incarnation,
	}
	m.mu.RUnlock()
	logger := m.log()
	if c, ok := store.(SessionRowCreator); ok {
		created, err := c.CreateSessionIfAbsent(ctx, row)
		if err != nil {
			return fmt.Errorf("creating the row of session %s: %w", sessionID, err)
		}
		if created {
			logger.Info("the store had no row for the session; created it before the session's next write",
				zap.String("session_id", sessionID), zap.Bool("load_pending", pending))
		} else {
			logger.Info("the session's row was already taken when the store was asked to create it; nothing was written before the session's next write",
				zap.String("session_id", sessionID), zap.Bool("load_pending", pending))
		}
		m.clearRowPending(sessionID)
		return nil
	}
	// A store without CreateSessionIfAbsent: SaveSession writes over a row,
	// and only SessionExists said there is none. An answer that is wrong (an
	// embedder's store), or a row inserted since, would get this empty row
	// saved over the stored session. So on this path the session is loaded
	// first: a session that loads has a row, and nothing is saved.
	if loaded, err := store.LoadSession(ctx, sessionID); err == nil && loaded != nil {
		logger.Warn("the store answered that the session has no row, but it loads the session; nothing was written before the session's next write",
			zap.String("session_id", sessionID), zap.Bool("load_pending", pending))
		m.clearRowPending(sessionID)
		return nil
	}
	if err := store.SaveSession(ctx, row); err != nil {
		return fmt.Errorf("creating the row of session %s: %w", sessionID, err)
	}
	logger.Info("the store had no row for the session; created it before the session's next write",
		zap.String("session_id", sessionID), zap.Bool("load_pending", pending))
	m.clearRowPending(sessionID)
	return nil
}

// isLoadPlaceholder reports whether session is an empty stand-in created after
// a failed load, which must never be saved over the stored row. It holds for
// the object itself, cached or not: a turn can still hold a stand-in after the
// recovered session replaced it in the cache.
func (m *Memory) isLoadPlaceholder(session *Session) bool {
	if session == nil {
		return false
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	_, ok := m.standIns[weak.Make(session)]
	return ok
}

// markStandInLocked records session as a stand-in and prunes the marks of
// stand-ins nothing references any more. Must hold mu for writing.
func (m *Memory) markStandInLocked(session *Session) {
	if m.standIns == nil {
		m.standIns = make(map[weak.Pointer[Session]]struct{})
	}
	for wp := range m.standIns {
		if wp.Value() == nil {
			delete(m.standIns, wp)
		}
	}
	m.standIns[weak.Make(session)] = struct{}{}
}

// PersistMessage saves a message's durable row, once, applying the fixed write
// rules of HLD §4 to the stored copy — the in-memory message stays whole. The
// store derives the row's seq and turn at insert and stamps both back onto msg;
// turnStart is passed only by the Chat()-entry persist site — the only
// turn-incrementing event.
//
// Write rules applied here (loom's single persist seam):
//   - §4.1 truncation: every tool result row is bounded at the threshold,
//     tail included (core cut backward to a rune boundary + normative tail).
//   - an assistant message with no text and no calls is not persisted.
func (m *Memory) PersistMessage(ctx context.Context, sessionID string, msg *Message, turnStart bool) error {
	if m.store == nil {
		if _, scoped := ProjectExecution(ctx); scoped && turnStart {
			return fmt.Errorf("project turn requires a persistent store")
		}
		return nil // No-op if no store configured
	}

	if _, scoped := ProjectExecution(ctx); scoped && turnStart {
		store, ok := m.store.(ProjectTurnStorage)
		if !ok {
			return fmt.Errorf("project turn snapshots are not supported by this store")
		}
		note, ok := ctx.Value(projectParentContextKey{}).(string)
		if !ok {
			return fmt.Errorf("project turn parent context was not prepared")
		}
		return store.SaveProjectTurnMessage(ctx, sessionID, msg, note)
	}

	threshold := m.thresholdOrDefault()

	switch msg.Role {
	case "assistant":
		if msg.Content == "" && len(msg.ToolCalls) == 0 && len(msg.ContentBlocks) == 0 {
			// An assistant message with no text and no calls is not persisted.
			// In memory the message stays intact for the turn.
			return nil
		}
		stored := *msg
		// Thinking blocks never persist (signatures are turn-scoped replay
		// material); the plain Thinking text rides the stored copy for
		// display (thinking_content).
		stored.ThinkingBlocks = nil
		if err := m.store.SaveMessage(ctx, sessionID, &stored, turnStart); err != nil {
			return err
		}
		msg.ID = stored.ID
		msg.Turn = stored.Turn
		return nil

	case "tool":
		stored := *msg
		// Snapshot spill + truncation (§4.1): persist is the last moment the
		// full bytes exist — the stored row below IS the truncation.
		stored.Content = truncateToolRowContent(stored.Content, threshold)
		// The raw ToolResult record rides the row as tool_result_json; a payload
		// copy above the threshold would defeat the §4.1 row bound, so it is
		// dropped from the stored copy (content already carries the rendered
		// form; recovery is re-run).
		if stored.ToolResult != nil {
			if raw, err := json.Marshal(stored.ToolResult); err != nil || len(raw) > threshold {
				stored.ToolResult = nil
			}
		}
		if err := m.store.SaveMessage(ctx, sessionID, &stored, turnStart); err != nil {
			return err
		}
		msg.ID = stored.ID
		msg.Turn = stored.Turn
		return nil

	default:
		return m.store.SaveMessage(ctx, sessionID, msg, turnStart)
	}
}

// PersistToolExecution saves a tool execution to persistent storage if configured.
func (m *Memory) PersistToolExecution(ctx context.Context, sessionID string, exec ToolExecution) error {
	if m.store == nil {
		return nil // No-op if no store configured
	}
	return m.store.SaveToolExecution(ctx, sessionID, exec)
}

// SetSharedMemory configures shared memory for all sessions.
// This will inject the shared memory into all existing sessions
// and ensure future sessions also get it.
func (m *Memory) SetSharedMemory(sharedMemory *storage.SharedMemoryStore) {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.sharedMemory = sharedMemory

	// Inject into all existing sessions
	for _, session := range m.sessions {
		if session.SegmentedMem != nil {
			if segMem, ok := session.SegmentedMem.(*SegmentedMemory); ok {
				segMem.SetSharedMemory(sharedMemory)
			}
		}
	}
}

// SetTracer sets the observability tracer for all sessions (existing and future).
// This enables error logging and metrics collection for memory operations.
func (m *Memory) SetTracer(tracer observability.Tracer) {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.tracer = tracer

	// Inject into all existing sessions
	for _, session := range m.sessions {
		if session.SegmentedMem != nil {
			if segMem, ok := session.SegmentedMem.(*SegmentedMemory); ok {
				segMem.SetTracer(tracer)
			}
		}
	}
}

// GetStore returns the SessionStorage if persistence is enabled, nil otherwise.
// Used for registering cleanup hooks and accessing persistence layer.
func (m *Memory) GetStore() SessionStorage {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.store
}

// SetCompressor sets the LLM-powered compressor for L2 compaction across all
// sessions (existing and future). With a compressor present, compaction routes
// through it; without one, the fold drops old turns with an "(unsummarized)"
// marker instead of summarising them.
func (m *Memory) SetCompressor(compressor MemoryCompressor) {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.compressor = compressor
	m.modelGen++

	// Inject into all existing sessions
	for _, session := range m.sessions {
		if session.SegmentedMem != nil {
			if segMem, ok := session.SegmentedMem.(*SegmentedMemory); ok {
				segMem.SetCompressor(compressor)
			}
		}
	}
}

// SetLLMProvider sets the LLM provider for semantic search reranking (existing and future sessions).
// This enables LLM-based relevance scoring to improve search quality beyond BM25 keyword matching.
func (m *Memory) SetLLMProvider(llm LLMProvider) {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.llmProvider = llm
	m.modelGen++

	// Inject into all existing sessions
	for _, session := range m.sessions {
		if session.SegmentedMem != nil {
			if segMem, ok := session.SegmentedMem.(*SegmentedMemory); ok {
				segMem.SetLLMProvider(llm)
			}
		}
	}
}

// AddMessage adds a message to a session and notifies observers.
// This is the preferred way to add messages when real-time updates are needed.
// Falls back to session.AddMessage if session not found in Memory.
// ctx is threaded through to enable RLS-aware storage operations.
func (m *Memory) AddMessage(ctx context.Context, sessionID string, msg Message) {
	m.mu.RLock()
	session, found := m.sessions[sessionID]
	m.mu.RUnlock()

	if !found {
		// Session not in memory, nothing to do (will be handled by caller)
		return
	}

	// Stamp the turn (derived, never counted — HLD §4.5) and persist BEFORE the
	// in-memory append so the store-derived seq and turn land on the copy that
	// enters L1. PersistMessage applies the §4 write rules.
	msg.Turn = sessionCurrentTurn(session)
	if err := m.PersistMessage(ctx, sessionID, &msg, false); err != nil {
		m.logger.Warn("Failed to persist message to storage",
			zap.String("session_id", sessionID),
			zap.String("role", msg.Role),
			zap.Error(err))
	}

	// Add message to session (this handles SegmentedMem if configured)
	session.AddMessage(ctx, msg)

	// Notify observers if session has an agent_id
	if session.AgentID != "" {
		m.notifyObservers(session.AgentID, sessionID, msg)
	}
}

// RegisterObserver registers an observer for a specific agent's memory updates.
// The observer will be notified when messages are added to any session for this agent.
// This enables real-time cross-session updates.
func (m *Memory) RegisterObserver(agentID string, observer MemoryObserver) {
	m.observersMu.Lock()
	defer m.observersMu.Unlock()

	if m.observers == nil {
		m.observers = make(map[string][]MemoryObserver)
	}

	m.observers[agentID] = append(m.observers[agentID], observer)
}

// UnregisterObserver removes an observer for a specific agent.
// Note: This does a simple identity comparison, so the same observer instance must be passed.
func (m *Memory) UnregisterObserver(agentID string, observer MemoryObserver) {
	m.observersMu.Lock()
	defer m.observersMu.Unlock()

	observers := m.observers[agentID]
	for i, obs := range observers {
		if obs == observer {
			// Remove by swapping with last element and truncating
			m.observers[agentID] = append(observers[:i], observers[i+1:]...)
			break
		}
	}

	// Clean up empty observer lists
	if len(m.observers[agentID]) == 0 {
		delete(m.observers, agentID)
	}
}

// notifyObservers notifies all registered observers for an agent when a message is added.
// This is called internally after a message is saved to a session.
func (m *Memory) notifyObservers(agentID string, sessionID string, msg Message) {
	if agentID == "" {
		return // No agent ID, no observers to notify
	}

	m.observersMu.RLock()
	observers := m.observers[agentID]
	m.observersMu.RUnlock()

	// Notify observers asynchronously to avoid blocking message save
	for _, observer := range observers {
		go func(obs MemoryObserver) {
			obs.OnMessageAdded(agentID, sessionID, msg)
		}(observer)
	}
}

// Store returns the configured persistent session storage, or nil when the
// memory is storeless. Read-only accessor: callers must not swap the store.
func (m *Memory) Store() SessionStorage {
	if m == nil {
		return nil
	}
	return m.store
}
