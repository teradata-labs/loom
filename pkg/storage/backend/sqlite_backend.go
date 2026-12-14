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
package backend

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/internal/sqlitedriver"
	"github.com/teradata-labs/loom/pkg/agent"
	"github.com/teradata-labs/loom/pkg/artifacts"
	"github.com/teradata-labs/loom/pkg/checkpoint"
	"github.com/teradata-labs/loom/pkg/decision"
	"github.com/teradata-labs/loom/pkg/eventlog"
	"github.com/teradata-labs/loom/pkg/feed"
	"github.com/teradata-labs/loom/pkg/memory"
	"github.com/teradata-labs/loom/pkg/observability"
	"github.com/teradata-labs/loom/pkg/shuttle"
	"github.com/teradata-labs/loom/pkg/storage"
	"github.com/teradata-labs/loom/pkg/storage/sqlite"
	"github.com/teradata-labs/loom/pkg/task"
	"github.com/teradata-labs/loom/pkg/tracedb"
	"github.com/teradata-labs/loom/pkg/workspace"
)

// SQLiteBackend implements StorageBackend by wrapping existing SQLite stores.
// All stores share the same loom.db file via separate connections with WAL mode.
type SQLiteBackend struct {
	sessionStore      agent.SessionStorage
	artifactStore     artifacts.ArtifactStore
	humanRequestStore shuttle.HumanRequestStore
	graphMemoryStore  memory.GraphMemoryStore
	graphMemDB        *sql.DB // owned connection for graph memory; closed in Close()
	taskStore         task.TaskStore
	taskDB            *sql.DB // owned connection for task store; closed in Close()
	checkpointStore   checkpoint.CheckpointStore
	checkpointDB      *sql.DB // owned connection for checkpoint store; closed in Close()
	// decisionShadowStore persists typed-decision shadow rows (pkg/decision).
	decisionShadowStore decision.ShadowStore
	decisionDB          *sql.DB // owned connection for the shadow store; closed in Close()
	eventLogStore       eventlog.EventLogStore
	eventLogDB          *sql.DB // owned connection for event log store; closed in Close()
	feedStore           feed.Store
	feedDB              *sql.DB                // owned connection for feed store; closed in Close()
	workspaceStore      *sqlite.WorkspaceStore // workspace records, UI state, notes; owns its connection
	traceDBStore        *sqlite.TraceDBStore   // persisted traces; owns its connection
	migrator            *sqlite.Migrator
	migratorDB          *sql.DB // owned connection backing migrator; closed in Close()
	dbPath              string
	tracer              observability.Tracer
}

// NewSQLiteBackend creates a new SQLite-backed storage backend.
// If cfg is nil, uses default paths ($LOOM_DATA_DIR/loom.db).
func NewSQLiteBackend(cfg *loomv1.SQLiteStorageConfig, tracer observability.Tracer) (*SQLiteBackend, error) {
	if tracer == nil {
		tracer = observability.NewNoOpTracer()
	}

	// Determine database path
	dbPath := storage.GetDefaultLoomDBPath()
	if cfg != nil && cfg.Path != "" {
		dbPath = cfg.Path
	}

	// Build encryption config
	dbConfig := agent.DBConfig{
		Path: dbPath,
	}
	if cfg != nil && cfg.Encrypt {
		dbConfig.EncryptDatabase = true
		dbConfig.EncryptionKey = cfg.EncryptionKey
	}

	// Create session store (main store, creates schema)
	sessionStore, err := agent.NewSessionStoreWithConfig(dbConfig, tracer)
	if err != nil {
		return nil, fmt.Errorf("failed to create session store: %w", err)
	}

	// Create artifact store (reuses same DB path)
	artifactStore, err := artifacts.NewSQLiteStore(dbPath, tracer)
	if err != nil {
		return nil, errors.Join(
			fmt.Errorf("failed to create artifact store: %w", err),
			sessionStore.Close(),
		)
	}

	// Create human request store
	humanStore, err := shuttle.NewSQLiteHumanRequestStore(shuttle.SQLiteConfig{
		Path:   dbPath,
		Tracer: tracer,
	})
	if err != nil {
		return nil, errors.Join(
			fmt.Errorf("failed to create human request store: %w", err),
			sessionStore.Close(),
			artifactStore.Close(),
		)
	}

	// Shared DSN: busy_timeout and foreign_keys are per-connection settings,
	// so they must ride in the DSN to reach every pooled connection.
	// sqlitedriver.DSN renders the active driver's parameter syntax
	// (mattn-style under CGO, _pragma-style under modernc).
	dsn := sqlitedriver.DSN(dbPath, sqlitedriver.Options{
		BusyTimeoutMS: 5000,
		WAL:           true,
		ForeignKeys:   true,
	})

	// Create migrator for versioned schema management
	migratorDB, err := sql.Open("sqlite3", dsn)
	if err != nil {
		return nil, errors.Join(
			fmt.Errorf("failed to open DB for migrator: %w", err),
			sessionStore.Close(),
			artifactStore.Close(),
			humanStore.Close(),
		)
	}
	migrator, err := sqlite.NewMigrator(migratorDB, tracer)
	if err != nil {
		return nil, errors.Join(
			fmt.Errorf("failed to create migrator: %w", err),
			migratorDB.Close(),
			sessionStore.Close(),
			artifactStore.Close(),
			humanStore.Close(),
		)
	}

	// Create graph memory store (uses same DB path, separate connection).
	graphMemDB, err := sql.Open("sqlite3", dsn)
	if err != nil {
		return nil, errors.Join(
			fmt.Errorf("failed to open DB for graph memory: %w", err),
			migratorDB.Close(),
			sessionStore.Close(),
			artifactStore.Close(),
			humanStore.Close(),
		)
	}
	tc := agent.GetTokenCounter()
	graphMemoryStore := sqlite.NewGraphMemoryStore(graphMemDB, tc, tracer)

	// Create task store (uses same DB path, separate connection).
	taskDB, err := sql.Open("sqlite3", dsn)
	if err != nil {
		return nil, errors.Join(
			fmt.Errorf("failed to open DB for task store: %w", err),
			graphMemDB.Close(),
			migratorDB.Close(),
			sessionStore.Close(),
			artifactStore.Close(),
			humanStore.Close(),
		)
	}
	taskStore := sqlite.NewTaskStore(taskDB, tracer)

	// Create checkpoint store (uses same DB path, separate connection).
	checkpointDB, err := sql.Open("sqlite3", dsn)
	if err != nil {
		return nil, errors.Join(
			fmt.Errorf("failed to open DB for checkpoint store: %w", err),
			taskDB.Close(),
			graphMemDB.Close(),
			migratorDB.Close(),
			sessionStore.Close(),
			artifactStore.Close(),
			humanStore.Close(),
		)
	}
	checkpointStore := sqlite.NewCheckpointStore(checkpointDB, tracer)

	// Create decision shadow store (same DB path, separate connection).
	decisionDB, err := sql.Open("sqlite3", dsn)
	if err != nil {
		return nil, errors.Join(
			fmt.Errorf("failed to open DB for decision shadow store: %w", err),
			checkpointDB.Close(),
			taskDB.Close(),
			graphMemDB.Close(),
			migratorDB.Close(),
			sessionStore.Close(),
			artifactStore.Close(),
			humanStore.Close(),
		)
	}
	decisionShadowStore := sqlite.NewDecisionShadowStore(decisionDB, tracer)

	// Create event log store (uses same DB path, separate connection).
	eventLogDB, err := sql.Open("sqlite3", dsn)
	if err != nil {
		return nil, errors.Join(
			fmt.Errorf("failed to open DB for event log store: %w", err),
			decisionDB.Close(),
			checkpointDB.Close(),
			taskDB.Close(),
			graphMemDB.Close(),
			migratorDB.Close(),
			sessionStore.Close(),
			artifactStore.Close(),
			humanStore.Close(),
		)
	}
	eventLogStore := sqlite.NewEventLogStore(eventLogDB, tracer)

	// Create feed store (uses same DB path, separate connection).
	feedDB, err := sql.Open("sqlite3", dsn)
	if err != nil {
		return nil, errors.Join(
			fmt.Errorf("failed to open DB for feed store: %w", err),
			eventLogDB.Close(),
			decisionDB.Close(),
			checkpointDB.Close(),
			taskDB.Close(),
			graphMemDB.Close(),
			migratorDB.Close(),
			sessionStore.Close(),
			artifactStore.Close(),
			humanStore.Close(),
		)
	}
	feedStore := sqlite.NewFeedStore(feedDB)

	// Create workspace store (Desktop data and notes; same DB path, separate connection).
	workspaceDB, err := sql.Open("sqlite3", dsn)
	if err != nil {
		return nil, errors.Join(
			fmt.Errorf("failed to open DB for workspace store: %w", err),
			feedDB.Close(),
			eventLogDB.Close(),
			decisionDB.Close(),
			checkpointDB.Close(),
			taskDB.Close(),
			graphMemDB.Close(),
			migratorDB.Close(),
			sessionStore.Close(),
			artifactStore.Close(),
			humanStore.Close(),
		)
	}
	workspaceStore := sqlite.NewWorkspaceStore(workspaceDB, tracer)

	// Create trace store (persisted traces; same DB path, separate connection).
	traceDB, err := sql.Open("sqlite3", dsn)
	if err != nil {
		return nil, errors.Join(
			fmt.Errorf("failed to open DB for trace store: %w", err),
			workspaceStore.Close(),
			feedDB.Close(),
			eventLogDB.Close(),
			decisionDB.Close(),
			checkpointDB.Close(),
			taskDB.Close(),
			graphMemDB.Close(),
			migratorDB.Close(),
			sessionStore.Close(),
			artifactStore.Close(),
			humanStore.Close(),
		)
	}
	traceDBStore := sqlite.NewTraceDBStore(traceDB, tracer)

	return &SQLiteBackend{
		sessionStore:        sessionStore,
		artifactStore:       artifactStore,
		humanRequestStore:   humanStore,
		graphMemoryStore:    graphMemoryStore,
		graphMemDB:          graphMemDB,
		taskStore:           taskStore,
		taskDB:              taskDB,
		checkpointStore:     checkpointStore,
		checkpointDB:        checkpointDB,
		decisionShadowStore: decisionShadowStore,
		decisionDB:          decisionDB,
		eventLogStore:       eventLogStore,
		eventLogDB:          eventLogDB,
		feedStore:           feedStore,
		feedDB:              feedDB,
		workspaceStore:      workspaceStore,
		traceDBStore:        traceDBStore,
		migrator:            migrator,
		migratorDB:          migratorDB,
		dbPath:              dbPath,
		tracer:              tracer,
	}, nil
}

// SessionStorage returns the session storage implementation.
func (b *SQLiteBackend) SessionStorage() agent.SessionStorage {
	return b.sessionStore
}

// ArtifactStore returns the artifact store implementation.
func (b *SQLiteBackend) ArtifactStore() artifacts.ArtifactStore {
	return b.artifactStore
}

// HumanRequestStore returns the human request store implementation.
func (b *SQLiteBackend) HumanRequestStore() shuttle.HumanRequestStore {
	return b.humanRequestStore
}

// Migrate applies all pending versioned schema migrations to the SQLite database.
// Individual stores still create their schemas via initSchema() during construction
// (using CREATE TABLE IF NOT EXISTS), so Migrate acts as an additional layer for
// tracking schema versions and applying future incremental migrations.
func (b *SQLiteBackend) Migrate(ctx context.Context) error {
	return b.migrator.MigrateUp(ctx)
}

// PendingMigrations implements MigrationInspector by delegating to the SQLite migrator.
func (b *SQLiteBackend) PendingMigrations(ctx context.Context) ([]*PendingMigration, error) {
	raw, err := b.migrator.PendingMigrations(ctx)
	if err != nil {
		return nil, err
	}
	result := make([]*PendingMigration, len(raw))
	for i, m := range raw {
		result[i] = &PendingMigration{
			Version:     safeInt32(m.Version),
			Description: m.Description,
			SQL:         m.UpSQL,
		}
	}
	return result, nil
}

// StorageDetails implements StorageDetailProvider by querying the migrator for
// the current schema version. Pool stats are nil for SQLite (not connection-pooled).
func (b *SQLiteBackend) StorageDetails(ctx context.Context) (int32, *loomv1.PoolStats, error) {
	version, err := b.migrator.CurrentVersion(ctx)
	if err != nil {
		return 0, nil, fmt.Errorf("failed to get migration version: %w", err)
	}
	return safeInt32(version), nil, nil
}

// Migrator returns the underlying SQLite migrator for direct access.
func (b *SQLiteBackend) Migrator() *sqlite.Migrator {
	return b.migrator
}

// Ping verifies the SQLite database is accessible.
func (b *SQLiteBackend) Ping(ctx context.Context) error {
	db, err := sql.Open("sqlite3", sqlitedriver.DSN(b.dbPath, sqlitedriver.Options{BusyTimeoutMS: 5000}))
	if err != nil {
		return fmt.Errorf("SQLite ping failed: %w", err)
	}
	defer func() { _ = db.Close() }()
	if err := db.PingContext(ctx); err != nil {
		return fmt.Errorf("SQLite ping failed: %w", err)
	}
	return nil
}

// Close closes all underlying store connections.
func (b *SQLiteBackend) Close() error {
	var firstErr error

	if b.workspaceStore != nil {
		if err := b.workspaceStore.Close(); err != nil && firstErr == nil {
			firstErr = fmt.Errorf("workspace store close: %w", err)
		}
	}
	if b.traceDBStore != nil {
		if err := b.traceDBStore.Close(); err != nil && firstErr == nil {
			firstErr = fmt.Errorf("trace store close: %w", err)
		}
	}

	if err := b.sessionStore.Close(); err != nil && firstErr == nil {
		firstErr = fmt.Errorf("session store close: %w", err)
	}
	if err := b.artifactStore.Close(); err != nil && firstErr == nil {
		firstErr = fmt.Errorf("artifact store close: %w", err)
	}
	if err := b.humanRequestStore.Close(); err != nil && firstErr == nil {
		firstErr = fmt.Errorf("human request store close: %w", err)
	}
	if b.graphMemDB != nil {
		if err := b.graphMemDB.Close(); err != nil && firstErr == nil {
			firstErr = fmt.Errorf("graph memory db close: %w", err)
		}
	}
	if b.taskDB != nil {
		if err := b.taskDB.Close(); err != nil && firstErr == nil {
			firstErr = fmt.Errorf("task db close: %w", err)
		}
	}
	if b.checkpointDB != nil {
		if err := b.checkpointDB.Close(); err != nil && firstErr == nil {
			firstErr = fmt.Errorf("checkpoint db close: %w", err)
		}
	}
	if b.decisionDB != nil {
		if err := b.decisionDB.Close(); err != nil && firstErr == nil {
			firstErr = fmt.Errorf("decision shadow db close: %w", err)
		}
	}
	if b.eventLogDB != nil {
		if err := b.eventLogDB.Close(); err != nil && firstErr == nil {
			firstErr = fmt.Errorf("event log db close: %w", err)
		}
	}
	if b.feedDB != nil {
		if err := b.feedDB.Close(); err != nil && firstErr == nil {
			firstErr = fmt.Errorf("feed db close: %w", err)
		}
	}
	if b.migratorDB != nil {
		if err := b.migratorDB.Close(); err != nil && firstErr == nil {
			firstErr = fmt.Errorf("migrator db close: %w", err)
		}
	}

	return firstErr
}

// DecisionShadowStore implements DecisionShadowProvider.
func (b *SQLiteBackend) DecisionShadowStore() decision.ShadowStore {
	return b.decisionShadowStore
}

// GraphMemoryStore implements GraphMemoryProvider.
func (b *SQLiteBackend) GraphMemoryStore() memory.GraphMemoryStore {
	return b.graphMemoryStore
}

// TraceDB implements TraceDBProvider.
func (b *SQLiteBackend) TraceDB() tracedb.Store {
	if b.traceDBStore == nil {
		return nil
	}
	return b.traceDBStore
}

// WorkspaceStore implements WorkspaceStoreProvider.
func (b *SQLiteBackend) WorkspaceStore() workspace.Store {
	if b.workspaceStore == nil {
		return nil
	}
	return b.workspaceStore
}

// TaskStore implements TaskStoreProvider.
func (b *SQLiteBackend) TaskStore() task.TaskStore {
	return b.taskStore
}

// CheckpointStore implements CheckpointStoreProvider.
func (b *SQLiteBackend) CheckpointStore() checkpoint.CheckpointStore {
	return b.checkpointStore
}

// EventLogStore implements backend.EventLogProvider.
func (b *SQLiteBackend) EventLogStore() eventlog.EventLogStore {
	return b.eventLogStore
}

// FeedStore implements backend.FeedProvider.
func (b *SQLiteBackend) FeedStore() feed.Store {
	return b.feedStore
}

// Compile-time checks
var _ StorageBackend = (*SQLiteBackend)(nil)
var _ MigrationInspector = (*SQLiteBackend)(nil)
var _ StorageDetailProvider = (*SQLiteBackend)(nil)
var _ GraphMemoryProvider = (*SQLiteBackend)(nil)
var _ TaskStoreProvider = (*SQLiteBackend)(nil)
var _ CheckpointStoreProvider = (*SQLiteBackend)(nil)
var _ EventLogProvider = (*SQLiteBackend)(nil)

// TrajectoryStore returns the trajectory archive store. It shares the
// event-log database handle (separate trajectory tables, same DB file);
// recovery pruning only touches execution tables, never trajectory rows.
func (b *SQLiteBackend) TrajectoryStore() eventlog.TrajectoryStore {
	return eventlog.NewSQLTrajectoryStore(b.eventLogDB, false)
}

var _ FeedProvider = (*SQLiteBackend)(nil)
