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
	"crypto/rand"
	"database/sql"
	"fmt"
	"google.golang.org/protobuf/encoding/protojson"
	"time"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/internal/sqlitedriver"
	"github.com/teradata-labs/loom/pkg/feed"
)

// FeedStore implements feed.Store using SQLite. Idempotency is scoped to
// (principal, project, idempotency_key); the per-project sequence is assigned
// atomically inside the same transaction as the event insert.
type FeedStore struct {
	db *sql.DB
}

// NewFeedStore creates a new SQLite-backed feed ledger store.
func NewFeedStore(db *sql.DB) *FeedStore {
	return &FeedStore{db: db}
}

// Compile-time interface check.
var _ feed.Store = (*FeedStore)(nil)

// beginWrite acquires SQLite's write reservation before any authorization or
// read-modify-write operation. This works across pools, processes and drivers.
func (s *FeedStore) beginWrite(ctx context.Context) (*sql.Tx, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	if _, err = tx.ExecContext(ctx, "UPDATE feed_metadata SET id=id WHERE id=1"); err != nil {
		_ = tx.Rollback()
		return nil, err
	}
	return tx, nil
}

func retryFeedWrite(ctx context.Context, write func() error) error {
	const maxAttempts = 10
	for attempt := 1; ; attempt++ {
		err := write()
		if err == nil || !sqlitedriver.IsBusy(err) || attempt >= maxAttempts {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Duration(attempt) * 5 * time.Millisecond):
		}
	}
}

type feedQueryer interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func projectAccess(ctx context.Context, q feedQueryer, principal, project string) (bool, bool, bool, error) {
	if principal == "" {
		return false, false, false, nil
	}
	var r, a, m int
	err := q.QueryRowContext(ctx, "SELECT a.can_read,a.can_append,a.can_manage FROM feed_project_acl a JOIN feed_projects p ON p.project=a.project WHERE a.project=? AND a.principal=? AND p.quarantined=0", project, principal).Scan(&r, &a, &m)
	if err == sql.ErrNoRows {
		return false, false, false, nil
	}
	if err != nil {
		return false, false, false, fmt.Errorf("read project access: %w", err)
	}
	return r == 1, a == 1, m == 1, nil
}
func (s *FeedStore) CursorKey(ctx context.Context) ([]byte, error) {
	var key []byte
	if err := s.db.QueryRowContext(ctx, "SELECT cursor_key FROM feed_metadata WHERE id=1").Scan(&key); err != nil {
		return nil, err
	}
	if len(key) != 0 {
		return key, nil
	}
	// Generate the HMAC key with the OS CSPRNG. A conditional write means a
	// racing reader cannot replace the winner's key.
	candidate := make([]byte, 32)
	if _, err := rand.Read(candidate); err != nil {
		return nil, err
	}
	if err := retryFeedWrite(ctx, func() error {
		_, err := s.db.ExecContext(ctx, "UPDATE feed_metadata SET cursor_key=? WHERE id=1 AND length(cursor_key)=0", candidate)
		return err
	}); err != nil {
		return nil, err
	}
	err := s.db.QueryRowContext(ctx, "SELECT cursor_key FROM feed_metadata WHERE id=1").Scan(&key)
	return key, err
}

func (s *FeedStore) Append(ctx context.Context, principal, project, eventID, contentHash, idempotencyKey string, envelope []byte) (*feed.Receipt, error) {
	// SQLite's busy_timeout does not resolve SQLITE_BUSY_SNAPSHOT, which a
	// deferred transaction hits when its snapshot is stale by the time it first
	// writes. Retry the complete transaction on busy contention with a bounded,
	// increasing backoff; every other error (conflict, validation, storage)
	// short-circuits immediately.
	const maxAttempts = 10
	for attempt := 1; ; attempt++ {
		receipt, err := s.appendOnce(ctx, principal, project, eventID, contentHash, idempotencyKey, envelope)
		if err == nil || !sqlitedriver.IsBusy(err) || attempt >= maxAttempts {
			return receipt, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(time.Duration(attempt) * 5 * time.Millisecond):
		}
	}
}

func (s *FeedStore) appendOnce(ctx context.Context, principal, project, eventID, contentHash, idempotencyKey string, envelope []byte) (*feed.Receipt, error) {
	tx, err := s.beginWrite(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin feed append transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	// Authorization and evidence validity are checked inside this same reserved
	// transaction, so revocation or registration cannot race the committing write.
	_, canAppend, _, err := projectAccess(ctx, tx, principal, project)
	if err != nil {
		return nil, err
	}
	if !canAppend {
		return nil, feed.ErrForbidden
	}
	var event loomv1.FeedEvent
	if err := protojson.Unmarshal(envelope, &event); err != nil {
		return nil, fmt.Errorf("%w: invalid event envelope", feed.ErrValidation)
	}
	if event.ProjectId != project {
		return nil, fmt.Errorf("%w: event project mismatch", feed.ErrValidation)
	}
	if err := validateEvidenceRefs(ctx, tx, project, event.EvidenceRefs); err != nil {
		return nil, err
	}

	// Resolve idempotency before assigning a sequence.
	var existingEventID, existingHash string
	err = tx.QueryRowContext(ctx,
		`SELECT event_id, content_hash FROM feed_idempotency
		 WHERE principal = ? AND project = ? AND idempotency_key = ?`,
		principal, project, idempotencyKey,
	).Scan(&existingEventID, &existingHash)
	switch {
	case err == nil:
		if existingHash != contentHash {
			return nil, feed.ErrConflict
		}
		// Same key, same content: return the original receipt.
		r, err := s.receiptByEventID(ctx, tx, existingEventID)
		if err != nil {
			return nil, err
		}
		r.Deduplicated = true
		return r, nil
	case err != sql.ErrNoRows:
		return nil, fmt.Errorf("resolve feed idempotency: %w", err)
	}

	// Assign the next per-project sequence.
	var maxSeq sql.NullInt64
	if err := tx.QueryRowContext(ctx, `SELECT MAX(seq) FROM feed_events WHERE project = ?`, project).Scan(&maxSeq); err != nil {
		return nil, fmt.Errorf("read feed max seq: %w", err)
	}
	seq := int64(1)
	if maxSeq.Valid {
		seq = maxSeq.Int64 + 1
	}

	if _, err := tx.ExecContext(ctx,
		`INSERT INTO feed_events (project, seq, event_id, content_hash, author, principal_kind, delegation_id, recorded_at, envelope)
		 VALUES (?, ?, ?, ?, ?, 'authenticated_principal', '', strftime('%Y-%m-%dT%H:%M:%fZ', 'now'), ?)`,
		project, seq, eventID, contentHash, principal, string(envelope),
	); err != nil {
		return nil, fmt.Errorf("insert feed event: %w", err)
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO feed_idempotency (principal, project, idempotency_key, event_id, content_hash)
		 VALUES (?, ?, ?, ?, ?)`,
		principal, project, idempotencyKey, eventID, contentHash,
	); err != nil {
		return nil, fmt.Errorf("insert feed idempotency mapping: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit feed append: %w", err)
	}
	return &feed.Receipt{EventID: eventID, Seq: seq, ContentHash: contentHash}, nil
}

func (s *FeedStore) receiptByEventID(ctx context.Context, tx *sql.Tx, eventID string) (*feed.Receipt, error) {
	var seq int64
	var hash string
	if err := tx.QueryRowContext(ctx,
		`SELECT seq, content_hash FROM feed_events WHERE event_id = ?`, eventID,
	).Scan(&seq, &hash); err != nil {
		return nil, fmt.Errorf("read existing feed event %s: %w", eventID, err)
	}
	return &feed.Receipt{EventID: eventID, Seq: seq, ContentHash: hash}, nil
}

func (s *FeedStore) ReadPage(ctx context.Context, principal, project string, after, through int64, limit int32) ([]feed.Event, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	canRead, _, _, err := projectAccess(ctx, tx, principal, project)
	if err != nil {
		return nil, err
	}
	if !canRead {
		return nil, feed.ErrForbidden
	}
	q := `SELECT project, seq, event_id, content_hash, author, principal_kind, delegation_id, recorded_at, envelope
	      FROM feed_events WHERE project = ? AND seq > ? AND seq <= ? ORDER BY seq ASC`
	args := []any{project, after, through}
	if limit > 0 {
		q += " LIMIT ?"
		args = append(args, limit)
	}
	rows, err := tx.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("read feed page: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []feed.Event
	for rows.Next() {
		var e feed.Event
		if err := rows.Scan(&e.Project, &e.Seq, &e.EventID, &e.ContentHash, &e.Author, &e.PrincipalKind, &e.DelegationID, &e.RecordedAt, &e.Envelope); err != nil {
			return nil, fmt.Errorf("scan feed event: %w", err)
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read feed page: %w", err)
	}
	return out, nil
}

func (s *FeedStore) MaxSeq(ctx context.Context, project string) (int64, error) {
	var maxSeq sql.NullInt64
	if err := s.db.QueryRowContext(ctx, `SELECT MAX(seq) FROM feed_events WHERE project = ?`, project).Scan(&maxSeq); err != nil {
		return 0, fmt.Errorf("read feed max seq: %w", err)
	}
	if !maxSeq.Valid {
		return 0, nil
	}
	return maxSeq.Int64, nil
}

func (s *FeedStore) RegisterEvidence(ctx context.Context, principal string, ev feed.Evidence) error {
	if err := feed.ValidateEvidence(ev); err != nil {
		return err
	}
	return retryFeedWrite(ctx, func() error {
		tx, err := s.beginWrite(ctx)
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback() }()
		_, canAppend, _, err := projectAccess(ctx, tx, principal, ev.Project)
		if err != nil {
			return err
		}
		if !canAppend {
			return feed.ErrForbidden
		}
		var digest, selector, content string
		err = tx.QueryRowContext(ctx, `SELECT sha256,selector,content FROM feed_evidence WHERE project=? AND evidence_id=? AND version=?`, ev.Project, ev.EvidenceID, ev.Version).Scan(&digest, &selector, &content)
		if err == nil {
			if digest != ev.SHA256 || selector != ev.Selector || content != ev.Content {
				return feed.ErrConflict
			}
			return tx.Commit()
		}
		if err != sql.ErrNoRows {
			return fmt.Errorf("lookup evidence: %w", err)
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO feed_evidence (evidence_id,project,version,sha256,selector,author,recorded_at,content)
  VALUES (?,?,?,?,?,?,strftime('%Y-%m-%dT%H:%M:%fZ','now'),?)`, ev.EvidenceID, ev.Project, ev.Version, ev.SHA256, ev.Selector, principal, ev.Content); err != nil {
			return fmt.Errorf("register evidence: %w", err)
		}
		return tx.Commit()
	})
}
func (s *FeedStore) ValidateEvidenceRefs(ctx context.Context, project string, refs []*loomv1.EvidenceRef) error {
	return validateEvidenceRefs(ctx, s.db, project, refs)
}
func validateEvidenceRefs(ctx context.Context, q feedQueryer, project string, refs []*loomv1.EvidenceRef) error {
	for _, r := range refs {
		if r == nil || r.EvidenceId == "" || r.Version == "" || !feed.ValidDigest(r.Sha256) || !feed.ValidSelector(r.Selector) {
			return fmt.Errorf("%w: malformed evidence reference", feed.ErrValidation)
		}
		var digest, selector, content string
		err := q.QueryRowContext(ctx, `SELECT sha256,selector,content FROM feed_evidence WHERE project=? AND evidence_id=? AND version=?`, project, r.EvidenceId, r.Version).Scan(&digest, &selector, &content)
		if err == sql.ErrNoRows {
			return fmt.Errorf("%w: evidence reference unavailable", feed.ErrValidation)
		}
		if err != nil {
			return fmt.Errorf("lookup evidence: %w", err)
		}
		if r.Sha256 != digest || r.Selector != selector {
			return fmt.Errorf("%w: evidence reference unavailable", feed.ErrValidation)
		}
		if err := feed.ValidateEvidence(feed.Evidence{EvidenceID: r.EvidenceId, Project: project, Version: r.Version, SHA256: digest, Selector: selector, Content: content}); err != nil {
			return fmt.Errorf("%w: evidence reference unavailable", feed.ErrValidation)
		}
	}
	return nil
}

func (s *FeedStore) GrantProjectAccess(ctx context.Context, principal, project, target string, canRead, canAppend bool) error {
	if principal == "" || project == "" || target == "" {
		return feed.ErrValidation
	}
	return retryFeedWrite(ctx, func() error {
		tx, err := s.beginWrite(ctx)
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback() }()
		_, _, manage, err := projectAccess(ctx, tx, principal, project)
		if err != nil {
			return err
		}
		if !manage {
			if target != principal {
				return feed.ErrForbidden
			}
			// INSERT is a unique atomic claim. Migration reserved historical projects,
			// including those with no ACL, so a stranger cannot take them over.
			res, err := tx.ExecContext(ctx, `INSERT INTO feed_projects(project) VALUES (?) ON CONFLICT(project) DO NOTHING`, project)
			if err != nil {
				return err
			}
			n, err := res.RowsAffected()
			if err != nil {
				return err
			}
			if n != 1 {
				return feed.ErrForbidden
			}
			if _, err = tx.ExecContext(ctx, `INSERT INTO feed_project_acl(project,principal,can_read,can_append,can_manage) VALUES(?,?,1,1,1)`, project, principal); err != nil {
				return err
			}
			return tx.Commit()
		}
		if target == principal {
			return fmt.Errorf("%w: an owner cannot grant access to themselves", feed.ErrValidation)
		}
		// Preserve any existing manager; no API call can demote an owner.
		if _, err = tx.ExecContext(ctx, `INSERT INTO feed_project_acl(project,principal,can_read,can_append,can_manage) VALUES(?,?,?,?,0)
    ON CONFLICT(project,principal) DO UPDATE SET can_read=excluded.can_read,can_append=excluded.can_append WHERE feed_project_acl.can_manage=0`, project, target, canRead, canAppend); err != nil {
			return err
		}
		return tx.Commit()
	})
}

func (s *FeedStore) ProjectAccess(ctx context.Context, principal, project string) (bool, bool, bool, error) {
	return projectAccess(ctx, s.db, principal, project)
}
