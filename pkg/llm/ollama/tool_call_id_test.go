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

package ollama

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"regexp"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/teradata-labs/loom/pkg/llm"
	"github.com/teradata-labs/loom/pkg/types"
)

// mintedID is the form of an id the client makes when Ollama gives none.
var mintedID = regexp.MustCompile(`^loomcall_[0-9a-f]{24}$`)

// minted stands in a table for "an id the client made": the exact value is
// random, so the test checks its form.
const minted = "<minted>"

// TestToolCallIDs_ACallWithNoIDGetsOne pins that every tool call leaves the
// client with a non-empty id of its own. Ollama before v0.12.10 returns tool
// calls with no id; the client then makes one, so that the agent can tell two
// calls apart. An id Ollama issued is kept. The progress event of a call
// carries the id of that call.
func TestToolCallIDs_ACallWithNoIDGetsOne(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		lines []string
		want  []string
	}{
		{
			name: "Ollama gives no id",
			lines: []string{
				`{"model":"llama3.1","message":{"role":"assistant","tool_calls":[{"function":{"name":"files","arguments":{"path":"a"}}},{"function":{"name":"files","arguments":{"path":"b"}}}]}}`,
			},
			want: []string{minted, minted},
		},
		{
			name: "Ollama gives an id for each call",
			lines: []string{
				`{"model":"llama3.1","message":{"role":"assistant","tool_calls":[{"id":"call_1","function":{"name":"files","arguments":{"path":"a"}}},{"id":"call_2","function":{"name":"files","arguments":{"path":"b"}}}]}}`,
			},
			want: []string{"call_1", "call_2"},
		},
		{
			name: "Ollama gives an id for one call only, in two chunks",
			lines: []string{
				`{"model":"llama3.1","message":{"role":"assistant","tool_calls":[{"id":"call_1","function":{"name":"files","arguments":{"path":"a"}}}]}}`,
				`{"model":"llama3.1","message":{"role":"assistant","tool_calls":[{"id":"","function":{"name":"files","arguments":{"path":"b"}}}]}}`,
			},
			want: []string{"call_1", minted},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/x-ndjson")
				for _, line := range tt.lines {
					_, _ = w.Write([]byte(line + "\n"))
				}
				_, _ = w.Write([]byte(`{"model":"llama3.1","message":{"role":"assistant","content":""},"done":true,"prompt_eval_count":10,"eval_count":5}` + "\n"))
			}))
			t.Cleanup(server.Close)
			client := NewClient(Config{Endpoint: server.URL, Model: "llama3.1"})

			var progress []types.ToolInputProgress
			ctx := types.WithToolInputProgress(context.Background(), func(p types.ToolInputProgress) { progress = append(progress, p) })
			resp, err := client.ChatStream(ctx, []types.Message{{Role: "user", Content: "go"}}, nil, nil)
			require.NoError(t, err, "the scripted request succeeds")
			require.Len(t, resp.ToolCalls, len(tt.want), "every tool call of the response is returned")
			require.Len(t, progress, len(tt.want), "each call reports its input progress once")

			seen := make(map[string]bool)
			for i, tc := range resp.ToolCalls {
				assert.Equal(t, "files", tc.Name, "call %d keeps its tool name", i)
				assert.False(t, seen[tc.ID], "call %d: id %q is already the id of an earlier call", i, tc.ID)
				seen[tc.ID] = true
				if tt.want[i] == minted {
					assert.Regexp(t, mintedID, tc.ID, "call %d: the client makes the id", i)
				} else {
					assert.Equal(t, tt.want[i], tc.ID, "call %d: the id Ollama issued is kept", i)
				}
				assert.Equal(t, tc.ID, progress[i].ToolCallID, "progress event %d carries the id of its call", i)
			}
		})
	}
}

// TestConvertMessages_AMadeIDIsNotSent pins the request side. An id the
// client made is not sent to Ollama, on the call or on its result: Ollama did
// not issue it. The result still names its tool, found by the id. An id
// Ollama issued goes back on both, as before.
func TestConvertMessages_AMadeIDIsNotSent(t *testing.T) {
	t.Parallel()
	const m1, m2 = llm.MintedToolCallIDPrefix + "000000000000000000000001", llm.MintedToolCallIDPrefix + "000000000000000000000002"
	type wire struct {
		Role, CallID, ToolName, ToolCallID string
	}
	tests := []struct {
		name     string
		messages []types.Message
		want     []wire
	}{
		{
			name: "made ids, results out of call order",
			messages: []types.Message{
				{Role: "assistant", ToolCalls: []types.ToolCall{
					{ID: m1, Name: "srv:files", Input: map[string]interface{}{"path": "a"}},
					{ID: m2, Name: "count", Input: map[string]interface{}{}},
				}},
				{Role: "tool", ToolUseID: m2, Content: "2"},
				{Role: "tool", ToolUseID: m1, Content: "a"},
			},
			want: []wire{
				{Role: "assistant", CallID: ""}, {Role: "assistant", CallID: ""},
				{Role: "tool", ToolName: "count"},
				{Role: "tool", ToolName: "srv_files"},
			},
		},
		{
			name: "ids Ollama issued",
			messages: []types.Message{
				{Role: "assistant", ToolCalls: []types.ToolCall{
					{ID: "call_1", Name: "files", Input: map[string]interface{}{"path": "a"}},
				}},
				{Role: "tool", ToolUseID: "call_1", Content: "a"},
			},
			want: []wire{
				{Role: "assistant", CallID: "call_1"},
				{Role: "tool", ToolName: "files", ToolCallID: "call_1"},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			client := NewClient(Config{Model: "llama3.1"})
			converted := client.convertMessages(tt.messages, true)

			var got []wire
			for _, m := range converted {
				switch m.Role {
				case "assistant":
					for _, tc := range m.ToolCalls {
						got = append(got, wire{Role: "assistant", CallID: tc.ID})
					}
				case "tool":
					got = append(got, wire{Role: "tool", ToolName: m.ToolName, ToolCallID: m.ToolCallID})
				}
			}
			assert.Equal(t, tt.want, got, "each call and each result carries only an id Ollama issued")

			body, err := json.Marshal(converted)
			require.NoError(t, err, "the messages marshal")
			assert.NotContains(t, string(body), llm.MintedToolCallIDPrefix, "an id the client made is not sent")
		})
	}
}
