// Copyright 2026 Teradata
// Licensed under the Apache License, Version 2.0.
package server

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/internal/sqlitedriver"
	"github.com/teradata-labs/loom/pkg/feed"
	"github.com/teradata-labs/loom/pkg/observability"
	"github.com/teradata-labs/loom/pkg/storage/sqlite"
	loomtls "github.com/teradata-labs/loom/pkg/tls"
	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/structpb"
)

type feedHTTPFixture struct {
	http  *httptest.Server
	db    *sql.DB
	close func()
}

func startFeedHTTP(t *testing.T, path string, secret []byte) feedHTTPFixture {
	t.Helper()
	db, err := sql.Open("sqlite3", sqlitedriver.DSN(path, sqlitedriver.Options{BusyTimeoutMS: 5000, WAL: true, ForeignKeys: true}))
	require.NoError(t, err)
	migrator, err := sqlite.NewMigrator(db, observability.NewNoOpTracer())
	require.NoError(t, err)
	require.NoError(t, migrator.MigrateUp(context.Background()))
	ledger := feed.NewLedger(sqlite.NewFeedStore(db))
	auth := testHS256Authenticator(t, secret)
	manager, err := loomtls.NewManager(&loomv1.TLSConfig{Enabled: true, Mode: "self-signed", SelfSigned: &loomv1.SelfSignedConfig{Hostnames: []string{"localhost"}, IpAddresses: []string{"127.0.0.1"}, ValidityDays: 1}})
	require.NoError(t, err)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	grpcServer := grpc.NewServer(grpc.Creds(credentials.NewTLS(manager.TLSConfig())), grpc.ChainUnaryInterceptor(FeedAuditInterceptor(ledger), auth.UnaryServerInterceptor(), UserIDUnaryInterceptor(UserIDConfig{DefaultUserID: "default-user", Logger: zap.NewNop()})))
	loomv1.RegisterFeedServiceServer(grpcServer, NewFeedServiceImpl(ledger, zap.NewNop()))
	go func() { _ = grpcServer.Serve(listener) }()
	ctx, cancel := context.WithCancel(context.Background())
	gateway := NewHTTPServer(nil, "", listener.Addr().String(), zap.NewNop())
	clientTLS, err := manager.GatewayClientTLSConfig("127.0.0.1")
	require.NoError(t, err)
	gateway.SetGatewayTransportCredentials(credentials.NewTLS(clientTLS))
	handler, err := gateway.newGatewayHandler(ctx)
	require.NoError(t, err)
	httpServer := httptest.NewTLSServer(handler)
	return feedHTTPFixture{httpServer, db, func() { httpServer.Close(); cancel(); grpcServer.Stop(); _ = listener.Close(); _ = db.Close() }}
}
func feedHTTPCall(t *testing.T, f feedHTTPFixture, method, path, token, body string) (int, []byte) {
	t.Helper()
	req, err := http.NewRequest(method, f.http.URL+path, strings.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	// A caller-controlled identity must never override the verified JWT subject.
	req.Header.Set("Grpc-Metadata-x-user-id", "forged-user")
	res, err := f.http.Client().Do(req)
	require.NoError(t, err)
	defer func() { require.NoError(t, res.Body.Close()) }()
	b, err := io.ReadAll(res.Body)
	require.NoError(t, err)
	return res.StatusCode, b
}
func TestFeedHTTPAuthenticatedTLSRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "feed.db")
	secret := []byte("feed-test-jwt-secret-not-for-production")
	alice := mintHS256(t, secret, validClaims())
	claims := validClaims()
	claims["sub"] = "bob"
	bob := mintHS256(t, secret, claims)
	f := startFeedHTTP(t, path, secret)
	closed := false
	defer func() {
		if !closed {
			f.close()
		}
	}()
	code, body := feedHTTPCall(t, f, "POST", "/v1/feed:grant-access", "", `{"project":"p","principal":"user-123","canRead":true,"canAppend":true}`)
	require.Equal(t, 401, code, string(body))
	code, body = feedHTTPCall(t, f, "POST", "/v1/feed:grant-access", alice, `{"project":"p","principal":"user-123","canRead":true,"canAppend":true}`)
	require.Equal(t, 200, code, string(body))
	code, body = feedHTTPCall(t, f, "POST", "/v1/feed:grant-access", alice, `{"project":"p","principal":"bob","canRead":true,"canAppend":false}`)
	require.Equal(t, 200, code, string(body))
	code, body = feedHTTPCall(t, f, "POST", "/v1/feed:grant-access", alice, `{"project":"q","principal":"user-123","canRead":true,"canAppend":true}`)
	require.Equal(t, 200, code, string(body))
	const digest = "44136fa355b3678a1146ad16f7e8649e94fb4fc21fe77e8310c060f61caaff8a" // SHA-256 of {}
	registration := `{"project":"p","evidenceId":"artifact","version":"1","content":"{}","sha256":"` + digest + `"}`
	code, body = feedHTTPCall(t, f, "POST", "/v1/feed:register-evidence", bob, registration)
	require.Equal(t, 403, code, string(body))
	code, body = feedHTTPCall(t, f, "POST", "/v1/feed:register-evidence", alice, registration)
	require.Equal(t, 200, code, string(body))
	payload := `{"event":{"schemaVersion":1,"payloadVersion":1,"projectId":"p","eventType":"post","evidenceRefs":[{"evidenceId":"artifact","version":"1","sha256":"` + digest + `"}]},"idempotencyKey":"key-1"}`
	code, body = feedHTTPCall(t, f, "POST", "/v1/feed:append", bob, payload)
	require.Equal(t, 403, code, string(body))
	code, body = feedHTTPCall(t, f, "POST", "/v1/feed:append", alice, payload)
	require.Equal(t, 200, code, string(body))
	var first struct {
		Receipt struct {
			EventID string `json:"eventId"`
		}
		EffectivePrincipal string `json:"effectivePrincipalId"`
	}
	require.NoError(t, json.Unmarshal(body, &first))
	require.NotEmpty(t, first.Receipt.EventID)
	require.Equal(t, "user-123", first.EffectivePrincipal)
	code, body = feedHTTPCall(t, f, "GET", "/v1/feed/p", alice, "")
	require.Equal(t, 200, code, string(body))
	var read struct {
		NextCursor         string `json:"nextCursor"`
		RequestID          string `json:"requestId"`
		EffectivePrincipal string `json:"effectivePrincipalId"`
		Events             []struct {
			EventID string `json:"eventId"`
			Author  string `json:"authorPrincipalId"`
		}
	}
	require.NoError(t, json.Unmarshal(body, &read))
	require.Len(t, read.Events, 1)
	require.Equal(t, first.Receipt.EventID, read.Events[0].EventID)
	require.Equal(t, "user-123", read.Events[0].Author)
	require.NotEmpty(t, read.NextCursor)
	f.close()
	closed = true
	// Same database, fresh gRPC and HTTP servers, new TLS certificate.
	f = startFeedHTTP(t, path, secret)
	closed = false
	code, body = feedHTTPCall(t, f, "POST", "/v1/feed:append", alice, payload)
	require.Equal(t, 200, code, string(body))
	require.Contains(t, string(body), first.Receipt.EventID)
	require.Contains(t, string(body), `"deduplicated":true`)
	code, body = feedHTTPCall(t, f, "GET", "/v1/feed/p?cursor="+read.NextCursor, alice, "")
	require.Equal(t, 200, code, string(body))
	var empty struct{ Events []json.RawMessage }
	require.NoError(t, json.Unmarshal(body, &empty))
	require.Empty(t, empty.Events)
	code, body = feedHTTPCall(t, f, "GET", "/v1/feed/p?cursor="+read.NextCursor, bob, "")
	require.Equal(t, 400, code, string(body))
	code, body = feedHTTPCall(t, f, "GET", "/v1/feed/q?cursor="+read.NextCursor, alice, "")
	require.Equal(t, 400, code, string(body))
	var n int
	require.NoError(t, f.db.QueryRow("SELECT COUNT(*) FROM feed_events").Scan(&n))
	require.Equal(t, 1, n)
	// A storage failure is not a validation failure and must not leak raw SQL.
	_, err := f.db.Exec("DROP TABLE feed_evidence")
	require.NoError(t, err)
	code, body = feedHTTPCall(t, f, "POST", "/v1/feed:append", alice, `{"event":{"schemaVersion":1,"payloadVersion":1,"projectId":"p","eventType":"post","evidenceRefs":[{"evidenceId":"x","version":"1","sha256":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}]},"idempotencyKey":"key-2"}`)
	require.Equal(t, 500, code, string(body))
	require.NotContains(t, string(body), "no such table")
}
func TestFeedHarnessAssignmentCompletionSurvivesRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "harness.db")
	secret := []byte("local-harness-test-signing-fixture")
	coordinator := mintHS256(t, secret, validClaims())
	claims := validClaims()
	claims["sub"] = "worker"
	worker := mintHS256(t, secret, claims)
	f := startFeedHTTP(t, path, secret)
	closed := false
	defer func() {
		if !closed {
			f.close()
		}
	}()
	for _, principal := range []string{"user-123", "worker"} {
		code, body := feedHTTPCall(t, f, "POST", "/v1/feed:grant-access", coordinator,
			`{"project":"harness","principal":"`+principal+`","canRead":true,"canAppend":true}`)
		require.Equal(t, 200, code, string(body))
	}
	appendEvent := func(token, key, kind, parent string, evidence []*loomv1.EvidenceRef) *loomv1.AppendFeedResponse {
		t.Helper()
		payload, err := structpb.NewStruct(map[string]any{"task_id": "task-1", "recipient": "worker", "fixture_result": "ok"})
		require.NoError(t, err)
		request, err := protojson.Marshal(&loomv1.AppendFeedRequest{IdempotencyKey: key, Event: &loomv1.FeedEvent{
			SchemaVersion: 1, PayloadVersion: 1, ProjectId: "harness", EventType: kind,
			CorrelationId: "task-1", ParentEventId: parent, Payload: payload, EvidenceRefs: evidence,
		}})
		require.NoError(t, err)
		code, body := feedHTTPCall(t, f, "POST", "/v1/feed:append", token, string(request))
		require.Equal(t, 200, code, string(body))
		var response loomv1.AppendFeedResponse
		require.NoError(t, protojson.Unmarshal(body, &response))
		return &response
	}
	read := func(token, cursor string) *loomv1.ReadFeedResponse {
		t.Helper()
		code, body := feedHTTPCall(t, f, "GET", "/v1/feed/harness?cursor="+cursor, token, "")
		require.Equal(t, 200, code, string(body))
		var response loomv1.ReadFeedResponse
		require.NoError(t, protojson.Unmarshal(body, &response))
		return &response
	}
	assignment := appendEvent(coordinator, "assignment-1", "assignment", "", nil)
	workerInbox := read(worker, "")
	require.Len(t, workerInbox.Events, 1)
	require.Equal(t, assignment.Receipt.EventId, workerInbox.Events[0].EventId)
	require.Equal(t, "user-123", workerInbox.Events[0].AuthorPrincipalId)
	require.Equal(t, "worker", workerInbox.Events[0].Payload.Fields["recipient"].GetStringValue())
	coordinatorCursor := read(coordinator, "").NextCursor
	require.NotEmpty(t, coordinatorCursor)
	appendEvent(worker, "progress-1", "progress", assignment.Receipt.EventId, nil)
	const result = `{"fixture":"local harness","probe":"ok"}`
	digest := sha256.Sum256([]byte(result))
	sha := hex.EncodeToString(digest[:])
	registration, err := protojson.Marshal(&loomv1.RegisterEvidenceRequest{
		Project: "harness", EvidenceId: "probe-result", Version: "1", Sha256: sha, Content: result,
	})
	require.NoError(t, err)
	code, body := feedHTTPCall(t, f, "POST", "/v1/feed:register-evidence", worker, string(registration))
	require.Equal(t, 200, code, string(body))
	refs := []*loomv1.EvidenceRef{{EvidenceId: "probe-result", Version: "1", Sha256: sha}}
	completion := appendEvent(worker, "completion-1", "completion", assignment.Receipt.EventId, refs)
	f.close()
	closed = true
	f = startFeedHTTP(t, path, secret)
	closed = false
	retry := appendEvent(worker, "completion-1", "completion", assignment.Receipt.EventId, refs)
	require.True(t, retry.Deduplicated)
	require.Equal(t, completion.Receipt.EventId, retry.Receipt.EventId)
	reports := read(coordinator, coordinatorCursor)
	require.Len(t, reports.Events, 2)
	require.Equal(t, "progress", reports.Events[0].EventType)
	require.Equal(t, "completion", reports.Events[1].EventType)
	for _, event := range reports.Events {
		require.Equal(t, "worker", event.AuthorPrincipalId)
		require.Equal(t, assignment.Receipt.EventId, event.ParentEventId)
		require.Equal(t, "task-1", event.CorrelationId)
	}
	require.Equal(t, sha, reports.Events[1].EvidenceRefs[0].Sha256)
	require.Empty(t, read(coordinator, reports.NextCursor).Events)
	claims["sub"] = "outsider"
	outsider := mintHS256(t, secret, claims)
	code, body = feedHTTPCall(t, f, "GET", "/v1/feed/harness", outsider, "")
	require.Equal(t, 403, code, string(body))
	var events, artifacts int
	require.NoError(t, f.db.QueryRow("SELECT COUNT(*) FROM feed_events WHERE project='harness'").Scan(&events))
	require.NoError(t, f.db.QueryRow("SELECT COUNT(*) FROM feed_evidence WHERE project='harness'").Scan(&artifacts))
	require.Equal(t, 3, events)
	require.Equal(t, 1, artifacts)
	t.Log("two authenticated harnesses exchanged assignment, progress and evidence-backed completion; restart and retry preserved 3 events and 1 artifact")
}

func TestFeedOpenAPIDiscovery(t *testing.T) {
	main, err := os.ReadFile("../../gen/openapiv2/loom/v1/loom.swagger.json")
	require.NoError(t, err)
	extra, err := os.ReadFile("../../gen/openapiv2/loom/v1/feed.swagger.json")
	require.NoError(t, err)
	merged, err := mergeFeedOpenAPI(main, extra)
	require.NoError(t, err)
	var spec struct {
		Paths       map[string]json.RawMessage
		Definitions map[string]json.RawMessage
	}
	require.NoError(t, json.Unmarshal(merged, &spec))
	for _, path := range []string{"/v1/feed:append", "/v1/feed/{project}", "/v1/feed:grant-access", "/v1/feed:register-evidence"} {
		require.Contains(t, spec.Paths, path)
	}
	require.Contains(t, spec.Definitions, "v1ReadFeedResponse")
}
