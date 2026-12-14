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

package tracedb

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func i64(v int64) *int64 { return &v }

// The index rules Loom Desktop applied to its JSONL archive.
func TestSummarize_DesktopIndexRules(t *testing.T) {
	s := Summarize([]IndexSpan{
		{ParentID: "r", Name: "child-first", StartUs: i64(50), EndUs: i64(60), Status: "ok", LoomSession: "L1"},
		{Name: "root-late", StartUs: i64(40), EndUs: i64(100), Agent: "a1", LoomSession: "L1"},
		{Name: "root-early", StartUs: i64(10), Project: "p1", Status: "ERROR", Usage: Usage{InputTokens: 3, OutputTokens: 2, TotalTokens: 5, CostUSD: 0.5}},
		{ParentID: "r", Name: "x", StartUs: i64(20), EndUs: i64(30), Project: "p2", Agent: "a2", Usage: Usage{TotalTokens: 1}},
	})
	assert.Equal(t, "root-early", s.RootName, "earliest parentless span")
	assert.EqualValues(t, 10, s.StartUs)
	assert.EqualValues(t, 100, s.EndUs)
	assert.Equal(t, 4, s.SpanCount)
	assert.Equal(t, "p1", s.Project, "first span that has a project")
	assert.Equal(t, "a1", s.Agent)
	assert.Equal(t, "L1", s.Session, "single loom.session_id is the fallback")
	assert.True(t, s.HasError, "status compares case-insensitively")
	assert.EqualValues(t, 6, s.TotalTokens)
	assert.InDelta(t, 0.5, s.CostUSD, 1e-9)

	s = Summarize([]IndexSpan{
		{ParentID: "p", Name: "only-child", LoomSession: "A"},
		{ParentID: "p", Name: "other", LoomSession: "B", LineSessionID: ""},
	})
	assert.Equal(t, "only-child", s.RootName, "no parentless span: the first span")
	assert.Equal(t, "", s.Session, "conflicting loom.session_id gives none")
	assert.EqualValues(t, 0, s.StartUs)

	s = Summarize([]IndexSpan{{Name: "r", LineSessionID: "line-sess"}, {Name: "c", ParentID: "r", SessionAttr: "attr-sess"}})
	assert.Equal(t, "line-sess", s.Session, "the first span with either a session attribute or a line session wins")
}

func TestAccess_MatchesOwnerRule(t *testing.T) {
	cases := []struct {
		a     Access
		owner string
		want  bool
	}{
		{Access{Enforce: false, Caller: ""}, "u1", true},
		{Access{Enforce: false, Caller: "u1"}, "", true},
		{Access{Enforce: false, Caller: "u1"}, "u2", false},
		{Access{Enforce: true, Caller: ""}, "", false},
		{Access{Enforce: true, Caller: "u1"}, "u1", true},
		{Access{Enforce: true, Caller: "u1"}, "", false},
	}
	for _, c := range cases {
		assert.Equal(t, c.want, c.a.Allows(c.owner), "%+v owner=%q", c.a, c.owner)
	}
}

func TestSpanUsage(t *testing.T) {
	u := SpanUsage(map[string]string{"llm.token_count.prompt": "12254", "llm.token_count.completion": "346", "llm.cost.total": "0.07",
		"llm.model_name": "m", "phoenix.cumulative_llm_token_count.prompt": "999999"})
	assert.Equal(t, Usage{InputTokens: 12254, OutputTokens: 346, TotalTokens: 12600, CostUSD: 0.07, Model: "m"}, u)
}

// Loom's native llm.completion keys are indexed; the root span's usage.*
// turn totals are not, so a turn is never counted twice.
func TestSpanUsage_LoomNativeKeys(t *testing.T) {
	u := SpanUsage(map[string]string{"llm.tokens.input": "191", "llm.tokens.output": "6", "llm.tokens.total": "197",
		"llm.cost.usd": "0.0012155", "llm.model": "us.anthropic.claude-opus-4-5-20251101-v1:0"})
	if u.InputTokens != 191 || u.OutputTokens != 6 || u.TotalTokens != 197 || u.CostUSD != 0.0012155 || u.Model != "us.anthropic.claude-opus-4-5-20251101-v1:0" {
		t.Fatalf("native usage not read: %+v", u)
	}
	root := SpanUsage(map[string]string{"usage.input_tokens": "3", "usage.output_tokens": "10", "usage.cost_usd": "0.036"})
	if root != (Usage{}) {
		t.Fatalf("root-span turn totals must not be counted: %+v", root)
	}
	if got := SpanUsage(map[string]string{"llm.cost.total": "1.5", "llm.cost.usd": "9"}).CostUSD; got != 1.5 {
		t.Fatalf("llm.cost.total wins over llm.cost.usd, got %v", got)
	}
}
