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
package bedrock

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime"
	bedrocktypes "github.com/aws/aws-sdk-go-v2/service/bedrockruntime/types"
	"github.com/aws/smithy-go/auth/bearer"
	"github.com/teradata-labs/loom/pkg/llm"
	"github.com/teradata-labs/loom/pkg/llm/catalog"
	llmtypes "github.com/teradata-labs/loom/pkg/llm/types"
	"github.com/teradata-labs/loom/pkg/shuttle"
	"go.uber.org/zap"
)

// Global rate limiter shared across all Bedrock clients.
// This ensures all agents using Bedrock coordinate through a single rate limiter,
// preventing AWS Bedrock throttling when multiple agents make concurrent requests.
// Client implements the LLMProvider interface for AWS Bedrock.
type Client struct {
	schemaPolicy      llm.ToolSchemaPolicy
	strictToolSchemas bool
	client            *bedrockruntime.Client
	modelID           string
	region            string
	maxTokens         int
	temperature       float64
	// useConverse selects AWS's model-agnostic Converse API over the Anthropic
	// Messages payload. Anthropic models take the native payload (it carries
	// thinking blocks and cache_control, which Converse does not expose the same
	// way); every other family — DeepSeek, Z.AI, Qwen, Mistral — only understands
	// Converse, and answering them in Anthropic's schema silently loses tool
	// arguments. Set by NewClientForModel, the single routing authority.
	useConverse bool
	// rateLimiter handles request rate limiting to prevent AWS throttling
	rateLimiter *llm.RateLimiter
}

// Config holds configuration for the Bedrock client.
type Config struct {
	StrictToolSchemas bool
	// AWS Configuration
	Region          string // Required: AWS region (e.g., us-east-1, us-west-2)
	AccessKeyID     string // Optional: if not using IAM role/profile
	SecretAccessKey string // Optional: if not using IAM role/profile
	SessionToken    string // Optional: for temporary credentials
	Profile         string // Optional: AWS profile name from ~/.aws/config
	BearerToken     string // Optional: bearer token for IAM Identity Center / SSO auth (bypasses SigV4)

	// Model Configuration
	ModelID     string  // Default: us.anthropic.claude-sonnet-4-5-20250929-v1:0
	MaxTokens   int     // Default: 4096
	Temperature float64 // Default: 1.0
	// ThinkingLevel requests extended thinking ("", "none" = off). Adaptive
	// (summarized) on 4.6+/5 model ids, budget tiers on older ones.
	ThinkingLevel string

	// Rate Limiting Configuration
	RateLimiterConfig llm.RateLimiterConfig // Optional: rate limiting config (enables automatic throttle handling)
}

// Default Bedrock configuration values.
// Can be overridden via environment variables:
//   - AWS_BEDROCK_MODEL_ID / LOOM_LLM_BEDROCK_MODEL_ID
//   - AWS_DEFAULT_REGION / LOOM_LLM_BEDROCK_REGION
const (
	// DefaultBedrockModelID uses Claude Sonnet 4.5 with cross-region inference profile (us.* prefix)
	DefaultBedrockModelID     = "us.anthropic.claude-sonnet-4-5-20250929-v1:0"
	DefaultBedrockRegion      = "us-west-2"
	DefaultBedrockMaxTokens   = 4096
	DefaultBedrockTemperature = 1.0
)

// NewClient creates a new Bedrock client.
func NewClient(cfg Config) (*Client, error) {
	// Set defaults - check environment variables first
	if cfg.ModelID == "" {
		if envModel := os.Getenv("AWS_BEDROCK_MODEL_ID"); envModel != "" {
			cfg.ModelID = envModel
		} else if envModel := os.Getenv("LOOM_LLM_BEDROCK_MODEL_ID"); envModel != "" {
			cfg.ModelID = envModel
		} else {
			cfg.ModelID = DefaultBedrockModelID
		}
	}
	if cfg.Region == "" {
		if envRegion := os.Getenv("AWS_DEFAULT_REGION"); envRegion != "" {
			cfg.Region = envRegion
		} else if envRegion := os.Getenv("LOOM_LLM_BEDROCK_REGION"); envRegion != "" {
			cfg.Region = envRegion
		} else {
			cfg.Region = DefaultBedrockRegion
		}
	}
	if cfg.MaxTokens == 0 {
		cfg.MaxTokens = DefaultBedrockMaxTokens
	}
	if cfg.Temperature == 0 {
		cfg.Temperature = DefaultBedrockTemperature
	}

	// Build AWS config.
	// Bearer token is highest priority — skip SigV4 credential loading entirely.
	var awsCfg aws.Config
	var err error

	if cfg.BearerToken != "" {
		// Option 0: Bearer token (bypasses SigV4 — no credentials needed)
		awsCfg, err = config.LoadDefaultConfig(context.Background(),
			config.WithRegion(cfg.Region),
		)
	} else if cfg.AccessKeyID != "" && cfg.SecretAccessKey != "" {
		// Option 1: Explicit credentials provided
		awsCfg, err = config.LoadDefaultConfig(context.Background(),
			config.WithRegion(cfg.Region),
			config.WithCredentialsProvider(credentials.NewStaticCredentialsProvider(
				cfg.AccessKeyID,
				cfg.SecretAccessKey,
				cfg.SessionToken,
			)),
		)
	} else if cfg.Profile != "" {
		// Option 2: Use named profile
		awsCfg, err = config.LoadDefaultConfig(context.Background(),
			config.WithRegion(cfg.Region),
			config.WithSharedConfigProfile(cfg.Profile),
		)
	} else {
		// Option 3: Use default credentials chain (IAM role, env vars, profile)
		awsCfg, err = config.LoadDefaultConfig(context.Background(),
			config.WithRegion(cfg.Region),
		)
	}

	if err != nil {
		return nil, fmt.Errorf("failed to load AWS config: %w", err)
	}

	// When bearer token is set programmatically, configure it on the aws.Config
	// so the bedrockruntime client uses bearer auth instead of SigV4 signing.
	// This is consistent with client_sdk.go and makes the token visible in
	// the config object for debugging.
	if cfg.BearerToken != "" {
		token := cfg.BearerToken
		awsCfg.BearerAuthTokenProvider = bearer.TokenProviderFunc(
			func(ctx context.Context) (bearer.Token, error) {
				return bearer.Token{Value: token}, nil
			},
		)
		awsCfg.AuthSchemePreference = []string{"httpBearerAuth"}
	}

	// Initialize rate limiter - shared per (region, model) quota boundary.
	// This prevents AWS throttling when multiple agents make concurrent requests.
	var rateLimiter *llm.RateLimiter
	if cfg.RateLimiterConfig.Enabled {
		// Build config with defaults for missing values
		rlCfg := llm.DefaultRateLimiterConfig()
		if cfg.RateLimiterConfig.Logger != nil {
			rlCfg.Logger = cfg.RateLimiterConfig.Logger
		}
		if cfg.RateLimiterConfig.RequestsPerSecond > 0 {
			rlCfg.RequestsPerSecond = cfg.RateLimiterConfig.RequestsPerSecond
		}
		if cfg.RateLimiterConfig.TokensPerMinute > 0 {
			rlCfg.TokensPerMinute = cfg.RateLimiterConfig.TokensPerMinute
		}
		if cfg.RateLimiterConfig.BurstCapacity > 0 {
			rlCfg.BurstCapacity = cfg.RateLimiterConfig.BurstCapacity
		}
		if cfg.RateLimiterConfig.MinDelay > 0 {
			rlCfg.MinDelay = cfg.RateLimiterConfig.MinDelay
		}
		if cfg.RateLimiterConfig.MaxRetries > 0 {
			rlCfg.MaxRetries = cfg.RateLimiterConfig.MaxRetries
		}
		if cfg.RateLimiterConfig.RetryBackoff > 0 {
			rlCfg.RetryBackoff = cfg.RateLimiterConfig.RetryBackoff
		}
		if cfg.RateLimiterConfig.QueueTimeout > 0 {
			rlCfg.QueueTimeout = cfg.RateLimiterConfig.QueueTimeout
		}

		rateLimiter = llm.SharedRateLimiter("bedrock|"+cfg.Region+"|"+cfg.ModelID, rlCfg)
	}

	return &Client{
		strictToolSchemas: cfg.StrictToolSchemas,
		client:            bedrockruntime.NewFromConfig(awsCfg),
		modelID:           cfg.ModelID,
		region:            cfg.Region,
		maxTokens:         cfg.MaxTokens,
		temperature:       cfg.Temperature,
		rateLimiter:       rateLimiter,
	}, nil
}

// Name returns the provider name.
func (c *Client) Name() string {
	return "bedrock"
}

// Model returns the model identifier.
func (c *Client) Model() string {
	return c.modelID
}

// MaxTokens returns the max_tokens this client sends on each request
// (types.MaxTokensReporter). The agent reads it to fit a step in flight
// against the prompt the provider accepts.
func (c *Client) MaxTokens() int { return c.maxTokens }

// runtimeCallError wraps the error of one Bedrock runtime call (InvokeModel or
// Converse) for Chat's caller. Bedrock's refusal of a prompt over the model's
// window is marked llm.ErrContextTooLong (llm.IsBedrockContextTooLong), as the
// Anthropic-SDK client marks it: the agent's recovery (relief pass, then the
// step's results replaced) runs only on that error, and without the mark a
// refused step on a Converse model ended the turn. Any other error is wrapped
// as before.
func runtimeCallError(what string, err error) error {
	wrapped := fmt.Errorf("%s: %w", what, err)
	if llm.IsBedrockContextTooLong(err) {
		return llm.AsContextTooLong(wrapped)
	}
	return wrapped
}

// Chat sends a conversation to Bedrock and returns the response.
func (c *Client) Chat(ctx context.Context, messages []llmtypes.Message, tools []shuttle.Tool) (*llmtypes.LLMResponse, error) {
	// Non-Anthropic models speak Converse only; the Anthropic Messages payload
	// below would return tool calls whose arguments never decode.
	if c.useConverse {
		return c.ChatConverse(ctx, messages, tools)
	}

	// Extract system messages and convert to Bedrock format
	systemPrompt, apiMessages := c.convertMessages(messages)

	// Validate that we have at least one message (Bedrock requires non-empty messages array)
	if len(apiMessages) == 0 {
		return nil, fmt.Errorf("no valid messages to send (messages may be empty)")
	}

	// Build request (Bedrock uses Anthropic's message format)
	// AWS docs: anthropic_version MUST be "bedrock-2023-05-31" for all Claude models
	request := map[string]interface{}{
		"anthropic_version": "bedrock-2023-05-31",
		"max_tokens":        c.maxTokens,
		"temperature":       c.temperature,
		"messages":          apiMessages,
	}

	// Add system prompt if present (Anthropic Messages API requires separate system field)
	if systemPrompt != "" {
		request["system"] = systemPrompt
	}

	// Add tools if provided. The sanitized → original tool-name map is per
	// request: the client is shared across sessions (server provider pool).
	nameMap := make(map[string]string)
	if len(tools) > 0 {
		apiTools, err := c.convertTools(ctx, tools, nameMap)
		if err != nil {
			return nil, err
		}
		if len(apiTools) > 0 {
			request["tools"] = apiTools
		}
	}

	// Marshal request
	body, err := json.Marshal(request)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal request: %w", err)
	}

	// Debug logging if LOOM_DEBUG_BEDROCK is set
	if os.Getenv("LOOM_DEBUG_BEDROCK") == "1" {
		fmt.Printf("\n=== BEDROCK REQUEST ===\n")
		fmt.Printf("Model: %s\n", c.modelID)
		var prettyRequest map[string]interface{}
		_ = json.Unmarshal(body, &prettyRequest)
		prettyJSON, _ := json.MarshalIndent(prettyRequest, "", "  ")
		fmt.Printf("%s\n", prettyJSON)
		fmt.Printf("=== END REQUEST ===\n\n")
	}

	// Call Bedrock with rate limiting if configured
	var output *bedrockruntime.InvokeModelOutput
	if c.rateLimiter != nil {
		// Use rate limiter with automatic retry on throttling
		result, err := c.rateLimiter.Do(ctx, func(ctx context.Context) (interface{}, error) {
			return c.client.InvokeModel(ctx, &bedrockruntime.InvokeModelInput{
				ModelId:     aws.String(c.modelID),
				Body:        body,
				ContentType: aws.String("application/json"),
			})
		})
		if err != nil {
			return nil, runtimeCallError("bedrock invocation failed", err)
		}
		output = result.(*bedrockruntime.InvokeModelOutput)
	} else {
		// Direct call without rate limiting
		output, err = c.client.InvokeModel(ctx, &bedrockruntime.InvokeModelInput{
			ModelId:     aws.String(c.modelID),
			Body:        body,
			ContentType: aws.String("application/json"),
		})
		if err != nil {
			return nil, runtimeCallError("bedrock invocation failed", err)
		}
	}

	// Debug logging if LOOM_DEBUG_BEDROCK is set
	if os.Getenv("LOOM_DEBUG_BEDROCK") == "1" {
		fmt.Printf("\n=== BEDROCK RESPONSE ===\n")
		var prettyResponse map[string]interface{}
		_ = json.Unmarshal(output.Body, &prettyResponse)
		prettyJSON, _ := json.MarshalIndent(prettyResponse, "", "  ")
		fmt.Printf("%s\n", prettyJSON)
		fmt.Printf("=== END RESPONSE ===\n\n")
	}

	// Parse response
	var response bedrockResponse
	if err := json.Unmarshal(output.Body, &response); err != nil {
		return nil, fmt.Errorf("failed to unmarshal response: %w", err)
	}

	// Convert to agent format
	llmResp := c.convertResponse(&response, nameMap)
	// The cost is computed from the response's cache counts, and types.Usage
	// carries them (convertResponse), so the cost flags and the span both
	// follow the presence of each counter in the response.
	prov := response.usageProvenance()
	llmResp.Metadata = markBedrockCost(c.modelID,
		response.Usage.InputTokens+response.Usage.CacheReadInputTokens+response.Usage.CacheCreationInputTokens,
		prov, llmResp.Metadata)
	llmResp.Metadata = prov.Apply(llmResp.Metadata)

	// Record token usage for rate limiter metrics
	if c.rateLimiter != nil {
		totalTokens := int64(response.Usage.InputTokens + response.Usage.OutputTokens)
		c.rateLimiter.RecordTokenUsage(totalTokens)
	}

	return llmResp, nil
}

// chatStreamDisabled is the streaming implementation, currently disabled due to
// a bug in Bedrock's InvokeModelWithResponseStream API where tool input parameters
// are not streamed correctly (empty input_json_delta events).
// Use non-streaming Chat() method instead until this is resolved.
//
//nolint:unused // Intentionally disabled until AWS fixes InvokeModelWithResponseStream bug
func (c *Client) chatStreamDisabled(ctx context.Context, messages []llmtypes.Message,
	tools []shuttle.Tool, tokenCallback llmtypes.TokenCallback) (*llmtypes.LLMResponse, error) {

	// 1. Build request body (extract system messages and convert to Bedrock format)
	systemPrompt, apiMessages := c.convertMessages(messages)

	// AWS docs: anthropic_version MUST be "bedrock-2023-05-31" for all Claude models
	request := map[string]interface{}{
		"anthropic_version": "bedrock-2023-05-31",
		"max_tokens":        c.maxTokens,
		"temperature":       c.temperature,
		"messages":          apiMessages,
	}

	// Add system prompt if present (Anthropic Messages API requires separate system field)
	if systemPrompt != "" {
		request["system"] = systemPrompt
	}

	// Add tools if provided. The sanitized → original tool-name map is per
	// request: the client is shared across sessions (server provider pool).
	nameMap := make(map[string]string)
	if len(tools) > 0 {
		apiTools, err := c.convertTools(ctx, tools, nameMap)
		if err != nil {
			return nil, err
		}
		if len(apiTools) > 0 {
			request["tools"] = apiTools
		}
	}

	// Marshal request
	body, err := json.Marshal(request)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal request: %w", err)
	}

	// 2. Use InvokeModelWithResponseStream instead of InvokeModel
	var output *bedrockruntime.InvokeModelWithResponseStreamOutput
	if c.rateLimiter != nil {
		// Use rate limiter with automatic retry on throttling
		result, err := c.rateLimiter.Do(ctx, func(ctx context.Context) (interface{}, error) {
			return c.client.InvokeModelWithResponseStream(ctx,
				&bedrockruntime.InvokeModelWithResponseStreamInput{
					ModelId:     aws.String(c.modelID),
					Body:        body,
					ContentType: aws.String("application/json"),
				})
		})
		if err != nil {
			return nil, fmt.Errorf("failed to start stream: %w", err)
		}
		output = result.(*bedrockruntime.InvokeModelWithResponseStreamOutput)
	} else {
		// Direct call without rate limiting
		output, err = c.client.InvokeModelWithResponseStream(ctx,
			&bedrockruntime.InvokeModelWithResponseStreamInput{
				ModelId:     aws.String(c.modelID),
				Body:        body,
				ContentType: aws.String("application/json"),
			})
		if err != nil {
			return nil, fmt.Errorf("failed to start stream: %w", err)
		}
	}

	// 3. Process event stream
	buffer := strings.Builder{}
	usage := llmtypes.Usage{}
	var stopReason string
	tokenCount := 0
	var toolCalls []llmtypes.ToolCall
	// Track tool input JSON as it streams in (indexed by content block index)
	toolInputBuffers := make(map[int]*strings.Builder)

	for event := range output.GetStream().Events() {
		switch e := event.(type) {
		case *bedrocktypes.ResponseStreamMemberChunk:
			// Parse chunk (Bedrock sends JSON chunks)
			var chunk bedrockStreamChunk
			if err := json.Unmarshal(e.Value.Bytes, &chunk); err != nil {
				// Skip malformed chunks but continue processing
				continue
			}

			// Handle content delta (text streaming)
			if chunk.Type == "content_block_delta" && chunk.Delta.Text != "" {
				token := chunk.Delta.Text
				buffer.WriteString(token)
				tokenCount++

				// Call token callback (non-blocking)
				if tokenCallback != nil {
					tokenCallback(token)
				}

				// Check context cancellation
				select {
				case <-ctx.Done():
					return nil, ctx.Err()
				default:
				}
			}

			// Handle content block start (for tool use)
			if chunk.Type == "content_block_start" && chunk.ContentBlock.Type == "tool_use" {
				// Start tracking a new tool call with empty input (will be populated from deltas)
				toolCall := llmtypes.ToolCall{
					ID:    chunk.ContentBlock.ID,
					Name:  chunk.ContentBlock.Name,
					Input: make(map[string]interface{}), // Initialize to empty map (never nil)
				}
				toolCalls = append(toolCalls, toolCall)
				// Initialize buffer for this tool's input JSON
				toolInputBuffers[chunk.Index] = &strings.Builder{}
			}

			// Handle tool input delta (accumulate JSON for tool parameters)
			if chunk.Type == "content_block_delta" && chunk.Delta.Type == "input_json_delta" {
				// Tool-input deltas never reach tokenCallback (text only);
				// report them as stream activity, then accumulate the JSON.
				llmtypes.NotifyStreamActivity(ctx)
				if buf, exists := toolInputBuffers[chunk.Index]; exists {
					buf.WriteString(chunk.Delta.Text)
				}
			}

			// Handle content block stop (finalize tool input)
			if chunk.Type == "content_block_stop" {
				// If we have accumulated input JSON for this block, parse it
				if buf, exists := toolInputBuffers[chunk.Index]; exists && buf.Len() > 0 {
					var input map[string]interface{}
					if err := json.Unmarshal([]byte(buf.String()), &input); err == nil {
						// Update the tool call with parsed input
						if chunk.Index < len(toolCalls) {
							toolCalls[chunk.Index].Input = input
						}
					}
					// Clean up buffer
					delete(toolInputBuffers, chunk.Index)
				}
			}

			// Handle message stop
			if chunk.Type == "message_stop" {
				stopReason = chunk.StopReason
			}

			// Handle usage data (comes in message_delta events)
			if chunk.Type == "message_delta" && chunk.Usage != nil {
				usage.OutputTokens = chunk.Usage.OutputTokens
			}

			// Handle usage data (alternative: in message_stop)
			if chunk.Type == "message_stop" && chunk.Usage != nil {
				usage.InputTokens = chunk.Usage.InputTokens
				usage.OutputTokens = chunk.Usage.OutputTokens
			}
		}
	}

	// 4. Build final response
	// If output tokens not set by stream, use our token count
	if usage.OutputTokens == 0 {
		usage.OutputTokens = tokenCount
	}
	usage.TotalTokens = usage.InputTokens + usage.OutputTokens
	usage.CostUSD = c.calculateCost(usage.InputTokens, usage.OutputTokens,
		usage.CacheReadInputTokens, usage.CacheCreationInputTokens)

	// Record token usage for rate limiter metrics
	if c.rateLimiter != nil {
		totalTokens := int64(usage.InputTokens + usage.OutputTokens)
		c.rateLimiter.RecordTokenUsage(totalTokens)
	}

	// Map sanitized tool names back to original names
	for i := range toolCalls {
		if originalName, exists := nameMap[toolCalls[i].Name]; exists {
			toolCalls[i].Name = originalName
		}
	}

	return &llmtypes.LLMResponse{
		Content:    buffer.String(),
		StopReason: stopReason,
		Usage:      usage,
		ToolCalls:  toolCalls,
		Metadata: map[string]interface{}{
			"model":       c.modelID,
			"stop_reason": stopReason,
			"streaming":   true,
		},
	}, nil
}

// convertMessages converts agent messages to Bedrock/Anthropic format.
// Returns the system prompt (combined from all system messages) and the API messages.
// System messages are extracted and combined, as Anthropic Messages API requires
// them to be sent as a separate "system" field, not in the messages array.
func (c *Client) convertMessages(messages []llmtypes.Message) (string, []map[string]interface{}) {
	var systemPrompts []string
	var apiMessages []map[string]interface{}

	for _, msg := range messages {
		switch msg.Role {
		case "system":
			// Extract system messages - they'll be combined and sent separately
			if msg.Content != "" {
				systemPrompts = append(systemPrompts, msg.Content)
			}

		case "user":
			// Check if message has ContentBlocks (multi-modal content with images)
			if len(msg.ContentBlocks) > 0 {
				// Convert content blocks from agent format to Bedrock/Anthropic format
				var content []map[string]interface{}
				for _, block := range msg.ContentBlocks {
					switch block.Type {
					case "text":
						// Skip empty text blocks - Bedrock rejects them
						if block.Text != "" {
							content = append(content, map[string]interface{}{
								"type": "text",
								"text": block.Text,
							})
						}
					case "image":
						if block.Image != nil {
							imageBlock := map[string]interface{}{
								"type": "image",
								"source": map[string]interface{}{
									"type":       block.Image.Source.Type,
									"media_type": block.Image.Source.MediaType,
								},
							}
							// Add either data or url based on source type
							switch block.Image.Source.Type {
							case "base64":
								imageBlock["source"].(map[string]interface{})["data"] = block.Image.Source.Data
							case "url":
								imageBlock["source"].(map[string]interface{})["url"] = block.Image.Source.URL
							}
							content = append(content, imageBlock)
						}
					}
				}
				// Only add user message if there's actual content
				if len(content) > 0 {
					apiMessages = append(apiMessages, map[string]interface{}{
						"role":    "user",
						"content": content,
					})
				}
			} else if msg.Content != "" {
				// Fallback to plain text (backward compatible) - skip empty messages
				apiMessages = append(apiMessages, map[string]interface{}{
					"role": "user",
					"content": []map[string]interface{}{
						{"type": "text", "text": msg.Content},
					},
				})
			}

		case "assistant":
			var content []map[string]interface{}

			if msg.Content != "" {
				content = append(content, map[string]interface{}{
					"type": "text",
					"text": msg.Content,
				})
			}

			for _, tc := range msg.ToolCalls {
				// Ensure input is never null - Bedrock requires an object (even if empty)
				input := tc.Input
				if input == nil {
					input = map[string]interface{}{}
				}
				content = append(content, map[string]interface{}{
					"type":  "tool_use",
					"id":    tc.ID,
					"name":  llm.SanitizeToolName(tc.Name),
					"input": input,
				})
			}

			if len(content) > 0 {
				apiMessages = append(apiMessages, map[string]interface{}{
					"role":    "assistant",
					"content": content,
				})
			}

		case "tool":
			apiMessages = append(apiMessages, map[string]interface{}{
				"role": "user",
				"content": []map[string]interface{}{
					{
						"type":        "tool_result",
						"tool_use_id": msg.ToolUseID,
						"content":     msg.Content,
					},
				},
			})
		}
	}

	// Combine all system prompts with double newlines
	systemPrompt := strings.Join(systemPrompts, "\n\n")

	return systemPrompt, apiMessages
}

// convertTools converts shuttle tools to Bedrock/Anthropic format.
// Uses standard Anthropic Messages API format with sanitized tool names
// (Bedrock requires ^[a-zA-Z0-9_-]{1,64}$; MCP names carry colons). When
// nameMap is non-nil it receives this request's sanitized → original names.
func (c *Client) convertTools(ctx context.Context, tools []shuttle.Tool, nameMap map[string]string) ([]map[string]interface{}, error) {
	var apiTools []map[string]interface{}

	for _, tool := range tools {
		originalName := tool.Name()
		schemaMap, keep, err := c.schemaPolicy.Prepare(ctx, originalName, tool.InputSchema(), c.strictToolSchemas)
		if err != nil {
			return nil, err
		}
		if !keep {
			continue
		}
		sanitizedName := llm.SanitizeToolName(originalName)

		// Store mapping for later conversion back
		if nameMap != nil {
			nameMap[sanitizedName] = originalName
		}

		apiTool := map[string]interface{}{
			"name":        sanitizedName,
			"description": tool.Description(),
		}

		if schemaMap != nil {
			apiTool["input_schema"] = schemaMap
		}

		apiTools = append(apiTools, apiTool)
	}

	return apiTools, nil
}

// convertResponse converts Bedrock response to agent format.
// convertResponse converts a Bedrock (Anthropic Messages) response to the
// agent format. nameMap is this request's sanitized → original tool-name
// table from convertTools; nil leaves tool-use names as returned.
func (c *Client) convertResponse(resp *bedrockResponse, nameMap map[string]string) *llmtypes.LLMResponse {
	llmResp := &llmtypes.LLMResponse{
		StopReason: resp.StopReason,
		Usage: llmtypes.Usage{
			InputTokens:  resp.Usage.InputTokens,
			OutputTokens: resp.Usage.OutputTokens,
			TotalTokens:  resp.Usage.InputTokens + resp.Usage.OutputTokens,
			CostUSD: c.calculateCost(resp.Usage.InputTokens, resp.Usage.OutputTokens,
				resp.Usage.CacheReadInputTokens, resp.Usage.CacheCreationInputTokens),
			CacheReadInputTokens:     resp.Usage.CacheReadInputTokens,
			CacheCreationInputTokens: resp.Usage.CacheCreationInputTokens,
		},
		Metadata: map[string]interface{}{
			"model":       c.modelID,
			"stop_reason": resp.StopReason,
		},
	}
	if cc := resp.Usage.CacheCreation; cc != nil {
		llmResp.Usage.CacheCreation1hInputTokens = cc.Ephemeral1hInputTokens
		llmResp.Usage.CacheCreation5mInputTokens = cc.Ephemeral5mInputTokens
	}

	// Extract content and tool calls
	for _, block := range resp.Content {
		blockType, _ := block["type"].(string)
		switch blockType {
		case "text":
			if text, ok := block["text"].(string); ok {
				llmResp.Content += text
			}

		case "tool_use":
			toolCall := llmtypes.ToolCall{}
			if id, ok := block["id"].(string); ok {
				toolCall.ID = id
			}
			if sanitizedName, ok := block["name"].(string); ok {
				// Map sanitized name back to original name
				if originalName, exists := nameMap[sanitizedName]; exists {
					toolCall.Name = originalName
				} else {
					// Fallback: use sanitized name if mapping not found
					toolCall.Name = sanitizedName
				}
			}
			if input, ok := block["input"].(map[string]interface{}); ok {
				toolCall.Input = input
			}
			llmResp.ToolCalls = append(llmResp.ToolCalls, toolCall)
		}
	}

	return llmResp
}

// calculateCost estimates cost for Bedrock Claude models. Mirrors
// SDKClient.calculateCost; both delegate to bedrockClaudeCost.
func (c *Client) calculateCost(inputTokens, outputTokens, cacheReadTokens, cacheCreationTokens int) float64 {
	return bedrockClaudeCost(c.modelID, inputTokens, outputTokens, cacheReadTokens, cacheCreationTokens)
}

// bedrockClaudeCost prices one Bedrock Claude call. The catalog
// (pkg/llm/catalog) is the source of truth: catalog.RequestPricing resolves the
// catalog, then catalog.ClaudeFamilyPricing for any Claude profile id it does
// not list, and the published long-context card; anything unrecognised
// reports 0.
//
// Bedrock/Anthropic report input_tokens EXCLUSIVE of cached tokens, so the
// three input buckets are additive (unlike the OpenAI-compatible shape, where
// prompt_tokens includes them). A cache write bills at 1.25x the input rate and
// a cache read at the model's own multiplier. Regional endpoints carry the
// premium catalog.BedrockEndpointMultiplier reports, on every bucket.
func bedrockClaudeCost(modelID string, inputTokens, outputTokens, cacheReadTokens, cacheCreationTokens int) float64 {
	// The three input buckets are additive; together they are the prompt.
	inputPricePerMillion, outputPricePerMillion, ok := catalog.RequestPricing("bedrock", modelID, inputTokens+cacheReadTokens+cacheCreationTokens)
	if !ok {
		// An uncatalogued model gets no invented rate. Guessing Sonnet's
		// card here is how Opus-5 was under-billed for a whole campaign and
		// Fable by 3.3x: a plausible number is worse than an obvious zero,
		// because nobody audits a cost that looks reasonable. Report zero
		// and say so — the token counts are still recorded, so the real
		// figure can be computed once the model is catalogued.
		zap.L().Warn("bedrock: model not in pricing catalog — cost reported as 0",
			zap.String("model", modelID))
		return 0
	}

	inputCost := float64(inputTokens) * inputPricePerMillion / 1_000_000
	outputCost := float64(outputTokens) * outputPricePerMillion / 1_000_000
	cacheWriteCost := float64(cacheCreationTokens) * inputPricePerMillion * catalog.ClaudeCacheWriteMultiplier / 1_000_000
	cacheReadCost := float64(cacheReadTokens) * inputPricePerMillion * catalog.ClaudeCacheReadMultiplier(modelID) / 1_000_000
	return (inputCost + outputCost + cacheWriteCost + cacheReadCost) * catalog.BedrockEndpointMultiplier(modelID)
}

// markBedrockCost sets the cost provenance flags for a CostUSD computed by
// bedrockClaudeCost (see llm.MarkCostProvenance); it never changes CostUSD.
// An uncatalogued model has no rate (its cost is 0 and means "unknown"); a
// cost computed from an unreported input or output counter is not a known
// cost either. An absent cache counter does not make the price unknown: the
// cost is then computed from the reported prompt and completion, which is a
// known published-rate price (the "no cache" price). The per-counter span flag
// still records the cache counter as unreported.
//
// promptTokens is the whole prompt (input plus cache buckets) the cost was
// priced at, which selects the rate tier.
func markBedrockCost(modelID string, promptTokens int, prov llm.UsageProvenance, md map[string]interface{}) map[string]interface{} {
	if !prov.Declared() {
		return md
	}
	rate := llm.CostRatePublished
	if _, _, ok := catalog.RequestPricing("bedrock", modelID, promptTokens); !ok {
		rate = llm.CostRateNone
	}
	return llm.MarkCostProvenance(md, rate,
		prov.Missing(llm.UsageInput, llm.UsageOutput))
}

// anthropicShapedProvenance is the usage provenance of an Anthropic Messages
// usage object, given which of its fields were present. The buckets are
// disjoint and loom computes the total as input plus output, so the total is
// reported only when both are.
func anthropicShapedProvenance(input, output, cacheRead, cacheWrite bool) llm.UsageProvenance {
	p := llm.UsageProvenance{
		Input:      llm.PresenceSource(input),
		Output:     llm.PresenceSource(output),
		CacheRead:  llm.PresenceSource(cacheRead),
		CacheWrite: llm.PresenceSource(cacheWrite),
	}
	p.Total = llm.SumSource(p.Input, p.Output)
	return p
}

// bedrockResponse represents Bedrock's response format (Anthropic-compatible).
type bedrockResponse struct {
	ID         string                   `json:"id"`
	Type       string                   `json:"type"`
	Role       string                   `json:"role"`
	Content    []map[string]interface{} `json:"content"`
	Model      string                   `json:"model"`
	StopReason string                   `json:"stop_reason"`
	Usage      bedrockUsage             `json:"usage"`

	// decoded is set when the response was decoded from JSON, so that a
	// missing "usage" member reads as unreported usage rather than as a
	// response built in code.
	decoded bool
}

// UnmarshalJSON decodes a response and records that it came from JSON.
func (r *bedrockResponse) UnmarshalJSON(data []byte) error {
	type plain bedrockResponse
	var p plain
	if err := json.Unmarshal(data, &p); err != nil {
		return err
	}
	*r = bedrockResponse(p)
	r.decoded = true
	return nil
}

// usageProvenance says which usage counters the response reported. A
// response built in code (not decoded) declares nothing.
func (r *bedrockResponse) usageProvenance() llm.UsageProvenance {
	if !r.decoded {
		return llm.UsageProvenance{}
	}
	f := r.Usage.fields
	return anthropicShapedProvenance(f["input_tokens"], f["output_tokens"],
		f["cache_read_input_tokens"], f["cache_creation_input_tokens"])
}

type bedrockUsage struct {
	InputTokens  int `json:"input_tokens"`
	OutputTokens int `json:"output_tokens"`
	// Cache tiers are billed differently (write 1.25x, read 0.10x), so they
	// must be parsed to cost the call correctly.
	CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
	CacheReadInputTokens     int `json:"cache_read_input_tokens"`
	// CacheCreation splits the cache write by entry lifetime, as the
	// Anthropic Messages body on InvokeModel reports it; nil when absent.
	CacheCreation *struct {
		Ephemeral1hInputTokens int `json:"ephemeral_1h_input_tokens"`
		Ephemeral5mInputTokens int `json:"ephemeral_5m_input_tokens"`
	} `json:"cache_creation,omitempty"`

	// fields are the non-null members of the decoded usage object; nil when
	// the object was absent or built in code.
	fields map[string]bool
}

// UnmarshalJSON decodes the usage object and records which of its fields the
// provider sent, so a field that is absent is not mistaken for a reported 0.
func (u *bedrockUsage) UnmarshalJSON(data []byte) error {
	type plain bedrockUsage
	var p plain
	if err := json.Unmarshal(data, &p); err != nil {
		return err
	}
	*u = bedrockUsage(p)
	u.fields = llm.JSONFields(data)
	return nil
}

// bedrockStreamChunk represents a chunk from Bedrock's streaming response.
// Bedrock uses Anthropic's streaming format with JSON chunks for different event types.
type bedrockStreamChunk struct {
	Type  string `json:"type"` // message_start, content_block_start, content_block_delta, content_block_stop, message_delta, message_stop
	Index int    `json:"index,omitempty"`

	// For content_block_start events
	ContentBlock struct {
		Type string `json:"type"` // text, tool_use
		ID   string `json:"id,omitempty"`
		Name string `json:"name,omitempty"`
	} `json:"content_block,omitempty"`

	// For content_block_delta events
	Delta struct {
		Type string `json:"type"`           // text_delta, input_json_delta
		Text string `json:"text,omitempty"` // For text_delta and input_json_delta (JSON string chunks)
	} `json:"delta,omitempty"`

	// For message_stop events
	StopReason string `json:"stop_reason,omitempty"`

	// For message_delta and message_stop events
	Usage *struct {
		InputTokens  int `json:"input_tokens"`
		OutputTokens int `json:"output_tokens"`
	} `json:"usage,omitempty"`
}

// Bedrock Client implements LLMProvider (non-streaming only).
// Streaming is DISABLED due to bugs in ConverseStream API where tool schemas
// are not properly serialized via document.NewLazyDocument (all tool inputs are empty {}).
// The legacy InvokeModel API works correctly, so we use that until AWS fixes the SDK.
var _ llmtypes.LLMProvider = (*Client)(nil)

// var _ llmtypes.StreamingLLMProvider = (*Client)(nil)  // DISABLED
