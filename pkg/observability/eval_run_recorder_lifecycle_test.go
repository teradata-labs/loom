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
package observability

import (
	"context"
	"errors"
	"math"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/teradata-labs/loom/pkg/observability/storage"
	"go.uber.org/zap"
)

// gatedStorage wraps a Storage, records the order of the calls that matter for
// shutdown, and can hold the first CreateEvalRun, CreateEval or
// CalculateEvalMetrics call until released. Later calls are never held, so a
// call that does not wait for the held one runs through.
type gatedStorage struct {
	storage.Storage

	mu     sync.Mutex
	events []string

	holdRun, holdEval, holdCalc bool
	entered                     chan string
	release                     chan struct{}
	releaseAll                  func()
	heldRun, heldEval, heldCalc atomic.Bool
}

func newGatedStorage(inner storage.Storage) *gatedStorage {
	g := &gatedStorage{Storage: inner, entered: make(chan string, 4), release: make(chan struct{})}
	g.releaseAll = sync.OnceFunc(func() { close(g.release) })
	return g
}

func (g *gatedStorage) record(event string) {
	g.mu.Lock()
	g.events = append(g.events, event)
	g.mu.Unlock()
}

func (g *gatedStorage) eventLog() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]string(nil), g.events...)
}

func (g *gatedStorage) hold(enabled bool, held *atomic.Bool, name string) {
	if !enabled || !held.CompareAndSwap(false, true) {
		return
	}
	g.entered <- name
	<-g.release
}

func (g *gatedStorage) CreateEval(ctx context.Context, eval *storage.Eval) error {
	g.hold(g.holdEval, &g.heldEval, "create_eval")
	g.record("create_eval")
	return g.Storage.CreateEval(ctx, eval)
}

func (g *gatedStorage) CreateEvalRun(ctx context.Context, run *storage.EvalRun) error {
	g.hold(g.holdRun, &g.heldRun, "create_eval_run")
	err := g.Storage.CreateEvalRun(ctx, run)
	g.record("create_eval_run")
	return err
}

func (g *gatedStorage) CalculateEvalMetrics(ctx context.Context, evalID string) (*storage.EvalMetrics, error) {
	g.hold(g.holdCalc, &g.heldCalc, "calculate_metrics")
	m, err := g.Storage.CalculateEvalMetrics(ctx, evalID)
	g.record("calculate_metrics")
	return m, err
}

func (g *gatedStorage) Close() error {
	g.record("close")
	return g.Storage.Close()
}

func newGatedRecorder(t *testing.T, flush time.Duration) (*EvalRunRecorder, *gatedStorage) {
	t.Helper()
	r, err := NewEvalRunRecorder(&EmbeddedConfig{StorageType: "memory", FlushInterval: flush}, zap.NewNop())
	if err != nil {
		t.Fatalf("NewEvalRunRecorder: %v", err)
	}
	g := newGatedStorage(r.storage)
	r.storage = g
	// A failing test stops before it releases a held call; release it first
	// so Close does not wait on it forever.
	t.Cleanup(func() {
		g.releaseAll()
		_ = r.Close()
	})
	return r, g
}

func mustRecord(t *testing.T, r *EvalRunRecorder, name string) {
	t.Helper()
	if err := r.Record(endedSpan(name)); err != nil {
		t.Fatalf("Record(%s): %v", name, err)
	}
}

func endedSpan(name string) *Span {
	return &Span{SpanID: name, Name: name, StartTime: time.Now(), Attributes: map[string]interface{}{}}
}

// indexOf returns the position of the last occurrence of event, or -1.
func indexOf(events []string, event string) int {
	last := -1
	for i, e := range events {
		if e == event {
			last = i
		}
	}
	return last
}

func waitClosed(t *testing.T, done <-chan struct{}, want bool, msg string) {
	t.Helper()
	select {
	case <-done:
		if !want {
			t.Fatal(msg)
		}
	case <-time.After(200 * time.Millisecond):
		if want {
			t.Fatal(msg)
		}
	}
}

func TestEvalRunRecorder_CloseWaitsForInFlightRecord(t *testing.T) {
	r, g := newGatedRecorder(t, 0)
	mustRecord(t, r, "first") // creates the evals row
	g.holdRun = true

	recorded := make(chan error, 1)
	go func() {
		recorded <- r.Record(endedSpan("in-flight"))
	}()
	<-g.entered

	closed := make(chan struct{})
	go func() {
		_ = r.Close()
		close(closed)
	}()
	waitClosed(t, closed, false, "Close returned while a Record write was in flight")

	g.releaseAll()
	if err := <-recorded; err != nil {
		t.Fatalf("Record accepted before Close: %v", err)
	}
	<-closed

	ev := g.eventLog()
	if run, calc, cl := indexOf(ev, "create_eval_run"), indexOf(ev, "calculate_metrics"), indexOf(ev, "close"); run >= calc || calc >= cl {
		t.Fatalf("want the in-flight row, then the final metrics, then storage close; got %v", ev)
	}
}

func TestEvalRunRecorder_CloseWaitsForPeriodicFlush(t *testing.T) {
	r, g := newGatedRecorder(t, 5*time.Millisecond)
	g.holdCalc = true
	mustRecord(t, r, "first")
	<-g.entered // the flush loop is inside CalculateEvalMetrics

	closed := make(chan struct{})
	go func() {
		_ = r.Close()
		close(closed)
	}()
	waitClosed(t, closed, false, "Close returned while a periodic flush was in flight")

	g.releaseAll()
	<-closed

	ev := g.eventLog()
	if indexOf(ev, "close") != len(ev)-1 {
		t.Fatalf("storage must close after every metrics call; got %v", ev)
	}
}

func TestEvalRunRecorder_EvalCreationDoesNotBlockEvalIDAccess(t *testing.T) {
	r, g := newGatedRecorder(t, 0)
	g.holdEval = true

	go func() { _ = r.Record(endedSpan("first")) }()
	<-g.entered // the evals row write is in progress

	done := make(chan struct{})
	go func() {
		_ = r.CurrentEvalID()
		r.SetEvalID("eval-from-caller")
		close(done)
	}()
	waitClosed(t, done, true, "CurrentEvalID/SetEvalID waited on the evals row write")
	g.releaseAll()
}

func TestEvalRunRecorder_NoCallsAfterClose(t *testing.T) {
	r, g := newGatedRecorder(t, 0)
	mustRecord(t, r, "first")
	if err := r.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	before := len(g.eventLog())

	if err := r.Record(endedSpan("late")); !errors.Is(err, ErrRecorderClosed) {
		t.Fatalf("Record after Close = %v, want ErrRecorderClosed", err)
	}
	if err := r.Flush(context.Background()); err != nil {
		t.Fatalf("Flush after Close: %v", err)
	}
	if err := r.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	if after := g.eventLog(); len(after) != before {
		t.Fatalf("storage used after Close: %v", after[before:])
	}
}

func TestSpanToEvalRun_TokenCount(t *testing.T) {
	tests := []struct {
		name  string
		attrs map[string]interface{}
		want  int32
	}{
		{name: "int", attrs: map[string]interface{}{"llm.tokens.total": 120}, want: 120},
		{name: "int32", attrs: map[string]interface{}{"llm.tokens.total": int32(121)}, want: 121},
		{name: "float64 from JSON", attrs: map[string]interface{}{"llm.tokens.total": float64(123)}, want: 123},
		{name: "token_count fallback int", attrs: map[string]interface{}{"token_count": 124}, want: 124},
		{name: "token_count fallback int32", attrs: map[string]interface{}{"token_count": int32(126)}, want: 126},
		{name: "total wins over token_count", attrs: map[string]interface{}{"llm.tokens.total": 125, "token_count": 1}, want: 125},
		{name: "clamped", attrs: map[string]interface{}{"llm.tokens.total": float64(math.MaxInt64)}, want: math.MaxInt32},
		{name: "absent", attrs: map[string]interface{}{}, want: 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			run := spanToEvalRun(&Span{SpanID: "s", Attributes: tt.attrs}, "eval")
			if run.TokenCount != tt.want {
				t.Fatalf("TokenCount = %d, want %d", run.TokenCount, tt.want)
			}
		})
	}
}

// TestEvalRunRecorder_StorageFailureIsReturned: a Record accepted while open
// whose write fails reports the storage error.
func TestEvalRunRecorder_StorageFailureIsReturned(t *testing.T) {
	r, err := NewEvalRunRecorder(&EmbeddedConfig{StorageType: "memory"}, zap.NewNop())
	if err != nil {
		t.Fatalf("NewEvalRunRecorder: %v", err)
	}
	r.storage = failingRunStorage{r.storage}
	defer func() { _ = r.Close() }()
	if err := r.Record(endedSpan("x")); err == nil || errors.Is(err, ErrRecorderClosed) {
		t.Fatalf("Record = %v, want the storage error", err)
	}
}

// countingStorage counts eval_runs writes that succeeded and flags a write
// that reaches it after Close.
type countingStorage struct {
	storage.Storage
	stored      atomic.Int64
	closed      atomic.Bool
	afterClosed atomic.Int64
}

func (c *countingStorage) CreateEvalRun(ctx context.Context, run *storage.EvalRun) error {
	if c.closed.Load() {
		c.afterClosed.Add(1)
	}
	if err := c.Storage.CreateEvalRun(ctx, run); err != nil {
		return err
	}
	c.stored.Add(1)
	return nil
}

func (c *countingStorage) Close() error {
	c.closed.Store(true)
	return c.Storage.Close()
}

// TestEvalRunRecorder_RecordRacingClose: every Record that returns nil was
// written before the storage closed, every other one reports
// ErrRecorderClosed, and Flush and Close stay safe while racing.
func TestEvalRunRecorder_RecordRacingClose(t *testing.T) {
	r, err := NewEvalRunRecorder(&EmbeddedConfig{StorageType: "memory", FlushInterval: time.Millisecond}, zap.NewNop())
	if err != nil {
		t.Fatalf("NewEvalRunRecorder: %v", err)
	}
	cs := &countingStorage{Storage: r.storage}
	r.storage = cs

	const workers, perWorker = 8, 50
	var accepted, rejected atomic.Int64
	var wg sync.WaitGroup
	start := make(chan struct{})
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			for i := 0; i < perWorker; i++ {
				switch err := r.Record(endedSpan("s")); {
				case err == nil:
					accepted.Add(1)
				case errors.Is(err, ErrRecorderClosed):
					rejected.Add(1)
				default:
					t.Errorf("Record: %v", err)
				}
				if err := r.Flush(context.Background()); err != nil {
					t.Errorf("Flush: %v", err)
				}
			}
		}()
	}
	close(start)
	time.Sleep(time.Millisecond)
	closeErrs := make(chan error, 2)
	go func() { closeErrs <- r.Close() }()
	go func() { closeErrs <- r.Close() }()
	wg.Wait()
	for i := 0; i < 2; i++ {
		if err := <-closeErrs; err != nil {
			t.Errorf("Close: %v", err)
		}
	}

	if got := accepted.Load() + rejected.Load(); got != workers*perWorker {
		t.Fatalf("accounted for %d of %d Record calls", got, workers*perWorker)
	}
	if cs.stored.Load() != accepted.Load() {
		t.Errorf("stored %d rows, %d Record calls returned nil", cs.stored.Load(), accepted.Load())
	}
	if n := cs.afterClosed.Load(); n != 0 {
		t.Errorf("%d writes reached storage after it closed", n)
	}
	if err := r.Flush(context.Background()); err != nil {
		t.Errorf("Flush after Close = %v, want nil", err)
	}
}
