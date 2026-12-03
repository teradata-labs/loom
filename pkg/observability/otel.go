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
	"bytes"
	"context"
	"crypto/rand"
	"encoding"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"reflect"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	oteltrace "go.opentelemetry.io/otel/trace"
	"go.uber.org/zap"
)

// rootTraceIDOverrideKey carries a validated ContextWithTraceID override from
// OTelTracer.StartSpan to loomIDGenerator for a root span.
type rootTraceIDOverrideKey struct{}

// loomIDGenerator is an sdktrace.IDGenerator that honors a valid 32-hex
// ContextWithTraceID override on a root span without installing a synthetic
// remote parent SpanContext. The SDK calls NewIDs only for spans without a
// valid parent, so the override never splits a child from its parent's trace.
type loomIDGenerator struct{}

func (loomIDGenerator) NewIDs(ctx context.Context) (oteltrace.TraceID, oteltrace.SpanID) {
	var tid oteltrace.TraceID
	if override, ok := ctx.Value(rootTraceIDOverrideKey{}).(oteltrace.TraceID); ok && override.IsValid() {
		tid = override
	} else {
		_, _ = rand.Read(tid[:])
		if !tid.IsValid() {
			tid[0] = 1
		}
	}
	return tid, newRandomSpanID()
}

func (loomIDGenerator) NewSpanID(_ context.Context, _ oteltrace.TraceID) oteltrace.SpanID {
	return newRandomSpanID()
}

func newRandomSpanID() oteltrace.SpanID {
	var sid oteltrace.SpanID
	_, _ = rand.Read(sid[:])
	if !sid.IsValid() {
		sid[0] = 1
	}
	return sid
}

// OTelTracer exports Loom spans to any OTLP HTTP endpoint.
// It bridges Loom's internal span model to the OTel SDK, translating
// attributes to GenAI semantic conventions on export.
type OTelTracer struct {
	provider            *sdktrace.TracerProvider
	tracer              oteltrace.Tracer
	activeSpans         sync.Map // loom SpanID (string) → oteltrace.Span
	privacy             PrivacyConfig
	invalidOverrideOnce sync.Once
}

// NewOTelTracer creates a tracer that exports via OTLP HTTP.
// Returns an error if the endpoint is empty or the exporter cannot be created.
func NewOTelTracer(cfg OTelConfig) (*OTelTracer, error) {
	cfg = resolveOTelConfig(cfg)
	if cfg.Endpoint == "" {
		return nil, fmt.Errorf("otlp_endpoint is required (set OTEL_EXPORTER_OTLP_TRACES_ENDPOINT or observability.otlp_endpoint)")
	}

	exporterOpts := []otlptracehttp.Option{
		otlptracehttp.WithEndpointURL(cfg.Endpoint),
		otlptracehttp.WithTimeout(cfg.Timeout),
	}
	if len(cfg.Headers) > 0 {
		exporterOpts = append(exporterOpts, otlptracehttp.WithHeaders(cfg.Headers))
	}
	if cfg.Insecure {
		exporterOpts = append(exporterOpts, otlptracehttp.WithInsecure())
	}

	exporter, err := otlptracehttp.New(context.Background(), exporterOpts...)
	if err != nil {
		return nil, fmt.Errorf("creating OTLP exporter: %w", err)
	}

	resAttrs := []attribute.KeyValue{
		attribute.String("service.name", cfg.ServiceName),
	}
	if cfg.ServiceVersion != "" {
		resAttrs = append(resAttrs, attribute.String("service.version", cfg.ServiceVersion))
	}
	res, err := resource.New(context.Background(), resource.WithAttributes(resAttrs...))
	if err != nil {
		return nil, fmt.Errorf("creating OTel resource: %w", err)
	}

	batchProcessor := sdktrace.NewBatchSpanProcessor(exporter,
		sdktrace.WithMaxExportBatchSize(cfg.MaxBatchSize),
		sdktrace.WithBatchTimeout(cfg.FlushInterval),
	)
	processor := newFilteringSpanProcessor(batchProcessor, cfg.SpanFilter)

	provider := sdktrace.NewTracerProvider(
		sdktrace.WithSpanProcessor(processor),
		sdktrace.WithResource(res),
		sdktrace.WithSampler(sdktrace.AlwaysSample()),
		sdktrace.WithIDGenerator(loomIDGenerator{}),
	)

	return &OTelTracer{
		provider: provider,
		tracer:   provider.Tracer("loom"),
		privacy:  cfg.Privacy,
	}, nil
}

// StartSpan creates a Loom span and a paired OTel span.
// The Loom span is placed in the returned context for downstream context propagation.
func (t *OTelTracer) StartSpan(ctx context.Context, name string, opts ...SpanOption) (context.Context, *Span) {
	// TraceID and SpanID are set from the exported OTel span below.
	loomSpan := &Span{
		Name:       name,
		StartTime:  time.Now(),
		Attributes: make(map[string]interface{}),
	}
	for _, opt := range opts {
		opt(loomSpan)
	}

	// Link to parent Loom span if present; otherwise honor a valid 32-hex
	// ContextWithTraceID override, or record an invalid one on the root span.
	otelCtx := ctx
	if parent := SpanFromContext(ctx); parent != nil {
		loomSpan.TraceID = parent.TraceID
		loomSpan.ParentID = parent.SpanID
		inheritParentSessionID(loomSpan, parent)
		if len(parent.ResourceAttributes) > 0 && len(loomSpan.ResourceAttributes) == 0 {
			loomSpan.ResourceAttributes = make(map[string]string, len(parent.ResourceAttributes))
			for k, v := range parent.ResourceAttributes {
				loomSpan.ResourceAttributes[k] = v
			}
		}
		// Prefer the live SDK span. Synthetic context is only valid when the
		// parent originated outside this tracer and is not active locally.
		if raw, ok := t.activeSpans.Load(parent.SpanID); ok {
			if activeParent, ok := raw.(oteltrace.Span); ok {
				otelCtx = oteltrace.ContextWithSpan(ctx, activeParent)
			}
		} else if psc, ok := buildOTelSpanContext(parent.TraceID, parent.SpanID); ok {
			otelCtx = oteltrace.ContextWithRemoteSpanContext(ctx, psc)
		}
	} else if override := traceIDFromContextOverride(ctx); override != "" {
		if tid, err := oteltrace.TraceIDFromHex(strings.ToLower(override)); err == nil && tid.IsValid() {
			// Drop any SDK span already in ctx so the SDK starts a true root
			// and asks loomIDGenerator for its IDs.
			otelCtx = oteltrace.ContextWithSpanContext(ctx, oteltrace.SpanContext{})
			otelCtx = context.WithValue(otelCtx, rootTraceIDOverrideKey{}, tid)
		} else {
			t.invalidOverrideOnce.Do(func() {
				zap.L().Debug("OTelTracer ignoring invalid ContextWithTraceID override; recording in loom.trace_id_override",
					zap.String("trace_id_override", override))
			})
			loomSpan.SetAttribute("loom.trace_id_override", override)
		}
	}

	otelCtx, otelSpan := t.tracer.Start(otelCtx, name,
		oteltrace.WithTimestamp(loomSpan.StartTime),
		oteltrace.WithSpanKind(spanKindFor(name)),
	)

	// Adopt the exported IDs so TraceIDFromContext, response trace IDs and
	// late children (spans started after their parent ended, which take the
	// buildOTelSpanContext path above) all name the trace the backend stores.
	sc := otelSpan.SpanContext()
	loomSpan.TraceID = sc.TraceID().String()
	loomSpan.SpanID = sc.SpanID().String()
	t.activeSpans.Store(loomSpan.SpanID, otelSpan)

	return ContextWithSpan(otelCtx, loomSpan), loomSpan
}

// inheritParentSessionID copies the parent's session.id onto child when the
// child has none. It reads the parent's atomically cached value (see
// Span.SetAttribute), so it does not race with a concurrent SetAttribute on
// the parent. A session.id set on the parent after the child started does not
// reach the child.
func inheritParentSessionID(child, parent *Span) {
	if child == nil || parent == nil {
		return
	}
	if child.sessionID.Load() != nil {
		return
	}
	if _, has := child.Attributes[AttrSessionID]; has {
		return
	}
	if sid := parent.sessionID.Load(); sid != nil && *sid != "" {
		child.SetAttribute(AttrSessionID, *sid)
	}
}

// EndSpan completes the span: calculates duration, applies privacy redaction,
// translates attributes to gen_ai.* semconv, and ends the OTel span.
func (t *OTelTracer) EndSpan(span *Span) {
	if span == nil {
		return
	}
	span.EndTime = time.Now()
	span.Duration = span.EndTime.Sub(span.StartTime)

	raw, ok := t.activeSpans.LoadAndDelete(span.SpanID)
	if !ok {
		return
	}
	otelSpan, _ := raw.(oteltrace.Span)

	redacted := redactOTelSpan(span, t.privacy)

	// Export span attributes: gen_ai.* mapping, OpenInference pass-through and
	// derived attributes, one per key in key order.
	attrs, invalid := exportAttributes(redacted.Name, redacted.Attributes)
	for _, v := range invalid {
		reportInvalidAttribute("span", v)
	}
	otelSpan.SetAttributes(attrs...)

	// Forward resource attributes (service.name, agent.id, session.id, etc.).
	for k, v := range redacted.ResourceAttributes {
		otelSpan.SetAttributes(attribute.String(k, v))
	}

	// Forward span events.
	for _, ev := range redacted.Events {
		evAttrs := make([]attribute.KeyValue, 0, len(ev.Attributes))
		for k, v := range ev.Attributes {
			attr, err := toOTelAttr(k, v)
			if err != nil {
				reportInvalidAttribute("event", v)
				continue
			}
			evAttrs = append(evAttrs, attr)
		}
		otelSpan.AddEvent(ev.Name,
			oteltrace.WithTimestamp(ev.Timestamp),
			oteltrace.WithAttributes(evAttrs...),
		)
	}

	// Set span status.
	switch redacted.Status.Code {
	case StatusError:
		otelSpan.SetStatus(codes.Error, redacted.Status.Message)
	case StatusOK:
		otelSpan.SetStatus(codes.Ok, "")
	}

	otelSpan.End(oteltrace.WithTimestamp(span.EndTime))
}

// RecordMetric is a no-op. Metrics export via OTLP is not in scope for this release.
// Backends can derive aggregate metrics from span attributes (tokens, cost, latency).
func (t *OTelTracer) RecordMetric(_ string, _ float64, _ map[string]string) {}

// RecordEvent is a no-op. Point-in-time events should be attached to spans via span.AddEvent.
func (t *OTelTracer) RecordEvent(_ context.Context, _ string, _ map[string]interface{}) {}

// Flush forces immediate export of all buffered spans and blocks until done.
func (t *OTelTracer) Flush(ctx context.Context) error {
	return t.provider.ForceFlush(ctx)
}

// Shutdown gracefully drains buffered spans and stops the exporter.
// Call this on server shutdown after Flush.
func (t *OTelTracer) Shutdown(ctx context.Context) error {
	return t.provider.Shutdown(ctx)
}

// buildOTelSpanContext constructs an OTel SpanContext from a parent span's
// Loom IDs. StartSpan uses it only for a parent that is not active in this
// tracer (one started by another tracer, or ended before the child started);
// a parent that is active is linked through its live SDK span instead.
//
// It accepts both ID forms a parent can carry: the 32-hex trace ID and 16-hex
// span ID that OTelTracer adopts from the SDK, and the dashed UUIDs of the
// other tracers (e.g. "550e8400-e29b-41d4-a716-446655440000"), which yield 32
// hex chars once the dashes are removed. The span ID uses the first 16 hex
// chars.
func buildOTelSpanContext(loomTraceID, loomSpanID string) (oteltrace.SpanContext, bool) {
	tHex := strings.ReplaceAll(loomTraceID, "-", "")
	sHex := strings.ReplaceAll(loomSpanID, "-", "")

	if len(tHex) < 32 || len(sHex) < 16 {
		return oteltrace.SpanContext{}, false
	}

	tBytes, err := hex.DecodeString(tHex[:32])
	if err != nil {
		return oteltrace.SpanContext{}, false
	}
	sBytes, err := hex.DecodeString(sHex[:16])
	if err != nil {
		return oteltrace.SpanContext{}, false
	}

	var traceID oteltrace.TraceID
	var spanID oteltrace.SpanID
	copy(traceID[:], tBytes)
	copy(spanID[:], sBytes)

	sc := oteltrace.NewSpanContext(oteltrace.SpanContextConfig{
		TraceID:    traceID,
		SpanID:     spanID,
		TraceFlags: oteltrace.FlagsSampled,
		Remote:     false,
	})
	return sc, sc.IsValid()
}

// RedactSpan returns span with the configured privacy rules applied to a copy
// of its attributes, events and status. Allowed and resource attributes are
// left unchanged. Unsupported values are omitted and reported to OpenTelemetry.
func RedactSpan(span *Span, cfg PrivacyConfig) *Span {
	if span == nil {
		return nil
	}
	return redactOTelSpan(span, cfg)
}

func redactOTelSpan(span *Span, cfg PrivacyConfig) *Span {
	if !cfg.RedactCredentials && !cfg.RedactPII {
		return span
	}

	redacted := Span{
		TraceID:            span.TraceID,
		SpanID:             span.SpanID,
		ParentID:           span.ParentID,
		Name:               span.Name,
		ResourceAttributes: span.ResourceAttributes,
		StartTime:          span.StartTime,
		EndTime:            span.EndTime,
		Duration:           span.Duration,
		Status:             span.Status,
	}
	redacted.Attributes = make(map[string]interface{}, len(span.Attributes))
	for k, v := range span.Attributes {
		redacted.Attributes[k] = v
	}
	redacted.Events = make([]Event, len(span.Events))
	for i, event := range span.Events {
		redacted.Events[i] = event
		redacted.Events[i].Attributes = make(map[string]interface{}, len(event.Attributes))
		for k, v := range event.Attributes {
			redacted.Events[i].Attributes[k] = v
		}
	}
	span = &redacted

	allowed := make(map[string]bool, len(cfg.AllowedAttributes))
	for _, k := range cfg.AllowedAttributes {
		allowed[k] = true
	}

	redacted := *span
	redacted.Attributes = redactAttributes(span.Attributes, cfg, allowed, "span")
	redacted.Events = make([]Event, len(span.Events))
	for i, event := range span.Events {
		redacted.Events[i] = event
		redacted.Events[i].Attributes = redactAttributes(event.Attributes, cfg, allowed, "event")
	}
	redacted.Status.Message = redactConfiguredString(span.Status.Message, cfg)
	return &redacted
}

func redactAttributes(attrs map[string]interface{}, cfg PrivacyConfig, allowed map[string]bool, scope string) map[string]interface{} {
	out := make(map[string]interface{}, len(attrs))
	for key, value := range attrs {
		if allowed[key] {
			out[key] = value
			continue
		}
		if cfg.RedactCredentials && isCredentialPair(key, value) {
			continue
		}
		clean, err := redactAttributeValue(value, cfg)
		if err != nil {
			reportInvalidAttribute(scope, value)
			continue
		}
		out[key] = clean
	}
	return out
}

func redactConfiguredString(s string, cfg PrivacyConfig) string {
	switch {
	case cfg.RedactCredentials && cfg.RedactPII:
		return RedactText(s)
	case cfg.RedactCredentials:
		return redactCredentialString(s)
	case cfg.RedactPII:
		return redactPIIString(s)
	default:
		return s
	}
}

// redactAttributeValue normalizes JSON-marshalable composite values before
// walking them, so typed maps and slices are inspected at every depth.
func redactAttributeValue(value interface{}, cfg PrivacyConfig) (interface{}, error) {
	switch v := value.(type) {
	case nil, bool, int, int32, int64:
		return value, nil
	case float32:
		if math.IsNaN(float64(v)) || math.IsInf(float64(v), 0) {
			return nil, fmt.Errorf("non-finite float")
		}
		return value, nil
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return nil, fmt.Errorf("non-finite float")
		}
		return value, nil
	case string:
		return redactConfiguredString(v, cfg), nil
	case []string:
		out := make([]string, len(v))
		for i, s := range v {
			out[i] = redactConfiguredString(s, cfg)
		}
		return out, nil
	case []int, []int64, []bool:
		// No text to redact; kept typed so they export as OTLP arrays.
		return value, nil
	case []float64:
		for _, f := range v {
			if math.IsNaN(f) || math.IsInf(f, 0) {
				return nil, fmt.Errorf("non-finite float")
			}
		}
		return value, nil
	default:
		if s, ok, err := attributeStringForm(value); ok {
			if err != nil {
				return nil, err
			}
			return redactConfiguredString(s, cfg), nil
		}
		if err := inspectAttributeValue(reflect.ValueOf(value), make(map[attributeVisit]struct{}), 0); err != nil {
			return nil, err
		}
		encoded, err := marshalAttributeJSON(value)
		if err != nil {
			return nil, err
		}
		decoder := json.NewDecoder(bytes.NewReader(encoded))
		decoder.UseNumber()
		var decoded interface{}
		if err := decoder.Decode(&decoded); err != nil {
			return nil, err
		}
		return redactJSONValue(decoded, cfg)
	}
}

type attributeVisit struct {
	typ    reflect.Type
	ptr    uintptr
	length int
}

const maxAttributeInspectionDepth = 10000

// Bytes would otherwise be base64-encoded before the redactor can inspect
// them. RawMessage is different: its contents are decoded as JSON below.
func inspectAttributeValue(value reflect.Value, seen map[attributeVisit]struct{}, depth int) error {
	if !value.IsValid() {
		return nil
	}
	if depth > maxAttributeInspectionDepth {
		return errors.New("attribute nesting exceeds inspection limit")
	}
	kind := value.Kind()
	if kind == reflect.Interface {
		if value.IsNil() {
			return nil
		}
		return inspectAttributeValue(value.Elem(), seen, depth+1)
	}
	if (kind == reflect.Slice || kind == reflect.Array) && value.Type().Elem().Kind() == reflect.Uint8 {
		if value.Type() == reflect.TypeOf(json.RawMessage(nil)) || value.Len() == 0 {
			return nil
		}
		return errors.New("cannot inspect opaque bytes")
	}
	switch kind {
	case reflect.Pointer, reflect.Map, reflect.Slice:
		if value.IsNil() {
			return nil
		}
		visit := attributeVisit{typ: value.Type(), ptr: value.Pointer()}
		if kind == reflect.Slice {
			visit.length = value.Len()
		}
		if _, ok := seen[visit]; ok {
			return nil
		}
		seen[visit] = struct{}{}
	}
	switch kind {
	case reflect.Pointer:
		return inspectAttributeValue(value.Elem(), seen, depth+1)
	case reflect.Map:
		iter := value.MapRange()
		for iter.Next() {
			if err := inspectAttributeValue(iter.Key(), seen, depth+1); err != nil {
				return err
			}
			if err := inspectAttributeValue(iter.Value(), seen, depth+1); err != nil {
				return err
			}
		}
	case reflect.Slice, reflect.Array:
		for i := 0; i < value.Len(); i++ {
			if err := inspectAttributeValue(value.Index(i), seen, depth+1); err != nil {
				return err
			}
		}
	case reflect.Struct:
		typ := value.Type()
		jsonMarshaler := reflect.TypeOf((*json.Marshaler)(nil)).Elem()
		textMarshaler := reflect.TypeOf((*encoding.TextMarshaler)(nil)).Elem()
		ptrType := reflect.PointerTo(typ)
		custom := typ.Implements(jsonMarshaler) || ptrType.Implements(jsonMarshaler) ||
			typ.Implements(textMarshaler) || ptrType.Implements(textMarshaler)
		for i := 0; i < value.NumField(); i++ {
			field := typ.Field(i)
			if !custom && ((!field.IsExported() && !field.Anonymous) || field.Tag.Get("json") == "-") {
				continue
			}
			if err := inspectAttributeValue(value.Field(i), seen, depth+1); err != nil {
				return err
			}
		}
	}
	return nil
}

func redactJSONValue(value interface{}, cfg PrivacyConfig) (interface{}, error) {
	switch v := value.(type) {
	case map[string]interface{}:
		out := make(map[string]interface{}, len(v))
		for key, child := range v {
			cleanKey := redactConfiguredString(key, cfg)
			if _, exists := out[cleanKey]; exists {
				return nil, errors.New("redacted attribute map keys collide")
			}
			if cfg.RedactCredentials && isCredentialPair(key, child) {
				out[cleanKey] = RedactedValue
			} else {
				cleanChild, err := redactJSONValue(child, cfg)
				if err != nil {
					return nil, err
				}
				out[cleanKey] = cleanChild
			}
		}
		return out, nil
	case []interface{}:
		for i, child := range v {
			cleanChild, err := redactJSONValue(child, cfg)
			if err != nil {
				return nil, err
			}
			v[i] = cleanChild
		}
		return v, nil
	case string:
		return redactConfiguredString(v, cfg), nil
	}
	return value, nil
}

func reportInvalidAttribute(scope string, value interface{}) {
	kind := "nil"
	if typ := reflect.TypeOf(value); typ != nil {
		kind = typ.Kind().String()
	}
	otel.Handle(fmt.Errorf("observability: omitted unsupported %s attribute (kind %s)", scope, kind))
}

// Ensure OTelTracer implements Tracer.
var _ Tracer = (*OTelTracer)(nil)

// filteringSpanProcessor wraps an inner SpanProcessor and only forwards spans
// whose names match the configured include prefixes.
// When IncludePrefixes is empty every span passes through unchanged.
type filteringSpanProcessor struct {
	inner    sdktrace.SpanProcessor
	prefixes []string
}

func newFilteringSpanProcessor(inner sdktrace.SpanProcessor, cfg SpanFilterConfig) sdktrace.SpanProcessor {
	if len(cfg.IncludePrefixes) == 0 {
		return inner
	}
	return &filteringSpanProcessor{inner: inner, prefixes: cfg.IncludePrefixes}
}

func (f *filteringSpanProcessor) matches(name string) bool {
	for _, p := range f.prefixes {
		if strings.HasPrefix(name, p) {
			return true
		}
	}
	return false
}

func (f *filteringSpanProcessor) OnStart(parent context.Context, s sdktrace.ReadWriteSpan) {
	if f.matches(s.Name()) {
		f.inner.OnStart(parent, s)
	}
}

func (f *filteringSpanProcessor) OnEnd(s sdktrace.ReadOnlySpan) {
	if f.matches(s.Name()) {
		f.inner.OnEnd(s)
	}
}

func (f *filteringSpanProcessor) Shutdown(ctx context.Context) error {
	return f.inner.Shutdown(ctx)
}

func (f *filteringSpanProcessor) ForceFlush(ctx context.Context) error {
	return f.inner.ForceFlush(ctx)
}
