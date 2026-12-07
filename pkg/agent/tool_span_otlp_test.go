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
	"compress/gzip"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/proto"

	"github.com/teradata-labs/loom/pkg/agent"
	"github.com/teradata-labs/loom/pkg/builder"
	llmtypes "github.com/teradata-labs/loom/pkg/llm/types"
	"github.com/teradata-labs/loom/pkg/observability"
	"github.com/teradata-labs/loom/pkg/shuttle"
)

// otlpSpans starts an OTLP/HTTP receiver and returns its URL and a function
// that returns every span it has decoded so far.
func otlpSpans(t *testing.T) (string, func() []*tracepb.Span) {
	t.Helper()
	var mu sync.Mutex
	var spans []*tracepb.Span
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var reader io.Reader = r.Body
		if r.Header.Get("Content-Encoding") == "gzip" {
			gz, err := gzip.NewReader(r.Body)
			if err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			defer func() { _ = gz.Close() }()
			reader = gz
		}
		body, err := io.ReadAll(reader)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		var payload coltracepb.ExportTraceServiceRequest
		if err := proto.Unmarshal(body, &payload); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		mu.Lock()
		for _, rs := range payload.GetResourceSpans() {
			for _, ss := range rs.GetScopeSpans() {
				spans = append(spans, ss.GetSpans()...)
			}
		}
		mu.Unlock()
		w.Header().Set("Content-Type", "application/x-protobuf")
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)
	return srv.URL + "/v1/traces", func() []*tracepb.Span {
		mu.Lock()
		defer mu.Unlock()
		return append([]*tracepb.Span(nil), spans...)
	}
}

// otlpAttrs indexes a decoded span's attributes by key.
func otlpAttrs(s *tracepb.Span) map[string]*commonpb.AnyValue {
	m := make(map[string]*commonpb.AnyValue, len(s.GetAttributes()))
	for _, kv := range s.GetAttributes() {
		m[kv.GetKey()] = kv.GetValue()
	}
	return m
}

// TestLLMAndToolSpanContentOverOTLP drives an agent turn with a successful
// tool call, a structured tool failure and a Go error through the OTLP
// exporter, decodes what a receiver gets, and checks each LLM and tool span's
// content and outcome attributes.
func TestLLMAndToolSpanContentOverOTLP(t *testing.T) {
	for _, k := range []string{"OTEL_EXPORTER_OTLP_TRACES_HEADERS", "OTEL_EXPORTER_OTLP_HEADERS", "LOOM_OTLP_HEADERS"} {
		t.Setenv(k, "")
	}
	endpoint, received := otlpSpans(t)
	tracer, err := observability.NewAutoSelectTracer(&observability.AutoSelectConfig{
		Mode:         observability.TracerModeOTel,
		OTLPEndpoint: endpoint,
		OTLPInsecure: true,
		ServiceName:  "loom-645-test",
		// As looms serve configures OTLP export.
		Privacy: &observability.PrivacyConfig{RedactCredentials: true, RedactPII: true},
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = tracer.Flush(context.Background()) })

	const (
		plantedArg    = "argsecret123"
		plantedResult = "ghp_plantedresulttoken0123456789abcdefABCD"
		plantedError  = "errsecret456"
	)
	llmProvider := &mockLLMProvider{
		name:  "test-llm",
		model: "test-model",
		responses: []agent.LLMResponse{
			{Content: "Running.", StopReason: "tool_use", ToolCalls: []llmtypes.ToolCall{
				{ID: "call_ok", Name: "query_db", Input: map[string]interface{}{"sql": "select 1", "password": plantedArg}},
				{ID: "call_fail", Name: "deploy", Input: map[string]interface{}{"env": "staging"}},
				{ID: "call_err", Name: "fetch", Input: map[string]interface{}{"url": "https://example.com"}},
			}},
			{Content: "All done.", StopReason: "end_turn"},
		},
	}
	tools := []*shuttle.MockTool{
		{MockName: "query_db", MockBackend: "test", MockExecute: func(context.Context, map[string]interface{}) (*shuttle.Result, error) {
			return &shuttle.Result{Success: true, Data: map[string]interface{}{"rows": 1, "token": plantedResult}}, nil
		}},
		{MockName: "deploy", MockBackend: "test", MockExecute: func(context.Context, map[string]interface{}) (*shuttle.Result, error) {
			return &shuttle.Result{Success: false, Error: &shuttle.Error{Code: "forbidden", Message: "denied: password=" + plantedError}}, nil
		}},
		{MockName: "fetch", MockBackend: "test", MockExecute: func(context.Context, map[string]interface{}) (*shuttle.Result, error) {
			return nil, errors.New("dial failed: token=" + plantedError)
		}},
	}

	cfg := agent.DefaultConfig()
	cfg.Name = "otlp-content-agent"
	cfg.PatternConfig = agent.DefaultPatternConfig()
	cfg.PatternConfig.UseLLMClassifier = false
	ag := builder.NewInstrumentedAgent(&mockBackend{}, llmProvider, tracer, agent.WithConfig(cfg))
	for _, tool := range tools {
		ag.RegisterTool(tool)
	}
	_, err = ag.Chat(context.Background(), "otlp-content-session", "How many rows? Then deploy and fetch.")
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	require.NoError(t, tracer.Flush(ctx))

	var llmSpans []*tracepb.Span
	toolSpans := map[string]map[string]*commonpb.AnyValue{}
	var raw strings.Builder
	for _, s := range received() {
		raw.WriteString(s.String())
		attrs := otlpAttrs(s)
		switch s.GetName() {
		case observability.SpanLLMCompletion:
			llmSpans = append(llmSpans, s)
		case "agent.tool_execution":
			toolSpans[attrs["tool.name"].GetStringValue()] = attrs
		}
	}
	for _, secret := range []string{plantedArg, plantedResult, plantedError} {
		assert.NotContains(t, raw.String(), secret, "planted credential %q reached the receiver", secret)
	}

	// LLM spans: the call span shows its calls as output; the follow-up span
	// shows the tool results as its input, not the user's question.
	require.Len(t, llmSpans, 2, "one llm.completion per model call")
	call, followUp := otlpAttrs(llmSpans[0]), otlpAttrs(llmSpans[1])
	if strings.Contains(call["input.value"].GetStringValue(), "tool:") {
		call, followUp = followUp, call
	}
	// The agent prefixes the user message with the time it was received.
	assert.True(t, strings.HasSuffix(call["input.value"].GetStringValue(), "How many rows? Then deploy and fetch."),
		"got %q", call["input.value"].GetStringValue())
	out := call["output.value"].GetStringValue()
	assert.True(t, strings.HasPrefix(out, "Running.\nquery_db({"), "got %q", out)
	assert.Contains(t, out, `"password":"[REDACTED]"`)
	in := followUp["input.value"].GetStringValue()
	assert.True(t, strings.HasPrefix(in, "tool: "), "follow-up input is the tool results, got %q", in)
	assert.NotContains(t, in, "How many rows?")
	assert.Equal(t, "All done.", followUp["output.value"].GetStringValue(), "a text response's output derives from response.preview")

	// Tool spans: content, GenAI identity and typed outcome on each path.
	tests := []struct {
		tool, callID, wantOutputPrefix string
		wantSuccess                    bool
	}{
		{"query_db", "call_ok", `{"rows":1,"token":"[REDACTED]"}`, true},
		{"deploy", "call_fail", "error: forbidden: denied: password=[REDACTED]", false},
		{"fetch", "call_err", "error: ", false},
	}
	for _, tt := range tests {
		t.Run(tt.tool, func(t *testing.T) {
			attrs, ok := toolSpans[tt.tool]
			require.True(t, ok, "tool span for %s was exported", tt.tool)
			assert.Equal(t, "execute_tool", attrs["gen_ai.operation.name"].GetStringValue())
			assert.Equal(t, tt.callID, attrs["gen_ai.tool.call.id"].GetStringValue())
			assert.Equal(t, tt.tool, attrs["gen_ai.tool.name"].GetStringValue())
			assert.True(t, strings.HasPrefix(attrs["output.value"].GetStringValue(), tt.wantOutputPrefix),
				"output.value = %q", attrs["output.value"].GetStringValue())
			assert.Equal(t, "application/json", attrs["input.mime_type"].GetStringValue())

			success, ok := attrs["loom.success"].GetValue().(*commonpb.AnyValue_BoolValue)
			require.True(t, ok, "loom.success is exported as a bool, got %v", attrs["loom.success"])
			assert.Equal(t, tt.wantSuccess, success.BoolValue)
			if tt.tool == "query_db" {
				ms, ok := attrs["loom.execution_time_ms"].GetValue().(*commonpb.AnyValue_IntValue)
				require.True(t, ok, "loom.execution_time_ms is exported as an integer, got %v", attrs["loom.execution_time_ms"])
				assert.GreaterOrEqual(t, ms.IntValue, int64(0), "the executor measures the time itself")
			}
		})
	}
	assert.Equal(t, `{"password":"[REDACTED]","sql":"select 1"}`, toolSpans["query_db"]["input.value"].GetStringValue())
	// The executor turns a tool's Go error into a structured execution_failed
	// result; a Go error that reaches settlement (tool_span_test.go) exports
	// as "error: <message>".
	assert.Equal(t, "error: execution_failed: dial failed: token=[REDACTED]", toolSpans["fetch"]["output.value"].GetStringValue())
}
