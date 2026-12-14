package observability

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestEmbeddedSpanMetadataPreservesHierarchy(t *testing.T) {
	start := time.Date(2026, 12, 11, 12, 0, 0, 123456789, time.UTC)
	span := &Span{
		TraceID: "trace", SpanID: "child", ParentID: "parent", Name: SpanLLMCompletion,
		StartTime: start, EndTime: start.Add(123 * time.Microsecond),
		Attributes: map[string]interface{}{"session.id": "session", "loom.span": "untrusted attribute"},
	}
	tracer := &EmbeddedTracer{currentEvalID: "eval"}
	run := tracer.spanToEvalRun(span)
	var config struct {
		SessionID string `json:"session.id"`
		Span      struct {
			TraceID  string    `json:"trace_id"`
			SpanID   string    `json:"span_id"`
			ParentID string    `json:"parent_id"`
			Name     string    `json:"name"`
			Start    time.Time `json:"start_time"`
			End      time.Time `json:"end_time"`
		} `json:"loom.span"`
	}
	require.NoError(t, json.Unmarshal([]byte(run.ConfigurationJSON), &config))
	require.Equal(t, "session", config.SessionID)
	require.Equal(t, span.TraceID, config.Span.TraceID)
	require.Equal(t, run.ID, config.Span.SpanID)
	require.Equal(t, span.ParentID, config.Span.ParentID)
	require.Equal(t, span.Name, config.Span.Name)
	require.Equal(t, span.StartTime, config.Span.Start)
	require.Equal(t, span.EndTime, config.Span.End)
	require.Equal(t, "untrusted attribute", span.Attributes["loom.span"], "do not mutate the live span")
}
