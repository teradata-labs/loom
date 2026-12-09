// Copyright 2026 Teradata
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

// Package observability provides embedded trace storage for in-process observability.
//
// EmbeddedTracer stores traces in-process using self-contained storage (memory or SQLite),
// providing high-performance tracing without external dependencies.
package observability

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/teradata-labs/loom/pkg/observability/storage"
	"go.uber.org/zap"
)

// EmbeddedConfig configures the embedded tracer
type EmbeddedConfig struct {
	// StorageType: "memory" (default) or "sqlite"
	StorageType string

	// SQLitePath: Path to SQLite database file (required if StorageType = "sqlite")
	SQLitePath string

	// MaxMemoryTraces: Maximum traces to keep in memory storage (default: 10,000)
	MaxMemoryTraces int

	// Logger for embedded tracer (optional)
	Logger *zap.Logger

	// FlushInterval: How often to flush metrics (default: 30s)
	FlushInterval time.Duration
}

// DefaultEmbeddedConfig returns sensible defaults for embedded mode
func DefaultEmbeddedConfig() *EmbeddedConfig {
	return &EmbeddedConfig{
		StorageType:     "memory",
		MaxMemoryTraces: 10000,
		FlushInterval:   30 * time.Second,
	}
}

// EmbeddedTracerOption configures an EmbeddedTracer.
type EmbeddedTracerOption func(*EmbeddedTracer)

// WithSpanExporter attaches a SpanExporter to the EmbeddedTracer.
// The exporter receives completed spans on EndSpan in addition to the
// embedded storage. This enables exporting spans to external systems
// (e.g., PostgreSQL via CloudSpanExporter) while keeping local storage.
func WithSpanExporter(exporter SpanExporter) EmbeddedTracerOption {
	return func(t *EmbeddedTracer) {
		t.spanExporter = exporter
	}
}

// WithDefaultResourceAttributes sets resource attributes that are
// automatically applied to every span created by this tracer.
func WithDefaultResourceAttributes(attrs map[string]string) EmbeddedTracerOption {
	return func(t *EmbeddedTracer) {
		t.defaultResourceAttrs = attrs
	}
}

// EmbeddedTracer implements Tracer interface using embedded storage
type EmbeddedTracer struct {
	storage              storage.Storage
	config               *EmbeddedConfig
	logger               *zap.Logger
	mu                   sync.RWMutex
	activeSpans          map[string]*Span
	closed               bool
	flushTicker          *time.Ticker
	flushDone            chan struct{}
	currentEvalID        string // Current evaluation session
	spanExporter         SpanExporter
	defaultResourceAttrs map[string]string
}

// NewEmbeddedTracer creates a new embedded tracer with in-process storage.
// Options can be used to attach a SpanExporter or set default resource attributes.
func NewEmbeddedTracer(config *EmbeddedConfig, opts ...EmbeddedTracerOption) (*EmbeddedTracer, error) {
	if config == nil {
		config = DefaultEmbeddedConfig()
	}

	// Create logger if not provided
	logger := config.Logger
	if logger == nil {
		var err error
		logger, err = zap.NewProduction()
		if err != nil {
			return nil, fmt.Errorf("failed to create logger: %w", err)
		}
	}

	// Create storage based on type
	storageConfig := &storage.StorageConfig{
		Type:            config.StorageType,
		Path:            config.SQLitePath,
		MaxMemoryTraces: config.MaxMemoryTraces,
	}

	if config.StorageType == "sqlite" {
		if config.SQLitePath == "" {
			return nil, fmt.Errorf("sqlite_path required when storage_type = 'sqlite'")
		}
	}

	stor, err := storage.NewStorage(storageConfig)
	if err != nil {
		return nil, fmt.Errorf("failed to create storage: %w", err)
	}

	tracer := &EmbeddedTracer{
		storage:     stor,
		config:      config,
		logger:      logger,
		activeSpans: make(map[string]*Span),
		flushDone:   make(chan struct{}),
	}

	// Apply options
	for _, opt := range opts {
		opt(tracer)
	}

	// Start flush ticker for periodic metrics updates
	if config.FlushInterval > 0 {
		tracer.flushTicker = time.NewTicker(config.FlushInterval)
		go tracer.flushLoop()
	}

	logger.Info("embedded tracer initialized",
		zap.String("storage_type", config.StorageType),
		zap.String("sqlite_path", config.SQLitePath),
		zap.Bool("has_span_exporter", tracer.spanExporter != nil),
	)

	return tracer, nil
}

// NewEmbeddedHawkTracer is deprecated - use NewEmbeddedTracer instead.
// Kept for backward compatibility.
func NewEmbeddedHawkTracer(config *EmbeddedConfig) (*EmbeddedTracer, error) {
	return NewEmbeddedTracer(config)
}

// StartSpan creates a new tracing span
func (t *EmbeddedTracer) StartSpan(ctx context.Context, name string, opts ...SpanOption) (context.Context, *Span) {
	t.mu.Lock()
	defer t.mu.Unlock()

	if t.closed {
		// Return no-op span if closed
		return NewNoOpTracer().StartSpan(ctx, name, opts...)
	}

	// Determine trace ID: parent > context override > new UUID
	traceID := uuid.New().String()
	if override := traceIDFromContextOverride(ctx); override != "" {
		traceID = override
	}

	// Create span
	span := &Span{
		TraceID:    traceID,
		SpanID:     uuid.New().String(),
		Name:       name,
		StartTime:  time.Now(),
		Attributes: make(map[string]interface{}),
	}

	// Apply default resource attributes
	if len(t.defaultResourceAttrs) > 0 {
		span.ResourceAttributes = make(map[string]string, len(t.defaultResourceAttrs))
		for k, v := range t.defaultResourceAttrs {
			span.ResourceAttributes[k] = v
		}
	}

	// Apply options (may override resource attributes)
	for _, opt := range opts {
		opt(span)
	}

	// Link to parent if exists (parent trace ID takes priority)
	if parent := SpanFromContext(ctx); parent != nil {
		span.TraceID = parent.TraceID
		span.ParentID = parent.SpanID
		// Inherit resource attributes from parent when child has none set
		if len(parent.ResourceAttributes) > 0 && len(span.ResourceAttributes) == 0 {
			span.ResourceAttributes = make(map[string]string, len(parent.ResourceAttributes))
			for k, v := range parent.ResourceAttributes {
				span.ResourceAttributes[k] = v
			}
		}
	}

	// Store active span
	t.activeSpans[span.SpanID] = span

	// Add span to context
	newCtx := ContextWithSpan(ctx, span)

	return newCtx, span
}

// EndSpan completes a tracing span and stores it.
// The span exporter is called after releasing the lock to avoid blocking
// concurrent StartSpan/EndSpan calls during potentially slow network I/O.
func (t *EmbeddedTracer) EndSpan(span *Span) {
	if span == nil {
		return
	}

	t.mu.Lock()

	if t.closed {
		t.mu.Unlock()
		return
	}

	// Calculate duration
	span.EndTime = time.Now()
	span.Duration = span.EndTime.Sub(span.StartTime)

	// Remove from active spans
	delete(t.activeSpans, span.SpanID)

	// Convert to storage EvalRun format for embedded storage
	evalRun := t.spanToEvalRun(span)

	// Capture exporter ref (set once at construction, safe to read under lock)
	exporter := t.spanExporter

	t.mu.Unlock()

	// Store in embedded storage (outside lock — storage has its own synchronization)
	ctx := context.Background()
	if err := t.storage.CreateEvalRun(ctx, evalRun); err != nil {
		t.logger.Error("failed to store eval run",
			zap.String("span_id", span.SpanID),
			zap.Error(err),
		)
	}

	// Export to external exporter if configured (outside lock to avoid
	// blocking concurrent spans during potentially slow network I/O)
	if exporter != nil {
		if err := exporter.ExportSpans(ctx, []*Span{span}); err != nil {
			t.logger.Error("failed to export span",
				zap.String("span_id", span.SpanID),
				zap.Error(err),
			)
		}
	}

	t.logger.Debug("span completed",
		zap.String("span_id", span.SpanID),
		zap.String("operation", span.Name),
		zap.Duration("duration", span.Duration),
	)
}

// spanToEvalRun converts a Span to storage EvalRun format
func (t *EmbeddedTracer) spanToEvalRun(span *Span) *storage.EvalRun {
	// Extract metadata from span attributes
	query, _ := span.Attributes["query"].(string)
	model, _ := span.Attributes[AttrLLMModel].(string)
	response, _ := span.Attributes["response"].(string)
	sessionID, _ := span.Attributes[AttrSessionID].(string)

	// Success based on status
	success := span.Status.Code != StatusError
	errorMsg := ""
	if !success {
		errorMsg = span.Status.Message
	}

	// Token count - check multiple possible attribute names
	tokenCount := int32(0)
	// The stored total is the types.Usage total the span recorded (see
	// AttrLLMUsageStoredTotal), so a reported total that differs from it does
	// not change the store or its aggregates.
	if tokens, ok := span.Attributes[AttrLLMUsageStoredTotal].(int); ok {
		tokenCount = safeInt32(tokens)
	} else if tokens, ok := span.Attributes["llm.tokens.total"].(int); ok {
		tokenCount = safeInt32(tokens)
	} else if tokens, ok := span.Attributes["llm.tokens.total"].(int32); ok {
		tokenCount = tokens
	} else if tokens, ok := span.Attributes["llm.tokens.total"].(float64); ok {
		tokenCount = safeInt32FromFloat64(tokens)
	} else if tokens, ok := span.Attributes["token_count"].(int); ok {
		tokenCount = safeInt32(tokens)
	} else if tokens, ok := span.Attributes["token_count"].(int32); ok {
		tokenCount = tokens
	} else if tokens, ok := span.Attributes[AttrLLMUsageEstimateTotal].(int); ok {
		// A total the provider did not report is left off the span as a
		// token count; when the client estimated it (the stream chunk-count
		// fallback), the estimate keeps the stored count, and the SUM/AVG
		// over it, what they were before usage provenance.
		tokenCount = safeInt32(tokens)
	}

	// Serialize configuration
	configJSON, _ := json.Marshal(span.Attributes)

	return &storage.EvalRun{
		ID:                span.SpanID,
		EvalID:            t.getCurrentEvalID(),
		Query:             query,
		Model:             model,
		ConfigurationJSON: string(configJSON),
		Response:          response,
		ExecutionTimeMS:   span.Duration.Milliseconds(),
		TokenCount:        tokenCount,
		Success:           success,
		ErrorMessage:      errorMsg,
		SessionID:         sessionID,
		Timestamp:         span.StartTime.Unix(),
	}
}

// getCurrentEvalID returns the current evaluation ID (or creates one)
func (t *EmbeddedTracer) getCurrentEvalID() string {
	if t.currentEvalID != "" {
		return t.currentEvalID
	}

	// Create a default eval for this session
	evalID := fmt.Sprintf("loom-session-%d", time.Now().Unix())
	t.currentEvalID = evalID

	eval := &storage.Eval{
		ID:        evalID,
		Name:      "Loom Agent Session",
		Suite:     "embedded",
		Status:    "running",
		CreatedAt: time.Now().Unix(),
	}

	ctx := context.Background()
	if err := t.storage.CreateEval(ctx, eval); err != nil {
		t.logger.Warn("failed to create eval",
			zap.String("eval_id", evalID),
			zap.Error(err),
		)
	}

	return evalID
}

// SetEvalID sets the current evaluation ID for grouping traces
func (t *EmbeddedTracer) SetEvalID(evalID string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.currentEvalID = evalID
}

// RecordMetric records a point-in-time metric
func (t *EmbeddedTracer) RecordMetric(name string, value float64, labels map[string]string) {
	t.logger.Debug("metric recorded",
		zap.String("name", name),
		zap.Float64("value", value),
		zap.Any("labels", labels),
	)
}

// RecordEvent records a standalone event
func (t *EmbeddedTracer) RecordEvent(ctx context.Context, name string, attributes map[string]interface{}) {
	t.logger.Debug("event recorded",
		zap.String("name", name),
		zap.Any("attributes", attributes),
	)
}

// Flush forces a metrics update for the current evaluation
func (t *EmbeddedTracer) Flush(ctx context.Context) error {
	t.mu.RLock()
	evalID := t.currentEvalID
	t.mu.RUnlock()

	if evalID == "" {
		return nil // No active eval
	}

	// Calculate metrics for current eval
	metrics, err := t.storage.CalculateEvalMetrics(ctx, evalID)
	if err != nil {
		return fmt.Errorf("failed to calculate metrics: %w", err)
	}

	// Update metrics
	if err := t.storage.UpsertEvalMetrics(ctx, metrics); err != nil {
		return fmt.Errorf("failed to update metrics: %w", err)
	}

	t.logger.Debug("metrics flushed",
		zap.String("eval_id", evalID),
		zap.Float64("success_rate", metrics.SuccessRate),
		zap.Int32("total_runs", metrics.TotalRuns),
	)

	return nil
}

// flushLoop periodically flushes metrics
func (t *EmbeddedTracer) flushLoop() {
	for {
		select {
		case <-t.flushTicker.C:
			if err := t.Flush(context.Background()); err != nil {
				t.logger.Error("periodic flush failed", zap.Error(err))
			}
		case <-t.flushDone:
			return
		}
	}
}

// Close shuts down the embedded tracer
func (t *EmbeddedTracer) Close() error {
	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		return nil
	}
	t.closed = true

	// Stop flush ticker
	if t.flushTicker != nil {
		t.flushTicker.Stop()
		close(t.flushDone)
	}

	evalID := t.currentEvalID
	t.mu.Unlock()

	// Final flush (must release lock first to avoid deadlock)
	if evalID != "" {
		ctx := context.Background()
		if err := t.Flush(ctx); err != nil {
			t.logger.Error("final flush failed", zap.Error(err))
		}

		// Mark eval as completed
		if err := t.storage.UpdateEvalStatus(ctx, evalID, "completed"); err != nil {
			t.logger.Error("failed to update eval status", zap.Error(err))
		}
	}

	// Flush and shutdown span exporter if configured (with timeout to avoid hanging)
	if t.spanExporter != nil {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		if err := t.spanExporter.ForceFlush(shutdownCtx); err != nil {
			t.logger.Error("failed to flush span exporter", zap.Error(err))
		}
		if err := t.spanExporter.Shutdown(shutdownCtx); err != nil {
			t.logger.Error("failed to shutdown span exporter", zap.Error(err))
		}
		cancel()
	}

	// Close storage
	if err := t.storage.Close(); err != nil {
		t.logger.Error("failed to close storage", zap.Error(err))
		return err
	}

	t.logger.Info("embedded tracer closed")
	return nil
}

// GetStorage returns the underlying storage (for testing/inspection)
func (t *EmbeddedTracer) GetStorage() storage.Storage {
	return t.storage
}

// Compile-time interface check
var _ Tracer = (*EmbeddedTracer)(nil)

// safeInt32 converts an int to int32, capping at MaxInt32/MinInt32 to prevent overflow.
// This is a local copy to avoid import cycle with pkg/types.
func safeInt32(n int) int32 {
	const maxInt32 = 2147483647  // math.MaxInt32
	const minInt32 = -2147483648 // math.MinInt32
	if n > maxInt32 {
		return maxInt32
	}
	if n < minInt32 {
		return minInt32
	}
	return int32(n) // #nosec G115 -- bounds checked above
}

// safeInt32FromFloat64 converts a float64 to int32, capping at MaxInt32/MinInt32 to prevent overflow.
// This is a local copy to avoid import cycle with pkg/types.
func safeInt32FromFloat64(f float64) int32 {
	const maxInt32 = 2147483647  // math.MaxInt32
	const minInt32 = -2147483648 // math.MinInt32
	if f > maxInt32 {
		return maxInt32
	}
	if f < minInt32 {
		return minInt32
	}
	return int32(f) // #nosec G115 -- bounds checked above
}
