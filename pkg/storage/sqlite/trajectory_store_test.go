package sqlite

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/teradata-labs/loom/pkg/eventlog"
)

func TestTrajectoryArchive(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "archive.db")
	db, err := sql.Open("sqlite3", path+"?_busy_timeout=5000&_foreign_keys=on")
	require.NoError(t, err)
	defer func() { _ = db.Close() }()
	schema, err := os.ReadFile("migrations/000018_trajectories.up.sql")
	require.NoError(t, err)
	_, err = db.Exec(string(schema) + `
 CREATE TABLE sessions(id TEXT PRIMARY KEY,user_id TEXT,parent_session_id TEXT,incarnation INTEGER,created_at INTEGER);
 INSERT INTO sessions VALUES('root','alice',NULL,1,1),('child','alice','root',2,2),('foreign','bob','root',3,3);`)
	require.NoError(t, err)
	s := eventlog.NewSQLTrajectoryStore(db, false)
	require.ErrorIs(t, s.Record(ctx, "bob", "loom", "foreign", "turn/start", nil), eventlog.ErrTrajectoryDenied)
	require.ErrorIs(t, s.Record(ctx, "bob", "loom", "root", "turn/start", nil), eventlog.ErrTrajectoryDenied)
	require.NoError(t, s.Record(ctx, "alice", "loom", "child", "turn/start", map[string]any{"marker": "child"}))
	roots, err := s.List(ctx, "alice", "loom", "", "", 10)
	require.NoError(t, err)
	require.Len(t, roots.Trajectories, 1)
	root := roots.Trajectories[0]
	children, err := s.List(ctx, "alice", "loom", root.TraceID, "", 10)
	require.NoError(t, err)
	require.Len(t, children.Trajectories, 2)
	for _, c := range children.Trajectories {
		if c.LoomSessionID == "child" {
			require.Equal(t, root.SourceSessionID, c.ParentSourceSessionID)
		}
	}
	timestamp := time.Now().UTC()
	require.NoError(t, s.RecordEvent(ctx, "alice", "loom", "child", "same-key", "tool/call", timestamp, map[string]any{"x": 1}))
	require.NoError(t, s.RecordEvent(ctx, "alice", "loom", "child", "same-key", "tool/call", timestamp, map[string]any{"x": 1}))
	require.ErrorIs(t, s.RecordEvent(ctx, "alice", "loom", "child", "same-key", "tool/call", timestamp, map[string]any{"x": 2}), eventlog.ErrTrajectoryConflict)
	_, err = db.Exec("UPDATE sessions SET parent_session_id='child' WHERE id='root'")
	require.NoError(t, err)
	require.ErrorIs(t, s.Record(ctx, "alice", "loom", "root", "turn/start", nil), eventlog.ErrTrajectoryConflict)
	_, err = db.Exec("UPDATE sessions SET parent_session_id=NULL WHERE id='root'")
	require.NoError(t, err)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if e := s.Record(ctx, "alice", "loom", "root", "tool/call", map[string]any{"marker": "native"}); e != nil {
				t.Error(e)
			}
		}()
	}
	wg.Wait()
	require.NoError(t, s.Record(ctx, "alice", "loom", "root", "tool/result", map[string]any{"callId": "id", "invalid": make(chan int)}))
	page, err := s.ReadPage(ctx, "alice", "loom", root.TraceID, "", 4)
	require.NoError(t, err)
	require.Len(t, page.Events, 4)
	require.True(t, page.HasMore)
	require.EqualValues(t, 8, page.SnapshotHighWatermark)
	require.Contains(t, page.Events[0].EventJSON, "native")
	require.EqualValues(t, 0, page.Events[0].SourceSeq)
	page, err = s.ReadPage(ctx, "alice", "loom", root.TraceID, page.NextCursor, 10)
	require.NoError(t, err)
	require.Len(t, page.Events, 5)
	require.Equal(t, "capture/omitted", page.Events[4].EventType)
	require.Contains(t, page.Events[4].EventJSON, "tool/result")
	require.False(t, page.HasMore)
	require.NoError(t, db.Close())
	db2, err := sql.Open("sqlite3", path)
	require.NoError(t, err)
	defer func() { _ = db2.Close() }()
	archived, err := eventlog.NewSQLTrajectoryStore(db2, false).Get(ctx, "alice", "loom", root.TraceID)
	require.NoError(t, err)
	require.EqualValues(t, 9, archived.NextSeq)
	_, err = eventlog.NewSQLTrajectoryStore(db2, false).Get(ctx, "bob", "loom", root.TraceID)
	require.ErrorIs(t, err, eventlog.ErrTrajectoryNotFound)
}

// Explicit numbered binds must preserve both root and child seek pagination.
func TestTrajectoryNumberedBindingsPagination(t *testing.T) {
	ctx := context.Background()
	db, err := sql.Open("sqlite3", filepath.Join(t.TempDir(), "bindings.db"))
	require.NoError(t, err)
	defer func() { _ = db.Close() }()
	schema, err := os.ReadFile("migrations/000018_trajectories.up.sql")
	require.NoError(t, err)
	_, err = db.Exec(string(schema) + `CREATE TABLE sessions(id TEXT PRIMARY KEY,user_id TEXT,parent_session_id TEXT,incarnation INTEGER,created_at INTEGER);
 INSERT INTO sessions VALUES('r1','alice',NULL,1,1),('r2','alice',NULL,2,2),('c1','alice','r1',3,3),('c2','alice','r1',4,4);`)
	require.NoError(t, err)
	s := eventlog.NewSQLTrajectoryStore(db, false)
	for _, id := range []string{"r1", "r2", "c1", "c2"} {
		require.NoError(t, s.Record(ctx, "alice", "loom", id, "turn/start", map[string]any{"literal": "why? $7"}))
	}
	roots, err := s.List(ctx, "alice", "loom", "", "", 1)
	require.NoError(t, err)
	require.Len(t, roots.Trajectories, 1)
	require.True(t, roots.HasMore)
	next, err := s.List(ctx, "alice", "loom", "", roots.NextCursor, 1)
	require.NoError(t, err)
	require.Len(t, next.Trajectories, 1)
	require.False(t, next.HasMore)
	require.NotEqual(t, roots.Trajectories[0].TraceID, next.Trajectories[0].TraceID)
	all, err := s.List(ctx, "alice", "loom", "", "", 100)
	require.NoError(t, err)
	root := ""
	for _, m := range all.Trajectories {
		if m.LoomSessionID == "r1" {
			root = m.TraceID
		}
	}
	require.NotEmpty(t, root)
	seen := map[string]bool{}
	cursor := ""
	for i := 0; i < 3; i++ {
		page, e := s.List(ctx, "alice", "loom", root, cursor, 1)
		require.NoError(t, e)
		require.Len(t, page.Trajectories, 1)
		id := page.Trajectories[0].TraceID
		require.False(t, seen[id])
		seen[id] = true
		cursor = page.NextCursor
		require.Equal(t, i < 2, page.HasMore)
	}
	page, err := s.ReadPage(ctx, "alice", "loom", root, "", 1)
	require.NoError(t, err)
	require.Contains(t, page.Events[0].EventJSON, "why? $7")
}
