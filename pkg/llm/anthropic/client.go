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
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/teradata-labs/loom/pkg/llm"
	"github.com/teradata-labs/loom/pkg/llm/catalog"
	llmtypes "github.com/teradata-labs/loom/pkg/llm/types"
	"github.com/teradata-labs/loom/pkg/shuttle"
	"go.uber.org/zap"
)

const (
	// DefaultAnthropicModel is the default Claude model
	DefaultAnthropicModel = "claude-sonnet-4-5-20250929"
	// DefaultAnthropicEndpoint is the default Anthropic API endpoint
	DefaultAnthropicEndpoint = "https://api.anthropic.com/v1/messages"
	// DefaultCatalogProvider is the pkg/llm/catalog namespace costs are
	// resolved under when Config.CatalogProvider is empty.
	DefaultCatalogProvider = "anthropic"
	// DefaultMaxTokens is the default maximum tokens per request
	DefaultMaxTokens = 4096
	// DefaultTemperature is the default LLM temperature
	DefaultTemperature = 1.0
	// DefaultTimeout is the default HTTP timeout
	DefaultTimeout = 60 * time.Second
)

// DefaultAnthropicRateLimiterConfig returns safe defaults for Anthropic's API.
//
// Anthropic rate limits by tier (as of 2026):
//   - Free / Tier 1: 50 RPM, 30K–100K ITPM
//   - Tier 2:        1000 RPM, 2M ITPM
//   - Tier 3+:       5000+ RPM
//
// These defaults target Tier 1 (the most common). Users on higher tiers should
// increase requests_per_second and tokens_per_minute in loom.yaml.
func DefaultAnthropicRateLimiterConfig() llm.RateLimiterConfig {
	return llm.RateLimiterConfig{
		Enabled:           true,
		RequestsPerSecond: 0.7,                    // ~42 RPM — safely under Tier 1 50 RPM limit
		TokensPerMinute:   80000,                  // 80% of Tier 1 100K ITPM (30K on free)
		BurstCapacity:     3,                      // Conservative burst for multi-agent sessions
		MinDelay:          800 * time.Millisecond, // ~1.25 RPS ceiling; prevents burst overshoots
		MaxRetries:        5,
		RetryBackoff:      2 * time.Second, // Longer initial backoff for Anthropic 429s
		QueueTimeout:      5 * time.Minute,
	}
}

// Client implements the LLMProvider interface for Anthropic's Claude API.
type Client struct {
	schemaPolicy      llm.ToolSchemaPolicy
	strictToolSchemas bool
	apiKey            string
	model             string
	endpoint          string
	httpClient        *http.Client
	maxTokens         int
	temperature       float64
	thinkingLevel     string
	rateLimiter       *llm.RateLimiter
	noBetaHeaders     bool
	catalogProvider   string
	// extraBody holds Config.ExtraBody marshalled and validated; nil when none.
	// extraBodyErr is the validation error, returned by every call.
	extraBody    []byte
	extraBodyErr error
	// inspector reads gateway-reported cost and routing facts from responses.
	inspector llm.ResponseInspector
}

// Config holds configuration for the Anthropic client.
type Config struct {
	StrictToolSchemas bool
	APIKey            string
	Model             string // Default: claude-sonnet-4-5-20250929
	Endpoint          string // Default: https://api.anthropic.com/v1/messages
	Timeout           time.Duration
	MaxTokens         int     // Default: 4096
	Temperature       float64 // Default: 1.0
	// ThinkingLevel requests extended thinking ("", "none" = off). Non-off
	// levels map to adaptive (display summarized) on 4.6+/5 models and to
	// budget_tokens tiers (low 4k / medium+auto 16k / high 32k) on older ones.
	ThinkingLevel     string
	RateLimiterConfig llm.RateLimiterConfig
	// NoBetaHeaders suppresses the anthropic-beta header on every request.
	// Anthropic-compatible gateways such as Amazon Bedrock Mantle reject any
	// beta value with 400 "Unexpected value(s) … for the anthropic-beta header"
	// (verified live 2026-11-04). Prompt caching does not depend on the header:
	// cache_control blocks are honored without it.
	NoBetaHeaders bool
	// CatalogProvider is the pkg/llm/catalog namespace calculateCost prices
	// under. Default "anthropic". Set it when this client fronts a gateway whose
	// model ids are not Anthropic's (Bedrock Mantle's "anthropic.claude-haiku-4-5",
	// for example) so costs resolve against that namespace instead of the
	// substring fallback rates.
	CatalogProvider string
	// WrapTransport, when set, wraps the client's HTTP transport. It receives
	// http.DefaultTransport and returns the RoundTripper to use. Used to sign
	// requests (AWS SigV4 for Bedrock Mantle) and to inject test doubles.
	WrapTransport func(http.RoundTripper) http.RoundTripper
	// ExtraBody adds top-level members to every request body (gateway options
	// such as the Vercel AI Gateway's providerOptions). A key that names a
	// field of MessagesRequest is rejected; check with ValidateExtraBody before
	// NewClient to fail at construction, otherwise every call returns the
	// validation error.
	ExtraBody llm.ExtraBody
	// ResponseInspector, when set, reads gateway-reported cost and routing
	// metadata from each response (whole body, or every SSE data payload). A
	// cost it reports replaces the local estimate; its attributes are copied
	// into LLMResponse.Metadata.
	ResponseInspector llm.ResponseInspector
}

// ValidateExtraBody reports whether extra can be sent by this client: no key
// may name a field the client writes itself, and every value must marshal.
func ValidateExtraBody(extra llm.ExtraBody) error {
	_, err := llm.ValidateExtraBody(extra, messagesRequestFields)
	return err
}

// messagesRequestFields are the top-level members MessagesRequest can write.
var messagesRequestFields = llm.JSONFieldNames(MessagesRequest{})

// NewClient creates a new Anthropic client.
func NewClient(config Config) *Client {
	if config.Model == "" {
		// Check environment variable first, then use default
		if envModel := os.Getenv("ANTHROPIC_DEFAULT_MODEL"); envModel != "" {
			config.Model = envModel
		} else {
			config.Model = DefaultAnthropicModel
		}
	}
	if config.Endpoint == "" {
		// Check environment variable first, then use default
		if envEndpoint := os.Getenv("ANTHROPIC_API_ENDPOINT"); envEndpoint != "" {
			config.Endpoint = envEndpoint
		} else {
			config.Endpoint = DefaultAnthropicEndpoint
		}
	}
	if config.Timeout == 0 {
		config.Timeout = DefaultTimeout
	}
	if config.MaxTokens == 0 {
		config.MaxTokens = DefaultMaxTokens
	}
	if config.Temperature == 0 {
		config.Temperature = DefaultTemperature
	}

	// Initialize rate limiter if enabled
	var rateLimiter *llm.RateLimiter
	if config.RateLimiterConfig.Enabled {
		// Keyed by credential+endpoint+model so a client pointed at a gateway
		// (Bedrock Mantle) never shares a limiter with one on api.anthropic.com.
		rateLimiter = llm.SharedRateLimiter("anthropic|"+llm.CredentialScope(config.APIKey)+"|"+config.Endpoint+"|"+config.Model, mergedRateLimiterConfig(config.RateLimiterConfig))
	}
	if config.CatalogProvider == "" {
		config.CatalogProvider = DefaultCatalogProvider
	}

	var transport http.RoundTripper
	if config.WrapTransport != nil {
		transport = config.WrapTransport(http.DefaultTransport)
	}

	extraBody, extraBodyErr := llm.ValidateExtraBody(config.ExtraBody, messagesRequestFields)
	if extraBodyErr != nil {
		zap.L().Error("anthropic: invalid ExtraBody; every request from this client will fail",
			zap.String("endpoint", config.Endpoint), zap.Error(extraBodyErr))
	}

	return &Client{
		strictToolSchemas: config.StrictToolSchemas,
		apiKey:            config.APIKey,
		model:             config.Model,
		endpoint:          config.Endpoint,
		maxTokens:         config.MaxTokens,
		temperature:       config.Temperature,
		thinkingLevel:     config.ThinkingLevel,
		rateLimiter:       rateLimiter,
		noBetaHeaders:     config.NoBetaHeaders,
		catalogProvider:   config.CatalogProvider,
		extraBody:         extraBody,
		extraBodyErr:      extraBodyErr,
		inspector:         config.ResponseInspector,
		httpClient: &http.Client{
			Timeout:       config.Timeout,
			Transport:     transport,
			CheckRedirect: dropAPIKeyOnCrossHostRedirect,
		},
	}
}

// dropAPIKeyOnCrossHostRedirect is the client's redirect policy. Go strips
// Authorization when a redirect leaves the original host but copies every
// other header, so x-api-key would be sent to the new host. It is removed
// there; the default limit of 10 redirects is kept.
func dropAPIKeyOnCrossHostRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return errors.New("stopped after 10 redirects")
	}
	if len(via) > 0 && !strings.EqualFold(req.URL.Host, via[0].URL.Host) {
		req.Header.Del("x-api-key")
	}
	return nil
}

// marshalRequest encodes req and appends Config.ExtraBody.
func (c *Client) marshalRequest(req *MessagesRequest) ([]byte, error) {
	if c.extraBodyErr != nil {
		return nil, fmt.Errorf("anthropic: %w", c.extraBodyErr)
	}
	body, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal request: %w", err)
	}
	return llm.MergeExtraBody(body, c.extraBody)
}

// inspect runs the configured ResponseInspector; zero facts without one.
func (c *Client) inspect(h http.Header, payload []byte) llm.ResponseFacts {
	if c.inspector == nil {
		return llm.ResponseFacts{}
	}
	return c.inspector(h, payload)
}

// setRequestHeaders applies the Messages API headers. The API key is omitted
// when empty so a signing transport (Config.WrapTransport) can supply the
// credential instead of an empty x-api-key reaching the server. The
// prompt-caching beta header is kept for api.anthropic.com, where existing
// deployments rely on it, and dropped when NoBetaHeaders is set.
func (c *Client) setRequestHeaders(r *http.Request) {
	r.Header.Set("Content-Type", "application/json")
	if c.apiKey != "" {
		r.Header.Set("x-api-key", c.apiKey)
	}
	r.Header.Set("anthropic-version", "2023-06-01")
	if !c.noBetaHeaders {
		// Enable prompt caching beta — cached tokens don't count against Anthropic's ITPM rate limit
		r.Header.Set("anthropic-beta", "prompt-caching-2024-07-31")
	}
}

// mergedRateLimiterConfig starts from Anthropic-specific defaults, then
// applies caller overrides. This ensures we don't blindly fall through to
// llm.DefaultRateLimiterConfig() (which is tuned for Bedrock and allows
// 2 RPS — exceeding Anthropic Tier 1).
func mergedRateLimiterConfig(config llm.RateLimiterConfig) llm.RateLimiterConfig {
	merged := DefaultAnthropicRateLimiterConfig()
	merged.Enabled = config.Enabled
	if config.Logger != nil {
		merged.Logger = config.Logger
	}
	if config.RequestsPerSecond > 0 {
		merged.RequestsPerSecond = config.RequestsPerSecond
	}
	if config.TokensPerMinute > 0 {
		merged.TokensPerMinute = config.TokensPerMinute
	}
	if config.BurstCapacity > 0 {
		merged.BurstCapacity = config.BurstCapacity
	}
	if config.MinDelay > 0 {
		merged.MinDelay = config.MinDelay
	}
	if config.MaxRetries > 0 {
		merged.MaxRetries = config.MaxRetries
	}
	if config.RetryBackoff > 0 {
		merged.RetryBackoff = config.RetryBackoff
	}
	if config.QueueTimeout > 0 {
		merged.QueueTimeout = config.QueueTimeout
	}
	return merged
}

// Name returns the provider name.
func (c *Client) Name() string {
	return "anthropic"
}

// Model returns the model identifier.
func (c *Client) Model() string {
	return c.model
}

// MaxTokens returns the max_tokens this client sends on each request
// (types.MaxTokensReporter). The agent reads it to fit a step in flight
// against the prompt the provider accepts.
func (c *Client) MaxTokens() int { return c.maxTokens }

// ThinkingOffWhenSuppressed reports whether a request marked by
// llm.ContextSuppressThinking goes out with thinking off
// (types.ThinkingSuppressionReporter). The agent asks it before it records a
// marked send. The answer comes from thinkingParam, the builder of the
// request's thinking field (llm.SuppressionTurnsThinkingOff): true only when
// the unmarked request carries enabled+budget thinking and the mark removes
// it.
func (c *Client) ThinkingOffWhenSuppressed() bool {
	return llm.SuppressionTurnsThinkingOff(c.thinkingForm)
}

// ThinkingForm returns the thinking form an unmarked request carries
// (types.ThinkingSuppressionReporter), read from thinkingParam. The agent
// records it on the llm.thinking_suppressed event.
func (c *Client) ThinkingForm() string {
	return c.thinkingForm(context.Background())
}

// thinkingForm names the thinking field that thinkingParam builds for ctx
// (types.ThinkingForm*). ThinkingOffWhenSuppressed and ThinkingForm call it.
func (c *Client) thinkingForm(ctx context.Context) string {
	switch t := c.thinkingParam(ctx); {
	case t == nil:
		return llmtypes.ThinkingFormNone
	case t["type"] == "adaptive":
		return llmtypes.ThinkingFormAdaptive
	default:
		return llmtypes.ThinkingFormBudget
	}
}

// Chat sends a conversation to Claude and returns the response.
func (c *Client) Chat(ctx context.Context, messages []llmtypes.Message, tools []shuttle.Tool) (*llmtypes.LLMResponse, error) {
	// Extract system messages and convert to Anthropic format
	systemPrompt, apiMessages := c.convertMessages(messages)

	// Convert tools to Anthropic format with name sanitization. The sanitized →
	// original map is per request: clients are shared across sessions (the
	// server's provider pool), so it must never live on the Client.
	nameMap := make(map[string]string)
	apiTools, err := c.convertTools(ctx, tools, nameMap)
	if err != nil {
		return nil, err
	}

	// Build request
	req := &MessagesRequest{
		Model:        c.model,
		Messages:     apiMessages,
		MaxTokens:    c.maxTokens,
		Temperature:  c.temperatureParam(ctx),
		Thinking:     c.thinkingParam(ctx),
		OutputConfig: c.outputConfigParam(ctx),
	}

	// Add system prompt blocks if present (Anthropic Messages API requires separate system field)
	if len(systemPrompt) > 0 {
		req.System = systemPrompt
	}

	if len(apiTools) > 0 {
		req.Tools = apiTools
	}

	// Call API
	resp, facts, err := c.callAPI(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("API call failed: %w", err)
	}

	// Convert response. A gateway-reported cost replaces the estimate.
	out := c.convertResponse(resp, nameMap)
	if facts.CostUSD > 0 {
		out.Usage.CostUSD = facts.CostUSD
	}
	out.Metadata = facts.Apply(out.Metadata)
	prov := resp.UsageProvenance()
	out.Metadata = prov.Apply(out.Metadata)
	out.Metadata = c.markCost(out.Usage, facts.CostUSD, prov, out.Metadata)
	return out, nil
}

// thinkingParam returns the request's thinking field, or nil (omitted) when
// thinking is off. 4.6+/5 models take adaptive with summarized display (the
// display default, omitted, returns signature-only blocks with no text —
// observed live); older models still take enabled+budget_tokens, where the
// level tiers finally differ.
func (c *Client) thinkingParam(ctx context.Context) map[string]interface{} {
	if c.thinkingLevel == "" || c.thinkingLevel == "none" {
		return nil
	}
	if llm.IsAdaptiveThinkingModel(c.model) {
		return map[string]interface{}{"type": "adaptive", "display": "summarized"}
	}
	// Suppression applies HERE and only here. The requirement that a final
	// assistant message begin with its thinking block belongs to this
	// enabled+budget form; adaptive models accept a rebuilt tool_use row
	// without one (measured across every Claude model Bedrock offers — only
	// sonnet-4 and opus-4-1 reject it). Suppressing on the adaptive path
	// would cost a resumed turn its thinking for nothing.
	if llm.ThinkingSuppressed(ctx) {
		return nil
	}
	budget := 16384
	switch c.thinkingLevel {
	case "low":
		budget = 4096
	case "high":
		budget = 32768
	}
	// The API requires budget_tokens < max_tokens. A model missing from the
	// catalog falls back to a 4096 max_tokens, which equals the low tier and
	// would make every request invalid, so the budget yields to the ceiling.
	// Below the API's 1024 floor no valid budget exists, so thinking is
	// omitted rather than sent malformed.
	if c.maxTokens > 0 && budget >= c.maxTokens {
		budget = c.maxTokens - 1024
		if budget < 1024 {
			return nil
		}
	}
	return map[string]interface{}{"type": "enabled", "budget_tokens": budget}
}

// temperatureParam returns the request temperature, or 1 when thinking is on.
// Anthropic rejects any other temperature alongside thinking, so a configured
// 0.2 would fail every request at any level above off.
func (c *Client) temperatureParam(ctx context.Context) float64 {
	if c.thinkingParam(ctx) != nil || c.outputConfigParam(ctx) != nil {
		return 1.0
	}
	return c.temperature
}

// outputConfigParam returns the request's output_config, or nil (omitted).
// On adaptive-thinking models the thinking level names the effort tier
// (low|medium|high|xhigh|max — the API default is high; "auto" and empty
// leave the field omitted). Older models have no effort knob and take the
// budget tiers in thinkingParam instead.
func (c *Client) outputConfigParam(ctx context.Context) map[string]interface{} {
	if effort := llm.EffortForLevel(c.model, c.thinkingLevel); effort != "" {
		return map[string]interface{}{"effort": effort}
	}
	return nil
}

// convertMessages converts agent messages to Anthropic format.
// Returns the system prompt blocks and the API messages. System messages are
// extracted into the separate "system" field the Messages API requires — one
// block per source message, so ROM and the summary keep their own compile-set
// cache breakpoints: a fold rewrites the summary block and leaves ROM's cached
// prefix intact.
//
// Cache breakpoints are the compile's decision (HLD §5.2 step 8): a message
// with CacheBreakpoint=true gets cache_control on its last content block. The
// client only translates the marker — it derives nothing itself.
func (c *Client) convertMessages(messages []llmtypes.Message) ([]TextBlockParam, []Message) {
	var systemBlocks []TextBlockParam
	var apiMessages []Message

	// Anthropic allows 4 cache_control blocks per request and this client
	// spends one on the tool list, so at most 3 message markers pass through.
	// The compile emits at most 3 — ROM, lastStable, till-NOW — so all of
	// them reach the wire; the summary carries none.
	const maxMessageMarkers = 3
	marked := 0

	markLast := func() {
		if n := len(apiMessages); n > 0 {
			blocks := apiMessages[n-1].Content
			// The last block that can carry a marker: thinking blocks cannot.
			for i := len(blocks) - 1; i >= 0; i-- {
				if blocks[i].Type == "thinking" || blocks[i].Type == "redacted_thinking" {
					continue
				}
				blocks[i].CacheControl = &CacheControl{Type: "ephemeral"}
				return
			}
		}
	}

	for _, msg := range messages {
		switch msg.Role {
		case "system":
			// Extract system messages — each becomes its own system block,
			// carrying the compile's cache breakpoint when marked. Cached
			// tokens don't count against the ITPM rate limit.
			if msg.Content != "" {
				block := TextBlockParam{Type: "text", Text: msg.Content}
				if msg.CacheBreakpoint && marked < maxMessageMarkers {
					block.CacheControl = &CacheControl{Type: "ephemeral"}
					marked++
				}
				systemBlocks = append(systemBlocks, block)
			}

		case "user":
			// Check if message has ContentBlocks (multi-modal content with images)
			if len(msg.ContentBlocks) > 0 {
				// Convert content blocks from agent format to Anthropic format
				var content []ContentBlock
				for _, block := range msg.ContentBlocks {
					switch block.Type {
					case "text":
						content = append(content, ContentBlock{
							Type: "text",
							Text: block.Text,
						})
					case "image":
						if block.Image != nil {
							content = append(content, ContentBlock{
								Type: "image",
								Source: &ImageSource{
									Type:      block.Image.Source.Type,
									MediaType: block.Image.Source.MediaType,
									Data:      block.Image.Source.Data,
									URL:       block.Image.Source.URL,
								},
							})
						}
					}
				}
				apiMessages = appendUserOrCoalesce(apiMessages, content)
			} else {
				// Fallback to plain text (backward compatible)
				apiMessages = appendUserOrCoalesce(apiMessages, []ContentBlock{
					{Type: "text", Text: msg.Content},
				})
			}

		case "assistant":
			var content []ContentBlock

			// Thinking replay: blocks ride back verbatim and FIRST (the
			// response order). Empty text stays valid — MarshalJSON keeps the
			// field present. A settled turn carries its blocks only while the
			// context before them is unchanged; the compile decides.
			for _, tb := range msg.ThinkingBlocks {
				if tb.Type == "redacted_thinking" {
					content = append(content, ContentBlock{Type: "redacted_thinking", Data: tb.Thinking})
					continue
				}
				content = append(content, ContentBlock{Type: "thinking", Thinking: tb.Thinking, Signature: tb.Signature})
			}

			// Add text content if present
			if msg.Content != "" {
				content = append(content, ContentBlock{
					Type: "text",
					Text: msg.Content,
				})
			}

			// Add tool calls if present (sanitize names for API compatibility)
			for _, tc := range msg.ToolCalls {
				input := tc.Input
				if input == nil {
					input = map[string]interface{}{} // Anthropic API requires non-null input for tool_use blocks
				}
				content = append(content, ContentBlock{
					Type:  "tool_use",
					ID:    tc.ID,
					Name:  llm.SanitizeToolName(tc.Name),
					Input: input,
				})
			}

			if len(content) > 0 {
				apiMessages = append(apiMessages, Message{
					Role:    "assistant",
					Content: content,
				})
			}

		case "tool":
			// Tool results — go under user role; coalesce with any adjacent
			// user message so we never emit two consecutive user wire messages
			// (Anthropic 400: "roles must alternate"). This also lets a
			// tool_result and a following text sidecar (e.g. manage_skills's
			// skill body) ride in one wire message with mixed content blocks.
			apiMessages = appendUserOrCoalesce(apiMessages, []ContentBlock{
				{
					Type:      "tool_result",
					ToolUseID: msg.ToolUseID,
					Content:   msg.Content,
				},
			})
		}

		// The message cache breakpoint: compile marks the last stable message
		// before any current-turn ephemeral content (HLD §5.2 step 8). Marking
		// anything later — e.g. the tip — buys cache writes that are never
		// read back, because ephemeral content re-renders next call.
		if msg.CacheBreakpoint && msg.Role != "system" && marked < maxMessageMarkers {
			markLast()
			marked++
		}
	}

	if len(systemBlocks) == 0 {
		return nil, apiMessages
	}
	return systemBlocks, apiMessages
}

// appendUserOrCoalesce appends content blocks to the last user message in the
// list when that last message is user-role; otherwise it appends a new user
// message. This is the sole path by which user-role wire messages are produced
// by the converter, so it guarantees the outgoing message list never contains
// two consecutive user-role messages — which Anthropic rejects with 400
// "roles must alternate". It also lets a tool_result and an immediately-
// following user-role text (e.g. the manage_skills skill-body sidecar) share
// a single wire user message with mixed content blocks — the Anthropic-native
// shape for a Skill-tool style load event.
func appendUserOrCoalesce(msgs []Message, blocks []ContentBlock) []Message {
	if len(blocks) == 0 {
		return msgs
	}
	if n := len(msgs); n > 0 && msgs[n-1].Role == "user" {
		msgs[n-1].Content = append(msgs[n-1].Content, blocks...)
		return msgs
	}
	return append(msgs, Message{Role: "user", Content: blocks})
}

// convertTools converts shuttle tools to Anthropic format.
// Tool names are sanitized to replace colons with underscores for provider compatibility.
// The last tool in the list is marked with cache_control: ephemeral so the entire tool
// list is cached. For Anthropic, cached tool tokens don't count against ITPM rate limits.
// convertTools converts tools to the Messages API wire format. Sanitized names
// are recorded in nameMap (sanitized → original) when it is non-nil so
// responses can be mapped back with llm.ReverseToolName.
func (c *Client) convertTools(ctx context.Context, tools []shuttle.Tool, nameMap map[string]string) ([]CacheableTool, error) {
	var apiTools []CacheableTool

	for _, tool := range tools {
		originalName := tool.Name()
		keywords, keep, err := c.schemaPolicy.Prepare(ctx, originalName, tool.InputSchema(), c.strictToolSchemas)
		if err != nil {
			return nil, err
		}
		if !keep {
			continue
		}
		sanitizedName := llm.SanitizeToolName(originalName)
		if nameMap != nil {
			nameMap[sanitizedName] = originalName
		}

		apiTool := CacheableTool{
			Name:        sanitizedName,
			Description: tool.Description(),
		}

		// Convert JSONSchema to Anthropic's input schema format
		if keywords != nil {
			schemaType, _ := keywords["type"].(string)
			properties := make(map[string]map[string]interface{})
			for name, property := range keywords["properties"].(map[string]interface{}) {
				properties[name], _ = property.(map[string]interface{})
			}
			required, _ := keywords["required"].([]string)
			apiTool.InputSchema = InputSchema{
				Type:       schemaType,
				Properties: properties,
				Required:   required,
				keywords:   keywords,
			}
		}

		apiTools = append(apiTools, apiTool)
	}

	// Mark the last tool with cache_control to cache the entire tool list.
	// Anthropic caches everything up to and including the marked breakpoint.
	if len(apiTools) > 0 {
		apiTools[len(apiTools)-1].CacheControl = &CacheControl{Type: "ephemeral"}
	}

	return apiTools, nil
}

// convertResponse converts Anthropic response to agent format.
func (c *Client) convertResponse(resp *MessagesResponse, nameMap map[string]string) *llmtypes.LLMResponse {
	oneHour, fiveMin := resp.Usage.cacheSplit()
	llmResp := &llmtypes.LLMResponse{
		StopReason: resp.StopReason,
		Usage: llmtypes.Usage{
			InputTokens:              resp.Usage.InputTokens,
			OutputTokens:             resp.Usage.OutputTokens,
			TotalTokens:              resp.Usage.InputTokens + resp.Usage.OutputTokens,
			CostUSD:                  c.calculateCost(resp.Usage.InputTokens, resp.Usage.OutputTokens, resp.Usage.CacheReadInputTokens, resp.Usage.CacheCreationInputTokens),
			CacheReadInputTokens:     resp.Usage.CacheReadInputTokens,
			CacheCreationInputTokens: resp.Usage.CacheCreationInputTokens,

			CacheCreation1hInputTokens: oneHour,
			CacheCreation5mInputTokens: fiveMin,
		},
		Metadata: map[string]interface{}{
			"model":       resp.Model,
			"stop_reason": resp.StopReason,
		},
	}

	// Extract content and tool calls
	for _, block := range resp.Content {
		switch block.Type {
		case "text":
			llmResp.Content += block.Text

		case "thinking":
			llmResp.ThinkingBlocks = append(llmResp.ThinkingBlocks, llmtypes.ThinkingBlock{
				Type: "thinking", Thinking: block.Thinking, Signature: block.Signature})
			llmResp.Thinking += block.Thinking

		case "redacted_thinking":
			llmResp.ThinkingBlocks = append(llmResp.ThinkingBlocks, llmtypes.ThinkingBlock{
				Type: "redacted_thinking", Thinking: block.Data})

		case "tool_use":
			llmResp.ToolCalls = append(llmResp.ToolCalls, llmtypes.ToolCall{
				ID:    block.ID,
				Name:  llm.ReverseToolName(nameMap, block.Name),
				Input: block.Input,
			})
		}
	}

	return llmResp
}

// pricingProvider is the catalog namespace the client prices under. A Client
// built without NewClient has no catalogProvider; it prices under the default
// namespace, as NewClient would set it.
func (c *Client) pricingProvider() string {
	if c.catalogProvider == "" {
		return DefaultCatalogProvider
	}
	return c.catalogProvider
}

// rates returns the per-million input/output rates for a prompt of
// promptTokens, and whether they are known rather than the Sonnet 4 rate used
// for an unrecognised model. The catalog (pkg/llm/catalog) is the source of
// truth: catalog.RequestPricing resolves the catalog (under the pricing
// provider, "anthropic" unless the client fronts a gateway such as Bedrock
// Mantle), then the Claude family fallback, and the published long-context
// card. The three Anthropic input buckets are additive; together they are the
// prompt.
func (c *Client) rates(promptTokens int) (inputPricePerM, outputPricePerM float64, known bool) {
	inputPricePerM, outputPricePerM, known = catalog.RequestPricing(c.pricingProvider(), c.model, promptTokens)
	if !known {
		inputPricePerM, outputPricePerM = 3.0, 15.0
	}
	return inputPricePerM, outputPricePerM, known
}

// markCost sets the cost provenance flags for a CostUSD computed from usage
// (see llm.MarkCostProvenance); it never changes CostUSD. A gateway-reported
// cost gets no flag, and neither does a response whose usage provenance is
// undeclared.
func (c *Client) markCost(u llmtypes.Usage, reportedCostUSD float64, prov llm.UsageProvenance, md map[string]interface{}) map[string]interface{} {
	if reportedCostUSD > 0 || !prov.Declared() {
		return md
	}
	rate := llm.CostRatePublished
	if _, _, known := c.rates(u.InputTokens + u.CacheReadInputTokens + u.CacheCreationInputTokens); !known {
		rate = llm.CostRateSubstitute
	}
	return llm.MarkCostProvenance(md, rate,
		prov.Missing(llm.UsageInput, llm.UsageOutput, llm.UsageCacheRead, llm.UsageCacheWrite))
}

// calculateCost estimates the cost in USD based on token usage.
// Pricing varies by model family. Cache pricing derives from input price:
// cache_write = 1.25x input, cache_read = catalog.ClaudeCacheReadMultiplier.
func (c *Client) calculateCost(inputTokens, outputTokens, cacheReadTokens, cacheCreationTokens int) float64 {
	provider := c.pricingProvider()
	inputPricePerM, outputPricePerM, _ := c.rates(inputTokens + cacheReadTokens + cacheCreationTokens)

	inputCost := float64(inputTokens) * inputPricePerM / 1_000_000
	outputCost := float64(outputTokens) * outputPricePerM / 1_000_000
	cacheWritePerM := inputPricePerM * catalog.ClaudeCacheWriteMultiplier
	cacheReadPerM := inputPricePerM * catalog.ClaudeCacheReadMultiplier(c.model)
	// A catalog that publishes cache rates (a gateway's /v1/models) wins over
	// the multipliers.
	if r, w := catalog.CacheRates(provider, c.model); r > 0 || w > 0 {
		if r > 0 {
			cacheReadPerM = r
		}
		if w > 0 {
			cacheWritePerM = w
		}
	}
	cacheWriteCost := float64(cacheCreationTokens) * cacheWritePerM / 1_000_000
	cacheReadCost := float64(cacheReadTokens) * cacheReadPerM / 1_000_000
	return inputCost + outputCost + cacheWriteCost + cacheReadCost
}

// ChatStream implements token-by-token streaming for Anthropic.
// This method uses Anthropic's Messages API with stream=true to stream tokens
// as they are generated. The tokenCallback is called for each token received.
func (c *Client) ChatStream(ctx context.Context, messages []llmtypes.Message,
	tools []shuttle.Tool, tokenCallback llmtypes.TokenCallback) (*llmtypes.LLMResponse, error) {

	// 1. Build request body (extract system messages and convert to Anthropic format)
	systemPrompt, apiMessages := c.convertMessages(messages)
	nameMap := make(map[string]string)
	apiTools, err := c.convertTools(ctx, tools, nameMap)
	if err != nil {
		return nil, err
	}

	req := &MessagesRequest{
		Model:        c.model,
		Messages:     apiMessages,
		MaxTokens:    c.maxTokens,
		Temperature:  c.temperatureParam(ctx),
		Thinking:     c.thinkingParam(ctx),
		OutputConfig: c.outputConfigParam(ctx),
		Stream:       true, // Enable streaming
	}

	// Add system prompt blocks if present (Anthropic Messages API requires separate system field)
	if len(systemPrompt) > 0 {
		req.System = systemPrompt
	}

	if len(apiTools) > 0 {
		req.Tools = apiTools
	}

	// Marshal request
	body, err := c.marshalRequest(req)
	if err != nil {
		return nil, err
	}

	// 2. Send request with rate limiting if enabled.
	// The lambda creates a fresh HTTP request on each attempt so the request body
	// can be re-read on a 429 retry. A 429 response is converted to an error so
	// the rate limiter's exponential-backoff retry logic fires automatically.
	buildStreamReq := func(ctx context.Context) (*http.Request, error) {
		r, err := http.NewRequestWithContext(ctx, "POST", c.endpoint, bytes.NewReader(body))
		if err != nil {
			return nil, fmt.Errorf("failed to create request: %w", err)
		}
		c.setRequestHeaders(r)
		return r, nil
	}
	var httpResp *http.Response
	if c.rateLimiter != nil {
		result, err := c.rateLimiter.Do(ctx, func(ctx context.Context) (interface{}, error) {
			req, err := buildStreamReq(ctx)
			if err != nil {
				return nil, err
			}
			resp, err := c.httpClient.Do(req)
			if err != nil {
				return nil, err
			}
			// Convert 429 to a retryable error so the rate limiter backs off and
			// retries, carrying the server-specified Retry-After so the limiter
			// waits at least that long.
			if resp.StatusCode == http.StatusTooManyRequests {
				respBody, _ := io.ReadAll(resp.Body)
				_ = resp.Body.Close()
				return nil, llm.NewThrottleError(
					fmt.Errorf("API error (status 429): %s", string(respBody)),
					llm.RetryAfterFromHeaders(resp.Header))
			}
			// 500/502/503/504/529 (overloaded): retried by the rate limiter
			// under the throttle budget; status known before any content
			// streams, so the re-send duplicates nothing.
			if llm.IsTransientStatus(resp.StatusCode) {
				respBody, _ := io.ReadAll(io.LimitReader(resp.Body, llm.MaxErrorBodyBytes))
				_ = resp.Body.Close()
				return nil, llm.NewTransientError(
					fmt.Errorf("API error (status %d): %s", resp.StatusCode, string(respBody)),
					resp.StatusCode, llm.RetryAfterFromHeaders(resp.Header))
			}
			return resp, nil
		})
		if err != nil {
			return nil, fmt.Errorf("HTTP request failed: %w", err)
		}
		httpResp = result.(*http.Response)
	} else {
		req, err := buildStreamReq(ctx)
		if err != nil {
			return nil, err
		}
		httpResp, err = c.httpClient.Do(req)
		if err != nil {
			return nil, fmt.Errorf("HTTP request failed: %w", err)
		}
	}
	defer func() { _ = httpResp.Body.Close() }()

	// Check status code before streaming
	if httpResp.StatusCode != http.StatusOK {
		respBody, _ := io.ReadAll(httpResp.Body)
		// Positive identification of the provider's context-too-long refusal
		// (HLD §5.2 step 12) — the only relief trigger.
		if llm.IsAnthropicContextTooLong(httpResp.StatusCode, respBody) {
			return nil, llm.WrapHTTPStatus(httpResp.StatusCode,
				fmt.Errorf("API error (status %d): %s: %w", httpResp.StatusCode, string(respBody), llm.ErrContextTooLong))
		}
		return nil, llm.WrapHTTPStatus(httpResp.StatusCode,
			fmt.Errorf("API error (status %d): %s", httpResp.StatusCode, string(respBody)))
	}

	// 3. Process Server-Sent Events (SSE) stream
	var contentBuffer strings.Builder
	usage := llmtypes.Usage{}
	// report collects, per usage counter, the value of the latest event that
	// carried its field. It is kept apart from usage, which follows the
	// client's own update rules (an event's output_tokens is always taken,
	// other counts only when non-zero) and the chunk-count fallback.
	report := llm.NewUsageReport(Usage{}.Provenance(), llmtypes.Usage{})
	var stopReason string
	tokenCount := 0
	var toolCalls []llmtypes.ToolCall
	toolInputBuffers := make(map[int]*strings.Builder)
	toolCallIndex := make(map[int]int)

	// Streaming thinking assembly: blocks open at content_block_start and
	// accumulate thinking_delta / signature_delta fragments by index.
	thinkBlocks := make(map[int]*llmtypes.ThinkingBlock)
	var thinkOrder []int

	var streamFacts llm.ResponseFacts
	scanner := bufio.NewScanner(httpResp.Body)
	// A gateway may coalesce a whole response (or an error echoing the request)
	// into one SSE line; the Scanner default 64KB line cap aborts the stream.
	// Grown on demand, so steady-state memory is unchanged.
	scanner.Buffer(make([]byte, 0, 64<<10), 8<<20)
	for scanner.Scan() {
		line := scanner.Text()

		// SSE format: "event: <event_type>" or "data: <json>"
		if strings.HasPrefix(line, "event:") {
			// Event type line, ignore for now
			continue
		}

		if strings.HasPrefix(line, "data:") {
			// Extract JSON data after "data: "
			jsonData := strings.TrimPrefix(line, "data: ")

			// Parse event
			var event StreamEvent
			if err := json.Unmarshal([]byte(jsonData), &event); err != nil {
				// Skip malformed events but continue processing
				continue
			}

			if c.inspector != nil {
				streamFacts.Merge(c.inspect(httpResp.Header, []byte(jsonData)))
			}

			// Handle different event types
			switch event.Type {
			case "error":
				// A failure after the stream started (Anthropic overloaded_error,
				// or an upstream fault behind a gateway). Without this case the
				// stream ended "successfully" with whatever had arrived.
				errType, errMsg := "", "stream error event"
				if event.Error != nil {
					errType, errMsg = event.Error.Type, event.Error.Message
				}
				return nil, llm.WrapHTTPStatus(llm.HTTPStatusForErrorType(errType),
					fmt.Errorf("API error mid-stream: %s (type: %s)", errMsg, errType))

			case "content_block_delta":
				if event.Delta == nil {
					continue
				}
				switch event.Delta.Type {
				case "thinking_delta":
					// Accumulated only — thinking never reaches the token callback.
					if blk, ok := thinkBlocks[event.Index]; ok {
						blk.Thinking += event.Delta.Thinking
					}
				case "signature_delta":
					if blk, ok := thinkBlocks[event.Index]; ok {
						blk.Signature += event.Delta.Signature
					}
				case "text_delta":
					if event.Delta.Text != "" {
						token := event.Delta.Text
						contentBuffer.WriteString(token)
						tokenCount++

						// Call token callback (non-blocking)
						if tokenCallback != nil {
							tokenCallback(token)
						}
					}
				case "input_json_delta":
					// Accumulate tool input JSON fragments. These never reach
					// tokenCallback (text only), so report them as activity.
					// The buffer is the only copy of the arguments: it is parsed
					// at content_block_stop, so a call truncated mid-argument
					// leaves ToolCall.Input empty instead of leaking a stray key.
					if buf, exists := toolInputBuffers[event.Index]; exists && event.Delta.PartialJSON != "" {
						buf.WriteString(event.Delta.PartialJSON)
						if idx, ok := toolCallIndex[event.Index]; ok && idx < len(toolCalls) {
							// Identity was set in content_block_start.
							llmtypes.NotifyToolInputProgress(ctx, llmtypes.ToolInputProgress{
								Index:      idx,
								ToolCallID: toolCalls[idx].ID,
								ToolName:   toolCalls[idx].Name,
								Bytes:      buf.Len(),
							})
						}
					}
					llmtypes.NotifyStreamActivity(ctx)
				}

			case "content_block_start":
				if event.ContentBlock != nil &&
					(event.ContentBlock.Type == "thinking" || event.ContentBlock.Type == "redacted_thinking") {
					blk := &llmtypes.ThinkingBlock{Type: event.ContentBlock.Type,
						Thinking: event.ContentBlock.Thinking, Signature: event.ContentBlock.Signature}
					if event.ContentBlock.Type == "redacted_thinking" {
						blk.Thinking = event.ContentBlock.Data
					}
					thinkBlocks[event.Index] = blk
					thinkOrder = append(thinkOrder, event.Index)
				}
				if event.ContentBlock != nil && event.ContentBlock.Type == "tool_use" {
					// Start tracking a new tool call. Anthropic sends the call's
					// id and name here, before any argument deltas.
					idx := len(toolCalls)
					toolCalls = append(toolCalls, llmtypes.ToolCall{
						ID:    event.ContentBlock.ID,
						Name:  llm.ReverseToolName(nameMap, event.ContentBlock.Name),
						Input: make(map[string]interface{}),
					})
					toolInputBuffers[event.Index] = &strings.Builder{}
					toolCallIndex[event.Index] = idx
				}

			case "content_block_stop":
				// Finalize tool input: parse accumulated JSON
				if buf, exists := toolInputBuffers[event.Index]; exists && buf.Len() > 0 {
					var input map[string]interface{}
					if err := json.Unmarshal([]byte(buf.String()), &input); err == nil {
						if idx, ok := toolCallIndex[event.Index]; ok && idx < len(toolCalls) {
							toolCalls[idx].Input = input
						}
					}
				}
				// Clean up buffers for this block
				delete(toolInputBuffers, event.Index)
				delete(toolCallIndex, event.Index)

			case "message_start":
				// Initial event: capture input tokens and cache token counts
				if event.Message != nil {
					// The output count is taken from message_delta and
					// message_stop, so its presence is too.
					report.Merge(event.Message.Usage.report("output_tokens"))
					usage.InputTokens = event.Message.Usage.InputTokens
					usage.CacheReadInputTokens = event.Message.Usage.CacheReadInputTokens
					usage.CacheCreationInputTokens = event.Message.Usage.CacheCreationInputTokens
					usage.CacheCreation1hInputTokens, usage.CacheCreation5mInputTokens = event.Message.Usage.cacheSplit()
				}

			case "message_delta":
				if event.Delta != nil && event.Delta.StopReason != "" {
					stopReason = event.Delta.StopReason
				}
				if event.Usage != nil {
					report.Merge(event.Usage.report())
					usage.OutputTokens = event.Usage.OutputTokens
					// message_delta usage is cumulative. A gateway (Vercel AI
					// Gateway) sends message_start with input_tokens 0 and the
					// real input count here; Anthropic repeats its own. Take
					// any non-zero figure.
					if event.Usage.InputTokens > 0 {
						usage.InputTokens = event.Usage.InputTokens
					}
					if event.Usage.CacheReadInputTokens > 0 {
						usage.CacheReadInputTokens = event.Usage.CacheReadInputTokens
					}
					if event.Usage.CacheCreationInputTokens > 0 {
						usage.CacheCreationInputTokens = event.Usage.CacheCreationInputTokens
					}
				}
				if pm := event.ProviderMetadata; pm != nil && pm.Anthropic != nil && pm.Anthropic.Usage != nil {
					u := pm.Anthropic.Usage
					report.Merge(u.report())
					if usage.InputTokens == 0 && u.InputTokens > 0 {
						usage.InputTokens = u.InputTokens
					}
					if usage.CacheReadInputTokens == 0 && u.CacheReadInputTokens > 0 {
						usage.CacheReadInputTokens = u.CacheReadInputTokens
					}
					if usage.CacheCreationInputTokens == 0 && u.CacheCreationInputTokens > 0 {
						usage.CacheCreationInputTokens = u.CacheCreationInputTokens
					}
				}

			case "message_stop":
				// Final event — usage may be updated here with cache tokens too
				if event.Usage != nil {
					report.Merge(event.Usage.report())
					if event.Usage.InputTokens > 0 {
						usage.InputTokens = event.Usage.InputTokens
					}
					if event.Usage.OutputTokens > 0 {
						usage.OutputTokens = event.Usage.OutputTokens
					}
					if event.Usage.CacheReadInputTokens > 0 {
						usage.CacheReadInputTokens = event.Usage.CacheReadInputTokens
					}
					if event.Usage.CacheCreationInputTokens > 0 {
						usage.CacheCreationInputTokens = event.Usage.CacheCreationInputTokens
					}
					if oneHour, fiveMin := event.Usage.cacheSplit(); oneHour+fiveMin > 0 {
						usage.CacheCreation1hInputTokens, usage.CacheCreation5mInputTokens = oneHour, fiveMin
					}
				}
			}

			// Check context cancellation
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			default:
			}
		}
	}

	if err := scanner.Err(); err != nil {
		if errors.Is(err, bufio.ErrTooLong) {
			return nil, fmt.Errorf("error reading stream: SSE line exceeded the 8MB cap: %w", err)
		}
		return nil, fmt.Errorf("error reading stream: %w", err)
	}

	// 4. Build final response
	if usage.OutputTokens == 0 {
		usage.OutputTokens = tokenCount
		// The chunk count is the client estimate, not a reported count; an
		// output count an earlier event reported keeps its value.
		report.MarkChunkCountFallback(tokenCount, llm.UsageOutput)
	}
	usage.TotalTokens = usage.InputTokens + usage.OutputTokens
	reportTotal(&report)
	usage.CostUSD = c.calculateCost(usage.InputTokens, usage.OutputTokens, usage.CacheReadInputTokens, usage.CacheCreationInputTokens)
	if streamFacts.CostUSD > 0 {
		usage.CostUSD = streamFacts.CostUSD
	}

	// Record token usage for rate limiter metrics
	if c.rateLimiter != nil {
		totalTokens := int64(usage.InputTokens + usage.OutputTokens)
		c.rateLimiter.RecordTokenUsage(totalTokens)
	}

	// Assemble streamed thinking in arrival order; plain text from the
	// non-redacted blocks feeds Thinking (display/persistence).
	var thinkingBlocks []llmtypes.ThinkingBlock
	thinkingText := ""
	for _, idx := range thinkOrder {
		blk := thinkBlocks[idx]
		thinkingBlocks = append(thinkingBlocks, *blk)
		if blk.Type != "redacted_thinking" {
			thinkingText += blk.Thinking
		}
	}

	return &llmtypes.LLMResponse{
		Content:        contentBuffer.String(),
		StopReason:     stopReason,
		Usage:          usage,
		ToolCalls:      toolCalls,
		Thinking:       thinkingText,
		ThinkingBlocks: thinkingBlocks,
		Metadata: c.markCost(usage, streamFacts.CostUSD, report.CostProvenance(usage), report.Apply(streamFacts.Apply(map[string]interface{}{
			"model":       c.model,
			"stop_reason": stopReason,
			"streaming":   true,
		}), usage)),
	}, nil
}

// callAPI makes the HTTP request to Anthropic's API.
func (c *Client) callAPI(ctx context.Context, req *MessagesRequest) (*MessagesResponse, llm.ResponseFacts, error) {
	var facts llm.ResponseFacts
	// Marshal request
	body, err := c.marshalRequest(req)
	if err != nil {
		return nil, facts, err
	}

	// Send request with rate limiting if enabled.
	// The lambda creates a fresh HTTP request on each attempt so the request body
	// can be re-read on a 429 retry. A 429 response is converted to an error so
	// the rate limiter's exponential-backoff retry logic fires automatically.
	buildAPIReq := func(ctx context.Context) (*http.Request, error) {
		r, err := http.NewRequestWithContext(ctx, "POST", c.endpoint, bytes.NewReader(body))
		if err != nil {
			return nil, fmt.Errorf("failed to create request: %w", err)
		}
		c.setRequestHeaders(r)
		return r, nil
	}
	var httpResp *http.Response
	if c.rateLimiter != nil {
		result, err := c.rateLimiter.Do(ctx, func(ctx context.Context) (interface{}, error) {
			req, err := buildAPIReq(ctx)
			if err != nil {
				return nil, err
			}
			resp, err := c.httpClient.Do(req)
			if err != nil {
				return nil, err
			}
			// Convert 429 to a retryable error so the rate limiter backs off and
			// retries, carrying the server-specified Retry-After so the limiter
			// waits at least that long.
			if resp.StatusCode == http.StatusTooManyRequests {
				respBody, _ := io.ReadAll(resp.Body)
				_ = resp.Body.Close()
				return nil, llm.NewThrottleError(
					fmt.Errorf("API error (status 429): %s", string(respBody)),
					llm.RetryAfterFromHeaders(resp.Header))
			}
			// 500/502/503/504/529 (overloaded): retried by the rate limiter
			// under the throttle budget; status known before any content
			// streams, so the re-send duplicates nothing.
			if llm.IsTransientStatus(resp.StatusCode) {
				respBody, _ := io.ReadAll(io.LimitReader(resp.Body, llm.MaxErrorBodyBytes))
				_ = resp.Body.Close()
				return nil, llm.NewTransientError(
					fmt.Errorf("API error (status %d): %s", resp.StatusCode, string(respBody)),
					resp.StatusCode, llm.RetryAfterFromHeaders(resp.Header))
			}
			return resp, nil
		})
		if err != nil {
			return nil, facts, fmt.Errorf("HTTP request failed: %w", err)
		}
		httpResp = result.(*http.Response)
	} else {
		req, err := buildAPIReq(ctx)
		if err != nil {
			return nil, facts, err
		}
		httpResp, err = c.httpClient.Do(req)
		if err != nil {
			return nil, facts, fmt.Errorf("HTTP request failed: %w", err)
		}
	}
	defer func() { _ = httpResp.Body.Close() }()

	// Read response
	respBody, err := io.ReadAll(httpResp.Body)
	if err != nil {
		return nil, facts, fmt.Errorf("failed to read response: %w", err)
	}

	// Check status code
	if httpResp.StatusCode != http.StatusOK {
		// Positive identification of the provider's context-too-long refusal
		// (HLD §5.2 step 12) — the only relief trigger.
		if llm.IsAnthropicContextTooLong(httpResp.StatusCode, respBody) {
			return nil, facts, llm.WrapHTTPStatus(httpResp.StatusCode,
				fmt.Errorf("API error (status %d): %s: %w", httpResp.StatusCode, string(respBody), llm.ErrContextTooLong))
		}
		return nil, facts, llm.WrapHTTPStatus(httpResp.StatusCode,
			fmt.Errorf("API error (status %d): %s", httpResp.StatusCode, string(respBody)))
	}

	// Parse response
	var resp MessagesResponse
	if err := json.Unmarshal(respBody, &resp); err != nil {
		return nil, facts, fmt.Errorf("failed to unmarshal response: %w", err)
	}

	return &resp, c.inspect(httpResp.Header, respBody), nil
}

// Ensure Client implements LLMProvider interface.
var _ llmtypes.LLMProvider = (*Client)(nil)

// Ensure Client implements StreamingLLMProvider interface.
var _ llmtypes.StreamingLLMProvider = (*Client)(nil)
