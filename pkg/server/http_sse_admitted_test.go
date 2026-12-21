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
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest"
	"go.uber.org/zap/zaptest/observer"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
)

// seedFinishedTurn stores a finished turn for (user, key) in the service's
// idempotency dedupe, which is scoped by the caller's identity. A StreamWeave
// call joins it, and streams text, only when it runs as that user with that
// key. That makes the identity StreamWeave itself resolves observable from
// the HTTP response, with no agent or LLM behind the service.
func seedFinishedTurn(t *testing.T, svc *MultiAgentServer, user, key, text string) {
	t.Helper()
	entry, isOwner, admitted := svc.weaveDedupe.begin(dedupeScope(user, key))
	require.True(t, isOwner && admitted)
	entry.finish(&loomv1.WeaveResponse{Text: text}, nil)
}

func readBody(t *testing.T, resp *http.Response) string {
	t.Helper()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return string(body)
}

// The identity the interceptors resolve is the identity StreamWeave runs
// under: the forwarded user with the user-ID interceptor alone, and the
// token's subject with the authenticator in front, whatever user the client
// asserts in a header. Each case seeds a finished turn for the expected user
// and for the user the call must not run as, and reads which one the SSE
// call joined.
func TestStreamWeaveSSE_IdentityReachesStreamWeave(t *testing.T) {
	secret := []byte("sse-identity-secret")
	valid := mintHS256(t, secret, validClaims()) // sub: user-123

	userID := UserIDStreamInterceptor(UserIDConfig{DefaultUserID: "default-user"})
	tests := []struct {
		name         string
		interceptors func(t *testing.T) []grpc.StreamServerInterceptor
		headers      map[string]string
		wantUser     string
		otherUser    string
	}{
		{
			name:         "forwarded user",
			interceptors: func(*testing.T) []grpc.StreamServerInterceptor { return []grpc.StreamServerInterceptor{userID} },
			headers:      map[string]string{"Grpc-Metadata-X-User-Id": "alice"},
			wantUser:     "alice",
			otherUser:    "default-user",
		},
		{
			name:         "default user when none is sent",
			interceptors: func(*testing.T) []grpc.StreamServerInterceptor { return []grpc.StreamServerInterceptor{userID} },
			wantUser:     "default-user",
			otherUser:    "",
		},
		{
			name: "token subject, not the user id header",
			interceptors: func(t *testing.T) []grpc.StreamServerInterceptor {
				return []grpc.StreamServerInterceptor{testHS256Authenticator(t, secret).StreamServerInterceptor(), userID}
			},
			headers: map[string]string{
				"Authorization":           "Bearer " + valid,
				"Grpc-Metadata-X-User-Id": "alice",
			},
			wantUser:  "user-123",
			otherUser: "alice",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			svc := NewMultiAgentServer(nil, nil)
			seedFinishedTurn(t, svc, tt.wantUser, "k1", "turn of "+tt.wantUser)
			seedFinishedTurn(t, svc, tt.otherUser, "k1", "turn of another user")

			h := NewHTTPServer(svc, "", "", zaptest.NewLogger(t))
			h.SetStreamInterceptors(tt.interceptors(t)...)

			headers := map[string]string{"Grpc-Metadata-X-Loom-Idempotency-Key": "k1"}
			for k, v := range tt.headers {
				headers[k] = v
			}
			resp := postSSE(t, h, headers)
			body := readBody(t, resp)

			assert.Equal(t, http.StatusOK, resp.StatusCode)
			assert.Equal(t, "text/event-stream", resp.Header.Get("Content-Type"))
			assert.Contains(t, body, "turn of "+tt.wantUser)
			assert.NotContains(t, body, "turn of another user")
		})
	}
}

// countingStream is what an interceptor that wraps the stream hands on: it
// counts the messages that pass through it in each direction.
type countingStream struct {
	grpc.ServerStream
	sent, received atomic.Int32
}

func (c *countingStream) SendMsg(m any) error {
	c.sent.Add(1)
	return c.ServerStream.SendMsg(m)
}

func (c *countingStream) RecvMsg(m any) error {
	c.received.Add(1)
	return c.ServerStream.RecvMsg(m)
}

// An interceptor that wraps the stream sees the SSE call as it would see the
// gRPC call: the request message is read through its RecvMsg and every event
// is sent through its SendMsg.
func TestStreamWeaveSSE_InterceptorWrappedStreamCarriesTheCall(t *testing.T) {
	svc := NewMultiAgentServer(nil, nil)
	seedFinishedTurn(t, svc, "alice", "k1", "turn of alice")

	var wrapped *countingStream
	var seenQuery string
	h := NewHTTPServer(svc, "", "", zaptest.NewLogger(t))
	h.SetStreamInterceptors(
		UserIDStreamInterceptor(UserIDConfig{DefaultUserID: "default-user"}),
		func(srv any, ss grpc.ServerStream, _ *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
			wrapped = &countingStream{ServerStream: ss}
			return handler(srv, &requestRecordingStream{ServerStream: wrapped, query: &seenQuery})
		},
	)

	resp := postSSE(t, h, map[string]string{
		"Grpc-Metadata-X-User-Id":              "alice",
		"Grpc-Metadata-X-Loom-Idempotency-Key": "k1",
	})
	body := readBody(t, resp)

	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Contains(t, body, "turn of alice")
	require.NotNil(t, wrapped)
	assert.Equal(t, int32(1), wrapped.received.Load(), "the request is read through the wrapped stream")
	assert.Equal(t, int32(1), wrapped.sent.Load(), "the joined turn's one event is sent through the wrapped stream")
	assert.Equal(t, "hi", seenQuery, "the interceptor reads the decoded request")
}

// requestRecordingStream records the query of the request message it reads.
type requestRecordingStream struct {
	grpc.ServerStream
	query *string
}

func (r *requestRecordingStream) RecvMsg(m any) error {
	if err := r.ServerStream.RecvMsg(m); err != nil {
		return err
	}
	if req, ok := m.(*loomv1.WeaveRequest); ok {
		*r.query = req.GetQuery()
	}
	return nil
}

// readCountingBody counts the bytes a handler reads from a request body.
type readCountingBody struct {
	io.Reader
	read atomic.Int64
}

func (b *readCountingBody) Read(p []byte) (int, error) {
	n, err := b.Reader.Read(p)
	b.read.Add(int64(n))
	return n, err
}

func (b *readCountingBody) Close() error { return nil }

// A call the interceptors refuse costs the server nothing from its body: not
// one byte is read before the caller is admitted. An admitted call's body is
// then read, and one that does not decode is a 400 with no stream started.
func TestStreamWeaveSSE_BodyIsReadOnlyAfterAdmission(t *testing.T) {
	reject := func(any, grpc.ServerStream, *grpc.StreamServerInfo, grpc.StreamHandler) error {
		return status.Error(codes.Unauthenticated, "authorization bearer token required")
	}
	admit := func(srv any, ss grpc.ServerStream, _ *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
		return handler(srv, ss)
	}

	tests := []struct {
		name        string
		interceptor grpc.StreamServerInterceptor
		body        string
		wantStatus  int
		wantRead    bool
	}{
		{"refused, valid body", reject, `{"query":"hi"}`, http.StatusUnauthorized, false},
		{"refused, body that does not decode", reject, `{not json`, http.StatusUnauthorized, false},
		{"admitted, body that does not decode", admit, `{not json`, http.StatusBadRequest, true},
		{"admitted, empty body", admit, ``, http.StatusBadRequest, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := NewHTTPServer(nil, "", "", zaptest.NewLogger(t))
			h.SetStreamInterceptors(tt.interceptor)

			body := &readCountingBody{Reader: strings.NewReader(tt.body)}
			req := httptest.NewRequest(http.MethodPost, "/v1/weave:stream", body)
			rr := httptest.NewRecorder()
			h.handleStreamWeaveSSE(rr, req)

			assert.Equal(t, tt.wantStatus, rr.Code)
			assert.NotEqual(t, "text/event-stream", rr.Header().Get("Content-Type"))
			assert.Equal(t, tt.wantRead, body.read.Load() > 0, "bytes read from the body: %d", body.read.Load())
		})
	}
}

// The handler the server serves bounds every request body. An SSE request
// larger than the limit is a 413 with no stream started; one at the limit
// decodes. The limit also applies to a route that never reads its body.
func TestHandler_RequestBodyLimit(t *testing.T) {
	svc := NewMultiAgentServer(nil, nil)
	seedFinishedTurn(t, svc, "default-user", "k1", "turn within the limit")

	h := NewHTTPServer(svc, "", "127.0.0.1:1", zaptest.NewLogger(t))
	h.SetStreamInterceptors(UserIDStreamInterceptor(UserIDConfig{DefaultUserID: "default-user"}))
	handler, err := h.Handler(t.Context())
	require.NoError(t, err)
	ts := httptest.NewServer(handler)
	t.Cleanup(ts.Close)

	post := func(t *testing.T, body string) *http.Response {
		t.Helper()
		req, err := http.NewRequest(http.MethodPost, ts.URL+"/v1/weave:stream", strings.NewReader(body))
		require.NoError(t, err)
		req.Header.Set("Grpc-Metadata-X-Loom-Idempotency-Key", "k1")
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		t.Cleanup(func() { _ = resp.Body.Close() })
		return resp
	}
	// A JSON body of exactly n bytes: the query is padded to fill it.
	bodyOfSize := func(n int) string {
		const frame = `{"query":""}`
		return `{"query":"` + strings.Repeat("a", n-len(frame)) + `"}`
	}

	t.Run("over the limit", func(t *testing.T) {
		resp := post(t, bodyOfSize(maxRequestBodyBytes+1))
		body := readBody(t, resp)
		assert.Equal(t, http.StatusRequestEntityTooLarge, resp.StatusCode)
		assert.NotEqual(t, "text/event-stream", resp.Header.Get("Content-Type"))
		assert.Contains(t, body, "request body is larger than")
	})

	t.Run("at the limit", func(t *testing.T) {
		resp := post(t, bodyOfSize(maxRequestBodyBytes))
		body := readBody(t, resp)
		assert.Equal(t, http.StatusOK, resp.StatusCode)
		assert.Contains(t, body, "turn within the limit")
	})

	// A gateway route is under the same limit: the gateway cannot read the
	// body past it and answers 400 before it calls the gRPC server (which is
	// not listening in this test, so a forwarded call would be a 503).
	t.Run("gateway route over the limit", func(t *testing.T) {
		resp, err := http.Post(ts.URL+"/v1/weave", "application/json",
			strings.NewReader(bodyOfSize(maxRequestBodyBytes+1)))
		require.NoError(t, err)
		t.Cleanup(func() { _ = resp.Body.Close() })
		body := readBody(t, resp)
		assert.Equal(t, http.StatusBadRequest, resp.StatusCode, body)
		assert.Contains(t, body, "request body too large")
	})
}

// A Grpc-Timeout header is the deadline of the SSE turn, as it is on a
// gateway route. The turn here joins a run that never finishes; the stream
// starts, and ends with an error event when the deadline passes.
func TestStreamWeaveSSE_GrpcTimeoutHeaderIsTheDeadline(t *testing.T) {
	svc := NewMultiAgentServer(nil, nil)
	_, isOwner, admitted := svc.weaveDedupe.begin(dedupeScope("default-user", "k1"))
	require.True(t, isOwner && admitted)

	h := NewHTTPServer(svc, "", "", zaptest.NewLogger(t))
	h.SetStreamInterceptors(UserIDStreamInterceptor(UserIDConfig{DefaultUserID: "default-user"}))

	start := time.Now()
	resp := postSSE(t, h, map[string]string{
		"Grpc-Metadata-X-Loom-Idempotency-Key": "k1",
		"Grpc-Timeout":                         "200m", // 200 milliseconds
	})
	body := readBody(t, resp)

	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, "text/event-stream", resp.Header.Get("Content-Type"))
	assert.Contains(t, body, "context deadline exceeded")
	assert.Contains(t, body, "EXECUTION_STAGE_FAILED")
	assert.Less(t, time.Since(start), 10*time.Second)
}

// A refused request on an in-process route leaves one log line that names
// the route, the gRPC code, the HTTP status and the caller's address, and
// carries no credential.
func TestInProcessRoutes_RefusalIsLogged(t *testing.T) {
	const token = "Bearer not-a-jwt-but-still-a-secret"
	secret := []byte("refusal-log-secret")

	tests := []struct {
		name       string
		do         func(h *HTTPServer) *httptest.ResponseRecorder
		wantMethod string
		wantPath   string
	}{
		{
			name: "sse",
			do: func(h *HTTPServer) *httptest.ResponseRecorder {
				req := httptest.NewRequest(http.MethodPost, "/v1/weave:stream", strings.NewReader(`{"query":"hi"}`))
				req.Header.Set("Authorization", token)
				rr := httptest.NewRecorder()
				h.handleStreamWeaveSSE(rr, req)
				return rr
			},
			wantMethod: streamWeaveFullMethod,
			wantPath:   "/v1/weave:stream",
		},
		{
			name: "apps",
			do: func(h *HTTPServer) *httptest.ResponseRecorder {
				return getApps(h, "/apps/data-chart", map[string]string{"Authorization": token})
			},
			wantMethod: getUIAppFullMethod,
			wantPath:   "/apps/data-chart",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			core, logs := observer.New(zapcore.InfoLevel)
			h := NewHTTPServer(nil, "", "", zap.New(core))
			h.SetAppHTMLProvider(newTestProvider())
			authr := testHS256Authenticator(t, secret)
			h.SetStreamInterceptors(authr.StreamServerInterceptor())
			h.SetUnaryInterceptors(authr.UnaryServerInterceptor())

			rr := tt.do(h)
			require.Equal(t, http.StatusUnauthorized, rr.Code)

			entries := logs.FilterMessage("HTTP request refused").All()
			require.Len(t, entries, 1)
			fields := entries[0].ContextMap()
			assert.Equal(t, tt.wantMethod, fields["grpc_method"])
			assert.Equal(t, tt.wantPath, fields["path"])
			assert.Equal(t, codes.Unauthenticated.String(), fields["grpc_code"])
			assert.EqualValues(t, http.StatusUnauthorized, fields["http_status"])
			assert.NotEmpty(t, fields["remote_addr"])
			for k, v := range fields {
				assert.NotContains(t, fmt.Sprint(v), "not-a-jwt", "field %s carries the credential", k)
			}
			assert.NotContains(t, entries[0].Message, "not-a-jwt")
		})
	}
}

// The unary chain sees the request message of the RPC an /apps route stands
// in for, as it would on the gRPC door.
func TestHandleApps_InterceptorSeesRequestMessage(t *testing.T) {
	var reqs []any
	h := appsServer(t, func(ctx context.Context, req any, _ *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		reqs = append(reqs, req)
		return handler(ctx, req)
	})
	require.Equal(t, http.StatusOK, getApps(h, "/apps/", nil).Code)
	require.Equal(t, http.StatusOK, getApps(h, "/apps/data-chart", nil).Code)

	require.Len(t, reqs, 2)
	assert.IsType(t, &loomv1.ListUIAppsRequest{}, reqs[0])
	get, ok := reqs[1].(*loomv1.GetUIAppRequest)
	require.True(t, ok, "got %T", reqs[1])
	assert.Equal(t, "data-chart", get.GetName())
}

// uploadRecorder is a LoomService that accepts UploadArtifact and records
// the size of the content it received.
type uploadRecorder struct {
	loomv1.UnimplementedLoomServiceServer
	received atomic.Int64
}

func (u *uploadRecorder) UploadArtifact(_ context.Context, req *loomv1.UploadArtifactRequest) (*loomv1.UploadArtifactResponse, error) {
	u.received.Store(int64(len(req.GetContent())))
	return &loomv1.UploadArtifactResponse{}, nil
}

// The request-body limit takes over HTTP what the gRPC server accepts, for
// the encodings it is sized for. A bytes field is base64 in JSON, so an
// upload whose message is just under the gRPC limit is a JSON body a third
// larger: it reaches the service. So does non-ASCII text written as \u
// escapes, at three times its size. An upload whose message is over the
// gRPC limit, in a body under the HTTP limit, is refused by the gRPC server,
// not by the HTTP door. The limit is not a ceiling for every encoding, and
// one case pins what it refuses.
func TestHandler_RequestBodyLimitAdmitsWhatGRPCAccepts(t *testing.T) {
	svc := &uploadRecorder{}
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	grpcServer := grpc.NewServer()
	loomv1.RegisterLoomServiceServer(grpcServer, svc)
	go func() { _ = grpcServer.Serve(lis) }()
	t.Cleanup(grpcServer.Stop)

	h := NewHTTPServer(nil, "", lis.Addr().String(), zaptest.NewLogger(t))
	handler, err := h.Handler(t.Context())
	require.NoError(t, err)
	ts := httptest.NewServer(handler)
	t.Cleanup(ts.Close)

	upload := func(t *testing.T, contentBytes int) (int, string, int) {
		t.Helper()
		content := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{0xAB}, contentBytes))
		body := `{"name":"f.bin","content":"` + content + `"}`
		resp, err := http.Post(ts.URL+"/v1/artifacts", "application/json", strings.NewReader(body))
		require.NoError(t, err)
		t.Cleanup(func() { _ = resp.Body.Close() })
		return resp.StatusCode, readBody(t, resp), len(body)
	}

	t.Run("message just under the gRPC limit", func(t *testing.T) {
		const contentBytes = grpcMaxReceiveBytes - 1024
		status, body, bodyBytes := upload(t, contentBytes)
		require.Greater(t, bodyBytes, grpcMaxReceiveBytes, "the JSON body is larger than the gRPC limit")
		require.Less(t, bodyBytes, maxRequestBodyBytes)
		assert.Equal(t, http.StatusOK, status, body)
		assert.EqualValues(t, contentBytes, svc.received.Load())
	})

	// Non-ASCII text as \u escapes, the way Python's json module writes it
	// by default: an emoji is 4 bytes of UTF-8 and 12 bytes of JSON.
	t.Run("escaped non-ASCII text, message just under the gRPC limit", func(t *testing.T) {
		svc.received.Store(-1)
		const emoji = (grpcMaxReceiveBytes - 1024) / 4
		body := `{"name":"f.bin","purpose":"` + strings.Repeat(`\ud83d\ude00`, emoji) + `"}`
		require.Greater(t, len(body), 2*grpcMaxReceiveBytes, "the JSON body is nearly three times the message")
		require.Less(t, len(body), maxRequestBodyBytes)
		resp, err := http.Post(ts.URL+"/v1/artifacts", "application/json", strings.NewReader(body))
		require.NoError(t, err)
		t.Cleanup(func() { _ = resp.Body.Close() })
		assert.Equal(t, http.StatusOK, resp.StatusCode, readBody(t, resp))
		assert.EqualValues(t, 0, svc.received.Load(), "the service ran (with no content)")
	})

	// What the limit does not cover: ASCII written as \u escapes is six
	// times its size, so a message under the gRPC limit can be a body over
	// the HTTP limit. The HTTP door refuses it; the service is not called.
	t.Run("escaped ASCII text, body over the HTTP limit", func(t *testing.T) {
		svc.received.Store(-1)
		const chars = maxRequestBodyBytes/6 + 1024 // under the gRPC limit as a message
		require.Less(t, chars, grpcMaxReceiveBytes)
		body := `{"name":"f.bin","purpose":"` + strings.Repeat(`\u0061`, chars) + `"}`
		resp, err := http.Post(ts.URL+"/v1/artifacts", "application/json", strings.NewReader(body))
		require.NoError(t, err)
		t.Cleanup(func() { _ = resp.Body.Close() })
		assert.Equal(t, http.StatusBadRequest, resp.StatusCode, readBody(t, resp))
		assert.EqualValues(t, -1, svc.received.Load(), "the service was not called")
	})

	t.Run("message over the gRPC limit, body under the HTTP limit", func(t *testing.T) {
		svc.received.Store(0)
		status, body, bodyBytes := upload(t, grpcMaxReceiveBytes+1024)
		require.Less(t, bodyBytes, maxRequestBodyBytes)
		assert.Equal(t, http.StatusTooManyRequests, status, body) // the gateway's status for ResourceExhausted
		assert.Contains(t, body, "received message larger than max")
		assert.Zero(t, svc.received.Load())
	})
}

// A response writer that cannot flush cannot carry SSE: the handler answers
// 500 before it runs anything.
func TestStreamWeaveSSE_WriterThatCannotFlush(t *testing.T) {
	ran := false
	h := NewHTTPServer(nil, "", "", zaptest.NewLogger(t))
	h.SetStreamInterceptors(func(any, grpc.ServerStream, *grpc.StreamServerInfo, grpc.StreamHandler) error {
		ran = true
		return nil
	})
	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/weave:stream", strings.NewReader(`{"query":"hi"}`))
	h.handleStreamWeaveSSE(struct{ http.ResponseWriter }{rr}, req)

	assert.Equal(t, http.StatusInternalServerError, rr.Code)
	assert.False(t, ran)
}

// A header the gateway's rules cannot map to gRPC metadata is a 400 on the
// in-process routes, as on a gateway route, with the gRPC error's message
// and a log line.
func TestInProcessRoutes_MalformedGrpcTimeoutIsRefusedAndLogged(t *testing.T) {
	core, logs := observer.New(zapcore.InfoLevel)
	h := NewHTTPServer(nil, "", "", zap.New(core))
	h.SetAppHTMLProvider(newTestProvider())
	admit := func(ctx context.Context, req any, _ *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		return handler(ctx, req)
	}
	h.SetUnaryInterceptors(admit)

	sse := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/weave:stream", strings.NewReader(`{"query":"hi"}`))
	req.Header.Set("Grpc-Timeout", "soon")
	h.handleStreamWeaveSSE(sse, req)
	apps := getApps(h, "/apps/", map[string]string{"Grpc-Timeout": "soon"})

	for name, rr := range map[string]*httptest.ResponseRecorder{"sse": sse, "apps": apps} {
		assert.Equal(t, http.StatusBadRequest, rr.Code, name)
		assert.Contains(t, rr.Body.String(), "invalid grpc-timeout", name)
		assert.NotContains(t, rr.Body.String(), "rpc error", name)
	}
	assert.Len(t, logs.FilterMessage("HTTP request refused").All(), 2)
}
