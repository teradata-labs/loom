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
package azureopenai

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/teradata-labs/loom/pkg/llm"
	"github.com/teradata-labs/loom/pkg/llm/catalog"
	"github.com/teradata-labs/loom/pkg/llm/openai"
	llmtypes "github.com/teradata-labs/loom/pkg/llm/types"
	"github.com/teradata-labs/loom/pkg/shuttle"
)

// Client implements the LLMProvider interface for Azure OpenAI.
// Azure OpenAI uses deployment-based routing and supports dual authentication.
type Client struct {
	schemaPolicy      llm.ToolSchemaPolicy
	strictToolSchemas bool
	// Azure-specific configuration
	endpoint     string // https://{resource}.openai.azure.com
	deploymentID string // User's deployment name (not model name)
	apiVersion   string // API version (e.g., "2024-10-21")

	// Authentication (use one or the other)
	apiKey     string // Option 1: API key authentication
	entraToken string // Option 2: Microsoft Entra ID token

	// HTTP client
	httpClient *http.Client

	// Model configuration
	maxTokens   int
	temperature float64

	// Model name for cost calculation (inferred from deployment)
	modelName string

	// Rate limiter
	rateLimiter *llm.RateLimiter
	capacity    llm.CapacityObserver
}

// Config holds configuration for the Azure OpenAI client.
type Config struct {
	StrictToolSchemas bool
	// Required: Azure OpenAI endpoint
	// Format: https://{resource-name}.openai.azure.com
	Endpoint string

	// Required: Deployment ID (your deployment name, not the model name)
	DeploymentID string

	// API version (default: "2024-10-21")
	APIVersion string

	// Authentication: Use ONE of these
	APIKey     string // Option 1: API key (from Azure portal)
	EntraToken string // Option 2: Microsoft Entra ID token

	// Optional: Model name for cost calculation
	// If not provided, attempts to infer from deployment ID
	ModelName string

	// Request configuration
	MaxTokens         int           // Default: 4096
	Temperature       float64       // Default: 1.0
	Timeout           time.Duration // Default: 60s
	RateLimiterConfig llm.RateLimiterConfig
	// CapacityObserver, when set, receives ratelimit telemetry harvested
	// from every response (headers on success, Retry-After on 429). The LLM
	// slot scheduler is the intended consumer. nil is legal.
	CapacityObserver llm.CapacityObserver
}

// NewClient creates a new Azure OpenAI client.
func NewClient(config Config) (*Client, error) {
	// Validate required fields
	if config.Endpoint == "" {
		return nil, fmt.Errorf("endpoint is required")
	}
	if config.DeploymentID == "" {
		return nil, fmt.Errorf("deployment ID is required")
	}

	// Require at least one authentication method
	if config.APIKey == "" && config.EntraToken == "" {
		return nil, fmt.Errorf("either APIKey or EntraToken must be provided")
	}

	// Set defaults
	if config.APIVersion == "" {
		config.APIVersion = "2024-10-21"
	}
	if config.Timeout == 0 {
		config.Timeout = 60 * time.Second
	}
	if config.MaxTokens == 0 {
		config.MaxTokens = 4096
	}
	if config.Temperature == 0 {
		config.Temperature = 1.0
	}

	// Infer model name from deployment ID if not provided
	modelName := config.ModelName
	if modelName == "" {
		// Try to infer from deployment ID (common naming: gpt-4o-deployment -> gpt-4o)
		modelName = inferModelFromDeployment(config.DeploymentID)
	}

	// Initialize rate limiter if enabled
	var rateLimiter *llm.RateLimiter
	if config.RateLimiterConfig.Enabled {
		rateLimiter = llm.SharedRateLimiter("azure-openai|"+config.Endpoint+"|"+config.DeploymentID, config.RateLimiterConfig)
	}

	// Strip "Bearer " prefix from Entra token if present, since we add it
	// back when constructing the Authorization header. This prevents
	// double-prefixing ("Bearer Bearer ...") when users provide the full header value.
	entraToken := strings.TrimPrefix(config.EntraToken, "Bearer ")

	return &Client{
		strictToolSchemas: config.StrictToolSchemas,
		endpoint:          config.Endpoint,
		deploymentID:      config.DeploymentID,
		apiVersion:        config.APIVersion,
		apiKey:            config.APIKey,
		entraToken:        entraToken,
		maxTokens:         config.MaxTokens,
		temperature:       config.Temperature,
		modelName:         modelName,
		rateLimiter:       rateLimiter,
		capacity:          config.CapacityObserver,
		httpClient: &http.Client{
			Timeout: config.Timeout,
		},
	}, nil
}

// observeCapacity harvests ratelimit telemetry from a response and forwards
// it to the configured CapacityObserver. Azure states, on every successful
// response: x-ratelimit-limit-tokens, x-ratelimit-remaining-tokens
// (per-minute window), and x-ratelimit-reset-tokens (seconds to window
// reset).
//
// This hook carries ONLY the Azure-specific header calibration. Throttle and
// success observations (the AIMD fallback) are provider-agnostic and are
// driven at the agent's LLM funnel from the call outcome — the 429 surfaces
// there as an llm.ThrottleError. Only 2xx responses count as calibration
// sources: a 4xx/5xx without headers proves nothing about capacity.
func (c *Client) observeCapacity(resp *http.Response) {
	if c.capacity == nil || resp == nil {
		return
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return
	}
	limit := headerInt64(resp.Header, "x-ratelimit-limit-tokens")
	remaining := headerInt64(resp.Header, "x-ratelimit-remaining-tokens")
	reset := headerSeconds(resp.Header, "x-ratelimit-reset-tokens")
	if limit > 0 {
		c.capacity.UpdateFromHeaders(limit, remaining, reset)
	}
}

func headerInt64(h http.Header, key string) int64 {
	v := h.Get(key)
	if v == "" {
		return -1
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		return -1
	}
	return n
}

func headerSeconds(h http.Header, key string) time.Duration {
	n := headerInt64(h, key)
	if n <= 0 {
		return 0
	}
	return time.Duration(n) * time.Second
}

// Name returns the provider name.
func (c *Client) Name() string {
	return "azure-openai"
}

// Model returns the model identifier (deployment ID).
func (c *Client) Model() string {
	return c.deploymentID
}

// MaxTokens returns the max_tokens this client sends on each request
// (types.MaxTokensReporter). The agent reads it to fit a step in flight
// against the prompt the provider accepts.
func (c *Client) MaxTokens() int { return c.maxTokens }

// Chat sends a conversation to Azure OpenAI and returns the response.
func (c *Client) Chat(ctx context.Context, messages []llmtypes.Message, tools []shuttle.Tool) (*llmtypes.LLMResponse, error) {
	// Convert messages to OpenAI format (Azure uses same structure)
	apiMessages := convertMessages(messages)

	// Convert tools to OpenAI format with name sanitization
	// Azure OpenAI requires names matching ^[a-zA-Z0-9_.\-]+$ (no colons)
	nameMap := make(map[string]string) // per request: the client is shared across sessions
	apiTools, err := c.convertTools(ctx, tools, nameMap, c.strictToolSchemas)
	if err != nil {
		return nil, err
	}

	// Sanitize tool schemas to remove problematic fields
	// Azure OpenAI is strict about: empty arrays, empty defaults, etc.
	apiTools = SanitizeToolSchemas(apiTools)

	// Build request (same as OpenAI)
	req := &openai.ChatCompletionRequest{
		Model:       c.deploymentID, // Azure ignores this but include for completeness
		Messages:    apiMessages,
		Temperature: c.temperature,
	}

	// Azure OpenAI: Newer models (gpt-4o, gpt-4-turbo-2024-04-09+) require max_completion_tokens
	// Older models (gpt-4, gpt-35-turbo) require max_tokens
	if c.usesMaxCompletionTokens() {
		req.MaxCompletionTokens = c.maxTokens
	} else {
		req.MaxTokens = c.maxTokens
	}

	if len(apiTools) > 0 {
		req.Tools = apiTools
		req.ToolChoice = "auto"
	}

	// Call Azure OpenAI API
	resp, err := c.callAPI(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("API call failed: %w", err)
	}

	// Convert response with tool name reverse mapping
	out := c.convertResponse(resp, nameMap)
	prov := azureProvenance(resp.UsageProvenance())
	out.Metadata = prov.Apply(out.Metadata)
	out.Metadata = c.markCost(prov, out.Metadata)
	return out, nil
}

// azureProvenance is the usage provenance of an Azure OpenAI response. The
// client parses no cache fields (types.Usage carries the provider prompt
// count), so it declares nothing about the cache buckets.
func azureProvenance(p llm.UsageProvenance) llm.UsageProvenance {
	p.CacheRead = llm.UsageUndeclared
	p.CacheWrite = llm.UsageUndeclared
	return p
}

// markCost sets the cost provenance flags for the CostUSD calculateCost
// computed (see llm.MarkCostProvenance); it never changes CostUSD. The cost
// prices the prompt count and the output, so those two counters decide whether
// it was computed from unreported usage.
func (c *Client) markCost(prov llm.UsageProvenance, md map[string]interface{}) map[string]interface{} {
	if !prov.Declared() {
		return md
	}
	rate := llm.CostRatePublished
	if _, _, known := c.rates(); !known {
		rate = llm.CostRateSubstitute
	}
	return llm.MarkCostProvenance(md, rate, prov.Missing(llm.UsageInput, llm.UsageOutput))
}

// callAPI makes the HTTP request to Azure OpenAI's API.
func (c *Client) callAPI(ctx context.Context, req *openai.ChatCompletionRequest) (*openai.ChatCompletionResponse, error) {
	// Build Azure-specific URL
	// Format: https://{endpoint}/openai/deployments/{deployment-id}/chat/completions?api-version={version}
	apiURL := fmt.Sprintf("%s/openai/deployments/%s/chat/completions?api-version=%s",
		c.endpoint,
		url.PathEscape(c.deploymentID),
		url.QueryEscape(c.apiVersion),
	)

	// Marshal request
	body, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal request: %w", err)
	}

	// sendOnce builds and sends a fresh request. It must construct a new
	// http.Request per attempt (a consumed body cannot be re-sent), and it
	// surfaces HTTP 429 as an ERROR: httpClient.Do returns nil error for any
	// HTTP status, so without this the rate limiter's retry never saw
	// throttling and 429s went straight to the caller un-retried. The error
	// carries the server-specified wait (Retry-After / retry-after-ms /
	// x-ratelimit reset headers) so the limiter waits at least that long.
	sendOnce := func(ctx context.Context) (interface{}, error) {
		httpReq, err := http.NewRequestWithContext(ctx, "POST", apiURL, bytes.NewReader(body))
		if err != nil {
			return nil, fmt.Errorf("failed to create request: %w", err)
		}
		httpReq.Header.Set("Content-Type", "application/json")
		// Authentication: Use api-key OR Authorization header
		if c.apiKey != "" {
			httpReq.Header.Set("api-key", c.apiKey)
		} else {
			httpReq.Header.Set("Authorization", "Bearer "+c.entraToken)
		}
		resp, err := c.httpClient.Do(httpReq)
		if err != nil {
			return nil, err
		}
		c.observeCapacity(resp)
		if resp.StatusCode == http.StatusTooManyRequests {
			respBody, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			return nil, llm.NewThrottleError(
				fmt.Errorf("API error (status 429): %s", string(respBody)),
				llm.RetryAfterFromHeaders(resp.Header))
		}
		// A 5xx the server itself calls temporary is retried by the rate
		// limiter under the throttle budget. The status is known before any
		// content streams, so re-sending duplicates nothing.
		if llm.IsTransientStatus(resp.StatusCode) {
			// Bounded read: gateway 502/503 bodies are often multi-KB HTML
			// pages, and this message is logged on every retry.
			respBody, _ := io.ReadAll(io.LimitReader(resp.Body, llm.MaxErrorBodyBytes))
			_ = resp.Body.Close()
			return nil, llm.NewTransientError(
				fmt.Errorf("API error (status %d): %s", resp.StatusCode, string(respBody)),
				resp.StatusCode, llm.RetryAfterFromHeaders(resp.Header))
		}
		return resp, nil
	}

	// Send request with rate limiting if enabled
	var httpResp *http.Response
	if c.rateLimiter != nil {
		result, err := c.rateLimiter.Do(ctx, sendOnce)
		if err != nil {
			return nil, fmt.Errorf("HTTP request failed: %w", err)
		}
		httpResp = result.(*http.Response)
	} else {
		result, err := sendOnce(ctx)
		if err != nil {
			return nil, fmt.Errorf("HTTP request failed: %w", err)
		}
		httpResp = result.(*http.Response)
	}
	defer func() { _ = httpResp.Body.Close() }()

	// Read response
	respBody, err := io.ReadAll(httpResp.Body)
	if err != nil {
		return nil, fmt.Errorf("failed to read response: %w", err)
	}

	// Positive identification of the provider's context-too-long refusal —
	// the relief trigger.
	if llm.IsOpenAIContextTooLong(httpResp.StatusCode, respBody) {
		return nil, llm.AsContextTooLong(llm.WrapHTTPStatus(httpResp.StatusCode,
			fmt.Errorf("API error (status %d): %s", httpResp.StatusCode, string(respBody))))
	}

	// Parse response
	var resp openai.ChatCompletionResponse
	if err := json.Unmarshal(respBody, &resp); err != nil {
		if httpResp.StatusCode != http.StatusOK {
			return nil, llm.WrapHTTPStatus(httpResp.StatusCode,
				fmt.Errorf("API error (status %d): %s", httpResp.StatusCode, string(respBody)))
		}
		return nil, fmt.Errorf("failed to unmarshal response: %w", err)
	}

	// Check for API errors
	if resp.Error != nil {
		statusCode := httpResp.StatusCode
		if statusCode == http.StatusOK {
			statusCode = llm.HTTPStatusForErrorType(resp.Error.Type)
			if statusCode == 0 {
				statusCode = http.StatusBadRequest
			}
		}
		return nil, llm.WrapHTTPStatus(statusCode,
			fmt.Errorf("azure OpenAI API error: %s (type: %s)", resp.Error.Message, resp.Error.Type))
	}

	// Check status code
	if httpResp.StatusCode != http.StatusOK {
		return nil, llm.WrapHTTPStatus(httpResp.StatusCode,
			fmt.Errorf("API error (status %d): %s", httpResp.StatusCode, string(respBody)))
	}

	return &resp, nil
}

// convertResponse converts OpenAI response to agent format.
// convertResponse converts an Azure OpenAI response to the agent format.
// nameMap is this request's sanitized → original tool-name table from
// convertTools (Azure requires ^[a-zA-Z0-9_.\-]+$, MCP names carry colons);
// nil leaves tool-call names as the API returned them.
func (c *Client) convertResponse(resp *openai.ChatCompletionResponse, nameMap map[string]string) *llmtypes.LLMResponse {
	llmResp := &llmtypes.LLMResponse{
		Usage: llmtypes.Usage{
			InputTokens:  resp.Usage.PromptTokens,
			OutputTokens: resp.Usage.CompletionTokens,
			TotalTokens:  resp.Usage.TotalTokens,
			CostUSD:      c.calculateCost(resp.Usage.PromptTokens, resp.Usage.CompletionTokens),
		},
		Metadata: map[string]interface{}{
			"model":         resp.Model,
			"deployment":    c.deploymentID,
			"finish_reason": resp.Choices[0].FinishReason,
		},
	}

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

		// Extract tool calls with reverse name mapping
		for _, tc := range choice.Message.ToolCalls {
			// Parse arguments JSON string back to map
			var input map[string]interface{}
			if err := json.Unmarshal([]byte(tc.Function.Arguments), &input); err != nil {
				// If parsing fails, store as raw string
				input = map[string]interface{}{
					"_raw": tc.Function.Arguments,
				}
			}

			// Map sanitized name back to original name
			toolName := llm.ReverseToolName(nameMap, tc.Function.Name)

			llmResp.ToolCalls = append(llmResp.ToolCalls, llmtypes.ToolCall{
				ID:    tc.ID,
				Name:  toolName,
				Input: input,
			})
		}
	}

	return llmResp
}

// calculateCost estimates the cost in USD based on token usage.
// Azure OpenAI pricing varies by region and deployment type.
// These are approximate costs based on Pay-As-You-Go pricing.
// rates returns the per-million input/output rates calculateCost uses, and
// whether they are known for this deployment rather than the gpt-4o default.
func (c *Client) rates() (inputCostPerM, outputCostPerM float64, known bool) {
	// The catalog (pkg/llm/catalog) is the source of truth for pricing. Fall back
	// to the provider-local rates below for deployment names it does not list
	// (Azure routes by deployment name, which is often not a catalog model id).
	inputCostPerM, outputCostPerM, ok := catalog.LookupPricing("azure-openai", c.modelName)
	if ok {
		return inputCostPerM, outputCostPerM, true
	}
	known = true
	switch c.modelName {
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
	case "gpt-35-turbo", "gpt-3.5-turbo": // Azure uses gpt-35-turbo naming
		inputCostPerM = 0.50
		outputCostPerM = 1.50
	default:
		// Default to gpt-4o pricing
		inputCostPerM = 2.50
		outputCostPerM = 10.00
		known = false
	}
	return inputCostPerM, outputCostPerM, known
}

func (c *Client) calculateCost(inputTokens, outputTokens int) float64 {
	inputCostPerM, outputCostPerM, _ := c.rates()
	inputCost := float64(inputTokens) * inputCostPerM / 1_000_000
	outputCost := float64(outputTokens) * outputCostPerM / 1_000_000
	return inputCost + outputCost
}

// usesMaxCompletionTokens returns true if this deployment requires max_completion_tokens
// instead of max_tokens.
//
// Azure OpenAI behavior:
// - API version 2024-08-01-preview and later: uses max_completion_tokens
// - Newer models (gpt-4o, gpt-5+, o1, o3, etc.): use max_completion_tokens
// - Older models (gpt-4, gpt-35-turbo): use max_tokens
//
// Strategy: Default to max_completion_tokens (forward-compatible) unless we detect
// an explicitly old model that requires max_tokens.
func (c *Client) usesMaxCompletionTokens() bool {
	// Check API version (2024-08-01-preview and later always use max_completion_tokens)
	if c.apiVersion >= "2024-08-01" {
		return true
	}

	// Check if this is an old model that explicitly requires max_tokens
	// These are the only models that DON'T support max_completion_tokens:
	oldModels := []string{
		"gpt-4-0613",    // Original GPT-4
		"gpt-4-32k",     // GPT-4 32k context
		"gpt-35-turbo",  // GPT-3.5-turbo (Azure naming)
		"gpt-3.5-turbo", // GPT-3.5-turbo (OpenAI naming)
	}

	modelLower := toLower(c.modelName)
	for _, oldModel := range oldModels {
		// Exact match or starts with the old model name
		if modelLower == toLower(oldModel) || contains(modelLower, toLower(oldModel)) {
			return false // Use max_tokens for old models
		}
	}

	// Default to max_completion_tokens for all other models (forward-compatible)
	// This covers: gpt-4o, gpt-4o-mini, gpt-5+, o1, o3, gpt-4-turbo, and future models
	return true
}

// inferModelFromDeployment attempts to infer the model name from deployment ID.
// Common patterns: "gpt-4o-deployment" -> "gpt-4o", "my-gpt4-turbo" -> "gpt-4-turbo"
func inferModelFromDeployment(deploymentID string) string {
	// Common model prefixes
	models := []string{
		"gpt-4o-mini",
		"gpt-4o",
		"gpt-4-turbo",
		"gpt-4",
		"gpt-35-turbo",
		"gpt-3.5-turbo",
	}

	// Check if deployment ID contains any known model name
	for _, model := range models {
		if contains(deploymentID, model) {
			return model
		}
	}

	// Fallback: return deployment ID as-is
	return deploymentID
}

// contains checks if s contains substr (case-insensitive).
func contains(s, substr string) bool {
	// Simple case-insensitive check
	sLower := toLower(s)
	substrLower := toLower(substr)
	return indexOf(sLower, substrLower) >= 0
}

func toLower(s string) string {
	result := ""
	for _, r := range s {
		if r >= 'A' && r <= 'Z' {
			result += string(r + 32)
		} else {
			result += string(r)
		}
	}
	return result
}

func indexOf(s, substr string) int {
	if len(substr) == 0 {
		return 0
	}
	for i := 0; i <= len(s)-len(substr); i++ {
		if s[i:i+len(substr)] == substr {
			return i
		}
	}
	return -1
}

// Conversion helpers (reuse OpenAI logic)

func convertMessages(messages []llmtypes.Message) []openai.ChatMessage {
	var apiMessages []openai.ChatMessage

	for _, msg := range messages {
		switch msg.Role {
		case "system", "user":
			apiMessages = append(apiMessages, openai.ChatMessage{
				Role:    msg.Role,
				Content: msg.Content,
			})

		case "assistant":
			apiMsg := openai.ChatMessage{
				Role: "assistant",
			}

			if msg.Content != "" {
				apiMsg.Content = msg.Content
			}

			if len(msg.ToolCalls) > 0 {
				var toolCalls []openai.ToolCall
				for _, tc := range msg.ToolCalls {
					argsJSON, err := json.Marshal(tc.Input)
					if err != nil {
						argsJSON = []byte("{}")
					}

					toolCalls = append(toolCalls, openai.ToolCall{
						ID:   tc.ID,
						Type: "function",
						Function: openai.FunctionCall{
							Name:      llm.SanitizeToolName(tc.Name),
							Arguments: string(argsJSON),
						},
					})
				}
				apiMsg.ToolCalls = toolCalls
			}

			apiMessages = append(apiMessages, apiMsg)

		case "tool":
			apiMessages = append(apiMessages, openai.ChatMessage{
				Role:       "tool",
				Content:    msg.Content,
				ToolCallID: msg.ToolUseID,
			})
		}
	}

	return apiMessages
}

func (c *Client) convertTools(ctx context.Context, tools []shuttle.Tool, nameMap map[string]string, strict bool) ([]openai.Tool, error) {
	var apiTools []openai.Tool

	for _, tool := range tools {
		originalName := tool.Name()
		parameters, keep, err := c.schemaPolicy.Prepare(ctx, originalName, tool.InputSchema(), strict, "enum", "not")
		if err != nil {
			return nil, err
		}
		if !keep {
			continue
		}
		sanitizedName := llm.SanitizeToolName(originalName)

		// Store mapping for reverse lookup in responses
		if nameMap != nil {
			nameMap[sanitizedName] = originalName
		}

		apiTool := openai.Tool{
			Type: "function",
			Function: openai.FunctionDef{
				Name:        sanitizedName,
				Description: tool.Description(),
			},
		}

		apiTool.Function.Parameters = parameters

		apiTools = append(apiTools, apiTool)
	}

	return apiTools, nil
}

// ChatStream implements token-by-token streaming for Azure OpenAI.
// This delegates to OpenAI's streaming logic since Azure OpenAI uses the same API format.
func (c *Client) ChatStream(ctx context.Context, messages []llmtypes.Message,
	tools []shuttle.Tool, tokenCallback llmtypes.TokenCallback) (*llmtypes.LLMResponse, error) {

	// Build request (same as non-streaming)
	apiMessages := convertMessages(messages)
	nameMap := make(map[string]string) // per request: the client is shared across sessions
	apiTools, err := c.convertTools(ctx, tools, nameMap, c.strictToolSchemas)
	if err != nil {
		return nil, err
	}

	// Sanitize tool schemas (same as non-streaming)
	apiTools = SanitizeToolSchemas(apiTools)

	req := &openai.ChatCompletionRequest{
		Model:       c.deploymentID,
		Messages:    apiMessages,
		Temperature: c.temperature,
		Stream:      true, // Enable streaming
	}

	// Azure OpenAI: Newer models require max_completion_tokens instead of max_tokens
	if c.usesMaxCompletionTokens() {
		req.MaxCompletionTokens = c.maxTokens
	} else {
		req.MaxTokens = c.maxTokens
	}

	if len(apiTools) > 0 {
		req.Tools = apiTools
		req.ToolChoice = "auto"
	}

	// Build Azure-specific URL
	apiURL := fmt.Sprintf("%s/openai/deployments/%s/chat/completions?api-version=%s",
		c.endpoint,
		url.PathEscape(c.deploymentID),
		url.QueryEscape(c.apiVersion),
	)

	// Marshal request
	body, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal request: %w", err)
	}

	// sendOnce builds and sends a fresh request per attempt (a consumed body
	// cannot be re-sent) and surfaces HTTP 429 as an ERROR so the rate
	// limiter's retry actually sees throttling — httpClient.Do returns nil
	// error for any HTTP status. The error carries the server-specified wait
	// (Retry-After and friends) so the limiter waits at least that long.
	sendOnce := func(ctx context.Context) (interface{}, error) {
		httpReq, err := http.NewRequestWithContext(ctx, "POST", apiURL, bytes.NewReader(body))
		if err != nil {
			return nil, fmt.Errorf("failed to create request: %w", err)
		}
		httpReq.Header.Set("Content-Type", "application/json")
		if c.apiKey != "" {
			httpReq.Header.Set("api-key", c.apiKey)
		} else {
			httpReq.Header.Set("Authorization", "Bearer "+c.entraToken)
		}
		resp, err := c.httpClient.Do(httpReq)
		if err != nil {
			return nil, err
		}
		c.observeCapacity(resp)
		if resp.StatusCode == http.StatusTooManyRequests {
			respBody, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			return nil, llm.NewThrottleError(
				fmt.Errorf("API error (status 429): %s", string(respBody)),
				llm.RetryAfterFromHeaders(resp.Header))
		}
		// A 5xx the server itself calls temporary is retried by the rate
		// limiter under the throttle budget. The status is known before any
		// content streams, so re-sending duplicates nothing.
		if llm.IsTransientStatus(resp.StatusCode) {
			// Bounded read: gateway 502/503 bodies are often multi-KB HTML
			// pages, and this message is logged on every retry.
			respBody, _ := io.ReadAll(io.LimitReader(resp.Body, llm.MaxErrorBodyBytes))
			_ = resp.Body.Close()
			return nil, llm.NewTransientError(
				fmt.Errorf("API error (status %d): %s", resp.StatusCode, string(respBody)),
				resp.StatusCode, llm.RetryAfterFromHeaders(resp.Header))
		}
		return resp, nil
	}

	// Send request with rate limiting if enabled
	var httpResp *http.Response
	if c.rateLimiter != nil {
		result, err := c.rateLimiter.Do(ctx, sendOnce)
		if err != nil {
			return nil, fmt.Errorf("HTTP request failed: %w", err)
		}
		httpResp = result.(*http.Response)
	} else {
		result, err := sendOnce(ctx)
		if err != nil {
			return nil, fmt.Errorf("HTTP request failed: %w", err)
		}
		httpResp = result.(*http.Response)
	}
	defer func() { _ = httpResp.Body.Close() }()

	// Check status code before streaming
	if httpResp.StatusCode != http.StatusOK {
		respBody, _ := io.ReadAll(httpResp.Body)
		err := fmt.Errorf("API error (status %d): %s", httpResp.StatusCode, string(respBody))
		if llm.IsOpenAIContextTooLong(httpResp.StatusCode, respBody) {
			return nil, llm.AsContextTooLong(err)
		}
		return nil, err
	}

	// Process SSE stream (same logic as OpenAI)
	var contentBuffer strings.Builder
	usage := llmtypes.Usage{}
	// Usage report of the stream: every counter unreported until a usage
	// chunk arrives, then that chunk's fields and values. It is kept apart
	// from usage, which the chunk-count fallback below may overwrite.
	streamReport := llm.NewUsageReport(azureProvenance(openai.ChatCompletionUsage{}.Provenance()), llmtypes.Usage{})
	var finishReason string
	tokenCount := 0
	var toolCalls []llmtypes.ToolCall
	toolCallMap := make(map[int]*llmtypes.ToolCall)

	scanner := bufio.NewScanner(httpResp.Body)
	// A gateway may coalesce a whole response (or an error echoing the request)
	// into one SSE line; the Scanner default 64KB line cap aborts the stream.
	// Grown on demand, so steady-state memory is unchanged.
	scanner.Buffer(make([]byte, 0, 64<<10), 8<<20)
	for scanner.Scan() {
		line := scanner.Text()

		if !strings.HasPrefix(line, "data: ") {
			continue
		}

		jsonData := strings.TrimPrefix(line, "data: ")

		if jsonData == "[DONE]" {
			break
		}

		var chunk openai.ChatCompletionStreamChunk
		if err := json.Unmarshal([]byte(jsonData), &chunk); err != nil {
			continue
		}

		if len(chunk.Choices) > 0 {
			choice := chunk.Choices[0]

			if choice.Delta.Content != nil {
				if str, ok := choice.Delta.Content.(string); ok && str != "" {
					token := str
					contentBuffer.WriteString(token)
					tokenCount++

					if tokenCallback != nil {
						tokenCallback(token)
					}
				}
			}

			if len(choice.Delta.ToolCalls) > 0 {
				// Tool-call deltas never reach tokenCallback (text only);
				// report them as stream activity.
				for _, tcDelta := range choice.Delta.ToolCalls {
					idx := tcDelta.Index
					if _, exists := toolCallMap[idx]; !exists {
						toolCallMap[idx] = &llmtypes.ToolCall{
							Input: make(map[string]interface{}),
						}
					}
					tc := toolCallMap[idx]
					// Some OpenAI-compatible proxies emit arguments before the
					// ID and function name. Backfill identity fields on every
					// delta so such calls are reported with their real id and
					// name as soon as they arrive; before that the progress
					// event carries an empty identity (the call itself was
					// never dropped).
					if tcDelta.ID != "" {
						tc.ID = tcDelta.ID
					}
					if tcDelta.Function.Name != "" {
						tc.Name = llm.ReverseToolName(nameMap, tcDelta.Function.Name)
					}

					if tcDelta.Function.Arguments != "" {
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

			if choice.FinishReason != "" {
				finishReason = choice.FinishReason
			}
		}

		if chunk.Usage != nil {
			usage.InputTokens = chunk.Usage.PromptTokens
			usage.OutputTokens = chunk.Usage.CompletionTokens
			usage.TotalTokens = chunk.Usage.TotalTokens
			streamReport = llm.NewUsageReport(azureProvenance(chunk.Usage.Provenance()), usage)
		}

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

	// Parse accumulated tool call arguments, in stream index order. Ranging
	// over the map would hand parallel tool calls back in random order (#500).
	for _, idx := range slices.Sorted(maps.Keys(toolCallMap)) {
		tc := toolCallMap[idx]
		if argsStr, ok := tc.Input["_args"].(string); ok {
			var parsedArgs map[string]interface{}
			if err := json.Unmarshal([]byte(argsStr), &parsedArgs); err != nil {
				parsedArgs = map[string]interface{}{
					"_raw": argsStr,
				}
			}
			tc.Input = parsedArgs
		}
		toolCalls = append(toolCalls, *tc)
	}

	// Build final response
	if usage.TotalTokens == 0 {
		usage.OutputTokens = tokenCount
		usage.TotalTokens = tokenCount
		// The chunk count is the client estimate, not a token count the
		// provider reported: the values stay (cost and capacity accounting
		// read them), and the provenance says what they are. A counter the
		// usage chunk reported (completion_tokens without total_tokens) keeps
		// its reported value in the report.
		streamReport.ReportComputedTotal()
		streamReport.MarkChunkCountFallback(tokenCount, llm.UsageOutput, llm.UsageTotal)
	}
	usage.CostUSD = c.calculateCost(usage.InputTokens, usage.OutputTokens)

	// Record token usage for rate limiter metrics
	if c.rateLimiter != nil {
		totalTokens := int64(usage.InputTokens + usage.OutputTokens)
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
		stopReason = "tool_use"
	case "content_filter":
		stopReason = "content_filter"
	default:
		stopReason = finishReason
	}

	return &llmtypes.LLMResponse{
		Content:    contentBuffer.String(),
		StopReason: stopReason,
		Usage:      usage,
		ToolCalls:  toolCalls,
		Metadata: c.markCost(streamReport.CostProvenance(usage), streamReport.Apply(map[string]interface{}{
			"deployment":    c.deploymentID,
			"finish_reason": finishReason,
			"streaming":     true,
		}, usage)),
	}, nil
}

// Ensure Client implements LLMProvider interface.
var _ llmtypes.LLMProvider = (*Client)(nil)

// Ensure Client implements StreamingLLMProvider interface.
var _ llmtypes.StreamingLLMProvider = (*Client)(nil)

// SchedulerScope names this client's quota boundary for the LLM slot
// scheduler: the same (endpoint, deployment) scope its rate limiter and
// capacity telemetry use.
func (c *Client) SchedulerScope() string {
	return "azure-openai|" + c.endpoint + "|" + c.deploymentID
}
