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

package loops

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/teradata-labs/loom/pkg/agent"
	"github.com/teradata-labs/loom/pkg/types"
)

// other is a second user. Nothing of ann's is other's to read or change.
const other = "bob"

// TestOwner_AnotherOwnersRunReadsAsMissingAndIsNotChanged is the owner
// dimension of the store, stated once: every call that names a run, a
// workspace or a conversation is made as bob against what ann has. Reads come
// back empty or ErrNotFound, writes return ErrNotFound, and ann's rows are
// read back afterwards exactly as they were.
func TestOwner_AnotherOwnersRunReadsAsMissingAndIsNotChanged(t *testing.T) {
	s := openStore(t)
	ctx := context.Background()

	// What ann has: a loop run that a process holds, with a step and a child,
	// a parked loop run, and an agent run of a conversation.
	spawn(t, s, "r-1", "ws-a")
	require.NoError(t, s.Acquire(ctx, owner, "r-1", "proc-1", time.Minute), "ann's process takes her run")
	require.NoError(t, s.Moved(ctx, owner, "r-1", "proc-1", []string{"build"}, map[string]string{"k": "v"}, 1), "ann's run moves")
	require.NoError(t, s.AppendStep(ctx, owner, "proc-1", &Step{RunID: "r-1", State: "build", Signal: "ok"}), "ann's run records a step")
	require.NoError(t, s.Create(ctx, &Run{ID: "r-1:child", OwnerUserID: owner, WorkspaceID: "ws-a",
		ParentRunID: "r-1", SpecName: "qa", Dir: "/d"}), "ann's run delegates")
	spawn(t, s, "r-parked", "ws-a")
	require.NoError(t, s.Park(ctx, owner, "r-parked", "", ReasonGate), "ann's second run parks")
	require.NoError(t, s.CreateAgentRun(ctx, &Run{ID: "a-1", OwnerUserID: owner, WorkspaceID: "ws-a",
		SessionID: "conv-ann", AgentID: "builder", Kind: Connected, OwnSession: "own-ann"}), "ann hands work to an agent")

	snapshot := func() map[string]*Run {
		t.Helper()
		out := map[string]*Run{}
		for _, id := range []string{"r-1", "r-1:child", "r-parked", "a-1"} {
			run, err := s.Get(ctx, owner, id)
			require.NoError(t, err, "ann reads %s", id)
			out[id] = run
		}
		return out
	}
	before := snapshot()

	t.Run("reads", func(t *testing.T) {
		_, err := s.Get(ctx, other, "r-1")
		assert.ErrorIs(t, err, ErrNotFound, "bob read ann's run")
		list, err := s.List(ctx, other, "ws-a")
		require.NoError(t, err, "bob lists the workspace")
		assert.Empty(t, list, "bob listed ann's runs")
		children, err := s.Children(ctx, other, "r-1")
		require.NoError(t, err, "bob lists the children")
		assert.Empty(t, children, "bob listed the children of ann's run")
		walk, err := s.Walk(ctx, other, "r-1")
		require.NoError(t, err, "bob reads the walk")
		assert.Empty(t, walk, "bob read the walk of ann's run")

		_, err = s.AgentRun(ctx, other, "a-1")
		assert.ErrorIs(t, err, ErrNotFound, "bob read ann's agent run")
		_, err = s.AgentRunBySession(ctx, other, "own-ann")
		assert.ErrorIs(t, err, ErrNotFound, "bob read ann's agent run by its session")
		for name, read := range map[string]func(context.Context, string, string) ([]*Run, error){
			"OpenAgentRuns": s.OpenAgentRuns, "AllAgentRuns": s.AllAgentRuns, "ConnectedAgentRuns": s.ConnectedAgentRuns,
		} {
			runs, err := read(ctx, other, "conv-ann")
			require.NoError(t, err, "bob calls %s", name)
			assert.Empty(t, runs, "bob read ann's conversation with %s", name)
		}
	})

	t.Run("writes", func(t *testing.T) {
		writes := map[string]func() error{
			"Stop":    func() error { return s.Stop(ctx, other, "r-1") },
			"Discard": func() error { return s.Discard(ctx, other, "r-1") },
			"Reopen":  func() error { return s.Reopen(ctx, other, "r-1", []string{"x"}, nil) },
			"HoldWord": func() error {
				return s.HoldWord(ctx, other, "r-parked", "approve")
			},
			"Name":   func() error { return s.Name(ctx, other, "r-1", "bob's title") },
			"Answer": func() error { return s.Answer(ctx, other, "r-1", "bob's words", nil) },
			"Grant":  func() error { return s.Grant(ctx, other, "r-1", 100, 100) },
			"Acquire": func() error {
				return s.Acquire(ctx, other, "r-parked", "bob-proc", time.Minute)
			},
			"Adopt": func() error {
				return s.Adopt(ctx, other, "r-parked", "bob-proc", time.Minute)
			},
			// Bob names the real holder: the owner check is what refuses him.
			"Heartbeat":      func() error { return s.Heartbeat(ctx, other, "r-1", "proc-1") },
			"FinishAgentRun": func() error { return s.FinishAgentRun(ctx, other, "a-1", Done, "bob's report") },
		}
		for name, write := range walkingWritesAs(s, other, "r-1", "proc-1") {
			writes[name] = func() error { return write(ctx) }
		}
		for name, write := range writes {
			assert.ErrorIs(t, write(), ErrNotFound, "%s by bob on ann's run", name)
		}

		// Release has no error to give; it must change nothing.
		require.NoError(t, s.Release(ctx, other, "r-1", "proc-1"), "bob calls Release")
		n, err := s.StopOpenAgentRuns(ctx, other, "conv-ann")
		require.NoError(t, err, "bob calls StopOpenAgentRuns")
		assert.Zero(t, n, "bob stopped ann's agent runs")
	})

	assert.Equal(t, before, snapshot(), "ann's runs changed")
	walk, err := s.Walk(ctx, owner, "r-1")
	require.NoError(t, err, "ann reads her walk")
	assert.Len(t, walk, 1, "ann's walk changed")
}

// TestCreate_NeedsAnOwner: a run with no owner would belong to nobody and be
// readable by nobody, so it is refused at the write.
func TestCreate_NeedsAnOwner(t *testing.T) {
	s := openStore(t)
	ctx := context.Background()

	err := s.Create(ctx, &Run{ID: "r-1", WorkspaceID: "ws-a", SpecName: "cycle", Dir: "/d"})
	assert.ErrorIs(t, err, ErrOwnerRequired, "a loop run with no owner was recorded")
	err = s.CreateAgentRun(ctx, &Run{ID: "a-1", WorkspaceID: "ws-a", AgentID: "a", Kind: Spawned, OwnSession: "s"})
	assert.ErrorIs(t, err, ErrOwnerRequired, "an agent run with no owner was recorded")
}

// TestCreate_AChildOfAnotherOwnersRunIsRefused: a delegation tree has one
// owner. Bob cannot hang a run under ann's, where Children and Discard would
// then have to choose between showing it to ann and losing it.
func TestCreate_AChildOfAnotherOwnersRunIsRefused(t *testing.T) {
	s := openStore(t)
	ctx := context.Background()
	spawn(t, s, "r-1", "ws-a")

	err := s.Create(ctx, &Run{ID: "bobs-child", OwnerUserID: other, WorkspaceID: "ws-b",
		ParentRunID: "r-1", SpecName: "qa", Dir: "/d"})
	assert.ErrorIs(t, err, ErrNotFound, "bob created a run under ann's run")
	_, err = s.Get(ctx, other, "bobs-child")
	assert.ErrorIs(t, err, ErrNotFound, "the refused run was recorded")
	children, err := s.Children(ctx, owner, "r-1")
	require.NoError(t, err, "ann lists her children")
	assert.Empty(t, children, "ann's run gained a child")
}

// TestAbandoned_ReturnsEveryOwnersRunsWithTheirOwner: reconcile on start works
// for every owner, so Abandoned names none; each run says whose it is.
func TestAbandoned_ReturnsEveryOwnersRunsWithTheirOwner(t *testing.T) {
	s := openStore(t)
	ctx := context.Background()
	spawn(t, s, "r-ann", "ws-a")
	spawnFor(t, s, other, "r-bob", "ws-b")
	require.NoError(t, s.Acquire(ctx, owner, "r-ann", "dead", time.Minute), "ann's run is taken")
	require.NoError(t, s.Acquire(ctx, other, "r-bob", "dead", time.Minute), "bob's run is taken")
	time.Sleep(5 * time.Millisecond)

	abandoned, err := s.Abandoned(ctx, time.Millisecond)
	require.NoError(t, err, "read the abandoned runs")
	owners := map[string]string{}
	for _, run := range abandoned {
		owners[run.ID] = run.OwnerUserID
	}
	assert.Equal(t, map[string]string{"r-ann": owner, "r-bob": other}, owners, "each abandoned run with its owner")
}

// TestOwnerColumn_IsAddedToAnExistingDatabase: a database written before the
// owner column existed gains it on open, and its rows belong to the
// single-user identity.
func TestOwnerColumn_IsAddedToAnExistingDatabase(t *testing.T) {
	ctx := context.Background()
	db, err := agent.OpenDB(agent.DBConfig{Path: filepath.Join(t.TempDir(), "old.db")})
	require.NoError(t, err, "open the database")
	t.Cleanup(func() { _ = db.Close() })
	_, err = db.ExecContext(ctx, `CREATE TABLE loop_runs (
		id TEXT PRIMARY KEY, workspace_id TEXT NOT NULL, session_id TEXT NOT NULL DEFAULT '',
		parent_run_id TEXT NOT NULL DEFAULT '', parent_state TEXT NOT NULL DEFAULT '',
		spec_name TEXT NOT NULL, spec_json TEXT NOT NULL, brief TEXT NOT NULL DEFAULT '',
		dir TEXT NOT NULL, status TEXT NOT NULL, state_path TEXT NOT NULL DEFAULT '[]',
		suspend_reason TEXT NOT NULL DEFAULT '', terminal TEXT NOT NULL DEFAULT '',
		report TEXT NOT NULL DEFAULT '', spent_usd REAL NOT NULL DEFAULT 0, cap_usd REAL NOT NULL DEFAULT 0,
		granted_cost_usd REAL NOT NULL DEFAULT 0, granted_transitions INTEGER NOT NULL DEFAULT 0,
		lease_owner TEXT NOT NULL DEFAULT '', lease_heartbeat INTEGER NOT NULL DEFAULT 0,
		created_at INTEGER NOT NULL, updated_at INTEGER NOT NULL, ended_at INTEGER NOT NULL DEFAULT 0)`)
	require.NoError(t, err, "create the table as an earlier build did")
	_, err = db.ExecContext(ctx, `INSERT INTO loop_runs (id, workspace_id, spec_name, spec_json, dir, status, created_at, updated_at)
		VALUES ('old-1', 'ws', 'cycle', '', '/d', 'running', 1, 1)`)
	require.NoError(t, err, "write a row as an earlier build did")

	s, err := NewSQLiteStore(ctx, db)
	require.NoError(t, err, "open the store over the old table")
	got, err := s.Get(ctx, types.DefaultUserID, "old-1")
	require.NoError(t, err, "the single-user identity reads the old row")
	assert.Equal(t, types.DefaultUserID, got.OwnerUserID, "the owner of a row from before the column")
	_, err = s.Get(ctx, other, "old-1")
	assert.ErrorIs(t, err, ErrNotFound, "another user read the old row")
}
