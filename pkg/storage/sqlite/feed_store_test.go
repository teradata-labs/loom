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
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"github.com/teradata-labs/loom/internal/sqlitedriver"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/structpb"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/feed"
	"github.com/teradata-labs/loom/pkg/observability"
)

func newFeedEvent(project, eventType string) *loomv1.FeedEvent {
	payload, _ := structpb.NewStruct(map[string]any{"note": "hello"})
	return &loomv1.FeedEvent{
		SchemaVersion:      1,
		PayloadVersion:     1,
		ProjectId:          project,
		EventType:          eventType,
		OccurredAt:         "2026-12-03T00:00:00Z",
		ProducerInstanceId: "test",
		CorrelationId:      "corr-1",
		RunId:              "run-1",
		IsRoot:             true,
		Mode:               "shadow",
		Payload:            payload,
	}
}

func digest(content string) string {
	sum := sha256.Sum256([]byte(content))
	return hex.EncodeToString(sum[:])
}

var testSHA256A = digest(`{"kind":"fixture"}`)
var testSHA256B = digest(`{"kind":"different"}`)

// productionFeedDB uses the same per-connection options as the backend.
func productionFeedDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite3", sqlitedriver.DSN(filepath.Join(t.TempDir(), "feed.db"), sqlitedriver.Options{BusyTimeoutMS: 5000, WAL: true, ForeignKeys: true}))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	mig, err := NewMigrator(db, observability.NewNoOpTracer())
	require.NoError(t, err)
	require.NoError(t, mig.MigrateUp(context.Background()))
	return db
}

// grant gives a principal read+append on a project (self-grant, creating the
// project on first use), for test setup.
func grant(t *testing.T, ledger *feed.Ledger, ctx context.Context, principal, project string) {
	t.Helper()
	require.NoError(t, ledger.GrantAccess(ctx, principal, project, principal, true, true))
}

func TestFeedLedger_AppendDedupConflictRead(t *testing.T) {
	db := migratedDB(t)
	ledger := feed.NewLedger(NewFeedStore(db))
	ctx := context.Background()
	const principal = "hilo"
	grant(t, ledger, ctx, principal, "my-ai-journey")
	require.NoError(t, ledger.GrantAccess(ctx, principal, "my-ai-journey", "ari", true, true))

	req := &loomv1.AppendFeedRequest{Event: newFeedEvent("my-ai-journey", "post"), IdempotencyKey: "k1"}

	resp, err := ledger.Append(ctx, principal, req)
	require.NoError(t, err)
	require.True(t, resp.Ok)
	require.False(t, resp.Deduplicated)
	require.Equal(t, principal, resp.EffectivePrincipalId)
	require.Equal(t, "1", resp.Receipt.ProjectSeq)
	firstEventID := resp.Receipt.EventId
	require.NotEmpty(t, firstEventID)

	// Same key + same content -> deduplicated, same event, same sequence.
	resp2, err := ledger.Append(ctx, principal, req)
	require.NoError(t, err)
	require.True(t, resp2.Deduplicated)
	require.Equal(t, firstEventID, resp2.Receipt.EventId)
	require.Equal(t, "1", resp2.Receipt.ProjectSeq)

	// Same key + different content -> conflict.
	changed := newFeedEvent("my-ai-journey", "post")
	changed.Payload, _ = structpb.NewStruct(map[string]any{"note": "changed"})
	_, err = ledger.Append(ctx, principal, &loomv1.AppendFeedRequest{Event: changed, IdempotencyKey: "k1"})
	require.ErrorIs(t, err, feed.ErrConflict)

	// A different principal may reuse the same key (idempotency is scoped to principal).
	resp3, err := ledger.Append(ctx, "ari", &loomv1.AppendFeedRequest{Event: newFeedEvent("my-ai-journey", "post"), IdempotencyKey: "k1"})
	require.NoError(t, err)
	require.False(t, resp3.Deduplicated)
	require.Equal(t, "2", resp3.Receipt.ProjectSeq)

	// Read: ascending sequence order, server-derived author, watermark.
	read, err := ledger.Read(ctx, principal, &loomv1.ReadFeedRequest{Project: "my-ai-journey", Limit: 50})
	require.NoError(t, err)
	require.Len(t, read.Events, 2)
	require.Equal(t, "1", read.Events[0].ProjectSeq)
	require.Equal(t, "2", read.Events[1].ProjectSeq)
	require.Equal(t, "post", read.Events[0].EventType)
	require.Equal(t, principal, read.Events[0].AuthorPrincipalId)
	require.Equal(t, "2", read.SnapshotHighWatermark)

	// Cursor paging: from "1" -> only the second event.
	pageOne, err := ledger.Read(ctx, principal, &loomv1.ReadFeedRequest{Project: "my-ai-journey", Limit: 1})
	require.NoError(t, err)
	read2, err := ledger.Read(ctx, principal, &loomv1.ReadFeedRequest{Project: "my-ai-journey", Cursor: pageOne.NextCursor, Limit: 50})
	require.NoError(t, err)
	require.Len(t, read2.Events, 1)
	require.Equal(t, "2", read2.Events[0].ProjectSeq)

	// Invalid cursor -> validation error.
	_, err = ledger.Read(ctx, principal, &loomv1.ReadFeedRequest{Project: "my-ai-journey", Cursor: "not-a-number"})
	require.ErrorIs(t, err, feed.ErrInvalidCursor)
}

func TestFeedLedger_RejectsBodyAuthorAndEmptyFields(t *testing.T) {
	db := migratedDB(t)
	ledger := feed.NewLedger(NewFeedStore(db))
	ctx := context.Background()

	ev := newFeedEvent("p", "post")
	ev.AuthorPrincipalId = "evil"
	_, err := ledger.Append(ctx, "hilo", &loomv1.AppendFeedRequest{Event: ev, IdempotencyKey: "k"})
	require.ErrorIs(t, err, feed.ErrValidation)

	_, err = ledger.Append(ctx, "hilo", &loomv1.AppendFeedRequest{Event: newFeedEvent("", "post"), IdempotencyKey: "k"})
	require.ErrorIs(t, err, feed.ErrValidation)

	_, err = ledger.Append(ctx, "hilo", &loomv1.AppendFeedRequest{Event: newFeedEvent("p", "post")})
	require.ErrorIs(t, err, feed.ErrValidation)
}

func TestFeedContentHash_PayloadKeyOrderInsensitive(t *testing.T) {
	a := newFeedEvent("p", "post")
	a.Payload, _ = structpb.NewStruct(map[string]any{"x": "1", "y": "2"})
	b := newFeedEvent("p", "post")
	b.Payload, _ = structpb.NewStruct(map[string]any{"y": "2", "x": "1"})

	ha, err := feed.ContentHash(a)
	require.NoError(t, err)
	hb, err := feed.ContentHash(b)
	require.NoError(t, err)
	require.Equal(t, ha, hb)
}

func TestFeedLedger_EvidenceACLAndAudit(t *testing.T) {
	db := migratedDB(t)
	ledger := feed.NewLedger(NewFeedStore(db))
	ctx := context.Background()
	const principal = "hilo"
	grant(t, ledger, ctx, principal, "proj-a")
	grant(t, ledger, ctx, principal, "proj-b")

	require.NoError(t, ledger.RegisterEvidence(ctx, principal, feed.Evidence{
		EvidenceID: "evd-1", Project: "proj-a", Version: "1",
		SHA256: testSHA256A, Selector: "root", Content: `{"kind":"fixture"}`,
	}))

	// Append referencing the registered evidence -> ok.
	ev := newFeedEvent("proj-a", "post")
	ev.EvidenceRefs = []*loomv1.EvidenceRef{{EvidenceId: "evd-1", Version: "1", Sha256: testSHA256A, Selector: "root"}}
	resp, err := ledger.Append(ctx, principal, &loomv1.AppendFeedRequest{Event: ev, IdempotencyKey: "k1"})
	require.NoError(t, err)
	require.Equal(t, "1", resp.Receipt.ProjectSeq)

	// Unregistered evidence -> validation error.
	ev2 := newFeedEvent("proj-a", "post")
	ev2.EvidenceRefs = []*loomv1.EvidenceRef{{EvidenceId: "missing", Version: "1"}}
	_, err = ledger.Append(ctx, principal, &loomv1.AppendFeedRequest{Event: ev2, IdempotencyKey: "k2"})
	require.ErrorIs(t, err, feed.ErrValidation)

	// Cross-project evidence -> ACL violation (validation error).
	ev3 := newFeedEvent("proj-b", "post")
	ev3.EvidenceRefs = []*loomv1.EvidenceRef{{EvidenceId: "evd-1", Version: "1"}}
	_, err = ledger.Append(ctx, principal, &loomv1.AppendFeedRequest{Event: ev3, IdempotencyKey: "k3"})
	require.ErrorIs(t, err, feed.ErrValidation)

	// sha256 mismatch -> validation error.
	ev4 := newFeedEvent("proj-a", "post")
	ev4.EvidenceRefs = []*loomv1.EvidenceRef{{EvidenceId: "evd-1", Version: "1", Sha256: testSHA256B}}
	_, err = ledger.Append(ctx, principal, &loomv1.AppendFeedRequest{Event: ev4, IdempotencyKey: "k4"})
	require.ErrorIs(t, err, feed.ErrValidation)

	// A same-key, different-content retry is a conflict.
	changed := newFeedEvent("proj-a", "post")
	changed.Payload, _ = structpb.NewStruct(map[string]any{"note": "changed"})
	_, err = ledger.Append(ctx, principal, &loomv1.AppendFeedRequest{Event: changed, IdempotencyKey: "k1"})
	require.ErrorIs(t, err, feed.ErrConflict)
}

func TestFeedLedger_RegisterEvidenceRequiresAppendRight(t *testing.T) {
	db := migratedDB(t)
	ledger := feed.NewLedger(NewFeedStore(db))
	ctx := context.Background()

	// hilo creates the project and grants ari read-only.
	grant(t, ledger, ctx, "hilo", "proj")
	require.NoError(t, ledger.GrantAccess(ctx, "hilo", "proj", "ari", true, false))

	// ari (read-only) cannot register evidence.
	require.ErrorIs(t, ledger.RegisterEvidence(ctx, "ari", feed.Evidence{
		EvidenceID: "evd-x", Project: "proj", Version: "1", SHA256: digest("{}"), Content: "{}",
	}), feed.ErrForbidden)

	// mallory (unrelated) cannot register evidence either.
	require.ErrorIs(t, ledger.RegisterEvidence(ctx, "mallory", feed.Evidence{
		EvidenceID: "evd-y", Project: "proj", Version: "1", SHA256: digest("{}"), Content: "{}",
	}), feed.ErrForbidden)

	// The registry is unchanged: neither denial wrote a row.
	var n int
	require.NoError(t, db.QueryRowContext(ctx, `SELECT COUNT(*) FROM feed_evidence`).Scan(&n))
	require.Equal(t, 0, n)

	// The owner still can.
	require.NoError(t, ledger.RegisterEvidence(ctx, "hilo", feed.Evidence{
		EvidenceID: "evd-z", Project: "proj", Version: "1", SHA256: digest("{}"), Content: "{}",
	}))
}

func TestFeedLedger_RegisterEvidenceConflictAndDigestValidation(t *testing.T) {
	db := migratedDB(t)
	ledger := feed.NewLedger(NewFeedStore(db))
	ctx := context.Background()
	grant(t, ledger, ctx, "hilo", "proj")

	ev := feed.Evidence{EvidenceID: "evd-1", Project: "proj", Version: "1", SHA256: digest(`{"a":1}`), Content: `{"a":1}`}

	// First registration succeeds.
	require.NoError(t, ledger.RegisterEvidence(ctx, "hilo", ev))

	// Identical re-registration is a no-op.
	require.NoError(t, ledger.RegisterEvidence(ctx, "hilo", ev))

	// Same (evidence_id, version) with different content is a conflict.
	changedContent := ev
	changedContent.Content = `{"a":2}`
	changedContent.SHA256 = digest(changedContent.Content)
	require.ErrorIs(t, ledger.RegisterEvidence(ctx, "hilo", changedContent), feed.ErrConflict)

	// Same (evidence_id, version) with a different digest is a conflict.
	changedDigest := ev
	changedDigest.SHA256 = testSHA256B
	require.ErrorIs(t, ledger.RegisterEvidence(ctx, "hilo", changedDigest), feed.ErrValidation)

	// A malformed digest (wrong length) is rejected up front.
	badLen := ev
	badLen.EvidenceID = "evd-2"
	badLen.SHA256 = "abc"
	require.ErrorIs(t, ledger.RegisterEvidence(ctx, "hilo", badLen), feed.ErrValidation)

	// A malformed digest (non-hex) is rejected up front.
	badHex := ev
	badHex.EvidenceID = "evd-3"
	badHex.SHA256 = "zzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzz"
	require.ErrorIs(t, ledger.RegisterEvidence(ctx, "hilo", badHex), feed.ErrValidation)
}

func TestFeedLedger_AppendConcurrentDistinctKeys(t *testing.T) {
	db := productionFeedDB(t)
	db.SetMaxOpenConns(16)
	ledger := feed.NewLedger(NewFeedStore(db))
	ctx := context.Background()
	grant(t, ledger, ctx, "hilo", "proj")

	const n = 16
	start := make(chan struct{})
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			_, errs[i] = ledger.Append(ctx, "hilo", &loomv1.AppendFeedRequest{
				Event: newFeedEvent("proj", "post"), IdempotencyKey: fmt.Sprintf("key-%d", i),
			})
		}(i)
	}
	close(start)
	wg.Wait()

	for i, err := range errs {
		require.NoErrorf(t, err, "append %d: %v", i, err)
	}
	var count int
	require.NoError(t, db.QueryRowContext(ctx, `SELECT COUNT(*) FROM feed_events WHERE project = 'proj'`).Scan(&count))
	require.Equal(t, n, count)
}

func TestFeedLedger_AppendConcurrentIdenticalRetries(t *testing.T) {
	db := productionFeedDB(t)
	db.SetMaxOpenConns(16)
	ledger := feed.NewLedger(NewFeedStore(db))
	ctx := context.Background()
	grant(t, ledger, ctx, "hilo", "proj")

	const n = 16
	start := make(chan struct{})
	resps := make([]*loomv1.AppendFeedResponse, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			resps[i], errs[i] = ledger.Append(ctx, "hilo", &loomv1.AppendFeedRequest{
				Event: newFeedEvent("proj", "post"), IdempotencyKey: "same-key",
			})
		}(i)
	}
	close(start)
	wg.Wait()

	for i, err := range errs {
		require.NoErrorf(t, err, "append %d: %v", i, err)
	}
	var count int
	require.NoError(t, db.QueryRowContext(ctx, `SELECT COUNT(*) FROM feed_events WHERE project = 'proj'`).Scan(&count))
	require.Equal(t, 1, count)

	eventID := resps[0].Receipt.EventId
	require.NotEmpty(t, eventID)
	for i := 1; i < n; i++ {
		require.Equal(t, eventID, resps[i].Receipt.EventId)
	}
}

func TestFeedLedger_ReplayStableAcrossSnapshotBoundary(t *testing.T) {
	db := migratedDB(t)
	ledger := feed.NewLedger(NewFeedStore(db))
	ctx := context.Background()
	const principal = "hilo"
	grant(t, ledger, ctx, principal, "proj")

	// Seed events 1..5.
	for i := 0; i < 5; i++ {
		_, err := ledger.Append(ctx, principal, &loomv1.AppendFeedRequest{
			Event: newFeedEvent("proj", "post"), IdempotencyKey: fmt.Sprintf("k%d", i),
		})
		require.NoError(t, err)
	}

	// Page 1: cursor 0, limit 3 -> seq 1..3; has_more (3 < 5).
	p1, err := ledger.Read(ctx, principal, &loomv1.ReadFeedRequest{Project: "proj", Limit: 3})
	require.NoError(t, err)
	require.Len(t, p1.Events, 3)
	require.NotEmpty(t, p1.NextCursor)
	require.Equal(t, "5", p1.SnapshotHighWatermark)
	require.True(t, p1.HasMore)

	// Page 2: cursor 3 -> seq 4,5; no more within the snapshot.
	p2, err := ledger.Read(ctx, principal, &loomv1.ReadFeedRequest{Project: "proj", Cursor: p1.NextCursor, Limit: 3})
	require.NoError(t, err)
	require.Len(t, p2.Events, 2)
	require.NotEmpty(t, p2.NextCursor)
	require.False(t, p2.HasMore)

	// Empty refresh: cursor 5 -> no events, but the cursor is PRESERVED.
	empty, err := ledger.Read(ctx, principal, &loomv1.ReadFeedRequest{Project: "proj", Cursor: p2.NextCursor, Limit: 3})
	require.NoError(t, err)
	require.Len(t, empty.Events, 0)
	require.Equal(t, p2.NextCursor, empty.NextCursor)

	// Event 6 arrives after the replay through 5.
	_, err = ledger.Append(ctx, principal, &loomv1.AppendFeedRequest{
		Event: newFeedEvent("proj", "post"), IdempotencyKey: "k5",
	})
	require.NoError(t, err)

	// Next refresh: cursor 5 -> seq 6 appears exactly once.
	p3, err := ledger.Read(ctx, principal, &loomv1.ReadFeedRequest{Project: "proj", Cursor: p2.NextCursor, Limit: 3})
	require.NoError(t, err)
	require.Len(t, p3.Events, 1)
	require.Equal(t, "6", p3.Events[0].ProjectSeq)
	require.Equal(t, "6", p3.SnapshotHighWatermark)
}

func TestFeedLedger_ReplayBoundaryCarriedAcrossPages(t *testing.T) {
	db := migratedDB(t)
	ledger := feed.NewLedger(NewFeedStore(db))
	ctx := context.Background()
	const principal = "hilo"
	grant(t, ledger, ctx, principal, "proj")

	// Seed 1..5.
	for i := 0; i < 5; i++ {
		_, err := ledger.Append(ctx, principal, &loomv1.AppendFeedRequest{
			Event: newFeedEvent("proj", "post"), IdempotencyKey: fmt.Sprintf("k%d", i),
		})
		require.NoError(t, err)
	}

	// Page 1 establishes the snapshot (1..5), returns 1..3.
	p1, err := ledger.Read(ctx, principal, &loomv1.ReadFeedRequest{Project: "proj", Limit: 3})
	require.NoError(t, err)
	require.Len(t, p1.Events, 3)
	require.NotEmpty(t, p1.NextCursor)
	require.Equal(t, "5", p1.SnapshotHighWatermark)

	// Event 6 commits BETWEEN page 1 and page 2.
	_, err = ledger.Append(ctx, principal, &loomv1.AppendFeedRequest{
		Event: newFeedEvent("proj", "post"), IdempotencyKey: "k5",
	})
	require.NoError(t, err)

	// Page 2 carries the SAME snapshot (5), so it returns 4,5 — not 6.
	p2, err := ledger.Read(ctx, principal, &loomv1.ReadFeedRequest{Project: "proj", Cursor: p1.NextCursor, Limit: 3})
	require.NoError(t, err)
	require.Len(t, p2.Events, 2)
	require.Equal(t, "4", p2.Events[0].ProjectSeq)
	require.Equal(t, "5", p2.Events[1].ProjectSeq)
	require.NotEmpty(t, p2.NextCursor)

	// Re-reading from the returned cursor advances to a fresh snapshot and
	// surfaces event 6 exactly once — no duplicate of 4,5.
	p3, err := ledger.Read(ctx, principal, &loomv1.ReadFeedRequest{Project: "proj", Cursor: p2.NextCursor, Limit: 3})
	require.NoError(t, err)
	require.Len(t, p3.Events, 1)
	require.Equal(t, "6", p3.Events[0].ProjectSeq)
	require.Equal(t, "6", p3.SnapshotHighWatermark)
}

func TestFeedLedger_Authorization(t *testing.T) {
	db := migratedDB(t)
	ledger := feed.NewLedger(NewFeedStore(db))
	ctx := context.Background()

	// hilo creates the project (self-grant) and appends.
	grant(t, ledger, ctx, "hilo", "proj")
	_, err := ledger.Append(ctx, "hilo", &loomv1.AppendFeedRequest{
		Event: newFeedEvent("proj", "post"), IdempotencyKey: "k1",
	})
	require.NoError(t, err)

	// ari has no rights: read and append are both denied.
	_, err = ledger.Read(ctx, "ari", &loomv1.ReadFeedRequest{Project: "proj", Limit: 10})
	require.ErrorIs(t, err, feed.ErrForbidden)
	_, err = ledger.Append(ctx, "ari", &loomv1.AppendFeedRequest{
		Event: newFeedEvent("proj", "post"), IdempotencyKey: "k2",
	})
	require.ErrorIs(t, err, feed.ErrForbidden)

	// hilo grants ari read-only.
	require.NoError(t, ledger.GrantAccess(ctx, "hilo", "proj", "ari", true, false))

	// ari can read but not append.
	read, err := ledger.Read(ctx, "ari", &loomv1.ReadFeedRequest{Project: "proj", Limit: 10})
	require.NoError(t, err)
	require.Len(t, read.Events, 1)
	_, err = ledger.Append(ctx, "ari", &loomv1.AppendFeedRequest{
		Event: newFeedEvent("proj", "post"), IdempotencyKey: "k3",
	})
	require.ErrorIs(t, err, feed.ErrForbidden)

	// ari (read-only) cannot grant others.
	require.ErrorIs(t, ledger.GrantAccess(ctx, "ari", "proj", "mallory", true, true), feed.ErrForbidden)
}

func TestFeedLedger_GrantAccessOwnerCannotSelfGrant(t *testing.T) {
	db := migratedDB(t)
	store := NewFeedStore(db)
	ledger := feed.NewLedger(store)
	ctx := context.Background()

	// hilo creates the project and becomes its owner.
	grant(t, ledger, ctx, "hilo", "proj")

	// An owner granting to themselves must be refused, not silently wipe their
	// own can_manage (which would leave the project with no manager).
	require.ErrorIs(t, ledger.GrantAccess(ctx, "hilo", "proj", "hilo", true, true), feed.ErrValidation)

	// The owner's own rights are untouched: read, append and manage all remain.
	canRead, canAppend, canManage, err := store.ProjectAccess(ctx, "hilo", "proj")
	require.NoError(t, err)
	require.True(t, canRead)
	require.True(t, canAppend)
	require.True(t, canManage)

	// And manage still works: hilo can still grant ari.
	require.NoError(t, ledger.GrantAccess(ctx, "hilo", "proj", "ari", true, true))
}

// injectAppendStore wraps a feed.Store and runs inject once during ReadPage,
// simulating an event that commits between the snapshot capture (MaxSeq) and
// the page read.
type injectAppendStore struct {
	feed.Store
	inject func()
}

func (s *injectAppendStore) ReadPage(ctx context.Context, principal, project string, after, through int64, limit int32) ([]feed.Event, error) {
	if s.inject != nil {
		s.inject()
		s.inject = nil
	}
	return s.Store.ReadPage(ctx, principal, project, after, through, limit)
}

func TestFeedLedger_InsertDuringReadExcludedFromPage(t *testing.T) {
	db := migratedDB(t)
	real := NewFeedStore(db)
	store := &injectAppendStore{Store: real}
	ledger := feed.NewLedger(store)
	ctx := context.Background()
	const principal = "hilo"
	grant(t, ledger, ctx, principal, "proj")

	for i := 0; i < 5; i++ {
		_, err := ledger.Append(ctx, principal, &loomv1.AppendFeedRequest{
			Event: newFeedEvent("proj", "post"), IdempotencyKey: fmt.Sprintf("k%d", i),
		})
		require.NoError(t, err)
	}

	// Inject an append during the first ReadPage: after MaxSeq captured the
	// snapshot (5), before the page is read. It must be excluded from this page.
	store.inject = func() {
		_, err := ledger.Append(ctx, principal, &loomv1.AppendFeedRequest{
			Event: newFeedEvent("proj", "post"), IdempotencyKey: "k5",
		})
		require.NoError(t, err)
	}

	p1, err := ledger.Read(ctx, principal, &loomv1.ReadFeedRequest{Project: "proj", Limit: 3})
	require.NoError(t, err)
	require.Len(t, p1.Events, 3)
	for _, e := range p1.Events {
		require.NotEqual(t, "6", e.ProjectSeq)
	}
	require.NotEmpty(t, p1.NextCursor)
	require.Equal(t, "5", p1.SnapshotHighWatermark)

	// Page 2 (same snapshot) returns 4,5 only.
	p2, err := ledger.Read(ctx, principal, &loomv1.ReadFeedRequest{Project: "proj", Cursor: p1.NextCursor, Limit: 3})
	require.NoError(t, err)
	require.Len(t, p2.Events, 2)
	require.Equal(t, "4", p2.Events[0].ProjectSeq)
	require.Equal(t, "5", p2.Events[1].ProjectSeq)

	// Next refresh surfaces 6 exactly once.
	p3, err := ledger.Read(ctx, principal, &loomv1.ReadFeedRequest{Project: "proj", Cursor: p2.NextCursor, Limit: 3})
	require.NoError(t, err)
	require.Len(t, p3.Events, 1)
	require.Equal(t, "6", p3.Events[0].ProjectSeq)
}

func migrateFeedDownTo(t *testing.T, mig *Migrator, target int) {
	t.Helper()
	for {
		version, err := mig.CurrentVersion(context.Background())
		require.NoError(t, err)
		if version <= target {
			return
		}
		require.NoError(t, mig.MigrateDown(context.Background(), 1))
	}
}

func TestFeedUpgrade_ACLMigrationAppliesOnExistingDB(t *testing.T) {
	db := productionFeedDB(t)
	ctx := context.Background()
	mig, err := NewMigrator(db, observability.NewNoOpTracer())
	require.NoError(t, err)
	latest, err := mig.CurrentVersion(ctx)
	require.NoError(t, err)
	migrateFeedDownTo(t, mig, 15)
	v, err := mig.CurrentVersion(ctx)
	require.NoError(t, err)
	require.Equal(t, 15, v)
	// Historical v15 data has no trustworthy ownership metadata.
	_, err = db.ExecContext(ctx, `INSERT INTO feed_events(project,seq,event_id,content_hash,author,recorded_at,envelope) VALUES('legacy',1,'evt_old','hash','historical-writer','2026-12-03T00:00:00Z','{"schemaVersion":1,"payloadVersion":1,"projectId":"legacy","eventType":"post","eventId":"evt_old"}')`)
	require.NoError(t, err)
	require.NoError(t, mig.MigrateUp(ctx))
	v, err = mig.CurrentVersion(ctx)
	require.NoError(t, err)
	require.Equal(t, latest, v)
	ledger := feed.NewLedger(NewFeedStore(db))
	require.ErrorIs(t, ledger.GrantAccess(ctx, "stranger", "legacy", "stranger", true, true), feed.ErrForbidden)
	require.ErrorIs(t, ledger.GrantAccess(ctx, "historical-writer", "legacy", "historical-writer", true, true), feed.ErrForbidden)
	// Trusted offline operator provisions the verified owner explicitly.
	_, err = db.ExecContext(ctx, `INSERT INTO feed_project_acl(project,principal,can_read,can_append,can_manage) VALUES('legacy','owner',1,1,1)`)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, "UPDATE feed_projects SET quarantined=0 WHERE project='legacy'")
	require.NoError(t, err)
	read, err := ledger.Read(ctx, "owner", &loomv1.ReadFeedRequest{Project: "legacy"})
	require.NoError(t, err)
	require.Len(t, read.Events, 1)
	require.Equal(t, "evt_old", read.Events[0].EventId)
	require.NoError(t, ledger.GrantAccess(ctx, "hilo", "new", "hilo", true, true))
	_, err = ledger.Append(ctx, "hilo", &loomv1.AppendFeedRequest{Event: newFeedEvent("new", "post"), IdempotencyKey: "k1"})
	require.NoError(t, err)
}

func TestFeedLedger_AtomicProjectClaim(t *testing.T) {
	db := productionFeedDB(t)
	db.SetMaxOpenConns(16)
	ctx := context.Background()
	ledger := feed.NewLedger(NewFeedStore(db))
	start := make(chan struct{})
	var wg sync.WaitGroup
	results := make([]error, 12)
	for i := range results {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			p := fmt.Sprintf("owner-%d", i)
			results[i] = ledger.GrantAccess(ctx, p, "race", p, true, true)
		}(i)
	}
	close(start)
	wg.Wait()
	winners := 0
	for _, err := range results {
		if err == nil {
			winners++
		} else {
			require.ErrorIs(t, err, feed.ErrForbidden)
		}
	}
	require.Equal(t, 1, winners)
	var owners int
	require.NoError(t, db.QueryRow("SELECT COUNT(*) FROM feed_project_acl WHERE project='race' AND can_manage=1").Scan(&owners))
	require.Equal(t, 1, owners)
}

func TestFeedStore_RevokedWriterDeniedAtCommitBoundary(t *testing.T) {
	db := productionFeedDB(t)
	ctx := context.Background()
	store := NewFeedStore(db)
	ledger := feed.NewLedger(store)
	grant(t, ledger, ctx, "owner", "proj")
	require.NoError(t, ledger.GrantAccess(ctx, "owner", "proj", "writer", true, true))
	// Hold the database write reservation using a separate transaction. A
	// concurrent append must wait, then observe revocation in its own tx.
	tx, err := store.beginWrite(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }() // Already closed after a successful commit.
	_, err = tx.Exec("UPDATE feed_project_acl SET can_append=0 WHERE project='proj' AND principal='writer'")
	require.NoError(t, err)
	done := make(chan error, 1)
	go func() {
		_, err := ledger.Append(ctx, "writer", &loomv1.AppendFeedRequest{Event: newFeedEvent("proj", "post"), IdempotencyKey: "revoked"})
		done <- err
	}()
	time.Sleep(40 * time.Millisecond)
	require.NoError(t, tx.Commit())
	require.ErrorIs(t, <-done, feed.ErrForbidden)
	n, err := store.MaxSeq(ctx, "proj")
	require.NoError(t, err)
	require.Zero(t, n)
	// Direct storage entry point must enforce registration authorization too.
	ev := feed.Evidence{EvidenceID: "e", Project: "proj", Version: "1", SHA256: digest("{}"), Content: "{}"}
	require.ErrorIs(t, store.RegisterEvidence(ctx, "writer", ev), feed.ErrForbidden)
	require.ErrorIs(t, store.RegisterEvidence(ctx, "stranger", ev), feed.ErrForbidden)
}

func TestFeedLedger_EvidenceProjectScopeAndSelector(t *testing.T) {
	db := productionFeedDB(t)
	ctx := context.Background()
	ledger := feed.NewLedger(NewFeedStore(db))
	grant(t, ledger, ctx, "alice", "a")
	grant(t, ledger, ctx, "bob", "b")
	ev := feed.Evidence{EvidenceID: "shared-id", Project: "a", Version: "1", SHA256: digest("{}"), Selector: "root", Content: "{}"}
	require.NoError(t, ledger.RegisterEvidence(ctx, "alice", ev))
	changed := ev
	changed.Selector = "other"
	require.ErrorIs(t, ledger.RegisterEvidence(ctx, "alice", changed), feed.ErrConflict)
	changed.Project = "b"
	changed.Content = `{"b":true}`
	changed.SHA256 = digest(changed.Content)
	require.NoError(t, ledger.RegisterEvidence(ctx, "bob", changed))
	event := newFeedEvent("a", "post")
	event.EvidenceRefs = []*loomv1.EvidenceRef{{EvidenceId: ev.EvidenceID, Version: "1", Sha256: ev.SHA256, Selector: "other"}}
	_, err := ledger.Append(ctx, "alice", &loomv1.AppendFeedRequest{Event: event, IdempotencyKey: "wrong-selector"})
	require.ErrorIs(t, err, feed.ErrValidation)
	event.EvidenceRefs[0].Selector = "root"
	_, err = ledger.Append(ctx, "alice", &loomv1.AppendFeedRequest{Event: event, IdempotencyKey: "good"})
	require.NoError(t, err)
	event.ProjectId = "b"
	_, err = ledger.Append(ctx, "bob", &loomv1.AppendFeedRequest{Event: event, IdempotencyKey: "wrong-project-digest"})
	require.ErrorIs(t, err, feed.ErrValidation)
	var n int
	require.NoError(t, db.QueryRow("SELECT COUNT(*) FROM feed_evidence WHERE evidence_id='shared-id'").Scan(&n))
	require.Equal(t, 2, n)
}

func TestFeedLedger_CursorScopeTamperingAndRestart(t *testing.T) {
	db := productionFeedDB(t)
	ctx := context.Background()
	ledger := feed.NewLedger(NewFeedStore(db))
	grant(t, ledger, ctx, "alice", "a")
	grant(t, ledger, ctx, "alice", "b")
	require.NoError(t, ledger.GrantAccess(ctx, "alice", "a", "bob", true, false))
	for i := 0; i < 2; i++ {
		_, err := ledger.Append(ctx, "alice", &loomv1.AppendFeedRequest{Event: newFeedEvent("a", "post"), IdempotencyKey: fmt.Sprint(i)})
		require.NoError(t, err)
	}
	p, err := ledger.Read(ctx, "alice", &loomv1.ReadFeedRequest{Project: "a", Limit: 1})
	require.NoError(t, err)
	require.Equal(t, "alice", p.EffectivePrincipalId)
	require.NotEmpty(t, p.RequestId)
	require.NotEmpty(t, p.ServerBuild)
	require.Equal(t, "1", p.ReplayFloor)
	for _, c := range []struct{ principal, project, cursor string }{{"alice", "b", p.NextCursor}, {"bob", "a", p.NextCursor}, {"alice", "a", "999:999"}, {"alice", "a", "x" + p.NextCursor}} {
		_, err = ledger.Read(ctx, c.principal, &loomv1.ReadFeedRequest{Project: c.project, Cursor: c.cursor})
		require.ErrorIs(t, err, feed.ErrInvalidCursor)
	}
	// New ledger instance on the same DB preserves valid cursors.
	reopened := feed.NewLedger(NewFeedStore(db))
	read, err := reopened.Read(ctx, "alice", &loomv1.ReadFeedRequest{Project: "a", Cursor: p.NextCursor})
	require.NoError(t, err)
	require.Len(t, read.Events, 1)
	// Independent database generation cannot authenticate the cursor.
	fresh := feed.NewLedger(NewFeedStore(productionFeedDB(t)))
	grant(t, fresh, ctx, "alice", "a")
	_, err = fresh.Read(ctx, "alice", &loomv1.ReadFeedRequest{Project: "a", Cursor: p.NextCursor})
	require.ErrorIs(t, err, feed.ErrInvalidCursor)
	// Restore/truncation with the same key but lower max cannot silently skip.
	_, err = db.Exec("DELETE FROM feed_events WHERE project='a' AND seq=2")
	require.NoError(t, err)
	_, err = ledger.Read(ctx, "alice", &loomv1.ReadFeedRequest{Project: "a", Cursor: p.NextCursor})
	require.ErrorIs(t, err, feed.ErrInvalidCursor)
}

func TestFeedLedger_EvidenceStorageFailureNotValidation(t *testing.T) {
	db := productionFeedDB(t)
	ctx := context.Background()
	ledger := feed.NewLedger(NewFeedStore(db))
	grant(t, ledger, ctx, "alice", "a")
	_, err := db.Exec("DROP TABLE feed_evidence")
	require.NoError(t, err)
	e := newFeedEvent("a", "post")
	e.EvidenceRefs = []*loomv1.EvidenceRef{{EvidenceId: "missing", Version: "1", Sha256: digest("{}")}}
	_, err = ledger.Append(ctx, "alice", &loomv1.AppendFeedRequest{Event: e, IdempotencyKey: "key"})
	require.Error(t, err)
	require.NotErrorIs(t, err, feed.ErrValidation)
}

func TestFeedUpgrade_MultipleLegacyManagersQuarantined(t *testing.T) {
	db := productionFeedDB(t)
	ctx := context.Background()
	mig, err := NewMigrator(db, observability.NewNoOpTracer())
	require.NoError(t, err)
	migrateFeedDownTo(t, mig, 16)
	_, err = db.Exec(`INSERT INTO feed_project_acl(project,principal,can_read,can_append,can_manage) VALUES('ambiguous','alice',1,1,1),('ambiguous','bob',1,1,1)`)
	require.NoError(t, err)
	require.NoError(t, mig.MigrateUp(ctx))
	ledger := feed.NewLedger(NewFeedStore(db))
	for _, p := range []string{"alice", "bob", "stranger"} {
		require.ErrorIs(t, ledger.GrantAccess(ctx, p, "ambiguous", p, true, true), feed.ErrForbidden)
		_, err := ledger.Read(ctx, p, &loomv1.ReadFeedRequest{Project: "ambiguous"})
		require.ErrorIs(t, err, feed.ErrForbidden)
	}
	var quarantine int
	require.NoError(t, db.QueryRow("SELECT quarantined FROM feed_projects WHERE project='ambiguous'").Scan(&quarantine))
	require.Equal(t, 1, quarantine)
}
