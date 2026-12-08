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

package postgres

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/teradata-labs/loom/pkg/agent"
)

// What a session's tools did, and how many turns it has had, are the owner's
// to read. Another user who names the session reads nothing, as if it were not
// there.
func TestSessionReads_AnotherUsersSessionReadsAsMissing(t *testing.T) {
	pool := migratedAdminPool(t)
	store := newPGTestSessionStore(pool)
	owner := ContextWithUserID(context.Background(), testUID("owner"))
	other := ContextWithUserID(context.Background(), testUID("other"))
	id := testUID("owned-session")

	require.NoError(t, store.SaveSession(owner, &agent.Session{ID: id, CreatedAt: time.Now(), UpdatedAt: time.Now()}))
	require.NoError(t, store.SaveMessage(owner, id, &agent.Message{Role: "user", Content: "hi", Timestamp: time.Now()}, true))
	require.NoError(t, store.SaveToolExecution(owner, id, agent.ToolExecution{
		ToolName: "shell_execute", Input: map[string]interface{}{"command": "cat ~/.ssh/id_ed25519"},
	}))

	mine, err := store.ToolExecutions(owner, id)
	require.NoError(t, err)
	require.Len(t, mine, 1, "the owner reads their own tool calls")
	turns, err := store.MaxTurn(owner, id)
	require.NoError(t, err)
	require.Equal(t, 1, turns)

	theirs, err := store.ToolExecutions(other, id)
	require.NoError(t, err)
	require.Empty(t, theirs, "another user read the owner's tool calls")
	turns, err = store.MaxTurn(other, id)
	require.NoError(t, err)
	require.Zero(t, turns, "another user read the owner's turn count")
}

// Run attribution is the owner's. A session is stamped with its run once: a
// later stamp does not rebind it, and a save that names no run keeps it. The
// run lists the session for its owner only, and another user's stamp changes
// nothing. The column is sessions.run_id (migration 000034_session_run_id).
func TestRunAttribution_ASessionIsStampedOnceForItsOwner(t *testing.T) {
	pool := migratedAdminPool(t)
	store := newPGTestSessionStore(pool)
	owner := ContextWithUserID(context.Background(), testUID("owner"))
	other := ContextWithUserID(context.Background(), testUID("other"))
	id, run, later := testUID("run-session"), testUID("run"), testUID("later-run")

	sess := &agent.Session{ID: id, CreatedAt: time.Now(), UpdatedAt: time.Now()}
	require.NoError(t, store.SaveSession(owner, sess), "save the session")
	t.Cleanup(func() { _ = store.DeleteSession(owner, id) })

	inRun, err := store.SessionsInRun(owner, run)
	require.NoError(t, err, "list a run nothing was stamped with")
	require.Empty(t, inRun, "a run with no session lists none")

	require.NoError(t, store.StampRunID(other, id, later), "another user's stamp is not an error")
	require.NoError(t, store.StampRunID(owner, id, run), "the owner's stamp")
	require.NoError(t, store.StampRunID(owner, id, later), "a second stamp is not an error")
	require.NoError(t, store.SaveSession(owner, sess), "a save that names no run")

	inRun, err = store.SessionsInRun(owner, run)
	require.NoError(t, err, "list the run's sessions")
	assert.Equal(t, []string{id}, inRun, "the run lists the session it stamped")
	inRun, err = store.SessionsInRun(owner, later)
	require.NoError(t, err, "list the later run's sessions")
	assert.Empty(t, inRun, "a later stamp rebound the session, or another user's stamp landed")
	inRun, err = store.SessionsInRun(other, run)
	require.NoError(t, err, "another user lists the run")
	assert.Empty(t, inRun, "another user read the owner's run")

	loaded, err := store.LoadSession(owner, id)
	require.NoError(t, err, "load the session")
	require.NotNil(t, loaded, "the session must load")
	assert.Equal(t, run, loaded.RunID, "the loaded session names its run")
}
