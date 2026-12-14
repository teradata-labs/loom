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

package server

import (
	"context"
	"fmt"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/observability"
	"github.com/teradata-labs/loom/pkg/storage/postgres"
	"github.com/teradata-labs/loom/pkg/tracedb"
)

// Trace persistence extends the GetTrace trace store (the one span pipeline):
// every span the store admits to a trace, with that trace's owner, is also
// written to the trace tables of the Loom database by a background writer.
// GetTrace reads the database when a trace is no longer in memory.

const (
	persistQueueSize  = 100000
	persistBatchSize  = 500
	persistBatchEvery = 500 * time.Millisecond
)

type persistItem struct {
	owner string
	span  *observability.Span
}

type tracePersister struct {
	store   tracedb.Store
	logger  *zap.Logger
	ch      chan persistItem
	done    chan struct{}
	dropped atomic.Int64
	once    sync.Once
}

func newTracePersister(store tracedb.Store, logger *zap.Logger) *tracePersister {
	if logger == nil {
		logger = zap.NewNop()
	}
	p := &tracePersister{store: store, logger: logger, ch: make(chan persistItem, persistQueueSize), done: make(chan struct{})}
	go p.run()
	return p
}

// enqueue never blocks a request: when the queue is full the span is counted
// as dropped (it stays readable from memory until it expires).
func (p *tracePersister) enqueue(owner string, spans []*observability.Span) {
	for _, sp := range spans {
		select {
		case p.ch <- persistItem{owner: owner, span: sp}:
		default:
			if p.dropped.Add(1)%1000 == 1 {
				p.logger.Warn("Trace persistence queue full; span not persisted",
					zap.String("trace_id", sp.TraceID), zap.Int64("dropped_total", p.dropped.Load()))
			}
		}
	}
}

func (p *tracePersister) run() {
	defer close(p.done)
	ticker := time.NewTicker(persistBatchEvery)
	defer ticker.Stop()
	batch := make([]*tracedb.Span, 0, persistBatchSize)
	flush := func() {
		if len(batch) == 0 {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		if err := p.store.PutSpans(ctx, batch); err != nil {
			p.logger.Error("Failed to persist trace spans", zap.Error(err), zap.Int("spans", len(batch)))
		}
		cancel()
		batch = batch[:0]
	}
	for {
		select {
		case it, ok := <-p.ch:
			if !ok {
				flush()
				return
			}
			batch = append(batch, spanToRecord(it.owner, it.span))
			if len(batch) >= persistBatchSize {
				flush()
			}
		case <-ticker.C:
			flush()
		}
	}
}

// close flushes queued spans and stops the writer.
func (p *tracePersister) close() {
	p.once.Do(func() {
		close(p.ch)
		<-p.done
	})
}

// recordedTime retains the nullable SQLite representation, including an
// explicitly measured zero.
func recordedTime(value int64, recorded bool) *int64 {
	if !recorded {
		return nil
	}
	return &value
}

// spanToRecord converts a recorded span the way GetTrace presents it.
func spanToRecord(owner string, span *observability.Span) *tracedb.Span {
	ps := convertSpanToProto(span)
	rec := &tracedb.Span{
		TraceID: span.TraceID, SpanID: ps.Id, ParentID: ps.ParentId, Name: ps.Name, Status: ps.Status,
		StatusMessage: span.Status.Message, Attributes: ps.Attributes, Owner: owner, Source: tracedb.SourceLive,
		EndUs: recordedTime(ps.EndTimeUs, ps.EndTimeUsRecorded), DurationUs: recordedTime(ps.DurationUs, ps.DurationUsRecorded),
	}
	if !span.StartTime.IsZero() {
		v := ps.StartTimeUs
		rec.StartUs = &v
	}
	for _, e := range ps.Events {
		rec.Events = append(rec.Events, tracedb.Event{Name: e.Name, TimestampUs: recordedTime(e.TimestampUs, e.TimestampUsRecorded), Attributes: e.Attributes})
	}
	return rec
}

// SetTraceDB makes traces durable: spans the GetTrace store admits are also
// written to db, and GetTrace falls back to db for traces no longer in memory.
func (s *MultiAgentServer) SetTraceDB(db tracedb.Store) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.tracePersist != nil {
		s.tracePersist.close()
	}
	s.traceDB = db
	s.tracePersist = nil
	if db != nil {
		s.tracePersist = newTracePersister(db, s.logger)
	}
	if s.traceStoreLocal != nil {
		s.traceStoreLocal.setAdmitHook(s.admitHookLocked())
	}
}

// admitHookLocked returns the hook the trace store calls with admitted spans.
// Callers hold s.mu.
func (s *MultiAgentServer) admitHookLocked() func(string, []*observability.Span) {
	p := s.tracePersist
	if p == nil {
		return nil
	}
	return p.enqueue
}

// CloseTraceDB flushes spans still queued for the database.
func (s *MultiAgentServer) CloseTraceDB() {
	s.mu.Lock()
	p := s.tracePersist
	s.tracePersist = nil
	if s.traceStoreLocal != nil {
		s.traceStoreLocal.setAdmitHook(nil)
	}
	s.mu.Unlock()
	if p != nil {
		p.close()
	}
}

func (s *MultiAgentServer) traceAccess(ctx context.Context) tracedb.Access {
	s.mu.RLock()
	enforce := s.enforceOwnership
	s.mu.RUnlock()
	return tracedb.Access{Enforce: enforce, Caller: postgres.UserIDFromContext(ctx)}
}

// storedTraceFromDB reads a persisted trace for GetTrace, or nil when it is
// absent or not the caller's.
func (s *MultiAgentServer) storedTraceFromDB(ctx context.Context, traceID string) (*loomv1.Trace, error) {
	s.mu.RLock()
	db := s.traceDB
	s.mu.RUnlock()
	if db == nil {
		return nil, nil
	}
	owner, spans, found, err := db.Trace(ctx, traceID)
	if err != nil || !found || !s.ownerAccessibleBy(postgres.UserIDFromContext(ctx), owner) {
		return nil, err
	}
	return dbTraceToProto(traceID, spans), nil
}

func dbTraceToProto(traceID string, spans []*tracedb.Span) *loomv1.Trace {
	t := &loomv1.Trace{Id: traceID}
	if len(spans) > 0 {
		t.Id = spans[0].TraceID
	}
	var total int64
	known := len(spans) > 0
	sort.SliceStable(spans, func(i, j int) bool {
		a, b := spans[i].StartUs, spans[j].StartUs
		return a != nil && (b == nil || *a < *b)
	})
	for _, sp := range spans {
		ps := &loomv1.Span{Id: sp.SpanID, ParentId: sp.ParentID, Name: sp.Name, Status: sp.Status, Attributes: sp.Attributes}
		if sp.EndUs != nil {
			ps.EndTimeUs, ps.EndTimeUsRecorded = *sp.EndUs, true
		}
		if sp.DurationUs != nil {
			ps.DurationUs, ps.DurationUsRecorded = *sp.DurationUs, true
		}
		if sp.StartUs != nil {
			ps.StartTimeUs = *sp.StartUs
		}
		for _, e := range sp.Events {
			event := &loomv1.SpanEvent{Name: e.Name, Attributes: e.Attributes}
			if e.TimestampUs != nil {
				event.TimestampUs, event.TimestampUsRecorded = *e.TimestampUs, true
			}
			ps.Events = append(ps.Events, event)
		}
		t.Spans = append(t.Spans, ps)
		if sp.ParentID == "" && t.RootSpan == nil {
			t.RootSpan = ps
		}
		if t.SessionId == "" {
			for _, k := range []string{observability.AttrSessionID, tracedb.AttrSession, tracedb.AttrLoomSession} {
				if v := sp.Attributes[k]; v != "" {
					t.SessionId = v
					break
				}
			}
			if t.SessionId == "" {
				t.SessionId = sp.LineSessionID
			}
		}
		if sp.DurationUs == nil {
			known = false
		} else {
			total += *sp.DurationUs / 1000
		}
	}
	if known {
		t.TotalDurationMs, t.TotalDurationMsRecorded = total, true
	}
	return t
}

// ─── TraceStoreService ───

// TraceStoreServiceImpl serves TraceStoreService over the persisted traces,
// with the server's owner rule.
type TraceStoreServiceImpl struct {
	loomv1.UnimplementedTraceStoreServiceServer
	srv *MultiAgentServer
	db  tracedb.Store
}

// NewTraceStoreService returns the service for srv's persisted traces.
func NewTraceStoreService(srv *MultiAgentServer, db tracedb.Store) *TraceStoreServiceImpl {
	return &TraceStoreServiceImpl{srv: srv, db: db}
}

func traceSummaryToProto(t tracedb.Summary) *loomv1.TraceSummary {
	return &loomv1.TraceSummary{
		TraceId: t.TraceID, RootName: t.RootName, StartUs: t.StartUs, EndUs: t.EndUs, DurationUs: t.EndUs - t.StartUs,
		SpanCount: int32(t.SpanCount), Project: t.Project, Agent: t.Agent, Session: t.Session, HasError: t.HasError, // #nosec G115 -- span counts per trace are bounded
		Referenced: t.Referenced, Source: t.Source, InputTokens: t.InputTokens, OutputTokens: t.OutputTokens,
		TotalTokens: t.TotalTokens, CostUsd: t.CostUSD,
	}
}

func facetsToProto(fs []tracedb.Facet) []*loomv1.TraceFacet {
	out := make([]*loomv1.TraceFacet, 0, len(fs))
	for _, f := range fs {
		out = append(out, &loomv1.TraceFacet{Value: f.Value, Count: int32(f.Count)}) // #nosec G115 -- bounded by trace count
	}
	return out
}

func traceDBErr(err error) error {
	if err == nil {
		return nil
	}
	if s, ok := status.FromError(err); ok && s.Code() != codes.Unknown {
		return err
	}
	return status.Error(codes.Internal, fmt.Sprintf("trace store: %v", err))
}

// ListTraces returns a page of the caller's traces.
func (t *TraceStoreServiceImpl) ListTraces(ctx context.Context, req *loomv1.ListTracesRequest) (*loomv1.ListTracesResponse, error) {
	res, err := t.db.List(ctx, t.srv.traceAccess(ctx), tracedb.ListQuery{
		Search: req.GetSearch(), TraceID: req.GetTraceId(), Project: req.GetProject(), Agent: req.GetAgent(),
		Session: req.GetSession(), Source: req.GetSource(), ReferencedIDs: req.GetReferencedTraceIds(),
		ReferencedOnly: req.GetReferencedOnly(), Offset: int(req.GetOffset()), Limit: int(req.GetLimit()),
		IncludeFacets: req.GetIncludeFacets(),
	})
	if err != nil {
		return nil, traceDBErr(err)
	}
	out := &loomv1.ListTracesResponse{
		TotalTraces: int32(res.TotalTraces), TotalSpans: res.TotalSpans, Matched: int32(res.Matched), // #nosec G115 -- trace counts fit int32
		Offset: int32(res.Offset), Limit: int32(res.Limit), ReferencedCount: int32(res.ReferencedCount), // #nosec G115 -- bounded paging values
		Projects: facetsToProto(res.Projects), Agents: facetsToProto(res.Agents), Sessions: facetsToProto(res.Sessions),
	}
	for _, it := range res.Items {
		out.Items = append(out.Items, traceSummaryToProto(it))
	}
	return out, nil
}

// GetTraceOverview groups the caller's traces.
func (t *TraceStoreServiceImpl) GetTraceOverview(ctx context.Context, req *loomv1.GetTraceOverviewRequest) (*loomv1.GetTraceOverviewResponse, error) {
	ov, err := t.db.Overview(ctx, t.srv.traceAccess(ctx), tracedb.OverviewQuery{
		Project: req.GetProject(), Agent: req.GetAgent(), Session: req.GetSession(),
		ReferencedIDs: req.GetReferencedTraceIds(), Offset: int(req.GetOffset()), Limit: int(req.GetLimit()),
	})
	if err != nil {
		return nil, traceDBErr(err)
	}
	out := &loomv1.GetTraceOverviewResponse{
		TotalTraces: int32(ov.TotalTraces), TotalSpans: ov.TotalSpans, // #nosec G115 -- trace counts fit int32
		ReferencedCount: int32(ov.ReferencedCount), GroupTotal: int32(ov.GroupTotal), // #nosec G115 -- bounded counts
	}
	for _, g := range ov.Groups {
		out.Groups = append(out.Groups, &loomv1.TraceGroup{Project: g.Project, Agent: g.Agent, Session: g.Session,
			Count: int32(g.Count), Referenced: int32(g.Referenced), LatestStartUs: g.LatestStartUs}) // #nosec G115 -- bounded counts
	}
	return out, nil
}

// GetTraceStoreStats counts the caller's traces by source.
func (t *TraceStoreServiceImpl) GetTraceStoreStats(ctx context.Context, _ *loomv1.GetTraceStoreStatsRequest) (*loomv1.GetTraceStoreStatsResponse, error) {
	stats, err := t.db.Stats(ctx, t.srv.traceAccess(ctx))
	if err != nil {
		return nil, traceDBErr(err)
	}
	out := &loomv1.GetTraceStoreStatsResponse{}
	for _, st := range stats {
		out.TotalTraces += int32(st.Traces) // #nosec G115 -- trace counts fit int32
		out.TotalSpans += st.Spans
		out.Sources = append(out.Sources, &loomv1.TraceSourceStats{Source: st.Source, Traces: int32(st.Traces), Spans: st.Spans, // #nosec G115 -- bounded
			FirstStartUs: st.FirstStartUs, LastStartUs: st.LastStartUs})
	}
	return out, nil
}
