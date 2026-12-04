// Copyright 2026 Teradata

package gemini

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/teradata-labs/loom/pkg/llm"
	"github.com/teradata-labs/loom/pkg/types"
)

// mintedID is the form of an id the client makes when the API gives none.
var mintedID = regexp.MustCompile(`^loomcall_[0-9a-f]{24}$`)

// minted stands in a table for "an id the client made": the exact value is
// random, so the test checks its form.
const minted = "<minted>"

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
// tool in one response get different ids, on both paths: the id the API
// issued when it issued a usable one, and a minted id otherwise. The id is
// never the tool name. On the streaming path the progress event of a call
// carries the id of that call.
func TestToolCallIDs_EachCallOfAResponseHasItsOwnID(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		parts []string
		want  []string
	}{
		{
			name: "the API gives no id",
			parts: []string{
				`{"functionCall":{"name":"files","args":{"path":"a"}}}`,
				`{"functionCall":{"name":"files","args":{"path":"b"}}}`,
			},
			want: []string{minted, minted},
		},
		{
			name: "the API gives an id for each call",
			parts: []string{
				`{"functionCall":{"id":"fc-1","name":"files","args":{"path":"a"}}}`,
				`{"functionCall":{"id":"fc-2","name":"files","args":{"path":"b"}}}`,
			},
			want: []string{"fc-1", "fc-2"},
		},
		{
			name: "the API gives an id for one call only",
			parts: []string{
				`{"functionCall":{"id":"fc-1","name":"files","args":{"path":"a"}}}`,
				`{"functionCall":{"name":"files","args":{"path":"b"}}}`,
			},
			want: []string{"fc-1", minted},
		},
		{
			name: "the API gives an empty id",
			parts: []string{
				`{"functionCall":{"id":"","name":"files","args":{"path":"a"}}}`,
				`{"functionCall":{"id":"","name":"files","args":{"path":"b"}}}`,
			},
			want: []string{minted, minted},
		},
		{
			name: "the API repeats an id in one response",
			parts: []string{
				`{"functionCall":{"id":"fc-1","name":"files","args":{"path":"a"}}}`,
				`{"functionCall":{"id":"fc-1","name":"files","args":{"path":"b"}}}`,
			},
			want: []string{"fc-1", minted},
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
				require.Len(t, resp.ToolCalls, len(tt.want), "every function call part is a tool call")

				seen := make(map[string]bool)
				for i, tc := range resp.ToolCalls {
					assert.Equal(t, "files", tc.Name, "call %d keeps its tool name", i)
					assert.NotEqual(t, tc.Name, tc.ID, "call %d: the id is not the tool name", i)
					assert.False(t, seen[tc.ID], "call %d: id %q is already the id of an earlier call", i, tc.ID)
					seen[tc.ID] = true
					if tt.want[i] == minted {
						assert.Regexp(t, mintedID, tc.ID, "call %d: the client makes the id", i)
						assert.True(t, llm.IsMintedToolCallID(tc.ID), "call %d: a made id is recognized as one", i)
					} else {
						assert.Equal(t, tt.want[i], tc.ID, "call %d: the id the API issued is kept", i)
					}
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

// TestToolCallIDs_DifferAcrossResponses pins that an id the client makes does
// not come back in a later response. A turn holds many responses, and the
// agent keys a turn's results by this id. The ids have no counter: a client
// in another process that resumes the session makes ids the same way.
func TestToolCallIDs_DifferAcrossResponses(t *testing.T) {
	t.Parallel()
	parts := []string{`{"functionCall":{"name":"files","args":{"path":"a"}}}`}
	seen := make(map[string]bool)
	// Two clients stand for two processes; each answers on both paths, twice.
	for c := 0; c < 2; c++ {
		client := newScriptedClient(t, parts)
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
}

// wirePart is what one function call or function response sends.
type wirePart struct {
	Kind string // "call" or "response"
	ID   string
	Name string
}

// TestConvertMessages_ToolResultsGoUnderTheirFunctionName pins the round
// trip. A tool result is sent under the name of the function its call named,
// found by the tool use id, and sanitized as the call is. An id the API
// issued goes back on the call and on its result. An id the client made, and
// the id of a session stored before this change (the tool name), are not sent.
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
		wantIDs  int // "id" keys in the request JSON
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
			name: "API ids go back on the call and on its result",
			messages: []types.Message{
				{Role: "assistant", ToolCalls: []types.ToolCall{call("fc-1", "rows"), call("fc-2", "srv:rows")}},
				result("fc-2"), result("fc-1"),
			},
			want: []wirePart{
				{Kind: "call", ID: "fc-1", Name: "rows"}, {Kind: "call", ID: "fc-2", Name: "srv_rows"},
				{Kind: "response", ID: "fc-2", Name: "srv_rows"}, {Kind: "response", ID: "fc-1", Name: "rows"},
			},
			wantIDs: 4,
		},
		{
			name: "an API id that a later turn uses again names the nearest call before the result",
			messages: []types.Message{
				{Role: "assistant", ToolCalls: []types.ToolCall{call("fc-1", "rows")}},
				result("fc-1"),
				{Role: "assistant", ToolCalls: []types.ToolCall{call("fc-1", "count")}},
				result("fc-1"),
			},
			want: []wirePart{
				{Kind: "call", ID: "fc-1", Name: "rows"}, {Kind: "response", ID: "fc-1", Name: "rows"},
				{Kind: "call", ID: "fc-1", Name: "count"}, {Kind: "response", ID: "fc-1", Name: "count"},
			},
			wantIDs: 4,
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
		{
			name: "no call with the id is in the history: the id stands for the name",
			messages: []types.Message{
				result("rows"), result("srv:count"),
			},
			want: []wirePart{
				{Kind: "response", Name: "rows"}, {Kind: "response", Name: "srv_count"},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			contents := convertMessages(tt.messages)

			var got []wirePart
			for _, c := range contents {
				for _, p := range c.Parts {
					if p.FunctionCall != nil {
						got = append(got, wirePart{Kind: "call", ID: p.FunctionCall.ID, Name: p.FunctionCall.Name})
					}
					if p.FunctionResponse != nil {
						got = append(got, wirePart{Kind: "response", ID: p.FunctionResponse.ID, Name: p.FunctionResponse.Name})
					}
				}
			}
			assert.Equal(t, tt.want, got, "each call and each result carries its function name and its API id")

			wire, err := json.Marshal(GenerateContentRequest{Contents: contents})
			require.NoError(t, err, "the request marshals")
			assert.NotContains(t, string(wire), llm.MintedToolCallIDPrefix, "an id the client made is not sent")
			assert.Equal(t, tt.wantIDs, strings.Count(string(wire), `"id":`), "only API ids are sent: %s", wire)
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
			})
			calls, responses := functionParts(t, contents)
			require.Len(t, calls, 1, "the conversation has one function call")
			require.Len(t, responses, 1, "the conversation has one function response")
			assert.Equal(t, tt.want, calls[0].Name, "the call carries the declared name")
			assert.Equal(t, tt.want, responses[0].Name, "the result carries the name its call was sent under")
			assert.Equal(t, map[string]interface{}{"result": "done"}, responses[0].Response, "the result content is unchanged")
		})
	}
}
