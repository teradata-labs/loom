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

package memory

import (
	"context"
	"errors"
)

// ErrAdoptConflict reports that adopting would give the receiving user two
// entities with the same name in one agent. Nothing is changed.
var ErrAdoptConflict = errors.New("graph memory: the receiving user already has entities with these names")

// AdoptOpts selects what DefaultUserAdopter.AdoptDefaultUser moves.
type AdoptOpts struct {
	// ToUserID receives the rows. Required, and not types.DefaultUserID.
	ToUserID string
	// AgentID limits the move to one graph-memory agent ID and its private
	// lesson partition (AgentID + LessonPartitionSuffix). Empty moves every
	// agent's rows, the shared FleetLessonPartition included.
	AgentID string
	// DryRun counts what would move and checks for conflicts without
	// changing anything.
	DryRun bool
	// KeepLessons leaves lessons under types.DefaultUserID, for an agent
	// whose lessons are shared among its users (share_lessons_across_users),
	// which reads them there. By default lessons move with the rest.
	KeepLessons bool
}

// AdoptResult counts the rows moved (or, for a dry run, the rows that would
// move).
type AdoptResult struct {
	Entities int64
	Edges    int64
	// Memories counts memories other than lessons.
	Memories int64
	// Lessons counts lessons moved.
	Lessons int64
	// LessonsKept counts lessons left under types.DefaultUserID (KeepLessons).
	LessonsKept int64
	// FleetLessonsLeft counts lessons in FleetLessonPartition left under
	// types.DefaultUserID because AgentID was set: that partition is shared
	// by every agent, so it moves only when no agent is named.
	FleetLessonsLeft int64
}

// DefaultUserAdopter is an optional GraphMemoryStore capability for the
// upgrade to per-user graph memory. Rows written before graph memory was
// scoped per user are stored under types.DefaultUserID, where no signed-in
// person can reach them. AdoptDefaultUser moves those rows (entities, edges
// and memories, lessons unless KeepLessons) to one named user, in one
// transaction.
// It returns ErrAdoptConflict (wrapped, naming the entities) and changes
// nothing when the receiving user already has an entity of the same name in
// the same agent.
type DefaultUserAdopter interface {
	AdoptDefaultUser(ctx context.Context, opts AdoptOpts) (*AdoptResult, error)
}
