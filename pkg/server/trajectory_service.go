package server

import (
	"context"
	"encoding/json"
	"errors"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/eventlog"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// TrajectoryService exposes the archive independently of the recovery log.
// Each call verifies a bearer and operator-provisioned project binding, even
// when the surrounding server allows optional or legacy user-id authentication.
type TrajectoryService struct {
	loomv1.UnimplementedTrajectoryServiceServer
	store    eventlog.TrajectoryStore
	auth     *Authenticator
	bindings map[string]map[string]bool
}

func NewTrajectoryService(store eventlog.TrajectoryStore, auth *Authenticator, bindingsJSON string) (*TrajectoryService, error) {
	if store == nil || auth == nil {
		return nil, eventlog.ErrTrajectoryDenied
	}
	var input map[string][]string
	if json.Unmarshal([]byte(bindingsJSON), &input) != nil || len(input) == 0 {
		return nil, eventlog.ErrTrajectoryInvalid
	}
	bindings := map[string]map[string]bool{}
	for owner, projects := range input {
		if validateUserID(owner) != nil || owner == "" || len(projects) == 0 {
			return nil, eventlog.ErrTrajectoryInvalid
		}
		bindings[owner] = map[string]bool{}
		for _, p := range projects {
			if !eventlog.ValidTrajectoryProject(p) {
				return nil, eventlog.ErrTrajectoryInvalid
			}
			bindings[owner][p] = true
		}
	}
	return &TrajectoryService{store: store, auth: auth, bindings: bindings}, nil
}
func (s *TrajectoryService) owner(ctx context.Context, p string) (string, error) {
	token := bearerFromContext(ctx)
	if token == "" {
		return "", status.Error(codes.Unauthenticated, "bearer token required")
	}
	claims, err := s.auth.ValidateToken(token)
	if err != nil {
		return "", status.Error(codes.Unauthenticated, "invalid bearer token")
	}
	owner, err := claims.GetSubject()
	if err != nil || owner == "" || validateUserID(owner) != nil {
		return "", status.Error(codes.Unauthenticated, "invalid token subject")
	}
	if !eventlog.ValidTrajectoryProject(p) {
		return "", status.Error(codes.InvalidArgument, "invalid project")
	}
	if !s.bindings[owner][p] {
		return "", status.Error(codes.PermissionDenied, "trajectory access denied")
	}
	return owner, nil
}
func trajectoryError(err error) error {
	if err == nil {
		return nil
	}
	switch {
	case errors.Is(err, eventlog.ErrTrajectoryInvalid):
		return status.Error(codes.InvalidArgument, "invalid trajectory request")
	case errors.Is(err, eventlog.ErrTrajectoryGap):
		return status.Error(codes.FailedPrecondition, err.Error())
	case errors.Is(err, eventlog.ErrTrajectoryConflict):
		return status.Error(codes.AlreadyExists, "trajectory content or metadata conflict")
	case errors.Is(err, eventlog.ErrTrajectoryNotFound):
		return status.Error(codes.NotFound, "trajectory not found")
	case errors.Is(err, eventlog.ErrTrajectoryDenied):
		return status.Error(codes.PermissionDenied, "trajectory access denied")
	case errors.Is(err, eventlog.ErrTrajectoryTooLarge):
		return status.Error(codes.ResourceExhausted, "trajectory payload too large")
	default:
		return status.Error(codes.Internal, "trajectory operation failed")
	}
}
func outputMeta(m eventlog.TrajectoryMetadata) *loomv1.TrajectoryMetadata {
	o := &loomv1.TrajectoryMetadata{Project: m.Project, TraceId: m.TraceID, SourceInstanceId: m.SourceInstanceID, SourceSessionId: m.SourceSessionID, RootSourceSessionId: m.RootSourceSessionID, SourceFormatVersion: m.SourceFormatVersion, SchemaVersion: m.SchemaVersion, HeaderJson: m.HeaderJSON, InheritedEventCount: m.InheritedEventCount, RootTraceId: m.RootTraceID, NextSeq: m.NextSeq, CreatedAt: m.CreatedAt, UpdatedAt: m.UpdatedAt}
	if m.ParentSourceSessionID != "" {
		o.ParentSourceSessionId = &m.ParentSourceSessionID
	}
	if m.LoomSessionID != "" {
		o.LoomSessionId = &m.LoomSessionID
	}
	return o
}

// The former import endpoint is intentionally disabled. Only Loom writes traces.
func (s *TrajectoryService) AppendTrajectory(ctx context.Context, r *loomv1.AppendTrajectoryRequest) (*loomv1.AppendTrajectoryResponse, error) {
	if _, err := s.owner(ctx, r.GetMetadata().GetProject()); err != nil {
		return nil, err
	}
	return nil, status.Error(codes.PermissionDenied, "trajectory archive is read-only")
}
func (s *TrajectoryService) GetTrajectory(ctx context.Context, r *loomv1.GetTrajectoryRequest) (*loomv1.GetTrajectoryResponse, error) {
	owner, e := s.owner(ctx, r.GetProject())
	if e != nil {
		return nil, e
	}
	m, e := s.store.Get(ctx, owner, r.Project, r.TraceId)
	if e != nil {
		return nil, trajectoryError(e)
	}
	return &loomv1.GetTrajectoryResponse{Metadata: outputMeta(m)}, nil
}
func (s *TrajectoryService) ListTrajectories(ctx context.Context, r *loomv1.ListTrajectoriesRequest) (*loomv1.ListTrajectoriesResponse, error) {
	owner, e := s.owner(ctx, r.GetProject())
	if e != nil {
		return nil, e
	}
	a, e := s.store.List(ctx, owner, r.Project, r.RootTraceId, r.Cursor, int(r.Limit))
	if e != nil {
		return nil, trajectoryError(e)
	}
	out := &loomv1.ListTrajectoriesResponse{NextCursor: a.NextCursor, HasMore: a.HasMore}
	for _, m := range a.Trajectories {
		out.Trajectories = append(out.Trajectories, outputMeta(m))
	}
	return out, nil
}
func (s *TrajectoryService) ReadTrajectory(ctx context.Context, r *loomv1.ReadTrajectoryRequest) (*loomv1.ReadTrajectoryResponse, error) {
	owner, e := s.owner(ctx, r.GetProject())
	if e != nil {
		return nil, e
	}
	a, e := s.store.ReadPage(ctx, owner, r.Project, r.TraceId, r.Cursor, int(r.Limit))
	if e != nil {
		return nil, trajectoryError(e)
	}
	out := &loomv1.ReadTrajectoryResponse{Metadata: outputMeta(a.Metadata), NextCursor: a.NextCursor, HasMore: a.HasMore, SnapshotHighWatermark: a.SnapshotHighWatermark, Coverage: a.Coverage}
	for _, v := range a.Events {
		out.Events = append(out.Events, &loomv1.TrajectoryEvent{SourceSeq: v.SourceSeq, EventType: v.EventType, OccurredAtMs: v.OccurredAtMS, EventJson: v.EventJSON, ContentHash: v.ContentHash, RecordedAt: v.RecordedAt, EventId: v.EventID})
	}
	return out, nil
}
