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
	"database/sql"
	"fmt"
	"github.com/jackc/pgx/v5/stdlib"

	"github.com/jackc/pgx/v5/pgxpool"
	"go.uber.org/zap"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/internal/pgxdriver"
	"github.com/teradata-labs/loom/pkg/agent"
	"github.com/teradata-labs/loom/pkg/artifacts"
	"github.com/teradata-labs/loom/pkg/checkpoint"
	"github.com/teradata-labs/loom/pkg/decision"
	"github.com/teradata-labs/loom/pkg/eventlog"
	"github.com/teradata-labs/loom/pkg/memory"
	"github.com/teradata-labs/loom/pkg/observability"
	"github.com/teradata-labs/loom/pkg/shuttle"
	"github.com/teradata-labs/loom/pkg/task"
)

// Backend implements backend.StorageBackend using PostgreSQL with pgx.
//
// When PostgresStorageConfig.Supabase is enabled, the connection DSN is derived
// from the Supabase project (session-mode pooler, port 5432) in
// internal/pgxdriver.buildDSN.
type Backend struct {
	trajectoryDB      *sql.DB
	pool              *pgxpool.Pool
	sessionStore      *SessionStore
	artifactStore     *ArtifactStore
	humanRequestStore *HumanRequestStore
	taskStore         *TaskStore
	graphMemoryStore  *GraphMemoryStore
	checkpointStore   *CheckpointStore
	// decisionShadowStore persists typed-decision shadow rows (pkg/decision).
	decisionShadowStore *DecisionShadowStore
	eventLogStore       *EventLogStore
	migrator            *Migrator
	tracer              observability.Tracer
	logger              *zap.Logger
}

// NewBackend creates a new PostgreSQL storage backend from proto configuration.
func NewBackend(ctx context.Context, cfg *loomv1.PostgresStorageConfig, tracer observability.Tracer) (*Backend, error) {
	if tracer == nil {
		tracer = observability.NewNoOpTracer()
	}

	ctx, span := tracer.StartSpan(ctx, "postgres_backend.new")
	defer tracer.EndSpan(span)

	// Use the global zap logger; callers who need a custom logger should
	// configure zap.ReplaceGlobals before creating the backend.
	logger := zap.L().Named("postgres")

	// Create connection pool
	pool, err := pgxdriver.NewPool(ctx, cfg, tracer)
	if err != nil {
		span.RecordError(err)
		return nil, fmt.Errorf("failed to create postgres pool: %w", err)
	}

	// Create migrator
	migrator, err := NewMigrator(pool, tracer)
	if err != nil {
		pool.Close()
		span.RecordError(err)
		return nil, fmt.Errorf("failed to create migrator: %w", err)
	}

	tc := agent.GetTokenCounter()

	return &Backend{
		pool:                pool,
		trajectoryDB:        stdlib.OpenDBFromPool(pool),
		sessionStore:        NewSessionStore(pool, tracer, logger.Named("session")),
		artifactStore:       NewArtifactStore(pool, tracer),
		humanRequestStore:   NewHumanRequestStore(pool, tracer),
		taskStore:           NewTaskStore(pool, tracer),
		graphMemoryStore:    NewGraphMemoryStore(pool, tc, tracer),
		checkpointStore:     NewCheckpointStore(pool, tracer),
		decisionShadowStore: NewDecisionShadowStore(pool, tracer),
		eventLogStore:       NewEventLogStore(pool, tracer),
		migrator:            migrator,
		tracer:              tracer,
		logger:              logger,
	}, nil
}

// SessionStorage returns the PostgreSQL session storage implementation.
func (b *Backend) SessionStorage() agent.SessionStorage {
	return b.sessionStore
}

// ArtifactStore returns the PostgreSQL artifact store implementation.
func (b *Backend) ArtifactStore() artifacts.ArtifactStore {
	return b.artifactStore
}

// HumanRequestStore returns the PostgreSQL human request store implementation.
func (b *Backend) HumanRequestStore() shuttle.HumanRequestStore {
	return b.humanRequestStore
}

// TaskStore implements backend.TaskStoreProvider.
func (b *Backend) TaskStore() task.TaskStore {
	return b.taskStore
}

// DecisionShadowStore returns the typed-decision shadow store. Satisfies
// backend.DecisionShadowProvider through the wrapper in pkg/storage/backend.
func (b *Backend) DecisionShadowStore() decision.ShadowStore {
	return b.decisionShadowStore
}

// GraphMemoryStore implements backend.GraphMemoryProvider.
func (b *Backend) GraphMemoryStore() memory.GraphMemoryStore {
	return b.graphMemoryStore
}

// CheckpointStore implements backend.CheckpointStoreProvider.
func (b *Backend) CheckpointStore() checkpoint.CheckpointStore {
	return b.checkpointStore
}

// EventLogStore implements backend.EventLogProvider.
func (b *Backend) EventLogStore() eventlog.EventLogStore {
	return b.eventLogStore
}

// Migrate runs all pending PostgreSQL migrations.
func (b *Backend) Migrate(ctx context.Context) error {
	return b.migrator.MigrateUp(ctx)
}

// Ping verifies the PostgreSQL connection is healthy.
func (b *Backend) Ping(ctx context.Context) error {
	return b.pool.Ping(ctx)
}

// Close closes the PostgreSQL connection pool.
func (b *Backend) Close() error {
	err := b.trajectoryDB.Close()
	b.pool.Close()
	return err
}

// Pool returns the underlying pgxpool.Pool for advanced operations.
func (b *Backend) Pool() *pgxpool.Pool {
	return b.pool
}

// AdminStore creates a new AdminStore using the backend's pool and tracer.
// This provides cross-tenant administrative queries that bypass RLS.
func (b *Backend) AdminStore() *AdminStore {
	return NewAdminStore(b.pool, b.tracer, b.logger.Named("admin"))
}

// RawPendingMigrations returns the list of migrations that have not yet been applied.
// Returns the postgres-internal Migration type. The backend package wraps this
// to satisfy the MigrationInspector interface without introducing an import cycle.
func (b *Backend) RawPendingMigrations(ctx context.Context) ([]Migration, error) {
	return b.migrator.PendingMigrations(ctx)
}

// Migrator returns the migration manager for manual migration operations.
func (b *Backend) Migrator() *Migrator {
	return b.migrator
}

// NOTE: Compile-time interface check is in pkg/storage/backend/factory.go
// to avoid import cycle between backend and postgres packages.

func (b *Backend) TrajectoryStore() eventlog.TrajectoryStore {
	return eventlog.NewSQLTrajectoryStore(b.trajectoryDB, true)
}
