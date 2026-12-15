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
package openai

import (
	"encoding/json"

	"github.com/teradata-labs/loom/pkg/llm"
)

// OpenAI API types for chat completions
// Reference: https://platform.openai.com/docs/api-reference/chat

// ChatCompletionRequest represents a request to the OpenAI chat completions API.
type ChatCompletionRequest struct {
	Model               string                 `json:"model"`
	Messages            []ChatMessage          `json:"messages"`
	Temperature         float64                `json:"temperature,omitempty"`
	MaxTokens           int                    `json:"max_tokens,omitempty"`
	MaxCompletionTokens int                    `json:"max_completion_tokens,omitempty"` // Azure OpenAI newer models
	TopP                float64                `json:"top_p,omitempty"`
	FrequencyPenalty    float64                `json:"frequency_penalty,omitempty"`
	PresencePenalty     float64                `json:"presence_penalty,omitempty"`
	Tools               []Tool                 `json:"tools,omitempty"`
	ToolChoice          interface{}            `json:"tool_choice,omitempty"` // "auto", "none", or {"type": "function", "function": {"name": "..."}}
	Stream              bool                   `json:"stream,omitempty"`
	StreamOptions       *StreamOptions         `json:"stream_options,omitempty"`
	User                string                 `json:"user,omitempty"`
	ResponseFormat      map[string]interface{} `json:"response_format,omitempty"`

	// Thinking requests extended thinking for Anthropic-backed models routed
	// through litellm ({"type":"adaptive"} on Claude 4.6+/5). Omitted for
	// every other model — a strict OpenAI endpoint may reject the field.
	Thinking map[string]interface{} `json:"thinking,omitempty"`

	// Reasoning is the Vercel AI Gateway's reasoning request object
	// ({"enabled":true,"effort":"high"}), sent instead of Thinking when
	// Config.ReasoningObject is on and the model reasons.
	Reasoning map[string]interface{} `json:"reasoning,omitempty"`
}

// ChatMessage represents a message in the conversation.
// StreamOptions requests a final usage chunk during streaming so token and
// prompt-cache accounting is available (OpenAI/litellm stream_options).
type StreamOptions struct {
	IncludeUsage bool `json:"include_usage,omitempty"`
}

type ChatMessage struct {
	Role       string      `json:"role"` // "system", "user", "assistant", "tool"
	Content    interface{} `json:"content,omitempty"`
	Name       string      `json:"name,omitempty"`
	ToolCalls  []ToolCall  `json:"tool_calls,omitempty"`
	ToolCallID string      `json:"tool_call_id,omitempty"` // For tool role messages

	// litellm's extended-thinking convention for Anthropic models: the
	// response carries the thinking text in ReasoningContent and/or inside
	// ThinkingBlocks (both shapes observed live); replay sends ThinkingBlocks
	// back verbatim on assistant messages so signatures survive the round-trip.
	ReasoningContent string              `json:"reasoning_content,omitempty"`
	ThinkingBlocks   []WireThinkingBlock `json:"thinking_blocks,omitempty"`
	// Reasoning is the field name gpt-oss models use for the same trace on
	// Amazon Bedrock Mantle (observed live 2026-11-04). Read as a fallback for
	// ReasoningContent; never sent.
	Reasoning string `json:"reasoning,omitempty"`
	// ReasoningDetails is the Vercel AI Gateway's structured reasoning trace
	// (entries may carry an upstream signature). Read on responses and
	// replayed on in-turn assistant messages when Config.ReasoningObject is on.
	ReasoningDetails []WireReasoningDetail `json:"reasoning_details,omitempty"`
}

// WireReasoningDetail is one reasoning_details entry. Type is
// "reasoning.text" (Text), "reasoning.summary" (Summary) or
// "reasoning.encrypted" (Data). Index pairs streaming fragments.
type WireReasoningDetail struct {
	Type      string `json:"type,omitempty"`
	Text      string `json:"text,omitempty"`
	Summary   string `json:"summary,omitempty"`
	Data      string `json:"data,omitempty"`
	Signature string `json:"signature,omitempty"`
	Format    string `json:"format,omitempty"`
	Index     *int   `json:"index,omitempty"`
}

// WireThinkingBlock is litellm's thinking block shape. Index appears only in
// streaming fragments and pairs fragments of the same block.
type WireThinkingBlock struct {
	Type      string `json:"type,omitempty"`
	Thinking  string `json:"thinking,omitempty"`
	Signature string `json:"signature,omitempty"`
	Index     *int   `json:"index,omitempty"`
}

// ToolCall represents a function call from the assistant.
type ToolCall struct {
	ID       string       `json:"id"`
	Type     string       `json:"type"` // Always "function"
	Function FunctionCall `json:"function"`
}

// FunctionCall represents the function being called.
type FunctionCall struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"` // JSON string
}

// Tool represents a function that the model can call.
type Tool struct {
	Type     string      `json:"type"` // Always "function"
	Function FunctionDef `json:"function"`
}

// FunctionDef defines a function available to the model.
type FunctionDef struct {
	Name        string                 `json:"name"`
	Description string                 `json:"description,omitempty"`
	Parameters  map[string]interface{} `json:"parameters,omitempty"`
}

// ChatCompletionResponse represents the response from OpenAI.
type ChatCompletionResponse struct {
	ID      string                 `json:"id"`
	Object  string                 `json:"object"`
	Created int64                  `json:"created"`
	Model   string                 `json:"model"`
	Choices []ChatCompletionChoice `json:"choices"`
	Usage   ChatCompletionUsage    `json:"usage"`
	Error   *OpenAIError           `json:"error,omitempty"`

	// decoded is set when the response was decoded from JSON, so that a
	// missing "usage" member reads as unreported usage rather than as a
	// response built in code.
	decoded bool
}

// UnmarshalJSON decodes a response and records that it came from JSON.
func (r *ChatCompletionResponse) UnmarshalJSON(data []byte) error {
	type plain ChatCompletionResponse
	var p plain
	if err := json.Unmarshal(data, &p); err != nil {
		return err
	}
	*r = ChatCompletionResponse(p)
	r.decoded = true
	return nil
}

// UsageProvenance says which usage counters the response reported. A
// response built in code (not decoded) declares nothing.
func (r *ChatCompletionResponse) UsageProvenance() llm.UsageProvenance {
	if !r.decoded {
		return llm.UsageProvenance{}
	}
	return r.Usage.Provenance()
}

// ChatCompletionChoice represents a completion choice.
type ChatCompletionChoice struct {
	Index        int         `json:"index"`
	Message      ChatMessage `json:"message"`
	FinishReason string      `json:"finish_reason"` // "stop", "length", "tool_calls", "content_filter", "function_call"
}

// ChatCompletionUsage represents token usage information.
type ChatCompletionUsage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	TotalTokens      int `json:"total_tokens"`
	// Prompt-cache accounting. litellm forwards Anthropic usage as these two
	// top-level fields; some gateways use the OpenAI-style
	// prompt_tokens_details.cached_tokens instead — read both.
	CacheReadInputTokens     int `json:"cache_read_input_tokens,omitempty"`
	CacheCreationInputTokens int `json:"cache_creation_input_tokens,omitempty"`
	PromptTokensDetails      *struct {
		CachedTokens int `json:"cached_tokens,omitempty"`
	} `json:"prompt_tokens_details,omitempty"`

	// fields and detailFields are the non-null members of the decoded usage
	// object and of its prompt_tokens_details; nil when the usage object was
	// absent or built in code.
	fields       map[string]bool
	detailFields map[string]bool
}

// UnmarshalJSON decodes the usage object and records which of its fields the
// provider sent, so a field that is absent is not mistaken for a reported 0.
func (u *ChatCompletionUsage) UnmarshalJSON(data []byte) error {
	type plain ChatCompletionUsage
	var p plain
	if err := json.Unmarshal(data, &p); err != nil {
		return err
	}
	*u = ChatCompletionUsage(p)
	u.fields = llm.JSONFields(data)
	var details struct {
		Raw json.RawMessage `json:"prompt_tokens_details"`
	}
	if err := json.Unmarshal(data, &details); err == nil {
		u.detailFields = llm.JSONFields(details.Raw)
	}
	return nil
}

// Provenance says which usage counters the provider reported, from the
// fields of the decoded usage object (all unreported when it was absent).
// Usage.InputTokens and TotalTokens are the provider's prompt_tokens and
// total_tokens less the cache buckets, so each follows its own field; a cache
// read is reported through either field the gateways use. Cache writes are not
// part of the OpenAI usage schema (litellm adds cache_creation_input_tokens
// for Anthropic upstreams), so an absent cache-write field declares nothing.
func (u ChatCompletionUsage) Provenance() llm.UsageProvenance {
	p := llm.UsageProvenance{
		Input:     llm.PresenceSource(u.fields["prompt_tokens"]),
		Output:    llm.PresenceSource(u.fields["completion_tokens"]),
		Total:     llm.PresenceSource(u.fields["total_tokens"]),
		CacheRead: llm.PresenceSource(u.fields["cache_read_input_tokens"] || u.detailFields["cached_tokens"]),
	}
	if u.fields["cache_creation_input_tokens"] {
		p.CacheWrite = llm.UsageReported
	}
	return p
}

// CacheRead returns the prompt-cache read tokens from whichever field the
// gateway populated.
func (u ChatCompletionUsage) CacheRead() int {
	if u.CacheReadInputTokens > 0 {
		return u.CacheReadInputTokens
	}
	if u.PromptTokensDetails != nil {
		return u.PromptTokensDetails.CachedTokens
	}
	return 0
}

// UncachedPromptTokens returns the prompt tokens that were neither read from
// nor written to the prompt cache. OpenAI-compatible prompt_tokens INCLUDES
// both cache buckets (OpenAI's cached_tokens, and litellm's Anthropic-shaped
// cache_read/cache_creation fields); loom's Usage.InputTokens excludes them,
// matching Anthropic and Bedrock, so this is what InputTokens must carry.
// Clamped at zero for a gateway that reports the buckets outside prompt_tokens.
func (u ChatCompletionUsage) UncachedPromptTokens() int {
	return max(0, u.PromptTokens-u.CacheRead()-u.CacheCreationInputTokens)
}

// UncachedTotalTokens is total_tokens with the same cache buckets removed, so
// Usage.TotalTokens = InputTokens + OutputTokens as on Anthropic and Bedrock.
func (u ChatCompletionUsage) UncachedTotalTokens() int {
	return max(0, u.TotalTokens-(u.PromptTokens-u.UncachedPromptTokens()))
}

// MeteredTokens is what OpenAI-style TPM limits count for the call: the raw,
// cache-inclusive total_tokens (prompt_tokens + completion_tokens when a
// gateway omits total_tokens). Carried as Usage.RateLimitTokens.
func (u ChatCompletionUsage) MeteredTokens() int {
	if u.TotalTokens > 0 {
		return u.TotalTokens
	}
	return u.PromptTokens + u.CompletionTokens
}

// OpenAIError represents an error from the OpenAI API.
type OpenAIError struct {
	Message string      `json:"message"`
	Type    string      `json:"type"`
	Param   interface{} `json:"param"`
	Code    interface{} `json:"code"`
}

// ChatCompletionStreamChunk represents a chunk in a streaming response.
type ChatCompletionStreamChunk struct {
	// Error is set on a payload that reports a failure after the stream
	// started (an upstream fault behind a gateway). Kept raw so a chunk whose
	// "error" member is not an object still decodes; StreamError reads it.
	Error   json.RawMessage              `json:"error,omitempty"`
	ID      string                       `json:"id"`
	Object  string                       `json:"object"` // "chat.completion.chunk"
	Created int64                        `json:"created"`
	Model   string                       `json:"model"`
	Choices []ChatCompletionStreamChoice `json:"choices"`
	Usage   *ChatCompletionUsage         `json:"usage,omitempty"` // Only present in final chunk
}

// ChatCompletionStreamChoice represents a choice in a streaming chunk.
type ChatCompletionStreamChoice struct {
	Index        int              `json:"index"`
	Delta        ChatMessageDelta `json:"delta"`
	FinishReason string           `json:"finish_reason,omitempty"`
}

// ChatMessageDelta represents a delta in a streaming message.
type ChatMessageDelta struct {
	Role      string          `json:"role,omitempty"`
	Content   interface{}     `json:"content,omitempty"` // string or null
	ToolCalls []ToolCallDelta `json:"tool_calls,omitempty"`

	// Streaming thinking (litellm → Anthropic): text arrives as
	// ReasoningContent deltas and/or inside ThinkingBlocks fragments; the
	// signature arrives in a block fragment. Merge fragments by Index.
	ReasoningContent string              `json:"reasoning_content,omitempty"`
	ThinkingBlocks   []WireThinkingBlock `json:"thinking_blocks,omitempty"`
	// Reasoning is the field name gpt-oss models use for the same trace on
	// Amazon Bedrock Mantle (observed live 2026-11-04). Read as a fallback for
	// ReasoningContent; never sent.
	Reasoning string `json:"reasoning,omitempty"`
	// ReasoningDetails fragments (Vercel AI Gateway), merged by Index.
	ReasoningDetails []WireReasoningDetail `json:"reasoning_details,omitempty"`
}

// ToolCallDelta represents a delta in a tool call.
type ToolCallDelta struct {
	Index    int               `json:"index"`
	ID       string            `json:"id,omitempty"`
	Type     string            `json:"type,omitempty"` // "function"
	Function FunctionCallDelta `json:"function,omitempty"`
}

// FunctionCallDelta represents a delta in a function call.
type FunctionCallDelta struct {
	Name      string `json:"name,omitempty"`
	Arguments string `json:"arguments,omitempty"` // Partial JSON string
}

// StreamError returns the chunk's error object, or nil when the chunk has no
// "error" member, or one that is null or not an object (a string or a
// boolean): only an object with a message, a type or a code is treated as a
// failure.
func (c *ChatCompletionStreamChunk) StreamError() *OpenAIError {
	if len(c.Error) == 0 || c.Error[0] != '{' {
		return nil
	}
	var e OpenAIError
	if err := json.Unmarshal(c.Error, &e); err != nil || (e.Message == "" && e.Type == "" && e.Code == nil) {
		return nil
	}
	if e.Type == "" {
		// Some gateways send only a code; classify it like a type name.
		if code, ok := e.Code.(string); ok {
			e.Type = code
		}
	}
	return &e
}
