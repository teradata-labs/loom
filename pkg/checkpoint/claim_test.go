// Copyright 2026 Teradata
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package checkpoint_test

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/internal/checkpointtest"
	"github.com/teradata-labs/loom/pkg/checkpoint"
)

// tenantKey carries the tenant of a memStore call.
type tenantKey struct{}

// memStore is a CheckpointStore in memory that can claim. It is the smallest
// store that keeps the contract of CheckpointClaimer: one mutex is its
// transaction, and ApplyClaim and ApplyRelease are its whole rule. It keeps
// each record as bytes, as the real stores do, so no caller holds a pointer
// into it.
type memStore struct {
	mu      sync.Mutex
	records map[[2]string][]byte // (tenant, workflow ID)
}

func newMemStore() *memStore { return &memStore{records: map[[2]string][]byte{}} }

func memKey(ctx context.Context, workflowID string) [2]string {
	tenant, _ := ctx.Value(tenantKey{}).(string)
	return [2]string{tenant, workflowID}
}

// load reads a record. The caller holds mu.
func (m *memStore) load(key [2]string) (*loomv1.WorkflowCheckpoint, error) {
	raw, ok := m.records[key]
	if !ok {
		return nil, nil
	}
	ckpt := &loomv1.WorkflowCheckpoint{}
	return ckpt, proto.Unmarshal(raw, ckpt)
}

// save writes a record. The caller holds mu.
func (m *memStore) save(key [2]string, ckpt *loomv1.WorkflowCheckpoint) error {
	raw, err := proto.Marshal(ckpt)
	if err != nil {
		return err
	}
	m.records[key] = raw
	return nil
}

func (m *memStore) SaveCheckpoint(ctx context.Context, ckpt *loomv1.WorkflowCheckpoint) error {
	if ckpt.GetWorkflowId() == "" {
		return checkpoint.ErrWorkflowIDRequired
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.save(memKey(ctx, ckpt.GetWorkflowId()), ckpt)
}

func (m *memStore) LoadCheckpoint(ctx context.Context, workflowID string) (*loomv1.WorkflowCheckpoint, error) {
	if workflowID == "" {
		return nil, checkpoint.ErrWorkflowIDRequired
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.load(memKey(ctx, workflowID))
}

func (m *memStore) DeleteCheckpoint(ctx context.Context, workflowID string) error {
	if workflowID == "" {
		return checkpoint.ErrWorkflowIDRequired
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.records, memKey(ctx, workflowID))
	return nil
}

func (m *memStore) ClaimCheckpoint(ctx context.Context, req checkpoint.ClaimRequest) (bool, error) {
	if err := req.Validate(); err != nil {
		return false, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	key := memKey(ctx, req.Expected.GetWorkflowId())
	stored, err := m.load(key)
	if err != nil {
		return false, err
	}
	next, err := checkpoint.ApplyClaim(stored, req)
	if err != nil || next == nil {
		return false, err
	}
	return true, m.save(key, next)
}

func (m *memStore) ReleaseClaim(ctx context.Context, workflowID string, claim *loomv1.ResumeClaim) (bool, error) {
	if err := checkpoint.ValidateRelease(workflowID, claim); err != nil {
		return false, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	key := memKey(ctx, workflowID)
	stored, err := m.load(key)
	if err != nil {
		return false, err
	}
	next := checkpoint.ApplyRelease(stored, claim)
	if next == nil {
		return false, nil
	}
	return true, m.save(key, next)
}

var (
	_ checkpoint.CheckpointStore   = (*memStore)(nil)
	_ checkpoint.CheckpointClaimer = (*memStore)(nil)
)

func memHarness(*testing.T) checkpointtest.Harness {
	return checkpointtest.Harness{
		Store: newMemStore(),
		Tenant: func(name string) context.Context {
			return context.WithValue(context.Background(), tenantKey{}, name)
		},
	}
}

// The rule of a claim (ApplyClaim, ApplyRelease, ClaimRequest.Validate) is
// in this package, and the stores add none of their own. These three tests
// run the tables every store runs against a store that is nothing but that
// rule under one mutex.
func TestClaimRule_Tables(t *testing.T) {
	t.Parallel()
	checkpointtest.RunClaimSuite(t, memHarness)
}

func TestClaimRule_Tenancy(t *testing.T) {
	t.Parallel()
	checkpointtest.RunClaimTenancy(t, memHarness(t))
}

func TestClaimRule_ClaimsAtOnce(t *testing.T) {
	t.Parallel()
	checkpointtest.RunClaimRace(t, memHarness(t), 32, 50)
}

func TestClaimHolds(t *testing.T) {
	t.Parallel()
	const now int64 = 1_700_000_000_000
	tests := []struct {
		name  string
		claim *loomv1.ResumeClaim
		want  bool
	}{
		{name: "no claim", claim: nil},
		{name: "an end after now", claim: &loomv1.ResumeClaim{Claimant: "a", ClaimedAtMs: now - 10, ExpiresAtMs: now + 1}, want: true},
		{name: "an end at now", claim: &loomv1.ResumeClaim{Claimant: "a", ClaimedAtMs: now - 10, ExpiresAtMs: now}},
		{name: "an end before now", claim: &loomv1.ResumeClaim{Claimant: "a", ClaimedAtMs: now - 10, ExpiresAtMs: now - 1}},
		{name: "no end", claim: &loomv1.ResumeClaim{Claimant: "a", ClaimedAtMs: now - 10}, want: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, checkpoint.ClaimHolds(tt.claim, now), "whether the claim forbids a new one at that time")
		})
	}
}

func TestSameRunAndWalkID(t *testing.T) {
	t.Parallel()
	walk := func(id string) *loomv1.WorkflowCheckpoint {
		if id == "" {
			return &loomv1.WorkflowCheckpoint{WorkflowId: "wf"}
		}
		return &loomv1.WorkflowCheckpoint{WorkflowId: "wf", Vars: map[string]string{"__walk": id}}
	}
	assert.Equal(t, "w1", checkpoint.WalkID(walk("w1")), "the walk id is the variable __walk, as WorkflowCheckpoint.vars documents")
	assert.Empty(t, checkpoint.WalkID(walk("")), "a checkpoint with no walk has no walk id")
	assert.Empty(t, checkpoint.WalkID(nil), "a nil checkpoint has no walk id")

	assert.True(t, checkpoint.SameRun(walk("w1"), walk("w1")), "one walk id is one run")
	assert.False(t, checkpoint.SameRun(walk("w1"), walk("w2")), "two walk ids are two runs")
	assert.True(t, checkpoint.SameRun(walk(""), walk("w2")), "with no walk id on one side only the workflow ID can tell")
	assert.True(t, checkpoint.SameRun(walk("w1"), walk("")), "with no walk id on the other side only the workflow ID can tell")
}

// A refusal names its reason for errors.Is, and says who holds the run in
// its text: the caller that only logs the error still tells a person.
func TestClaimRefusedError(t *testing.T) {
	t.Parallel()
	stored := &loomv1.WorkflowCheckpoint{
		WorkflowId:  "wf",
		CreatedAtMs: 1_700_000_000_000,
		ResumeClaim: &loomv1.ResumeClaim{Claimant: "host b, process 2", ClaimedAtMs: 1_700_000_001_000, ExpiresAtMs: 1_700_000_061_000},
	}
	req := checkpoint.ClaimRequest{
		Expected: &loomv1.WorkflowCheckpoint{WorkflowId: "wf", CreatedAtMs: 1_700_000_000_000},
		Claim:    &loomv1.ResumeClaim{Claimant: "host a, process 1", ClaimedAtMs: 1_700_000_002_000},
	}

	next, err := checkpoint.ApplyClaim(stored, req)
	require.Nil(t, next, "a refused claim writes nothing")
	require.ErrorIs(t, err, checkpoint.ErrClaimHeld, "the reason is that a claim holds")
	assert.False(t, errors.Is(err, checkpoint.ErrRunFinished), "one reason only")
	assert.ErrorContains(t, err, "host b, process 2", "the text names the holder")
	assert.ErrorContains(t, err, "since 2023-11-14T22:13:21Z", "the text says since when")
	assert.ErrorContains(t, err, "until 2023-11-14T22:14:21Z", "the text says until when")

	stored.ResumeClaim.ExpiresAtMs = 0
	_, err = checkpoint.ApplyClaim(stored, req)
	assert.ErrorContains(t, err, "with no end", "a claim with no end is said to have none")

	var refused *checkpoint.ClaimRefusedError
	require.ErrorAs(t, err, &refused, "the refusal is typed")
	refused.Holder.Claimant = "changed by the caller"
	assert.Equal(t, "host b, process 2", stored.GetResumeClaim().GetClaimant(), "the refusal holds a copy, not the stored claim")
}
