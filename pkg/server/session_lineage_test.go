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
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/grpc-ecosystem/grpc-gateway/v2/runtime"
	"github.com/stretchr/testify/require"
	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/agent"
	"github.com/teradata-labs/loom/pkg/observability"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/encoding/protojson"
)

func TestLookupSessionLineage(t *testing.T) {
	store, err := agent.NewSessionStore(filepath.Join(t.TempDir(), "sessions.db"), observability.NewNoOpTracer())
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	now := time.Now()
	save := func(user, id, parent string) {
		t.Helper()
		require.NoError(t, store.SaveSession(ctxFor(user), &agent.Session{
			ID: id, ParentSessionID: parent, Context: map[string]interface{}{}, CreatedAt: now, UpdatedAt: now,
		}))
	}
	save("a", "parent", "")
	save("a", "child", "parent")
	save("b", "foreign", "")
	save("a", "foreign-parent-child", "foreign")

	request := &loomv1.LookupSessionLineageRequest{SessionIds: []string{"child", "parent", "missing", "foreign", "foreign-parent-child", "child"}}
	want := []*loomv1.SessionLineage{
		{SessionId: "child", Status: loomv1.SessionLineage_STATUS_PARENT_RECORDED, ParentSessionId: "parent"},
		{SessionId: "parent", Status: loomv1.SessionLineage_STATUS_NO_PARENT_RECORDED},
		{SessionId: "missing", Status: loomv1.SessionLineage_STATUS_UNAVAILABLE},
		{SessionId: "foreign", Status: loomv1.SessionLineage_STATUS_UNAVAILABLE},
		{SessionId: "foreign-parent-child", Status: loomv1.SessionLineage_STATUS_UNAVAILABLE},
		{SessionId: "child", Status: loomv1.SessionLineage_STATUS_PARENT_RECORDED, ParentSessionId: "parent"},
	}
	for name, lookup := range map[string]func(context.Context, *loomv1.LookupSessionLineageRequest) (*loomv1.LookupSessionLineageResponse, error){
		"single": NewServer(nil, store).LookupSessionLineage,
		"multi":  NewMultiAgentServer(nil, store).LookupSessionLineage,
	} {
		t.Run(name, func(t *testing.T) {
			response, err := lookup(ctxFor("a"), request)
			require.NoError(t, err)
			require.Equal(t, want, response.Sessions)
		})
	}
	ids := make([]string, maxLineageSessionIDs)
	for i := range ids {
		ids[i] = "child"
	}
	response, err := NewServer(nil, store).LookupSessionLineage(ctxFor("a"), &loomv1.LookupSessionLineageRequest{SessionIds: ids})
	require.NoError(t, err)
	require.Len(t, response.Sessions, maxLineageSessionIDs)
	require.Equal(t, "parent", response.Sessions[maxLineageSessionIDs-1].ParentSessionId)
}

func TestLookupSessionLineageTransport(t *testing.T) {
	store, err := agent.NewSessionStore(filepath.Join(t.TempDir(), "sessions.db"), observability.NewNoOpTracer())
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	now := time.Now()
	require.NoError(t, store.SaveSession(ctxFor("a"), &agent.Session{
		ID: "parent", Context: map[string]interface{}{}, CreatedAt: now, UpdatedAt: now,
	}))
	require.NoError(t, store.SaveSession(ctxFor("a"), &agent.Session{
		ID: "child", ParentSessionID: "parent", Context: map[string]interface{}{}, CreatedAt: now, UpdatedAt: now,
	}))
	listener := bufconn.Listen(1024 * 1024)
	secret := []byte("lineage-test-secret")
	auth := testHS256Authenticator(t, secret)
	claims := validClaims()
	claims["sub"] = "a"
	token := mintHS256(t, secret, claims)
	server := grpc.NewServer(grpc.ChainUnaryInterceptor(auth.UnaryServerInterceptor(), UserIDUnaryInterceptor(UserIDConfig{RequireUserID: true})))
	loomv1.RegisterLoomServiceServer(server, NewMultiAgentServer(nil, store))
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)
	conn, err := grpc.NewClient("passthrough:///lineage", grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return listener.Dial() }))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	client := loomv1.NewLoomServiceClient(conn)
	req := &loomv1.LookupSessionLineageRequest{SessionIds: []string{"child"}}
	_, err = client.LookupSessionLineage(context.Background(), req)
	require.Equal(t, codes.Unauthenticated, status.Code(err))
	resp, err := client.LookupSessionLineage(metadata.AppendToOutgoingContext(context.Background(), "authorization", "Bearer "+token), req)
	require.NoError(t, err)
	require.Equal(t, "parent", resp.Sessions[0].ParentSessionId)

	mux := runtime.NewServeMux()
	require.NoError(t, loomv1.RegisterLoomServiceHandler(context.Background(), mux, conn))
	httpReq := httptest.NewRequest(http.MethodPost, "/v1/sessions:lookupLineage", strings.NewReader(`{"sessionIds":["child"]}`))
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Authorization", "Bearer "+token)
	recorder := httptest.NewRecorder()
	mux.ServeHTTP(recorder, httpReq)
	body, err := io.ReadAll(recorder.Result().Body)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, recorder.Code, string(body))
	var httpResp loomv1.LookupSessionLineageResponse
	require.NoError(t, protojson.Unmarshal(body, &httpResp))
	require.Equal(t, loomv1.SessionLineage_STATUS_PARENT_RECORDED, httpResp.Sessions[0].Status)
	require.Equal(t, "parent", httpResp.Sessions[0].ParentSessionId)
}

func TestLookupSessionLineageBounds(t *testing.T) {
	srv := NewServer(nil, nil)
	for _, ids := range [][]string{nil, {""}, {"  "}, {strings.Repeat("x", 513)}, make([]string, maxLineageSessionIDs+1)} {
		_, err := srv.LookupSessionLineage(context.Background(), &loomv1.LookupSessionLineageRequest{SessionIds: ids})
		require.Equal(t, codes.InvalidArgument, status.Code(err))
	}
	ids := make([]string, maxLineageSessionIDs)
	for i := range ids {
		ids[i] = "session"
	}
	_, err := srv.LookupSessionLineage(context.Background(), &loomv1.LookupSessionLineageRequest{SessionIds: ids})
	require.Equal(t, codes.Unimplemented, status.Code(err))
}
