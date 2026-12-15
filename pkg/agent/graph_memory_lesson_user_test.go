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

package agent

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/memory"
	"github.com/teradata-labs/loom/pkg/types"
)

// mineLessonAs runs the lesson miner on one error-and-fix conversation in
// userCtx's session (the restored-session path, which reads the history).
func mineLessonAs(t *testing.T, a *Agent, userCtx context.Context, sid string) {
	t.Helper()
	session := a.memory.GetOrCreateSession(userCtx, sid)
	for _, m := range []types.Message{
		{Role: "user", Content: "load the card table"},
		callMsg("1", "execute_query", "INSERT INTO t VALUES (CAST(x AS INTEGER))"),
		resultMsg("1", false, "numeric overflow"),
		callMsg("2", "execute_query", "INSERT INTO t VALUES (CAST(x AS BIGINT))"),
		resultMsg("2", true, ""),
	} {
		session.AddMessage(userCtx, m)
	}
	a.extractLessonsAtEnd(userCtx, sid)
}

func lessonUserTestAgent(t *testing.T, share bool) (*Agent, *extractionMockLLM) {
	t.Helper()
	mockLLM := &extractionMockLLM{response: `{"entities":[],"relationships":[],"memories":[
	  {"content":"16-digit identifiers overflow an INTEGER column — declare such columns BIGINT","summary":"declare BIGINT","memory_type":"lesson","tags":["schema"],"salience":0.5}
	]}`}
	return &Agent{
		llm:                         mockLLM,
		graphMemoryStore:            newTestGraphMemoryStore(t),
		enableGraphMemoryExtraction: true,
		graphMemoryConfig:           &loomv1.GraphMemoryConfig{Enabled: true, ShareLessonsAcrossUsers: share},
		memory:                      NewMemory(),
		config:                      &Config{Name: "runner-lesson-users"},
	}, mockLLM
}

// By default lessons are per user like the rest of graph memory: a lesson
// mined in Alice's session can quote her SQL, so Bob never gets it.
func TestLessonsArePerUserByDefault(t *testing.T) {
	aliceCtx := types.ContextWithUserID(context.Background(), "alice")
	bobCtx := types.ContextWithUserID(context.Background(), "bob")
	a, mockLLM := lessonUserTestAgent(t, false)

	mineLessonAs(t, a, aliceCtx, "s-alice")
	require.Equal(t, 1, mockLLM.getCalls())

	assert.Len(t, a.fleetLessons(aliceCtx, "INTEGER overflow BIGINT column", 4000, false), 1,
		"Alice gets the lesson from her own session")
	assert.Empty(t, a.fleetLessons(bobCtx, "INTEGER overflow BIGINT column", 4000, false),
		"Bob does not get a lesson mined in Alice's session")
}

// With share_lessons_across_users, a lesson mined in one person's
// conversation is recalled, and credited, in another person's, while what
// the agent remembers about each person stays with that person.
func TestLessonsSharedAcrossUsersWhenEnabledFactsAreNot(t *testing.T) {
	aliceCtx := types.ContextWithUserID(context.Background(), "alice")
	bobCtx := types.ContextWithUserID(context.Background(), "bob")
	a, mockLLM := lessonUserTestAgent(t, true)
	store := a.graphMemoryStore

	mineLessonAs(t, a, aliceCtx, "s-alice")
	require.Equal(t, 1, mockLLM.getCalls())

	// And something the agent learned about Alice herself.
	_, err := store.Remember(aliceCtx, &memory.Memory{
		AgentID:    a.graphMemoryKey(),
		Content:    "Alice's card number overflows INTEGER columns in her own ledger",
		MemoryType: "fact",
		Salience:   0.9,
	})
	require.NoError(t, err)

	// Bob gets the lesson.
	lessons := a.fleetLessons(bobCtx, "INTEGER overflow BIGINT column", 4000, false)
	require.Len(t, lessons, 1, "a lesson mined in Alice's conversation must reach Bob")
	assert.Contains(t, lessons[0].Content, "BIGINT")
	assert.Len(t, a.fleetLessons(aliceCtx, "INTEGER overflow BIGINT column", 4000, false), 1,
		"and Alice still gets it")

	// Bob does not get Alice's fact.
	facts, err := store.Recall(bobCtx, memory.RecallOpts{
		AgentID: a.graphMemoryKey(), Query: "card INTEGER overflow", Limit: 10,
	})
	require.NoError(t, err)
	assert.Empty(t, facts, "what the agent knows about Alice stays hers")

	// Outcome credit earned in Bob's conversation moves the shared lesson.
	before := lessons[0].Salience
	a.applyLessonCredit(bobCtx, []minedEvent{
		{key: "execute_query:INSERT:T", ok: false, errText: "overflow"},
		{key: "execute_query:INSERT:T", ok: true},
	}, map[string]int{lessons[0].ID: 1})
	after := a.fleetLessons(aliceCtx, "INTEGER overflow BIGINT column", 4000, false)
	require.Len(t, after, 1)
	assert.Greater(t, after[0].Salience, before, "credit from Bob's conversation reaches the lesson Alice sees")
}

// Turning share_lessons_across_users on or off does not move lessons: those
// stored under one user before stay with that user, and those stored as
// default-user while it was on are not recalled for named users after it is
// turned off.
func TestSwitchingLessonSharingLeavesEarlierLessonsWhereTheyAre(t *testing.T) {
	aliceCtx := types.ContextWithUserID(context.Background(), "alice")
	bobCtx := types.ContextWithUserID(context.Background(), "bob")
	const q = "INTEGER overflow BIGINT column"

	a, _ := lessonUserTestAgent(t, false)
	mineLessonAs(t, a, aliceCtx, "s-alice")
	a.graphMemoryConfig.ShareLessonsAcrossUsers = true
	assert.Empty(t, a.fleetLessons(bobCtx, q, 4000, false), "Alice's earlier lesson is not shared by turning sharing on")
	assert.Empty(t, a.fleetLessons(aliceCtx, q, 4000, false), "nor read back for Alice: the agent now reads the shared lessons")

	b, _ := lessonUserTestAgent(t, true)
	mineLessonAs(t, b, aliceCtx, "s-alice")
	b.graphMemoryConfig.ShareLessonsAcrossUsers = false
	assert.Empty(t, b.fleetLessons(aliceCtx, q, 4000, false), "shared lessons are not recalled once sharing is off")
}

func TestLessonStoreContext(t *testing.T) {
	alice := types.ContextWithUserID(context.Background(), "alice")
	assert.Equal(t, "alice", types.UserIDFromContext(LessonStoreContext(alice, nil)))
	assert.Equal(t, "alice", types.UserIDFromContext(LessonStoreContext(alice, &loomv1.GraphMemoryConfig{})))
	assert.Equal(t, types.DefaultUserID, types.UserIDFromContext(
		LessonStoreContext(alice, &loomv1.GraphMemoryConfig{ShareLessonsAcrossUsers: true})))
}
