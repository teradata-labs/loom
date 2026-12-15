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
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/agent"
	"github.com/teradata-labs/loom/pkg/observability"
	"github.com/teradata-labs/loom/pkg/storage/sqlite"
)

// UpgradePreview is what an upgrade of a database would do, found without a
// change to the database. PreviewUpgrade returns it.
type UpgradePreview struct {
	// DatabasePath is the SQLite database file. Empty for PostgreSQL.
	DatabasePath string
	// DatabaseMissing is true when the SQLite database file does not exist:
	// an upgrade or a server start creates it. Every migration is pending.
	DatabaseMissing bool
	// CurrentVersion is the highest applied migration version, 0 for none.
	CurrentVersion int32
	// Pending are the migrations an upgrade would apply, in version order.
	Pending []*PendingMigration
	// MessageIndexRebuild is true when the next open of the SQLite session
	// store will rebuild the message search index (messages_fts5) with the
	// write lock of the database file held. Always false for PostgreSQL.
	MessageIndexRebuild bool
	// MessageIndexMessages is the number of messages that rebuild will
	// index.
	MessageIndexMessages int64
	// MessageIndexTriggersOnly is true when the next open will replace the
	// triggers of the message search index and leave its rows.
	MessageIndexTriggersOnly bool
}

// PreviewUpgrade reports what `looms upgrade` would do to the database of
// cfg, and changes nothing in it. `looms upgrade --dry-run` calls it in
// place of NewStorageBackend.
//
// SQLite: it does not build the stores. NewSQLiteBackend opens the session
// store, and that open writes: it creates tables, adds columns and upgrades
// the message search index of a database from an earlier build. PreviewUpgrade
// opens the file read-only (agent.OpenDBReadOnly, mode=ro) and reads the
// applied migration versions and the three triggers of the index. A missing
// file is not created. The encryption settings of cfg apply.
//
// PostgreSQL: it builds the backend, which connects a pool (SET search_path
// on each connection, one ping) and loads the embedded migrations; no store
// runs a statement when it is built. It then reads MAX(version) from
// schema_migrations. Nothing is written.
//
// The preview covers the storage migrations and the message search index.
// It does not list the other schema statements the SQLite stores run when
// they open a database (CREATE ... IF NOT EXISTS, columns added to the
// tables of an earlier build).
func PreviewUpgrade(ctx context.Context, cfg *loomv1.StorageConfig, tracer observability.Tracer) (*UpgradePreview, error) {
	if tracer == nil {
		tracer = observability.NewNoOpTracer()
	}
	ctx, span := tracer.StartSpan(ctx, "storage_backend.preview_upgrade")
	defer tracer.EndSpan(span)

	preview, err := previewUpgrade(ctx, cfg, tracer)
	if err != nil {
		span.RecordError(err)
		return nil, err
	}
	span.SetAttribute("current_version", fmt.Sprintf("%d", preview.CurrentVersion))
	span.SetAttribute("pending_migrations", fmt.Sprintf("%d", len(preview.Pending)))
	span.SetAttribute("database_missing", fmt.Sprintf("%t", preview.DatabaseMissing))
	span.SetAttribute("messages_fts_rebuild_due", fmt.Sprintf("%t", preview.MessageIndexRebuild))
	return preview, nil
}

// previewUpgrade is PreviewUpgrade without the span.
func previewUpgrade(ctx context.Context, cfg *loomv1.StorageConfig, tracer observability.Tracer) (*UpgradePreview, error) {
	if cfg == nil {
		cfg = &loomv1.StorageConfig{Backend: loomv1.StorageBackendType_STORAGE_BACKEND_TYPE_SQLITE}
	}
	switch cfg.Backend {
	case loomv1.StorageBackendType_STORAGE_BACKEND_TYPE_UNSPECIFIED,
		loomv1.StorageBackendType_STORAGE_BACKEND_TYPE_SQLITE:
		return previewSQLiteUpgrade(ctx, cfg.GetSqlite(), tracer)
	case loomv1.StorageBackendType_STORAGE_BACKEND_TYPE_POSTGRES:
		return previewPostgresUpgrade(ctx, cfg, tracer)
	default:
		return nil, fmt.Errorf("unsupported storage backend: %v", cfg.Backend)
	}
}

// previewSQLiteUpgrade is PreviewUpgrade for SQLite. Every statement it runs
// is a read, on a connection that cannot write.
func previewSQLiteUpgrade(ctx context.Context, cfg *loomv1.SQLiteStorageConfig, tracer observability.Tracer) (*UpgradePreview, error) {
	dbConfig := sqliteDBConfig(cfg)
	preview := &UpgradePreview{DatabasePath: dbConfig.Path}

	missing, err := sqliteFileMissing(dbConfig.Path)
	if err != nil {
		return nil, err
	}
	if missing {
		migrations, err := sqlite.EmbeddedMigrations()
		if err != nil {
			return nil, err
		}
		preview.DatabaseMissing = true
		preview.Pending = sqlitePendingMigrations(migrations)
		return preview, nil
	}

	db, err := agent.OpenDBReadOnly(dbConfig)
	if err != nil {
		return nil, fmt.Errorf("failed to open the database read-only: %w", err)
	}
	defer func() { _ = db.Close() }()

	// NewMigrator runs PRAGMA busy_timeout, which sets a value of the
	// connection and writes nothing to the database.
	migrator, err := sqlite.NewMigrator(db, tracer)
	if err != nil {
		return nil, fmt.Errorf("failed to create migrator: %w", err)
	}
	version, err := migrator.CurrentVersion(ctx)
	if err != nil {
		return nil, err
	}
	pending, err := migrator.PendingMigrations(ctx)
	if err != nil {
		return nil, err
	}
	plan, err := agent.InspectMessagesFTS(ctx, db)
	if err != nil {
		return nil, err
	}

	preview.CurrentVersion = safeInt32(version)
	preview.Pending = sqlitePendingMigrations(pending)
	preview.MessageIndexRebuild = plan.Rebuild
	preview.MessageIndexMessages = plan.Messages
	preview.MessageIndexTriggersOnly = plan.ReplaceTriggers
	return preview, nil
}

// sqliteFileMissing reports whether no database is at path yet. An in-memory
// database counts as missing: each open of it is a new, empty database. A
// "file:" URI is not checked here; a read-only open of a missing one fails.
func sqliteFileMissing(path string) (bool, error) {
	if path == ":memory:" {
		return true, nil
	}
	if strings.HasPrefix(path, "file:") {
		return false, nil
	}
	_, err := os.Stat(path)
	if err == nil {
		return false, nil
	}
	if errors.Is(err, fs.ErrNotExist) {
		return true, nil
	}
	return false, fmt.Errorf("failed to look for the database file: %w", err)
}

// previewPostgresUpgrade is PreviewUpgrade for PostgreSQL. See PreviewUpgrade
// for what building the backend runs.
func previewPostgresUpgrade(ctx context.Context, cfg *loomv1.StorageConfig, tracer observability.Tracer) (*UpgradePreview, error) {
	storageBackend, err := NewStorageBackend(ctx, cfg, tracer)
	if err != nil {
		return nil, fmt.Errorf("failed to create storage backend: %w", err)
	}
	defer func() { _ = storageBackend.Close() }()

	inspector, ok := storageBackend.(MigrationInspector)
	if !ok {
		return nil, errors.New("the storage backend cannot list its pending migrations")
	}
	pending, err := inspector.PendingMigrations(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to check pending migrations: %w", err)
	}
	preview := &UpgradePreview{Pending: pending}
	if details, ok := storageBackend.(StorageDetailProvider); ok {
		version, _, err := details.StorageDetails(ctx)
		if err != nil {
			return nil, err
		}
		preview.CurrentVersion = version
	}
	return preview, nil
}
