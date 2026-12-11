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
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	_ "github.com/teradata-labs/loom/internal/sqlitedriver"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/communication"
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
// then waits for release. When err is set, the commit then rolls the
// transaction back and returns err, as a commit that the database refused.
type commitHold struct {
	reached chan struct{}
	release chan struct{}
	once    sync.Once
	err     error // written before release is closed, read after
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

// failNextCommit makes the next commit on the database fail with err, without
// a stop.
func (g *commitGate) failNextCommit(err error) {
	g.holdNextCommit().letGoFailing(err)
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

// letGo lets the stopped commit continue. It is safe to call more than once;
// the first call of letGo or letGoFailing decides.
func (h *commitHold) letGo() {
	h.once.Do(func() { close(h.release) })
}

// letGoFailing lets the stopped commit continue and fail with err.
func (h *commitHold) letGoFailing(err error) {
	h.once.Do(func() {
		h.err = err
		close(h.release)
	})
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
		if h.err != nil {
			_ = tx.Tx.Rollback()
			return h.err
		}
	}
	return tx.Tx.Commit()
}

// openGatedTrackerDB creates a file database with the self-improvement schema
// and returns a handle whose commits go through the returned gate. A file is
// needed because the test reads on a second connection while a transaction is
// open, and every connection of ":memory:" is its own database.
func openGatedTrackerDB(t *testing.T) (*sql.DB, *commitGate) {
	t.Helper()
	return openGatedTrackerDBAt(t, filepath.Join(t.TempDir(), "tracker.db"))
}

// openGatedTrackerDBAt is openGatedTrackerDB for the database that dsn names.
// A test opens the same file twice with it to stand for two processes, or for
// one process before and after a restart.
func openGatedTrackerDBAt(t *testing.T, dsn string) (*sql.DB, *commitGate) {
	t.Helper()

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

// flushSpanName is the name of the span of one flush.
const flushSpanName = "metaagent.learning.pattern_tracker.flush"

// errCommitRefused stands for a commit that the database refused.
var errCommitRefused = errors.New("commit refused by the test's gate")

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

	explicitFlush := func(ctx context.Context, tracker *PatternEffectivenessTracker) error {
		return tracker.flush(ctx)
	}
	stop := func(ctx context.Context, tracker *PatternEffectivenessTracker) error {
		return tracker.Stop(ctx)
	}

	tests := []struct {
		name string
		// second is the call that runs while the loop's flush is in flight.
		second func(ctx context.Context, tracker *PatternEffectivenessTracker) error
		// inFlightFails makes the loop's commit fail when it is let go. The
		// loop has no caller to give the error to, so the second call must
		// write the usage: it is the first caller that can report on it.
		inFlightFails bool
	}{
		{name: "explicit flush", second: explicitFlush},
		{name: "stop", second: stop},
		{name: "explicit flush, the flush in flight fails", second: explicitFlush, inFlightFails: true},
		{name: "stop, the flush in flight fails", second: stop, inFlightFails: true},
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

				if tt.inFlightFails {
					hold.letGoFailing(errCommitRefused)
				} else {
					hold.letGo()
				}
				if !returnedEarly {
					earlyErr = <-done
				}
				synctest.Wait()

				require.NoError(t, earlyErr, "the second flush must succeed")
				assert.False(t, returnedEarly,
					"the call returned success while the flush in flight had not committed the usage recorded before it (committed usages at return: %d, want 1)",
					committedAtReturn)
				assert.Equal(t, 1, committedUsages(t, db), "the usage must be committed once both calls are done")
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
		tracer := observability.NewMockTracer()
		tracker := NewPatternEffectivenessTracker(db, tracer, nil, time.Hour, flushInterval)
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

		// Only the waiting flush has ended; the trace shows its wait as an error.
		ended := tracer.GetSpansByName(flushSpanName)
		require.Len(t, ended, 1, "the waiting flush must have ended its span")
		assert.Equal(t, observability.StatusError, ended[0].Status.Code, "status of the waiting flush's span")
		assert.NotContains(t, ended[0].Attributes, "restored_usages", "a flush that took nothing gives nothing back")

		hold.letGo()
		synctest.Wait()
		assert.Equal(t, 1, committedUsages(t, db), "the flush in flight must commit after the waiter gave up")
	})
}

// storedUsage is the row of pattern_effectiveness for one pattern.
type storedUsage struct {
	totalUsages, successCount, failureCount int
	successRate                             float64
	avgCostUSD                              float64
	avgLatencyMS                            int64
	errorTypes                              map[string]int
	judgePassRate, judgeAvgScore            sql.NullFloat64
	judgeCriterionScores                    map[string]float64
	llmModel                                string
}

// readStoredUsage reads the only row of patternName. It fails the test when
// the pattern has no row or more than one.
func readStoredUsage(t *testing.T, db *sql.DB, patternName string) storedUsage {
	t.Helper()
	var rows int
	require.NoError(t, db.QueryRow("SELECT COUNT(*) FROM pattern_effectiveness WHERE pattern_name = ?", patternName).Scan(&rows),
		"count the rows of %s", patternName)
	require.Equal(t, 1, rows, "%s must have one row", patternName)

	var (
		u              storedUsage
		errorTypesJSON string
		criterionJSON  sql.NullString
	)
	require.NoError(t, db.QueryRow(`
		SELECT total_usages, success_count, failure_count, success_rate, avg_cost_usd, avg_latency_ms,
		       error_types_json, judge_pass_rate, judge_avg_score, judge_criterion_scores_json, llm_model
		FROM pattern_effectiveness WHERE pattern_name = ?`, patternName).
		Scan(&u.totalUsages, &u.successCount, &u.failureCount, &u.successRate, &u.avgCostUSD, &u.avgLatencyMS,
			&errorTypesJSON, &u.judgePassRate, &u.judgeAvgScore, &criterionJSON, &u.llmModel),
		"read the row of %s", patternName)
	require.NoError(t, json.Unmarshal([]byte(errorTypesJSON), &u.errorTypes), "decode error_types_json")
	if criterionJSON.Valid {
		require.NoError(t, json.Unmarshal([]byte(criterionJSON.String), &u.judgeCriterionScores),
			"decode judge_criterion_scores_json")
	}
	return u
}

// A flush that fails must not drop the usage it took. The usage goes back to
// the buffer, the caller gets the error, and the next flush writes it together
// with the usage recorded after the failure.
func TestPatternEffectivenessTracker_FailedFlushKeepsUsage(t *testing.T) {
	tests := []struct {
		name string
		// breakStore makes the next flush fail; repair undoes it.
		breakStore func(t *testing.T, db *sql.DB, gate *commitGate)
		repair     func(t *testing.T, db *sql.DB)
		// wantErr, when set, is the error the failed flush must wrap.
		wantErr error
	}{
		{
			name:       "commit fails",
			breakStore: func(_ *testing.T, _ *sql.DB, gate *commitGate) { gate.failNextCommit(errCommitRefused) },
			repair:     func(*testing.T, *sql.DB) {},
			wantErr:    errCommitRefused,
		},
		{
			name: "insert statement fails",
			breakStore: func(t *testing.T, db *sql.DB, _ *commitGate) {
				_, err := db.Exec("ALTER TABLE pattern_effectiveness RENAME TO pattern_effectiveness_away")
				require.NoError(t, err, "move the table away")
			},
			repair: func(t *testing.T, db *sql.DB) {
				_, err := db.Exec("ALTER TABLE pattern_effectiveness_away RENAME TO pattern_effectiveness")
				require.NoError(t, err, "move the table back")
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			db, gate := openGatedTrackerDB(t)
			tracer := observability.NewMockTracer()
			tracker := NewPatternEffectivenessTracker(db, tracer, nil, time.Hour, time.Hour)

			tracker.RecordUsage(ctx, "sql.joins.optimize", "control", "sql", "agent-1",
				false, 0.01, 100*time.Millisecond, "timeout", "anthropic", "claude-3", nil)

			tt.breakStore(t, db, gate)
			err := tracker.flush(ctx)
			require.Error(t, err, "the flush must report the failed write")
			if tt.wantErr != nil {
				require.ErrorIs(t, err, tt.wantErr, "the flush must wrap the store's error")
			}
			tt.repair(t, db)
			require.Equal(t, 0, committedUsages(t, db), "the failed flush must commit nothing")

			// The trace says that the usage is held for the next flush.
			failed := tracer.GetSpansByName(flushSpanName)
			require.Len(t, failed, 1, "the failed flush must have one span")
			assert.Equal(t, observability.StatusError, failed[0].Status.Code, "status of the failed flush's span")
			assert.Equal(t, 1, failed[0].Attributes["restored_keys"], "buffer entries that went back")
			assert.Equal(t, 1, failed[0].Attributes["restored_usages"], "usages that went back")

			tracker.RecordUsage(ctx, "sql.joins.optimize", "control", "sql", "agent-1",
				true, 0.01, 100*time.Millisecond, "", "anthropic", "claude-3",
				&loomv1.EvaluateResponse{Passed: true, FinalScore: 90})

			require.NoError(t, tracker.flush(ctx), "the next flush must succeed")
			spans := tracer.GetSpansByName(flushSpanName)
			require.Len(t, spans, 2, "each flush must have its span")
			assert.Equal(t, observability.StatusOK, spans[1].Status.Code, "status of the next flush's span")
			assert.NotContains(t, spans[1].Attributes, "restored_usages", "a flush that succeeds holds nothing back")

			got := readStoredUsage(t, db, "sql.joins.optimize")
			assert.Equal(t, 2, got.totalUsages, "the row must hold the usage of the failed flush and the later one")
			assert.Equal(t, 1, got.successCount, "success count")
			assert.Equal(t, 1, got.failureCount, "failure count")
			assert.Equal(t, map[string]int{"timeout": 1}, got.errorTypes, "error types of the failed flush's usage")
			assert.True(t, got.judgePassRate.Valid, "the judge result recorded after the failure must be stored")
		})
	}
}

// A usage recorded while a flush is in flight goes to a new buffer entry. When
// that flush fails, the usage it took is merged with the new entry, and the
// values that the first usage of a window sets (the LLM model here) stay those
// of the first usage.
func TestPatternEffectivenessTracker_FailedFlushMergesWithUsageRecordedMeanwhile(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		db, gate := openGatedTrackerDB(t)
		tracker := NewPatternEffectivenessTracker(db, observability.NewNoOpTracer(), nil, time.Hour, time.Hour)

		tracker.RecordUsage(ctx, "sql.joins.optimize", "control", "sql", "agent-1",
			false, 0.01, 100*time.Millisecond, "timeout", "anthropic", "first-model",
			&loomv1.EvaluateResponse{Passed: false, FinalScore: 60, DimensionScores: map[string]float64{"safety": 0.6}})

		hold := gate.holdNextCommit()
		t.Cleanup(hold.letGo)
		done := make(chan error, 1)
		go func() { done <- tracker.flush(ctx) }()
		synctest.Wait()
		require.True(t, hold.isReached(), "the flush must be stopped at its commit")

		// Recorded while the flush is in flight: the same key, and another pattern.
		tracker.RecordUsage(ctx, "sql.joins.optimize", "control", "sql", "agent-1",
			false, 0.03, 300*time.Millisecond, "timeout", "anthropic", "later-model",
			&loomv1.EvaluateResponse{Passed: true, FinalScore: 80, DimensionScores: map[string]float64{"safety": 0.8}})
		tracker.RecordUsage(ctx, "sql.window.rank", "control", "sql", "agent-1",
			true, 0.01, 100*time.Millisecond, "", "anthropic", "later-model", nil)

		hold.letGoFailing(errCommitRefused)
		require.ErrorIs(t, <-done, errCommitRefused, "the flush must report the refused commit")
		require.Equal(t, 0, committedUsages(t, db), "the failed flush must commit nothing")

		require.NoError(t, tracker.flush(ctx), "the next flush must succeed")

		joins := readStoredUsage(t, db, "sql.joins.optimize")
		assert.Equal(t, 2, joins.totalUsages, "the usage of the failed flush and the one recorded meanwhile")
		assert.Equal(t, 2, joins.failureCount, "failure count")
		assert.Equal(t, map[string]int{"timeout": 2}, joins.errorTypes, "error types are summed")
		assert.InDelta(t, 0.02, joins.avgCostUSD, 1e-9, "the average cost is over both usages")
		assert.Equal(t, int64(200), joins.avgLatencyMS, "the average latency is over both usages")
		assert.InDelta(t, 0.5, joins.judgePassRate.Float64, 1e-9, "the judge pass rate is over both evaluations")
		assert.InDelta(t, 70.0, joins.judgeAvgScore.Float64, 1e-9, "the judge score is over both evaluations")
		assert.InDelta(t, 0.7, joins.judgeCriterionScores["safety"], 1e-9, "the criterion score is over both evaluations")
		assert.Equal(t, "first-model", joins.llmModel, "the first usage of the window sets the model")

		rank := readStoredUsage(t, db, "sql.window.rank")
		assert.Equal(t, 1, rank.totalUsages, "the pattern recorded meanwhile")
	})
}

// A metric goes to the MessageBus only for a row that is committed. A failed
// flush publishes nothing, and the retry publishes the row once.
func TestPatternEffectivenessTracker_PublishesOnlyCommittedMetrics(t *testing.T) {
	ctx := context.Background()
	db, gate := openGatedTrackerDB(t)
	bus := communication.NewMessageBus(nil, nil, nil, nil)
	t.Cleanup(func() { _ = bus.Close() })
	tracker := NewPatternEffectivenessTracker(db, observability.NewNoOpTracer(), bus, time.Hour, time.Hour)

	sub, err := bus.Subscribe(ctx, "test-subscriber", "meta.pattern.effectiveness", nil, 10)
	require.NoError(t, err, "subscribe to the metrics topic")

	recordOneUsage(tracker)

	gate.failNextCommit(errCommitRefused)
	require.ErrorIs(t, tracker.flush(ctx), errCommitRefused, "the flush must report the refused commit")
	assert.Equal(t, 0, len(sub.Channel), "a flush that committed nothing must publish nothing")

	require.NoError(t, tracker.flush(ctx), "the next flush must succeed")
	require.Len(t, sub.Channel, 1, "the committed row must be published once")
	msg := <-sub.Channel
	var metric loomv1.PatternMetric
	require.NoError(t, json.Unmarshal(msg.Payload.GetValue(), &metric), "decode the published metric")
	assert.Equal(t, int32(1), metric.TotalUsages, "the published metric is the committed row")
}

// Stop gives its caller the error of a final flush that failed.
func TestPatternEffectivenessTracker_StopReportsFailedFinalFlush(t *testing.T) {
	ctx := context.Background()
	db, gate := openGatedTrackerDB(t)
	tracker := NewPatternEffectivenessTracker(db, observability.NewNoOpTracer(), nil, time.Hour, time.Hour)
	require.NoError(t, tracker.Start(ctx), "start the background loop")

	recordOneUsage(tracker)

	gate.failNextCommit(errCommitRefused)
	require.ErrorIs(t, tracker.Stop(ctx), errCommitRefused, "Stop must report the failed final flush")
	assert.Equal(t, 0, committedUsages(t, db), "the failed flush must commit nothing")
}

// Recorders and flushes run at the same time, and some commits fail. Every
// usage must be stored exactly once; run under -race.
//
// With a pattern name of its own for every usage, each row is written by one
// successful flush. With one shared name, every flush writes the same row, so
// the row must add up over all flushes and retries.
//
// Every flusher arms a failure before its first flush (and before every
// second one after it), and a flush with an empty buffer does not commit. The
// first commit of each phase therefore always fails, with usage in it.
//
// The assertions add up over the rows, so they also hold when the clock passes
// a window boundary during the test and the shared name gets a second row.
func TestPatternEffectivenessTracker_ConcurrentRecordAndFlush(t *testing.T) {
	const (
		recorders       = 8
		usagesPerRecord = 50
		flushers        = 4
	)

	tests := []struct {
		name string
		// patternName names the pattern of usage u of recorder r.
		patternName func(r, u int) string
		// wantRows is the number of rows, 0 when it depends on the clock.
		wantRows int
	}{
		{
			name:        "a pattern name for every usage",
			patternName: func(r, u int) string { return fmt.Sprintf("pattern-%d-%d", r, u) },
			wantRows:    recorders * usagesPerRecord,
		},
		{
			name:        "one shared pattern name",
			patternName: func(int, int) string { return "shared-pattern" },
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			db, gate := openGatedTrackerDB(t)
			tracker := NewPatternEffectivenessTracker(db, observability.NewNoOpTracer(), nil, time.Hour, time.Hour)

			// phase records usages [from, to) of every recorder while the
			// flushers run, then flushes what is left.
			phase := func(from, to int) {
				recording := make(chan struct{})
				var recordWG sync.WaitGroup
				for r := range recorders {
					recordWG.Add(1)
					go func() {
						defer recordWG.Done()
						for u := from; u < to; u++ {
							// Every second usage fails and costs three times as much.
							success, cost, latency, errorType := true, 0.01, 100*time.Millisecond, ""
							if u%2 == 1 {
								success, cost, latency, errorType = false, 0.03, 300*time.Millisecond, "timeout"
							}
							tracker.RecordUsage(ctx, tt.patternName(r, u), "control", "sql", "agent-1",
								success, cost, latency, errorType, "anthropic", "claude-3", nil)
						}
					}()
				}

				var flushWG sync.WaitGroup
				unexpected := make(chan error, flushers)
				for range flushers {
					flushWG.Add(1)
					go func() {
						defer flushWG.Done()
						for pass := 1; ; pass++ {
							select {
							case <-recording:
								return
							default:
							}
							if pass%2 == 1 {
								gate.failNextCommit(errCommitRefused)
							}
							if err := tracker.flush(ctx); err != nil && !errors.Is(err, errCommitRefused) {
								unexpected <- err
								return
							}
						}
					}()
				}

				recordWG.Wait()
				close(recording)
				flushWG.Wait()
				close(unexpected)
				for err := range unexpected {
					require.NoError(t, err, "a flush failed with an error the test did not inject")
				}

				// A failure that a flusher armed and no commit took is still armed.
				_ = gate.take()
				require.NoError(t, tracker.flush(ctx), "the flush after the phase must succeed")
			}

			// Two phases, so that the usage is committed in two successful
			// flushes at least, whatever the schedule.
			phase(0, usagesPerRecord/2)
			phase(usagesPerRecord/2, usagesPerRecord)

			const usages = recorders * usagesPerRecord
			var (
				rows, total, successes, failures int
				rateSum, cost                    float64
			)
			require.NoError(t, db.QueryRow(`
				SELECT COUNT(*), COALESCE(SUM(total_usages), 0), COALESCE(SUM(success_count), 0),
				       COALESCE(SUM(failure_count), 0), COALESCE(SUM(success_rate * total_usages), 0),
				       COALESCE(SUM(avg_cost_usd * total_usages), 0)
				FROM pattern_effectiveness`).Scan(&rows, &total, &successes, &failures, &rateSum, &cost),
				"read the stored rows")
			if tt.wantRows > 0 {
				assert.Equal(t, tt.wantRows, rows, "number of rows")
			}
			assert.Equal(t, usages, total, "every usage must be stored once")
			assert.Equal(t, usages/2, successes, "every success must be stored once")
			assert.Equal(t, usages/2, failures, "every failure must be stored once")
			assert.InDelta(t, float64(usages/2), rateSum, 1e-6, "the stored success rates must give the successes")
			assert.InDelta(t, float64(usages/2)*(0.01+0.03), cost, 1e-6, "the stored average costs must give the cost of all usages")
		})
	}
}
