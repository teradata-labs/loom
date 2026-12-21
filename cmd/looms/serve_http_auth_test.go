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
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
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
	"go.uber.org/zap/zaptest"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/server"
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

	httpSrv := newServeHTTPServer(server.NewMultiAgentServer(nil, nil), "", "127.0.0.1:1", logger, server.DefaultCORSConfig(), chain)
	httpSrv.SetAppHTMLProvider(serveTestApps{})
	handler, err := httpSrv.Handler(t.Context())
	require.NoError(t, err)
	return handler
}

// The HTTP server looms serve builds applies the server's auth configuration
// to the routes it serves in-process. With auth required, SSE StreamWeave and
// the /apps routes answer 401 without a valid bearer token and serve with
// one; with auth optional they serve a caller who sends none and refuse an
// invalid token; with auth disabled they serve a caller who sends none.
// This is the test that fails if the HTTP server is ever built without the
// chain, which would serve those routes to anyone.
func TestServeHTTPServer_InProcessRoutesFollowAuthConfig(t *testing.T) {
	required := authCfg()
	optional := authCfg()
	optional.Server.Auth.Mode = "optional"
	disabled := &Config{}

	type want struct{ sse, appsIndex, app int }
	refused := want{http.StatusUnauthorized, http.StatusUnauthorized, http.StatusUnauthorized}
	served := want{http.StatusOK, http.StatusOK, http.StatusOK}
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

// looms serve builds its HTTP server in one place, newServeHTTPServer, which
// installs the interceptor chain. A second construction site would serve
// SSE StreamWeave and /apps without the chain while every behavior test
// above stayed green, so this test reads the package's source: no function
// other than newServeHTTPServer calls a server.NewHTTPServer* constructor.
func TestServeHTTPServer_OneConstructionSite(t *testing.T) {
	fset := token.NewFileSet()
	pkgs, err := parser.ParseDir(fset, ".", func(fi os.FileInfo) bool {
		return !strings.HasSuffix(fi.Name(), "_test.go")
	}, parser.SkipObjectResolution)
	require.NoError(t, err)

	sites := map[string][]string{} // enclosing function -> positions
	for _, pkg := range pkgs {
		for _, file := range pkg.Files {
			for _, decl := range file.Decls {
				fn, ok := decl.(*ast.FuncDecl)
				if !ok || fn.Body == nil {
					continue
				}
				ast.Inspect(fn.Body, func(n ast.Node) bool {
					call, ok := n.(*ast.CallExpr)
					if !ok {
						return true
					}
					sel, ok := call.Fun.(*ast.SelectorExpr)
					if !ok {
						return true
					}
					if x, ok := sel.X.(*ast.Ident); ok && x.Name == "server" && strings.HasPrefix(sel.Sel.Name, "NewHTTPServer") {
						sites[fn.Name.Name] = append(sites[fn.Name.Name], fset.Position(call.Pos()).String())
					}
					return true
				})
			}
		}
	}

	require.Len(t, sites["newServeHTTPServer"], 1, "newServeHTTPServer builds the HTTP server")
	delete(sites, "newServeHTTPServer")
	assert.Empty(t, sites, "the HTTP server is built outside newServeHTTPServer, without the interceptor chain")
}
