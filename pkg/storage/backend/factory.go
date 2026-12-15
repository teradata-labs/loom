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
	"fmt"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/agent"
	"github.com/teradata-labs/loom/pkg/observability"
	"github.com/teradata-labs/loom/pkg/storage/postgres"
)

// NewStorageBackend creates a StorageBackend from proto configuration.
// If cfg is nil or backend is unspecified, defaults to SQLite with default paths.
// The ctx parameter is used for PostgreSQL connection initialization; it is
// ignored for SQLite backends.
func NewStorageBackend(ctx context.Context, cfg *loomv1.StorageConfig, tracer observability.Tracer) (StorageBackend, error) {
	if cfg == nil {
		cfg = &loomv1.StorageConfig{
			Backend: loomv1.StorageBackendType_STORAGE_BACKEND_TYPE_SQLITE,
		}
	}

	switch cfg.Backend {
	case loomv1.StorageBackendType_STORAGE_BACKEND_TYPE_UNSPECIFIED,
		loomv1.StorageBackendType_STORAGE_BACKEND_TYPE_SQLITE:
		sqliteBackend, err := NewSQLiteBackend(cfg.GetSqlite(), tracer)
		if err != nil {
			// Return an untyped nil: a nil *SQLiteBackend in the interface
			// would make the result compare non-nil.
			return nil, err
		}
		return sqliteBackend, nil

	case loomv1.StorageBackendType_STORAGE_BACKEND_TYPE_POSTGRES:
		pgCfg := cfg.GetPostgres()
		if pgCfg == nil {
			return nil, fmt.Errorf("postgres backend requires postgres configuration")
		}
		pgBackend, err := postgres.NewBackend(ctx, pgCfg, tracer)
		if err != nil {
			return nil, err
		}
		// Wrap to satisfy MigrationInspector without import cycle
		return &postgresBackendWrapper{Backend: pgBackend}, nil

	default:
		return nil, fmt.Errorf("unsupported storage backend: %v", cfg.Backend)
	}
}

// postgresBackendWrapper wraps postgres.Backend to add MigrationInspector
// without creating an import cycle (postgres -> backend -> postgres).
type postgresBackendWrapper struct {
	*postgres.Backend
}

// PendingMigrations implements MigrationInspector by adapting postgres.Backend.RawPendingMigrations.
func (w *postgresBackendWrapper) PendingMigrations(ctx context.Context) ([]*PendingMigration, error) {
	raw, err := w.RawPendingMigrations(ctx)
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

// AdminStorage implements AdminStorageProvider by delegating to postgres.Backend.AdminStore.
func (w *postgresBackendWrapper) AdminStorage() agent.AdminStorage {
	return w.AdminStore()
}

// ValidateAdminPermissions implements AdminStorageProvider by delegating to the
// AdminStore's ValidatePermissions method.
func (w *postgresBackendWrapper) ValidateAdminPermissions(ctx context.Context) error {
	return w.Backend.AdminStore().ValidatePermissions(ctx)
}

// StorageDetails implements StorageDetailProvider by querying the migrator for
// the current schema version and the pgxpool for connection pool statistics.
func (w *postgresBackendWrapper) StorageDetails(ctx context.Context) (int32, *loomv1.PoolStats, error) {
	version, err := w.Migrator().CurrentVersion(ctx)
	if err != nil {
		return 0, nil, fmt.Errorf("failed to get migration version: %w", err)
	}

	stat := w.Pool().Stat()
	poolStats := &loomv1.PoolStats{
		TotalConnections:  stat.TotalConns(),
		IdleConnections:   stat.IdleConns(),
		ActiveConnections: stat.AcquiredConns(),
		MaxConnections:    w.Pool().Config().MaxConns,
		WaitCount:         stat.EmptyAcquireCount(),
		WaitDurationMs:    stat.AcquireDuration().Milliseconds(),
	}

	return safeInt32(version), poolStats, nil
}

// Compile-time checks
var _ StorageBackend = (*postgresBackendWrapper)(nil)
var _ MigrationInspector = (*postgresBackendWrapper)(nil)
var _ AdminStorageProvider = (*postgresBackendWrapper)(nil)
var _ StorageDetailProvider = (*postgresBackendWrapper)(nil)
var _ GraphMemoryProvider = (*postgresBackendWrapper)(nil)
