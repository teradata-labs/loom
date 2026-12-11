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
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"net"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/teradata-labs/loom/pkg/llm"
	"github.com/teradata-labs/loom/pkg/llm/catalog"
	llmtypes "github.com/teradata-labs/loom/pkg/llm/types"
	"github.com/teradata-labs/loom/pkg/shuttle"
	"go.uber.org/zap"
)

// Client implements the LLMProvider interface for OpenAI's API.
type Client struct {
	schemaPolicy           llm.ToolSchemaPolicy
	strictToolSchemas      bool
	apiKey                 string
	model                  string
	endpoint               string
	httpClient             *http.Client
	streamHTTPClient       *http.Client
	streamFirstByteTimeout time.Duration
	streamIdleTimeout      time.Duration
	maxTokens              int
	temperature            float64
	thinkingLevel          string // "", "none": off; any other value requests thinking on Claude models (adaptive or enabled+budget, per model)
	rateLimiter            *llm.RateLimiter
	extraHeaders           map[string]string // additional headers sent with every request
	// catalogProvider is the catalog namespace calculateCost prices under.
	// "openai" unless Config.CatalogProvider overrides it.
	catalogProvider string
	// singleLeadingSystem merges every system message into one leading message.
	singleLeadingSystem bool
	// extraBody holds Config.ExtraBody marshalled and validated; nil when none.
	// extraBodyErr is the validation error, returned by every call so a bad
	// configuration fails loudly instead of sending a request without it.
	extraBody    []byte
	extraBodyErr error
	// inspector reads gateway-reported cost and routing facts from responses.
	inspector llm.ResponseInspector
	// reportUnpriced: price an unknown model at 0 and flag it unpriced instead
	// of using the gpt-4o default rate.
	reportUnpriced bool
	// reasoningObject: send the gateway reasoning object instead of litellm
	// thinking, and parse/replay reasoning_details.
	reasoningObject bool
}

// DefaultCatalogProvider is the catalog namespace the client prices under
// when Config.CatalogProvider is empty.
const DefaultCatalogProvider = "openai"

// Config holds configuration for the OpenAI client.
type Config struct {
	StrictToolSchemas bool
	APIKey            string
	Model             string        // Default: gpt-4o
	Endpoint          string        // Default: https://api.openai.com/v1/chat/completions
	Timeout           time.Duration // Default: 60s
	// StreamFirstByteTimeout limits the wait for the first response-body bytes in
	// ChatStream. StreamIdleTimeout limits silence during subsequent network
	// reads. Non-positive values use DefaultOpenAIStreamFirstByteTimeout and
	// DefaultOpenAIStreamIdleTimeout.
	StreamFirstByteTimeout time.Duration
	StreamIdleTimeout      time.Duration
	MaxTokens              int     // Default: 4096
	Temperature            float64 // Default: 1.0
	// ThinkingLevel requests extended thinking ("", "none" = off; "low",
	// "medium", "high", "auto" = on). Only Claude-family models get it:
	// models that support adaptive thinking get {"type":"adaptive"}, older
	// ones get {"type":"enabled"} with a budget clamped below max_tokens.
	// Other models' requests are byte-identical to a client without it.
	ThinkingLevel     string
	RateLimiterConfig llm.RateLimiterConfig
	// ExtraHeaders are additional HTTP headers sent with every request.
	// Useful for proxy-specific metadata (e.g. LiteLLM user tracking tags).
	//
	// Headers are applied after Content-Type and Authorization, so a key
	// present in ExtraHeaders will override those standard headers if the
	// same name is used. Use with care when targeting proxies that require
	// a different auth scheme.
	ExtraHeaders map[string]string
	// CatalogProvider is the catalog namespace (the provider key passed to
	// catalog.LookupPricing) used to price responses. Default "openai".
	//
	// Set it when this client fronts an OpenAI-compatible gateway (LiteLLM,
	// vLLM, …) whose model ids are not OpenAI's: the embedder registers those
	// ids under its own provider key via catalog.Register, and this is how the
	// client is told to look there. Without it a gateway alias never matches
	// the "openai" namespace and is priced at the gpt-4o default below.
	CatalogProvider string
	// SingleLeadingSystem merges every system message into one leading system
	// message. Off by default: the request keeps system messages where the agent
	// put them. Turn it on for models whose chat template only allows a single
	// system message at the start (e.g. Qwen on vLLM, which answers 400 "System
	// message must be at the beginning"). Cache breakpoints are not emitted when
	// it is on, since the merge invalidates their message positions.
	SingleLeadingSystem bool
	// WrapTransport, when set, wraps both the blocking and the streaming HTTP
	// transports after the client has tuned them. It receives the transport to
	// wrap and returns the RoundTripper to use. Used to sign requests (AWS
	// SigV4 for Bedrock Mantle) and to inject test doubles.
	WrapTransport func(http.RoundTripper) http.RoundTripper
	// ExtraBody adds top-level members to every request body (gateway options
	// such as the Vercel AI Gateway's providerOptions). A key that names a
	// field of ChatCompletionRequest is rejected; check with ValidateExtraBody
	// before NewClient to fail at construction, otherwise every call returns
	// the validation error.
	ExtraBody llm.ExtraBody
	// ResponseInspector, when set, reads gateway-reported cost and routing
	// metadata from each response (whole body, or every SSE data payload). A
	// cost it reports wins over the x-litellm-response-cost header and over the
	// local estimate; its attributes are copied into LLMResponse.Metadata.
	ResponseInspector llm.ResponseInspector
	// ReportUnpriced prices a model that neither the gateway, the catalog nor
	// the built-in table knows at 0 and sets the llm.cost_unpriced metadata
	// flag, instead of estimating it at the gpt-4o rate. For gateways whose
	// catalog spans many vendors, where the gpt-4o guess is wrong more often
	// than not.
	ReportUnpriced bool
	// ReasoningObject selects the Vercel AI Gateway reasoning shape: thinking
	// is requested as "reasoning": {"enabled", "effort"} for Claude ids and
	// for ids the catalog marks is_reasoning, and reasoning_details are parsed
	// and replayed in-turn. Off by default; litellm requests are unchanged.
	ReasoningObject bool
}

// ValidateExtraBody reports whether extra can be sent by this client: no key
// may name a field the client writes itself, and every value must marshal.
func ValidateExtraBody(extra llm.ExtraBody) error {
	_, err := llm.ValidateExtraBody(extra, chatRequestFields)
	return err
}

// chatRequestFields are the top-level members ChatCompletionRequest can write.
var chatRequestFields = llm.JSONFieldNames(ChatCompletionRequest{})

// Default OpenAI configuration values.
// Can be overridden via environment variables:
//   - OPENAI_DEFAULT_MODEL / LOOM_LLM_OPENAI_MODEL
//   - OPENAI_API_ENDPOINT / LOOM_LLM_OPENAI_ENDPOINT
const (
	// DefaultOpenAIModel uses GPT-4.1 (latest general-purpose model as of 2025)
	DefaultOpenAIModel                  = "gpt-4.1"
	DefaultOpenAIEndpoint               = "https://api.openai.com/v1/chat/completions"
	DefaultOpenAITimeout                = 60 * time.Second
	DefaultOpenAIStreamFirstByteTimeout = 90 * time.Second
	DefaultOpenAIStreamIdleTimeout      = 60 * time.Second
	DefaultOpenAIMaxTokens              = 4096
	DefaultOpenAITemperature            = 1.0
)

// NewClient creates a new OpenAI client.
func NewClient(config Config) *Client {
	if config.Model == "" {
		// Check environment variable first, then use default
		if envModel := os.Getenv("OPENAI_DEFAULT_MODEL"); envModel != "" {
			config.Model = envModel
		} else if envModel := os.Getenv("LOOM_LLM_OPENAI_MODEL"); envModel != "" {
			config.Model = envModel
		} else {
			config.Model = DefaultOpenAIModel
		}
	}
	if config.Endpoint == "" {
		// Check environment variable first, then use default
		if envEndpoint := os.Getenv("OPENAI_API_ENDPOINT"); envEndpoint != "" {
			config.Endpoint = envEndpoint
		} else if envEndpoint := os.Getenv("LOOM_LLM_OPENAI_ENDPOINT"); envEndpoint != "" {
			config.Endpoint = envEndpoint
		} else {
			config.Endpoint = DefaultOpenAIEndpoint
		}
	}
	if config.Timeout == 0 {
		config.Timeout = DefaultOpenAITimeout
	}
	if config.StreamFirstByteTimeout <= 0 {
		config.StreamFirstByteTimeout = DefaultOpenAIStreamFirstByteTimeout
	}
	if config.StreamIdleTimeout <= 0 {
		config.StreamIdleTimeout = DefaultOpenAIStreamIdleTimeout
	}
	if config.MaxTokens == 0 {
		config.MaxTokens = DefaultOpenAIMaxTokens
	}
	if config.Temperature == 0 {
		config.Temperature = DefaultOpenAITemperature
	}
	if config.CatalogProvider == "" {
		config.CatalogProvider = DefaultCatalogProvider
	}
	httpTransport := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           (&net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		ForceAttemptHTTP2:     true,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: config.Timeout,
		ExpectContinueTimeout: 1 * time.Second,
		MaxIdleConns:          100,
		// Use a short idle-connection timeout so the pool doesn't
		// hand out stale connections that the LLM proxy has already
		// closed on its side (which causes EOF errors).
		IdleConnTimeout:     30 * time.Second,
		MaxIdleConnsPerHost: 5,
	}
	httpClient := &http.Client{
		Timeout:   config.Timeout,
		Transport: httpTransport,
	}
	streamTransport := httpTransport.Clone()
	streamTransport.ResponseHeaderTimeout = config.StreamFirstByteTimeout
	streamHTTPClient := *httpClient
	streamHTTPClient.Timeout = 0
	streamHTTPClient.Transport = streamTransport
	if config.WrapTransport != nil {
		httpClient.Transport = config.WrapTransport(httpTransport)
		streamHTTPClient.Transport = config.WrapTransport(streamTransport)
	}

	// Initialize rate limiter if enabled — keyed by credential+endpoint+model
	// so clients with independent quotas do not throttle each other.
	var rateLimiter *llm.RateLimiter
	if config.RateLimiterConfig.Enabled {
		scope := "openai|" + llm.CredentialScope(config.APIKey) + "|" + config.Endpoint + "|" + config.Model
		rateLimiter = llm.SharedRateLimiter(scope, config.RateLimiterConfig)
	}

	extraBody, extraBodyErr := llm.ValidateExtraBody(config.ExtraBody, chatRequestFields)
	if extraBodyErr != nil {
		zap.L().Error("openai: invalid ExtraBody; every request from this client will fail",
			zap.String("endpoint", config.Endpoint), zap.Error(extraBodyErr))
	}

	return &Client{
		strictToolSchemas:      config.StrictToolSchemas,
		apiKey:                 config.APIKey,
		model:                  config.Model,
		endpoint:               config.Endpoint,
		streamFirstByteTimeout: config.StreamFirstByteTimeout,
		streamIdleTimeout:      config.StreamIdleTimeout,
		maxTokens:              config.MaxTokens,
		temperature:            config.Temperature,
		thinkingLevel:          config.ThinkingLevel,
		rateLimiter:            rateLimiter,
		extraHeaders:           copyHeaders(config.ExtraHeaders),
		catalogProvider:        config.CatalogProvider,
		singleLeadingSystem:    config.SingleLeadingSystem,
		httpClient:             httpClient,
		streamHTTPClient:       &streamHTTPClient,
		extraBody:              extraBody,
		extraBodyErr:           extraBodyErr,
		inspector:              config.ResponseInspector,
		reportUnpriced:         config.ReportUnpriced,
		reasoningObject:        config.ReasoningObject,
	}
}

// marshalRequest encodes req and appends Config.ExtraBody.
func (c *Client) marshalRequest(req *ChatCompletionRequest) ([]byte, error) {
	if c.extraBodyErr != nil {
		return nil, fmt.Errorf("openai: %w", c.extraBodyErr)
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

// reportedCost picks the gateway's cost for a call: the inspector's figure,
// else litellm's header. 0 means "not reported; estimate it".
func reportedCost(facts llm.ResponseFacts, h http.Header) float64 {
	if facts.CostUSD > 0 {
		return facts.CostUSD
	}
	return parseProviderCost(h)
}

// finishCost applies the unpriced rule to a response: when nothing reported a
// cost and no rate is known for the model, a ReportUnpriced client flags the
// call unpriced and, instead of the gpt-4o guess, estimates it at the median
// rate of the same creator's catalog models (catalog.CreatorMedianPricing),
// marking the usage CostEstimated. With no priced catalog model at all, the
// cost is 0 and only the unpriced flag is set. It returns the metadata map,
// possibly allocated.
func (c *Client) finishCost(usage *llmtypes.Usage, providerCostUSD float64, md map[string]interface{}) map[string]interface{} {
	if !c.reportUnpriced || providerCostUSD > 0 || c.isPriced(usage) {
		return md
	}
	if md == nil {
		md = make(map[string]interface{}, 2)
	}
	md[llm.MetadataCostUnpriced] = true
	usage.CostUSD = 0
	inPerM, outPerM, ok := catalog.CreatorMedianPricing(c.catalogProvider, c.model)
	if !ok {
		return md
	}
	// OpenAI-convention usage: InputTokens excludes cached tokens. Cache reads
	// and writes bill at the OpenAI card's multipliers of the estimated rate.
	usage.CostUSD = (float64(usage.InputTokens)*inPerM +
		float64(usage.CacheReadInputTokens)*inPerM*openAICacheReadMultiplier +
		float64(usage.CacheCreationInputTokens)*inPerM*openAICacheWriteMultiplier +
		float64(usage.OutputTokens)*outPerM) / 1_000_000
	usage.CostEstimated = true
	md[llm.MetadataCostEstimated] = true
	return md
}

// markCost sets the cost provenance flags for a CostUSD this client computed
// from usage (see llm.MarkCostProvenance). It runs after finishCost and never
// changes CostUSD. A gateway-reported cost is not computed from usage and gets
// no flag; neither does a response whose usage provenance is undeclared.
func (c *Client) markCost(usage *llmtypes.Usage, providerCostUSD float64, prov llm.UsageProvenance, md map[string]interface{}) map[string]interface{} {
	if providerCostUSD > 0 || !prov.Declared() {
		return md
	}
	rate := llm.CostRatePublished
	if !c.isPriced(usage) {
		// The gpt-4o guess, or (ReportUnpriced) the creator median estimate
		// finishCost applied; with no median, finishCost left the cost at 0.
		rate = llm.CostRateSubstitute
		if c.reportUnpriced && !usage.CostEstimated {
			rate = llm.CostRateNone
		}
	}
	return llm.MarkCostProvenance(md, rate,
		prov.Missing(llm.UsageInput, llm.UsageOutput, llm.UsageCacheRead, llm.UsageCacheWrite))
}

// isPriced reports whether calculateCost has a real rate for this model at
// this prompt length (catalog, Claude family, or the built-in table).
func (c *Client) isPriced(usage *llmtypes.Usage) bool {
	prompt := usage.InputTokens + usage.CacheReadInputTokens + usage.CacheCreationInputTokens
	_, _, known := c.rates(prompt)
	return known
}

// copyHeaders returns a shallow copy of m, or nil when m is nil/empty.
// Prevents callers from racing with the client after construction.
func copyHeaders(m map[string]string) map[string]string {
	if len(m) == 0 {
		return nil
	}
	cp := make(map[string]string, len(m))
	for k, v := range m {
		cp[k] = v
	}
	return cp
}

// isRetryableTransportError reports whether an HTTP transport error is transient
// and safe to retry (stale keep-alive connection recycled by the server).
//
// Single-retry only: a second attempt on EOF/reset is a best-effort recovery
// for stale keep-alive connections. Go surfaces these errors both before and
// after the server processes the request, so a retry may cause the completion
// to execute twice. Callers must not rely on exactly-once semantics.
func isRetryableTransportError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	return errors.Is(err, syscall.ECONNRESET) || errors.Is(err, net.ErrClosed)
}

func (c *Client) sendRequest(ctx context.Context, body []byte) (*http.Response, error) {
	return c.sendRequestWithClient(ctx, body, c.httpClient, 0, 0)
}

func (c *Client) streamingHTTPClient() *http.Client {
	return c.streamHTTPClient
}

func (c *Client) sendStreamingRequest(ctx context.Context, body []byte) (*http.Response, error) {
	return c.sendRequestWithClient(
		ctx,
		body,
		c.streamingHTTPClient(),
		c.streamFirstByteTimeout,
		c.streamIdleTimeout,
	)
}

func (c *Client) sendRequestWithClient(
	ctx context.Context,
	body []byte,
	httpClient *http.Client,
	streamFirstByteTimeout time.Duration,
	streamIdleTimeout time.Duration,
) (*http.Response, error) {
	newReq := func(ctx context.Context) (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(body))
		if err != nil {
			return nil, fmt.Errorf("failed to create request: %w", err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+c.apiKey)
		for key, value := range c.extraHeaders {
			req.Header.Set(key, value)
		}
		return req, nil
	}

	if c.rateLimiter != nil {
		// Each retry re-enters the limiter so every outbound attempt is paced.
		for attempt := 1; attempt <= 2; attempt++ {
			result, err := c.rateLimiter.Do(ctx, func(ctx context.Context) (interface{}, error) {
				req, err := newReq(ctx)
				if err != nil {
					return nil, err
				}
				resp, err := sendHTTPRequest(httpClient, req, streamFirstByteTimeout, streamIdleTimeout)
				if err != nil {
					return nil, err
				}
				if resp.StatusCode == http.StatusTooManyRequests {
					retryAfter := llm.RetryAfterFromHeaders(resp.Header)
					respBody, _ := io.ReadAll(resp.Body)
					_ = resp.Body.Close()
					return nil, llm.NewThrottleError(
						fmt.Errorf("API error (status 429): %s", string(respBody)),
						retryAfter)
				}
				// 500/502/503/504/529: retried by the rate limiter under the
				// throttle budget; status known before any content streams.
				if llm.IsTransientStatus(resp.StatusCode) {
					retryAfter := llm.RetryAfterFromHeaders(resp.Header)
					respBody, _ := io.ReadAll(io.LimitReader(resp.Body, llm.MaxErrorBodyBytes))
					_ = resp.Body.Close()
					return nil, llm.NewTransientError(
						fmt.Errorf("API error (status %d): %s", resp.StatusCode, string(respBody)),
						resp.StatusCode, retryAfter)
				}
				return resp, nil
			})
			if err == nil {
				return result.(*http.Response), nil
			}
			if attempt == 2 || !isRetryableTransportError(err) {
				return nil, err
			}
		}
		return nil, fmt.Errorf("HTTP request failed")
	}

	// Without rate limiter: single retry on transient transport errors only.
	for attempt := 1; attempt <= 2; attempt++ {
		req, err := newReq(ctx)
		if err != nil {
			return nil, err
		}
		resp, doErr := sendHTTPRequest(httpClient, req, streamFirstByteTimeout, streamIdleTimeout)
		if doErr == nil {
			return resp, nil
		}
		if attempt == 2 || !isRetryableTransportError(doErr) {
			return nil, fmt.Errorf("HTTP request failed: %w", doErr)
		}
	}
	return nil, fmt.Errorf("HTTP request failed")
}

func sendHTTPRequest(
	httpClient *http.Client,
	req *http.Request,
	streamFirstByteTimeout time.Duration,
	streamIdleTimeout time.Duration,
) (*http.Response, error) {
	var cancelStream context.CancelFunc
	if streamFirstByteTimeout > 0 || streamIdleTimeout > 0 {
		streamCtx, cancel := context.WithCancel(req.Context())
		cancelStream = cancel
		req = req.Clone(streamCtx)
	}
	startedAt := time.Now()
	resp, err := httpClient.Do(req)
	if err != nil && cancelStream != nil {
		cancelStream()
	}
	if err == nil && (streamFirstByteTimeout > 0 || streamIdleTimeout > 0) {
		firstByteWait := streamFirstByteTimeout
		if firstByteWait > 0 {
			firstByteWait -= time.Since(startedAt)
			if firstByteWait <= 0 {
				cancelStream()
				_ = resp.Body.Close()
				return nil, streamIdleTimeoutError{phase: "first-byte", timeout: streamFirstByteTimeout}
			}
		}
		resp.Body = newStreamReadTimeoutReadCloser(
			resp.Body,
			firstByteWait,
			streamFirstByteTimeout,
			streamIdleTimeout,
			cancelStream,
		)
	}
	return resp, err
}

// Name returns the provider name.
func (c *Client) Name() string {
	return "openai"
}

// Model returns the model identifier.
func (c *Client) Model() string {
	return c.model
}

// MaxTokens returns the max_tokens this client sends on each request
// (types.MaxTokensReporter). The agent reads it to fit a step in flight
// against the prompt the provider accepts.
func (c *Client) MaxTokens() int { return c.maxTokens }

// Chat sends a conversation to OpenAI and returns the response.
func (c *Client) Chat(ctx context.Context, messages []llmtypes.Message, tools []shuttle.Tool) (*llmtypes.LLMResponse, error) {
	// Convert messages to OpenAI format
	apiMessages := c.convertMessages(messages)

	// Convert tools to OpenAI format with name sanitization. The sanitized →
	// original map is per request: clients are shared across sessions (the
	// server's provider pool), so it must never live on the Client.
	nameMap := make(map[string]string)
	apiTools, err := c.convertTools(ctx, tools, nameMap)
	if err != nil {
		return nil, err
	}

	// Build request
	req := &ChatCompletionRequest{
		Model:       c.model,
		Messages:    apiMessages,
		Temperature: c.temperatureParam(ctx),
		Thinking:    c.thinkingParam(ctx),
		Reasoning:   c.reasoningParam(ctx),
	}
	if c.usesMaxCompletionTokens() {
		req.MaxCompletionTokens = c.maxTokens
	} else {
		req.MaxTokens = c.maxTokens
	}

	if len(apiTools) > 0 {
		req.Tools = apiTools
		req.ToolChoice = "auto"
	}

	// Call API
	resp, hdr, facts, err := c.callAPI(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("API call failed: %w", err)
	}

	// Convert response. The gateway's own cost (cache-aware) wins when present.
	cost := reportedCost(facts, hdr)
	out := c.convertResponse(resp, cost, nameMap)
	out.Metadata = facts.Apply(out.Metadata)
	prov := resp.UsageProvenance()
	out.Metadata = prov.Apply(out.Metadata)
	out.Metadata = c.finishCost(&out.Usage, cost, out.Metadata)
	out.Metadata = c.markCost(&out.Usage, cost, prov, out.Metadata)
	return out, nil
}

// convertMessages converts agent messages to OpenAI format.
func (c *Client) convertMessages(messages []llmtypes.Message) []ChatMessage {
	var apiMessages []ChatMessage
	srcToEmitted := make(map[int]int)
	validToolCallIDs := make(map[string]struct{})
	var newestTurn int64
	for _, msg := range messages {
		if msg.Turn > newestTurn {
			newestTurn = msg.Turn
		}
		if msg.Role != "assistant" {
			continue
		}
		for _, toolCall := range msg.ToolCalls {
			if toolCall.ID != "" && llm.SanitizeToolName(toolCall.Name) != "" {
				validToolCallIDs[toolCall.ID] = struct{}{}
			}
		}
	}

	for i, msg := range messages {
		switch msg.Role {
		case "system":
			// System messages always use plain text
			srcToEmitted[i] = len(apiMessages)
			apiMessages = append(apiMessages, ChatMessage{
				Role:    msg.Role,
				Content: msg.Content,
			})

		case "user":
			// Check if message has ContentBlocks (multi-modal content with images)
			if len(msg.ContentBlocks) > 0 {
				// Build content array for multi-modal message
				var content []map[string]interface{}
				for _, block := range msg.ContentBlocks {
					switch block.Type {
					case "text":
						content = append(content, map[string]interface{}{
							"type": "text",
							"text": block.Text,
						})
					case "image":
						if block.Image != nil {
							// OpenAI expects images as data URLs or direct URLs
							var imageURL string
							if block.Image.Source.Type == "base64" {
								// Convert base64 to data URL
								imageURL = fmt.Sprintf("data:%s;base64,%s",
									block.Image.Source.MediaType,
									block.Image.Source.Data)
							} else {
								// Direct URL
								imageURL = block.Image.Source.URL
							}
							content = append(content, map[string]interface{}{
								"type": "image_url",
								"image_url": map[string]interface{}{
									"url": imageURL,
								},
							})
						}
					}
				}
				srcToEmitted[i] = len(apiMessages)
				apiMessages = append(apiMessages, ChatMessage{
					Role:    "user",
					Content: content,
				})
			} else {
				// Fallback to plain text (backward compatible)
				srcToEmitted[i] = len(apiMessages)
				apiMessages = append(apiMessages, ChatMessage{
					Role:    msg.Role,
					Content: msg.Content,
				})
			}

		case "assistant":
			apiMsg := ChatMessage{
				Role: "assistant",
			}

			// Add text content if present
			if msg.Content != "" {
				apiMsg.Content = msg.Content
			}

			// Add tool calls if present
			if len(msg.ToolCalls) > 0 {
				var toolCalls []ToolCall
				for _, tc := range msg.ToolCalls {
					// Skip tool calls with empty id or sanitized name — sending
					// these to Bedrock causes a 400 validation error.
					sanitized := llm.SanitizeToolName(tc.Name)
					if tc.ID == "" || sanitized == "" {
						continue
					}
					// Marshal input to JSON string.
					// Guard against nil Input — json.Marshal(nil) returns "null"
					// (no error), which LiteLLM forwards to Vertex AI as a non-dict
					// tool_use.input, causing a 400 "Input should be a valid dictionary".
					argsJSON, err := json.Marshal(tc.Input)
					if err != nil || string(argsJSON) == "null" {
						// Fallback to empty object
						argsJSON = []byte("{}")
					}

					toolCalls = append(toolCalls, ToolCall{
						ID:   tc.ID,
						Type: "function",
						Function: FunctionCall{
							Name:      sanitized,
							Arguments: string(argsJSON),
						},
					})
				}
				if len(toolCalls) > 0 {
					apiMsg.ToolCalls = toolCalls
				}
			}

			// In-turn thinking replay: blocks ride back verbatim so the
			// provider's signatures survive the round-trip. Settled turns
			// (Turn below the newest) can arrive with their blocks, for
			// providers that keep earlier turns' thinking; reasoning APIs
			// behind this client may reject earlier turns' reasoning, so
			// they are not sent. A block that is still text-empty (capture
			// should have completed it) is dropped rather than replayed:
			// Anthropic 400s on a thinking block with no thinking field,
			// while a missing block is tolerated (probed).
			if len(msg.ThinkingBlocks) > 0 && msg.Turn >= newestTurn {
				var wire []WireThinkingBlock
				var details []WireReasoningDetail
				for _, b := range msg.ThinkingBlocks {
					if b.Thinking == "" && b.Type != "redacted_thinking" {
						continue
					}
					if isReasoningDetail(b.Type) {
						// reasoning_details go back only on the gateway shape;
						// a litellm endpoint would not know the block type.
						if c.reasoningObject {
							details = append(details, blockToDetail(b, len(details)))
						}
						continue
					}
					wire = append(wire, WireThinkingBlock{Type: b.Type, Thinking: b.Thinking, Signature: b.Signature})
				}
				apiMsg.ThinkingBlocks = wire
				apiMsg.ReasoningDetails = details
			}

			if apiMsg.Content == nil && len(apiMsg.ToolCalls) == 0 {
				continue
			}
			srcToEmitted[i] = len(apiMessages)
			apiMessages = append(apiMessages, apiMsg)

		case "tool":
			if _, ok := validToolCallIDs[msg.ToolUseID]; !ok {
				continue
			}
			// Tool results as tool role message
			srcToEmitted[i] = len(apiMessages)
			apiMessages = append(apiMessages, ChatMessage{
				Role:       "tool",
				Content:    msg.Content,
				ToolCallID: msg.ToolUseID,
			})
		}
	}

	// Prompt-cache breakpoints: the compile marks the "perfect place" (ROM,
	// summary, last message before any current-turn offload stub). Each maps 1:1
	// to an apiMessage; convert its content to the block form litellm forwards to
	// Anthropic as cache_control. Anthropic allows at most 4 breakpoints; the
	// compile marks at most three (+ the tool list), so we stay within budget.
	// Emitted only for Anthropic-backed models: cache_control is Anthropic's
	// field, and a strict OpenAI-native endpoint may reject the foreign key or
	// the string→block content reshaping that carries it.
	if c.singleLeadingSystem {
		return mergeSystemMessages(apiMessages)
	}

	if c.emitsCacheControl() {
		for i, msg := range messages {
			if emittedIdx, ok := srcToEmitted[i]; ok && msg.CacheBreakpoint {
				apiMessages[emittedIdx].Content = withCacheControl(apiMessages[emittedIdx].Content)
			}
		}
	}

	return apiMessages
}

// mergeSystemMessages joins every system message, in order, into one leading
// system message. Qwen's chat template raises "System message must be at the
// beginning" for any system message that is not the first message, including a
// second consecutive one.
func mergeSystemMessages(msgs []ChatMessage) []ChatMessage {
	var systemTexts []string
	rest := make([]ChatMessage, 0, len(msgs))
	for _, m := range msgs {
		if m.Role != "system" {
			rest = append(rest, m)
			continue
		}
		if text, ok := m.Content.(string); ok && text != "" {
			systemTexts = append(systemTexts, text)
		}
	}
	if len(systemTexts) == 0 {
		return rest
	}
	return append([]ChatMessage{{Role: "system", Content: strings.Join(systemTexts, "\n\n")}}, rest...)
}

// ThinkingOffWhenSuppressed reports whether a request marked by
// llm.ContextSuppressThinking goes out with thinking off
// (types.ThinkingSuppressionReporter). The agent asks it before it records a
// marked send. The answer comes from thinkingParam and reasoningParam, the
// builders of the request's thinking field and reasoning object
// (llm.SuppressionTurnsThinkingOff): true only when the unmarked request
// carries enabled+budget thinking or the reasoning object and the mark
// removes it. Only a Claude-family model that does not take adaptive
// thinking gets that: the thinking field on the litellm path, the reasoning
// object on the Vercel AI Gateway Chat surface.
func (c *Client) ThinkingOffWhenSuppressed() bool {
	return llm.SuppressionTurnsThinkingOff(c.thinkingForm)
}

// ThinkingForm returns the thinking form an unmarked request carries
// (types.ThinkingSuppressionReporter), read from thinkingParam and
// reasoningParam. The agent records it on the llm.thinking_suppressed event.
func (c *Client) ThinkingForm() string {
	return c.thinkingForm(context.Background())
}

// thinkingForm names what a request built with ctx carries to make the model
// think (types.ThinkingForm*): the thinking field that thinkingParam builds,
// or the reasoning object that reasoningParam builds. A client sends at most
// one of the two (Config.ReasoningObject selects which builder can answer).
// ThinkingOffWhenSuppressed and ThinkingForm call it.
func (c *Client) thinkingForm(ctx context.Context) string {
	switch t := c.thinkingParam(ctx); {
	case t != nil && t["type"] == "adaptive":
		return llmtypes.ThinkingFormAdaptive
	case t != nil:
		return llmtypes.ThinkingFormBudget
	case c.reasoningParam(ctx) != nil:
		return llmtypes.ThinkingFormReasoning
	default:
		return llmtypes.ThinkingFormNone
	}
}

// emitsCacheControl reports whether the configured model is Anthropic-backed —
// the only upstream that consumes cache_control. The OpenAI-shaped client
// fronts many gateways (LiteLLM, Mistral, HuggingFace); only requests routed
// to a claude model benefit from the marker, and only those get it.
func (c *Client) emitsCacheControl() bool {
	return strings.Contains(strings.ToLower(c.model), "claude")
}

// completeThinkingBlocks pairs relocated thinking text back into blocks that
// arrived signature-only — the gateway's split shape puts the text in
// reasoning_content and ships a block skeleton carrying only the signature.
// Anthropic requires the thinking field on replay (400 without it), and the
// signature verifies against exactly this text, so reattaching it re-forms
// the original signed block. A block that carried its own text keeps it; the
// fill applies only when no non-redacted block carried any.
func completeThinkingBlocks(blocks []llmtypes.ThinkingBlock, text string) {
	if text == "" {
		return
	}
	for i := range blocks {
		if blocks[i].Type != "redacted_thinking" && blocks[i].Thinking != "" {
			return
		}
	}
	for i := range blocks {
		if blocks[i].Type != "redacted_thinking" {
			blocks[i].Thinking = text
			return
		}
	}
}

// thinkingParam returns the request's thinking field, or nil (omitted on the
// wire) when thinking is off or the model is not Claude-family — the same gate
// as cache_control, kept one predicate on purpose.
//
// The form follows the model, from the shared list: adaptive where the model
// takes it, enabled with a budget below max_tokens otherwise. A model that
// takes only one shape rejects the other outright — adaptive on sonnet-4-5
// answers "adaptive thinking is not supported on this model", and enabled on
// a 5-family model answers that enabled is not supported — so the gateway
// path cannot send one shape for every Claude id.
func (c *Client) thinkingParam(ctx context.Context) map[string]interface{} {
	if c.reasoningObject || c.thinkingLevel == "" || c.thinkingLevel == "none" || !c.emitsCacheControl() {
		return nil
	}
	if llm.IsAdaptiveThinkingModel(c.model) {
		return map[string]interface{}{"type": "adaptive"}
	}
	// Suppression applies to this form alone: the thinking-block requirement
	// belongs to it, and a rebuilt tool_use row is what cannot satisfy it.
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
	if c.maxTokens > 0 && budget >= c.maxTokens {
		budget = c.maxTokens - 1024
		if budget < 1024 {
			return nil
		}
	}
	return map[string]interface{}{"type": "enabled", "budget_tokens": budget}
}

// temperatureParam returns the request temperature, or 1 when thinking rides.
// The gateway forwards these requests to Anthropic, which rejects any
// temperature other than 1 alongside thinking — a configured 0.2 would fail
// every request at any level above off. The enabled form's budget is clamped
// in thinkingParam, so no clamp is needed here.
func (c *Client) temperatureParam(ctx context.Context) float64 {
	if c.thinkingParam(ctx) != nil {
		return 1.0
	}
	// The same Anthropic rule holds when the reasoning object carries a
	// Claude request through the gateway.
	if c.emitsCacheControl() && c.reasoningParam(ctx) != nil {
		return 1.0
	}
	return c.temperature
}

// withCacheControl rewrites a message's content into the block form carrying a
// cache_control marker on its last block. A plain string becomes a single text
// block; an existing block list gets the marker appended to its last block.
func withCacheControl(content interface{}) interface{} {
	cc := map[string]interface{}{"type": "ephemeral"}
	switch v := content.(type) {
	case string:
		if v == "" {
			return content
		}
		return []map[string]interface{}{{"type": "text", "text": v, "cache_control": cc}}
	case []map[string]interface{}:
		if len(v) > 0 {
			v[len(v)-1]["cache_control"] = cc
		}
		return v
	default:
		return content
	}
}

// convertTools converts shuttle tools to OpenAI format.
// Tool names are sanitized to replace colons (MCP namespace separator)
// with underscores for provider compatibility.
// convertTools converts tools to the OpenAI wire format. Sanitized names are
// recorded in nameMap (sanitized → original) when it is non-nil so responses
// can be mapped back with llm.ReverseToolName.
func (c *Client) convertTools(ctx context.Context, tools []shuttle.Tool, nameMap map[string]string) ([]Tool, error) {
	var apiTools []Tool

	for _, tool := range tools {
		originalName := tool.Name()
		parameters, keep, err := c.schemaPolicy.Prepare(ctx, originalName, tool.InputSchema(), c.strictToolSchemas, "enum", "not")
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

		apiTool := Tool{
			Type: "function",
			Function: FunctionDef{
				Name:        sanitizedName,
				Description: tool.Description(),
			},
		}

		// Convert JSONSchema to OpenAI's parameters format
		apiTool.Function.Parameters = parameters

		apiTools = append(apiTools, apiTool)
	}

	return apiTools, nil
}

// convertResponse converts OpenAI response to agent format.
func (c *Client) convertResponse(resp *ChatCompletionResponse, providerCostUSD float64, nameMap map[string]string) *llmtypes.LLMResponse {
	finishReason := ""
	if len(resp.Choices) > 0 {
		finishReason = resp.Choices[0].FinishReason
	}
	llmResp := &llmtypes.LLMResponse{
		Usage: llmtypes.Usage{
			InputTokens:              resp.Usage.UncachedPromptTokens(),
			OutputTokens:             resp.Usage.CompletionTokens,
			TotalTokens:              resp.Usage.UncachedTotalTokens(),
			CacheReadInputTokens:     resp.Usage.CacheRead(),
			CacheCreationInputTokens: resp.Usage.CacheCreationInputTokens,
			RateLimitTokens:          resp.Usage.MeteredTokens(),
			CostUSD: costOrEstimate(providerCostUSD, func() float64 {
				return c.calculateCost(resp.Usage.PromptTokens, resp.Usage.CompletionTokens,
					resp.Usage.CacheRead(), resp.Usage.CacheCreationInputTokens)
			}),
		},
		Metadata: map[string]interface{}{
			"model":         resp.Model,
			"finish_reason": finishReason,
		},
	}

	// Prompt-cache measurement: one line per call so a run's hit rate is legible
	// in the logs (cache_read>0 means the provider served a cached prefix).
	zap.L().Info("prompt cache usage",
		zap.Int("prompt_tokens", resp.Usage.PromptTokens),
		zap.Int("cache_read", resp.Usage.CacheRead()),
		zap.Int("cache_creation", resp.Usage.CacheCreationInputTokens))

	if len(resp.Choices) > 0 {
		choice := resp.Choices[0]

		// Map finish_reason to stop_reason
		switch choice.FinishReason {
		case "stop":
			llmResp.StopReason = "end_turn"
		case "length":
			llmResp.StopReason = "max_tokens"
		case "tool_calls", "function_call":
			llmResp.StopReason = "tool_use"
		case "content_filter":
			llmResp.StopReason = "content_filter"
		default:
			llmResp.StopReason = choice.FinishReason
		}

		// Extract content
		if choice.Message.Content != nil {
			if str, ok := choice.Message.Content.(string); ok {
				llmResp.Content = str
			}
		}

		// Extract thinking. Both observed shapes handled: text in
		// reasoning_content with signature-only blocks, and text inside the
		// blocks with empty reasoning_content.
		if len(choice.Message.ThinkingBlocks) > 0 {
			for _, b := range choice.Message.ThinkingBlocks {
				llmResp.ThinkingBlocks = append(llmResp.ThinkingBlocks, llmtypes.ThinkingBlock{
					Type: b.Type, Thinking: b.Thinking, Signature: b.Signature,
				})
				if b.Type != "redacted_thinking" {
					llmResp.Thinking += b.Thinking
				}
			}
		}
		if llmResp.Thinking == "" {
			llmResp.Thinking = choice.Message.ReasoningContent
		}
		if llmResp.Thinking == "" {
			llmResp.Thinking = choice.Message.Reasoning
		}
		completeThinkingBlocks(llmResp.ThinkingBlocks, llmResp.Thinking)
		if c.reasoningObject {
			var detailText strings.Builder
			for _, d := range choice.Message.ReasoningDetails {
				blk := detailToBlock(d)
				llmResp.ThinkingBlocks = append(llmResp.ThinkingBlocks, blk)
				detailText.WriteString(displayText(blk))
			}
			if llmResp.Thinking == "" {
				llmResp.Thinking = detailText.String()
			}
		}

		// Extract tool calls
		for _, tc := range choice.Message.ToolCalls {
			// Skip tool calls with empty id or name — strict providers (Bedrock)
			// reject messages containing toolUse blocks where either field is empty.
			if tc.ID == "" || tc.Function.Name == "" {
				zap.L().Warn("dropping incomplete tool call",
					zap.String("tool_call_id", tc.ID),
					zap.String("tool_name", tc.Function.Name))
				continue
			}
			// Parse arguments JSON string back to map
			var input map[string]interface{}
			if err := json.Unmarshal([]byte(tc.Function.Arguments), &input); err != nil {
				// If parsing fails, store as raw string
				input = map[string]interface{}{
					"_raw": tc.Function.Arguments,
				}
			}

			llmResp.ToolCalls = append(llmResp.ToolCalls, llmtypes.ToolCall{
				ID:    tc.ID,
				Name:  llm.ReverseToolName(nameMap, tc.Function.Name),
				Input: input,
			})
		}
		if llmResp.StopReason == "tool_use" && len(choice.Message.ToolCalls) > 0 && len(llmResp.ToolCalls) == 0 {
			llmResp.StopReason = "end_turn"
		}
	}

	return llmResp
}

// anthropicFallbackPricing returns published Anthropic rates for a model id
// proxied through an OpenAI-compatible endpoint, so a gateway-proxied Claude is
// never priced as a GPT. It delegates to catalog.ClaudeFamilyPricing, the
// matcher shared with the anthropic and bedrock clients.
func anthropicFallbackPricing(modelID string) (inputPerM, outputPerM float64, matched bool) {
	return catalog.ClaudeFamilyPricing(modelID)
}

// providerCostHeader is litellm's own computed cost for the call. It is
// cache-aware and authoritative — preferred over any local estimate.
const providerCostHeader = "x-litellm-response-cost"

// Cache-tier multipliers on the input rate for the OpenAI rate card. OpenAI
// bills a cached input token at 0.5x (gpt-4o: $1.25 cached against $2.50) and
// has no separate write bucket, so a cache-creation token is simply an input
// token. Claude's multipliers are per model and come from pkg/llm/catalog.
const (
	openAICacheWriteMultiplier = 1.0
	openAICacheReadMultiplier  = 0.5
)

// openAICacheReadMultiplierFor is the cached-input discount by model, from
// OpenAI's published rates (https://developers.openai.com/api/docs/pricing and
// each model's page under https://developers.openai.com/api/docs/models/): the
// gpt-5 family bills a cached token at 0.10x; o3, o4-mini and gpt-4.1 at 0.25x;
// o3-mini ($0.55 against $1.10) and gpt-4o at 0.5x. A model not listed — o1
// among them — takes openAICacheReadMultiplier. Agentic workloads read cache
// for most of their input, so the wrong tier overstates or understates a run
// several-fold.
func openAICacheReadMultiplierFor(modelID string) float64 {
	switch {
	case strings.HasPrefix(modelID, "gpt-5"):
		return 0.10
	case strings.HasPrefix(modelID, "o3-mini"):
		return openAICacheReadMultiplier
	case strings.HasPrefix(modelID, "o3"),
		strings.HasPrefix(modelID, "o4-mini"),
		strings.HasPrefix(modelID, "gpt-4.1"):
		return 0.25
	default:
		return openAICacheReadMultiplier
	}
}

// parseProviderCost reads the gateway's reported cost, if it sent one.
// Returns 0 when absent or unparseable, meaning "fall back to the estimate".
func parseProviderCost(h http.Header) float64 {
	if h == nil {
		return 0
	}
	v := strings.TrimSpace(h.Get(providerCostHeader))
	if v == "" {
		return 0
	}
	f, err := strconv.ParseFloat(v, 64)
	// ParseFloat accepts "Inf" and "NaN"; +Inf also passes a plain `< 0` check,
	// so a garbage header would otherwise poison CostUSD with +Inf downstream.
	if err != nil || f < 0 || math.IsInf(f, 0) || math.IsNaN(f) {
		return 0
	}
	return f
}

// costOrEstimate prefers the provider's reported cost; estimate() is used only
// when the provider did not report one.
func costOrEstimate(providerCostUSD float64, estimate func() float64) float64 {
	if providerCostUSD > 0 {
		return providerCostUSD
	}
	return estimate()
}

// calculateCost estimates the cost in USD based on token usage.
//
// Cache tiers matter: a cache-blind total over-charges a cache-heavy workload by
// several fold. The multipliers are family-dependent, so they follow the rate
// card rather than being fixed:
//
//   - Anthropic (including gateway-proxied Claude ids): a cache write bills at
//     1.25x the input rate (5-minute TTL; a 1-hour write is 2x, which loom does
//     not request) and a cache read at 0.10x.
//   - OpenAI: a cached input token bills at 0.5x and there is no separate write
//     bucket, so cache-creation tokens bill at the plain input rate.
//
// NOTE the OpenAI-compatible semantics: prompt_tokens INCLUDES cached tokens
// (unlike Anthropic native, where input_tokens excludes them), so the uncached
// remainder must be derived by subtraction.
//
// This is the FALLBACK. When the gateway reports its own cost (litellm's
// x-litellm-response-cost header) that figure is authoritative and is used
// instead — see providerCostUSD.
func (c *Client) calculateCost(inputTokens, outputTokens, cacheReadTokens, cacheCreationTokens int) float64 {
	// The catalog (pkg/llm/catalog) is the source of truth for pricing — the
	// registered source chain first, then the static table — under the
	// namespace Config.CatalogProvider selected. Fall back to the
	// provider-local rates in rates() only for model ids it does not list.
	// Gateways (litellm et al.) proxy non-OpenAI models through this
	// OpenAI-compatible client under ids like "coding-agent/claude-sonnet-4-6".
	// Falling through to the GPT rate card below would price them wrongly, so
	// catalog.RequestPricing recognises the Anthropic family (the same matcher
	// as anthropicFallbackPricing) after the catalog, and applies the published
	// long-context card. prompt_tokens already includes the cached buckets, so
	// it is the prompt length.
	inputCostPerM, outputCostPerM, _ := c.rates(inputTokens)

	// The family decides the cache multipliers, independently of which branch
	// above supplied the rates: anthropicFallbackPricing is a pure matcher on the
	// model id, so it still identifies a Claude that the catalog priced.
	cacheReadMult, cacheWriteMult := openAICacheReadMultiplierFor(c.model), openAICacheWriteMultiplier
	if _, _, isAnthropic := anthropicFallbackPricing(c.model); isAnthropic {
		cacheReadMult, cacheWriteMult = catalog.ClaudeCacheReadMultiplier(c.model), catalog.ClaudeCacheWriteMultiplier
	}

	uncached := inputTokens - cacheReadTokens - cacheCreationTokens
	if uncached < 0 {
		uncached = 0
	}
	// A catalog that publishes cache rates (a gateway's /v1/models) wins over
	// the family multiplier.
	cacheReadPerM, cacheWritePerM := inputCostPerM*cacheReadMult, inputCostPerM*cacheWriteMult
	if r, w := catalog.CacheRates(c.catalogProvider, c.model); r > 0 || w > 0 {
		if r > 0 {
			cacheReadPerM = r
		}
		if w > 0 {
			cacheWritePerM = w
		}
	}
	inputCost := float64(uncached) * inputCostPerM / 1_000_000
	cacheWriteCost := float64(cacheCreationTokens) * cacheWritePerM / 1_000_000
	cacheReadCost := float64(cacheReadTokens) * cacheReadPerM / 1_000_000
	outputCost := float64(outputTokens) * outputCostPerM / 1_000_000
	return inputCost + cacheWriteCost + cacheReadCost + outputCost
}

// rates returns the per-million input/output rates calculateCost uses for a
// prompt of promptTokens, and whether they are known rather than the gpt-4o
// default guess.
func (c *Client) rates(promptTokens int) (inputCostPerM, outputCostPerM float64, known bool) {
	provider := c.catalogProvider
	if provider == "" {
		provider = DefaultCatalogProvider
	}
	inputCostPerM, outputCostPerM, ok := catalog.RequestPricing(provider, c.model, promptTokens)
	if ok {
		return inputCostPerM, outputCostPerM, true
	}
	known = true
	switch c.model {
	case "gpt-4o":
		inputCostPerM = 2.50
		outputCostPerM = 10.00
	case "gpt-4o-mini":
		inputCostPerM = 0.15
		outputCostPerM = 0.60
	case "gpt-4-turbo", "gpt-4-turbo-preview":
		inputCostPerM = 10.00
		outputCostPerM = 30.00
	case "gpt-4", "gpt-4-0613":
		inputCostPerM = 30.00
		outputCostPerM = 60.00
	case "gpt-3.5-turbo", "gpt-3.5-turbo-0125":
		inputCostPerM = 0.50
		outputCostPerM = 1.50
	case "o1-preview":
		inputCostPerM = 15.00
		outputCostPerM = 60.00
	case "o1-mini":
		inputCostPerM = 3.00
		outputCostPerM = 12.00
	case "gpt-5":
		inputCostPerM = 2.50
		outputCostPerM = 10.00
	case "gpt-5-mini":
		inputCostPerM = 0.40
		outputCostPerM = 1.60
	case "gpt-4.1":
		inputCostPerM = 2.00
		outputCostPerM = 8.00
	case "gpt-4.1-mini":
		inputCostPerM = 0.40
		outputCostPerM = 1.60
	case "gpt-4.1-nano":
		inputCostPerM = 0.10
		outputCostPerM = 0.40
	case "o3":
		inputCostPerM = 10.00
		outputCostPerM = 40.00
	case "o3-mini":
		inputCostPerM = 1.10
		outputCostPerM = 4.40
	case "o4-mini":
		inputCostPerM = 1.10
		outputCostPerM = 4.40
	default:
		// Default to gpt-4o pricing: a guess, not a known rate.
		inputCostPerM = 2.50
		outputCostPerM = 10.00
		known = false
	}
	return inputCostPerM, outputCostPerM, known
}

// usesMaxCompletionTokens returns true when the model requires max_completion_tokens
// instead of the legacy max_tokens parameter.
//
// OpenAI deprecated max_tokens for newer models:
//   - o-series (o1, o3, o4, …): only accept max_completion_tokens
//   - gpt-4o family: only accept max_completion_tokens
//   - Legacy (gpt-3.5-turbo, gpt-4-0613, gpt-4-32k): require max_tokens
//
// Default: max_completion_tokens (forward-compatible for future models).
func (c *Client) usesMaxCompletionTokens() bool {
	m := strings.ToLower(c.model)
	// Legacy models that still require the old max_tokens field
	legacyPrefixes := []string{"gpt-3.5", "gpt-35", "gpt-4-0613", "gpt-4-32k"}
	for _, p := range legacyPrefixes {
		if strings.HasPrefix(m, p) {
			return false
		}
	}
	return true // gpt-4o, o1, o3, o4, future models
}

// ChatStream implements token-by-token streaming for OpenAI.
// This method uses OpenAI's Chat Completions API with stream=true to stream tokens
// as they are generated. The tokenCallback is called for each token received.
func (c *Client) ChatStream(ctx context.Context, messages []llmtypes.Message,
	tools []shuttle.Tool, tokenCallback llmtypes.TokenCallback) (*llmtypes.LLMResponse, error) {

	// Latency split stamps, surfaced via response Metadata: prep (conversion +
	// marshal), then wait-to-first-SSE-chunk of ANY delta type. The token
	// callback fires only on text deltas, so tool-call turns are invisible to
	// callback-based TTFT — these stamps are the client's own ground truth.
	prepStart := time.Now()

	// 1. Build request body (reuse existing message and tool conversion)
	apiMessages := c.convertMessages(messages)
	nameMap := make(map[string]string)
	apiTools, err := c.convertTools(ctx, tools, nameMap)
	if err != nil {
		return nil, err
	}

	req := &ChatCompletionRequest{
		Model:         c.model,
		Messages:      apiMessages,
		Temperature:   c.temperatureParam(ctx),
		Thinking:      c.thinkingParam(ctx),
		Reasoning:     c.reasoningParam(ctx),
		Stream:        true,                               // Enable streaming
		StreamOptions: &StreamOptions{IncludeUsage: true}, // final usage chunk (tokens + cache)
	}
	if c.usesMaxCompletionTokens() {
		req.MaxCompletionTokens = c.maxTokens
	} else {
		req.MaxTokens = c.maxTokens
	}

	if len(apiTools) > 0 {
		req.Tools = apiTools
		req.ToolChoice = "auto"
	}

	// Marshal request
	body, err := c.marshalRequest(req)
	if err != nil {
		return nil, err
	}

	// 2. Send request with rate limiting if enabled.
	// Retry once on transient transport errors (stale keep-alive connection
	// recycled by the LLM proxy, manifesting as EOF).
	// Latency split: prep → first byte → generation. sendStart closes the prep
	// window; firstChunkAt is stamped on the first parsed SSE chunk below.
	sendStart := time.Now()
	var firstChunkAt time.Time
	sseChunks := 0
	httpResp, err := c.sendStreamingRequest(ctx, body)
	if err != nil {
		return nil, err
	}
	defer func() { _ = httpResp.Body.Close() }()

	// Check status code before streaming
	if httpResp.StatusCode != http.StatusOK {
		respBody, _ := io.ReadAll(httpResp.Body)
		// Positive identification of the provider's context-too-long refusal
		// (HLD §5.2 step 12) — the only relief trigger.
		if llm.IsOpenAIContextTooLong(httpResp.StatusCode, respBody) {
			return nil, llm.WrapHTTPStatus(httpResp.StatusCode,
				fmt.Errorf("API error (status %d): %s: %w", httpResp.StatusCode, string(respBody), llm.ErrContextTooLong))
		}
		return nil, llm.WrapHTTPStatus(httpResp.StatusCode,
			fmt.Errorf("API error (status %d): %s", httpResp.StatusCode, string(respBody)))
	}

	// 3. Process Server-Sent Events (SSE) stream
	var contentBuffer strings.Builder
	usage := llmtypes.Usage{}
	// Raw prompt_tokens / total_tokens (cache-inclusive) from the final usage chunk.
	var promptTokens, rawTotalTokens int
	// Usage report of the stream: every counter unreported until a usage
	// chunk arrives, then that chunk's fields and values. It is kept apart
	// from usage, which the chunk-count fallback below may overwrite.
	streamReport := llm.NewUsageReport(ChatCompletionUsage{}.Provenance(), llmtypes.Usage{})
	var finishReason string
	tokenCount := 0
	var toolCalls []llmtypes.ToolCall
	toolCallMap := make(map[int]*llmtypes.ToolCall) // Track tool calls by index

	// Streaming thinking assembly (observed litellm contract): text arrives
	// as reasoning_content deltas and/or inside thinking_blocks fragments;
	// the signature arrives in a block fragment. Fragments merge by index.
	var reasoningBuffer strings.Builder
	thinkBlockMap := make(map[int]*llmtypes.ThinkingBlock)
	var thinkBlockOrder []int

	var streamFacts llm.ResponseFacts
	var details detailAccumulator

	scanner := bufio.NewScanner(httpResp.Body)
	// A gateway may coalesce a whole response (or an error echoing the request)
	// into one SSE line; the Scanner default 64KB line cap aborts the stream.
	// Grown on demand, so steady-state memory is unchanged.
	scanner.Buffer(make([]byte, 0, 64<<10), 8<<20)
	for scanner.Scan() {
		line := scanner.Text()

		// SSE format: "data: <json>" or "data: [DONE]"
		if !strings.HasPrefix(line, "data: ") {
			continue
		}

		// Extract JSON data after "data: "
		jsonData := strings.TrimPrefix(line, "data: ")

		// Check for [DONE] message
		if jsonData == "[DONE]" {
			break
		}

		// Parse streaming chunk
		var chunk ChatCompletionStreamChunk
		if err := json.Unmarshal([]byte(jsonData), &chunk); err != nil {
			// Skip malformed chunks but continue processing
			continue
		}
		// A gateway reports an upstream failure after the stream has started
		// as an error payload; dropping it would turn the failure into an
		// empty, apparently successful answer.
		if se := chunk.StreamError(); se != nil {
			statusCode := llm.HTTPStatusForErrorType(se.Type)
			return nil, llm.WrapHTTPStatus(statusCode,
				fmt.Errorf("API error mid-stream: %s (type: %s)", se.Message, se.Type))
		}
		if c.inspector != nil {
			streamFacts.Merge(c.inspect(httpResp.Header, []byte(jsonData)))
		}
		if firstChunkAt.IsZero() {
			firstChunkAt = time.Now()
		}
		sseChunks++

		if len(chunk.Choices) > 0 {
			choice := chunk.Choices[0]

			// Extract text content delta
			if choice.Delta.Content != nil {
				if str, ok := choice.Delta.Content.(string); ok && str != "" {
					token := str
					contentBuffer.WriteString(token)
					tokenCount++

					// Call token callback (non-blocking)
					if tokenCallback != nil {
						tokenCallback(token)
					}
				}
			}

			// Extract thinking deltas — accumulated only, never forwarded to
			// the token callback (thinking is not user-visible output).
			if choice.Delta.ReasoningContent != "" {
				reasoningBuffer.WriteString(choice.Delta.ReasoningContent)
			} else if choice.Delta.Reasoning != "" {
				reasoningBuffer.WriteString(choice.Delta.Reasoning)
			}
			if c.reasoningObject {
				for _, d := range choice.Delta.ReasoningDetails {
					details.add(d)
				}
			}
			for _, tb := range choice.Delta.ThinkingBlocks {
				idx := 0
				if tb.Index != nil {
					idx = *tb.Index
				}
				blk, exists := thinkBlockMap[idx]
				if !exists {
					blk = &llmtypes.ThinkingBlock{}
					thinkBlockMap[idx] = blk
					thinkBlockOrder = append(thinkBlockOrder, idx)
				}
				if tb.Type != "" {
					blk.Type = tb.Type
				}
				blk.Thinking += tb.Thinking
				if tb.Signature != "" {
					blk.Signature = tb.Signature
				}
			}

			// Extract tool call deltas. They never reach tokenCallback (text
			// only), so report them as stream activity.
			if len(choice.Delta.ToolCalls) > 0 {
				for _, tcDelta := range choice.Delta.ToolCalls {
					idx := tcDelta.Index
					if _, exists := toolCallMap[idx]; !exists {
						toolCallMap[idx] = &llmtypes.ToolCall{
							Input: make(map[string]interface{}),
						}
					}
					tc := toolCallMap[idx]
					// Some OpenAI-compatible proxies emit arguments before the ID
					// and function name. Backfill identity fields on every delta so
					// an args-first tool call is not silently discarded at the end.
					if tcDelta.ID != "" {
						tc.ID = tcDelta.ID
					}
					if tcDelta.Function.Name != "" {
						tc.Name = llm.ReverseToolName(nameMap, tcDelta.Function.Name)
					}

					// Accumulate function arguments (they come in chunks)
					if tcDelta.Function.Arguments != "" {
						// Note: Arguments are accumulated as string, parsed at the end
						if existingArgs, ok := tc.Input["_args"].(string); ok {
							tc.Input["_args"] = existingArgs + tcDelta.Function.Arguments
						} else {
							tc.Input["_args"] = tcDelta.Function.Arguments
						}
					}
					argsSoFar, _ := tc.Input["_args"].(string)
					llmtypes.NotifyToolInputProgress(ctx, llmtypes.ToolInputProgress{
						Index:      idx,
						ToolCallID: tc.ID,
						ToolName:   tc.Name,
						Bytes:      len(argsSoFar),
					})
				}
				llmtypes.NotifyStreamActivity(ctx)
			}

			// Extract finish reason
			if choice.FinishReason != "" {
				finishReason = choice.FinishReason
			}
		}

		// Extract usage (only in final chunk, if provided)
		if chunk.Usage != nil {
			promptTokens = chunk.Usage.PromptTokens
			rawTotalTokens = chunk.Usage.TotalTokens
			usage.InputTokens = chunk.Usage.UncachedPromptTokens()
			usage.OutputTokens = chunk.Usage.CompletionTokens
			usage.TotalTokens = chunk.Usage.UncachedTotalTokens()
			usage.CacheReadInputTokens = chunk.Usage.CacheRead()
			usage.CacheCreationInputTokens = chunk.Usage.CacheCreationInputTokens
			usage.RateLimitTokens = chunk.Usage.MeteredTokens()
			streamReport = llm.NewUsageReport(chunk.Usage.Provenance(), usage)
		}

		// Check context cancellation
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		default:
		}
	}

	if err := scanner.Err(); err != nil {
		if errors.Is(err, bufio.ErrTooLong) {
			return nil, fmt.Errorf("error reading stream: SSE line exceeded the 8MB cap: %w", err)
		}
		return nil, fmt.Errorf("error reading stream: %w", err)
	}

	// 4. Parse accumulated tool call arguments, in stream index order. Ranging
	// over the map would hand parallel tool calls back in random order (#500).
	droppedToolCall := false
	for _, idx := range slices.Sorted(maps.Keys(toolCallMap)) {
		tc := toolCallMap[idx]
		// Skip tool calls with empty name or ID — Bedrock (and other strict
		// providers) reject messages containing toolUse blocks where name or
		// toolUseId is empty. This can happen when streaming produces partial
		// delta chunks that initialize a slot before the name/id arrive.
		if tc.ID == "" || tc.Name == "" {
			zap.L().Warn("dropping incomplete streamed tool call",
				zap.String("tool_call_id", tc.ID),
				zap.String("tool_name", tc.Name))
			droppedToolCall = true
			continue
		}
		if argsStr, ok := tc.Input["_args"].(string); ok {
			var parsedArgs map[string]interface{}
			if err := json.Unmarshal([]byte(argsStr), &parsedArgs); err != nil {
				// If parsing fails, store as raw string
				parsedArgs = map[string]interface{}{
					"_raw": argsStr,
				}
			}
			tc.Input = parsedArgs
		}
		toolCalls = append(toolCalls, *tc)
	}

	// 5. Build final response
	if rawTotalTokens == 0 {
		usage.OutputTokens = tokenCount
		usage.TotalTokens = tokenCount // Input tokens not available in stream
		// The chunk count is the client's estimate, not a token count the
		// provider reported: the values stay (cost and capacity accounting
		// read them), and the provenance says what they are. A counter the
		// usage chunk reported (completion_tokens without total_tokens) keeps
		// its reported value in the report.
		streamReport.ReportComputedTotal()
		streamReport.MarkChunkCountFallback(tokenCount, llm.UsageOutput, llm.UsageTotal)
	}
	// calculateCost and the rate limiter take the raw, cache-inclusive
	// prompt_tokens: cost splits the cache tiers itself, and OpenAI-style TPM
	// limits count cached tokens.
	streamCost := reportedCost(streamFacts, httpResp.Header)
	usage.CostUSD = costOrEstimate(streamCost, func() float64 {
		return c.calculateCost(promptTokens, usage.OutputTokens,
			usage.CacheReadInputTokens, usage.CacheCreationInputTokens)
	})
	zap.L().Info("prompt cache usage (stream)",
		zap.Int("prompt_tokens", promptTokens),
		zap.Int("cache_read", usage.CacheReadInputTokens),
		zap.Int("cache_creation", usage.CacheCreationInputTokens))

	// Record token usage for rate limiter metrics
	if c.rateLimiter != nil {
		totalTokens := int64(promptTokens + usage.OutputTokens)
		c.rateLimiter.RecordTokenUsage(totalTokens)
	}

	// Map finish_reason to stop_reason
	var stopReason string
	switch finishReason {
	case "stop":
		stopReason = "end_turn"
	case "length":
		stopReason = "max_tokens"
	case "tool_calls", "function_call":
		if droppedToolCall && len(toolCalls) == 0 {
			stopReason = "end_turn"
		} else {
			stopReason = "tool_use"
		}
	case "content_filter":
		stopReason = "content_filter"
	default:
		stopReason = finishReason
	}

	// Assemble thinking: blocks in arrival order; plain text from the blocks
	// when they carried it, else from the reasoning_content deltas.
	var thinkingBlocks []llmtypes.ThinkingBlock
	thinkingText := ""
	for _, idx := range thinkBlockOrder {
		blk := thinkBlockMap[idx]
		if blk.Type == "" {
			blk.Type = "thinking"
		}
		thinkingBlocks = append(thinkingBlocks, *blk)
		if blk.Type != "redacted_thinking" {
			thinkingText += blk.Thinking
		}
	}
	if thinkingText == "" {
		thinkingText = reasoningBuffer.String()
	}
	completeThinkingBlocks(thinkingBlocks, thinkingText)
	if c.reasoningObject {
		var detailText strings.Builder
		for _, blk := range details.result() {
			thinkingBlocks = append(thinkingBlocks, blk)
			detailText.WriteString(displayText(blk))
		}
		if thinkingText == "" {
			thinkingText = detailText.String()
		}
	}

	md := map[string]interface{}{
		"model":         c.model,
		"finish_reason": finishReason,
		"streaming":     true,
		"prep_ms":       sendStart.Sub(prepStart).Milliseconds(),
		"sse_chunks":    sseChunks,
	}
	if !firstChunkAt.IsZero() {
		md["ttft_ms"] = firstChunkAt.Sub(sendStart).Milliseconds()
		md["gen_ms"] = time.Since(firstChunkAt).Milliseconds()
	}
	md = streamFacts.Apply(md)
	md = streamReport.Apply(md, usage)
	md = c.finishCost(&usage, streamCost, md)
	md = c.markCost(&usage, streamCost, streamReport.CostProvenance(usage), md)

	return &llmtypes.LLMResponse{
		Content:        contentBuffer.String(),
		StopReason:     stopReason,
		Usage:          usage,
		ToolCalls:      toolCalls,
		Thinking:       thinkingText,
		ThinkingBlocks: thinkingBlocks,
		Metadata:       md,
	}, nil
}

// callAPI makes the HTTP request to OpenAI's API.
func (c *Client) callAPI(ctx context.Context, req *ChatCompletionRequest) (*ChatCompletionResponse, http.Header, llm.ResponseFacts, error) {
	var facts llm.ResponseFacts
	// Marshal request
	body, err := c.marshalRequest(req)
	if err != nil {
		return nil, nil, facts, err
	}

	// Send request with rate limiting if enabled.
	// Retry once on transient transport errors (stale keep-alive connection
	// recycled by the LLM proxy, manifesting as EOF).
	httpResp, err := c.sendRequest(ctx, body)
	if err != nil {
		return nil, nil, facts, err
	}
	defer func() { _ = httpResp.Body.Close() }()

	// Read response
	respBody, err := io.ReadAll(httpResp.Body)
	if err != nil {
		return nil, nil, facts, fmt.Errorf("failed to read response: %w", err)
	}

	// Positive identification of the provider's context-too-long refusal
	// (HLD §5.2 step 12) — the only relief trigger.
	if llm.IsOpenAIContextTooLong(httpResp.StatusCode, respBody) {
		return nil, nil, facts, llm.WrapHTTPStatus(httpResp.StatusCode,
			fmt.Errorf("API error (status %d): %s: %w", httpResp.StatusCode, string(respBody), llm.ErrContextTooLong))
	}

	// Parse response
	var resp ChatCompletionResponse
	if err := json.Unmarshal(respBody, &resp); err != nil {
		if httpResp.StatusCode != http.StatusOK {
			return nil, nil, facts, llm.WrapHTTPStatus(httpResp.StatusCode,
				fmt.Errorf("API error (status %d): %s", httpResp.StatusCode, string(respBody)))
		}
		return nil, nil, facts, fmt.Errorf("failed to unmarshal response: %w", err)
	}

	// Check for API errors
	if resp.Error != nil {
		statusCode := httpResp.StatusCode
		if statusCode == http.StatusOK {
			statusCode = llm.HTTPStatusForErrorType(resp.Error.Type)
		}
		return nil, nil, facts, llm.WrapHTTPStatus(statusCode,
			fmt.Errorf("OpenAI API error: %s (type: %s)", resp.Error.Message, resp.Error.Type))
	}

	// Check status code
	if httpResp.StatusCode != http.StatusOK {
		return nil, nil, facts, llm.WrapHTTPStatus(httpResp.StatusCode,
			fmt.Errorf("API error (status %d): %s", httpResp.StatusCode, string(respBody)))
	}

	facts = c.inspect(httpResp.Header, respBody)
	return &resp, httpResp.Header, facts, nil
}

// Ensure Client implements LLMProvider interface.
var _ llmtypes.LLMProvider = (*Client)(nil)

// Ensure Client implements StreamingLLMProvider interface.
var _ llmtypes.StreamingLLMProvider = (*Client)(nil)
