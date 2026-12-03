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

package phoenix

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/teradata-labs/loom/pkg/observability"
)

func TestNew_BaseURLRules(t *testing.T) {
	tests := []struct {
		name    string
		url     string
		wantErr string
	}{
		{name: "https remote", url: "https://phoenix.example"},
		{name: "https with port and prefix", url: "https://phoenix.example:8443/phoenix"},
		{name: "http localhost", url: "http://localhost:6006"},
		{name: "http 127.0.0.1", url: "http://127.0.0.1:6006"},
		{name: "http 127.x loopback", url: "http://127.1.2.3"},
		{name: "http ipv6 loopback", url: "http://[::1]:6006"},
		{name: "http remote host", url: "http://phoenix.example:6006", wantErr: "cleartext http"},
		{name: "http private address", url: "http://10.0.0.5:6006", wantErr: "cleartext http"},
		{name: "userinfo", url: "https://user:s3cret-pw@phoenix.example", wantErr: "user info"},
		{name: "user only", url: "https://user@phoenix.example", wantErr: "user info"},
		{name: "query", url: "https://phoenix.example/?token=abc", wantErr: "query"},
		{name: "empty query", url: "https://phoenix.example/?", wantErr: "query"},
		{name: "fragment", url: "https://phoenix.example/#frag", wantErr: "fragment"},
		{name: "empty fragment", url: "https://phoenix.example/#", wantErr: "fragment"},
		{name: "other scheme", url: "ftp://127.0.0.1", wantErr: "scheme"},
		{name: "relative", url: "/v1", wantErr: "absolute"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, err := New(Config{BaseURL: tt.url, APIKey: "the-key"})
			if tt.wantErr == "" {
				require.NoError(t, err)
				require.NotNil(t, c)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
			assert.NotContains(t, err.Error(), "s3cret-pw", "a rejected URL's password is not echoed")
			assert.NotContains(t, err.Error(), "the-key")
		})
	}
}

// recordingServer records the Authorization header of every request.
type recordingServer struct {
	*httptest.Server
	mu    sync.Mutex
	auths []string
}

func (s *recordingServer) record(r *http.Request) {
	s.mu.Lock()
	s.auths = append(s.auths, r.Header.Get("Authorization"))
	s.mu.Unlock()
}

func (s *recordingServer) seen() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.auths...)
}

func newProjectServer(t *testing.T) *recordingServer {
	t.Helper()
	rs := &recordingServer{}
	rs.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rs.record(r)
		_, _ = w.Write([]byte(`{"data":{"id":"p","name":"default"}}`))
	}))
	t.Cleanup(rs.Close)
	return rs
}

func TestRedirect_KeyDoesNotLeaveOrigin(t *testing.T) {
	other := newProjectServer(t)

	origin := &recordingServer{}
	origin.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin.record(r)
		switch r.URL.Path {
		case "/v1/projects/same":
			http.Redirect(w, r, "/v1/projects/final", http.StatusFound)
		case "/v1/projects/away":
			http.Redirect(w, r, other.URL+"/v1/projects/default", http.StatusTemporaryRedirect)
		default:
			_, _ = w.Write([]byte(`{"data":{"id":"p","name":"default"}}`))
		}
	}))
	t.Cleanup(origin.Close)

	c, err := New(Config{BaseURL: origin.URL, APIKey: "test-key", RetryBackoff: time.Millisecond})
	require.NoError(t, err)

	_, err = c.GetProject(context.Background(), "same")
	require.NoError(t, err)
	assert.Equal(t, []string{"Bearer test-key", "Bearer test-key"}, origin.seen(), "same-origin redirect keeps the key")

	_, err = c.GetProject(context.Background(), "away")
	require.NoError(t, err)
	require.Len(t, other.seen(), 1)
	assert.Empty(t, other.seen()[0], "another origin (another port on the same host) does not receive the key")
}

func TestRedirect_HTTPSToHTTPDropsKey(t *testing.T) {
	plain := newProjectServer(t)

	tlsSrv := &recordingServer{}
	tlsSrv.Server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tlsSrv.record(r)
		http.Redirect(w, r, plain.URL+"/v1/projects/default", http.StatusFound)
	}))
	t.Cleanup(tlsSrv.Close)

	c, err := New(Config{BaseURL: tlsSrv.URL, APIKey: "test-key", HTTPClient: tlsSrv.Client()})
	require.NoError(t, err)
	_, err = c.GetProject(context.Background(), "default")
	require.NoError(t, err)
	assert.Equal(t, []string{"Bearer test-key"}, tlsSrv.seen())
	require.Len(t, plain.seen(), 1)
	assert.Empty(t, plain.seen()[0], "https-to-http redirect does not receive the key")
}

func TestRedirect_SameHostDowngradeIsAnotherOrigin(t *testing.T) {
	c, err := New(Config{BaseURL: "https://phoenix.example", APIKey: "test-key"})
	require.NoError(t, err)

	check := func(target string) string {
		u, perr := url.Parse(target)
		require.NoError(t, perr)
		req := &http.Request{URL: u, Header: http.Header{"Authorization": []string{"Bearer test-key"}}}
		require.NoError(t, c.http.CheckRedirect(req, []*http.Request{{}}))
		return req.Header.Get("Authorization")
	}
	assert.Equal(t, "Bearer test-key", check("https://phoenix.example/v1/x"))
	assert.Equal(t, "Bearer test-key", check("https://PHOENIX.example:443/v1/x"), "default port and host case are normalized")
	assert.Empty(t, check("http://phoenix.example/v1/x"), "scheme downgrade")
	assert.Empty(t, check("http://phoenix.example:443/v1/x"), "scheme downgrade on the same port")
	assert.Empty(t, check("https://api.phoenix.example/v1/x"), "subdomain")
	assert.Empty(t, check("https://phoenix.example:8443/v1/x"), "other port")
}

func TestRedirect_CallerClientKeptAndPolicyChained(t *testing.T) {
	var called int32
	caller := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
		atomic.AddInt32(&called, 1)
		return http.ErrUseLastResponse
	}}
	orig := caller.CheckRedirect

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/elsewhere", http.StatusFound)
	}))
	t.Cleanup(srv.Close)
	c, err := New(Config{BaseURL: srv.URL, APIKey: "k", HTTPClient: caller})
	require.NoError(t, err)

	_, err = c.GetProject(context.Background(), "p")
	var apiErr *APIError
	require.True(t, errors.As(err, &apiErr), "caller policy stopped at the 302")
	assert.Equal(t, http.StatusFound, apiErr.StatusCode)
	assert.Equal(t, int32(1), atomic.LoadInt32(&called))
	assert.Equal(t, fmt.Sprintf("%p", orig), fmt.Sprintf("%p", caller.CheckRedirect), "caller's client is not modified")
}

func TestListSpans_CumulativeByteBudget(t *testing.T) {
	page := `{"data":[{"name":"` + strings.Repeat("s", 60) + `","context":{"trace_id":"t","span_id":"1"}}],"next_cursor":"more"}`
	var calls int32
	c, _ := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		_, _ = w.Write([]byte(page))
	}), func(c *Config) { c.MaxResponseBytes = int64(len(page))*2 + 10 })

	got, err := c.ListSpans(context.Background(), "default", SpanQuery{TraceID: "t"})
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrResponseTooLarge, "each page fits, the sum does not")
	assert.Equal(t, 2, got.PagesFetched, "pages within the budget are returned")
	assert.Equal(t, int32(3), atomic.LoadInt32(&calls))
}

func TestDoJSON_RetriedBodiesCountAgainstBudget(t *testing.T) {
	errBody := strings.Repeat("e", 100)
	c, _ := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(errBody))
	}), func(c *Config) { c.MaxResponseBytes = 250 })
	_, err := c.GetProject(context.Background(), "default")
	assert.ErrorIs(t, err, ErrResponseTooLarge, "the third 100-byte attempt exceeds 250 bytes")
}

func TestDoJSON_GETTimeout(t *testing.T) {
	c, _ := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(2 * time.Second):
		}
	}), func(c *Config) { c.RequestTimeout = 30 * time.Millisecond })
	start := time.Now()
	_, err := c.GetProject(context.Background(), "default")
	require.Error(t, err)
	assert.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Less(t, time.Since(start), time.Second, "three timed-out attempts stay well under the handler's delay")
}

func TestVersion_PlainText(t *testing.T) {
	c, _ := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/arize_phoenix_version", r.URL.Path)
		_, _ = w.Write([]byte("20.22.0\n"))
	}), nil)
	v, err := c.Version(context.Background())
	require.NoError(t, err)
	assert.Equal(t, "20.22.0", v)
}

func TestChat_AddsMissingDefaultContexts(t *testing.T) {
	var got []map[string]any
	c, _ := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body struct {
			Contexts []map[string]any `json:"contexts"`
		}
		require.NoError(t, json.Unmarshal(raw, &body))
		got = body.Contexts
		_, _ = w.Write([]byte(sse(`{"type":"finish"}`, `[DONE]`)))
	}), nil)

	tc, err := NewTraceContext("UHJvamVjdDox", "d8f19f723c0b840e788cbfa0aed7c22c")
	require.NoError(t, err)
	_, err = c.Chat(context.Background(), "s", ChatRequest{
		Model: testModel, Message: NewUserMessage("q"), Contexts: []any{tc},
	}, StreamParserConfig{})
	require.NoError(t, err)
	require.Len(t, got, 4)
	assert.Equal(t, "trace", got[0]["type"])
	assert.Equal(t, map[string]any{"type": "graphql", "mutationsEnabled": false}, got[1])
	assert.Equal(t, map[string]any{"type": "web_access", "enabled": false}, got[2])
	assert.Equal(t, map[string]any{"type": "subagents", "enabled": false}, got[3])

	// No contexts at all: the three defaults are still sent.
	_, err = c.Chat(context.Background(), "s", ChatRequest{Model: testModel, Message: NewUserMessage("q")}, StreamParserConfig{})
	require.NoError(t, err)
	require.Len(t, got, 3)

	// A context the caller set is not duplicated.
	_, err = c.Chat(context.Background(), "s", ChatRequest{
		Model: testModel, Message: NewUserMessage("q"),
		Contexts: []any{ToggleContext{Type: "web_access", Enabled: false}},
	}, StreamParserConfig{})
	require.NoError(t, err)
	require.Len(t, got, 3)

	_, err = c.Chat(context.Background(), "s", ChatRequest{
		Model: testModel, Message: NewUserMessage("q"), Contexts: []any{"not-an-object"},
	}, StreamParserConfig{})
	require.Error(t, err)
}

func TestChat_StreamBoundedByOperationBudget(t *testing.T) {
	var chunks []string
	for i := 0; i < 100; i++ {
		chunks = append(chunks, `{"type":"text-delta","id":"t","delta":"0123456789"}`)
	}
	chunks = append(chunks, `{"type":"finish"}`, `[DONE]`)
	c, _ := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(sse(chunks...)))
	}), func(c *Config) { c.MaxResponseBytes = 1024 })

	// A larger parser limit does not raise the client's budget.
	turn, err := c.Chat(context.Background(), "s", ChatRequest{Model: testModel, Message: NewUserMessage("q")},
		StreamParserConfig{MaxBytes: 1 << 20})
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrResponseTooLarge)
	require.NotNil(t, turn)
	assert.True(t, turn.Truncated)
}

func TestChat_ErrorBodyBoundedByBudget(t *testing.T) {
	c, _ := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(strings.Repeat("x", 500)))
	}), func(c *Config) { c.MaxResponseBytes = 100 })
	_, err := c.Chat(context.Background(), "s", ChatRequest{Model: testModel, Message: NewUserMessage("q")}, StreamParserConfig{})
	assert.ErrorIs(t, err, ErrResponseTooLarge)
}

func TestClient_SpansCarryNoSecrets(t *testing.T) {
	const (
		key    = "KEY-SECRET-123"
		body   = "BODY-SECRET-456"
		prompt = "PROMPT-SECRET-789"
		answer = "ANSWER-SECRET-000"
	)
	tracer := observability.NewMockTracer()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/chat"):
			_, _ = w.Write([]byte(sse(`{"type":"text-delta","id":"t","delta":"`+answer+`"}`, `{"type":"finish"}`)))
		case strings.HasPrefix(r.URL.Path, "/v1/agent_sessions/"):
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"code":"agent_session_busy","message":"` + body + `"}`))
		default:
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(body))
		}
	}))
	t.Cleanup(srv.Close)
	c, err := New(Config{BaseURL: srv.URL, APIKey: key, Tracer: tracer})
	require.NoError(t, err)

	_, err = c.GetProject(context.Background(), "default")
	require.Error(t, err)
	assert.NotContains(t, err.Error(), key)
	_, err = c.GetAgentSession(context.Background(), "s")
	require.Error(t, err)
	turn, err := c.Chat(context.Background(), "s", ChatRequest{Model: testModel, Message: NewUserMessage(prompt)}, StreamParserConfig{})
	require.NoError(t, err)
	assert.Equal(t, answer, turn.Text)

	spans := tracer.GetSpans()
	require.Len(t, spans, 3, "one span per call")
	names := make([]string, 0, len(spans))
	for _, s := range spans {
		names = append(names, s.Name)
		assert.Equal(t, MetaAgentSentinel, s.Attributes[AttrMetaAgent])
		dump := fmt.Sprintf("%+v", *s)
		for _, secret := range []string{key, body, prompt, answer} {
			assert.NotContains(t, dump, secret, "span %s", s.Name)
		}
	}
	assert.Equal(t, []string{"phoenix.rest.get_project", "phoenix.rest.get_agent_session", "phoenix.rest.agent_session_chat"}, names)
	assert.Equal(t, observability.StatusError, spans[0].Status.Code)
	assert.Contains(t, spans[0].Status.Message, "HTTP 403")
	assert.Contains(t, spans[1].Status.Message, ConflictSessionBusy)
}

func TestSpanError_TransportErrorDropsURL(t *testing.T) {
	err := &url.Error{Op: "Get", URL: "https://phoenix.example/v1/projects/p/spans?attribute=user.secret%3A1", Err: errors.New("dial failed")}
	got := spanError(fmt.Errorf("phoenix: GET /v1/projects/p/spans: %w", err))
	assert.NotContains(t, got.Error(), "user.secret")
	assert.NotContains(t, got.Error(), "phoenix.example")
}
