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
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/eventlog"
	"github.com/teradata-labs/loom/pkg/observability"
)

// logBackend is a storage backend that provides log as its execution log.
type logBackend struct {
	StorageBackend
	log eventlog.EventLogStore
}

func (b logBackend) EventLogStore() eventlog.EventLogStore { return b.log }

// plainLog has the methods of eventlog.EventLogStore and no others: a store
// written before eventlog.SessionLeaseInspector existed.
type plainLog struct{ eventlog.EventLogStore }

// inspectedLog also says who holds a lease, or fails to.
type inspectedLog struct {
	eventlog.EventLogStore
	err error
}

func (l inspectedLog) SessionLeaseHolder(context.Context, string) (string, time.Duration, error) {
	return "", 0, l.err
}

// The lease table is probed through the optional inspector. A store without
// it is handed back unprobed; one with it is handed back when the probe
// passes and withheld, with the reason, when it fails.
func TestSessionLeases_ProbesThroughTheOptionalInspector(t *testing.T) {
	ctx := context.Background()

	plain := plainLog{}
	got, err := SessionLeases(ctx, logBackend{log: plain})
	require.NoError(t, err, "a store that cannot be probed was refused")
	require.Equal(t, eventlog.EventLogStore(plain), got)

	ok := inspectedLog{}
	got, err = SessionLeases(ctx, logBackend{log: ok})
	require.NoError(t, err)
	require.Equal(t, eventlog.EventLogStore(ok), got)

	noTable := errors.New("no such table: session_leases")
	got, err = SessionLeases(ctx, logBackend{log: inspectedLog{err: noTable}})
	require.ErrorIs(t, err, noTable)
	require.Nil(t, got)

	got, err = SessionLeases(ctx, logBackend{})
	require.Error(t, err, "a backend with no execution log store has no lease")
	require.Nil(t, got)
}

// The SQLite backend's store implements the inspector, and a migrated file
// passes its probe.
func TestSessionLeases_AMigratedSQLiteFileHasTheLease(t *testing.T) {
	ctx := context.Background()
	sb, err := NewSQLiteBackend(&loomv1.SQLiteStorageConfig{Path: filepath.Join(t.TempDir(), "loom.db")}, observability.NewNoOpTracer())
	require.NoError(t, err)
	t.Cleanup(func() { _ = sb.Close() })
	require.NoError(t, sb.Migrate(ctx))

	_, isInspector := sb.EventLogStore().(eventlog.SessionLeaseInspector)
	require.True(t, isInspector, "the SQLite execution log store cannot be probed")
	leases, err := SessionLeases(ctx, sb)
	require.NoError(t, err)
	require.NotNil(t, leases)
}
