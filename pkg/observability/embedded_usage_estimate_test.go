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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The embedded store keeps the token count it stored before usage provenance:
// a stream whose total the client estimated (the chunk count) records the
// estimate, and a call without reported usage records 0, as before.
func TestEmbeddedStoreTokenCountWithUsageProvenance(t *testing.T) {
	tracer, err := NewEmbeddedTracer(&EmbeddedConfig{StorageType: "memory", FlushInterval: 0})
	require.NoError(t, err)
	defer func() { _ = tracer.Close() }()

	tests := []struct {
		name  string
		attrs map[string]interface{}
		want  int32
	}{
		{"reported total", map[string]interface{}{"llm.tokens.total": 120}, 120},
		{"reported zero total", map[string]interface{}{"llm.tokens.total": 0}, 0},
		{"estimated total: the chunk count, as stored before",
			map[string]interface{}{AttrLLMUsageEstimateTotal: 37, "llm.usage_estimated.total": true, "llm.usage_unreported.total": true}, 37},
		{"unreported total: 0, as stored before", map[string]interface{}{"llm.usage_unreported.total": true}, 0},
		{"a reported total wins over an estimate", map[string]interface{}{"llm.tokens.total": 12, AttrLLMUsageEstimateTotal: 37}, 12},
		{"reported total differs from types.Usage: the stored total is types.Usage's (Anthropic, 17 reported, 10 stored)",
			map[string]interface{}{"llm.tokens.total": 17, AttrLLMUsageStoredTotal: 10}, 10},
		{"reported total differs from types.Usage: the stored total is types.Usage's (Bedrock SDK, 17 reported, 7 stored)",
			map[string]interface{}{"llm.tokens.total": 17, AttrLLMUsageStoredTotal: 7}, 7},
		{"explicit reported zero total differs from the chunk-count fallback: the stored total is the fallback",
			map[string]interface{}{"llm.tokens.total": 0, AttrLLMUsageStoredTotal: 2}, 2},
		{"stored total with no reported total", map[string]interface{}{AttrLLMUsageStoredTotal: 5}, 5},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			run := tracer.spanToEvalRun(&Span{Name: SpanLLMCompletion, Attributes: tt.attrs})
			assert.Equal(t, tt.want, run.TokenCount)
		})
	}
}

// The stored-total key is a plain number: credential redaction keeps it.
func TestUsageStoredTotalKeyIsNotACredential(t *testing.T) {
	assert.Equal(t, keyPlain, classifyCredentialKey(AttrLLMUsageStoredTotal))
}
