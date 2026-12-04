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
package agent_test

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/teradata-labs/loom/pkg/agent"
	"github.com/teradata-labs/loom/pkg/builder"
	llmtypes "github.com/teradata-labs/loom/pkg/llm/types"
	"github.com/teradata-labs/loom/pkg/observability"
	"github.com/teradata-labs/loom/pkg/shuttle"
)

// TestToolCredentialsAreRedactedOnExport drives an agent through a turn with
// tool calls and inspects the spans it records: credentials in tool
// arguments, tool results and the LLM's tool calls are redacted on the spans
// and again on export, and what is not a credential stays readable.
func TestToolCredentialsAreRedactedOnExport(t *testing.T) {
	const (
		bearer         = "planted123bearer456token"
		tavily         = "tvly-planted0123456789abcdef"
		cookie         = "sid=planted789cookie"
		boundarySecret = "hunter2boundarysecret987654"
	)
	// Pushes the password across the 200-rune preview boundary, so the test
	// shows redaction runs before truncation.
	padding := strings.Repeat("x", 168)
	tracer := observability.NewMockTracer()
	llmProvider := &mockLLMProvider{
		name:  "test-llm",
		model: "test-model",
		responses: []agent.LLMResponse{
			{StopReason: "tool_use", ToolCalls: []llmtypes.ToolCall{
				{ID: "call_http", Name: "http_request", Input: map[string]interface{}{
					"url":     "https://api.example.com/v1/items",
					"headers": map[string]interface{}{"Authorization": "Bearer " + bearer, "Accept": "application/json"},
				}},
				{ID: "call_search", Name: "web_search", Input: map[string]interface{}{
					"a_pad": padding, "password": boundarySecret, "query": "AI conferences", "api_key": tavily,
				}},
			}},
			// A call of its own, so its name(args) line is inside the bounded
			// output.value of the llm.completion that makes it.
			{StopReason: "tool_use", ToolCalls: []llmtypes.ToolCall{
				{ID: "call_db", Name: "query_db", Input: map[string]interface{}{"password": "x", "sql": "select 1"}},
			}},
			{Content: "done", StopReason: "end_turn"},
		},
	}
	httpTool := &shuttle.MockTool{MockName: "http_request", MockBackend: "test",
		MockExecute: func(context.Context, map[string]interface{}) (*shuttle.Result, error) {
			return &shuttle.Result{Success: true, Data: map[string]interface{}{
				"status_code": 200,
				"headers":     map[string][]string{"Set-Cookie": {cookie + "; Path=/"}, "Content-Type": {"application/json"}},
				"body":        `{"items":[]}`,
			}}, nil
		}}
	searchTool := &shuttle.MockTool{MockName: "web_search", MockBackend: "test",
		MockExecute: func(context.Context, map[string]interface{}) (*shuttle.Result, error) {
			return &shuttle.Result{Success: true, Data: "no results"}, nil
		}}
	dbTool := &shuttle.MockTool{MockName: "query_db", MockBackend: "test",
		MockExecute: func(context.Context, map[string]interface{}) (*shuttle.Result, error) {
			return &shuttle.Result{Success: true, Data: []map[string]interface{}{{"1": 1}}}, nil
		}}

	cfg := agent.DefaultConfig()
	cfg.Name = "credential-agent"
	cfg.PatternConfig = agent.DefaultPatternConfig()
	cfg.PatternConfig.UseLLMClassifier = false
	ag := builder.NewInstrumentedAgent(&mockBackend{}, llmProvider, tracer, agent.WithConfig(cfg))
	ag.RegisterTool(httpTool)
	ag.RegisterTool(searchTool)
	ag.RegisterTool(dbTool)

	_, err := ag.Chat(context.Background(), "credential-session", "fetch the items and search")
	require.NoError(t, err)

	spans := tracer.GetSpans()
	require.NotEmpty(t, spans)
	dump := func(s *observability.Span) string {
		return fmt.Sprintf("%v %v %v", s.Attributes, s.Events, s.Status)
	}
	secrets := []string{bearer, tavily, cookie, boundarySecret, boundarySecret[:6]}

	// Previews are redacted before truncation when set on the span: neither
	// full secrets nor boundary-crossing prefixes are recorded.
	var raw strings.Builder
	for _, s := range spans {
		raw.WriteString(dump(s))
	}
	require.Contains(t, raw.String(), observability.RedactedValue, "redacted marker must be recorded on spans")
	for _, secret := range secrets {
		assert.NotContains(t, raw.String(), secret, "recorded span leaked %q", secret)
	}

	// And again on export, as looms serve configures OTLP export.
	export := observability.PrivacyConfig{RedactCredentials: true, RedactPII: true}
	for _, s := range spans {
		out := dump(observability.RedactSpan(s, export))
		for _, secret := range secrets {
			assert.NotContains(t, out, secret, "span %s exports %q", s.Name, secret)
		}
	}

	// "password":"x" is redacted on the tool span's input.value and on the
	// name(args) line of the llm.completion that made the call.
	var dbSpan *observability.Span
	for _, s := range tracer.GetSpansByName("agent.tool_execution") {
		if s.Attributes[observability.AttrToolName] == "query_db" {
			dbSpan = s
		}
	}
	require.NotNil(t, dbSpan, "query_db has a tool span")
	exported := observability.RedactSpan(dbSpan, export)
	assert.Equal(t, `{"password":"[REDACTED]","sql":"select 1"}`, exported.Attributes["input.value"])
	assert.Equal(t, "application/json", exported.Attributes["input.mime_type"])
	assert.Equal(t, `[{"1":1}]`, exported.Attributes["output.value"])
	assert.Equal(t, "execute_tool", exported.Attributes["gen_ai.operation.name"])
	assert.Equal(t, "call_db", exported.Attributes["gen_ai.tool.call.id"])
	assert.Equal(t, true, exported.Attributes["success"])
	assert.IsType(t, int64(0), exported.Attributes["execution_time_ms"])

	var callLine string
	for _, s := range tracer.GetSpansByName(observability.SpanLLMCompletion) {
		out, _ := observability.RedactSpan(s, export).Attributes["output.value"].(string)
		for _, line := range strings.Split(out, "\n") {
			if strings.HasPrefix(line, "query_db(") {
				callLine = line
			}
		}
	}
	require.NotEmpty(t, callLine, "the llm.completion that called query_db shows the call in output.value")
	assert.Contains(t, callLine, `"password":"[REDACTED]"`)
	assert.NotContains(t, callLine, `"password":"x"`)

	// What is not a credential stays readable.
	for _, s := range tracer.GetSpansByName("agent.tool_execution") {
		if s.Attributes[observability.AttrToolName] != "http_request" {
			continue
		}
		in := fmt.Sprint(observability.RedactSpan(s, export).Attributes["input.value"])
		assert.Contains(t, in, `"url":"https://api.example.com/v1/items"`)
		assert.Contains(t, in, `"Accept":"application/json"`)
		assert.Contains(t, in, observability.RedactedValue)
	}
}
