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
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/teradata-labs/loom/pkg/memory"
	"github.com/teradata-labs/loom/pkg/observability"
)

// GraphMemoryStore implements memory.GraphMemoryStore using PostgreSQL.
type GraphMemoryStore struct {
	pool    *pgxpool.Pool
	tc      memory.TokenCounter
	tracer  observability.Tracer
	salConf memory.SalienceConfig

	// vecMu guards the lazily detected presence of graph_memories.embedding.
	// The column exists only when the pgvector extension was available at
	// migration time (see migration 000033).
	vecMu      sync.Mutex
	vecKnown   bool
	vecPresent bool
}

// vectorColumnPresent reports whether graph_memories.embedding exists. The
// result is cached after the first successful probe; probe errors are not
// cached so a transient failure does not disable vectors permanently.
func (s *GraphMemoryStore) vectorColumnPresent(ctx context.Context) bool {
	s.vecMu.Lock()
	defer s.vecMu.Unlock()
	if s.vecKnown {
		return s.vecPresent
	}
	var ok bool
	err := s.pool.QueryRow(ctx,
		`SELECT EXISTS (
		   SELECT 1 FROM information_schema.columns
		   WHERE table_schema = current_schema()
		     AND table_name = 'graph_memories'
		     AND column_name = 'embedding')`).Scan(&ok)
	if err != nil {
		return false
	}
	s.vecKnown, s.vecPresent = true, ok
	return ok
}

// NewGraphMemoryStore creates a new PostgreSQL-backed graph memory store.
func NewGraphMemoryStore(pool *pgxpool.Pool, tc memory.TokenCounter, tracer observability.Tracer, opts ...GraphMemoryOption) *GraphMemoryStore {
	if tracer == nil {
		tracer = observability.NewNoOpTracer()
	}
	s := &GraphMemoryStore{
		pool:    pool,
		tc:      tc,
		tracer:  tracer,
		salConf: memory.DefaultSalienceConfig(),
	}
	for _, o := range opts {
		o(s)
	}
	return s
}

// GraphMemoryOption configures a GraphMemoryStore.
type GraphMemoryOption func(*GraphMemoryStore)

// WithSalienceConfig overrides the default salience configuration.
func WithSalienceConfig(cfg memory.SalienceConfig) GraphMemoryOption {
	return func(s *GraphMemoryStore) {
		s.salConf = cfg
	}
}

// Compile-time interface check.
var _ memory.GraphMemoryStore = (*GraphMemoryStore)(nil)

// =============================================================================
// Entity CRUD
// =============================================================================

func (s *GraphMemoryStore) CreateEntity(ctx context.Context, entity *memory.Entity) (*memory.Entity, error) {
	ctx, span := s.tracer.StartSpan(ctx, "pg.graph_memory.create_entity")
	defer s.tracer.EndSpan(span)

	if entity.ID == "" {
		entity.ID = uuid.New().String()
	}
	now := time.Now().UTC()
	entity.CreatedAt = now
	entity.UpdatedAt = now

	err := execInTx(ctx, s.pool, func(ctx context.Context, tx pgx.Tx) error {
		userID := UserIDFromContext(ctx)
		_, err := tx.Exec(ctx,
			`INSERT INTO graph_entities (id, agent_id, name, entity_type, properties_json, owner, user_id, created_at, updated_at)
			 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`,
			entity.ID, entity.AgentID, entity.Name, entity.EntityType,
			jsonbOrDefault(entity.PropertiesJSON, "{}"), entity.Owner, userID, now, now,
		)
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("create entity: %w", err)
	}
	return entity, nil
}

func (s *GraphMemoryStore) GetEntity(ctx context.Context, agentID, name string) (*memory.Entity, error) {
	ctx, span := s.tracer.StartSpan(ctx, "pg.graph_memory.get_entity")
	defer s.tracer.EndSpan(span)

	var result *memory.Entity
	err := execInTx(ctx, s.pool, func(ctx context.Context, tx pgx.Tx) error {
		row := tx.QueryRow(ctx,
			`SELECT id, agent_id, name, entity_type, COALESCE(properties_json::text, '{}'),
			        COALESCE(owner, ''), created_at, updated_at
			 FROM graph_entities
			 WHERE agent_id = $1 AND user_id = $3 AND name = $2 AND deleted_at IS NULL`,
			agentID, name, UserIDFromContext(ctx),
		)
		var err error
		result, err = pgScanEntity(row)
		return err
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

func (s *GraphMemoryStore) UpdateEntity(ctx context.Context, entity *memory.Entity) (*memory.Entity, error) {
	ctx, span := s.tracer.StartSpan(ctx, "pg.graph_memory.update_entity")
	defer s.tracer.EndSpan(span)

	now := time.Now().UTC()
	entity.UpdatedAt = now

	err := execInTx(ctx, s.pool, func(ctx context.Context, tx pgx.Tx) error {
		tag, err := tx.Exec(ctx,
			`UPDATE graph_entities SET entity_type = $1, properties_json = $2, updated_at = $3
			 WHERE agent_id = $4 AND name = $5 AND user_id = $6 AND deleted_at IS NULL`,
			entity.EntityType, jsonbOrDefault(entity.PropertiesJSON, "{}"), now,
			entity.AgentID, entity.Name, UserIDFromContext(ctx),
		)
		if err != nil {
			return fmt.Errorf("update entity: %w", err)
		}
		if tag.RowsAffected() == 0 {
			return fmt.Errorf("entity agent_id=%s name=%s: %w", entity.AgentID, entity.Name, memory.ErrNotFound)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	// Read back updated entity.
	return s.GetEntity(ctx, entity.AgentID, entity.Name)
}

func (s *GraphMemoryStore) ListEntities(ctx context.Context, agentID, entityType string, limit, offset int) ([]*memory.Entity, int, error) {
	ctx, span := s.tracer.StartSpan(ctx, "pg.graph_memory.list_entities")
	defer s.tracer.EndSpan(span)

	if limit <= 0 {
		limit = 50
	}

	var total int
	var entities []*memory.Entity

	err := execInTx(ctx, s.pool, func(ctx context.Context, tx pgx.Tx) error {
		var conditions []string
		var args []interface{}
		argN := 1

		conditions = append(conditions, fmt.Sprintf("agent_id = $%d", argN))
		args = append(args, agentID)
		argN++

		conditions = append(conditions, fmt.Sprintf("user_id = $%d", argN))
		args = append(args, UserIDFromContext(ctx))
		argN++

		conditions = append(conditions, "deleted_at IS NULL")

		if entityType != "" {
			conditions = append(conditions, fmt.Sprintf("entity_type = $%d", argN))
			args = append(args, entityType)
			argN++
		}

		where := strings.Join(conditions, " AND ")

		// Count.
		if err := tx.QueryRow(ctx,
			"SELECT COUNT(*) FROM graph_entities WHERE "+where, args...,
		).Scan(&total); err != nil {
			return fmt.Errorf("count entities: %w", err)
		}

		// Fetch.
		fetchArgs := make([]interface{}, len(args))
		copy(fetchArgs, args)
		fetchArgs = append(fetchArgs, limit, offset)

		query := fmt.Sprintf(
			`SELECT id, agent_id, name, entity_type, COALESCE(properties_json::text, '{}'),
			        COALESCE(owner, ''), created_at, updated_at
			 FROM graph_entities WHERE %s
			 ORDER BY name
			 LIMIT $%d OFFSET $%d`, where, argN, argN+1)

		rows, err := tx.Query(ctx, query, fetchArgs...)
		if err != nil {
			return fmt.Errorf("list entities: %w", err)
		}
		defer rows.Close() //nolint:errcheck

		for rows.Next() {
			e, err := pgScanEntityFromRows(rows)
			if err != nil {
				return err
			}
			entities = append(entities, e)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, 0, err
	}
	return entities, total, nil
}

func (s *GraphMemoryStore) SearchEntities(ctx context.Context, agentID, query string, limit int) ([]*memory.Entity, error) {
	ctx, span := s.tracer.StartSpan(ctx, "pg.graph_memory.search_entities")
	defer s.tracer.EndSpan(span)

	if limit <= 0 {
		limit = 20
	}

	var entities []*memory.Entity
	err := execInTx(ctx, s.pool, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx,
			`SELECT id, agent_id, name, entity_type, COALESCE(properties_json::text, '{}'),
			        COALESCE(owner, ''), created_at, updated_at
			 FROM graph_entities
			 WHERE entity_search @@ plainto_tsquery('english', $1)
			   AND agent_id = $2
			   AND user_id = $4
			   AND deleted_at IS NULL
			 ORDER BY ts_rank(entity_search, plainto_tsquery('english', $1)) DESC
			 LIMIT $3`,
			query, agentID, limit, UserIDFromContext(ctx),
		)
		if err != nil {
			return fmt.Errorf("search entities: %w", err)
		}
		defer rows.Close() //nolint:errcheck

		for rows.Next() {
			e, err := pgScanEntityFromRows(rows)
			if err != nil {
				return err
			}
			entities = append(entities, e)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return entities, nil
}

func (s *GraphMemoryStore) DeleteEntity(ctx context.Context, agentID, name string) error {
	ctx, span := s.tracer.StartSpan(ctx, "pg.graph_memory.delete_entity")
	defer s.tracer.EndSpan(span)

	return execInTx(ctx, s.pool, func(ctx context.Context, tx pgx.Tx) error {
		tag, err := tx.Exec(ctx,
			`UPDATE graph_entities SET deleted_at = NOW()
			 WHERE agent_id = $1 AND name = $2 AND user_id = $3 AND deleted_at IS NULL`,
			agentID, name, UserIDFromContext(ctx),
		)
		if err != nil {
			return fmt.Errorf("delete entity: %w", err)
		}
		if tag.RowsAffected() == 0 {
			return fmt.Errorf("entity agent_id=%s name=%s: %w", agentID, name, memory.ErrNotFound)
		}
		return nil
	})
}

// =============================================================================
// Edge CRUD
// =============================================================================

func (s *GraphMemoryStore) Relate(ctx context.Context, edge *memory.Edge) (*memory.Edge, error) {
	ctx, span := s.tracer.StartSpan(ctx, "pg.graph_memory.relate")
	defer s.tracer.EndSpan(span)

	if edge.ID == "" {
		edge.ID = uuid.New().String()
	}
	now := time.Now().UTC()
	edge.CreatedAt = now
	edge.UpdatedAt = now

	err := execInTx(ctx, s.pool, func(ctx context.Context, tx pgx.Tx) error {
		userID := UserIDFromContext(ctx)
		// Foreign-key checks bypass RLS, so verify explicitly that both
		// endpoints are the caller's entities.
		if err := pgRequireOwnedEntitiesTx(ctx, tx, userID, edge.SourceID, edge.TargetID); err != nil {
			return err
		}
		// Upsert: ON CONFLICT update properties and timestamp (caller's edge only).
		_, err := tx.Exec(ctx,
			`INSERT INTO graph_edges (id, agent_id, source_id, target_id, relation, properties_json, user_id, created_at, updated_at)
			 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
			 ON CONFLICT(source_id, target_id, relation) DO UPDATE SET
			   properties_json = EXCLUDED.properties_json,
			   updated_at = EXCLUDED.updated_at
			 WHERE graph_edges.user_id = EXCLUDED.user_id`,
			edge.ID, edge.AgentID, edge.SourceID, edge.TargetID, edge.Relation,
			jsonbOrDefault(edge.PropertiesJSON, "{}"), userID, now, now,
		)
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("relate: %w", err)
	}
	return edge, nil
}

func (s *GraphMemoryStore) Unrelate(ctx context.Context, sourceID, targetID, relation string) error {
	ctx, span := s.tracer.StartSpan(ctx, "pg.graph_memory.unrelate")
	defer s.tracer.EndSpan(span)

	return execInTx(ctx, s.pool, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx,
			`DELETE FROM graph_edges WHERE source_id = $1 AND target_id = $2 AND relation = $3 AND user_id = $4`,
			sourceID, targetID, relation, UserIDFromContext(ctx),
		)
		return err
	})
}

func (s *GraphMemoryStore) Neighbors(ctx context.Context, entityID string, relation string, direction string, depth int) ([]*memory.Edge, error) {
	ctx, span := s.tracer.StartSpan(ctx, "pg.graph_memory.neighbors")
	defer s.tracer.EndSpan(span)

	if depth <= 0 {
		depth = 1
	}

	var query string
	var args []interface{}

	// PostgreSQL uses $N positional params and || for string concatenation.
	// The recursive CTEs use POSITION() instead of LIKE '%' || val || '%' for cycle detection.
	switch direction {
	case "inbound":
		query = `WITH RECURSIVE traverse(eid, target_id, source_id, depth, path) AS (
			SELECT e.id, e.target_id, e.source_id, 1, e.target_id || ',' || e.source_id
			FROM graph_edges e
			WHERE e.target_id = $1 AND ($2 = '' OR e.relation = $2) AND e.deleted_at IS NULL AND e.user_id = $4
			UNION ALL
			SELECT e.id, e.target_id, e.source_id, t.depth + 1, t.path || ',' || e.source_id
			FROM graph_edges e
			JOIN traverse t ON e.target_id = t.source_id
			WHERE t.depth < $3 AND POSITION(e.source_id IN t.path) = 0
			  AND ($2 = '' OR e.relation = $2)
			  AND e.deleted_at IS NULL
			  AND e.user_id = $4
		)
		SELECT e.id, e.agent_id, e.source_id, e.target_id, e.relation,
		       COALESCE(e.properties_json::text, '{}'), e.created_at, e.updated_at
		FROM traverse t
		JOIN graph_edges e ON e.id = t.eid`
		args = []interface{}{entityID, relation, depth, UserIDFromContext(ctx)}
	case "both":
		query = `WITH RECURSIVE traverse(eid, from_id, to_id, depth, path) AS (
			SELECT e.id, e.source_id, e.target_id, 1, e.source_id || ',' || e.target_id
			FROM graph_edges e
			WHERE (e.source_id = $1 OR e.target_id = $1) AND ($2 = '' OR e.relation = $2) AND e.deleted_at IS NULL AND e.user_id = $4
			UNION ALL
			SELECT e.id, e.source_id, e.target_id, t.depth + 1, t.path || ',' || e.target_id
			FROM graph_edges e
			JOIN traverse t ON (e.source_id = t.to_id OR e.target_id = t.from_id)
			WHERE t.depth < $3 AND POSITION(e.target_id IN t.path) = 0
			  AND ($2 = '' OR e.relation = $2)
			  AND e.deleted_at IS NULL
			  AND e.user_id = $4
		)
		SELECT e.id, e.agent_id, e.source_id, e.target_id, e.relation,
		       COALESCE(e.properties_json::text, '{}'), e.created_at, e.updated_at
		FROM traverse t
		JOIN graph_edges e ON e.id = t.eid`
		args = []interface{}{entityID, relation, depth, UserIDFromContext(ctx)}
	default: // outbound
		query = `WITH RECURSIVE traverse(eid, source_id, target_id, depth, path) AS (
			SELECT e.id, e.source_id, e.target_id, 1, e.source_id || ',' || e.target_id
			FROM graph_edges e
			WHERE e.source_id = $1 AND ($2 = '' OR e.relation = $2) AND e.deleted_at IS NULL AND e.user_id = $4
			UNION ALL
			SELECT e.id, e.source_id, e.target_id, t.depth + 1, t.path || ',' || e.target_id
			FROM graph_edges e
			JOIN traverse t ON e.source_id = t.target_id
			WHERE t.depth < $3 AND POSITION(e.target_id IN t.path) = 0
			  AND ($2 = '' OR e.relation = $2)
			  AND e.deleted_at IS NULL
			  AND e.user_id = $4
		)
		SELECT e.id, e.agent_id, e.source_id, e.target_id, e.relation,
		       COALESCE(e.properties_json::text, '{}'), e.created_at, e.updated_at
		FROM traverse t
		JOIN graph_edges e ON e.id = t.eid`
		args = []interface{}{entityID, relation, depth, UserIDFromContext(ctx)}
	}

	var edges []*memory.Edge
	err := execInTx(ctx, s.pool, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, query, args...)
		if err != nil {
			return fmt.Errorf("neighbors: %w", err)
		}
		defer rows.Close() //nolint:errcheck

		seen := make(map[string]bool)
		for rows.Next() {
			e, err := pgScanEdgeFromRows(rows)
			if err != nil {
				return err
			}
			if !seen[e.ID] {
				edges = append(edges, e)
				seen[e.ID] = true
			}
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return edges, nil
}

func (s *GraphMemoryStore) ListEdgesFrom(ctx context.Context, entityID string) ([]*memory.Edge, error) {
	ctx, span := s.tracer.StartSpan(ctx, "pg.graph_memory.list_edges_from")
	defer s.tracer.EndSpan(span)

	var edges []*memory.Edge
	err := execInTx(ctx, s.pool, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx,
			`SELECT id, agent_id, source_id, target_id, relation,
			        COALESCE(properties_json::text, '{}'), created_at, updated_at
			 FROM graph_edges
			 WHERE source_id = $1 AND user_id = $2 AND deleted_at IS NULL
			 ORDER BY relation`, entityID, UserIDFromContext(ctx))
		if err != nil {
			return fmt.Errorf("list edges from: %w", err)
		}
		defer rows.Close() //nolint:errcheck

		for rows.Next() {
			e, err := pgScanEdgeFromRows(rows)
			if err != nil {
				return err
			}
			edges = append(edges, e)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return edges, nil
}

func (s *GraphMemoryStore) ListEdgesTo(ctx context.Context, entityID string) ([]*memory.Edge, error) {
	ctx, span := s.tracer.StartSpan(ctx, "pg.graph_memory.list_edges_to")
	defer s.tracer.EndSpan(span)

	var edges []*memory.Edge
	err := execInTx(ctx, s.pool, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx,
			`SELECT id, agent_id, source_id, target_id, relation,
			        COALESCE(properties_json::text, '{}'), created_at, updated_at
			 FROM graph_edges
			 WHERE target_id = $1 AND user_id = $2 AND deleted_at IS NULL
			 ORDER BY relation`, entityID, UserIDFromContext(ctx))
		if err != nil {
			return fmt.Errorf("list edges to: %w", err)
		}
		defer rows.Close() //nolint:errcheck

		for rows.Next() {
			e, err := pgScanEdgeFromRows(rows)
			if err != nil {
				return err
			}
			edges = append(edges, e)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return edges, nil
}

// =============================================================================
// Memory Operations
// =============================================================================

func (s *GraphMemoryStore) Remember(ctx context.Context, mem *memory.Memory) (*memory.Memory, error) {
	ctx, span := s.tracer.StartSpan(ctx, "pg.graph_memory.remember")
	defer s.tracer.EndSpan(span)

	s.prepareMemory(mem)
	withVector := s.vectorColumnPresent(ctx)

	err := execInTx(ctx, s.pool, func(ctx context.Context, tx pgx.Tx) error {
		if err := pgInsertMemoryTx(ctx, tx, mem, withVector); err != nil {
			return err
		}
		return pgLinkEntitiesTx(ctx, tx, mem)
	})
	if err != nil {
		return nil, err
	}
	return mem, nil
}

func (s *GraphMemoryStore) GetMemory(ctx context.Context, agentID, memoryID string) (*memory.Memory, error) {
	ctx, span := s.tracer.StartSpan(ctx, "pg.graph_memory.get_memory")
	defer s.tracer.EndSpan(span)

	var result *memory.Memory
	err := execInTx(ctx, s.pool, func(ctx context.Context, tx pgx.Tx) error {
		row := tx.QueryRow(ctx,
			`SELECT id, agent_id, content, COALESCE(summary, ''), memory_type,
			        COALESCE(source, ''), COALESCE(source_id, ''),
			        COALESCE(owner, ''), COALESCE(memory_agent_id, ''),
			        tags, salience,
			        token_count, summary_token_count, access_count,
			        COALESCE(properties_json::text, '{}'),
			        created_at, accessed_at, expires_at
			 FROM graph_memories
			 WHERE agent_id = $1 AND id = $2 AND user_id = $3 AND deleted_at IS NULL`,
			agentID, memoryID, UserIDFromContext(ctx),
		)
		var err error
		result, err = pgScanMemory(row)
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("get memory %s: %w", memoryID, memory.ErrNotFound)
		}
		if err != nil {
			return err
		}

		// Load entity IDs from junction table.
		eids, err := pgLoadMemoryEntityIDs(ctx, tx, memoryID)
		if err != nil {
			return err
		}
		result.EntityIDs = eids

		// Check superseded status.
		var supersededCount int
		if err := tx.QueryRow(ctx,
			`SELECT COUNT(*) FROM graph_memory_lineage WHERE old_memory_id = $1 AND relation_type = 'SUPERSEDES'`,
			memoryID,
		).Scan(&supersededCount); err != nil {
			return fmt.Errorf("check superseded status: %w", err)
		}
		result.IsSuperseded = supersededCount > 0

		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

func (s *GraphMemoryStore) Recall(ctx context.Context, opts memory.RecallOpts) ([]*memory.Memory, error) {
	ctx, span := s.tracer.StartSpan(ctx, "pg.graph_memory.recall")
	defer s.tracer.EndSpan(span)

	if opts.Limit <= 0 {
		opts.Limit = 50
	}
	if opts.MinSalience <= 0 {
		opts.MinSalience = memory.DefaultMinSalience
	}

	var memories []*memory.Memory

	err := execInTx(ctx, s.pool, func(ctx context.Context, tx pgx.Tx) error {
		where, args, argN := recallWhere(opts)
		// Graph memory is per user: recall only the caller's memories.
		where += fmt.Sprintf(" AND m.user_id = $%d", argN)
		args = append(args, UserIDFromContext(ctx))
		argN++

		var query string
		if opts.Query != "" {
			// FTS search with ts_rank ranking.
			query = fmt.Sprintf(
				`SELECT m.id, m.agent_id, m.content, COALESCE(m.summary, ''), m.memory_type,
				        COALESCE(m.source, ''), COALESCE(m.source_id, ''), COALESCE(m.owner, ''),
				        COALESCE(m.memory_agent_id, ''), m.tags, m.salience,
				        m.token_count, m.summary_token_count, m.access_count,
				        COALESCE(m.properties_json::text, '{}'),
				        m.created_at, m.accessed_at, m.expires_at
				 FROM graph_memories m
				 WHERE m.memory_search @@ plainto_tsquery('english', $%d) AND %s
				 ORDER BY (m.salience::float * ts_rank(m.memory_search, plainto_tsquery('english', $%d))) DESC, m.created_at DESC
				 LIMIT $%d`, argN, where, argN, argN+1)
			args = append(args, opts.Query, opts.Limit)
		} else {
			query = fmt.Sprintf(
				`SELECT m.id, m.agent_id, m.content, COALESCE(m.summary, ''), m.memory_type,
				        COALESCE(m.source, ''), COALESCE(m.source_id, ''), COALESCE(m.owner, ''),
				        COALESCE(m.memory_agent_id, ''), m.tags, m.salience,
				        m.token_count, m.summary_token_count, m.access_count,
				        COALESCE(m.properties_json::text, '{}'),
				        m.created_at, m.accessed_at, m.expires_at
				 FROM graph_memories m
				 WHERE %s
				 ORDER BY m.salience DESC, m.created_at DESC
				 LIMIT $%d`, where, argN)
			args = append(args, opts.Limit)
		}

		rows, err := tx.Query(ctx, query, args...)
		if err != nil {
			return fmt.Errorf("recall: %w", err)
		}
		defer rows.Close() //nolint:errcheck

		for rows.Next() {
			mem, err := pgScanMemoryFromRows(rows)
			if err != nil {
				return err
			}
			memories = append(memories, mem)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}

	// Touch accessed memories.
	if len(memories) > 0 {
		ids := make([]string, len(memories))
		for i, m := range memories {
			ids[i] = m.ID
		}
		if err := s.TouchMemories(ctx, ids); err != nil {
			span.RecordError(fmt.Errorf("touch memories after recall: %w", err))
		}
	}

	return memories, nil
}

// recallWhere builds Recall's WHERE clause and its positional arguments from
// opts (MinSalience and Limit already defaulted by the caller). It returns the
// next free placeholder number so the caller can append the FTS query and
// LIMIT arguments. Kept separate from Recall so the clause is unit-testable
// without a database.
func recallWhere(opts memory.RecallOpts) (string, []interface{}, int) {
	var conditions []string
	var args []interface{}
	argN := 1

	conditions = append(conditions, fmt.Sprintf("m.agent_id = $%d", argN))
	args = append(args, opts.AgentID)
	argN++

	// Exclude expired.
	conditions = append(conditions, "(m.expires_at IS NULL OR m.expires_at > NOW())")

	// Exclude superseded.
	conditions = append(conditions,
		`m.id NOT IN (SELECT old_memory_id FROM graph_memory_lineage WHERE relation_type = 'SUPERSEDES')`)

	// Exclude soft-deleted.
	conditions = append(conditions, "m.deleted_at IS NULL")

	// Salience threshold.
	conditions = append(conditions, fmt.Sprintf("m.salience >= $%d", argN))
	args = append(args, opts.MinSalience)
	argN++

	// Optional strict salience ceiling (band selection — see RecallOpts).
	// Without it the lesson lane's re-trial query (MinSalience = probation
	// floor, BelowSalience = recall floor) answers with the best ELIGIBLE
	// lesson whenever one matches, so a demoted lesson never gets re-trialled.
	if opts.BelowSalience > 0 {
		conditions = append(conditions, fmt.Sprintf("m.salience < $%d", argN))
		args = append(args, opts.BelowSalience)
		argN++
	}

	// Optional type filter.
	if opts.MemoryType != "" {
		conditions = append(conditions, fmt.Sprintf("m.memory_type = $%d", argN))
		args = append(args, opts.MemoryType)
		argN++
	}

	// Optional owner scope (per-user partitioning). Empty = no filter, unless
	// SharedOnly is set, in which case only unowned (shared) rows match.
	if opts.Owner != "" {
		conditions = append(conditions, fmt.Sprintf("COALESCE(m.owner, '') = $%d", argN))
		args = append(args, opts.Owner)
		argN++
	} else if opts.SharedOnly {
		conditions = append(conditions, "COALESCE(m.owner, '') = ''")
	}

	// Optional entity scope.
	if len(opts.EntityIDs) > 0 {
		placeholders := make([]string, len(opts.EntityIDs))
		for i, eid := range opts.EntityIDs {
			placeholders[i] = fmt.Sprintf("$%d", argN)
			args = append(args, eid)
			argN++
		}
		conditions = append(conditions, fmt.Sprintf(
			`m.id IN (SELECT memory_id FROM graph_memory_entities WHERE entity_id IN (%s))`,
			strings.Join(placeholders, ",")))
	}

	// Optional tag filter: JSONB containment.
	if len(opts.Tags) > 0 {
		for _, tag := range opts.Tags {
			conditions = append(conditions, fmt.Sprintf("m.tags @> $%d::jsonb", argN))
			tagJSON, _ := json.Marshal([]string{tag})
			args = append(args, string(tagJSON))
			argN++
		}
	}

	return strings.Join(conditions, " AND "), args, argN
}

func (s *GraphMemoryStore) Forget(ctx context.Context, memoryID string) error {
	ctx, span := s.tracer.StartSpan(ctx, "pg.graph_memory.forget")
	defer s.tracer.EndSpan(span)

	// Already-expired memories keep their original expiry (forgetting twice is
	// not an error); a memory the caller does not own, or one that does not
	// exist, yields ErrNotFound.
	return execInTx(ctx, s.pool, func(ctx context.Context, tx pgx.Tx) error {
		tag, err := tx.Exec(ctx,
			`UPDATE graph_memories
			 SET expires_at = CASE
			       WHEN expires_at IS NOT NULL AND expires_at <= NOW() THEN expires_at
			       ELSE NOW() END
			 WHERE id = $1 AND user_id = $2 AND deleted_at IS NULL`,
			memoryID, UserIDFromContext(ctx),
		)
		if err != nil {
			return fmt.Errorf("forget: %w", err)
		}
		if tag.RowsAffected() == 0 {
			return fmt.Errorf("forget memory %s: %w", memoryID, memory.ErrNotFound)
		}
		return nil
	})
}

func (s *GraphMemoryStore) Supersede(ctx context.Context, oldMemoryID string, newMem *memory.Memory) (*memory.Memory, error) {
	ctx, span := s.tracer.StartSpan(ctx, "pg.graph_memory.supersede")
	defer s.tracer.EndSpan(span)

	withVector := s.vectorColumnPresent(ctx)
	err := execInTx(ctx, s.pool, func(ctx context.Context, tx pgx.Tx) error {
		// Get old memory's salience. NUMERIC(5,4) scans as string in pgx.
		var salienceStr string
		err := tx.QueryRow(ctx,
			`SELECT salience FROM graph_memories WHERE id = $1 AND user_id = $2 AND deleted_at IS NULL`,
			oldMemoryID, UserIDFromContext(ctx),
		).Scan(&salienceStr)
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("supersede memory %s: %w", oldMemoryID, memory.ErrNotFound)
		}
		if err != nil {
			return fmt.Errorf("get old memory: %w", err)
		}
		oldSalience, _ := strconv.ParseFloat(salienceStr, 64)

		// Inherit salience from old memory.
		if newMem.Salience == 0 {
			newMem.Salience = oldSalience
		}

		s.prepareMemory(newMem)

		if err := pgInsertMemoryTx(ctx, tx, newMem, withVector); err != nil {
			return err
		}
		if err := pgLinkEntitiesTx(ctx, tx, newMem); err != nil {
			return err
		}

		// Insert lineage.
		_, err = tx.Exec(ctx,
			`INSERT INTO graph_memory_lineage (new_memory_id, old_memory_id, relation_type, created_at)
			 VALUES ($1, $2, 'SUPERSEDES', NOW())`,
			newMem.ID, oldMemoryID,
		)
		if err != nil {
			return fmt.Errorf("insert lineage: %w", err)
		}

		return nil
	})
	if err != nil {
		return nil, err
	}
	return newMem, nil
}

func (s *GraphMemoryStore) Consolidate(ctx context.Context, memoryIDs []string, consolidated *memory.Memory) (*memory.Memory, error) {
	ctx, span := s.tracer.StartSpan(ctx, "pg.graph_memory.consolidate")
	defer s.tracer.EndSpan(span)

	if consolidated.MemoryType == "" {
		consolidated.MemoryType = memory.MemoryTypeConsolidation
	}

	uniqueIDs := pgDedupeStrings(memoryIDs)
	if len(uniqueIDs) == 0 {
		return nil, fmt.Errorf("consolidate: no source memories")
	}

	withVector := s.vectorColumnPresent(ctx)
	err := execInTx(ctx, s.pool, func(ctx context.Context, tx pgx.Tx) error {
		userID := UserIDFromContext(ctx)

		// Every source must be one of the caller's memories; otherwise
		// nothing is written.
		var owned int
		var maxSalienceStr string
		if err := tx.QueryRow(ctx,
			`SELECT COUNT(*), COALESCE(MAX(salience), 0.5)::text FROM graph_memories
			 WHERE id = ANY($1) AND user_id = $2 AND deleted_at IS NULL`,
			uniqueIDs, userID,
		).Scan(&owned, &maxSalienceStr); err != nil {
			return fmt.Errorf("check source memories: %w", err)
		}
		if owned != len(uniqueIDs) {
			return fmt.Errorf("consolidate: %d of %d source memories: %w",
				len(uniqueIDs)-owned, len(uniqueIDs), memory.ErrNotFound)
		}

		// Inherit max salience from sources.
		if consolidated.Salience == 0 {
			maxSalience, _ := strconv.ParseFloat(maxSalienceStr, 64)
			consolidated.Salience = maxSalience
		}

		s.prepareMemory(consolidated)

		if err := pgInsertMemoryTx(ctx, tx, consolidated, withVector); err != nil {
			return err
		}
		if err := pgLinkEntitiesTx(ctx, tx, consolidated); err != nil {
			return err
		}

		// Insert lineage for each source and decay source salience.
		for _, oldID := range uniqueIDs {
			_, err := tx.Exec(ctx,
				`INSERT INTO graph_memory_lineage (new_memory_id, old_memory_id, relation_type, created_at)
				 VALUES ($1, $2, 'CONSOLIDATES', NOW())`,
				consolidated.ID, oldID,
			)
			if err != nil {
				return fmt.Errorf("insert lineage for %s: %w", oldID, err)
			}

			_, err = tx.Exec(ctx,
				`UPDATE graph_memories SET salience = salience * $1 WHERE id = $2 AND user_id = $3`,
				s.salConf.ConsolidationDecay, oldID, userID,
			)
			if err != nil {
				return fmt.Errorf("decay salience for %s: %w", oldID, err)
			}
		}

		return nil
	})
	if err != nil {
		return nil, err
	}
	return consolidated, nil
}

func (s *GraphMemoryStore) GetLineage(ctx context.Context, memoryID string) ([]*memory.MemoryLineage, error) {
	ctx, span := s.tracer.StartSpan(ctx, "pg.graph_memory.get_lineage")
	defer s.tracer.EndSpan(span)

	var lineages []*memory.MemoryLineage
	err := execInTx(ctx, s.pool, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx,
			`SELECT new_memory_id, old_memory_id, relation_type, created_at
			 FROM graph_memory_lineage
			 WHERE (new_memory_id = $1 OR old_memory_id = $1)
			   AND new_memory_id IN (SELECT id FROM graph_memories WHERE user_id = $2)
			   AND old_memory_id IN (SELECT id FROM graph_memories WHERE user_id = $2)
			 ORDER BY created_at`,
			memoryID, UserIDFromContext(ctx),
		)
		if err != nil {
			return fmt.Errorf("get lineage: %w", err)
		}
		defer rows.Close() //nolint:errcheck

		for rows.Next() {
			var l memory.MemoryLineage
			if err := rows.Scan(&l.NewMemoryID, &l.OldMemoryID, &l.RelationType, &l.CreatedAt); err != nil {
				return fmt.Errorf("scan lineage: %w", err)
			}
			lineages = append(lineages, &l)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return lineages, nil
}

func (s *GraphMemoryStore) TouchMemories(ctx context.Context, memoryIDs []string) error {
	if len(memoryIDs) == 0 {
		return nil
	}

	return execInTx(ctx, s.pool, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx,
			`UPDATE graph_memories SET accessed_at = NOW(), access_count = access_count + 1
			 WHERE id = ANY($1) AND user_id = $2`,
			memoryIDs, UserIDFromContext(ctx),
		)
		return err
	})
}

// AdjustSalience applies a bounded delta to one memory's salience, clamped
// to [0.05, 1.0]. Optional store capability (discovered by type assertion in
// pkg/agent): outcome credit for injected lessons — a lesson repeatedly
// injected into conversations that then fail sinks below the lesson lane's
// recall floor; one that precedes recoveries drifts up. Deliberately not on
// the GraphMemoryStore interface so other implementations build unchanged.
//
// The clamp uses LEAST/GREATEST, not SQLite's MIN/MAX: those are aggregates
// in postgres, so the sqlite statement would not port.
func (s *GraphMemoryStore) AdjustSalience(ctx context.Context, memoryID string, delta float64) error {
	ctx, span := s.tracer.StartSpan(ctx, "pg.graph_memory.adjust_salience")
	defer s.tracer.EndSpan(span)

	return execInTx(ctx, s.pool, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx,
			`UPDATE graph_memories SET salience = LEAST(1.0, GREATEST(0.05, salience + $1))
			 WHERE id = $2 AND user_id = $3`,
			delta, memoryID, UserIDFromContext(ctx),
		)
		return err
	})
}

// ErrSweepNeedsRLSBypass is returned by the cross-tenant maintenance sweep
// (DecayIdle, EvictStaleMemories) when the connected role is
// subject to row-level security. graph_memories has FORCE ROW LEVEL SECURITY, so
// without app.current_user_id the policy matches no rows: the UPDATE would
// succeed, change nothing, and report success.
var ErrSweepNeedsRLSBypass = errors.New(
	"graph-memory sweep needs a database role with SUPERUSER or BYPASSRLS; " +
		"the connected role is subject to row-level security and the sweep would change no rows")

// requireRLSBypass fails with ErrSweepNeedsRLSBypass unless the transaction's
// role bypasses row-level security (the same privilege AdminStore relies on).
func requireRLSBypass(ctx context.Context, tx pgx.Tx) error {
	var bypass bool
	if err := tx.QueryRow(ctx,
		`SELECT rolsuper OR rolbypassrls FROM pg_roles WHERE rolname = current_user`,
	).Scan(&bypass); err != nil {
		return fmt.Errorf("check RLS bypass privilege: %w", err)
	}
	if !bypass {
		return ErrSweepNeedsRLSBypass
	}
	return nil
}

// CheckSweepPrivilege reports whether the connected role can run the
// cross-tenant eviction sweep, returning ErrSweepNeedsRLSBypass when it cannot.
// The server calls it once at startup so a misconfigured role produces one clear
// message and no sweep, rather than a silent no-op or an error on every tick.
func (s *GraphMemoryStore) CheckSweepPrivilege(ctx context.Context) error {
	return execInTxNoRLS(ctx, s.pool, func(ctx context.Context, tx pgx.Tx) error {
		return requireRLSBypass(ctx, tx)
	})
}

func (s *GraphMemoryStore) DecayAll(ctx context.Context, agentID string, decayFactor float64) error {
	ctx, span := s.tracer.StartSpan(ctx, "pg.graph_memory.decay_all")
	defer s.tracer.EndSpan(span)

	return execInTx(ctx, s.pool, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx,
			`UPDATE graph_memories SET salience = GREATEST(0.0, salience * $1)
			 WHERE agent_id = $2 AND user_id = $3 AND salience > 0.01`,
			decayFactor, agentID, UserIDFromContext(ctx),
		)
		return err
	})
}

// DecayIdle multiplies the salience of every user's memories that have been
// idle (not recalled; created_at when never recalled) for at least idleFor by
// decayFactor. Rows recalled within the window are untouched, so a lesson that
// keeps being used keeps its salience and only unused rows fade toward the
// eviction floor. Cross-tenant maintenance for the background sweep: needs a
// role that bypasses row-level security, otherwise returns ErrSweepNeedsRLSBypass.
func (s *GraphMemoryStore) DecayIdle(ctx context.Context, idleFor time.Duration, decayFactor float64) error {
	ctx, span := s.tracer.StartSpan(ctx, "pg.graph_memory.decay_idle")
	defer s.tracer.EndSpan(span)

	return execInTxNoRLS(ctx, s.pool, func(ctx context.Context, tx pgx.Tx) error {
		if err := requireRLSBypass(ctx, tx); err != nil {
			return err
		}
		_, err := tx.Exec(ctx,
			`UPDATE graph_memories SET salience = GREATEST(0.0, salience * $1)
			 WHERE salience > 0.01
			   AND COALESCE(accessed_at, created_at) < NOW() - $2::interval`,
			decayFactor, fmt.Sprintf("%d seconds", int64(idleFor.Seconds())),
		)
		return err
	})
}

// EvictStaleMemories soft-evicts (sets expires_at = NOW) memories that are
// below the salience floor, idle, old enough, and rarely reused; it then
// enforces an optional per-agent row cap. It mirrors Forget's soft-delete
// semantics: evicted rows are excluded from recall but stay on disk until a
// later purge. Returns the number of rows newly evicted.
//
// This is a cross-tenant admin maintenance operation run by the background
// sweep without a user in context. It needs a role that bypasses row-level
// security (SUPERUSER or BYPASSRLS, as AdminStore does); under any other role it
// returns ErrSweepNeedsRLSBypass instead of reporting success on zero rows.
func (s *GraphMemoryStore) EvictStaleMemories(ctx context.Context, opts memory.EvictionOptions) (int, error) {
	ctx, span := s.tracer.StartSpan(ctx, "pg.graph_memory.evict_stale")
	defer s.tracer.EndSpan(span)

	ageInterval := fmt.Sprintf("%d seconds", int64(opts.MinAge.Seconds()))
	idleInterval := fmt.Sprintf("%d seconds", int64(opts.MaxIdle.Seconds()))
	ageSecs := int64(opts.MinAge.Seconds())
	idleSecs := int64(opts.MaxIdle.Seconds())

	total := 0
	err := execInTxNoRLS(ctx, s.pool, func(ctx context.Context, tx pgx.Tx) error {
		if err := requireRLSBypass(ctx, tx); err != nil {
			return err
		}

		// Phase 1: conjunctive predicate eviction. MinAge/MaxIdle <= 0 disable
		// their respective guards via the leading "secs <= 0 OR" short-circuit.
		tag, err := tx.Exec(ctx,
			`UPDATE graph_memories
			 SET expires_at = NOW()
			 WHERE ($1 = '' OR agent_id = $1)
			   AND deleted_at IS NULL
			   AND (expires_at IS NULL OR expires_at > NOW())
			   AND salience < $2
			   AND access_count <= $3
			   AND ($6 <= 0 OR created_at < NOW() - $4::interval)
			   AND ($7 <= 0 OR accessed_at IS NULL OR accessed_at < NOW() - $5::interval)`,
			opts.AgentID, opts.MinSalience, opts.MaxAccessCount, ageInterval, idleInterval, ageSecs, idleSecs,
		)
		if err != nil {
			return fmt.Errorf("evict stale (predicate): %w", err)
		}
		total += int(tag.RowsAffected())

		// Phase 2: per-agent row cap (LRU overflow guard). Keep the top MaxRows
		// live rows per agent ranked by salience then recency; evict the rest.
		if opts.MaxRows > 0 {
			tag, err := tx.Exec(ctx,
				`WITH ranked AS (
				   SELECT id, ROW_NUMBER() OVER (
				     PARTITION BY agent_id
				     ORDER BY salience DESC, accessed_at DESC NULLS LAST, created_at DESC
				   ) AS rn
				   FROM graph_memories
				   WHERE ($1 = '' OR agent_id = $1)
				     AND deleted_at IS NULL
				     AND (expires_at IS NULL OR expires_at > NOW())
				 )
				 UPDATE graph_memories m
				 SET expires_at = NOW()
				 FROM ranked
				 WHERE m.id = ranked.id AND ranked.rn > $2`,
				opts.AgentID, opts.MaxRows,
			)
			if err != nil {
				return fmt.Errorf("evict stale (cap): %w", err)
			}
			total += int(tag.RowsAffected())
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return total, nil
}

// =============================================================================
// Composite Query
// =============================================================================

func (s *GraphMemoryStore) ContextFor(ctx context.Context, opts memory.ContextForOpts) (*memory.EntityRecall, error) {
	ctx, span := s.tracer.StartSpan(ctx, "pg.graph_memory.context_for")
	defer s.tracer.EndSpan(span)

	budget := memory.DefaultBudgetConfig(opts.MaxTokens)

	// Phase 1: Entity profile.
	entity, err := s.GetEntity(ctx, opts.AgentID, opts.EntityName)
	if err != nil {
		// Entity not found -- return empty recall instead of crashing.
		return &memory.EntityRecall{}, nil
	}

	result := &memory.EntityRecall{Entity: entity}
	tokensUsed := budget.EntityProfileBudget // Reserve for profile.

	// Phase 2: Graph neighborhood (1-hop).
	edgesOut, err := s.ListEdgesFrom(ctx, entity.ID)
	if err != nil {
		span.RecordError(fmt.Errorf("list edges from %s: %w", entity.ID, err))
	} else {
		result.EdgesOut = edgesOut
	}
	edgesIn, err := s.ListEdgesTo(ctx, entity.ID)
	if err != nil {
		span.RecordError(fmt.Errorf("list edges to %s: %w", entity.ID, err))
	} else {
		result.EdgesIn = edgesIn
	}
	tokensUsed += budget.GraphBudget // Reserve for graph.

	// Phase 2b: Resolve entity names for edge endpoints.
	result.EntityNames = s.resolveEntityNames(ctx, result.EdgesOut, result.EdgesIn)

	// Phase 3: Memories within remaining budget.
	remainingBudget := budget.MaxTokens - tokensUsed
	if remainingBudget <= 0 {
		result.TotalTokensUsed = tokensUsed
		return result, nil
	}

	// Collect neighbor entity IDs for scoped memory search.
	entityIDs := []string{entity.ID}
	for _, e := range edgesOut {
		entityIDs = append(entityIDs, e.TargetID)
	}
	for _, e := range edgesIn {
		entityIDs = append(entityIDs, e.SourceID)
	}

	memories, err := s.Recall(ctx, memory.RecallOpts{
		AgentID:   opts.AgentID,
		Query:     opts.Topic,
		EntityIDs: entityIDs,
		Limit:     50,
	})
	if err != nil {
		span.RecordError(fmt.Errorf("recall memories for %s: %w", opts.EntityName, err))
		return result, nil // Partial result without memories.
	}

	result.TotalCandidates = len(memories)

	// Convert to scored and allocate budget.
	scored := make([]memory.ScoredMemory, len(memories))
	for i, m := range memories {
		scored[i] = memory.ScoredMemory{
			Memory:           m,
			ComputedSalience: m.Salience,
			CombinedScore:    m.Salience,
		}
	}

	packed, memTokens := memory.AllocateMemoryBudget(scored, remainingBudget)
	result.Memories = packed
	result.TotalTokensUsed = tokensUsed + memTokens

	return result, nil
}

// resolveEntityNames batch-queries entity names for all IDs referenced in edges.
// Returns a map of entity ID -> entity name for use in EntityRecall.Format().
func (s *GraphMemoryStore) resolveEntityNames(ctx context.Context, edgesOut, edgesIn []*memory.Edge) map[string]string {
	ids := make(map[string]bool)
	for _, e := range edgesOut {
		ids[e.TargetID] = true
	}
	for _, e := range edgesIn {
		ids[e.SourceID] = true
	}
	if len(ids) == 0 {
		return nil
	}

	idList := make([]string, 0, len(ids))
	for id := range ids {
		idList = append(idList, id)
	}

	names := make(map[string]string, len(ids))
	err := execInTx(ctx, s.pool, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx,
			`SELECT id, name FROM graph_entities WHERE id = ANY($1) AND user_id = $2`,
			idList, UserIDFromContext(ctx))
		if err != nil {
			return err
		}
		defer rows.Close() //nolint:errcheck

		for rows.Next() {
			var id, name string
			if err := rows.Scan(&id, &name); err != nil {
				continue
			}
			names[id] = name
		}
		return rows.Err()
	})
	if err != nil {
		return nil
	}
	return names
}

// =============================================================================
// Stats
// =============================================================================

func (s *GraphMemoryStore) GetStats(ctx context.Context, agentID string) (*memory.GraphStats, error) {
	ctx, span := s.tracer.StartSpan(ctx, "pg.graph_memory.get_stats")
	defer s.tracer.EndSpan(span)

	stats := &memory.GraphStats{MemoriesByType: make(map[string]int)}

	err := execInTx(ctx, s.pool, func(ctx context.Context, tx pgx.Tx) error {
		userID := UserIDFromContext(ctx)
		if err := tx.QueryRow(ctx,
			`SELECT COUNT(*) FROM graph_entities WHERE agent_id = $1 AND user_id = $2 AND deleted_at IS NULL`, agentID, userID,
		).Scan(&stats.EntityCount); err != nil {
			return fmt.Errorf("count entities: %w", err)
		}

		if err := tx.QueryRow(ctx,
			`SELECT COUNT(*) FROM graph_edges WHERE agent_id = $1 AND user_id = $2 AND deleted_at IS NULL`, agentID, userID,
		).Scan(&stats.EdgeCount); err != nil {
			return fmt.Errorf("count edges: %w", err)
		}

		if err := tx.QueryRow(ctx,
			`SELECT COUNT(*) FROM graph_memories WHERE agent_id = $1 AND user_id = $2 AND deleted_at IS NULL`, agentID, userID,
		).Scan(&stats.MemoryCount); err != nil {
			return fmt.Errorf("count memories: %w", err)
		}

		if err := tx.QueryRow(ctx,
			`SELECT COUNT(*) FROM graph_memories WHERE agent_id = $1 AND user_id = $2 AND deleted_at IS NULL AND (expires_at IS NULL OR expires_at > NOW())`,
			agentID, userID,
		).Scan(&stats.ActiveMemoryCount); err != nil {
			return fmt.Errorf("count active memories: %w", err)
		}

		if err := tx.QueryRow(ctx,
			`SELECT COALESCE(SUM(token_count), 0) FROM graph_memories WHERE agent_id = $1 AND user_id = $2 AND deleted_at IS NULL`, agentID, userID,
		).Scan(&stats.TotalMemoryTokens); err != nil {
			return fmt.Errorf("sum memory tokens: %w", err)
		}

		rows, err := tx.Query(ctx,
			`SELECT memory_type, COUNT(*) FROM graph_memories WHERE agent_id = $1 AND user_id = $2 AND deleted_at IS NULL GROUP BY memory_type`, agentID, userID,
		)
		if err != nil {
			return fmt.Errorf("group memories by type: %w", err)
		}
		defer rows.Close() //nolint:errcheck
		for rows.Next() {
			var mtype string
			var count int
			if err := rows.Scan(&mtype, &count); err != nil {
				return fmt.Errorf("scan memory type count: %w", err)
			}
			stats.MemoriesByType[mtype] = count
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return stats, nil
}

// pgRequireOwnedEntitiesTx returns memory.ErrNotFound (wrapped) unless every
// entity ID exists and belongs to userID. Foreign-key checks bypass RLS, so
// this is what keeps an edge from pointing at another user's entity.
func pgRequireOwnedEntitiesTx(ctx context.Context, tx pgx.Tx, userID string, entityIDs ...string) error {
	unique := pgDedupeStrings(entityIDs)
	if len(unique) == 0 {
		return nil
	}
	var n int
	if err := tx.QueryRow(ctx,
		`SELECT COUNT(*) FROM graph_entities WHERE id = ANY($1) AND user_id = $2 AND deleted_at IS NULL`,
		unique, userID,
	).Scan(&n); err != nil {
		return fmt.Errorf("check entity ownership: %w", err)
	}
	if n != len(unique) {
		return fmt.Errorf("%d of %d entities: %w", len(unique)-n, len(unique), memory.ErrNotFound)
	}
	return nil
}

// pgDedupeStrings returns the distinct values of in, preserving first-seen order.
func pgDedupeStrings(in []string) []string {
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, v := range in {
		if _, ok := seen[v]; ok {
			continue
		}
		seen[v] = struct{}{}
		out = append(out, v)
	}
	return out
}

// Close is a no-op; the pool is managed by the Backend.
func (s *GraphMemoryStore) Close() error {
	return nil
}

// =============================================================================
// Transaction Helpers
// =============================================================================

// prepareMemory initializes a memory's ID, timestamps, and token counts.
func (s *GraphMemoryStore) prepareMemory(mem *memory.Memory) {
	if mem.ID == "" {
		mem.ID = uuid.New().String()
	}
	mem.CreatedAt = time.Now().UTC()
	if s.tc != nil {
		mem.TokenCount = s.tc.CountTokens(mem.Content)
		if mem.Summary != "" {
			mem.SummaryTokenCount = s.tc.CountTokens(mem.Summary)
		}
	}
	if mem.Salience == 0 {
		mem.Salience = memory.DefaultSalience
	}
}

// jsonbOrDefault returns s when it holds a non-blank value, else def. JSONB
// columns reject an empty string ("") with SQLSTATE 22P02, so any caller that
// may pass an unset PropertiesJSON (e.g. an entity auto-created by a relate, or
// a memory stored without explicit properties) must default it to a valid JSON
// literal. SQLite is lenient about this, which is why it only surfaced on
// Postgres/Supabase.
func jsonbOrDefault(s, def string) string {
	if strings.TrimSpace(s) == "" {
		return def
	}
	return s
}

// pgVectorLiteral renders an embedding as a pgvector text literal ("[0.1,0.2]")
// suitable for casting via $n::vector, or nil when the memory has no embedding
// (mapped to SQL NULL). Kept dimension-agnostic: the embedding column has no
// fixed dimension, and VectorRecall filters by embedding_model so every stored
// vector in a query shares the query vector's dimension.
func pgVectorLiteral(emb []float32) *string {
	if len(emb) == 0 {
		return nil
	}
	var b strings.Builder
	b.Grow(len(emb) * 8)
	b.WriteByte('[')
	for i, v := range emb {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(strconv.FormatFloat(float64(v), 'f', -1, 32))
	}
	b.WriteByte(']')
	s := b.String()
	return &s
}

// pgInsertMemoryTx inserts a memory row within an existing pgx transaction.
// withVector must be true only when graph_memories.embedding exists; otherwise
// the embedding is dropped and the row is stored without it (keyword recall
// still works).
func pgInsertMemoryTx(ctx context.Context, tx pgx.Tx, mem *memory.Memory, withVector bool) error {
	tagsJSON, err := json.Marshal(mem.Tags)
	if err != nil {
		tagsJSON = []byte("[]")
	}

	userID := UserIDFromContext(ctx)

	if !withVector {
		_, err = tx.Exec(ctx,
			`INSERT INTO graph_memories
			 (id, agent_id, content, summary, memory_type, source, source_id, owner, memory_agent_id,
			  tags, salience, token_count, summary_token_count, access_count, properties_json,
			  user_id, created_at, accessed_at, expires_at)
			 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, 0, $14, $15, $16, NULL, $17)`,
			mem.ID, mem.AgentID, mem.Content, mem.Summary, mem.MemoryType,
			mem.Source, mem.SourceID, mem.Owner, mem.MemoryAgentID,
			string(tagsJSON), mem.Salience, mem.TokenCount, mem.SummaryTokenCount,
			jsonbOrDefault(mem.PropertiesJSON, "{}"), userID, mem.CreatedAt, mem.ExpiresAt,
		)
		if err != nil {
			return fmt.Errorf("insert memory: %w", err)
		}
		return nil
	}

	embLiteral := pgVectorLiteral(mem.Embedding)
	var embModel *string
	if embLiteral != nil && mem.EmbeddingModel != "" {
		m := mem.EmbeddingModel
		embModel = &m
	}

	_, err = tx.Exec(ctx,
		`INSERT INTO graph_memories
		 (id, agent_id, content, summary, memory_type, source, source_id, owner, memory_agent_id,
		  tags, salience, token_count, summary_token_count, access_count, properties_json,
		  user_id, created_at, accessed_at, expires_at, embedding, embedding_model)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, 0, $14, $15, $16, NULL, $17, $18::vector, $19)`,
		mem.ID, mem.AgentID, mem.Content, mem.Summary, mem.MemoryType,
		mem.Source, mem.SourceID, mem.Owner, mem.MemoryAgentID,
		string(tagsJSON), mem.Salience, mem.TokenCount, mem.SummaryTokenCount,
		jsonbOrDefault(mem.PropertiesJSON, "{}"), userID, mem.CreatedAt, mem.ExpiresAt,
		embLiteral, embModel,
	)
	if err != nil {
		return fmt.Errorf("insert memory: %w", err)
	}
	return nil
}

// pgLinkEntitiesTx links entity IDs to a memory via the junction table within a pgx transaction.
// If mem.EntityRoles is populated, it takes precedence (includes per-entity roles).
// Otherwise falls back to mem.EntityIDs with default RoleAbout.
func pgLinkEntitiesTx(ctx context.Context, tx pgx.Tx, mem *memory.Memory) error {
	link := func(ref, role string) error {
		// Resolve the referenced entity (by id or name) to a real graph_entities.id,
		// creating a minimal node only if it doesn't exist, then link to that id.
		rid, err := resolveOrCreateEntityTx(ctx, tx, ref, mem.AgentID, mem.Owner)
		if err != nil {
			return fmt.Errorf("resolve entity %s: %w", ref, err)
		}
		if _, err := tx.Exec(ctx,
			`INSERT INTO graph_memory_entities (memory_id, entity_id, role) VALUES ($1, $2, $3)
			 ON CONFLICT (memory_id, entity_id, role) DO NOTHING`,
			mem.ID, rid, role,
		); err != nil {
			return fmt.Errorf("link entity %s: %w", ref, err)
		}
		return nil
	}

	if len(mem.EntityRoles) > 0 {
		for _, er := range mem.EntityRoles {
			role := er.Role
			if role == "" {
				role = memory.RoleAbout
			}
			if err := link(er.ID, role); err != nil {
				return err
			}
		}
		return nil
	}
	// Fallback: EntityIDs without explicit roles -> default to RoleAbout.
	for _, eid := range mem.EntityIDs {
		if err := link(eid, memory.RoleAbout); err != nil {
			return err
		}
	}
	return nil
}

// resolveOrCreateEntityTx returns the graph_entities.id to link a memory to. It
// matches an existing entity by id OR by (agent_id, name) — so an agent can
// reference an entity by a slug that was originally stored under a different id —
// and only creates a minimal node when neither exists. Fixes both the FK
// violation (SQLSTATE 23503, entity missing) and the (agent_id, name)
// duplicate-key collision a blind insert hit when the entity already existed
// under another id.
func resolveOrCreateEntityTx(ctx context.Context, tx pgx.Tx, ref, agentID, owner string) (string, error) {
	if ref == "" {
		return "", fmt.Errorf("empty entity reference")
	}
	userID := UserIDFromContext(ctx)
	var id string
	err := tx.QueryRow(ctx,
		`SELECT id FROM graph_entities
		 WHERE agent_id = $1 AND user_id = $3 AND (id = $2 OR name = $2) AND deleted_at IS NULL
		 LIMIT 1`,
		agentID, ref, userID,
	).Scan(&id)
	if err == nil {
		return id, nil // already exists (matched by id or name)
	}
	if err != pgx.ErrNoRows {
		return "", err
	}
	// Neither id nor name exists for the caller: create a minimal node with
	// name = ref, preferring id = ref so later references by id resolve.
	//
	// ON CONFLICT DO NOTHING (no target) absorbs both unique constraints:
	//   - (agent_id, user_id, name): a concurrent writer created the same
	//     entity between the SELECT above and here;
	//   - id: ref is already the id of another user's entity. RLS hides that
	//     row, so it cannot be checked for up front.
	// When nothing is inserted, re-read by name (the concurrent-writer case);
	// if that finds nothing, the id belongs to someone else, so insert under a
	// fresh id instead of colliding with, or attaching to, their node.
	err = tx.QueryRow(ctx,
		`INSERT INTO graph_entities (id, agent_id, name, entity_type, properties_json, owner, user_id, created_at, updated_at)
		 VALUES ($1, $2, $1, 'concept', '{}', NULLIF($3, ''), $4, NOW(), NOW())
		 ON CONFLICT DO NOTHING
		 RETURNING id`,
		ref, agentID, owner, userID,
	).Scan(&id)
	if err == nil {
		return id, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return "", err
	}
	err = tx.QueryRow(ctx,
		`SELECT id FROM graph_entities
		 WHERE agent_id = $1 AND user_id = $2 AND name = $3 AND deleted_at IS NULL`,
		agentID, userID, ref,
	).Scan(&id)
	if err == nil {
		return id, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return "", err
	}
	if err := tx.QueryRow(ctx,
		`INSERT INTO graph_entities (id, agent_id, name, entity_type, properties_json, owner, user_id, created_at, updated_at)
		 VALUES ($1, $2, $5, 'concept', '{}', NULLIF($3, ''), $4, NOW(), NOW())
		 ON CONFLICT (agent_id, user_id, name) DO UPDATE SET updated_at = NOW()
		 RETURNING id`,
		uuid.New().String(), agentID, owner, userID, ref,
	).Scan(&id); err != nil {
		return "", err
	}
	return id, nil
}

// =============================================================================
// Scan Helpers
// =============================================================================

func pgScanEntity(row pgx.Row) (*memory.Entity, error) {
	var e memory.Entity
	err := row.Scan(&e.ID, &e.AgentID, &e.Name, &e.EntityType, &e.PropertiesJSON, &e.Owner, &e.CreatedAt, &e.UpdatedAt)
	if err != nil {
		return nil, err
	}
	return &e, nil
}

func pgScanEntityFromRows(rows pgx.Rows) (*memory.Entity, error) {
	var e memory.Entity
	err := rows.Scan(&e.ID, &e.AgentID, &e.Name, &e.EntityType, &e.PropertiesJSON, &e.Owner, &e.CreatedAt, &e.UpdatedAt)
	if err != nil {
		return nil, err
	}
	return &e, nil
}

func pgScanEdgeFromRows(rows pgx.Rows) (*memory.Edge, error) {
	var e memory.Edge
	err := rows.Scan(&e.ID, &e.AgentID, &e.SourceID, &e.TargetID, &e.Relation, &e.PropertiesJSON, &e.CreatedAt, &e.UpdatedAt)
	if err != nil {
		return nil, err
	}
	return &e, nil
}

func pgScanMemory(row pgx.Row) (*memory.Memory, error) {
	var m memory.Memory
	var tagsJSON []byte
	var salienceStr string
	var accessedAt, expiresAt *time.Time

	err := row.Scan(&m.ID, &m.AgentID, &m.Content, &m.Summary, &m.MemoryType,
		&m.Source, &m.SourceID, &m.Owner, &m.MemoryAgentID,
		&tagsJSON, &salienceStr, &m.TokenCount, &m.SummaryTokenCount,
		&m.AccessCount, &m.PropertiesJSON, &m.CreatedAt, &accessedAt, &expiresAt,
	)
	if err != nil {
		return nil, err
	}

	m.Salience, _ = strconv.ParseFloat(salienceStr, 64)
	if len(tagsJSON) > 0 {
		_ = json.Unmarshal(tagsJSON, &m.Tags)
	}
	m.AccessedAt = accessedAt
	m.ExpiresAt = expiresAt

	return &m, nil
}

func pgScanMemoryFromRows(rows pgx.Rows) (*memory.Memory, error) {
	var m memory.Memory
	var tagsJSON []byte
	var salienceStr string
	var accessedAt, expiresAt *time.Time

	err := rows.Scan(&m.ID, &m.AgentID, &m.Content, &m.Summary, &m.MemoryType,
		&m.Source, &m.SourceID, &m.Owner, &m.MemoryAgentID,
		&tagsJSON, &salienceStr, &m.TokenCount, &m.SummaryTokenCount,
		&m.AccessCount, &m.PropertiesJSON, &m.CreatedAt, &accessedAt, &expiresAt,
	)
	if err != nil {
		return nil, err
	}

	m.Salience, _ = strconv.ParseFloat(salienceStr, 64)
	if len(tagsJSON) > 0 {
		_ = json.Unmarshal(tagsJSON, &m.Tags)
	}
	m.AccessedAt = accessedAt
	m.ExpiresAt = expiresAt

	return &m, nil
}

// VectorRecall returns memories ordered by cosine similarity to the query
// embedding, using pgvector's cosine-distance operator (<=>). It mirrors the
// SQLite brute-force path: candidates are scoped to the agent and the exact
// embedding model, exclude expired/superseded/soft-deleted rows, and are
// filtered by the similarity threshold. Because every candidate shares the
// query vector's model, the stored and query dimensions always match.
func (s *GraphMemoryStore) VectorRecall(ctx context.Context, opts memory.VectorRecallOpts) ([]*memory.Memory, error) {
	ctx, span := s.tracer.StartSpan(ctx, "pg.graph_memory.vector_recall")
	defer s.tracer.EndSpan(span)

	if len(opts.Embedding) == 0 || opts.Model == "" {
		return nil, nil
	}
	// Without pgvector there is no embedding column; callers fall back to
	// keyword recall on an empty result.
	if !s.vectorColumnPresent(ctx) {
		return nil, nil
	}
	if opts.Limit <= 0 {
		opts.Limit = 20
	}

	queryVec := pgVectorLiteral(opts.Embedding)
	// pgvector cosine distance is in [0, 2] where 0 == identical direction, so
	// cosine similarity = 1 - distance. Convert the similarity threshold into a
	// maximum allowed distance.
	maxDistance := 1.0 - float64(opts.Threshold)

	var memories []*memory.Memory
	err := execInTx(ctx, s.pool, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx,
			`SELECT m.id, m.agent_id, m.content, COALESCE(m.summary, ''), m.memory_type,
			        COALESCE(m.source, ''), COALESCE(m.source_id, ''), COALESCE(m.owner, ''),
			        COALESCE(m.memory_agent_id, ''), m.tags, m.salience,
			        m.token_count, m.summary_token_count, m.access_count,
			        COALESCE(m.properties_json::text, '{}'),
			        m.created_at, m.accessed_at, m.expires_at
			 FROM graph_memories m
			 WHERE m.agent_id = $1
			   AND m.embedding_model = $2
			   AND m.embedding IS NOT NULL
			   AND (m.expires_at IS NULL OR m.expires_at > NOW())
			   AND m.deleted_at IS NULL
			   AND ($6 = '' OR m.memory_type = $6)
			   AND ($7 = '' OR COALESCE(m.owner, '') = $7)
			   AND (NOT $8 OR COALESCE(m.owner, '') = '')
			   AND m.id NOT IN (SELECT old_memory_id FROM graph_memory_lineage WHERE relation_type = 'SUPERSEDES')
			   AND (m.embedding <=> $3::vector) <= $4
			 ORDER BY m.embedding <=> $3::vector ASC
			 LIMIT $5`,
			opts.AgentID, opts.Model, queryVec, maxDistance, opts.Limit, opts.MemoryType, opts.Owner, opts.SharedOnly,
		)
		if err != nil {
			return fmt.Errorf("vector recall query: %w", err)
		}
		defer rows.Close() //nolint:errcheck

		for rows.Next() {
			mem, err := pgScanMemoryFromRows(rows)
			if err != nil {
				return err
			}
			memories = append(memories, mem)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}

	// Touch accessed memories (best-effort).
	if len(memories) > 0 {
		ids := make([]string, len(memories))
		for i, m := range memories {
			ids[i] = m.ID
		}
		_ = s.TouchMemories(ctx, ids)
	}

	return memories, nil
}

func pgLoadMemoryEntityIDs(ctx context.Context, tx pgx.Tx, memoryID string) ([]string, error) {
	rows, err := tx.Query(ctx,
		`SELECT entity_id FROM graph_memory_entities WHERE memory_id = $1`, memoryID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close() //nolint:errcheck

	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}
