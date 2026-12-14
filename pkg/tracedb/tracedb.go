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

// Package tracedb keeps traces in the Loom database: spans the server records
// live (through the GetTrace trace store, the one span pipeline) and spans
// imported from archives. Every trace has an owner; reads go through Access,
// which applies the server's owner rule.
package tracedb

import (
	"context"
	"strconv"
	"strings"
)

// Source labels.
const (
	SourceLive = "live"
)

// Attribute keys the trace index reads.
const (
	AttrProject = "phoenix.project"
	// AttrLoomProject is the project a live Loom request ran in, as the
	// client named it (Loom Desktop sends its active project). It wins over
	// AttrProject, which only the Phoenix exporter sets.
	AttrLoomProject = "loom.project"
	AttrAgent       = "gen_ai.agent.id"
	AttrSession     = "session.id"
	AttrLoomSession = "loom.session_id"
)

// SpanProject is the project a span is filed under: loom.project when the
// request named one, else phoenix.project.
func SpanProject(attrs map[string]string) string {
	if p := strings.TrimSpace(attrs[AttrLoomProject]); p != "" {
		return p
	}
	return attrs[AttrProject]
}

// Event is a span event.
type Event struct {
	Name        string            `json:"name"`
	TimestampUs *int64            `json:"timestampUs,omitempty"`
	Attributes  map[string]string `json:"attributes,omitempty"`
}

// Span is one stored span. Times are Unix microseconds; nil when unknown.
type Span struct {
	TraceID       string
	SpanID        string
	ParentID      string
	Name          string
	StartUs       *int64
	EndUs         *int64
	DurationUs    *int64
	Status        string // ok, error, unset
	StatusMessage string
	Attributes    map[string]string
	Events        []Event
	// LineSessionID is an archive line's own session_id, kept for the index.
	LineSessionID string
	Owner         string
	Source        string
}

// Summary is one trace's index row.
type Summary struct {
	TraceID      string
	RootName     string
	StartUs      int64
	EndUs        int64
	SpanCount    int
	Project      string
	Agent        string
	Session      string
	HasError     bool
	Referenced   bool
	Source       string
	Owner        string
	InputTokens  int64
	OutputTokens int64
	TotalTokens  int64
	CostUSD      float64
}

// Usage is the token and cost usage one span reports.
type Usage struct {
	InputTokens  int64
	OutputTokens int64
	TotalTokens  int64
	CostUSD      float64
	Model        string
}

// SpanUsage reads a span's own LLM usage (not Phoenix's cumulative counts).
func SpanUsage(attrs map[string]string) Usage {
	num := func(keys ...string) int64 {
		for _, k := range keys {
			if v, ok := attrs[k]; ok {
				if n, err := strconv.ParseFloat(strings.TrimSpace(v), 64); err == nil {
					return int64(n)
				}
			}
		}
		return 0
	}
	u := Usage{
		// OpenInference / GenAI keys (Phoenix exports), then Loom's native
		// llm.completion keys. Loom's root-span usage.* keys are turn totals
		// and are not read, so a turn is never counted twice.
		InputTokens:  num("llm.token_count.prompt", "gen_ai.usage.input_tokens", "llm.tokens.input"),
		OutputTokens: num("llm.token_count.completion", "gen_ai.usage.output_tokens", "llm.tokens.output"),
		TotalTokens:  num("llm.token_count.total", "llm.tokens.total"),
		Model:        firstNonEmpty(attrs["llm.model_name"], attrs["gen_ai.request.model"], attrs["llm.model"]),
	}
	if u.TotalTokens == 0 {
		u.TotalTokens = u.InputTokens + u.OutputTokens
	}
	for _, k := range []string{"llm.cost.total", "llm.cost.usd"} {
		if v, ok := attrs[k]; ok {
			if f, err := strconv.ParseFloat(strings.TrimSpace(v), 64); err == nil {
				u.CostUSD = f
				break
			}
		}
	}
	return u
}

func firstNonEmpty(vs ...string) string {
	for _, v := range vs {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

// IndexSpan is what Summarize needs from a span, in recording order.
type IndexSpan struct {
	ParentID      string
	Name          string
	StartUs       *int64
	EndUs         *int64
	Status        string
	Project       string
	Agent         string
	SessionAttr   string
	LoomSession   string
	LineSessionID string
	Usage         Usage
}

// Summarize computes a trace's index row from its spans in recording order,
// with the same rules Loom Desktop applied to the JSONL archive:
//   - the root is the earliest parentless span; with none, the first span;
//   - project, agent and session come from the first span that has them,
//     session falling back to the archive line's session_id and then to the
//     trace's single loom.session_id (none if spans disagree);
//   - start and end are the earliest start and latest end (or start);
//   - the trace has an error when any span's status is "error".
func Summarize(spans []IndexSpan) Summary {
	var s Summary
	var rootStart *int64
	start, end := int64(0), int64(0)
	haveStart, haveEnd := false, false
	loomSession, loomConflict := "", false
	for _, sp := range spans {
		s.SpanCount++
		if sp.StartUs != nil && (!haveStart || *sp.StartUs < start) {
			start, haveStart = *sp.StartUs, true
		}
		e := sp.EndUs
		if e == nil {
			e = sp.StartUs
		}
		if e != nil && (!haveEnd || *e > end) {
			end, haveEnd = *e, true
		}
		if strings.TrimSpace(sp.ParentID) == "" {
			at := int64(1<<63 - 1)
			if sp.StartUs != nil {
				at = *sp.StartUs
			}
			if rootStart == nil || at < *rootStart {
				s.RootName = sp.Name
				rootStart = &at
			}
		} else if rootStart == nil && s.RootName == "" {
			s.RootName = sp.Name
		}
		if s.Project == "" {
			s.Project = strings.TrimSpace(sp.Project)
		}
		if s.Agent == "" {
			s.Agent = strings.TrimSpace(sp.Agent)
		}
		if s.Session == "" {
			s.Session = firstNonEmpty(strings.TrimSpace(sp.SessionAttr), strings.TrimSpace(sp.LineSessionID))
		}
		if ls := strings.TrimSpace(sp.LoomSession); ls != "" {
			switch {
			case loomSession == "":
				loomSession = ls
			case loomSession != ls:
				loomConflict = true
			}
		}
		if strings.EqualFold(sp.Status, "error") {
			s.HasError = true
		}
		s.InputTokens += sp.Usage.InputTokens
		s.OutputTokens += sp.Usage.OutputTokens
		s.TotalTokens += sp.Usage.TotalTokens
		s.CostUSD += sp.Usage.CostUSD
	}
	if s.Session == "" && !loomConflict {
		s.Session = loomSession
	}
	if haveStart {
		s.StartUs = start
	}
	if haveEnd {
		s.EndUs = end
	} else {
		s.EndUs = s.StartUs
	}
	return s
}

// CanonicalTraceID normalizes a trace ID for lookup: trimmed, lower case,
// without dashes.
func CanonicalTraceID(id string) string {
	return strings.ToLower(strings.ReplaceAll(strings.TrimSpace(id), "-", ""))
}

// Access is the caller's right to read traces, mirroring the server's owner
// rule: with ownership enforced a trace is readable only by its owner (and
// never by a blank caller); otherwise a blank caller reads everything and a
// named caller reads its own and ownerless traces.
type Access struct {
	Enforce bool
	Caller  string
}

// Allows reports whether the caller may read a trace owned by owner.
func (a Access) Allows(owner string) bool {
	if a.Enforce {
		return a.Caller != "" && owner == a.Caller
	}
	return a.Caller == "" || owner == "" || owner == a.Caller
}

// SQL returns a WHERE fragment (over column) and its arguments that admit
// exactly the rows Allows admits.
func (a Access) SQL(column string) (string, []any) {
	switch {
	case a.Enforce && a.Caller == "":
		return "0", nil
	case a.Enforce:
		return column + " = ?", []any{a.Caller}
	case a.Caller == "":
		return "1", nil
	default:
		return "(" + column + " = '' OR " + column + " = ?)", []any{a.Caller}
	}
}

// ListQuery selects traces for a page.
type ListQuery struct {
	Search         string
	TraceID        string
	Project        string
	Agent          string
	Session        string
	Source         string
	ReferencedIDs  []string
	ReferencedOnly bool
	Offset         int
	Limit          int
	IncludeFacets  bool
}

// Facet is a value and how many traces have it.
type Facet struct {
	Value string
	Count int
}

// ListResult is a page of traces.
type ListResult struct {
	TotalTraces     int
	TotalSpans      int64
	Matched         int
	Offset          int
	Limit           int
	Items           []Summary
	Projects        []Facet
	Agents          []Facet
	Sessions        []Facet
	ReferencedCount int
}

// OverviewQuery scopes a grouped overview.
type OverviewQuery struct {
	Project       string
	Agent         string
	Session       string
	ReferencedIDs []string
	Offset        int
	Limit         int
}

// Group is the traces of one project, agent and session.
type Group struct {
	Project       string
	Agent         string
	Session       string
	Count         int
	Referenced    int
	LatestStartUs int64
}

// Overview groups traces.
type Overview struct {
	TotalTraces     int
	TotalSpans      int64
	ReferencedCount int
	GroupTotal      int
	Groups          []Group
}

// SourceStats counts one source's traces.
type SourceStats struct {
	Source       string
	Traces       int
	Spans        int64
	FirstStartUs int64
	LastStartUs  int64
}

// ImportResult reports an archive import.
type ImportResult struct {
	SHA256          string
	Source          string
	AlreadyImported bool
	Lines           int
	SpansInserted   int
	SpansPresent    int // already stored with identical content
	SpansEnriched   int // already stored; this copy added attributes
	SpansConflict   int // already stored with other content; kept, this copy recorded
	SpansSkipped    int // excluded or owned by another owner
	Traces          int
	// Phoenix evaluation data added by this run (rows already stored are not counted).
	Annotations        int
	SessionAnnotations int
	SpanCosts          int
	Sessions           int
	EvaluationsSkipped int // rows of traces that are excluded or owned by another owner
}

// ImportOptions controls an import.
type ImportOptions struct {
	Owner string
	// ExcludeTraceIDs are never imported (for example known synthetic test traces).
	ExcludeTraceIDs map[string]bool
}

// Store keeps traces.
type Store interface {
	// PutSpans stores live spans (each carries its trace's owner). Spans of a
	// trace stored under another owner are dropped.
	PutSpans(ctx context.Context, spans []*Span) error
	// Trace returns a trace's owner and spans, or found=false.
	Trace(ctx context.Context, traceID string) (owner string, spans []*Span, found bool, err error)
	List(ctx context.Context, a Access, q ListQuery) (*ListResult, error)
	Overview(ctx context.Context, a Access, q OverviewQuery) (*Overview, error)
	Stats(ctx context.Context, a Access) ([]SourceStats, error)
	ImportJSONL(ctx context.Context, path string, opts ImportOptions) (*ImportResult, error)
	ImportPhoenix(ctx context.Context, path string, opts ImportOptions) (*ImportResult, error)
	// SetOwner gives every trace owned by from to to, with its spans, import
	// records and Phoenix evaluation data, and returns how many traces and spans moved.
	SetOwner(ctx context.Context, from, to string) (traces, spans int, err error)
}
