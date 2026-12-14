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

//go:build fts5

package sqlite

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/teradata-labs/loom/internal/sqlitedriver"
	"github.com/teradata-labs/loom/pkg/observability"
	"github.com/teradata-labs/loom/pkg/tracedb"
)

func newTraceTestStore(t *testing.T) (*TraceDBStore, context.Context) {
	t.Helper()
	db, err := sql.Open("sqlite3", sqlitedriver.DSN(filepath.Join(t.TempDir(), "loom.db"), sqlitedriver.Options{BusyTimeoutMS: 5000, WAL: true, ForeignKeys: true}))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	ctx := context.Background()
	m, err := NewMigrator(db, observability.NewNoOpTracer())
	require.NoError(t, err)
	require.NoError(t, m.MigrateUp(ctx))
	return NewTraceDBStore(db, nil), ctx
}

func ip(v int64) *int64 { return &v }

func TestTraceDBStore_LiveSpansOwnersAndRead(t *testing.T) {
	s, ctx := newTraceTestStore(t)
	require.NoError(t, s.PutSpans(ctx, []*tracedb.Span{
		{TraceID: "t1", SpanID: "c", ParentID: "r", Name: "llm.completion", StartUs: ip(20), EndUs: ip(30), DurationUs: ip(10), Status: "ok",
			Attributes: map[string]string{"llm.token_count.prompt": "7", "llm.token_count.completion": "3"}, Owner: "u1",
			Events: []tracedb.Event{{Name: "chunk", TimestampUs: ip(25), Attributes: map[string]string{"n": "1"}}}},
		{TraceID: "t1", SpanID: "r", Name: "server.Weave", StartUs: ip(10), EndUs: ip(40), DurationUs: ip(30), Status: "ok",
			Attributes: map[string]string{"session.id": "sess-1", "phoenix.project": "loom"}, Owner: "u1"},
	}))
	// Another owner's span for the same trace is dropped.
	require.NoError(t, s.PutSpans(ctx, []*tracedb.Span{{TraceID: "t1", SpanID: "x", Name: "intruder", Owner: "u2"}}))
	// A duplicate span changes nothing.
	require.NoError(t, s.PutSpans(ctx, []*tracedb.Span{{TraceID: "t1", SpanID: "r", Name: "changed", Owner: "u1"}}))

	owner, spans, found, err := s.Trace(ctx, "T1")
	require.NoError(t, err)
	require.True(t, found, "lookup canonicalizes the trace ID")
	assert.Equal(t, "u1", owner)
	require.Len(t, spans, 2)
	assert.Equal(t, "server.Weave", spans[0].Name, "start order")
	assert.Equal(t, "chunk", spans[1].Events[0].Name)
	assert.EqualValues(t, 25, *spans[1].Events[0].TimestampUs)
	assert.Equal(t, tracedb.SourceLive, spans[0].Source)

	page, err := s.List(ctx, tracedb.Access{Caller: "u1"}, tracedb.ListQuery{IncludeFacets: true})
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
	it := page.Items[0]
	assert.Equal(t, "server.Weave", it.RootName)
	assert.Equal(t, "sess-1", it.Session)
	assert.Equal(t, "loom", it.Project)
	assert.EqualValues(t, 10, it.InputTokens+it.OutputTokens)
	assert.Equal(t, 2, it.SpanCount)

	none, err := s.List(ctx, tracedb.Access{Enforce: true, Caller: "u2"}, tracedb.ListQuery{})
	require.NoError(t, err)
	assert.Zero(t, none.TotalTraces, "another owner sees nothing")
	none, err = s.List(ctx, tracedb.Access{Enforce: true}, tracedb.ListQuery{})
	require.NoError(t, err)
	assert.Zero(t, none.TotalTraces, "a blank caller sees nothing when ownership is enforced")
}

func writeFile(t *testing.T, name, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	require.NoError(t, os.WriteFile(p, []byte(content), 0o600))
	return p
}

func TestTraceDBStore_ImportJSONL(t *testing.T) {
	s, ctx := newTraceTestStore(t)
	archive := writeFile(t, "traces.jsonl", strings.Join([]string{
		`{"trace_id":"aa","span":{"id":"1","name":"queue.dequeue","startTimeUs":"100","endTimeUs":"130","durationUs":"30","status":"unset","attributes":{"phoenix.project":"loom-research","gen_ai.agent.id":"agent-x"}}}`,
		`{"trace_id":"aa","session_id":"sess-a","span":{"id":"2","parentId":"1","name":"llm.completion","startTimeUs":"110","endTimeUs":"120","durationUs":"10","status":"error","attributes":{"llm.token_count.prompt":"5","phoenix.cumulative_llm_token_count.prompt":"5"},"events":[{"name":"exception","timestampUs":"115","attributes":{"exception.message":"boom"}}]}}`,
		`{"trace_id":"bb","span":{"id":"3","name":"server.Weave","startTimeUs":"200","endTimeUs":"260","durationUs":"60","status":"ok","attributes":{"phoenix.project":"loom-dev"}}}`,
		`{"trace_id":"synthetic","span":{"id":"r0","name":"native","startTimeUs":"1","endTimeUs":"2","durationUs":"1","status":"ok","attributes":{}}}`,
	}, "\n")+"\n")
	opts := tracedb.ImportOptions{Owner: "install:abc", ExcludeTraceIDs: map[string]bool{"synthetic": true}}
	res, err := s.ImportJSONL(ctx, archive, opts)
	require.NoError(t, err)
	assert.Equal(t, 4, res.Lines)
	assert.Equal(t, 3, res.SpansInserted)
	assert.Equal(t, 1, res.SpansSkipped, "the excluded synthetic trace")
	assert.Equal(t, 2, res.Traces)
	assert.True(t, strings.HasPrefix(res.Source, "archive:"))

	again, err := s.ImportJSONL(ctx, archive, opts)
	require.NoError(t, err)
	assert.True(t, again.AlreadyImported, "the ledger makes a repeat a no-op")

	// The same spans with fewer attributes (an older export) are present; with
	// more attributes they enrich the stored copy; with other content they conflict.
	older := writeFile(t, "older.jsonl",
		`{"trace_id":"aa","span":{"id":"2","parentId":"1","name":"llm.completion","startTimeUs":"110","endTimeUs":"120","durationUs":"10","status":"error","attributes":{"llm.token_count.prompt":"5"},"events":[{"name":"exception","timestampUs":"115","attributes":{"exception.message":"boom"}}]}}`+"\n"+
			`{"trace_id":"bb","span":{"id":"3","name":"server.Weave","startTimeUs":"200","endTimeUs":"260","durationUs":"60","status":"ok","attributes":{"phoenix.project":"loom-dev","extra":"1"}}}`+"\n"+
			`{"trace_id":"aa","span":{"id":"1","name":"renamed","startTimeUs":"100","endTimeUs":"130","durationUs":"30","status":"unset","attributes":{}}}`+"\n")
	res, err = s.ImportJSONL(ctx, older, opts)
	require.NoError(t, err)
	assert.Equal(t, 1, res.SpansPresent)
	assert.Equal(t, 1, res.SpansEnriched)
	assert.Equal(t, 1, res.SpansConflict)
	var superseded int
	require.NoError(t, s.db.QueryRow(`SELECT COUNT(*) FROM _merge_superseded_rows WHERE tbl = 'trace_spans'`).Scan(&superseded))
	assert.Equal(t, 1, superseded, "the conflicting copy is kept, not lost")

	_, spans, found, err := s.Trace(ctx, "aa")
	require.NoError(t, err)
	require.True(t, found)
	require.Len(t, spans, 2)
	assert.Equal(t, "queue.dequeue", spans[0].Name, "the stored span was not overwritten")
	assert.Equal(t, "boom", spans[1].Events[0].Attributes["exception.message"])

	page, err := s.List(ctx, tracedb.Access{}, tracedb.ListQuery{IncludeFacets: true, ReferencedIDs: []string{"bb"}})
	require.NoError(t, err)
	assert.Equal(t, 2, page.TotalTraces)
	assert.EqualValues(t, 3, page.TotalSpans)
	require.Len(t, page.Items, 2)
	assert.Equal(t, "bb", page.Items[0].TraceID, "referenced traces sort first")
	assert.True(t, page.Items[0].Referenced)
	assert.Equal(t, 1, page.ReferencedCount)
	aa := page.Items[1]
	assert.Equal(t, "queue.dequeue", aa.RootName)
	assert.Equal(t, "agent-x", aa.Agent)
	assert.Equal(t, "sess-a", aa.Session, "the archive line's session_id")
	assert.True(t, aa.HasError)
	assert.EqualValues(t, 5, aa.InputTokens, "span usage, not Phoenix cumulative counts")
	assert.Len(t, page.Projects, 2)

	hit, err := s.List(ctx, tracedb.Access{}, tracedb.ListQuery{Search: "RESEARCH"})
	require.NoError(t, err)
	assert.Equal(t, 1, hit.Matched)
	ov, err := s.Overview(ctx, tracedb.Access{}, tracedb.OverviewQuery{})
	require.NoError(t, err)
	assert.Equal(t, 2, ov.GroupTotal)
	assert.Equal(t, "agent-x", ov.Groups[0].Agent, "linked groups first")
	stats, err := s.Stats(ctx, tracedb.Access{})
	require.NoError(t, err)
	require.Len(t, stats, 1)
	assert.Equal(t, 2, stats[0].Traces)

	_, err = s.ImportJSONL(ctx, archive, tracedb.ImportOptions{})
	assert.Error(t, err, "an import needs an explicit owner")
	broken := writeFile(t, "broken.jsonl", "{not json\n")
	_, err = s.ImportJSONL(ctx, broken, opts)
	assert.Error(t, err)
	var ledger int
	require.NoError(t, s.db.QueryRow(`SELECT COUNT(*) FROM trace_imports`).Scan(&ledger))
	assert.Equal(t, 2, ledger, "a failed import records nothing")
}

func TestTraceDBStore_ImportPhoenix(t *testing.T) {
	s, ctx := newTraceTestStore(t)
	p := filepath.Join(t.TempDir(), "phoenix.db")
	src, err := sql.Open("sqlite3", p)
	require.NoError(t, err)
	_, err = src.Exec(`
		CREATE TABLE projects (id INTEGER PRIMARY KEY, name TEXT NOT NULL);
		CREATE TABLE traces (id INTEGER PRIMARY KEY, project_rowid INTEGER NOT NULL, trace_id TEXT NOT NULL, start_time TIMESTAMP, end_time TIMESTAMP);
		CREATE TABLE spans (id INTEGER PRIMARY KEY, trace_rowid INTEGER NOT NULL, span_id TEXT NOT NULL, parent_id TEXT, name TEXT NOT NULL,
			span_kind TEXT NOT NULL, start_time TIMESTAMP NOT NULL, end_time TIMESTAMP NOT NULL, attributes TEXT NOT NULL, events TEXT NOT NULL,
			status_code TEXT NOT NULL, status_message TEXT NOT NULL);
		INSERT INTO projects VALUES (2, 'loom-dev');
		INSERT INTO traces VALUES (1, 2, '4D0FE3EB', '2026-10-16 17:18:08.101158', '2026-10-16 17:18:08.113694');
		INSERT INTO spans VALUES (1, 1, '3f3e', NULL, 'session_store.init_schema', 'UNKNOWN', '2026-10-16 17:18:08.101158',
			'2026-10-16 17:18:08.113694', '{"loom":{"tables_created":"3","n":2},"llm":{"token_count":{"prompt":11}}}',
			'[{"name":"exception","timestamp":"2026-10-16 17:18:08.110000","attributes":{"exception":{"message":"x"}}}]', 'ERROR', 'bad');`)
	require.NoError(t, err)
	require.NoError(t, src.Close())

	res, err := s.ImportPhoenix(ctx, p, tracedb.ImportOptions{Owner: "install:abc"})
	require.NoError(t, err)
	assert.Equal(t, 1, res.SpansInserted)
	assert.True(t, strings.HasPrefix(res.Source, "phoenix:"))
	owner, spans, found, err := s.Trace(ctx, "4d0fe3eb")
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, "install:abc", owner)
	sp := spans[0]
	assert.Equal(t, "3", sp.Attributes["loom.tables_created"])
	assert.Equal(t, "2", sp.Attributes["loom.n"])
	assert.Equal(t, "loom-dev", sp.Attributes["phoenix.project"])
	assert.Equal(t, "UNKNOWN", sp.Attributes["phoenix.span_kind"])
	assert.Equal(t, "error", sp.Status)
	assert.EqualValues(t, 12536, *sp.DurationUs)
	assert.Equal(t, "x", sp.Events[0].Attributes["exception.message"])
	page, err := s.List(ctx, tracedb.Access{}, tracedb.ListQuery{})
	require.NoError(t, err)
	assert.EqualValues(t, 11, page.Items[0].InputTokens)
}

// A Phoenix database's annotations, cost records and sessions come in with its
// spans, belong to the import's owner, are added even when the spans were
// imported earlier, and never repeat or overwrite.
func TestTraceDBStore_ImportPhoenixEvaluations(t *testing.T) {
	s, ctx := newTraceTestStore(t)
	p := filepath.Join(t.TempDir(), "phoenix.db")
	src, err := sql.Open("sqlite3", p)
	require.NoError(t, err)
	_, err = src.Exec(`
		CREATE TABLE projects (id INTEGER PRIMARY KEY, name TEXT NOT NULL);
		CREATE TABLE traces (id INTEGER PRIMARY KEY, project_rowid INTEGER NOT NULL, trace_id TEXT NOT NULL, start_time TIMESTAMP, end_time TIMESTAMP);
		CREATE TABLE spans (id INTEGER PRIMARY KEY, trace_rowid INTEGER NOT NULL, span_id TEXT NOT NULL, parent_id TEXT, name TEXT NOT NULL,
			span_kind TEXT NOT NULL, start_time TIMESTAMP NOT NULL, end_time TIMESTAMP NOT NULL, attributes TEXT NOT NULL, events TEXT NOT NULL,
			status_code TEXT NOT NULL, status_message TEXT NOT NULL);
		INSERT INTO projects VALUES (2, 'loom-dev');
		INSERT INTO traces VALUES (1, 2, 'AAAA', '2026-10-16 17:18:08', '2026-10-16 17:18:09'), (2, 2, 'bbbb', '2026-10-16 17:18:08', '2026-10-16 17:18:09');
		INSERT INTO spans VALUES (1, 1, 's1', NULL, 'llm', 'LLM', '2026-10-16 17:18:08', '2026-10-16 17:18:09', '{}', '[]', 'OK', ''),
			(2, 2, 's2', NULL, 'llm', 'LLM', '2026-10-16 17:18:08', '2026-10-16 17:18:09', '{}', '[]', 'OK', '');`)
	require.NoError(t, err)
	require.NoError(t, src.Close())

	// Trace bbbb already belongs to someone else: its spans and evaluations stay out.
	require.NoError(t, s.PutSpans(ctx, []*tracedb.Span{{TraceID: "bbbb", SpanID: "live", Name: "n", Owner: "other", Source: "live"}}))

	opts := tracedb.ImportOptions{Owner: "install:abc"}
	res, err := s.ImportPhoenix(ctx, p, opts)
	require.NoError(t, err)
	assert.Equal(t, 1, res.SpansInserted)
	assert.Zero(t, res.Annotations+res.SessionAnnotations+res.SpanCosts+res.Sessions, "a database without those tables imports cleanly")

	// The same file gains evaluation tables later (its SHA changes, its spans do not).
	src, err = sql.Open("sqlite3", p)
	require.NoError(t, err)
	_, err = src.Exec(`
		CREATE TABLE project_sessions (id INTEGER PRIMARY KEY, session_id TEXT NOT NULL, project_id INTEGER NOT NULL, start_time TIMESTAMP NOT NULL, end_time TIMESTAMP NOT NULL);
		CREATE TABLE project_session_annotations (id INTEGER PRIMARY KEY, project_session_id INTEGER NOT NULL, name TEXT NOT NULL, label TEXT, score FLOAT,
			explanation TEXT, metadata JSONB NOT NULL, annotator_kind TEXT NOT NULL, user_id INTEGER, identifier TEXT NOT NULL DEFAULT '', source TEXT NOT NULL,
			created_at TIMESTAMP NOT NULL, updated_at TIMESTAMP NOT NULL);
		CREATE TABLE trace_annotations (id INTEGER PRIMARY KEY, trace_rowid INTEGER NOT NULL, name TEXT NOT NULL, label TEXT, score FLOAT,
			explanation TEXT, metadata JSONB NOT NULL, annotator_kind TEXT NOT NULL, created_at TIMESTAMP NOT NULL, updated_at TIMESTAMP NOT NULL,
			user_id INTEGER, identifier TEXT NOT NULL DEFAULT '', source TEXT NOT NULL);
		CREATE TABLE generative_models (id INTEGER PRIMARY KEY, name TEXT NOT NULL, provider TEXT NOT NULL);
		CREATE TABLE span_costs (id INTEGER PRIMARY KEY, span_rowid INTEGER NOT NULL, trace_rowid INTEGER NOT NULL, model_id INTEGER,
			span_start_time TIMESTAMP NOT NULL, total_cost FLOAT, total_tokens FLOAT, prompt_cost FLOAT, prompt_tokens FLOAT, completion_cost FLOAT, completion_tokens FLOAT);
		CREATE TABLE span_cost_details (id INTEGER PRIMARY KEY, span_cost_id INTEGER NOT NULL, token_type TEXT NOT NULL, is_prompt BOOLEAN NOT NULL,
			cost FLOAT, tokens FLOAT, cost_per_token FLOAT);
		INSERT INTO project_sessions VALUES (1, 'sess-1', 2, '2026-10-16 17:18:08', '2026-10-16 17:18:09');
		INSERT INTO project_session_annotations VALUES (1, 1, 'helpfulness', 'good', 0.9, 'because', '{"k":1}', 'LLM', NULL, '', 'API', '2026-10-16 18:00:00', '2026-10-16 18:00:00');
		INSERT INTO trace_annotations VALUES (1, 1, 'correctness', 'correct', 1.0, NULL, '{}', 'HUMAN', '2026-10-16 18:00:00', '2026-10-16 18:00:00', NULL, '', 'APP'),
			(2, 2, 'correctness', 'wrong', 0.0, NULL, '{}', 'HUMAN', '2026-10-16 18:00:00', '2026-10-16 18:00:00', NULL, '', 'APP');
		INSERT INTO generative_models VALUES (7, 'gpt-x', 'openai');
		INSERT INTO span_costs VALUES (1, 1, 1, 7, '2026-10-16 17:18:08', 0.03, 30, 0.01, 10, 0.02, 20), (2, 2, 2, NULL, '2026-10-16 17:18:08', 1, 1, 1, 1, 1, 1);
		INSERT INTO span_cost_details VALUES (1, 1, 'input', 1, 0.01, 10, 0.001), (2, 1, 'output', 0, 0.02, 20, 0.001);`)
	require.NoError(t, err)
	require.NoError(t, src.Close())

	res, err = s.ImportPhoenix(ctx, p, opts)
	require.NoError(t, err)
	assert.Equal(t, 1, res.SpansPresent, "the spans were already stored")
	assert.Equal(t, []int{1, 1, 1, 1, 2}, []int{res.Annotations, res.SessionAnnotations, res.SpanCosts, res.Sessions, res.EvaluationsSkipped})

	var label, owner, traceID string
	var score float64
	require.NoError(t, s.db.QueryRow(`SELECT trace_id, label, score, owner_user_id FROM trace_annotations`).Scan(&traceID, &label, &score, &owner))
	assert.Equal(t, []any{"aaaa", "correct", 1.0, "install:abc"}, []any{traceID, label, score, owner})
	var model, provider, details string
	var total float64
	require.NoError(t, s.db.QueryRow(`SELECT model, provider, total_cost, details_json FROM trace_span_costs WHERE trace_id = 'aaaa' AND span_id = 's1'`).
		Scan(&model, &provider, &total, &details))
	assert.Equal(t, []any{"gpt-x", "openai", 0.03}, []any{model, provider, total})
	assert.JSONEq(t, `[{"token_type":"input","is_prompt":true,"cost":0.01,"tokens":10,"cost_per_token":0.001},
		{"token_type":"output","is_prompt":false,"cost":0.02,"tokens":20,"cost_per_token":0.001}]`, details)
	var session, project, metadata string
	require.NoError(t, s.db.QueryRow(`SELECT a.session_id, a.metadata_json, t.project FROM trace_session_annotations a
		JOIN trace_sessions t ON t.session_id = a.session_id`).Scan(&session, &metadata, &project))
	assert.Equal(t, []string{"sess-1", `{"k":1}`, "loom-dev"}, []string{session, metadata, project})

	// A repeat adds nothing; a change of owner takes the evaluations along.
	res, err = s.ImportPhoenix(ctx, p, opts)
	require.NoError(t, err)
	assert.True(t, res.AlreadyImported)
	assert.Zero(t, res.Annotations+res.SessionAnnotations+res.SpanCosts+res.Sessions)
	_, _, err = s.SetOwner(ctx, "install:abc", "default-user")
	require.NoError(t, err)
	for _, table := range []string{"trace_annotations", "trace_session_annotations", "trace_sessions", "trace_span_costs"} {
		var n int
		require.NoError(t, s.db.QueryRow(`SELECT COUNT(*) FROM `+table+` WHERE owner_user_id = 'default-user'`).Scan(&n))
		assert.Equal(t, 1, n, table)
	}
}

// A live trace is filed under loom.project (the project the request named),
// which wins over phoenix.project, and under the agent named by gen_ai.agent.id.
func TestTraceDBStore_LiveTraceProjectAndAgent(t *testing.T) {
	s, ctx := newTraceTestStore(t)
	require.NoError(t, s.PutSpans(ctx, []*tracedb.Span{
		{TraceID: "live-1", SpanID: "c", ParentID: "r", Name: "llm.completion", StartUs: ip(20), EndUs: ip(30), Owner: "u1", Source: tracedb.SourceLive},
		{TraceID: "live-1", SpanID: "r", Name: "server.StreamWeave", StartUs: ip(10), EndUs: ip(40), Owner: "u1", Source: tracedb.SourceLive,
			Attributes: map[string]string{"session.id": "sess-1", "loom.project": "new test project", "phoenix.project": "other", "gen_ai.agent.id": "weaver"}},
		{TraceID: "live-2", SpanID: "r", Name: "server.Weave", StartUs: ip(50), EndUs: ip(60), Owner: "u1", Source: tracedb.SourceLive,
			Attributes: map[string]string{"session.id": "sess-2"}},
	}))
	page, err := s.List(ctx, tracedb.Access{Caller: "u1"}, tracedb.ListQuery{Project: "new test project"})
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
	assert.Equal(t, "live-1", page.Items[0].TraceID)
	assert.Equal(t, "new test project", page.Items[0].Project)
	assert.Equal(t, "weaver", page.Items[0].Agent)

	ov, err := s.Overview(ctx, tracedb.Access{Caller: "u1"}, tracedb.OverviewQuery{Project: "new test project"})
	require.NoError(t, err)
	assert.EqualValues(t, 1, ov.TotalTraces)
}

// BackfillLiveTraces repairs live traces recorded by older builds: span usage
// comes from the stored native llm.* attributes, totals are recomputed, and an
// empty owner becomes the default owner. Imported traces are not touched, and
// a second run changes nothing.
func TestTraceDBStore_BackfillLiveTraces(t *testing.T) {
	s, ctx := newTraceTestStore(t)
	_, err := s.db.Exec(`
		INSERT INTO trace_spans(trace_id, span_id, parent_id, name, attributes_json, owner_user_id, source, recorded_at) VALUES
			('live-1', 'r', '', 'server.StreamWeave', '{"usage.input_tokens":"3","usage.cost_usd":"0.5"}', '', 'live', 'x'),
			('live-1', 'a', 'r', 'llm.completion', '{"llm.tokens.input":"100","llm.tokens.output":"20","llm.tokens.total":"120","llm.cost.usd":"0.01","llm.model":"m1"}', '', 'live', 'x'),
			('live-1', 'b', 'r', 'llm.completion', '{"llm.tokens.input":"50","llm.tokens.output":"5","llm.cost.usd":"0.002","llm.model":"m1"}', '', 'live', 'x'),
			('arch-1', 'r', '', 'x', '{"llm.tokens.input":"7"}', 'someone', 'archive:abc', 'x');
		INSERT INTO traces(trace_id, owner_user_id, source, updated_at) VALUES ('live-1', '', 'live', 'x'), ('arch-1', 'someone', 'archive:abc', 'x');`)
	require.NoError(t, err)

	n, err := s.BackfillLiveTraces(ctx, "default-user")
	require.NoError(t, err)
	assert.Equal(t, 1, n)

	var owner string
	var in, out, total int64
	var cost float64
	require.NoError(t, s.db.QueryRow(`SELECT owner_user_id, input_tokens, output_tokens, total_tokens, cost_usd FROM traces WHERE trace_id = 'live-1'`).
		Scan(&owner, &in, &out, &total, &cost))
	assert.Equal(t, "default-user", owner)
	assert.Equal(t, []int64{150, 25, 175}, []int64{in, out, total}, "the root's usage.* turn totals are not added")
	assert.InDelta(t, 0.012, cost, 1e-9)
	var model, spanOwner string
	require.NoError(t, s.db.QueryRow(`SELECT model, owner_user_id FROM trace_spans WHERE trace_id = 'live-1' AND span_id = 'a'`).Scan(&model, &spanOwner))
	assert.Equal(t, "m1", model)
	assert.Equal(t, "default-user", spanOwner)

	var archIn int64
	require.NoError(t, s.db.QueryRow(`SELECT input_tokens FROM trace_spans WHERE trace_id = 'arch-1'`).Scan(&archIn))
	assert.Zero(t, archIn, "imported spans are not rewritten")
	require.NoError(t, s.db.QueryRow(`SELECT owner_user_id FROM traces WHERE trace_id = 'arch-1'`).Scan(&owner))
	assert.Equal(t, "someone", owner)

	n, err = s.BackfillLiveTraces(ctx, "default-user")
	require.NoError(t, err)
	assert.Zero(t, n, "a second run changes nothing")
}

func TestTraceDBStore_SetOwner(t *testing.T) {
	s, ctx := newTraceTestStore(t)
	archive := writeFile(t, "a.jsonl", `{"trace_id":"t1","span":{"id":"1","name":"n","startTimeUs":"1","endTimeUs":"2","durationUs":"1","status":"ok","attributes":{}}}`+"\n")
	_, err := s.ImportJSONL(ctx, archive, tracedb.ImportOptions{Owner: "install:x"})
	require.NoError(t, err)
	traces, spans, err := s.SetOwner(ctx, "install:x", "default-user")
	require.NoError(t, err)
	assert.Equal(t, 1, traces)
	assert.Equal(t, 1, spans)
	owner, _, found, err := s.Trace(ctx, "t1")
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, "default-user", owner)
	var ledgerOwner string
	require.NoError(t, s.db.QueryRow(`SELECT owner_user_id FROM trace_imports`).Scan(&ledgerOwner))
	assert.Equal(t, "default-user", ledgerOwner)
	_, _, err = s.SetOwner(ctx, "a", "")
	assert.Error(t, err)
}

// Live traces keep the tracer's ID, dashes included; filters and references
// must find them by that ID as well as by the canonical form.
func TestTraceDBStore_ListFindsDashedLiveIDs(t *testing.T) {
	s, ctx := newTraceTestStore(t)
	id := "1523bf6d-65e5-4606-b68e-42eecae50093"
	require.NoError(t, s.PutSpans(ctx, []*tracedb.Span{{TraceID: id, SpanID: "r", Name: "server.Weave", StartUs: ip(1), Owner: "u"}}))
	for _, q := range []string{id, strings.ToUpper(id)} {
		page, err := s.List(ctx, tracedb.Access{}, tracedb.ListQuery{TraceID: q, ReferencedIDs: []string{q}})
		require.NoError(t, err)
		if q == id {
			assert.Equal(t, 1, page.Matched, "found by its own ID")
			require.Len(t, page.Items, 1)
			assert.True(t, page.Items[0].Referenced)
		}
	}
	page, err := s.List(ctx, tracedb.Access{}, tracedb.ListQuery{TraceID: "1523BF6D65E54606B68E42EECAE50093"})
	require.NoError(t, err)
	assert.Equal(t, 0, page.Matched, "a different spelling of a dashed live ID is not invented")
}

func TestTraceDBStoreFiltersBindCallerValues(t *testing.T) {
	s, ctx := newTraceTestStore(t)
	const literal = "a' OR 1=1 --"
	require.NoError(t, s.PutSpans(ctx, []*tracedb.Span{
		{TraceID: "abc", SpanID: "a", Owner: literal, Attributes: map[string]string{"phoenix.project": literal}},
		{TraceID: "def", SpanID: "b", Owner: "other", Attributes: map[string]string{"phoenix.project": literal}},
	}))
	access := tracedb.Access{Enforce: true, Caller: literal}
	q := tracedb.ListQuery{Project: literal, IncludeFacets: true, ReferencedOnly: true, ReferencedIDs: []string{literal, "abc"}}
	list, err := s.List(ctx, access, q)
	require.NoError(t, err)
	require.Len(t, list.Items, 1)
	require.Equal(t, "abc", list.Items[0].TraceID)
	require.Len(t, list.Projects, 1)
	require.Equal(t, literal, list.Projects[0].Value)
	overview, err := s.Overview(ctx, access, tracedb.OverviewQuery{Project: literal, ReferencedIDs: q.ReferencedIDs})
	require.NoError(t, err)
	require.EqualValues(t, 1, overview.TotalTraces)
	require.EqualValues(t, 1, overview.ReferencedCount)
	stats, err := s.Stats(ctx, access)
	require.NoError(t, err)
	require.Len(t, stats, 1)
	require.EqualValues(t, 1, stats[0].Traces)
}
