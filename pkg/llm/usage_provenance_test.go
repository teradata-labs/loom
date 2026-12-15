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

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	llmtypes "github.com/teradata-labs/loom/pkg/llm/types"
	"github.com/teradata-labs/loom/pkg/observability"
	"github.com/teradata-labs/loom/pkg/shuttle"
)

func TestJSONFields(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want map[string]bool
	}{
		{"present, zero included", `{"a":0,"b":3}`, map[string]bool{"a": true, "b": true}},
		{"null is not present", `{"a":null,"b":1}`, map[string]bool{"b": true}},
		{"empty object", `{}`, map[string]bool{}},
		{"not an object", `[1,2]`, nil},
		{"null", `null`, nil},
		{"empty", ``, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, JSONFields([]byte(tt.in)))
		})
	}
}

func TestSumSource(t *testing.T) {
	assert.Equal(t, UsageReported, SumSource(UsageReported, UsageReported))
	assert.Equal(t, UsageUnreported, SumSource(UsageUnreported, UsageUnreported), "no reported part: the sum means nothing")
	assert.Equal(t, UsageEstimated, SumSource(UsageReported, UsageUnreported), "partial parts: the client computed the sum")
	assert.Equal(t, UsageEstimated, SumSource(UsageUnreported, UsageEstimated), "a sum that carries an estimate is an estimate")
	assert.Equal(t, UsageEstimated, SumSource(UsageEstimated, UsageUnreported))
	assert.Equal(t, UsageUndeclared, SumSource(UsageReported, UsageUndeclared))
}

func TestUsageProvenanceRoundTrip(t *testing.T) {
	p := UsageProvenance{Input: UsageReported, Output: UsageEstimated, Total: UsageUnreported, CacheRead: UsageReported}
	md := p.Apply(map[string]interface{}{"model": "m"})
	assert.Equal(t, true, md["llm.usage_reported.input"])
	assert.Equal(t, true, md["llm.usage_unreported.output"], "an estimated counter is also unreported")
	assert.Equal(t, true, md["llm.usage_estimated.output"])
	assert.Equal(t, true, md["llm.usage_unreported.total"])
	assert.Equal(t, true, md["llm.usage_reported.cache_read"])
	for k := range md {
		assert.NotContains(t, k, "cache_write", "an undeclared counter writes nothing")
	}
	assert.Equal(t, p, UsageProvenanceFrom(md))

	// A second Apply replaces the first, so a wrapper can correct it.
	p.Output = UsageReported
	md = p.Apply(md)
	assert.Nil(t, md["llm.usage_estimated.output"])
	assert.Nil(t, md["llm.usage_unreported.output"])
	assert.Equal(t, p, UsageProvenanceFrom(md))

	assert.Nil(t, UsageProvenance{}.Apply(nil), "undeclared provenance allocates nothing")
}

func TestUsageProvenanceKeysSurviveCredentialRedaction(t *testing.T) {
	// Span-attribute credential redaction treats keys containing "token" (or
	// "secret", "password", "api"+"key") as credentials. The provenance keys
	// must not look like one, whatever value they carry.
	for _, c := range UsageCounters {
		for _, k := range []string{
			MetadataUsageReportedPrefix + string(c),
			MetadataUsageUnreportedPrefix + string(c),
			MetadataUsageEstimatedPrefix + string(c),
			SpanUsageEstimatePrefix + string(c),
		} {
			lk := strings.ToLower(k)
			for _, word := range []string{"token", "secret", "password", "key"} {
				assert.NotContains(t, lk, word, k)
			}
		}
	}
	assert.Equal(t, observability.AttrLLMUsageEstimateTotal, SpanUsageEstimatePrefix+string(UsageTotal),
		"the embedded store reads the estimate under this key")
}

func TestMarkCostProvenance(t *testing.T) {
	tests := []struct {
		name          string
		rate          CostRate
		missing       bool
		wantUnpriced  bool
		wantEstimated bool
	}{
		{"published, all reported", CostRatePublished, false, false, false},
		{"free, all reported", CostRateFree, false, false, false},
		{"free, counts unreported: a known zero", CostRateFree, true, false, false},
		{"no rate", CostRateNone, false, true, false},
		{"substitute rate", CostRateSubstitute, false, true, true},
		{"published rate, counts unreported", CostRatePublished, true, true, false},
		{"substitute rate, counts unreported: not an estimate", CostRateSubstitute, true, true, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			md := MarkCostProvenance(map[string]interface{}{MetadataCostEstimated: true}, tt.rate, tt.missing)
			if !tt.wantUnpriced {
				assert.Nil(t, md[MetadataCostUnpriced])
				return
			}
			assert.Equal(t, true, md[MetadataCostUnpriced])
			if tt.wantEstimated {
				assert.Equal(t, true, md[MetadataCostEstimated])
			} else {
				assert.Nil(t, md[MetadataCostEstimated])
			}
		})
	}
}

// provenanceProvider returns one fixed response from Chat and ChatStream.
type provenanceProvider struct{ resp *llmtypes.LLMResponse }

func (p *provenanceProvider) Chat(context.Context, []llmtypes.Message, []shuttle.Tool) (*llmtypes.LLMResponse, error) {
	return p.resp, nil
}

func (p *provenanceProvider) ChatStream(_ context.Context, _ []llmtypes.Message, _ []shuttle.Tool, _ llmtypes.TokenCallback) (*llmtypes.LLMResponse, error) {
	return p.resp, nil
}

func (p *provenanceProvider) Name() string  { return "provenance" }
func (p *provenanceProvider) Model() string { return "m" }

// spanFor runs one call through InstrumentedProvider and returns the span's
// attributes.
func spanFor(t *testing.T, resp *llmtypes.LLMResponse, stream bool) map[string]interface{} {
	t.Helper()
	tracer := newMockTracer()
	ip := NewInstrumentedProvider(&provenanceProvider{resp: resp}, tracer)
	msgs := []llmtypes.Message{{Role: "user", Content: "hi"}}
	var err error
	if stream {
		_, err = ip.ChatStream(context.Background(), msgs, nil, func(string) {})
	} else {
		_, err = ip.Chat(context.Background(), msgs, nil)
	}
	require.NoError(t, err)
	tracer.mu.Lock()
	defer tracer.mu.Unlock()
	for _, s := range tracer.spans {
		if s.Name == observability.SpanLLMCompletion {
			return s.Attributes
		}
	}
	t.Fatal("no llm.completion span")
	return nil
}

// eventAttrsFor runs one call and returns the attributes of the completion
// event (llm.call.completed or stream.completed) of its llm.completion span.
func eventAttrsFor(t *testing.T, resp *llmtypes.LLMResponse, stream bool) map[string]interface{} {
	t.Helper()
	tracer := newMockTracer()
	ip := NewInstrumentedProvider(&provenanceProvider{resp: resp}, tracer)
	msgs := []llmtypes.Message{{Role: "user", Content: "hi"}}
	var err error
	if stream {
		_, err = ip.ChatStream(context.Background(), msgs, nil, func(string) {})
	} else {
		_, err = ip.Chat(context.Background(), msgs, nil)
	}
	require.NoError(t, err)
	want := "llm.call.completed"
	if stream {
		want = "stream.completed"
	}
	tracer.mu.Lock()
	defer tracer.mu.Unlock()
	for _, s := range tracer.spans {
		for _, e := range s.Events {
			if e.Name == want {
				return e.Attributes
			}
		}
	}
	t.Fatalf("no %s event", want)
	return nil
}

func TestInstrumentedProviderRecordsUsageByProvenance(t *testing.T) {
	usage := llmtypes.Usage{InputTokens: 0, OutputTokens: 37, TotalTokens: 37, CacheReadInputTokens: 0, CostUSD: 0.5}
	tests := []struct {
		name    string
		prov    UsageProvenance
		want    map[string]interface{}
		absent  []string
		flagged []UsageCounter
	}{
		{
			name: "reported zeros are recorded",
			prov: UsageProvenance{Input: UsageReported, Output: UsageReported, Total: UsageReported, CacheRead: UsageReported, CacheWrite: UsageReported},
			want: map[string]interface{}{"llm.tokens.input": 0, "llm.tokens.output": 37, "llm.tokens.total": 37,
				"llm.tokens.cache_read": 0, "llm.tokens.cache_write": 0},
		},
		{
			name:    "unreported counters are left off and flagged",
			prov:    UsageProvenance{Input: UsageUnreported, Output: UsageReported, Total: UsageUnreported},
			want:    map[string]interface{}{"llm.tokens.output": 37},
			absent:  []string{"llm.tokens.input", "llm.tokens.total", "llm.tokens.cache_read", "llm.tokens.cache_write"},
			flagged: []UsageCounter{UsageInput, UsageTotal},
		},
		{
			name: "estimated counters go under the estimate key",
			prov: UsageProvenance{Input: UsageUnreported, Output: UsageEstimated, Total: UsageEstimated},
			want: map[string]interface{}{"llm.usage_estimate.output": 37, "llm.usage_estimate.total": 37,
				"llm.usage_estimated.output": true, "llm.usage_estimated.total": true},
			absent:  []string{"llm.tokens.input", "llm.tokens.output", "llm.tokens.total"},
			flagged: []UsageCounter{UsageInput, UsageOutput, UsageTotal},
		},
		{
			name:   "undeclared keeps the previous recording",
			prov:   UsageProvenance{},
			want:   map[string]interface{}{"llm.tokens.input": 0, "llm.tokens.output": 37, "llm.tokens.total": 37},
			absent: []string{"llm.tokens.cache_read", "llm.tokens.cache_write"},
		},
	}
	for _, tt := range tests {
		for _, stream := range []bool{false, true} {
			name := tt.name + "/unary"
			if stream {
				name = tt.name + "/stream"
			}
			t.Run(name, func(t *testing.T) {
				resp := &llmtypes.LLMResponse{Content: "x", Usage: usage, Metadata: tt.prov.Apply(map[string]interface{}{})}
				attrs := spanFor(t, resp, stream)
				for k, v := range tt.want {
					assert.Equal(t, v, attrs[k], k)
				}
				for _, k := range tt.absent {
					_, ok := attrs[k]
					assert.False(t, ok, "%s must be absent", k)
				}
				for _, c := range tt.flagged {
					assert.Equal(t, true, attrs[MetadataUsageUnreportedPrefix+string(c)], c)
				}
				for _, c := range UsageCounters {
					_, reportedKey := attrs[MetadataUsageReportedPrefix+string(c)]
					assert.False(t, reportedKey, "the reported marker stays in metadata")
				}
				assert.Equal(t, 0.5, attrs["llm.cost.usd"], "the cost is recorded whatever the provenance")
				events := eventAttrsFor(t, resp, stream)
				for _, e := range usageEventKeys {
					v, ok := events[e.key]
					if tt.prov.Missing(e.counter) {
						assert.False(t, ok, "event %s must not carry an unreported or estimated count", e.key)
						continue
					}
					if tt.prov.Source(e.counter) == UsageReported || !tt.prov.Declared() {
						assert.Equal(t, UsageValue(usage, e.counter), v, e.key)
					}
				}
				assert.Equal(t, usage, resp.Usage, "types.Usage is not changed")
			})
		}
	}
}
