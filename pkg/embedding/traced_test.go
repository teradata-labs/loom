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
	"errors"
	"testing"

	"github.com/teradata-labs/loom/pkg/observability"
)

type stubEmbedder struct{ err error }

func (s stubEmbedder) Embed(context.Context, string) ([]float32, error) {
	return []float32{1}, s.err
}
func (s stubEmbedder) EmbedBatch(_ context.Context, texts []string) ([][]float32, error) {
	return make([][]float32, len(texts)), s.err
}
func (stubEmbedder) Dimensions() int { return 1 }
func (stubEmbedder) Model() string   { return "stub" }

func TestTracedEmbedder_RecordsSpans(t *testing.T) {
	tracer := observability.NewMockTracer()
	e := NewTracedEmbedder(stubEmbedder{}, tracer)

	if _, err := e.Embed(context.Background(), "secret text"); err != nil {
		t.Fatalf("Embed: %v", err)
	}
	if _, err := e.EmbedBatch(context.Background(), []string{"a", "b"}); err != nil {
		t.Fatalf("EmbedBatch: %v", err)
	}

	spans := tracer.GetSpans()
	if len(spans) != 2 {
		t.Fatalf("got %d spans, want 2", len(spans))
	}
	if spans[0].Name != "embedding.embed" || spans[1].Name != "embedding.embed_batch" {
		t.Errorf("unexpected span names: %q, %q", spans[0].Name, spans[1].Name)
	}
	if spans[1].Attributes["embedding.input_count"] != 2 {
		t.Errorf("input_count = %v, want 2", spans[1].Attributes["embedding.input_count"])
	}
	for _, s := range spans {
		for k, v := range s.Attributes {
			if v == "secret text" {
				t.Errorf("span attribute %q leaks input text", k)
			}
		}
	}
}

func TestTracedEmbedder_RecordsError(t *testing.T) {
	tracer := observability.NewMockTracer()
	e := NewTracedEmbedder(stubEmbedder{err: errors.New("boom")}, tracer)

	if _, err := e.Embed(context.Background(), "x"); err == nil {
		t.Fatal("expected error")
	}
	spans := tracer.GetSpans()
	if len(spans) != 1 || spans[0].Status.Code != observability.StatusError {
		t.Fatalf("expected one error span, got %+v", spans)
	}
}

func TestNewTracedEmbedder_NilTracerReturnsInner(t *testing.T) {
	inner := stubEmbedder{}
	if got := NewTracedEmbedder(inner, nil); got != inner {
		t.Error("nil tracer should return the inner embedder unchanged")
	}
}
