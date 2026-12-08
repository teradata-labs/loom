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
	"io"
	"os"
	"strings"

	anthropic "github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/bedrock"
	"github.com/anthropics/anthropic-sdk-go/packages/param"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/smithy-go/auth/bearer"
	"github.com/teradata-labs/loom/pkg/llm"
	llmtypes "github.com/teradata-labs/loom/pkg/llm/types"
	"github.com/teradata-labs/loom/pkg/shuttle"
	"go.uber.org/zap"
)

// SDKClient implements the LLMProvider interface using the official Anthropic SDK for Bedrock.
// This is simpler and better maintained than the direct AWS SDK approach.
type SDKClient struct {
	schemaPolicy      llm.ToolSchemaPolicy
	strictToolSchemas bool
	client            anthropic.Client
	modelID           string
	region            string
	maxTokens         int64
	temperature       float64
	thinkingLevel     string
	rateLimiter       *llm.RateLimiter
}

// NewSDKClient creates a new Bedrock client using the Anthropic SDK.
func NewSDKClient(cfg Config) (*SDKClient, error) {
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

	// Build AWS config for Bedrock.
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

	// When bearer token is set, configure it on aws.Config so
	// bedrock.WithConfig() passes it through, bypassing SigV4 signing.
	if cfg.BearerToken != "" {
		token := cfg.BearerToken
		awsCfg.BearerAuthTokenProvider = bearer.TokenProviderFunc(
			func(ctx context.Context) (bearer.Token, error) {
				return bearer.Token{Value: token}, nil
			},
		)
		awsCfg.AuthSchemePreference = []string{"httpBearerAuth"}
	} else {
		// No loom-configured bearer token: force SigV4. config.LoadDefaultConfig
		// can auto-resolve a Bedrock bearer token (AWS_BEARER_TOKEN_BEDROCK or a
		// profile setting) into BearerAuthTokenProvider. Unlike the raw Converse
		// client, the Anthropic SDK's Bedrock middleware uses bearer auth
		// unconditionally whenever that provider is non-nil (it ignores
		// AuthSchemePreference), which breaks SigV4/SSO credentials. Clear it so
		// the middleware signs requests with cfg.Credentials instead.
		if awsCfg.BearerAuthTokenProvider != nil {
			zap.L().Warn("ignoring ambient AWS bearer token (AWS_BEARER_TOKEN_BEDROCK or profile bearer setting); signing Bedrock requests with SigV4 credentials instead — set the bearer token in loom's Bedrock config to use bearer auth")
			awsCfg.BearerAuthTokenProvider = nil
		}
	}

	// Initialize rate limiter if enabled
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

	// Create Anthropic client with Bedrock backend
	// The bedrock.WithConfig handles all the AWS signing and endpoint configuration
	client := anthropic.NewClient(
		bedrock.WithConfig(awsCfg),
	)

	return &SDKClient{
		strictToolSchemas: cfg.StrictToolSchemas,
		client:            client,
		modelID:           cfg.ModelID,
		thinkingLevel:     cfg.ThinkingLevel,
		region:            cfg.Region,
		maxTokens:         int64(cfg.MaxTokens),
		temperature:       cfg.Temperature,
		rateLimiter:       rateLimiter,
	}, nil
}

// Name returns the canonical provider name used in configuration.
func (c *SDKClient) Name() string {
	return "bedrock"
}

// Model returns the model identifier.
func (c *SDKClient) Model() string {
	return c.modelID
}

// MaxTokens returns the max_tokens this client sends on each request
// (types.MaxTokensReporter). The agent reads it to fit a step in flight
// against the prompt the provider accepts.
func (c *SDKClient) MaxTokens() int { return int(c.maxTokens) }

// ThinkingOffWhenSuppressed reports whether a request marked by
// llm.ContextSuppressThinking goes out with thinking off
// (types.ThinkingSuppressionReporter). The agent asks it before it records a
// marked send. The answer comes from thinkingConfig, the builder of the
// request's thinking field (llm.SuppressionTurnsThinkingOff): true only when
// the unmarked request carries enabled+budget thinking and the mark removes
// it.
func (c *SDKClient) ThinkingOffWhenSuppressed() bool {
	return llm.SuppressionTurnsThinkingOff(c.thinkingForm)
}

// ThinkingForm returns the thinking form an unmarked request carries
// (types.ThinkingSuppressionReporter), read from thinkingConfig. The agent
// records it on the llm.thinking_suppressed event.
func (c *SDKClient) ThinkingForm() string {
	return c.thinkingForm(context.Background())
}

// thinkingForm names the thinking field that thinkingConfig builds for ctx
// (types.ThinkingForm*). ThinkingOffWhenSuppressed and ThinkingForm call it.
func (c *SDKClient) thinkingForm(ctx context.Context) string {
	t := c.thinkingConfig(ctx)
	switch {
	case t.OfAdaptive != nil:
		return llmtypes.ThinkingFormAdaptive
	case t.OfEnabled != nil:
		return llmtypes.ThinkingFormBudget
	default:
		return llmtypes.ThinkingFormNone
	}
}

// requiresStreaming reports whether the Anthropic SDK would reject a
// non-streaming Messages.New call for this client's model + max_tokens.
// The SDK pre-flights non-streaming requests via CalculateNonStreamingTimeout
// and errors with "streaming is required for operations that may take longer
// than 10 minutes" when max_tokens implies >10 minutes of generation
// (max_tokens > ~21,333) or exceeds the model's non-streaming token cap.
// Claude models are routinely configured with 32k–64k max output tokens,
// which trips that guard even for trivial prompts.
func (c *SDKClient) requiresStreaming() bool {
	_, err := anthropic.CalculateNonStreamingTimeout(int(c.maxTokens), anthropic.Model(c.modelID), nil)
	return err != nil
}

// Chat sends a conversation to Bedrock using the Anthropic SDK and returns the response.
// When the SDK would refuse the non-streaming API for this max_tokens (see
// requiresStreaming), the request transparently runs over the streaming API
// and returns the fully accumulated response instead of erroring.
func (c *SDKClient) Chat(ctx context.Context, messages []llmtypes.Message, tools []shuttle.Tool) (*llmtypes.LLMResponse, error) {
	if c.requiresStreaming() {
		return c.ChatStream(ctx, messages, tools, nil)
	}

	// Convert messages to Anthropic SDK format
	systemBlocks, sdkMessages := c.convertMessagesToSDK(messages)

	// Validate that we have at least one message
	if len(sdkMessages) == 0 {
		return nil, fmt.Errorf("no valid messages to send (messages may be empty)")
	}

	// Build message params
	params := anthropic.MessageNewParams{
		Model:        anthropic.Model(c.modelID),
		Messages:     sdkMessages,
		MaxTokens:    c.maxTokens,
		Temperature:  c.temperatureParam(ctx),
		Thinking:     c.thinkingConfig(ctx),
		OutputConfig: c.outputConfig(ctx),
	}

	// System blocks carry the compile's cache breakpoints, one per block.
	if len(systemBlocks) > 0 {
		params.System = systemBlocks
	}

	// Add tools if provided; mark the last tool with cache_control.
	// The sanitized→original name mapping is request-local so concurrent
	// requests on a shared client cannot corrupt each other's tool names.
	var toolNameMap map[string]string
	if len(tools) > 0 {
		var sdkTools []anthropic.ToolParam
		var conversionErr error
		sdkTools, toolNameMap, conversionErr = c.convertToolsToSDK(ctx, tools)
		if conversionErr != nil {
			return nil, conversionErr
		}
		// Mark the last tool with cache_control so the entire tool list is cached
		if len(sdkTools) > 0 {
			sdkTools[len(sdkTools)-1].CacheControl = anthropic.NewCacheControlEphemeralParam()
		}
		// Convert []ToolParam to []ToolUnionParam
		toolUnions := make([]anthropic.ToolUnionParam, len(sdkTools))
		for i := range sdkTools {
			toolUnions[i] = anthropic.ToolUnionParam{
				OfTool: &sdkTools[i],
			}
		}
		if len(toolUnions) > 0 {
			params.Tools = toolUnions
		}
	}

	// Call API with rate limiting if configured
	var message *anthropic.Message
	var err error

	if c.rateLimiter != nil {
		// Use rate limiter with automatic retry on throttling
		result, err := c.rateLimiter.Do(ctx, func(ctx context.Context) (interface{}, error) {
			return c.client.Messages.New(ctx, params)
		})
		if err != nil {
			if llm.IsBedrockContextTooLong(err) {
				return nil, fmt.Errorf("bedrock SDK invocation failed: %s: %w", err, llm.ErrContextTooLong)
			}
			return nil, fmt.Errorf("bedrock SDK invocation failed: %w", err)
		}
		message = result.(*anthropic.Message)
	} else {
		// Direct call without rate limiting
		message, err = c.client.Messages.New(ctx, params)
		if err != nil {
			if llm.IsBedrockContextTooLong(err) {
				return nil, fmt.Errorf("bedrock SDK invocation failed: %s: %w", err, llm.ErrContextTooLong)
			}
			return nil, fmt.Errorf("bedrock SDK invocation failed: %w", err)
		}
	}

	// Convert response to our format
	llmResp := c.convertResponseFromSDK(message, toolNameMap)
	prov := sdkUsageProvenance(message.Usage)
	llmResp.Metadata = prov.Apply(llmResp.Metadata)
	llmResp.Metadata = markBedrockCost(c.modelID, promptTokens(llmResp.Usage), prov, llmResp.Metadata)

	// Record token usage for rate limiter metrics
	if c.rateLimiter != nil {
		totalTokens := int64(message.Usage.InputTokens + message.Usage.OutputTokens)
		c.rateLimiter.RecordTokenUsage(totalTokens)
	}

	return llmResp, nil
}

// thinkingEnabled reports whether this request carries thinking, in which form
// does not matter: the API rejects temperature != 1 whenever thinking is on.
func (c *SDKClient) thinkingEnabled(ctx context.Context) bool {
	t := c.thinkingConfig(ctx)
	return t.OfAdaptive != nil || t.OfEnabled != nil
}

// temperatureParam returns the request temperature, or the zero value when
// thinking is on. Anthropic rejects any temperature other than 1 alongside
// thinking, so a configured 0.2 would fail every request at any level above
// off. Omitting the field takes the API default, which is the only value
// thinking accepts.
func (c *SDKClient) temperatureParam(ctx context.Context) param.Opt[float64] {
	if c.thinkingEnabled(ctx) {
		return param.Opt[float64]{}
	}
	return anthropic.Float(c.temperature)
}

// thinkingConfig maps the level to the SDK thinking union: adaptive with
// summarized display on 4.6+/5 models (the level tiers collapse there — no
// effort knob exists), enabled+budget_tokens tiers on older ones. Zero value
// = field omitted = thinking off.
func (c *SDKClient) thinkingConfig(ctx context.Context) anthropic.ThinkingConfigParamUnion {
	if c.thinkingLevel == "" || c.thinkingLevel == "none" {
		return anthropic.ThinkingConfigParamUnion{}
	}
	if llm.IsAdaptiveThinkingModel(c.modelID) {
		return anthropic.ThinkingConfigParamUnion{OfAdaptive: &anthropic.ThinkingConfigAdaptiveParam{
			Display: anthropic.ThinkingConfigAdaptiveDisplaySummarized,
		}}
	}
	// Suppression applies HERE and only here — see the native client: the
	// thinking-block requirement belongs to this enabled+budget form, and
	// adaptive models accept a rebuilt tool_use row without one.
	if llm.ThinkingSuppressed(ctx) {
		return anthropic.ThinkingConfigParamUnion{}
	}
	budget := int64(16384)
	switch c.thinkingLevel {
	case "low":
		budget = 4096
	case "high":
		budget = 32768
	}
	// The API requires budget_tokens < max_tokens. A model missing from the
	// catalog falls back to a 4096 max_tokens, which equals the low tier and
	// makes every request invalid, so the budget yields to the ceiling rather
	// than the request failing. Below the API's 1024 floor there is no valid
	// budget at all, so thinking is omitted instead of sent malformed.
	if c.maxTokens > 0 && budget >= c.maxTokens {
		budget = c.maxTokens - 1024
		if budget < 1024 {
			return anthropic.ThinkingConfigParamUnion{}
		}
	}
	return anthropic.ThinkingConfigParamOfEnabled(budget)
}

// outputConfig maps the thinking level to output_config.effort on
// adaptive-thinking models (low|medium|high|xhigh|max; "auto"/empty omit
// the field and take the model's default). Zero value = field omitted.
func (c *SDKClient) outputConfig(ctx context.Context) anthropic.OutputConfigParam {
	switch llm.EffortForLevel(c.modelID, c.thinkingLevel) {
	case "low":
		return anthropic.OutputConfigParam{Effort: anthropic.OutputConfigEffortLow}
	case "medium":
		return anthropic.OutputConfigParam{Effort: anthropic.OutputConfigEffortMedium}
	case "high":
		return anthropic.OutputConfigParam{Effort: anthropic.OutputConfigEffortHigh}
	case "xhigh":
		return anthropic.OutputConfigParam{Effort: anthropic.OutputConfigEffortXhigh}
	case "max":
		return anthropic.OutputConfigParam{Effort: anthropic.OutputConfigEffortMax}
	}
	return anthropic.OutputConfigParam{}
}

// effort is the effort a call is made at: on an adaptive model the effort
// sent, or empty when none was (the model's own default then applies); on an
// older model the thinking level whose budget was sent, or none with thinking
// off.
func (c *SDKClient) effort() string {
	if llm.IsAdaptiveThinkingModel(c.modelID) {
		// The effort sent, or empty when none was: the API then applies the
		// model's own default, which differs by model (high on Opus 5, medium
		// on Opus 5.5), so naming one would record a guess.
		return llm.EffortForLevel(c.modelID, c.thinkingLevel)
	}
	if c.thinkingLevel == "" || c.thinkingLevel == "none" {
		return "none"
	}
	return strings.ToLower(c.thinkingLevel)
}

// convertMessagesToSDK converts agent messages to Anthropic SDK format.
// Returns the system blocks and the API messages.
//
// One block per source system message, each carrying its own cache_control
// when compile marked it (HLD §5.2 step 8). Merging them into a single block
// would put ROM and the summary behind one breakpoint, so a fold — which
// rewrites only the summary — would invalidate ROM's cached prefix too.
func (c *SDKClient) convertMessagesToSDK(messages []llmtypes.Message) ([]anthropic.TextBlockParam, []anthropic.MessageParam) {
	var systemBlocks []anthropic.TextBlockParam
	var sdkMessages []anthropic.MessageParam

	// Anthropic allows 4 cache_control blocks per request and this client
	// spends one on the tool list, so at most 3 message markers pass through.
	// The compile emits at most 3 — ROM, lastStable, till-NOW — so all of
	// them reach the wire; the summary carries none.
	const maxMessageMarkers = 3
	marked := 0

	for _, msg := range messages {
		switch msg.Role {
		case "system":
			// Each system message is its own block; the marker rides with it.
			if msg.Content != "" {
				block := anthropic.TextBlockParam{Text: msg.Content}
				if msg.CacheBreakpoint && marked < maxMessageMarkers {
					block.CacheControl = anthropic.NewCacheControlEphemeralParam()
					marked++
				}
				systemBlocks = append(systemBlocks, block)
			}

		case "user":
			// Check if message has ContentBlocks (multi-modal content with images)
			if len(msg.ContentBlocks) > 0 {
				var content []anthropic.ContentBlockParamUnion
				for _, block := range msg.ContentBlocks {
					switch block.Type {
					case "text":
						if block.Text != "" {
							content = append(content, anthropic.NewTextBlock(block.Text))
						}
					case "image":
						if block.Image != nil {
							if block.Image.Source.Type == "base64" {
								content = append(content, anthropic.NewImageBlockBase64(
									block.Image.Source.MediaType,
									block.Image.Source.Data,
								))
							}
						}
					}
				}
				sdkMessages = appendUserOrCoalesceSDK(sdkMessages, content)
			} else if msg.Content != "" {
				// Plain text message
				sdkMessages = appendUserOrCoalesceSDK(sdkMessages, []anthropic.ContentBlockParamUnion{
					anthropic.NewTextBlock(msg.Content),
				})
			}

		case "assistant":
			var content []anthropic.ContentBlockParamUnion

			// Thinking replay: blocks ride back verbatim and FIRST (response
			// order). A settled turn carries its blocks only while the
			// context before them is unchanged; the compile decides.
			for _, tb := range msg.ThinkingBlocks {
				if tb.Type == "redacted_thinking" {
					content = append(content, anthropic.NewRedactedThinkingBlock(tb.Thinking))
					continue
				}
				content = append(content, anthropic.NewThinkingBlock(tb.Signature, tb.Thinking))
			}

			// Add text content if present
			if msg.Content != "" {
				content = append(content, anthropic.NewTextBlock(msg.Content))
			}

			// Add tool calls
			for _, tc := range msg.ToolCalls {
				// Ensure input is never null
				var input interface{}
				if tc.Input != nil {
					input = tc.Input
				} else {
					input = map[string]interface{}{}
				}
				content = append(content, anthropic.NewToolUseBlock(tc.ID, input, llm.SanitizeToolName(tc.Name)))
			}

			if len(content) > 0 {
				sdkMessages = append(sdkMessages, anthropic.NewAssistantMessage(content...))
			}

		case "tool":
			// Tool results go under user role; coalesce with any adjacent user
			// message so we never emit consecutive user wire messages
			// (Anthropic 400: "roles must alternate"). Also lets a tool_result
			// and a following user text sidecar (e.g. manage_skills's skill
			// body) share one wire user message with mixed content blocks.
			sdkMessages = appendUserOrCoalesceSDK(sdkMessages, []anthropic.ContentBlockParamUnion{
				anthropic.NewToolResultBlock(msg.ToolUseID, msg.Content, false),
			})
		}
		// Prompt-cache breakpoint the compile flagged (§ prompt caching). ROM and
		// the summary are system messages, already cached via the System block
		// above; here we mark the message breakpoint (the last stable message
		// before any current-turn offload stub) on the block just appended.
		if msg.CacheBreakpoint && msg.Role != "system" && marked < maxMessageMarkers {
			markLastBlockCacheControl(sdkMessages)
			marked++
		}
	}

	return systemBlocks, sdkMessages
}

// markLastBlockCacheControl sets an ephemeral cache_control marker on the last
// content block of the last SDK message — the wire form of a prompt-cache
// breakpoint on the conversation prefix.
func markLastBlockCacheControl(msgs []anthropic.MessageParam) {
	if len(msgs) == 0 {
		return
	}
	blocks := msgs[len(msgs)-1].Content
	// The marker goes on the last block that can carry one. Thinking blocks
	// cannot; a tool_use block can, and it is the last block of any assistant
	// message that speaks and then calls tools — marking only text and
	// tool_result blocks silently dropped the breakpoint on every such
	// message, one cold call each time lastStable landed there.
	for i := len(blocks) - 1; i >= 0; i-- {
		b := &blocks[i]
		switch {
		case b.OfText != nil:
			b.OfText.CacheControl = anthropic.NewCacheControlEphemeralParam()
			return
		case b.OfToolResult != nil:
			b.OfToolResult.CacheControl = anthropic.NewCacheControlEphemeralParam()
			return
		case b.OfToolUse != nil:
			b.OfToolUse.CacheControl = anthropic.NewCacheControlEphemeralParam()
			return
		}
	}
}

// appendUserOrCoalesceSDK appends content blocks to the last user message in
// the slice when that last message is user-role; otherwise it appends a new
// user message. This is the sole path by which user-role wire messages are
// produced by the SDK converter, so it guarantees the outgoing message list
// never contains two consecutive user-role messages — which Anthropic rejects
// with 400 "roles must alternate". It also lets a tool_result and an
// immediately-following user-role text (e.g. the manage_skills skill-body
// sidecar) share a single wire user message with mixed content blocks.
func appendUserOrCoalesceSDK(msgs []anthropic.MessageParam, blocks []anthropic.ContentBlockParamUnion) []anthropic.MessageParam {
	if len(blocks) == 0 {
		return msgs
	}
	if n := len(msgs); n > 0 && msgs[n-1].Role == anthropic.MessageParamRoleUser {
		msgs[n-1].Content = append(msgs[n-1].Content, blocks...)
		return msgs
	}
	return append(msgs, anthropic.NewUserMessage(blocks...))
}

// convertToolsToSDK converts tools to SDK format and returns this request's
// sanitized→original tool-name mapping alongside them. The mapping is returned
// rather than stored on the client so concurrent requests stay independent.
func (c *SDKClient) convertToolsToSDK(ctx context.Context, tools []shuttle.Tool) ([]anthropic.ToolParam, map[string]string, error) {
	var sdkTools []anthropic.ToolParam
	toolNameMap := make(map[string]string, len(tools))

	for _, tool := range tools {
		originalName := tool.Name()
		schemaMap, keep, err := c.schemaPolicy.Prepare(ctx, originalName, tool.InputSchema(), c.strictToolSchemas)
		if err != nil {
			return nil, nil, err
		}
		if !keep {
			continue
		}
		sanitizedName := llm.SanitizeToolName(originalName)
		toolNameMap[sanitizedName] = originalName

		sdkTool := anthropic.ToolParam{
			Name:        sanitizedName,
			Description: anthropic.String(tool.Description()),
		}

		if schemaMap != nil {
			// Marshal and unmarshal to get proper anthropic.ToolInputSchemaParam
			// The top level of a tool's input is an object; a schema that
			// names no type is one, as the raw-HTTP path already assumes.
			if t, _ := schemaMap["type"].(string); t == "" {
				schemaMap["type"] = "object"
			}
			schemaJSON, err := json.Marshal(schemaMap)
			if err != nil {
				return nil, nil, fmt.Errorf("tool %q schema encoding: %w", originalName, err)
			}
			var inputSchema anthropic.ToolInputSchemaParam
			if err := json.Unmarshal(schemaJSON, &inputSchema); err != nil {
				return nil, nil, fmt.Errorf("tool %q SDK schema: %w", originalName, err)
			}
			sdkTool.InputSchema = inputSchema
		}

		sdkTools = append(sdkTools, sdkTool)
	}

	return sdkTools, toolNameMap, nil
}

// convertResponseFromSDK converts Anthropic SDK response to agent format.
// toolNameMap is the request-local sanitized→original mapping produced by
// convertToolsToSDK for the same request; nil is safe and leaves names as-is.
func (c *SDKClient) convertResponseFromSDK(message *anthropic.Message, toolNameMap map[string]string) *llmtypes.LLMResponse {
	cacheRead := int(message.Usage.CacheReadInputTokens)
	cacheCreation := int(message.Usage.CacheCreationInputTokens)
	llmResp := &llmtypes.LLMResponse{
		StopReason: string(message.StopReason),
		Usage: llmtypes.Usage{
			InputTokens:              int(message.Usage.InputTokens),
			OutputTokens:             int(message.Usage.OutputTokens),
			TotalTokens:              int(message.Usage.InputTokens + message.Usage.OutputTokens),
			CostUSD:                  c.calculateCost(int(message.Usage.InputTokens), int(message.Usage.OutputTokens), cacheRead, cacheCreation),
			CacheReadInputTokens:     cacheRead,
			CacheCreationInputTokens: cacheCreation,

			CacheCreation1hInputTokens: int(message.Usage.CacheCreation.Ephemeral1hInputTokens),
			CacheCreation5mInputTokens: int(message.Usage.CacheCreation.Ephemeral5mInputTokens),
			ThinkingTokens:             int(message.Usage.OutputTokensDetails.ThinkingTokens),
			Effort:                     c.effort(),
		},
		Metadata: map[string]interface{}{
			"model":       c.modelID,
			"stop_reason": message.StopReason,
			"message_id":  message.ID,
		},
	}

	// Extract content and tool calls based on block type
	for _, block := range message.Content {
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
			// Parse tool input from JSON
			var input map[string]interface{}
			if block.Input != nil {
				_ = json.Unmarshal(block.Input, &input)
			}
			if input == nil {
				input = map[string]interface{}{}
			}

			toolCall := llmtypes.ToolCall{
				ID:    block.ID,
				Name:  llm.ReverseToolName(toolNameMap, block.Name),
				Input: input,
			}
			llmResp.ToolCalls = append(llmResp.ToolCalls, toolCall)
		}
	}

	return llmResp
}

// promptTokens is the whole prompt of a usage: input plus the cache buckets.
func promptTokens(u llmtypes.Usage) int {
	return u.InputTokens + u.CacheReadInputTokens + u.CacheCreationInputTokens
}

// reportValid records a usage count of a stream event in the stream's report
// when the event carried its field (respjson.Field.Valid: present and not
// null), 0 included.
func reportValid(r *llm.UsageReport, c llm.UsageCounter, valid bool, v int64) {
	if valid {
		r.Report(c, int(v))
	}
}

// sdkUsageProvenance is the usage provenance of an SDK message: the SDK
// records which JSON fields were present and non-null (respjson.Field.Valid).
func sdkUsageProvenance(u anthropic.Usage) llm.UsageProvenance {
	return anthropicShapedProvenance(u.JSON.InputTokens.Valid(), u.JSON.OutputTokens.Valid(),
		u.JSON.CacheReadInputTokens.Valid(), u.JSON.CacheCreationInputTokens.Valid())
}

// calculateCost estimates cost for Bedrock Claude models; see bedrockClaudeCost.
func (c *SDKClient) calculateCost(inputTokens, outputTokens, cacheReadTokens, cacheCreationTokens int) float64 {
	return bedrockClaudeCost(c.modelID, inputTokens, outputTokens, cacheReadTokens, cacheCreationTokens)
}

// ChatStream streams tokens as they're generated from Bedrock using the Anthropic SDK.
func (c *SDKClient) ChatStream(ctx context.Context, messages []llmtypes.Message, tools []shuttle.Tool,
	tokenCallback llmtypes.TokenCallback) (*llmtypes.LLMResponse, error) {

	// Convert messages to SDK format
	systemBlocks, sdkMessages := c.convertMessagesToSDK(messages)

	// Validate that we have at least one message
	if len(sdkMessages) == 0 {
		return nil, fmt.Errorf("no valid messages to send (messages may be empty)")
	}

	// Build message params
	params := anthropic.MessageNewParams{
		Model:        anthropic.Model(c.modelID),
		Messages:     sdkMessages,
		MaxTokens:    c.maxTokens,
		Temperature:  c.temperatureParam(ctx),
		Thinking:     c.thinkingConfig(ctx),
		OutputConfig: c.outputConfig(ctx),
	}

	// System blocks carry the compile's cache breakpoints, one per block.
	if len(systemBlocks) > 0 {
		params.System = systemBlocks
	}

	// Add tools if provided; mark the last tool with cache_control.
	// The sanitized→original name mapping is request-local so concurrent
	// requests on a shared client cannot corrupt each other's tool names.
	var toolNameMap map[string]string
	if len(tools) > 0 {
		var sdkTools []anthropic.ToolParam
		var conversionErr error
		sdkTools, toolNameMap, conversionErr = c.convertToolsToSDK(ctx, tools)
		if conversionErr != nil {
			return nil, conversionErr
		}
		// Mark the last tool with cache_control so the entire tool list is cached
		if len(sdkTools) > 0 {
			sdkTools[len(sdkTools)-1].CacheControl = anthropic.NewCacheControlEphemeralParam()
		}
		toolUnions := make([]anthropic.ToolUnionParam, len(sdkTools))
		for i := range sdkTools {
			toolUnions[i] = anthropic.ToolUnionParam{
				OfTool: &sdkTools[i],
			}
		}
		if len(toolUnions) > 0 {
			params.Tools = toolUnions
		}
	}

	// Acquire rate limit slot before initiating the stream to prevent Bedrock throttling.
	// NewStreaming initiates the HTTP request immediately, so we must throttle before calling it.
	if c.rateLimiter != nil {
		if _, rlErr := c.rateLimiter.Do(ctx, func(_ context.Context) (interface{}, error) {
			return nil, nil
		}); rlErr != nil {
			return nil, fmt.Errorf("rate limiter error: %w", rlErr)
		}
	}
	stream := c.client.Messages.NewStreaming(ctx, params)

	// Process stream events
	var contentBuffer strings.Builder
	var toolCalls []llmtypes.ToolCall
	var usage llmtypes.Usage
	// report collects, per usage counter, the value of the latest event that
	// carried its field: input and cache counts from message_start and from
	// message_delta (whose counts are cumulative), the output count from
	// message_delta. It is kept apart from usage, which takes only the output
	// count from message_delta.
	report := llm.NewUsageReport(anthropicShapedProvenance(false, false, false, false), llmtypes.Usage{})
	var stopReason string
	var messageID string

	// Track tool inputs as they stream in (indexed by content block index)
	toolInputBuffers := make(map[int64]*strings.Builder)
	// Map content block index to tool call index in our array
	blockIndexToToolIndex := make(map[int64]int)

	// Streaming thinking assembly: blocks open at content_block_start and
	// accumulate thinking_delta / signature_delta fragments by block index.
	thinkBlocks := make(map[int64]*llmtypes.ThinkingBlock)
	var thinkOrder []int64

	for stream.Next() {
		event := stream.Current()

		switch event.Type {
		case "message_start":
			// Extract message ID and initial usage (including cache tokens)
			messageID = event.Message.ID
			usage.InputTokens = int(event.Message.Usage.InputTokens)
			usage.CacheReadInputTokens = int(event.Message.Usage.CacheReadInputTokens)
			usage.CacheCreationInputTokens = int(event.Message.Usage.CacheCreationInputTokens)
			usage.CacheCreation1hInputTokens = int(event.Message.Usage.CacheCreation.Ephemeral1hInputTokens)
			usage.CacheCreation5mInputTokens = int(event.Message.Usage.CacheCreation.Ephemeral5mInputTokens)
			su := event.Message.Usage
			reportValid(&report, llm.UsageInput, su.JSON.InputTokens.Valid(), su.InputTokens)
			reportValid(&report, llm.UsageCacheRead, su.JSON.CacheReadInputTokens.Valid(), su.CacheReadInputTokens)
			reportValid(&report, llm.UsageCacheWrite, su.JSON.CacheCreationInputTokens.Valid(), su.CacheCreationInputTokens)

		case "content_block_start":
			if event.ContentBlock.Type == "thinking" || event.ContentBlock.Type == "redacted_thinking" {
				blk := &llmtypes.ThinkingBlock{Type: event.ContentBlock.Type,
					Thinking: event.ContentBlock.Thinking, Signature: event.ContentBlock.Signature}
				if event.ContentBlock.Type == "redacted_thinking" {
					blk.Thinking = event.ContentBlock.Data
				}
				thinkBlocks[event.Index] = blk
				thinkOrder = append(thinkOrder, event.Index)
			}
			// Check if this is a tool use block
			if event.ContentBlock.Type == "tool_use" {
				// Start tracking a new tool call - reverse map sanitized name.
				// The SDK path sends the call's id and name here, before any
				// argument deltas.
				toolCallIndex := len(toolCalls)
				toolCalls = append(toolCalls, llmtypes.ToolCall{
					ID:    event.ContentBlock.ID,
					Name:  llm.ReverseToolName(toolNameMap, event.ContentBlock.Name),
					Input: make(map[string]interface{}), // Will be populated from deltas
				})
				// Initialize buffer for this tool's input JSON
				toolInputBuffers[event.Index] = &strings.Builder{}
				// Map block index to tool call index
				blockIndexToToolIndex[event.Index] = toolCallIndex
			}

		case "content_block_delta":
			// Handle text delta
			if event.Delta.Type == "text_delta" && event.Delta.Text != "" {
				token := event.Delta.Text
				contentBuffer.WriteString(token)

				// Call token callback (non-blocking)
				if tokenCallback != nil {
					tokenCallback(token)
				}
			}

			// Handle thinking deltas — accumulated only, never forwarded to
			// the token callback.
			if event.Delta.Type == "thinking_delta" {
				if blk, ok := thinkBlocks[event.Index]; ok {
					blk.Thinking += event.Delta.Thinking
				}
			}
			if event.Delta.Type == "signature_delta" {
				if blk, ok := thinkBlocks[event.Index]; ok {
					blk.Signature += event.Delta.Signature
				}
			}

			// Handle tool input delta
			if event.Delta.Type == "input_json_delta" {
				// Tool-input deltas never reach tokenCallback (text only);
				// report them as stream activity, then accumulate the JSON.
				// The buffer is the only copy of the arguments: it is parsed at
				// content_block_stop, so a call truncated mid-argument leaves
				// ToolCall.Input empty instead of leaking a stray key.
				if buf, exists := toolInputBuffers[event.Index]; exists && event.Delta.PartialJSON != "" {
					buf.WriteString(event.Delta.PartialJSON)
					if toolIdx, ok := blockIndexToToolIndex[event.Index]; ok && toolIdx < len(toolCalls) {
						llmtypes.NotifyToolInputProgress(ctx, llmtypes.ToolInputProgress{
							Index:      toolIdx,
							ToolCallID: toolCalls[toolIdx].ID,
							ToolName:   toolCalls[toolIdx].Name,
							Bytes:      buf.Len(),
						})
					}
				}
				llmtypes.NotifyStreamActivity(ctx)
			}

		case "content_block_stop":
			// Finalize tool input: parse accumulated JSON
			if buf, exists := toolInputBuffers[event.Index]; exists && buf.Len() > 0 {
				var input map[string]interface{}
				if err := json.Unmarshal([]byte(buf.String()), &input); err == nil {
					// Update the tool call with parsed input using the mapped index
					if toolIdx, ok := blockIndexToToolIndex[event.Index]; ok && toolIdx < len(toolCalls) {
						toolCalls[toolIdx].Input = input
					}
				}
			}
			// Clean up state for this block — unconditionally, so a
			// call with no arguments doesn't leave its entries behind.
			delete(toolInputBuffers, event.Index)
			delete(blockIndexToToolIndex, event.Index)
		case "message_delta":
			// Update stop reason and output tokens
			if event.Delta.StopReason != "" {
				stopReason = string(event.Delta.StopReason)
			}
			if event.Usage.OutputTokens > 0 {
				usage.OutputTokens = int(event.Usage.OutputTokens)
			}
			du := event.Usage
			reportValid(&report, llm.UsageOutput, du.JSON.OutputTokens.Valid(), du.OutputTokens)
			reportValid(&report, llm.UsageInput, du.JSON.InputTokens.Valid(), du.InputTokens)
			reportValid(&report, llm.UsageCacheRead, du.JSON.CacheReadInputTokens.Valid(), du.CacheReadInputTokens)
			reportValid(&report, llm.UsageCacheWrite, du.JSON.CacheCreationInputTokens.Valid(), du.CacheCreationInputTokens)
			if event.Usage.OutputTokensDetails.ThinkingTokens > 0 {
				usage.ThinkingTokens = int(event.Usage.OutputTokensDetails.ThinkingTokens)
			}

		case "message_stop":
			// Final usage data
			// (usually already set by message_delta, but use this as fallback)
		}
	}

	// Check for stream errors (EOF is normal at end of stream)
	if err := stream.Err(); err != nil && err != io.EOF {
		if llm.IsBedrockContextTooLong(err) {
			return nil, fmt.Errorf("stream error: %s: %w", err, llm.ErrContextTooLong)
		}
		return nil, fmt.Errorf("stream error: %w", err)
	}

	// Build final response
	usage.Effort = c.effort()
	usage.TotalTokens = usage.InputTokens + usage.OutputTokens
	// The total is input plus output, as the client computes it.
	if in, ok := report.Value(llm.UsageInput); ok {
		if out, ok := report.Value(llm.UsageOutput); ok {
			report.Report(llm.UsageTotal, in+out)
		}
	}
	if _, ok := report.Value(llm.UsageTotal); !ok {
		report.Provenance.Total = llm.SumSource(report.Provenance.Input, report.Provenance.Output)
	}
	usage.CostUSD = c.calculateCost(usage.InputTokens, usage.OutputTokens, usage.CacheReadInputTokens, usage.CacheCreationInputTokens)

	// Record token usage for rate limiter metrics
	if c.rateLimiter != nil {
		totalTokens := int64(usage.InputTokens + usage.OutputTokens)
		c.rateLimiter.RecordTokenUsage(totalTokens)
	}

	// Assemble streamed thinking in arrival order; non-redacted text feeds
	// Thinking (display/persistence).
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
		Metadata: markBedrockCost(c.modelID, promptTokens(usage), report.CostProvenance(usage), report.Apply(map[string]interface{}{
			"model":       c.modelID,
			"stop_reason": stopReason,
			"message_id":  messageID,
			"streaming":   true,
		}, usage)),
	}, nil
}

// Ensure SDKClient implements both LLMProvider and StreamingLLMProvider interfaces
var _ llmtypes.LLMProvider = (*SDKClient)(nil)
var _ llmtypes.StreamingLLMProvider = (*SDKClient)(nil)
