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
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"

	"github.com/teradata-labs/loom/pkg/llm"
	"github.com/teradata-labs/loom/pkg/llm/azureopenai"
	"github.com/teradata-labs/loom/pkg/llm/openai"
	llmtypes "github.com/teradata-labs/loom/pkg/llm/types"
	"github.com/teradata-labs/loom/pkg/observability"
	obsstorage "github.com/teradata-labs/loom/pkg/observability/storage"
)

// streamOutputWithoutTotal is an OpenAI-shaped stream whose usage chunk
// reports completion_tokens 4 and no total_tokens, after textChunks text
// deltas. The client keeps its chunk-count fallback in types.Usage; the
// provider's reported output must still reach the span.
func streamOutputWithoutTotal(textChunks int) string {
	b := ""
	for i := 0; i < textChunks; i++ {
		b += "data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"model\":\"gpt-4o\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"x\"}}]}\n\n"
	}
	return b + "data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"model\":\"gpt-4o\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n" +
		"data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"model\":\"gpt-4o\",\"choices\":[],\"usage\":{\"completion_tokens\":4}}\n\n" +
		"data: [DONE]\n\n"
}

// serveStream is a provider endpoint that answers every request with body as
// an SSE stream.
func serveStream(t *testing.T, body string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// exportStream runs one streaming call of provider through InstrumentedProvider
// and the OTLP exporter as they ship, and returns the exported attributes of
// the llm.completion span and the response the caller got.
func exportStream(t *testing.T, provider llmtypes.LLMProvider, privacy observability.PrivacyConfig) (map[string]*commonpb.AnyValue, *llmtypes.LLMResponse) {
	t.Helper()
	collector := &otlpCollector{spans: map[string]map[string]*commonpb.AnyValue{}}
	endpoint := httptest.NewServer(collector)
	defer endpoint.Close()
	tracer, err := observability.NewOTelTracer(observability.OTelConfig{
		Endpoint: endpoint.URL + "/v1/traces", Insecure: true, ServiceName: "loom-test",
		Timeout: 5 * time.Second, FlushInterval: 10 * time.Millisecond, MaxBatchSize: 16,
		Privacy: privacy,
	})
	require.NoError(t, err)
	ip := llm.NewInstrumentedProvider(provider, tracer)
	resp, err := ip.ChatStream(context.Background(), []llmtypes.Message{{Role: "user", Content: "hi"}}, nil, func(string) {})
	require.NoError(t, err)
	require.NoError(t, tracer.Shutdown(context.Background()))
	attrs := collector.span(observability.SpanLLMCompletion)
	require.NotNil(t, attrs, "the llm.completion span was exported")
	return attrs, resp
}

// A stream whose usage chunk reports completion_tokens and omits total_tokens:
// the span carries the reported output, whatever the chunk-count fallback put
// into types.Usage, and types.Usage and CostUSD stay what they were before
// usage provenance. Zero and one text chunk: with zero the fallback writes 0
// over the reported 4, with one it writes the chunk count 1.
func TestStreamReportedOutputWithoutTotalReachesTheSpan(t *testing.T) {
	clients := map[string]func(t *testing.T, url string) llmtypes.LLMProvider{
		"openai": func(_ *testing.T, url string) llmtypes.LLMProvider {
			return openai.NewClient(openai.Config{APIKey: "k", Model: "gpt-4o", Endpoint: url})
		},
		"azure openai": func(t *testing.T, url string) llmtypes.LLMProvider {
			c, err := azureopenai.NewClient(azureopenai.Config{Endpoint: url, DeploymentID: "dep-738", APIKey: "k", ModelName: "gpt-4o"})
			require.NoError(t, err)
			return c
		},
	}
	privacies := map[string]observability.PrivacyConfig{
		"redaction off": {},
		"redaction on":  {RedactCredentials: true, RedactPII: true},
	}
	for cname, newClient := range clients {
		for _, chunks := range []int{0, 1} {
			for pname, privacy := range privacies {
				name := cname + "/" + map[int]string{0: "zero text chunks", 1: "one text chunk"}[chunks] + "/" + pname
				t.Run(name, func(t *testing.T) {
					attrs, resp := exportStream(t, newClient(t, serveStream(t, streamOutputWithoutTotal(chunks)).URL), privacy)

					// The span: the reported output, no total.
					require.Contains(t, attrs, "gen_ai.usage.output_tokens", "the reported output is exported")
					assert.Equal(t, int64(4), attrs["gen_ai.usage.output_tokens"].GetIntValue())
					assert.NotContains(t, attrs, "loom.llm.usage_unreported.output")
					assert.NotContains(t, attrs, "loom.llm.usage_estimated.output")
					assert.NotContains(t, attrs, "loom.llm.usage_estimate.output")
					assert.NotContains(t, attrs, "gen_ai.usage.total_tokens", "the total was not reported")
					assert.True(t, attrs["loom.llm.usage_unreported.total"].GetBoolValue())
					assert.NotContains(t, attrs, "gen_ai.usage.input_tokens")
					assert.True(t, attrs["loom.llm.usage_unreported.input"].GetBoolValue())
					if chunks > 0 {
						assert.True(t, attrs["loom.llm.usage_estimated.total"].GetBoolValue(), "types.Usage holds the chunk count as the total")
						assert.Equal(t, int64(chunks), attrs["loom.llm.usage_estimate.total"].GetIntValue())
					} else {
						assert.NotContains(t, attrs, "loom.llm.usage_estimate.total")
					}

					// The cost was computed from the fallback output, not from
					// the reported 4: flagged unpriced, not estimated.
					assert.True(t, attrs["loom.llm.cost_unpriced"].GetBoolValue(), "a cost from the fallback is unpriced")
					assert.NotContains(t, attrs, "loom.llm.cost_estimated")

					// types.Usage and CostUSD of the same response: as before.
					assert.Equal(t, 0, resp.Usage.InputTokens)
					assert.Equal(t, chunks, resp.Usage.OutputTokens, "types.Usage keeps the chunk-count fallback")
					assert.Equal(t, chunks, resp.Usage.TotalTokens)
					assert.InDelta(t, float64(chunks)*10.0/1_000_000, resp.Usage.CostUSD, 1e-15, "gpt-4o output rate on the fallback, as before")
					assert.Equal(t, true, resp.Metadata[llm.MetadataCostUnpriced])
				})
			}
		}
	}
}

// The embedded store records, for the same streams, the token count it
// recorded before usage provenance: the chunk-count total.
func TestStreamReportedOutputWithoutTotalEmbeddedStore(t *testing.T) {
	for _, chunks := range []int{0, 1} {
		t.Run(map[int]string{0: "zero text chunks", 1: "one text chunk"}[chunks], func(t *testing.T) {
			srv := serveStream(t, streamOutputWithoutTotal(chunks))
			tracer, err := observability.NewEmbeddedTracer(&observability.EmbeddedConfig{StorageType: "memory"})
			require.NoError(t, err)
			defer func() { _ = tracer.Close() }()
			ctx := context.Background()
			store := tracer.GetStorage()
			require.NoError(t, store.CreateEval(ctx, &obsstorage.Eval{ID: "r738", Name: "r738", Suite: "test", Status: "running"}))
			tracer.SetEvalID("r738")
			ip := llm.NewInstrumentedProvider(openai.NewClient(openai.Config{APIKey: "k", Model: "gpt-4o", Endpoint: srv.URL}), tracer)
			_, err = ip.ChatStream(ctx, []llmtypes.Message{{Role: "user", Content: "hi"}}, nil, func(string) {})
			require.NoError(t, err)
			metrics, err := store.CalculateEvalMetrics(ctx, "r738")
			require.NoError(t, err)
			assert.Equal(t, int64(chunks), metrics.TotalTokens)
		})
	}
}
