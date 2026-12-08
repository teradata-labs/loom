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
	"os"
	"path/filepath"
	"testing"

	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/eventlog"
	"github.com/teradata-labs/loom/pkg/observability"
	"github.com/teradata-labs/loom/pkg/storage/backend"
)

// The session lease is opt-in: a server that sets nothing runs turns as it
// did before the lease existed.
func TestSessionLease_DefaultFalse(t *testing.T) {
	viper.Reset()
	setDefaults()

	assert.False(t, viper.GetBool("session_lease.enabled"),
		"session_lease.enabled must default to false")
}

// The setting as the docs write it reaches the server's config, and a file
// that does not name it leaves it off.
func TestLoadConfig_SessionLease(t *testing.T) {
	dir := t.TempDir()
	on := filepath.Join(dir, "on.yaml")
	require.NoError(t, os.WriteFile(on, []byte("session_lease:\n  enabled: true\n"), 0o600))
	cfg, err := LoadConfig(on)
	require.NoError(t, err)
	require.True(t, cfg.SessionLease.Enabled, "session_lease.enabled: true did not reach the config")

	unset := filepath.Join(dir, "unset.yaml")
	require.NoError(t, os.WriteFile(unset, []byte("execution_log:\n  enabled: false\n"), 0o600))
	cfg, err = LoadConfig(unset)
	require.NoError(t, err)
	require.False(t, cfg.SessionLease.Enabled)
}

// askedBackend counts how often it is asked for its execution log store.
type askedBackend struct {
	backend.StorageBackend
	log   eventlog.EventLogStore
	asked int
}

func (b *askedBackend) EventLogStore() eventlog.EventLogStore {
	b.asked++
	return b.log
}

// migratedSQLite is a storage backend on a migrated SQLite file at path.
func migratedSQLite(t *testing.T, path string) *backend.SQLiteBackend {
	t.Helper()
	sb, err := backend.NewSQLiteBackend(&loomv1.SQLiteStorageConfig{Path: path}, observability.NewNoOpTracer())
	require.NoError(t, err)
	t.Cleanup(func() { _ = sb.Close() })
	require.NoError(t, sb.Migrate(context.Background()))
	return sb
}

func leaseConfig(sessionLease, executionLog bool) *Config {
	return &Config{
		SessionLease: SessionLeaseConfig{Enabled: sessionLease},
		ExecutionLog: ExecutionLogConfig{Enabled: executionLog},
	}
}

// What `looms serve` attaches to its agents, by setting.
func TestServeLeaseStores(t *testing.T) {
	ctx := context.Background()
	sb := migratedSQLite(t, filepath.Join(t.TempDir(), "loom.db"))

	t.Run("neither setting attaches nothing and asks the backend nothing", func(t *testing.T) {
		asked := &askedBackend{log: sb.EventLogStore()}
		leases, log, err := serveLeaseStores(ctx, leaseConfig(false, false), asked)
		require.NoError(t, err)
		require.Nil(t, leases, "a server that did not opt in holds the session lease")
		require.Nil(t, log)
		require.Zero(t, asked.asked, "the lease table was probed on a server that did not opt in")

		// A backend with no lease at all is no error either.
		leases, log, err = serveLeaseStores(ctx, leaseConfig(false, false), &askedBackend{})
		require.NoError(t, err)
		require.Nil(t, leases)
		require.Nil(t, log)
	})

	t.Run("session_lease.enabled attaches the lease and records nothing", func(t *testing.T) {
		leases, log, err := serveLeaseStores(ctx, leaseConfig(true, false), sb)
		require.NoError(t, err)
		require.NotNil(t, leases)
		require.Nil(t, log, "the execution log records on a server that only asked for the lease")
	})

	t.Run("execution_log.enabled attaches the log and its lease", func(t *testing.T) {
		for _, sessionLease := range []bool{false, true} {
			leases, log, err := serveLeaseStores(ctx, leaseConfig(sessionLease, true), sb)
			require.NoError(t, err)
			require.NotNil(t, log)
			require.NotNil(t, leases, "the execution log lost the lease it holds")
		}
	})

	t.Run("a setting that is on with no lease behind it is an error", func(t *testing.T) {
		leases, log, err := serveLeaseStores(ctx, leaseConfig(true, false), &askedBackend{})
		require.ErrorContains(t, err, "session_lease.enabled is set")
		require.Nil(t, leases)
		require.Nil(t, log)

		leases, log, err = serveLeaseStores(ctx, leaseConfig(false, true), &askedBackend{})
		require.ErrorContains(t, err, "execution_log.enabled is set")
		require.Nil(t, leases)
		require.Nil(t, log)
	})
}

// What `looms workflow run` attaches to its agents, by setting and by where
// the storage backend's database is.
func TestWorkflowLeaseStore(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	sessions := filepath.Join(dir, "loom.db")
	other := filepath.Join(dir, "other.db")
	sqliteAt := func(path string) *loomv1.StorageConfig {
		return &loomv1.StorageConfig{
			Backend: loomv1.StorageBackendType_STORAGE_BACKEND_TYPE_SQLITE,
			Sqlite:  &loomv1.SQLiteStorageConfig{Path: path},
		}
	}
	sb := migratedSQLite(t, sessions)
	sbOther := migratedSQLite(t, other)

	leases, err := workflowLeaseStore(ctx, leaseConfig(false, false), sqliteAt(sessions), sb, sessions)
	require.NoError(t, err)
	require.Nil(t, leases, "a workflow run that did not opt in holds the session lease")

	// The execution log is a server setting; a workflow run records none, and
	// takes no lease for it.
	leases, err = workflowLeaseStore(ctx, leaseConfig(false, true), sqliteAt(sessions), sb, sessions)
	require.NoError(t, err)
	require.Nil(t, leases)

	leases, err = workflowLeaseStore(ctx, leaseConfig(true, false), sqliteAt(sessions), sb, sessions)
	require.NoError(t, err)
	require.NotNil(t, leases, "the backend is the sessions' own file and the lease was not attached")

	leases, err = workflowLeaseStore(ctx, leaseConfig(true, false), sqliteAt(other), sbOther, sessions)
	require.ErrorContains(t, err, "not the database the workflow's sessions are in")
	require.Nil(t, leases, "a lease in another database cannot reference the session's row")

	leases, err = workflowLeaseStore(ctx, leaseConfig(true, false), sqliteAt(sessions), nil, sessions)
	require.Error(t, err)
	require.Nil(t, leases)
}
