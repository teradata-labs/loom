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
package postgres

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/internal/checkpointtest"
	"github.com/teradata-labs/loom/pkg/checkpoint"
	"github.com/teradata-labs/loom/pkg/observability"
)

// This mirrors the guard in human_request_store_test.go's
// testHumanRequestStore: these tests run in the ORDINARY gate (no build
// tag); CI provides a postgres service and sets TEST_POSTGRES_URL, a local
// run without one skips.

func testCheckpointStore(t *testing.T) (*CheckpointStore, context.Context, string) {
	t.Helper()
	pool := migratedAdminPool(t)
	store := NewCheckpointStore(pool, observability.NewNoOpTracer())
	userID := hrUniqueID("ckpt-user")
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), "DELETE FROM workflow_checkpoints WHERE user_id = $1", userID)
	})
	return store, ContextWithUserID(context.Background(), userID), userID
}

func TestCheckpointStore_SaveAndLoad(t *testing.T) {
	store, ctx, _ := testCheckpointStore(t)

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
	if got == nil {
		t.Fatal("LoadCheckpoint: got nil, want the saved checkpoint")
	}
	if got.WorkflowId != "wf-checkpoint-test" || got.NextStageIndex != 3 {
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
	store, ctx, _ := testCheckpointStore(t)

	got, err := store.LoadCheckpoint(ctx, "does-not-exist")
	if err != nil {
		t.Fatalf("LoadCheckpoint: got error %v, want nil", err)
	}
	if got != nil {
		t.Fatalf("LoadCheckpoint: got %+v, want nil", got)
	}
}

// TestCheckpointStore_TenantIsolation_RLSSubject runs the store as a role that
// row-level security applies to (see rlsSubjectPool). Two tenants use the same
// workflow ID, which is common because the ID is often set by hand in the
// workflow YAML: each must see only its own row, and one tenant's save must
// not touch the other's.
func TestCheckpointStore_TenantIsolation_RLSSubject(t *testing.T) {
	adminPool := migratedAdminPool(t)
	appPool := rlsSubjectPool(t, adminPool)
	store := NewCheckpointStore(appPool, observability.NewNoOpTracer())

	userA, userB := hrUniqueID("ckpt-a"), hrUniqueID("ckpt-b")
	t.Cleanup(func() {
		_, _ = adminPool.Exec(context.Background(),
			"DELETE FROM workflow_checkpoints WHERE user_id = ANY($1)", []string{userA, userB})
	})
	ctxA := ContextWithUserID(context.Background(), userA)
	ctxB := ContextWithUserID(context.Background(), userB)

	require.NoError(t, store.SaveCheckpoint(ctxA, &loomv1.WorkflowCheckpoint{WorkflowId: "shared-id", NextStageIndex: 1}))

	got, err := store.LoadCheckpoint(ctxB, "shared-id")
	require.NoError(t, err)
	require.Nil(t, got, "user B read user A's checkpoint")

	require.NoError(t, store.SaveCheckpoint(ctxB, &loomv1.WorkflowCheckpoint{WorkflowId: "shared-id", NextStageIndex: 2}),
		"user B's save of a workflow ID user A also uses must not collide with A's row")

	gotA, err := store.LoadCheckpoint(ctxA, "shared-id")
	require.NoError(t, err)
	require.NotNil(t, gotA)
	require.EqualValues(t, 1, gotA.NextStageIndex, "user B's save replaced user A's checkpoint")

	gotB, err := store.LoadCheckpoint(ctxB, "shared-id")
	require.NoError(t, err)
	require.NotNil(t, gotB)
	require.EqualValues(t, 2, gotB.NextStageIndex)

	// The policy, not only the store's WHERE clause, must hide A's row: an
	// unfiltered read as B sees exactly one row.
	var visible int
	require.NoError(t, execInTx(ctxB, appPool, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, "SELECT count(*) FROM workflow_checkpoints WHERE workflow_id = 'shared-id'").Scan(&visible)
	}))
	require.Equal(t, 1, visible, "row-level security let user B see another tenant's checkpoint")
}

func TestWorkflowCheckpoints_RLSForced(t *testing.T) {
	requireForcedRLS(t, migratedAdminPool(t), "workflow_checkpoints")
}

func TestCheckpointStore_Delete(t *testing.T) {
	store, ctx, _ := testCheckpointStore(t)

	require.NoError(t, store.SaveCheckpoint(ctx, &loomv1.WorkflowCheckpoint{WorkflowId: "wf-delete"}))
	require.NoError(t, store.DeleteCheckpoint(ctx, "wf-delete"))

	got, err := store.LoadCheckpoint(ctx, "wf-delete")
	require.NoError(t, err)
	require.Nil(t, got, "checkpoint still loadable after delete")

	require.NoError(t, store.DeleteCheckpoint(ctx, "wf-delete"),
		"deleting a checkpoint that is already gone must not be an error")
}

// TestCheckpointStore_DeleteIsTenantScoped_RLSSubject checks, as a role that
// row-level security applies to, that one tenant deleting a workflow ID leaves
// another tenant's checkpoint under the same ID alone.
func TestCheckpointStore_DeleteIsTenantScoped_RLSSubject(t *testing.T) {
	adminPool := migratedAdminPool(t)
	store := NewCheckpointStore(rlsSubjectPool(t, adminPool), observability.NewNoOpTracer())

	userA, userB := hrUniqueID("ckpt-a"), hrUniqueID("ckpt-b")
	t.Cleanup(func() {
		_, _ = adminPool.Exec(context.Background(),
			"DELETE FROM workflow_checkpoints WHERE user_id = ANY($1)", []string{userA, userB})
	})
	ctxA := ContextWithUserID(context.Background(), userA)
	ctxB := ContextWithUserID(context.Background(), userB)

	require.NoError(t, store.SaveCheckpoint(ctxA, &loomv1.WorkflowCheckpoint{WorkflowId: "shared-id", NextStageIndex: 1}))
	require.NoError(t, store.SaveCheckpoint(ctxB, &loomv1.WorkflowCheckpoint{WorkflowId: "shared-id", NextStageIndex: 2}))

	require.NoError(t, store.DeleteCheckpoint(ctxA, "shared-id"))

	gotA, err := store.LoadCheckpoint(ctxA, "shared-id")
	require.NoError(t, err)
	require.Nil(t, gotA, "user A's checkpoint survived A's delete")
	gotB, err := store.LoadCheckpoint(ctxB, "shared-id")
	require.NoError(t, err)
	require.NotNil(t, gotB, "user A's delete removed user B's checkpoint")
	require.EqualValues(t, 2, gotB.NextStageIndex)
}

// TestCheckpointStore_RejectsEmptyWorkflowID checks that a checkpoint with no
// workflow ID is refused instead of stored under a key nothing can look up.
func TestCheckpointStore_RejectsEmptyWorkflowID(t *testing.T) {
	store, ctx, _ := testCheckpointStore(t)

	require.ErrorIs(t, store.SaveCheckpoint(ctx, &loomv1.WorkflowCheckpoint{}), checkpoint.ErrWorkflowIDRequired)
	require.ErrorIs(t, store.SaveCheckpoint(ctx, nil), checkpoint.ErrWorkflowIDRequired)
	_, err := store.LoadCheckpoint(ctx, "")
	require.ErrorIs(t, err, checkpoint.ErrWorkflowIDRequired)
	require.ErrorIs(t, store.DeleteCheckpoint(ctx, ""), checkpoint.ErrWorkflowIDRequired)
}

// claimHarness is the store on pool, with tenants that no other test uses:
// each name gets a user ID of its own, and the rows of those users are
// deleted through adminPool when the test ends.
func claimHarness(t *testing.T, adminPool, pool *pgxpool.Pool) checkpointtest.Harness {
	t.Helper()
	var mu sync.Mutex
	users := map[string]string{}
	t.Cleanup(func() {
		mu.Lock()
		defer mu.Unlock()
		ids := make([]string, 0, len(users))
		for _, id := range users {
			ids = append(ids, id)
		}
		_, _ = adminPool.Exec(context.Background(), "DELETE FROM workflow_checkpoints WHERE user_id = ANY($1)", ids)
	})
	return checkpointtest.Harness{
		Store: NewCheckpointStore(pool, observability.NewNoOpTracer()),
		Tenant: func(name string) context.Context {
			mu.Lock()
			defer mu.Unlock()
			if users[name] == "" {
				users[name] = hrUniqueID("claim-" + name)
			}
			return ContextWithUserID(context.Background(), users[name])
		},
	}
}

// TestCheckpointStore_Claim runs the tables of checkpoint.CheckpointClaimer
// that every store runs: a claim on the expected record; the three refusals;
// a claim whose end has passed; a claim with no end; a take-over; a release
// by the claimant and by another.
func TestCheckpointStore_Claim(t *testing.T) {
	pool := migratedAdminPool(t)
	checkpointtest.RunClaimSuite(t, func(t *testing.T) checkpointtest.Harness { return claimHarness(t, pool, pool) })
}

// TestCheckpointStore_ClaimIsTenantScoped runs the store as the test
// database's own user. In CI and on a developer's Postgres that user is a
// superuser, which row-level security does not apply to: there, what keeps
// one tenant's claim and release off another tenant's record is the user_id
// predicate of the store's own statements.
func TestCheckpointStore_ClaimIsTenantScoped(t *testing.T) {
	pool := migratedAdminPool(t)
	checkpointtest.RunClaimTenancy(t, claimHarness(t, pool, pool))
}

// TestCheckpointStore_ClaimIsTenantScoped_RLSSubject runs the store as a role
// that row-level security applies to (see rlsSubjectPool): a claim and a
// release reach the caller's own record only, and the row lock of a claim
// (SELECT ... FOR UPDATE) is allowed to that role by the table's policy.
func TestCheckpointStore_ClaimIsTenantScoped_RLSSubject(t *testing.T) {
	adminPool := migratedAdminPool(t)
	checkpointtest.RunClaimTenancy(t, claimHarness(t, adminPool, rlsSubjectPool(t, adminPool)))
}

// TestCheckpointStore_ClaimsAtOnce: sixteen goroutines claim one record at
// the same moment, twenty-five times over. Exactly one is granted each time,
// and the others are refused with the winner's claim.
func TestCheckpointStore_ClaimsAtOnce(t *testing.T) {
	pool := migratedAdminPool(t)
	checkpointtest.RunClaimRace(t, claimHarness(t, pool, pool), 16, 25)
}

// A claim must wait while another transaction holds the row, and must then
// read what that transaction wrote. The first transaction here is held open
// after its read (it is the store's own updateStored, with a decision that
// waits). A second claim that could read the row in that time would find no
// claim on it and be granted, and so would the first: two claimants for one
// run.
//
// The test passes only when the second claim is still waiting 300 ms after
// the first transaction read the row, and is refused with the first one's
// claim once that transaction commits.
func TestCheckpointStore_ClaimWaitsForTheRowLock(t *testing.T) {
	pool := migratedAdminPool(t)
	h := claimHarness(t, pool, pool)
	store := h.Store.(*CheckpointStore)
	ctx := h.Tenant("alice")
	rec := &loomv1.WorkflowCheckpoint{WorkflowId: "wf-lock", CreatedAtMs: 1_700_000_000_000}
	require.NoError(t, store.SaveCheckpoint(ctx, rec), "store the record")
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
		t.Fatalf("the second claim returned (%v, %v) while the first transaction was open: it did not wait for the row lock", got.claimed, got.err)
	case <-time.After(300 * time.Millisecond):
	}

	close(mayWrite)
	require.NoError(t, <-firstDone, "the first transaction commits")
	got := <-secondDone
	require.False(t, got.claimed, "the second claim must not be granted")
	require.ErrorIs(t, got.err, checkpoint.ErrClaimHeld, "the second claim is refused because a claim holds")
	var refused *checkpoint.ClaimRefusedError
	require.ErrorAs(t, got.err, &refused, "the refusal is typed")
	require.Equal(t, first.GetClaimant(), refused.Holder.GetClaimant(), "the refusal names the first claimant")
}
