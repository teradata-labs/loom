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
package anthropic

import (
	"encoding/json"

	"github.com/teradata-labs/loom/pkg/llm"
)

// CacheControl marks a content block for prompt caching.
// When set to {"type": "ephemeral"}, the block is cached for ~5 minutes.
// Cached tokens don't count against Anthropic's ITPM rate limit.
type CacheControl struct {
	Type string `json:"type"` // "ephemeral"
}

// TextBlockParam represents a system prompt block that may be cached.
type TextBlockParam struct {
	Type         string        `json:"type"` // "text"
	Text         string        `json:"text"`
	CacheControl *CacheControl `json:"cache_control,omitempty"`
}

// CacheableTool wraps a Tool definition and allows attaching a cache_control marker.
// The last tool in the list is marked with cache_control to cache the entire tool list.
type CacheableTool struct {
	Name         string        `json:"name"`
	Description  string        `json:"description"`
	InputSchema  InputSchema   `json:"input_schema"`
	CacheControl *CacheControl `json:"cache_control,omitempty"`
}

// MessagesRequest represents a request to the Anthropic Messages API.
type MessagesRequest struct {
	Model       string           `json:"model"`
	Messages    []Message        `json:"messages"`
	MaxTokens   int              `json:"max_tokens"`
	Temperature float64          `json:"temperature,omitempty"`
	Tools       []CacheableTool  `json:"tools,omitempty"`
	System      []TextBlockParam `json:"system,omitempty"`
	Stream      bool             `json:"stream,omitempty"`

	// Thinking requests extended thinking: {"type":"adaptive","display":"summarized"}
	// on 4.6+/5 models, {"type":"enabled","budget_tokens":N} on older ones.
	Thinking map[string]interface{} `json:"thinking,omitempty"`
	// OutputConfig carries effort on adaptive-thinking models (5-family / 4.6+);
	// omitted elsewhere.
	OutputConfig map[string]interface{} `json:"output_config,omitempty"`
}

// MessagesResponse represents a response from the Anthropic Messages API.
type MessagesResponse struct {
	ID         string         `json:"id"`
	Type       string         `json:"type"`
	Role       string         `json:"role"`
	Content    []ContentBlock `json:"content"`
	Model      string         `json:"model"`
	StopReason string         `json:"stop_reason"`
	Usage      Usage          `json:"usage"`

	// decoded is set when the response was decoded from JSON, so that a
	// missing "usage" member reads as unreported usage rather than as a
	// response built in code.
	decoded bool
}

// UnmarshalJSON decodes a response and records that it came from JSON.
func (r *MessagesResponse) UnmarshalJSON(data []byte) error {
	type plain MessagesResponse
	var p plain
	if err := json.Unmarshal(data, &p); err != nil {
		return err
	}
	*r = MessagesResponse(p)
	r.decoded = true
	return nil
}

// UsageProvenance says which usage counters the response reported. A
// response built in code (not decoded) declares nothing.
func (r *MessagesResponse) UsageProvenance() llm.UsageProvenance {
	if !r.decoded {
		return llm.UsageProvenance{}
	}
	return r.Usage.Provenance()
}

// Message represents a single message in the conversation.
type Message struct {
	Role    string         `json:"role"`
	Content []ContentBlock `json:"content"`
}

// ContentBlock represents a content block in a message.
// Uses custom MarshalJSON to ensure tool_use blocks always include "input": {}.
type ContentBlock struct {
	Type      string                 `json:"type"`
	Text      string                 `json:"text,omitempty"`
	ID        string                 `json:"id,omitempty"`
	Name      string                 `json:"name,omitempty"`
	Input     map[string]interface{} `json:"input,omitempty"`
	ToolUseID string                 `json:"tool_use_id,omitempty"`
	Content   string                 `json:"content,omitempty"`
	Source    *ImageSource           `json:"source,omitempty"` // For image content blocks
	// Extended thinking blocks: Thinking + Signature for type "thinking",
	// Data for type "redacted_thinking". MarshalJSON keeps the thinking field
	// present-but-empty on thinking blocks — the API 400s when it is absent
	// but accepts "" (observed live, 2026-08-12 native probes).
	Thinking  string `json:"thinking,omitempty"`
	Signature string `json:"signature,omitempty"`
	Data      string `json:"data,omitempty"`
	// CacheControl marks a message-level cache breakpoint (HLD §5.2 step 8).
	CacheControl *CacheControl `json:"cache_control,omitempty"`
}

// MarshalJSON implements custom JSON marshaling for ContentBlock.
// Anthropic's API requires tool_use blocks to always have "input" present (even if empty {}).
// Go's omitempty treats empty maps the same as nil, so we handle this explicitly.
func (cb ContentBlock) MarshalJSON() ([]byte, error) {
	m := map[string]interface{}{
		"type": cb.Type,
	}
	if cb.Type == "thinking" {
		// Present-but-empty law: the thinking field must exist even when the
		// text is empty (display-omitted responses carry signature only).
		m["thinking"] = cb.Thinking
		if cb.Signature != "" {
			m["signature"] = cb.Signature
		}
	}
	if cb.Type == "redacted_thinking" && cb.Data != "" {
		m["data"] = cb.Data
	}
	if cb.Text != "" {
		m["text"] = cb.Text
	}
	if cb.ID != "" {
		m["id"] = cb.ID
	}
	if cb.Name != "" {
		m["name"] = cb.Name
	}
	if cb.Type == "tool_use" {
		// Anthropic API requires "input" to always be present for tool_use blocks
		if len(cb.Input) == 0 {
			m["input"] = map[string]interface{}{}
		} else {
			m["input"] = cb.Input
		}
	} else if len(cb.Input) > 0 {
		m["input"] = cb.Input
	}
	if cb.ToolUseID != "" {
		m["tool_use_id"] = cb.ToolUseID
	}
	if cb.CacheControl != nil {
		m["cache_control"] = cb.CacheControl
	}
	if cb.Content != "" {
		m["content"] = cb.Content
	}
	if cb.Source != nil {
		m["source"] = cb.Source
	}
	return json.Marshal(m)
}

// ImageSource represents an image source in a content block.
type ImageSource struct {
	Type      string `json:"type"`       // "base64" or "url"
	MediaType string `json:"media_type"` // "image/jpeg", "image/png", etc.
	Data      string `json:"data,omitempty"`
	URL       string `json:"url,omitempty"`
}

// Tool represents a tool definition for Claude.
type Tool struct {
	Name        string      `json:"name"`
	Description string      `json:"description"`
	InputSchema InputSchema `json:"input_schema"`
}

// InputSchema represents the JSON schema for tool inputs.
type InputSchema struct {
	Type       string                            `json:"type"`
	Properties map[string]map[string]interface{} `json:"properties,omitempty"`
	Required   []string                          `json:"required,omitempty"`
	keywords   map[string]interface{}
}

// MarshalJSON retains all schema keywords while preserving the public input fields.
func (s InputSchema) MarshalJSON() ([]byte, error) {
	if s.keywords == nil {
		type alias InputSchema
		return json.Marshal(alias(s))
	}
	result := make(map[string]interface{}, len(s.keywords))
	for keyword, value := range s.keywords {
		result[keyword] = value
	}
	if s.Type != "" {
		result["type"] = s.Type
	} else {
		delete(result, "type")
	}
	if s.Properties != nil {
		result["properties"] = s.Properties
	} else if s.Type == "object" {
		result["properties"] = map[string]interface{}{}
	} else {
		delete(result, "properties")
	}
	if len(s.Required) > 0 {
		result["required"] = s.Required
	} else {
		delete(result, "required")
	}
	return json.Marshal(result)
}

// Usage represents token usage information.
type Usage struct {
	InputTokens              int `json:"input_tokens"`
	OutputTokens             int `json:"output_tokens"`
	CacheReadInputTokens     int `json:"cache_read_input_tokens,omitempty"`
	CacheCreationInputTokens int `json:"cache_creation_input_tokens,omitempty"`
	// CacheCreation splits CacheCreationInputTokens by how long the cache
	// entry lives. The API sends it with the cache totals; nil when absent.
	CacheCreation *CacheCreation `json:"cache_creation,omitempty"`

	// fields are the non-null members of the decoded usage object; nil when
	// the object was absent or built in code.
	fields map[string]bool
}

// UnmarshalJSON decodes the usage object and records which of its fields the
// provider sent, so a field that is absent is not mistaken for a reported 0.
func (u *Usage) UnmarshalJSON(data []byte) error {
	type plain Usage
	var p plain
	if err := json.Unmarshal(data, &p); err != nil {
		return err
	}
	*u = Usage(p)
	u.fields = llm.JSONFields(data)
	return nil
}

// report is the usage report of one usage object of a stream: each counter
// whose field the object carried, with its value. Fields named in skip are
// left out (the stream takes their value from other events). The total is
// not set: the stream computes it once from the merged counters
// (reportTotal).
func (u *Usage) report(skip ...string) llm.UsageReport {
	var r llm.UsageReport
	if u == nil {
		return r
	}
	has := func(field string) bool {
		for _, s := range skip {
			if s == field {
				return false
			}
		}
		return u.fields[field]
	}
	if has("input_tokens") {
		r.Report(llm.UsageInput, u.InputTokens)
	}
	if has("output_tokens") {
		r.Report(llm.UsageOutput, u.OutputTokens)
	}
	if has("cache_read_input_tokens") {
		r.Report(llm.UsageCacheRead, u.CacheReadInputTokens)
	}
	if has("cache_creation_input_tokens") {
		r.Report(llm.UsageCacheWrite, u.CacheCreationInputTokens)
	}
	return r
}

// reportTotal sets the total of a stream's usage report: input plus output,
// as the client computes it, reported when both are, else SumSource of the
// two.
func reportTotal(r *llm.UsageReport) {
	in, inOK := r.Value(llm.UsageInput)
	out, outOK := r.Value(llm.UsageOutput)
	if inOK && outOK {
		r.Report(llm.UsageTotal, in+out)
		return
	}
	r.Provenance.Total = llm.SumSource(r.Provenance.Input, r.Provenance.Output)
}

// Provenance says which usage counters the provider reported. Anthropic
// buckets are disjoint and loom computes the total as input plus output, so
// the total is reported only when both are.
func (u Usage) Provenance() llm.UsageProvenance {
	p := llm.UsageProvenance{
		Input:      llm.PresenceSource(u.fields["input_tokens"]),
		Output:     llm.PresenceSource(u.fields["output_tokens"]),
		CacheRead:  llm.PresenceSource(u.fields["cache_read_input_tokens"]),
		CacheWrite: llm.PresenceSource(u.fields["cache_creation_input_tokens"]),
	}
	p.Total = llm.SumSource(p.Input, p.Output)
	return p
}

// CacheCreation is the API's split of the cache write by entry lifetime.
// convertResponse and the streaming reader copy it into
// llmtypes.Usage.CacheCreation1hInputTokens and CacheCreation5mInputTokens.
type CacheCreation struct {
	Ephemeral1hInputTokens int `json:"ephemeral_1h_input_tokens"`
	Ephemeral5mInputTokens int `json:"ephemeral_5m_input_tokens"`
}

// cacheSplit returns the 1h and 5m parts of the cache write, 0 and 0 when
// the API sent no split.
func (u *Usage) cacheSplit() (oneHour, fiveMin int) {
	if u == nil || u.CacheCreation == nil {
		return 0, 0
	}
	return u.CacheCreation.Ephemeral1hInputTokens, u.CacheCreation.Ephemeral5mInputTokens
}

// StreamStartMessage is the message object in a message_start SSE event.
// It carries the initial usage (including cache token counts) for the stream.
type StreamStartMessage struct {
	ID    string `json:"id"`
	Model string `json:"model"`
	Usage Usage  `json:"usage"`
}

// StreamEvent represents a streaming event from the Anthropic API.
type StreamEvent struct {
	Type         string              `json:"type"` // message_start, content_block_start, content_block_delta, message_delta, message_stop
	Message      *StreamStartMessage `json:"message,omitempty"`
	Index        int                 `json:"index,omitempty"`
	ContentBlock *ContentBlock       `json:"content_block,omitempty"`
	Delta        *StreamDelta        `json:"delta,omitempty"`
	Usage        *Usage              `json:"usage,omitempty"`
	// Error is set on an "error" event: a failure after the stream started
	// (Anthropic's overloaded_error, or an upstream fault behind a gateway).
	Error *StreamError `json:"error,omitempty"`
	// ProviderMetadata carries the upstream's own usage on a gateway's
	// message_delta (Vercel AI Gateway, observed 2026-11-16), where the
	// top-level usage has input tokens but no cache counts.
	ProviderMetadata *struct {
		Anthropic *struct {
			Usage *Usage `json:"usage"`
		} `json:"anthropic"`
	} `json:"provider_metadata,omitempty"`
}

// StreamError is the payload of an "error" stream event.
type StreamError struct {
	Type    string `json:"type"`
	Message string `json:"message"`
}

// StreamDelta represents a delta in a streaming event.
type StreamDelta struct {
	Type        string `json:"type,omitempty"`         // text_delta, input_json_delta, thinking_delta, signature_delta
	Text        string `json:"text,omitempty"`         // For text deltas
	PartialJSON string `json:"partial_json,omitempty"` // For input_json_delta (tool input streaming)
	StopReason  string `json:"stop_reason,omitempty"`  // For message_delta events
	Thinking    string `json:"thinking,omitempty"`     // For thinking_delta
	Signature   string `json:"signature,omitempty"`    // For signature_delta
}
