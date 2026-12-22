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

package main

import (
	"context"
	cryptotls "crypto/tls"
	"crypto/x509"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest"
	"go.uber.org/zap/zaptest/observer"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/server"
	loomtls "github.com/teradata-labs/loom/pkg/tls"
)

// serveTestApps is the app registry of the HTTP server under test.
type serveTestApps struct{}

func (serveTestApps) AppNames() []string { return []string{"data-chart"} }

func (serveTestApps) AppHTML(name string) ([]byte, error) {
	if name != "data-chart" {
		return nil, fmt.Errorf("app %q not found", name)
	}
	return []byte("<html><body>Data Chart App</body></html>"), nil
}

// serveTestToken mints a token the authenticator built from authCfg accepts.
func serveTestToken(t *testing.T, c *Config) string {
	t.Helper()
	signed, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"sub": "user-123",
		"aud": c.Server.Auth.Supabase.Audience,
		"iss": c.Server.Auth.Supabase.Issuer,
		"exp": time.Now().Add(time.Hour).Unix(),
	}).SignedString([]byte(c.Server.Auth.Supabase.JWTSecret))
	require.NoError(t, err)
	return signed
}

// serveHTTPHandler builds the HTTP handler exactly as looms serve does for
// the given configuration: the chain from buildServeInterceptors, installed
// by newServeHTTPServer.
func serveHTTPHandler(t *testing.T, c *Config) http.Handler {
	t.Helper()
	logger := zaptest.NewLogger(t)
	chain, err := buildServeInterceptors(t.Context(), c, server.UserIDConfig{DefaultUserID: "default-user"}, logger)
	require.NoError(t, err)

	httpSrv := newServeHTTPServer(server.NewMultiAgentServer(nil, nil), "", "127.0.0.1:1", logger, server.DefaultCORSConfig(), chain, nil)
	t.Cleanup(func() { _ = httpSrv.Stop(context.Background()) })
	httpSrv.SetAppHTMLProvider(serveTestApps{})
	handler, err := httpSrv.Handler(t.Context())
	require.NoError(t, err)
	return handler
}

// The HTTP server looms serve builds applies the server's auth configuration
// to every route: the ones it serves in-process (SSE StreamWeave, /apps) and
// the gateway routes, which reach the service through the in-memory gRPC
// server (GET /v1/server/config stands for them). With auth required they
// answer 401 without a valid bearer token and serve with one; with auth
// optional they serve a caller who sends none and refuse an invalid token;
// with auth disabled they serve a caller who sends none.
// This is the test that fails if the HTTP server is ever built without the
// chain, or its in-memory gRPC server started without it, which would serve
// those routes to anyone.
func TestServeHTTPServer_InProcessRoutesFollowAuthConfig(t *testing.T) {
	required := authCfg()
	optional := authCfg()
	optional.Server.Auth.Mode = "optional"
	disabled := &Config{}

	type want struct{ sse, appsIndex, app, gateway int }
	refused := want{http.StatusUnauthorized, http.StatusUnauthorized, http.StatusUnauthorized, http.StatusUnauthorized}
	served := want{http.StatusOK, http.StatusOK, http.StatusOK, http.StatusOK}
	const none, valid, invalid = "", "valid", "invalid"
	tests := []struct {
		name  string
		cfg   *Config
		token string
		want  want
	}{
		{"required, no token", required, none, refused},
		{"required, invalid token", required, invalid, refused},
		{"required, valid token", required, valid, served},
		{"optional, no token", optional, none, served},
		{"optional, invalid token", optional, invalid, refused},
		{"optional, valid token", optional, valid, served},
		{"disabled, no token", disabled, none, served},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			handler := serveHTTPHandler(t, tt.cfg)
			do := func(method, path, body string) *httptest.ResponseRecorder {
				req := httptest.NewRequest(method, path, strings.NewReader(body))
				switch tt.token {
				case valid:
					req.Header.Set("Authorization", "Bearer "+serveTestToken(t, tt.cfg))
				case invalid:
					req.Header.Set("Authorization", "Bearer not-a-jwt")
				}
				rr := httptest.NewRecorder()
				handler.ServeHTTP(rr, req)
				return rr
			}

			sse := do(http.MethodPost, "/v1/weave:stream", `{"query":"hi"}`)
			assert.Equal(t, tt.want.sse, sse.Code, "POST /v1/weave:stream")
			// An admitted call starts the stream (the service has no agent,
			// so the stream then carries its error event); a refused one is
			// a plain HTTP error.
			assert.Equal(t, tt.want.sse == http.StatusOK, sse.Header().Get("Content-Type") == "text/event-stream")

			assert.Equal(t, tt.want.appsIndex, do(http.MethodGet, "/apps/", "").Code, "GET /apps/")
			app := do(http.MethodGet, "/apps/data-chart", "")
			assert.Equal(t, tt.want.app, app.Code, "GET /apps/data-chart")
			assert.Equal(t, tt.want.app == http.StatusOK, strings.Contains(app.Body.String(), "Data Chart App"))

			gateway := do(http.MethodGet, "/v1/server/config", "")
			assert.Equal(t, tt.want.gateway, gateway.Code, "GET /v1/server/config: %s", gateway.Body.String())
			assert.Equal(t, tt.want.gateway == http.StatusOK, strings.Contains(gateway.Body.String(), `"tls"`))
		})
	}
}

// The gRPC server options of looms serve carry the same chain: with auth
// required, a gRPC call without a token is refused, and one with a valid
// token reaches the service.
func TestServeInterceptors_GRPCServerOptionsCarryTheChain(t *testing.T) {
	cfg := authCfg()
	chain, err := buildServeInterceptors(t.Context(), cfg, server.UserIDConfig{DefaultUserID: "default-user"}, zaptest.NewLogger(t))
	require.NoError(t, err)

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	grpcServer := grpc.NewServer(chain.grpcServerOptions()...)
	loomv1.RegisterLoomServiceServer(grpcServer, loomv1.UnimplementedLoomServiceServer{})
	go func() { _ = grpcServer.Serve(lis) }()
	t.Cleanup(grpcServer.Stop)

	conn, err := grpc.NewClient(lis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	client := loomv1.NewLoomServiceClient(conn)

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	_, err = client.ListUIApps(ctx, &loomv1.ListUIAppsRequest{})
	assert.Equal(t, codes.Unauthenticated, status.Code(err), "no token: %v", err)

	authed := metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+serveTestToken(t, cfg))
	_, err = client.ListUIApps(authed, &loomv1.ListUIAppsRequest{})
	assert.Equal(t, codes.Unimplemented, status.Code(err), "valid token: %v", err)

	stream, err := client.StreamWeave(ctx, &loomv1.WeaveRequest{Query: "hi"})
	require.NoError(t, err)
	_, err = stream.Recv()
	assert.Equal(t, codes.Unauthenticated, status.Code(err), "stream, no token: %v", err)
}

// selectorUses returns, for each non-test file of this package, where it
// refers to a name of the imported package at importPath that match accepts,
// keyed by the enclosing function ("" at package level). It follows the
// file's own name for the import, so an aliased import is found too, and it
// looks at every reference, not only calls.
func selectorUses(t *testing.T, importPath string, match func(name string) bool) map[string][]string {
	t.Helper()
	fset := token.NewFileSet()
	pkgs, err := parser.ParseDir(fset, ".", func(fi os.FileInfo) bool {
		return !strings.HasSuffix(fi.Name(), "_test.go")
	}, parser.SkipObjectResolution)
	require.NoError(t, err)

	uses := map[string][]string{}
	for _, pkg := range pkgs {
		for _, file := range pkg.Files {
			local := ""
			for _, imp := range file.Imports {
				if strings.Trim(imp.Path.Value, `"`) != importPath {
					continue
				}
				local = importPath[strings.LastIndex(importPath, "/")+1:]
				if imp.Name != nil {
					local = imp.Name.Name
				}
			}
			if local == "" {
				continue
			}
			for _, decl := range file.Decls {
				enclosing := ""
				if fn, ok := decl.(*ast.FuncDecl); ok {
					enclosing = fn.Name.Name
				}
				ast.Inspect(decl, func(n ast.Node) bool {
					sel, ok := n.(*ast.SelectorExpr)
					if !ok {
						return true
					}
					if x, ok := sel.X.(*ast.Ident); ok && x.Name == local && match(sel.Sel.Name) {
						uses[enclosing] = append(uses[enclosing], fset.Position(sel.Pos()).String())
					}
					return true
				})
			}
		}
	}
	return uses
}

// looms serve builds its HTTP server in one place, newServeHTTPServer, which
// installs the interceptor chain. A second construction site would serve
// SSE StreamWeave and /apps without the chain while every behavior test
// above stayed green, so this test reads the package's source: nothing
// other than newServeHTTPServer refers to a server.NewHTTPServer*
// constructor.
func TestServeHTTPServer_OneConstructionSite(t *testing.T) {
	sites := selectorUses(t, "github.com/teradata-labs/loom/pkg/server", func(name string) bool {
		return strings.HasPrefix(name, "NewHTTPServer")
	})
	require.Len(t, sites["newServeHTTPServer"], 1, "newServeHTTPServer builds the HTTP server")
	delete(sites, "newServeHTTPServer")
	assert.Empty(t, sites, "the HTTP server is built outside newServeHTTPServer, without the interceptor chain")
}

// The HTTP server's request-body limit is sized from grpc-go's default
// receive limit (pkg/server: grpcMaxReceiveBytes). looms serve does not
// raise that limit; if it ever does, the HTTP limit has to follow, and this
// test is the reminder.
func TestServeGRPCServer_KeepsTheDefaultReceiveLimit(t *testing.T) {
	uses := selectorUses(t, "google.golang.org/grpc", func(name string) bool {
		return name == "MaxRecvMsgSize"
	})
	assert.Empty(t, uses, "looms serve sets a gRPC receive limit: size pkg/server's maxRequestBodyBytes from it")
}

// With server TLS enabled, looms serve's HTTP port serves HTTPS with the TLS
// manager's certificate, and its gateway routes work: they reach the service
// through the in-memory gRPC server, not through the network gRPC port,
// which requires TLS. Before, the port served plain HTTP (a bearer token
// crossed the network in the clear on a server whose configuration requires
// TLS for exactly that reason) and every gateway route answered 503.
func TestServeHTTPServer_TLSManagerServesHTTPS(t *testing.T) {
	mgr, err := loomtls.NewManager(&loomv1.TLSConfig{Enabled: true, Mode: "self-signed"})
	require.NoError(t, err)
	cert, err := mgr.TLSConfig().GetCertificate(&cryptotls.ClientHelloInfo{})
	require.NoError(t, err)
	leaf, err := x509.ParseCertificate(cert.Certificate[0])
	require.NoError(t, err)
	roots := x509.NewCertPool()
	roots.AddCert(leaf)
	client := &http.Client{
		Timeout:   30 * time.Second,
		Transport: &http.Transport{TLSClientConfig: &cryptotls.Config{RootCAs: roots, MinVersion: cryptotls.VersionTLS12}},
	}
	t.Cleanup(client.CloseIdleConnections)

	cfg := authCfg()
	logger := zaptest.NewLogger(t)
	chain, err := buildServeInterceptors(t.Context(), cfg, server.UserIDConfig{DefaultUserID: "default-user"}, logger)
	require.NoError(t, err)

	serve := func(t *testing.T, tlsManager *loomtls.Manager) string {
		t.Helper()
		// 127.0.0.1:1 is the network gRPC address: nothing listens there,
		// so a gateway route that is served did not go through it.
		httpSrv := newServeHTTPServer(server.NewMultiAgentServer(nil, nil), "", "127.0.0.1:1", logger, server.DefaultCORSConfig(), chain, tlsManager)
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		done := make(chan error, 1)
		go func() { done <- httpSrv.Serve(context.Background(), ln) }()
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			assert.NoError(t, httpSrv.Stop(ctx))
			assert.NoError(t, <-done)
		})
		return ln.Addr().String()
	}
	get := func(t *testing.T, url, token string) (int, string) {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, url, nil)
		require.NoError(t, err)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := client.Do(req)
		require.NoError(t, err)
		defer func() { _ = resp.Body.Close() }()
		body, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		return resp.StatusCode, string(body)
	}

	t.Run("TLS manager: HTTPS, gateway served, auth enforced", func(t *testing.T) {
		addr := serve(t, mgr)

		code, body := get(t, "https://"+addr+"/health", "")
		assert.Equal(t, http.StatusOK, code, body)

		code, body = get(t, "https://"+addr+"/v1/server/config", "")
		assert.Equal(t, http.StatusUnauthorized, code, body)

		code, body = get(t, "https://"+addr+"/v1/server/config", serveTestToken(t, cfg))
		assert.Equal(t, http.StatusOK, code, body)
		assert.Contains(t, body, `"tls"`)

		// A plain-HTTP request reaches no route, with or without a token.
		code, body = get(t, "http://"+addr+"/v1/server/config", serveTestToken(t, cfg))
		assert.Equal(t, http.StatusBadRequest, code, body)
		assert.NotContains(t, body, `"tls"`)
	})

	t.Run("no TLS manager: plain HTTP", func(t *testing.T) {
		addr := serve(t, nil)

		code, body := get(t, "http://"+addr+"/v1/server/config", serveTestToken(t, cfg))
		assert.Equal(t, http.StatusOK, code, body)
	})
}

// runServe hands its TLS manager to newServeHTTPServer. If it passed nil,
// the HTTP port of a TLS-enabled server would serve plain HTTP while every
// behavior test above stayed green, so this test reads the source: the call
// in runServe ends with the tlsManager variable, the one runServe builds
// the gRPC credentials from.
func TestServeHTTPServer_RunServePassesItsTLSManager(t *testing.T) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "cmd_serve.go", nil, parser.SkipObjectResolution)
	require.NoError(t, err)

	var calls []*ast.CallExpr
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Name.Name != "runServe" {
			continue
		}
		ast.Inspect(fn, func(n ast.Node) bool {
			if call, ok := n.(*ast.CallExpr); ok {
				if id, ok := call.Fun.(*ast.Ident); ok && id.Name == "newServeHTTPServer" {
					calls = append(calls, call)
				}
			}
			return true
		})
	}
	require.Len(t, calls, 1, "runServe calls newServeHTTPServer once")
	last, ok := calls[0].Args[len(calls[0].Args)-1].(*ast.Ident)
	require.True(t, ok, "the last argument is a variable")
	assert.Equal(t, "tlsManager", last.Name)

}

// The in-memory gRPC server the gateway uses is started with the chain's
// options (serveInterceptors.grpcServerOptions), and the network gRPC server
// with the same options plus its TLS credentials. A server option added to
// the network server alone (a keepalive policy, a stats handler, a message
// limit) would not reach gateway calls. This test reads runServe: the only
// names it takes from the grpc package are the ones listed.
func TestServeGRPCServer_OptionsComeFromTheChain(t *testing.T) {
	allowed := map[string]bool{
		"NewServer": true, // builds the network server from serverOpts
		"Creds":     true, // the one option the in-memory server must not have
		"Server":    true, // the variable's type
	}
	seen := map[string]bool{}
	selectorUses(t, "google.golang.org/grpc", func(name string) bool {
		seen[name] = true
		return false
	})
	require.True(t, seen["NewServer"], "the scan found no grpc reference at all")
	for name := range seen {
		uses := selectorUses(t, "google.golang.org/grpc", func(n string) bool { return n == name })
		if len(uses["runServe"]) > 0 {
			assert.True(t, allowed[name], "runServe uses grpc.%s at %v: if it is a server option, add it to serveInterceptors.grpcServerOptions so the gateway's in-memory server gets it too; otherwise add it to this list", name, uses["runServe"])
		}
	}
}

// serveHTTPInBackground reports whether the HTTP port was bound. On a free
// port it serves; on a taken port it logs the reason at Error and returns
// false, so runServe does not report endpoints nobody can reach.
func TestServeHTTPInBackground(t *testing.T) {
	chain, err := buildServeInterceptors(t.Context(), &Config{}, server.UserIDConfig{DefaultUserID: "default-user"}, zaptest.NewLogger(t))
	require.NoError(t, err)
	newServer := func(t *testing.T, addr string, logger *zap.Logger) *server.HTTPServer {
		t.Helper()
		httpSrv := newServeHTTPServer(server.NewMultiAgentServer(nil, nil), addr, "127.0.0.1:1", logger, server.DefaultCORSConfig(), chain, nil)
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			_ = httpSrv.Stop(ctx)
		})
		return httpSrv
	}

	t.Run("free port: served", func(t *testing.T) {
		core, logs := observer.New(zapcore.InfoLevel)
		httpSrv := newServer(t, "127.0.0.1:0", zap.New(core))
		require.True(t, serveHTTPInBackground(context.Background(), httpSrv, zap.New(core)))

		started := logs.FilterMessage("Starting HTTP/SSE server").All()
		require.Len(t, started, 1)
		addr := started[0].ContextMap()["address"].(string)
		resp, err := http.Get("http://" + addr + "/health")
		require.NoError(t, err)
		defer func() { _ = resp.Body.Close() }()
		assert.Equal(t, http.StatusOK, resp.StatusCode)
	})

	t.Run("taken port: not served, and said so", func(t *testing.T) {
		taken, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		t.Cleanup(func() { _ = taken.Close() })

		core, logs := observer.New(zapcore.InfoLevel)
		httpSrv := newServer(t, taken.Addr().String(), zap.New(core))
		require.False(t, serveHTTPInBackground(context.Background(), httpSrv, zap.New(core)))

		failed := logs.FilterLevelExact(zapcore.ErrorLevel).All()
		require.Len(t, failed, 1)
		assert.Contains(t, failed[0].Message, "endpoints are not available")
		assert.Empty(t, logs.FilterMessage("Starting HTTP/SSE server").All())
	})
}

func TestHTTPScheme(t *testing.T) {
	assert.Equal(t, "https", httpScheme(true))
	assert.Equal(t, "http", httpScheme(false))
}
