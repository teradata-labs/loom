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
package learning

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	_ "github.com/teradata-labs/loom/internal/sqlitedriver"

	"github.com/teradata-labs/loom/pkg/observability"
)

// commitGate lets a test stop one transaction of a database at its commit.
// The tracker writes through database/sql, so the gate sits in a driver
// wrapper: no production seam is needed, and it works with both SQLite
// drivers the repository builds with (CGO and pure Go).
type commitGate struct {
	mu   sync.Mutex
	next *commitHold
}

// commitHold is one armed stop. The commit that takes it closes reached,
// then waits for release.
type commitHold struct {
	reached chan struct{}
	release chan struct{}
	once    sync.Once
}

// holdNextCommit arms the gate: the next commit on the database stops before
// it reaches the driver, with its statements executed and its write lock held.
func (g *commitGate) holdNextCommit() *commitHold {
	h := &commitHold{reached: make(chan struct{}), release: make(chan struct{})}
	g.mu.Lock()
	g.next = h
	g.mu.Unlock()
	return h
}

// take hands the armed stop to the commit that calls it, and disarms the gate.
func (g *commitGate) take() *commitHold {
	g.mu.Lock()
	defer g.mu.Unlock()
	h := g.next
	g.next = nil
	return h
}

// isReached reports whether a commit stopped at the gate.
func (h *commitHold) isReached() bool {
	select {
	case <-h.reached:
		return true
	default:
		return false
	}
}

// letGo lets the stopped commit continue. It is safe to call more than once.
func (h *commitHold) letGo() {
	h.once.Do(func() { close(h.release) })
}

// gatedConnector opens connections of the wrapped driver and puts the gate in
// front of every transaction's commit.
type gatedConnector struct {
	drv  driver.Driver
	dsn  string
	gate *commitGate
}

func (c *gatedConnector) Connect(context.Context) (driver.Conn, error) {
	conn, err := c.drv.Open(c.dsn)
	if err != nil {
		return nil, err
	}
	return &gatedConn{Conn: conn, gate: c.gate}, nil
}

func (c *gatedConnector) Driver() driver.Driver { return c.drv }

// gatedConn passes everything to the wrapped connection except the start of a
// transaction, which it wraps. database/sql falls back to Prepare for the
// optional interfaces the wrapper does not forward; the statements are the
// driver's own.
type gatedConn struct {
	driver.Conn
	gate *commitGate
}

func (c *gatedConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	b, ok := c.Conn.(driver.ConnBeginTx)
	if !ok {
		return nil, errors.New("commit gate: the wrapped driver has no ConnBeginTx")
	}
	tx, err := b.BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	return &gatedTx{Tx: tx, gate: c.gate}, nil
}

type gatedTx struct {
	driver.Tx
	gate *commitGate
}

func (tx *gatedTx) Commit() error {
	if h := tx.gate.take(); h != nil {
		close(h.reached)
		<-h.release
	}
	return tx.Tx.Commit()
}

// openGatedTrackerDB creates a file database with the self-improvement schema
// and returns a handle whose commits go through the returned gate. A file is
// needed because the test reads on a second connection while a transaction is
// open, and every connection of ":memory:" is its own database.
func openGatedTrackerDB(t *testing.T) (*sql.DB, *commitGate) {
	t.Helper()

	dsn := filepath.Join(t.TempDir(), "tracker.db")

	// The schema is one multi-statement Exec, which needs the driver's own
	// Exec path; create it through a plain handle.
	plain, err := sql.Open("sqlite3", dsn)
	require.NoError(t, err, "open the database to create the schema")
	require.NoError(t, InitSelfImprovementSchema(context.Background(), plain, observability.NewNoOpTracer()),
		"create the self-improvement schema")
	drv := plain.Driver()
	require.NoError(t, plain.Close(), "close the schema handle")

	gate := &commitGate{}
	db := sql.OpenDB(&gatedConnector{drv: drv, dsn: dsn, gate: gate})
	t.Cleanup(func() { _ = db.Close() })
	return db, gate
}

// committedUsages returns the usages a reader on another connection sees in
// pattern_effectiveness: the committed ones only.
func committedUsages(t *testing.T, db *sql.DB) int {
	t.Helper()
	var total int
	err := db.QueryRow("SELECT COALESCE(SUM(total_usages), 0) FROM pattern_effectiveness").Scan(&total)
	require.NoError(t, err, "read the committed usages")
	return total
}

// recordOneUsage records one usage of the same pattern, variant and agent.
func recordOneUsage(tracker *PatternEffectivenessTracker) {
	tracker.RecordUsage(context.Background(), "sql.joins.optimize", "control", "sql", "agent-1",
		true, 0.01, 100*time.Millisecond, "", "anthropic", "claude-3", nil)
}

// A flush that returns success must have committed every usage recorded
// before the call. The background loop and an explicit flush (or the flush at
// Stop) can run at the same time: the loop takes the buffer on its tick, and
// the second flush then finds the buffer empty. It must wait for the first
// one, not report success while the usage is still uncommitted.
//
// This is the sequence behind issue #512: TestLearningAgent_WithJudgeFeedback
// recorded one usage, slept one flush interval (so a tick always fell in the
// sleep), called flush and read the table. When the tick fell at the end of
// the sleep, flush returned at once and the read ran before the loop's commit.
//
// The schedule runs on the fake clock of testing/synctest and the commit is
// held by a gate in the driver, so no step depends on how long a write or a
// sleep takes on the machine.
func TestPatternEffectivenessTracker_WaitsForFlushInFlight(t *testing.T) {
	const flushInterval = 100 * time.Millisecond

	tests := []struct {
		name string
		// second is the call that runs while the loop's flush is in flight.
		second func(ctx context.Context, tracker *PatternEffectivenessTracker) error
	}{
		{
			name: "explicit flush",
			second: func(ctx context.Context, tracker *PatternEffectivenessTracker) error {
				return tracker.flush(ctx)
			},
		},
		{
			name: "stop",
			second: func(ctx context.Context, tracker *PatternEffectivenessTracker) error {
				return tracker.Stop(ctx)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := context.Background()
				db, gate := openGatedTrackerDB(t)
				tracker := NewPatternEffectivenessTracker(db, observability.NewNoOpTracer(), nil, time.Hour, flushInterval)
				require.NoError(t, tracker.Start(ctx), "start the background loop")
				t.Cleanup(func() { _ = tracker.Stop(ctx) })

				recordOneUsage(tracker)

				// The loop's first tick takes the buffer; its commit stops at the gate.
				hold := gate.holdNextCommit()
				t.Cleanup(hold.letGo)
				time.Sleep(flushInterval)
				synctest.Wait()
				require.True(t, hold.isReached(), "the background flush must be stopped at its commit")
				require.Equal(t, 0, committedUsages(t, db), "nothing is committed while the commit is held")

				// The second flush starts while the first is in flight.
				done := make(chan error, 1)
				go func() { done <- tt.second(ctx, tracker) }()
				synctest.Wait()

				returnedEarly := false
				var earlyErr error
				select {
				case earlyErr = <-done:
					returnedEarly = true
				default:
				}
				committedAtReturn := committedUsages(t, db)

				hold.letGo()
				if !returnedEarly {
					earlyErr = <-done
				}
				synctest.Wait()

				require.NoError(t, earlyErr, "the second flush must succeed")
				assert.False(t, returnedEarly,
					"the call returned success while the flush in flight had not committed the usage recorded before it (committed usages at return: %d, want 1)",
					committedAtReturn)
				assert.Equal(t, 1, committedUsages(t, db), "the usage must be committed once both flushes are done")
			})
		})
	}
}

// A flush that waits for the flush in flight stops waiting when its context
// ends. It returns the context's error, and the flush in flight still commits.
func TestPatternEffectivenessTracker_FlushWaitEndsWithContext(t *testing.T) {
	const flushInterval = 100 * time.Millisecond

	synctest.Test(t, func(t *testing.T) {
		db, gate := openGatedTrackerDB(t)
		tracker := NewPatternEffectivenessTracker(db, observability.NewNoOpTracer(), nil, time.Hour, flushInterval)
		require.NoError(t, tracker.Start(context.Background()), "start the background loop")
		t.Cleanup(func() { _ = tracker.Stop(context.Background()) })

		recordOneUsage(tracker)

		hold := gate.holdNextCommit()
		t.Cleanup(hold.letGo)
		time.Sleep(flushInterval)
		synctest.Wait()
		require.True(t, hold.isReached(), "the background flush must be stopped at its commit")

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		done := make(chan error, 1)
		go func() { done <- tracker.flush(ctx) }()
		synctest.Wait()

		select {
		case err := <-done:
			t.Fatalf("flush returned (%v) while the flush in flight held the usage uncommitted", err)
		default:
		}

		cancel()
		err := <-done
		require.ErrorIs(t, err, context.Canceled, "the waiting flush must return its context's error")
		assert.Equal(t, 0, committedUsages(t, db), "the flush in flight is still held")

		hold.letGo()
		synctest.Wait()
		assert.Equal(t, 1, committedUsages(t, db), "the flush in flight must commit after the waiter gave up")
	})
}
