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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/teradata-labs/loom/pkg/memory"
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
