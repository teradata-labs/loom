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
	"crypto/tls"
	"crypto/x509"
	"io"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	loomtls "github.com/teradata-labs/loom/pkg/tls"
)

// selfSignedTLS returns the TLS configuration of a self-signed TLS manager
// (the one looms serve builds for server.tls.mode: self-signed, valid for
// 127.0.0.1) and a pool that trusts its certificate.
func selfSignedTLS(t *testing.T) (*tls.Config, *x509.CertPool) {
	t.Helper()
	mgr, err := loomtls.NewManager(&loomv1.TLSConfig{Enabled: true, Mode: "self-signed"})
	require.NoError(t, err)
	cfg := mgr.TLSConfig()
	cert, err := cfg.GetCertificate(&tls.ClientHelloInfo{})
	require.NoError(t, err)
	leaf, err := x509.ParseCertificate(cert.Certificate[0])
	require.NoError(t, err)
	pool := x509.NewCertPool()
	pool.AddCert(leaf)
	return cfg, pool
}

// serveOnLoopback serves h on an ephemeral loopback port and returns the
// address. The server is stopped when the test ends.
func serveOnLoopback(t *testing.T, h *HTTPServer) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	done := make(chan error, 1)
	go func() { done <- h.Serve(context.Background(), ln) }()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		assert.NoError(t, h.Stop(ctx))
		assert.NoError(t, <-done, "Serve returns nil after Stop")
	})
	return ln.Addr().String()
}

// httpGet fetches url and returns the status and the body. header is added
// to the request when its name is not empty.
func httpGet(t *testing.T, client *http.Client, url, headerName, headerValue string) (int, string) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, url, nil)
	require.NoError(t, err)
	if headerName != "" {
		req.Header.Set(headerName, headerValue)
	}
	resp, err := client.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return resp.StatusCode, string(body)
}

// configService is a LoomService that answers GetServerConfig, the RPC
// behind the gateway route GET /v1/server/config.
type configService struct {
	loomv1.UnimplementedLoomServiceServer
}

func (configService) GetServerConfig(context.Context, *loomv1.GetServerConfigRequest) (*loomv1.ServerConfig, error) {
	return &loomv1.ServerConfig{Name: "served-by-config-service"}, nil
}

func registerConfigService(r grpc.ServiceRegistrar) {
	loomv1.RegisterLoomServiceServer(r, configService{})
}

// With a TLS configuration the HTTP server serves HTTPS and nothing else: a
// plain-HTTP request gets no route. Without one it serves plain HTTP. The
// HTTP port carries bearer tokens (SSE, /apps, the gateway), so with server
// TLS enabled it must not accept them in the clear.
func TestHTTPServer_ServeUsesTLSWhenConfigured(t *testing.T) {
	tlsCfg, roots := selfSignedTLS(t)
	trusting := &http.Client{
		Timeout:   10 * time.Second,
		Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}},
	}
	t.Cleanup(trusting.CloseIdleConnections)
	const healthy = `{"status":"healthy"}`

	t.Run("TLS configured: HTTPS only", func(t *testing.T) {
		h := NewHTTPServer(nil, "", "127.0.0.1:1", zap.NewNop())
		h.SetTLSConfig(tlsCfg)
		addr := serveOnLoopback(t, h)

		code, body := httpGet(t, trusting, "https://"+addr+"/health", "", "")
		assert.Equal(t, http.StatusOK, code)
		assert.Equal(t, healthy, body)

		// net/http answers a plain-HTTP request on a TLS listener with 400
		// and never reaches a handler.
		code, body = httpGet(t, trusting, "http://"+addr+"/health", "", "")
		assert.Equal(t, http.StatusBadRequest, code)
		assert.NotContains(t, body, "healthy")
	})

	t.Run("no TLS configuration: plain HTTP", func(t *testing.T) {
		h := NewHTTPServer(nil, "", "127.0.0.1:1", zap.NewNop())
		addr := serveOnLoopback(t, h)

		code, body := httpGet(t, trusting, "http://"+addr+"/health", "", "")
		assert.Equal(t, http.StatusOK, code)
		assert.Equal(t, healthy, body)

		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://"+addr+"/health", nil)
		require.NoError(t, err)
		resp, err := trusting.Do(req)
		if resp != nil {
			_ = resp.Body.Close()
		}
		assert.Error(t, err, "a plain-HTTP server completes no TLS handshake")
	})
}

// SetTLSConfig keeps its own copy: net/http adds its protocol list to the
// configuration it serves with, and the caller's configuration (shared with
// the gRPC server) must not change under it.
func TestHTTPServer_SetTLSConfigCopies(t *testing.T) {
	tlsCfg, roots := selfSignedTLS(t)
	h := NewHTTPServer(nil, "", "127.0.0.1:1", zap.NewNop())
	h.SetTLSConfig(tlsCfg)
	addr := serveOnLoopback(t, h)

	client := &http.Client{
		Timeout:   10 * time.Second,
		Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}},
	}
	t.Cleanup(client.CloseIdleConnections)
	code, _ := httpGet(t, client, "https://"+addr+"/health", "", "")
	require.Equal(t, http.StatusOK, code)

	assert.Empty(t, tlsCfg.NextProtos, "serving changed the caller's TLS configuration")
}

// Over TLS the server offers HTTP/2 as well as HTTP/1.1 (net/http's default
// for a TLS listener); docs/reference/tls.md says so.
func TestHTTPServer_TLSOffersHTTP2(t *testing.T) {
	tlsCfg, roots := selfSignedTLS(t)
	h := NewHTTPServer(nil, "", "127.0.0.1:1", zap.NewNop())
	h.SetTLSConfig(tlsCfg)
	addr := serveOnLoopback(t, h)

	for _, proto := range []string{"h2", "http/1.1"} {
		dialer := &tls.Dialer{Config: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12, NextProtos: []string{proto}}}
		conn, err := dialer.DialContext(t.Context(), "tcp", addr)
		require.NoError(t, err, proto)
		assert.Equal(t, proto, conn.(*tls.Conn).ConnectionState().NegotiatedProtocol)
		require.NoError(t, conn.Close())
	}
}

// The gateway's default connection uses no transport security, so it cannot
// reach a gRPC server that requires TLS: the route answers 503. With an
// in-process gRPC server the same route is served, whatever the network
// listener requires.
func TestHTTPServer_GatewayReachesServiceInProcess(t *testing.T) {
	tlsCfg, _ := selfSignedTLS(t)
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	network := grpc.NewServer(grpc.Creds(credentials.NewTLS(tlsCfg)))
	registerConfigService(network)
	go func() { _ = network.Serve(lis) }()
	t.Cleanup(network.Stop)

	client := &http.Client{Timeout: 30 * time.Second}
	t.Cleanup(client.CloseIdleConnections)

	t.Run("default dial against a TLS gRPC server: 503", func(t *testing.T) {
		h := NewHTTPServer(nil, "", lis.Addr().String(), zap.NewNop())
		addr := serveOnLoopback(t, h)

		code, body := httpGet(t, client, "http://"+addr+"/v1/server/config", "", "")
		assert.Equal(t, http.StatusServiceUnavailable, code, body)
	})

	t.Run("in-process gateway: served", func(t *testing.T) {
		h := NewHTTPServer(nil, "", lis.Addr().String(), zap.NewNop())
		h.UseInProcessGateway(StartInProcessGRPC(registerConfigService))
		addr := serveOnLoopback(t, h)

		code, body := httpGet(t, client, "http://"+addr+"/v1/server/config", "", "")
		assert.Equal(t, http.StatusOK, code, body)
		assert.Contains(t, body, "served-by-config-service")
	})
}

// The in-process gRPC server runs the server options it was started with. A
// gateway route through it is refused by the interceptor exactly as a call
// on the network gRPC server is, and the caller's Authorization header
// reaches the interceptor as gRPC metadata.
func TestHTTPServer_InProcessGatewayRunsTheInterceptorChain(t *testing.T) {
	requireToken := func(ctx context.Context, req any, _ *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		md, _ := metadata.FromIncomingContext(ctx)
		if got := md.Get("authorization"); len(got) != 1 || got[0] != "Bearer fake-test-token" {
			return nil, status.Error(codes.Unauthenticated, "missing or invalid token")
		}
		return handler(ctx, req)
	}
	h := NewHTTPServer(nil, "", "127.0.0.1:1", zap.NewNop())
	h.UseInProcessGateway(StartInProcessGRPC(registerConfigService, grpc.ChainUnaryInterceptor(requireToken)))
	addr := serveOnLoopback(t, h)

	client := &http.Client{Timeout: 30 * time.Second}
	t.Cleanup(client.CloseIdleConnections)

	code, body := httpGet(t, client, "http://"+addr+"/v1/server/config", "", "")
	assert.Equal(t, http.StatusUnauthorized, code, body)
	assert.NotContains(t, body, "served-by-config-service")

	code, body = httpGet(t, client, "http://"+addr+"/v1/server/config", "Authorization", "Bearer fake-test-token")
	assert.Equal(t, http.StatusOK, code, body)
	assert.Contains(t, body, "served-by-config-service")
}

// Stopping the HTTP server stops the in-process gRPC server it was given: a
// call through its dial options no longer reaches the service.
func TestHTTPServer_StopStopsTheInProcessGRPCServer(t *testing.T) {
	g := StartInProcessGRPC(registerConfigService)
	conn, err := grpc.NewClient(g.Target(), g.DialOptions()...)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	client := loomv1.NewLoomServiceClient(conn)

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cfg, err := client.GetServerConfig(ctx, &loomv1.GetServerConfigRequest{})
	require.NoError(t, err)
	require.Equal(t, "served-by-config-service", cfg.GetName())

	h := NewHTTPServer(nil, "", "127.0.0.1:1", zap.NewNop())
	h.UseInProcessGateway(g)
	require.NoError(t, h.Stop(t.Context()))

	_, err = client.GetServerConfig(ctx, &loomv1.GetServerConfigRequest{})
	assert.Equal(t, codes.Unavailable, status.Code(err), "after Stop: %v", err)
}
