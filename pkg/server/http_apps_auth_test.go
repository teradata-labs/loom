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
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"
	"google.golang.org/grpc"
)

// appsServer is an HTTP server with the test app provider and the given
// unary interceptors, as looms serve wires it.
func appsServer(t *testing.T, interceptors ...grpc.UnaryServerInterceptor) *HTTPServer {
	t.Helper()
	h := NewHTTPServer(nil, "", "", zaptest.NewLogger(t))
	h.SetAppHTMLProvider(newTestProvider())
	h.SetUnaryInterceptors(interceptors...)
	return h
}

func getApps(h *HTTPServer, path string, headers map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, path, nil)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rr := httptest.NewRecorder()
	h.handleApps(rr, req)
	return rr
}

// With the chain looms serve installs when server.auth.enabled is true, the
// /apps routes serve nothing without a valid bearer token: not the index, not
// an app's HTML, and not the 400 or 404 that would tell a caller whether a
// name is valid or exists.
func TestHandleApps_AuthEnabledChain(t *testing.T) {
	secret := []byte("apps-test-secret")
	valid := map[string]string{"Authorization": "Bearer " + mintHS256(t, secret, validClaims())}
	rejected := []struct {
		name    string
		headers map[string]string
	}{
		{"no credentials", nil},
		{"user id header without a token", map[string]string{"Grpc-Metadata-X-User-Id": "alice"}},
		{"token signed with another key", map[string]string{
			"Authorization": "Bearer " + mintHS256(t, []byte("other-secret"), validClaims()),
		}},
		{"malformed token", map[string]string{"Authorization": "Bearer not-a-jwt"}},
	}
	paths := []struct {
		path       string
		admitted   int    // status once admitted
		wantInBody string // served only once admitted
	}{
		{"/apps/", http.StatusOK, "session-viewer"},
		{"/apps/data-chart", http.StatusOK, "Data Chart App"},
		{"/apps/no-such-app", http.StatusNotFound, ""},
		{"/apps/bad$name", http.StatusBadRequest, ""},
	}

	h := appsServer(t,
		testHS256Authenticator(t, secret).UnaryServerInterceptor(),
		UserIDUnaryInterceptor(UserIDConfig{DefaultUserID: "default-user"}),
	)
	for _, p := range paths {
		for _, r := range rejected {
			t.Run(p.path+" "+r.name, func(t *testing.T) {
				rr := getApps(h, p.path, r.headers)
				assert.Equal(t, http.StatusUnauthorized, rr.Code)
				assert.NotContains(t, rr.Body.String(), "data-chart")
				assert.NotContains(t, rr.Body.String(), "Data Chart App")
				assert.NotContains(t, rr.Header().Get("Content-Type"), "text/html")
			})
		}
		t.Run(p.path+" valid token", func(t *testing.T) {
			rr := getApps(h, p.path, valid)
			assert.Equal(t, p.admitted, rr.Code)
			if p.wantInBody != "" {
				assert.Contains(t, rr.Body.String(), p.wantInBody)
			}
		})
	}
}

// With auth disabled only the user-ID interceptor runs. The /apps routes stay
// open unless the server requires a user ID, in which case they need the same
// header as the gateway routes.
func TestHandleApps_UserIDChain(t *testing.T) {
	tests := []struct {
		name    string
		cfg     UserIDConfig
		headers map[string]string
		want    int
	}{
		{"default user, no header", UserIDConfig{DefaultUserID: "default-user"}, nil, http.StatusOK},
		{"user id required, no header", UserIDConfig{RequireUserID: true}, nil, http.StatusUnauthorized},
		{"user id required, header sent", UserIDConfig{RequireUserID: true},
			map[string]string{"Grpc-Metadata-X-User-Id": "alice"}, http.StatusOK},
		{"user id longer than the limit", UserIDConfig{DefaultUserID: "default-user"},
			map[string]string{"Grpc-Metadata-X-User-Id": strings.Repeat("a", maxUserIDLength+1)}, http.StatusBadRequest},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := appsServer(t, UserIDUnaryInterceptor(tt.cfg))
			assert.Equal(t, tt.want, getApps(h, "/apps/data-chart", tt.headers).Code)
			assert.Equal(t, tt.want, getApps(h, "/apps/", tt.headers).Code)
		})
	}
}

// Interceptors see an /apps request under the name of the RPC it stands in for.
func TestHandleApps_InterceptorSeesRPCName(t *testing.T) {
	var methods []string
	h := appsServer(t, func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		methods = append(methods, info.FullMethod)
		return handler(ctx, req)
	})
	require.Equal(t, http.StatusOK, getApps(h, "/apps/", nil).Code)
	require.Equal(t, http.StatusOK, getApps(h, "/apps/data-chart", nil).Code)
	assert.Equal(t, []string{listUIAppsFullMethod, getUIAppFullMethod}, methods)
}

// The chain runs interceptors first-outermost, like grpc.ChainUnaryInterceptor,
// and is nil when there are none (embedders and tests that configure none get
// the previous behavior: every request admitted).
func TestChainUnaryInterceptors_Order(t *testing.T) {
	var order []string
	mk := func(name string) grpc.UnaryServerInterceptor {
		return func(ctx context.Context, req any, _ *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
			order = append(order, name)
			return handler(ctx, req)
		}
	}
	assert.Nil(t, chainUnaryInterceptors(nil))

	chain := chainUnaryInterceptors([]grpc.UnaryServerInterceptor{mk("first"), mk("second")})
	_, err := chain(context.Background(), nil, &grpc.UnaryServerInfo{},
		func(context.Context, any) (any, error) {
			order = append(order, "handler")
			return nil, nil
		})
	require.NoError(t, err)
	assert.Equal(t, []string{"first", "second", "handler"}, order)
}
