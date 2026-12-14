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
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

// exportMap runs exportAttributes and returns the result by key, failing the
// test on a duplicate key, an unsorted list or a conversion error.
func exportMap(t *testing.T, spanName string, attrs map[string]interface{}) map[string]attribute.Value {
	t.Helper()
	kvs, invalid := exportAttributes(spanName, attrs)
	if len(invalid) > 0 {
		t.Fatalf("unexpected conversion errors for %v", invalid)
	}
	out := make(map[string]attribute.Value, len(kvs))
	keys := make([]string, 0, len(kvs))
	for _, kv := range kvs {
		k := string(kv.Key)
		if _, dup := out[k]; dup {
			t.Fatalf("key %q exported twice", k)
		}
		out[k] = kv.Value
		keys = append(keys, k)
	}
	if !sort.StringsAreSorted(keys) {
		t.Fatalf("attributes not sorted by key: %v", keys)
	}
	return out
}

func wantInt(t *testing.T, got map[string]attribute.Value, key string, want int64) {
	t.Helper()
	v, ok := got[key]
	if !ok {
		t.Errorf("%s missing, want %d", key, want)
		return
	}
	if v.Type() != attribute.INT64 || v.AsInt64() != want {
		t.Errorf("%s = %s (%s), want %d", key, v.String(), v.Type(), want)
	}
}

func wantString(t *testing.T, got map[string]attribute.Value, key, want string) {
	t.Helper()
	v, ok := got[key]
	if !ok {
		t.Errorf("%s missing, want %q", key, want)
		return
	}
	if v.Type() != attribute.STRING || v.AsString() != want {
		t.Errorf("%s = %s (%s), want %q", key, v.String(), v.Type(), want)
	}
}

func wantAbsent(t *testing.T, got map[string]attribute.Value, keys ...string) {
	t.Helper()
	for _, k := range keys {
		if v, ok := got[k]; ok {
			t.Errorf("%s = %s, want absent", k, v.String())
		}
	}
}

func TestOpenInferenceSpanKindByExactName(t *testing.T) {
	tests := []struct {
		name string
		want string
	}{
		{"llm.completion", "LLM"},
		{"agent.chat", "AGENT"},
		{"agent.chat_with_progress", "AGENT"},
		{"agent.chat_with_content_blocks", "AGENT"},
		{"agent.conversation.resume", "AGENT"},
		{"agent.tool_execution", "TOOL"},
		{"tool.execute", "TOOL"},
		{"mcp.tools.call", "TOOL"},
		{"graph_memory.recall", "RETRIEVER"},
		{"memory.search_messages", "RETRIEVER"},
		{"memory.rerank_search_results", "RERANKER"},
		// Unlisted names, including prefixes of listed ones, are CHAIN.
		{"agent.chat_unlisted", "CHAIN"},
		{"agent.chat.inner", "CHAIN"},
		{"agent.conversation_loop", "CHAIN"},
		{"llm.stream", "CHAIN"},
		{"tool.execute.retry", "CHAIN"},
		{"", "CHAIN"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := exportMap(t, tc.name, map[string]interface{}{})
			wantString(t, got, "openinference.span.kind", tc.want)
		})
	}

	t.Run("explicit kind wins", func(t *testing.T) {
		got := exportMap(t, "agent.chat", map[string]interface{}{"openinference.span.kind": "EVALUATOR"})
		wantString(t, got, "openinference.span.kind", "EVALUATOR")
	})
	t.Run("empty explicit kind uses the name", func(t *testing.T) {
		got := exportMap(t, "tool.execute", map[string]interface{}{"openinference.span.kind": ""})
		wantString(t, got, "openinference.span.kind", "TOOL")
	})
}

func TestExportAttributesPreviews(t *testing.T) {
	got := exportMap(t, "agent.chat", map[string]interface{}{
		"message.preview":  "hello",
		"response.preview": "hi there",
	})
	wantString(t, got, "input.value", "hello")
	wantString(t, got, "output.value", "hi there")
	wantString(t, got, "gen_ai.prompt", "hello")
	wantString(t, got, "gen_ai.completion", "hi there")

	explicit := exportMap(t, "agent.chat", map[string]interface{}{
		"message.preview":  "preview in",
		"response.preview": "preview out",
		"input.value":      "explicit in",
		"output.value":     "explicit out",
	})
	wantString(t, explicit, "input.value", "explicit in")
	wantString(t, explicit, "output.value", "explicit out")
}

// TestExportAttributesLLMUsage covers inclusive, exclusive and incomplete
// provider usage, explicit zero versus missing, and explicit-value precedence.
func TestExportAttributesLLMUsage(t *testing.T) {
	type ints = map[string]int64
	tests := []struct {
		name   string
		attrs  map[string]interface{}
		want   ints
		absent []string
	}{
		{
			name: "exclusive input adds cache read once",
			attrs: map[string]interface{}{
				"llm.tokens.input": 240, "llm.tokens.cache_read": 1600, "llm.tokens.output": 112,
				"llm.tokens.total": 352, AttrLLMTokensInputIncludesCache: false,
			},
			want: ints{
				"gen_ai.usage.input_tokens": 1840, "gen_ai.usage.output_tokens": 112,
				"gen_ai.usage.total_tokens": 1952, "gen_ai.usage.cache_read.input_tokens": 1600,
				"llm.token_count.prompt": 1840, "llm.token_count.completion": 112,
				"llm.token_count.total": 1952, "llm.token_count.prompt_details.cache_read": 1600,
			},
			absent: []string{"loom.llm.tokens.input", "loom.llm.tokens.total",
				"gen_ai.usage.cache_write.input_tokens", "llm.token_count.prompt_details.cache_write"},
		},
		{
			name: "exclusive input adds cache read and write",
			attrs: map[string]interface{}{
				"llm.tokens.input": 100, "llm.tokens.cache_read": 50, "llm.tokens.cache_write": 25,
				"llm.tokens.output": 10, AttrLLMTokensInputIncludesCache: false,
			},
			want: ints{
				"gen_ai.usage.input_tokens": 175, "llm.token_count.prompt": 175,
				"llm.token_count.total": 185, "gen_ai.usage.cache_write.input_tokens": 25,
				"llm.token_count.prompt_details.cache_write": 25,
			},
		},
		{
			name: "inclusive input is not added to again",
			attrs: map[string]interface{}{
				"llm.tokens.input": 1840, "llm.tokens.cache_read": 1600, "llm.tokens.output": 112,
				AttrLLMTokensInputIncludesCache: true,
			},
			want: ints{
				"gen_ai.usage.input_tokens": 1840, "llm.token_count.prompt": 1840,
				"llm.token_count.total": 1952, "llm.token_count.prompt_details.cache_read": 1600,
			},
		},
		{
			name: "undeclared semantics claim no input total",
			attrs: map[string]interface{}{
				"llm.tokens.input": 240, "llm.tokens.cache_read": 1600, "llm.tokens.output": 112,
				"llm.tokens.total": 352,
			},
			want: ints{
				"loom.llm.tokens.input": 240, "loom.llm.tokens.total": 352,
				"llm.token_count.completion": 112, "gen_ai.usage.output_tokens": 112,
				"llm.token_count.prompt_details.cache_read": 1600,
			},
			absent: []string{"gen_ai.usage.input_tokens", "gen_ai.usage.total_tokens",
				"llm.token_count.prompt", "llm.token_count.total"},
		},
		{
			name: "explicit zeros are exported",
			attrs: map[string]interface{}{
				"llm.tokens.input": 0, "llm.tokens.cache_read": 0, "llm.tokens.output": 0,
				"llm.cost.usd": 0.0, AttrLLMTokensInputIncludesCache: false,
			},
			want: ints{
				"gen_ai.usage.input_tokens": 0, "llm.token_count.prompt": 0,
				"llm.token_count.completion": 0, "llm.token_count.total": 0,
				"llm.token_count.prompt_details.cache_read": 0,
			},
		},
		{
			name: "missing output and cost are not zero",
			attrs: map[string]interface{}{
				"llm.tokens.input": 40, AttrLLMTokensInputIncludesCache: false,
			},
			want: ints{"gen_ai.usage.input_tokens": 40, "llm.token_count.prompt": 40},
			absent: []string{"llm.token_count.completion", "llm.token_count.total",
				"gen_ai.usage.output_tokens", "gen_ai.usage.total_tokens", "llm.cost.total",
				"gen_ai.usage.cost", "llm.token_count.prompt_details.cache_read"},
		},
		{
			name: "explicit OpenInference counts win over counters",
			attrs: map[string]interface{}{
				"llm.tokens.input": 4, "llm.tokens.cache_read": 6, "llm.tokens.output": 5,
				AttrLLMTokensInputIncludesCache: false,
				"llm.token_count.prompt":        100,
			},
			want: ints{
				"llm.token_count.prompt": 100, "llm.token_count.completion": 5,
				"llm.token_count.total":     105, // derived from the explicit prompt
				"gen_ai.usage.input_tokens": 10, "gen_ai.usage.total_tokens": 15,
			},
		},
		{
			name: "explicit total is preserved",
			attrs: map[string]interface{}{
				"llm.tokens.input": 10, "llm.tokens.output": 5, AttrLLMTokensInputIncludesCache: false,
				"llm.token_count.total": 999,
			},
			want: ints{"llm.token_count.total": 999, "llm.token_count.prompt": 10},
		},
		{
			name: "explicit gen_ai usage feeds OpenInference counts",
			attrs: map[string]interface{}{
				"llm.tokens.input": 10, "llm.tokens.output": 5, AttrLLMTokensInputIncludesCache: false,
				"gen_ai.usage.input_tokens": 500, "gen_ai.usage.output_tokens": 20,
				"llm.token_count.completion": 30,
			},
			want: ints{
				"gen_ai.usage.input_tokens": 500, "gen_ai.usage.output_tokens": 20,
				"gen_ai.usage.total_tokens": 520, "llm.token_count.prompt": 500,
				"llm.token_count.completion": 30, "llm.token_count.total": 530,
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := exportMap(t, SpanLLMCompletion, tc.attrs)
			for k, v := range tc.want {
				wantInt(t, got, k, v)
			}
			wantAbsent(t, got, tc.absent...)
		})
	}

	t.Run("known cost exports llm.cost.total", func(t *testing.T) {
		got := exportMap(t, SpanLLMCompletion, map[string]interface{}{"llm.cost.usd": 0.0123})
		if v := got["llm.cost.total"]; v.Type() != attribute.FLOAT64 || v.AsFloat64() != 0.0123 {
			t.Errorf("llm.cost.total = %s, want 0.0123", v.String())
		}
		if v := got["gen_ai.usage.cost"]; v.AsFloat64() != 0.0123 {
			t.Errorf("gen_ai.usage.cost = %s, want 0.0123", v.String())
		}
	})
	t.Run("known zero cost exports zero", func(t *testing.T) {
		got := exportMap(t, SpanLLMCompletion, map[string]interface{}{"llm.cost.usd": 0.0})
		if v, ok := got["llm.cost.total"]; !ok || v.AsFloat64() != 0 {
			t.Errorf("llm.cost.total = %v (present %v), want 0", v.String(), ok)
		}
	})
	t.Run("explicit llm.cost.total wins", func(t *testing.T) {
		got := exportMap(t, SpanLLMCompletion, map[string]interface{}{"llm.cost.usd": 1.0, "llm.cost.total": 2.0})
		if v := got["llm.cost.total"]; v.AsFloat64() != 2.0 {
			t.Errorf("llm.cost.total = %s, want 2", v.String())
		}
	})
}

func TestExportAttributesAgentSpanCarriesNoUsage(t *testing.T) {
	got := exportMap(t, "agent.chat", map[string]interface{}{
		"conversation.tokens.input":  300,
		"conversation.tokens.output": 40,
		"conversation.tokens.total":  340,
		"conversation.cost.usd":      0.5,
		"conversation.stop_reason":   "end_turn",
		"llm.model":                  "m",
	})
	for k := range got {
		if strings.HasPrefix(k, "llm.token_count.") || strings.HasPrefix(k, "gen_ai.usage.") ||
			k == "gen_ai.response.finish_reasons" || k == "llm.cost.total" {
			t.Errorf("agent.chat exported %s", k)
		}
	}
	wantInt(t, got, "loom.conversation.tokens.input", 300)
	wantInt(t, got, "loom.conversation.tokens.total", 340)
	wantString(t, got, "loom.conversation.stop_reason", "end_turn")
	wantString(t, got, "openinference.span.kind", "AGENT")

	// Per-call usage keys on a non-LLM span stay Loom's own.
	other := exportMap(t, "agent.conversation_loop", map[string]interface{}{
		"llm.tokens.input": 1, "llm.tokens.output": 2, "llm.cost.usd": 0.1,
	})
	wantInt(t, other, "loom.llm.tokens.input", 1)
	wantInt(t, other, "loom.llm.tokens.output", 2)
	wantAbsent(t, other, "gen_ai.usage.input_tokens", "gen_ai.usage.output_tokens",
		"gen_ai.usage.cost", "llm.cost.usd", "llm.cost.total", "llm.token_count.prompt")
}

func TestExportAttributesDeterministicAliases(t *testing.T) {
	attrs := map[string]interface{}{
		"tool.name":     "from_tool_name",
		"mcp.tool.name": "from_mcp_tool_name",
		"agent_id":      "underscore",
		"agent.id":      "dotted",
	}
	first, _ := exportAttributes("tool.execute", attrs)
	for i := 0; i < 200; i++ {
		got, _ := exportAttributes("tool.execute", attrs)
		if !reflect.DeepEqual(got, first) {
			t.Fatalf("run %d differs:\n%v\n%v", i, got, first)
		}
	}
	got := exportMap(t, "tool.execute", attrs)
	// Lexically first Loom key wins a mapped collision.
	wantString(t, got, "gen_ai.tool.name", "from_mcp_tool_name")
	wantString(t, got, "gen_ai.agent.id", "dotted")
	wantString(t, got, "tool.name", "from_tool_name")

	// A key set under its exported name wins over a mapped alias.
	direct := exportMap(t, "tool.execute", map[string]interface{}{
		"tool.name":        "mapped",
		"gen_ai.tool.name": "direct",
	})
	wantString(t, direct, "gen_ai.tool.name", "direct")
}

func TestExportAttributesTypedValues(t *testing.T) {
	got := exportMap(t, "chain.op", map[string]interface{}{
		"strs":   []string{"a", "b"},
		"ints":   []int{1, 2},
		"int64s": []int64{3, 4},
		"floats": []float64{1.5, 2.5},
		"bools":  []bool{true, false},
		"map":    map[string]interface{}{"b": 1, "a": map[string]interface{}{"nested": []interface{}{"x", 2}}},
		"intmap": map[string]int{"z": 1, "y": 2},
	})
	checks := map[string]attribute.Type{
		"loom.strs":   attribute.STRINGSLICE,
		"loom.ints":   attribute.INT64SLICE,
		"loom.int64s": attribute.INT64SLICE,
		"loom.floats": attribute.FLOAT64SLICE,
		"loom.bools":  attribute.BOOLSLICE,
	}
	for k, typ := range checks {
		if got[k].Type() != typ {
			t.Errorf("%s type = %s, want %s", k, got[k].Type(), typ)
		}
	}
	if !reflect.DeepEqual(got["loom.ints"].AsInt64Slice(), []int64{1, 2}) {
		t.Errorf("loom.ints = %v", got["loom.ints"].AsInt64Slice())
	}
	wantString(t, got, "loom.map", `{"a":{"nested":["x",2]},"b":1}`)
	wantString(t, got, "loom.intmap", `{"y":2,"z":1}`)

	kvs, invalid := exportAttributes("chain.op", map[string]interface{}{
		"bad": map[string]interface{}{"ch": make(chan int)},
		"ok":  "kept",
	})
	if len(invalid) != 1 {
		t.Fatalf("invalid = %v, want one conversion error", invalid)
	}
	for _, kv := range kvs {
		if kv.Key == "loom.bad" {
			t.Errorf("unencodable value exported as %s", kv.Value.String())
		}
	}
}

func TestExportAttributesPassthrough(t *testing.T) {
	got := exportMap(t, "chain.op", map[string]interface{}{
		"openinference.custom":         "x",
		"input.mime_type":              "application/json",
		"output.mime_type":             "text/plain",
		"llm.token_count.prompt":       7,
		"llm.invocation_parameters":    "{}",
		"gen_ai.tool.call.id":          "call-1",
		"metadata":                     `{"k":"v"}`,
		"metadata.keys":                "k",
		"agent.name":                   "planner",
		"llm.tools.names":              []string{"a"},
		"pattern.name":                 "p",
		"loom.already":                 "kept",
		"retrieval.documents.0.doc.id": "d",
	})
	for _, k := range []string{"openinference.custom", "input.mime_type", "output.mime_type",
		"llm.token_count.prompt", "llm.invocation_parameters", "gen_ai.tool.call.id", "metadata",
		"agent.name", "loom.already", "retrieval.documents.0.doc.id"} {
		if _, ok := got[k]; !ok {
			t.Errorf("%s not exported unprefixed", k)
		}
	}
	for _, k := range []string{"loom.metadata.keys", "loom.llm.tools.names", "loom.pattern.name"} {
		if _, ok := got[k]; !ok {
			t.Errorf("%s missing: Loom keys keep the prefix", k)
		}
	}
	wantString(t, got, "gen_ai.agent.name", "planner")
	wantAbsent(t, got, "loom.metadata", "loom.agent.name")
}

func TestExportAttributesProviderNames(t *testing.T) {
	tests := map[string]string{
		"anthropic":      "anthropic",
		"bedrock":        "aws.bedrock",
		"bedrock-mantle": "aws.bedrock",
		"azure-openai":   "azure.ai.openai",
		"gemini":         "gcp.gemini",
		"mistral":        "mistral",
		"huggingface":    "hugging_face",
	}
	for in, want := range tests {
		got := exportMap(t, SpanLLMCompletion, map[string]interface{}{"llm.provider": in})
		wantString(t, got, "gen_ai.system", want)
		wantString(t, got, "gen_ai.provider.name", want)
		wantAbsent(t, got, "llm.provider", "llm.system", "llm.model_name")
	}
}

// TestExportAttributes_GoldenToolSpan pins every exported attribute of a tool
// span, in order.
func TestExportAttributes_GoldenToolSpan(t *testing.T) {
	kvs, invalid := exportAttributes("agent.tool_execution", map[string]interface{}{
		"tool_name":             "query_db",
		"tool.name":             "query_db",
		"gen_ai.operation.name": "execute_tool",
		"gen_ai.tool.call.id":   "toolu_01",
		"input.value":           `{"sql":"SELECT 1"}`,
		"input.mime_type":       "application/json",
		"output.value":          "1 row",
		"success":               true,
		"execution_time_ms":     int64(12),
	})
	if len(invalid) != 0 {
		t.Fatalf("invalid = %v", invalid)
	}
	want := []attribute.KeyValue{
		attribute.String("gen_ai.operation.name", "execute_tool"),
		attribute.String("gen_ai.tool.call.id", "toolu_01"),
		attribute.String("gen_ai.tool.name", "query_db"),
		attribute.String("input.mime_type", "application/json"),
		attribute.String("input.value", `{"sql":"SELECT 1"}`),
		attribute.Int64("loom.execution_time_ms", 12),
		attribute.Bool("loom.success", true),
		attribute.String("loom.tool_name", "query_db"),
		attribute.String("openinference.span.kind", "TOOL"),
		attribute.String("output.value", "1 row"),
		attribute.String("tool.name", "query_db"),
	}
	if !reflect.DeepEqual(kvs, want) {
		t.Errorf("golden mismatch:\n got %v\nwant %v", kvs, want)
	}
}

// TestExportAttributesUnaffectedOpikKeys pins the gen_ai.* keys Opik reads
// that this mapping keeps unchanged.
func TestExportAttributesUnaffectedOpikKeys(t *testing.T) {
	got := exportMap(t, SpanLLMCompletion, map[string]interface{}{
		"llm.model":        "claude-x",
		"llm.operation":    "chat",
		"llm.stop_reason":  "end_turn",
		"llm.tokens.input": 5, "llm.tokens.output": 6,
		AttrLLMTokensInputIncludesCache: false,
		"message.preview":               "q",
		"response.preview":              "a",
		"session.id":                    "s1",
		"llm.duration_ms":               int64(30),
	})
	wantString(t, got, "gen_ai.request.model", "claude-x")
	wantString(t, got, "gen_ai.operation.name", "chat")
	wantString(t, got, "gen_ai.response.finish_reasons", "end_turn")
	wantString(t, got, "gen_ai.prompt", "q")
	wantString(t, got, "gen_ai.completion", "a")
	wantString(t, got, "session.id", "s1")
	wantInt(t, got, "gen_ai.usage.input_tokens", 5) // no cache: same value as before
	wantInt(t, got, "gen_ai.usage.output_tokens", 6)
	wantInt(t, got, "gen_ai.usage.total_tokens", 11)
	wantInt(t, got, "loom.llm.duration_ms", 30)
	if v := got["loom.llm.tokens.input_includes_cache"]; v.Type() != attribute.BOOL || v.AsBool() {
		t.Errorf("loom.llm.tokens.input_includes_cache = %s, want false", v.String())
	}
}

// TestOTelTracerExportsTypedArraysWithRedaction checks the tracer path end to
// end: redaction must keep typed slices typed, and an unencodable value is
// reported to the OTel error handler and omitted.
func TestOTelTracerExportsTypedArraysWithRedaction(t *testing.T) {
	var (
		mu     sync.Mutex
		errMsg []string
	)
	previous := otel.GetErrorHandler()
	otel.SetErrorHandler(otel.ErrorHandlerFunc(func(err error) {
		mu.Lock()
		errMsg = append(errMsg, err.Error())
		mu.Unlock()
	}))
	t.Cleanup(func() { otel.SetErrorHandler(previous) })

	exp := tracetest.NewInMemoryExporter()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSampler(sdktrace.AlwaysSample()), sdktrace.WithSyncer(exp))
	t.Cleanup(func() { _ = provider.Shutdown(context.Background()) })
	tr := &OTelTracer{
		provider: provider,
		tracer:   provider.Tracer("loom-test"),
		privacy:  PrivacyConfig{RedactCredentials: true, RedactPII: true},
	}

	_, span := tr.StartSpan(context.Background(), SpanLLMCompletion)
	span.SetAttribute("llm.tools.names", []string{"a", "b"})
	span.SetAttribute("ids", []int{1, 2})
	span.SetAttribute("flags", []bool{true})
	span.SetAttribute("scores", []float64{0.5})
	span.SetAttribute("bad", map[string]interface{}{"ch": make(chan int)})
	span.SetAttribute("llm.tokens.input", 240)
	span.SetAttribute("llm.tokens.cache_read", 1600)
	span.SetAttribute("llm.tokens.output", 112)
	span.SetAttribute(AttrLLMTokensInputIncludesCache, false)
	tr.EndSpan(span)

	spans := exp.GetSpans()
	if len(spans) != 1 {
		t.Fatalf("got %d spans, want 1", len(spans))
	}
	got := make(map[string]attribute.Value)
	for _, kv := range spans[0].Attributes {
		got[string(kv.Key)] = kv.Value
	}
	for k, typ := range map[string]attribute.Type{
		"loom.llm.tools.names": attribute.STRINGSLICE,
		"loom.ids":             attribute.INT64SLICE,
		"loom.flags":           attribute.BOOLSLICE,
		"loom.scores":          attribute.FLOAT64SLICE,
	} {
		if got[k].Type() != typ {
			t.Errorf("%s type = %s, want %s", k, got[k].Type(), typ)
		}
	}
	wantAbsent(t, got, "loom.bad")
	wantString(t, got, "openinference.span.kind", "LLM")
	wantInt(t, got, "llm.token_count.prompt", 1840)
	wantInt(t, got, "gen_ai.usage.input_tokens", 1840)
	wantInt(t, got, "gen_ai.usage.cache_read.input_tokens", 1600)

	mu.Lock()
	defer mu.Unlock()
	if len(errMsg) == 0 {
		t.Error("unencodable attribute was not reported to the OTel error handler")
	}
}
