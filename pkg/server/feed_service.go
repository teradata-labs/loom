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

package server

import (
	"context"
	"errors"
	"google.golang.org/grpc"
	"strings"

	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/backends/supabase"
	"github.com/teradata-labs/loom/pkg/feed"
	"github.com/teradata-labs/loom/pkg/types"
)

// FeedServiceImpl implements the loomv1.FeedServiceServer gRPC interface.
// It delegates to the feed.Ledger, derives the author from the authenticated
// principal (never the request body), and enforces per-project read/append
// rights.
type FeedServiceImpl struct {
	loomv1.UnimplementedFeedServiceServer
	ledger *feed.Ledger
	logger *zap.Logger
}

// NewFeedServiceImpl creates a new FeedService gRPC handler.
func NewFeedServiceImpl(ledger *feed.Ledger, logger *zap.Logger) *FeedServiceImpl {
	if logger == nil {
		logger = zap.NewNop()
	}
	return &FeedServiceImpl{ledger: ledger, logger: logger}
}

// AppendFeed commits one event to a project's log.
func (s *FeedServiceImpl) AppendFeed(ctx context.Context, req *loomv1.AppendFeedRequest) (*loomv1.AppendFeedResponse, error) {
	principal, err := requirePrincipal(ctx)
	if err != nil {
		return nil, err
	}
	resp, err := s.ledger.Append(ctx, principal, req)
	if err != nil {
		return nil, s.feedStatusError(ctx, err)
	}
	return resp, nil
}

// ReadFeed returns one page of a project's committed events.
func (s *FeedServiceImpl) ReadFeed(ctx context.Context, req *loomv1.ReadFeedRequest) (*loomv1.ReadFeedResponse, error) {
	principal, err := requirePrincipal(ctx)
	if err != nil {
		return nil, err
	}
	resp, err := s.ledger.Read(ctx, principal, req)
	if err != nil {
		return nil, s.feedStatusError(ctx, err)
	}
	return resp, nil
}

// GrantAccess grants read/append rights on a project to a principal.
func (s *FeedServiceImpl) GrantAccess(ctx context.Context, req *loomv1.GrantAccessRequest) (*loomv1.GrantAccessResponse, error) {
	principal, err := requirePrincipal(ctx)
	if err != nil {
		return nil, err
	}
	if err := s.ledger.GrantAccess(ctx, principal, req.GetProject(), req.GetPrincipal(), req.GetCanRead(), req.GetCanAppend()); err != nil {
		return nil, s.feedStatusError(ctx, err)
	}
	return &loomv1.GrantAccessResponse{Ok: true}, nil
}

// RegisterEvidence durably records an artifact in the project's evidence
// registry. The author is server-derived from the authenticated principal.
func (s *FeedServiceImpl) RegisterEvidence(ctx context.Context, req *loomv1.RegisterEvidenceRequest) (*loomv1.RegisterEvidenceResponse, error) {
	principal, err := requirePrincipal(ctx)
	if err != nil {
		return nil, err
	}
	if err := s.ledger.RegisterEvidence(ctx, principal, feed.Evidence{EvidenceID: req.GetEvidenceId(), Project: req.GetProject(), Version: req.GetVersion(), SHA256: req.GetSha256(), Selector: req.GetSelector(), Content: req.GetContent()}); err != nil {
		return nil, s.feedStatusError(ctx, err)
	}
	return &loomv1.RegisterEvidenceResponse{Ok: true}, nil
}

// requirePrincipal extracts the authenticated principal and refuses both the
// unauthenticated fallback and the caller-supplied x-user-id path: the feed
// only accepts a principal whose JWT was verified by the Supabase
// authenticator, which attaches claims to the context. The legacy x-user-id
// header and the default-user fallback set no claims.
func requirePrincipal(ctx context.Context) (string, error) {
	claims, ok := supabase.JWTFromContext(ctx)
	subject, _ := claims["sub"].(string)
	if !ok || subject == "" || subject != types.UserIDFromContext(ctx) {
		return "", status.Error(codes.Unauthenticated, "verified authentication required")
	}
	return subject, nil
}

// FeedAuditInterceptor runs before JWT and legacy identity interceptors. It
// stamps a request ID and records rejections without trusting unverified claims.
func FeedAuditInterceptor(ledger *feed.Ledger) grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		if !strings.HasPrefix(info.FullMethod, "/loom.v1.FeedService/") {
			return handler(ctx, req)
		}
		ctx = feed.WithRequestID(ctx)
		resp, err := handler(ctx, req)
		if status.Code(err) == codes.Unauthenticated {
			project, op := "", ""
			switch r := req.(type) {
			case *loomv1.AppendFeedRequest:
				project, op = r.GetEvent().GetProjectId(), "append"
			case *loomv1.ReadFeedRequest:
				project, op = r.GetProject(), "read"
			case *loomv1.RegisterEvidenceRequest:
				project, op = r.GetProject(), "register_evidence"
			case *loomv1.GrantAccessRequest:
				project, op = r.GetProject(), "grant_access"
			}
			ledger.Audit(ctx, "", project, op, "", feed.ErrUnauthenticated)
		}
		return resp, err
	}
}

// feedStatusError maps only stable public outcome codes. Storage diagnostics
// are logged server-side with the request ID, never returned to the client.
func (s *FeedServiceImpl) feedStatusError(ctx context.Context, err error) error {
	switch {
	case errors.Is(err, feed.ErrForbidden):
		return status.Error(codes.PermissionDenied, "feed access denied")
	case errors.Is(err, feed.ErrConflict):
		return status.Error(codes.AlreadyExists, "feed immutable content conflict")
	case errors.Is(err, feed.ErrInvalidCursor):
		return status.Error(codes.InvalidArgument, "invalid feed cursor")
	case errors.Is(err, feed.ErrValidation):
		return status.Error(codes.InvalidArgument, err.Error())
	default:
		s.logger.Error("feed storage operation failed", zap.String("request_id", feed.RequestID(ctx)), zap.Error(err))
		return status.Error(codes.Internal, "feed storage operation failed")
	}
}
