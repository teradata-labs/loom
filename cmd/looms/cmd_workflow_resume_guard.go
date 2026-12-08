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
	"errors"
	"fmt"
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
// such a checkpoint would run the steps after it a second time.
// checkResumable returns it, wrapped with what the command read and what to
// do.
var errCheckpointSuperseded = errors.New("the checkpoint is not the newest of its run")

// checkpointTime is the time a checkpoint was created, as the refusal prints
// it.
func checkpointTime(ms int64) string {
	return time.UnixMilli(ms).UTC().Format(time.RFC3339)
}

// sameRun reports whether stored and ckpt belong to one run of a state
// machine. A run keeps one walk id from its start through every resume
// (orchestration.WalkID), so two checkpoints with different walk ids are of
// two runs that share a workflow ID (a fixed workflow_id in the YAML). A
// checkpoint with no walk id is taken as the same run: only the workflow ID
// can tell.
func sameRun(stored, ckpt *loomv1.WorkflowCheckpoint) bool {
	a, b := orchestration.WalkID(stored), orchestration.WalkID(ckpt)
	return a == "" || b == "" || a == b
}

// checkResumable refuses a state machine's checkpoint that is not the newest
// of its run. runResume calls it before it applies any decision, a rejection
// included.
//
// The record stored under the checkpoint's workflow ID is what the run last
// wrote: its newest checkpoint, or the mark that the run finished
// (markRunFinished). ckpt is refused when that record is of the same run
// (sameRun) and says that the run finished, or was created after ckpt
// (created_at_ms, which the engine stamps on every checkpoint). The error
// wraps errCheckpointSuperseded and names the resume command for the newest
// checkpoint, or says that there is nothing left to resume.
//
// A pipeline's or an iterative workflow's checkpoint is not checked: nil.
// With no stored record there is nothing to compare, and the resume goes on:
// that is a run whose checkpoints were never stored (no checkpoint store, or
// a store write that failed, which the run logged). A store that cannot be
// read is an error: the command cannot tell, and a state machine needs the
// same storage backend to run.
func checkResumable(ctx context.Context, open openCheckpointStoreFunc, workflowPath string, ckpt *loomv1.WorkflowCheckpoint) error {
	if !isStateMachineCheckpoint(ckpt) || open == nil || ckpt.GetWorkflowId() == "" {
		return nil
	}
	var stored *loomv1.WorkflowCheckpoint
	err := withCheckpointStore(ctx, open, ckpt.GetTenantUserId(), func(ctx context.Context, store checkpoint.CheckpointStore) error {
		var err error
		stored, err = store.LoadCheckpoint(ctx, ckpt.GetWorkflowId())
		return err
	})
	if err != nil {
		hint := ""
		if checkpointTablesMissing(err) {
			// A data directory in which no workflow has run (a checkpoint
			// file moved to another machine, for one). The refusal stands:
			// nothing can be compared. But the fix is not in the error text
			// of the database, so it is said here.
			hint = ". The workflow store here has no checkpoint table yet: no workflow has run with this data directory. " +
				"`looms workflow run` creates it (so does `looms upgrade`); after that this checkpoint can be resumed from its file"
		}
		return fmt.Errorf("cannot tell whether this checkpoint is the newest of its run: the record stored under workflow ID %s could not be read: %w%s",
			ckpt.GetWorkflowId(), err, hint)
	}
	if stored == nil || !sameRun(stored, ckpt) {
		return nil
	}
	if finished := stored.GetRunFinishedAtMs(); finished != 0 {
		return fmt.Errorf("%w: the run of workflow ID %s finished at %s, and a resume would run the steps after this checkpoint again. "+
			"There is nothing to resume; start a new run with `looms workflow run %s`",
			errCheckpointSuperseded, ckpt.GetWorkflowId(), checkpointTime(finished), workflowPath)
	}
	if stored.GetCreatedAtMs() > ckpt.GetCreatedAtMs() {
		return fmt.Errorf("%w: it was written at %s, and the run went on and wrote a newer checkpoint at %s. "+
			"A resume would run the steps after this checkpoint again. Resume the newest checkpoint: "+
			"`looms workflow resume %s --workflow-id %s%s` with --approve, --revise or --reject",
			errCheckpointSuperseded, checkpointTime(ckpt.GetCreatedAtMs()), checkpointTime(stored.GetCreatedAtMs()),
			workflowPath, ckpt.GetWorkflowId(), resumeTarget{user: workflowUser}.userArg())
	}
	return nil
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
// checkpoint of that run is refused (checkResumable).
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
		if stored != nil && !sameRun(stored, ckpt) {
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
