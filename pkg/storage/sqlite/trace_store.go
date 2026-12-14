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

package sqlite

import (
	"bufio"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/teradata-labs/loom/internal/sqlitedriver"
	"github.com/teradata-labs/loom/pkg/observability"
	"github.com/teradata-labs/loom/pkg/tracedb"
)

// TraceDBStore keeps traces in the main Loom database (migration 000020).
type TraceDBStore struct {
	db     *sql.DB
	tracer observability.Tracer
	now    func() time.Time
}

var _ tracedb.Store = (*TraceDBStore)(nil)

// NewTraceDBStore returns a trace store over db, which must hold the migrated schema.
func NewTraceDBStore(db *sql.DB, tracer observability.Tracer) *TraceDBStore {
	if tracer == nil {
		tracer = observability.NewNoOpTracer()
	}
	return &TraceDBStore{db: db, tracer: tracer, now: time.Now}
}

// Close closes the store's connection pool.
func (s *TraceDBStore) Close() error { return s.db.Close() }

func (s *TraceDBStore) span(ctx context.Context, name string) (context.Context, func()) {
	ctx, sp := s.tracer.StartSpan(ctx, "sqlite.traces."+name)
	return ctx, func() { s.tracer.EndSpan(sp) }
}

// ---------------------------------------------------------------- rows

type spanRow struct {
	attrs, events string
	usage         tracedb.Usage
}

func encodeSpan(sp *tracedb.Span) (spanRow, error) {
	attrs := sp.Attributes
	if attrs == nil {
		attrs = map[string]string{}
	}
	a, err := json.Marshal(attrs) // map keys are sorted: deterministic
	if err != nil {
		return spanRow{}, err
	}
	events := sp.Events
	if events == nil {
		events = []tracedb.Event{}
	}
	e, err := json.Marshal(events)
	if err != nil {
		return spanRow{}, err
	}
	return spanRow{attrs: string(a), events: string(e), usage: tracedb.SpanUsage(attrs)}, nil
}

func nullInt(p *int64) any {
	if p == nil {
		return nil
	}
	return *p
}

const insertSpanSQL = `INSERT OR IGNORE INTO trace_spans(trace_id, span_id, parent_id, name, start_time_us, end_time_us,
	duration_us, status, status_message, attributes_json, events_json, project, agent_id, session_attr, loom_session_id,
	line_session_id, input_tokens, output_tokens, total_tokens, cost_usd, model, owner_user_id, source, recorded_at)
	VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`

func (s *TraceDBStore) insertSpan(ctx context.Context, stmt *sql.Stmt, sp *tracedb.Span, row spanRow) (bool, error) {
	a := sp.Attributes
	res, err := stmt.ExecContext(ctx, sp.TraceID, sp.SpanID, sp.ParentID, sp.Name, nullInt(sp.StartUs), nullInt(sp.EndUs),
		nullInt(sp.DurationUs), sp.Status, sp.StatusMessage, row.attrs, row.events, tracedb.SpanProject(a), a[tracedb.AttrAgent],
		a[tracedb.AttrSession], a[tracedb.AttrLoomSession], sp.LineSessionID, row.usage.InputTokens, row.usage.OutputTokens,
		row.usage.TotalTokens, row.usage.CostUSD, row.usage.Model, sp.Owner, sp.Source, s.now().UTC().Format(time.RFC3339Nano))
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

// recomputeTraces rebuilds the index rows of the given traces from their
// spans, in recording order.
func recomputeTraces(ctx context.Context, tx *sql.Tx, ids []string, now string) error {
	const chunk = 400
	for i := 0; i < len(ids); i += chunk {
		part := ids[i:min(i+chunk, len(ids))]
		ph := strings.TrimSuffix(strings.Repeat("?,", len(part)), ",")
		args := make([]any, len(part))
		for j, id := range part {
			args[j] = id
		}
		// #nosec G202 -- ph consists solely of comma-separated placeholders. IDs are bound in args.
		rows, err := tx.QueryContext(ctx, `SELECT trace_id, parent_id, name, start_time_us, end_time_us, status, project,
			agent_id, session_attr, loom_session_id, line_session_id, input_tokens, output_tokens, total_tokens, cost_usd,
			owner_user_id, source FROM trace_spans WHERE trace_id IN (`+ph+`) ORDER BY trace_id, rowid`, args...)
		if err != nil {
			return err
		}
		type acc struct {
			spans         []tracedb.IndexSpan
			owner, source string
		}
		by := map[string]*acc{}
		var order []string
		for rows.Next() {
			var id string
			var sp tracedb.IndexSpan
			var start, end sql.NullInt64
			var owner, source string
			if err := rows.Scan(&id, &sp.ParentID, &sp.Name, &start, &end, &sp.Status, &sp.Project, &sp.Agent, &sp.SessionAttr,
				&sp.LoomSession, &sp.LineSessionID, &sp.Usage.InputTokens, &sp.Usage.OutputTokens, &sp.Usage.TotalTokens,
				&sp.Usage.CostUSD, &owner, &source); err != nil {
				_ = rows.Close()
				return err
			}
			if start.Valid {
				v := start.Int64
				sp.StartUs = &v
			}
			if end.Valid {
				v := end.Int64
				sp.EndUs = &v
			}
			a := by[id]
			if a == nil {
				a = &acc{owner: owner, source: source}
				by[id] = a
				order = append(order, id)
			}
			a.spans = append(a.spans, sp)
		}
		if err := rows.Close(); err != nil {
			return err
		}
		for _, id := range order {
			a := by[id]
			sum := tracedb.Summarize(a.spans)
			if _, err := tx.ExecContext(ctx, `INSERT INTO traces(trace_id, owner_user_id, source, root_name, start_us, end_us,
				span_count, project, agent, session, has_error, input_tokens, output_tokens, total_tokens, cost_usd, updated_at)
				VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
				ON CONFLICT(trace_id) DO UPDATE SET root_name=excluded.root_name, start_us=excluded.start_us,
				end_us=excluded.end_us, span_count=excluded.span_count, project=excluded.project, agent=excluded.agent,
				session=excluded.session, has_error=excluded.has_error, input_tokens=excluded.input_tokens,
				output_tokens=excluded.output_tokens, total_tokens=excluded.total_tokens, cost_usd=excluded.cost_usd,
				updated_at=excluded.updated_at`,
				id, a.owner, a.source, sum.RootName, sum.StartUs, sum.EndUs, sum.SpanCount, sum.Project, sum.Agent, sum.Session,
				sum.HasError, sum.InputTokens, sum.OutputTokens, sum.TotalTokens, sum.CostUSD, now); err != nil {
				return err
			}
		}
	}
	return nil
}

// ---------------------------------------------------------------- live spans

// PutSpans stores live spans. A span already stored is left as it is; a
// span of a trace stored under another owner is dropped, so one caller's
// spans never join another caller's trace.
func (s *TraceDBStore) PutSpans(ctx context.Context, spans []*tracedb.Span) error {
	ctx, end := s.span(ctx, "put_spans")
	defer end()
	if len(spans) == 0 {
		return nil
	}
	return withTx(ctx, s.db, func(tx *sql.Tx) error {
		stmt, err := tx.PrepareContext(ctx, insertSpanSQL)
		if err != nil {
			return err
		}
		defer func() { _ = stmt.Close() }()
		owners := map[string]string{}
		touched := map[string]bool{}
		for _, sp := range spans {
			if sp == nil || sp.TraceID == "" || sp.SpanID == "" {
				continue
			}
			if sp.Source == "" {
				sp.Source = tracedb.SourceLive
			}
			owner, ok := owners[sp.TraceID]
			if !ok {
				err := tx.QueryRowContext(ctx, `SELECT owner_user_id FROM traces WHERE trace_id = ?`, sp.TraceID).Scan(&owner)
				switch {
				case errors.Is(err, sql.ErrNoRows):
					owner = sp.Owner
				case err != nil:
					return err
				}
				owners[sp.TraceID] = owner
			}
			if owner != sp.Owner {
				continue
			}
			row, err := encodeSpan(sp)
			if err != nil {
				return err
			}
			inserted, err := s.insertSpan(ctx, stmt, sp, row)
			if err != nil {
				return err
			}
			if inserted {
				touched[sp.TraceID] = true
			}
		}
		ids := make([]string, 0, len(touched))
		for id := range touched {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		return recomputeTraces(ctx, tx, ids, s.now().UTC().Format(time.RFC3339Nano))
	})
}

// Trace returns a stored trace's owner and spans in start order.
func (s *TraceDBStore) Trace(ctx context.Context, traceID string) (string, []*tracedb.Span, bool, error) {
	ctx, end := s.span(ctx, "trace")
	defer end()
	traceID = strings.TrimSpace(traceID)
	var owner string
	err := s.db.QueryRowContext(ctx, `SELECT owner_user_id FROM traces WHERE trace_id = ?`, traceID).Scan(&owner)
	if errors.Is(err, sql.ErrNoRows) {
		if c := tracedb.CanonicalTraceID(traceID); c != traceID {
			traceID = c
			err = s.db.QueryRowContext(ctx, `SELECT owner_user_id FROM traces WHERE trace_id = ?`, traceID).Scan(&owner)
		}
	}
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil, false, nil
	}
	if err != nil {
		return "", nil, false, err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT span_id, parent_id, name, start_time_us, end_time_us, duration_us, status,
		status_message, attributes_json, events_json, line_session_id, source FROM trace_spans WHERE trace_id = ?
		ORDER BY COALESCE(start_time_us, 0), rowid`, traceID)
	if err != nil {
		return "", nil, false, err
	}
	defer func() { _ = rows.Close() }()
	var out []*tracedb.Span
	for rows.Next() {
		sp := &tracedb.Span{TraceID: traceID, Owner: owner}
		var start, endUs, dur sql.NullInt64
		var attrs, events string
		if err := rows.Scan(&sp.SpanID, &sp.ParentID, &sp.Name, &start, &endUs, &dur, &sp.Status, &sp.StatusMessage,
			&attrs, &events, &sp.LineSessionID, &sp.Source); err != nil {
			return "", nil, false, err
		}
		for _, p := range []struct {
			n   sql.NullInt64
			dst **int64
		}{{start, &sp.StartUs}, {endUs, &sp.EndUs}, {dur, &sp.DurationUs}} {
			if p.n.Valid {
				v := p.n.Int64
				*p.dst = &v
			}
		}
		if err := json.Unmarshal([]byte(attrs), &sp.Attributes); err != nil {
			return "", nil, false, fmt.Errorf("span %s attributes: %w", sp.SpanID, err)
		}
		if err := json.Unmarshal([]byte(events), &sp.Events); err != nil {
			return "", nil, false, fmt.Errorf("span %s events: %w", sp.SpanID, err)
		}
		out = append(out, sp)
	}
	return owner, out, true, rows.Err()
}

// ---------------------------------------------------------------- listing

const (
	defaultListLimit     = 100
	maxListLimit         = 1000
	maxAgentFacets       = 25
	maxSessionFacets     = 500
	defaultOverviewLimit = 200
	maxReferencedIDs     = 20000
)

func refsClause(ids []string) (string, []any) {
	if len(ids) == 0 {
		return "0", nil
	}
	if len(ids) > maxReferencedIDs {
		ids = ids[:maxReferencedIDs]
	}
	// Match each ID as given and canonicalized: live traces keep the ID the
	// tracer gave them (which may contain dashes), imports are canonical.
	args := make([]any, 0, 2*len(ids))
	for _, id := range ids {
		args = append(args, strings.TrimSpace(id), tracedb.CanonicalTraceID(id))
	}
	return "t.trace_id IN (" + strings.TrimSuffix(strings.Repeat("?,", len(args)), ",") + ")", args
}

func (s *TraceDBStore) facets(ctx context.Context, col, accWhere string, accArgs []any, limit int) ([]tracedb.Facet, error) {
	switch col {
	case "t.project", "t.agent", "t.session":
	default:
		return nil, fmt.Errorf("invalid trace facet column")
	}
	// #nosec G202 -- col is allowlisted, accWhere is the fixed Access.SQL predicate with bound owner.
	q := `SELECT ` + col + `, COUNT(*) FROM traces t WHERE ` + accWhere + ` AND ` + col + ` <> '' GROUP BY ` + col +
		` ORDER BY COUNT(*) DESC, ` + col + ` ASC`
	if limit > 0 {
		q += " LIMIT ?"
		accArgs = append(accArgs, limit)
	}
	rows, err := s.db.QueryContext(ctx, q, accArgs...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []tracedb.Facet
	for rows.Next() {
		var f tracedb.Facet
		if err := rows.Scan(&f.Value, &f.Count); err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// List returns a page of the traces the caller may read, ordered as Loom
// Desktop ordered its archive: referenced first, then traces of rarer
// projects, then more spans, then newest, then by ID.
func (s *TraceDBStore) List(ctx context.Context, a tracedb.Access, q tracedb.ListQuery) (*tracedb.ListResult, error) {
	ctx, end := s.span(ctx, "list")
	defer end()
	accWhere, accArgs := a.SQL("t.owner_user_id")
	res := &tracedb.ListResult{Offset: max(q.Offset, 0), Limit: q.Limit}
	if res.Limit <= 0 {
		res.Limit = defaultListLimit
	}
	res.Limit = min(res.Limit, maxListLimit)

	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(SUM(span_count), 0) FROM traces t WHERE `+accWhere, accArgs...).
		Scan(&res.TotalTraces, &res.TotalSpans); err != nil {
		return nil, err
	}
	refWhere, refArgs := refsClause(q.ReferencedIDs)
	if len(q.ReferencedIDs) > 0 {
		if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM traces t WHERE `+accWhere+` AND `+refWhere,
			append(append([]any{}, accArgs...), refArgs...)...).Scan(&res.ReferencedCount); err != nil {
			return nil, err
		}
	}

	where := []string{accWhere}
	args := append([]any{}, accArgs...)
	add := func(cond string, v ...any) { where = append(where, cond); args = append(args, v...) }
	if q.ReferencedOnly {
		add(refWhere, refArgs...)
	}
	if id := strings.TrimSpace(q.TraceID); id != "" {
		add("t.trace_id IN (?, ?)", id, tracedb.CanonicalTraceID(id))
	}
	for _, f := range []struct{ col, val string }{{"t.project", q.Project}, {"t.agent", q.Agent}, {"t.session", q.Session}, {"t.source", q.Source}} {
		if v := strings.TrimSpace(f.val); v != "" {
			add(f.col+" = ?", v)
		}
	}
	if term := strings.ToLower(strings.TrimSpace(q.Search)); term != "" {
		add(`(instr(lower(t.trace_id), ?) > 0 OR instr(lower(t.root_name), ?) > 0 OR instr(lower(t.agent), ?) > 0
			OR instr(lower(t.project), ?) > 0 OR instr(lower(t.session), ?) > 0)`, term, term, term, term, term)
	}
	whereSQL := strings.Join(where, " AND ")
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM traces t WHERE `+whereSQL, args...).Scan(&res.Matched); err != nil {
		return nil, err
	}

	// Project rarity over every trace the caller may read; no project ranks last.
	// #nosec G202 -- Access.SQL, refsClause and the filters above use only fixed predicates and placeholders. All values are bound in qargs.
	query := `WITH pc AS (SELECT project, COUNT(*) AS c FROM traces t WHERE ` + accWhere + ` AND project <> '' GROUP BY project)
		SELECT t.trace_id, t.root_name, t.start_us, t.end_us, t.span_count, t.project, t.agent, t.session, t.has_error,
		` + refWhere + `, t.source, t.owner_user_id, t.input_tokens, t.output_tokens, t.total_tokens, t.cost_usd
		FROM traces t LEFT JOIN pc ON pc.project = t.project WHERE ` + whereSQL + `
		ORDER BY (CASE WHEN ` + refWhere + ` THEN 1 ELSE 0 END) DESC, COALESCE(pc.c, 9223372036854775807) ASC, t.span_count DESC, t.start_us DESC, t.trace_id ASC
		LIMIT ? OFFSET ?`
	qargs := append([]any{}, accArgs...)
	qargs = append(qargs, refArgs...)
	qargs = append(qargs, args...)
	qargs = append(qargs, refArgs...)
	qargs = append(qargs, res.Limit, res.Offset)
	rows, err := s.db.QueryContext(ctx, query, qargs...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var t tracedb.Summary
		if err := rows.Scan(&t.TraceID, &t.RootName, &t.StartUs, &t.EndUs, &t.SpanCount, &t.Project, &t.Agent, &t.Session,
			&t.HasError, &t.Referenced, &t.Source, &t.Owner, &t.InputTokens, &t.OutputTokens, &t.TotalTokens, &t.CostUSD); err != nil {
			return nil, err
		}
		res.Items = append(res.Items, t)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if q.IncludeFacets {
		if res.Projects, err = s.facets(ctx, "t.project", accWhere, accArgs, 0); err != nil {
			return nil, err
		}
		if res.Agents, err = s.facets(ctx, "t.agent", accWhere, accArgs, maxAgentFacets); err != nil {
			return nil, err
		}
		if res.Sessions, err = s.facets(ctx, "t.session", accWhere, accArgs, maxSessionFacets); err != nil {
			return nil, err
		}
	}
	return res, nil
}

// Overview groups the caller's traces by project, agent and session: groups
// with an agent or session first, then larger groups, then by name.
func (s *TraceDBStore) Overview(ctx context.Context, a tracedb.Access, q tracedb.OverviewQuery) (*tracedb.Overview, error) {
	ctx, end := s.span(ctx, "overview")
	defer end()
	accWhere, accArgs := a.SQL("t.owner_user_id")
	where := []string{accWhere}
	args := append([]any{}, accArgs...)
	for _, f := range []struct{ col, val string }{{"t.project", q.Project}, {"t.agent", q.Agent}, {"t.session", q.Session}} {
		if v := strings.TrimSpace(f.val); v != "" {
			where = append(where, f.col+" = ?")
			args = append(args, v)
		}
	}
	whereSQL := strings.Join(where, " AND ")
	refWhere, refArgs := refsClause(q.ReferencedIDs)
	out := &tracedb.Overview{}
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(SUM(span_count),0), COALESCE(SUM(`+refWhere+`),0)
		FROM traces t WHERE `+whereSQL, append(append([]any{}, refArgs...), args...)...).
		Scan(&out.TotalTraces, &out.TotalSpans, &out.ReferencedCount); err != nil {
		return nil, err
	}
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM (SELECT 1 FROM traces t WHERE `+whereSQL+
		` GROUP BY t.project, t.agent, t.session)`, args...).Scan(&out.GroupTotal); err != nil {
		return nil, err
	}
	limit := q.Limit
	if limit <= 0 {
		limit = defaultOverviewLimit
	}
	limit = min(limit, maxListLimit)
	// #nosec G202 -- fixed owner/filter predicates and placeholders from refsClause. No caller text enters the SQL.
	rows, err := s.db.QueryContext(ctx, `SELECT t.project, t.agent, t.session, COUNT(*), COALESCE(SUM(`+refWhere+`),0), MAX(t.start_us)
		FROM traces t WHERE `+whereSQL+` GROUP BY t.project, t.agent, t.session
		ORDER BY (t.agent <> '' OR t.session <> '') DESC, COUNT(*) DESC, t.project, t.agent, t.session LIMIT ? OFFSET ?`,
		append(append(append([]any{}, refArgs...), args...), limit, max(q.Offset, 0))...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var g tracedb.Group
		if err := rows.Scan(&g.Project, &g.Agent, &g.Session, &g.Count, &g.Referenced, &g.LatestStartUs); err != nil {
			return nil, err
		}
		out.Groups = append(out.Groups, g)
	}
	return out, rows.Err()
}

// Stats counts the caller's traces and spans by source.
func (s *TraceDBStore) Stats(ctx context.Context, a tracedb.Access) ([]tracedb.SourceStats, error) {
	ctx, end := s.span(ctx, "stats")
	defer end()
	accWhere, accArgs := a.SQL("t.owner_user_id")
	// #nosec G202 -- Access.SQL is called with a constant column name and binds the caller ID in accArgs.
	rows, err := s.db.QueryContext(ctx, `SELECT t.source, COUNT(*), COALESCE(SUM(t.span_count),0), COALESCE(MIN(t.start_us),0),
		COALESCE(MAX(t.start_us),0) FROM traces t WHERE `+accWhere+` GROUP BY t.source ORDER BY t.source`, accArgs...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []tracedb.SourceStats
	for rows.Next() {
		var st tracedb.SourceStats
		if err := rows.Scan(&st.Source, &st.Traces, &st.Spans, &st.FirstStartUs, &st.LastStartUs); err != nil {
			return nil, err
		}
		out = append(out, st)
	}
	return out, rows.Err()
}

// SetOwner gives every trace owned by from to to, with its spans and import
// records, in one transaction.
func (s *TraceDBStore) SetOwner(ctx context.Context, from, to string) (int, int, error) {
	ctx, end := s.span(ctx, "set_owner")
	defer end()
	if strings.TrimSpace(to) == "" || from == to {
		return 0, 0, errors.New("set-owner needs a different, non-empty new owner")
	}
	var traces, spans int64
	err := withTx(ctx, s.db, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `UPDATE traces SET owner_user_id = ?, updated_at = ? WHERE owner_user_id = ?`,
			to, s.now().UTC().Format(time.RFC3339Nano), from)
		if err != nil {
			return err
		}
		traces, _ = res.RowsAffected()
		if res, err = tx.ExecContext(ctx, `UPDATE trace_spans SET owner_user_id = ? WHERE owner_user_id = ?`, to, from); err != nil {
			return err
		}
		spans, _ = res.RowsAffected()
		for _, table := range []string{"trace_imports", "trace_annotations", "trace_session_annotations", "trace_sessions", "trace_span_costs"} {
			// #nosec G202 -- table is one of the constants above
			if _, err = tx.ExecContext(ctx, `UPDATE `+table+` SET owner_user_id = ? WHERE owner_user_id = ?`, to, from); err != nil {
				return err
			}
		}
		return nil
	})
	return int(traces), int(spans), err
}

// BackfillLiveTraces repairs live traces recorded by older builds, in one
// transaction, and reports how many traces it changed:
//   - a live span whose usage columns are zero is re-indexed from its stored
//     attributes (Loom's native llm.tokens.* / llm.cost.usd / llm.model keys
//     were not read before);
//   - a live span or trace with no owner gets defaultOwner when it is set:
//     on single-tenant SQLite every other path records the caller as that
//     user, and only the SSE stream stored none.
//
// The touched traces' totals are recomputed. Running it again changes nothing.
func (s *TraceDBStore) BackfillLiveTraces(ctx context.Context, defaultOwner string) (int, error) {
	ctx, end := s.span(ctx, "backfill_live_traces")
	defer end()
	touched := map[string]bool{}
	err := withTx(ctx, s.db, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT rowid, trace_id, attributes_json FROM trace_spans
			WHERE source = ? AND input_tokens = 0 AND output_tokens = 0 AND cost_usd = 0 AND model = ''
			AND attributes_json LIKE '%llm.%'`, tracedb.SourceLive)
		if err != nil {
			return err
		}
		type fix struct {
			rowid int64
			trace string
			usage tracedb.Usage
		}
		var fixes []fix
		for rows.Next() {
			var f fix
			var raw string
			if err := rows.Scan(&f.rowid, &f.trace, &raw); err != nil {
				_ = rows.Close()
				return err
			}
			attrs := map[string]string{}
			if json.Unmarshal([]byte(raw), &attrs) != nil {
				continue
			}
			f.usage = tracedb.SpanUsage(attrs)
			if f.usage != (tracedb.Usage{}) {
				fixes = append(fixes, f)
			}
		}
		if err := rows.Close(); err != nil {
			return err
		}
		for _, f := range fixes {
			if _, err := tx.ExecContext(ctx, `UPDATE trace_spans SET input_tokens = ?, output_tokens = ?, total_tokens = ?,
				cost_usd = ?, model = ? WHERE rowid = ?`, f.usage.InputTokens, f.usage.OutputTokens, f.usage.TotalTokens,
				f.usage.CostUSD, f.usage.Model, f.rowid); err != nil {
				return err
			}
			touched[f.trace] = true
		}
		if strings.TrimSpace(defaultOwner) != "" {
			ids, err := tx.QueryContext(ctx, `SELECT trace_id FROM traces WHERE source = ? AND owner_user_id = ''`, tracedb.SourceLive)
			if err != nil {
				return err
			}
			for ids.Next() {
				var id string
				if err := ids.Scan(&id); err != nil {
					_ = ids.Close()
					return err
				}
				touched[id] = true
			}
			if err := ids.Close(); err != nil {
				return err
			}
			for _, q := range []string{
				`UPDATE trace_spans SET owner_user_id = ? WHERE source = ? AND owner_user_id = ''`,
				`UPDATE traces SET owner_user_id = ? WHERE source = ? AND owner_user_id = ''`,
			} {
				if _, err := tx.ExecContext(ctx, q, defaultOwner, tracedb.SourceLive); err != nil {
					return err
				}
			}
		}
		ids := make([]string, 0, len(touched))
		for id := range touched {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		return recomputeTraces(ctx, tx, ids, s.now().UTC().Format(time.RFC3339Nano))
	})
	if err != nil {
		return 0, err
	}
	return len(touched), nil
}

// ---------------------------------------------------------------- imports

func fileSHA(path string) (string, error) {
	f, err := os.Open(path) // #nosec G304 -- an archive path the operator passed to looms traces import
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// importer stores spans from one archive inside one transaction.
type importer struct {
	s       *TraceDBStore
	tx      *sql.Tx
	stmt    *sql.Stmt
	opts    tracedb.ImportOptions
	res     *tracedb.ImportResult
	owners  map[string]string
	touched map[string]bool
}

func sameExceptAttrs(a, b *tracedb.Span, aEvents, bEvents string) bool {
	eq := func(x, y *int64) bool { return (x == nil && y == nil) || (x != nil && y != nil && *x == *y) }
	return a.ParentID == b.ParentID && a.Name == b.Name && eq(a.StartUs, b.StartUs) && eq(a.EndUs, b.EndUs) &&
		eq(a.DurationUs, b.DurationUs) && strings.EqualFold(a.Status, b.Status) && a.StatusMessage == b.StatusMessage &&
		aEvents == bEvents
}

func subset(small, big map[string]string) bool {
	for k, v := range small {
		if bv, ok := big[k]; !ok || bv != v {
			return false
		}
	}
	return true
}

func (im *importer) add(ctx context.Context, sp *tracedb.Span) error {
	sp.TraceID = tracedb.CanonicalTraceID(sp.TraceID)
	if sp.TraceID == "" || sp.SpanID == "" {
		im.res.SpansSkipped++
		return nil
	}
	if im.opts.ExcludeTraceIDs[sp.TraceID] {
		im.res.SpansSkipped++
		return nil
	}
	sp.Owner, sp.Source = im.opts.Owner, im.res.Source
	owner, ok := im.owners[sp.TraceID]
	if !ok {
		err := im.tx.QueryRowContext(ctx, `SELECT owner_user_id FROM traces WHERE trace_id = ?`, sp.TraceID).Scan(&owner)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			owner = sp.Owner
		case err != nil:
			return err
		}
		im.owners[sp.TraceID] = owner
	}
	if owner != sp.Owner {
		im.res.SpansSkipped++
		return nil
	}
	row, err := encodeSpan(sp)
	if err != nil {
		return err
	}
	inserted, err := im.s.insertSpan(ctx, im.stmt, sp, row)
	if err != nil {
		return err
	}
	if inserted {
		im.res.SpansInserted++
		im.touched[sp.TraceID] = true
		return nil
	}
	// Already stored: identical, a subset, richer, or different.
	cur := &tracedb.Span{}
	var start, endUs, dur sql.NullInt64
	var attrs, events, lineSession string
	if err := im.tx.QueryRowContext(ctx, `SELECT parent_id, name, start_time_us, end_time_us, duration_us, status, status_message,
		attributes_json, events_json, line_session_id FROM trace_spans WHERE trace_id = ? AND span_id = ?`, sp.TraceID, sp.SpanID).
		Scan(&cur.ParentID, &cur.Name, &start, &endUs, &dur, &cur.Status, &cur.StatusMessage, &attrs, &events, &lineSession); err != nil {
		return err
	}
	for _, p := range []struct {
		n   sql.NullInt64
		dst **int64
	}{{start, &cur.StartUs}, {endUs, &cur.EndUs}, {dur, &cur.DurationUs}} {
		if p.n.Valid {
			v := p.n.Int64
			*p.dst = &v
		}
	}
	if err := json.Unmarshal([]byte(attrs), &cur.Attributes); err != nil {
		return err
	}
	switch {
	case sameExceptAttrs(cur, sp, events, row.events) && subset(sp.Attributes, cur.Attributes):
		im.res.SpansPresent++
		if lineSession == "" && sp.LineSessionID != "" {
			if _, err := im.tx.ExecContext(ctx, `UPDATE trace_spans SET line_session_id = ? WHERE trace_id = ? AND span_id = ?`,
				sp.LineSessionID, sp.TraceID, sp.SpanID); err != nil {
				return err
			}
			im.touched[sp.TraceID] = true
		}
	case sameExceptAttrs(cur, sp, events, row.events) && subset(cur.Attributes, sp.Attributes):
		a := sp.Attributes
		if _, err := im.tx.ExecContext(ctx, `UPDATE trace_spans SET attributes_json = ?, project = ?, agent_id = ?, session_attr = ?,
			loom_session_id = ?, input_tokens = ?, output_tokens = ?, total_tokens = ?, cost_usd = ?, model = ?,
			line_session_id = CASE WHEN line_session_id = '' THEN ? ELSE line_session_id END
			WHERE trace_id = ? AND span_id = ?`, row.attrs, tracedb.SpanProject(a), a[tracedb.AttrAgent], a[tracedb.AttrSession],
			a[tracedb.AttrLoomSession], row.usage.InputTokens, row.usage.OutputTokens, row.usage.TotalTokens, row.usage.CostUSD,
			row.usage.Model, sp.LineSessionID, sp.TraceID, sp.SpanID); err != nil {
			return err
		}
		im.res.SpansEnriched++
		im.touched[sp.TraceID] = true
	default:
		b, _ := json.Marshal(map[string]any{
			"trace_id": sp.TraceID, "span_id": sp.SpanID, "parent_id": sp.ParentID, "name": sp.Name,
			"start_time_us": sp.StartUs, "end_time_us": sp.EndUs, "duration_us": sp.DurationUs, "status": sp.Status,
			"status_message": sp.StatusMessage, "attributes": sp.Attributes, "events": sp.Events, "line_session_id": sp.LineSessionID,
		})
		pk, _ := json.Marshal([]string{sp.TraceID, sp.SpanID})
		if _, err := im.tx.ExecContext(ctx, `INSERT INTO _merge_superseded_rows(tbl, pk, source, kept_from, row_json)
			SELECT 'trace_spans', ?, ?, 'main', ? WHERE NOT EXISTS (SELECT 1 FROM _merge_superseded_rows
			WHERE tbl = 'trace_spans' AND pk = ? AND source = ? AND row_json = ?)`,
			string(pk), im.res.Source, string(b), string(pk), im.res.Source, string(b)); err != nil {
			return err
		}
		im.res.SpansConflict++
	}
	return nil
}

func (s *TraceDBStore) runImport(ctx context.Context, path, format, prefix string, opts tracedb.ImportOptions,
	read func(ctx context.Context, add func(*tracedb.Span) error, lines *int) error) (*tracedb.ImportResult, error) {
	if strings.TrimSpace(opts.Owner) == "" {
		return nil, errors.New("an import needs an explicit owner")
	}
	sum, err := fileSHA(path)
	if err != nil {
		return nil, err
	}
	res := &tracedb.ImportResult{SHA256: sum, Source: prefix + ":" + sum}
	err = withTx(ctx, s.db, func(tx *sql.Tx) error {
		var prior string
		err := tx.QueryRowContext(ctx, `SELECT source FROM trace_imports WHERE sha256 = ?`, sum).Scan(&prior)
		if err == nil {
			res.AlreadyImported = true
			return tx.QueryRowContext(ctx, `SELECT lines, spans_inserted, spans_present, spans_enriched, spans_conflict,
				spans_skipped, traces FROM trace_imports WHERE sha256 = ?`, sum).Scan(&res.Lines, &res.SpansInserted,
				&res.SpansPresent, &res.SpansEnriched, &res.SpansConflict, &res.SpansSkipped, &res.Traces)
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if _, err := tx.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS _merge_superseded_rows(tbl TEXT, pk TEXT, source TEXT, kept_from TEXT, row_json TEXT)`); err != nil {
			return err
		}
		stmt, err := tx.PrepareContext(ctx, insertSpanSQL)
		if err != nil {
			return err
		}
		defer func() { _ = stmt.Close() }()
		im := &importer{s: s, tx: tx, stmt: stmt, opts: opts, res: res, owners: map[string]string{}, touched: map[string]bool{}}
		if err := read(ctx, func(sp *tracedb.Span) error { return im.add(ctx, sp) }, &res.Lines); err != nil {
			return err
		}
		ids := make([]string, 0, len(im.touched))
		for id := range im.touched {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		res.Traces = len(ids)
		now := s.now().UTC().Format(time.RFC3339Nano)
		if err := recomputeTraces(ctx, tx, ids, now); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO trace_imports(sha256, source, format, file, owner_user_id, lines, spans_inserted,
			spans_present, spans_enriched, spans_conflict, spans_skipped, traces, imported_at) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			sum, res.Source, format, path, opts.Owner, res.Lines, res.SpansInserted, res.SpansPresent, res.SpansEnriched,
			res.SpansConflict, res.SpansSkipped, res.Traces, now)
		return err
	})
	if err != nil {
		return nil, err
	}
	return res, nil
}

// jsonValueString renders an attribute value as the archive does: strings
// as they are, anything else as JSON.
func jsonValueString(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case nil:
		return ""
	case json.Number:
		return x.String()
	default:
		b, _ := json.Marshal(x)
		return string(b)
	}
}

func rawInt(r json.RawMessage) *int64 {
	s := strings.Trim(strings.TrimSpace(string(r)), `"`)
	if s == "" || s == "null" {
		return nil
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		f, ferr := strconv.ParseFloat(s, 64)
		if ferr != nil {
			return nil
		}
		n = int64(f)
	}
	return &n
}

type jsonlLine struct {
	TraceID     string `json:"trace_id"`
	TraceIDAlt  string `json:"traceId"`
	SessionID   string `json:"session_id"`
	SessionIDAl string `json:"sessionId"`
	Span        struct {
		ID          string          `json:"id"`
		ParentID    json.RawMessage `json:"parentId"`
		ParentIDAlt json.RawMessage `json:"parent_id"`
		Name        string          `json:"name"`
		Start       json.RawMessage `json:"startTimeUs"`
		StartAlt    json.RawMessage `json:"start_time_us"`
		End         json.RawMessage `json:"endTimeUs"`
		EndAlt      json.RawMessage `json:"end_time_us"`
		Duration    json.RawMessage `json:"durationUs"`
		DurationAlt json.RawMessage `json:"duration_us"`
		Status      string          `json:"status"`
		StatusMsg   string          `json:"statusMessage"`
		Attributes  map[string]any  `json:"attributes"`
		Events      []struct {
			Name        string          `json:"name"`
			TimestampUs json.RawMessage `json:"timestampUs"`
			Attributes  map[string]any  `json:"attributes"`
		} `json:"events"`
	} `json:"span"`
}

func pick(a, b json.RawMessage) json.RawMessage {
	if len(a) > 0 {
		return a
	}
	return b
}

func stringAttrs(m map[string]any) map[string]string {
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = jsonValueString(v)
	}
	return out
}

// ImportJSONL imports a Loom trace archive: one JSON object per line with
// trace_id, an optional session_id, and a span as GetTrace returns it.
// Malformed lines fail the import, which then changes nothing.
func (s *TraceDBStore) ImportJSONL(ctx context.Context, path string, opts tracedb.ImportOptions) (*tracedb.ImportResult, error) {
	ctx, end := s.span(ctx, "import_jsonl")
	defer end()
	return s.runImport(ctx, path, "jsonl", "archive", opts, func(ctx context.Context, add func(*tracedb.Span) error, lines *int) error {
		f, err := os.Open(path) // #nosec G304 -- an archive path the operator passed to looms traces import
		if err != nil {
			return err
		}
		defer func() { _ = f.Close() }()
		r := bufio.NewReaderSize(f, 1<<20)
		for {
			line, err := r.ReadBytes('\n')
			if len(strings.TrimSpace(string(line))) > 0 {
				*lines++
				var l jsonlLine
				dec := json.NewDecoder(strings.NewReader(string(line)))
				dec.UseNumber()
				if derr := dec.Decode(&l); derr != nil {
					return fmt.Errorf("line %d: %w", *lines, derr)
				}
				sp := &tracedb.Span{
					TraceID: firstNonEmptyStr(l.TraceID, l.TraceIDAlt), SpanID: l.Span.ID, Name: l.Span.Name,
					StartUs: rawInt(pick(l.Span.Start, l.Span.StartAlt)), EndUs: rawInt(pick(l.Span.End, l.Span.EndAlt)),
					DurationUs: rawInt(pick(l.Span.Duration, l.Span.DurationAlt)), Status: l.Span.Status,
					StatusMessage: l.Span.StatusMsg, Attributes: stringAttrs(l.Span.Attributes),
					LineSessionID: firstNonEmptyStr(l.SessionID, l.SessionIDAl),
				}
				if p := pick(l.Span.ParentID, l.Span.ParentIDAlt); len(p) > 0 && string(p) != "null" {
					var ps string
					if json.Unmarshal(p, &ps) == nil {
						sp.ParentID = ps
					}
				}
				for _, e := range l.Span.Events {
					sp.Events = append(sp.Events, tracedb.Event{Name: e.Name, TimestampUs: rawInt(e.TimestampUs), Attributes: stringAttrs(e.Attributes)})
				}
				if err := add(sp); err != nil {
					return fmt.Errorf("line %d: %w", *lines, err)
				}
			}
			if errors.Is(err, io.EOF) {
				return nil
			}
			if err != nil {
				return err
			}
		}
	})
}

func firstNonEmptyStr(vs ...string) string {
	for _, v := range vs {
		if v != "" {
			return v
		}
	}
	return ""
}

// flatten turns Phoenix's nested attribute JSON into dotted string attributes.
func flatten(prefix string, v any, out map[string]string) {
	if m, ok := v.(map[string]any); ok {
		for k, x := range m {
			key := k
			if prefix != "" {
				key = prefix + "." + k
			}
			flatten(key, x, out)
		}
		return
	}
	if prefix != "" {
		out[prefix] = jsonValueString(v)
	}
}

func phoenixTime(s string) *int64 {
	s = strings.TrimSpace(s)
	for _, layout := range []string{"2006-01-02 15:04:05.999999999", "2006-01-02 15:04:05.999999999Z07:00", time.RFC3339Nano} {
		if t, err := time.Parse(layout, s); err == nil {
			us := t.UTC().UnixMicro()
			return &us
		}
	}
	return nil
}

// ImportPhoenix imports the spans of an Arize Phoenix SQLite database
// (spans, traces, projects tables), then its trace and session annotations,
// per-span cost records and session groupings. Nested attributes are flattened to dotted
// keys, and the Phoenix project and span kind are kept as phoenix.project and
// phoenix.span_kind when the span does not carry them.
func (s *TraceDBStore) ImportPhoenix(ctx context.Context, path string, opts tracedb.ImportOptions) (*tracedb.ImportResult, error) {
	ctx, end := s.span(ctx, "import_phoenix")
	defer end()
	res, err := s.runImport(ctx, path, "phoenix", "phoenix", opts, func(ctx context.Context, add func(*tracedb.Span) error, lines *int) error {
		src, err := sql.Open("sqlite3", sqlitedriver.DSN("file:"+path+"?mode=ro", sqlitedriver.Options{BusyTimeoutMS: 5000}))
		if err != nil {
			return err
		}
		defer func() { _ = src.Close() }()
		rows, err := src.QueryContext(ctx, `SELECT t.trace_id, s.span_id, COALESCE(s.parent_id, ''), s.name, s.span_kind,
			s.start_time, s.end_time, s.attributes, s.events, s.status_code, s.status_message, p.name
			FROM spans s JOIN traces t ON t.id = s.trace_rowid JOIN projects p ON p.id = t.project_rowid ORDER BY s.id`)
		if err != nil {
			return fmt.Errorf("read Phoenix spans: %w", err)
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			*lines++
			var traceID, spanID, parentID, name, kind, start, endT, attrsJSON, eventsJSON, status, statusMsg, project string
			if err := rows.Scan(&traceID, &spanID, &parentID, &name, &kind, &start, &endT, &attrsJSON, &eventsJSON, &status,
				&statusMsg, &project); err != nil {
				return err
			}
			attrs := map[string]string{}
			var nested any
			dec := json.NewDecoder(strings.NewReader(attrsJSON))
			dec.UseNumber()
			if err := dec.Decode(&nested); err != nil {
				return fmt.Errorf("span %s attributes: %w", spanID, err)
			}
			flatten("", nested, attrs)
			if _, ok := attrs[tracedb.AttrProject]; !ok {
				attrs[tracedb.AttrProject] = project
			}
			if _, ok := attrs["phoenix.span_kind"]; !ok && kind != "" {
				attrs["phoenix.span_kind"] = kind
			}
			sp := &tracedb.Span{TraceID: traceID, SpanID: spanID, ParentID: parentID, Name: name,
				StartUs: phoenixTime(start), EndUs: phoenixTime(endT), Status: strings.ToLower(status), StatusMessage: statusMsg,
				Attributes: attrs}
			if sp.StartUs != nil && sp.EndUs != nil {
				d := *sp.EndUs - *sp.StartUs
				sp.DurationUs = &d
			}
			var events []map[string]any
			edec := json.NewDecoder(strings.NewReader(eventsJSON))
			edec.UseNumber()
			if err := edec.Decode(&events); err != nil {
				return fmt.Errorf("span %s events: %w", spanID, err)
			}
			for _, e := range events {
				ev := tracedb.Event{Name: jsonValueString(e["name"]), Attributes: map[string]string{}}
				if ts, ok := e["timestamp"].(string); ok {
					ev.TimestampUs = phoenixTime(ts)
				}
				flatten("", e["attributes"], ev.Attributes)
				sp.Events = append(sp.Events, ev)
			}
			if err := add(sp); err != nil {
				return fmt.Errorf("span %s: %w", spanID, err)
			}
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	// Annotations, cost records and sessions are imported on every run, so a
	// database whose spans were imported before they existed still gets them.
	if err := s.importPhoenixEvaluations(ctx, path, opts, res); err != nil {
		return nil, fmt.Errorf("import Phoenix evaluations: %w", err)
	}
	return res, nil
}
