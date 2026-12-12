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

// Package feed defines the durable, append-only project event log that powers
// the human-agent collaboration feed. It is a leaf package (only the generated
// proto and the standard library), mirroring pkg/eventlog and pkg/task, so
// storage backends can implement Store without pulling in heavier packages.
package feed

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/teradata-labs/loom/internal/version"
	"google.golang.org/protobuf/proto"
	"log/slog"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"google.golang.org/protobuf/encoding/protojson"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
)

// ErrConflict is returned when a same-key append carries different content.
var ErrConflict = errors.New("feed immutable content conflict")

// ErrInvalidCursor is returned when a read cursor is not a valid sequence.
var ErrInvalidCursor = errors.New("feed cursor invalid")

// ErrValidation marks a caller-supplied argument error (as opposed to a
// storage failure or a same-key conflict).
var ErrValidation = errors.New("feed validation error")

// ErrForbidden marks an access-control failure: the authenticated principal
// does not hold the required read or append right on the project.
var ErrForbidden = errors.New("feed access denied")

// Event is one committed feed event in storage shape.
type Event struct {
	Project       string
	Seq           int64
	EventID       string
	ContentHash   string
	Author        string
	PrincipalKind string
	DelegationID  string
	RecordedAt    string
	Envelope      []byte // protojson of the full committed event
}

// Receipt is the commit acknowledgment for one append.
type Receipt struct {
	EventID      string
	Seq          int64
	ContentHash  string
	Deduplicated bool
}

// Evidence is one registered artifact (project-scoped). The author is
// server-derived; Content is a JSON payload.
type Evidence struct {
	EvidenceID string
	Project    string
	Version    string
	SHA256     string
	Selector   string
	Author     string
	RecordedAt string
	Content    string
}

// Store is the persistence boundary for the feed ledger. A storage backend
// implements it once its feed migration has run.
type Store interface {
	// Append atomically commits an event: it resolves idempotency and assigns
	// the next per-project sequence in a single transaction. A same-key,
	// same-hash retry returns the existing receipt with Deduplicated=true; a
	// same-key, different-hash append returns ErrConflict.
	Append(ctx context.Context, principal, project, eventID, contentHash, idempotencyKey string, envelope []byte) (*Receipt, error)

	// ReadPage returns committed events for a project with after < seq <= through,
	// ordered by seq ascending, up to limit rows (limit <= 0 means no bound).
	// `through` is the snapshot boundary: events committed after it are not in
	// this page.
	ReadPage(ctx context.Context, principal, project string, after, through int64, limit int32) ([]Event, error)

	// MaxSeq returns the highest committed sequence for a project (0 if none).
	MaxSeq(ctx context.Context, project string) (int64, error)

	// RegisterEvidence durably records an artifact in the project-scoped
	// registry. Identical immutable content may be re-registered; conflicting content is rejected.
	RegisterEvidence(ctx context.Context, principal string, ev Evidence) error

	// ValidateEvidenceRefs checks that every referenced artifact is registered
	// in the same project and that its sha256 matches.
	ValidateEvidenceRefs(ctx context.Context, project string, refs []*loomv1.EvidenceRef) error

	// GrantProjectAccess atomically checks manager rights or creates a new project.
	GrantProjectAccess(ctx context.Context, principal, project, target string, canRead, canAppend bool) error

	// ProjectAccess returns the caller's rights on a project (all false when
	// no row exists). canManage is the owner/grant right, distinct from
	// canAppend.
	ProjectAccess(ctx context.Context, principal, project string) (canRead, canAppend, canManage bool, err error)

	// CursorKey is a durable database-generation-specific secret.
	CursorKey(ctx context.Context) ([]byte, error)
}

// Ledger is the feed business logic over a Store.
type Ledger struct {
	store Store
}

// NewLedger builds a Ledger over the given store.
func NewLedger(store Store) *Ledger {
	return &Ledger{store: store}
}

// Request IDs are generated by the server, never accepted from request bodies.
type requestIDKey struct{}

func RequestID(ctx context.Context) string { id, _ := ctx.Value(requestIDKey{}).(string); return id }
func WithRequestID(ctx context.Context) context.Context {
	if RequestID(ctx) != "" {
		return ctx
	}
	id, err := NewEventID()
	if err != nil {
		return ctx
	}
	return context.WithValue(ctx, requestIDKey{}, "req_"+strings.TrimPrefix(id, "evt_"))
}
func (l *Ledger) Audit(ctx context.Context, principal, project, operation, eventID string, err error) {
	outcome, code := "ok", ""
	switch {
	case err == nil:
	case errors.Is(err, ErrForbidden):
		outcome, code = "denied", "forbidden"
	case errors.Is(err, ErrConflict):
		outcome, code = "conflict", "conflict"
	case errors.Is(err, ErrValidation):
		outcome, code = "denied", "invalid_argument"
	case errors.Is(err, ErrInvalidCursor):
		outcome, code = "denied", "invalid_cursor"
	case errors.Is(err, ErrUnauthenticated):
		outcome, code = "denied", "unauthenticated"
	default:
		outcome, code = "error", "internal"
	}
	// Reuse the existing structured-logging/observability path instead of a
	// bespoke audit table. task_history already provides durable task-scoped
	// audit; operational audit belongs in the log stream with the request id.
	attrs := []any{
		"operation", operation,
		"project", project,
		"principal", principal,
		"event_id", eventID,
		"outcome", outcome,
		"error_code", code,
		"request_id", RequestID(ctx),
	}
	if outcome == "ok" {
		slog.Debug("feed operation", attrs...)
	} else {
		slog.Warn("feed operation denied or failed", attrs...)
	}
}

var ErrUnauthenticated = errors.New("feed authentication required")

func validProject(project string) bool {
	return project != "" && len(project) <= 256 && ValidSelector(project)
}

// ValidDigest requires canonical lower-case SHA-256.
func ValidDigest(digest string) bool {
	if len(digest) != 64 || digest != strings.ToLower(digest) {
		return false
	}
	_, err := hex.DecodeString(digest)
	return err == nil
}

// ValidSelector treats the selector as an opaque, bounded identifier. Empty
// denotes the whole registered artifact; a reference must match it exactly.
func ValidSelector(selector string) bool {
	return len(selector) <= 1024 && utf8.ValidString(selector) && strings.IndexFunc(selector, unicode.IsControl) == -1
}
func ValidateEvidence(ev Evidence) error {
	if ev.EvidenceID == "" || !validProject(ev.Project) || ev.Version == "" || !ValidDigest(ev.SHA256) || !ValidSelector(ev.Selector) || !json.Valid([]byte(ev.Content)) {
		return fmt.Errorf("%w: evidence requires ID, project, version, canonical SHA-256, valid selector and JSON content", ErrValidation)
	}
	// The digest attests the exact registered UTF-8 content, not a mutable URL
	// or a caller's assertion about an external artifact.
	sum := sha256.Sum256([]byte(ev.Content))
	if hex.EncodeToString(sum[:]) != ev.SHA256 {
		return fmt.Errorf("%w: evidence digest does not match content", ErrValidation)
	}
	return nil
}
func (l *Ledger) RegisterEvidence(ctx context.Context, principal string, ev Evidence) (err error) {
	ctx = WithRequestID(ctx)
	defer func() { l.Audit(ctx, principal, ev.Project, "register_evidence", ev.EvidenceID, err) }()
	if err = ValidateEvidence(ev); err != nil {
		return err
	}
	ev.Author = principal
	return l.store.RegisterEvidence(ctx, principal, ev)
}

// GrantAccess requires manager rights. A verified caller can atomically
// create a previously unknown project by granting themselves ownership.
func (l *Ledger) GrantAccess(ctx context.Context, principal, project, target string, canRead, canAppend bool) (err error) {
	ctx = WithRequestID(ctx)
	defer func() { l.Audit(ctx, principal, project, "grant_access", target, err) }()
	if principal == "" || !validProject(project) || target == "" {
		return fmt.Errorf("%w: project and principal required", ErrValidation)
	}
	return l.store.GrantProjectAccess(ctx, principal, project, target, canRead, canAppend)
}

// ContentHash returns the canonical sha256 of an event's client-supplied
// fields. Server-assigned fields are excluded, and the JSON is key-sorted, so
// a retry hashes identically regardless of field or payload-key ordering.
func ContentHash(event *loomv1.FeedEvent) (string, error) {
	refs := make([]map[string]string, 0, len(event.EvidenceRefs))
	for _, r := range event.EvidenceRefs {
		refs = append(refs, map[string]string{
			"evidence_id": r.EvidenceId,
			"version":     r.Version,
			"sha256":      r.Sha256,
			"selector":    r.Selector,
		})
	}
	sort.Slice(refs, func(i, j int) bool {
		ai, _ := json.Marshal(refs[i])
		aj, _ := json.Marshal(refs[j])
		return string(ai) < string(aj)
	})

	related := append([]string(nil), event.RelatedEventIds...)
	sort.Strings(related)

	canonical := map[string]any{
		"schema_version":       event.SchemaVersion,
		"payload_version":      event.PayloadVersion,
		"project_id":           event.ProjectId,
		"event_type":           event.EventType,
		"occurred_at":          event.OccurredAt,
		"producer_instance_id": event.ProducerInstanceId,
		"correlation_id":       event.CorrelationId,
		"run_id":               event.RunId,
		"parent_event_id":      event.ParentEventId,
		"is_root":              event.IsRoot,
		"related_event_ids":    related,
		"action_id":            event.ActionId,
		"target_revision":      event.TargetRevision,
		"evidence_refs":        refs,
		"supersedes_event_id":  event.SupersedesEventId,
		"mode":                 event.Mode,
	}
	if event.Payload != nil {
		canonical["payload"] = event.Payload.AsMap()
	}
	raw, err := json.Marshal(canonical)
	if err != nil {
		return "", fmt.Errorf("canonicalize event for content hash: %w", err)
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

// NewEventID returns a server-assigned event id (evt_ + 32 hex chars).
func NewEventID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("generate event id: %w", err)
	}
	return "evt_" + hex.EncodeToString(b[:]), nil
}

// Cursors bind the replay boundary to the principal, project, and persistent
// ledger key. The signature is checked before any cursor position is used.
type cursorState struct {
	Version            int
	Project, Principal string
	After, Snapshot    int64
}

func decodeCursor(key []byte, cursor, project, principal string) (int64, int64, error) {
	if cursor == "" {
		return 0, 0, nil
	}
	if len(cursor) > 8192 {
		return 0, 0, ErrInvalidCursor
	}
	payload, sig, ok := strings.Cut(cursor, ".")
	if !ok {
		return 0, 0, ErrInvalidCursor
	}
	raw, err := base64.RawURLEncoding.DecodeString(payload)
	if err != nil {
		return 0, 0, ErrInvalidCursor
	}
	mac, err := base64.RawURLEncoding.DecodeString(sig)
	if err != nil {
		return 0, 0, ErrInvalidCursor
	}
	h := hmac.New(sha256.New, key)
	h.Write(raw)
	if !hmac.Equal(mac, h.Sum(nil)) {
		return 0, 0, ErrInvalidCursor
	}
	var state cursorState
	if json.Unmarshal(raw, &state) != nil || state.Version != 1 || state.Project != project || state.Principal != principal || state.After < 0 || state.Snapshot < state.After {
		return 0, 0, ErrInvalidCursor
	}
	return state.After, state.Snapshot, nil
}
func encodeCursor(key []byte, project, principal string, after, snapshot int64) string {
	raw, _ := json.Marshal(cursorState{1, project, principal, after, snapshot})
	h := hmac.New(sha256.New, key)
	h.Write(raw)
	return base64.RawURLEncoding.EncodeToString(raw) + "." + base64.RawURLEncoding.EncodeToString(h.Sum(nil))
}

// Append validates and commits one event. The author is server-derived from
// principal and never read from the event body.
func (l *Ledger) Append(ctx context.Context, principal string, req *loomv1.AppendFeedRequest) (resp *loomv1.AppendFeedResponse, err error) {
	ctx = WithRequestID(ctx)
	project := ""
	if req != nil && req.Event != nil {
		project = req.Event.ProjectId
	}
	defer func() {
		id := ""
		if resp != nil && resp.Receipt != nil {
			id = resp.Receipt.EventId
		}
		l.Audit(ctx, principal, project, "append", id, err)
	}()
	if req == nil || req.Event == nil {
		return nil, fmt.Errorf("%w: event is required", ErrValidation)
	}
	ev := proto.Clone(req.Event).(*loomv1.FeedEvent)
	if !validProject(ev.ProjectId) {
		return nil, fmt.Errorf("%w: event.project_id is required", ErrValidation)
	}
	if ev.EventType == "" {
		return nil, fmt.Errorf("%w: event.event_type is required", ErrValidation)
	}
	if ev.SchemaVersion != 1 || ev.PayloadVersion <= 0 {
		return nil, fmt.Errorf("%w: unsupported schema or payload version", ErrValidation)
	}
	if req.IdempotencyKey == "" {
		return nil, fmt.Errorf("%w: idempotency_key is required", ErrValidation)
	}
	if ev.AuthorPrincipalId != "" || ev.PrincipalKind != "" || ev.DelegationId != "" {
		return nil, fmt.Errorf("%w: author fields are server-assigned and must be empty", ErrValidation)
	}

	for _, ref := range ev.EvidenceRefs {
		if ref == nil || ref.EvidenceId == "" || ref.Version == "" || !ValidDigest(ref.Sha256) || !ValidSelector(ref.Selector) {
			return nil, fmt.Errorf("%w: malformed evidence reference", ErrValidation)
		}
	}
	hash, err := ContentHash(ev)
	if err != nil {
		return nil, err
	}
	eventID, err := NewEventID()
	if err != nil {
		return nil, err
	}
	ev.EventId = eventID
	ev.ProjectSeq = ""
	ev.RecordedAt = ""
	ev.ContentHash = ""
	envelope, err := protojson.Marshal(ev)
	if err != nil {
		return nil, fmt.Errorf("marshal event envelope: %w", err)
	}

	receipt, err := l.store.Append(ctx, principal, ev.ProjectId, eventID, hash, req.IdempotencyKey, envelope)
	if err != nil {
		return nil, err
	}
	return &loomv1.AppendFeedResponse{
		Ok:                   true,
		Deduplicated:         receipt.Deduplicated,
		EffectivePrincipalId: principal,
		Receipt: &loomv1.FeedReceipt{
			EventId:         receipt.EventID,
			ProjectSeq:      strconv.FormatInt(receipt.Seq, 10),
			ContentHash:     receipt.ContentHash,
			RecordingStatus: "persisted",
		},
	}, nil
}

// Read returns one page of a project's committed events in sequence order.
func (l *Ledger) Read(ctx context.Context, principal string, req *loomv1.ReadFeedRequest) (resp *loomv1.ReadFeedResponse, err error) {
	ctx = WithRequestID(ctx)
	project := ""
	if req != nil {
		project = req.Project
	}
	defer func() { l.Audit(ctx, principal, project, "read", "", err) }()
	if req == nil || !validProject(req.Project) {
		return nil, fmt.Errorf("%w: project is required", ErrValidation)
	}
	// Access control: the principal must hold read rights on the project.
	canRead, _, _, err := l.store.ProjectAccess(ctx, principal, req.Project)
	if err != nil {
		return nil, err
	}
	if !canRead {
		return nil, ErrForbidden
	}
	key, err := l.store.CursorKey(ctx)
	if err != nil {
		return nil, err
	}
	if len(key) != 32 {
		return nil, fmt.Errorf("invalid database cursor key")
	}
	after, snapshot, err := decodeCursor(key, req.Cursor, req.Project, principal)
	if err != nil {
		return nil, err
	}
	limit := req.Limit
	if limit <= 0 {
		limit = 50
	}
	if limit > 100 {
		limit = 100
	}

	// Snapshot boundary: capture a fresh high-water mark only when starting
	// (empty cursor) or when the previous snapshot was fully consumed
	// (after == snapshot). Otherwise the boundary carried in the cursor is
	// preserved across pages, so an event committed mid-replay appears on the
	// next refresh, never inside the in-flight replay.
	maxSeq, err := l.store.MaxSeq(ctx, req.Project)
	if err != nil {
		return nil, err
	}
	if snapshot > maxSeq || after > maxSeq {
		return nil, ErrInvalidCursor
	}
	if after == snapshot {
		snapshot = maxSeq
	}
	events, err := l.store.ReadPage(ctx, principal, req.Project, after, snapshot, limit)
	if err != nil {
		return nil, err
	}

	out := make([]*loomv1.FeedEvent, 0, len(events))
	lastSeq := after
	for _, e := range events {
		if e.Seq != lastSeq+1 {
			return nil, fmt.Errorf("noncontiguous stored feed sequence")
		}
		var ev loomv1.FeedEvent
		if err := protojson.Unmarshal(e.Envelope, &ev); err != nil {
			return nil, fmt.Errorf("decode committed event %s: %w", e.EventID, err)
		}
		ev.ProjectSeq = strconv.FormatInt(e.Seq, 10)
		ev.RecordedAt = e.RecordedAt
		ev.ContentHash = e.ContentHash
		ev.AuthorPrincipalId = e.Author
		ev.PrincipalKind = e.PrincipalKind
		ev.DelegationId = e.DelegationID
		out = append(out, &ev)
		lastSeq = e.Seq
	}

	// Carry both the last-seen sequence and the snapshot boundary through
	// pagination and across an empty refresh.
	if lastSeq < snapshot && len(events) < int(limit) {
		return nil, fmt.Errorf("noncontiguous stored feed coverage")
	}
	nextCursor := encodeCursor(key, req.Project, principal, lastSeq, snapshot)
	hasMore := int64(len(events)) == int64(limit) && lastSeq < snapshot

	var firstSeq, lastSeqStr string
	if len(out) > 0 {
		firstSeq = out[0].ProjectSeq
		lastSeqStr = out[len(out)-1].ProjectSeq
	}

	return &loomv1.ReadFeedResponse{
		Ok:                   true,
		EffectivePrincipalId: principal, RequestId: RequestID(ctx), ServerBuild: version.Get(), ReplayFloor: "1",
		ProjectId:             req.Project,
		Events:                out,
		NextCursor:            nextCursor,
		HasMore:               hasMore,
		SnapshotHighWatermark: strconv.FormatInt(snapshot, 10),
		Coverage: &loomv1.FeedCoverage{
			Contiguous: true,
			FirstSeq:   firstSeq,
			LastSeq:    lastSeqStr,
			EventCount: int64(len(out)),
		},
	}, nil
}
