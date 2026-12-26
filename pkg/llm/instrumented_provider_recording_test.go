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
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	llmtypes "github.com/teradata-labs/loom/pkg/llm/types"
	"github.com/teradata-labs/loom/pkg/observability"
)

// TestInstrumentedProvider_NoPreviewWorkWhenNotRecording counts the calls to
// the preview builder. A preview is redacted before it is bounded, which runs
// every credential and PII pattern over the preview window, so it must not be
// built for a span that is never exported (NoOpTracer). The recording tracer
// is the control: there the previews are built, three per call (the last user
// message, the response, the thinking text).
//
// Not parallel: it replaces the package-level redactPreview.
func TestInstrumentedProvider_NoPreviewWorkWhenNotRecording(t *testing.T) {
	var calls atomic.Int64
	original := redactPreview
	redactPreview = func(s string) string {
		calls.Add(1)
		return original(s)
	}
	t.Cleanup(func() { redactPreview = original })

	msgs := []llmtypes.Message{{Role: "user", Content: "question with password=hunter2xyz"}}
	newBase := func() *mockLLMProvider {
		return &mockLLMProvider{
			name:  "test-provider",
			model: "test-model",
			response: &llmtypes.LLMResponse{
				Content:  "final answer",
				Thinking: "some reasoning",
				Usage:    llmtypes.Usage{InputTokens: 10, OutputTokens: 5, TotalTokens: 15},
			},
		}
	}

	for _, mode := range []struct {
		name   string
		stream bool
	}{{"Chat", false}, {"ChatStream", true}} {
		call := func(t *testing.T, tracer observability.Tracer) {
			t.Helper()
			var resp *llmtypes.LLMResponse
			var err error
			if mode.stream {
				p := NewInstrumentedProvider(&mockStreamingLLMProvider{mockLLMProvider: newBase(), chunks: []string{"final"}}, tracer)
				resp, err = p.ChatStream(context.Background(), msgs, nil, nil)
			} else {
				resp, err = NewInstrumentedProvider(newBase(), tracer).Chat(context.Background(), msgs, nil)
			}
			require.NoError(t, err)
			require.Equal(t, "final answer", resp.Content, "the response itself must be unaffected")
		}

		t.Run(mode.name+"/NoOpTracer builds no preview", func(t *testing.T) {
			calls.Store(0)
			call(t, observability.NewNoOpTracer())
			assert.Zero(t, calls.Load(), "preview builder calls for a span that is not exported")
		})

		t.Run(mode.name+"/recording tracer builds the previews", func(t *testing.T) {
			calls.Store(0)
			tracer := newMockTracer()
			call(t, tracer)
			assert.EqualValues(t, 3, calls.Load(), "message, response and thinking previews")

			require.Len(t, tracer.spans, 1)
			span := tracer.spans[0]
			require.True(t, span.IsRecording())
			assert.Equal(t, "question with password=[REDACTED]", span.Attributes["message.preview"])
			assert.Equal(t, "final answer", span.Attributes["response.preview"])
			assert.Equal(t, len("some reasoning"), span.Attributes["llm.thinking.length"])
			var thinking interface{}
			for _, ev := range span.Events {
				if ev.Name == "llm.thinking" {
					thinking = ev.Attributes["content"]
				}
			}
			assert.Equal(t, "some reasoning", thinking)
		})
	}
}

// TestNoOpSpanIsNotRecording pins the signal the guard above relies on.
func TestNoOpSpanIsNotRecording(t *testing.T) {
	_, span := observability.NewNoOpTracer().StartSpan(context.Background(), "llm.completion")
	assert.False(t, span.IsRecording(), "NoOpTracer drops its spans")

	_, recorded := observability.NewMockTracer().StartSpan(context.Background(), "llm.completion")
	assert.True(t, recorded.IsRecording())

	var missing *observability.Span
	assert.False(t, missing.IsRecording(), "a nil span records nothing")
}
