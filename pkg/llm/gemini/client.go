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
package gemini

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/teradata-labs/loom/pkg/llm"
	"github.com/teradata-labs/loom/pkg/llm/catalog"
	llmtypes "github.com/teradata-labs/loom/pkg/llm/types"
	"github.com/teradata-labs/loom/pkg/shuttle"
)

// Client implements the LLMProvider interface for Google Gemini.
type Client struct {
	schemaPolicy      llm.ToolSchemaPolicy
	strictToolSchemas bool
	apiKey            string
	model             string
	httpClient        *http.Client
	maxTokens         int
	temperature       float64
	rateLimiter       *llm.RateLimiter
}

// Config holds configuration for the Gemini client.
type Config struct {
	StrictToolSchemas bool
	// Required: Gemini API key from https://makersuite.google.com/
	APIKey string

	// Model to use (default: "gemini-3-flash-preview")
	// Available models:
	// - gemini-3-pro-preview: Most intelligent, $2-4/$12-18 per 1M tokens
	// - gemini-3-flash-preview: Balanced speed/quality, free during preview
	// - gemini-2.5-pro: Complex reasoning, $1.25-2.50/$10-15 per 1M tokens
	// - gemini-2.5-flash: Stable workhorse, $0.30/$2.50 per 1M tokens
	// - gemini-2.5-flash-lite: Fastest/cheapest, $0.10/$0.40 per 1M tokens
	Model string

	// Optional configuration
	MaxTokens         int           // Default: 8192
	Temperature       float64       // Default: 1.0
	Timeout           time.Duration // Default: 60s
	RateLimiterConfig llm.RateLimiterConfig
}

// NewClient creates a new Google Gemini client.
func NewClient(config Config) *Client {
	// Set defaults
	if config.Model == "" {
		config.Model = "gemini-3-flash-preview"
	}
	if config.MaxTokens == 0 {
		config.MaxTokens = 8192
	}
	if config.Temperature == 0 {
		config.Temperature = 1.0
	}
	if config.Timeout == 0 {
		config.Timeout = 60 * time.Second
	}

	// Initialize rate limiter if enabled
	var rateLimiter *llm.RateLimiter
	if config.RateLimiterConfig.Enabled {
		rateLimiter = llm.SharedRateLimiter("gemini|"+llm.CredentialScope(config.APIKey)+"|"+config.Model, config.RateLimiterConfig)
	}

	return &Client{
		strictToolSchemas: config.StrictToolSchemas,
		apiKey:            config.APIKey,
		model:             config.Model,
		maxTokens:         config.MaxTokens,
		temperature:       config.Temperature,
		rateLimiter:       rateLimiter,
		httpClient: &http.Client{
			Timeout: config.Timeout,
		},
	}
}

// Name returns the provider name.
func (c *Client) Name() string {
	return "gemini"
}

// Model returns the model identifier.
func (c *Client) Model() string {
	return c.model
}

// MaxTokens returns the max_tokens this client sends on each request
// (types.MaxTokensReporter). The agent reads it to fit a step in flight
// against the prompt the provider accepts.
func (c *Client) MaxTokens() int { return c.maxTokens }

// Chat sends a conversation to Google Gemini and returns the response.
func (c *Client) Chat(ctx context.Context, messages []llmtypes.Message, tools []shuttle.Tool) (*llmtypes.LLMResponse, error) {
	// Convert tools to Gemini format
	var functionDeclarations []FunctionDeclaration
	nameMap := make(map[string]string) // per request: the client is shared across sessions
	if len(tools) > 0 {
		var err error
		functionDeclarations, err = c.convertTools(ctx, tools, nameMap)
		if err != nil {
			return nil, err
		}
	}

	// Convert messages to Gemini format. The declared functions come first:
	// convertMessages needs them for a tool result whose call is gone.
	contents := convertMessages(messages, nameMap)

	// Build request
	req := &GenerateContentRequest{
		Contents: contents,
		GenerationConfig: GenerationConfig{
			Temperature:     c.temperature,
			MaxOutputTokens: c.maxTokens,
		},
	}

	if len(functionDeclarations) > 0 {
		req.Tools = []Tool{
			{
				FunctionDeclarations: functionDeclarations,
			},
		}
	}

	// Call Gemini API
	resp, err := c.callAPI(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("API call failed: %w", err)
	}

	// Convert response
	out := c.convertResponse(resp, nameMap)
	prov := resp.UsageProvenance()
	out.Metadata = prov.Apply(out.Metadata)
	out.Metadata = c.markCost(prov, out.Metadata)
	return out, nil
}

// markCost sets the cost provenance flags for the CostUSD calculateCost
// computed (see llm.MarkCostProvenance); it never changes CostUSD. The cost
// prices the raw promptTokenCount and the output, not the cache split, so
// those two counters decide whether it was computed from unreported usage.
func (c *Client) markCost(prov llm.UsageProvenance, md map[string]interface{}) map[string]interface{} {
	if !prov.Declared() {
		return md
	}
	_, _, rate := c.rates()
	return llm.MarkCostProvenance(md, rate, prov.Missing(llm.UsageInput, llm.UsageOutput))
}

// callAPI makes the HTTP request to Gemini's API.
func (c *Client) callAPI(ctx context.Context, req *GenerateContentRequest) (*GenerateContentResponse, error) {
	// Build URL
	// Format: https://generativelanguage.googleapis.com/v1beta/models/{model}:generateContent?key={apiKey}
	apiURL := fmt.Sprintf("https://generativelanguage.googleapis.com/v1beta/models/%s:generateContent?key=%s",
		c.model,
		c.apiKey,
	)

	// Marshal request
	body, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal request: %w", err)
	}

	// Send request with rate limiting if enabled. sendOnce rebuilds the
	// http.Request per attempt and surfaces 429 as a throttle error so the
	// limiter's retry fires (and each retry re-sends the full body).
	var httpResp *http.Response
	sendOnce := c.sendOnce(apiURL, body)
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

	// Check status code
	if httpResp.StatusCode != http.StatusOK {
		err := llm.WrapHTTPStatus(httpResp.StatusCode,
			fmt.Errorf("API error (status %d): %s", httpResp.StatusCode, string(respBody)))
		if llm.IsGeminiContextTooLong(httpResp.StatusCode, string(respBody)) {
			return nil, llm.AsContextTooLong(err)
		}
		return nil, err
	}

	// Parse response
	var resp GenerateContentResponse
	if err := json.Unmarshal(respBody, &resp); err != nil {
		return nil, fmt.Errorf("failed to unmarshal response: %w", err)
	}

	// Check for API errors
	if resp.Error != nil {
		err := llm.WrapHTTPStatus(geminiErrorHTTPStatus(resp.Error.Code),
			fmt.Errorf("gemini API error: %s (code: %d)", resp.Error.Message, resp.Error.Code))
		if llm.IsGeminiContextTooLong(geminiErrorHTTPStatus(resp.Error.Code), resp.Error.Message) {
			return nil, llm.AsContextTooLong(err)
		}
		return nil, err
	}

	return &resp, nil
}

// sendOnce returns a closure that builds and sends ONE fresh HTTP request per
// attempt. It must construct a new http.Request each time — a consumed body
// cannot be re-sent, so a retry of a request built once outside the closure
// would go out empty. It also surfaces HTTP 429 as an ERROR carrying any
// server-specified wait (Retry-After and friends): httpClient.Do returns nil
// error for any HTTP status, so without this the rate limiter's retry never
// sees throttling and 429s go straight to the caller un-retried.
func (c *Client) sendOnce(apiURL string, body []byte) func(context.Context) (interface{}, error) {
	return func(ctx context.Context) (interface{}, error) {
		httpReq, err := http.NewRequestWithContext(ctx, "POST", apiURL, bytes.NewReader(body))
		if err != nil {
			return nil, fmt.Errorf("failed to create request: %w", err)
		}
		httpReq.Header.Set("Content-Type", "application/json")
		resp, err := c.httpClient.Do(httpReq)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode == http.StatusTooManyRequests {
			respBody, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			return nil, llm.NewThrottleError(
				fmt.Errorf("API error (status 429): %s", string(respBody)),
				llm.RetryAfterFromHeaders(resp.Header))
		}
		// 500/502/503/504/529: retried by the rate limiter under the throttle
		// budget; status known before any content streams.
		if llm.IsTransientStatus(resp.StatusCode) {
			respBody, _ := io.ReadAll(io.LimitReader(resp.Body, llm.MaxErrorBodyBytes))
			_ = resp.Body.Close()
			return nil, llm.NewTransientError(
				fmt.Errorf("API error (status %d): %s", resp.StatusCode, string(respBody)),
				resp.StatusCode, llm.RetryAfterFromHeaders(resp.Header))
		}
		return resp, nil
	}
}

// convertResponse converts Gemini response to agent format.
// convertResponse converts a Gemini response to the agent format. nameMap is
// this request's sanitized → original tool-name table from convertTools; nil
// leaves function-call names as the API returned them.
func (c *Client) convertResponse(resp *GenerateContentResponse, nameMap map[string]string) *llmtypes.LLMResponse {
	llmResp := &llmtypes.LLMResponse{
		Usage: llmtypes.Usage{
			// InputTokens/TotalTokens exclude cached tokens (loom convention);
			// cost stays on the raw promptTokenCount, which calculateCost prices.
			InputTokens:  resp.UsageMetadata.UncachedPromptTokens(),
			OutputTokens: resp.UsageMetadata.CandidatesTokenCount,
			TotalTokens:  resp.UsageMetadata.UncachedTotalTokens(),
			// Gemini meters cached tokens against rate limits.
			RateLimitTokens: resp.UsageMetadata.MeteredTokens(),
			CostUSD:         c.calculateCost(resp.UsageMetadata.PromptTokenCount, resp.UsageMetadata.CandidatesTokenCount),
			// Gemini implicit caching (automatic since May 2025): map to CacheReadInputTokens for observability.
			// Note: for Gemini, cached tokens still count against rate limits (cost savings only, not rate limit relief).
			CacheReadInputTokens: resp.UsageMetadata.CachedContentTokenCount,
		},
		Metadata: map[string]interface{}{
			"provider": "gemini",
			"model":    c.model,
		},
	}

	if len(resp.Candidates) > 0 {
		candidate := resp.Candidates[0]

		// Map finish_reason to stop_reason
		switch candidate.FinishReason {
		case "STOP":
			llmResp.StopReason = "end_turn"
		case "MAX_TOKENS":
			llmResp.StopReason = "max_tokens"
		case "SAFETY":
			llmResp.StopReason = "content_filter"
		case "RECITATION":
			llmResp.StopReason = "content_filter"
		default:
			llmResp.StopReason = candidate.FinishReason
		}

		// Extract content and tool calls
		for _, part := range candidate.Content.Parts {
			if part.Text != "" {
				llmResp.Content += part.Text
			}

			if part.FunctionCall != nil {
				llmResp.StopReason = "tool_use"
				reversedName := llm.ReverseToolName(nameMap, part.FunctionCall.Name)
				llmResp.ToolCalls = append(llmResp.ToolCalls, llmtypes.ToolCall{
					ID:               newToolCallID(),
					Name:             reversedName,
					Input:            part.FunctionCall.Args,
					ThoughtSignature: part.ThoughtSignature, // Preserve for round-trip
				})
			}
		}
	}

	return llmResp
}

// newToolCallID returns the id loom records for one function call of a
// response. convertResponse and ChatStream call it for each function call
// part.
//
// The client makes every id (llm.NewToolCallID). It does not use the API's
// optional functionCall.id. loom never sends a call id back to Gemini, so the
// API's id would serve no purpose here, and nothing guarantees that it is
// unique across the responses of a turn, or that its characters and length
// suit the provider a session moves to. A made id has all three properties.
// The id is never the tool name: the agent keys a turn's results, the fold
// and a parked approval by this id, and two calls of one tool must not share
// it.
func newToolCallID() string {
	return llm.NewToolCallID()
}

// calculateCost estimates the cost in USD based on token usage.
// Pricing as of 2026-02 (per million tokens, standard tier):
//
// Gemini 3 Pro Preview:
// - Input: $2.00 (≤200k) / $4.00 (>200k)
// - Output: $12.00 (≤200k) / $18.00 (>200k)
//
// Gemini 3 Flash Preview:
// - Free during preview
//
// Gemini 2.5 Pro:
// - Input: $1.25 (≤200k) / $2.50 (>200k)
// - Output: $10.00 (≤200k) / $15.00 (>200k)
//
// Gemini 2.5 Flash:
// - Input: $0.30
// - Output: $2.50
//
// Gemini 2.5 Flash-Lite:
// - Input: $0.10
// - Output: $0.40
//
// Note: Prices may vary. Check https://ai.google.dev/pricing for current rates.
// rates returns the per-million input/output rates calculateCost uses, and
// how they are classified: published (the catalog or a published rate), estimated
// (a client average over pricing tiers), or substitute (a default for a model
// with no listed rate).
func (c *Client) rates() (inputCostPerM, outputCostPerM float64, rate llm.CostRate) {
	// The catalog (pkg/llm/catalog) is the source of truth for pricing. Fall back
	// to the provider-local rates below only for model ids it does not list.
	inputCostPerM, outputCostPerM, ok := catalog.LookupPricing("gemini", c.model)
	if ok {
		return inputCostPerM, outputCostPerM, llm.CostRatePublished
	}
	rate = llm.CostRatePublished
	switch c.model {
	case "gemini-3-pro-preview", "gemini-3-pro":
		// Mid-range average of the ≤200k and >200k tiers: a client estimate,
		// not a published rate. The value is unchanged.
		inputCostPerM = 3.00
		outputCostPerM = 15.00
		rate = llm.CostRateEstimated

	case "gemini-3-flash-preview", "gemini-3-flash":
		// Free during preview
		inputCostPerM = 0.0
		outputCostPerM = 0.0

	case "gemini-2.5-pro":
		// Mid-range average of the ≤200k and >200k tiers: a client estimate.
		// The value is unchanged.
		inputCostPerM = 1.875
		outputCostPerM = 12.50
		rate = llm.CostRateEstimated

	case "gemini-2.5-flash":
		inputCostPerM = 0.30
		outputCostPerM = 2.50

	case "gemini-2.5-flash-lite":
		inputCostPerM = 0.10
		outputCostPerM = 0.40

	default:
		// Default to 2.5 Flash pricing for unknown models
		inputCostPerM = 0.30
		outputCostPerM = 2.50
		rate = llm.CostRateSubstitute
	}
	return inputCostPerM, outputCostPerM, rate
}

func (c *Client) calculateCost(inputTokens, outputTokens int) float64 {
	inputCostPerM, outputCostPerM, _ := c.rates()
	inputCost := float64(inputTokens) * inputCostPerM / 1_000_000
	outputCost := float64(outputTokens) * outputCostPerM / 1_000_000
	return inputCost + outputCost
}

// Conversion helpers

// orphanToolResultPrefix starts the text that carries a tool result with no
// function name (see convertMessages). The Ollama client labels a tool result
// it sends as text the same way.
const orphanToolResultPrefix = "Tool result: "

// convertMessages converts the conversation to Gemini contents. Chat and
// ChatStream call it for every request.
//
// A tool result goes back as a function response under the name of the
// function its call named. The result row holds only the tool use id (a
// message has no tool name of its own), so the walk records each assistant
// row's calls by id and a later tool row looks its call up.
//
// A tool row with an empty id answers the next call with an empty id of the
// nearest assistant row before it that no result has answered, in order
// (llm.EmptyIDCalls). A session that began on another provider can hold such
// rows.
//
// A tool row whose id names no call in the history, or an empty-id row with
// no call left, is sent in one of two ways. A session stored before calls
// had their own ids holds the tool name
// as the id: when the id, sanitized, is a function in declared (this
// request's function declarations, sanitized name to tool name, from
// convertTools), the result goes back as a function response under it, as
// before. Otherwise nothing names the function, and the result goes back as
// text in a user turn (orphanToolResultPrefix and the content). Before calls
// had their own ids the client sent the id as the function name in every
// case; with a made id that would be a name of no declared function.
//
// No call id is sent, on a function call or on a function response, whatever
// its origin (this client, another provider). The id is the key of the name
// lookup and nothing else. loom never sent an id to Gemini. A session that
// began on another provider holds that provider's ids, and whether Gemini
// accepts an id it did not issue is not verified; a refusal would fail every
// later request of the session.
func convertMessages(messages []llmtypes.Message, declared map[string]string) []Content {
	var contents []Content
	// callNames is the declared (sanitized) function name of the call each
	// tool use id names so far in the walk. A later assistant row replaces an
	// earlier entry, so an id that comes back in a later turn names the
	// nearest call before the result.
	callNames := make(map[string]string)
	// emptyIDCalls holds the calls with an empty id of the nearest assistant
	// row that no result has answered yet. A session that began on a
	// provider whose calls can have no id (an Ollama before v0.12.10, an
	// incomplete Azure OpenAI call) holds such calls and results; a result
	// with an empty id answers them in order, by the rule the Ollama client
	// uses.
	var emptyIDCalls llm.EmptyIDCalls

	for _, msg := range messages {
		switch msg.Role {
		case "system":
			// Gemini doesn't have a system role, prepend as user message
			contents = append(contents, Content{
				Role: "user",
				Parts: []Part{
					{Text: "System instruction: " + msg.Content},
				},
			})

		case "user":
			// Check if message has ContentBlocks (multi-modal content with images)
			if len(msg.ContentBlocks) > 0 {
				// Convert content blocks to Gemini parts
				var parts []Part
				for _, block := range msg.ContentBlocks {
					switch block.Type {
					case "text":
						parts = append(parts, Part{Text: block.Text})
					case "image":
						if block.Image != nil && block.Image.Source.Type == "base64" {
							// Gemini uses inlineData for images
							parts = append(parts, Part{
								InlineData: &InlineData{
									MimeType: block.Image.Source.MediaType,
									Data:     block.Image.Source.Data,
								},
							})
						}
						// Note: Gemini doesn't support URL-based images directly
					}
				}
				if len(parts) == 0 {
					// No supported content blocks — fall back to text content if available
					if msg.Content != "" {
						parts = []Part{{Text: msg.Content}}
					} else {
						continue // skip empty messages; Gemini requires at least one part
					}
				}
				contents = append(contents, Content{
					Role:  "user",
					Parts: parts,
				})
			} else {
				// Fallback to plain text (backward compatible)
				if msg.Content == "" {
					continue // skip empty user messages; Gemini requires at least one part
				}
				contents = append(contents, Content{
					Role: "user",
					Parts: []Part{
						{Text: msg.Content},
					},
				})
			}

		case "assistant":
			var parts []Part
			emptyIDCalls.Reset()

			if msg.Content != "" {
				parts = append(parts, Part{Text: msg.Content})
			}

			// Add tool calls as function call parts
			for _, tc := range msg.ToolCalls {
				name := llm.SanitizeToolName(tc.Name)
				if tc.ID != "" {
					callNames[tc.ID] = name
				} else {
					emptyIDCalls.Add(name)
				}
				parts = append(parts, Part{
					FunctionCall: &FunctionCall{
						Name: name,
						Args: tc.Input,
					},
					ThoughtSignature: tc.ThoughtSignature, // Echo back verbatim for Gemini 3+
				})
			}

			if len(parts) == 0 {
				continue // skip empty assistant turns; Gemini requires at least one part
			}
			contents = append(contents, Content{
				Role:  "model", // Gemini uses "model" instead of "assistant"
				Parts: parts,
			})

		case "tool":
			// Tool results as function response, under the name of the call
			// the tool use id names.
			name, found := callNames[msg.ToolUseID]
			if !found && msg.ToolUseID == "" {
				// A result with no id answers the next call with no id of
				// the assistant row before it.
				name, found = emptyIDCalls.Next()
			}
			if !found {
				// No call with this id is in the history. In a session stored
				// before calls had their own ids, the id is the tool name;
				// it is one when, sanitized as a call's name is, it names a
				// function this request declares.
				if oldStyle := llm.SanitizeToolName(msg.ToolUseID); oldStyle != "" {
					if _, isDeclared := declared[oldStyle]; isDeclared {
						name, found = oldStyle, true
					}
				}
			}
			if !found {
				// Nothing names the function: the message holds no tool name,
				// and the id is one the client made, one of another provider,
				// or empty with no call left. A function response under the
				// id would carry a
				// name that no declaration and no call of this request has.
				// Send the result as text, whole, so the model still has it.
				zap.L().Warn("gemini: a tool result names no call in the history and no declared function; sending it as text",
					zap.String("tool_use_id", msg.ToolUseID))
				contents = append(contents, Content{
					Role:  "user",
					Parts: []Part{{Text: orphanToolResultPrefix + msg.Content}},
				})
				continue
			}
			contents = append(contents, Content{
				Role: "function", // Gemini uses "function" for tool results
				Parts: []Part{
					{
						FunctionResponse: &FunctionResponse{
							Name: name,
							Response: map[string]interface{}{
								"result": msg.Content,
							},
						},
					},
				},
			})
		}
	}

	return contents
}

func (c *Client) convertTools(ctx context.Context, tools []shuttle.Tool, nameMap map[string]string) ([]FunctionDeclaration, error) {
	var declarations []FunctionDeclaration

	for _, tool := range tools {
		originalName := tool.Name()
		schema := tool.InputSchema()
		keep, err := c.schemaPolicy.Check(ctx, originalName, c.strictToolSchemas, validateGeminiToolSchema(schema))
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

		decl := FunctionDeclaration{
			Name:        sanitizedName,
			Description: tool.Description(),
		}

		if schema != nil {
			root := *schema
			if root.Type == "" {
				root.Type = "object"
			}
			decl.Parameters = convertSchema(&root)
		}

		declarations = append(declarations, decl)
	}

	return declarations, nil
}

func validateGeminiToolSchema(schema *shuttle.JSONSchema) error {
	if err := llm.ValidateToolSchema(schema); err != nil {
		return err
	}
	if schema == nil {
		return nil
	}
	if schema.Type != "" && !strings.EqualFold(schema.Type, "object") {
		return fmt.Errorf("gemini tool schema root must be an object, got %q", schema.Type)
	}
	for _, keyword := range []struct {
		name    string
		present bool
	}{{"anyOf", len(schema.AnyOf) > 0}, {"oneOf", len(schema.OneOf) > 0}, {"allOf", len(schema.AllOf) > 0}, {"not", schema.Not != nil}, {"enum", len(schema.Enum) > 0}} {
		if keyword.present {
			return fmt.Errorf("unsupported Gemini tool schema root %s; place the constraint inside an object property", keyword.name)
		}
	}
	return validateGeminiNestedComposites(schema, "$")
}

func validateGeminiNestedComposites(schema *shuttle.JSONSchema, path string) error {
	if schema == nil {
		return nil
	}
	for _, keyword := range []struct {
		name    string
		present bool
	}{{"oneOf", len(schema.OneOf) > 0}, {"allOf", len(schema.AllOf) > 0}, {"not", schema.Not != nil}} {
		if keyword.present {
			return fmt.Errorf("unsupported Gemini tool schema %s at %s", keyword.name, path)
		}
	}
	propertyNames := make([]string, 0, len(schema.Properties))
	for name := range schema.Properties {
		propertyNames = append(propertyNames, name)
	}
	sort.Strings(propertyNames)
	for _, name := range propertyNames {
		property := schema.Properties[name]
		if err := validateGeminiNestedComposites(property, fmt.Sprintf("%s.properties[%q]", path, name)); err != nil {
			return err
		}
	}
	if err := validateGeminiNestedComposites(schema.Items, path+".items"); err != nil {
		return err
	}
	for index, branch := range schema.AnyOf {
		if err := validateGeminiNestedComposites(branch, fmt.Sprintf("%s.anyOf[%d]", path, index)); err != nil {
			return err
		}
	}
	return nil
}

func convertSchemaProperties(props map[string]*shuttle.JSONSchema) map[string]Schema {
	if props == nil {
		return nil
	}

	result := make(map[string]Schema)
	for key, schema := range props {
		result[key] = convertSchema(schema)
	}

	return result
}

func convertSchema(schema *shuttle.JSONSchema) Schema {
	return convertSchemaWithInference(schema, true)
}

func convertSchemaWithInference(schema *shuttle.JSONSchema, inferCurrentType bool) Schema {
	if schema == nil {
		return Schema{}
	}
	result := Schema{
		Type:        schema.Type,
		Description: schema.Description,
		Properties:  convertSchemaProperties(schema.Properties),
		Required:    schema.Required,
		Enum:        schema.Enum,
		Default:     schema.Default,
		Format:      schema.Format,
		Pattern:     schema.Pattern,
		Minimum:     schema.Minimum,
		Maximum:     schema.Maximum,
		MinLength:   schema.MinLength,
		MaxLength:   schema.MaxLength,
	}
	if inferCurrentType && result.Type == "" && len(schema.AnyOf) == 0 {
		result.Type = llm.InferSchemaType(schema)
	}
	if schema.Items != nil {
		item := convertSchema(schema.Items)
		result.Items = &item
	}
	for _, alternative := range schema.AnyOf {
		result.AnyOf = append(result.AnyOf, convertSchemaWithInference(alternative, false))
	}
	result.Type = strings.ToUpper(result.Type)
	result.Format = geminiSchemaFormat(result.Type, result.Format)
	return result
}

func geminiSchemaFormat(schemaType, format string) string {
	switch schemaType {
	case "STRING":
		if format == "enum" || format == "date-time" {
			return format
		}
	case "INTEGER":
		if format == "int32" || format == "int64" {
			return format
		}
	case "NUMBER":
		if format == "float" || format == "double" {
			return format
		}
	}
	return ""
}

// ChatStream implements token-by-token streaming for Google Gemini.
// This method uses Gemini's streamGenerateContent endpoint to stream tokens
// as they are generated. The tokenCallback is called for each token received.
func (c *Client) ChatStream(ctx context.Context, messages []llmtypes.Message,
	tools []shuttle.Tool, tokenCallback llmtypes.TokenCallback) (*llmtypes.LLMResponse, error) {

	// 1. Build request body (reuse existing message and tool conversion).
	// The declared functions come first: convertMessages needs them for a
	// tool result whose call is gone.
	var functionDeclarations []FunctionDeclaration
	nameMap := make(map[string]string) // per request: the client is shared across sessions
	if len(tools) > 0 {
		var err error
		functionDeclarations, err = c.convertTools(ctx, tools, nameMap)
		if err != nil {
			return nil, err
		}
	}
	contents := convertMessages(messages, nameMap)

	req := &GenerateContentRequest{
		Contents: contents,
		GenerationConfig: GenerationConfig{
			Temperature:     c.temperature,
			MaxOutputTokens: c.maxTokens,
		},
	}

	if len(functionDeclarations) > 0 {
		req.Tools = []Tool{
			{
				FunctionDeclarations: functionDeclarations,
			},
		}
	}

	// 2. Build streaming URL (uses :streamGenerateContent instead of :generateContent)
	apiURL := fmt.Sprintf("https://generativelanguage.googleapis.com/v1beta/models/%s:streamGenerateContent?key=%s&alt=sse",
		c.model,
		c.apiKey,
	)

	// Marshal request
	body, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal request: %w", err)
	}

	// Send request with rate limiting if enabled. sendOnce rebuilds the
	// http.Request per attempt and surfaces 429 as a throttle error so the
	// limiter's retry fires (and each retry re-sends the full body).
	var httpResp *http.Response
	sendOnce := c.sendOnce(apiURL, body)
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
		err := llm.WrapHTTPStatus(httpResp.StatusCode,
			fmt.Errorf("API error (status %d): %s", httpResp.StatusCode, string(respBody)))
		if llm.IsGeminiContextTooLong(httpResp.StatusCode, string(respBody)) {
			return nil, llm.AsContextTooLong(err)
		}
		return nil, err
	}

	// 3. Process Server-Sent Events stream
	var contentBuffer strings.Builder
	usage := llmtypes.Usage{}
	// Raw promptTokenCount / totalTokenCount (cache-inclusive) from the last usage chunk.
	var promptTokens, rawTotalTokens int
	// Usage report of the stream: every counter unreported until a chunk
	// carries usageMetadata fields, then the last such chunk's fields and
	// values. It is kept apart from usage, which takes a chunk's counts only
	// when it has a total and may then be overwritten by the chunk-count
	// fallback below.
	streamReport := llm.NewUsageReport(UsageMetadata{}.Provenance(), llmtypes.Usage{})
	var finishReason string
	tokenCount := 0
	var toolCalls []llmtypes.ToolCall

	scanner := bufio.NewScanner(httpResp.Body)
	// A gateway may coalesce a whole response (or an error echoing the request)
	// into one SSE line; the Scanner default 64KB line cap aborts the stream.
	// Grown on demand, so steady-state memory is unchanged.
	scanner.Buffer(make([]byte, 0, 64<<10), 8<<20)
	for scanner.Scan() {
		line := scanner.Text()

		// SSE format: "data: <json>"
		if !strings.HasPrefix(line, "data: ") {
			continue
		}

		// Extract JSON data after "data: "
		jsonData := strings.TrimPrefix(line, "data: ")

		// Parse streaming chunk
		var chunk GenerateContentResponse
		if err := json.Unmarshal([]byte(jsonData), &chunk); err != nil {
			// Skip malformed chunks but continue processing
			continue
		}

		// Check for API errors
		if chunk.Error != nil {
			err := llm.WrapHTTPStatus(geminiErrorHTTPStatus(chunk.Error.Code),
				fmt.Errorf("gemini API error: %s (code: %d)", chunk.Error.Message, chunk.Error.Code))
			if llm.IsGeminiContextTooLong(geminiErrorHTTPStatus(chunk.Error.Code), chunk.Error.Message) {
				return nil, llm.AsContextTooLong(err)
			}
			return nil, err
		}

		if len(chunk.Candidates) > 0 {
			candidate := chunk.Candidates[0]

			// Extract text content from parts
			for _, part := range candidate.Content.Parts {
				if part.Text != "" {
					token := part.Text
					contentBuffer.WriteString(token)
					tokenCount++

					// Call token callback (non-blocking)
					if tokenCallback != nil {
						tokenCallback(token)
					}
				}

				// Extract tool calls. A function-call part never reaches
				// tokenCallback (text only); report it as stream activity.
				if part.FunctionCall != nil {
					reversedName := llm.ReverseToolName(nameMap, part.FunctionCall.Name)
					callID := newToolCallID()
					toolCalls = append(toolCalls, llmtypes.ToolCall{
						ID:               callID,
						Name:             reversedName,
						Input:            part.FunctionCall.Args,
						ThoughtSignature: part.ThoughtSignature, // Preserve for round-trip
					})
					// Gemini delivers each function call complete in one part, so
					// the progress event reports the full argument size at once.
					argsJSON, _ := json.Marshal(part.FunctionCall.Args)
					llmtypes.NotifyToolInputProgress(ctx, llmtypes.ToolInputProgress{
						Index:      len(toolCalls) - 1,
						ToolCallID: callID,
						ToolName:   reversedName,
						Bytes:      len(argsJSON),
					})
					llmtypes.NotifyStreamActivity(ctx)
				}
			}

			// Extract finish reason
			if candidate.FinishReason != "" {
				finishReason = candidate.FinishReason
			}
		}

		// Extract usage metadata
		if chunk.UsageMetadata.TotalTokenCount > 0 {
			promptTokens = chunk.UsageMetadata.PromptTokenCount
			rawTotalTokens = chunk.UsageMetadata.TotalTokenCount
			usage.InputTokens = chunk.UsageMetadata.UncachedPromptTokens()
			usage.OutputTokens = chunk.UsageMetadata.CandidatesTokenCount
			usage.TotalTokens = chunk.UsageMetadata.UncachedTotalTokens()
			usage.RateLimitTokens = chunk.UsageMetadata.MeteredTokens()
			// Track Gemini implicit cache hits for observability
			usage.CacheReadInputTokens = chunk.UsageMetadata.CachedContentTokenCount
		}
		if chunk.UsageMetadata.hasFields() {
			streamReport.Merge(chunk.UsageMetadata.report())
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

	// 4. Build final response
	if rawTotalTokens == 0 {
		usage.OutputTokens = tokenCount
		usage.TotalTokens = tokenCount
		// The chunk count is the client estimate, not a token count the
		// provider reported: the values stay (cost and capacity accounting
		// read them), and the provenance says what they are. A counter the
		// provider reported without a total keeps its reported value in the
		// report.
		streamReport.MarkChunkCountFallback(tokenCount, llm.UsageOutput, llm.UsageTotal)
	}
	// Cost and the rate limiter take the raw promptTokenCount: calculateCost is
	// cache-blind, and Gemini cached tokens still count against rate limits.
	usage.CostUSD = c.calculateCost(promptTokens, usage.OutputTokens)

	// Record token usage for rate limiter metrics
	if c.rateLimiter != nil {
		totalTokens := int64(promptTokens + usage.OutputTokens)
		c.rateLimiter.RecordTokenUsage(totalTokens)
	}

	// Map finish_reason to stop_reason
	var stopReason string
	switch finishReason {
	case "STOP":
		stopReason = "end_turn"
	case "MAX_TOKENS":
		stopReason = "max_tokens"
	case "SAFETY", "RECITATION":
		stopReason = "content_filter"
	default:
		stopReason = finishReason
	}

	// Set stop reason for tool calls
	if len(toolCalls) > 0 {
		stopReason = "tool_use"
	}

	return &llmtypes.LLMResponse{
		Content:    contentBuffer.String(),
		StopReason: stopReason,
		Usage:      usage,
		ToolCalls:  toolCalls,
		Metadata: c.markCost(streamReport.CostProvenance(usage), streamReport.Apply(map[string]interface{}{
			"provider":  "gemini",
			"model":     c.model,
			"streaming": true,
		}, usage)),
	}, nil
}

// Ensure Client implements LLMProvider interface.
var _ llmtypes.LLMProvider = (*Client)(nil)

// Ensure Client implements StreamingLLMProvider interface.
var _ llmtypes.StreamingLLMProvider = (*Client)(nil)

func geminiErrorHTTPStatus(code int) int {
	if code >= 100 && code < 600 {
		return code
	}
	return 0
}
