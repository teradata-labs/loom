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
	"os"

	"github.com/spf13/cobra"
	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/observability"
	"github.com/teradata-labs/loom/pkg/storage/backend"
	"github.com/teradata-labs/loom/pkg/storage/sqlite"
)

var upgradeCmd = &cobra.Command{
	Use:   "upgrade",
	Short: "Upgrade database schema to latest version",
	Long: `Upgrade the Loom database schema to the latest version.

By default, creates a backup before applying migrations (SQLite only).
Supports both SQLite and PostgreSQL backends.

--dry-run changes nothing in the database. It does not open the stores. It
reads the applied migration versions (SQLite: on a read-only connection;
PostgreSQL: one SELECT), lists the pending migrations, and says when the next
upgrade or server start will rebuild the message search index (SQLite). It
does not list the other schema statements the SQLite stores run when they
open a database.

A run without --dry-run opens the stores first. On a SQLite database from a
build before the keyed message search index, that open rebuilds the index,
before the backup step. Run --backup-only first for a copy from before it.

Examples:
  looms upgrade                 # Upgrade with backup (default)
  looms upgrade --dry-run       # Show what an upgrade would do; change nothing
  looms upgrade --backup-only   # Only create a backup, don't migrate
  looms upgrade --no-backup     # Skip backup (not recommended)
  looms upgrade --yes           # Skip confirmation prompt`,
	RunE: runUpgrade,
}

var (
	upgradeDryRun     bool
	upgradeBackupOnly bool
	upgradeNoBackup   bool
	upgradeYes        bool
)

func init() {
	upgradeCmd.Flags().BoolVar(&upgradeDryRun, "dry-run", false, "Show what an upgrade would do (pending migrations, SQLite search index rebuild) and change nothing")
	upgradeCmd.Flags().BoolVar(&upgradeBackupOnly, "backup-only", false, "Only create a backup, don't migrate")
	upgradeCmd.Flags().BoolVar(&upgradeNoBackup, "no-backup", false, "Skip backup (not recommended)")
	upgradeCmd.Flags().BoolVarP(&upgradeYes, "yes", "y", false, "Skip confirmation prompt")

	rootCmd.AddCommand(upgradeCmd)
}

func runUpgrade(cmd *cobra.Command, _ []string) error {
	ctx := context.Background()
	tracer := observability.NewNoOpTracer()

	backendType := config.Storage.Backend
	if backendType == "" {
		backendType = "sqlite"
	}

	w := cmd.OutOrStdout()
	_, _ = fmt.Fprintf(w, "Loom Database Upgrade\n")
	_, _ = fmt.Fprintf(w, "=====================\n")
	_, _ = fmt.Fprintf(w, "Backend: %s\n\n", backendType)

	// Handle SQLite backup-only mode before creating the full backend
	if upgradeBackupOnly {
		if backendType != "sqlite" && backendType != "" {
			return fmt.Errorf("--backup-only is only supported for SQLite backends")
		}
		return runSQLiteBackupOnly(cmd)
	}

	storageCfg := config.BuildProtoStorageConfig()

	// A dry run must change nothing, so it must not build the backend: on
	// SQLite that opens the session store, which creates tables and rebuilds
	// the message search index of a database from an earlier build.
	if upgradeDryRun {
		return runUpgradeDryRun(ctx, cmd, storageCfg, tracer)
	}

	// Create storage backend
	storageBackend, err := backend.NewStorageBackend(ctx, storageCfg, tracer)
	if err != nil {
		return fmt.Errorf("failed to create storage backend: %w", err)
	}
	defer func() { _ = storageBackend.Close() }()

	// Check pending migrations
	inspector, hasMigrations := storageBackend.(backend.MigrationInspector)
	if !hasMigrations {
		_, _ = fmt.Fprintf(w, "This backend does not support migration introspection.\n")
		_, _ = fmt.Fprintf(w, "Running migrations directly...\n")
		if err := storageBackend.Migrate(ctx); err != nil {
			return fmt.Errorf("migration failed: %w", err)
		}
		_, _ = fmt.Fprintf(w, "\nUpgrade complete.\n")
		return nil
	}

	pending, err := inspector.PendingMigrations(ctx)
	if err != nil {
		return fmt.Errorf("failed to check pending migrations: %w", err)
	}

	// Show current state
	detailProvider, hasDetails := storageBackend.(backend.StorageDetailProvider)
	if hasDetails {
		version, _, detailErr := detailProvider.StorageDetails(ctx)
		if detailErr == nil {
			_, _ = fmt.Fprintf(w, "Current schema version: %d\n", version)
		}
	}

	if len(pending) == 0 {
		_, _ = fmt.Fprintf(w, "Database is up to date. No pending migrations.\n")
		return nil
	}

	_, _ = fmt.Fprintf(w, "Pending migrations: %d\n\n", len(pending))
	for _, m := range pending {
		_, _ = fmt.Fprintf(w, "  %03d: %s\n", m.Version, m.Description)
	}
	_, _ = fmt.Fprintln(w)

	// Confirmation prompt
	if !upgradeYes {
		_, _ = fmt.Fprintf(w, "Apply %d migration(s)? [y/N] ", len(pending))
		var answer string
		if _, err := fmt.Fscanln(os.Stdin, &answer); err != nil || (answer != "y" && answer != "Y" && answer != "yes") {
			_, _ = fmt.Fprintf(w, "Aborted.\n")
			return nil
		}
	}

	// SQLite backup before migration
	if backendType == "sqlite" || backendType == "" {
		if !upgradeNoBackup {
			dbPath := config.resolveStoragePath()
			if dbPath != "" {
				_, _ = fmt.Fprintf(w, "Creating backup...\n")
				backupPath, backupErr := sqlite.Backup(dbPath)
				if backupErr != nil {
					return fmt.Errorf("backup failed (use --no-backup to skip): %w", backupErr)
				}
				_, _ = fmt.Fprintf(w, "Backup created: %s\n\n", backupPath)
			}
		}
	}

	// Apply migrations
	_, _ = fmt.Fprintf(w, "Applying migrations...\n")
	if err := storageBackend.Migrate(ctx); err != nil {
		return fmt.Errorf("migration failed: %w", err)
	}

	// Verify
	if err := storageBackend.Ping(ctx); err != nil {
		return fmt.Errorf("post-migration health check failed: %w", err)
	}

	// Show new version
	if hasDetails {
		version, _, detailErr := detailProvider.StorageDetails(ctx)
		if detailErr == nil {
			_, _ = fmt.Fprintf(w, "New schema version: %d\n", version)
		}
	}

	_, _ = fmt.Fprintf(w, "\nUpgrade complete.\n")
	return nil
}

// runUpgradeDryRun is `looms upgrade --dry-run`. It prints what an upgrade
// would do and changes nothing: backend.PreviewUpgrade reads a SQLite
// database on a read-only connection and does not build the stores. runUpgrade
// calls it before it builds the storage backend.
func runUpgradeDryRun(ctx context.Context, cmd *cobra.Command, storageCfg *loomv1.StorageConfig, tracer observability.Tracer) error {
	w := cmd.OutOrStdout()

	preview, err := backend.PreviewUpgrade(ctx, storageCfg, tracer)
	if err != nil {
		return fmt.Errorf("failed to inspect the database: %w", err)
	}

	if preview.DatabaseMissing {
		_, _ = fmt.Fprintf(w, "Database file does not exist: %s\n", preview.DatabasePath)
		_, _ = fmt.Fprintf(w, "An upgrade or a server start creates it.\n")
	} else {
		_, _ = fmt.Fprintf(w, "Current schema version: %d\n", preview.CurrentVersion)
	}

	indexWork := preview.MessageIndexTriggersOnly || (preview.MessageIndexRebuild && preview.MessageIndexMessages > 0)
	switch {
	case len(preview.Pending) > 0:
		_, _ = fmt.Fprintf(w, "Pending migrations: %d\n\n", len(preview.Pending))
		for _, m := range preview.Pending {
			_, _ = fmt.Fprintf(w, "  %03d: %s\n", m.Version, m.Description)
		}
		_, _ = fmt.Fprintln(w)
	case indexWork:
		_, _ = fmt.Fprintf(w, "No pending migrations.\n")
	default:
		_, _ = fmt.Fprintf(w, "Database is up to date. No pending migrations.\n")
	}

	// The session store prints no rebuild line for a database with no
	// messages (a new one), so the dry run prints no notice for it.
	if preview.MessageIndexRebuild && preview.MessageIndexMessages > 0 {
		_, _ = fmt.Fprintf(w, "The message search index will be rebuilt once on the next upgrade or server start (%d messages).\n",
			preview.MessageIndexMessages)
		_, _ = fmt.Fprintf(w, "The rebuild holds the write lock of the database file. See docs/reference/sqlite-guidance.md.\n")
	}
	if preview.MessageIndexTriggersOnly {
		_, _ = fmt.Fprintf(w, "The message search triggers will be replaced on the next upgrade or server start. The index will not be rebuilt.\n")
	}

	_, _ = fmt.Fprintf(w, "[dry-run] No changes applied.\n")
	return nil
}

// runSQLiteBackupOnly creates a backup without migrating.
func runSQLiteBackupOnly(cmd *cobra.Command) error {
	dbPath := config.resolveStoragePath()
	if dbPath == "" {
		return fmt.Errorf("could not determine SQLite database path from config")
	}

	w := cmd.OutOrStdout()
	_, _ = fmt.Fprintf(w, "Creating backup of %s...\n", dbPath)
	backupPath, err := sqlite.Backup(dbPath)
	if err != nil {
		return fmt.Errorf("backup failed: %w", err)
	}

	_, _ = fmt.Fprintf(w, "Backup created: %s\n", backupPath)
	return nil
}
