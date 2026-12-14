package server

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/grpc-ecosystem/grpc-gateway/v2/runtime"
	"github.com/stretchr/testify/require"
	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/eventlog"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/protobuf/encoding/protojson"
)

func TestTrajectoryGatewayAuthorizationAndRetry(t *testing.T) {
	db, err := sql.Open("sqlite3", filepath.Join(t.TempDir(), "trajectory.db"))
	require.NoError(t, err)
	defer func() { _ = db.Close() }()
	migration, err := os.ReadFile("../storage/sqlite/migrations/000018_trajectories.up.sql")
	require.NoError(t, err)
	_, err = db.Exec(string(migration))
	require.NoError(t, err)
	secret := []byte("synthetic-trajectory-test-secret")
	auth := testHS256Authenticator(t, secret)
	store := eventlog.NewSQLTrajectoryStore(db, false)
	_, err = db.Exec("CREATE TABLE sessions(id TEXT PRIMARY KEY,user_id TEXT,parent_session_id TEXT,incarnation INTEGER,created_at INTEGER); INSERT INTO sessions VALUES('s','user-123',NULL,1,1);")
	require.NoError(t, err)
	s, err := NewTrajectoryService(store, auth, `{"user-123":["loom"],"bob":["loom"]}`)
	require.NoError(t, err)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	gs := grpc.NewServer()
	loomv1.RegisterTrajectoryServiceServer(gs, s)
	go func() { _ = gs.Serve(listener) }()
	defer gs.Stop()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	mux := runtime.NewServeMux(runtime.WithMarshalerOption(runtime.MIMEWildcard, &runtime.JSONPb{MarshalOptions: protojson.MarshalOptions{EmitUnpopulated: true}}))
	require.NoError(t, loomv1.RegisterTrajectoryServiceHandlerFromEndpoint(ctx, mux, listener.Addr().String(), []grpc.DialOption{grpc.WithTransportCredentials(insecure.NewCredentials())}))
	alice := mintHS256(t, secret, validClaims())
	bc := validClaims()
	bc["sub"] = "bob"
	bob := mintHS256(t, secret, bc)
	payload := `{"metadata":{"project":"loom"}}`
	call := func(method, path, token, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, bytes.NewBufferString(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-User-ID", "user-123")
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		return w
	}
	appendPath := "/v1/projects/loom/trajectories:append"
	require.Equal(t, http.StatusUnauthorized, call("POST", appendPath, "", payload).Code)
	require.Equal(t, http.StatusForbidden, call("GET", "/v1/projects/other/trajectories", alice, "").Code)
	require.Equal(t, http.StatusForbidden, call("POST", appendPath, alice, payload).Code)
	require.NoError(t, store.Record(ctx, "user-123", "loom", "s", "turn/start", map[string]any{"userMessage": "native input"}))
	require.NoError(t, store.Record(ctx, "user-123", "loom", "s", "turn/end", map[string]any{"content": "native output"}))
	roots, err := store.List(ctx, "user-123", "loom", "", "", 10)
	require.NoError(t, err)
	require.Len(t, roots.Trajectories, 1)
	path := "/v1/projects/loom/trajectories/" + roots.Trajectories[0].TraceID + "/events"
	require.Equal(t, http.StatusNotFound, call("GET", path, bob, "").Code)
	w := call("GET", path, alice, "")
	require.Equal(t, 200, w.Code, w.Body.String())
	var page eventlog.TrajectoryPage
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &page))
	require.Len(t, page.Events, 2)
	require.Contains(t, page.Events[0].EventJSON, "native input")
	require.Contains(t, page.Events[1].EventJSON, "native output")
}
