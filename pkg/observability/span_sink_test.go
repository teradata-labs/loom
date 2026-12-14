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
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

type ownerKey struct{}

type recordingSink struct {
	mu     sync.Mutex
	spans  []*Span
	owners []string
}

func (r *recordingSink) SpanEnded(ctx context.Context, span *Span) {
	r.mu.Lock()
	defer r.mu.Unlock()
	owner, _ := ctx.Value(ownerKey{}).(string)
	r.spans = append(r.spans, span)
	r.owners = append(r.owners, owner)
}

// turn starts a root and two children (one nested) under ctx and ends them
// children first, as a request does.
func turn(ctx context.Context, tr Tracer) []*Span {
	ctx, root := tr.StartSpan(ctx, "server.Weave")
	cctx, child := tr.StartSpan(ctx, "agent.chat")
	_, grand := tr.StartSpan(cctx, SpanLLMCompletion)
	tr.EndSpan(grand)
	tr.EndSpan(child)
	tr.EndSpan(root)
	return []*Span{grand, child, root}
}

func countIDs(ids []string) map[string]int {
	out := map[string]int{}
	for _, id := range ids {
		out[id]++
	}
	return out
}

// TestSinkTracer_OTelExportsEachSpanOnce: wrapping the OTLP tracer does not
// add exports; the sink sees each span once, with its starting context.
func TestSinkTracer_OTelExportsEachSpanOnce(t *testing.T) {
	exp := tracetest.NewInMemoryExporter()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSampler(sdktrace.AlwaysSample()), sdktrace.WithSyncer(exp))
	t.Cleanup(func() { _ = provider.Shutdown(context.Background()) })
	otelTr := &OTelTracer{provider: provider, tracer: provider.Tracer("loom-test"), privacy: PrivacyConfig{RedactCredentials: true}}

	tr := NewSinkTracer(otelTr)
	sink := &recordingSink{}
	tr.SetSink(sink)
	spans := turn(context.WithValue(context.Background(), ownerKey{}, "user-a"), tr)

	exported := exp.GetSpans()
	require.Len(t, exported, 3, "the exporter receives each span once")
	ids := make([]string, 0, len(exported))
	for _, s := range exported {
		ids = append(ids, s.SpanContext.SpanID().String())
	}
	for id, n := range countIDs(ids) {
		assert.Equal(t, 1, n, "span %s exported %d times", id, n)
	}

	require.Len(t, sink.spans, 3, "the sink receives each span once")
	for i, s := range spans {
		assert.Same(t, s, sink.spans[i], "sink order follows EndSpan order")
		assert.Equal(t, "user-a", sink.owners[i], "the sink gets the starting context")
		assert.Equal(t, spans[2].TraceID, s.TraceID, "one trace")
	}
}

// TestSinkTracer_EmbeddedExportsEachSpanOnce: the same for the embedded
// tracer and its span exporter.
func TestSinkTracer_EmbeddedExportsEachSpanOnce(t *testing.T) {
	exporter := NewMockSpanExporter()
	emb, err := NewEmbeddedTracer(&EmbeddedConfig{StorageType: "memory"}, WithSpanExporter(exporter))
	require.NoError(t, err)
	t.Cleanup(func() { _ = emb.Close() })

	tr := NewSinkTracer(emb)
	sink := &recordingSink{}
	tr.SetSink(sink)
	spans := turn(context.Background(), tr)
	require.NoError(t, tr.Flush(context.Background()))

	deadline := time.Now().Add(5 * time.Second)
	for len(exporter.GetExportedSpans()) < len(spans) && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	ids := []string{}
	for _, s := range exporter.GetExportedSpans() {
		ids = append(ids, s.SpanID)
	}
	assert.Len(t, ids, 3, "the embedded exporter receives each span once")
	for id, n := range countIDs(ids) {
		assert.Equal(t, 1, n, "span %s exported %d times", id, n)
	}
	assert.Len(t, sink.spans, 3)
}

// TestSinkTracer_DelegatesWithoutASink: with no sink attached the wrapper is
// a pass-through and keeps no per-span state.
func TestSinkTracer_DelegatesWithoutASink(t *testing.T) {
	mock := NewMockTracer()
	tr := NewSinkTracer(mock)
	turn(context.Background(), tr)
	assert.Len(t, mock.GetSpans(), 3)
	n := 0
	tr.starts.Range(func(any, any) bool { n++; return true })
	assert.Zero(t, n, "no starting contexts kept without a sink")

	// Attached, then detached: nothing is retained after the spans end.
	tr.SetSink(&recordingSink{})
	turn(context.Background(), tr)
	tr.SetSink(nil)
	turn(context.Background(), tr)
	tr.starts.Range(func(any, any) bool { n++; return true })
	assert.Zero(t, n)
	assert.Len(t, mock.GetSpans(), 9)
}

// TestSinkTracer_IsNotAnOTLPTracer: the wrapper must not satisfy the shutdown
// interface looms serve checks for, or every tracer would look like OTLP.
func TestSinkTracer_IsNotAnOTLPTracer(t *testing.T) {
	type otelShutdownable interface {
		Flush(context.Context) error
		Shutdown(context.Context) error
	}
	var tr Tracer = NewSinkTracer(NewNoOpTracer())
	_, ok := tr.(otelShutdownable)
	assert.False(t, ok)
	assert.IsType(t, &NoOpTracer{}, UnwrapTracer(tr))
	inner := NewMockTracer()
	once := NewSinkTracer(inner)
	assert.Same(t, once, NewSinkTracer(once), "wrapping twice returns the same wrapper")
	assert.Same(t, inner, UnwrapTracer(once))
}

// TestSpan_SnapshotIsIndependent: a snapshot shares no maps with the original.
func TestSpan_SnapshotIsIndependent(t *testing.T) {
	s := &Span{TraceID: "t", SpanID: "s", Attributes: map[string]interface{}{"a": 1},
		ResourceAttributes: map[string]string{"r": "x"},
		Events:             []Event{{Name: "e", Attributes: map[string]interface{}{"k": "v"}}}}
	s.SetAttribute(AttrSessionID, "sess-1")
	c := s.Snapshot()
	s.Attributes["a"] = 2
	s.ResourceAttributes["r"] = "y"
	s.Events[0].Attributes["k"] = "changed"
	assert.Equal(t, 1, c.Attributes["a"])
	assert.Equal(t, "x", c.ResourceAttributes["r"])
	assert.Equal(t, "v", c.Events[0].Attributes["k"])
	assert.Equal(t, "sess-1", c.Attributes[AttrSessionID])
	assert.Nil(t, (*Span)(nil).Snapshot())
}
