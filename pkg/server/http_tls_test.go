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
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/stats"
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

// Serve closes the listener on every return, as its documentation says. A
// TLS configuration that names no certificate is refused before anything is
// served, with an error that says what is missing; net/http's own failure in
// that case is "open : no such file or directory", and it leaves the
// listener open.
func TestHTTPServer_ServeWithoutACertificateFailsAndClosesTheListener(t *testing.T) {
	h := NewHTTPServer(nil, "", "127.0.0.1:1", zap.NewNop())
	h.SetTLSConfig(&tls.Config{MinVersion: tls.VersionTLS12})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	err = h.Serve(t.Context(), ln)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "names no certificate")

	// Accept on a listener that is still open would block: the deadline turns
	// that into a timeout error, which is not net.ErrClosed. Setting it on a
	// closed listener is itself an error, ignored here.
	_ = ln.(*net.TCPListener).SetDeadline(time.Now().Add(2 * time.Second))
	_, err = ln.Accept()
	assert.ErrorIs(t, err, net.ErrClosed, "Serve left the listener open")
}

// Start listens on the server's own address; with none, on the default port
// of the scheme it serves, as net/http does (not on a random port).
func TestHTTPServer_ListenAddr(t *testing.T) {
	tlsCfg, _ := selfSignedTLS(t)
	tests := []struct {
		name string
		addr string
		tls  bool
		want string
	}{
		{"own address", "127.0.0.1:5006", false, "127.0.0.1:5006"},
		{"own address with TLS", "127.0.0.1:5006", true, "127.0.0.1:5006"},
		{"no address, plain HTTP", "", false, ":http"},
		{"no address, TLS", "", true, ":https"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := NewHTTPServer(nil, tt.addr, "127.0.0.1:1", zap.NewNop())
			if tt.tls {
				h.SetTLSConfig(tlsCfg)
			}
			assert.Equal(t, tt.want, h.listenAddr())
		})
	}
}

// Listen reports a port that is already taken as an error, before anything
// is served.
func TestHTTPServer_ListenFailsOnATakenPort(t *testing.T) {
	taken, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = taken.Close() })

	h := NewHTTPServer(nil, taken.Addr().String(), "127.0.0.1:1", zap.NewNop())
	ln, err := h.Listen()
	require.Error(t, err)
	assert.Nil(t, ln)
	assert.Contains(t, err.Error(), "HTTP server failed")
}

// What net/http itself reports reaches the server's logger. The line that
// matters after TLS is enabled is the one for a client that still uses
// http://: the operator sees who it is.
func TestHTTPServer_NetHTTPErrorsReachTheLogger(t *testing.T) {
	core, logs := observer.New(zapcore.DebugLevel)
	tlsCfg, _ := selfSignedTLS(t)
	h := NewHTTPServer(nil, "", "127.0.0.1:1", zap.New(core))
	h.SetTLSConfig(tlsCfg)
	addr := serveOnLoopback(t, h)

	client := &http.Client{Timeout: 10 * time.Second}
	t.Cleanup(client.CloseIdleConnections)
	code, _ := httpGet(t, client, "http://"+addr+"/health", "Authorization", "Bearer fake-test-token")
	require.Equal(t, http.StatusBadRequest, code)

	const want = "client sent an HTTP request to an HTTPS server"
	require.Eventually(t, func() bool {
		return logs.FilterMessageSnippet(want).Len() > 0
	}, 5*time.Second, 20*time.Millisecond, "net/http's handshake error did not reach the logger")
	entry := logs.FilterMessageSnippet(want).All()[0]
	assert.Equal(t, zapcore.WarnLevel, entry.Level)
	assert.Equal(t, "net/http", entry.LoggerName)
	assert.Contains(t, entry.Message, "127.0.0.1", "the line names the client")
	for _, e := range logs.All() {
		assert.NotContains(t, e.Message, "fake-test-token")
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

// connEvents is a gRPC stats handler that reports when a client connection
// to the server begins and ends.
type connEvents struct {
	began chan struct{}
	ended chan struct{}
}

func (connEvents) TagRPC(ctx context.Context, _ *stats.RPCTagInfo) context.Context { return ctx }
func (connEvents) HandleRPC(context.Context, stats.RPCStats)                       {}
func (connEvents) TagConn(ctx context.Context, _ *stats.ConnTagInfo) context.Context {
	return ctx
}

func (c connEvents) HandleConn(_ context.Context, s stats.ConnStats) {
	switch s.(type) {
	case *stats.ConnBegin:
		c.began <- struct{}{}
	case *stats.ConnEnd:
		c.ended <- struct{}{}
	}
}

// Stop closes the gateway's connection to the gRPC server. Without that the
// connection stays open until the process exits, one per HTTP server an
// embedder starts and stops.
func TestHTTPServer_StopClosesTheGatewayConnection(t *testing.T) {
	events := connEvents{began: make(chan struct{}, 4), ended: make(chan struct{}, 4)}
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	network := grpc.NewServer(grpc.StatsHandler(events))
	registerConfigService(network)
	go func() { _ = network.Serve(lis) }()
	t.Cleanup(network.Stop)

	h := NewHTTPServer(nil, "", lis.Addr().String(), zap.NewNop())
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	served := make(chan error, 1)
	go func() { served <- h.Serve(context.Background(), ln) }()

	client := &http.Client{Timeout: 30 * time.Second}
	t.Cleanup(client.CloseIdleConnections)
	code, body := httpGet(t, client, "http://"+ln.Addr().String()+"/v1/server/config", "", "")
	require.Equal(t, http.StatusOK, code, body)

	select {
	case <-events.began:
	case <-time.After(10 * time.Second):
		t.Fatal("the gateway never connected to the gRPC server")
	}
	select {
	case <-events.ended:
		t.Fatal("the gateway's connection ended while the HTTP server was still serving")
	case <-time.After(200 * time.Millisecond):
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	require.NoError(t, h.Stop(ctx))
	require.NoError(t, <-served, "Serve returns nil after Stop")

	select {
	case <-events.ended:
	case <-time.After(10 * time.Second):
		t.Fatal("Stop left the gateway's connection to the gRPC server open")
	}
}

// A Serve that fails after it built the gateway ends the gateway's context
// itself: no Stop follows a failed Serve.
func TestHTTPServer_FailedServeClosesTheGateway(t *testing.T) {
	h := NewHTTPServer(nil, "", "127.0.0.1:1", zap.NewNop())
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	require.NoError(t, ln.Close())

	err = h.Serve(context.Background(), ln)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "HTTP server failed")

	h.gatewayMu.Lock()
	defer h.gatewayMu.Unlock()
	assert.Nil(t, h.gatewayCancel, "a failed Serve ends the gateway's context")
}

// A Serve that starts after Stop has finished opens no gateway: Stop has
// already run, so nothing would end the gateway's context.
func TestHTTPServer_ServeAfterStopOpensNoGateway(t *testing.T) {
	h := NewHTTPServer(nil, "", "127.0.0.1:1", zap.NewNop())
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.NoError(t, h.Stop(ctx))

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	require.NoError(t, h.Serve(context.Background(), ln), "Serve on a stopped server returns nil, as after Stop")

	h.gatewayMu.Lock()
	defer h.gatewayMu.Unlock()
	assert.Nil(t, h.gatewayCancel, "no gateway context is left open")

	_, err = net.DialTimeout("tcp", ln.Addr().String(), 2*time.Second)
	assert.Error(t, err, "Serve closed its listener")
}
