// Copyright 2026 Teradata
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package checkpoint

import (
	"context"
	"errors"
	"fmt"
	"time"

	"google.golang.org/protobuf/proto"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
)

// WalkVar is the run variable under which a state machine's top checkpoint
// keeps the id of its walk (WorkflowCheckpoint.vars documents it). A run
// keeps one walk id from its start through every resume, so the walk id is
// what tells two runs that share a workflow ID apart. The engine
// (pkg/orchestration) writes the variable under this name; it is defined
// here, in the leaf package, so that a store can read it without importing
// the engine.
const WalkVar = "__walk"

// WalkID is the id of the walk that ckpt belongs to, or "" for a checkpoint
// that has none: a pipeline's, an iterative workflow's, or one written before
// walks had ids. orchestration.WalkID returns the same value; SameRun and the
// claim rule (ApplyClaim) read it.
func WalkID(ckpt *loomv1.WorkflowCheckpoint) string {
	return ckpt.GetVars()[WalkVar]
}

// SameRun reports whether a and b belong to one run. Two checkpoints with
// different walk ids are of two runs that share a workflow ID (a fixed
// workflow_id in the YAML). A checkpoint with no walk id is taken as the same
// run: only the workflow ID can tell. The caller has matched the workflow ID
// already (the stores key a record by it). ApplyClaim calls it, and so does
// `looms workflow resume` when it stores the note that a run finished.
func SameRun(a, b *loomv1.WorkflowCheckpoint) bool {
	x, y := WalkID(a), WalkID(b)
	return x == "" || y == "" || x == y
}

// The three reasons a claim is refused. A *ClaimRefusedError wraps exactly
// one of them, so errors.Is tells which.
var (
	// ErrRunFinished: the stored record is the note that the run finished
	// (run_finished_at_ms is set). Nothing is left to take up.
	ErrRunFinished = errors.New("checkpoint: the run of the stored record has finished")

	// ErrNewerCheckpoint: the stored record is a checkpoint of the same run
	// that was created after the expected one. The run went on.
	ErrNewerCheckpoint = errors.New("checkpoint: a newer checkpoint of the run is stored")

	// ErrClaimHeld: the stored record is the expected one and carries a
	// claim that still holds (ClaimHolds).
	ErrClaimHeld = errors.New("checkpoint: a claim on the run still holds")
)

// ErrClaimRequired is returned by ClaimCheckpoint and ReleaseClaim for a
// claim that cannot be compared later: a nil claim, one with no claimant or
// no claim time, or one that ends before it begins.
var ErrClaimRequired = errors.New("checkpoint: a claim with a claimant, a claim time and an end that is not before it is required")

// ClaimRefusedError is what ClaimCheckpoint returns when the stored record
// forbids the claim. It names the reason and holds what the stored record
// says about it, so the caller can tell a person who holds the run and since
// when without a second read.
type ClaimRefusedError struct {
	// Reason is ErrRunFinished, ErrNewerCheckpoint or ErrClaimHeld. Unwrap
	// returns it.
	Reason error

	// Holder is the claim that still holds, for ErrClaimHeld; nil otherwise.
	Holder *loomv1.ResumeClaim

	// RunFinishedAtMs is when the run finished (Unix milliseconds), for
	// ErrRunFinished; 0 otherwise.
	RunFinishedAtMs int64

	// StoredCreatedAtMs is created_at_ms of the stored record.
	StoredCreatedAtMs int64
}

// Error names the reason and, for a claim that holds, the holder.
func (e *ClaimRefusedError) Error() string {
	if e.Holder != nil {
		return fmt.Sprintf("%v: %s", e.Reason, describeClaim(e.Holder))
	}
	return e.Reason.Error()
}

// Unwrap returns the reason, so errors.Is(err, ErrClaimHeld) works.
func (e *ClaimRefusedError) Unwrap() error { return e.Reason }

// describeClaim is a claim in words: who, since when, until when.
func describeClaim(claim *loomv1.ResumeClaim) string {
	until := "with no end"
	if end := claim.GetExpiresAtMs(); end != 0 {
		until = "until " + time.UnixMilli(end).UTC().Format(time.RFC3339)
	}
	return fmt.Sprintf("%s, since %s, %s", claim.GetClaimant(),
		time.UnixMilli(claim.GetClaimedAtMs()).UTC().Format(time.RFC3339), until)
}

// ClaimRequest is what a caller gives ClaimCheckpoint.
type ClaimRequest struct {
	// Expected is the checkpoint the caller is about to take the run up
	// from. Its workflow ID names the stored record, and the stored record is
	// "the expected record" when it is of the same run (SameRun: the same
	// walk id) and has the same created_at_ms. Nothing else of Expected is
	// read, and it is not changed.
	Expected *loomv1.WorkflowCheckpoint

	// Claim is written to the stored record when the claim is granted. Its
	// claimed_at_ms is also the time the rule is applied at: a stored claim
	// whose expires_at_ms is not after it no longer holds. ReleaseClaim
	// removes the claim only when it is given an equal one, so the claimant
	// text must be one that no other claimant writes.
	Claim *loomv1.ResumeClaim

	// TakeOver grants the claim although the expected record carries a claim
	// that still holds, and replaces that claim. It is for a claimant that
	// was killed and released nothing. It overrides nothing else: a finished
	// run and a newer checkpoint are refused with it too.
	TakeOver bool
}

// Validate returns ErrWorkflowIDRequired for a request whose Expected has no
// workflow ID and ErrClaimRequired for a claim that cannot be compared later.
// The stores call it before they open a transaction.
func (r ClaimRequest) Validate() error {
	if r.Expected.GetWorkflowId() == "" {
		return ErrWorkflowIDRequired
	}
	return validateClaim(r.Claim)
}

// ValidateRelease is the check of ReleaseClaim's arguments: it returns
// ErrWorkflowIDRequired for an empty workflowID and ErrClaimRequired for a
// claim that ClaimRequest.Validate would refuse. The stores call it before
// they open a transaction.
func ValidateRelease(workflowID string, claim *loomv1.ResumeClaim) error {
	if workflowID == "" {
		return ErrWorkflowIDRequired
	}
	return validateClaim(claim)
}

// validateClaim is the check of a claim that ClaimCheckpoint and ReleaseClaim
// share.
func validateClaim(claim *loomv1.ResumeClaim) error {
	if claim.GetClaimant() == "" || claim.GetClaimedAtMs() <= 0 {
		return ErrClaimRequired
	}
	if end := claim.GetExpiresAtMs(); end != 0 && end < claim.GetClaimedAtMs() {
		return ErrClaimRequired
	}
	return nil
}

// CheckpointClaimer is an optional interface of a CheckpointStore: a store
// that implements it lets a host claim a run before it resumes it, so that of
// two resumes of one checkpoint that overlap exactly one goes on. A host
// finds it with a type assertion on its CheckpointStore. `looms workflow
// resume` claims a state machine's run through it; with a store that does not
// implement it, the command only reads the stored record, and two resumes
// that overlap can both run.
//
// The claim is a ResumeClaim on the stored record itself
// (WorkflowCheckpoint.resume_claim), so a store needs no column for it. Both
// methods act on the record of the caller identity in ctx only, as every
// CheckpointStore method does. SaveCheckpoint replaces the whole record, the
// claim included: a host that parks the run again, or stores the note that it
// finished, saves a record with no claim and so ends the claim.
//
// Each method reads the record, decides and writes within ONE transaction
// that keeps every other writer of that record out from the read on (SQLite:
// a transaction that takes the write lock when it begins; PostgreSQL: a row
// lock). ApplyClaim and ApplyRelease are the two decisions; an implementation
// calls them between its read and its write and adds no rule of its own.
type CheckpointClaimer interface {
	// ClaimCheckpoint claims the run that req.Expected is a checkpoint of.
	//
	// It reads the caller's stored record for the workflow ID of
	// req.Expected and writes it back with req.Claim only when that record is
	// the expected one (the same run, SameRun, and the same created_at_ms)
	// and nothing forbids the claim. It returns:
	//
	//   - (true, nil): the claim was written. The run is the caller's until
	//     the claim ends, is released (ReleaseClaim), is taken over, or the
	//     record is replaced (SaveCheckpoint).
	//   - (false, nil): the store holds no record that is the expected one,
	//     and none that forbids the claim: no record at all, a record of
	//     another run with the same workflow ID, or an older checkpoint of
	//     the run (the expected one was never stored). Nothing was written.
	//     The store cannot keep two resumes of such a checkpoint apart.
	//   - (false, *ClaimRefusedError): the stored record forbids the claim.
	//     It is of the same run and it says that the run finished
	//     (ErrRunFinished), or it was created after the expected checkpoint
	//     (ErrNewerCheckpoint), or it is the expected record and carries a
	//     claim that still holds, and req.TakeOver is not set (ErrClaimHeld;
	//     the error's Holder is that claim). Nothing was written.
	//   - (false, another error): ErrWorkflowIDRequired or ErrClaimRequired
	//     for a request that Validate refuses, or the store's own failure.
	//
	// A claim whose end has passed (ClaimHolds) forbids nothing. A claim with
	// no end forbids a new claim until it is released or taken over.
	ClaimCheckpoint(ctx context.Context, req ClaimRequest) (claimed bool, err error)

	// ReleaseClaim removes claim from the caller's stored record for
	// workflowID, and only that claim: the record is written back without a
	// claim when the claim it carries is equal to claim in every field. It
	// reports whether it removed it. A record with no claim, with another
	// claimant's claim (the run was taken over), a record that was replaced,
	// and no record are all (false, nil): nothing is written. It returns
	// ErrWorkflowIDRequired for an empty workflowID and ErrClaimRequired for
	// a claim that ClaimCheckpoint would refuse.
	ReleaseClaim(ctx context.Context, workflowID string, claim *loomv1.ResumeClaim) (released bool, err error)
}

// ClaimHolds reports whether claim still forbids a new claim at atMs (Unix
// milliseconds): it has no end, or its end is after atMs. A nil claim holds
// nothing.
func ClaimHolds(claim *loomv1.ResumeClaim, atMs int64) bool {
	if claim == nil {
		return false
	}
	end := claim.GetExpiresAtMs()
	return end == 0 || end > atMs
}

// ApplyClaim is the rule of ClaimCheckpoint as a function of the stored
// record: the one place that decides whether a run may be taken up. stored
// is the record read for the workflow ID of req.Expected, or nil when there
// is none.
//
// It returns the record to write, a copy of stored that carries req.Claim,
// when stored is the expected record and nothing forbids the claim. It
// returns (nil, nil) when stored is not the expected record and does not
// forbid the claim, and (nil, *ClaimRefusedError) when stored forbids it.
// ClaimCheckpoint's comment has the cases. stored and req are not changed.
//
// A CheckpointClaimer calls it inside its transaction. A host whose store
// cannot claim calls it on a record it has read, for the refusals alone.
func ApplyClaim(stored *loomv1.WorkflowCheckpoint, req ClaimRequest) (*loomv1.WorkflowCheckpoint, error) {
	if stored == nil || !SameRun(stored, req.Expected) {
		return nil, nil
	}
	refused := &ClaimRefusedError{StoredCreatedAtMs: stored.GetCreatedAtMs()}
	if finished := stored.GetRunFinishedAtMs(); finished != 0 {
		refused.Reason, refused.RunFinishedAtMs = ErrRunFinished, finished
		return nil, refused
	}
	switch expected := req.Expected.GetCreatedAtMs(); {
	case stored.GetCreatedAtMs() > expected:
		refused.Reason = ErrNewerCheckpoint
		return nil, refused
	case stored.GetCreatedAtMs() < expected:
		return nil, nil
	}
	if held := stored.GetResumeClaim(); !req.TakeOver && ClaimHolds(held, req.Claim.GetClaimedAtMs()) {
		refused.Reason, refused.Holder = ErrClaimHeld, proto.Clone(held).(*loomv1.ResumeClaim)
		return nil, refused
	}
	next := proto.Clone(stored).(*loomv1.WorkflowCheckpoint)
	next.ResumeClaim = proto.Clone(req.Claim).(*loomv1.ResumeClaim)
	return next, nil
}

// ApplyRelease is the rule of ReleaseClaim as a function of the stored
// record. It returns the record to write, a copy of stored with no claim,
// when stored carries a claim equal to claim in every field, and nil when
// there is nothing to release: no record, no claim, or another claimant's
// claim. stored is not changed. A CheckpointClaimer calls it inside its
// transaction.
func ApplyRelease(stored *loomv1.WorkflowCheckpoint, claim *loomv1.ResumeClaim) *loomv1.WorkflowCheckpoint {
	held := stored.GetResumeClaim()
	if held == nil || claim == nil || !proto.Equal(held, claim) {
		return nil
	}
	next := proto.Clone(stored).(*loomv1.WorkflowCheckpoint)
	next.ResumeClaim = nil
	return next
}
