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

package sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"github.com/teradata-labs/loom/pkg/memory"
	"github.com/teradata-labs/loom/pkg/types"
)

var _ memory.DefaultUserAdopter = (*GraphMemoryStore)(nil)

// maxAdoptConflictsNamed bounds the entity names an ErrAdoptConflict lists.
const maxAdoptConflictsNamed = 10

// AdoptDefaultUser moves graph memory stored under types.DefaultUserID to
// opts.ToUserID. See memory.DefaultUserAdopter.
func (s *GraphMemoryStore) AdoptDefaultUser(ctx context.Context, opts memory.AdoptOpts) (*memory.AdoptResult, error) {
	ctx, span := s.tracer.StartSpan(ctx, "sqlite.graph_memory.adopt_default_user")
	defer s.tracer.EndSpan(span)

	to := strings.TrimSpace(opts.ToUserID)
	if to == "" {
		return nil, fmt.Errorf("adopt: a receiving user is required")
	}
	if to == types.DefaultUserID {
		return nil, fmt.Errorf("adopt: the receiving user must not be %q", types.DefaultUserID)
	}
	span.SetAttribute("adopt.agent_id", opts.AgentID)
	span.SetAttribute("adopt.dry_run", opts.DryRun)
	span.SetAttribute("adopt.keep_lessons", opts.KeepLessons)

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("adopt: begin: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck

	// Take the database's write lock before reading anything, so the names
	// checked and the rows counted are the rows moved: a server writing
	// meanwhile waits (busy timeout) or this fails, and nothing is half
	// moved. A write statement takes the lock even when it changes no row.
	if !opts.DryRun {
		if _, err := tx.ExecContext(ctx, `UPDATE graph_memories SET user_id = user_id WHERE 0`); err != nil {
			return nil, fmt.Errorf("adopt: lock: %w", err)
		}
	}

	// Every statement is a constant: ?1 is the default user, ?2 the
	// optional agent filter, ?3 the lesson partition suffix (an agent's own
	// lessons live under ?2 || ?3), then ?4 the receiving user and ?5
	// whether lessons stay.
	from := types.DefaultUserID
	suffix := memory.LessonPartitionSuffix
	if err := adoptConflicts(ctx, tx, from, to, opts.AgentID); err != nil {
		return nil, err
	}

	res := &memory.AdoptResult{}
	lessons := &res.Lessons
	if opts.KeepLessons {
		lessons = &res.LessonsKept
	}
	counts := []struct {
		dst   *int64
		query string
		arg3  string
	}{
		{&res.Entities, `SELECT COUNT(*) FROM graph_entities WHERE user_id = ?1 AND (?2 = '' OR agent_id = ?2 OR agent_id = ?2 || ?3)`, suffix},
		{&res.Edges, `SELECT COUNT(*) FROM graph_edges WHERE user_id = ?1 AND (?2 = '' OR agent_id = ?2 OR agent_id = ?2 || ?3)`, suffix},
		{&res.Memories, `SELECT COUNT(*) FROM graph_memories WHERE user_id = ?1 AND (?2 = '' OR agent_id = ?2 OR agent_id = ?2 || ?3) AND memory_type <> 'lesson'`, suffix},
		{lessons, `SELECT COUNT(*) FROM graph_memories WHERE user_id = ?1 AND (?2 = '' OR agent_id = ?2 OR agent_id = ?2 || ?3) AND memory_type = 'lesson'`, suffix},
		// Named agent only: lessons in the partition every agent shares (?3) stay.
		{&res.FleetLessonsLeft, `SELECT COUNT(*) FROM graph_memories WHERE user_id = ?1 AND ?2 <> '' AND agent_id = ?3 AND memory_type = 'lesson'`, memory.FleetLessonPartition},
	}
	for _, c := range counts {
		if err := tx.QueryRowContext(ctx, c.query, from, opts.AgentID, c.arg3).Scan(c.dst); err != nil {
			return nil, fmt.Errorf("adopt: count: %w", err)
		}
	}
	if opts.DryRun {
		return res, nil
	}

	moves := []struct {
		query string
		args  []any
	}{
		{`UPDATE graph_entities SET user_id = ?4 WHERE user_id = ?1 AND (?2 = '' OR agent_id = ?2 OR agent_id = ?2 || ?3)`,
			[]any{from, opts.AgentID, suffix, to}},
		{`UPDATE graph_edges SET user_id = ?4 WHERE user_id = ?1 AND (?2 = '' OR agent_id = ?2 OR agent_id = ?2 || ?3)`,
			[]any{from, opts.AgentID, suffix, to}},
		{`UPDATE graph_memories SET user_id = ?4 WHERE user_id = ?1 AND (?2 = '' OR agent_id = ?2 OR agent_id = ?2 || ?3) AND (?5 = 0 OR memory_type <> 'lesson')`,
			[]any{from, opts.AgentID, suffix, to, opts.KeepLessons}},
	}
	for _, m := range moves {
		if _, err := tx.ExecContext(ctx, m.query, m.args...); err != nil {
			return nil, fmt.Errorf("adopt: move rows: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("adopt: commit: %w", err)
	}
	span.SetAttribute("adopt.entities", res.Entities)
	span.SetAttribute("adopt.edges", res.Edges)
	span.SetAttribute("adopt.memories", res.Memories)
	span.SetAttribute("adopt.lessons", res.Lessons)
	return res, nil
}

// adoptConflicts returns ErrAdoptConflict naming the entities the receiving
// user already has under the same agent and name as one being moved
// (UNIQUE(agent_id, user_id, name) would refuse the move).
func adoptConflicts(ctx context.Context, tx *sql.Tx, from, to, agentID string) error {
	rows, err := tx.QueryContext(ctx,
		`SELECT d.agent_id, d.name FROM graph_entities d
		 JOIN graph_entities u ON u.agent_id = d.agent_id AND u.name = d.name AND u.user_id = ?4
		 WHERE d.user_id = ?1 AND (?2 = '' OR d.agent_id = ?2 OR d.agent_id = ?2 || ?3)
		 ORDER BY d.agent_id, d.name`,
		from, agentID, memory.LessonPartitionSuffix, to)
	if err != nil {
		return fmt.Errorf("adopt: check names: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var names []string
	total := 0
	for rows.Next() {
		var agent, name string
		if err := rows.Scan(&agent, &name); err != nil {
			return fmt.Errorf("adopt: check names: %w", err)
		}
		total++
		if len(names) < maxAdoptConflictsNamed {
			names = append(names, agent+"/"+name)
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("adopt: check names: %w", err)
	}
	if total == 0 {
		return nil
	}
	more := ""
	if total > len(names) {
		more = fmt.Sprintf(" and %d more", total-len(names))
	}
	return fmt.Errorf("%w (%d): %s%s", memory.ErrAdoptConflict, total, strings.Join(names, ", "), more)
}
