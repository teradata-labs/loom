// Copyright © 2026 Teradata Corporation - All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

// Package types contains shared types used across the loom framework.
// This package breaks import cycles by providing common types that both
// pkg/agent and pkg/llm packages depend on.
package types

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/teradata-labs/loom/pkg/observability"
	"github.com/teradata-labs/loom/pkg/shuttle"
)

// ============================================================================
// LLM Types (originally from pkg/llm/types)
// ============================================================================

// ToolCall represents a tool invocation by the LLM.
type ToolCall struct {
	// ID is a unique identifier for this tool call
	ID string

	// Name is the tool name
	Name string

	// Input contains the tool parameters as JSON
	Input map[string]interface{}

	// ThoughtSignature is an opaque token from the provider that must be
	// echoed back verbatim in conversation history. Used by Gemini 3+ models
	// to preserve reasoning context across multi-turn function calling.
	ThoughtSignature string
}

// ContentBlock represents a piece of content in a multi-modal message.
// Can be text or image content.
type ContentBlock struct {
	// Type is the content type ("text" or "image")
	Type string

	// Text contains text content (when Type is "text")
	Text string

	// Image contains image content (when Type is "image")
	Image *ImageContent
}

// ImageContent represents an image in a message.
type ImageContent struct {
	// Type is always "image"
	Type string

	// Source contains the image data
	Source ImageSource
}

// ImageSource contains the actual image data.
type ImageSource struct {
	// Type is the source type ("base64" or "url")
	Type string

	// MediaType is the MIME type ("image/jpeg", "image/png", "image/gif", "image/webp")
	MediaType string

	// Data contains base64-encoded image data (when Type is "base64")
	Data string

	// URL contains the image URL (when Type is "url")
	URL string
}

// SessionContext identifies the context in which a message was created.
// Used for cross-session memory filtering.
type SessionContext string

const (
	// SessionContextDirect indicates message is in direct session (user <-> agent)
	SessionContextDirect SessionContext = "direct"

	// SessionContextCoordinator indicates message is from coordinator to sub-agent
	SessionContextCoordinator SessionContext = "coordinator"

	// SessionContextShared indicates message is visible across sessions
	// (e.g., sub-agent response visible in both coordinator and direct sessions)
	SessionContextShared SessionContext = "shared"
)

// Message represents a single message in the conversation.
type Message struct {
	// ID is the unique message identifier (from database)
	ID string

	// Role is the message sender (user, assistant, tool)
	Role string

	// Content is the message text (for text-only messages, backward compatible)
	Content string

	// ContentBlocks contains multi-modal content (text and/or images)
	// If present, this takes precedence over Content field
	ContentBlocks []ContentBlock

	// ToolCalls contains tool invocations (if role is assistant)
	ToolCalls []ToolCall

	// Thinking is the assistant's extended-thinking plain text (display and
	// persistence — lands in the store's thinking_content). Never sent to
	// the provider; the wire form is ThinkingBlocks.
	Thinking string

	// StopReason is why the provider ended the reply this message was made
	// from (end_turn, tool_use, max_tokens, ...). Stored for reading a session
	// back; never sent to a provider.
	StopReason string

	// ThinkingBlocks carries the assistant's extended-thinking blocks for
	// replay: always within the turn (tool-loop continuations), and on a
	// settled turn only while the compiled context before the message — with
	// the model ID and the advertised tool schemas — fingerprints as it did
	// when the model wrote them (pkg/agent thinkingPrefix). Opaque: signatures
	// are provider-signed and never interpreted. Never persisted — the persist
	// seam drops them, so a reloaded session has none to replay.
	ThinkingBlocks []ThinkingBlock

	// ToolUseID is the ID of the tool_use block this result corresponds to (if role is tool)
	// This is used by LLM providers like Bedrock/Anthropic to match tool results to tool requests
	ToolUseID string

	// ToolResult contains tool execution result (if role is tool)
	ToolResult *shuttle.Result

	// SessionContext identifies the context (direct, coordinator, shared)
	// Used for cross-session memory filtering
	SessionContext SessionContext

	// AgentID identifies which agent created this message
	// Optional - may be empty for messages created before this field was added
	AgentID string

	// Model is the model that answered, on a message an LLM call billed; empty
	// on every other message and on rows written before it was recorded.
	Model string
	// Effort is the effort that call was made at, on the same messages.
	Effort string

	// UserID identifies which user owns this message (for RLS multi-tenancy).
	// Set from context via interceptor for PostgreSQL backends.
	// Defaults to "default-user" for SQLite backends.
	UserID string

	// Turn is the session turn this message belongs to. Derived at insert,
	// exactly like the seq — no counter, no session state (HLD §4.5): the
	// Chat()-entry persist site is the only turn-incrementing event.
	Turn int64

	// Evicted is a legacy flag. Eviction (shedding a tool payload by rewriting
	// the row in place) was removed: nothing sets it, and a row that carries it
	// from an older run renders its full stored content. Kept so historical
	// rows round-trip and the 000019 column still maps onto a field.
	Evicted bool

	// Folded marks a row folded into the session summary. Write-once true, set
	// only inside releasePressure; folded rows are filtered at the database read.
	Folded bool

	// CacheBreakpoint marks a compiled message where a provider prompt-cache
	// breakpoint (cache_control) should be placed. Transient — set only by
	// compileLocked at render time, never persisted. The compile decides the
	// "perfect place" (ROM, summary, and the last message before any current-turn
	// offload stub); each provider client honors it.
	CacheBreakpoint bool
	// TaskID attributes this message to the task that was claimed when it was
	// written. Empty is the normal case — not every turn runs under a task —
	// and is persisted as NULL. Stamped from the ambient task attribution on
	// the context; see pkg/task.Attribution.
	TaskID string

	// Timestamp when the message was created
	Timestamp time.Time

	// TokenCount for cost tracking
	TokenCount int

	// CostUSD for cost tracking
	CostUSD float64

	// Per-turn token breakdown recorded from the LLM response that produced
	// this message. Zero on rows written before the accounting rewrite
	// (schema default) and on non-assistant rows (tool results, user
	// messages) whose LLM call is attributed to the adjacent assistant row.
	// Every cost/token roll-up in the product sums these columns — no other
	// source is authoritative.
	InputTokens       int
	OutputTokens      int
	CacheReadTokens   int
	CacheCreateTokens int
	// CacheCreateTokens split by how long the cache entry lives, and the part
	// of OutputTokens spent thinking, as the provider reported them; zero when
	// it did not and on rows written before they were recorded.
	CacheCreate1hTokens int
	CacheCreate5mTokens int
	ThinkingTokens      int
}

// Usage tracks LLM token usage and costs.
//
// Token buckets are disjoint wherever loom parses the provider's cache fields:
// InputTokens then counts only prompt tokens that were neither read from nor
// written to the prompt cache, and the cache buckets are reported separately,
// so the full prompt is InputTokens + CacheReadInputTokens +
// CacheCreationInputTokens. This is the Anthropic/Bedrock convention; the
// OpenAI-compatible (litellm, Mistral, HuggingFace) and Gemini clients subtract
// the cache buckets out of their cache-inclusive prompt counts to match. Azure
// OpenAI and Ollama parse no cache fields and report the provider's prompt count.
//
// TotalTokens is InputTokens + OutputTokens where that sum is exact: the
// Anthropic, Bedrock InvokeModel/SDK and Ollama clients add the two, and the
// OpenAI-compatible clients take the provider's total minus the cache buckets,
// which reduces to the same sum. Gemini computes total minus cache the same
// way, but its total can exceed InputTokens + OutputTokens by tokens loom does
// not break out (thinking tokens on thinking models, tool-use prompt tokens).
// Two clients pass the provider's total through unchanged: Azure OpenAI
// (cache-inclusive, consistent with its InputTokens) and Bedrock Converse,
// whose AWS totalTokens is not documented as including or excluding the cache
// buckets.
//
// Throughput limits are a separate question: see RateLimitTokens.
type Usage struct {
	InputTokens  int
	OutputTokens int
	TotalTokens  int
	CostUSD      float64
	// CacheReadInputTokens: tokens served from prompt cache.
	// For Anthropic, these do NOT count against ITPM rate limits.
	CacheReadInputTokens int
	// CacheCreationInputTokens: tokens written to prompt cache (billed at 1.25x for Anthropic).
	CacheCreationInputTokens int
	// CacheCreation1hInputTokens and CacheCreation5mInputTokens split the cache
	// write by how long the entry lives, as the provider reports it; both 0
	// when it does not. The Anthropic client, the Bedrock SDK client and the
	// Bedrock InvokeModel non-streaming path fill them; Bedrock Converse, the
	// InvokeModel streaming path and the OpenAI-shaped and Gemini clients do
	// not (no split is reported, or the API has no cache-write lifetime).
	CacheCreation1hInputTokens int
	CacheCreation5mInputTokens int
	// ThinkingTokens is the part of OutputTokens the model spent thinking, as
	// the provider reports it; 0 when it does not. Only the Bedrock SDK
	// client fills it.
	ThinkingTokens int
	// Effort is the effort the call was made at; empty when the provider has
	// no such setting. Only the Bedrock SDK client fills it.
	Effort string
	// RateLimitTokens is the figure capacity accounting charges for this call
	// when it differs from TotalTokens. The OpenAI-compatible and Gemini clients
	// set it to the provider's raw, cache-inclusive total. OpenAI and Gemini
	// count cached prompt tokens toward TPM; behind a gateway it depends on the
	// upstream (Bedrock, for one, does not deduct cache hits from its limits),
	// so the raw total is the conservative choice, and it is what capacity
	// accounting charged before cache tokens were split out of InputTokens.
	// Zero means TotalTokens is the charged figure. Read it through
	// ThroughputTokens.
	RateLimitTokens int
	// CostEstimated is true when CostUSD includes an estimate rather than a
	// reported or published price: a call whose model had neither was priced
	// at the median rate of the same creator's catalog models
	// (catalog.CreatorMedianPricing). Summing usage keeps it set if any call
	// set it. Shown to users as an asterisk on the cost.
	CostEstimated bool
}

// ThroughputTokens returns the tokens the provider metered against its
// throughput limit for this usage: RateLimitTokens when set, else TotalTokens.
// Capacity accounting (the slot scheduler's TPM window) must use this, never
// TotalTokens directly.
func (u Usage) ThroughputTokens() int {
	if u.RateLimitTokens > 0 {
		return u.RateLimitTokens
	}
	return u.TotalTokens
}

// LLMResponse represents a response from the LLM.
type LLMResponse struct {
	// Content is the text response (if no tool calls)
	Content string

	// ToolCalls contains requested tool executions
	ToolCalls []ToolCall

	// StopReason indicates why the LLM stopped
	StopReason string

	// Usage tracks token usage
	Usage Usage

	// Metadata contains provider-specific metadata
	Metadata map[string]interface{}

	// Thinking contains the agent's internal reasoning process
	// (for models that support extended thinking like Claude with thinking blocks)
	Thinking string

	// ThinkingBlocks carries the structured thinking blocks (with provider
	// signatures) for verbatim in-turn replay; Thinking above remains the
	// concatenated plain text for events and display.
	ThinkingBlocks []ThinkingBlock
}

// ThinkingBlock is one extended-thinking block of an assistant response,
// carried opaquely: Signature is provider-signed and never interpreted;
// redacted blocks keep their encrypted payload in Thinking.
type ThinkingBlock struct {
	// Type is "thinking" | "redacted_thinking" (Anthropic), or a
	// "reasoning.*" detail type ("reasoning.text", "reasoning.summary",
	// "reasoning.encrypted") from an OpenAI-compatible gateway's
	// reasoning_details.
	Type      string
	Thinking  string
	Signature string
	// Format is the gateway's opaque format tag for a reasoning detail
	// (for example "anthropic-claude-v1"), replayed unchanged. Empty for
	// Anthropic-native blocks.
	Format string
}

// LLMProvider defines the interface for LLM providers.
// This allows pluggable LLM backends (Anthropic, Bedrock, Ollama, Azure, etc.).
//
// Note: The Chat method accepts context.Context (not agent.Context) to avoid
// import cycles. Agent-specific context (session, tracer, progress) should be
// handled at the agent layer, not in LLM providers.
type LLMProvider interface {
	// Chat sends a conversation to the LLM and returns the response
	Chat(ctx context.Context, messages []Message, tools []shuttle.Tool) (*LLMResponse, error)

	// Name returns the provider name
	Name() string

	// Model returns the model identifier
	Model() string
}

// HealthChecker is an optional interface providers can implement to supply a
// lightweight reachability check. ValidateProviders uses this instead of a
// full Chat "ping" when available, which avoids side-effects like model
// loading on providers such as Ollama.
type HealthChecker interface {
	HealthCheck(ctx context.Context) error
}

// MaxTokensReporter is an optional interface a provider implements to report
// the max_tokens it puts on each request. A provider accepts a prompt up to
// its window less that figure, so the agent fits a step in flight against it
// before the send. The agent asks the client in use, because the figure in
// the agent's own config is not that client's when the agent runs on a pool
// entry or after a runtime model switch. A provider that does not implement
// it, or reports 0, leaves the agent with its configured figure.
type MaxTokensReporter interface {
	// MaxTokens returns the max_tokens sent on each request, or 0 when the
	// provider does not know it.
	MaxTokens() int
}

// Thinking forms that ThinkingSuppressionReporter.ThinkingForm returns. They
// name the field of a request that asks the model to think, as it is on the
// wire, not the model: a budget-form model with thinking off, or with a
// max_tokens too small for a valid budget, sends ThinkingFormNone.
const (
	// ThinkingFormNone: the request carries no thinking field and no
	// reasoning object.
	ThinkingFormNone = "none"
	// ThinkingFormAdaptive: the request carries adaptive thinking.
	ThinkingFormAdaptive = "adaptive"
	// ThinkingFormBudget: the request carries enabled thinking with a
	// budget_tokens figure.
	ThinkingFormBudget = "budget"
	// ThinkingFormReasoning: the request carries a reasoning object
	// ("reasoning": {"enabled": true, "effort": ...}) and no thinking field.
	// The OpenAI-shaped client sends it on the Vercel AI Gateway Chat
	// surface. It carries an effort, not a budget, so it is not
	// ThinkingFormBudget. A marked request leaves it out only for a
	// Claude-family model that does not take adaptive thinking;
	// ThinkingOffWhenSuppressed says which.
	ThinkingFormReasoning = "reasoning"
	// ThinkingFormUnknown: the provider does not say what it sends. A
	// forwarding wrapper whose inner provider does not report returns it,
	// and the agent records it for a provider that does not report.
	ThinkingFormUnknown = "unknown"
)

// ThinkingSuppressionReporter is an optional interface a provider implements
// to report what it does with a request marked by llm.ContextSuppressThinking.
// Only a client that sends the enabled+budget thinking form, or the reasoning
// object for a Claude-family model that does not take adaptive thinking,
// reads the mark; an adaptive model and a provider that never reads the mark
// keep doing what they did. The agent asks before it records a send it marked (the
// llm.thinking_suppressed span event), so a trace says which thinking form
// the request carries and that thinking was off only when it really was. A
// provider that does not implement it is recorded with ThinkingFormUnknown
// and as "the mark changes nothing".
//
// The loom clients answer both methods from the builders that write the
// request's thinking field and reasoning object
// (llm.SuppressionTurnsThinkingOff), so the answer cannot differ from the
// wire.
type ThinkingSuppressionReporter interface {
	// ThinkingOffWhenSuppressed reports whether a marked request goes out
	// with thinking off: the unmarked request carries ThinkingFormBudget or
	// ThinkingFormReasoning and the marked one carries ThinkingFormNone.
	ThinkingOffWhenSuppressed() bool
	// ThinkingForm returns the thinking form an unmarked request carries:
	// ThinkingFormNone, ThinkingFormAdaptive, ThinkingFormBudget or
	// ThinkingFormReasoning, or ThinkingFormUnknown from a wrapper whose
	// inner provider does not report.
	ThinkingForm() string
}

// TokenCallback is called for each token/chunk during streaming.
// Implementations should be lightweight and non-blocking.
type TokenCallback func(token string)

// StreamingLLMProvider extends LLMProvider with token streaming support.
// Providers implement this interface if they support real-time token streaming.
// Use the SupportsStreaming helper to check if a provider implements this interface.
type StreamingLLMProvider interface {
	LLMProvider

	// ChatStream streams tokens as they're generated from the LLM.
	// Returns the complete LLMResponse after the stream finishes.
	// Calls tokenCallback for each token/chunk received from the LLM.
	// The callback is called synchronously and should not block.
	ChatStream(ctx context.Context, messages []Message, tools []shuttle.Tool,
		tokenCallback TokenCallback) (*LLMResponse, error)
}

// SupportsStreaming checks if a provider supports token streaming.
// Returns true if the provider implements StreamingLLMProvider.
func SupportsStreaming(provider LLMProvider) bool {
	_, ok := provider.(StreamingLLMProvider)
	return ok
}

// ============================================================================
// Agent Types (originally from pkg/agent)
// ============================================================================

// Session represents a conversation session with history and context.
// Thread-safe: All methods can be called concurrently.
type Session struct {
	mu sync.RWMutex

	// ID is the unique session identifier
	ID string

	// Name is a human-readable session name (optional, set via CreateSession RPC)
	Name string

	// AgentID identifies which agent owns this session (for cross-session memory)
	// Example: "coordinator-agent", "analyzer-sub-agent"
	// This enables agent-scoped memory where a sub-agent can access messages
	// from multiple sessions (coordinator parent + direct user sessions)
	AgentID string

	// ParentSessionID links sub-agent sessions to their coordinator session
	// NULL for top-level sessions (direct user interaction)
	// Set for sub-agent sessions created by workflow coordinators
	ParentSessionID string

	// UserID identifies which user owns this session (for RLS multi-tenancy).
	// Set from context via interceptor for PostgreSQL backends.
	// Defaults to "default-user" for SQLite backends.
	UserID string

	// Incarnation distinguishes INCARNATIONS of a session id across its
	// durable lifetime: a nanosecond-resolution nonce stamped once at
	// creation and persisted verbatim, never updated. It exists because
	// CreatedAt persists at SECOND resolution — in memory the implicit-task
	// epoch used CreatedAt.UnixNano(), but a store round trip truncated it,
	// so after a restart a same-second delete-and-recreate of a session id
	// re-derived the previous incarnation's idempotency key and the new
	// conversation's first turn was declined against the dead task's spent
	// key. Zero means "no persisted incarnation" (a legacy row, or a
	// backend that does not store it) and readers fall back to CreatedAt.
	Incarnation int64

	// Messages is the conversation history (flat, for backward compatibility)
	Messages []Message

	// SegmentedMem is the tiered memory manager (ROM/Kernel/L1/L2)
	// If nil, falls back to flat Messages list
	// Note: SegmentedMemory type will remain in pkg/agent
	SegmentedMem interface{} // Keep as interface{} to avoid circular dependency

	// FailureTracker tracks consecutive tool failures for escalation
	// Note: consecutiveFailureTracker type will remain in pkg/agent
	FailureTracker interface{} // Keep as interface{} to avoid circular dependency

	// Context holds session-specific context (database, table, etc.)
	Context map[string]interface{}

	// Tasks is the session's working checklist. Never a Message — context
	// relief cannot reach it by construction. Lazily created by the task_list
	// tool's first create. A session store keeps it with the session row, in
	// the stored context (StoredContext, RestoreStoredContext), so a second
	// agent object or a restarted process loads the same list.
	Tasks *TaskList

	// CreatedAt is when the session was created
	CreatedAt time.Time

	// UpdatedAt is when the session was last updated
	UpdatedAt time.Time

	// TotalCostUSD is the accumulated cost for this session
	TotalCostUSD float64

	// TotalTokens is the accumulated token usage
	TotalTokens int

	// RunID names the loop run this session was created for — the phase-
	// agent sessions of a run all share the same value. Empty for sessions
	// created directly by a person or by a non-loop caller. This is what
	// turns "cost of loop R" into a SUM(messages) JOIN sessions on run_id.
	RunID string
}

// SegmentedMemoryInterface defines the interface for segmented memory.
// This allows Session to work with segmented memory without importing pkg/agent.
type SegmentedMemoryInterface interface {
	AddMessage(ctx context.Context, msg Message)
	GetMessagesForLLM() []Message
}

// AddMessage adds a message to the session history.
// If SegmentedMem is configured, uses tiered memory management.
// Otherwise falls back to flat message list.
// ctx is threaded through to enable RLS-aware storage operations during compression.
func (s *Session) AddMessage(ctx context.Context, msg Message) {
	s.mu.Lock()
	defer s.mu.Unlock()

	// Add to flat list (backward compatibility)
	s.Messages = append(s.Messages, msg)

	// Add to segmented memory if configured
	if s.SegmentedMem != nil {
		if segMem, ok := s.SegmentedMem.(SegmentedMemoryInterface); ok {
			segMem.AddMessage(ctx, msg)
		}
	}

	s.UpdatedAt = time.Now()
	s.TotalCostUSD += msg.CostUSD
	s.TotalTokens += msg.TokenCount
}

// AddRowUsage adds u to the session's totals (TotalCostUSD, TotalTokens) and
// to the message with ID messageID in the flat list, when one has it. The
// agent calls it when a turn ends on an error after calls that the provider
// billed but no message holds: their cost goes on the turn's last stored row
// (agent.RowUsageAdder), and the session must report the same figure. The
// message gets the figures a carried row gets: cost, TokenCount (TotalTokens),
// output and thinking tokens. An empty messageID changes only the totals.
func (s *Session) AddRowUsage(messageID string, u Usage) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.TotalCostUSD += u.CostUSD
	s.TotalTokens += u.TotalTokens
	if messageID == "" {
		return
	}
	for i := len(s.Messages) - 1; i >= 0; i-- {
		if s.Messages[i].ID == messageID {
			m := &s.Messages[i]
			m.CostUSD += u.CostUSD
			m.TokenCount += u.TotalTokens
			m.OutputTokens += u.OutputTokens
			m.ThinkingTokens += u.ThinkingTokens
			return
		}
	}
}

// GetMessages returns a copy of the conversation history.
// If SegmentedMem is configured, returns the optimized context window (ROM + Kernel + L1 + L2).
// Otherwise returns the flat message list.
func (s *Session) GetMessages() []Message {
	s.mu.RLock()
	defer s.mu.RUnlock()

	// Use segmented memory if configured (optimized message list for LLM)
	if s.SegmentedMem != nil {
		if segMem, ok := s.SegmentedMem.(SegmentedMemoryInterface); ok {
			return segMem.GetMessagesForLLM()
		}
	}

	// Fallback to flat list
	messages := make([]Message, len(s.Messages))
	copy(messages, s.Messages)
	return messages
}

// taskListContextKey is the key of the task list in a session's stored
// context. It exists only in what a store writes; Session.Context never
// holds it.
const taskListContextKey = "loom.task_list"

// StoredContext is the context a session store writes with the session row:
// a copy of Context, plus the task list when the session has one. A session
// store calls it in SaveSession in place of reading Context, and calls
// RestoreStoredContext after it loads the row. Context itself is not changed.
func (s *Session) StoredContext() map[string]interface{} {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.Tasks == nil {
		return s.Context
	}
	stored := make(map[string]interface{}, len(s.Context)+1)
	for k, v := range s.Context {
		stored[k] = v
	}
	stored[taskListContextKey] = s.Tasks.State()
	return stored
}

// RestoreStoredContext takes what StoredContext added back out of a context
// a session store has just loaded into Context: the task list goes to Tasks
// and its key leaves Context, so an embedder sees the Context it wrote. A
// session store calls it at the end of LoadSession. A stored task list that
// cannot be read is an error; Context is then left as loaded.
func (s *Session) RestoreStoredContext() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	raw, ok := s.Context[taskListContextKey]
	if !ok {
		return nil
	}
	data, err := json.Marshal(raw)
	if err != nil {
		return fmt.Errorf("read the stored task list of session %s: %w", s.ID, err)
	}
	var state TaskListState
	if err := json.Unmarshal(data, &state); err != nil {
		return fmt.Errorf("read the stored task list of session %s: %w", s.ID, err)
	}
	s.Tasks = TaskListFromState(state)
	delete(s.Context, taskListContextKey)
	return nil
}

// FindMessage returns the newest message, in the flat history, for which match
// holds. The history is read under the session's lock.
func (s *Session) FindMessage(match func(Message) bool) (Message, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for i := len(s.Messages) - 1; i >= 0; i-- {
		if match(s.Messages[i]) {
			return s.Messages[i], true
		}
	}
	return Message{}, false
}

// MessageCount returns the total number of messages in the session.
// Thread-safe via RLock.
// Returns int32 capped at MaxInt32 to prevent overflow when used in proto messages.
func (s *Session) MessageCount() int32 {
	s.mu.RLock()
	defer s.mu.RUnlock()

	count := len(s.Messages)
	if count > 2147483647 { // math.MaxInt32
		return 2147483647
	}
	return int32(count)
}

// ExecutionStage represents the current stage of agent execution.
type ExecutionStage string

const (
	StagePatternSelection ExecutionStage = "pattern_selection"
	StageSchemaDiscovery  ExecutionStage = "schema_discovery"
	StageLLMGeneration    ExecutionStage = "llm_generation"
	StageToolExecution    ExecutionStage = "tool_execution"
	StageSynthesis        ExecutionStage = "synthesis"         // Synthesizing tool execution results
	StageHumanInTheLoop   ExecutionStage = "human_in_the_loop" // Waiting for human response
	StageGuardrailCheck   ExecutionStage = "guardrail_check"
	StageSelfCorrection   ExecutionStage = "self_correction"
	StageCompleted        ExecutionStage = "completed"
	StageFailed           ExecutionStage = "failed"
	// StageContextFold reports that the agent folded its context during the
	// turn. The conversation loop sends one event with this stage for each
	// fold the turn commits, when it commits: an in-loop fold, or a relief
	// pass after a provider refusal that shed. The turn goes on after it.
	StageContextFold ExecutionStage = "context_fold"
)

// HITLRequestInfo carries information about a HITL request during streaming.
type HITLRequestInfo struct {
	// RequestID is the unique HITL request identifier
	RequestID string

	// Question is the question being asked to the human
	Question string

	// RequestType is the type of request (approval, decision, input, review)
	RequestType string

	// Priority is the request priority (low, normal, high, critical)
	Priority string

	// Kind classifies the request at origin: "approval" (hook-held) or
	// "question" (contact_human). Empty is treated as "question" by consumers.
	Kind string

	// Summary is the display digest of the stored request: tool+args for an
	// approval, the question text for a question.
	Summary string

	// Params mirrors the stored request's parameter map: the held call's full
	// parameters for an approval, empty for a question.
	Params map[string]interface{}

	// ParamsTruncated mirrors the stored request's flag: true when the size
	// bound cut whole pairs out of Params.
	ParamsTruncated bool

	// Timeout is how long to wait for human response
	Timeout time.Duration

	// ExpiresAt is when the request expires, mirroring the stored request.
	ExpiresAt time.Time

	// Context provides additional context for the request
	Context map[string]interface{}
}

// ProgressEvent represents a progress update during agent execution.
type ProgressEvent struct {
	// Stage is the current execution stage
	Stage ExecutionStage

	// RunID and State are the loop and the step whose seat the event comes
	// from, when a loop's state machine ran it: the one place that knows
	// both stamps them, the step closest to the work first. Empty for a turn
	// no loop ran.
	RunID string
	State string

	// Progress is the completion percentage (0-100)
	Progress int32

	// Message is a human-readable description of current activity
	Message string

	// ToolName is the tool being executed (if applicable)
	ToolName string

	// Timestamp when this event occurred
	Timestamp time.Time

	// HITLRequest contains HITL request details (only when Stage == StageHumanInTheLoop)
	HITLRequest *HITLRequestInfo

	// Droppable marks an event whose ONLY purpose is to produce traffic — a
	// HITL hold heartbeat. A transport under backpressure may discard it
	// rather than block the emitting goroutine: losing one is harmless,
	// unlike a card, a token chunk, or a tool lifecycle event, all of which
	// carry state the consumer cannot reconstruct.
	//
	// This is what keeps a heartbeat from deepening the very hang it exists to
	// prevent. A hold emits from the turn goroutine, so a blocking send on a
	// wedged consumer stalls the poll loop that would otherwise see the human's
	// decision. Never set this on an event carrying state.
	Droppable bool

	// Token streaming fields (for real-time LLM response rendering)

	// PartialContent is the accumulated content so far during streaming
	PartialContent string

	// IsTokenStream indicates if this event is a token streaming update
	IsTokenStream bool

	// IsToolInputStream indicates the provider is streaming tool-input
	// (function-call argument) bytes. It carries no argument content — tool
	// input is never rendered as partial text — and exists so a long
	// tool-argument generation registers as activity instead of silence.
	// ToolCallID, ToolName and ToolInputBytes identify the call when the
	// provider reports them. Always Droppable.
	IsToolInputStream bool

	// ToolInputBytes is the length of the tool-call argument JSON received so
	// far; set only on IsToolInputStream events. Events are throttled, so the
	// last value a consumer sees can lag the final size until tool-started.
	ToolInputBytes int64

	// ToolCallIndex is the provider's stream index for this tool call; set
	// only on IsToolInputStream events. OpenAI-compatible providers (OpenAI,
	// Azure, LiteLLM, Mistral, HuggingFace) return their tool calls in stream
	// index order, so the index is monotonic with position but not
	// necessarily equal to it: the OpenAI client (and so LiteLLM, Mistral and
	// HuggingFace) drops an incomplete call with no id or name, and later
	// calls keep their stream index while shifting position. The Azure OpenAI
	// client keeps such a call, with whichever of id and name is missing left
	// empty. Match a progress event to
	// its tool-started event by ToolCallID. On providers that deliver calls
	// in order (Anthropic, Bedrock, Gemini, Ollama) the index matches
	// position when nothing is dropped. The Gemini client makes the
	// ToolCallID of every call, and the Ollama client makes one for a call
	// that Ollama returns without an id ("loomcall_" and 24 hex characters);
	// a made id is not repeated. Every other ToolCallID is the provider's
	// id, passed through unchecked, so it is as unique as the provider makes
	// it. Two parallel calls to the same tool differ in this index on every
	// provider, and in ToolCallID where the ids are unique. The index
	// is still what orders the calls of a response, and what identifies a
	// call whose id has not arrived yet (an OpenAI-compatible proxy can send
	// arguments before the id). The agent's throttling keys on the same
	// index, so events for one call never interleave with another's. A
	// session stored before Gemini calls had their own ids holds the
	// function name as the id of each of its Gemini calls. A bare
	// activity pulse (no ToolCallID, no ToolName, 0 bytes) carries index 0
	// without being call 0; skip pulses.
	ToolCallIndex int32

	// TokenCount is the running count of tokens received
	TokenCount int32

	// TTFT is the time to first token in milliseconds (0 if not applicable)
	TTFT int64

	// Tool execution lifecycle fields (for real-time tool event rendering)

	// IsToolStarted indicates this event is a tool-execution-started update
	IsToolStarted bool

	// IsToolCompleted indicates this event is a tool-execution-completed update
	IsToolCompleted bool

	// ToolInput contains the tool's input parameters (populated when IsToolStarted)
	ToolInput map[string]interface{}

	// ToolResult contains the tool's output data (populated when IsToolCompleted)
	ToolResult interface{}

	// ToolError contains the error message if tool execution failed (when IsToolCompleted)
	ToolError string

	// ToolSuccess indicates whether the tool execution succeeded (when IsToolCompleted)
	ToolSuccess bool

	// ToolDurationMs is the tool execution duration in milliseconds (when IsToolCompleted)
	ToolDurationMs int64

	// ToolCallID is a unique identifier correlating started/completed events for the same tool call
	ToolCallID string
}

// ProgressCallback is called when agent execution progress occurs.
// This allows streaming progress updates to clients.
type ProgressCallback func(event ProgressEvent)

// Context is an enhanced context.Context with agent-specific methods.
// This wraps the standard context to provide agent-specific functionality.
type Context interface {
	// Embed standard context
	context.Context

	// Session returns the current session
	Session() *Session

	// Tracer returns the observability tracer
	Tracer() observability.Tracer

	// ProgressCallback returns the progress callback (may be nil)
	ProgressCallback() ProgressCallback
}

// ============================================================================
// Utility Functions
// ============================================================================

// SafeInt32 converts an int to int32, capping at MaxInt32/MinInt32 to prevent overflow.
// This prevents gosec G115 integer overflow warnings when converting to proto int32 fields.
// Use this when converting Go int (which may be int64) to proto int32 fields
// (for example ListSessionsResponse.total_count when the filtered session count exceeds MaxInt32).
func SafeInt32(n int) int32 {
	const maxInt32 = 2147483647  // math.MaxInt32
	const minInt32 = -2147483648 // math.MinInt32
	if n > maxInt32 {
		return maxInt32
	}
	if n < minInt32 {
		return minInt32
	}
	return int32(n)
}

// SafeInt32FromInt64 converts an int64 to int32, capping at MaxInt32/MinInt32 to prevent overflow.
// This prevents gosec G115 integer overflow warnings.
func SafeInt32FromInt64(n int64) int32 {
	const maxInt32 = 2147483647  // math.MaxInt32
	const minInt32 = -2147483648 // math.MinInt32
	if n > maxInt32 {
		return maxInt32
	}
	if n < minInt32 {
		return minInt32
	}
	return int32(n)
}

// SafeInt32FromFloat64 converts a float64 to int32, capping at MaxInt32/MinInt32 to prevent overflow.
// This prevents gosec G115 integer overflow warnings.
func SafeInt32FromFloat64(f float64) int32 {
	const maxInt32 = 2147483647  // math.MaxInt32
	const minInt32 = -2147483648 // math.MinInt32
	if f > maxInt32 {
		return maxInt32
	}
	if f < minInt32 {
		return minInt32
	}
	return int32(f)
}

// SafeUint converts an int to uint, returning 0 for negative values.
// This prevents gosec G115 integer overflow warnings.
func SafeUint(n int) uint {
	if n < 0 {
		return 0
	}
	return uint(n)
}

// TaskItem is one checklist entry. Title and Criteria are write-once: the
// only mutations TaskList exposes are status transitions. A wrong criterion
// is cancelled (with reason) and re-created — there is deliberately no edit,
// so criteria can only enter the list from a fresh read of the task text.
type TaskItem struct {
	ID       int
	Title    string
	Criteria string
	Contract string // output contract for data deliverables; write-once like Criteria
	Status   string // "pending" | "in_progress" | "done" | "cancelled"
	Reason   string // required when Status == "cancelled"
	Summary  string // completion summary, recorded at the done transition
	// Span turns, stamped by the harness at the in_progress / terminal
	// transitions (0 = transition not seen). Not rendered to the model.
	StartTurn int64
	EndTurn   int64
}

// MaxTaskItems is the most items a task list keeps, finished (done or
// cancelled) items included. The list is a model's writes and is stored with
// the session row (in the stored context) on every save, so it has a bound.
// When a Create would go past it, the oldest finished items are dropped to
// make room. Create refuses a batch only when the unfinished items (pending
// or in_progress) and the batch together are more than MaxTaskItems, so a
// long-lived session can always go on creating tasks once it finishes some.
const MaxTaskItems = 200

// MaxTaskFieldBytes is the longest title, criteria, contract, summary or
// reason a task list keeps, in bytes after trimming. Create and
// UpdateWithSummary refuse a longer one. With MaxTaskItems it bounds the
// stored list to about 200 × 5 × 8 KiB.
const MaxTaskFieldBytes = 8 << 10

// checkTaskField refuses a task field longer than MaxTaskFieldBytes. Create
// and UpdateWithSummary call it; what names the item and the field.
func checkTaskField(what, value string) error {
	if n := len(strings.TrimSpace(value)); n > MaxTaskFieldBytes {
		return fmt.Errorf("%s is %d bytes; a task field holds at most %d", what, n, MaxTaskFieldBytes)
	}
	return nil
}

// TaskList is the mu-guarded item set. Construct with NewTaskList.
type TaskList struct {
	mu     sync.Mutex
	nextID int
	items  []*TaskItem
}

// NewTaskList creates an empty list; IDs start at 1.
func NewTaskList() *TaskList { return &TaskList{nextID: 1} }

// TaskListState is a task list as a session store keeps it: every item, and
// the id the next created item gets. Session.StoredContext writes it and
// Session.RestoreStoredContext reads it back.
type TaskListState struct {
	NextID int        `json:"next_id"`
	Items  []TaskItem `json:"items"`
}

// State returns a copy of the list for storage.
func (tl *TaskList) State() TaskListState {
	tl.mu.Lock()
	defer tl.mu.Unlock()
	state := TaskListState{NextID: tl.nextID, Items: make([]TaskItem, 0, len(tl.items))}
	for _, it := range tl.items {
		state.Items = append(state.Items, *it)
	}
	return state
}

// TaskListFromState rebuilds a list from what State returned. The next id is
// never lower than one past the highest stored id, so a damaged NextID cannot
// make two items share an id.
func TaskListFromState(state TaskListState) *TaskList {
	tl := &TaskList{nextID: 1, items: make([]*TaskItem, 0, len(state.Items))}
	for i := range state.Items {
		it := state.Items[i]
		tl.items = append(tl.items, &it)
		if it.ID >= tl.nextID {
			tl.nextID = it.ID + 1
		}
	}
	if state.NextID > tl.nextID {
		tl.nextID = state.NextID
	}
	return tl
}

// Create appends items (status pending) and returns their assigned IDs.
// Empty titles reject the whole batch — partial creation would leave the
// model unsure which IDs exist. So does a field longer than
// MaxTaskFieldBytes, and a batch that, with the unfinished items, is more
// than MaxTaskItems. Past MaxTaskItems in all, the oldest finished items are
// dropped (dropFinished); their ids are not given out again. Create is
// CreateDropping without the ids of the dropped items.
func (tl *TaskList) Create(items []TaskItem) ([]int, error) {
	ids, _, err := tl.CreateDropping(items)
	return ids, err
}

// CreateDropping is Create that also returns the ids of the finished items
// it dropped to make room, oldest first (nil when it dropped none). The
// task_list tool calls it, so it can log the drop and tell the model.
func (tl *TaskList) CreateDropping(items []TaskItem) (ids []int, dropped []int, err error) {
	tl.mu.Lock()
	defer tl.mu.Unlock()
	unfinished := 0
	for _, it := range tl.items {
		if !it.finished() {
			unfinished++
		}
	}
	if unfinished+len(items) > MaxTaskItems {
		return nil, nil, fmt.Errorf("the list has %d unfinished items and the batch has %d; a task list holds at most %d unfinished — finish or cancel some first; nothing created",
			unfinished, len(items), MaxTaskItems)
	}
	for i, it := range items {
		if strings.TrimSpace(it.Title) == "" {
			return nil, nil, fmt.Errorf("item %d has an empty title — nothing created", i+1)
		}
		for _, f := range []struct{ what, value string }{
			{"title", it.Title}, {"criteria", it.Criteria}, {"contract", it.Contract},
		} {
			if err := checkTaskField(fmt.Sprintf("item %d's %s", i+1, f.what), f.value); err != nil {
				return nil, nil, fmt.Errorf("%w — nothing created", err)
			}
		}
	}
	ids = make([]int, 0, len(items))
	for _, it := range items {
		tl.items = append(tl.items, &TaskItem{
			ID:       tl.nextID,
			Title:    strings.TrimSpace(it.Title),
			Criteria: strings.TrimSpace(it.Criteria),
			Contract: strings.TrimSpace(it.Contract),
			Status:   "pending",
		})
		ids = append(ids, tl.nextID)
		tl.nextID++
	}
	return ids, tl.dropFinished(), nil
}

// finished reports whether an item is done or cancelled.
func (it *TaskItem) finished() bool {
	return it.Status == "done" || it.Status == "cancelled"
}

// dropFinished drops the oldest finished items until the list holds at most
// MaxTaskItems, and returns their ids, oldest first. CreateDropping calls it
// with mu held, after the unfinished items and the batch were checked to
// fit, so it always gets there.
func (tl *TaskList) dropFinished() []int {
	over := len(tl.items) - MaxTaskItems
	if over <= 0 {
		return nil
	}
	var dropped []int
	kept := tl.items[:0]
	for _, it := range tl.items {
		if over > 0 && it.finished() {
			over--
			dropped = append(dropped, it.ID)
			continue
		}
		kept = append(kept, it)
	}
	clear(tl.items[len(kept):])
	tl.items = kept
	return dropped
}

// Update transitions one item's status. cancelled requires a non-empty
// reason. done and cancelled are terminal: further transitions are rejected
// so a finished mark can never be silently reopened-and-lost.
func (tl *TaskList) Update(id int, status, reason string) error {
	return tl.UpdateWithSummary(id, status, reason, "", 0)
}

// UpdateWithSummary is Update carrying the done-transition's completion
// summary and the current turn for span stamping. turn 0 leaves spans
// unstamped (legacy callers).
func (tl *TaskList) UpdateWithSummary(id int, status, reason, summary string, turn int64) error {
	tl.mu.Lock()
	defer tl.mu.Unlock()
	var it *TaskItem
	for _, x := range tl.items {
		if x.ID == id {
			it = x
			break
		}
	}
	if it == nil {
		return fmt.Errorf("no task #%d", id)
	}
	if err := checkTaskField(fmt.Sprintf("#%d's reason", id), reason); err != nil {
		return err
	}
	if err := checkTaskField(fmt.Sprintf("#%d's summary", id), summary); err != nil {
		return err
	}
	switch status {
	case "in_progress", "done":
	case "cancelled":
		if strings.TrimSpace(reason) == "" {
			return fmt.Errorf("cancelling #%d requires a reason", id)
		}
	default:
		return fmt.Errorf("status must be in_progress, done or cancelled; got %q", status)
	}
	if it.Status == "done" || it.Status == "cancelled" {
		return fmt.Errorf("#%d is %s — terminal; create a new task instead", id, it.Status)
	}
	it.Status = status
	it.Reason = strings.TrimSpace(reason)
	if strings.TrimSpace(summary) != "" {
		it.Summary = strings.TrimSpace(summary)
	}
	if turn > 0 {
		switch status {
		case "in_progress":
			if it.StartTurn == 0 {
				it.StartTurn = turn
			}
		case "done", "cancelled":
			it.EndTurn = turn
		}
	}
	return nil
}

// Item returns a copy of the entry with the given id, if it exists. Read-only
// view for callers that react to transitions (the span-fold hook).
func (tl *TaskList) Item(id int) (TaskItem, bool) {
	tl.mu.Lock()
	defer tl.mu.Unlock()
	for _, it := range tl.items {
		if it.ID == id {
			return *it, true
		}
	}
	return TaskItem{}, false
}

// Open reports whether any item is pending or in_progress — the agent's
// completion gate.
func (tl *TaskList) Open() bool {
	tl.mu.Lock()
	defer tl.mu.Unlock()
	for _, it := range tl.items {
		if it.Status == "pending" || it.Status == "in_progress" {
			return true
		}
	}
	return false
}

// Render produces the transient-tail block. in_progress items carry their
// criteria verbatim and never truncate; pending items are title-only and
// truncate first; done/cancelled collapse to counts. maxBytes bounds the
// whole block. An empty list renders "".
func (tl *TaskList) Render(maxBytes int) string {
	tl.mu.Lock()
	defer tl.mu.Unlock()
	if len(tl.items) == 0 {
		return ""
	}
	var inProg, pending []string
	done, cancelled := 0, 0
	for _, it := range tl.items {
		switch it.Status {
		case "in_progress":
			line := fmt.Sprintf("#%d IN PROGRESS: %s", it.ID, it.Title)
			if it.Criteria != "" {
				line += " — criteria: " + it.Criteria
			}
			if it.Contract != "" {
				line += " — output contract: " + it.Contract
			}
			inProg = append(inProg, line)
		case "pending":
			pending = append(pending, fmt.Sprintf("#%d pending: %s", it.ID, it.Title))
		case "done":
			done++
		case "cancelled":
			cancelled++
		}
	}
	head := fmt.Sprintf("TASKS (%d done", done)
	if cancelled > 0 {
		head += fmt.Sprintf(", %d cancelled", cancelled)
	}
	head += ")"
	lines := append([]string{head}, inProg...)
	used := 0
	for _, l := range lines {
		used += len(l) + 1
	}
	shown := 0
	for _, p := range pending {
		if used+len(p)+1 > maxBytes {
			break
		}
		lines = append(lines, p)
		used += len(p) + 1
		shown++
	}
	if shown < len(pending) {
		lines = append(lines, fmt.Sprintf("(+%d more pending)", len(pending)-shown))
	}
	return strings.Join(lines, "\n")
}
