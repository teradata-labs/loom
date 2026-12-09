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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/teradata-labs/loom/pkg/llm"
	"github.com/teradata-labs/loom/pkg/llm/openai"
	llmtypes "github.com/teradata-labs/loom/pkg/llm/types"
	"github.com/teradata-labs/loom/pkg/observability"
	obsstorage "github.com/teradata-labs/loom/pkg/observability/storage"
)

// A usage chunk that reports prompt_tokens 3, completion_tokens 4 and an
// explicit total_tokens 0. The client's total fallback (the chunk count) is
// the types.Usage total the store records as before provenance; the span
// carries the reported 0 as llm.tokens.total.
func TestStreamReportedZeroTotalEmbeddedStore(t *testing.T) {
	body := "data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"model\":\"gpt-4o\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"x\"}}]}\n\n" +
		"data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"model\":\"gpt-4o\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n" +
		"data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"model\":\"gpt-4o\",\"choices\":[],\"usage\":{\"prompt_tokens\":3,\"completion_tokens\":4,\"total_tokens\":0}}\n\n" +
		"data: [DONE]\n\n"
	srv := serveStream(t, body)
	tracer, err := observability.NewEmbeddedTracer(&observability.EmbeddedConfig{StorageType: "memory"})
	require.NoError(t, err)
	defer func() { _ = tracer.Close() }()
	ctx := context.Background()
	store := tracer.GetStorage()
	require.NoError(t, store.CreateEval(ctx, &obsstorage.Eval{ID: "r738", Name: "r738", Suite: "test", Status: "running"}))
	tracer.SetEvalID("r738")

	ip := llm.NewInstrumentedProvider(openai.NewClient(openai.Config{APIKey: "k", Model: "gpt-4o", Endpoint: srv.URL}), tracer)
	resp, err := ip.ChatStream(ctx, []llmtypes.Message{{Role: "user", Content: "hi"}}, nil, func(string) {})
	require.NoError(t, err)

	assert.NotEqual(t, 0, resp.Usage.TotalTokens, "the client's fallback total differs from the reported zero")

	// The span carries the reported zero total and output, from the same stream.
	mock := observability.NewMockTracer()
	_, err = llm.NewInstrumentedProvider(openai.NewClient(openai.Config{APIKey: "k", Model: "gpt-4o", Endpoint: srv.URL}), mock).
		ChatStream(ctx, []llmtypes.Message{{Role: "user", Content: "hi"}}, nil, func(string) {})
	require.NoError(t, err)
	span := mock.GetSpanByName(observability.SpanLLMCompletion)
	require.NotNil(t, span)
	assert.Equal(t, 0, span.Attributes["llm.tokens.total"], "the reported zero total")
	assert.Equal(t, 4, span.Attributes["llm.tokens.output"])

	metrics, err := store.CalculateEvalMetrics(ctx, "r738")
	require.NoError(t, err)
	assert.Equal(t, int64(resp.Usage.TotalTokens), metrics.TotalTokens, "the stored total is types.Usage.TotalTokens")
}
