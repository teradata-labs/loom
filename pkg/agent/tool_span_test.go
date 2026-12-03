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
package agent

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/teradata-labs/loom/pkg/observability"
	"github.com/teradata-labs/loom/pkg/shuttle"
)

// recordingSpan returns a span from the mock tracer, which records.
func recordingSpan(t *testing.T) *observability.Span {
	t.Helper()
	_, span := observability.NewMockTracer().StartSpan(context.Background(), "agent.tool_execution")
	require.True(t, span.IsRecording())
	return span
}

func omittedEvent(span *observability.Span) map[string]interface{} {
	for _, e := range span.Events {
		if e.Name == eventToolPreviewOmitted {
			return e.Attributes
		}
	}
	return nil
}

func TestSetToolSpanInput(t *testing.T) {
	span := recordingSpan(t)
	setToolSpanInput(span, ToolCall{ID: "toolu_01", Name: "query_db", Input: map[string]interface{}{
		"sql": "select 1", "password": "x",
	}})
	assert.Equal(t, "query_db", span.Attributes[observability.AttrToolName])
	assert.Equal(t, "execute_tool", span.Attributes["gen_ai.operation.name"])
	assert.Equal(t, "toolu_01", span.Attributes["gen_ai.tool.call.id"])
	assert.Equal(t, `{"password":"[REDACTED]","sql":"select 1"}`, span.Attributes["input.value"],
		"canonical JSON (sorted keys), redacted")
	assert.Equal(t, "application/json", span.Attributes["input.mime_type"])
}

func TestSetToolSpanInput_EmptyCallIDIsOmitted(t *testing.T) {
	span := recordingSpan(t)
	setToolSpanInput(span, ToolCall{Name: "t"})
	_, has := span.Attributes["gen_ai.tool.call.id"]
	assert.False(t, has)
	assert.Equal(t, "{}", span.Attributes["input.value"], "a call without arguments shows an empty object")
	assert.Equal(t, "application/json", span.Attributes["input.mime_type"])
}

func TestSetToolSpanInput_TruncatedArgumentsAreNotJSON(t *testing.T) {
	span := recordingSpan(t)
	setToolSpanInput(span, ToolCall{Name: "write", Input: map[string]interface{}{"text": strings.Repeat("a", 500)}})
	in, _ := span.Attributes["input.value"].(string)
	assert.True(t, strings.HasSuffix(in, "…"), "bounded with the truncation marker")
	assert.Equal(t, observability.DefaultMaxContentLength+1, len([]rune(in)))
	_, has := span.Attributes["input.mime_type"]
	assert.False(t, has, "truncated JSON is not JSON")
}

func TestSetToolSpanInput_FailClosedRedactionIsNotJSON(t *testing.T) {
	span := recordingSpan(t)
	// An unterminated credential value in a string leaf: the redactor
	// replaces the rest of the value, which leaves the document not valid
	// JSON even though nothing was cut by the bound.
	setToolSpanInput(span, ToolCall{Name: "t", Input: map[string]interface{}{
		"note": `{"password": "unterminated`,
	}})
	in, _ := span.Attributes["input.value"].(string)
	assert.NotContains(t, in, "unterminated")
	require.False(t, json.Valid([]byte(in)), "fixture must make redaction leave invalid JSON, got %q", in)
	_, has := span.Attributes["input.mime_type"]
	assert.False(t, has, "input.mime_type is set only for valid JSON")
}

func TestSetToolSpanInput_RedactsBeforeTruncation(t *testing.T) {
	span := recordingSpan(t)
	const secret = "hunter2boundarysecret987654"
	// The password value starts just before the 200-rune bound.
	setToolSpanInput(span, ToolCall{Name: "t", Input: map[string]interface{}{
		"a_pad": strings.Repeat("x", 168), "password": secret,
	}})
	in, _ := span.Attributes["input.value"].(string)
	assert.NotContains(t, in, secret[:6], "no fragment of the secret survives the cut")
}

func TestSetToolSpanInput_UnserializableArgumentsOmitPreview(t *testing.T) {
	span := recordingSpan(t)
	setToolSpanInput(span, ToolCall{Name: "t", Input: map[string]interface{}{"ch": make(chan int), "k": "hunter2"}})
	_, has := span.Attributes["input.value"]
	assert.False(t, has, "no Go-formatted fallback")
	ev := omittedEvent(span)
	require.NotNil(t, ev)
	assert.Equal(t, "input.value", ev["attribute"])
	for _, v := range ev {
		assert.NotContains(t, v, "hunter2")
	}
}

func TestToolOutputPreview(t *testing.T) {
	tests := []struct {
		name   string
		result *shuttle.Result
		err    error
		want   string
	}{
		{"string data as it is", &shuttle.Result{Success: true, Data: "plain text"}, nil, "plain text"},
		{"other data as JSON", &shuttle.Result{Success: true, Data: []map[string]interface{}{{"1": 1}}}, nil, `[{"1":1}]`},
		{"structured failure", &shuttle.Result{Error: &shuttle.Error{Code: "timeout", Message: "took too long"}}, nil, "error: timeout: took too long"},
		{"plain Go error", nil, errors.New("connection refused"), "error: connection refused"},
		{"failure without structured error shows data, invents no code", &shuttle.Result{Success: false, Data: "partial"}, nil, "partial"},
		{"nil result without error", nil, nil, ""},
		{"no data", &shuttle.Result{Success: true}, nil, ""},
		{"credentials in data are redacted", &shuttle.Result{Success: true, Data: map[string]interface{}{"token": "abc123secret", "rows": 2}}, nil, `{"rows":2,"token":"[REDACTED]"}`},
		{"credentials in a structured error are redacted", &shuttle.Result{Error: &shuttle.Error{Code: "denied", Message: "login failed: password=S3cr3t!"}}, nil, "error: denied: login failed: password=[REDACTED]"},
		{"credentials in a Go error are redacted", nil, errors.New("dial: postgres://app:hunter2pw@db:5432/x"), "error: dial: postgres://app:[REDACTED]@db:5432/x"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := toolOutputPreview(tt.result, tt.err)
			assert.True(t, ok)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestRecordToolSpanOutcome(t *testing.T) {
	t.Run("success types", func(t *testing.T) {
		span := recordingSpan(t)
		recordToolSpanOutcome(span, &shuttle.Result{Success: true, Data: "ok", ExecutionTimeMs: 12}, nil)
		assert.Equal(t, true, span.Attributes["success"])
		assert.Equal(t, int64(12), span.Attributes["execution_time_ms"])
		assert.Equal(t, "ok", span.Attributes["output.value"])
	})
	t.Run("nil result without error omits output", func(t *testing.T) {
		span := recordingSpan(t)
		recordToolSpanOutcome(span, nil, nil)
		assert.Equal(t, true, span.Attributes["success"])
		_, has := span.Attributes["output.value"]
		assert.False(t, has)
	})
	t.Run("structured failure", func(t *testing.T) {
		span := recordingSpan(t)
		recordToolSpanOutcome(span, &shuttle.Result{Error: &shuttle.Error{Code: "c", Message: "m"}}, nil)
		assert.Equal(t, false, span.Attributes["success"])
		assert.Equal(t, "c", span.Attributes["error.code"])
		assert.Equal(t, "error: c: m", span.Attributes["output.value"])
		assert.Equal(t, observability.StatusError, span.Status.Code)
	})
	t.Run("unserializable data omits output", func(t *testing.T) {
		span := recordingSpan(t)
		recordToolSpanOutcome(span, &shuttle.Result{Success: true, Data: map[string]interface{}{"f": func() {}}}, nil)
		_, has := span.Attributes["output.value"]
		assert.False(t, has)
		ev := omittedEvent(span)
		require.NotNil(t, ev)
		assert.Equal(t, "output.value", ev["attribute"])
	})
}

// TestToolSpanPreviews_SkippedWhenSpanIsNotRecorded counts preview builds: a
// NoOp span is never exported, so no tool preview may be built for it, while
// the outcome attributes are still set.
func TestToolSpanPreviews_SkippedWhenSpanIsNotRecorded(t *testing.T) {
	builds := 0
	original := redactToolPreview
	redactToolPreview = func(s string) (string, bool) {
		builds++
		return original(s)
	}
	t.Cleanup(func() { redactToolPreview = original })

	_, span := observability.NewNoOpTracer().StartSpan(context.Background(), "agent.tool_execution")
	require.False(t, span.IsRecording())
	setToolSpanInput(span, ToolCall{ID: "c", Name: "t", Input: map[string]interface{}{"a": 1}})
	recordToolSpanOutcome(span, &shuttle.Result{Success: true, Data: "x", ExecutionTimeMs: 3}, nil)
	assert.Zero(t, builds)
	assert.Equal(t, true, span.Attributes["success"])
	assert.Equal(t, "execute_tool", span.Attributes["gen_ai.operation.name"])

	// The same calls on a recording span build previews, so zero above is not
	// an accident of the test.
	rec := recordingSpan(t)
	setToolSpanInput(rec, ToolCall{Name: "t", Input: map[string]interface{}{"a": 1}})
	recordToolSpanOutcome(rec, &shuttle.Result{Success: true, Data: "x"}, nil)
	assert.Equal(t, 2, builds)
}

func BenchmarkToolOutputPreview_1MBJSON(b *testing.B) {
	rows := make([]map[string]interface{}, 0, 10000)
	for i := 0; i < 10000; i++ {
		rows = append(rows, map[string]interface{}{"id": i, "name": strings.Repeat("n", 80)})
	}
	result := &shuttle.Result{Success: true, Data: rows}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, _ = toolOutputPreview(result, nil)
	}
}
