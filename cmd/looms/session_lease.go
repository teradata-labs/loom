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
	"errors"
	"fmt"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/eventlog"
	"github.com/teradata-labs/loom/pkg/storage/backend"
)

// serveLeaseStores is what `looms serve` attaches to the agents it builds:
// the session lease store, and the execution log store when recording is on.
//
// With neither session_lease.enabled nor execution_log.enabled set, nothing is
// attached and the backend is not asked: turns run with no session lock, as
// they did before the lease existed. execution_log.enabled attaches the log
// and the lease it has always held. session_lease.enabled attaches the lease
// alone: one turn at a time per session, nothing recorded.
//
// A setting that is on with no lease table behind it is an error. A server
// asked to lock its sessions never starts unlocked.
func serveLeaseStores(ctx context.Context, cfg *Config, sb backend.StorageBackend) (eventlog.SessionLeaseStore, eventlog.EventLogStore, error) {
	if !cfg.ExecutionLog.Enabled && !cfg.SessionLease.Enabled {
		return nil, nil, nil
	}
	store, err := backend.SessionLeases(ctx, sb)
	if err != nil {
		if cfg.ExecutionLog.Enabled {
			return nil, nil, fmt.Errorf("execution_log.enabled is set, but the execution log is not available: %w", err)
		}
		return nil, nil, fmt.Errorf("session_lease.enabled is set, but the session lease is not available: %w", err)
	}
	if cfg.ExecutionLog.Enabled {
		return store, store, nil
	}
	return store, nil, nil
}

// workflowLeaseStore is the session lease store `looms workflow run` attaches
// to its agents, or nil. It is nil with no error unless session_lease.enabled
// is set. Set, the lease holds only when sb is the SQLite file at dbPath, the
// file the workflow's sessions are in: the lease row references the session's
// row. Otherwise the store is nil and the error says why; the caller runs the
// workflow unlocked and says so, since a workflow's sessions are in that file
// whatever backend the server is configured with.
func workflowLeaseStore(ctx context.Context, cfg *Config, storageConfig *loomv1.StorageConfig, sb backend.StorageBackend, dbPath string) (eventlog.SessionLeaseStore, error) {
	if !cfg.SessionLease.Enabled {
		return nil, nil
	}
	if sb == nil {
		return nil, errors.New("the storage backend is unavailable")
	}
	if !sqliteBackendAt(storageConfig, dbPath) {
		return nil, fmt.Errorf("the storage backend is not the database the workflow's sessions are in (%s)", dbPath)
	}
	store, err := backend.SessionLeases(ctx, sb)
	if err != nil {
		return nil, err
	}
	return store, nil
}
