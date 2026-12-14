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
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/teradata-labs/loom/pkg/observability"
	"github.com/teradata-labs/loom/pkg/shuttle"
	"github.com/teradata-labs/loom/pkg/types"
	"github.com/xeipuuv/gojsonschema"
)

func TestNewClient_Defaults(t *testing.T) {
	// Note: This test will fail without AWS credentials
	// Skip in CI/CD without credentials
	t.Skip("Skipping Bedrock client creation test - requires AWS credentials")

	client, err := NewClient(Config{})
	require.NoError(t, err)
	assert.NotNil(t, client)
	assert.Equal(t, "us.anthropic.claude-sonnet-4-5-20250929-v1:0", client.modelID)
	assert.Equal(t, "us-east-1", client.region)
	assert.Equal(t, 4096, client.maxTokens)
	assert.Equal(t, 1.0, client.temperature)
}

func TestClient_NameAndModel(t *testing.T) {
	client := &Client{
		modelID: "us.anthropic.claude-sonnet-4-5-20250929-v1:0",
	}
	assert.Equal(t, "bedrock", client.Name())
	assert.Equal(t, "us.anthropic.claude-sonnet-4-5-20250929-v1:0", client.Model())
}

func TestClient_ConvertMessages(t *testing.T) {
	client := &Client{}

	messages := []types.Message{
		{Role: "user", Content: "Hello"},
		{Role: "assistant", Content: "Hi there!"},
		{
			Role:    "assistant",
			Content: "Let me use a tool.",
			ToolCalls: []types.ToolCall{
				{
					ID:    "tool_123",
					Name:  "get_weather",
					Input: map[string]interface{}{"city": "SF"},
				},
			},
		},
		{
			Role:      "tool",
			Content:   "{\"temp\": 72}",
			ToolUseID: "tool_123",
		},
	}

	_, apiMessages := client.convertMessages(messages)

	// Should have 4 messages
	require.Len(t, apiMessages, 4)

	// First message: user
	assert.Equal(t, "user", apiMessages[0]["role"])
	content := apiMessages[0]["content"].([]map[string]interface{})
	assert.Len(t, content, 1)
	assert.Equal(t, "text", content[0]["type"])
	assert.Equal(t, "Hello", content[0]["text"])

	// Second message: assistant text only
	assert.Equal(t, "assistant", apiMessages[1]["role"])
	content = apiMessages[1]["content"].([]map[string]interface{})
	assert.Len(t, content, 1)
	assert.Equal(t, "text", content[0]["type"])
	assert.Equal(t, "Hi there!", content[0]["text"])

	// Third message: assistant with text and tool use
	assert.Equal(t, "assistant", apiMessages[2]["role"])
	content = apiMessages[2]["content"].([]map[string]interface{})
	assert.Len(t, content, 2)
	assert.Equal(t, "text", content[0]["type"])
	assert.Equal(t, "tool_use", content[1]["type"])
	assert.Equal(t, "tool_123", content[1]["id"])
	assert.Equal(t, "get_weather", content[1]["name"])

	// Fourth message: tool result (as user message)
	assert.Equal(t, "user", apiMessages[3]["role"])
	content = apiMessages[3]["content"].([]map[string]interface{})
	assert.Len(t, content, 1)
	assert.Equal(t, "tool_result", content[0]["type"])
	assert.Equal(t, "tool_123", content[0]["tool_use_id"])
	assert.Equal(t, "{\"temp\": 72}", content[0]["content"])
}

func TestClient_ConvertMessages_NilToolInput(t *testing.T) {
	client := &Client{}

	// Test tool call with nil input (no required parameters)
	messages := []types.Message{
		{Role: "user", Content: "List databases"},
		{
			Role: "assistant",
			ToolCalls: []types.ToolCall{
				{
					ID:    "tool_456",
					Name:  "list_databases",
					Input: nil, // Tools with no required params can have nil input
				},
			},
		},
	}

	_, apiMessages := client.convertMessages(messages)

	// Should have 2 messages
	require.Len(t, apiMessages, 2)

	// Second message: assistant with tool use (nil input)
	assert.Equal(t, "assistant", apiMessages[1]["role"])
	content := apiMessages[1]["content"].([]map[string]interface{})
	assert.Len(t, content, 1)
	assert.Equal(t, "tool_use", content[0]["type"])
	assert.Equal(t, "tool_456", content[0]["id"])
	assert.Equal(t, "list_databases", content[0]["name"])

	// CRITICAL: input must be an empty object {}, not null
	// Bedrock rejects null input with ValidationException
	input, ok := content[0]["input"]
	require.True(t, ok, "input field must be present")
	require.NotNil(t, input, "input must not be nil")
	inputMap, ok := input.(map[string]interface{})
	require.True(t, ok, "input must be a map")
	assert.Len(t, inputMap, 0, "input should be an empty map")
}

func TestClient_ConvertMessages_ToolNameSanitization(t *testing.T) {
	client := &Client{}

	// Test that tool names with colons are sanitized in assistant tool calls
	// This is critical for MCP tools like "filesystem:read_file"
	messages := []types.Message{
		{Role: "user", Content: "Read the file"},
		{
			Role: "assistant",
			ToolCalls: []types.ToolCall{
				{
					ID:    "tool_789",
					Name:  "filesystem:read_file", // MCP tool name with colon
					Input: map[string]interface{}{"path": "/tmp/test.txt"},
				},
			},
		},
	}

	_, apiMessages := client.convertMessages(messages)

	// Should have 2 messages
	require.Len(t, apiMessages, 2)

	// Second message: assistant with tool use
	assert.Equal(t, "assistant", apiMessages[1]["role"])
	content := apiMessages[1]["content"].([]map[string]interface{})
	assert.Len(t, content, 1)
	assert.Equal(t, "tool_use", content[0]["type"])

	// CRITICAL: Tool name must be sanitized (colon → underscore)
	// Bedrock requires tool names to match ^[a-zA-Z0-9_-]{1,64}$
	toolName, ok := content[0]["name"]
	require.True(t, ok, "name field must be present")
	assert.Equal(t, "filesystem_read_file", toolName, "tool name must be sanitized")
}

func TestClient_ConvertTools(t *testing.T) {
	client := &Client{}

	mockTool := &mockTool{
		name:        "get_weather",
		description: "Get weather for a city",
		schema: &shuttle.JSONSchema{
			Type: "object",
			Properties: map[string]*shuttle.JSONSchema{
				"city": {
					Type:        "string",
					Description: "City name",
				},
				"units": {
					Type:        "string",
					Description: "Temperature units",
					Enum:        []interface{}{"celsius", "fahrenheit"},
				},
			},
			Required: []string{"city"},
		},
	}

	apiTools, err := client.convertTools(context.Background(), []shuttle.Tool{mockTool}, make(map[string]string))
	require.NoError(t, err)

	require.Len(t, apiTools, 1)

	tool := apiTools[0]
	assert.Equal(t, "get_weather", tool["name"])
	assert.Equal(t, "Get weather for a city", tool["description"])

	schema := tool["input_schema"].(map[string]interface{})
	assert.Equal(t, "object", schema["type"])

	props := schema["properties"].(map[string]interface{})
	assert.Len(t, props, 2)

	cityProp := props["city"].(map[string]interface{})
	assert.Equal(t, "string", cityProp["type"])
	assert.Equal(t, "City name", cityProp["description"])

	unitsProp := props["units"].(map[string]interface{})
	assert.Equal(t, "string", unitsProp["type"])
	assert.Contains(t, unitsProp, "enum")

	required := schema["required"].([]string)
	assert.Equal(t, []string{"city"}, required)
}

func TestClient_ToolSchemaRequest(t *testing.T) {
	t.Setenv("AWS_BEARER_TOKEN_BEDROCK", "")
	const schemaJSON = `{"type":"object","description":"Task input","required":["tasks"],"allOf":[{"type":"object","properties":{},"not":{"required":["forbidden"]}}],"properties":{
		"tasks":{"type":"array","description":"Tasks to create","items":{
			"type":"object","description":"A task","required":["idx","subject","details"],"properties":{
				"idx":{"type":"integer","description":"1-based task number","minimum":0,"maximum":100},
				"subject":{"type":"string","description":"Short task title","minLength":0,"maxLength":80,"pattern":"^[A-Z]","format":"text","enum":["Task"],"default":"Task"},
				"details":{"type":"object","required":["active"],"properties":{"active":{"type":"boolean","default":false}}},
				"matrix":{"type":"array","items":{"type":"array","items":{"type":"integer"}}},
				"nullable":{"anyOf":[{"type":"integer"},{"type":"null"}]},
				"choice":{"oneOf":[{"type":"string"},{"type":"number"}]},
				"excluded":{"not":{"type":"null"}},
				"empty":{"type":"object","properties":{}}
			}
		}}
	}}`
	for _, mode := range []string{"chat", "stream", "converse"} {
		t.Run(mode, func(t *testing.T) {
			captured := make(chan map[string]interface{}, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var request map[string]interface{}
				if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
					t.Error(err)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				captured <- request
				w.Header().Set("Content-Type", "application/json")
				if mode == "converse" {
					_, _ = w.Write([]byte(`{"output":{"message":{"role":"assistant","content":[{"text":"ok"}]}},"stopReason":"end_turn","usage":{"inputTokens":1,"outputTokens":1,"totalTokens":2},"metrics":{"latencyMs":1}}`))
				} else {
					_, _ = w.Write([]byte(`{"content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn"}`))
				}
			}))
			defer server.Close()
			schema, err := shuttle.FromJSON([]byte(schemaJSON))
			require.NoError(t, err)
			inputTools := []shuttle.Tool{
				&mockTool{name: "create_tasks", schema: schema},
				&mockTool{name: "no_arguments", schema: &shuttle.JSONSchema{}},
				&mockTool{name: "description_only", schema: &shuttle.JSONSchema{Description: "No arguments"}},
				&mockTool{name: "incompatible", schema: &shuttle.JSONSchema{AnyOf: []*shuttle.JSONSchema{{Type: "object"}}}},
			}
			client := &Client{
				client: bedrockruntime.New(bedrockruntime.Options{
					Region:       "us-east-1",
					BaseEndpoint: aws.String(server.URL),
					Credentials:  credentials.NewStaticCredentialsProvider("test-key", "test-secret", ""),
					HTTPClient:   server.Client(),
				}),
				modelID:   DefaultBedrockModelID,
				maxTokens: DefaultBedrockMaxTokens,
			}
			messages := []types.Message{{Role: "user", Content: "Create tasks"}}
			span := &observability.Span{}
			ctx := observability.ContextWithSpan(context.Background(), span)
			switch mode {
			case "stream":
				_, err = client.ChatStream(ctx, messages, inputTools, nil)
			case "converse":
				_, err = client.ChatConverse(ctx, messages, inputTools)
			default:
				_, err = client.Chat(ctx, messages, inputTools)
			}
			require.NoError(t, err)
			require.Len(t, span.Events, 1)
			assert.Equal(t, "incompatible", span.Events[0].Attributes["tool"])
			request := <-captured
			var inputSchema interface{}
			var noArgumentSchemas []interface{}
			if mode == "converse" {
				config := request["toolConfig"].(map[string]interface{})
				tools := config["tools"].([]interface{})
				require.Len(t, tools, 3)
				spec := tools[0].(map[string]interface{})["toolSpec"].(map[string]interface{})
				inputSchema = spec["inputSchema"].(map[string]interface{})["json"]
				for _, tool := range tools[1:] {
					spec := tool.(map[string]interface{})["toolSpec"].(map[string]interface{})
					noArgumentSchemas = append(noArgumentSchemas, spec["inputSchema"].(map[string]interface{})["json"])
				}
			} else {
				tools := request["tools"].([]interface{})
				require.Len(t, tools, 3)
				inputSchema = tools[0].(map[string]interface{})["input_schema"]
				for _, tool := range tools[1:] {
					noArgumentSchemas = append(noArgumentSchemas, tool.(map[string]interface{})["input_schema"])
				}
			}
			data, err := json.Marshal(inputSchema)
			require.NoError(t, err)
			var expected map[string]interface{}
			require.NoError(t, json.Unmarshal([]byte(schemaJSON), &expected))
			expected["not"] = expected["allOf"].([]interface{})[0].(map[string]interface{})["not"]
			delete(expected, "allOf")
			expectedJSON, err := json.Marshal(expected)
			require.NoError(t, err)
			assert.JSONEq(t, string(expectedJSON), string(data))
			for _, forbidden := range []bool{false, true} {
				sample := map[string]interface{}{"tasks": []interface{}{}}
				if forbidden {
					sample["forbidden"] = true
				}
				validation, err := gojsonschema.Validate(gojsonschema.NewGoLoader(inputSchema), gojsonschema.NewGoLoader(sample))
				require.NoError(t, err)
				assert.Equal(t, !forbidden, validation.Valid(), "outgoing schema lost its prohibition for %v", sample)
			}
			assert.Equal(t, map[string]interface{}{"type": "object", "properties": map[string]interface{}{}}, noArgumentSchemas[0])
			assert.Equal(t, map[string]interface{}{"type": "object", "properties": map[string]interface{}{}, "description": "No arguments"}, noArgumentSchemas[1])
			assert.Empty(t, inputTools[1].InputSchema().Type)
			assert.Empty(t, inputTools[2].InputSchema().Type)
			client.strictToolSchemas = true
			for _, keyword := range []string{"anyOf", "oneOf"} {
				invalid, err := shuttle.FromJSON([]byte(`{"` + keyword + `":[{"type":"object"}]}`))
				require.NoError(t, err)
				invalidTools := []shuttle.Tool{&mockTool{name: "ambiguous", schema: invalid}}
				switch mode {
				case "stream":
					_, err = client.ChatStream(context.Background(), messages, invalidTools, nil)
				case "converse":
					_, err = client.ChatConverse(context.Background(), messages, invalidTools)
				default:
					_, err = client.Chat(context.Background(), messages, invalidTools)
				}
				require.ErrorContains(t, err, `tool "ambiguous" schema:`)
				require.ErrorContains(t, err, "root "+keyword)
				assert.Empty(t, captured, "unsupported schema made an HTTP request")
			}
			client.strictToolSchemas = false
			switch mode {
			case "stream":
				_, err = client.ChatStream(context.Background(), messages, inputTools[3:], nil)
			case "converse":
				_, err = client.ChatConverse(context.Background(), messages, inputTools[3:])
			default:
				_, err = client.Chat(context.Background(), messages, inputTools[3:])
			}
			require.NoError(t, err)
			emptyRequest := <-captured
			assert.NotContains(t, emptyRequest, "tools")
			assert.NotContains(t, emptyRequest, "toolConfig")
		})
	}
}

func TestClient_ConvertResponse(t *testing.T) {
	client := &Client{
		modelID: "us.anthropic.claude-sonnet-4-5-20250929-v1:0",
	}

	tests := []struct {
		name     string
		response *bedrockResponse
		validate func(t *testing.T, resp *types.LLMResponse)
	}{
		{
			name: "text only response",
			response: &bedrockResponse{
				ID:         "msg_123",
				Type:       "message",
				Role:       "assistant",
				StopReason: "end_turn",
				Content: []map[string]interface{}{
					{
						"type": "text",
						"text": "Hello! How can I help?",
					},
				},
				Usage: bedrockUsage{
					InputTokens:  50,
					OutputTokens: 100,
				},
			},
			validate: func(t *testing.T, resp *types.LLMResponse) {
				assert.Equal(t, "Hello! How can I help?", resp.Content)
				assert.Empty(t, resp.ToolCalls)
				assert.Equal(t, "end_turn", resp.StopReason)
				assert.Equal(t, 50, resp.Usage.InputTokens)
				assert.Equal(t, 100, resp.Usage.OutputTokens)
				assert.Equal(t, 150, resp.Usage.TotalTokens)
				// Cost: (50 * $3/1M + 100 * $15/1M) x 1.1 regional = $0.001815
				assert.InDelta(t, 0.001815, resp.Usage.CostUSD, 0.00001)
			},
		},
		{
			name: "response with tool call",
			response: &bedrockResponse{
				ID:         "msg_456",
				Type:       "message",
				Role:       "assistant",
				StopReason: "tool_use",
				Content: []map[string]interface{}{
					{
						"type": "text",
						"text": "I'll check that for you.",
					},
					{
						"type":  "tool_use",
						"id":    "tool_789",
						"name":  "search",
						"input": map[string]interface{}{"query": "weather"},
					},
				},
				Usage: bedrockUsage{
					InputTokens:  30,
					OutputTokens: 60,
				},
			},
			validate: func(t *testing.T, resp *types.LLMResponse) {
				assert.Equal(t, "I'll check that for you.", resp.Content)
				require.Len(t, resp.ToolCalls, 1)
				assert.Equal(t, "tool_789", resp.ToolCalls[0].ID)
				assert.Equal(t, "search", resp.ToolCalls[0].Name)
				assert.Equal(t, "weather", resp.ToolCalls[0].Input["query"])
				assert.Equal(t, "tool_use", resp.StopReason)
			},
		},
		{
			name: "multiple text blocks",
			response: &bedrockResponse{
				ID:         "msg_999",
				Type:       "message",
				Role:       "assistant",
				StopReason: "end_turn",
				Content: []map[string]interface{}{
					{
						"type": "text",
						"text": "First part. ",
					},
					{
						"type": "text",
						"text": "Second part.",
					},
				},
				Usage: bedrockUsage{
					InputTokens:  10,
					OutputTokens: 20,
				},
			},
			validate: func(t *testing.T, resp *types.LLMResponse) {
				assert.Equal(t, "First part. Second part.", resp.Content)
				assert.Empty(t, resp.ToolCalls)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp := client.convertResponse(tt.response, nil)
			require.NotNil(t, resp)
			tt.validate(t, resp)
		})
	}
}

// The InvokeModel body is the Anthropic Messages body, which splits the cache
// write by entry lifetime. convertResponse records the cache figures and the
// split on the usage; a body with no split records zero for both parts.
func TestClient_ConvertResponseRecordsTheCacheWriteSplit(t *testing.T) {
	t.Parallel()
	client := &Client{}
	split := &bedrockResponse{StopReason: "end_turn", Usage: bedrockUsage{
		InputTokens: 50, OutputTokens: 10, CacheReadInputTokens: 700, CacheCreationInputTokens: 900,
	}}
	split.Usage.CacheCreation = &struct {
		Ephemeral1hInputTokens int `json:"ephemeral_1h_input_tokens"`
		Ephemeral5mInputTokens int `json:"ephemeral_5m_input_tokens"`
	}{Ephemeral1hInputTokens: 600, Ephemeral5mInputTokens: 300}
	noSplit := &bedrockResponse{StopReason: "end_turn", Usage: bedrockUsage{InputTokens: 50, OutputTokens: 10, CacheCreationInputTokens: 900}}

	got := client.convertResponse(split, nil).Usage
	assert.Equal(t, 700, got.CacheReadInputTokens, "the cache read figure is not recorded")
	assert.Equal(t, 900, got.CacheCreationInputTokens, "the cache write figure is not recorded")
	assert.Equal(t, 600, got.CacheCreation1hInputTokens, "the 1h part of the cache write is not recorded")
	assert.Equal(t, 300, got.CacheCreation5mInputTokens, "the 5m part of the cache write is not recorded")

	got = client.convertResponse(noSplit, nil).Usage
	assert.Equal(t, 900, got.CacheCreationInputTokens, "the cache write figure is not recorded")
	assert.Zero(t, got.CacheCreation1hInputTokens+got.CacheCreation5mInputTokens, "a body with no split recorded one")
}

func TestClient_CalculateCost(t *testing.T) {
	// Pricing arithmetic is exercised against a catalogued model; an empty
	// modelID now reports zero by design (see the uncatalogued-model case).
	client := &Client{modelID: "global.anthropic.claude-sonnet-5"}

	tests := []struct {
		name         string
		inputTokens  int
		outputTokens int
		expectedCost float64
	}{
		{
			name:         "1M input + 1M output",
			inputTokens:  1_000_000,
			outputTokens: 1_000_000,
			expectedCost: 12.0, // $2 + $10
		},
		{
			name:         "1K input + 1K output",
			inputTokens:  1_000,
			outputTokens: 1_000,
			expectedCost: 0.012, // $0.002 + $0.010
		},
		{
			name:         "small request",
			inputTokens:  100,
			outputTokens: 200,
			expectedCost: 0.0022, // $0.0002 + $0.002
		},
		{
			name:         "zero tokens",
			inputTokens:  0,
			outputTokens: 0,
			expectedCost: 0.0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cost := client.calculateCost(tt.inputTokens, tt.outputTokens, 0, 0)
			assert.InDelta(t, tt.expectedCost, cost, 0.0001)
		})
	}
}

// TestClient_CalculateCost_ModelPricing verifies that each model variant gets
// the correct per-token pricing. This is the regression test for Bug 1c where
// strings.Contains("opus-4-5", "opus-4") caused Opus 4.5/4.6 to be priced at
// Opus 4.1 rates (3x overpriced), and Haiku used stale $0.8/$4.0 pricing.
func TestClient_CalculateCost_ModelPricing(t *testing.T) {
	const tokens = 1_000_000 // use 1M tokens for easy mental math

	tests := []struct {
		name                string
		modelID             string
		inputTokens         int
		outputTokens        int
		cacheReadTokens     int
		cacheCreationTokens int
		wantCost            float64
	}{
		// --- Opus 4.1 (most expensive) ---
		{
			name:         "opus 4.1 cross-region",
			modelID:      "us.anthropic.claude-opus-4-1-20250929-v1:0",
			inputTokens:  tokens,
			outputTokens: tokens,
			wantCost:     90.0, // $15 + $75
		},
		// --- Opus 4.5 (must NOT match 4.1 pricing) ---
		{
			name:         "opus 4.5 cross-region",
			modelID:      "us.anthropic.claude-opus-4-5-20250929-v1:0",
			inputTokens:  tokens,
			outputTokens: tokens,
			wantCost:     33.0, // ($5 + $25) x 1.1 regional
		},
		// --- Opus 4.6 (must NOT match 4.1 pricing) ---
		{
			name:         "opus 4.6 cross-region",
			modelID:      "us.anthropic.claude-opus-4-6-20260301-v1:0",
			inputTokens:  tokens,
			outputTokens: tokens,
			wantCost:     33.0, // ($5 + $25) x 1.1 regional
		},
		// --- Opus 4 bare (no sub-version) ---
		{
			name:         "opus 4 bare",
			modelID:      "anthropic.claude-opus-4-20250514-v1:0",
			inputTokens:  tokens,
			outputTokens: tokens,
			wantCost:     30.0, // $5 + $25
		},
		// --- Haiku 4 ---
		{
			name:         "haiku 4 cross-region",
			modelID:      "us.anthropic.claude-haiku-4-5-20250929-v1:0",
			inputTokens:  tokens,
			outputTokens: tokens,
			wantCost:     6.6, // ($1 + $5) x 1.1 regional
		},
		// --- Sonnet 4 ---
		{
			name:         "sonnet 4.5 cross-region",
			modelID:      "us.anthropic.claude-sonnet-4-5-20250929-v1:0",
			inputTokens:  tokens,
			outputTokens: tokens,
			wantCost:     19.8, // ($3 + $15) x 1.1 regional
		},
		// --- Claude 5 family ---
		{
			name:         "fable 5 cross-region",
			modelID:      "us.anthropic.claude-fable-5",
			inputTokens:  tokens,
			outputTokens: tokens,
			wantCost:     66.0, // ($10 + $50) x 1.1 regional
		},
		{
			name:         "fable 5.1 uncataloged profile",
			modelID:      "global.anthropic.claude-fable-5-1",
			inputTokens:  tokens,
			outputTokens: tokens,
			wantCost:     60.0, // $10 + $50 via the family fallback
		},
		{
			name:         "opus 5.5 must not match opus 5",
			modelID:      "us.anthropic.claude-opus-5-5",
			inputTokens:  tokens,
			outputTokens: tokens,
			wantCost:     26.4, // ($4 + $20) x 1.1 regional
		},
		{
			name:         "opus 5 cross-region",
			modelID:      "us.anthropic.claude-opus-5",
			inputTokens:  tokens,
			outputTokens: tokens,
			wantCost:     33.0, // ($5 + $25) x 1.1 regional
		},
		{
			name:         "sonnet 5 global",
			modelID:      "global.anthropic.claude-sonnet-5",
			inputTokens:  tokens,
			outputTokens: tokens,
			wantCost:     12.0, // $2 + $10
		},
		// --- Uncatalogued model reports no cost rather than a guessed one ---
		// --- Paired global/regional controls (10% regional premium, 4.5+) ---
		{
			name:         "fable 5 global (control for the regional row)",
			modelID:      "global.anthropic.claude-fable-5",
			inputTokens:  tokens,
			outputTokens: tokens,
			wantCost:     60.0,
		},
		{
			name:         "opus 5.5 global (control for the regional row)",
			modelID:      "global.anthropic.claude-opus-5-5",
			inputTokens:  tokens,
			outputTokens: tokens,
			wantCost:     24.0,
		},
		{
			name:         "opus 4.1 regional carries no premium (pre-4.5)",
			modelID:      "us.anthropic.claude-opus-4-1-20250805-v1:0",
			inputTokens:  tokens,
			outputTokens: tokens,
			wantCost:     90.0,
		},
		// --- Cache reads are priced per model ---
		{
			name:            "fable 5.1 global cache read at 0.025x",
			modelID:         "global.anthropic.claude-fable-5-1",
			cacheReadTokens: tokens,
			wantCost:        0.25,
		},
		{
			name:            "opus 5.5 global cache read at 0.05x",
			modelID:         "global.anthropic.claude-opus-5-5",
			cacheReadTokens: tokens,
			wantCost:        0.20,
		},
		{
			name:                "opus 5.5 regional premium covers every bucket",
			modelID:             "us.anthropic.claude-opus-5-5",
			inputTokens:         tokens,
			outputTokens:        tokens,
			cacheReadTokens:     tokens,
			cacheCreationTokens: tokens,
			wantCost:            32.12, // ($4 + $20 + $5 write + $0.20 read) x 1.1
		},
		// --- Inference-profile ARNs price by the profile id they carry ---
		{
			name:         "sonnet 4.5 global profile ARN carries no regional premium",
			modelID:      "arn:aws:bedrock:us-east-1:123456789012:inference-profile/global.anthropic.claude-sonnet-4-5-20250929-v1:0",
			inputTokens:  tokens,
			outputTokens: tokens,
			wantCost:     18.0, // $3 + $15, global
		},
		{
			name:         "sonnet 4.5 regional profile ARN carries the regional premium",
			modelID:      "arn:aws:bedrock:us-east-1:123456789012:inference-profile/us.anthropic.claude-sonnet-4-5-20250929-v1:0",
			inputTokens:  tokens,
			outputTokens: tokens,
			wantCost:     19.8, // ($3 + $15) x 1.1 regional
		},
		{
			name:         "sonnet 4.5 foundation-model ARN is in-region",
			modelID:      "arn:aws:bedrock:us-east-1::foundation-model/anthropic.claude-sonnet-4-5-20250929-v1:0",
			inputTokens:  tokens,
			outputTokens: tokens,
			wantCost:     19.8, // ($3 + $15) x 1.1 regional
		},
		{
			name:         "uncatalogued model reports zero, never an invented rate",
			modelID:      "us.anthropic.claude-unknown-9-20260101-v1:0",
			inputTokens:  tokens,
			outputTokens: tokens,
			wantCost:     0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := &Client{modelID: tt.modelID}
			got := client.calculateCost(tt.inputTokens, tt.outputTokens, tt.cacheReadTokens, tt.cacheCreationTokens)
			assert.InDelta(t, tt.wantCost, got, 0.001,
				"model=%s: expected cost $%.2f, got $%.2f", tt.modelID, tt.wantCost, got)
		})
	}
}

// TestSDKClient_CalculateCost_ModelPricing verifies pricing for the SDK client
// (which also handles cache pricing). Same model-matching logic as Client.
func TestSDKClient_CalculateCost_ModelPricing(t *testing.T) {
	const tokens = 1_000_000

	tests := []struct {
		name                string
		modelID             string
		inputTokens         int
		outputTokens        int
		cacheReadTokens     int
		cacheCreationTokens int
		wantCost            float64
	}{
		// --- Claude 5 family (this client used to skip the catalog) ---
		{
			name:         "sonnet 5 no cache",
			modelID:      "us.anthropic.claude-sonnet-5",
			inputTokens:  tokens,
			outputTokens: tokens,
			wantCost:     13.2, // ($2 + $10) x 1.1 regional
		},
		{
			name:         "opus 5.5 no cache",
			modelID:      "us.anthropic.claude-opus-5-5",
			inputTokens:  tokens,
			outputTokens: tokens,
			wantCost:     26.4, // ($4 + $20) x 1.1 regional
		},
		{
			name:            "fable 5 cache read",
			modelID:         "us.anthropic.claude-fable-5",
			cacheReadTokens: tokens,
			wantCost:        1.1, // $10 * 0.10 x 1.1 regional
		},
		// --- Opus 4.1 (most expensive) ---
		{
			name:         "opus 4.1 no cache",
			modelID:      "us.anthropic.claude-opus-4-1-20250929-v1:0",
			inputTokens:  tokens,
			outputTokens: tokens,
			wantCost:     90.0, // $15 + $75
		},
		// --- Opus 4.5 (must NOT match 4.1 pricing) ---
		{
			name:         "opus 4.5 no cache",
			modelID:      "us.anthropic.claude-opus-4-5-20250929-v1:0",
			inputTokens:  tokens,
			outputTokens: tokens,
			wantCost:     33.0, // ($5 + $25) x 1.1 regional
		},
		// --- Opus 4.6 (must NOT match 4.1 pricing) ---
		{
			name:         "opus 4.6 no cache",
			modelID:      "us.anthropic.claude-opus-4-6-20260301-v1:0",
			inputTokens:  tokens,
			outputTokens: tokens,
			wantCost:     33.0, // ($5 + $25) x 1.1 regional
		},
		// --- Haiku 4 ---
		{
			name:         "haiku 4 no cache",
			modelID:      "us.anthropic.claude-haiku-4-5-20250929-v1:0",
			inputTokens:  tokens,
			outputTokens: tokens,
			wantCost:     6.6, // ($1 + $5) x 1.1 regional
		},
		// --- Sonnet 4 ---
		{
			name:         "sonnet 4.5 no cache",
			modelID:      "us.anthropic.claude-sonnet-4-5-20250929-v1:0",
			inputTokens:  tokens,
			outputTokens: tokens,
			wantCost:     19.8, // ($3 + $15) x 1.1 regional
		},
		// --- Cache pricing with Sonnet ---
		{
			name:                "sonnet 4.5 with cache",
			modelID:             "us.anthropic.claude-sonnet-4-5-20250929-v1:0",
			inputTokens:         tokens,
			outputTokens:        tokens,
			cacheReadTokens:     500_000,
			cacheCreationTokens: 200_000,
			// base: $3 + $15 = $18
			// cache write: 200K * $3 * 1.25 / 1M = $0.75
			// cache read:  500K * $3 * 0.10 / 1M = $0.15
			wantCost: 20.79,
		},
		// --- Cache pricing with Opus 4.5 ---
		{
			name:                "opus 4.5 with cache",
			modelID:             "us.anthropic.claude-opus-4-5-20250929-v1:0",
			inputTokens:         tokens,
			outputTokens:        tokens,
			cacheReadTokens:     500_000,
			cacheCreationTokens: 200_000,
			// base: $5 + $25 = $30
			// cache write: 200K * $5 * 1.25 / 1M = $1.25
			// cache read:  500K * $5 * 0.10 / 1M = $0.25
			wantCost: 34.65,
		},
		// --- Uncatalogued model reports no cost rather than a guessed one ---
		// --- Paired global/regional controls (10% regional premium, 4.5+) ---
		{
			name:         "fable 5 global (control for the regional row)",
			modelID:      "global.anthropic.claude-fable-5",
			inputTokens:  tokens,
			outputTokens: tokens,
			wantCost:     60.0,
		},
		{
			name:         "opus 5.5 global (control for the regional row)",
			modelID:      "global.anthropic.claude-opus-5-5",
			inputTokens:  tokens,
			outputTokens: tokens,
			wantCost:     24.0,
		},
		{
			name:         "opus 4.1 regional carries no premium (pre-4.5) [sdk]",
			modelID:      "us.anthropic.claude-opus-4-1-20250805-v1:0",
			inputTokens:  tokens,
			outputTokens: tokens,
			wantCost:     90.0,
		},
		// --- Cache reads are priced per model ---
		{
			name:            "fable 5.1 global cache read at 0.025x",
			modelID:         "global.anthropic.claude-fable-5-1",
			cacheReadTokens: tokens,
			wantCost:        0.25,
		},
		{
			name:            "opus 5.5 global cache read at 0.05x",
			modelID:         "global.anthropic.claude-opus-5-5",
			cacheReadTokens: tokens,
			wantCost:        0.20,
		},
		{
			name:                "opus 5.5 regional premium covers every bucket",
			modelID:             "us.anthropic.claude-opus-5-5",
			inputTokens:         tokens,
			outputTokens:        tokens,
			cacheReadTokens:     tokens,
			cacheCreationTokens: tokens,
			wantCost:            32.12, // ($4 + $20 + $5 write + $0.20 read) x 1.1
		},
		// --- Inference-profile ARNs price by the profile id they carry ---
		{
			name:         "sonnet 4.5 global profile ARN carries no regional premium",
			modelID:      "arn:aws:bedrock:us-east-1:123456789012:inference-profile/global.anthropic.claude-sonnet-4-5-20250929-v1:0",
			inputTokens:  tokens,
			outputTokens: tokens,
			wantCost:     18.0, // $3 + $15, global
		},
		{
			name:         "sonnet 4.5 regional profile ARN carries the regional premium",
			modelID:      "arn:aws:bedrock:us-east-1:123456789012:inference-profile/us.anthropic.claude-sonnet-4-5-20250929-v1:0",
			inputTokens:  tokens,
			outputTokens: tokens,
			wantCost:     19.8, // ($3 + $15) x 1.1 regional
		},
		{
			name:         "sonnet 4.5 foundation-model ARN is in-region",
			modelID:      "arn:aws:bedrock:us-east-1::foundation-model/anthropic.claude-sonnet-4-5-20250929-v1:0",
			inputTokens:  tokens,
			outputTokens: tokens,
			wantCost:     19.8, // ($3 + $15) x 1.1 regional
		},
		{
			name:         "uncatalogued model reports zero, never an invented rate",
			modelID:      "anthropic.claude-unknown-9-20260101-v1:0",
			inputTokens:  tokens,
			outputTokens: tokens,
			wantCost:     0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := &SDKClient{modelID: tt.modelID}
			got := client.calculateCost(tt.inputTokens, tt.outputTokens, tt.cacheReadTokens, tt.cacheCreationTokens)
			assert.InDelta(t, tt.wantCost, got, 0.001,
				"model=%s: expected cost $%.2f, got $%.2f", tt.modelID, tt.wantCost, got)
		})
	}
}

// TestSDKClient_RequiresStreaming verifies the non-streaming pre-flight guard:
// the Anthropic SDK rejects non-streaming Messages.New calls when max_tokens
// implies >10 minutes of generation (max_tokens > ~21,333) or exceeds the
// model's non-streaming token cap. Chat must route those through ChatStream.
func TestSDKClient_RequiresStreaming(t *testing.T) {
	tests := []struct {
		name      string
		modelID   string
		maxTokens int64
		want      bool
	}{
		{
			name:      "small max_tokens stays non-streaming",
			modelID:   "us.anthropic.claude-sonnet-4-5-20250929-v1:0",
			maxTokens: 4096,
			want:      false,
		},
		{
			name:      "default bedrock max_tokens stays non-streaming",
			modelID:   "us.anthropic.claude-haiku-4-5-20250929-v1:0",
			maxTokens: DefaultBedrockMaxTokens,
			want:      false,
		},
		{
			name:      "catalog-sized 64k max_tokens requires streaming",
			modelID:   "us.anthropic.claude-sonnet-4-5-20250929-v1:0",
			maxTokens: 64000,
			want:      true,
		},
		{
			name:      "catalog-sized 32k max_tokens requires streaming",
			modelID:   "us.anthropic.claude-opus-4-6-20260301-v1:0",
			maxTokens: 32000,
			want:      true,
		},
		{
			name:      "per-model cap: opus 4 bedrock ID above 8192 requires streaming",
			modelID:   "anthropic.claude-opus-4-20250514-v1:0",
			maxTokens: 8193,
			want:      true,
		},
		{
			name:      "per-model cap: opus 4 bedrock ID at 8192 stays non-streaming",
			modelID:   "anthropic.claude-opus-4-20250514-v1:0",
			maxTokens: 8192,
			want:      false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := &SDKClient{modelID: tt.modelID, maxTokens: tt.maxTokens}
			assert.Equal(t, tt.want, client.requiresStreaming(),
				"model=%s max_tokens=%d", tt.modelID, tt.maxTokens)
		})
	}
}

func TestClient_ImplementsInterface(t *testing.T) {
	var _ types.LLMProvider = (*Client)(nil)
}

// Mock tool for testing
type mockTool struct {
	name        string
	description string
	schema      *shuttle.JSONSchema
}

func (m *mockTool) Name() string {
	return m.name
}

func (m *mockTool) Description() string {
	return m.description
}

func (m *mockTool) InputSchema() *shuttle.JSONSchema {
	return m.schema
}

func (m *mockTool) Execute(ctx context.Context, params map[string]interface{}) (*shuttle.Result, error) {
	return &shuttle.Result{
		Success: true,
		Data:    map[string]interface{}{"result": "ok"},
	}, nil
}

func (m *mockTool) Backend() string {
	return ""
}

// Note: Integration tests with real Bedrock API would require:
// 1. AWS credentials configured
// 2. Access to Bedrock in a specific region
// 3. Model access granted via AWS console
//
// These should be run separately as integration tests, not unit tests.

func TestBedrockResponse_Unmarshal(t *testing.T) {
	// Test that our bedrockResponse struct can unmarshal real Bedrock responses
	jsonResp := `{
		"id": "msg_123",
		"type": "message",
		"role": "assistant",
		"content": [
			{
				"type": "text",
				"text": "Hello!"
			}
		],
		"model": "us.anthropic.claude-sonnet-4-5-20250929-v1:0",
		"stop_reason": "end_turn",
		"usage": {
			"input_tokens": 10,
			"output_tokens": 5
		}
	}`

	var resp bedrockResponse
	err := json.Unmarshal([]byte(jsonResp), &resp)
	require.NoError(t, err)

	assert.Equal(t, "msg_123", resp.ID)
	assert.Equal(t, "message", resp.Type)
	assert.Equal(t, "assistant", resp.Role)
	assert.Equal(t, "end_turn", resp.StopReason)
	assert.Equal(t, 10, resp.Usage.InputTokens)
	assert.Equal(t, 5, resp.Usage.OutputTokens)
	assert.Len(t, resp.Content, 1)
}

// Auth Method Tests

func TestNewClient_ExplicitCredentials(t *testing.T) {
	// Test explicit credentials path (without actual AWS API calls)
	// This tests the configuration logic, not actual AWS connectivity
	t.Run("with session token", func(t *testing.T) {
		cfg := Config{
			Region:          "us-west-2",
			AccessKeyID:     "AKIAIOSFODNN7EXAMPLE",
			SecretAccessKey: "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY",
			SessionToken:    "session-token-example",
			ModelID:         "us.anthropic.claude-sonnet-4-5-20250929-v1:0",
		}

		client, err := NewClient(cfg)
		// May error if AWS SDK can't validate credentials, but that's OK
		// We're testing the config path is taken
		if err != nil {
			t.Logf("Expected error without real credentials: %v", err)
		} else {
			assert.NotNil(t, client)
			assert.Equal(t, "us-west-2", client.region)
			assert.Equal(t, "us.anthropic.claude-sonnet-4-5-20250929-v1:0", client.modelID)
		}
	})

	t.Run("without session token", func(t *testing.T) {
		cfg := Config{
			Region:          "eu-west-1",
			AccessKeyID:     "AKIAIOSFODNN7EXAMPLE",
			SecretAccessKey: "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY",
			ModelID:         "us.anthropic.claude-sonnet-4-5-20250929-v1:0",
		}

		client, err := NewClient(cfg)
		if err != nil {
			t.Logf("Expected error without real credentials: %v", err)
		} else {
			assert.NotNil(t, client)
			assert.Equal(t, "eu-west-1", client.region)
		}
	})
}

func TestNewClient_ProfileAuth(t *testing.T) {
	// Test profile-based auth (without actual AWS credentials file)
	cfg := Config{
		Region:  "us-east-1",
		Profile: "development",
		ModelID: "us.anthropic.claude-sonnet-4-5-20250929-v1:0",
	}

	client, err := NewClient(cfg)
	// May error if profile doesn't exist, but we're testing the config path
	if err != nil {
		t.Logf("Expected error without real profile: %v", err)
	} else {
		assert.NotNil(t, client)
		assert.Equal(t, "us-east-1", client.region)
	}
}

func TestNewClient_DefaultCredentialsChain(t *testing.T) {
	// Test default credentials chain (IAM role, env vars, default profile)
	cfg := Config{
		Region:  "ap-southeast-1",
		ModelID: "us.anthropic.claude-sonnet-4-5-20250929-v1:0",
	}

	client, err := NewClient(cfg)
	// May error if no credentials available, but we're testing the config path
	if err != nil {
		t.Logf("Expected error without credentials in environment: %v", err)
	} else {
		assert.NotNil(t, client)
		assert.Equal(t, "ap-southeast-1", client.region)
	}
}

func TestNewClient_RegionalEndpoints(t *testing.T) {
	// Test different regional endpoints
	regions := []string{
		"us-east-1",
		"us-west-2",
		"eu-west-1",
		"eu-central-1",
		"ap-southeast-1",
		"ap-northeast-1",
	}

	for _, region := range regions {
		t.Run(region, func(t *testing.T) {
			cfg := Config{
				Region:          region,
				AccessKeyID:     "test-key",
				SecretAccessKey: "test-secret",
			}

			client, err := NewClient(cfg)
			if err != nil {
				t.Logf("Expected error without real credentials in %s: %v", region, err)
			} else {
				assert.Equal(t, region, client.region)
			}
		})
	}
}

func TestNewClient_ModelVariations(t *testing.T) {
	// Test different model IDs
	models := []string{
		"us.anthropic.claude-sonnet-4-5-20250929-v1:0",
		"anthropic.claude-3-sonnet-20240229-v1:0",
		"anthropic.claude-3-haiku-20240307-v1:0",
	}

	for _, model := range models {
		t.Run(model, func(t *testing.T) {
			cfg := Config{
				Region:          "us-east-1",
				AccessKeyID:     "test-key",
				SecretAccessKey: "test-secret",
				ModelID:         model,
			}

			client, err := NewClient(cfg)
			if err != nil {
				t.Logf("Expected error without real credentials: %v", err)
			} else {
				assert.Equal(t, model, client.modelID)
			}
		})
	}
}

func TestNewClient_CustomParameters(t *testing.T) {
	// Test custom temperature and max tokens
	cfg := Config{
		Region:          "us-east-1",
		AccessKeyID:     "test-key",
		SecretAccessKey: "test-secret",
		MaxTokens:       8192,
		Temperature:     0.7,
	}

	client, err := NewClient(cfg)
	if err != nil {
		t.Logf("Expected error without real credentials: %v", err)
	} else {
		assert.Equal(t, 8192, client.maxTokens)
		assert.Equal(t, 0.7, client.temperature)
	}
}

func TestConfig_Defaults(t *testing.T) {
	// Test that defaults are applied correctly
	cfg := Config{
		AccessKeyID:     "test",
		SecretAccessKey: "test",
	}

	client, err := NewClient(cfg)
	if err != nil {
		t.Logf("Expected error: %v", err)
	} else {
		// Verify defaults (updated to new cross-region inference defaults)
		assert.Equal(t, "us-west-2", client.region, "Should default to us-west-2")
		assert.Equal(t, "us.anthropic.claude-sonnet-4-5-20250929-v1:0", client.modelID, "Should use default model")
		assert.Equal(t, 4096, client.maxTokens, "Should default to 4096 tokens")
		assert.Equal(t, 0.0, client.temperature, "Unset temperature stays 0 and is left out of requests")
	}
}

func TestClient_ImplementsLLMProviderInterface(t *testing.T) {
	// Verify that Client implements both LLMProvider and StreamingLLMProvider interfaces
	// Streaming now uses ConverseStream API (fixes InvokeModelWithResponseStream tool bugs)
	client := &Client{
		modelID:     "us.anthropic.claude-sonnet-4-5-20250929-v1:0",
		region:      "us-east-1",
		maxTokens:   4096,
		temperature: 1.0,
	}

	// Type assertion to verify interface implementation
	var _ types.LLMProvider = client
	assert.True(t, types.SupportsStreaming(client), "Bedrock client should support streaming via ConverseStream")
}

func TestBedrockStreamChunk_Unmarshal(t *testing.T) {
	tests := []struct {
		name     string
		json     string
		expected bedrockStreamChunk
	}{
		{
			name: "content_block_delta with text",
			json: `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Hello"}}`,
			expected: bedrockStreamChunk{
				Type:  "content_block_delta",
				Index: 0,
				Delta: struct {
					Type string `json:"type"`
					Text string `json:"text,omitempty"`
				}{
					Type: "text_delta",
					Text: "Hello",
				},
			},
		},
		{
			name: "message_stop with usage",
			json: `{"type":"message_stop","stop_reason":"end_turn","usage":{"input_tokens":10,"output_tokens":20}}`,
			expected: bedrockStreamChunk{
				Type:       "message_stop",
				StopReason: "end_turn",
				Usage: &struct {
					InputTokens  int `json:"input_tokens"`
					OutputTokens int `json:"output_tokens"`
				}{
					InputTokens:  10,
					OutputTokens: 20,
				},
			},
		},
		{
			name: "content_block_start for tool_use",
			json: `{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_123","name":"get_weather"}}`,
			expected: bedrockStreamChunk{
				Type:  "content_block_start",
				Index: 0,
				ContentBlock: struct {
					Type string `json:"type"`
					ID   string `json:"id,omitempty"`
					Name string `json:"name,omitempty"`
				}{
					Type: "tool_use",
					ID:   "toolu_123",
					Name: "get_weather",
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var chunk bedrockStreamChunk
			err := json.Unmarshal([]byte(tt.json), &chunk)
			require.NoError(t, err)
			assert.Equal(t, tt.expected.Type, chunk.Type)
			assert.Equal(t, tt.expected.Index, chunk.Index)

			if tt.expected.Delta.Text != "" {
				assert.Equal(t, tt.expected.Delta.Type, chunk.Delta.Type)
				assert.Equal(t, tt.expected.Delta.Text, chunk.Delta.Text)
			}

			if tt.expected.StopReason != "" {
				assert.Equal(t, tt.expected.StopReason, chunk.StopReason)
			}

			if tt.expected.Usage != nil {
				require.NotNil(t, chunk.Usage)
				assert.Equal(t, tt.expected.Usage.InputTokens, chunk.Usage.InputTokens)
				assert.Equal(t, tt.expected.Usage.OutputTokens, chunk.Usage.OutputTokens)
			}

			if tt.expected.ContentBlock.Type != "" {
				assert.Equal(t, tt.expected.ContentBlock.Type, chunk.ContentBlock.Type)
				assert.Equal(t, tt.expected.ContentBlock.ID, chunk.ContentBlock.ID)
				assert.Equal(t, tt.expected.ContentBlock.Name, chunk.ContentBlock.Name)
			}
		})
	}
}

// TestBedrockStreamChunk_ToolInputDelta verifies that input_json_delta events
// contain the Text field needed to accumulate tool input JSON.
func TestBedrockStreamChunk_ToolInputDelta(t *testing.T) {
	// Simulate an input_json_delta event
	jsonData := `{
		"type": "content_block_delta",
		"index": 0,
		"delta": {
			"type": "input_json_delta",
			"text": "{\"city\": \"San Francisco\"}"
		}
	}`

	var chunk bedrockStreamChunk
	err := json.Unmarshal([]byte(jsonData), &chunk)
	require.NoError(t, err)

	assert.Equal(t, "content_block_delta", chunk.Type)
	assert.Equal(t, 0, chunk.Index)
	assert.Equal(t, "input_json_delta", chunk.Delta.Type)
	assert.Equal(t, "{\"city\": \"San Francisco\"}", chunk.Delta.Text)
}

// TestBedrockStreamChunk_ToolInputDelta_Empty verifies that tools with no
// parameters produce empty JSON object.
func TestBedrockStreamChunk_ToolInputDelta_Empty(t *testing.T) {
	// Simulate an input_json_delta event for a tool with no parameters
	jsonData := `{
		"type": "content_block_delta",
		"index": 0,
		"delta": {
			"type": "input_json_delta",
			"text": "{}"
		}
	}`

	var chunk bedrockStreamChunk
	err := json.Unmarshal([]byte(jsonData), &chunk)
	require.NoError(t, err)

	assert.Equal(t, "content_block_delta", chunk.Type)
	assert.Equal(t, 0, chunk.Index)
	assert.Equal(t, "input_json_delta", chunk.Delta.Type)
	assert.Equal(t, "{}", chunk.Delta.Text)

	// Verify that empty JSON can be parsed into a map
	var input map[string]interface{}
	err = json.Unmarshal([]byte(chunk.Delta.Text), &input)
	require.NoError(t, err)
	assert.NotNil(t, input)
	assert.Empty(t, input)
}

func TestNewClient_BearerTokenAuth(t *testing.T) {
	// Test that bearer token config creates a client without requiring
	// any other AWS credentials (no AccessKeyID, SecretAccessKey, Profile).
	cfg := Config{
		Region:      "us-west-2",
		BearerToken: "test-bearer-token-value",
		ModelID:     "us.anthropic.claude-sonnet-4-5-20250929-v1:0",
	}

	client, err := NewClient(cfg)
	require.NoError(t, err)
	require.NotNil(t, client)

	assert.Equal(t, "us-west-2", client.region)
	assert.Equal(t, "us.anthropic.claude-sonnet-4-5-20250929-v1:0", client.modelID)
	assert.Equal(t, "bedrock", client.Name())
}

func TestNewClient_BearerTokenAuth_Defaults(t *testing.T) {
	// Bearer token with all defaults — only the token is needed.
	// Region defaults to us-west-2, model defaults to Sonnet 4.5.
	cfg := Config{
		BearerToken: "my-sso-token",
	}

	client, err := NewClient(cfg)
	require.NoError(t, err)
	require.NotNil(t, client)

	assert.Equal(t, DefaultBedrockRegion, client.region)
	assert.Equal(t, DefaultBedrockModelID, client.modelID)
	assert.Equal(t, DefaultBedrockMaxTokens, client.maxTokens)
}

func TestNewClient_BearerTokenAuth_OverridesEnv(t *testing.T) {
	// Programmatic bearer token takes priority over env var because
	// functional options run after resolveEnvBearerToken().
	// We can't easily verify which token wins at the SDK level without
	// making a real API call, but we verify the client is created.
	t.Setenv("AWS_BEARER_TOKEN_BEDROCK", "env-token")

	cfg := Config{
		Region:      "us-east-1",
		BearerToken: "programmatic-token",
	}

	client, err := NewClient(cfg)
	require.NoError(t, err)
	require.NotNil(t, client)
	assert.Equal(t, "us-east-1", client.region)
}

func TestNewSDKClient_BearerTokenAuth(t *testing.T) {
	// Test that SDKClient bearer token config works without other credentials.
	cfg := Config{
		Region:      "eu-central-1",
		BearerToken: "sdk-bearer-token",
		ModelID:     "us.anthropic.claude-sonnet-4-5-20250929-v1:0",
	}

	client, err := NewSDKClient(cfg)
	require.NoError(t, err)
	require.NotNil(t, client)

	assert.Equal(t, "eu-central-1", client.region)
	assert.Equal(t, "bedrock", client.Name())
}

func TestConfig_BearerTokenField(t *testing.T) {
	// Verify BearerToken is a distinct auth path — setting it should not
	// require AccessKeyID/SecretAccessKey/Profile.
	tests := []struct {
		name string
		cfg  Config
	}{
		{
			name: "bearer token only",
			cfg:  Config{BearerToken: "token-1"},
		},
		{
			name: "bearer token with region override",
			cfg:  Config{BearerToken: "token-2", Region: "ap-northeast-1"},
		},
		{
			name: "bearer token with model override",
			cfg:  Config{BearerToken: "token-3", ModelID: "us.anthropic.claude-haiku-4-5-20251001-v1:0"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client, err := NewClient(tt.cfg)
			require.NoError(t, err, "NewClient should succeed with bearer token and no other credentials")
			require.NotNil(t, client)
		})
	}
}
