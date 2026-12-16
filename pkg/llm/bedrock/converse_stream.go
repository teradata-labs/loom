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
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime/document"
	bedrocktypes "github.com/aws/aws-sdk-go-v2/service/bedrockruntime/types"
	"github.com/teradata-labs/loom/pkg/llm"
	llmtypes "github.com/teradata-labs/loom/pkg/llm/types"
	"github.com/teradata-labs/loom/pkg/shuttle"
	loomtypes "github.com/teradata-labs/loom/pkg/types"
)

// ChatStream is DISABLED due to bugs with document.NewLazyDocument causing empty tool inputs.
// The ConverseStream API cannot properly serialize tool schemas, resulting in all tool calls
// having empty parameters ({}). Use the non-streaming Chat() method instead.
func (c *Client) ChatStream(ctx context.Context, messages []llmtypes.Message, tools []shuttle.Tool, tokenCallback llmtypes.TokenCallback) (*llmtypes.LLMResponse, error) {
	// DISABLED: Fall back to non-streaming
	// The ConverseStream API has issues with tool parameter serialization
	return c.Chat(ctx, messages, tools)
}

// convertMessagesToConverse converts internal messages to Bedrock Converse API format.
// CRITICAL: AWS Bedrock requires all tool results from the same turn to be in a single user message.
// We aggregate consecutive tool messages into one message with multiple tool_result blocks.
// Sanitized → original names of tool calls found in the history are recorded in
// nameMap when it is non-nil.
func (c *Client) convertMessagesToConverse(messages []llmtypes.Message, nameMap map[string]string) ([]bedrocktypes.SystemContentBlock, []bedrocktypes.Message) {
	var systemBlocks []bedrocktypes.SystemContentBlock
	var converseMessages []bedrocktypes.Message

	// Track pending tool results to aggregate them
	var pendingToolResults []bedrocktypes.ContentBlock

	// Helper to flush pending tool results — routes through appendUserOrCoalesce
	// so tool_results merge into any adjacent user-role message.
	flushToolResults := func() {
		if len(pendingToolResults) > 0 {
			converseMessages = appendUserOrCoalesceConverse(converseMessages, pendingToolResults)
			pendingToolResults = nil
		}
	}

	for _, msg := range messages {
		switch msg.Role {
		case "system":
			// System messages go in separate system field
			if msg.Content != "" {
				systemBlocks = append(systemBlocks, &bedrocktypes.SystemContentBlockMemberText{
					Value: msg.Content,
				})
			}

		case "user":
			// Flush any pending tool results before adding user message
			flushToolResults()

			var contentBlocks []bedrocktypes.ContentBlock

			// Handle multi-modal content blocks
			if len(msg.ContentBlocks) > 0 {
				for _, block := range msg.ContentBlocks {
					switch block.Type {
					case "text":
						if block.Text != "" {
							contentBlocks = append(contentBlocks, &bedrocktypes.ContentBlockMemberText{
								Value: block.Text,
							})
						}
					case "image":
						if img, ok := converseImage(block.Image); ok {
							contentBlocks = append(contentBlocks, &bedrocktypes.ContentBlockMemberImage{Value: img})
						}
					}
				}
			} else if msg.Content != "" {
				// Plain text message
				contentBlocks = append(contentBlocks, &bedrocktypes.ContentBlockMemberText{
					Value: msg.Content,
				})
			}

			if len(contentBlocks) > 0 {
				// Coalesce with any adjacent user message (e.g. a just-flushed
				// tool_result plus a manage_skills text_body sidecar) so we
				// never emit two consecutive user wire messages.
				converseMessages = appendUserOrCoalesceConverse(converseMessages, contentBlocks)
			}

		case "assistant":
			// Flush any pending tool results before adding assistant message
			flushToolResults()

			var contentBlocks []bedrocktypes.ContentBlock

			// Add text content if present
			if msg.Content != "" {
				contentBlocks = append(contentBlocks, &bedrocktypes.ContentBlockMemberText{
					Value: msg.Content,
				})
			}

			// Add tool calls
			for _, tc := range msg.ToolCalls {
				// Ensure input is never nil
				input := tc.Input
				if input == nil {
					input = map[string]interface{}{}
				}

				// Convert input to document.Interface
				inputDoc := document.NewLazyDocument(input)

				contentBlocks = append(contentBlocks, &bedrocktypes.ContentBlockMemberToolUse{
					Value: bedrocktypes.ToolUseBlock{
						ToolUseId: aws.String(tc.ID),
						Name:      aws.String(llm.SanitizeToolName(tc.Name)),
						Input:     inputDoc,
					},
				})

				// Store name mapping for later
				if nameMap != nil {
					nameMap[llm.SanitizeToolName(tc.Name)] = tc.Name
				}
			}

			if len(contentBlocks) > 0 {
				converseMessages = append(converseMessages, bedrocktypes.Message{
					Role:    bedrocktypes.ConversationRoleAssistant,
					Content: contentBlocks,
				})
			}

		case "tool":
			// Tool results must be aggregated into a single user message
			// Add this tool result to pending results (will be flushed when we see next non-tool message)
			var toolResultContent bedrocktypes.ToolResultContentBlock

			// Try to parse content as JSON for structured results
			var contentData interface{}
			if err := json.Unmarshal([]byte(msg.Content), &contentData); err == nil {
				// Content is valid JSON - use JSON block
				toolResultDoc := document.NewLazyDocument(contentData)
				toolResultContent = &bedrocktypes.ToolResultContentBlockMemberJson{
					Value: toolResultDoc,
				}
			} else {
				// Content is plain text (including error messages) - use text block
				toolResultContent = &bedrocktypes.ToolResultContentBlockMemberText{
					Value: msg.Content,
				}
			}

			// Add to pending tool results (will be combined into one message)
			pendingToolResults = append(pendingToolResults, &bedrocktypes.ContentBlockMemberToolResult{
				Value: bedrocktypes.ToolResultBlock{
					ToolUseId: aws.String(msg.ToolUseID),
					Content: append([]bedrocktypes.ToolResultContentBlock{
						toolResultContent,
					}, converseToolImages(msg)...),
				},
			})
		}
	}

	// Flush any remaining tool results at the end
	flushToolResults()

	return systemBlocks, converseMessages
}

// appendUserOrCoalesceConverse appends content blocks to the last user message
// in the list when that last message is user-role; otherwise it appends a new
// user message. This is the sole path by which user-role wire messages are
// produced by the converter, so it guarantees the outgoing message list never
// contains two consecutive user-role messages — which Bedrock/Anthropic reject
// as "roles must alternate". It also lets a tool_result and an immediately-
// following user-role text (e.g. the manage_skills skill-body sidecar) share
// a single wire user message with mixed content blocks.
func appendUserOrCoalesceConverse(msgs []bedrocktypes.Message, blocks []bedrocktypes.ContentBlock) []bedrocktypes.Message {
	if len(blocks) == 0 {
		return msgs
	}
	if n := len(msgs); n > 0 && msgs[n-1].Role == bedrocktypes.ConversationRoleUser {
		msgs[n-1].Content = append(msgs[n-1].Content, blocks...)
		return msgs
	}
	return append(msgs, bedrocktypes.Message{
		Role:    bedrocktypes.ConversationRoleUser,
		Content: blocks,
	})
}

// convertToolsToConverse converts shuttle tools to Bedrock Converse ToolConfiguration.
// When nameMap is non-nil it receives this request's sanitized → original names.
func (c *Client) convertToolsToConverse(ctx context.Context, tools []shuttle.Tool, nameMap map[string]string) (*bedrocktypes.ToolConfiguration, error) {
	var converseTools []bedrocktypes.Tool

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

		// Convert input schema
		var inputSchema bedrocktypes.ToolInputSchema

		if schemaMap != nil {
			// Build JSON schema document
			c.fitToolSchema(ctx, originalName, schemaMap)

			// Debug: Log the schema map before converting to document
			if os.Getenv("LOOM_DEBUG_BEDROCK") == "1" {
				schemaJSON, _ := json.MarshalIndent(schemaMap, "", "  ")
				fmt.Printf("DEBUG: Schema for tool %s:\n%s\n", sanitizedName, schemaJSON)
			}

			// Create document from the schema map
			// NOTE: Pass the map value, not a pointer to it
			doc := document.NewLazyDocument(schemaMap)
			inputSchema = &bedrocktypes.ToolInputSchemaMemberJson{
				Value: doc,
			}
		}

		// Create tool specification
		converseTools = append(converseTools, &bedrocktypes.ToolMemberToolSpec{
			Value: bedrocktypes.ToolSpecification{
				Name:        aws.String(sanitizedName),
				Description: aws.String(tool.Description()),
				InputSchema: inputSchema,
			},
		})
	}

	if len(converseTools) == 0 {
		return nil, nil
	}
	return &bedrocktypes.ToolConfiguration{
		Tools: converseTools,
	}, nil
}

// converseImage is an agent image as a Converse image block. Converse takes
// the raw bytes (the SDK encodes them) and the format without the "image/"
// prefix ("png", "jpeg", "gif", "webp"); a URL source or bad base64 is skipped.
func converseImage(img *loomtypes.ImageContent) (bedrocktypes.ImageBlock, bool) {
	if img == nil || img.Source.Type != "base64" {
		return bedrocktypes.ImageBlock{}, false
	}
	raw, err := base64.StdEncoding.DecodeString(img.Source.Data)
	if err != nil {
		return bedrocktypes.ImageBlock{}, false
	}
	return bedrocktypes.ImageBlock{
		Format: bedrocktypes.ImageFormat(strings.TrimPrefix(strings.ToLower(img.Source.MediaType), "image/")),
		Source: &bedrocktypes.ImageSourceMemberBytes{Value: raw},
	}, true
}

// converseToolImages are the images a tool returned, as tool result content
// (on a tool row ContentBlocks hold the images only).
func converseToolImages(msg llmtypes.Message) []bedrocktypes.ToolResultContentBlock {
	var out []bedrocktypes.ToolResultContentBlock
	for _, b := range msg.ContentBlocks {
		if b.Type != "image" {
			continue
		}
		if img, ok := converseImage(b.Image); ok {
			out = append(out, &bedrocktypes.ToolResultContentBlockMemberImage{Value: img})
		}
	}
	return out
}
