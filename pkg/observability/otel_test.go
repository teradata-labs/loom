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
package observability

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	oteltrace "go.opentelemetry.io/otel/trace"
)

// ---------------------------------------------------------------------------
// buildOTelSpanContext
// ---------------------------------------------------------------------------

func TestBuildOTelSpanContext(t *testing.T) {
	t.Run("valid UUIDs produce valid span context", func(t *testing.T) {
		traceID := "550e8400-e29b-41d4-a716-446655440000"
		spanID := "6ba7b810-9dad-11d1-80b4-00c04fd430c8"

		sc, ok := buildOTelSpanContext(traceID, spanID)
		if !ok {
			t.Fatal("expected valid span context")
		}
		if !sc.IsValid() {
			t.Error("span context should be valid")
		}
		if !sc.IsSampled() {
			t.Error("span context should have sampled flag")
		}
	})

	t.Run("empty trace ID returns false", func(t *testing.T) {
		_, ok := buildOTelSpanContext("", "6ba7b810-9dad-11d1-80b4-00c04fd430c8")
		if ok {
			t.Error("expected false for empty trace ID")
		}
	})

	t.Run("empty span ID returns false", func(t *testing.T) {
		_, ok := buildOTelSpanContext("550e8400-e29b-41d4-a716-446655440000", "")
		if ok {
			t.Error("expected false for empty span ID")
		}
	})

	t.Run("non-hex IDs return false", func(t *testing.T) {
		_, ok := buildOTelSpanContext("not-a-uuid-at-all-zzzzzzzzzzzzzzzz", "also-not-hex-zzzzzzzz")
		if ok {
			t.Error("expected false for non-hex IDs")
		}
	})

	t.Run("same UUID produces deterministic output", func(t *testing.T) {
		traceID := "550e8400-e29b-41d4-a716-446655440000"
		spanID := "6ba7b810-9dad-11d1-80b4-00c04fd430c8"

		sc1, _ := buildOTelSpanContext(traceID, spanID)
		sc2, _ := buildOTelSpanContext(traceID, spanID)
		if sc1.TraceID() != sc2.TraceID() {
			t.Error("same input should produce same TraceID")
		}
		if sc1.SpanID() != sc2.SpanID() {
			t.Error("same input should produce same SpanID")
		}
	})
}

// ---------------------------------------------------------------------------
// spanKindFor
// ---------------------------------------------------------------------------

func TestSpanKindFor(t *testing.T) {
	tests := []struct {
		name     string
		spanName string
		want     oteltrace.SpanKind
	}{
		{"llm prefix", "llm.completion", oteltrace.SpanKindClient},
		{"backend prefix", "backend.query", oteltrace.SpanKindClient},
		{"mcp prefix", "mcp.tool_call", oteltrace.SpanKindClient},
		{"internal agent", "agent.step", oteltrace.SpanKindInternal},
		{"internal generic", "my.custom.op", oteltrace.SpanKindInternal},
		{"empty", "", oteltrace.SpanKindInternal},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := spanKindFor(tc.spanName)
			if got != tc.want {
				t.Errorf("spanKindFor(%q) = %v, want %v", tc.spanName, got, tc.want)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// loomToGenAI attribute translation
// ---------------------------------------------------------------------------

func TestLoomToGenAIMappings(t *testing.T) {
	expected := map[string]string{
		// LLM span — required OTel GenAI spec attributes
		"llm.provider":  "gen_ai.system",
		"llm.model":     "gen_ai.request.model",
		"llm.operation": "gen_ai.operation.name",
		// Token usage
		"llm.tokens.input":       "gen_ai.usage.input_tokens",
		"llm.tokens.output":      "gen_ai.usage.output_tokens",
		"llm.tokens.total":       "gen_ai.usage.total_tokens",
		"llm.tokens.cache_read":  "gen_ai.usage.cache_read_input_tokens",
		"llm.tokens.cache_write": "gen_ai.usage.cache_creation_input_tokens",
		"llm.stop_reason":        "gen_ai.response.finish_reasons",
		"llm.cost.usd":           "gen_ai.usage.cost",
		// Input/Output columns (Opik + standard content representation)
		"message.preview":  "gen_ai.prompt",
		"response.preview": "gen_ai.completion",
		// Conversation span token aggregates
		"conversation.tokens.input":  "gen_ai.usage.input_tokens",
		"conversation.tokens.output": "gen_ai.usage.output_tokens",
		"conversation.tokens.total":  "gen_ai.usage.total_tokens",
		"conversation.cost.usd":      "gen_ai.usage.cost",
		"conversation.stop_reason":   "gen_ai.response.finish_reasons",
		// Tool/MCP
		"tool.name":     "gen_ai.tool.name",
		"mcp.tool.name": "gen_ai.tool.name",
		"mcp.tool.args": "gen_ai.tool.call.arguments",
		// MCP server (OTel RPC semconv)
		"mcp.server.name":    "server.address",
		"mcp.server.version": "server.version",
		// Agent identity (OTel GenAI agent semconv, draft)
		"agent_id": "gen_ai.agent.id",
		// Error / exception semconv
		"error.message": "exception.message",
		"error.type":    "exception.type",
		"error.stack":   "exception.stacktrace",
		// Session
		"session.id": "session.id",
		"user.id":    "user.id",
	}
	for loomKey, otelKey := range expected {
		if got, ok := loomToGenAI[loomKey]; !ok || got != otelKey {
			t.Errorf("loomToGenAI[%q] = %q, want %q", loomKey, got, otelKey)
		}
	}
}

func TestGenAISystemNormalization(t *testing.T) {
	tests := []struct {
		provider string
		want     string
	}{
		{"anthropic", "anthropic"},         // already matches spec — no normalization
		{"openai", "openai"},               // already matches spec
		{"ollama", "ollama"},               // community convention, kept as-is
		{"mistral", "mistral"},             // kept as-is
		{"bedrock", "aws.bedrock"},         // normalized
		{"bedrock-mantle", "aws.bedrock"},  // normalized (Mantle endpoint of the same service)
		{"azure-openai", "azure_openai"},   // normalized
		{"gemini", "google.generative_ai"}, // normalized
		{"huggingface", "hugging_face"},    // normalized
	}
	for _, tc := range tests {
		t.Run(tc.provider, func(t *testing.T) {
			got := tc.provider
			if norm, ok := genAISystemNorm[tc.provider]; ok {
				got = norm
			}
			if got != tc.want {
				t.Errorf("normalize(%q) = %q, want %q", tc.provider, got, tc.want)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// redactOTelSpan
// ---------------------------------------------------------------------------

func TestRedactOTelSpan(t *testing.T) {
	t.Run("no redaction when both flags false", func(t *testing.T) {
		span := &Span{Attributes: map[string]interface{}{
			"password": "s3cr3t",
			"email":    "user@example.com",
		}}
		out := redactOTelSpan(span, PrivacyConfig{})
		if out.Attributes["password"] != "s3cr3t" {
			t.Error("password should not be redacted when RedactCredentials=false")
		}
	})

	t.Run("credential keys removed when RedactCredentials=true", func(t *testing.T) {
		span := &Span{Attributes: map[string]interface{}{
			"password":     "s3cr3t",
			"api_key":      "key123",
			"llm.model":    "claude-3",
			"token":        "tok",
			"access_token": "at",
		}}
		out := redactOTelSpan(span, PrivacyConfig{RedactCredentials: true})
		for _, key := range []string{"password", "api_key", "token", "access_token"} {
			if _, exists := out.Attributes[key]; exists {
				t.Errorf("expected %q to be removed", key)
			}
		}
		if _, ok := out.Attributes["llm.model"]; !ok {
			t.Error("llm.model should not be removed")
		}
	})

	t.Run("PII redacted in string values when RedactPII=true", func(t *testing.T) {
		span := &Span{Attributes: map[string]interface{}{
			"user.query": "My email is john@example.com and SSN 123-45-6789",
		}}
		out := redactOTelSpan(span, PrivacyConfig{RedactPII: true})
		val, _ := out.Attributes["user.query"].(string)
		if strings.Contains(val, "john@example.com") {
			t.Error("email should be redacted")
		}
		if strings.Contains(val, "123-45-6789") {
			t.Error("SSN should be redacted")
		}
	})

	t.Run("AllowedAttributes skip redaction", func(t *testing.T) {
		span := &Span{Attributes: map[string]interface{}{
			"session.id": "session@special",
			"password":   "s3cr3t",
		}}
		cfg := PrivacyConfig{
			RedactCredentials: true,
			RedactPII:         true,
			AllowedAttributes: []string{"session.id"},
		}
		out := redactOTelSpan(span, cfg)
		if out.Attributes["session.id"] != "session@special" {
			t.Error("allowlisted attribute should not be redacted")
		}
		if _, exists := out.Attributes["password"]; exists {
			t.Error("password should be removed")
		}
	})

	t.Run("PII redacted in event attributes", func(t *testing.T) {
		span := &Span{
			Attributes: map[string]interface{}{},
			Events: []Event{
				{
					Name:      "tool.result",
					Timestamp: time.Now(),
					Attributes: map[string]interface{}{
						"content": "Contact: user@test.org",
					},
				},
			},
		}
		out := redactOTelSpan(span, PrivacyConfig{RedactPII: true})
		if strings.Contains(out.Events[0].Attributes["content"].(string), "user@test.org") {
			t.Error("email in event attribute should be redacted")
		}
	})

	t.Run("redaction does not mutate the caller span", func(t *testing.T) {
		span := &Span{
			Attributes: map[string]interface{}{"password": "s3cr3t"},
			Events:     []Event{{Attributes: map[string]interface{}{"content": "user@test.org"}}},
		}
		out := redactOTelSpan(span, PrivacyConfig{RedactCredentials: true, RedactPII: true})

		if _, exists := out.Attributes["password"]; exists {
			t.Error("redacted copy should remove credentials")
		}
		if span.Attributes["password"] != "s3cr3t" {
			t.Error("caller attributes were mutated")
		}
		if span.Events[0].Attributes["content"] != "user@test.org" {
			t.Error("caller event attributes were mutated")
		}
	})
}

// ---------------------------------------------------------------------------
// NewOTelTracer validation
// ---------------------------------------------------------------------------

func TestNewOTelTracerValidation(t *testing.T) {
	t.Run("returns error for empty endpoint", func(t *testing.T) {
		_, err := NewOTelTracer(OTelConfig{})
		if err == nil {
			t.Fatal("expected error for empty endpoint")
		}
		if !strings.Contains(err.Error(), "otlp_endpoint") {
			t.Errorf("error should mention otlp_endpoint, got: %v", err)
		}
	})

	t.Run("creates tracer with valid endpoint", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		tr, err := NewOTelTracer(OTelConfig{
			Endpoint:    srv.URL,
			ServiceName: "test-svc",
			Insecure:    true,
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		_ = tr.Shutdown(context.Background())
	})
}

// ---------------------------------------------------------------------------
// StartSpan / EndSpan round-trip
// ---------------------------------------------------------------------------

func TestOTelTracerStartEndSpan(t *testing.T) {
	var requestCount int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		atomic.AddInt32(&requestCount, 1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	tr, err := NewOTelTracer(OTelConfig{
		Endpoint:    srv.URL,
		ServiceName: "test",
		Insecure:    true,
	})
	if err != nil {
		t.Fatalf("NewOTelTracer: %v", err)
	}
	t.Cleanup(func() { _ = tr.Shutdown(context.Background()) })

	t.Run("StartSpan returns non-nil span and context", func(t *testing.T) {
		ctx, span := tr.StartSpan(context.Background(), "llm.completion")
		if span == nil {
			t.Fatal("span should not be nil")
		}
		if span.Name != "llm.completion" {
			t.Errorf("span name = %q, want %q", span.Name, "llm.completion")
		}
		if span.TraceID == "" {
			t.Error("trace ID should be set")
		}
		if SpanFromContext(ctx) == nil {
			t.Error("span should be stored in context")
		}
		tr.EndSpan(span)
	})

	t.Run("EndSpan removes span from activeSpans", func(t *testing.T) {
		_, span := tr.StartSpan(context.Background(), "backend.query")
		spanID := span.SpanID

		// Should be in activeSpans after Start.
		if _, ok := tr.activeSpans.Load(spanID); !ok {
			t.Error("span should be in activeSpans after StartSpan")
		}

		tr.EndSpan(span)

		// Should be removed after End.
		if _, ok := tr.activeSpans.Load(spanID); ok {
			t.Error("span should be removed from activeSpans after EndSpan")
		}
	})

	t.Run("EndSpan nil is a no-op", func(t *testing.T) {
		// Should not panic.
		tr.EndSpan(nil)
	})

	t.Run("parent-child span links via context", func(t *testing.T) {
		parentCtx, parent := tr.StartSpan(context.Background(), "agent.step")
		_, child := tr.StartSpan(parentCtx, "llm.completion")

		if child.TraceID != parent.TraceID {
			t.Errorf("child should inherit parent TraceID: got %q, want %q", child.TraceID, parent.TraceID)
		}
		if child.ParentID != parent.SpanID {
			t.Errorf("child ParentID = %q, want %q", child.ParentID, parent.SpanID)
		}

		tr.EndSpan(child)
		tr.EndSpan(parent)
	})

	t.Run("span attributes set before EndSpan are exported", func(t *testing.T) {
		_, span := tr.StartSpan(context.Background(), "llm.completion")
		span.SetAttribute("llm.model", "claude-3-sonnet")
		span.SetAttribute("llm.tokens.input", int64(150))
		span.SetAttribute("llm.tokens.output", int64(50))

		// Verify attributes are recorded on the span before export.
		if got, ok := span.Attributes["llm.model"].(string); !ok || got != "claude-3-sonnet" {
			t.Errorf("span.Attributes[llm.model] = %v, want \"claude-3-sonnet\"", span.Attributes["llm.model"])
		}
		if got, ok := span.Attributes["llm.tokens.input"].(int64); !ok || got != 150 {
			t.Errorf("span.Attributes[llm.tokens.input] = %v, want 150", span.Attributes["llm.tokens.input"])
		}

		countBefore := atomic.LoadInt32(&requestCount)
		tr.EndSpan(span)
		flushCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := tr.Flush(flushCtx); err != nil {
			t.Errorf("Flush error: %v", err)
		}
		if atomic.LoadInt32(&requestCount) <= countBefore {
			t.Error("expected at least one OTLP export request after EndSpan+Flush")
		}
	})

	t.Run("Flush triggers export", func(t *testing.T) {
		countBefore := atomic.LoadInt32(&requestCount)
		_, span := tr.StartSpan(context.Background(), "llm.completion")
		tr.EndSpan(span)

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := tr.Flush(ctx); err != nil {
			t.Errorf("Flush returned error: %v", err)
		}
		if atomic.LoadInt32(&requestCount) <= countBefore {
			t.Error("expected at least one OTLP export request after Flush")
		}
	})
}

// ---------------------------------------------------------------------------
// Parent-child span linkage — regression tests for blocking bug from review
// ---------------------------------------------------------------------------

// newInMemoryOTelTracer builds an OTelTracer backed by an InMemoryExporter so
// exported spans can be inspected without a live OTLP collector.
func newInMemoryOTelTracer(t *testing.T) (*OTelTracer, *tracetest.InMemoryExporter) {
	t.Helper()
	exp := tracetest.NewInMemoryExporter()
	provider := sdktrace.NewTracerProvider(
		sdktrace.WithSyncer(exp), // synchronous export so spans are available immediately
		sdktrace.WithSampler(sdktrace.AlwaysSample()),
		sdktrace.WithIDGenerator(loomIDGenerator{}),
	)
	t.Cleanup(func() { _ = provider.Shutdown(context.Background()) })
	return &OTelTracer{
		provider: provider,
		tracer:   provider.Tracer("loom"),
		privacy:  PrivacyConfig{},
	}, exp
}

// TestParentChildSameTrace verifies that a child span exported by OTelTracer
// shares the same TraceID as its parent and correctly references the parent's
// SpanID — not a UUID-derived orphan.
func TestParentChildSameTrace(t *testing.T) {
	tr, exp := newInMemoryOTelTracer(t)

	// Start parent span and keep it active while the child is created.
	ctx, parent := tr.StartSpan(context.Background(), "parent.op")

	// Start child with the parent context while parent is still active.
	_, child := tr.StartSpan(ctx, "child.op")
	tr.EndSpan(child)
	tr.EndSpan(parent)

	if err := tr.Flush(context.Background()); err != nil {
		t.Fatalf("flush: %v", err)
	}

	spans := exp.GetSpans()
	if len(spans) != 2 {
		t.Fatalf("expected 2 exported spans, got %d", len(spans))
	}

	byName := make(map[string]tracetest.SpanStub, 2)
	for _, s := range spans {
		byName[s.Name] = s
	}

	parentStub, ok := byName["parent.op"]
	if !ok {
		t.Fatal("parent.op span not found in exported spans")
	}
	childStub, ok := byName["child.op"]
	if !ok {
		t.Fatal("child.op span not found in exported spans")
	}

	// Both must share the same TraceID.
	if parentStub.SpanContext.TraceID() != childStub.SpanContext.TraceID() {
		t.Errorf("trace ID mismatch: parent=%s child=%s — child was orphaned into a separate trace",
			parentStub.SpanContext.TraceID(), childStub.SpanContext.TraceID())
	}

	// Child must reference parent's SDK-assigned SpanID.
	if childStub.Parent.SpanID() != parentStub.SpanContext.SpanID() {
		t.Errorf("parent span ID mismatch: child.ParentSpanID=%s parent.SpanID=%s",
			childStub.Parent.SpanID(), parentStub.SpanContext.SpanID())
	}
}

// TestThreeGenerationChain verifies the fix holds for a three-level A → B → C chain.
func TestThreeGenerationChain(t *testing.T) {
	tr, exp := newInMemoryOTelTracer(t)

	ctxA, spanA := tr.StartSpan(context.Background(), "A")
	ctxB, spanB := tr.StartSpan(ctxA, "B")
	_, spanC := tr.StartSpan(ctxB, "C")
	tr.EndSpan(spanC)
	tr.EndSpan(spanB)
	tr.EndSpan(spanA)

	if err := tr.Flush(context.Background()); err != nil {
		t.Fatalf("flush: %v", err)
	}

	spans := exp.GetSpans()
	if len(spans) != 3 {
		t.Fatalf("expected 3 exported spans, got %d", len(spans))
	}

	byName := make(map[string]tracetest.SpanStub, 3)
	for _, s := range spans {
		byName[s.Name] = s
	}

	traceID := byName["A"].SpanContext.TraceID()
	for _, name := range []string{"A", "B", "C"} {
		if byName[name].SpanContext.TraceID() != traceID {
			t.Errorf("span %q has different TraceID %s; want %s",
				name, byName[name].SpanContext.TraceID(), traceID)
		}
	}

	if byName["B"].Parent.SpanID() != byName["A"].SpanContext.SpanID() {
		t.Errorf("B.ParentSpanID=%s != A.SpanID=%s",
			byName["B"].Parent.SpanID(), byName["A"].SpanContext.SpanID())
	}
	if byName["C"].Parent.SpanID() != byName["B"].SpanContext.SpanID() {
		t.Errorf("C.ParentSpanID=%s != B.SpanID=%s",
			byName["C"].Parent.SpanID(), byName["B"].SpanContext.SpanID())
	}
}

func TestOTelTracerExportsParentChildLinkage(t *testing.T) {
	exporter := tracetest.NewInMemoryExporter()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exporter), sdktrace.WithIDGenerator(loomIDGenerator{}))
	tr := &OTelTracer{
		provider: provider,
		tracer:   provider.Tracer("loom-test"),
		privacy:  PrivacyConfig{RedactCredentials: true, RedactPII: true},
	}
	t.Cleanup(func() { _ = provider.Shutdown(context.Background()) })

	parentCtx, parent := tr.StartSpan(context.Background(), "agent.chat")
	_, child := tr.StartSpan(parentCtx, "llm.completion")
	tr.EndSpan(child)
	tr.EndSpan(parent)

	spans := exporter.GetSpans()
	if len(spans) != 2 {
		t.Fatalf("exported spans = %d, want 2", len(spans))
	}
	var parentSpan, childSpan tracetest.SpanStub
	for _, span := range spans {
		switch span.Name {
		case "agent.chat":
			parentSpan = span
		case "llm.completion":
			childSpan = span
		}
	}
	if childSpan.SpanContext.TraceID() != parentSpan.SpanContext.TraceID() {
		t.Fatalf("child trace ID %s does not match parent %s", childSpan.SpanContext.TraceID(), parentSpan.SpanContext.TraceID())
	}
	if childSpan.Parent.SpanID() != parentSpan.SpanContext.SpanID() {
		t.Fatalf("child parent ID %s does not match parent span ID %s", childSpan.Parent.SpanID(), parentSpan.SpanContext.SpanID())
	}
}

// ---------------------------------------------------------------------------
// Exported OTel IDs and ContextWithTraceID overrides
// ---------------------------------------------------------------------------

func exportedByName(exp *tracetest.InMemoryExporter) map[string]tracetest.SpanStub {
	byName := make(map[string]tracetest.SpanStub)
	for _, s := range exp.GetSpans() {
		byName[s.Name] = s
	}
	return byName
}

func TestStartSpan_SyncsLoomAndOTelIDs(t *testing.T) {
	tr, exp := newInMemoryOTelTracer(t)

	ctx, root := tr.StartSpan(context.Background(), "server.Weave", WithAttribute(AttrSessionID, "sess-sync"))
	childCtx, child := tr.StartSpan(ctx, "agent.chat")
	if got := TraceIDFromContext(ctx); got != root.TraceID {
		t.Errorf("TraceIDFromContext(root ctx) = %s, want %s", got, root.TraceID)
	}
	if got := TraceIDFromContext(childCtx); got != root.TraceID {
		t.Errorf("TraceIDFromContext(child ctx) = %s, want root trace %s", got, root.TraceID)
	}
	if got := child.Attributes[AttrSessionID]; got != "sess-sync" {
		t.Errorf("child session.id = %v, want sess-sync", got)
	}
	tr.EndSpan(child)
	tr.EndSpan(root)

	byName := exportedByName(exp)
	for _, loomSpan := range []*Span{root, child} {
		stub, ok := byName[loomSpan.Name]
		if !ok {
			t.Fatalf("%s not exported", loomSpan.Name)
		}
		if len(loomSpan.TraceID) != 32 || len(loomSpan.SpanID) != 16 {
			t.Errorf("%s: Loom IDs %q/%q, want 32-hex trace ID and 16-hex span ID", loomSpan.Name, loomSpan.TraceID, loomSpan.SpanID)
		}
		if got := stub.SpanContext.TraceID().String(); got != loomSpan.TraceID {
			t.Errorf("%s: exported trace ID %s, Loom trace ID %s", loomSpan.Name, got, loomSpan.TraceID)
		}
		if got := stub.SpanContext.SpanID().String(); got != loomSpan.SpanID {
			t.Errorf("%s: exported span ID %s, Loom span ID %s", loomSpan.Name, got, loomSpan.SpanID)
		}
	}
	if child.ParentID != root.SpanID {
		t.Errorf("child.ParentID = %s, want %s", child.ParentID, root.SpanID)
	}
	if got := byName["agent.chat"].Parent.SpanID().String(); got != root.SpanID {
		t.Errorf("exported child parent = %s, want %s", got, root.SpanID)
	}
}

func TestStartSpan_LateChildAfterParentEndSharesTraceID(t *testing.T) {
	tr, exp := newInMemoryOTelTracer(t)

	parentCtx, parent := tr.StartSpan(context.Background(), "agent.chat", WithAttribute(AttrSessionID, "sess-late"))
	tr.EndSpan(parent)

	_, late := tr.StartSpan(parentCtx, "graph_memory.extract")
	tr.EndSpan(late)

	byName := exportedByName(exp)
	parentStub, lateStub := byName["agent.chat"], byName["graph_memory.extract"]
	if lateStub.SpanContext.TraceID() != parentStub.SpanContext.TraceID() {
		t.Errorf("late child trace %s, parent trace %s: child was split into a new trace",
			lateStub.SpanContext.TraceID(), parentStub.SpanContext.TraceID())
	}
	if lateStub.Parent.SpanID() != parentStub.SpanContext.SpanID() {
		t.Errorf("late child parent %s, want exported parent span %s",
			lateStub.Parent.SpanID(), parentStub.SpanContext.SpanID())
	}
	if late.TraceID != parent.TraceID || late.ParentID != parent.SpanID {
		t.Errorf("late child Loom IDs trace=%s parent=%s, want trace=%s parent=%s",
			late.TraceID, late.ParentID, parent.TraceID, parent.SpanID)
	}
	if got := late.Attributes[AttrSessionID]; got != "sess-late" {
		t.Errorf("late child session.id = %v, want sess-late", got)
	}
}

func TestStartSpan_InheritsParentSessionIDConcurrently(t *testing.T) {
	tr, _ := newInMemoryOTelTracer(t)
	parentCtx, parent := tr.StartSpan(context.Background(), "agent.conversation_loop")
	parent.SetAttribute(AttrSessionID, "sess-concurrent")

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 200; i++ {
			childCtx, child := tr.StartSpan(parentCtx, "graph_memory.extract")
			if got := child.Attributes[AttrSessionID]; got != "sess-concurrent" {
				t.Errorf("child session.id = %v, want sess-concurrent", got)
			}
			_, grandChild := tr.StartSpan(childCtx, SpanLLMCompletion)
			if got := grandChild.Attributes[AttrSessionID]; got != "sess-concurrent" {
				t.Errorf("grandchild session.id = %v, want sess-concurrent", got)
			}
			tr.EndSpan(grandChild)
			tr.EndSpan(child)
		}
	}()
	for i := 0; i < 1000; i++ {
		parent.SetAttribute("conversation.turns", i)
	}
	wg.Wait()
	tr.EndSpan(parent)
}

func TestStartSpan_ContextWithTraceIDOverride(t *testing.T) {
	t.Run("valid 32-hex override becomes the trace ID of a root without parent", func(t *testing.T) {
		tr, exp := newInMemoryOTelTracer(t)
		const hexTraceID = "4bf92f3577b34da6a3ce929d0e0e4736"

		ctx := ContextWithTraceID(context.Background(), strings.ToUpper(hexTraceID))
		spanCtx, root := tr.StartSpan(ctx, "server.Weave")
		tr.EndSpan(root)

		if root.TraceID != hexTraceID {
			t.Fatalf("root.TraceID = %s, want %s", root.TraceID, hexTraceID)
		}
		if got := TraceIDFromContext(spanCtx); got != hexTraceID {
			t.Fatalf("TraceIDFromContext = %s, want %s", got, hexTraceID)
		}
		if _, ok := root.Attributes["loom.trace_id_override"]; ok {
			t.Fatal("valid override must not be recorded in loom.trace_id_override")
		}
		spans := exp.GetSpans()
		if len(spans) != 1 {
			t.Fatalf("exported spans = %d, want 1", len(spans))
		}
		if got := spans[0].SpanContext.TraceID().String(); got != hexTraceID {
			t.Fatalf("exported TraceID = %s, want %s", got, hexTraceID)
		}
		if spans[0].Parent.IsValid() {
			t.Fatalf("exported root has parent span %s (remote=%t), want invalid parent",
				spans[0].Parent.SpanID(), spans[0].Parent.IsRemote())
		}
	})

	for _, tc := range []struct{ name, override string }{
		{"dashed UUID", "550e8400-e29b-41d4-a716-446655440000"},
		{"all-zero 32-hex", "00000000000000000000000000000000"},
		{"short hex", "4bf92f35"},
	} {
		t.Run(tc.name+" override is recorded and SDK assigns a valid ID", func(t *testing.T) {
			tr, exp := newInMemoryOTelTracer(t)

			ctx := ContextWithTraceID(context.Background(), tc.override)
			_, root := tr.StartSpan(ctx, "server.Weave")
			tr.EndSpan(root)

			if root.TraceID == tc.override || len(root.TraceID) != 32 {
				t.Fatalf("root.TraceID = %q, want a 32-hex SDK trace ID", root.TraceID)
			}
			if got := root.Attributes["loom.trace_id_override"]; got != tc.override {
				t.Fatalf("loom.trace_id_override = %v, want %q", got, tc.override)
			}
			spans := exp.GetSpans()
			if len(spans) != 1 {
				t.Fatalf("exported spans = %d, want 1", len(spans))
			}
			if !spans[0].SpanContext.TraceID().IsValid() {
				t.Fatal("exported trace ID is not valid")
			}
			if got := spans[0].SpanContext.TraceID().String(); got != root.TraceID {
				t.Fatalf("exported TraceID = %s, want %s", got, root.TraceID)
			}
			if spans[0].Parent.IsValid() {
				t.Fatal("exported root has a parent, want none")
			}
			if got := spanStubAttr(spans[0], "loom.trace_id_override"); got != tc.override {
				t.Fatalf("exported loom.trace_id_override = %q, want %q", got, tc.override)
			}
		})
	}

	t.Run("active parent wins over ContextWithTraceID", func(t *testing.T) {
		tr, exp := newInMemoryOTelTracer(t)
		parentCtx, parent := tr.StartSpan(context.Background(), "server.Weave")
		overrideCtx := ContextWithTraceID(parentCtx, "4bf92f3577b34da6a3ce929d0e0e4736")
		_, child := tr.StartSpan(overrideCtx, "agent.chat")
		tr.EndSpan(child)
		tr.EndSpan(parent)

		if child.TraceID != parent.TraceID || child.ParentID != parent.SpanID {
			t.Fatalf("child trace=%s parent=%s, want trace=%s parent=%s",
				child.TraceID, child.ParentID, parent.TraceID, parent.SpanID)
		}
		if _, ok := child.Attributes["loom.trace_id_override"]; ok {
			t.Fatal("override must be ignored, not recorded, when a parent exists")
		}
		byName := exportedByName(exp)
		for _, s := range byName {
			if got := s.SpanContext.TraceID().String(); got != parent.TraceID {
				t.Fatalf("exported %s TraceID = %s, want %s", s.Name, got, parent.TraceID)
			}
		}
		if got := byName["agent.chat"].Parent.SpanID().String(); got != parent.SpanID {
			t.Fatalf("exported child parent = %s, want %s", got, parent.SpanID)
		}
	})

	t.Run("ended parent wins over ContextWithTraceID", func(t *testing.T) {
		tr, exp := newInMemoryOTelTracer(t)
		parentCtx, parent := tr.StartSpan(context.Background(), "agent.chat")
		tr.EndSpan(parent)
		overrideCtx := ContextWithTraceID(parentCtx, "4bf92f3577b34da6a3ce929d0e0e4736")
		_, late := tr.StartSpan(overrideCtx, "graph_memory.extract")
		tr.EndSpan(late)

		byName := exportedByName(exp)
		lateStub := byName["graph_memory.extract"]
		if got := lateStub.SpanContext.TraceID().String(); got != parent.TraceID {
			t.Fatalf("late child exported TraceID = %s, want parent trace %s", got, parent.TraceID)
		}
		if got := lateStub.Parent.SpanID().String(); got != parent.SpanID {
			t.Fatalf("late child exported parent = %s, want %s", got, parent.SpanID)
		}
	})
}

func spanStubAttr(s tracetest.SpanStub, key string) string {
	for _, kv := range s.Attributes {
		if string(kv.Key) == key {
			return kv.Value.AsString()
		}
	}
	return ""
}

func TestLoomIDGenerator(t *testing.T) {
	gen := loomIDGenerator{}
	want, err := oteltrace.TraceIDFromHex("4bf92f3577b34da6a3ce929d0e0e4736")
	if err != nil {
		t.Fatal(err)
	}

	tid, sid := gen.NewIDs(context.WithValue(context.Background(), rootTraceIDOverrideKey{}, want))
	if tid != want || !sid.IsValid() {
		t.Fatalf("NewIDs with override = %s/%s, want %s and a valid span ID", tid, sid, want)
	}
	tid, sid = gen.NewIDs(context.WithValue(context.Background(), rootTraceIDOverrideKey{}, oteltrace.TraceID{}))
	if !tid.IsValid() || tid == want || !sid.IsValid() {
		t.Fatalf("NewIDs with zero override = %s/%s, want random valid IDs", tid, sid)
	}
	tid, _ = gen.NewIDs(context.Background())
	if !tid.IsValid() {
		t.Fatal("NewIDs without override returned an invalid trace ID")
	}
	if sid := gen.NewSpanID(context.Background(), want); !sid.IsValid() {
		t.Fatal("NewSpanID returned an invalid span ID")
	}
}

// ---------------------------------------------------------------------------
// OTelConfig env resolution
// ---------------------------------------------------------------------------

func TestResolveOTelConfig(t *testing.T) {
	t.Run("explicit values not overwritten by env", func(t *testing.T) {
		cfg := resolveOTelConfig(OTelConfig{
			Endpoint:    "http://explicit:4318",
			ServiceName: "my-service",
		})
		if cfg.Endpoint != "http://explicit:4318" {
			t.Errorf("explicit endpoint should not be overridden, got %q", cfg.Endpoint)
		}
		if cfg.ServiceName != "my-service" {
			t.Errorf("explicit service name should not be overridden, got %q", cfg.ServiceName)
		}
	})

	t.Run("defaults applied for zero values", func(t *testing.T) {
		cfg := resolveOTelConfig(OTelConfig{Endpoint: "http://localhost:4318"})
		if cfg.Timeout == 0 {
			t.Error("timeout default should be non-zero")
		}
		if cfg.MaxBatchSize == 0 {
			t.Error("max batch size default should be non-zero")
		}
		if cfg.FlushInterval == 0 {
			t.Error("flush interval default should be non-zero")
		}
	})

	t.Run("service name defaults to loom when OTEL_SERVICE_NAME unset", func(t *testing.T) {
		t.Setenv("OTEL_SERVICE_NAME", "")
		cfg := resolveOTelConfig(OTelConfig{Endpoint: "http://localhost:4318"})
		if cfg.ServiceName != "loom" {
			t.Errorf("expected default service name %q, got %q", "loom", cfg.ServiceName)
		}
	})

	t.Run("OTEL_SERVICE_NAME overrides loom default", func(t *testing.T) {
		t.Setenv("OTEL_SERVICE_NAME", "my-agent")
		cfg := resolveOTelConfig(OTelConfig{})
		if cfg.ServiceName != "my-agent" {
			t.Errorf("expected OTEL_SERVICE_NAME %q, got %q", "my-agent", cfg.ServiceName)
		}
	})
}

func TestResolveOTLPEndpointEnv(t *testing.T) {
	t.Run("returns empty string when no env vars set", func(t *testing.T) {
		t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "")
		t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "")
		t.Setenv("LOOM_OTLP_ENDPOINT", "")
		got := ResolveOTLPEndpointEnv()
		if got != "" {
			t.Errorf("expected empty string when no env vars set, got %q", got)
		}
	})

	t.Run("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT used verbatim", func(t *testing.T) {
		t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "http://col:4318/v1/traces")
		t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "http://should-be-ignored:4317")
		got := ResolveOTLPEndpointEnv()
		if got != "http://col:4318/v1/traces" {
			t.Errorf("expected traces-specific endpoint verbatim, got %q", got)
		}
	})

	t.Run("OTEL_EXPORTER_OTLP_ENDPOINT base URL appends /v1/traces", func(t *testing.T) {
		t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "")
		t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "http://col:4317")
		got := ResolveOTLPEndpointEnv()
		if got != "http://col:4317/v1/traces" {
			t.Errorf("expected base URL + /v1/traces, got %q", got)
		}
	})

	t.Run("OTEL_EXPORTER_OTLP_ENDPOINT trailing slash is normalised", func(t *testing.T) {
		t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "")
		t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "http://col:4317/")
		got := ResolveOTLPEndpointEnv()
		if got != "http://col:4317/v1/traces" {
			t.Errorf("trailing slash not stripped, got %q", got)
		}
	})

	t.Run("LOOM_OTLP_ENDPOINT fallback used verbatim", func(t *testing.T) {
		t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "")
		t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "")
		t.Setenv("LOOM_OTLP_ENDPOINT", "http://loom-col:4318/v1/traces")
		got := ResolveOTLPEndpointEnv()
		if got != "http://loom-col:4318/v1/traces" {
			t.Errorf("expected LOOM_OTLP_ENDPOINT fallback, got %q", got)
		}
	})
}

func TestResolveOTelConfigHeaders(t *testing.T) {
	t.Run("OTEL_EXPORTER_OTLP_TRACES_HEADERS preferred over base", func(t *testing.T) {
		t.Setenv("OTEL_EXPORTER_OTLP_TRACES_HEADERS", "X-Traces=traces-val")
		t.Setenv("OTEL_EXPORTER_OTLP_HEADERS", "X-Base=base-val")
		cfg := resolveOTelConfig(OTelConfig{Endpoint: "http://localhost:4318"})
		if cfg.Headers["X-Traces"] != "traces-val" {
			t.Errorf("expected traces-specific header, got %v", cfg.Headers)
		}
	})

	t.Run("OTEL_EXPORTER_OTLP_HEADERS used when traces header unset", func(t *testing.T) {
		t.Setenv("OTEL_EXPORTER_OTLP_TRACES_HEADERS", "")
		t.Setenv("OTEL_EXPORTER_OTLP_HEADERS", "Authorization=Bearer tok")
		cfg := resolveOTelConfig(OTelConfig{Endpoint: "http://localhost:4318"})
		if cfg.Headers["Authorization"] != "Bearer tok" {
			t.Errorf("expected base OTLP header, got %v", cfg.Headers)
		}
	})
}

func TestResolveOTelConfigInsecure(t *testing.T) {
	t.Run("Insecure stays false when LOOM_OTLP_INSECURE is unset", func(t *testing.T) {
		t.Setenv("LOOM_OTLP_INSECURE", "")
		cfg := resolveOTelConfig(OTelConfig{Endpoint: "https://collector:4318"})
		if cfg.Insecure {
			t.Error("expected Insecure=false when LOOM_OTLP_INSECURE is unset")
		}
	})

	t.Run("LOOM_OTLP_INSECURE sets Insecure when not already true", func(t *testing.T) {
		t.Setenv("LOOM_OTLP_INSECURE", "true")
		cfg := resolveOTelConfig(OTelConfig{Endpoint: "http://localhost:4318"})
		if !cfg.Insecure {
			t.Error("expected Insecure=true from LOOM_OTLP_INSECURE")
		}
	})

	t.Run("explicit Insecure=true not overwritten by LOOM_OTLP_INSECURE=false", func(t *testing.T) {
		t.Setenv("LOOM_OTLP_INSECURE", "false")
		cfg := resolveOTelConfig(OTelConfig{Endpoint: "http://localhost:4318", Insecure: true})
		if !cfg.Insecure {
			t.Error("explicit Insecure=true should not be overwritten")
		}
	})
}

// ---------------------------------------------------------------------------
// Interface compliance
// ---------------------------------------------------------------------------

func TestOTelTracerImplementsTracer(t *testing.T) {
	var _ Tracer = (*OTelTracer)(nil) // compile-time check duplicated for clarity
}
