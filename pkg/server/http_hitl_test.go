// Copyright © 2026 Teradata Corporation - All Rights Reserved.
package server

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/stretchr/testify/require"
	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/observability"
	"go.uber.org/zap"
	"google.golang.org/protobuf/proto"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/teradata-labs/loom/pkg/shuttle"
	"github.com/teradata-labs/loom/pkg/storage/postgres"
)

const hitlTestToken = "test-hitl-operator-token-at-least-32-bytes"

func newHITLTestStore(t *testing.T, kind string, expires time.Time) shuttle.HumanRequestStore {
	t.Helper()
	store := shuttle.NewInMemoryHumanRequestStore()
	if err := store.Store(context.Background(), &shuttle.HumanRequest{
		ID: "req-1", AgentID: "test-agent", SessionID: "s1",
		RequestType: kind, Status: "pending", ExpiresAt: expires,
	}); err != nil {
		t.Fatal(err)
	}
	return store
}

func hitlHTTPCall(srv *HTTPServer, method, path, token, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.RemoteAddr = "127.0.0.1:12345"
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	srv.gatewayHandler(http.NotFoundHandler()).ServeHTTP(rec, req)
	return rec
}

func TestHITLHTTPRespondRequiresDedicatedAuth(t *testing.T) {
	store := newHITLTestStore(t, "approval", time.Now().Add(time.Minute))
	srv := &HTTPServer{hitlStore: store}
	if got := hitlHTTPCall(srv, "POST", "/v1/human-requests/req-1:respond", "", `{"status":"approved"}`); got.Code != http.StatusServiceUnavailable {
		t.Fatalf("disabled endpoint: got %d", got.Code)
	}
	_ = srv.SetHumanRequestOperators(map[string]string{"alice": "short"})
	if len(srv.hitlOperators) != 0 {
		t.Fatal("short token should not enable endpoint")
	}
	require.NoError(t, srv.SetHumanRequestOperators(map[string]string{"alice": hitlTestToken}))
	if got := hitlHTTPCall(srv, "POST", "/v1/human-requests/req-1:respond", "", `{"status":"approved"}`); got.Code != http.StatusUnauthorized {
		t.Fatalf("missing token: got %d", got.Code)
	}
	if got := hitlHTTPCall(srv, "POST", "/v1/human-requests/req-1:respond", "invalid", `{"status":"approved"}`); got.Code != http.StatusUnauthorized {
		t.Fatalf("wrong token: got %d", got.Code)
	}
	if got := hitlHTTPCall(srv, "GET", "/v1/human-requests/req-1:respond", hitlTestToken, ""); got.Code != http.StatusMethodNotAllowed {
		t.Fatalf("wrong method: got %d", got.Code)
	}
	before, _ := store.Get(context.Background(), "req-1")
	if before.Status != "pending" {
		t.Fatalf("unauthenticated request changed hold to %s", before.Status)
	}
}

func TestHITLHTTPRespondRejectsUnencryptedRemoteRequest(t *testing.T) {
	srv := &HTTPServer{hitlStore: newHITLTestStore(t, "approval", time.Now().Add(time.Minute))}
	require.NoError(t, srv.SetHumanRequestOperators(map[string]string{"alice": hitlTestToken}))
	req := httptest.NewRequest("POST", "/v1/human-requests/req-1:respond", strings.NewReader(`{"status":"approved"}`))
	req.RemoteAddr = "198.51.100.4:9000"
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+hitlTestToken)
	rec := httptest.NewRecorder()
	srv.gatewayHandler(http.NotFoundHandler()).ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("unencrypted remote request: got %d", rec.Code)
	}
}

func TestHITLHTTPRespondRecordsOnlyWonCAS(t *testing.T) {
	store := newHITLTestStore(t, "approval", time.Now().Add(time.Minute))
	srv := &HTTPServer{hitlStore: store}
	require.NoError(t, srv.SetHumanRequestOperators(map[string]string{"alice": hitlTestToken}))
	rec := hitlHTTPCall(srv, "POST", "/v1/human-requests/req-1:respond", hitlTestToken, `{"status":"approved","response":"yes"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("response: got %d: %s", rec.Code, rec.Body.String())
	}
	row, err := store.Get(context.Background(), "req-1")
	if err != nil || row.Status != "approved" || row.Response != "yes" || row.RespondedBy != "operator:alice" {
		t.Fatalf("stored response was not verified: %+v, %v", row, err)
	}
	// A previously decided row must not return success on the second call.
	if got := hitlHTTPCall(srv, "POST", "/v1/human-requests/req-1:respond", hitlTestToken, `{"status":"rejected"}`); got.Code != http.StatusConflict {
		t.Fatalf("already decided: got %d", got.Code)
	}
}

type noWriteHITLStore struct{ shuttle.HumanRequestStore }

func (s noWriteHITLStore) DecideRequest(_ context.Context, _, _, _, _ string, _ map[string]interface{}) (shuttle.DecisionOutcome, error) {
	return shuttle.DecisionAlreadyDecided, nil // emulate a lost CAS write
}

func TestHITLHTTPRespondRejectsLostCAS(t *testing.T) {
	store := newHITLTestStore(t, "approval", time.Now().Add(time.Minute))
	srv := &HTTPServer{hitlStore: noWriteHITLStore{store}}
	require.NoError(t, srv.SetHumanRequestOperators(map[string]string{"alice": hitlTestToken}))
	if got := hitlHTTPCall(srv, "POST", "/v1/human-requests/req-1:respond", hitlTestToken, `{"status":"approved"}`); got.Code != http.StatusConflict {
		t.Fatalf("unrecorded response: got %d", got.Code)
	}
}

func TestHITLHTTPRespondRefusesParkedExpiredAndMalformed(t *testing.T) {
	cases := []struct {
		name    string
		kind    string
		expires time.Time
		path    string
		body    string
		want    int
	}{
		{"parked", "parked", time.Now().Add(time.Minute), "/v1/human-requests/req-1:respond", `{"status":"approved"}`, http.StatusConflict},
		{"expired", "approval", time.Now().Add(-time.Minute), "/v1/human-requests/req-1:respond", `{"status":"approved"}`, http.StatusConflict},
		{"unknown fields", "approval", time.Now().Add(time.Minute), "/v1/human-requests/req-1:respond", `{"status":"approved","foo":1}`, http.StatusBadRequest},
		{"trailing JSON", "approval", time.Now().Add(time.Minute), "/v1/human-requests/req-1:respond", `{"status":"approved"}{}`, http.StatusBadRequest},
		{"invalid status", "approval", time.Now().Add(time.Minute), "/v1/human-requests/req-1:respond", `{"status":"Approved"}`, http.StatusBadRequest},
		{"oversized", "approval", time.Now().Add(time.Minute), "/v1/human-requests/req-1:respond", `{"status":"approved","response":"` + strings.Repeat("a", 17<<10) + `"}`, http.StatusRequestEntityTooLarge},
		{"nested path", "approval", time.Now().Add(time.Minute), "/v1/human-requests/other/req-1:respond", `{"status":"approved"}`, http.StatusBadRequest},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := &HTTPServer{hitlStore: newHITLTestStore(t, tc.kind, tc.expires)}
			require.NoError(t, srv.SetHumanRequestOperators(map[string]string{"alice": hitlTestToken}))
			got := hitlHTTPCall(srv, "POST", tc.path, hitlTestToken, tc.body)
			if got.Code != tc.want {
				t.Fatalf("got %d want %d: %s", got.Code, tc.want, got.Body.String())
			}
		})
	}
}

type tenantCheckedHITLStore struct{ shuttle.HumanRequestStore }

func (s tenantCheckedHITLStore) DecideRequest(ctx context.Context, id, status, response, by string, data map[string]interface{}) (shuttle.DecisionOutcome, error) {
	if postgres.UserIDFromContext(ctx) != "user-123" {
		return "", shuttle.ErrHumanRequestNotFound
	}
	return s.HumanRequestStore.(shuttle.HumanDecisionStore).DecideRequest(ctx, id, status, response, by, data)
}

func (s tenantCheckedHITLStore) Get(ctx context.Context, id string) (*shuttle.HumanRequest, error) {
	if postgres.UserIDFromContext(ctx) != "user-123" {
		return nil, shuttle.ErrHumanRequestNotFound
	}
	return s.HumanRequestStore.Get(ctx, id)
}

func TestHITLHTTPRespondTenantJWTContext(t *testing.T) {
	secret := []byte("secret-for-test-jwt-only")
	auth := testHS256Authenticator(t, secret)
	store := tenantCheckedHITLStore{newHITLTestStore(t, "approval", time.Now().Add(time.Minute))}
	srv := &HTTPServer{hitlStore: store}
	srv.SetHumanRequestAuthenticator(auth)
	path := "/v1/human-requests/req-1:respond"
	body := `{"status":"approved","response":"yes"}`
	if got := hitlHTTPCall(srv, "POST", path, "", body); got.Code != http.StatusUnauthorized {
		t.Fatalf("missing JWT: got %d", got.Code)
	}
	if got := hitlHTTPCall(srv, "POST", path, "not-a-jwt", body); got.Code != http.StatusUnauthorized {
		t.Fatalf("invalid JWT: got %d", got.Code)
	}
	otherClaims := validClaims()
	otherClaims["sub"] = "another-user"
	otherJWT := mintHS256(t, secret, otherClaims)
	require.Equal(t, 404, hitlHTTPCall(srv, "POST", path, otherJWT, body).Code)
	jwt := mintHS256(t, secret, validClaims())
	got := hitlHTTPCall(srv, "POST", path, jwt, body)
	if got.Code != http.StatusOK {
		t.Fatalf("valid JWT: got %d: %s", got.Code, got.Body.String())
	}
	row, err := store.Get(postgres.ContextWithUserID(context.Background(), "user-123"), "req-1")
	if err != nil || row.RespondedBy != "user:user-123" {
		t.Fatalf("audit actor missing verified tenant subject: %+v (%v)", row, err)
	}
}

func TestHITLHTTPRealSQLiteTwoOperators(t *testing.T) {
	store, err := shuttle.NewSQLiteHumanRequestStore(shuttle.SQLiteConfig{Path: filepath.Join(t.TempDir(), "hitl.db")})
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	require.NoError(t, store.Store(context.Background(), &shuttle.HumanRequest{ID: "req-1", AgentID: "agent", SessionID: "s", RequestType: "approval", Status: "pending", CreatedAt: time.Now(), ExpiresAt: time.Now().Add(time.Minute)}))
	srv := &HTTPServer{hitlStore: store}
	bobToken := strings.Repeat("b", 32)
	require.NoError(t, srv.SetHumanRequestOperators(map[string]string{"alice": hitlTestToken, "bob": bobToken}))
	httpServer := httptest.NewServer(srv.gatewayHandler(http.NotFoundHandler()))
	defer httpServer.Close()
	path := httpServer.URL + "/v1/human-requests/req-1:respond"
	call := func(token, body string) (int, error) {
		req, err := http.NewRequest("POST", path, strings.NewReader(body))
		if err != nil {
			return 0, err
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+token)
		res, err := httpServer.Client().Do(req)
		if err != nil {
			return 0, err
		}
		defer res.Body.Close()
		return res.StatusCode, nil
	}
	got, err := call("invalid", `{"status":"approved"}`)
	require.NoError(t, err)
	require.Equal(t, 401, got)
	var wg sync.WaitGroup
	start := make(chan struct{})
	results := make([]int, 2)
	errs := make([]error, 2)
	for i, token := range []string{hitlTestToken, bobToken} {
		wg.Add(1)
		go func(i int, token string) {
			defer wg.Done()
			<-start
			body := []string{`{"status":"approved"}`, `{"status":"rejected"}`}[i]
			results[i], errs[i] = call(token, body)
		}(i, token)
	}
	close(start)
	wg.Wait()
	require.NoError(t, errs[0])
	require.NoError(t, errs[1])
	require.ElementsMatch(t, []int{200, 409}, results)
	row, err := store.Get(context.Background(), "req-1")
	require.NoError(t, err)
	winner := 0
	if results[1] == 200 {
		winner = 1
	}
	require.Equal(t, []string{"operator:alice", "operator:bob"}[winner], row.RespondedBy)
	require.Equal(t, []string{"approved", "rejected"}[winner], row.Status)
	got, err = call(hitlTestToken, `{"status":"approved"}`)
	require.NoError(t, err)
	require.Equal(t, 409, got)
}

type delayedDecisionStore struct {
	*shuttle.SQLiteHumanRequestStore
}

func (s delayedDecisionStore) DecideRequest(ctx context.Context, id, status, response, by string, data map[string]interface{}) (shuttle.DecisionOutcome, error) {
	row, err := s.Get(ctx, id)
	if err != nil {
		return "", err
	}
	time.Sleep(time.Until(row.ExpiresAt) + time.Millisecond)
	return s.SQLiteHumanRequestStore.DecideRequest(ctx, id, status, response, by, data)
}
func TestHITLHTTPExpiryBetweenReadAndWrite(t *testing.T) {
	sqlite, err := shuttle.NewSQLiteHumanRequestStore(shuttle.SQLiteConfig{Path: filepath.Join(t.TempDir(), "expiry.db")})
	require.NoError(t, err)
	t.Cleanup(func() { _ = sqlite.Close() })
	require.NoError(t, sqlite.Store(context.Background(), &shuttle.HumanRequest{ID: "req-1", AgentID: "agent", SessionID: "s", RequestType: "approval", Status: "pending", CreatedAt: time.Now(), ExpiresAt: time.Now().Add(100 * time.Millisecond)}))
	store := delayedDecisionStore{sqlite}
	srv := &HTTPServer{hitlStore: store}
	require.NoError(t, srv.SetHumanRequestOperators(map[string]string{"alice": hitlTestToken}))
	rec := hitlHTTPCall(srv, "POST", "/v1/human-requests/req-1:respond", hitlTestToken, `{"status":"approved"}`)
	require.Equal(t, 409, rec.Code)
	require.Contains(t, rec.Body.String(), "expired")
	row, err := store.Get(context.Background(), "req-1")
	require.NoError(t, err)
	require.Equal(t, "pending", row.Status)
	require.Empty(t, row.RespondedBy)
}

type failingDecisionStore struct {
	*shuttle.InMemoryHumanRequestStore
	readFailure bool
}

func (s failingDecisionStore) Get(ctx context.Context, id string) (*shuttle.HumanRequest, error) {
	if s.readFailure {
		return nil, errors.New("internal database diagnostic")
	}
	return s.InMemoryHumanRequestStore.Get(ctx, id)
}
func (s failingDecisionStore) DecideRequest(context.Context, string, string, string, string, map[string]interface{}) (shuttle.DecisionOutcome, error) {
	return "", errors.New("internal database diagnostic")
}
func TestHITLHTTPStorageFailureMapping(t *testing.T) {
	store := newHITLTestStore(t, "approval", time.Now().Add(time.Minute)).(*shuttle.InMemoryHumanRequestStore)
	for _, read := range []bool{true, false} {
		srv := &HTTPServer{hitlStore: failingDecisionStore{store, read}}
		require.NoError(t, srv.SetHumanRequestOperators(map[string]string{"alice": hitlTestToken}))
		rec := hitlHTTPCall(srv, "POST", "/v1/human-requests/req-1:respond", hitlTestToken, `{"status":"approved"}`)
		require.Equal(t, 500, rec.Code)
		require.NotContains(t, rec.Body.String(), "internal database diagnostic")
	}
	srv := &HTTPServer{hitlStore: store}
	require.NoError(t, srv.SetHumanRequestOperators(map[string]string{"alice": hitlTestToken}))
	require.Equal(t, 404, hitlHTTPCall(srv, "POST", "/v1/human-requests/missing:respond", hitlTestToken, `{"status":"approved"}`).Code)
}
func TestSkillsGatewayWriteAuthorization(t *testing.T) {
	srv := &HTTPServer{}
	require.NoError(t, srv.SetHumanRequestOperators(map[string]string{"alice": hitlTestToken}))
	calls := 0
	handler := srv.gatewayHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls++; w.WriteHeader(204) }))
	for _, path := range []string{"/v1/skills", "/v1/skills:bulkImport", "/v1/skills/example:classify"} {
		req := httptest.NewRequest("POST", path, strings.NewReader("{}"))
		req.RemoteAddr = "127.0.0.1:1234"
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		require.Equal(t, 403, rec.Code)
		req.Header.Set("Authorization", "Bearer "+hitlTestToken)
		rec = httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		require.Equal(t, 403, rec.Code, "approval credential alone must not authorize global writes")
		srv.EnableSkillsImportHTTP()
		rec = httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		require.Equal(t, 204, rec.Code)
		srv.skillsImportEnabled = false
	}
	require.Equal(t, 3, calls)
}
func TestStreamWeaveSSETraceAndRetry(t *testing.T) {
	llm := &mockLLMProvider{responses: []string{"first answer", "must not execute"}}
	multi := newDedupeServer(llm)
	multi.SetTracer(observability.NewNoOpTracer())
	srv := NewHTTPServer(multi, "", "", zap.NewNop())
	handler := srv.gatewayHandler(http.NotFoundHandler())
	var traceID string
	for i := 0; i < 2; i++ {
		req := httptest.NewRequest("POST", "/v1/weave:stream", strings.NewReader(`{"query":"q"}`))
		req.Header.Set("X-Loom-Idempotency-Key", "stream-test-key")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		require.Equal(t, 200, rec.Code)
		var final loomv1.WeaveProgress
		for _, line := range strings.Split(rec.Body.String(), "\n") {
			if !strings.HasPrefix(line, "data: ") {
				continue
			}
			var event loomv1.WeaveProgress
			require.NoError(t, json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &event))
			if event.Stage == loomv1.ExecutionStage_EXECUTION_STAGE_COMPLETED {
				final = event
			}
		}
		require.NotEmpty(t, final.GetTraceId())
		require.Equal(t, "first answer", final.PartialContent)
		if i == 0 {
			traceID = final.TraceId
		} else {
			require.Equal(t, traceID, final.TraceId)
		}
		// Validate the generated protobuf descriptor too, not only encoding/json.
		wire, err := proto.Marshal(&final)
		require.NoError(t, err)
		var decoded loomv1.WeaveProgress
		require.NoError(t, proto.Unmarshal(wire, &decoded))
		require.Equal(t, traceID, decoded.TraceId)
		require.NotNil(t, multi.traceStoreLocal.GetTrace(traceID), "terminal trace ID must resolve in recorded trace store")
	}
}
