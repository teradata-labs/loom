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
package llm

import (
	"context"
	"strings"
	"testing"

	llmtypes "github.com/teradata-labs/loom/pkg/llm/types"
	"github.com/teradata-labs/loom/pkg/observability"
)

// BenchmarkInstrumentedProvider_NoOpTracer measures what the instrumentation
// wrapper adds to one LLM call when tracing is off. looms serve wraps every
// provider in InstrumentedProvider, with a NoOpTracer when no tracer is
// configured, so this is the cost every untraced call pays. The message,
// response and thinking text are each about 18 KB, more than the 4,096-rune
// redaction window, which is the most a preview can cost.
func BenchmarkInstrumentedProvider_NoOpTracer(b *testing.B) {
	text := strings.Repeat("The quick brown fox jumps over the lazy dog. ", 400)
	msgs := []llmtypes.Message{{Role: "user", Content: text}}
	base := &mockLLMProvider{
		name:  "bench-provider",
		model: "bench-model",
		response: &llmtypes.LLMResponse{
			Content:  text,
			Thinking: text,
			Usage:    llmtypes.Usage{InputTokens: 10, OutputTokens: 5, TotalTokens: 15},
		},
	}
	ctx := context.Background()

	b.Run("Chat", func(b *testing.B) {
		p := NewInstrumentedProvider(base, observability.NewNoOpTracer())
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			if _, err := p.Chat(ctx, msgs, nil); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("ChatStream", func(b *testing.B) {
		p := NewInstrumentedProvider(&mockStreamingLLMProvider{mockLLMProvider: base, chunks: []string{"x"}}, observability.NewNoOpTracer())
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			if _, err := p.ChatStream(ctx, msgs, nil, nil); err != nil {
				b.Fatal(err)
			}
		}
	})
}
