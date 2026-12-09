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
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/teradata-labs/loom/pkg/observability"
	"github.com/teradata-labs/loom/pkg/shuttle"
	"github.com/teradata-labs/loom/pkg/types"
)

func TestNewClient(t *testing.T) {
	tests := []struct {
		name   string
		config Config
		want   string // expected model
	}{
		{
			name: "with defaults",
			config: Config{
				APIKey: "test-key",
			},
			want: "gemini-3-flash-preview",
		},
		{
			name: "with custom model",
			config: Config{
				APIKey: "test-key",
				Model:  "gemini-2.5-pro",
			},
			want: "gemini-2.5-pro",
		},
		{
			name: "with gemini 3 pro",
			config: Config{
				APIKey: "test-key",
				Model:  "gemini-3-pro-preview",
			},
			want: "gemini-3-pro-preview",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := NewClient(tt.config)
			assert.NotNil(t, client)
			assert.Equal(t, "gemini", client.Name())
			assert.Equal(t, tt.want, client.Model())
		})
	}
}

func TestClient_Name(t *testing.T) {
	client := NewClient(Config{APIKey: "test"})
	assert.Equal(t, "gemini", client.Name())
}

func TestClient_Model(t *testing.T) {
	tests := []struct {
		name  string
		model string
		want  string
	}{
		{"default model", "", "gemini-3-flash-preview"},
		{"gemini 3 pro", "gemini-3-pro-preview", "gemini-3-pro-preview"},
		{"gemini 3 flash", "gemini-3-flash-preview", "gemini-3-flash-preview"},
		{"gemini 2.5 pro", "gemini-2.5-pro", "gemini-2.5-pro"},
		{"gemini 2.5 flash", "gemini-2.5-flash", "gemini-2.5-flash"},
		{"gemini 2.5 flash-lite", "gemini-2.5-flash-lite", "gemini-2.5-flash-lite"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := NewClient(Config{
				APIKey: "test",
				Model:  tt.model,
			})
			assert.Equal(t, tt.want, client.Model())
		})
	}
}

func TestClient_Chat_Success(t *testing.T) {
	// Mock HTTP server
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Verify Gemini endpoint is being used
		assert.Equal(t, "POST", r.Method)
		assert.Equal(t, "application/json", r.Header.Get("Content-Type"))
		assert.Contains(t, r.URL.Path, "gemini-3-flash-preview")
		assert.Contains(t, r.URL.RawQuery, "key=test-key")

		// Parse request body
		var req GenerateContentRequest
		err := json.NewDecoder(r.Body).Decode(&req)
		require.NoError(t, err)

		assert.Greater(t, len(req.Contents), 0)

		// Send mock response
		resp := GenerateContentResponse{
			Candidates: []Candidate{
				{
					Content: Content{
						Role: "model",
						Parts: []Part{
							{Text: "Hello from Gemini!"},
						},
					},
					FinishReason: "STOP",
					Index:        0,
				},
			},
			UsageMetadata: UsageMetadata{
				PromptTokenCount:     25,
				CandidatesTokenCount: 12,
				TotalTokenCount:      37,
			},
		}

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer server.Close()

	// Create client with mock server
	client := NewClient(Config{
		APIKey: "test-key",
		Model:  "gemini-3-flash-preview",
	})

	// Override endpoint for testing by modifying the httpClient's base URL
	// We'll intercept at the HTTP layer by creating a custom transport
	originalTransport := http.DefaultTransport
	client.httpClient.Transport = &mockTransport{
		baseURL:  server.URL,
		original: originalTransport,
	}

	// Test chat
	ctx := &mockContext{Context: context.Background()}
	messages := []types.Message{
		{Role: "user", Content: "Hello"},
	}

	resp, err := client.Chat(ctx, messages, nil)
	require.NoError(t, err)
	require.NotNil(t, resp)

	assert.Equal(t, "Hello from Gemini!", resp.Content)
	assert.Equal(t, "end_turn", resp.StopReason)
	assert.Equal(t, 25, resp.Usage.InputTokens)
	assert.Equal(t, 12, resp.Usage.OutputTokens)
	// Default model (gemini-3-flash-preview) is free during preview, so cost is 0
	assert.GreaterOrEqual(t, resp.Usage.CostUSD, 0.0)

	// Verify Gemini provider metadata
	assert.Equal(t, "gemini", resp.Metadata["provider"])
}

func TestClient_Chat_WithTools(t *testing.T) {
	// Mock HTTP server
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Parse request
		var req GenerateContentRequest
		err := json.NewDecoder(r.Body).Decode(&req)
		require.NoError(t, err)

		// Verify tools were sent
		assert.Len(t, req.Tools, 1)
		assert.Len(t, req.Tools[0].FunctionDeclarations, 1)
		assert.Equal(t, "get_weather", req.Tools[0].FunctionDeclarations[0].Name)

		// Send tool call response
		resp := GenerateContentResponse{
			Candidates: []Candidate{
				{
					Content: Content{
						Role: "model",
						Parts: []Part{
							{
								FunctionCall: &FunctionCall{
									Name: "get_weather",
									Args: map[string]interface{}{
										"location": "Paris",
									},
								},
							},
						},
					},
					FinishReason: "STOP",
					Index:        0,
				},
			},
			UsageMetadata: UsageMetadata{
				PromptTokenCount:     35,
				CandidatesTokenCount: 18,
				TotalTokenCount:      53,
			},
		}

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer server.Close()

	// Create client
	client := NewClient(Config{
		APIKey: "test-key",
		Model:  "gemini-3-flash-preview",
	})
	client.httpClient.Transport = &mockTransport{
		baseURL:  server.URL,
		original: http.DefaultTransport,
	}

	// Create mock tool
	mockTool := &mockShuttleTool{
		name:        "get_weather",
		description: "Get weather",
		schema: &shuttle.JSONSchema{
			Type: "object",
			Properties: map[string]*shuttle.JSONSchema{
				"location": {Type: "string"},
			},
			Required: []string{"location"},
		},
	}

	// Test chat with tools
	ctx := &mockContext{Context: context.Background()}
	messages := []types.Message{
		{Role: "user", Content: "What's the weather in Paris?"},
	}

	resp, err := client.Chat(ctx, messages, []shuttle.Tool{mockTool})
	require.NoError(t, err)
	require.NotNil(t, resp)

	assert.Equal(t, "tool_use", resp.StopReason)
	require.Len(t, resp.ToolCalls, 1)
	assert.Equal(t, "get_weather", resp.ToolCalls[0].Name)
	assert.Equal(t, "Paris", resp.ToolCalls[0].Input["location"])
}

func TestClient_CalculateCost(t *testing.T) {
	tests := []struct {
		name         string
		model        string
		inputTokens  int
		outputTokens int
		wantMin      float64
		wantMax      float64
	}{
		{
			name:         "gemini-3-flash-preview (free)",
			model:        "gemini-3-flash-preview",
			inputTokens:  1000,
			outputTokens: 500,
			wantMin:      0.001990, // (1000 * 0.50 + 500 * 3.00) / 1M (catalog)
			wantMax:      0.002010,
		},
		{
			name:         "gemini-2.5-flash",
			model:        "gemini-2.5-flash",
			inputTokens:  1000,
			outputTokens: 500,
			wantMin:      0.001540, // (1000 * 0.30 + 500 * 2.50) / 1M
			wantMax:      0.001560,
		},
		{
			name:         "gemini-2.5-flash-lite",
			model:        "gemini-2.5-flash-lite",
			inputTokens:  1000,
			outputTokens: 500,
			wantMin:      0.000290, // (1000 * 0.10 + 500 * 0.40) / 1M
			wantMax:      0.000310,
		},
		{
			name:         "gemini-2.5-pro",
			model:        "gemini-2.5-pro",
			inputTokens:  1000,
			outputTokens: 500,
			wantMin:      0.006240, // (1000 * 1.25 + 500 * 10.00) / 1M (catalog)
			wantMax:      0.006260,
		},
		{
			name:         "gemini-3-pro-preview",
			model:        "gemini-3-pro-preview",
			inputTokens:  1000,
			outputTokens: 500,
			wantMin:      0.007990, // (1000 * 2.00 + 500 * 12.00) / 1M (catalog)
			wantMax:      0.008010,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := NewClient(Config{
				APIKey: "test",
				Model:  tt.model,
			})
			got := client.calculateCost(tt.inputTokens, tt.outputTokens)
			assert.GreaterOrEqual(t, got, tt.wantMin)
			assert.LessOrEqual(t, got, tt.wantMax)
		})
	}
}

func TestClient_APIError(t *testing.T) {
	// Mock server returning error
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		resp := GenerateContentResponse{
			Error: &APIError{
				Code:    400,
				Message: "Invalid API key",
				Status:  "INVALID_ARGUMENT",
			},
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer server.Close()

	client := NewClient(Config{
		APIKey: "invalid-key",
		Model:  "gemini-3-flash-preview",
	})
	client.httpClient.Transport = &mockTransport{
		baseURL:  server.URL,
		original: http.DefaultTransport,
	}

	ctx := &mockContext{Context: context.Background()}
	messages := []types.Message{
		{Role: "user", Content: "Hello"},
	}

	resp, err := client.Chat(ctx, messages, nil)
	assert.Error(t, err)
	assert.Nil(t, resp)
	assert.Contains(t, err.Error(), "Invalid API key")
}

func TestClient_ModelVariants(t *testing.T) {
	models := []string{
		"gemini-3-pro-preview",
		"gemini-3-flash-preview",
		"gemini-2.5-pro",
		"gemini-2.5-flash",
		"gemini-2.5-flash-lite",
	}

	for _, model := range models {
		t.Run(model, func(t *testing.T) {
			client := NewClient(Config{
				APIKey: "test",
				Model:  model,
			})
			assert.Equal(t, model, client.Model())

			// Verify cost calculation works for all models
			cost := client.calculateCost(1000, 500)
			assert.GreaterOrEqual(t, cost, 0.0, "Cost should be non-negative for model %s", model)
		})
	}
}

func TestConvertMessages(t *testing.T) {
	tests := []struct {
		name     string
		messages []types.Message
		want     int // expected number of Gemini contents
	}{
		{
			name: "user message",
			messages: []types.Message{
				{Role: "user", Content: "Hello"},
			},
			want: 1,
		},
		{
			name: "system message converted to user",
			messages: []types.Message{
				{Role: "system", Content: "You are helpful"},
			},
			want: 1,
		},
		{
			name: "conversation with assistant",
			messages: []types.Message{
				{Role: "user", Content: "Hello"},
				{Role: "assistant", Content: "Hi there!"},
			},
			want: 2,
		},
		{
			name: "with tool calls",
			messages: []types.Message{
				{Role: "user", Content: "What's the weather?"},
				{
					Role: "assistant",
					ToolCalls: []types.ToolCall{
						{
							ID:   "call_123",
							Name: "get_weather",
							Input: map[string]interface{}{
								"location": "Paris",
							},
						},
					},
				},
			},
			want: 2,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			contents := convertMessages(tt.messages, nil)
			assert.Len(t, contents, tt.want)
		})
	}
}

// TestConvertMessages_EmptyPartsSkipped verifies that messages which would
// produce empty Parts arrays are skipped instead of triggering the Gemini
// "at least one parts field" error.
func TestConvertMessages_EmptyPartsSkipped(t *testing.T) {
	tests := []struct {
		name        string
		messages    []types.Message
		wantLen     int
		wantNoPanic bool
	}{
		{
			name: "empty user content skipped",
			messages: []types.Message{
				{Role: "user", Content: "hello"},
				{Role: "user", Content: ""}, // empty — must be skipped
			},
			wantLen: 1,
		},
		{
			name: "empty assistant (no content, no tool calls) skipped",
			messages: []types.Message{
				{Role: "user", Content: "hi"},
				{Role: "assistant", Content: "", ToolCalls: nil}, // empty — must be skipped
			},
			wantLen: 1,
		},
		{
			name: "assistant with only tool calls kept",
			messages: []types.Message{
				{Role: "user", Content: "what is 2+2"},
				{
					Role:    "assistant",
					Content: "",
					ToolCalls: []types.ToolCall{
						{ID: "c1", Name: "calc", Input: map[string]interface{}{"expr": "2+2"}},
					},
				},
			},
			wantLen: 2,
		},
		{
			name: "content blocks with no supported types falls back to text",
			messages: []types.Message{
				{
					Role:    "user",
					Content: "fallback text",
					ContentBlocks: []types.ContentBlock{
						{Type: "unsupported_type"}, // no matching block → fallback
					},
				},
			},
			wantLen: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			contents := convertMessages(tt.messages, nil)
			assert.Len(t, contents, tt.wantLen, "unexpected number of Gemini content items")
			// Verify no content has empty Parts (this is what triggers the API error)
			for i, c := range contents {
				assert.NotEmpty(t, c.Parts, "content[%d] has empty Parts — Gemini will reject this", i)
			}
		})
	}
}

func TestConvertSchema_ConstraintOnlyAlternatives(t *testing.T) {
	for _, test := range []struct {
		name  string
		input string
		want  string
	}{
		{
			name:  "branch nodes remain untyped",
			input: `{"type":"INTEGER","anyOf":[{"minimum":1},{}]}`,
			want:  `{"type":"INTEGER","anyOf":[{"minimum":1},{}]}`,
		},
		{
			name:  "branch properties resume fill-in",
			input: `{"type":"OBJECT","anyOf":[{"properties":{"count":{"minimum":1}}}]}`,
			want:  `{"type":"OBJECT","anyOf":[{"properties":{"count":{"type":"STRING","minimum":1}}}]}`,
		},
		{
			name:  "nullable object property from review",
			input: `{"type":"OBJECT","properties":{"p":{"anyOf":[{"type":"OBJECT","properties":{"v":{"description":"any JSON value"}}},{"type":"NULL"}]}}}`,
			want:  `{"type":"OBJECT","properties":{"p":{"anyOf":[{"type":"OBJECT","properties":{"v":{"type":"STRING","description":"any JSON value"}}},{"type":"NULL"}]}}}`,
		},
		{
			name:  "branch items resume recursive fill-in",
			input: `{"type":"OBJECT","properties":{"p":{"anyOf":[{"type":"ARRAY","items":{"properties":{"v":{},"rows":{"items":{}}}}},{"type":"NULL"}]}}}`,
			want:  `{"type":"OBJECT","properties":{"p":{"anyOf":[{"type":"ARRAY","items":{"type":"OBJECT","properties":{"v":{"type":"STRING"},"rows":{"type":"ARRAY","items":{"type":"STRING"}}}}},{"type":"NULL"}]}}}`,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			schema, err := shuttle.FromJSON([]byte(test.input))
			require.NoError(t, err)
			before, err := json.Marshal(schema)
			require.NoError(t, err)
			data, err := json.Marshal(convertSchema(schema))
			require.NoError(t, err)
			assert.JSONEq(t, test.want, string(data))
			after, err := json.Marshal(schema)
			require.NoError(t, err)
			assert.Equal(t, before, after)
		})
	}
}

func TestConvertSchema_Formats(t *testing.T) {
	for _, test := range []struct {
		schemaType string
		format     string
		want       string
	}{
		{schemaType: "string", format: "uri"},
		{schemaType: "string", format: "text"},
		{schemaType: "string", format: "date-time", want: "date-time"},
		{schemaType: "string", format: "enum", want: "enum"},
		{schemaType: "integer", format: "int32", want: "int32"},
		{schemaType: "integer", format: "int64", want: "int64"},
		{schemaType: "number", format: "float", want: "float"},
		{schemaType: "number", format: "double", want: "double"},
		{schemaType: "boolean", format: "uri"},
		{schemaType: "integer", format: "date-time"},
	} {
		t.Run(test.schemaType+"/"+test.format, func(t *testing.T) {
			child := &shuttle.JSONSchema{Type: test.schemaType, Format: test.format}
			schema := &shuttle.JSONSchema{Type: "object", Properties: map[string]*shuttle.JSONSchema{
				"value":  child,
				"array":  {Type: "array", Items: child},
				"choice": {AnyOf: []*shuttle.JSONSchema{child}},
			}}
			converted := convertSchema(schema)
			assert.Equal(t, test.want, converted.Properties["value"].Format)
			assert.Equal(t, test.want, converted.Properties["array"].Items.Format)
			assert.Equal(t, test.want, converted.Properties["choice"].AnyOf[0].Format)
			assert.Equal(t, test.format, child.Format)
		})
	}
}

func TestConvertSchema_NilSchemas(t *testing.T) {
	t.Run("nil schema", func(t *testing.T) {
		assert.Equal(t, Schema{}, convertSchema(nil))
	})
	t.Run("nil nested property", func(t *testing.T) {
		schema := &shuttle.JSONSchema{
			Type:       "object",
			Properties: map[string]*shuttle.JSONSchema{"optional": nil},
		}
		assert.Equal(t, Schema{
			Type:       "OBJECT",
			Properties: map[string]Schema{"optional": {}},
		}, convertSchema(schema))
	})
}

func TestValidateGeminiToolSchema_NestedComposites(t *testing.T) {
	for _, keyword := range []string{"oneOf", "allOf", "not"} {
		unsupported := &shuttle.JSONSchema{}
		branch := &shuttle.JSONSchema{Type: "object", Properties: map[string]*shuttle.JSONSchema{"x": {Type: "string"}}}
		switch keyword {
		case "oneOf":
			unsupported.OneOf = []*shuttle.JSONSchema{branch}
		case "allOf":
			unsupported.AllOf = []*shuttle.JSONSchema{branch}
		case "not":
			unsupported.Not = branch
		}
		for _, test := range []struct {
			name     string
			property *shuttle.JSONSchema
		}{
			{name: "property", property: unsupported},
			{name: "item", property: &shuttle.JSONSchema{Type: "array", Items: unsupported}},
			{name: "anyOf branch", property: &shuttle.JSONSchema{AnyOf: []*shuttle.JSONSchema{{Type: "object", Properties: map[string]*shuttle.JSONSchema{"nested": unsupported}}, {Type: "null"}}}},
		} {
			t.Run(keyword+"/"+test.name, func(t *testing.T) {
				schema := &shuttle.JSONSchema{Type: "object", Properties: map[string]*shuttle.JSONSchema{"p": test.property}}
				err := validateGeminiToolSchema(schema)
				require.ErrorContains(t, err, keyword)
				require.ErrorContains(t, err, `$.properties["p"]`)
			})
		}
	}
}

func TestClient_ToolSchemaRequest(t *testing.T) {
	const schemaJSON = `{"type":"OBJECT","description":"Task input","required":["tasks"],"properties":{
		"p":{"anyOf":[{"type":"OBJECT","properties":{"v":{"type":"STRING","description":"any JSON value"}}},{"type":"NULL"}]},
		"rows":{"anyOf":[{"type":"ARRAY","items":{"type":"OBJECT","properties":{"v":{"type":"STRING"}}}},{"type":"NULL"}]},
		"tasks":{"type":"ARRAY","description":"Tasks to create","items":{
			"type":"OBJECT","description":"A task","required":["idx","subject","details"],"properties":{
				"idx":{"type":"INTEGER","description":"1-based task number","minimum":0,"maximum":100},
				"subject":{"type":"STRING","description":"Short task title","minLength":0,"maxLength":80,"format":"text","pattern":"^[A-Z]","enum":["Task"],"default":"Task"},
				"details":{"type":"OBJECT","required":["active"],"properties":{"active":{"type":"BOOLEAN","default":false}}},
				"nullable":{"anyOf":[{"type":"INTEGER"},{"type":"NULL"}]},
				"bounded":{"type":"INTEGER","anyOf":[{"minimum":1},{}]},
				"matrix":{"type":"ARRAY","items":{"type":"ARRAY","description":"Row","items":{"type":"STRING","description":"Cell","enum":["a","b"]}}}
			}
		}}
	}}`
	for _, mode := range []string{"chat", "stream"} {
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
				const response = `{"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]},"finishReason":"STOP"}]}`
				if mode == "stream" {
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = w.Write([]byte("data: " + response + "\n\n"))
				} else {
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(response))
				}
			}))
			defer server.Close()
			schema, err := shuttle.FromJSON([]byte(schemaJSON))
			require.NoError(t, err)
			schema.Type = ""
			schema.Properties["tasks"].Type = ""
			schema.Properties["tasks"].Items.Type = ""
			schema.Properties["tasks"].Items.Properties["subject"].Type = ""
			schema.Properties["tasks"].Items.Properties["matrix"].Type = ""
			schema.Properties["tasks"].Items.Properties["matrix"].Items.Type = ""
			schema.Properties["tasks"].Items.Properties["nullable"].AnyOf[1].Type = "null"
			schema.Properties["p"].AnyOf[0].Properties["v"].Type = ""
			schema.Properties["rows"].AnyOf[0].Items.Type = ""
			schema.Properties["rows"].AnyOf[0].Items.Properties["v"].Type = ""
			inputTools := []shuttle.Tool{
				&mockShuttleTool{name: "create_tasks", schema: schema},
				&mockShuttleTool{name: "no_arguments", schema: &shuttle.JSONSchema{}},
				&mockShuttleTool{name: "description_only", schema: &shuttle.JSONSchema{Description: "No arguments"}},
				&mockShuttleTool{name: "null_property", schema: &shuttle.JSONSchema{Properties: map[string]*shuttle.JSONSchema{"a": nil}}},
				&mockShuttleTool{name: "root_alternative", schema: &shuttle.JSONSchema{AnyOf: []*shuttle.JSONSchema{{Type: "object"}}}},
			}
			for _, keyword := range []string{"oneOf", "allOf", "not"} {
				unsupported := &shuttle.JSONSchema{}
				branch := &shuttle.JSONSchema{Type: "object", Properties: map[string]*shuttle.JSONSchema{"x": {Type: "string"}}}
				switch keyword {
				case "oneOf":
					unsupported.OneOf = []*shuttle.JSONSchema{branch}
				case "allOf":
					unsupported.AllOf = []*shuttle.JSONSchema{branch}
				default:
					unsupported.Not = branch
				}
				inputTools = append(inputTools, &mockShuttleTool{name: "nested_" + keyword, schema: &shuttle.JSONSchema{Type: "object", Properties: map[string]*shuttle.JSONSchema{"p": unsupported}}})
			}
			client := NewClient(Config{APIKey: "test-key", Model: "gemini-3-flash-preview"})
			client.httpClient.Transport = &mockTransport{baseURL: server.URL, original: server.Client().Transport}
			messages := []types.Message{{Role: "user", Content: "Create tasks"}}
			span := &observability.Span{}
			ctx := observability.ContextWithSpan(context.Background(), span)
			if mode == "stream" {
				_, err = client.ChatStream(ctx, messages, inputTools, nil)
			} else {
				_, err = client.Chat(ctx, messages, inputTools)
			}
			require.NoError(t, err)
			require.Len(t, span.Events, len(inputTools)-3)
			request := <-captured
			tools := request["tools"].([]interface{})
			require.Len(t, tools, 1)
			declarations := tools[0].(map[string]interface{})["functionDeclarations"].([]interface{})
			require.Len(t, declarations, 3)
			data, err := json.Marshal(declarations[0].(map[string]interface{})["parameters"])
			require.NoError(t, err)
			var expected map[string]interface{}
			require.NoError(t, json.Unmarshal([]byte(schemaJSON), &expected))
			properties := expected["properties"].(map[string]interface{})
			item := properties["tasks"].(map[string]interface{})["items"].(map[string]interface{})
			expectedSubject := item["properties"].(map[string]interface{})["subject"].(map[string]interface{})
			delete(expectedSubject, "format")
			expectedSubject["minLength"] = "0"
			expectedSubject["maxLength"] = "80"
			expectedJSON, err := json.Marshal(expected)
			require.NoError(t, err)
			assert.JSONEq(t, string(expectedJSON), string(data))
			assert.Equal(t, map[string]interface{}{"type": "OBJECT"}, declarations[1].(map[string]interface{})["parameters"])
			assert.Equal(t, map[string]interface{}{"type": "OBJECT", "description": "No arguments"}, declarations[2].(map[string]interface{})["parameters"])
			assert.Empty(t, inputTools[1].InputSchema().Type)
			assert.Empty(t, inputTools[2].InputSchema().Type)
			assert.Empty(t, schema.Properties["p"].AnyOf[0].Properties["v"].Type)
			assert.Empty(t, schema.Properties["rows"].AnyOf[0].Items.Type)
			assert.Empty(t, schema.Properties["rows"].AnyOf[0].Items.Properties["v"].Type)
			client.strictToolSchemas = true
			for _, invalidTool := range inputTools[3:] {
				if mode == "stream" {
					_, err = client.ChatStream(context.Background(), messages, []shuttle.Tool{invalidTool}, nil)
				} else {
					_, err = client.Chat(context.Background(), messages, []shuttle.Tool{invalidTool})
				}
				require.ErrorContains(t, err, invalidTool.Name())
				assert.Empty(t, captured)
			}
			client.strictToolSchemas = false
			if mode == "stream" {
				_, err = client.ChatStream(context.Background(), messages, inputTools[3:], nil)
			} else {
				_, err = client.Chat(context.Background(), messages, inputTools[3:])
			}
			require.NoError(t, err)
			assert.NotContains(t, <-captured, "tools")
		})
	}
}

func TestClient_LiveToolSchema(t *testing.T) {
	if testing.Short() || os.Getenv("LOOM_LIVE_SCHEMA_TESTS") != "1" {
		t.Skip("live schema probes require LOOM_LIVE_SCHEMA_TESTS=1 and may incur API charges")
	}
	apiKey := os.Getenv("GEMINI_API_KEY")
	if apiKey == "" {
		apiKey = os.Getenv("GOOGLE_API_KEY")
	}
	if apiKey == "" {
		t.Skip("GEMINI_API_KEY and GOOGLE_API_KEY are not set")
	}
	schema := &shuttle.JSONSchema{
		Type: "object",
		Properties: map[string]*shuttle.JSONSchema{
			"uri": {Type: "string", Format: "uri"},
		},
		Required: []string{"uri"},
	}
	client := NewClient(Config{APIKey: apiKey, Model: os.Getenv("GEMINI_SCHEMA_TEST_MODEL"), MaxTokens: 128})
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	_, err := client.Chat(ctx, []types.Message{{Role: "user", Content: "Reply OK without calling tools."}}, []shuttle.Tool{&mockShuttleTool{name: "schema_probe", description: "Inspect a URI", schema: schema}})
	if err != nil {
		t.Fatal(strings.ReplaceAll(err.Error(), apiKey, "[redacted]"))
	}
}

func TestThoughtSignature_RoundTrip(t *testing.T) {
	// Simulates the full round-trip:
	// 1. Gemini returns a function call with a thoughtSignature at Part level
	// 2. We parse it and store on ToolCall.ThoughtSignature
	// 3. On next turn, we echo it back at the Part level in conversation history

	const fakeSignature = "encrypted-opaque-thought-token-abc123"

	// Step 1: Mock server returns function call with thoughtSignature
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		resp := GenerateContentResponse{
			Candidates: []Candidate{
				{
					Content: Content{
						Role: "model",
						Parts: []Part{
							{
								FunctionCall: &FunctionCall{
									Name: "get_weather",
									Args: map[string]any{"location": "Tokyo"},
								},
								ThoughtSignature: fakeSignature, // At Part level, NOT inside FunctionCall
							},
						},
					},
					FinishReason: "STOP",
				},
			},
			UsageMetadata: UsageMetadata{
				PromptTokenCount:     10,
				CandidatesTokenCount: 5,
				TotalTokenCount:      15,
			},
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer server.Close()

	client := NewClient(Config{APIKey: "test-key", Model: "gemini-3-pro-preview"})
	client.httpClient.Transport = &mockTransport{
		baseURL:  server.URL,
		original: http.DefaultTransport,
	}

	// Step 2: Parse response - ThoughtSignature should be captured on ToolCall
	ctx := &mockContext{Context: context.Background()}
	resp, err := client.Chat(ctx, []types.Message{
		{Role: "user", Content: "What's the weather in Tokyo?"},
	}, []shuttle.Tool{&mockShuttleTool{
		name:        "get_weather",
		description: "Get weather",
		schema:      &shuttle.JSONSchema{Type: "object"},
	}})
	require.NoError(t, err)
	require.Len(t, resp.ToolCalls, 1)
	assert.Equal(t, fakeSignature, resp.ToolCalls[0].ThoughtSignature,
		"ThoughtSignature must be captured from Part level in response")

	// Step 3: Build conversation history with the tool call and its result,
	// then verify the thought signature is echoed back at Part level
	messages := []types.Message{
		{Role: "user", Content: "What's the weather in Tokyo?"},
		{
			Role: "assistant",
			ToolCalls: []types.ToolCall{
				{
					ID:               "get_weather",
					Name:             "get_weather",
					Input:            map[string]any{"location": "Tokyo"},
					ThoughtSignature: fakeSignature, // Preserved from step 2
				},
			},
		},
		{
			Role:      "tool",
			Content:   "Sunny, 25°C",
			ToolUseID: "get_weather",
		},
	}

	contents := convertMessages(messages, nil)
	require.Len(t, contents, 3) // user, model (with function call), function (with result)

	// Verify the model message has thoughtSignature at Part level
	modelContent := contents[1]
	assert.Equal(t, "model", modelContent.Role)
	require.Len(t, modelContent.Parts, 1)
	assert.NotNil(t, modelContent.Parts[0].FunctionCall, "Part should have FunctionCall")
	assert.Equal(t, fakeSignature, modelContent.Parts[0].ThoughtSignature,
		"ThoughtSignature must be echoed back at Part level, NOT inside FunctionCall")
}

func TestThoughtSignature_EmptyWhenAbsent(t *testing.T) {
	// For non-Gemini-3 models or responses without thought signatures,
	// ThoughtSignature should be empty and omitted from JSON
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		resp := GenerateContentResponse{
			Candidates: []Candidate{
				{
					Content: Content{
						Role: "model",
						Parts: []Part{
							{
								FunctionCall: &FunctionCall{
									Name: "get_weather",
									Args: map[string]any{"location": "Berlin"},
								},
								// No ThoughtSignature
							},
						},
					},
					FinishReason: "STOP",
				},
			},
			UsageMetadata: UsageMetadata{TotalTokenCount: 10},
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer server.Close()

	client := NewClient(Config{APIKey: "test-key", Model: "gemini-3-flash-preview"})
	client.httpClient.Transport = &mockTransport{
		baseURL:  server.URL,
		original: http.DefaultTransport,
	}

	ctx := &mockContext{Context: context.Background()}
	resp, err := client.Chat(ctx, []types.Message{
		{Role: "user", Content: "Weather?"},
	}, []shuttle.Tool{&mockShuttleTool{
		name:        "get_weather",
		description: "Get weather",
		schema:      &shuttle.JSONSchema{Type: "object"},
	}})
	require.NoError(t, err)
	require.Len(t, resp.ToolCalls, 1)
	assert.Empty(t, resp.ToolCalls[0].ThoughtSignature,
		"ThoughtSignature should be empty when not present in response")

	// Verify it doesn't appear in the serialized JSON when empty
	messages := []types.Message{
		{Role: "assistant", ToolCalls: resp.ToolCalls},
	}
	contents := convertMessages(messages, nil)
	jsonBytes, err := json.Marshal(contents[0])
	require.NoError(t, err)
	assert.NotContains(t, string(jsonBytes), "thoughtSignature",
		"thoughtSignature should be omitted from JSON when empty (omitempty)")
}

func TestThoughtSignature_ParallelFunctionCalls(t *testing.T) {
	// Per Gemini docs: only the first function call gets a thought signature
	// in parallel call scenarios
	const firstSig = "sig-for-first-call"

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		resp := GenerateContentResponse{
			Candidates: []Candidate{
				{
					Content: Content{
						Role: "model",
						Parts: []Part{
							{
								FunctionCall: &FunctionCall{
									Name: "get_weather",
									Args: map[string]any{"location": "Tokyo"},
								},
								ThoughtSignature: firstSig, // Only first gets signature
							},
							{
								FunctionCall: &FunctionCall{
									Name: "get_weather",
									Args: map[string]any{"location": "London"},
								},
								// No signature on second parallel call
							},
						},
					},
					FinishReason: "STOP",
				},
			},
			UsageMetadata: UsageMetadata{TotalTokenCount: 20},
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer server.Close()

	client := NewClient(Config{APIKey: "test-key", Model: "gemini-3-pro-preview"})
	client.httpClient.Transport = &mockTransport{
		baseURL:  server.URL,
		original: http.DefaultTransport,
	}

	ctx := &mockContext{Context: context.Background()}
	resp, err := client.Chat(ctx, []types.Message{
		{Role: "user", Content: "Weather in Tokyo and London?"},
	}, []shuttle.Tool{&mockShuttleTool{
		name:        "get_weather",
		description: "Get weather",
		schema:      &shuttle.JSONSchema{Type: "object"},
	}})
	require.NoError(t, err)
	require.Len(t, resp.ToolCalls, 2)

	assert.Equal(t, firstSig, resp.ToolCalls[0].ThoughtSignature,
		"First parallel call should have thought signature")
	assert.Empty(t, resp.ToolCalls[1].ThoughtSignature,
		"Second parallel call should not have thought signature")
}

func TestConvertTools(t *testing.T) {
	mockTool := &mockShuttleTool{
		name:        "get_weather",
		description: "Get weather information",
		schema: &shuttle.JSONSchema{
			Type: "object",
			Properties: map[string]*shuttle.JSONSchema{
				"location": {
					Type:        "string",
					Description: "City name",
				},
				"units": {
					Type: "string",
					Enum: []interface{}{"celsius", "fahrenheit"},
				},
			},
			Required: []string{"location"},
		},
	}

	tools := []shuttle.Tool{mockTool}
	nameMap := make(map[string]string)
	declarations, err := (&Client{}).convertTools(context.Background(), tools, nameMap)
	require.NoError(t, err)

	require.Len(t, declarations, 1)
	assert.Equal(t, "get_weather", declarations[0].Name)
	assert.Equal(t, "Get weather information", declarations[0].Description)
	assert.Equal(t, "OBJECT", declarations[0].Parameters.Type)
	assert.Equal(t, "STRING", declarations[0].Parameters.Properties["location"].Type)
	assert.Len(t, declarations[0].Parameters.Properties, 2)
	assert.Contains(t, declarations[0].Parameters.Required, "location")
}

func TestConvertTools_EmptyPropertyTypes(t *testing.T) {
	// MCP tools may have properties with empty type fields.
	// All providers must handle this gracefully.
	mockTool := &mockShuttleTool{
		name:        "mcp_tool",
		description: "MCP tool with missing types",
		schema: &shuttle.JSONSchema{
			Type: "object",
			Properties: map[string]*shuttle.JSONSchema{
				"query": {
					Type:        "", // empty type
					Description: "Search query",
				},
				"nested": {
					Type: "",
					Properties: map[string]*shuttle.JSONSchema{
						"field": {Type: "string"},
					},
				},
				"tags": {
					Type: "",
					Items: &shuttle.JSONSchema{
						Type: "", // empty item type
					},
				},
			},
			Required: []string{"query"},
		},
	}

	tools := []shuttle.Tool{mockTool}
	nameMap := make(map[string]string)
	declarations, err := (&Client{}).convertTools(context.Background(), tools, nameMap)
	require.NoError(t, err)

	require.Len(t, declarations, 1)
	props := declarations[0].Parameters.Properties

	assert.Equal(t, "STRING", props["query"].Type)
	assert.Equal(t, "OBJECT", props["nested"].Type)
	assert.Equal(t, "STRING", props["nested"].Properties["field"].Type)
	assert.Equal(t, "ARRAY", props["tags"].Type)
	assert.Equal(t, "STRING", props["tags"].Items.Type)
}

func TestValidateGeminiToolSchemaUsesStablePropertyOrder(t *testing.T) {
	unsupported := func() *shuttle.JSONSchema {
		return &shuttle.JSONSchema{OneOf: []*shuttle.JSONSchema{{Type: "string"}}}
	}
	schema := &shuttle.JSONSchema{
		Type: "object",
		Properties: map[string]*shuttle.JSONSchema{
			"e": unsupported(),
			"b": unsupported(),
			"d": unsupported(),
			"a": unsupported(),
			"c": unsupported(),
		},
	}

	for attempt := 0; attempt < 200; attempt++ {
		err := validateGeminiToolSchema(schema)
		require.Error(t, err)
		assert.Equal(t, `unsupported Gemini tool schema oneOf at $.properties["a"]`, err.Error())
	}
}

// Mock implementations for testing

type mockContext struct {
	context.Context
}

func (m *mockContext) Session() *types.Session {
	return &types.Session{ID: "test-session"}
}

func (m *mockContext) Tracer() observability.Tracer {
	return observability.NewNoOpTracer()
}

func (m *mockContext) ProgressCallback() types.ProgressCallback {
	return nil
}

type mockShuttleTool struct {
	name        string
	description string
	schema      *shuttle.JSONSchema
}

func (m *mockShuttleTool) Name() string {
	return m.name
}

func (m *mockShuttleTool) Description() string {
	return m.description
}

func (m *mockShuttleTool) InputSchema() *shuttle.JSONSchema {
	return m.schema
}

func (m *mockShuttleTool) Execute(ctx context.Context, params map[string]interface{}) (*shuttle.Result, error) {
	return &shuttle.Result{
		Success: true,
		Data:    map[string]interface{}{"result": "ok"},
	}, nil
}

func (m *mockShuttleTool) Backend() string {
	return ""
}

// mockTransport is a custom HTTP transport for testing that redirects requests to a test server.
type mockTransport struct {
	baseURL  string
	original http.RoundTripper
}

func (t *mockTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	// Replace the host with our test server, but keep the original path
	req.URL.Scheme = "http"
	req.URL.Host = t.baseURL[7:] // Remove "http://"
	// Keep original path (contains model name like /v1beta/models/gemini-3-flash-preview:generateContent)

	if t.original != nil {
		return t.original.RoundTrip(req)
	}
	return http.DefaultTransport.RoundTrip(req)

}
