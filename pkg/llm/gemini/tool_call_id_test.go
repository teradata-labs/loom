// Copyright 2026 Teradata

package gemini

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/teradata-labs/loom/pkg/types"
)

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
