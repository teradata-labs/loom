// Copyright 2026 Teradata
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

// Package checkpointtest holds the tests of checkpoint.CheckpointClaimer that
// every store must pass. The stores of this repository (SQLite, PostgreSQL)
// and the in-memory store of pkg/checkpoint's own tests run the same tables,
// so one claim means the same thing on each of them. Only test files import
// this package.
package checkpointtest

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/checkpoint"
)

// Harness is one store under test.
type Harness struct {
	// Store is the store. It must also implement
	// checkpoint.CheckpointClaimer.
	Store checkpoint.CheckpointStore

	// Tenant returns a context under which the store's calls are made as
	// one tenant. Two names are two tenants, and one name is one tenant for
	// the life of the harness. No other test uses these tenants.
	Tenant func(name string) context.Context
}

// workflowID is the workflow ID every record of these tests is stored under.
// A harness gives each test its own tenants, so one ID is enough, and one ID
// under two tenants is what the tenancy test needs.
const workflowID = "claim-suite"

// The times of the tables, in Unix milliseconds. parkedAt is when the record
// under test was created; claimAt is when a new claim is made.
const (
	parkedAt int64 = 1_700_000_000_000
	claimAt  int64 = parkedAt + 10_000
)

// record is a state machine's checkpoint as a claim reads it: its workflow
// ID, its walk and when it was created. The state path and the second
// variable are there to show that a claim leaves the rest of a record as it
// was.
func record(walk string, createdAtMs int64) *loomv1.WorkflowCheckpoint {
	ckpt := &loomv1.WorkflowCheckpoint{
		CheckpointVersion: 1,
		WorkflowId:        workflowID,
		PatternType:       "state_machine",
		StatePath:         []string{"WRITE"},
		SuspendReason:     loomv1.SuspendReason_SUSPEND_REASON_GATE,
		CreatedAtMs:       createdAtMs,
		Vars:              map[string]string{"note": "kept"},
	}
	if walk != "" {
		ckpt.Vars[checkpoint.WalkVar] = walk
	}
	return ckpt
}

// finished is the note that the run of a record finished.
func finished(walk string, createdAtMs int64) *loomv1.WorkflowCheckpoint {
	ckpt := record(walk, createdAtMs)
	ckpt.StatePath, ckpt.SuspendReason = nil, loomv1.SuspendReason_SUSPEND_REASON_UNSPECIFIED
	ckpt.RunFinishedAtMs = createdAtMs + 5_000
	return ckpt
}

// claimOf is a claim. endMs 0 is a claim with no end.
func claimOf(claimant string, atMs, endMs int64) *loomv1.ResumeClaim {
	return &loomv1.ResumeClaim{Claimant: claimant, ClaimedAtMs: atMs, ExpiresAtMs: endMs}
}

// claimed is ckpt as a store holds it once claim is on it.
func claimed(ckpt *loomv1.WorkflowCheckpoint, claim *loomv1.ResumeClaim) *loomv1.WorkflowCheckpoint {
	out := proto.Clone(ckpt).(*loomv1.WorkflowCheckpoint)
	out.ResumeClaim = claim
	return out
}

// claimerOf is the store of h as a CheckpointClaimer.
func claimerOf(t *testing.T, h Harness) checkpoint.CheckpointClaimer {
	t.Helper()
	claimer, ok := h.Store.(checkpoint.CheckpointClaimer)
	require.True(t, ok, "the store under test must implement checkpoint.CheckpointClaimer")
	return claimer
}

// requireStored checks that the tenant of ctx holds exactly want under the
// workflow ID of these tests; a nil want means no record.
func requireStored(t *testing.T, ctx context.Context, h Harness, want *loomv1.WorkflowCheckpoint, why string) {
	t.Helper()
	got, err := h.Store.LoadCheckpoint(ctx, workflowID)
	require.NoError(t, err, "load the stored record")
	if want == nil {
		require.Nil(t, got, "%s: no record must be stored", why)
		return
	}
	require.NotNil(t, got, "%s: a record must be stored", why)
	require.True(t, proto.Equal(want, got), "%s:\nwant %v\ngot  %v", why, want, got)
}

// RunClaimSuite runs the table of ClaimCheckpoint and the table of
// ReleaseClaim against a store. newHarness is called once for each row, so a
// row never sees the record of another.
func RunClaimSuite(t *testing.T, newHarness func(t *testing.T) Harness) {
	t.Helper()
	t.Run("claim", func(t *testing.T) { runClaimTable(t, newHarness) })
	t.Run("release", func(t *testing.T) { runReleaseTable(t, newHarness) })
	t.Run("a request that cannot be compared is refused before the store is read", func(t *testing.T) {
		h := newHarness(t)
		ctx, claimer := h.Tenant("alice"), claimerOf(t, h)
		require.NoError(t, h.Store.SaveCheckpoint(ctx, record("w1", parkedAt)), "store the record")
		mine := claimOf("host a, process 1", claimAt, claimAt+60_000)

		for name, req := range map[string]checkpoint.ClaimRequest{
			"no expected checkpoint": {Claim: mine},
			"no workflow ID":         {Expected: &loomv1.WorkflowCheckpoint{CreatedAtMs: parkedAt}, Claim: mine},
		} {
			ok, err := claimer.ClaimCheckpoint(ctx, req)
			require.ErrorIs(t, err, checkpoint.ErrWorkflowIDRequired, "%s", name)
			assert.False(t, ok, "%s: nothing is claimed", name)
		}
		for name, bad := range map[string]*loomv1.ResumeClaim{
			"no claim":                  nil,
			"no claimant":               claimOf("", claimAt, 0),
			"no claim time":             claimOf("host a, process 1", 0, 0),
			"an end before the claim":   claimOf("host a, process 1", claimAt, claimAt-1),
			"an end, and no claim time": claimOf("host a, process 1", 0, claimAt),
		} {
			ok, err := claimer.ClaimCheckpoint(ctx, checkpoint.ClaimRequest{Expected: record("w1", parkedAt), Claim: bad})
			require.ErrorIs(t, err, checkpoint.ErrClaimRequired, "claim: %s", name)
			assert.False(t, ok, "claim: %s: nothing is claimed", name)
			ok, err = claimer.ReleaseClaim(ctx, workflowID, bad)
			require.ErrorIs(t, err, checkpoint.ErrClaimRequired, "release: %s", name)
			assert.False(t, ok, "release: %s: nothing is released", name)
		}
		ok, err := claimer.ReleaseClaim(ctx, "", mine)
		require.ErrorIs(t, err, checkpoint.ErrWorkflowIDRequired, "a release with no workflow ID")
		assert.False(t, ok, "a release with no workflow ID releases nothing")
		requireStored(t, ctx, h, record("w1", parkedAt), "a refused request must not change the record")
	})
}

// runClaimTable has one row for each case of ClaimCheckpoint's contract.
func runClaimTable(t *testing.T, newHarness func(t *testing.T) Harness) {
	t.Helper()
	mine := claimOf("host a, process 1", claimAt, claimAt+60_000)
	holding := claimOf("host b, process 2", parkedAt+1_000, claimAt+1)
	ended := claimOf("host b, process 2", parkedAt+1_000, claimAt-1)
	endsNow := claimOf("host b, process 2", parkedAt+1_000, claimAt)
	noEnd := claimOf("host b, process 2", parkedAt+1_000, 0)

	tests := []struct {
		name     string
		stored   *loomv1.WorkflowCheckpoint // nil stores nothing
		expected *loomv1.WorkflowCheckpoint
		claim    *loomv1.ResumeClaim
		takeOver bool
		// wantClaimed: the claim is written. wantReason: the refusal, nil
		// for none. wantHolder: the claim a refusal names.
		wantClaimed bool
		wantReason  error
		wantHolder  *loomv1.ResumeClaim
	}{
		{name: "the expected record is claimed", stored: record("w1", parkedAt), expected: record("w1", parkedAt), claim: mine,
			wantClaimed: true},
		{name: "a claim with no end is written as one", stored: record("w1", parkedAt), expected: record("w1", parkedAt),
			claim: claimOf("host a, process 1", claimAt, 0), wantClaimed: true},
		{name: "no walk id on the expected checkpoint: the workflow ID alone says it is the run", stored: record("w1", parkedAt),
			expected: record("", parkedAt), claim: mine, wantClaimed: true},
		{name: "nothing is stored", expected: record("w1", parkedAt), claim: mine},
		{name: "the stored record is of another run with the same workflow ID", stored: record("w2", parkedAt),
			expected: record("w1", parkedAt), claim: mine},
		{name: "another run with the same workflow ID finished", stored: finished("w2", parkedAt),
			expected: record("w1", parkedAt), claim: mine},
		{name: "the stored checkpoint of the run is older (the expected one was not stored)", stored: record("w1", parkedAt-1),
			expected: record("w1", parkedAt), claim: mine},
		{name: "an older stored checkpoint is not claimed, with a claim that holds on it or without",
			stored: claimed(record("w1", parkedAt-1), noEnd), expected: record("w1", parkedAt), claim: mine},
		{name: "the run finished", stored: finished("w1", parkedAt), expected: record("w1", parkedAt), claim: mine,
			wantReason: checkpoint.ErrRunFinished},
		{name: "the run finished, and a take-over does not change that", stored: finished("w1", parkedAt), expected: record("w1", parkedAt),
			claim: mine, takeOver: true, wantReason: checkpoint.ErrRunFinished},
		{name: "a newer checkpoint of the run is stored", stored: record("w1", parkedAt+1), expected: record("w1", parkedAt), claim: mine,
			wantReason: checkpoint.ErrNewerCheckpoint},
		{name: "a newer checkpoint is stored, and a take-over does not change that", stored: record("w1", parkedAt+1),
			expected: record("w1", parkedAt), claim: mine, takeOver: true, wantReason: checkpoint.ErrNewerCheckpoint},
		{name: "a claim that still holds", stored: claimed(record("w1", parkedAt), holding), expected: record("w1", parkedAt), claim: mine,
			wantReason: checkpoint.ErrClaimHeld, wantHolder: holding},
		{name: "a claim with no end holds", stored: claimed(record("w1", parkedAt), noEnd), expected: record("w1", parkedAt),
			claim: claimOf("host a, process 1", claimAt+1_000_000_000, 0), wantReason: checkpoint.ErrClaimHeld, wantHolder: noEnd},
		{name: "a claim whose end has passed forbids nothing", stored: claimed(record("w1", parkedAt), ended), expected: record("w1", parkedAt),
			claim: mine, wantClaimed: true},
		{name: "a claim ends at its end, not after it", stored: claimed(record("w1", parkedAt), endsNow), expected: record("w1", parkedAt),
			claim: mine, wantClaimed: true},
		{name: "a take-over replaces a claim that still holds", stored: claimed(record("w1", parkedAt), holding), expected: record("w1", parkedAt),
			claim: mine, takeOver: true, wantClaimed: true},
		{name: "a take-over replaces a claim with no end", stored: claimed(record("w1", parkedAt), noEnd), expected: record("w1", parkedAt),
			claim: mine, takeOver: true, wantClaimed: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(t)
			ctx, claimer := h.Tenant("alice"), claimerOf(t, h)
			if tt.stored != nil {
				require.NoError(t, h.Store.SaveCheckpoint(ctx, tt.stored), "store the record")
			}
			expectedBefore := proto.Clone(tt.expected)

			ok, err := claimer.ClaimCheckpoint(ctx, checkpoint.ClaimRequest{Expected: tt.expected, Claim: tt.claim, TakeOver: tt.takeOver})

			assert.True(t, proto.Equal(expectedBefore, tt.expected), "the caller's checkpoint must not be changed")
			if tt.wantClaimed {
				require.NoError(t, err, "the claim must be granted")
				require.True(t, ok, "the claim must be reported as written")
				requireStored(t, ctx, h, claimed(tt.stored, tt.claim), "the record must carry the new claim and be unchanged otherwise")
				return
			}
			assert.False(t, ok, "nothing may be reported as claimed")
			requireStored(t, ctx, h, tt.stored, "a claim that was not granted must not change the record")
			if tt.wantReason == nil {
				require.NoError(t, err, "a record that is not the expected one and forbids nothing is not an error")
				return
			}
			require.ErrorIs(t, err, tt.wantReason, "the refusal must name its reason")
			var refused *checkpoint.ClaimRefusedError
			require.ErrorAs(t, err, &refused, "a refusal is a *ClaimRefusedError")
			assert.Equal(t, tt.stored.GetCreatedAtMs(), refused.StoredCreatedAtMs, "the refusal says when the stored record was created")
			assert.Equal(t, tt.stored.GetRunFinishedAtMs(), refused.RunFinishedAtMs, "the refusal says when the run finished, if it did")
			assert.True(t, proto.Equal(tt.wantHolder, refused.Holder), "the refusal names who holds the run:\nwant %v\ngot  %v", tt.wantHolder, refused.Holder)
		})
	}
}

// runReleaseTable has one row for each case of ReleaseClaim's contract.
func runReleaseTable(t *testing.T, newHarness func(t *testing.T) Harness) {
	t.Helper()
	mine := claimOf("host a, process 1", claimAt, claimAt+60_000)
	tests := []struct {
		name    string
		stored  *loomv1.WorkflowCheckpoint // nil stores nothing
		release *loomv1.ResumeClaim
		want    bool
	}{
		{name: "the claimant releases its claim", stored: claimed(record("w1", parkedAt), mine), release: mine, want: true},
		{name: "a claim with no end is released", stored: claimed(record("w1", parkedAt), claimOf("host a, process 1", claimAt, 0)),
			release: claimOf("host a, process 1", claimAt, 0), want: true},
		{name: "another claimant releases nothing", stored: claimed(record("w1", parkedAt), mine),
			release: claimOf("host b, process 2", claimAt, claimAt+60_000)},
		{name: "the same claimant text with another claim time releases nothing", stored: claimed(record("w1", parkedAt), mine),
			release: claimOf("host a, process 1", claimAt+1, claimAt+60_000)},
		{name: "the same claimant text with another end releases nothing", stored: claimed(record("w1", parkedAt), mine),
			release: claimOf("host a, process 1", claimAt, claimAt+60_001)},
		{name: "a record with no claim", stored: record("w1", parkedAt), release: mine},
		{name: "the note that the run finished", stored: finished("w1", parkedAt), release: mine},
		{name: "nothing is stored", release: mine},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(t)
			ctx, claimer := h.Tenant("alice"), claimerOf(t, h)
			if tt.stored != nil {
				require.NoError(t, h.Store.SaveCheckpoint(ctx, tt.stored), "store the record")
			}

			released, err := claimer.ReleaseClaim(ctx, workflowID, tt.release)

			require.NoError(t, err, "a release is not an error, whether it removes a claim or not")
			assert.Equal(t, tt.want, released, "whether the claim was removed")
			want := tt.stored
			if tt.want {
				want = claimed(tt.stored, nil)
			}
			requireStored(t, ctx, h, want, "the record after the release")
		})
	}
}

// RunClaimTenancy checks that a claim and a release act on the caller's own
// record only: two tenants keep one workflow ID, and neither can claim,
// release or see the claim of the other's record.
func RunClaimTenancy(t *testing.T, h Harness) {
	t.Helper()
	alice, bob, claimer := h.Tenant("alice"), h.Tenant("bob"), claimerOf(t, h)
	rec := record("w1", parkedAt)
	alices := claimOf("host a, process 1", claimAt, 0)
	bobs := claimOf("host b, process 2", claimAt, 0)
	require.NoError(t, h.Store.SaveCheckpoint(alice, rec), "alice stores her record")

	ok, err := claimer.ClaimCheckpoint(bob, checkpoint.ClaimRequest{Expected: rec, Claim: bobs})
	require.NoError(t, err, "bob has no record under this workflow ID: nothing forbids, and nothing is claimed")
	assert.False(t, ok, "bob must not claim alice's record")
	requireStored(t, alice, h, rec, "bob's claim must not reach alice's record")
	requireStored(t, bob, h, nil, "bob's claim must not create a record")

	ok, err = claimer.ClaimCheckpoint(alice, checkpoint.ClaimRequest{Expected: rec, Claim: alices})
	require.NoError(t, err, "alice claims her own record")
	require.True(t, ok, "alice's claim is written")

	require.NoError(t, h.Store.SaveCheckpoint(bob, rec), "bob stores a record under the same workflow ID")
	ok, err = claimer.ClaimCheckpoint(bob, checkpoint.ClaimRequest{Expected: rec, Claim: bobs})
	require.NoError(t, err, "alice's claim must not forbid bob's claim on his own record")
	require.True(t, ok, "bob's claim on his own record is written")
	requireStored(t, alice, h, claimed(rec, alices), "alice's record keeps alice's claim")
	requireStored(t, bob, h, claimed(rec, bobs), "bob's record carries bob's claim")

	// A release with the very claim alice holds, made as bob, finds bob's
	// record, which carries another claim.
	released, err := claimer.ReleaseClaim(bob, workflowID, alices)
	require.NoError(t, err, "bob's release of a claim he does not hold is not an error")
	assert.False(t, released, "bob must not release alice's claim")
	requireStored(t, alice, h, claimed(rec, alices), "alice's claim must still be there")

	released, err = claimer.ReleaseClaim(alice, workflowID, alices)
	require.NoError(t, err, "alice releases her claim")
	assert.True(t, released, "alice's claim is removed")
	requireStored(t, alice, h, rec, "alice's record has no claim")
	requireStored(t, bob, h, claimed(rec, bobs), "alice's release must not reach bob's record")
}

// RunClaimRace has claimants goroutines claim one record at the same moment,
// rounds times, each round on a record of its own. In every round exactly one
// claim must be granted; every other must be refused with ErrClaimHeld and
// must name the winner; and the record must carry the winner's claim. No
// call may fail for another reason: a store that makes a claimant wait for
// the lock must make it wait, not fail.
func RunClaimRace(t *testing.T, h Harness, claimants, rounds int) {
	t.Helper()
	claimer := claimerOf(t, h)
	for round := range rounds {
		ctx, cancel := context.WithTimeout(h.Tenant(fmt.Sprintf("racer-%d", round)), time.Minute)
		rec := record("w1", parkedAt)
		require.NoError(t, h.Store.SaveCheckpoint(ctx, rec), "round %d: store the record", round)

		type outcome struct {
			claim   *loomv1.ResumeClaim
			claimed bool
			err     error
		}
		outcomes := make([]outcome, claimants)
		start := make(chan struct{})
		var wg sync.WaitGroup
		for i := range outcomes {
			outcomes[i].claim = claimOf(fmt.Sprintf("host a, process %d", i+1), claimAt, claimAt+60_000)
			wg.Add(1)
			go func(o *outcome) {
				defer wg.Done()
				<-start
				o.claimed, o.err = claimer.ClaimCheckpoint(ctx, checkpoint.ClaimRequest{Expected: rec, Claim: o.claim})
			}(&outcomes[i])
		}
		close(start)
		wg.Wait()

		var winner *loomv1.ResumeClaim
		winners := 0
		for _, o := range outcomes {
			if o.claimed {
				winners++
				winner = o.claim
			}
		}
		require.Equal(t, 1, winners, "round %d: exactly one of %d claims of one record made at once must be granted", round, claimants)
		for _, o := range outcomes {
			if o.claimed {
				require.NoError(t, o.err, "round %d: %s: a granted claim has no error", round, o.claim.GetClaimant())
				continue
			}
			var refused *checkpoint.ClaimRefusedError
			require.ErrorAs(t, o.err, &refused, "round %d: %s: a claim that lost must be refused, and must not fail for another reason", round, o.claim.GetClaimant())
			assert.True(t, errors.Is(o.err, checkpoint.ErrClaimHeld), "round %d: %s: the refusal is that a claim holds, got %v", round, o.claim.GetClaimant(), o.err)
			assert.True(t, proto.Equal(winner, refused.Holder), "round %d: %s: the refusal names the winner:\nwant %v\ngot  %v", round, o.claim.GetClaimant(), winner, refused.Holder)
		}
		requireStored(t, ctx, h, claimed(rec, winner), fmt.Sprintf("round %d: the record carries the winner's claim", round))
		cancel()
	}
}
