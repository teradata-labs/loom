// Copyright 2026 Teradata
// SPDX-License-Identifier: Apache-2.0
package chatgpt

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/teradata-labs/loom/pkg/shuttle"
	"github.com/teradata-labs/loom/pkg/types"
)

type fixedToken string

func (f fixedToken) Token(context.Context) (string, error) { return string(f), nil }

type testTool string

func (t testTool) Name() string        { return string(t) }
func (t testTool) Description() string { return "A local tool" }
func (t testTool) Backend() string     { return "" }
func (t testTool) InputSchema() *shuttle.JSONSchema {
	return shuttle.NewObjectSchema("", map[string]*shuttle.JSONSchema{"value": shuttle.NewStringSchema("")}, nil)
}
func (t testTool) Execute(context.Context, map[string]any) (*shuttle.Result, error) {
	return &shuttle.Result{Success: true}, nil
}

func TestToolRoundTrip(t *testing.T) {
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		if r.URL.Path != "/responses" || r.Header.Get("Authorization") != "Bearer subscription-token" {
			t.Error("wrong endpoint or credential")
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		if body["store"] != false || body["stream"] != true {
			t.Error("subscription request flags missing")
		}
		for _, key := range []string{"temperature", "max_output_tokens", "previous_response_id", "metadata", "conversation"} {
			if _, ok := body[key]; ok {
				t.Errorf("unsupported field %s", key)
			}
		}
		input := body["input"].([]any)
		if input[0].(map[string]any)["role"] != "developer" {
			t.Error("system message was not converted")
		}
		tools := body["tools"].([]any)
		if tools[0].(map[string]any)["type"] != "namespace" {
			t.Error("tools not grouped into a namespace")
		}
		w.Header().Set("Content-Type", "text/event-stream")
		if requests == 1 {
			if _, err := fmt.Fprint(w, `data: {"type":"response.completed","response":{"status":"completed","output":[{"type":"reasoning","id":"rs_1","encrypted_content":"opaque","summary":[]},{"type":"function_call","call_id":"call_1","namespace":"loom","name":"mcp_echo","arguments":"{\"value\":\"hi\"}"}],"usage":{"input_tokens":100,"output_tokens":20,"total_tokens":120,"input_tokens_details":{"cached_tokens":30},"output_tokens_details":{"reasoning_tokens":5}}}}`+"\n\n"); err != nil {
				t.Error(err)
			}
		} else {
			var call, output, reasoning bool
			for _, raw := range input {
				item := raw.(map[string]any)
				switch item["type"] {
				case "function_call":
					call = item["call_id"] == "call_1"
				case "function_call_output":
					output = item["call_id"] == "call_1" && item["output"] == "hi"
				case "reasoning":
					reasoning = item["encrypted_content"] == "opaque"
				}
			}
			if !call || !output || !reasoning {
				t.Error("tool or encrypted reasoning history lost")
			}
			if _, err := fmt.Fprint(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"Done\"}\n\ndata: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\",\"output\":[{\"type\":\"message\",\"content\":[{\"type\":\"output_text\",\"text\":\"Done\"}]}]}}\n\n"); err != nil {
				t.Error(err)
			}
		}
	}))
	defer server.Close()
	c := &Client{model: "account-model", auth: fixedToken("subscription-token"), http: server.Client(), endpoint: server.URL}
	messages := []types.Message{{Role: "system", Content: "Use local tools"}, {Role: "user", Content: "Echo hi"}}
	tools := []shuttle.Tool{testTool("mcp:echo")}
	first, err := c.Chat(context.Background(), messages, tools)
	if err != nil {
		t.Fatal(err)
	}
	if len(first.ToolCalls) != 1 || first.ToolCalls[0].Name != "mcp:echo" || first.StopReason != "tool_use" {
		t.Fatalf("bad tool response: %+v", first)
	}
	if first.Usage.InputTokens != 70 || first.Usage.CacheReadInputTokens != 30 || first.Usage.TotalTokens != 90 || first.Usage.RateLimitTokens != 120 || first.Usage.CostUSD != 0 {
		t.Fatalf("bad usage: %+v", first.Usage)
	}
	messages = append(messages, types.Message{Role: "assistant", ToolCalls: first.ToolCalls, ThinkingBlocks: first.ThinkingBlocks}, types.Message{Role: "tool", ToolUseID: "call_1", Content: "hi"})
	var streamed string
	second, err := c.ChatStream(context.Background(), messages, tools, func(s string) { streamed += s })
	if err != nil {
		t.Fatal(err)
	}
	if second.Content != "Done" || streamed != "Done" {
		t.Fatal("final response differs from stream")
	}
}
func TestStreamFailuresNeverReturnToolCalls(t *testing.T) {
	cases := map[string]string{
		"partial":         "data: {\"type\":\"response.output_text.delta\",\"delta\":\"partial\"}\n\n",
		"done":            "data: [DONE]\n\n",
		"incomplete":      "data: {\"type\":\"response.incomplete\",\"response\":{\"status\":\"incomplete\"}}\n\n",
		"quota":           "data: {\"type\":\"response.failed\",\"response\":{\"error\":{\"code\":\"subscription_sharing_usage_limit_exceeded\"}}}\n\n",
		"unavailable":     "data: {\"type\":\"response.failed\",\"response\":{\"error\":{\"code\":\"subscription_sharing_usage_unavailable\"}}}\n\n",
		"malformed":       "data: {not json}\n\n",
		"false completed": "data: {\"type\":\"response.completed\",\"response\":{\"status\":\"failed\"}}\n\n",
	}
	for name, wire := range cases {
		t.Run(name, func(t *testing.T) {
			out, err := readStream(strings.NewReader(wire), nil, nil)
			if err == nil || out != nil {
				t.Fatal("accepted incomplete inference")
			}
			if name == "quota" {
				var re *ResponseError
				if !errors.As(err, &re) || re.Code != "subscription_sharing_usage_limit_exceeded" {
					t.Fatal(err)
				}
			}
		})
	}
}
func TestRejectToolCollisionAndInvalidArguments(t *testing.T) {
	_, _, err := buildRequest("m", nil, []shuttle.Tool{testTool("mcp:x"), testTool("mcp_x")})
	if err == nil {
		t.Fatal("accepted tool collision")
	}
	for _, args := range []string{"null", "[]", "{broken"} {
		r := wireResponse{Status: "completed"}
		r.Output = []json.RawMessage{json.RawMessage(fmt.Sprintf(`{"type":"function_call","call_id":"c","name":"echo","arguments":%q}`, args))}
		if _, err := parseCompleted(r, map[string]string{"echo": "echo"}); err == nil {
			t.Fatal("accepted invalid arguments")
		}
	}
}
func TestAccountModelCatalog(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/models" {
			t.Error(r.URL.Path)
		}
		if _, err := fmt.Fprint(w, `{"models":[{"slug":"visible","display_name":"Visible","visibility":"list"},{"slug":"hidden","visibility":"hidden"}]}`); err != nil {
			t.Error(err)
		}
	}))
	defer server.Close()
	c := &Client{auth: fixedToken("t"), http: server.Client(), endpoint: server.URL, model: "visible"}
	m, err := c.Models(context.Background())
	if err != nil || len(m) != 1 || m[0].Slug != "visible" {
		t.Fatalf("%+v %v", m, err)
	}
}
func TestNoCredentialFallback(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "must-not-be-used")
	t.Setenv("LOOM_DATA_DIR", t.TempDir())
	c, err := NewClient(Config{Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = c.Chat(context.Background(), nil, nil); err == nil {
		t.Fatal("used an API key without ChatGPT login")
	}
}
