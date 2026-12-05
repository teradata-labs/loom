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

package llm_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	"google.golang.org/protobuf/proto"

	"github.com/teradata-labs/loom/pkg/llm"
	"github.com/teradata-labs/loom/pkg/llm/ollama"
	"github.com/teradata-labs/loom/pkg/llm/openai"
	llmtypes "github.com/teradata-labs/loom/pkg/llm/types"
	"github.com/teradata-labs/loom/pkg/observability"
	obsstorage "github.com/teradata-labs/loom/pkg/observability/storage"
)

// otlpCollector is an OTLP/HTTP endpoint that keeps the attributes of every
// exported span, by span name.
type otlpCollector struct {
	mu    sync.Mutex
	spans map[string]map[string]*commonpb.AnyValue
}

func (c *otlpCollector) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	var req coltracepb.ExportTraceServiceRequest
	if err := proto.Unmarshal(body, &req); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, rs := range req.GetResourceSpans() {
		for _, ss := range rs.GetScopeSpans() {
			for _, s := range ss.GetSpans() {
				attrs := make(map[string]*commonpb.AnyValue, len(s.GetAttributes()))
				for _, kv := range s.GetAttributes() {
					attrs[kv.GetKey()] = kv.GetValue()
				}
				c.spans[s.GetName()] = attrs
			}
		}
	}
	w.WriteHeader(http.StatusOK)
}

func (c *otlpCollector) span(name string) map[string]*commonpb.AnyValue {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.spans[name]
}

// exportOneCall sends one call through the OpenAI-compatible client, the
// InstrumentedProvider and the OTLP exporter as they ship, and returns the
// exported attributes of the llm.completion span.
func exportOneCall(t *testing.T, providerBody string, stream bool, privacy observability.PrivacyConfig) (map[string]*commonpb.AnyValue, *llmtypes.LLMResponse) {
	t.Helper()
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if stream {
			w.Header().Set("Content-Type", "text/event-stream")
		} else {
			w.Header().Set("Content-Type", "application/json")
		}
		_, _ = io.WriteString(w, providerBody)
	}))
	defer provider.Close()

	collector := &otlpCollector{spans: map[string]map[string]*commonpb.AnyValue{}}
	endpoint := httptest.NewServer(collector)
	defer endpoint.Close()

	tracer, err := observability.NewOTelTracer(observability.OTelConfig{
		Endpoint:      endpoint.URL + "/v1/traces",
		Insecure:      true,
		ServiceName:   "loom-test",
		Timeout:       5 * time.Second,
		FlushInterval: 10 * time.Millisecond,
		MaxBatchSize:  16,
		Privacy:       privacy,
	})
	require.NoError(t, err)

	client := openai.NewClient(openai.Config{APIKey: "k", Model: "gpt-4o", Endpoint: provider.URL})
	ip := llm.NewInstrumentedProvider(client, tracer)
	msgs := []llmtypes.Message{{Role: "user", Content: "hi"}}
	var resp *llmtypes.LLMResponse
	if stream {
		resp, err = ip.ChatStream(context.Background(), msgs, nil, func(string) {})
	} else {
		resp, err = ip.Chat(context.Background(), msgs, nil)
	}
	require.NoError(t, err)
	require.NoError(t, tracer.Shutdown(context.Background()))

	attrs := collector.span(observability.SpanLLMCompletion)
	require.NotNil(t, attrs, "the llm.completion span was exported")
	return attrs, resp
}

const unaryWithoutUsage = `{"id":"c1","object":"chat.completion","model":"gpt-4o",
"choices":[{"index":0,"message":{"role":"assistant","content":"hello"},"finish_reason":"stop"}]}`

const streamWithoutUsageChunk = "data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"model\":\"gpt-4o\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hel\"}}]}\n\n" +
	"data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"model\":\"gpt-4o\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"lo\"},\"finish_reason\":\"stop\"}]}\n\n" +
	"data: [DONE]\n\n"

const unaryReportedZeros = `{"id":"c1","object":"chat.completion","model":"gpt-4o",
"choices":[{"index":0,"message":{"role":"assistant","content":""},"finish_reason":"stop"}],
"usage":{"prompt_tokens":0,"completion_tokens":0,"total_tokens":0,"prompt_tokens_details":{"cached_tokens":0}}}`

func TestUsageProvenanceEndToEnd(t *testing.T) {
	privacies := map[string]observability.PrivacyConfig{
		"redaction off": {},
		"redaction on":  {RedactCredentials: true, RedactPII: true},
	}
	for pname, privacy := range privacies {
		t.Run("unary without usage/"+pname, func(t *testing.T) {
			attrs, resp := exportOneCall(t, unaryWithoutUsage, false, privacy)
			for _, k := range []string{"gen_ai.usage.input_tokens", "gen_ai.usage.output_tokens",
				"gen_ai.usage.total_tokens", "gen_ai.usage.cache_read_input_tokens"} {
				assert.NotContains(t, attrs, k, "an unreported count is not exported as a count")
			}
			for _, c := range []string{"input", "output", "total", "cache_read"} {
				require.Contains(t, attrs, "loom.llm.usage_unreported."+c)
				assert.True(t, attrs["loom.llm.usage_unreported."+c].GetBoolValue())
			}
			require.Contains(t, attrs, "loom.llm.cost_unpriced", "a cost computed from unreported usage is flagged")
			assert.NotContains(t, attrs, "loom.llm.cost_estimated")
			assert.Equal(t, llmtypes.Usage{}, resp.Usage, "types.Usage is what it was: all zero")
		})

		t.Run("stream without usage chunk/"+pname, func(t *testing.T) {
			attrs, resp := exportOneCall(t, streamWithoutUsageChunk, true, privacy)
			for _, k := range []string{"gen_ai.usage.input_tokens", "gen_ai.usage.output_tokens", "gen_ai.usage.total_tokens"} {
				assert.NotContains(t, attrs, k, "a chunk count is not exported as a token count")
			}
			assert.True(t, attrs["loom.llm.usage_estimated.output"].GetBoolValue())
			assert.True(t, attrs["loom.llm.usage_estimated.total"].GetBoolValue())
			require.Contains(t, attrs, "loom.llm.usage_estimate.total", "the estimate key survives export")
			assert.Equal(t, int64(2), attrs["loom.llm.usage_estimate.total"].GetIntValue())
			assert.True(t, attrs["loom.llm.cost_unpriced"].GetBoolValue())
			// types.Usage keeps the chunk-count estimate and the cost computed from it.
			assert.Equal(t, 2, resp.Usage.OutputTokens)
			assert.Equal(t, 2, resp.Usage.TotalTokens)
			assert.InDelta(t, 2*10.0/1_000_000, resp.Usage.CostUSD, 1e-15, "gpt-4o output rate on the chunk count, as before")
		})

		t.Run("unary reporting zeros/"+pname, func(t *testing.T) {
			attrs, _ := exportOneCall(t, unaryReportedZeros, false, privacy)
			for _, k := range []string{"gen_ai.usage.input_tokens", "gen_ai.usage.output_tokens", "gen_ai.usage.total_tokens",
				"gen_ai.usage.cache_read_input_tokens"} {
				require.Contains(t, attrs, k, "a reported zero is exported")
				assert.Equal(t, int64(0), attrs[k].GetIntValue())
			}
			for k := range attrs {
				assert.False(t, strings.HasPrefix(k, "loom.llm.usage_unreported."), "no flag on reported zeros: %s", k)
			}
			assert.NotContains(t, attrs, "loom.llm.cost_unpriced")
		})
	}
}

// The embedded store sums the token count of every span. A stream without a
// usage chunk adds its chunk-count estimate, as it did before usage
// provenance, and a call without usage adds 0, as before.
func TestUsageProvenanceEmbeddedStoreTotals(t *testing.T) {
	tests := []struct {
		name   string
		body   string
		stream bool
		want   int64
	}{
		{"stream without usage chunk", streamWithoutUsageChunk, true, 2},
		{"unary without usage", unaryWithoutUsage, false, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, tt.body)
			}))
			defer provider.Close()
			tracer, err := observability.NewEmbeddedTracer(&observability.EmbeddedConfig{StorageType: "memory"})
			require.NoError(t, err)
			defer func() { _ = tracer.Close() }()
			ctx := context.Background()
			store := tracer.GetStorage()
			require.NoError(t, store.CreateEval(ctx, &obsstorage.Eval{ID: "e738", Name: "e738", Suite: "test", Status: "running"}))
			tracer.SetEvalID("e738")

			ip := llm.NewInstrumentedProvider(openai.NewClient(openai.Config{APIKey: "k", Model: "gpt-4o", Endpoint: provider.URL}), tracer)
			msgs := []llmtypes.Message{{Role: "user", Content: "hi"}}
			if tt.stream {
				_, err = ip.ChatStream(ctx, msgs, nil, func(string) {})
			} else {
				_, err = ip.Chat(ctx, msgs, nil)
			}
			require.NoError(t, err)
			metrics, err := store.CalculateEvalMetrics(ctx, "e738")
			require.NoError(t, err)
			assert.Equal(t, tt.want, metrics.TotalTokens)
		})
	}
}

// Partial usage: Ollama leaves prompt_eval_count out when the whole prompt
// came from its cache. The total is then the client's sum of the reported
// part: it is not exported as a token count, and the embedded store keeps
// the count it stored before usage provenance (eval_count).
func TestUsageProvenancePartialUsage(t *testing.T) {
	ollamaServer := func(t *testing.T) *httptest.Server {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/api/show" {
				_, _ = io.WriteString(w, `{"template":"{{ if .Tools }}tools{{ end }}{{ .Prompt }}"}`)
				return
			}
			_, _ = io.WriteString(w, `{"model":"llama3.1","message":{"role":"assistant","content":"hi"},"done":false}`+"\n"+
				`{"model":"llama3.1","message":{"role":"assistant","content":""},"done":true,"eval_count":5}`+"\n")
		}))
		t.Cleanup(srv.Close)
		return srv
	}
	msgs := []llmtypes.Message{{Role: "user", Content: "hi"}}

	t.Run("embedded store", func(t *testing.T) {
		tracer, err := observability.NewEmbeddedTracer(&observability.EmbeddedConfig{StorageType: "memory"})
		require.NoError(t, err)
		defer func() { _ = tracer.Close() }()
		ctx := context.Background()
		store := tracer.GetStorage()
		require.NoError(t, store.CreateEval(ctx, &obsstorage.Eval{ID: "p738", Name: "p738", Suite: "test", Status: "running"}))
		tracer.SetEvalID("p738")
		ip := llm.NewInstrumentedProvider(ollama.NewClient(ollama.Config{Endpoint: ollamaServer(t).URL, Model: "llama3.1"}), tracer)
		_, err = ip.Chat(ctx, msgs, nil)
		require.NoError(t, err)
		metrics, err := store.CalculateEvalMetrics(ctx, "p738")
		require.NoError(t, err)
		assert.Equal(t, int64(5), metrics.TotalTokens, "the count stored before usage provenance")
	})

	t.Run("OTLP export", func(t *testing.T) {
		collector := &otlpCollector{spans: map[string]map[string]*commonpb.AnyValue{}}
		endpoint := httptest.NewServer(collector)
		defer endpoint.Close()
		tracer, err := observability.NewOTelTracer(observability.OTelConfig{
			Endpoint: endpoint.URL + "/v1/traces", Insecure: true, ServiceName: "loom-test",
			Timeout: 5 * time.Second, FlushInterval: 10 * time.Millisecond, MaxBatchSize: 16,
		})
		require.NoError(t, err)
		ip := llm.NewInstrumentedProvider(ollama.NewClient(ollama.Config{Endpoint: ollamaServer(t).URL, Model: "llama3.1"}), tracer)
		_, err = ip.Chat(context.Background(), msgs, nil)
		require.NoError(t, err)
		require.NoError(t, tracer.Shutdown(context.Background()))
		attrs := collector.span(observability.SpanLLMCompletion)
		require.NotNil(t, attrs)
		assert.Equal(t, int64(5), attrs["gen_ai.usage.output_tokens"].GetIntValue(), "the reported part is exported")
		assert.NotContains(t, attrs, "gen_ai.usage.input_tokens")
		assert.NotContains(t, attrs, "gen_ai.usage.total_tokens", "a partial sum is not exported as a token count")
		assert.True(t, attrs["loom.llm.usage_unreported.input"].GetBoolValue())
		assert.True(t, attrs["loom.llm.usage_estimated.total"].GetBoolValue())
		assert.Equal(t, int64(5), attrs["loom.llm.usage_estimate.total"].GetIntValue())
		assert.NotContains(t, attrs, "loom.llm.cost_unpriced", "a local model is free")
	})
}
