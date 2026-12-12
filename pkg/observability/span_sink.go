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
	"sync/atomic"
)

// SpanSink receives every span when it ends, with the context the span was
// started in (which carries the caller identity of the request, if any).
// Implementations must not block and must not mutate the span.
type SpanSink interface {
	SpanEnded(ctx context.Context, span *Span)
}

// SinkTracer wraps the process's Tracer and reports each ended span to one
// attached SpanSink. It does not change how the wrapped tracer creates,
// records or exports spans: every call is delegated unchanged, so the
// configured backend (embedded, Hawk, OTLP or no-op) still sees each span
// exactly once. Until a sink is attached it only delegates.
//
// The server attaches its native trace store as the sink, so GetTrace can
// return a request's whole span tree and not only the spans it records itself.
type SinkTracer struct {
	inner  Tracer
	sink   atomic.Pointer[sinkHolder]
	starts sync.Map // *Span -> context.Context it was started in
}

type sinkHolder struct{ sink SpanSink }

// NewSinkTracer wraps inner. A nil inner yields a no-op tracer.
func NewSinkTracer(inner Tracer) *SinkTracer {
	if inner == nil {
		inner = NewNoOpTracer()
	}
	if already, ok := inner.(*SinkTracer); ok {
		return already
	}
	return &SinkTracer{inner: inner}
}

// SetSink attaches (or, with nil, detaches) the sink.
func (t *SinkTracer) SetSink(sink SpanSink) {
	if sink == nil {
		t.sink.Store(nil)
		return
	}
	t.sink.Store(&sinkHolder{sink: sink})
}

// Unwrap returns the wrapped tracer.
func (t *SinkTracer) Unwrap() Tracer { return t.inner }

// StartSpan delegates and remembers the starting context while a sink is
// attached, so the sink learns the caller identity when the span ends.
func (t *SinkTracer) StartSpan(ctx context.Context, name string, opts ...SpanOption) (context.Context, *Span) {
	newCtx, span := t.inner.StartSpan(ctx, name, opts...)
	if span != nil && t.sink.Load() != nil {
		if ctx == nil {
			ctx = context.Background()
		}
		t.starts.Store(span, ctx)
	}
	return newCtx, span
}

// EndSpan delegates, then reports the ended span to the sink.
func (t *SinkTracer) EndSpan(span *Span) {
	t.inner.EndSpan(span)
	if span == nil {
		return
	}
	started, _ := t.starts.LoadAndDelete(span)
	h := t.sink.Load()
	if h == nil {
		return
	}
	ctx, _ := started.(context.Context)
	if ctx == nil {
		ctx = context.Background()
	}
	h.sink.SpanEnded(ctx, span)
}

// RecordMetric delegates.
func (t *SinkTracer) RecordMetric(name string, value float64, labels map[string]string) {
	t.inner.RecordMetric(name, value, labels)
}

// RecordEvent delegates.
func (t *SinkTracer) RecordEvent(ctx context.Context, name string, attributes map[string]interface{}) {
	t.inner.RecordEvent(ctx, name, attributes)
}

// Flush delegates.
func (t *SinkTracer) Flush(ctx context.Context) error { return t.inner.Flush(ctx) }

// UnwrapTracer returns the tracer a SinkTracer wraps, or t itself.
func UnwrapTracer(t Tracer) Tracer {
	if s, ok := t.(*SinkTracer); ok {
		return s.inner
	}
	return t
}

// Snapshot returns an independent copy of the span: attribute maps and
// events are copied, so later changes to the original (or to the copy) do
// not affect the other. Use it to keep a span after EndSpan.
func (s *Span) Snapshot() *Span {
	if s == nil {
		return nil
	}
	c := &Span{
		TraceID:     s.TraceID,
		SpanID:      s.SpanID,
		ParentID:    s.ParentID,
		Name:        s.Name,
		StartTime:   s.StartTime,
		EndTime:     s.EndTime,
		Duration:    s.Duration,
		Status:      s.Status,
		notRecorded: s.notRecorded,
	}
	if s.Attributes != nil {
		c.Attributes = make(map[string]interface{}, len(s.Attributes))
		for k, v := range s.Attributes {
			c.Attributes[k] = v
		}
	}
	if s.ResourceAttributes != nil {
		c.ResourceAttributes = make(map[string]string, len(s.ResourceAttributes))
		for k, v := range s.ResourceAttributes {
			c.ResourceAttributes[k] = v
		}
	}
	if s.Events != nil {
		c.Events = make([]Event, len(s.Events))
		for i, e := range s.Events {
			c.Events[i] = Event{Timestamp: e.Timestamp, Name: e.Name}
			if e.Attributes != nil {
				c.Events[i].Attributes = make(map[string]interface{}, len(e.Attributes))
				for k, v := range e.Attributes {
					c.Events[i].Attributes[k] = v
				}
			}
		}
	}
	if sid := s.sessionID.Load(); sid != nil {
		v := *sid
		c.sessionID.Store(&v)
	}
	return c
}
