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

//go:build fts5

package sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/teradata-labs/loom/pkg/memory"
	"github.com/teradata-labs/loom/pkg/observability"
	"github.com/teradata-labs/loom/pkg/types"
)

// seedLegacy writes what a single-person deployment had before per-user
// scoping: a graph under the default user, plus one lesson.
func seedLegacy(t *testing.T, store *GraphMemoryStore) (isoFixture, *memory.Memory) {
	t.Helper()
	fx := seedUser(t, store, types.DefaultUserID, "mom waters the garden on Sundays")
	lesson, err := store.Remember(fx.ctx, &memory.Memory{
		AgentID:    isoAgent + "__lessons",
		Content:    "numeric overflow on INTEGER columns — declare them BIGINT",
		MemoryType: memory.MemoryTypeLesson,
		Salience:   0.9,
	})
	require.NoError(t, err)
	return fx, lesson
}

func TestAdoptDefaultUser_MovesTheGraphAndLessons(t *testing.T) {
	store := newTestGraphMemoryStore(t)
	legacy, lesson := seedLegacy(t, store)
	alice := types.ContextWithUserID(context.Background(), "alice")

	// Before: Alice reaches none of it.
	_, err := store.GetEntity(alice, isoAgent, "mom")
	require.Error(t, err)

	res, err := store.AdoptDefaultUser(context.Background(), memory.AdoptOpts{ToUserID: "alice"})
	require.NoError(t, err)
	assert.Equal(t, &memory.AdoptResult{Entities: 2, Edges: 1, Memories: 1, Lessons: 1}, res)

	// After: the entity, its edge and the linked memory are Alice's.
	mom, err := store.GetEntity(alice, isoAgent, "mom")
	require.NoError(t, err)
	assert.Equal(t, legacy.mom.ID, mom.ID)
	edges, err := store.Neighbors(alice, mom.ID, "", "outgoing", 1)
	require.NoError(t, err)
	require.Len(t, edges, 1)
	assert.Equal(t, legacy.garden.ID, edges[0].TargetID)
	got, err := store.Recall(alice, memory.RecallOpts{AgentID: isoAgent, Query: "garden Sundays", Limit: 5})
	require.NoError(t, err)
	assert.Equal(t, []string{legacy.mem.ID}, memoryIDs(got))
	recall, err := store.ContextFor(alice, memory.ContextForOpts{AgentID: isoAgent, EntityName: "mom", Topic: "garden", MaxTokens: 2000})
	require.NoError(t, err)
	assert.NotEmpty(t, recall.Memories, "the memory stays linked to its entity")

	// The lesson is Alice's now too, and the default user keeps nothing.
	moved, err := store.GetMemory(alice, isoAgent+"__lessons", lesson.ID)
	require.NoError(t, err)
	assert.Equal(t, lesson.ID, moved.ID)
	_, err = store.GetEntity(legacy.ctx, isoAgent, "mom")
	require.Error(t, err)

	// Running it again finds nothing left to move.
	res, err = store.AdoptDefaultUser(context.Background(), memory.AdoptOpts{ToUserID: "alice"})
	require.NoError(t, err)
	assert.Equal(t, &memory.AdoptResult{}, res)
}

// With share_lessons_across_users the agent reads lessons as the default
// user, so --keep-lessons leaves them there.
func TestAdoptDefaultUser_KeepLessons(t *testing.T) {
	store := newTestGraphMemoryStore(t)
	legacy, lesson := seedLegacy(t, store)

	res, err := store.AdoptDefaultUser(context.Background(), memory.AdoptOpts{ToUserID: "alice", KeepLessons: true})
	require.NoError(t, err)
	assert.Equal(t, &memory.AdoptResult{Entities: 2, Edges: 1, Memories: 1, LessonsKept: 1}, res)

	kept, err := store.GetMemory(legacy.ctx, isoAgent+"__lessons", lesson.ID)
	require.NoError(t, err)
	assert.Equal(t, lesson.ID, kept.ID)
}

func TestAdoptDefaultUser_DryRunChangesNothing(t *testing.T) {
	store := newTestGraphMemoryStore(t)
	legacy, _ := seedLegacy(t, store)

	res, err := store.AdoptDefaultUser(context.Background(), memory.AdoptOpts{ToUserID: "alice", DryRun: true})
	require.NoError(t, err)
	assert.Equal(t, &memory.AdoptResult{Entities: 2, Edges: 1, Memories: 1, Lessons: 1}, res)

	_, err = store.GetEntity(legacy.ctx, isoAgent, "mom")
	require.NoError(t, err, "a dry run leaves the rows where they were")
}

func TestAdoptDefaultUser_NameConflictMovesNothing(t *testing.T) {
	store := newTestGraphMemoryStore(t)
	legacy, _ := seedLegacy(t, store)
	seedUser(t, store, "alice", "mom calls on Fridays") // Alice already has "mom" and "garden"

	_, err := store.AdoptDefaultUser(context.Background(), memory.AdoptOpts{ToUserID: "alice"})
	require.ErrorIs(t, err, memory.ErrAdoptConflict)
	assert.Contains(t, err.Error(), isoAgent+"/mom")
	assert.Contains(t, err.Error(), isoAgent+"/garden")

	_, err = store.GetEntity(legacy.ctx, isoAgent, "mom")
	require.NoError(t, err, "a refused adopt leaves every row where it was")
	got, err := store.Recall(legacy.ctx, memory.RecallOpts{AgentID: isoAgent, Query: "garden Sundays", Limit: 5})
	require.NoError(t, err)
	assert.Len(t, got, 1)
}

func TestAdoptDefaultUser_OneAgent(t *testing.T) {
	store := newTestGraphMemoryStore(t)
	legacy, _ := seedLegacy(t, store)
	_, err := store.CreateEntity(legacy.ctx, &memory.Entity{AgentID: "other-agent", Name: "mom", EntityType: "person"})
	require.NoError(t, err)

	res, err := store.AdoptDefaultUser(context.Background(), memory.AdoptOpts{ToUserID: "bob", AgentID: "other-agent"})
	require.NoError(t, err)
	assert.Equal(t, &memory.AdoptResult{Entities: 1}, res)

	bob := types.ContextWithUserID(context.Background(), "bob")
	_, err = store.GetEntity(bob, "other-agent", "mom")
	require.NoError(t, err)
	_, err = store.GetEntity(legacy.ctx, isoAgent, "mom")
	require.NoError(t, err, "other agents' rows stay with the default user")
}

func TestAdoptDefaultUser_RefusesNoOrDefaultUser(t *testing.T) {
	store := newTestGraphMemoryStore(t)
	for _, to := range []string{"", "  ", types.DefaultUserID} {
		_, err := store.AdoptDefaultUser(context.Background(), memory.AdoptOpts{ToUserID: to})
		assert.Error(t, err, "to=%q", to)
	}
}

// --agent moves the agent's lessons too: they live in its own partition
// "<agent>__lessons". Lessons in the fleet partition every agent shares stay
// and are reported, and move when no agent is named.
func TestAdoptDefaultUser_OneAgentTakesItsLessons(t *testing.T) {
	store := newTestGraphMemoryStore(t)
	legacy := types.ContextWithUserID(context.Background(), types.DefaultUserID)
	_, err := store.Remember(legacy, &memory.Memory{AgentID: "helper", Content: "Alice keeps the budget in budget.xlsx", MemoryType: memory.MemoryTypeFact, Salience: 0.8})
	require.NoError(t, err)
	own, err := store.Remember(legacy, &memory.Memory{AgentID: "helper" + memory.LessonPartitionSuffix, Content: "declare 16-digit ids BIGINT", MemoryType: memory.MemoryTypeLesson, Salience: 0.9})
	require.NoError(t, err)
	fleet, err := store.Remember(legacy, &memory.Memory{AgentID: memory.FleetLessonPartition, Content: "quote reserved words in Teradata", MemoryType: memory.MemoryTypeLesson, Salience: 0.9})
	require.NoError(t, err)
	_, err = store.Remember(legacy, &memory.Memory{AgentID: "other" + memory.LessonPartitionSuffix, Content: "another agent's lesson", MemoryType: memory.MemoryTypeLesson, Salience: 0.9})
	require.NoError(t, err)

	res, err := store.AdoptDefaultUser(context.Background(), memory.AdoptOpts{ToUserID: "alice", AgentID: "helper"})
	require.NoError(t, err)
	assert.Equal(t, &memory.AdoptResult{Memories: 1, Lessons: 1, FleetLessonsLeft: 1}, res)

	alice := types.ContextWithUserID(context.Background(), "alice")
	_, err = store.GetMemory(alice, "helper"+memory.LessonPartitionSuffix, own.ID)
	require.NoError(t, err, "the agent's own lesson moved with it")
	_, err = store.GetMemory(legacy, memory.FleetLessonPartition, fleet.ID)
	require.NoError(t, err, "the fleet lesson stays while one agent is named")
	got, err := store.Recall(legacy, memory.RecallOpts{AgentID: "other" + memory.LessonPartitionSuffix, MemoryType: memory.MemoryTypeLesson, Limit: 5})
	require.NoError(t, err)
	assert.Len(t, got, 1, "another agent's lessons stay")

	res, err = store.AdoptDefaultUser(context.Background(), memory.AdoptOpts{ToUserID: "alice"})
	require.NoError(t, err)
	assert.Equal(t, &memory.AdoptResult{Lessons: 2}, res, "without --agent the fleet lesson and the other agent's move")
}

// A name that clashes only in the agent's lesson partition still refuses
// the whole move: --agent X moves X__lessons too.
func TestAdoptDefaultUser_ConflictInLessonPartitionMovesNothing(t *testing.T) {
	store := newTestGraphMemoryStore(t)
	lessons := isoAgent + memory.LessonPartitionSuffix
	legacy := types.ContextWithUserID(context.Background(), types.DefaultUserID)
	alice := types.ContextWithUserID(context.Background(), "alice")
	_, err := store.CreateEntity(legacy, &memory.Entity{AgentID: isoAgent, Name: "mom", EntityType: "person"})
	require.NoError(t, err)
	_, err = store.CreateEntity(legacy, &memory.Entity{AgentID: lessons, Name: "bigint", EntityType: "concept"})
	require.NoError(t, err)
	_, err = store.CreateEntity(alice, &memory.Entity{AgentID: lessons, Name: "bigint", EntityType: "concept"})
	require.NoError(t, err)

	for _, agent := range []string{isoAgent, ""} {
		_, err = store.AdoptDefaultUser(context.Background(), memory.AdoptOpts{ToUserID: "alice", AgentID: agent})
		require.ErrorIs(t, err, memory.ErrAdoptConflict, "agent %q", agent)
		assert.Contains(t, err.Error(), lessons+"/bigint")
	}
	_, err = store.GetEntity(legacy, isoAgent, "mom")
	require.NoError(t, err, "nothing outside the lesson partition moved either")
	_, err = store.GetEntity(legacy, lessons, "bigint")
	require.NoError(t, err)
}

// openAdoptStore opens its own pool on path with one connection and the
// given busy timeout, so the test knows what a locked database does to it.
func openAdoptStore(t *testing.T, path string, busyMS int) *GraphMemoryStore {
	t.Helper()
	db, err := sql.Open("sqlite3", fmt.Sprintf("%s?_fk=1&_journal_mode=WAL&_busy_timeout=%d", path, busyMS))
	require.NoError(t, err)
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })
	return NewGraphMemoryStore(db, &mockTokenCounter{}, observability.NewNoOpTracer())
}

// Adopt takes the write lock before it reads: while another connection is
// writing, it waits and then moves everything, including what that writer
// added, or (with no busy timeout) fails having moved nothing.
func TestAdoptDefaultUser_ConcurrentWriter(t *testing.T) {
	setup := func(t *testing.T) (string, *sql.Conn) {
		path := filepath.Join(t.TempDir(), "adopt.db")
		seeded := openAdoptStore(t, path, 5000)
		migrator, err := NewMigrator(seeded.db, observability.NewNoOpTracer())
		require.NoError(t, err)
		require.NoError(t, migrator.MigrateUp(context.Background()))
		seedLegacy(t, seeded)

		// A second connection holds the write lock with an uncommitted
		// entity for the default user.
		other, err := sql.Open("sqlite3", path+"?_fk=1&_journal_mode=WAL")
		require.NoError(t, err)
		t.Cleanup(func() { _ = other.Close() })
		conn, err := other.Conn(context.Background())
		require.NoError(t, err)
		t.Cleanup(func() { _ = conn.Close() })
		_, err = conn.ExecContext(context.Background(), "BEGIN IMMEDIATE")
		require.NoError(t, err)
		_, err = conn.ExecContext(context.Background(),
			`INSERT INTO graph_entities (id, agent_id, name, entity_type, properties_json, owner, user_id, created_at, updated_at)
			 VALUES ('late', ?, 'neighbor', 'person', '{}', '', ?, datetime('now'), datetime('now'))`,
			isoAgent, types.DefaultUserID)
		require.NoError(t, err)
		return path, conn
	}
	defaultEntities := func(t *testing.T, store *GraphMemoryStore) int {
		var n int
		require.NoError(t, store.db.QueryRow(`SELECT COUNT(*) FROM graph_entities WHERE user_id = ?`, types.DefaultUserID).Scan(&n))
		return n
	}

	t.Run("waits for the writer, then moves what it wrote too", func(t *testing.T) {
		path, conn := setup(t)
		store := openAdoptStore(t, path, 5000)
		type result struct {
			res *memory.AdoptResult
			err error
		}
		done := make(chan result, 1)
		go func() {
			res, err := store.AdoptDefaultUser(context.Background(), memory.AdoptOpts{ToUserID: "alice"})
			done <- result{res, err}
		}()
		select {
		case r := <-done:
			t.Fatalf("adopt finished while another connection held the write lock: %+v, %v", r.res, r.err)
		case <-time.After(300 * time.Millisecond):
		}
		_, err := conn.ExecContext(context.Background(), "COMMIT")
		require.NoError(t, err)

		r := <-done
		require.NoError(t, r.err)
		assert.Equal(t, &memory.AdoptResult{Entities: 3, Edges: 1, Memories: 1, Lessons: 1}, r.res, "the counts include the writer's entity")
		assert.Equal(t, 0, defaultEntities(t, store), "nothing left behind")
	})

	t.Run("with no busy timeout it fails and moves nothing", func(t *testing.T) {
		path, conn := setup(t)
		store := openAdoptStore(t, path, 0)
		_, err := store.AdoptDefaultUser(context.Background(), memory.AdoptOpts{ToUserID: "alice"})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "adopt: lock")

		_, err = conn.ExecContext(context.Background(), "COMMIT")
		require.NoError(t, err)
		assert.Equal(t, 3, defaultEntities(t, store), "every row stays with the default user")
	})
}
