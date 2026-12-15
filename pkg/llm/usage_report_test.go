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
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	llmtypes "github.com/teradata-labs/loom/pkg/llm/types"
)

func TestUsageReportApplyWritesOnlyDifferingValues(t *testing.T) {
	var r UsageReport
	r.Provenance = UsageProvenance{Input: UsageUnreported, Output: UsageUnreported, Total: UsageUnreported}
	r.Report(UsageOutput, 4)
	r.Report(UsageInput, 9)
	u := llmtypes.Usage{InputTokens: 9, OutputTokens: 1, TotalTokens: 1}

	md := r.Apply(nil, u)
	assert.Equal(t, 4, md[MetadataUsageValuePrefix+"output"], "output differs from types.Usage")
	assert.NotContains(t, md, MetadataUsageValuePrefix+"input", "input equals types.Usage: no value key")
	assert.NotContains(t, md, MetadataUsageValuePrefix+"total", "an unreported counter has no value key")

	v, ok := ReportedUsageValue(u, md, UsageOutput)
	assert.True(t, ok)
	assert.Equal(t, 4, v)
	v, ok = ReportedUsageValue(u, md, UsageInput)
	assert.True(t, ok)
	assert.Equal(t, 9, v, "no value key: the types.Usage field")
	_, ok = ReportedUsageValue(u, md, UsageTotal)
	assert.False(t, ok)

	cp := r.CostProvenance(u)
	assert.Equal(t, UsageEstimated, cp.Output, "types.Usage holds another figure than the reported one")
	assert.Equal(t, UsageReported, cp.Input)
	assert.Equal(t, cp, CostProvenanceFrom(md), "the metadata gives the same cost provenance")

	for k := range md {
		assert.NotContains(t, strings.ToLower(k), "token", "credential redaction keeps the key %s", k)
	}
}

func TestUsageProvenanceApplyDropsValueOfUnreportedCounter(t *testing.T) {
	md := map[string]interface{}{MetadataUsageValuePrefix + "output": 4}
	md = UsageProvenance{Output: UsageUnreported}.Apply(md)
	assert.NotContains(t, md, MetadataUsageValuePrefix+"output")
	md = map[string]interface{}{MetadataUsageValuePrefix + "output": 4}
	md = UsageProvenance{Output: UsageReported}.Apply(md)
	assert.Equal(t, 4, md[MetadataUsageValuePrefix+"output"], "a reported counter keeps its value")
}

func TestMarkChunkCountFallback(t *testing.T) {
	r := NewUsageReport(UsageProvenance{Output: UsageUnreported, Total: UsageUnreported}, llmtypes.Usage{})
	r.MarkChunkCountFallback(0, UsageOutput, UsageTotal)
	assert.Equal(t, UsageProvenance{Output: UsageUnreported, Total: UsageUnreported}, r.Provenance, "no chunk count: nothing estimated")

	r.Report(UsageOutput, 4)
	r.MarkChunkCountFallback(2, UsageOutput, UsageTotal)
	assert.Equal(t, UsageReported, r.Provenance.Output, "a reported counter is not replaced by the chunk count")
	assert.Equal(t, UsageEstimated, r.Provenance.Total)
	v, ok := r.Value(UsageOutput)
	assert.True(t, ok)
	assert.Equal(t, 4, v)
}

func TestUsageReportMergeTakesReportedCountersOnly(t *testing.T) {
	var r UsageReport
	r.Report(UsageOutput, 7)
	var later UsageReport
	later.Report(UsageInput, 10)
	r.Merge(later)
	v, ok := r.Value(UsageOutput)
	assert.True(t, ok)
	assert.Equal(t, 7, v, "a later report without the counter keeps the earlier value")
	v, ok = r.Value(UsageInput)
	assert.True(t, ok)
	assert.Equal(t, 10, v)
}

// InstrumentedProvider records the reported value, not the types.Usage
// figure, on the span and in the completion event.
func TestInstrumentedProviderRecordsReportedValue(t *testing.T) {
	var r UsageReport
	r.Provenance = UsageProvenance{Input: UsageUnreported, Output: UsageUnreported, Total: UsageUnreported}
	r.Report(UsageOutput, 4)
	u := llmtypes.Usage{OutputTokens: 1, TotalTokens: 1}
	for _, stream := range []bool{false, true} {
		resp := &llmtypes.LLMResponse{Usage: u, Metadata: r.Apply(nil, u)}
		span := spanFor(t, resp, stream)
		require.Contains(t, span, "llm.tokens.output")
		assert.Equal(t, 4, span["llm.tokens.output"])
		assert.NotContains(t, span, MetadataUsageValuePrefix+"output", "the value key is not copied to the span")
		ev := eventAttrsFor(t, resp, stream)
		assert.Equal(t, 4, ev["output_tokens"])
	}
}
