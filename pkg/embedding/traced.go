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

package embedding

import (
	"context"

	"github.com/teradata-labs/loom/pkg/memory"
	"github.com/teradata-labs/loom/pkg/observability"
)

// TracedEmbedder wraps a memory.Embedder and records a span around each
// Embed and EmbedBatch call. Input text is never recorded; only the model,
// dimensions and input count.
type TracedEmbedder struct {
	inner  memory.Embedder
	tracer observability.Tracer
}

var _ memory.Embedder = (*TracedEmbedder)(nil)

// NewTracedEmbedder wraps inner. A nil tracer returns inner unchanged.
func NewTracedEmbedder(inner memory.Embedder, tracer observability.Tracer) memory.Embedder {
	if inner == nil || tracer == nil {
		return inner
	}
	return &TracedEmbedder{inner: inner, tracer: tracer}
}

// Embed embeds a single text inside an "embedding.embed" span.
func (t *TracedEmbedder) Embed(ctx context.Context, text string) ([]float32, error) {
	ctx, span := t.tracer.StartSpan(ctx, "embedding.embed",
		observability.WithAttribute("embedding.model", t.inner.Model()),
		observability.WithAttribute("embedding.dimensions", t.inner.Dimensions()),
		observability.WithAttribute("embedding.input_count", 1),
	)
	defer t.tracer.EndSpan(span)

	vec, err := t.inner.Embed(ctx, text)
	if err != nil {
		span.RecordError(err)
	}
	return vec, err
}

// EmbedBatch embeds several texts inside an "embedding.embed_batch" span.
func (t *TracedEmbedder) EmbedBatch(ctx context.Context, texts []string) ([][]float32, error) {
	ctx, span := t.tracer.StartSpan(ctx, "embedding.embed_batch",
		observability.WithAttribute("embedding.model", t.inner.Model()),
		observability.WithAttribute("embedding.dimensions", t.inner.Dimensions()),
		observability.WithAttribute("embedding.input_count", len(texts)),
	)
	defer t.tracer.EndSpan(span)

	vecs, err := t.inner.EmbedBatch(ctx, texts)
	if err != nil {
		span.RecordError(err)
	}
	return vecs, err
}

// Dimensions returns the wrapped embedder's dimensionality.
func (t *TracedEmbedder) Dimensions() int { return t.inner.Dimensions() }

// Model returns the wrapped embedder's model identifier.
func (t *TracedEmbedder) Model() string { return t.inner.Model() }
