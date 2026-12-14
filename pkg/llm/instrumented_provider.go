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
package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"time"

	llmtypes "github.com/teradata-labs/loom/pkg/llm/types"
	"github.com/teradata-labs/loom/pkg/observability"
	"github.com/teradata-labs/loom/pkg/shuttle"
)

// InstrumentedProvider wraps any LLMProvider with observability instrumentation.
// It captures detailed traces and metrics for every LLM call, including:
// - Request/response details (messages, tool calls)
// - Token usage and cost tracking
// - Latency measurements
// - Error tracking
//
// This wrapper is transparent and can wrap any LLMProvider implementation.
type InstrumentedProvider struct {
	// provider is the underlying LLM provider
	provider llmtypes.LLMProvider

	// tracer is used for creating spans
	tracer observability.Tracer

	// passthrough is true when provider is a non-InstrumentedProvider wrapper
	// whose Unwrap() chain already contains an *InstrumentedProvider for the
	// same tracer; Chat and ChatStream delegate to provider without starting
	// a second llm.completion span.
	passthrough bool
}

// NewInstrumentedProvider creates a new instrumented LLM provider. If provider
// (or any layer in its Unwrap() chain) is already instrumented with the same
// tracer, the call will not emit a duplicate llm.completion span.
func NewInstrumentedProvider(provider llmtypes.LLMProvider, tracer observability.Tracer) *InstrumentedProvider {
	if inner, ok := provider.(*InstrumentedProvider); ok && sameTracer(inner.tracer, tracer) {
		c := *inner
		return &c
	}
	return &InstrumentedProvider{
		provider:    provider,
		tracer:      tracer,
		passthrough: findInstrumentedProvider(provider, tracer) != nil,
	}
}

// Unwrap returns the underlying LLMProvider wrapped by p.
func (p *InstrumentedProvider) Unwrap() llmtypes.LLMProvider {
	if p == nil {
		return nil
	}
	return p.provider
}

// findInstrumentedProvider walks the Unwrap() chain of provider and returns
// the first *InstrumentedProvider that uses tracer, or nil.
func findInstrumentedProvider(provider llmtypes.LLMProvider, tracer observability.Tracer) *InstrumentedProvider {
	type unwrapper interface {
		Unwrap() llmtypes.LLMProvider
	}
	for depth := 0; provider != nil && depth < 32; depth++ {
		if ip, ok := provider.(*InstrumentedProvider); ok && sameTracer(ip.tracer, tracer) {
			return ip
		}
		u, ok := provider.(unwrapper)
		if !ok {
			return nil
		}
		provider = u.Unwrap()
	}
	return nil
}

// sameTracer reports whether a and b are the same tracer. Tracers of a
// non-comparable dynamic type are treated as different rather than compared.
func sameTracer(a, b observability.Tracer) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	ta := reflect.TypeOf(a)
	return ta == reflect.TypeOf(b) && ta.Comparable() && a == b
}

// Name returns the underlying provider name.
func (p *InstrumentedProvider) Name() string {
	return p.provider.Name()
}

// Model returns the underlying model identifier.
func (p *InstrumentedProvider) Model() string {
	return p.provider.Model()
}

// HealthCheck delegates optional provider health checks through the instrumented wrapper.
func (p *InstrumentedProvider) HealthCheck(ctx context.Context) error {
	if hc, ok := p.provider.(llmtypes.HealthChecker); ok {
		return hc.HealthCheck(ctx)
	}
	_, err := p.provider.Chat(ctx, []llmtypes.Message{{Role: "user", Content: "ping"}}, nil)
	return err
}

// Chat sends a conversation to the LLM and captures detailed observability data.
func (p *InstrumentedProvider) Chat(ctx context.Context, messages []llmtypes.Message, tools []shuttle.Tool) (*llmtypes.LLMResponse, error) {
	if p.passthrough {
		return p.provider.Chat(ctx, messages, tools)
	}
	// Start span — propagate context so the LLM span is a proper child
	// of whatever parent span exists (e.g., agent.conversation).
	ctx, span := p.tracer.StartSpan(ctx, observability.SpanLLMCompletion)
	defer p.tracer.EndSpan(span)

	// Start timing
	start := time.Now()

	// Set span attributes - basic info
	span.SetAttribute(observability.AttrLLMProvider, p.provider.Name())
	span.SetAttribute(observability.AttrLLMModel, p.provider.Model())
	span.SetAttribute("llm.operation", "chat") // gen_ai.operation.name — required by OTel GenAI spec

	// Capture request details
	span.SetAttribute("llm.messages.count", len(messages))
	span.SetAttribute("llm.tools.count", len(tools))

	// Capture tool names for traceability
	if len(tools) > 0 {
		toolNames := make([]string, len(tools))
		for i, tool := range tools {
			toolNames[i] = tool.Name()
		}
		span.SetAttribute("llm.tools.names", toolNames)
	}

	setRequestPreviews(span, messages)

	// Record event: LLM call started
	span.AddEvent("llm.call.started", map[string]interface{}{
		"provider": p.provider.Name(),
		"model":    p.provider.Model(),
		"messages": len(messages),
		"tools":    len(tools),
	})

	// Call the underlying provider with span context for trace propagation
	resp, err := p.provider.Chat(ctx, messages, tools)

	// Calculate duration
	duration := time.Since(start)

	// Handle error case
	if err != nil {
		span.Status = observability.Status{
			Code:    observability.StatusError,
			Message: err.Error(),
		}
		span.SetAttribute(observability.AttrErrorType, fmt.Sprintf("%T", err))
		span.SetAttribute(observability.AttrErrorMessage, err.Error())

		// Record error event
		span.AddEvent("llm.call.failed", map[string]interface{}{
			"error":       err.Error(),
			"duration_ms": duration.Milliseconds(),
		})

		// Emit error metric
		p.tracer.RecordMetric(observability.MetricLLMErrors, 1, map[string]string{
			observability.AttrLLMProvider: p.provider.Name(),
			observability.AttrLLMModel:    p.provider.Model(),
			observability.AttrErrorType:   fmt.Sprintf("%T", err),
		})

		return nil, err
	}

	// Success - capture response details
	span.Status = observability.Status{
		Code:    observability.StatusOK,
		Message: "",
	}

	// Capture usage metrics
	span.SetAttribute("llm.tokens.input", resp.Usage.InputTokens)
	// types.Usage keeps the cache buckets out of InputTokens (a client that
	// parses no cache fields reports none, and its InputTokens is the whole
	// prompt), so the exporter adds the buckets set below once.
	span.SetAttribute(observability.AttrLLMTokensInputIncludesCache, false)
	span.SetAttribute("llm.tokens.output", resp.Usage.OutputTokens)
	span.SetAttribute("llm.tokens.total", resp.Usage.TotalTokens)
	span.SetAttribute("llm.cost.usd", resp.Usage.CostUSD)
	span.SetAttribute("llm.stop_reason", resp.StopReason)
	span.SetAttribute("llm.duration_ms", duration.Milliseconds())

	setGatewayAttributes(span, resp.Metadata)

	// Capture cache token metrics for observability
	if resp.Usage.CacheReadInputTokens > 0 {
		span.SetAttribute("llm.tokens.cache_read", resp.Usage.CacheReadInputTokens)
	}
	if resp.Usage.CacheCreationInputTokens > 0 {
		span.SetAttribute("llm.tokens.cache_write", resp.Usage.CacheCreationInputTokens)
	}

	// Capture tool calls if present
	if len(resp.ToolCalls) > 0 {
		span.SetAttribute("llm.tool_calls.count", len(resp.ToolCalls))
		toolCallNames := make([]string, len(resp.ToolCalls))
		for i, tc := range resp.ToolCalls {
			toolCallNames[i] = tc.Name
		}
		span.SetAttribute("llm.tool_calls.names", toolCallNames)
	}

	setResponsePreviews(span, resp)

	// Capture content length (for analysis)
	span.SetAttribute("llm.content.length", len(resp.Content))

	if resp.Thinking != "" {
		span.SetAttribute("llm.thinking.length", len(resp.Thinking))
	}

	// Record success event
	span.AddEvent("llm.call.completed", map[string]interface{}{
		"duration_ms":           duration.Milliseconds(),
		"input_tokens":          resp.Usage.InputTokens,
		"output_tokens":         resp.Usage.OutputTokens,
		"cache_read_tokens":     resp.Usage.CacheReadInputTokens,
		"cache_creation_tokens": resp.Usage.CacheCreationInputTokens,
		"cost_usd":              resp.Usage.CostUSD,
		"stop_reason":           resp.StopReason,
		"tool_calls":            len(resp.ToolCalls),
	})

	// Emit metrics
	p.tracer.RecordMetric(observability.MetricLLMCalls, 1, map[string]string{
		observability.AttrLLMProvider: p.provider.Name(),
		observability.AttrLLMModel:    p.provider.Model(),
	})

	p.tracer.RecordMetric(observability.MetricLLMLatency, float64(duration.Milliseconds()), map[string]string{
		observability.AttrLLMProvider: p.provider.Name(),
		observability.AttrLLMModel:    p.provider.Model(),
	})

	p.tracer.RecordMetric(observability.MetricLLMTokensInput, float64(resp.Usage.InputTokens), map[string]string{
		observability.AttrLLMProvider: p.provider.Name(),
		observability.AttrLLMModel:    p.provider.Model(),
	})

	p.tracer.RecordMetric(observability.MetricLLMTokensOutput, float64(resp.Usage.OutputTokens), map[string]string{
		observability.AttrLLMProvider: p.provider.Name(),
		observability.AttrLLMModel:    p.provider.Model(),
	})

	p.tracer.RecordMetric(observability.MetricLLMCost, resp.Usage.CostUSD, map[string]string{
		observability.AttrLLMProvider: p.provider.Name(),
		observability.AttrLLMModel:    p.provider.Model(),
	})

	// Emit cache hit rate metric when cache activity detected
	if resp.Usage.CacheReadInputTokens > 0 || resp.Usage.CacheCreationInputTokens > 0 {
		totalCacheTokens := resp.Usage.CacheReadInputTokens + resp.Usage.CacheCreationInputTokens
		if totalCacheTokens > 0 {
			hitRate := float64(resp.Usage.CacheReadInputTokens) / float64(totalCacheTokens)
			p.tracer.RecordMetric("llm.cache.hit_rate", hitRate, map[string]string{
				observability.AttrLLMProvider: p.provider.Name(),
				observability.AttrLLMModel:    p.provider.Model(),
			})
		}
		p.tracer.RecordMetric("llm.tokens.cache_read", float64(resp.Usage.CacheReadInputTokens), map[string]string{
			observability.AttrLLMProvider: p.provider.Name(),
			observability.AttrLLMModel:    p.provider.Model(),
		})
		p.tracer.RecordMetric("llm.tokens.cache_write", float64(resp.Usage.CacheCreationInputTokens), map[string]string{
			observability.AttrLLMProvider: p.provider.Name(),
			observability.AttrLLMModel:    p.provider.Model(),
		})
	}

	return resp, nil
}

// ChatStream streams tokens as they're generated from the LLM with full observability.
// Returns error if the underlying provider doesn't support streaming.
func (p *InstrumentedProvider) ChatStream(ctx context.Context, messages []llmtypes.Message, tools []shuttle.Tool, tokenCallback llmtypes.TokenCallback) (*llmtypes.LLMResponse, error) {
	// Check if underlying provider supports streaming
	streamingProvider, ok := p.provider.(llmtypes.StreamingLLMProvider)
	if !ok {
		return nil, fmt.Errorf("provider %s does not support streaming", p.provider.Name())
	}
	if p.passthrough {
		return streamingProvider.ChatStream(ctx, messages, tools, tokenCallback)
	}

	// Start span — propagate context so the streaming span is a proper child
	ctx, span := p.tracer.StartSpan(ctx, observability.SpanLLMCompletion)
	defer p.tracer.EndSpan(span)

	// Start timing
	start := time.Now()
	var firstTokenTime time.Time
	var ttft time.Duration
	tokenCount := 0
	firstTokenReceived := false

	// Set span attributes - basic info
	span.SetAttribute(observability.AttrLLMProvider, p.provider.Name())
	span.SetAttribute(observability.AttrLLMModel, p.provider.Model())
	span.SetAttribute("llm.operation", "chat") // gen_ai.operation.name — required by OTel GenAI spec
	span.SetAttribute("llm.streaming", true)

	// Capture request details
	span.SetAttribute("llm.messages.count", len(messages))
	span.SetAttribute("llm.tools.count", len(tools))

	// Capture tool names for traceability
	if len(tools) > 0 {
		toolNames := make([]string, len(tools))
		for i, tool := range tools {
			toolNames[i] = tool.Name()
		}
		span.SetAttribute("llm.tools.names", toolNames)
	}

	setRequestPreviews(span, messages)

	// Record event: streaming started
	span.AddEvent("stream.started", map[string]interface{}{
		"provider": p.provider.Name(),
		"model":    p.provider.Model(),
		"messages": len(messages),
		"tools":    len(tools),
	})

	// Wrap tokenCallback to capture TTFT and token count
	instrumentedCallback := func(token string) {
		// Track first token timing
		if !firstTokenReceived {
			firstTokenTime = time.Now()
			ttft = firstTokenTime.Sub(start)
			firstTokenReceived = true

			// Record first token event
			span.AddEvent("stream.first_token", map[string]interface{}{
				"ttft_ms": ttft.Milliseconds(),
			})

			// Emit TTFT metric
			p.tracer.RecordMetric("llm.streaming.ttft_ms", float64(ttft.Milliseconds()), map[string]string{
				observability.AttrLLMProvider: p.provider.Name(),
				observability.AttrLLMModel:    p.provider.Model(),
			})
		}

		tokenCount++

		// Call the original callback
		if tokenCallback != nil {
			tokenCallback(token)
		}
	}

	// Call the underlying streaming provider
	resp, err := streamingProvider.ChatStream(ctx, messages, tools, instrumentedCallback)

	// Calculate total duration
	duration := time.Since(start)

	// Handle error case
	if err != nil {
		span.Status = observability.Status{
			Code:    observability.StatusError,
			Message: err.Error(),
		}
		span.SetAttribute(observability.AttrErrorType, fmt.Sprintf("%T", err))
		span.SetAttribute(observability.AttrErrorMessage, err.Error())

		// Record error event
		span.AddEvent("stream.failed", map[string]interface{}{
			"error":       err.Error(),
			"duration_ms": duration.Milliseconds(),
			"tokens":      tokenCount,
		})

		// Emit error metric
		p.tracer.RecordMetric(observability.MetricLLMErrors, 1, map[string]string{
			observability.AttrLLMProvider: p.provider.Name(),
			observability.AttrLLMModel:    p.provider.Model(),
		})

		return nil, err
	}

	// Success - capture response details
	span.Status = observability.Status{
		Code:    observability.StatusOK,
		Message: "",
	}

	// Capture usage metrics
	span.SetAttribute("llm.tokens.input", resp.Usage.InputTokens)
	// types.Usage keeps the cache buckets out of InputTokens (a client that
	// parses no cache fields reports none, and its InputTokens is the whole
	// prompt), so the exporter adds the buckets set below once.
	span.SetAttribute(observability.AttrLLMTokensInputIncludesCache, false)
	span.SetAttribute("llm.tokens.output", resp.Usage.OutputTokens)
	span.SetAttribute("llm.tokens.total", resp.Usage.TotalTokens)
	span.SetAttribute("llm.cost.usd", resp.Usage.CostUSD)
	span.SetAttribute("llm.stop_reason", resp.StopReason)
	span.SetAttribute("llm.duration_ms", duration.Milliseconds())
	span.SetAttribute("llm.ttft_ms", ttft.Milliseconds())
	span.SetAttribute("llm.streaming.chunks", tokenCount)

	// The client's own stamps are ground truth: the callback-based ttft above
	// only fires on text deltas, so tool-call turns report 0. Client metadata
	// covers every chunk type and adds the prep/generation split.
	if resp.Metadata != nil {
		for _, key := range []string{"ttft_ms", "prep_ms", "gen_ms", "sse_chunks"} {
			if v, ok := resp.Metadata[key]; ok {
				span.SetAttribute("llm.client."+key, v)
			}
		}
	}

	setGatewayAttributes(span, resp.Metadata)

	// Capture cache token metrics for observability
	if resp.Usage.CacheReadInputTokens > 0 {
		span.SetAttribute("llm.tokens.cache_read", resp.Usage.CacheReadInputTokens)
	}
	if resp.Usage.CacheCreationInputTokens > 0 {
		span.SetAttribute("llm.tokens.cache_write", resp.Usage.CacheCreationInputTokens)
	}

	// Calculate throughput (tokens per second)
	if duration.Seconds() > 0 {
		throughput := float64(resp.Usage.OutputTokens) / duration.Seconds()
		span.SetAttribute("llm.streaming.throughput", throughput)

		// Emit throughput metric
		p.tracer.RecordMetric("llm.streaming.throughput", throughput, map[string]string{
			observability.AttrLLMProvider: p.provider.Name(),
			observability.AttrLLMModel:    p.provider.Model(),
		})
	}

	// Capture tool calls if present
	if len(resp.ToolCalls) > 0 {
		span.SetAttribute("llm.tool_calls.count", len(resp.ToolCalls))
		toolCallNames := make([]string, len(resp.ToolCalls))
		for i, tc := range resp.ToolCalls {
			toolCallNames[i] = tc.Name
		}
		span.SetAttribute("llm.tool_calls.names", toolCallNames)
	}

	setResponsePreviews(span, resp)

	// Capture content length (for analysis)
	span.SetAttribute("llm.content.length", len(resp.Content))

	if resp.Thinking != "" {
		span.SetAttribute("llm.thinking.length", len(resp.Thinking))
	}

	// Record success event
	span.AddEvent("stream.completed", map[string]interface{}{
		"duration_ms":           duration.Milliseconds(),
		"ttft_ms":               ttft.Milliseconds(),
		"input_tokens":          resp.Usage.InputTokens,
		"output_tokens":         resp.Usage.OutputTokens,
		"cache_read_tokens":     resp.Usage.CacheReadInputTokens,
		"cache_creation_tokens": resp.Usage.CacheCreationInputTokens,
		"cost_usd":              resp.Usage.CostUSD,
		"stop_reason":           resp.StopReason,
		"tool_calls":            len(resp.ToolCalls),
		"chunks":                tokenCount,
	})

	// Emit standard LLM metrics (same as non-streaming)
	p.tracer.RecordMetric(observability.MetricLLMCalls, 1, map[string]string{
		observability.AttrLLMProvider: p.provider.Name(),
		observability.AttrLLMModel:    p.provider.Model(),
	})

	p.tracer.RecordMetric(observability.MetricLLMLatency, float64(duration.Milliseconds()), map[string]string{
		observability.AttrLLMProvider: p.provider.Name(),
		observability.AttrLLMModel:    p.provider.Model(),
	})

	p.tracer.RecordMetric(observability.MetricLLMTokensInput, float64(resp.Usage.InputTokens), map[string]string{
		observability.AttrLLMProvider: p.provider.Name(),
		observability.AttrLLMModel:    p.provider.Model(),
	})

	p.tracer.RecordMetric(observability.MetricLLMTokensOutput, float64(resp.Usage.OutputTokens), map[string]string{
		observability.AttrLLMProvider: p.provider.Name(),
		observability.AttrLLMModel:    p.provider.Model(),
	})

	p.tracer.RecordMetric(observability.MetricLLMCost, resp.Usage.CostUSD, map[string]string{
		observability.AttrLLMProvider: p.provider.Name(),
		observability.AttrLLMModel:    p.provider.Model(),
	})

	// Emit cache metrics when cache activity detected
	if resp.Usage.CacheReadInputTokens > 0 || resp.Usage.CacheCreationInputTokens > 0 {
		totalCacheTokens := resp.Usage.CacheReadInputTokens + resp.Usage.CacheCreationInputTokens
		if totalCacheTokens > 0 {
			hitRate := float64(resp.Usage.CacheReadInputTokens) / float64(totalCacheTokens)
			p.tracer.RecordMetric("llm.cache.hit_rate", hitRate, map[string]string{
				observability.AttrLLMProvider: p.provider.Name(),
				observability.AttrLLMModel:    p.provider.Model(),
			})
		}
		p.tracer.RecordMetric("llm.tokens.cache_read", float64(resp.Usage.CacheReadInputTokens), map[string]string{
			observability.AttrLLMProvider: p.provider.Name(),
			observability.AttrLLMModel:    p.provider.Model(),
		})
		p.tracer.RecordMetric("llm.tokens.cache_write", float64(resp.Usage.CacheCreationInputTokens), map[string]string{
			observability.AttrLLMProvider: p.provider.Name(),
			observability.AttrLLMModel:    p.provider.Model(),
		})
	}

	// Emit streaming-specific metric
	p.tracer.RecordMetric("llm.streaming.chunks.total", float64(tokenCount), map[string]string{
		observability.AttrLLMProvider: p.provider.Name(),
		observability.AttrLLMModel:    p.provider.Model(),
	})

	return resp, nil
}

const maxPreviewRunes = observability.DefaultMaxContentLength

// redactPreview builds every content preview on LLM spans. Tests replace it
// to count preview work.
var redactPreview = observability.RedactPreview //nolint:gochecknoglobals

// truncatePreview redacts credentials and PII before bounding content exported
// to observability backends, so sensitive values crossing the truncation edge
// do not leak fragments.
func truncatePreview(content string) string {
	return redactPreview(content)
}

// setRequestPreviews records the last user message as message.preview, which
// maps to gen_ai.prompt (the Opik input column).
//
// Nothing is built for a span that is not exported. A preview is redacted
// before it is bounded, which runs every credential and PII pattern over up
// to observability.RedactionWindowRunes runes; the truncation it replaced only
// counted runes. Every LLM call goes through this wrapper, also when tracing
// is off (NoOpTracer), so the unguarded call would add that cost to each call
// for text that is then dropped.
func setRequestPreviews(span *observability.Span, messages []llmtypes.Message) {
	if !span.IsRecording() {
		return
	}
	if preview := lastUserMessagePreview(messages); preview != "" {
		span.SetAttribute("message.preview", preview)
	}
}

// setResponsePreviews records the response text as response.preview, which
// maps to gen_ai.completion (the Opik output column), and the thinking text of
// extended-thinking models as the llm.thinking event. Nothing is built for a
// span that is not exported (see setRequestPreviews).
func setResponsePreviews(span *observability.Span, resp *llmtypes.LLMResponse) {
	if !span.IsRecording() || resp == nil {
		return
	}
	if preview := truncatePreview(resp.Content); preview != "" {
		span.SetAttribute("response.preview", preview)
	}
	if resp.Thinking != "" {
		span.AddEvent("llm.thinking", map[string]interface{}{
			"content": truncatePreview(resp.Thinking),
		})
	}
}

// lastUserMessagePreview returns a bounded preview of the last user message.
// For multi-modal messages it concatenates text blocks, skipping image blocks.
func lastUserMessagePreview(messages []llmtypes.Message) string {
	for i := len(messages) - 1; i >= 0; i-- {
		m := messages[i]
		if m.Role != "user" {
			continue
		}
		return truncatePreview(messageText(m))
	}
	return ""
}

// messageText returns a message's text, joining text blocks of multi-modal
// messages and skipping image blocks.
func messageText(m llmtypes.Message) string {
	if m.Content != "" {
		return m.Content
	}
	var parts []string
	for _, b := range m.ContentBlocks {
		if b.Type == "text" && b.Text != "" {
			parts = append(parts, b.Text)
		}
	}
	return strings.Join(parts, " ")
}

// setInputMessages records every message sent to the model as OpenInference
// llm.input_messages attributes, which Phoenix renders as the span's chat
// input. Each content and tool-argument value is bounded by truncatePreview.
func setInputMessages(span *observability.Span, messages []llmtypes.Message) {
	for i, m := range messages {
		prefix := fmt.Sprintf("llm.input_messages.%d.message.", i)
		span.SetAttribute(prefix+"role", m.Role)
		if text := messageText(m); text != "" {
			span.SetAttribute(prefix+"content", truncatePreview(text))
		}
		for j, tc := range m.ToolCalls {
			tcPrefix := fmt.Sprintf("%stool_calls.%d.tool_call.", prefix, j)
			span.SetAttribute(tcPrefix+"function.name", tc.Name)
			if args, err := json.Marshal(tc.Input); err == nil {
				span.SetAttribute(tcPrefix+"function.arguments", truncatePreview(string(args)))
			}
		}
	}
}

// Ensure InstrumentedProvider implements LLMProvider interface
var _ llmtypes.LLMProvider = (*InstrumentedProvider)(nil)

// Ensure InstrumentedProvider implements StreamingLLMProvider interface
var _ llmtypes.StreamingLLMProvider = (*InstrumentedProvider)(nil)

// MaxTokens forwards the max_tokens the wrapped provider sends on each request
// (llmtypes.MaxTokensReporter), so an agent whose client is instrumented fits
// a step in flight against the same figure. 0 when the wrapped provider does
// not report it (the agent then uses its configured figure).
func (p *InstrumentedProvider) MaxTokens() int {
	if r, ok := p.provider.(llmtypes.MaxTokensReporter); ok {
		return r.MaxTokens()
	}
	return 0
}

// ThinkingOffWhenSuppressed forwards the wrapped provider's answer
// (llmtypes.ThinkingSuppressionReporter), or false when it does not report
// it, so an instrumented client is traced as the client it wraps.
func (p *InstrumentedProvider) ThinkingOffWhenSuppressed() bool {
	if r, ok := p.provider.(llmtypes.ThinkingSuppressionReporter); ok {
		return r.ThinkingOffWhenSuppressed()
	}
	return false
}

// ThinkingForm forwards the wrapped provider's thinking form
// (llmtypes.ThinkingSuppressionReporter), or llmtypes.ThinkingFormUnknown
// when it does not report it, so an instrumented client is traced as the
// client it wraps.
func (p *InstrumentedProvider) ThinkingForm() string {
	if r, ok := p.provider.(llmtypes.ThinkingSuppressionReporter); ok {
		return r.ThinkingForm()
	}
	return llmtypes.ThinkingFormUnknown
}

// SchedulerScope forwards the wrapped provider's quota-boundary scope so
// slot scheduling keys grants to the same scope its capacity telemetry
// calibrates. Without this forwarding, a wrapped client silently fell back
// to the name|model scope — grants drew from an uncalibrated scheduler
// while headers fed the real one. Empty when the wrapped provider does not
// name a scope (callers fall back to name|model).
func (p *InstrumentedProvider) SchedulerScope() string {
	if sp, ok := p.provider.(interface{ SchedulerScope() string }); ok {
		return sp.SchedulerScope()
	}
	return ""
}

// UnwrapProvider returns the provider this wrapper instruments. Callers that
// need a capability of the concrete client (an endpoint's own model catalog,
// for one) walk to it through this, because the wrapper only forwards the
// methods it knows.
func (p *InstrumentedProvider) UnwrapProvider() llmtypes.LLMProvider {
	return p.provider
}

// gatewayAttributePrefix marks LLMResponse metadata a gateway provider
// reports for the span (llm.ResponseFacts attributes): which upstream served
// the call, the generation id, whether a fallback was used.
const gatewayAttributePrefix = "gateway."

// setGatewayAttributes copies gateway routing metadata and the unpriced flag
// from a response onto its span. Only string and bool values are copied: the
// facts carry ids and provider slugs, never prompt content or credentials.
func setGatewayAttributes(span *observability.Span, md map[string]interface{}) {
	for k, v := range md {
		if !strings.HasPrefix(k, gatewayAttributePrefix) && k != MetadataCostUnpriced && k != MetadataCostEstimated {
			continue
		}
		switch val := v.(type) {
		case string:
			span.SetAttribute(k, val)
		case bool:
			span.SetAttribute(k, val)
		}
	}
}
