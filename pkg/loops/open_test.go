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
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestAppendStep_KeepsEveryStepUnderConcurrency: the sequence number is the
// next one after the highest, so two appends that read the highest at the same
// moment must not both take the same number, and neither may be lost.
func TestAppendStep_KeepsEveryStepUnderConcurrency(t *testing.T) {
	s := openStore(t)
	ctx := context.Background()
	spawn(t, s, "r-1", "ws-a")

	const appends = 16
	errs := make([]error, appends)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < appends; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			errs[i] = s.AppendStep(ctx, owner, "", &Step{RunID: "r-1", State: "fan", Signal: "ok", Visit: i + 1})
		}(i)
	}
	close(start)
	wg.Wait()

	for i, err := range errs {
		assert.NoError(t, err, "append %d was lost", i)
	}
	walk, err := s.Walk(ctx, owner, "r-1")
	require.NoError(t, err, "read the walk back")
	require.Len(t, walk, appends, "steps were lost")
	for i, st := range walk {
		assert.Equal(t, i+1, st.Seq, "the sequence has a gap or a repeat")
	}
}

// TestAbandoned_ANewRunIsNotAbandoned: a run that was created a moment ago and
// that no process has taken yet is waiting to start. It is abandoned only when
// nobody has taken it for longer than the stale limit.
func TestAbandoned_ANewRunIsNotAbandoned(t *testing.T) {
	s := openStore(t)
	ctx := context.Background()
	spawn(t, s, "r-new", "ws-a")

	abandoned, err := s.Abandoned(ctx, time.Minute)
	require.NoError(t, err, "read the abandoned runs")
	assert.Empty(t, abandoned, "a run created just now was reported abandoned")

	time.Sleep(5 * time.Millisecond)
	abandoned, err = s.Abandoned(ctx, time.Millisecond)
	require.NoError(t, err, "read the abandoned runs")
	require.Len(t, abandoned, 1, "a run nobody took within the limit is abandoned")
	assert.Equal(t, "r-new", abandoned[0].ID, "the abandoned run")
}

// TestOpen_ChangesNoRowAndDropsNoTable: opening the store prepares its own
// schema and nothing else. It does not rewrite the status of runs, and it does
// not drop a table it did not create.
func TestOpen_ChangesNoRowAndDropsNoTable(t *testing.T) {
	s := openStore(t)
	ctx := context.Background()
	spawn(t, s, "r-1", "ws-a")
	require.NoError(t, s.Create(ctx, &Run{ID: "r-1:child", OwnerUserID: owner, WorkspaceID: "ws-a",
		ParentRunID: "r-1", SpecName: "qa", Dir: "/d"}), "a delegated child")
	require.NoError(t, s.Park(ctx, owner, "r-1:child", "", ReasonProcessAbandoned), "the child parks")
	require.NoError(t, s.CreateAgentRun(ctx, &Run{ID: "a-1", OwnerUserID: owner, WorkspaceID: "ws-a",
		SessionID: "conv", AgentID: "builder", Kind: Spawned, OwnSession: "own-1"}), "an agent run")
	require.NoError(t, s.Park(ctx, owner, "a-1", "", ReasonProcessAbandoned), "the agent run parks")
	_, err := s.db.ExecContext(ctx, `CREATE TABLE loop_checkpoints (id TEXT PRIMARY KEY, body BLOB)`)
	require.NoError(t, err, "an embedder's own table")
	_, err = s.db.ExecContext(ctx, `INSERT INTO loop_checkpoints (id, body) VALUES ('c-1', X'01')`)
	require.NoError(t, err, "a row in the embedder's table")

	reopened, err := NewSQLiteStore(ctx, s.db)
	require.NoError(t, err, "open the store again")

	for _, id := range []string{"r-1:child", "a-1"} {
		run, err := reopened.Get(ctx, owner, id)
		require.NoError(t, err, "read %s back", id)
		assert.Equal(t, Waiting, run.Status, "opening the store changed the status of %s", id)
		assert.Equal(t, ReasonProcessAbandoned, run.SuspendReason, "opening the store changed why %s parked", id)
	}
	var n int
	require.NoError(t, s.db.QueryRowContext(ctx, `SELECT count(*) FROM loop_checkpoints`).Scan(&n),
		"opening the store dropped a table it did not create")
	assert.Equal(t, 1, n, "the embedder's row")
}
