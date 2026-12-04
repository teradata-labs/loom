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
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/teradata-labs/loom/pkg/llm"
	"github.com/teradata-labs/loom/pkg/shuttle"
	"github.com/teradata-labs/loom/pkg/types"
)

// mintedID is the form of an id the client makes.
var mintedID = regexp.MustCompile(`^loomcall_[0-9a-f]{24}$`)

// newScriptedClient returns a client whose every request is answered with the
// given parts (JSON): in one generateContent response, or in one SSE chunk per
// part on streamGenerateContent.
func newScriptedClient(t *testing.T, parts []string) *Client {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, ":streamGenerateContent") {
			w.Header().Set("Content-Type", "text/event-stream")
			for _, p := range parts {
				_, _ = fmt.Fprintf(w, "data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[%s]}}]}\n\n", p)
			}
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"candidates":[{"content":{"role":"model","parts":[%s]},"finishReason":"STOP"}]}`, strings.Join(parts, ","))
	}))
	t.Cleanup(server.Close)
	client := NewClient(Config{APIKey: "test-key", Model: "gemini-3-flash-preview"})
	client.httpClient.Transport = &mockTransport{baseURL: server.URL, original: http.DefaultTransport}
	return client
}

// chatModes runs one request on each path of the client.
var chatModes = []struct {
	name string
	chat func(ctx context.Context, c *Client) (*types.LLMResponse, error)
}{
	{name: "unary", chat: func(ctx context.Context, c *Client) (*types.LLMResponse, error) {
		return c.Chat(ctx, []types.Message{{Role: "user", Content: "go"}}, nil)
	}},
	{name: "streaming", chat: func(ctx context.Context, c *Client) (*types.LLMResponse, error) {
		return c.ChatStream(ctx, []types.Message{{Role: "user", Content: "go"}}, nil, nil)
	}},
}

// TestToolCallIDs_EachCallOfAResponseHasItsOwnID pins that two calls of one
// tool in one response get different ids, on both paths, and that the client
// makes every id: it does not use the optional functionCall.id of the API,
// whatever that field holds. The id is never the tool name. On the streaming
// path the progress event of a call carries the id of that call.
func TestToolCallIDs_EachCallOfAResponseHasItsOwnID(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		parts  []string
		apiIDs []string // the ids in the response: none of them is a call id
	}{
		{
			name: "the API gives no id",
			parts: []string{
				`{"functionCall":{"name":"files","args":{"path":"a"}}}`,
				`{"functionCall":{"name":"files","args":{"path":"b"}}}`,
			},
		},
		{
			name: "the API gives an id for each call",
			parts: []string{
				`{"functionCall":{"id":"fc-1","name":"files","args":{"path":"a"}}}`,
				`{"functionCall":{"id":"fc-2","name":"files","args":{"path":"b"}}}`,
			},
			apiIDs: []string{"fc-1", "fc-2"},
		},
		{
			name: "the API gives an id for one call only",
			parts: []string{
				`{"functionCall":{"id":"fc-1","name":"files","args":{"path":"a"}}}`,
				`{"functionCall":{"name":"files","args":{"path":"b"}}}`,
			},
			apiIDs: []string{"fc-1"},
		},
		{
			name: "the API gives an empty id",
			parts: []string{
				`{"functionCall":{"id":"","name":"files","args":{"path":"a"}}}`,
				`{"functionCall":{"id":"","name":"files","args":{"path":"b"}}}`,
			},
		},
		{
			name: "the API repeats an id in one response",
			parts: []string{
				`{"functionCall":{"id":"fc-1","name":"files","args":{"path":"a"}}}`,
				`{"functionCall":{"id":"fc-1","name":"files","args":{"path":"b"}}}`,
			},
			apiIDs: []string{"fc-1"},
		},
		{
			name: "the API gives ids that no other provider accepts",
			parts: []string{
				`{"functionCall":{"id":"function-call:0 with spaces and more than forty characters in it","name":"files","args":{"path":"a"}}}`,
				`{"functionCall":{"id":"function-call:1 with spaces and more than forty characters in it","name":"files","args":{"path":"b"}}}`,
			},
			apiIDs: []string{
				"function-call:0 with spaces and more than forty characters in it",
				"function-call:1 with spaces and more than forty characters in it",
			},
		},
	}
	for _, tt := range tests {
		for _, mode := range chatModes {
			t.Run(tt.name+"/"+mode.name, func(t *testing.T) {
				t.Parallel()
				client := newScriptedClient(t, tt.parts)
				var progress []types.ToolInputProgress
				ctx := types.WithToolInputProgress(context.Background(), func(p types.ToolInputProgress) { progress = append(progress, p) })

				resp, err := mode.chat(ctx, client)
				require.NoError(t, err, "the scripted request succeeds")
				require.Len(t, resp.ToolCalls, len(tt.parts), "every function call part is a tool call")

				seen := make(map[string]bool)
				for i, tc := range resp.ToolCalls {
					assert.Equal(t, "files", tc.Name, "call %d keeps its tool name", i)
					assert.NotEqual(t, tc.Name, tc.ID, "call %d: the id is not the tool name", i)
					assert.NotContains(t, tt.apiIDs, tc.ID, "call %d: the id is not the one the API gave", i)
					assert.Regexp(t, mintedID, tc.ID, "call %d: the client makes the id", i)
					assert.True(t, llm.IsMintedToolCallID(tc.ID), "call %d: a made id is recognized as one", i)
					assert.False(t, seen[tc.ID], "call %d: id %q is already the id of an earlier call", i, tc.ID)
					seen[tc.ID] = true
				}
				assert.Equal(t, "a", resp.ToolCalls[0].Input["path"], "the calls keep their order")
				assert.Equal(t, "b", resp.ToolCalls[1].Input["path"], "the calls keep their order")

				if mode.name == "streaming" {
					require.Len(t, progress, len(resp.ToolCalls), "each call reports its input progress once")
					for i, p := range progress {
						assert.Equal(t, i, p.Index, "progress event %d carries the position of its call", i)
						assert.Equal(t, resp.ToolCalls[i].ID, p.ToolCallID, "progress event %d carries the id of its call", i)
						assert.Equal(t, "files", p.ToolName, "progress event %d carries the tool name", i)
					}
				}
			})
		}
	}
}

// TestToolCallIDs_DifferAcrossResponses pins that an id does not come back in
// a later response, also when the API gives the same id in each response (a
// per-response counter). A turn holds many responses, and the agent keys a
// turn's results by this id. The ids have no counter: a client in another
// process that resumes the session makes ids the same way.
func TestToolCallIDs_DifferAcrossResponses(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		part string
	}{
		{name: "the API gives no id", part: `{"functionCall":{"name":"files","args":{"path":"a"}}}`},
		{name: "the API gives the same id in every response", part: `{"functionCall":{"id":"function-call-0","name":"files","args":{"path":"a"}}}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			seen := make(map[string]bool)
			// Two clients stand for two processes; each answers on both paths, twice.
			for c := 0; c < 2; c++ {
				client := newScriptedClient(t, []string{tt.part})
				for round := 0; round < 2; round++ {
					for _, mode := range chatModes {
						resp, err := mode.chat(context.Background(), client)
						require.NoError(t, err, "the scripted request succeeds")
						require.Len(t, resp.ToolCalls, 1, "the response has one call")
						id := resp.ToolCalls[0].ID
						assert.Regexp(t, mintedID, id, "the client makes the id")
						assert.False(t, seen[id], "id %q was already given to an earlier call", id)
						seen[id] = true
					}
				}
			}
			assert.Len(t, seen, 8, "eight calls have eight ids")
		})
	}
}

// wirePart is what one function call or function response sends.
type wirePart struct {
	Kind string // "call" or "response"
	Name string
}

// wireParts returns the function call and function response parts of a
// converted conversation, in order.
func wireParts(contents []Content) []wirePart {
	var got []wirePart
	for _, c := range contents {
		for _, p := range c.Parts {
			if p.FunctionCall != nil {
				got = append(got, wirePart{Kind: "call", Name: p.FunctionCall.Name})
			}
			if p.FunctionResponse != nil {
				got = append(got, wirePart{Kind: "response", Name: p.FunctionResponse.Name})
			}
		}
	}
	return got
}

// TestConvertMessages_ToolResultsGoUnderTheirFunctionName pins the round
// trip. A tool result is sent under the name of the function its call named,
// found by the tool use id, and sanitized as the call is. The id is the key
// of that lookup only: whatever its origin, it is not sent.
func TestConvertMessages_ToolResultsGoUnderTheirFunctionName(t *testing.T) {
	t.Parallel()
	const m1, m2, m3 = llm.MintedToolCallIDPrefix + "000000000000000000000001",
		llm.MintedToolCallIDPrefix + "000000000000000000000002",
		llm.MintedToolCallIDPrefix + "000000000000000000000003"
	call := func(id, name string) types.ToolCall {
		return types.ToolCall{ID: id, Name: name, Input: map[string]interface{}{"q": "1"}}
	}
	result := func(id string) types.Message {
		return types.Message{Role: "tool", ToolUseID: id, Content: "done"}
	}
	tests := []struct {
		name     string
		messages []types.Message
		want     []wirePart
	}{
		{
			name: "made ids: two calls of one tool and one of another, results out of call order",
			messages: []types.Message{
				{Role: "assistant", ToolCalls: []types.ToolCall{call(m1, "rows"), call(m2, "rows"), call(m3, "count")}},
				result(m3), result(m1), result(m2),
			},
			want: []wirePart{
				{Kind: "call", Name: "rows"}, {Kind: "call", Name: "rows"}, {Kind: "call", Name: "count"},
				{Kind: "response", Name: "count"}, {Kind: "response", Name: "rows"}, {Kind: "response", Name: "rows"},
			},
		},
		{
			name: "made id: the name is sanitized as the call is",
			messages: []types.Message{
				{Role: "assistant", ToolCalls: []types.ToolCall{call(m1, "vantage-mcp:execute_sql")}},
				result(m1),
			},
			want: []wirePart{
				{Kind: "call", Name: "vantage-mcp_execute_sql"},
				{Kind: "response", Name: "vantage-mcp_execute_sql"},
			},
		},
		{
			name: "an id of another provider that a later turn uses again names the nearest call before the result",
			messages: []types.Message{
				{Role: "assistant", ToolCalls: []types.ToolCall{call("call_0", "rows")}},
				result("call_0"),
				{Role: "assistant", ToolCalls: []types.ToolCall{call("call_0", "count")}},
				result("call_0"),
			},
			want: []wirePart{
				{Kind: "call", Name: "rows"}, {Kind: "response", Name: "rows"},
				{Kind: "call", Name: "count"}, {Kind: "response", Name: "count"},
			},
		},
		{
			name: "ids of another provider, results out of call order",
			messages: []types.Message{
				{Role: "assistant", ToolCalls: []types.ToolCall{call("toolu_01A09q90qw90lq917835lq9", "rows"), call("call_abc123", "srv:count")}},
				result("call_abc123"), result("toolu_01A09q90qw90lq917835lq9"),
			},
			want: []wirePart{
				{Kind: "call", Name: "rows"}, {Kind: "call", Name: "srv_count"},
				{Kind: "response", Name: "srv_count"}, {Kind: "response", Name: "rows"},
			},
		},
		{
			name: "stored old-style session: the id is the tool name",
			messages: []types.Message{
				{Role: "assistant", ToolCalls: []types.ToolCall{call("rows", "rows"), call("rows", "rows"), call("srv:count", "srv:count")}},
				result("rows"), result("rows"), result("srv:count"),
			},
			want: []wirePart{
				{Kind: "call", Name: "rows"}, {Kind: "call", Name: "rows"}, {Kind: "call", Name: "srv_count"},
				{Kind: "response", Name: "rows"}, {Kind: "response", Name: "rows"}, {Kind: "response", Name: "srv_count"},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			contents := convertMessages(tt.messages, nil)
			assert.Equal(t, tt.want, wireParts(contents), "each call and each result carries its function name")
		})
	}
}

// TestConvertMessages_AResultWithNoCallInTheHistory pins what a tool result
// is sent as when no call with its id is in the history. A message holds no
// tool name of its own, so the id is the only source of one.
//
// A session stored before calls had their own ids holds the tool name as the
// id. Such an id is the name of a function this request declares; the result
// goes back as a function response under that name, as before. Any other id
// (one the client made, one of another provider, none) names no function. A
// function response needs a function name, and the id would be a name that
// no declaration and no call in the request carries. The result then goes
// back as text in a user turn, with its content whole.
func TestConvertMessages_AResultWithNoCallInTheHistory(t *testing.T) {
	t.Parallel()
	declared := map[string]string{"rows": "rows", "srv_count": "srv:count"}
	type sent struct {
		Role, FunctionName, Text string
	}
	tests := []struct {
		name     string
		id       string
		declared map[string]string
		want     sent
	}{
		{name: "old-style name id of a declared function", id: "rows", declared: declared, want: sent{Role: "function", FunctionName: "rows"}},
		{name: "old-style MCP name id of a declared function", id: "srv:count", declared: declared, want: sent{Role: "function", FunctionName: "srv_count"}},
		{name: "name of a function this request does not declare", id: "gone", declared: declared, want: sent{Role: "user", Text: "Tool result: done"}},
		{name: "old-style name id, the request declares no function", id: "rows", declared: nil, want: sent{Role: "user", Text: "Tool result: done"}},
		{name: "an id the client made", id: llm.MintedToolCallIDPrefix + "000000000000000000000001", declared: declared, want: sent{Role: "user", Text: "Tool result: done"}},
		{name: "an Anthropic id", id: "toolu_01A09q90qw90lq917835lq9", declared: declared, want: sent{Role: "user", Text: "Tool result: done"}},
		{name: "no id", id: "", declared: declared, want: sent{Role: "user", Text: "Tool result: done"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			contents := convertMessages([]types.Message{
				{Role: "user", Content: "go"},
				{Role: "tool", ToolUseID: tt.id, Content: "done"},
			}, tt.declared)
			require.Len(t, contents, 2, "the user turn and the tool result are both sent")
			require.Len(t, contents[1].Parts, 1, "the tool result is one part")
			part := contents[1].Parts[0]
			got := sent{Role: contents[1].Role, Text: part.Text}
			if part.FunctionResponse != nil {
				got.FunctionName = part.FunctionResponse.Name
				assert.Equal(t, map[string]interface{}{"result": "done"}, part.FunctionResponse.Response, "the result content is whole")
			}
			assert.Equal(t, tt.want, got, "the result goes back under a declared function name, or as text")

			wire, err := json.Marshal(GenerateContentRequest{Contents: contents})
			require.NoError(t, err, "the request marshals")
			parts, err := FunctionPartsOnTheWire(wire)
			require.NoError(t, err, "the request parses")
			for i, p := range parts {
				name, _ := p["name"].(string)
				assert.Contains(t, declared, name, "function part %d carries a name that is no declared function: %s", i, wire)
			}
			if tt.want.FunctionName == "" && tt.id != "" {
				assert.NotContains(t, string(wire), tt.id, "the id is nowhere in the request: %s", wire)
			}
		})
	}
}

// TestConvertMessages_AResultWithNoIDPairsWithACallWithNoID pins how a
// session that holds calls with an empty id goes to Gemini (a session that
// began on an Ollama before v0.12.10, or an incomplete Azure OpenAI call, and
// then moved here). A result with an empty id answers the next call with an
// empty id of the nearest assistant row before it that no result has
// answered, in order (llm.EmptyIDCalls, the rule of the Ollama client), and
// goes back as a function response under that call's name. A call that has
// an id is not paired this way. A result with no call left goes as text.
func TestConvertMessages_AResultWithNoIDPairsWithACallWithNoID(t *testing.T) {
	t.Parallel()
	call := func(id, name string) types.ToolCall {
		return types.ToolCall{ID: id, Name: name, Input: map[string]interface{}{"q": "1"}}
	}
	result := func(id, content string) types.Message {
		return types.Message{Role: "tool", ToolUseID: id, Content: content}
	}
	// A function response is written "name=content", a text part as it is.
	tests := []struct {
		name     string
		messages []types.Message
		want     []string
	}{
		{
			name: "two calls of two tools and their two results",
			messages: []types.Message{
				{Role: "assistant", ToolCalls: []types.ToolCall{call("", "get_weather"), call("", "srv:get_time")}},
				result("", "sunny"), result("", "noon"),
			},
			want: []string{"get_weather=sunny", "srv_get_time=noon"},
		},
		{
			name: "a third result has no call left",
			messages: []types.Message{
				{Role: "assistant", ToolCalls: []types.ToolCall{call("", "get_weather"), call("", "get_time")}},
				result("", "sunny"), result("", "noon"), result("", "extra"),
			},
			want: []string{"get_weather=sunny", "get_time=noon", "Tool result: extra"},
		},
		{
			name: "two calls of one tool",
			messages: []types.Message{
				{Role: "assistant", ToolCalls: []types.ToolCall{call("", "rows"), call("", "rows")}},
				result("", "first"), result("", "second"),
			},
			want: []string{"rows=first", "rows=second"},
		},
		{
			name: "a call with an id is not paired with a result with no id",
			messages: []types.Message{
				{Role: "assistant", ToolCalls: []types.ToolCall{call("call_1", "get_weather")}},
				result("", "stray"), result("call_1", "sunny"),
			},
			want: []string{"Tool result: stray", "get_weather=sunny"},
		},
		{
			name: "a batch with both kinds of call, the result with no id first",
			messages: []types.Message{
				{Role: "assistant", ToolCalls: []types.ToolCall{call("call_1", "get_weather"), call("", "get_time")}},
				result("", "noon"), result("call_1", "sunny"),
			},
			want: []string{"get_time=noon", "get_weather=sunny"},
		},
		{
			name: "a later assistant row ends the pairing with the calls before it",
			messages: []types.Message{
				{Role: "assistant", ToolCalls: []types.ToolCall{call("", "get_weather"), call("", "get_time")}},
				result("", "sunny"),
				{Role: "assistant", Content: "one more thing"},
				result("", "late"),
			},
			want: []string{"get_weather=sunny", "Tool result: late"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			contents := convertMessages(tt.messages, nil)
			var got []string
			for _, c := range contents {
				for _, p := range c.Parts {
					switch {
					case p.FunctionResponse != nil:
						require.Equal(t, "function", c.Role, "a function response sits in a function turn")
						got = append(got, fmt.Sprintf("%s=%v", p.FunctionResponse.Name, p.FunctionResponse.Response["result"]))
					case c.Role == "user" && p.Text != "":
						got = append(got, p.Text)
					}
				}
			}
			assert.Equal(t, tt.want, got, "each result goes back under the call it answers, or as text")
		})
	}
}

// TestClient_AResultWithNoCallUsesTheFunctionsOfItsRequest pins, on both
// paths, that the client hands the functions it declares in a request to the
// message conversion of that same request: an old-style result with no call
// in the history goes back under the declared function name, and a result
// whose id is a made one goes back as text.
func TestClient_AResultWithNoCallUsesTheFunctionsOfItsRequest(t *testing.T) {
	t.Parallel()
	tool := &mockShuttleTool{
		name:        "srv:count",
		description: "Count the rows",
		schema:      &shuttle.JSONSchema{Type: "object", Properties: map[string]*shuttle.JSONSchema{"q": {Type: "string"}}},
	}
	for _, streaming := range []bool{false, true} {
		name := "unary"
		if streaming {
			name = "streaming"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			bodies := make(chan []byte, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				if err != nil {
					t.Errorf("the request body cannot be read: %v", err)
				}
				bodies <- body
				if strings.Contains(r.URL.Path, ":streamGenerateContent") {
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = fmt.Fprint(w, "data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"ok\"}]},\"finishReason\":\"STOP\"}]}\n\n")
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprint(w, `{"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]},"finishReason":"STOP"}]}`)
			}))
			t.Cleanup(server.Close)
			client := NewClient(Config{APIKey: "test-key", Model: "gemini-3-flash-preview"})
			client.httpClient.Transport = &mockTransport{baseURL: server.URL, original: http.DefaultTransport}

			messages := []types.Message{
				{Role: "user", Content: "go"},
				{Role: "tool", ToolUseID: "srv:count", Content: "three"},
				{Role: "tool", ToolUseID: llm.MintedToolCallIDPrefix + "000000000000000000000001", Content: "four"},
			}
			var err error
			if streaming {
				_, err = client.ChatStream(context.Background(), messages, []shuttle.Tool{tool}, nil)
			} else {
				_, err = client.Chat(context.Background(), messages, []shuttle.Tool{tool})
			}
			require.NoError(t, err, "the scripted request succeeds")

			var req GenerateContentRequest
			require.NoError(t, json.Unmarshal(<-bodies, &req), "the request parses")
			require.Len(t, req.Contents, 3, "the user turn and both results are sent")
			require.NotNil(t, req.Contents[1].Parts[0].FunctionResponse, "the old-style result is a function response")
			assert.Equal(t, "srv_count", req.Contents[1].Parts[0].FunctionResponse.Name, "the old-style result goes back under the declared function name")
			assert.Nil(t, req.Contents[2].Parts[0].FunctionResponse, "the result with a made id is no function response")
			assert.Equal(t, "user", req.Contents[2].Role, "the result with a made id is sent in a user turn")
			assert.Equal(t, "Tool result: four", req.Contents[2].Parts[0].Text, "the result with a made id is sent as text, whole")
		})
	}
}

// TestConvertMessages_NoCallIDIsSentToGemini pins that a request carries no
// "id" key on any function call or function response part, whatever id the
// history holds for the call: one the client made, one another provider
// issued (a session that began there), or the tool name of a session stored
// before calls had their own ids. loom never sent an id to
// Gemini; no live call could show that Gemini accepts an id it did not
// issue, and a refusal would fail every later request of the session. The
// assertions read the marshalled request, as the API does.
func TestConvertMessages_NoCallIDIsSentToGemini(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		id       string
		toolName string
	}{
		{name: "an id the client made", id: llm.MintedToolCallIDPrefix + "000000000000000000000001", toolName: "rows"},
		{name: "an Anthropic id", id: "toolu_01A09q90qw90lq917835lq9", toolName: "rows"},
		{name: "an OpenAI id", id: "call_abc123", toolName: "srv:rows"},
		{name: "an old-style name id", id: "rows", toolName: "rows"},
		{name: "an old-style MCP name id", id: "srv:rows", toolName: "srv:rows"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			contents := convertMessages([]types.Message{
				{Role: "user", Content: "go"},
				{Role: "assistant", ToolCalls: []types.ToolCall{
					{ID: tt.id, Name: tt.toolName, Input: map[string]interface{}{"q": "1"}, ThoughtSignature: "sig"},
				}},
				{Role: "tool", ToolUseID: tt.id, Content: "done"},
			}, nil)
			wire, err := json.Marshal(GenerateContentRequest{Contents: contents})
			require.NoError(t, err, "the request marshals")

			parts, err := FunctionPartsOnTheWire(wire)
			require.NoError(t, err, "the request parses")
			require.Len(t, parts, 2, "the request has one function call and one function response: %s", wire)
			wantName := llm.SanitizeToolName(tt.toolName)
			for i, part := range parts {
				assert.NotContains(t, part, "id", "function part %d carries an id key: %s", i, wire)
				assert.Equal(t, wantName, part["name"], "function part %d carries the function name", i)
			}
			if tt.id != wantName {
				assert.NotContains(t, string(wire), tt.id, "the id is nowhere in the request: %s", wire)
			}
			// The exact bytes: what the client sent for this history before
			// calls had their own ids, with the result under the call's name.
			want := fmt.Sprintf(`{"contents":[{"role":"user","parts":[{"text":"go"}]},`+
				`{"role":"model","parts":[{"functionCall":{"name":%q,"args":{"q":"1"}},"thoughtSignature":"sig"}]},`+
				`{"role":"function","parts":[{"functionResponse":{"name":%q,"response":{"result":"done"}}}]}],`+
				`"generationConfig":{}}`, wantName, wantName)
			assert.Equal(t, want, string(wire), "the request bytes do not depend on the call id")
		})
	}
}

// functionParts returns the function call parts and the function response
// parts of a converted conversation, in order.
func functionParts(t *testing.T, contents []Content) (calls []*FunctionCall, responses []*FunctionResponse) {
	t.Helper()
	for _, c := range contents {
		for _, p := range c.Parts {
			if p.FunctionCall != nil {
				require.Equal(t, "model", c.Role, "a function call sits in a model turn")
				calls = append(calls, p.FunctionCall)
			}
			if p.FunctionResponse != nil {
				require.Equal(t, "function", c.Role, "a function response sits in a function turn")
				responses = append(responses, p.FunctionResponse)
			}
		}
	}
	return calls, responses
}

// TestConvertMessages_ToolResultNameIsSanitized pins that a tool result goes
// back under the name the function was declared and called with. The Gemini
// API allows only a-z, A-Z, 0-9, underscores and dashes in a function name, so
// an MCP tool ("server:tool") is declared as "server_tool"; its result must
// carry the same name. The rows are a session stored before tool calls had
// their own ids: the call id and the result's tool_use_id are the tool name.
func TestConvertMessages_ToolResultNameIsSanitized(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		toolName string
		want     string
	}{
		{name: "plain name is sent as it is", toolName: "get_weather", want: "get_weather"},
		{name: "MCP name loses its colon", toolName: "vantage-mcp:execute_sql", want: "vantage-mcp_execute_sql"},
		{name: "every colon is replaced", toolName: "a:b:c", want: "a_b_c"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			contents := convertMessages([]types.Message{
				{Role: "user", Content: "go"},
				{Role: "assistant", ToolCalls: []types.ToolCall{{ID: tt.toolName, Name: tt.toolName, Input: map[string]interface{}{"q": "1"}}}},
				{Role: "tool", ToolUseID: tt.toolName, Content: "done"},
			}, nil)
			calls, responses := functionParts(t, contents)
			require.Len(t, calls, 1, "the conversation has one function call")
			require.Len(t, responses, 1, "the conversation has one function response")
			assert.Equal(t, tt.want, calls[0].Name, "the call carries the declared name")
			assert.Equal(t, tt.want, responses[0].Name, "the result carries the name its call was sent under")
			assert.Equal(t, map[string]interface{}{"result": "done"}, responses[0].Response, "the result content is unchanged")
		})
	}
}
