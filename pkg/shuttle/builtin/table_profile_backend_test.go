// Copyright 2026 Teradata
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package builtin

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/teradata-labs/loom/pkg/fabric"
	"github.com/teradata-labs/loom/pkg/observability"
)

// recordingBackend is an ExecutionBackend that records every query the
// table_profile tool sends and whether the call carried a deadline. It
// answers each query with one row, which is all the tool needs to render.
type recordingBackend struct {
	mu          sync.Mutex
	fields      []fabric.Field
	queries     []string
	noDeadline  int
	schemaCalls int
	// refuse, when set, makes ExecuteQuery fail for a query it matches.
	refuse func(query string) bool
}

func (b *recordingBackend) Name() string { return "recording" }

func (b *recordingBackend) note(ctx context.Context) {
	if _, ok := ctx.Deadline(); !ok {
		b.noDeadline++
	}
}

func (b *recordingBackend) ExecuteQuery(ctx context.Context, query string) (*fabric.QueryResult, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.note(ctx)
	b.queries = append(b.queries, query)
	if b.refuse != nil && b.refuse(query) {
		return nil, errors.New("backend refused the query")
	}
	return &fabric.QueryResult{
		Type:    "rows",
		Rows:    []map[string]interface{}{{"__rows": 3}},
		Columns: []fabric.Column{{Name: "__rows"}},
	}, nil
}

func (b *recordingBackend) GetSchema(ctx context.Context, resource string) (*fabric.Schema, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.note(ctx)
	b.schemaCalls++
	return &fabric.Schema{Name: resource, Fields: b.fields}, nil
}

func (b *recordingBackend) ListResources(context.Context, map[string]string) ([]fabric.Resource, error) {
	return nil, nil
}

func (b *recordingBackend) GetMetadata(context.Context, string) (map[string]interface{}, error) {
	return nil, nil
}

func (b *recordingBackend) Ping(context.Context) error { return nil }

func (b *recordingBackend) Capabilities() *fabric.Capabilities { return &fabric.Capabilities{} }

func (b *recordingBackend) ExecuteCustomOperation(context.Context, string, map[string]interface{}) (interface{}, error) {
	return nil, nil
}

func (b *recordingBackend) Close() error { return nil }

func (b *recordingBackend) sent() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]string(nil), b.queries...)
}

// TestTableProfile_ColumnNameCannotInjectSQL checks identifier quoting. A
// column name comes from the backend's catalog, not from the caller, and a
// table can be created with any name in it. A double quote in the name must be
// doubled, and a dot in a column name is part of the name.
func TestTableProfile_ColumnNameCannotInjectSQL(t *testing.T) {
	hostile := `x" FROM t; DROP TABLE t; --`
	backend := &recordingBackend{fields: []fabric.Field{
		{Name: hostile, Type: "varchar"},
		{Name: "a.b", Type: "integer"},
	}}
	tool := NewTableProfileTool(backend)

	res, err := tool.Execute(context.Background(), map[string]interface{}{"tables": []interface{}{"main.t"}})
	require.NoError(t, err, "Execute must not return a Go error")
	require.True(t, res.Success, "profile must succeed: %+v", res.Error)

	queries := backend.sent()
	require.NotEmpty(t, queries, "the tool must send queries")
	quotedHostile := `"x"" FROM t; DROP TABLE t; --"`
	sawHostile, sawDotted := false, false
	for _, q := range queries {
		assert.NotContains(t, q, `x" FROM t`, "a quote in a column name must be doubled: %s", q)
		assert.NotContains(t, q, `"a"."b"`, "a dot in a column name is not a qualifier: %s", q)
		sawHostile = sawHostile || strings.Contains(q, quotedHostile)
		sawDotted = sawDotted || strings.Contains(q, `"a.b"`)
		assert.Contains(t, q, `"main"."t"`, "a table name is split on its dots: %s", q)
	}
	assert.True(t, sawHostile, "the hostile column must appear as one quoted identifier")
	assert.True(t, sawDotted, "the dotted column must appear as one quoted identifier")
}

// TestQuoteIdentifier is the table of the two quoting functions.
func TestQuoteIdentifier(t *testing.T) {
	cases := []struct {
		name, in, column, table string
	}{
		{"plain", "t", `"t"`, `"t"`},
		{"qualified", "main.t", `"main.t"`, `"main"."t"`},
		{"catalog qualified", "db.main.t", `"db.main.t"`, `"db"."main"."t"`},
		{"quote", `a"b`, `"a""b"`, `"a""b"`},
		{"only quotes", `""`, `""""""`, `""""""`},
		{"quote and dot", `a".b`, `"a"".b"`, `"a"""."b"`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.column, quoteColumn(tc.in), "quoteColumn(%q)", tc.in)
			assert.Equal(t, tc.table, quoteTable(tc.in), "quoteTable(%q)", tc.in)
		})
	}
}

// FuzzQuoteColumn checks that a quoted column is always one identifier: it
// starts and ends with a quote, and every quote inside is one of a pair.
func FuzzQuoteColumn(f *testing.F) {
	for _, seed := range []string{"a", `a"b`, `"`, `""`, `x" FROM t; --`, "a.b", ""} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, name string) {
		q := quoteColumn(name)
		if len(q) < 2 || q[0] != '"' || q[len(q)-1] != '"' {
			t.Fatalf("quoteColumn(%q) = %q: not wrapped in quotes", name, q)
		}
		inner := q[1 : len(q)-1]
		if strings.ReplaceAll(inner, `""`, "") != strings.ReplaceAll(name, `"`, "") {
			t.Fatalf("quoteColumn(%q) = %q: a quote inside is not doubled", name, q)
		}
		if strings.Count(inner, `"`) != 2*strings.Count(name, `"`) {
			t.Fatalf("quoteColumn(%q) = %q: wrong number of quotes", name, q)
		}
	})
}

// TestTableProfile_BoundsItsWork checks the three bounds of a profile: every
// backend call has a deadline, distinct counts read a bounded number of rows,
// and a type that cannot be compared gets no distinct count.
func TestTableProfile_BoundsItsWork(t *testing.T) {
	backend := &recordingBackend{fields: []fabric.Field{
		{Name: "id", Type: "INTEGER"},
		{Name: "payload", Type: "JSON"},
		{Name: "photo", Type: "BLOB"},
		{Name: "tags", Type: "VARCHAR[]"},
	}}
	// A backend that cannot compare a JSON value refuses the whole statement.
	backend.refuse = func(q string) bool {
		return strings.Contains(q, `DISTINCT "payload"`) || strings.Contains(q, `DISTINCT "photo"`) ||
			strings.Contains(q, `DISTINCT "tags"`)
	}
	tool := NewTableProfileTool(backend)

	res, err := tool.Execute(context.Background(), map[string]interface{}{"tables": []interface{}{"events"}})
	require.NoError(t, err, "Execute must not return a Go error")
	require.True(t, res.Success, "a column that cannot be compared must not fail the table: %v", res.Data)
	out, _ := res.Data.(string)
	assert.Contains(t, out, "TABLE events", "the table must be profiled")
	assert.NotContains(t, out, "PROFILE FAILED", "the table must not fail")

	backend.mu.Lock()
	noDeadline := backend.noDeadline
	backend.mu.Unlock()
	assert.Zero(t, noDeadline, "every backend call must carry a deadline")

	bounded := regexp.MustCompile(`(?s)count\(DISTINCT .* FROM \(SELECT \* FROM "events" LIMIT \d+\)`)
	sawDistinct := false
	for _, q := range backend.sent() {
		if !strings.Contains(q, "count(DISTINCT") {
			continue
		}
		sawDistinct = true
		assert.Regexp(t, bounded, q, "distinct counts must read a bounded number of rows")
		assert.Contains(t, q, `count(DISTINCT "id")`, "a comparable column keeps its distinct count")
	}
	assert.True(t, sawDistinct, "the comparable column must get a distinct count")
}

// TestTableProfile_DescriptionIsNeutral checks the description states which
// backends the tool supports and does not instruct the model about cost or
// assume a project.
func TestTableProfile_DescriptionIsNeutral(t *testing.T) {
	desc := NewTableProfileTool(nil).Description()
	for _, banned := range []string{"strongly advised", "in the project", "never one call per table", "reduce cost"} {
		assert.NotContains(t, desc, banned, "description must not contain %q", banned)
	}
	for _, backend := range []string{"DuckDB", "PostgreSQL", "SQLite"} {
		assert.Contains(t, desc, backend, "description must name supported backend %s", backend)
	}
}

// TestTableProfile_NoBackend checks a tool built with no backend refuses the
// call with an error result. It must not panic.
func TestTableProfile_NoBackend(t *testing.T) {
	res, err := NewTableProfileTool(nil).Execute(context.Background(),
		map[string]interface{}{"tables": []interface{}{"t"}})
	require.NoError(t, err, "Execute must not return a Go error")
	require.NotNil(t, res, "Execute must return a result")
	assert.False(t, res.Success, "a tool with no backend cannot profile")
}

// TestTableProfile_EmitsSpans checks the trace of one call: one span for the
// call, one span for each table, and the error of a failed table on its span.
func TestTableProfile_EmitsSpans(t *testing.T) {
	backend := &recordingBackend{fields: []fabric.Field{{Name: "id", Type: "INTEGER"}}}
	backend.refuse = func(q string) bool { return strings.Contains(q, `"broken"`) }
	tracer := observability.NewMockTracer()
	tool := NewTableProfileTool(backend)
	tool.SetTracer(tracer)

	res, err := tool.Execute(context.Background(), map[string]interface{}{
		"tables": []interface{}{"good", "broken"},
	})
	require.NoError(t, err, "Execute must not return a Go error")
	require.True(t, res.Success, "one profiled table makes the call a success")

	calls := tracer.GetSpansByName("tool.table_profile")
	require.Len(t, calls, 1, "one span for the call")
	assert.Equal(t, "recording", calls[0].Attributes["backend"], "backend attribute")
	assert.Equal(t, 2, calls[0].Attributes["tables.requested"], "tables.requested attribute")
	assert.Equal(t, 1, calls[0].Attributes["tables.profiled"], "tables.profiled attribute")
	assert.Equal(t, 1, calls[0].Attributes["tables.failed"], "tables.failed attribute")

	tables := tracer.GetSpansByName("table_profile.table")
	require.Len(t, tables, 2, "one span for each table")
	byName := map[string]*observability.Span{}
	for _, s := range tables {
		name, _ := s.Attributes["table"].(string)
		byName[name] = s
	}
	require.Contains(t, byName, "good", "span of the profiled table")
	require.Contains(t, byName, "broken", "span of the failed table")
	assert.NotEqual(t, observability.StatusError, byName["good"].Status.Code, "a profiled table is not an error")
	assert.Equal(t, observability.StatusError, byName["broken"].Status.Code, "a failed table records its error")
}

// TestTableProfile_CancelledCallStops checks a cancelled context: no backend
// call is made for the tables that remain.
func TestTableProfile_CancelledCallStops(t *testing.T) {
	backend := &recordingBackend{fields: []fabric.Field{{Name: "id", Type: "INTEGER"}}}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	res, err := NewTableProfileTool(backend).Execute(ctx, map[string]interface{}{
		"tables": []interface{}{"a", "b"},
	})
	require.NoError(t, err, "Execute must not return a Go error")
	assert.False(t, res.Success, "no table was profiled")
	assert.Empty(t, backend.sent(), "a cancelled call must send no query")
}
