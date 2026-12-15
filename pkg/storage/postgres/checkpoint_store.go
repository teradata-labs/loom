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
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/protobuf/proto"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/checkpoint"
	"github.com/teradata-labs/loom/pkg/observability"
)

// CheckpointStore implements checkpoint.CheckpointStore using PostgreSQL, and
// the optional checkpoint.CheckpointClaimer (ClaimCheckpoint, ReleaseClaim).
type CheckpointStore struct {
	pool   *pgxpool.Pool
	tracer observability.Tracer
}

// NewCheckpointStore creates a new PostgreSQL-backed checkpoint store.
func NewCheckpointStore(pool *pgxpool.Pool, tracer observability.Tracer) *CheckpointStore {
	if tracer == nil {
		tracer = observability.NewNoOpTracer()
	}
	return &CheckpointStore{pool: pool, tracer: tracer}
}

// SaveCheckpoint upserts ckpt, replacing any existing checkpoint for the same
// WorkflowId.
func (s *CheckpointStore) SaveCheckpoint(ctx context.Context, ckpt *loomv1.WorkflowCheckpoint) error {
	ctx, span := s.tracer.StartSpan(ctx, "pg_checkpoint_store.save")
	defer s.tracer.EndSpan(span)
	span.SetAttribute("workflow_id", ckpt.GetWorkflowId())

	if ckpt.GetWorkflowId() == "" {
		return checkpoint.ErrWorkflowIDRequired
	}
	data, err := proto.Marshal(ckpt)
	if err != nil {
		span.RecordError(err)
		return fmt.Errorf("failed to marshal checkpoint: %w", err)
	}

	err = execInTx(ctx, s.pool, func(ctx context.Context, tx pgx.Tx) error {
		userID := UserIDFromContext(ctx)
		_, err := tx.Exec(ctx, `
			INSERT INTO workflow_checkpoints (workflow_id, user_id, checkpoint_version, checkpoint_proto, updated_at)
			VALUES ($1, $2, $3, $4, now())
			ON CONFLICT (user_id, workflow_id) DO UPDATE
				SET checkpoint_version = EXCLUDED.checkpoint_version,
					checkpoint_proto = EXCLUDED.checkpoint_proto,
					updated_at = now()`,
			ckpt.GetWorkflowId(), userID, ckpt.GetCheckpointVersion(), data,
		)
		if err != nil {
			return fmt.Errorf("failed to save workflow checkpoint: %w", err)
		}
		return nil
	})
	if err != nil {
		span.RecordError(err)
		return err
	}
	return nil
}

// LoadCheckpoint retrieves the checkpoint for workflowID, or (nil, nil) if
// none exists.
func (s *CheckpointStore) LoadCheckpoint(ctx context.Context, workflowID string) (*loomv1.WorkflowCheckpoint, error) {
	ctx, span := s.tracer.StartSpan(ctx, "pg_checkpoint_store.load")
	defer s.tracer.EndSpan(span)
	span.SetAttribute("workflow_id", workflowID)

	if workflowID == "" {
		return nil, checkpoint.ErrWorkflowIDRequired
	}
	var data []byte
	err := execInTx(ctx, s.pool, func(ctx context.Context, tx pgx.Tx) error {
		userID := UserIDFromContext(ctx)
		row := tx.QueryRow(ctx, `
			SELECT checkpoint_proto FROM workflow_checkpoints
			WHERE workflow_id = $1 AND user_id = $2`,
			workflowID, userID,
		)
		err := row.Scan(&data)
		if err == pgx.ErrNoRows {
			data = nil
			return nil
		}
		if err != nil {
			return fmt.Errorf("failed to load workflow checkpoint: %w", err)
		}
		return nil
	})
	if err != nil {
		span.RecordError(err)
		return nil, err
	}
	if data == nil {
		return nil, nil
	}

	ckpt := &loomv1.WorkflowCheckpoint{}
	if err := proto.Unmarshal(data, ckpt); err != nil {
		span.RecordError(err)
		return nil, fmt.Errorf("failed to unmarshal workflow checkpoint: %w", err)
	}
	return ckpt, nil
}

// DeleteCheckpoint removes the caller's checkpoint for workflowID. It is not an
// error if the caller has none.
func (s *CheckpointStore) DeleteCheckpoint(ctx context.Context, workflowID string) error {
	ctx, span := s.tracer.StartSpan(ctx, "pg_checkpoint_store.delete")
	defer s.tracer.EndSpan(span)
	span.SetAttribute("workflow_id", workflowID)

	if workflowID == "" {
		return checkpoint.ErrWorkflowIDRequired
	}
	err := execInTx(ctx, s.pool, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx,
			`DELETE FROM workflow_checkpoints WHERE workflow_id = $1 AND user_id = $2`,
			workflowID, UserIDFromContext(ctx),
		)
		if err != nil {
			return fmt.Errorf("failed to delete workflow checkpoint: %w", err)
		}
		return nil
	})
	if err != nil {
		span.RecordError(err)
		return err
	}
	return nil
}

// ClaimCheckpoint implements checkpoint.CheckpointClaimer: it writes
// req.Claim to the caller's stored record when that record is the expected
// one and nothing forbids the claim (checkpoint.ApplyClaim has the rule). The
// read locks the row (updateStored), so of two claims of one record made at
// once the second waits for the first to commit and reads what it wrote.
func (s *CheckpointStore) ClaimCheckpoint(ctx context.Context, req checkpoint.ClaimRequest) (bool, error) {
	ctx, span := s.tracer.StartSpan(ctx, "pg_checkpoint_store.claim")
	defer s.tracer.EndSpan(span)
	span.SetAttribute("workflow_id", req.Expected.GetWorkflowId())
	span.SetAttribute("take_over", req.TakeOver)

	if err := req.Validate(); err != nil {
		return false, err
	}
	claimed, err := s.updateStored(ctx, req.Expected.GetWorkflowId(), func(stored *loomv1.WorkflowCheckpoint) (*loomv1.WorkflowCheckpoint, error) {
		return checkpoint.ApplyClaim(stored, req)
	})
	span.SetAttribute("claimed", claimed)
	var refused *checkpoint.ClaimRefusedError
	switch {
	case errors.As(err, &refused):
		// A refusal is an answer, not a failure of the store.
		span.SetAttribute("refused", refused.Reason.Error())
	case err != nil:
		span.RecordError(err)
	}
	return claimed, err
}

// ReleaseClaim implements checkpoint.CheckpointClaimer: it removes claim
// from the caller's stored record for workflowID when the record carries
// exactly that claim (checkpoint.ApplyRelease), under the same row lock.
func (s *CheckpointStore) ReleaseClaim(ctx context.Context, workflowID string, claim *loomv1.ResumeClaim) (bool, error) {
	ctx, span := s.tracer.StartSpan(ctx, "pg_checkpoint_store.release_claim")
	defer s.tracer.EndSpan(span)
	span.SetAttribute("workflow_id", workflowID)

	if err := checkpoint.ValidateRelease(workflowID, claim); err != nil {
		return false, err
	}
	released, err := s.updateStored(ctx, workflowID, func(stored *loomv1.WorkflowCheckpoint) (*loomv1.WorkflowCheckpoint, error) {
		return checkpoint.ApplyRelease(stored, claim), nil
	})
	span.SetAttribute("released", released)
	if err != nil {
		span.RecordError(err)
	}
	return released, err
}

// updateStored reads the caller's record for workflowID with a row lock
// (SELECT ... FOR UPDATE), gives it to decide (nil when there is none) and
// writes back the record decide returns, all in one transaction under the
// caller's row-level-security context (execInTx). decide returns nil to
// write nothing; its error rolls the transaction back and is returned as it
// is. It reports whether a record was written. ClaimCheckpoint and
// ReleaseClaim call it.
//
// The row lock is what makes the read and the write one step: a second
// transaction that reads the same row with FOR UPDATE waits until this one
// commits, and then reads the committed row. A workflow ID with no row locks
// nothing, and nothing is written for it.
func (s *CheckpointStore) updateStored(ctx context.Context, workflowID string, decide func(stored *loomv1.WorkflowCheckpoint) (*loomv1.WorkflowCheckpoint, error)) (bool, error) {
	written := false
	err := execInTx(ctx, s.pool, func(ctx context.Context, tx pgx.Tx) error {
		userID := UserIDFromContext(ctx)
		var stored *loomv1.WorkflowCheckpoint
		var data []byte
		err := tx.QueryRow(ctx, `
			SELECT checkpoint_proto FROM workflow_checkpoints
			WHERE workflow_id = $1 AND user_id = $2
			FOR UPDATE`,
			workflowID, userID,
		).Scan(&data)
		switch {
		case errors.Is(err, pgx.ErrNoRows):
		case err != nil:
			return fmt.Errorf("failed to load workflow checkpoint: %w", err)
		default:
			stored = &loomv1.WorkflowCheckpoint{}
			if err := proto.Unmarshal(data, stored); err != nil {
				return fmt.Errorf("failed to unmarshal workflow checkpoint: %w", err)
			}
		}

		next, err := decide(stored)
		if err != nil || next == nil {
			return err
		}
		data, err = proto.Marshal(next)
		if err != nil {
			return fmt.Errorf("failed to marshal checkpoint: %w", err)
		}
		if _, err := tx.Exec(ctx, `
			UPDATE workflow_checkpoints
			SET checkpoint_proto = $3, updated_at = now()
			WHERE workflow_id = $1 AND user_id = $2`,
			workflowID, userID, data,
		); err != nil {
			return fmt.Errorf("failed to save workflow checkpoint: %w", err)
		}
		written = true
		return nil
	})
	if err != nil {
		return false, err
	}
	return written, nil
}

// Compile-time checks: CheckpointStore implements checkpoint.CheckpointStore
// and the optional checkpoint.CheckpointClaimer.
var (
	_ checkpoint.CheckpointStore   = (*CheckpointStore)(nil)
	_ checkpoint.CheckpointClaimer = (*CheckpointStore)(nil)
)
