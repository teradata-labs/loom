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

package main

import (
	"context"
	"fmt"

	"github.com/spf13/cobra"

	"github.com/teradata-labs/loom/pkg/memory"
	"github.com/teradata-labs/loom/pkg/observability"
	"github.com/teradata-labs/loom/pkg/storage/backend"
	"github.com/teradata-labs/loom/pkg/types"
)

var graphMemoryCmd = &cobra.Command{
	Use:   "graph-memory",
	Short: "Maintain graph memory",
}

var graphMemoryAdoptCmd = &cobra.Command{
	Use:   "adopt --to <user>",
	Short: "Give graph memory written before per-user scoping to one person",
	Long: `Move graph memory stored under "` + types.DefaultUserID + `" to a named user.

Graph memory is scoped per user. On SQLite, everything written before that
change is stored under "` + types.DefaultUserID + `", which only requests with
no user ID reach. If one person used the agent before the upgrade, this moves
those entities, relationships, memories and lessons to them, in one
transaction. All of it goes to the one user named, so memory several people
shared under "` + types.DefaultUserID + `" cannot be split between them.

For an agent with share_lessons_across_users on, pass --keep-lessons: its
lessons are read under "` + types.DefaultUserID + `" and must stay there.

If the person already has an entity with the same name in the same agent,
nothing is moved and the names are listed.

Run it after "looms upgrade" and while the server is stopped. PostgreSQL
graph memory was already stored per user, so there is nothing to adopt there.

Examples:
  looms graph-memory adopt --to alice --dry-run
  looms graph-memory adopt --to alice
  looms graph-memory adopt --to alice --agent sql-helper
  looms graph-memory adopt --to alice --keep-lessons`,
	Args: cobra.NoArgs,
	RunE: runGraphMemoryAdopt,
}

var (
	graphMemoryAdoptTo     string
	graphMemoryAdoptAgent  string
	graphMemoryAdoptDryRun bool
	graphMemoryAdoptKeep   bool
)

func init() {
	graphMemoryAdoptCmd.Flags().StringVar(&graphMemoryAdoptTo, "to", "", "user ID to receive the memory (the ID the server sees on that person's requests)")
	graphMemoryAdoptCmd.Flags().StringVar(&graphMemoryAdoptAgent, "agent", "", "only this graph-memory agent ID and its lessons (default: every agent)")
	graphMemoryAdoptCmd.Flags().BoolVar(&graphMemoryAdoptDryRun, "dry-run", false, "show what would move without changing anything")
	graphMemoryAdoptCmd.Flags().BoolVar(&graphMemoryAdoptKeep, "keep-lessons", false, "leave lessons shared (for agents with share_lessons_across_users)")
	_ = graphMemoryAdoptCmd.MarkFlagRequired("to")
	graphMemoryCmd.AddCommand(graphMemoryAdoptCmd)
	rootCmd.AddCommand(graphMemoryCmd)
}

func runGraphMemoryAdopt(cmd *cobra.Command, _ []string) error {
	ctx := context.Background()
	w := cmd.OutOrStdout()

	if config.Storage.Backend == "postgres" {
		_, _ = fmt.Fprintln(w, "PostgreSQL graph memory is already stored per user. Nothing to adopt.")
		return nil
	}

	storageBackend, err := backend.NewStorageBackend(ctx, config.BuildProtoStorageConfig(), observability.NewNoOpTracer())
	if err != nil {
		return fmt.Errorf("open storage: %w", err)
	}
	defer func() { _ = storageBackend.Close() }()

	if inspector, ok := storageBackend.(backend.MigrationInspector); ok {
		pending, err := inspector.PendingMigrations(ctx)
		if err != nil {
			return fmt.Errorf("check migrations: %w", err)
		}
		if len(pending) > 0 {
			return fmt.Errorf("the database has %d pending migration(s): run \"looms upgrade\" first", len(pending))
		}
	}

	gmp, ok := storageBackend.(backend.GraphMemoryProvider)
	if !ok || gmp.GraphMemoryStore() == nil {
		return fmt.Errorf("this storage backend has no graph memory")
	}
	adopter, ok := gmp.GraphMemoryStore().(memory.DefaultUserAdopter)
	if !ok {
		return fmt.Errorf("this storage backend cannot move graph memory between users")
	}

	res, err := adopter.AdoptDefaultUser(ctx, memory.AdoptOpts{
		ToUserID:    graphMemoryAdoptTo,
		AgentID:     graphMemoryAdoptAgent,
		DryRun:      graphMemoryAdoptDryRun,
		KeepLessons: graphMemoryAdoptKeep,
	})
	if err != nil {
		return err
	}

	verb := "Moved"
	if graphMemoryAdoptDryRun {
		verb = "Would move"
	}
	scope := "every agent"
	if graphMemoryAdoptAgent != "" {
		scope = "agent " + graphMemoryAdoptAgent
	}
	_, _ = fmt.Fprintf(w, "%s to %s (%s): %d entities, %d relationships, %d memories, %d lessons.\n",
		verb, graphMemoryAdoptTo, scope, res.Entities, res.Edges, res.Memories, res.Lessons)
	if res.LessonsKept > 0 {
		_, _ = fmt.Fprintf(w, "Left %d lessons shared by everyone using the agent.\n", res.LessonsKept)
	}
	if res.FleetLessonsLeft > 0 {
		_, _ = fmt.Fprintf(w, "Left %d lessons shared by every agent (fleet_lesson_sharing); run without --agent to move them too.\n", res.FleetLessonsLeft)
	}
	return nil
}
