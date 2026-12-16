// Copyright 2026 Teradata
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package sqlite

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"

	"google.golang.org/protobuf/proto"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/checkpoint"
	"github.com/teradata-labs/loom/pkg/observability"
	"github.com/teradata-labs/loom/pkg/types"
)

// CheckpointStore implements checkpoint.CheckpointStore for SQLite, and the
// optional checkpoint.CheckpointClaimer (ClaimCheckpoint, ReleaseClaim).
type CheckpointStore struct {
	db     *sql.DB
	tracer observability.Tracer
}

// NewCheckpointStore creates a new SQLite-backed checkpoint store.
func NewCheckpointStore(db *sql.DB, tracer observability.Tracer) *CheckpointStore {
	if tracer == nil {
		tracer = observability.NewNoOpTracer()
	}
	return &CheckpointStore{db: db, tracer: tracer}
}

// SaveCheckpoint upserts ckpt, replacing any existing checkpoint the caller
// (types.UserIDOrDefault) holds for the same WorkflowId.
func (s *CheckpointStore) SaveCheckpoint(ctx context.Context, ckpt *loomv1.WorkflowCheckpoint) error {
	ctx, span := s.tracer.StartSpan(ctx, "sqlite.checkpoint.save")
	defer s.tracer.EndSpan(span)

	if ckpt.GetWorkflowId() == "" {
		return checkpoint.ErrWorkflowIDRequired
	}
	data, err := proto.Marshal(ckpt)
	if err != nil {
		return fmt.Errorf("failed to marshal checkpoint: %w", err)
	}

	_, err = s.db.ExecContext(ctx, `
		INSERT INTO workflow_checkpoints (user_id, workflow_id, checkpoint_version, checkpoint_proto, updated_at)
		VALUES (?, ?, ?, ?, datetime('now'))
		ON CONFLICT(user_id, workflow_id) DO UPDATE SET
			checkpoint_version = excluded.checkpoint_version,
			checkpoint_proto = excluded.checkpoint_proto,
			updated_at = excluded.updated_at`,
		types.UserIDOrDefault(ctx), ckpt.GetWorkflowId(), ckpt.GetCheckpointVersion(), data,
	)
	if err != nil {
		return fmt.Errorf("failed to save workflow checkpoint: %w", err)
	}
	return nil
}

// LoadCheckpoint retrieves the caller's checkpoint for workflowID, or
// (nil, nil) if the caller has none.
func (s *CheckpointStore) LoadCheckpoint(ctx context.Context, workflowID string) (*loomv1.WorkflowCheckpoint, error) {
	ctx, span := s.tracer.StartSpan(ctx, "sqlite.checkpoint.load")
	defer s.tracer.EndSpan(span)

	if workflowID == "" {
		return nil, checkpoint.ErrWorkflowIDRequired
	}
	var data []byte
	err := s.db.QueryRowContext(ctx,
		`SELECT checkpoint_proto FROM workflow_checkpoints WHERE user_id = ? AND workflow_id = ?`,
		types.UserIDOrDefault(ctx), workflowID,
	).Scan(&data)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed to load workflow checkpoint: %w", err)
	}

	ckpt := &loomv1.WorkflowCheckpoint{}
	if err := proto.Unmarshal(data, ckpt); err != nil {
		return nil, fmt.Errorf("failed to unmarshal workflow checkpoint: %w", err)
	}
	return ckpt, nil
}

// DeleteCheckpoint removes the caller's checkpoint for workflowID. It is not an
// error if the caller has none.
func (s *CheckpointStore) DeleteCheckpoint(ctx context.Context, workflowID string) error {
	ctx, span := s.tracer.StartSpan(ctx, "sqlite.checkpoint.delete")
	defer s.tracer.EndSpan(span)

	if workflowID == "" {
		return checkpoint.ErrWorkflowIDRequired
	}
	if _, err := s.db.ExecContext(ctx,
		`DELETE FROM workflow_checkpoints WHERE user_id = ? AND workflow_id = ?`,
		types.UserIDOrDefault(ctx), workflowID,
	); err != nil {
		return fmt.Errorf("failed to delete workflow checkpoint: %w", err)
	}
	return nil
}

// ClaimCheckpoint implements checkpoint.CheckpointClaimer: it writes
// req.Claim to the caller's stored record when that record is the expected
// one and nothing forbids the claim (checkpoint.ApplyClaim has the rule). The
// read, the decision and the write are one transaction that holds the
// database's write lock from its start (writeTx), so of two claims of one
// record made at once the second reads what the first wrote.
func (s *CheckpointStore) ClaimCheckpoint(ctx context.Context, req checkpoint.ClaimRequest) (bool, error) {
	ctx, span := s.tracer.StartSpan(ctx, "sqlite.checkpoint.claim")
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
// exactly that claim (checkpoint.ApplyRelease), in one transaction that holds
// the write lock from its start.
func (s *CheckpointStore) ReleaseClaim(ctx context.Context, workflowID string, claim *loomv1.ResumeClaim) (bool, error) {
	ctx, span := s.tracer.StartSpan(ctx, "sqlite.checkpoint.release_claim")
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

// updateStored reads the caller's record for workflowID, gives it to decide
// (nil when there is none) and writes back the record decide returns, all in
// one write transaction (writeTx). decide returns nil to write nothing; its
// error ends the transaction with nothing written and is returned as it is.
// It reports whether a record was written. ClaimCheckpoint and ReleaseClaim
// call it; the caller identity is types.UserIDOrDefault, as in every other
// method of this store.
func (s *CheckpointStore) updateStored(ctx context.Context, workflowID string, decide func(stored *loomv1.WorkflowCheckpoint) (*loomv1.WorkflowCheckpoint, error)) (bool, error) {
	userID := types.UserIDOrDefault(ctx)
	written := false
	err := s.writeTx(ctx, func(conn *sql.Conn) error {
		var stored *loomv1.WorkflowCheckpoint
		var data []byte
		err := conn.QueryRowContext(ctx,
			`SELECT checkpoint_proto FROM workflow_checkpoints WHERE user_id = ? AND workflow_id = ?`,
			userID, workflowID,
		).Scan(&data)
		switch {
		case errors.Is(err, sql.ErrNoRows):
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
		if _, err := conn.ExecContext(ctx, `
			UPDATE workflow_checkpoints
			SET checkpoint_proto = ?, updated_at = datetime('now')
			WHERE user_id = ? AND workflow_id = ?`,
			data, userID, workflowID,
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

// writeTx runs fn in a transaction that takes the database's write lock when
// it begins (BEGIN IMMEDIATE), and commits it when fn returns nil. A
// transaction that database/sql begins (BeginTx) is deferred: it takes the
// write lock at its first write, so two of them can both read a record
// before either writes it, and the second write then fails or overwrites.
// With the lock taken first, a second writeTx waits at its BEGIN for the
// busy timeout of the connection (5 s in the DSN that the storage backend
// opens the database with) and then reads what the first one committed.
//
// The transaction runs on one connection taken out of the pool for it, since
// BEGIN and COMMIT are plain statements here. When the transaction cannot be
// rolled back, the connection is discarded and not handed back to the pool
// with a transaction open. The rollback does not use ctx's cancellation: a
// caller whose context ended must still leave no lock behind.
func (s *CheckpointStore) writeTx(ctx context.Context, fn func(conn *sql.Conn) error) error {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("failed to take a connection for a write transaction: %w", err)
	}
	defer func() { _ = conn.Close() }()

	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return fmt.Errorf("failed to begin a write transaction: %w", err)
	}
	committed := false
	defer func() {
		if committed {
			return
		}
		if _, err := conn.ExecContext(context.WithoutCancel(ctx), "ROLLBACK"); err != nil {
			_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		}
	}()

	if err := fn(conn); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return fmt.Errorf("failed to commit the write transaction: %w", err)
	}
	committed = true
	return nil
}

// Compile-time checks: CheckpointStore implements checkpoint.CheckpointStore
// and the optional checkpoint.CheckpointClaimer.
var (
	_ checkpoint.CheckpointStore   = (*CheckpointStore)(nil)
	_ checkpoint.CheckpointClaimer = (*CheckpointStore)(nil)
)
