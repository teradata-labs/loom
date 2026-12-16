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

//go:build integration

package postgres

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/agent"
	"github.com/teradata-labs/loom/pkg/memory"
)

// Lessons on PostgreSQL, through the agent's own rule for the lesson owner
// (agent.LessonStoreContext): a lesson mined in Alex's session is not
// recalled in Sam's by default, and is with share_lessons_across_users on.
// Run against both connections: the store's user_id predicates (superuser)
// and RLS on top (ordinary role).
func TestGraphMemory_LessonsPerUserUnlessShared(t *testing.T) {
	admin := testPool(t)
	pools := map[string]*pgxpool.Pool{"superuser": admin, "rls-role": graphTesterPool(t, admin)}
	for name, pool := range pools {
		for _, share := range []bool{false, true} {
			cfg := &loomv1.GraphMemoryConfig{Enabled: true, ShareLessonsAcrossUsers: share}
			label := name + "/per-user"
			if share {
				label = name + "/shared"
			}
			t.Run(label, func(t *testing.T) {
				store := NewGraphMemoryStore(pool, nil, nil)
				partition := uniqueID("assistant") + "__lessons"
				alex := ContextWithUserID(context.Background(), uniqueID("alex"))
				sam := ContextWithUserID(context.Background(), uniqueID("sam"))

				// Mined in Alex's session.
				lesson, err := store.Remember(agent.LessonStoreContext(alex, cfg), &memory.Memory{
					AgentID:    partition,
					Content:    "numeric overflow on acme_billing.card_id INTEGER: declare it BIGINT",
					MemoryType: memory.MemoryTypeLesson,
					Source:     "lesson_mined",
					Salience:   0.9,
				})
				require.NoError(t, err)

				recall := func(ctx context.Context) []*memory.Memory {
					got, err := store.Recall(agent.LessonStoreContext(ctx, cfg), memory.RecallOpts{
						AgentID: partition, Query: "overflow BIGINT", MemoryType: memory.MemoryTypeLesson, Limit: 5,
					})
					require.NoError(t, err)
					return got
				}
				assert.Len(t, recall(alex), 1, "Alex gets the lesson from Alex's own session")

				forSam := recall(sam)
				if !share {
					assert.Empty(t, forSam, "by default a lesson that quotes Alex's tables is never shown to Sam")
					return
				}
				require.Len(t, forSam, 1, "with sharing on, Sam gets the lesson")
				assert.Equal(t, lesson.ID, forSam[0].ID)

				// Outcome credit earned in Sam's session moves the shared lesson.
				require.NoError(t, store.AdjustSalience(agent.LessonStoreContext(sam, cfg), lesson.ID, -0.2))
				got, err := store.GetMemory(agent.LessonStoreContext(alex, cfg), partition, lesson.ID)
				require.NoError(t, err)
				assert.InDelta(t, 0.7, got.Salience, 0.001)
			})
		}
	}
}
