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

package server

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/internal/sqlitedriver"
	"github.com/teradata-labs/loom/pkg/agent"
	"github.com/teradata-labs/loom/pkg/observability"
	"github.com/teradata-labs/loom/pkg/storage/postgres"
	"github.com/teradata-labs/loom/pkg/storage/sqlite"
	"github.com/teradata-labs/loom/pkg/tracedb"
	"github.com/teradata-labs/loom/pkg/types"
)

func newPersistentTraceServer(t *testing.T, enforce bool) (*MultiAgentServer, *sqlite.TraceDBStore) {
	t.Helper()
	db, err := sql.Open("sqlite3", sqlitedriver.DSN(filepath.Join(t.TempDir(), "loom.db"), sqlitedriver.Options{BusyTimeoutMS: 5000, WAL: true, ForeignKeys: true}))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	m, err := sqlite.NewMigrator(db, observability.NewNoOpTracer())
	require.NoError(t, err)
	require.NoError(t, m.MigrateUp(context.Background()))
	store := sqlite.NewTraceDBStore(db, nil)

	srv := NewMultiAgentServer(map[string]*agent.Agent{"default": agent.NewAgent(&mockBackend{}, &mockLLMForMultiAgent{})}, nil)
	srv.SetTracer(observability.NewMockTracer())
	srv.SetEnforceSessionOwnership(enforce)
	srv.SetTraceDB(store)
	t.Cleanup(srv.CloseTraceDB)
	return srv, store
}

func TestTracePersistence_SurvivesMemoryAndKeepsOwners(t *testing.T) {
	srv, store := newPersistentTraceServer(t, true)
	alice := postgres.ContextWithUserID(context.Background(), "alice")
	bob := postgres.ContextWithUserID(context.Background(), "bob")

	start := time.UnixMicro(1_000_000)
	root := &observability.Span{TraceID: "tr-1", SpanID: "root", Name: "server.Weave", StartTime: start,
		EndTime: start.Add(30 * time.Millisecond), Duration: 30 * time.Millisecond,
		Attributes: map[string]interface{}{observability.AttrSessionID: "sess-9", "phoenix.project": "loom"}}
	child := &observability.Span{TraceID: "tr-1", SpanID: "child", ParentID: "root", Name: "llm.completion", StartTime: start.Add(time.Millisecond),
		EndTime: start.Add(20 * time.Millisecond), Duration: 19 * time.Millisecond,
		Attributes: map[string]interface{}{"llm.token_count.prompt": 12},
		Events:     []observability.Event{{Name: "first_token", Timestamp: start.Add(5 * time.Millisecond)}}}
	// The child ends first and waits; the owned root admits it.
	srv.SpanEnded(alice, child)
	srv.RecordTraceSpanContext(alice, root)
	// Bob's span on Alice's trace never joins it.
	srv.SpanEnded(bob, &observability.Span{TraceID: "tr-1", SpanID: "intruder", Name: "x", StartTime: start})
	srv.CloseTraceDB() // flush the writer

	owner, spans, found, err := store.Trace(context.Background(), "tr-1")
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, "alice", owner)
	require.Len(t, spans, 2, "both admitted spans, not the intruder")

	// Empty the memory store: GetTrace now reads the database.
	srv.SetTraceStore(time.Hour)
	got, err := srv.GetTrace(alice, &loomv1.GetTraceRequest{TraceId: "tr-1"})
	require.NoError(t, err)
	assert.Equal(t, "sess-9", got.GetSessionId())
	require.Len(t, got.GetSpans(), 2)
	assert.Equal(t, "server.Weave", got.GetRootSpan().GetName())
	assert.Equal(t, "12", got.GetSpans()[1].GetAttributes()["llm.token_count.prompt"])
	assert.Equal(t, "first_token", got.GetSpans()[1].GetEvents()[0].GetName())
	assert.EqualValues(t, 49, got.GetTotalDurationMs(), "the sum of span durations, as GetTrace reports for in-memory traces")

	_, err = srv.GetTrace(bob, &loomv1.GetTraceRequest{TraceId: "tr-1"})
	assert.Equal(t, codes.NotFound, status.Code(err), "a foreign persisted trace reads as not found")
	_, err = srv.GetTrace(context.Background(), &loomv1.GetTraceRequest{TraceId: "tr-1"})
	assert.Equal(t, codes.NotFound, status.Code(err), "a blank caller reads nothing when ownership is enforced")

	svc := NewTraceStoreService(srv, store)
	page, err := svc.ListTraces(alice, &loomv1.ListTracesRequest{IncludeFacets: true})
	require.NoError(t, err)
	require.Len(t, page.GetItems(), 1)
	it := page.GetItems()[0]
	assert.Equal(t, "server.Weave", it.GetRootName())
	assert.Equal(t, "loom", it.GetProject())
	assert.Equal(t, "live", it.GetSource())
	assert.EqualValues(t, 12, it.GetInputTokens())
	empty, err := svc.ListTraces(bob, &loomv1.ListTracesRequest{})
	require.NoError(t, err)
	assert.Zero(t, empty.GetTotalTraces())
	stats, err := svc.GetTraceStoreStats(alice, &loomv1.GetTraceStoreStatsRequest{})
	require.NoError(t, err)
	assert.EqualValues(t, 1, stats.GetTotalTraces())
	ov, err := svc.GetTraceOverview(alice, &loomv1.GetTraceOverviewRequest{})
	require.NoError(t, err)
	assert.EqualValues(t, 1, ov.GetGroupTotal())
}

func TestTracePersistence_NotConfiguredKeepsMemoryBehaviour(t *testing.T) {
	srv := NewMultiAgentServer(map[string]*agent.Agent{"default": agent.NewAgent(&mockBackend{}, &mockLLMForMultiAgent{})}, nil)
	srv.SetTracer(observability.NewMockTracer())
	_, err := srv.GetTrace(context.Background(), &loomv1.GetTraceRequest{TraceId: "missing"})
	assert.Equal(t, codes.NotFound, status.Code(err))
}

// Without authentication every caller carries the default user ID (the
// user-ID interceptor sets it), so traces imported for that user are theirs.
func TestTraceStoreService_LocalUserReadsImportedTraces(t *testing.T) {
	srv, store := newPersistentTraceServer(t, false)
	p := filepath.Join(t.TempDir(), "a.jsonl")
	require.NoError(t, os.WriteFile(p, []byte(`{"trace_id":"t1","span":{"id":"1","name":"n","startTimeUs":"1","endTimeUs":"2","durationUs":"1","status":"ok","attributes":{}}}`+"\n"), 0o600))
	_, err := store.ImportJSONL(context.Background(), p, tracedb.ImportOptions{Owner: types.DefaultUserID})
	require.NoError(t, err)
	local := postgres.ContextWithUserID(context.Background(), types.DefaultUserID)
	page, err := NewTraceStoreService(srv, store).ListTraces(local, &loomv1.ListTracesRequest{})
	require.NoError(t, err)
	assert.EqualValues(t, 1, page.GetTotalTraces())
	got, err := srv.GetTrace(local, &loomv1.GetTraceRequest{TraceId: "t1"})
	require.NoError(t, err)
	assert.Len(t, got.GetSpans(), 1)
}
