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
	"database/sql"
	"errors"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	_ "github.com/teradata-labs/loom/internal/sqlitedriver"
	"github.com/teradata-labs/loom/pkg/agent"
	"github.com/teradata-labs/loom/pkg/llm"
	llmtypes "github.com/teradata-labs/loom/pkg/llm/types"
	"github.com/teradata-labs/loom/pkg/memory"
	"github.com/teradata-labs/loom/pkg/observability"
	"github.com/teradata-labs/loom/pkg/shuttle"
	"github.com/teradata-labs/loom/pkg/storage/sqlite"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// nativeTraceServer is a server wired the way `looms serve` wires it: one
// tracer for the server and its agents, wrapped in a SinkTracer.
func nativeTraceServer(t *testing.T, llm llmtypes.LLMProvider, tools ...shuttle.Tool) (*MultiAgentServer, *observability.MockTracer) {
	t.Helper()
	mock := observability.NewMockTracer()
	tr := observability.NewSinkTracer(mock)
	store, err := agent.NewSessionStore(filepath.Join(t.TempDir(), "sessions.db"), tr)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	ag := agent.NewAgent(&mockBackend{}, llm, agent.WithTracer(tr))
	for _, tool := range tools {
		ag.RegisterTool(tool)
	}
	srv := NewMultiAgentServer(map[string]*agent.Agent{"default": ag}, store)
	srv.SetTracer(tr)
	return srv, mock
}

// recorded returns every span the backend tracer recorded for traceID.
func recorded(mock *observability.MockTracer, traceID string) []*observability.Span {
	var out []*observability.Span
	for _, s := range mock.GetSpans() {
		if s.TraceID == traceID {
			out = append(out, s)
		}
	}
	return out
}

func spanIDs[T any](spans []T, id func(T) string) []string {
	out := make([]string, 0, len(spans))
	for _, s := range spans {
		out = append(out, id(s))
	}
	sort.Strings(out)
	return out
}

// TestGetTrace_ReturnsTheWholeTurn reproduces the defect (GetTrace returned
// only server.Weave) and pins the fix: GetTrace returns exactly the spans the
// tracer recorded for the turn, once each, as one tree.
func TestGetTrace_ReturnsTheWholeTurn(t *testing.T) {
	llm := &twoCallToolLLM{}
	srv, mock := nativeTraceServer(t, llm, noopTestTool{})

	resp, err := srv.Weave(context.Background(), &loomv1.WeaveRequest{Query: "run tool then answer", SessionId: "sess-native-1"})
	require.NoError(t, err)
	require.NotEmpty(t, resp.TraceId)
	require.Equal(t, 2, llm.callCount())

	want := recorded(mock, resp.TraceId)
	require.Greater(t, len(want), 1, "the tracer recorded the turn's child spans")

	got, err := srv.GetTrace(context.Background(), &loomv1.GetTraceRequest{TraceId: resp.TraceId})
	require.NoError(t, err)

	// Complete: the same span set the backend tracer recorded, each once.
	assert.Equal(t, spanIDs(want, func(s *observability.Span) string { return s.SpanID }),
		spanIDs(got.Spans, func(s *loomv1.Span) string { return s.Id }))

	// One tree: every parent is in the trace and exactly one span is a root.
	ids := map[string]*loomv1.Span{}
	for _, s := range got.Spans {
		ids[s.Id] = s
	}
	roots := 0
	for _, s := range got.Spans {
		if s.ParentId == "" {
			roots++
			continue
		}
		assert.Contains(t, ids, s.ParentId, "span %s (%s) has a parent outside the trace", s.Name, s.Id)
	}
	assert.Equal(t, 1, roots)
	require.NotNil(t, got.RootSpan)
	assert.Equal(t, "server.Weave", got.RootSpan.Name)
	assert.Equal(t, "sess-native-1", got.SessionId)

	// Start order.
	for i := 1; i < len(got.Spans); i++ {
		assert.LessOrEqual(t, got.Spans[i-1].StartTimeUs, got.Spans[i].StartTimeUs)
	}

	// The model calls, the tool execution and the session store work are there.
	names := map[string]int{}
	for _, s := range got.Spans {
		names[s.Name]++
	}
	assert.Equal(t, 1, names["agent.tool_execution"], "tool execution: %v", names)
	assert.Equal(t, 1, names["agent.chat"], "agent entry span: %v", names)
	assert.Equal(t, 1, names["agent.conversation_loop"], "conversation loop: %v", names)
	assert.Equal(t, 1, names["session_store.load_session"], "session load: %v", names)

	// The backend tracer still saw every span exactly once.
	seen := map[string]int{}
	for _, s := range mock.GetSpans() {
		seen[s.SpanID]++
	}
	for id, n := range seen {
		assert.Equal(t, 1, n, "span %s ended %d times at the backend", id, n)
	}
}

// sprint renders an attribute value as GetTrace does.
func sprint(v interface{}) string {
	return convertSpanToProto(&observability.Span{Attributes: map[string]interface{}{"v": v}}).Attributes["v"]
}

// TestGetTrace_StreamWeaveReturnsTheWholeTurn covers the streaming producer.
func TestGetTrace_StreamWeaveReturnsTheWholeTurn(t *testing.T) {
	srv, mock := nativeTraceServer(t, &twoCallToolLLM{}, noopTestTool{})
	stream := &mockStreamWeaveStream{ctx: context.Background()}
	require.NoError(t, srv.StreamWeave(&loomv1.WeaveRequest{Query: "run tool then answer", SessionId: "sess-native-stream"}, stream))
	var traceID string
	stream.mu.Lock()
	progress := append([]*loomv1.WeaveProgress(nil), stream.progress...)
	stream.mu.Unlock()
	for _, p := range progress {
		if p.TraceId != "" {
			traceID = p.TraceId
		}
	}
	require.NotEmpty(t, traceID)
	got, err := srv.GetTrace(context.Background(), &loomv1.GetTraceRequest{TraceId: traceID})
	require.NoError(t, err)
	assert.Equal(t, spanIDs(recorded(mock, traceID), func(s *observability.Span) string { return s.SpanID }),
		spanIDs(got.Spans, func(s *loomv1.Span) string { return s.Id }))
	assert.Equal(t, "server.StreamWeave", got.RootSpan.GetName())
}

// providerDownLLM fails every call, so the turn ends in an execution error.
type providerDownLLM struct{}

func (providerDownLLM) Chat(context.Context, []llmtypes.Message, []shuttle.Tool) (*llmtypes.LLMResponse, error) {
	return nil, errors.New("provider unavailable")
}
func (providerDownLLM) Name() string  { return "mock-provider" }
func (providerDownLLM) Model() string { return "mock-model" }

// TestGetTrace_FailedTurnKeepsItsErrorSpans: a failed turn's trace holds the
// failing spans with their error status, not only the root.
func TestGetTrace_FailedTurnKeepsItsErrorSpans(t *testing.T) {
	srv, mock := nativeTraceServer(t, providerDownLLM{})
	_, err := srv.Weave(context.Background(), &loomv1.WeaveRequest{Query: "fail", SessionId: "sess-native-fail"})
	require.Error(t, err)
	roots := mock.GetSpansByName("server.Weave")
	require.Len(t, roots, 1)
	traceID := roots[0].TraceID

	got, err := srv.GetTrace(context.Background(), &loomv1.GetTraceRequest{TraceId: traceID})
	require.NoError(t, err)
	assert.Greater(t, len(got.Spans), 1, "a failed turn keeps its child spans")
	assert.Equal(t, len(recorded(mock, traceID)), len(got.Spans))
	errored := 0
	for _, s := range got.Spans {
		if s.Status == observability.StatusError.String() {
			errored++
		}
	}
	assert.GreaterOrEqual(t, errored, 2, "the root and the failing child report the error")
}

// TestGetTrace_ChildSpansKeepOwnership: the whole tree belongs to the caller
// that made the request, and another caller cannot read any of it.
func TestGetTrace_ChildSpansKeepOwnership(t *testing.T) {
	srv, _ := nativeTraceServer(t, &twoCallToolLLM{}, noopTestTool{})
	srv.SetEnforceSessionOwnership(true)
	resp, err := srv.Weave(ctxFor("user-a"), &loomv1.WeaveRequest{Query: "run tool then answer", SessionId: "sess-native-owned"})
	require.NoError(t, err)

	_, err = srv.GetTrace(ctxFor("user-b"), &loomv1.GetTraceRequest{TraceId: resp.TraceId})
	assert.Equal(t, codes.NotFound, status.Code(err), "user-b must not read user-a's trace")
	_, err = srv.GetTrace(context.Background(), &loomv1.GetTraceRequest{TraceId: resp.TraceId})
	assert.Equal(t, codes.NotFound, status.Code(err), "an anonymous caller must not read it under enforcement")

	got, err := srv.GetTrace(ctxFor("user-a"), &loomv1.GetTraceRequest{TraceId: resp.TraceId})
	require.NoError(t, err)
	assert.Greater(t, len(got.Spans), 1, "the owner reads the whole tree")
}

// TestGetTrace_SpansOutsideARequestAreNotServed: spans of traces no request
// records stay pending and are never returned, and they expire.
func TestGetTrace_SpansOutsideARequestAreNotServed(t *testing.T) {
	srv, _ := nativeTraceServer(t, &twoCallToolLLM{})
	tr := srv.tracer
	_, span := tr.StartSpan(context.Background(), "queue.dequeue")
	tr.EndSpan(span)

	_, err := srv.GetTrace(context.Background(), &loomv1.GetTraceRequest{TraceId: span.TraceID})
	assert.Equal(t, codes.NotFound, status.Code(err))

	ts := srv.traceStoreLocal
	ts.mu.Lock()
	require.Contains(t, ts.pending, span.TraceID)
	ts.pending[span.TraceID].createdAt = time.Now().Add(-2 * pendingTraceMaxAge)
	ts.mu.Unlock()
	ts.EvictExpired()
	ts.mu.RLock()
	defer ts.mu.RUnlock()
	assert.NotContains(t, ts.pending, span.TraceID)
	assert.Equal(t, 0, ts.pendingSpans)
}

func storeSpan(traceID, spanID, parentID string) *observability.Span {
	return &observability.Span{TraceID: traceID, SpanID: spanID, ParentID: parentID, Name: spanID,
		StartTime: time.Now(), Attributes: map[string]interface{}{"k": "v"}}
}

// TestTraceStore_OwnershipDedupeAndCopies pins the store's rules directly.
func TestTraceStore_OwnershipDedupeAndCopies(t *testing.T) {
	ts := newTraceStore(time.Hour)

	// Children end before the root: they wait, then join under the root's owner.
	ts.AddChildSpan("user-a", storeSpan("t1", "child-a", "root"))
	ts.AddChildSpan("", storeSpan("t1", "child-anon", "root"))
	ts.AddChildSpan("user-b", storeSpan("t1", "child-b", "root"))
	assert.Nil(t, ts.GetTrace("t1"), "nothing is served before the root is recorded")

	root := storeSpan("t1", "root", "")
	ts.AddChildSpan("user-a", root) // the tracer reports the root too...
	ts.AddSpan("user-a", root)      // ...and the request records it
	got := ts.GetTrace("t1")
	require.NotNil(t, got)
	assert.Equal(t, "user-a", got.OwnerUserID)
	assert.ElementsMatch(t, []string{"root", "child-a", "child-anon"},
		spanIDs(got.Spans, func(s *observability.Span) string { return s.SpanID }),
		"a span under another identity never joins; the root is stored once")

	// After the root: same identity or none joins, another identity does not.
	ts.AddChildSpan("user-a", storeSpan("t1", "late-a", "root"))
	ts.AddChildSpan("user-b", storeSpan("t1", "late-b", "root"))
	ts.AddChildSpan("user-a", storeSpan("t1", "late-a", "root"))
	got = ts.GetTrace("t1")
	assert.ElementsMatch(t, []string{"root", "child-a", "child-anon", "late-a"},
		spanIDs(got.Spans, func(s *observability.Span) string { return s.SpanID }))

	// Stored spans are copies: later changes to the original do not leak in.
	root.Attributes["k"] = "changed"
	for _, s := range ts.GetTrace("t1").Spans {
		if s.SpanID == "root" {
			assert.Equal(t, "v", s.Attributes["k"])
		}
	}

	// Snapshots are independent of later arrivals.
	snap := ts.GetTrace("t1")
	ts.AddChildSpan("user-a", storeSpan("t1", "later", "root"))
	assert.Len(t, snap.Spans, 4)
	assert.Len(t, ts.GetTrace("t1").Spans, 5)
}

// TestTraceStore_BoundsAndDropCount: a trace past the span bound keeps the
// first maxSpansPerTrace spans and reports how many it dropped.
func TestTraceStore_BoundsAndDropCount(t *testing.T) {
	ts := newTraceStore(time.Hour)
	ts.AddSpan("", storeSpan("big", "root", ""))
	for i := 0; i < maxSpansPerTrace+5; i++ {
		ts.AddChildSpan("", storeSpan("big", "c"+time.Duration(i).String(), "root"))
	}
	got := ts.GetTrace("big")
	assert.Len(t, got.Spans, maxSpansPerTrace)
	assert.Equal(t, 6, got.Dropped)
	proto := convertStoredTraceToProto(got)
	assert.Equal(t, "6", proto.RootSpan.Attributes[attrTraceSpansDropped])
}

// TestGetTrace_ConcurrentTurnsAndReads runs turns and reads at once (go test
// -race): spans arriving while GetTrace copies must not race.
func TestGetTrace_ConcurrentTurnsAndReads(t *testing.T) {
	srv, _ := nativeTraceServer(t, &twoCallToolLLM{}, noopTestTool{})
	var wg sync.WaitGroup
	ids := make(chan string, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			resp, err := srv.Weave(context.Background(), &loomv1.WeaveRequest{Query: "go", SessionId: "sess-conc-" + time.Duration(i).String()})
			if err == nil {
				ids <- resp.TraceId
			}
		}(i)
	}
	done := make(chan struct{})
	go func() {
		for {
			select {
			case <-done:
				return
			default:
				srv.traceStoreLocal.mu.RLock()
				var any string
				for id := range srv.traceStoreLocal.traces {
					any = id
					break
				}
				srv.traceStoreLocal.mu.RUnlock()
				if any != "" {
					_, _ = srv.GetTrace(context.Background(), &loomv1.GetTraceRequest{TraceId: any})
				}
			}
		}
	}()
	wg.Wait()
	close(done)
	close(ids)
	n := 0
	for id := range ids {
		got, err := srv.GetTrace(context.Background(), &loomv1.GetTraceRequest{TraceId: id})
		require.NoError(t, err)
		assert.Greater(t, len(got.Spans), 1)
		n++
	}
	assert.Equal(t, 8, n)
}

type wordCounter struct{}

func (wordCounter) CountTokens(text string) int { return len(text) / 4 }

// newGraphStore is a migrated SQLite graph memory store seeded with one fact
// for agentID.
func newGraphStore(t *testing.T, agentID string) memory.GraphMemoryStore {
	t.Helper()
	db, err := sql.Open("sqlite3", filepath.Join(t.TempDir(), "graph.db")+"?_fk=1&_journal_mode=WAL&_busy_timeout=5000")
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	m, err := sqlite.NewMigrator(db, observability.NewNoOpTracer())
	require.NoError(t, err)
	require.NoError(t, m.MigrateUp(context.Background()))
	store := sqlite.NewGraphMemoryStore(db, wordCounter{}, observability.NewNoOpTracer())
	ent, err := store.CreateEntity(context.Background(), &memory.Entity{AgentID: agentID, Name: "fraud", EntityType: "concept"})
	require.NoError(t, err)
	_, err = store.Remember(context.Background(), &memory.Memory{AgentID: agentID, Content: "Fraud patterns cluster around midnight transactions",
		Summary: "midnight fraud", MemoryType: "fact", Salience: 0.8, EntityIDs: []string{ent.ID}})
	require.NoError(t, err)
	return store
}

// fixedLLM answers every call with the same content.
type fixedLLM struct{ content string }

func (f fixedLLM) Chat(context.Context, []llmtypes.Message, []shuttle.Tool) (*llmtypes.LLMResponse, error) {
	return &llmtypes.LLMResponse{Content: f.content, StopReason: "end_turn", Usage: llmtypes.Usage{InputTokens: 5, OutputTokens: 1, TotalTokens: 6}}, nil
}
func (fixedLLM) Name() string  { return "mock-provider" }
func (fixedLLM) Model() string { return "mock-model" }

// TestGetTrace_ProductionShapedTurn wires the agent as looms serve does:
// providers behind InstrumentedProvider, graph memory recall, a tool. The
// native trace holds the model calls (with their token accounting), the
// memory retrieval, the tool execution, all nested under the turn's root.
func TestGetTrace_ProductionShapedTurn(t *testing.T) {
	mock := observability.NewMockTracer()
	tr := observability.NewSinkTracer(mock)
	sessions, err := agent.NewSessionStore(filepath.Join(t.TempDir(), "sessions.db"), tr)
	require.NoError(t, err)
	t.Cleanup(func() { _ = sessions.Close() })

	cfg := agent.DefaultConfig()
	cfg.Name = "native-agent"
	cfg.PatternConfig = agent.DefaultPatternConfig()
	cfg.PatternConfig.UseLLMClassifier = false
	model := &twoCallToolLLM{}
	ag := agent.NewAgent(&mockBackend{}, llm.NewInstrumentedProvider(model, tr),
		agent.WithConfig(cfg), agent.WithTracer(tr),
		agent.WithGraphMemoryStore(newGraphStore(t, "native-agent"), &loomv1.GraphMemoryConfig{Enabled: true, MaxContextTokens: 2000}),
		agent.WithCompressorLLM(llm.NewInstrumentedProvider(fixedLLM{content: "fraud"}, tr)))
	ag.RegisterTool(noopTestTool{})
	srv := NewMultiAgentServer(map[string]*agent.Agent{"default": ag}, sessions)
	srv.SetTracer(tr)

	resp, err := srv.Weave(context.Background(), &loomv1.WeaveRequest{Query: "recall fraud, run the tool, answer", SessionId: "sess-native-prod"})
	require.NoError(t, err)
	require.Equal(t, 2, model.callCount())

	want := recorded(mock, resp.TraceId)
	got, err := srv.GetTrace(context.Background(), &loomv1.GetTraceRequest{TraceId: resp.TraceId})
	require.NoError(t, err)
	assert.Equal(t, spanIDs(want, func(s *observability.Span) string { return s.SpanID }),
		spanIDs(got.Spans, func(s *loomv1.Span) string { return s.Id }), "GetTrace returns every recorded span of the turn")

	names := map[string]int{}
	byID := map[string]*loomv1.Span{}
	for _, s := range got.Spans {
		names[s.Name]++
		byID[s.Id] = s
	}
	t.Logf("span names: %v", names)
	assert.GreaterOrEqual(t, names[observability.SpanLLMCompletion], 2, "model calls: %v", names)
	assert.Equal(t, 1, names["graph_memory.recall"], "memory retrieval: %v", names)
	assert.Equal(t, 1, names["agent.tool_execution"], "tool execution: %v", names)

	// Nesting: every span reaches server.Weave through recorded parents.
	for _, s := range got.Spans {
		cur, hops := s, 0
		for cur.ParentId != "" && hops < 64 {
			cur, hops = byID[cur.ParentId], hops+1
			require.NotNil(t, cur, "span %s has a parent outside the trace", s.Name)
		}
		assert.Equal(t, "server.Weave", cur.Name, "span %s does not nest under the root", s.Name)
	}

	// Token accounting: the stored model-call spans carry the usage the
	// instrumented provider recorded, unchanged.
	orig := map[string]*observability.Span{}
	for _, s := range want {
		orig[s.SpanID] = s
	}
	checked := 0
	for _, s := range got.Spans {
		if s.Name != observability.SpanLLMCompletion {
			continue
		}
		for k, v := range orig[s.Id].Attributes {
			if strings.Contains(k, "token") || strings.Contains(k, "cost") {
				assert.Equal(t, sprint(v), s.Attributes[k], "%s on %s", k, s.Id)
				checked++
			}
		}
	}
	assert.Greater(t, checked, 0, "model-call spans carry token and cost attributes")
}
