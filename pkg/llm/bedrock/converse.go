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
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime/document"
	bedrocktypes "github.com/aws/aws-sdk-go-v2/service/bedrockruntime/types"
	llmtypes "github.com/teradata-labs/loom/pkg/llm/types"
	"github.com/teradata-labs/loom/pkg/observability"
	"github.com/teradata-labs/loom/pkg/shuttle"
	"github.com/teradata-labs/loom/pkg/types"
	"go.uber.org/zap"
)

// inferenceConfig is what a Converse call sends beside its messages. A
// temperature is sent only when one was configured, and never to a model
// that refuses the field (refusesTemperature): the server's llm.temperature
// and the provider factory default to 1.0, so a configured value reaches this
// client whether or not anyone chose it.
func (c *Client) inferenceConfig() *bedrocktypes.InferenceConfiguration {
	cfg := &bedrocktypes.InferenceConfiguration{
		MaxTokens: aws.Int32(types.SafeInt32(c.maxTokens)),
	}
	if c.temperature != 0 && !refusesTemperature(c.modelID) {
		cfg.Temperature = aws.Float32(float32(c.temperature))
	}
	return cfg
}

// refusesTemperature reports whether a Bedrock model refuses any request
// that carries a temperature ("This model doesn't support the temperature
// field"). The OpenAI GPT models do (us.openai.gpt-5.4 and later). The
// open-weight gpt-oss models are OpenAI ids too and are sent a configured
// temperature as every other model is: the Bedrock user guide maps the
// OpenAI temperature field to Converse's inferenceConfig.temperature for
// them and shows a Converse request that carries one
// (https://docs.aws.amazon.com/bedrock/latest/userguide/model-parameters-openai.html).
//
// The model is recognised by its id (IsOpenAIModel), so one behind an ARN
// that carries no model name is not recognised and is sent a configured
// temperature.
func refusesTemperature(modelID string) bool {
	return IsOpenAIModel(modelID) && !strings.Contains(strings.ToLower(modelID), "gpt-oss")
}

// noteTemperatureLeftOut records that a temperature somebody chose is not
// being sent: a span event on each request, and one log line for the life of
// the client. 1.0 is not reported: it is what the server's llm.temperature
// and the provider factory hand over when nobody set one, and a line for it
// would be written for every such model on every server.
func (c *Client) noteTemperatureLeftOut(ctx context.Context) {
	if c.temperature == 0 || c.temperature == 1.0 || !refusesTemperature(c.modelID) {
		return
	}
	c.temperatureLeftOut.Do(func() {
		zap.L().Warn("bedrock: the configured temperature is not sent; the model refuses the field and runs at its own",
			zap.String("model", c.modelID), zap.Float64("temperature", c.temperature))
	})
	if span := observability.SpanFromContext(ctx); span != nil {
		span.AddEvent("llm.temperature.left_out", map[string]interface{}{
			"model": c.modelID, "temperature": c.temperature,
		})
	}
}

// ChatConverse implements non-streaming using AWS Bedrock Converse API.
// This is the modern, unified API that properly handles tool use.
// This method is used when streaming is not needed or disabled.
func (c *Client) ChatConverse(ctx context.Context, messages []llmtypes.Message, tools []shuttle.Tool) (*llmtypes.LLMResponse, error) {
	startTime := time.Now()

	// Convert messages and tools to Converse API format (reuses same converter as streaming)
	// The sanitized → original tool-name map is per request: the client is
	// shared across sessions (server provider pool).
	nameMap := make(map[string]string)
	systemBlocks, converseMessages := c.convertMessagesToConverse(messages, nameMap)

	// Validate that we have at least one message
	if len(converseMessages) == 0 {
		return nil, fmt.Errorf("no valid messages to send (messages may be empty)")
	}

	// Build Converse input
	c.noteTemperatureLeftOut(ctx)
	input := &bedrockruntime.ConverseInput{
		ModelId:         aws.String(c.modelID),
		Messages:        converseMessages,
		InferenceConfig: c.inferenceConfig(),
	}

	// Debug logging if LOOM_DEBUG_BEDROCK is set
	if os.Getenv("LOOM_DEBUG_BEDROCK") == "1" {
		debugJSON, _ := json.MarshalIndent(map[string]interface{}{
			"model_id":         c.modelID,
			"num_messages":     len(converseMessages),
			"num_system":       len(systemBlocks),
			"has_tools":        len(tools) > 0,
			"inference_config": input.InferenceConfig,
		}, "", "  ")
		fmt.Printf("\n=== BEDROCK CONVERSE REQUEST (NON-STREAMING) ===\n%s\n", debugJSON)

		// Log last 2 messages for debugging
		for i := len(converseMessages) - 2; i < len(converseMessages) && i >= 0; i++ {
			msg := converseMessages[i]
			fmt.Printf("\nMessage %d [%s]:\n", i, msg.Role)
			for j, block := range msg.Content {
				switch b := block.(type) {
				case *bedrocktypes.ContentBlockMemberText:
					fmt.Printf("  Block %d [text]: %q\n", j, b.Value)
				case *bedrocktypes.ContentBlockMemberToolUse:
					fmt.Printf("  Block %d [tool_use]: %s (id: %s)\n", j, aws.ToString(b.Value.Name), aws.ToString(b.Value.ToolUseId))
				case *bedrocktypes.ContentBlockMemberToolResult:
					fmt.Printf("  Block %d [tool_result]: tool_use_id=%s\n", j, aws.ToString(b.Value.ToolUseId))
					for k, content := range b.Value.Content {
						switch c := content.(type) {
						case *bedrocktypes.ToolResultContentBlockMemberText:
							preview := c.Value
							if len(preview) > 100 {
								preview = preview[:100] + "..."
							}
							fmt.Printf("    Content %d [text]: %q\n", k, preview)
						case *bedrocktypes.ToolResultContentBlockMemberJson:
							fmt.Printf("    Content %d [json]: <document>\n", k)
						}
					}
				}
			}
		}
		fmt.Printf("=== END REQUEST ===\n\n")
	}

	// Add system prompts if present
	if len(systemBlocks) > 0 {
		input.System = systemBlocks
	}

	// Add tools if provided
	if len(tools) > 0 {
		toolConfig, err := c.convertToolsToConverse(ctx, tools, nameMap)
		if err != nil {
			return nil, err
		}
		input.ToolConfig = toolConfig
	}

	// Execute Converse with rate limiting if configured
	var output *bedrockruntime.ConverseOutput
	var err error

	if c.rateLimiter != nil {
		result, err := c.rateLimiter.Do(ctx, func(ctx context.Context) (interface{}, error) {
			return c.client.Converse(ctx, input)
		})
		if err != nil {
			return nil, runtimeCallError("bedrock converse failed", err)
		}
		output = result.(*bedrockruntime.ConverseOutput)
	} else {
		output, err = c.client.Converse(ctx, input)
		if err != nil {
			return nil, runtimeCallError("bedrock converse failed", err)
		}
	}

	// Debug logging
	if os.Getenv("LOOM_DEBUG_BEDROCK") == "1" {
		fmt.Printf("\n=== BEDROCK CONVERSE RESPONSE ===\n")
		fmt.Printf("Stop Reason: %s\n", output.StopReason)
		if output.Usage != nil {
			fmt.Printf("Usage: input=%d output=%d total=%d\n",
				aws.ToInt32(output.Usage.InputTokens),
				aws.ToInt32(output.Usage.OutputTokens),
				aws.ToInt32(output.Usage.TotalTokens))
		}
		fmt.Printf("=== END RESPONSE ===\n\n")
	}

	// Extract response content
	var contentText string
	var thinkingText string
	var toolCalls []llmtypes.ToolCall

	if output.Output != nil {
		switch o := output.Output.(type) {
		case *bedrocktypes.ConverseOutputMemberMessage:
			// Extract content blocks from the message
			for _, block := range o.Value.Content {
				switch b := block.(type) {
				case *bedrocktypes.ContentBlockMemberText:
					contentText += b.Value

				case *bedrocktypes.ContentBlockMemberReasoningContent:
					thinkingText += reasoningContentText(b.Value)

				case *bedrocktypes.ContentBlockMemberToolUse:
					// Extract tool call
					toolCall := llmtypes.ToolCall{
						ID:    aws.ToString(b.Value.ToolUseId),
						Name:  aws.ToString(b.Value.Name),
						Input: toolUseInputToMap(b.Value.Input),
					}

					// Map sanitized name back to original name
					if originalName, found := nameMap[toolCall.Name]; found {
						toolCall.Name = originalName
					}

					toolCalls = append(toolCalls, toolCall)
				}
			}
		}
	}

	// Extract usage
	usage := llmtypes.Usage{}
	if output.Usage != nil {
		usage.InputTokens = int(aws.ToInt32(output.Usage.InputTokens))
		usage.OutputTokens = int(aws.ToInt32(output.Usage.OutputTokens))
		usage.TotalTokens = int(aws.ToInt32(output.Usage.TotalTokens))
		usage.CacheReadInputTokens = int(aws.ToInt32(output.Usage.CacheReadInputTokens))
		usage.CacheCreationInputTokens = int(aws.ToInt32(output.Usage.CacheWriteInputTokens))
		usage.CostUSD = c.calculateCost(usage.InputTokens, usage.OutputTokens,
			usage.CacheReadInputTokens, usage.CacheCreationInputTokens)
	}

	// Build response
	response := &llmtypes.LLMResponse{
		Content:    contentText,
		Thinking:   thinkingText,
		ToolCalls:  toolCalls,
		StopReason: string(output.StopReason),
		Usage:      usage,
		Metadata: map[string]interface{}{
			"model":       c.modelID,
			"stop_reason": output.StopReason,
			"latency_ms":  time.Since(startTime).Milliseconds(),
		},
	}

	// Record token usage for rate limiter metrics
	if c.rateLimiter != nil {
		c.rateLimiter.RecordTokenUsage(int64(usage.TotalTokens))
	}

	return response, nil
}

// toolUseInputToMap converts a Converse toolUse input document into the
// map form the rest of the stack expects.
//
// The document's concrete response type keeps its value in an unexported
// field and implements MarshalSmithyDocument, not json.Marshaler — so a
// plain json.Marshal(doc) serializes an empty struct ("{}") and silently
// drops every tool argument. Models then see each call rejected for
// missing required parameters and re-issue it turn after turn (observed
// live with DeepSeek/Qwen on Bedrock Converse: an endless manage_skills
// retry loop). MarshalSmithyDocument is the correct accessor for the raw
// JSON. A nil document or a non-object input degrades to an empty map,
// and the tool's own validation reports the missing arguments.
func toolUseInputToMap(doc document.Interface) map[string]interface{} {
	input := make(map[string]interface{})
	if doc == nil {
		return input
	}
	raw, err := doc.MarshalSmithyDocument()
	if err != nil {
		return input
	}
	_ = json.Unmarshal(raw, &input)
	return input
}

// reasoningContentText extracts the model's reasoning text from a Converse
// reasoningContent block. Reasoning models on Bedrock (DeepSeek, Qwen, ...)
// interleave these with text/toolUse blocks; before this they were silently
// dropped, so a reasoning-heavy turn could surface as an empty response.
// The text maps to LLMResponse.Thinking — never Content — reasoning is not
// part of the user-facing answer and must not enter the replayed
// conversation. Redacted reasoning (encrypted bytes) has no readable text
// and is skipped.
func reasoningContentText(rc bedrocktypes.ReasoningContentBlock) string {
	if r, ok := rc.(*bedrocktypes.ReasoningContentBlockMemberReasoningText); ok {
		return aws.ToString(r.Value.Text)
	}
	return ""
}
