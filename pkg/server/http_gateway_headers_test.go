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
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/grpc-ecosystem/grpc-gateway/v2/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/storage/postgres"
	"github.com/teradata-labs/loom/pkg/types"
)

// The gateway mux maps Grpc-Metadata-<key> HTTP headers to gRPC metadata for
// every key the server reads from a caller. grpc-gateway v2.33.0 dropped these
// headers by default; newGatewayMux keeps them.
func TestNewGatewayMux_ForwardsGrpcMetadataHeaders(t *testing.T) {
	tests := []struct {
		name   string
		header string
		key    string
		want   []string
	}{
		{"user id", "Grpc-Metadata-X-User-Id", UserIDHeader, []string{"v"}},
		{"idempotency key", "Grpc-Metadata-X-Loom-Idempotency-Key", types.IdempotencyKeyMetadataKey, []string{"v"}},
		{"slot origin", "Grpc-Metadata-Loom-Slot-Origin", SlotOriginMetadataKey, []string{"v"}},
		{"authorization", "Authorization", authMetadataKey, []string{"v"}},
		{"a header without the prefix is not metadata", "X-User-Id", UserIDHeader, nil},
		{"the gateway's own namespace cannot be injected", "Grpc-Metadata-Grpcgateway-Host", "grpcgateway-host", nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, "/v1/sessions", nil)
			r.Header.Set(tt.header, "v")
			ctx, err := runtime.AnnotateIncomingContext(r.Context(), newGatewayMux(), r, "/loom.v1.LoomService/ListSessions")
			require.NoError(t, err)
			md, _ := metadata.FromIncomingContext(ctx)
			assert.Equal(t, tt.want, md.Get(tt.key))
		})
	}
}

// End to end: an HTTP request through the gateway to a gRPC server with the
// user-ID interceptor runs as the user named in Grpc-Metadata-X-User-Id, and
// as the default user without the header. The service is unimplemented, so
// each call ends with 501 after the interceptors have run.
func TestGateway_UserIDHeaderReachesInterceptor(t *testing.T) {
	var mu sync.Mutex
	var got []string
	record := func(ctx context.Context, req any, _ *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		mu.Lock()
		got = append(got, postgres.UserIDFromContext(ctx))
		mu.Unlock()
		return handler(ctx, req)
	}

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	srv := grpc.NewServer(grpc.ChainUnaryInterceptor(
		UserIDUnaryInterceptor(UserIDConfig{DefaultUserID: "default-user"}),
		record,
	))
	loomv1.RegisterLoomServiceServer(srv, loomv1.UnimplementedLoomServiceServer{})
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	mux := newGatewayMux()
	require.NoError(t, loomv1.RegisterLoomServiceHandlerFromEndpoint(ctx, mux, lis.Addr().String(),
		[]grpc.DialOption{grpc.WithTransportCredentials(insecure.NewCredentials())}))
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)

	get := func(headers map[string]string) int {
		req, err := http.NewRequest(http.MethodGet, ts.URL+"/v1/sessions", nil)
		require.NoError(t, err)
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		_ = resp.Body.Close()
		return resp.StatusCode
	}

	assert.Equal(t, http.StatusNotImplemented, get(map[string]string{"Grpc-Metadata-X-User-Id": "alice"}))
	assert.Equal(t, http.StatusNotImplemented, get(nil))

	mu.Lock()
	defer mu.Unlock()
	assert.Equal(t, []string{"alice", "default-user"}, got)
}
