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
package llm

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

// With the limiter on, Do runs the caller's function on a goroutine of the
// limiter. A panic there that the limiter does not recover ends the test
// binary. So each test in this file runs its body in a child process (the
// pattern of pkg/luasandbox's TestCyclicHostDataIsBounded): a regression
// fails one named test with the child's output, and the binary survives.

const rateLimiterPanicChildEnv = "LOOM_LLM_RATE_LIMITER_PANIC_CHILD"

// inRateLimiterPanicChild reports whether the calling test is running in the
// child process. In the parent it re-runs the calling top-level test in a
// child, requires that the child passed, and returns false.
func inRateLimiterPanicChild(t *testing.T) bool {
	t.Helper()
	if os.Getenv(rateLimiterPanicChildEnv) == "1" {
		return true
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^"+t.Name()+"$", "-test.v") // #nosec G204 -- re-runs this test binary
	cmd.Env = append(os.Environ(), rateLimiterPanicChildEnv+"=1")
	out, err := cmd.CombinedOutput()
	text := string(out)
	if len(text) > 6000 {
		text = text[:3000] + "\n[...]\n" + text[len(text)-3000:]
	}
	require.NoError(t, err, "the test must pass in its child process (exit status 2: the process did not survive a panic):\n%s", text)
	assert.Contains(t, string(out), "--- PASS: "+t.Name(), "the child must run the test body and pass")
	return false
}

// panicTestToken stands for a credential in a panic value. It must not reach
// the limiter's log.
const panicTestToken = "not-a-real-token-0000"

// panicTestLimiter returns a limiter that admits at once, and its log.
func panicTestLimiter(t *testing.T, enabled bool) (*RateLimiter, *observer.ObservedLogs) {
	t.Helper()
	core, logs := observer.New(zapcore.DebugLevel)
	rl := NewRateLimiter(RateLimiterConfig{
		Enabled:           enabled,
		RequestsPerSecond: 1000,
		BurstCapacity:     100,
		MinDelay:          time.Millisecond,
		MaxRetries:        3,
		RetryBackoff:      time.Millisecond,
		QueueTimeout:      30 * time.Second,
		Logger:            zap.New(core),
	})
	t.Cleanup(func() { requireLimiterCloses(t, rl) })
	return rl, logs
}

// requireLimiterCloses checks that Close returns: it waits for every
// goroutine of the limiter, so a goroutine a panic left behind blocks it.
func requireLimiterCloses(t *testing.T, rl *RateLimiter) {
	t.Helper()
	closed := make(chan error, 1)
	go func() { closed <- rl.Close() }()
	select {
	case err := <-closed:
		require.NoError(t, err, "closing the limiter")
	case <-time.After(10 * time.Second):
		t.Fatal("the limiter did not close: one of its goroutines is still running")
	}
}

// requireNextCallGoesThrough checks that the limiter still serves calls and
// holds no caller in its queue.
func requireNextCallGoesThrough(t *testing.T, rl *RateLimiter) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	got, err := rl.Do(ctx, func(context.Context) (interface{}, error) { return "next", nil })
	require.NoError(t, err, "the call after the panic must go through")
	assert.Equal(t, "next", got, "the call after the panic returns its own result")
	assert.Zero(t, rl.GetMetrics().CurrentQueueDepth, "no caller is left counted in the queue")
}

// recoverFrom runs fn and returns what it panicked with, or nil.
func recoverFrom(fn func()) (recovered interface{}) {
	defer func() { recovered = recover() }()
	fn()
	return nil
}

// limiterPanicReports returns the limiter's log entries about a call that
// panicked: the ones with a "panic" field.
func limiterPanicReports(logs *observer.ObservedLogs) []observer.LoggedEntry {
	return logs.Filter(func(e observer.LoggedEntry) bool {
		_, ok := e.ContextMap()["panic"]
		return ok
	}).All()
}

// A provider that panics must look the same to its caller with the limiter on
// and with it off: the panic arrives on the caller's goroutine, with the same
// value, after one call.
func TestRateLimiterRaisesACallPanicOnTheCallersGoroutine(t *testing.T) {
	t.Parallel()
	if !inRateLimiterPanicChild(t) {
		return
	}
	errProvider := errors.New("provider state is broken")
	// A panic whose value is an error the limiter retries when it is returned.
	throttle := NewThrottleError(errors.New("API error (status 429)"), time.Millisecond)
	transient := NewTransientError(errors.New("API error (status 503)"), 503, time.Millisecond)

	values := []struct {
		name  string
		value interface{}
	}{
		{name: "a string", value: "index out of range; Authorization: Bearer " + panicTestToken},
		{name: "an error", value: errProvider},
		{name: "a throttle error", value: throttle},
		{name: "a transient error", value: transient},
	}
	for _, enabled := range []bool{true, false} {
		for _, tt := range values {
			t.Run(fmt.Sprintf("limiter on=%t/%s", enabled, tt.name), func(t *testing.T) {
				rl, logs := panicTestLimiter(t, enabled)
				var calls atomic.Int32
				var result interface{}
				var err error

				recovered := recoverFrom(func() {
					result, err = rl.Do(context.Background(), func(context.Context) (interface{}, error) {
						calls.Add(1)
						panic(tt.value)
					})
				})

				require.NotNil(t, recovered, "the panic must arrive on the caller's goroutine, not come back as (%v, %v)", result, err)
				assert.True(t, recovered == tt.value, "the caller recovers the value the call panicked with, got %T", recovered)
				assert.Equal(t, int32(1), calls.Load(), "a call that panicked is not retried")

				reports := limiterPanicReports(logs)
				if enabled {
					require.Len(t, reports, 1, "the limiter logs the panic of its goroutine once")
					fields := reports[0].ContextMap()
					assert.Equal(t, zapcore.ErrorLevel, reports[0].Level, "a panic is logged at error level")
					assert.Equal(t, fmt.Sprintf("%T", tt.value), fields["panic_type"], "the log has the value's Go type")
					assert.Contains(t, fields["stack"], "TestRateLimiterRaisesACallPanicOnTheCallersGoroutine", "the stack is the limiter goroutine's, with the frame that panicked")
					assert.NotContains(t, fmt.Sprint(fields), panicTestToken, "a credential in the panic value must not reach the log")
				} else {
					assert.Empty(t, reports, "with the limiter off the call runs on the caller's goroutine and the limiter logs nothing")
				}

				requireNextCallGoesThrough(t, rl)
			})
		}
	}
}

// Callers that share one limiter each get their own call's outcome, and the
// limiter keeps serving. Run under -race.
func TestRateLimiterConcurrentCallPanics(t *testing.T) {
	t.Parallel()
	if !inRateLimiterPanicChild(t) {
		return
	}
	const callers = 24
	rl, logs := panicTestLimiter(t, true)

	recovered := make([]interface{}, callers)
	results := make([]interface{}, callers)
	var wg sync.WaitGroup
	for i := range callers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			recovered[i] = recoverFrom(func() {
				results[i], _ = rl.Do(context.Background(), func(context.Context) (interface{}, error) {
					if i%2 == 0 {
						panic(fmt.Sprintf("panic of caller %d", i))
					}
					return i, nil
				})
			})
		}()
	}
	wg.Wait()

	for i := range callers {
		if i%2 == 0 {
			assert.Equal(t, fmt.Sprintf("panic of caller %d", i), recovered[i], "caller %d recovers its own call's panic", i)
		} else {
			assert.Nil(t, recovered[i], "caller %d's call did not panic", i)
			assert.Equal(t, i, results[i], "caller %d gets its own result", i)
		}
	}
	assert.Len(t, limiterPanicReports(logs), callers/2, "each panic is logged once")
	requireNextCallGoesThrough(t, rl)
}

// A caller whose context ended has left Do before its call panics. Nobody is
// left to raise the panic on, so the limiter's log entry is its only record.
func TestRateLimiterCallPanicAfterTheCallerLeft(t *testing.T) {
	t.Parallel()
	if !inRateLimiterPanicChild(t) {
		return
	}
	rl, logs := panicTestLimiter(t, true)
	started := make(chan struct{})
	release := make(chan struct{})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		<-started
		cancel()
	}()
	_, err := rl.Do(ctx, func(context.Context) (interface{}, error) {
		close(started)
		<-release
		panic("late panic; Authorization: Bearer " + panicTestToken)
	})
	require.ErrorIs(t, err, context.Canceled, "the caller leaves with its context's error")

	close(release)
	require.Eventually(t, func() bool { return len(limiterPanicReports(logs)) == 1 },
		10*time.Second, 5*time.Millisecond, "the limiter must log the panic that had no caller to go to")
	report := limiterPanicReports(logs)[0]
	fields := report.ContextMap()
	assert.Equal(t, zapcore.ErrorLevel, report.Level, "a panic is logged at error level")
	assert.Contains(t, fields["panic"], "late panic", "the log keeps the panic value for the operator")
	assert.NotContains(t, fmt.Sprint(fields), panicTestToken, "a credential in the panic value must not reach the log")

	requireNextCallGoesThrough(t, rl)
}

// A call that ends its goroutine with runtime.Goexit ends the caller's
// goroutine, as it does with the limiter off. The caller must not wait for a
// result that never comes.
func TestRateLimiterCallGoexitEndsTheCallersGoroutine(t *testing.T) {
	t.Parallel()
	if !inRateLimiterPanicChild(t) {
		return
	}
	for _, enabled := range []bool{true, false} {
		t.Run(fmt.Sprintf("limiter on=%t", enabled), func(t *testing.T) {
			rl, _ := panicTestLimiter(t, enabled)

			var returned atomic.Bool
			ended := make(chan struct{})
			go func() {
				defer close(ended)
				_, _ = rl.Do(context.Background(), func(context.Context) (interface{}, error) {
					runtime.Goexit()
					return nil, nil
				})
				returned.Store(true)
			}()

			select {
			case <-ended:
			case <-time.After(10 * time.Second):
				t.Fatal("the caller is still waiting in Do for a call that ended its goroutine")
			}
			assert.False(t, returned.Load(), "Do must not return: the caller's goroutine ends, as with the limiter off")

			requireNextCallGoesThrough(t, rl)
		})
	}
}
