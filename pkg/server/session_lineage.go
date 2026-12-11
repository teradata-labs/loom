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
	"strings"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/agent"
	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const maxLineageSessionIDs = 200

func (s *Server) LookupSessionLineage(ctx context.Context, req *loomv1.LookupSessionLineageRequest) (*loomv1.LookupSessionLineageResponse, error) {
	return lookupSessionLineage(ctx, s.sessionStore, req)
}

func (s *MultiAgentServer) LookupSessionLineage(ctx context.Context, req *loomv1.LookupSessionLineageRequest) (*loomv1.LookupSessionLineageResponse, error) {
	return lookupSessionLineage(ctx, s.sessionStore, req)
}

func lookupSessionLineage(ctx context.Context, store agent.SessionStorage, req *loomv1.LookupSessionLineageRequest) (*loomv1.LookupSessionLineageResponse, error) {
	ids := req.GetSessionIds()
	if len(ids) == 0 || len(ids) > maxLineageSessionIDs {
		return nil, status.Errorf(codes.InvalidArgument, "session_ids must contain between 1 and %d IDs", maxLineageSessionIDs)
	}
	for _, id := range ids {
		if strings.TrimSpace(id) == "" || len(id) > 512 {
			return nil, status.Error(codes.InvalidArgument, "session IDs must be nonempty and at most 512 bytes")
		}
	}
	lineageStore, ok := store.(agent.SessionLineageStorage)
	if !ok {
		return nil, status.Error(codes.Unimplemented, "session lineage storage is unavailable")
	}
	records, err := lineageStore.LookupSessionLineage(ctx, ids)
	if err != nil {
		if ctx.Err() != nil {
			return nil, status.FromContextError(ctx.Err()).Err()
		}
		zap.L().Error("session lineage lookup failed", zap.Error(err))
		return nil, status.Error(codes.Internal, "session lineage lookup failed")
	}
	response := &loomv1.LookupSessionLineageResponse{Sessions: make([]*loomv1.SessionLineage, 0, len(ids))}
	for _, id := range ids {
		entry := &loomv1.SessionLineage{SessionId: id, Status: loomv1.SessionLineage_STATUS_UNAVAILABLE}
		if record, found := records[id]; found && !record.ParentUnavailable {
			if record.ParentSessionID == "" {
				entry.Status = loomv1.SessionLineage_STATUS_NO_PARENT_RECORDED
			} else {
				entry.Status = loomv1.SessionLineage_STATUS_PARENT_RECORDED
				entry.ParentSessionId = record.ParentSessionID
			}
		}
		response.Sessions = append(response.Sessions, entry)
	}
	return response, nil
}
