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

package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"go.uber.org/zap"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/checkpoint"
	"github.com/teradata-labs/loom/pkg/orchestration"
)

// errCheckpointSuperseded is the reason `looms workflow resume` refuses a
// state machine's checkpoint that is not the newest of its run: the run went
// on after the checkpoint was written, or the run has finished. A resume of
// such a checkpoint would run the steps after it a second time. takeUpRun
// returns it, wrapped with what the store holds and what to do.
var errCheckpointSuperseded = errors.New("the checkpoint is not the newest of its run")

// errRunClaimed is the reason `looms workflow resume` refuses a state
// machine's checkpoint that another command has taken up and has not yet
// parked again or finished: the stored record carries that command's claim,
// and the claim still holds. takeUpRun returns it, wrapped with the
// claimant, since when and until when.
var errRunClaimed = errors.New("another command is resuming this run")

// checkpointTime is a time of a checkpoint or of a claim (Unix
// milliseconds), as a refusal prints it.
func checkpointTime(ms int64) string {
	return time.UnixMilli(ms).UTC().Format(time.RFC3339)
}

// newResumeClaim is the claim this command makes on the run it takes up, at
// nowMs. endMs is the command's own deadline (now plus --timeout), or 0 with
// --timeout 0: a claim with no end.
//
// The claimant text is for a person: the host name and the process id. It
// also ends with a random token, because a release removes the claim only
// when it is given an equal one (checkpoint.ApplyRelease), and a host name
// and a process id are not enough for that: two containers can have the same
// ones. It holds no user name.
func newResumeClaim(nowMs, endMs int64) *loomv1.ResumeClaim {
	host, err := os.Hostname()
	if err != nil || host == "" {
		host = "unknown"
	}
	token := make([]byte, 4)
	// crypto/rand.Read does not fail (it ends the process when the system
	// has no randomness), so the error is not read.
	_, _ = rand.Read(token)
	return &loomv1.ResumeClaim{
		ClaimedAtMs: nowMs,
		ExpiresAtMs: endMs,
		Claimant:    fmt.Sprintf("host %s, process %d, claim %s", host, os.Getpid(), hex.EncodeToString(token)),
	}
}

// takeUpRun is the one place where `looms workflow resume` decides whether a
// state machine's checkpoint may be acted on, and where it claims the run.
// resume calls it once the checkpoint is read and the decision is settled,
// before anything of the run starts, for every decision, a rejection
// included: a rejection ends the record of the run, and must not do so
// while another command runs its steps.
//
// The rule is checkpoint.ApplyClaim. The record stored under the
// checkpoint's workflow ID is what the run last wrote: its newest
// checkpoint, or the note that the run finished (markRunFinished). ckpt is
// refused when that record is of the same run and says that the run
// finished, or was created after ckpt (errCheckpointSuperseded: the error
// names the resume command for the newest checkpoint, or says that there is
// nothing left to resume), or is ckpt's own record and carries a claim that
// still holds (errRunClaimed: the error names the claimant, since when and
// until when). takeOver goes on over a claim that still holds, and over
// nothing else.
//
// With a store that can claim (checkpoint.CheckpointClaimer), the read, the
// decision and the write of claim are one transaction of the store, so of
// two commands that take one checkpoint up at the same time exactly one goes
// on; claimed reports that the claim was written, and the caller releases it
// (releaseRunClaim) on every way out. With a store that cannot claim, the
// stored record is only read and the same rule is applied to it: two
// commands that overlap can then both go on, as before there was a claim.
//
// A pipeline's or an iterative workflow's checkpoint is not checked and not
// claimed: (false, nil). With no stored record of this checkpoint (none at
// all, one of another run, or an older one of this run) there is nothing to
// compare and nothing to claim, and the resume goes on unclaimed: that is a
// run whose newest checkpoint was never stored (no checkpoint store, or a
// store write that failed, which the run logged). A store that cannot be
// read or written is an error: the command cannot tell, and a state machine
// needs the same storage backend to run.
func takeUpRun(ctx context.Context, open openCheckpointStoreFunc, workflowPath string, ckpt *loomv1.WorkflowCheckpoint, claim *loomv1.ResumeClaim, takeOver bool) (claimed bool, err error) {
	return applyRunRule(ctx, open, workflowPath, ckpt, claim, takeOver, true)
}

// lookAtRun applies the rule of takeUpRun to the stored record and writes
// nothing: it refuses what takeUpRun would refuse now, and claims nothing.
// resume calls it before it decides and before it sleeps (--wait-timers), so
// that a checkpoint that is not the newest of its run, and a run that
// another command holds, are refused first and at once. It is not the
// check that counts: the run can change after it. takeUpRun, which claims,
// is called when the command takes the run up.
func lookAtRun(ctx context.Context, open openCheckpointStoreFunc, workflowPath string, ckpt *loomv1.WorkflowCheckpoint, claim *loomv1.ResumeClaim, takeOver bool) error {
	_, err := applyRunRule(ctx, open, workflowPath, ckpt, claim, takeOver, false)
	return err
}

// applyRunRule is takeUpRun (write) and lookAtRun (no write): one place
// reads the stored record, applies checkpoint.ApplyClaim and words the
// refusal. With write and a store that can claim, the read, the decision and
// the write of the claim are one transaction.
func applyRunRule(ctx context.Context, open openCheckpointStoreFunc, workflowPath string, ckpt *loomv1.WorkflowCheckpoint, claim *loomv1.ResumeClaim, takeOver, write bool) (claimed bool, err error) {
	if !isStateMachineCheckpoint(ckpt) || open == nil || ckpt.GetWorkflowId() == "" {
		return false, nil
	}
	req := checkpoint.ClaimRequest{Expected: ckpt, Claim: claim, TakeOver: takeOver}
	err = withCheckpointStore(ctx, open, ckpt.GetTenantUserId(), func(ctx context.Context, store checkpoint.CheckpointStore) error {
		if claimer, ok := store.(checkpoint.CheckpointClaimer); ok && write {
			var err error
			claimed, err = claimer.ClaimCheckpoint(ctx, req)
			return err
		}
		if err := req.Validate(); err != nil {
			return err
		}
		stored, err := store.LoadCheckpoint(ctx, ckpt.GetWorkflowId())
		if err != nil {
			return err
		}
		_, err = checkpoint.ApplyClaim(stored, req)
		return err
	})
	var refused *checkpoint.ClaimRefusedError
	switch {
	case err == nil:
		return claimed, nil
	case errors.As(err, &refused):
		return false, resumeRefusal(refused, workflowPath, ckpt)
	}
	hint := ""
	if checkpointTablesMissing(err) {
		// A data directory in which no workflow has run (a checkpoint file
		// moved to another machine, for one). The refusal stands: nothing
		// can be compared. But the fix is not in the error text of the
		// database, so it is said here.
		hint = ". The workflow store here has no checkpoint table yet: no workflow has run with this data directory. " +
			"`looms workflow run` creates it (so does `looms upgrade`); after that this checkpoint can be resumed from its file"
	}
	return false, fmt.Errorf("cannot tell whether this checkpoint is the newest of its run: the record stored under workflow ID %s could not be read or claimed: %w%s",
		ckpt.GetWorkflowId(), err, hint)
}

// resumeRefusal words a refused claim for the person who ran `looms workflow
// resume`: why, and what to do. takeUpRun calls it; it is the only place
// that writes these three texts.
func resumeRefusal(refused *checkpoint.ClaimRefusedError, workflowPath string, ckpt *loomv1.WorkflowCheckpoint) error {
	switch {
	case errors.Is(refused, checkpoint.ErrRunFinished):
		return fmt.Errorf("%w: the run of workflow ID %s finished at %s, and a resume would run the steps after this checkpoint again. "+
			"There is nothing to resume; start a new run with `looms workflow run %s`",
			errCheckpointSuperseded, ckpt.GetWorkflowId(), checkpointTime(refused.RunFinishedAtMs), workflowPath)
	case errors.Is(refused, checkpoint.ErrNewerCheckpoint):
		return fmt.Errorf("%w: it was written at %s, and the run went on and wrote a newer checkpoint at %s. "+
			"A resume would run the steps after this checkpoint again. Resume the newest checkpoint: "+
			"`looms workflow resume %s --workflow-id %s%s` with --approve, --revise or --reject",
			errCheckpointSuperseded, checkpointTime(ckpt.GetCreatedAtMs()), checkpointTime(refused.StoredCreatedAtMs),
			workflowPath, ckpt.GetWorkflowId(), resumeTarget{user: workflowUser}.userArg())
	}
	holder := refused.Holder
	until := "has no end (that command runs with --timeout 0)"
	if end := holder.GetExpiresAtMs(); end != 0 {
		until = "holds until " + checkpointTime(end)
	}
	return fmt.Errorf("%w: %s took the run of workflow ID %s up at %s, and its claim %s. Nothing was changed. "+
		"A second resume would run the steps after this checkpoint again, so wait until that command has ended. "+
		"If that command was killed, take the run over with --take-over: the steps after the park run twice if it is still alive",
		errRunClaimed, holder.GetClaimant(), ckpt.GetWorkflowId(), checkpointTime(holder.GetClaimedAtMs()), until)
}

// releaseRunClaim removes this command's claim from the stored record of
// ckpt's run (checkpoint.CheckpointClaimer.ReleaseClaim). resume defers it
// once takeUpRun has written the claim, so it runs on every way out: a run
// that failed, a run that the timeout ended, an orchestrator that could not
// start. It removes this claim and no other. When the run parked again or
// finished, the record was replaced by one with no claim (persistCheckpoint,
// markRunFinished) and there is nothing left to remove; when that store
// write failed, the old record is still there, and this takes the claim off
// it. A claim that another command took over is left alone.
//
// It is best-effort, as the other store writes at the end of a run are: a
// failure is logged with what it means for the next resume.
func releaseRunClaim(ctx context.Context, open openCheckpointStoreFunc, logger *zap.Logger, ckpt *loomv1.WorkflowCheckpoint, claim *loomv1.ResumeClaim) {
	workflowID := ckpt.GetWorkflowId()
	err := withCheckpointStore(ctx, open, ckpt.GetTenantUserId(), func(ctx context.Context, store checkpoint.CheckpointStore) error {
		claimer, ok := store.(checkpoint.CheckpointClaimer)
		if !ok {
			return nil
		}
		_, err := claimer.ReleaseClaim(ctx, workflowID, claim)
		return err
	})
	if err != nil {
		logger.Warn("failed to release this command's claim on the workflow's run; if the stored checkpoint still carries it, a resume is refused until the claim ends (expires_at_ms; 0 is no end), or needs --take-over",
			zap.String("workflow_id", workflowID),
			zap.String("claimant", claim.GetClaimant()),
			zap.Int64("expires_at_ms", claim.GetExpiresAtMs()),
			zap.Error(err))
	}
}

// checkpointTablesMissing reports whether err is the store's answer for a
// database that has no workflow_checkpoints table: SQLite's "no such table",
// or PostgreSQL's undefined_table (42P01). The stores return the driver's
// error as text, so the text is what there is to read.
func checkpointTablesMissing(err error) bool {
	msg := err.Error()
	if !strings.Contains(msg, "workflow_checkpoints") {
		return false
	}
	return strings.Contains(msg, "no such table") || strings.Contains(msg, "42P01") || strings.Contains(msg, "does not exist")
}

// finishStoredCheckpoint is what `looms workflow resume` does with the stored
// copy of ckpt once its workflow has ended (it completed, or the park was
// rejected). A pipeline's or an iterative workflow's stored copy is deleted
// (consumeStoredCheckpoint), as before. A state machine's is replaced by the
// mark that its run finished (markRunFinished), so that a later resume of any
// checkpoint of that run is refused (takeUpRun). The mark carries no claim,
// so this also ends the claim the command held on the run.
func finishStoredCheckpoint(ctx context.Context, open openCheckpointStoreFunc, logger *zap.Logger, ckpt *loomv1.WorkflowCheckpoint) {
	if !isStateMachineCheckpoint(ckpt) {
		consumeStoredCheckpoint(ctx, open, logger, ckpt)
		return
	}
	markRunFinished(ctx, open, logger, ckpt)
}

// markRunFinished stores, under ckpt's workflow ID and tenant, the note that
// the run of ckpt has finished (orchestration.FinishedRecord): a record with
// the workflow ID, the walk id, the tenant and run_finished_at_ms, and no
// position. It replaces the run's stored checkpoint. A record of another run
// that shares the workflow ID (a later run with a fixed workflow_id) is left
// as it is. It is best-effort, as the delete it replaces was: the run has
// ended, so a failure is logged, and the line says the consequence: an older
// checkpoint of this run can then be resumed again.
func markRunFinished(ctx context.Context, open openCheckpointStoreFunc, logger *zap.Logger, ckpt *loomv1.WorkflowCheckpoint) {
	workflowID := ckpt.GetWorkflowId()
	if open == nil || workflowID == "" {
		return
	}
	err := withCheckpointStore(ctx, open, ckpt.GetTenantUserId(), func(ctx context.Context, store checkpoint.CheckpointStore) error {
		stored, err := store.LoadCheckpoint(ctx, workflowID)
		if err != nil {
			return err
		}
		if stored != nil && !checkpoint.SameRun(stored, ckpt) {
			logger.Info("the record stored under this workflow ID is of another run; it is left as it is",
				zap.String("workflow_id", workflowID))
			return nil
		}
		return store.SaveCheckpoint(ctx, orchestration.FinishedRecord(ckpt, time.Now()))
	})
	if err != nil {
		logger.Warn("failed to record that the workflow's run finished; an older checkpoint of this run can still be resumed, and that would run its later steps again (pass --user with the tenant that ran the workflow)",
			zap.String("workflow_id", workflowID), zap.Error(err))
	}
}
