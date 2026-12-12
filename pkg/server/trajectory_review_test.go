package server

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/agent"
	"github.com/teradata-labs/loom/pkg/eventlog"
	"github.com/teradata-labs/loom/pkg/observability"
	"github.com/teradata-labs/loom/pkg/types"
)

type unreadTrajectoryBody struct{ reads int }

func (b *unreadTrajectoryBody) Read([]byte) (int, error) {
	b.reads++
	return 0, errors.New("must not read retired append body")
}
func (*unreadTrajectoryBody) Close() error { return nil }

var _ io.ReadCloser = (*unreadTrajectoryBody)(nil)

func TestRetiredTrajectoryAppendNeverReadsBody(t *testing.T) {
	secret := []byte("test-trajectory-secret")
	auth := testHS256Authenticator(t, secret)
	valid := mintHS256(t, secret, validClaims())
	for _, tc := range []struct {
		name, token, project string
		want                 int
	}{
		{"missing", "", "loom", http.StatusUnauthorized},
		{"invalid", "Bearer invalid", "loom", http.StatusUnauthorized},
		{"authorized", "Bearer " + valid, "loom", http.StatusForbidden},
		{"other project", "Bearer " + valid, "unbound", http.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := &unreadTrajectoryBody{}
			r := httptest.NewRequest(http.MethodPost, "/v1/projects/"+tc.project+"/trajectories:append", nil)
			r.Body = body
			r.ContentLength = 128 << 20
			r.Header.Set("Authorization", tc.token)
			h := &HTTPServer{auth: auth}
			w := httptest.NewRecorder()
			h.handleRetiredTrajectoryAppend(w, r)
			require.Equal(t, tc.want, w.Code)
			require.Zero(t, body.reads)
			require.Equal(t, "no-store", w.Header().Get("Cache-Control"))
		})
	}
}

func TestDirectLifecycleTrajectoryCapturePersistsAcrossReload(t *testing.T) {
	ctx := types.ContextWithUserID(context.Background(), "alice")
	path := filepath.Join(t.TempDir(), "sessions.db")
	sessions, err := agent.NewSessionStore(path, observability.NewNoOpTracer())
	require.NoError(t, err)
	defer func() { _ = sessions.Close() }()
	db, err := sql.Open("sqlite3", path+"?_busy_timeout=5000")
	require.NoError(t, err)
	defer func() { _ = db.Close() }()
	schema, err := os.ReadFile("../storage/sqlite/migrations/000018_trajectories.up.sql")
	require.NoError(t, err)
	_, err = db.Exec(string(schema))
	require.NoError(t, err)
	archive := eventlog.NewSQLTrajectoryStore(db, false)
	recorder, err := eventlog.NewNativeRecorder(archive, "loom", `{"alice":["loom"]}`)
	require.NoError(t, err)
	srv := NewMultiAgentServer(nil, sessions)
	srv.SetTrajectoryRecorder(recorder)
	cfg := &loomv1.AgentConfig{Name: "direct-capture", SystemPrompt: "Answer briefly"}
	info, err := srv.CreateAgentFromConfig(ctx, &loomv1.CreateAgentRequest{Config: cfg})
	require.NoError(t, err)
	run := func() {
		ag, _, e := srv.getAgent(info.Id)
		require.NoError(t, e)
		ag.SetLLMProvider(&mockLLMForMultiAgent{})
		_, e = ag.Chat(ctx, "direct-session", "hello")
		require.NoError(t, e)
	}
	run()
	_, err = srv.ReloadAgent(ctx, &loomv1.ReloadAgentRequest{AgentId: info.Id, Config: cfg})
	require.NoError(t, err)
	run()
	roots, err := archive.List(ctx, "alice", "loom", "", "", 10)
	require.NoError(t, err)
	require.Len(t, roots.Trajectories, 1)
	page, err := archive.ReadPage(ctx, "alice", "loom", roots.Trajectories[0].TraceID, "", 100)
	require.NoError(t, err)
	kinds := []string{}
	for _, ev := range page.Events {
		kinds = append(kinds, ev.EventType)
	}
	require.Equal(t, []string{"turn/start", "model/request", "model/response", "turn/end", "turn/start", "model/request", "model/response", "turn/end"}, kinds)
}
