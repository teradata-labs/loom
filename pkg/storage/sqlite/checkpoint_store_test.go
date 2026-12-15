// Copyright 2026 Teradata
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
	"time"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/internal/checkpointtest"
	"github.com/teradata-labs/loom/internal/sqlitedriver"
	"github.com/teradata-labs/loom/pkg/checkpoint"
	"github.com/teradata-labs/loom/pkg/observability"
	"github.com/teradata-labs/loom/pkg/types"
)

// migratedDB (task_idempotency_test.go) already imports the real
// "sqlite3" driver registration (internal/sqlitedriver), so this file
// does not need its own blank driver import.

func TestCheckpointStore_SaveAndLoad(t *testing.T) {
	db := migratedDB(t)
	store := NewCheckpointStore(db, nil)
	ctx := context.Background()

	ckpt := &loomv1.WorkflowCheckpoint{
		WorkflowId:        "wf-checkpoint-test",
		CheckpointVersion: 1,
		NextStageIndex:    3,
	}
	if err := store.SaveCheckpoint(ctx, ckpt); err != nil {
		t.Fatalf("SaveCheckpoint: %v", err)
	}

	got, err := store.LoadCheckpoint(ctx, "wf-checkpoint-test")
	if err != nil {
		t.Fatalf("LoadCheckpoint: %v", err)
	}
	if got == nil || got.WorkflowId != "wf-checkpoint-test" || got.NextStageIndex != 3 {
		t.Fatalf("LoadCheckpoint: got %+v, want workflow_id=wf-checkpoint-test next_stage_index=3", got)
	}

	// A second save for the same workflow_id replaces the row (upsert), not
	// a duplicate — this is the "at most one live checkpoint per workflow"
	// invariant the interface doc promises.
	ckpt.NextStageIndex = 5
	if err := store.SaveCheckpoint(ctx, ckpt); err != nil {
		t.Fatalf("SaveCheckpoint (replace): %v", err)
	}
	got2, err := store.LoadCheckpoint(ctx, "wf-checkpoint-test")
	if err != nil {
		t.Fatalf("LoadCheckpoint (after replace): %v", err)
	}
	if got2.NextStageIndex != 5 {
		t.Fatalf("LoadCheckpoint (after replace): got next_stage_index=%d, want 5", got2.NextStageIndex)
	}
}

func TestCheckpointStore_LoadMissing_ReturnsNilNil(t *testing.T) {
	db := migratedDB(t)
	store := NewCheckpointStore(db, nil)

	got, err := store.LoadCheckpoint(context.Background(), "does-not-exist")
	if err != nil {
		t.Fatalf("LoadCheckpoint: got error %v, want nil", err)
	}
	if got != nil {
		t.Fatalf("LoadCheckpoint: got %+v, want nil", got)
	}
}

// TestCheckpointStore_TenantIsolation covers two tenants that use the same
// workflow ID, which is common because the ID is often set by hand in the
// workflow YAML. Each tenant must read only its own checkpoint, and one
// tenant's save must not replace the other's.
func TestCheckpointStore_TenantIsolation(t *testing.T) {
	db := migratedDB(t)
	store := NewCheckpointStore(db, nil)
	ctxA := types.ContextWithUserID(context.Background(), "user-a")
	ctxB := types.ContextWithUserID(context.Background(), "user-b")

	if err := store.SaveCheckpoint(ctxA, &loomv1.WorkflowCheckpoint{WorkflowId: "shared-id", NextStageIndex: 1}); err != nil {
		t.Fatalf("SaveCheckpoint(A): %v", err)
	}

	got, err := store.LoadCheckpoint(ctxB, "shared-id")
	if err != nil {
		t.Fatalf("LoadCheckpoint(B, before B saves): %v", err)
	}
	if got != nil {
		t.Fatalf("LoadCheckpoint(B): got user A's checkpoint %+v, want nil", got)
	}

	if err := store.SaveCheckpoint(ctxB, &loomv1.WorkflowCheckpoint{WorkflowId: "shared-id", NextStageIndex: 2}); err != nil {
		t.Fatalf("SaveCheckpoint(B): %v", err)
	}

	gotA, err := store.LoadCheckpoint(ctxA, "shared-id")
	if err != nil {
		t.Fatalf("LoadCheckpoint(A): %v", err)
	}
	if gotA == nil || gotA.NextStageIndex != 1 {
		t.Fatalf("LoadCheckpoint(A): got %+v, want next_stage_index=1 (B's save must not replace A's row)", gotA)
	}
	gotB, err := store.LoadCheckpoint(ctxB, "shared-id")
	if err != nil {
		t.Fatalf("LoadCheckpoint(B): %v", err)
	}
	if gotB == nil || gotB.NextStageIndex != 2 {
		t.Fatalf("LoadCheckpoint(B): got %+v, want next_stage_index=2", gotB)
	}
}

// TestCheckpointStore_NoIdentityUsesDefaultUser checks that a context with no
// caller identity reads and writes as types.DefaultUserID, the same owner
// SQLite sessions use, so a local no-auth deployment keeps working.
func TestCheckpointStore_NoIdentityUsesDefaultUser(t *testing.T) {
	db := migratedDB(t)
	store := NewCheckpointStore(db, nil)

	if err := store.SaveCheckpoint(context.Background(), &loomv1.WorkflowCheckpoint{WorkflowId: "wf-default"}); err != nil {
		t.Fatalf("SaveCheckpoint: %v", err)
	}
	got, err := store.LoadCheckpoint(types.ContextWithUserID(context.Background(), types.DefaultUserID), "wf-default")
	if err != nil {
		t.Fatalf("LoadCheckpoint: %v", err)
	}
	if got == nil {
		t.Fatal("LoadCheckpoint as DefaultUserID: got nil, want the checkpoint saved without an identity")
	}
}

func TestCheckpointStore_Delete(t *testing.T) {
	db := migratedDB(t)
	store := NewCheckpointStore(db, nil)
	ctx := context.Background()

	if err := store.SaveCheckpoint(ctx, &loomv1.WorkflowCheckpoint{WorkflowId: "wf-delete"}); err != nil {
		t.Fatalf("SaveCheckpoint: %v", err)
	}
	if err := store.DeleteCheckpoint(ctx, "wf-delete"); err != nil {
		t.Fatalf("DeleteCheckpoint: %v", err)
	}
	got, err := store.LoadCheckpoint(ctx, "wf-delete")
	if err != nil {
		t.Fatalf("LoadCheckpoint after delete: %v", err)
	}
	if got != nil {
		t.Fatalf("LoadCheckpoint after delete: got %+v, want nil", got)
	}

	// A retried delete, or a delete of an ID that was never saved, is not an error.
	if err := store.DeleteCheckpoint(ctx, "wf-delete"); err != nil {
		t.Fatalf("DeleteCheckpoint (already gone): %v", err)
	}
}

// TestCheckpointStore_DeleteIsTenantScoped checks that one tenant deleting a
// workflow ID leaves another tenant's checkpoint under the same ID alone.
func TestCheckpointStore_DeleteIsTenantScoped(t *testing.T) {
	db := migratedDB(t)
	store := NewCheckpointStore(db, nil)
	ctxA := types.ContextWithUserID(context.Background(), "user-a")
	ctxB := types.ContextWithUserID(context.Background(), "user-b")

	for _, ctx := range []context.Context{ctxA, ctxB} {
		if err := store.SaveCheckpoint(ctx, &loomv1.WorkflowCheckpoint{WorkflowId: "shared-id"}); err != nil {
			t.Fatalf("SaveCheckpoint: %v", err)
		}
	}
	if err := store.DeleteCheckpoint(ctxA, "shared-id"); err != nil {
		t.Fatalf("DeleteCheckpoint(A): %v", err)
	}

	if got, err := store.LoadCheckpoint(ctxA, "shared-id"); err != nil || got != nil {
		t.Fatalf("LoadCheckpoint(A) after A's delete: got (%+v, %v), want (nil, nil)", got, err)
	}
	if got, err := store.LoadCheckpoint(ctxB, "shared-id"); err != nil || got == nil {
		t.Fatalf("LoadCheckpoint(B) after A's delete: got (%+v, %v), want B's checkpoint", got, err)
	}
}

// TestCheckpointStore_RejectsEmptyWorkflowID checks that a checkpoint with no
// workflow ID is refused instead of stored under a key nothing can look up.
func TestCheckpointStore_RejectsEmptyWorkflowID(t *testing.T) {
	db := migratedDB(t)
	store := NewCheckpointStore(db, nil)
	ctx := context.Background()

	if err := store.SaveCheckpoint(ctx, &loomv1.WorkflowCheckpoint{}); !errors.Is(err, checkpoint.ErrWorkflowIDRequired) {
		t.Fatalf("SaveCheckpoint(empty ID): got %v, want ErrWorkflowIDRequired", err)
	}
	if err := store.SaveCheckpoint(ctx, nil); !errors.Is(err, checkpoint.ErrWorkflowIDRequired) {
		t.Fatalf("SaveCheckpoint(nil): got %v, want ErrWorkflowIDRequired", err)
	}
	if _, err := store.LoadCheckpoint(ctx, ""); !errors.Is(err, checkpoint.ErrWorkflowIDRequired) {
		t.Fatalf("LoadCheckpoint(empty ID): got %v, want ErrWorkflowIDRequired", err)
	}
	if err := store.DeleteCheckpoint(ctx, ""); !errors.Is(err, checkpoint.ErrWorkflowIDRequired) {
		t.Fatalf("DeleteCheckpoint(empty ID): got %v, want ErrWorkflowIDRequired", err)
	}

	var rows int
	if err := db.QueryRow(`SELECT count(*) FROM workflow_checkpoints`).Scan(&rows); err != nil {
		t.Fatalf("count rows: %v", err)
	}
	if rows != 0 {
		t.Fatalf("workflow_checkpoints has %d rows after refused saves, want 0", rows)
	}
}

// claimHarness is a CheckpointStore on a fresh, migrated SQLite file that is
// opened with the settings the storage backend opens it with
// (backend.NewSQLiteBackend): WAL and a 5 s busy timeout on every pooled
// connection. The busy timeout is part of what is tested: a claim that finds
// the write lock taken must wait for it, and without the timeout it would
// fail at once with "database is locked".
func claimHarness(t *testing.T) checkpointtest.Harness {
	t.Helper()
	dsn := sqlitedriver.DSN(filepath.Join(t.TempDir(), "claims.db"), sqlitedriver.Options{BusyTimeoutMS: 5000, WAL: true, ForeignKeys: true})
	db, err := sql.Open("sqlite3", dsn)
	if err != nil {
		t.Fatalf("open the database: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	mig, err := NewMigrator(db, observability.NewNoOpTracer())
	if err != nil {
		t.Fatalf("NewMigrator: %v", err)
	}
	if err := mig.MigrateUp(context.Background()); err != nil {
		t.Fatalf("MigrateUp: %v", err)
	}
	return checkpointtest.Harness{
		Store: NewCheckpointStore(db, nil),
		Tenant: func(name string) context.Context {
			return types.ContextWithUserID(context.Background(), name)
		},
	}
}

// TestCheckpointStore_Claim runs the tables of checkpoint.CheckpointClaimer
// that every store runs: a claim on the expected record; the three refusals;
// a claim whose end has passed; a claim with no end; a take-over; a release
// by the claimant and by another.
func TestCheckpointStore_Claim(t *testing.T) {
	checkpointtest.RunClaimSuite(t, claimHarness)
}

// TestCheckpointStore_ClaimIsTenantScoped: SQLite has no row-level security,
// so the store's own user_id predicate is what keeps one tenant's claim and
// release off another tenant's record under the same workflow ID.
func TestCheckpointStore_ClaimIsTenantScoped(t *testing.T) {
	checkpointtest.RunClaimTenancy(t, claimHarness(t))
}

// raceClaimants is how many goroutines claim one record at once in
// TestCheckpointStore_ClaimsAtOnce.
const raceClaimants = 16

// TestCheckpointStore_ClaimsAtOnce: sixteen goroutines claim one record at
// the same moment, each on its own connection, twenty-five times over.
// Exactly one is granted each time, and the others are refused with the
// winner's claim; none fails on the lock.
//
// The pool keeps sixteen connections open before the first round. Opening a
// connection takes longer than a claim, so with a cold pool the claims run
// one after the other, and the test would pass whatever the transaction did.
func TestCheckpointStore_ClaimsAtOnce(t *testing.T) {
	h := claimHarness(t)
	db := h.Store.(*CheckpointStore).db
	db.SetMaxIdleConns(raceClaimants)
	warm := make([]*sql.Conn, raceClaimants)
	for i := range warm {
		conn, err := db.Conn(context.Background())
		if err != nil {
			t.Fatalf("open connection %d: %v", i, err)
		}
		warm[i] = conn
	}
	for _, conn := range warm {
		_ = conn.Close()
	}
	checkpointtest.RunClaimRace(t, h, raceClaimants, 25)
}

// A claim must wait while another transaction on the record is open, and
// must then read what that transaction wrote. The first transaction here is
// held open after its read (it is the store's own updateStored, with a
// decision that waits). A second claim that could read the record in that
// time would find no claim on it and be granted, and so would the first:
// two claimants for one run.
//
// The test passes only when the second claim is still waiting 300 ms after
// the first transaction read the record, and is refused with the first
// one's claim once that transaction commits.
func TestCheckpointStore_ClaimWaitsForTheWriteLock(t *testing.T) {
	h := claimHarness(t)
	store := h.Store.(*CheckpointStore)
	ctx := h.Tenant("alice")
	rec := &loomv1.WorkflowCheckpoint{WorkflowId: "wf-lock", CreatedAtMs: 1_700_000_000_000}
	if err := store.SaveCheckpoint(ctx, rec); err != nil {
		t.Fatalf("SaveCheckpoint: %v", err)
	}
	first := &loomv1.ResumeClaim{Claimant: "host a, process 1", ClaimedAtMs: 1_700_000_010_000}
	second := &loomv1.ResumeClaim{Claimant: "host b, process 2", ClaimedAtMs: 1_700_000_010_000}

	hasRead, mayWrite := make(chan struct{}), make(chan struct{})
	firstDone := make(chan error, 1)
	go func() {
		_, err := store.updateStored(ctx, "wf-lock", func(stored *loomv1.WorkflowCheckpoint) (*loomv1.WorkflowCheckpoint, error) {
			close(hasRead)
			<-mayWrite
			return checkpoint.ApplyClaim(stored, checkpoint.ClaimRequest{Expected: rec, Claim: first})
		})
		firstDone <- err
	}()
	<-hasRead

	type result struct {
		claimed bool
		err     error
	}
	secondDone := make(chan result, 1)
	go func() {
		claimed, err := store.ClaimCheckpoint(ctx, checkpoint.ClaimRequest{Expected: rec, Claim: second})
		secondDone <- result{claimed, err}
	}()
	select {
	case got := <-secondDone:
		close(mayWrite)
		<-firstDone
		t.Fatalf("the second claim returned (%v, %v) while the first transaction was open: it did not wait for the write lock", got.claimed, got.err)
	case <-time.After(300 * time.Millisecond):
	}

	close(mayWrite)
	if err := <-firstDone; err != nil {
		t.Fatalf("the first transaction: %v", err)
	}
	got := <-secondDone
	var refused *checkpoint.ClaimRefusedError
	if got.claimed || !errors.As(got.err, &refused) || !errors.Is(got.err, checkpoint.ErrClaimHeld) {
		t.Fatalf("the second claim: got (%v, %v), want a refusal because a claim holds", got.claimed, got.err)
	}
	if refused.Holder.GetClaimant() != first.GetClaimant() {
		t.Fatalf("the refusal names %q, want the first claimant %q", refused.Holder.GetClaimant(), first.GetClaimant())
	}
}

// A claim's transaction that fails must leave no lock and no open
// transaction behind: the next call on the store works. The record here
// cannot be read (its bytes are not a checkpoint), which fails the claim
// after the write lock was taken.
func TestCheckpointStore_ClaimThatFailsLeavesNoLock(t *testing.T) {
	h := claimHarness(t)
	store := h.Store.(*CheckpointStore)
	ctx := h.Tenant("alice")
	if _, err := store.db.ExecContext(ctx,
		`INSERT INTO workflow_checkpoints (user_id, workflow_id, checkpoint_version, checkpoint_proto) VALUES (?, ?, 1, ?)`,
		"alice", "wf-broken", []byte{0xff, 0xff, 0xff}); err != nil {
		t.Fatalf("insert a record that is not a checkpoint: %v", err)
	}
	claim := &loomv1.ResumeClaim{Claimant: "host a, process 1", ClaimedAtMs: 1_700_000_010_000}

	claimed, err := store.ClaimCheckpoint(ctx, checkpoint.ClaimRequest{Expected: &loomv1.WorkflowCheckpoint{WorkflowId: "wf-broken"}, Claim: claim})
	if err == nil || claimed {
		t.Fatalf("ClaimCheckpoint of an unreadable record: got (%v, %v), want an error and no claim", claimed, err)
	}
	var refused *checkpoint.ClaimRefusedError
	if errors.As(err, &refused) {
		t.Fatalf("an unreadable record is the store's failure, not a refusal: %v", err)
	}

	// The store has one write lock. Had the failed transaction kept it, this
	// save would wait for the busy timeout and fail.
	good := &loomv1.WorkflowCheckpoint{WorkflowId: "wf-good", CreatedAtMs: 1_700_000_000_000}
	if err := store.SaveCheckpoint(ctx, good); err != nil {
		t.Fatalf("SaveCheckpoint after a failed claim: %v", err)
	}
	claimed, err = store.ClaimCheckpoint(ctx, checkpoint.ClaimRequest{Expected: good, Claim: claim})
	if err != nil || !claimed {
		t.Fatalf("ClaimCheckpoint after a failed claim: got (%v, %v), want (true, nil)", claimed, err)
	}
}

// A claim made with a context that is already done changes nothing and
// leaves the store usable.
func TestCheckpointStore_ClaimWithADoneContext(t *testing.T) {
	h := claimHarness(t)
	store := h.Store.(*CheckpointStore)
	ctx := h.Tenant("alice")
	rec := &loomv1.WorkflowCheckpoint{WorkflowId: "wf-done", CreatedAtMs: 1_700_000_000_000}
	if err := store.SaveCheckpoint(ctx, rec); err != nil {
		t.Fatalf("SaveCheckpoint: %v", err)
	}
	claim := &loomv1.ResumeClaim{Claimant: "host a, process 1", ClaimedAtMs: 1_700_000_010_000}

	done, cancel := context.WithCancel(ctx)
	cancel()
	claimed, err := store.ClaimCheckpoint(done, checkpoint.ClaimRequest{Expected: rec, Claim: claim})
	if err == nil || claimed {
		t.Fatalf("ClaimCheckpoint with a done context: got (%v, %v), want an error and no claim", claimed, err)
	}
	got, err := store.LoadCheckpoint(ctx, "wf-done")
	if err != nil {
		t.Fatalf("LoadCheckpoint: %v", err)
	}
	if got.GetResumeClaim() != nil {
		t.Fatalf("the record carries a claim after a claim that failed: %v", got.GetResumeClaim())
	}
	claimed, err = store.ClaimCheckpoint(ctx, checkpoint.ClaimRequest{Expected: rec, Claim: claim})
	if err != nil || !claimed {
		t.Fatalf("ClaimCheckpoint after the failed one: got (%v, %v), want (true, nil)", claimed, err)
	}
}

// A transaction that fails after its caller's context has ended must still
// be rolled back: it leaves no claim and no lock behind. The context here is
// cancelled after the record was read under the write lock, and the
// decision then fails. (The decision fails by itself, and not by a write
// under the cancelled context, because the driver may still run a statement
// whose context is already done.)
func TestCheckpointStore_ClaimThatFailsAfterItsContextEnded(t *testing.T) {
	h := claimHarness(t)
	store := h.Store.(*CheckpointStore)
	ctx := h.Tenant("alice")
	rec := &loomv1.WorkflowCheckpoint{WorkflowId: "wf-cancel", CreatedAtMs: 1_700_000_000_000}
	if err := store.SaveCheckpoint(ctx, rec); err != nil {
		t.Fatalf("SaveCheckpoint: %v", err)
	}
	claim := &loomv1.ResumeClaim{Claimant: "host a, process 1", ClaimedAtMs: 1_700_000_010_000}

	cancelled, cancel := context.WithCancel(ctx)
	defer cancel()
	errDecision := errors.New("the decision failed")
	written, err := store.updateStored(cancelled, "wf-cancel", func(*loomv1.WorkflowCheckpoint) (*loomv1.WorkflowCheckpoint, error) {
		cancel()
		return nil, errDecision
	})
	if !errors.Is(err, errDecision) || written {
		t.Fatalf("updateStored whose decision fails: got (%v, %v), want the decision's error and nothing written", written, err)
	}

	// Had the failed transaction kept the write lock, this claim would wait
	// for the busy timeout (5 s) and fail.
	began := time.Now()
	claimed, err := store.ClaimCheckpoint(ctx, checkpoint.ClaimRequest{Expected: rec, Claim: claim})
	if err != nil || !claimed {
		t.Fatalf("ClaimCheckpoint after the failed transaction: got (%v, %v), want (true, nil)", claimed, err)
	}
	if waited := time.Since(began); waited > 2*time.Second {
		t.Fatalf("the next claim waited %s: the failed transaction kept the write lock for a time", waited)
	}
}
