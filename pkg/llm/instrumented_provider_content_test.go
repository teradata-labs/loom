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
package llm

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	llmtypes "github.com/teradata-labs/loom/pkg/llm/types"
	"github.com/teradata-labs/loom/pkg/observability"
	"github.com/teradata-labs/loom/pkg/shuttle"
	"github.com/teradata-labs/loom/pkg/types"
)

// mockStreamingProvider answers ChatStream with its Chat response.
type mockStreamingProvider struct {
	mockLLMProvider
}

func (m *mockStreamingProvider) ChatStream(ctx context.Context, messages []llmtypes.Message, tools []shuttle.Tool, _ llmtypes.TokenCallback) (*llmtypes.LLMResponse, error) {
	return m.Chat(ctx, messages, tools)
}

// callMode runs one LLM call through Chat or ChatStream.
type callMode struct {
	name string
	call func(p *InstrumentedProvider, msgs []llmtypes.Message) error
}

var callModes = []callMode{
	{"Chat", func(p *InstrumentedProvider, msgs []llmtypes.Message) error {
		_, err := p.Chat(context.Background(), msgs, nil)
		return err
	}},
	{"ChatStream", func(p *InstrumentedProvider, msgs []llmtypes.Message) error {
		_, err := p.ChatStream(context.Background(), msgs, nil, func(string) {})
		return err
	}},
}

// runCall makes one call with resp as the model's answer and returns its span.
func runCall(t *testing.T, mode callMode, resp *llmtypes.LLMResponse, msgs []llmtypes.Message) *observability.Span {
	t.Helper()
	provider := &mockStreamingProvider{mockLLMProvider{name: "p", model: "m", response: resp}}
	tracer := newMockTracer()
	require.NoError(t, mode.call(NewInstrumentedProvider(provider, tracer), msgs))
	require.Len(t, tracer.spans, 1)
	return tracer.spans[0]
}

func TestInstrumentedProvider_ToolTurnContent(t *testing.T) {
	for _, mode := range callModes {
		t.Run(mode.name, func(t *testing.T) {
			// The call that makes the tool call: its calls are the output.
			question := []llmtypes.Message{
				{Role: "system", Content: "Answer with tools."},
				{Role: "user", Content: "How many rows?"},
			}
			callResp := &llmtypes.LLMResponse{
				Content: "Checking.",
				ToolCalls: []llmtypes.ToolCall{
					{ID: "toolu_1", Name: "query_db", Input: map[string]interface{}{"sql": "select count(*) from t"}},
				},
			}
			span := runCall(t, mode, callResp, question)
			assert.Equal(t, "How many rows?", span.Attributes["input.value"])
			assert.Equal(t, "Checking.\nquery_db({\"sql\":\"select count(*) from t\"})", span.Attributes["output.value"])

			// The follow-up call: the tool result is its input, not the
			// user's question again.
			followUp := append(question,
				llmtypes.Message{Role: "assistant", Content: "Checking.", ToolCalls: callResp.ToolCalls},
				llmtypes.Message{Role: "tool", Content: "[{\"count\":42}]", ToolUseID: "toolu_1"},
			)
			span = runCall(t, mode, &llmtypes.LLMResponse{Content: "42 rows."}, followUp)
			assert.Equal(t, "tool: [{\"count\":42}]", span.Attributes["input.value"])
			assert.Equal(t, "How many rows?", span.Attributes["message.preview"])
			assert.Equal(t, "42 rows.", span.Attributes["response.preview"])
			_, hasOutput := span.Attributes["output.value"]
			assert.False(t, hasOutput, "a text-only response sets no output.value; it is derived from response.preview")
		})
	}
}

func TestInstrumentedProvider_InputValueShapes(t *testing.T) {
	tests := []struct {
		name string
		msgs []llmtypes.Message
		want string
	}{
		{
			name: "lone user message is plain text",
			msgs: []llmtypes.Message{{Role: "user", Content: "hello"}},
			want: "hello",
		},
		{
			name: "several new messages are role-prefixed lines",
			msgs: []llmtypes.Message{
				{Role: "user", Content: "q"},
				{Role: "assistant", Content: "a"},
				{Role: "user", Content: "first"},
				{Role: "user", Content: "second"},
			},
			want: "user: first\nuser: second",
		},
		{
			name: "multi-modal user message uses its text blocks",
			msgs: []llmtypes.Message{{Role: "user", ContentBlocks: []types.ContentBlock{
				{Type: "text", Text: "look at"}, {Type: "image"}, {Type: "text", Text: "this"},
			}}},
			want: "look at this",
		},
		{
			name: "no new messages after the last assistant is explicitly empty",
			msgs: []llmtypes.Message{
				{Role: "user", Content: "stale question"},
				{Role: "assistant", Content: "answer"},
			},
			want: "",
		},
		{
			name: "leading system messages of a session are not input",
			msgs: []llmtypes.Message{
				{Role: "system", Content: "system prompt"},
				{Role: "system", Content: "session context"},
				{Role: "user", Content: "first question"},
			},
			want: "first question",
		},
		{
			name: "system messages after the user message are not input either",
			msgs: []llmtypes.Message{
				{Role: "system", Content: "system prompt"},
				{Role: "user", Content: "q"},
				{Role: "system", Content: "recalled memory"},
			},
			want: "q",
		},
		{
			name: "only system messages after the last assistant is empty",
			msgs: []llmtypes.Message{
				{Role: "user", Content: "q"},
				{Role: "assistant", Content: "a"},
				{Role: "system", Content: "pressure relief note"},
			},
			want: "",
		},
	}
	for _, mode := range callModes {
		for _, tt := range tests {
			t.Run(mode.name+"/"+tt.name, func(t *testing.T) {
				span := runCall(t, mode, &llmtypes.LLMResponse{Content: "ok"}, tt.msgs)
				got, ok := span.Attributes["input.value"]
				require.True(t, ok, "input.value is always set on a recorded span")
				assert.Equal(t, tt.want, got)
				assert.NotContains(t, got, "system prompt")
			})
		}
	}
}

func TestInstrumentedProvider_ToolCallArgumentsAreRedacted(t *testing.T) {
	for _, mode := range callModes {
		t.Run(mode.name, func(t *testing.T) {
			resp := &llmtypes.LLMResponse{ToolCalls: []llmtypes.ToolCall{
				{Name: "connect", Input: map[string]interface{}{"user": "dbc", "password": "x"}},
			}}
			span := runCall(t, mode, resp, []llmtypes.Message{{Role: "user", Content: "connect"}})
			out, _ := span.Attributes["output.value"].(string)
			assert.Contains(t, out, `connect({"password":"[REDACTED]","user":"dbc"})`)
			assert.NotContains(t, out, `"password":"x"`)
		})
	}
}

func TestInstrumentedProvider_ToolResultInInputIsRedacted(t *testing.T) {
	msgs := []llmtypes.Message{
		{Role: "user", Content: "q"},
		{Role: "assistant", ToolCalls: []llmtypes.ToolCall{{ID: "c1", Name: "env"}}},
		{Role: "tool", Content: `{"api_key":"sk-abcdefghijklmnopqrstuvwxyz012345","region":"us"}`, ToolUseID: "c1"},
	}
	span := runCall(t, callModes[0], &llmtypes.LLMResponse{Content: "done"}, msgs)
	in, _ := span.Attributes["input.value"].(string)
	assert.Contains(t, in, "us")
	assert.NotContains(t, in, "sk-abcdefghijklmnopqrstuvwxyz012345")
	assert.Contains(t, in, observability.RedactedValue)
}

func TestInstrumentedProvider_OutputValueIsBounded(t *testing.T) {
	resp := &llmtypes.LLMResponse{ToolCalls: []llmtypes.ToolCall{
		{Name: "write", Input: map[string]interface{}{"text": strings.Repeat("a", 1000)}},
	}}
	span := runCall(t, callModes[0], resp, []llmtypes.Message{{Role: "user", Content: "w"}})
	out, _ := span.Attributes["output.value"].(string)
	assert.Equal(t, observability.DefaultMaxContentLength+1, len([]rune(out)), "200 content runes plus the truncation marker")
	assert.True(t, strings.HasSuffix(out, "…"))
}

func TestInstrumentedProvider_UnserializableToolArgumentsOmitOutput(t *testing.T) {
	for _, mode := range callModes {
		t.Run(mode.name, func(t *testing.T) {
			resp := &llmtypes.LLMResponse{Content: "calling", ToolCalls: []llmtypes.ToolCall{
				{Name: "bad_tool", Input: map[string]interface{}{"ch": make(chan int), "secret_note": "hunter2"}},
			}}
			span := runCall(t, mode, resp, []llmtypes.Message{{Role: "user", Content: "go"}})
			_, hasOutput := span.Attributes["output.value"]
			assert.False(t, hasOutput, "no Go-formatted fallback for arguments that are not JSON")

			var omitted *observability.Event
			for i := range span.Events {
				if span.Events[i].Name == eventPreviewOmitted {
					omitted = &span.Events[i]
				}
			}
			require.NotNil(t, omitted, "the omission is reported")
			assert.Equal(t, "output.value", omitted.Attributes["attribute"])
			assert.Equal(t, "bad_tool", omitted.Attributes["tool_name"])
			for _, v := range omitted.Attributes {
				assert.NotContains(t, v, "hunter2", "the report carries no raw content")
			}
		})
	}
}

// TestInstrumentedProvider_NoPreviewWorkForNoOpTracer counts preview builds:
// a NoOp span is never exported, so no preview may be built for it.
func TestInstrumentedProvider_NoPreviewWorkForNoOpTracer(t *testing.T) {
	builds := 0
	original := redactPreview
	redactPreview = func(s string) string {
		builds++
		return original(s)
	}
	t.Cleanup(func() { redactPreview = original })

	msgs := []llmtypes.Message{
		{Role: "user", Content: "q"},
		{Role: "assistant", ToolCalls: []llmtypes.ToolCall{{ID: "c1", Name: "t"}}},
		{Role: "tool", Content: "result", ToolUseID: "c1"},
	}
	resp := &llmtypes.LLMResponse{Content: "text", ToolCalls: []llmtypes.ToolCall{
		{Name: "t", Input: map[string]interface{}{"a": 1}},
	}}
	for _, mode := range callModes {
		provider := &mockStreamingProvider{mockLLMProvider{name: "p", model: "m", response: resp}}
		require.NoError(t, mode.call(NewInstrumentedProvider(provider, observability.NewNoOpTracer()), msgs))
	}
	assert.Zero(t, builds, "no preview is built for a span that is not recorded")

	// The same calls on a recording tracer do build previews, so the count
	// above is not zero by accident.
	for _, mode := range callModes {
		runCall(t, mode, resp, msgs)
	}
	assert.Positive(t, builds)
}
