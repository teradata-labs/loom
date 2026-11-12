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
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/teradata-labs/loom/pkg/fabric"
	"github.com/teradata-labs/loom/pkg/observability"
	"github.com/teradata-labs/loom/pkg/shuttle"
)

// TableProfileTool returns a table's shape in one call: row count, per-column
// profile (type, nulls, distinct, min/max, value frequencies for
// low-cardinality columns) and sample rows. It shows facts a caller did not
// think to ask about: a timestamp that never changes, a sentinel value, a
// format that does not match the column name.
//
// An embedder constructs it with its backend (NewTableProfileTool); it is not
// in builtin.ByName. It is composed from ExecutionBackend.GetSchema and
// ExecuteQuery, and the SQL it sends is not portable to every backend. It
// needs double-quoted identifiers, LIMIT, a subquery in FROM, and GROUP BY
// and ORDER BY by position. DuckDB, PostgreSQL and SQLite accept that SQL.
// Only DuckDB is tested here (TestTableProfileLiveDuckDB). Teradata, SQL
// Server and Oracle have no LIMIT, and MySQL reads a double-quoted name as a
// string unless ANSI_QUOTES is set: do not give this tool such a backend.
type TableProfileTool struct {
	backend fabric.ExecutionBackend
	// tracer receives one span for each call and one for each table.
	tracer observability.Tracer
}

const (
	// profileMaxColumns bounds the profile for very wide tables.
	profileMaxColumns = 40
	// profileLowCardinality is the distinct-count threshold under which a
	// column's value frequencies are shown — flag/status/sentinel territory.
	profileLowCardinality = 10
	// profileMaxFreqColumns bounds how many columns get a frequency query.
	profileMaxFreqColumns = 6
	// profileSampleRows is the number of sample rows appended.
	profileSampleRows = 5
	// profileMaxTables bounds one batch call; beyond it the rest are named,
	// not profiled.
	profileMaxTables = 20
	// profileScanRows bounds the rows the per-column aggregates read. A
	// distinct count on every column of a large table is a full scan with a
	// hash table for each column; over this many rows the profile describes
	// the first profileScanRows rows and says so.
	profileScanRows = 100000
	// profileTableTimeout bounds the backend calls of one table.
	profileTableTimeout = 60 * time.Second
	// profileNotCounted is shown where a distinct count was not asked for.
	profileNotCounted = "n/a"
)

// NewTableProfileTool wraps the given backend. The backend must accept the SQL
// described on TableProfileTool. Spans go to a no-op tracer until SetTracer.
func NewTableProfileTool(backend fabric.ExecutionBackend) *TableProfileTool {
	return &TableProfileTool{backend: backend, tracer: observability.NewNoOpTracer()}
}

// SetTracer sets the tracer that receives the tool's spans. The embedder that
// builds the tool calls it; nil restores the no-op tracer.
func (t *TableProfileTool) SetTracer(tracer observability.Tracer) {
	if tracer == nil {
		tracer = observability.NewNoOpTracer()
	}
	t.tracer = tracer
}

// Name returns the tool name.
func (t *TableProfileTool) Name() string { return "table_profile" }

// Backend returns "": the backend is given to NewTableProfileTool, not looked
// up by name. It does not mean the tool works on every backend; see
// TableProfileTool.
func (t *TableProfileTool) Backend() string { return "" }

// Description returns the tool description.
func (t *TableProfileTool) Description() string {
	return fmt.Sprintf(`Profiles tables and views: row count, a profile of each column (type, nulls, distinct values, min/max, value frequencies for low-cardinality columns) and %d sample rows. Pass up to %d names in "tables"; each one is profiled on its own, so one unknown name does not fail the others. On a table of more than %d rows the column profile covers the first %d rows and says so. Works on backends that accept double-quoted identifiers and LIMIT (DuckDB, PostgreSQL, SQLite).`,
		profileSampleRows, profileMaxTables, profileScanRows, profileScanRows)
}

// InputSchema returns the JSON schema for the tool input.
func (t *TableProfileTool) InputSchema() *shuttle.JSONSchema {
	return shuttle.NewObjectSchema(
		"Parameters for profiling tables",
		map[string]*shuttle.JSONSchema{
			"tables": shuttle.NewArraySchema(
				fmt.Sprintf("Tables or views to profile, at most %d in one call.", profileMaxTables),
				shuttle.NewStringSchema("Table or view name, optionally schema-qualified."),
			),
		},
		[]string{"tables"},
	)
}

// parseProfileTables extracts the batch, coercing the shapes the schema does
// not advertise: the legacy single "table" string parameter.
func parseProfileTables(params map[string]interface{}) []string {
	var out []string
	if raw, ok := params["tables"].([]interface{}); ok {
		for _, r := range raw {
			if s, ok := r.(string); ok && strings.TrimSpace(s) != "" {
				out = append(out, strings.TrimSpace(s))
			}
		}
		return out
	}
	if s, ok := params["table"].(string); ok && strings.TrimSpace(s) != "" {
		out = append(out, strings.TrimSpace(s))
	}
	return out
}

// safeIdentifier admits plain identifiers, schema-qualified (main.t) and
// catalog-qualified (db.main.t — attached-database form) names only;
// everything else is rejected rather than quoted into a query. It is the check
// on a table name, which the caller supplies. A column name comes from the
// backend's catalog and is quoted by quoteColumn.
var safeIdentifier = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_$]*(\.[A-Za-z_][A-Za-z0-9_$]*){0,2}$`)

// Execute profiles each named table independently: one unknown table costs
// its own section, never the batch.
func (t *TableProfileTool) Execute(ctx context.Context, params map[string]interface{}) (*shuttle.Result, error) {
	start := time.Now()

	tables := parseProfileTables(params)
	if len(tables) == 0 {
		return &shuttle.Result{
			Success:         false,
			Error:           &shuttle.Error{Code: "INVALID_PARAMS", Message: "tables is required"},
			ExecutionTimeMs: time.Since(start).Milliseconds(),
		}, nil
	}
	if t.backend == nil {
		return &shuttle.Result{
			Success: false,
			Error: &shuttle.Error{
				Code:    "BACKEND_UNAVAILABLE",
				Message: "table_profile was built with no backend",
			},
			ExecutionTimeMs: time.Since(start).Milliseconds(),
		}, nil
	}

	ctx, span := t.tracer.StartSpan(ctx, "tool.table_profile",
		observability.WithAttribute("backend", t.backend.Name()),
		observability.WithAttribute("tables.requested", len(tables)))
	defer t.tracer.EndSpan(span)
	skipped := 0
	if len(tables) > profileMaxTables {
		skipped = len(tables) - profileMaxTables
		tables = tables[:profileMaxTables]
	}

	sections := make([]string, 0, len(tables))
	failed := 0
	for _, table := range tables {
		if err := ctx.Err(); err != nil {
			sections = append(sections, fmt.Sprintf("TABLE %s — NOT PROFILED: the call was cancelled", table))
			failed++
			continue
		}
		body, err := t.profileTable(ctx, table)
		if err != nil {
			sections = append(sections, fmt.Sprintf("TABLE %s — PROFILE FAILED: %v", table, err))
			failed++
			continue
		}
		sections = append(sections, body)
	}
	out := strings.Join(sections, "\n\n")
	if skipped > 0 {
		out += fmt.Sprintf("\n\n[%d more tables not profiled — max %d per call, call again for the rest]", skipped, profileMaxTables)
	}
	span.SetAttribute("tables.profiled", len(tables)-failed)
	span.SetAttribute("tables.failed", failed)
	span.SetAttribute("tables.skipped", skipped)
	return &shuttle.Result{
		Success:         failed < len(tables),
		Data:            out,
		ExecutionTimeMs: time.Since(start).Milliseconds(),
	}, nil
}

// profileTable profiles one table under its own deadline and its own span, so
// one slow table costs profileTableTimeout and no more, and a trace shows
// which table the time went to. Execute calls it once for each name.
func (t *TableProfileTool) profileTable(ctx context.Context, table string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, profileTableTimeout)
	defer cancel()
	ctx, span := t.tracer.StartSpan(ctx, "table_profile.table",
		observability.WithAttribute("table", table))
	defer t.tracer.EndSpan(span)

	body, err := t.profileOne(ctx, table, span)
	if err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			err = fmt.Errorf("not finished in %s: %w", profileTableTimeout, err)
		}
		span.RecordError(err)
		return "", err
	}
	return body, nil
}

// profileOne assembles one table's profile from backend primitives. It reports
// what it did on span.
func (t *TableProfileTool) profileOne(ctx context.Context, table string, span *observability.Span) (string, error) {
	if !safeIdentifier.MatchString(table) {
		return "", fmt.Errorf("%q is not a plain table name", table)
	}
	from := quoteTable(table)
	// The per-column aggregates read at most profileScanRows rows.
	scanned := fmt.Sprintf("(SELECT * FROM %s LIMIT %d) AS __scan", from, profileScanRows)

	schema, err := t.backend.GetSchema(ctx, table)
	if err != nil {
		return "", err
	}
	fields := schema.Fields
	truncatedCols := false
	if len(fields) > profileMaxColumns {
		fields = fields[:profileMaxColumns]
		truncatedCols = true
	}

	// The row count is of the whole table: one count(*), no per-column work.
	countRes, err := t.backend.ExecuteQuery(ctx, fmt.Sprintf("SELECT count(*) AS __rows FROM %s", from))
	if err != nil {
		return "", err
	}
	if len(countRes.Rows) == 0 {
		return "", fmt.Errorf("row count query returned nothing")
	}
	rowCount := cellString(countRes.Rows[0]["__rows"])

	// One aggregate query carries nulls/distinct/min/max for every column,
	// over the bounded scan. A distinct count is asked only where the type can
	// be compared, and min/max only where it can be ordered: a backend refuses
	// the whole statement for one column it cannot compare.
	type colStat struct {
		nulls, distinct string
		minVal, maxVal  string
		hasRange        bool
	}
	aggregate := func(withValues bool) (map[string]interface{}, error) {
		sel := []string{"count(*) AS __scanned"}
		for i, f := range fields {
			q := quoteColumn(f.Name)
			sel = append(sel, fmt.Sprintf("count(*) - count(%s) AS __n%d", q, i))
			if withValues && typeComparable(f.Type) {
				sel = append(sel, fmt.Sprintf("count(DISTINCT %s) AS __d%d", q, i))
			}
			if withValues && typeHasRange(f.Type) {
				sel = append(sel,
					fmt.Sprintf("min(%s) AS __min%d", q, i),
					fmt.Sprintf("max(%s) AS __max%d", q, i),
				)
			}
		}
		res, err := t.backend.ExecuteQuery(ctx, fmt.Sprintf("SELECT %s FROM %s", strings.Join(sel, ", "), scanned))
		if err != nil {
			return nil, err
		}
		if len(res.Rows) == 0 {
			return nil, fmt.Errorf("profile query returned nothing")
		}
		return res.Rows[0], nil
	}
	// The type names are the backend's own, so the comparable-type list can
	// miss one. When the backend refuses the statement, the profile keeps the
	// null counts and says the value statistics are absent.
	valuesProfiled := true
	agg, err := aggregate(true)
	if err != nil && ctx.Err() == nil {
		span.SetAttribute("values.fallback", err.Error())
		valuesProfiled = false
		agg, err = aggregate(false)
	}
	if err != nil {
		return "", err
	}
	scannedRows := cellString(agg["__scanned"])
	stats := make(map[string]*colStat, len(fields))
	for i, f := range fields {
		st := &colStat{
			nulls:    cellString(agg[fmt.Sprintf("__n%d", i)]),
			distinct: profileNotCounted,
		}
		if valuesProfiled && typeComparable(f.Type) {
			st.distinct = cellString(agg[fmt.Sprintf("__d%d", i)])
		}
		if valuesProfiled && typeHasRange(f.Type) {
			st.minVal = cellString(agg[fmt.Sprintf("__min%d", i)])
			st.maxVal = cellString(agg[fmt.Sprintf("__max%d", i)])
			st.hasRange = true
		}
		stats[f.Name] = st
	}
	span.SetAttribute("columns", len(fields))
	span.SetAttribute("rows", rowCount)
	span.SetAttribute("values.profiled", valuesProfiled)

	// Value frequencies for low-cardinality columns — flags, statuses,
	// sentinels. Bounded in column count; ordered by frequency.
	freqs := make(map[string]string, profileMaxFreqColumns)
	freqCols := 0
	for _, f := range fields {
		if freqCols >= profileMaxFreqColumns {
			break
		}
		st := stats[f.Name]
		if !isSmallCount(st.distinct, profileLowCardinality) {
			continue
		}
		freqCols++
		q := quoteColumn(f.Name)
		fr, ferr := t.backend.ExecuteQuery(ctx, fmt.Sprintf(
			"SELECT %s AS v, count(*) AS n FROM %s GROUP BY 1 ORDER BY 2 DESC LIMIT %d",
			q, scanned, profileLowCardinality))
		if ferr != nil {
			// The frequencies of one column are an addition to the profile:
			// the column keeps its row without them.
			continue
		}
		parts := make([]string, 0, len(fr.Rows))
		for _, r := range fr.Rows {
			v := "NULL"
			if r["v"] != nil {
				v = fmt.Sprintf("'%v'", r["v"])
			}
			parts = append(parts, fmt.Sprintf("%s (%s)", v, cellString(r["n"])))
		}
		freqs[f.Name] = strings.Join(parts, " · ")
	}

	sample, err := t.backend.ExecuteQuery(ctx,
		fmt.Sprintf("SELECT * FROM %s LIMIT %d", from, profileSampleRows))
	if err != nil {
		return "", err
	}

	// Render.
	var b strings.Builder
	b.WriteString(fmt.Sprintf("TABLE %s — %s rows\n", table, rowCount))
	if scannedRows != "" && scannedRows != rowCount {
		b.WriteString(fmt.Sprintf("[column profile covers the first %s rows]\n", scannedRows))
	}
	if !valuesProfiled {
		b.WriteString("[distinct, min and max are absent: the backend refused the statement that counts them]\n")
	}
	b.WriteString("\n")
	header := []string{"column", "type", "nulls", "distinct", "min", "max", "values"}
	rows := make([][]string, 0, len(fields))
	for _, f := range fields {
		st := stats[f.Name]
		minV, maxV := "", ""
		if st.hasRange {
			minV, maxV = st.minVal, st.maxVal
		}
		rows = append(rows, []string{f.Name, f.Type, st.nulls, st.distinct, minV, maxV, freqs[f.Name]})
	}
	writeAligned(&b, header, rows)
	if truncatedCols {
		b.WriteString(fmt.Sprintf("[%d more columns not shown]\n", len(schema.Fields)-profileMaxColumns))
	}

	b.WriteString(fmt.Sprintf("\nSAMPLE (%d rows)\n", len(sample.Rows)))
	sampleCols := make([]string, 0, len(sample.Columns))
	for _, c := range sample.Columns {
		sampleCols = append(sampleCols, c.Name)
	}
	b.WriteString(renderQueryRows(sampleCols, sample.Rows, 0))

	return b.String(), nil
}

// quoteColumn renders a column name as one double-quoted SQL identifier. A
// double quote inside the name is doubled, so the name cannot end the
// identifier, and a dot is part of the name. profileOne uses it for every
// column name: the names come from the backend's catalog, where a table can be
// created with any text as a column name.
func quoteColumn(name string) string {
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}

// quoteTable renders a table name as a double-quoted SQL identifier, with each
// part of a schema- or catalog-qualified name quoted on its own. profileOne
// calls it after safeIdentifier has accepted the name; the quote doubling is
// kept so the function is safe for a caller that has not checked.
func quoteTable(name string) string {
	parts := strings.Split(name, ".")
	for i, p := range parts {
		parts[i] = quoteColumn(p)
	}
	return strings.Join(parts, ".")
}

// typeComparable reports whether count(DISTINCT) is asked for a column of
// this type. Document, binary, nested and geometry types are left out: some
// backends cannot compare them (PostgreSQL json and xml have no equality
// operator) and the others pay a large cost for a number that says little.
func typeComparable(sqlType string) bool {
	tl := strings.ToLower(sqlType)
	for _, kw := range []string{"json", "xml", "blob", "bytea", "binary", "clob", "[]", "array", "list", "struct", "map", "union", "geometry", "geography"} {
		if strings.Contains(tl, kw) {
			return false
		}
	}
	return true
}

// typeHasRange reports whether min/max is meaningful and cheap for the type.
// A type that cannot be compared has no range.
func typeHasRange(sqlType string) bool {
	if !typeComparable(sqlType) {
		return false
	}
	tl := strings.ToLower(sqlType)
	for _, kw := range []string{"int", "decimal", "numeric", "double", "float", "real", "date", "time", "varchar", "char", "text", "string"} {
		if strings.Contains(tl, kw) {
			return true
		}
	}
	return false
}

// isSmallCount reports whether a numeric string is in (0, limit].
func isSmallCount(s string, limit int) bool {
	n := 0
	if _, err := fmt.Sscanf(s, "%d", &n); err != nil {
		return false
	}
	return n > 0 && n <= limit
}

// cellString renders an aggregate cell, NULL-safe.
func cellString(v interface{}) string {
	if v == nil {
		return ""
	}
	return fmt.Sprint(v)
}

// writeAligned renders rows under a header with column alignment.
func writeAligned(b *strings.Builder, header []string, rows [][]string) {
	widths := make([]int, len(header))
	for i, h := range header {
		widths[i] = len(h)
	}
	for _, r := range rows {
		for i := range header {
			if i < len(r) && len(r[i]) > widths[i] {
				widths[i] = len(r[i])
			}
		}
	}
	for i, h := range header {
		fmt.Fprintf(b, "%-*s  ", widths[i], h)
	}
	b.WriteString("\n")
	for _, r := range rows {
		for i := range header {
			v := ""
			if i < len(r) {
				v = r[i]
			}
			fmt.Fprintf(b, "%-*s  ", widths[i], v)
		}
		b.WriteString("\n")
	}
}
