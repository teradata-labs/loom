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

package orchestration

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/teradata-labs/loom/pkg/observability"
	"go.uber.org/zap/zapcore"
)

// These tests call the guard on the test's own goroutine or on goroutines
// that defer it, so a guard that stopped recovering ends the test binary.
// The executor tests in agent_panic_test.go run in a child process for that
// reason; these stay in-process so the race detector and coverage see the
// guard itself.

// brokenTracer is a tracer that panics in the calls a host tracer could fail
// in, for the span of the given name.
type brokenTracer struct {
	*observability.MockTracer
	span    string
	onStart bool
	onEnd   bool
}

func (b *brokenTracer) StartSpan(ctx context.Context, name string, opts ...observability.SpanOption) (context.Context, *observability.Span) {
	if b.onStart && name == b.span {
		panic("tracer failed to start " + name)
	}
	return b.MockTracer.StartSpan(ctx, name, opts...)
}

func (b *brokenTracer) EndSpan(span *observability.Span) {
	if b.onEnd && span != nil && span.Name == b.span {
		panic("tracer failed to end " + span.Name)
	}
	b.MockTracer.EndSpan(span)
}

// frameWithANameLongEnoughThatOneHundredOfThemAreMoreTracebackTextThanTheGuardKeepsForTheLogAndTheSpan
// makes a traceback longer than maxPanicStackBytes. The runtime prints at
// most 100 frames of a deep stack, so depth alone does not: each frame must
// be long.
type frameWithANameLongEnoughThatOneHundredOfThemAreMoreTracebackTextThanTheGuardKeepsForTheLogAndTheSpan struct{}

// panicDeep panics after depth nested calls.
func (f frameWithANameLongEnoughThatOneHundredOfThemAreMoreTracebackTextThanTheGuardKeepsForTheLogAndTheSpan) panicDeep(depth int) {
	if depth == 0 {
		panic("deep panic")
	}
	f.panicDeep(depth - 1)
}

func TestRunAgentBranchWithoutPanicChangesNothing(t *testing.T) {
	t.Parallel()
	errAgent := errors.New("agent chat failed")

	tests := []struct {
		name string
		err  error
	}{
		{name: "the agent succeeds", err: nil},
		{name: "the agent returns an error", err: errAgent},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			o, logs, tracer, _ := observedOrchestrator(0)

			var gotSpan *observability.Span
			err := o.runAgentBranch(context.Background(), "parallel.task.1", "a1",
				func(ctx context.Context, span *observability.Span) error {
					gotSpan = span
					assert.Same(t, span, observability.SpanFromContext(ctx), "fn's context must carry the branch span")
					return tt.err
				})

			assert.Equal(t, tt.err, err, "fn's error must come back unchanged")
			assert.Zero(t, logs.Len(), "nothing is logged without a panic")
			spans := tracer.GetSpansByName("parallel.task.1")
			require.Len(t, spans, 1, "the branch span must end exactly once")
			assert.Same(t, gotSpan, spans[0], "fn must get the branch span")
			assert.Equal(t, observability.StatusUnset, spans[0].Status.Code, "the span's status is the executor's to set")
		})
	}
}

func TestRunAgentBranchTurnsAPanicIntoTheAgentsFailure(t *testing.T) {
	t.Parallel()
	var nilMap map[string]int

	tests := []struct {
		name      string
		panicWith func()
		wantType  string
		wantValue string // must be in the logged value
		notLogged string // must not be in the log or on the span
		stackCut  bool   // the traceback is longer than the guard keeps
	}{
		{
			name:      "a string",
			panicWith: func() { panic("index 7 of the plan is missing") },
			wantType:  "string",
			wantValue: "index 7 of the plan is missing",
		},
		{
			name:      "an error",
			panicWith: func() { panic(fmt.Errorf("provider state: %w", errors.New("closed"))) },
			wantType:  "*fmt.wrapError",
			wantValue: "provider state: closed",
		},
		{
			name:      "a runtime error",
			panicWith: func() { nilMap["k"] = 1 },
			wantType:  "runtime.plainError",
			wantValue: "assignment to entry in nil map",
		},
		{
			name:      "a credential in the value",
			panicWith: func() { panic("request failed: Authorization: Bearer " + panicValueToken) },
			wantType:  "string",
			wantValue: "request failed",
			notLogged: panicValueToken,
		},
		{
			name:      "a value longer than the preview",
			panicWith: func() { panic(strings.Repeat("p", 300) + "tail-of-a-long-prompt") },
			wantType:  "string",
			wantValue: strings.Repeat("p", observability.DefaultMaxContentLength),
			notLogged: "tail-of-a-long-prompt",
		},
		{
			name: "a stack longer than the guard keeps",
			panicWith: func() {
				frameWithANameLongEnoughThatOneHundredOfThemAreMoreTracebackTextThanTheGuardKeepsForTheLogAndTheSpan{}.panicDeep(500)
			},
			wantType:  "string",
			wantValue: "deep panic",
			stackCut:  true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			o, logs, tracer, _ := observedOrchestrator(0)

			err := o.runAgentBranch(context.Background(), "fork_join.branch.3", "a1",
				func(context.Context, *observability.Span) error {
					tt.panicWith()
					return nil
				})

			var panicked *agentPanicError
			require.ErrorAs(t, err, &panicked, "a panic must come back as the agent's failure")
			assert.Equal(t, "a1", panicked.agentID, "the failure names the agent")
			assert.Equal(t, "agent a1 panicked", err.Error(), "the error says a panic happened and holds no part of the value")

			require.Equal(t, 1, logs.Len(), "a panic is logged exactly once")
			entry := logs.All()[0]
			fields := entry.ContextMap()
			assert.Equal(t, zapcore.ErrorLevel, entry.Level, "a panic is logged at error level")
			assert.Equal(t, panicLogMessage, entry.Message, "log message")
			assert.Equal(t, "a1", fields["agent_id"], "the log names the agent")
			assert.Equal(t, "fork_join.branch.3", fields["span"], "the log names the branch")
			assert.Equal(t, "agent a1 panicked", fields["error"], "the log's error is the failure")
			assert.Equal(t, tt.wantType, fields["panic_type"], "the log has the value's Go type")
			assert.Contains(t, fields["panic"], tt.wantValue, "the log has the panic value")
			stack, _ := fields["stack"].(string)
			assert.Contains(t, stack, "panic", "the stack is taken while the panicking frames are on it")
			if tt.stackCut {
				assert.Len(t, stack, maxPanicStackBytes, "a longer traceback is cut to the bound; a shorter one means this case no longer tests the bound")
			} else {
				assert.Less(t, len(stack), maxPanicStackBytes, "the whole traceback is kept")
			}
			value, _ := fields["panic"].(string)
			assert.LessOrEqual(t, utf8.RuneCountInString(value), observability.DefaultMaxContentLength+1, "the value is bounded to the span preview length and its marker")

			spans := tracer.GetSpansByName("fork_join.branch.3")
			require.Len(t, spans, 1, "the branch span must end exactly once")
			span := spans[0]
			assert.Equal(t, observability.StatusError, span.Status.Code, "the span has error status")
			assert.Equal(t, "agent a1 panicked", span.Status.Message, "the span's message is the failure")
			assert.Equal(t, panicErrorType, span.Attributes[observability.AttrErrorType], "the span's error type marks a panic")
			assert.Equal(t, stack, span.Attributes[observability.AttrErrorStack], "the span has the logged stack")
			assert.Equal(t, value, span.Attributes[attrPanicValue], "the span has the logged value")
			assert.Equal(t, tt.wantType, span.Attributes[attrPanicType], "the span has the value's Go type")

			if tt.notLogged != "" {
				assert.NotContains(t, fmt.Sprint(fields), tt.notLogged, "must not reach the log")
				assert.NotContains(t, fmt.Sprint(span.Attributes, span.Status), tt.notLogged, "must not reach the span")
			}
		})
	}
}

// runtime.Goexit ends the goroutine and recover does not see it. The guard
// cannot return anything to the executor, but it reports the end.
func TestRunAgentBranchReportsAGoroutineEndedByGoexit(t *testing.T) {
	t.Parallel()
	o, logs, tracer, _ := observedOrchestrator(0)

	returned := false
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = o.runAgentBranch(context.Background(), "parallel.task.4", "a1",
			func(context.Context, *observability.Span) error {
				runtime.Goexit()
				return nil
			})
		returned = true
	}()
	<-done

	assert.False(t, returned, "runtime.Goexit cannot be stopped: the guard must not make the call return")
	require.Equal(t, 1, logs.Len(), "the ended goroutine is logged exactly once")
	entry := logs.All()[0]
	fields := entry.ContextMap()
	assert.Equal(t, zapcore.ErrorLevel, entry.Level, "an agent that ended without a result is logged at error level")
	assert.Equal(t, goexitLogMessage, entry.Message, "log message")
	assert.Equal(t, "a1", fields["agent_id"], "the log names the agent")
	assert.Equal(t, "agent a1 ended without a result", fields["error"], "the log's error is the failure")
	assert.Contains(t, fields["stack"], "runtime.Goexit", "the stack shows how the goroutine ended")
	assert.NotContains(t, fields, "panic", "there is no panic value to log")

	spans := tracer.GetSpansByName("parallel.task.4")
	require.Len(t, spans, 1, "the branch span must end exactly once")
	assert.Equal(t, observability.StatusError, spans[0].Status.Code, "the span has error status")
	assert.Equal(t, "agent a1 ended without a result", spans[0].Status.Message, "the span's message is the failure")
	assert.Equal(t, goexitErrorType, spans[0].Attributes[observability.AttrErrorType], "the span's error type marks the Goexit")
	assert.NotContains(t, spans[0].Attributes, attrPanicValue, "there is no panic value to record")
}

// A host tracer can panic too. The guard must hold when the branch span
// cannot be started or ended, and when it cannot be ended after the agent
// itself panicked.
func TestRunAgentBranchSurvivesAPanickingTracer(t *testing.T) {
	t.Parallel()
	const spanName = "swarm.vote.2"

	tests := []struct {
		name        string
		onStart     bool
		onEnd       bool
		agentPanics bool
		wantReports int
		wantFnRuns  bool
	}{
		{name: "the tracer panics starting the span", onStart: true, wantReports: 1, wantFnRuns: false},
		{name: "the tracer panics ending the span", onEnd: true, wantReports: 1, wantFnRuns: true},
		{name: "the agent panics, then the tracer panics ending the span", onEnd: true, agentPanics: true, wantReports: 2, wantFnRuns: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			o, logs, mock, _ := observedOrchestrator(0)
			o.tracer = &brokenTracer{MockTracer: mock, span: spanName, onStart: tt.onStart, onEnd: tt.onEnd}

			ran := false
			err := o.runAgentBranch(context.Background(), spanName, "voter",
				func(context.Context, *observability.Span) error {
					ran = true
					if tt.agentPanics {
						panic("agent panic")
					}
					return nil
				})

			var panicked *agentPanicError
			require.ErrorAs(t, err, &panicked, "a tracer panic on the agent's goroutine is the agent's failure")
			assert.Equal(t, "voter", panicked.agentID, "the failure names the agent")
			assert.Equal(t, tt.wantFnRuns, ran, "whether the agent ran")
			assert.Len(t, logs.FilterMessage(panicLogMessage).All(), tt.wantReports, "each panic is logged once")
		})
	}
}

// The restart listener's form: no caller waits for an error and the
// goroutine has no span, so the guard starts one for the report.
func TestRecoverPanicReportsInItsOwnSpanWhenTheGoroutineHasNone(t *testing.T) {
	t.Parallel()
	o, logs, tracer, _ := observedOrchestrator(0)
	ctx, parent := tracer.StartSpan(context.Background(), "workflow.iterative_pipeline")

	done := make(chan struct{})
	go func() {
		defer close(done)
		defer o.recoverPanic(panicGuard{
			failure:  errRestartListenerPanicked,
			spanName: restartListenerPanicSpan,
			ctx:      ctx,
		})
		panic("listener panic")
	}()
	<-done

	require.Equal(t, 1, logs.Len(), "the panic is logged exactly once")
	assert.Equal(t, errRestartListenerPanicked.Error(), logs.All()[0].ContextMap()["error"], "the log's error is the failure")

	spans := tracer.GetSpansByName(restartListenerPanicSpan)
	require.Len(t, spans, 1, "the report span must start and end once")
	assert.Equal(t, parent.SpanID, spans[0].ParentID, "the report span is a child of the context's span")
	assert.Equal(t, observability.StatusError, spans[0].Status.Code, "the report span has error status")
	assert.Equal(t, panicErrorType, spans[0].Attributes[observability.AttrErrorType], "the report span marks a panic")
	assert.Equal(t, observability.StatusUnset, parent.Status.Code, "the parent span, which another goroutine owns, is not written")
}

// Many branches panic at once, as agents of one run can. Run under -race.
func TestRunAgentBranchConcurrentPanics(t *testing.T) {
	t.Parallel()
	const branches = 32
	o, logs, tracer, _ := observedOrchestrator(0)

	errs := make([]error, branches)
	var wg sync.WaitGroup
	for i := range branches {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[i] = o.runAgentBranch(context.Background(), fmt.Sprintf("parallel.task.%d", i+1), fmt.Sprintf("agent-%d", i),
				func(context.Context, *observability.Span) error {
					if i%2 == 0 {
						panic(fmt.Sprintf("panic of branch %d", i))
					}
					return nil
				})
		}()
	}
	wg.Wait()

	for i, err := range errs {
		if i%2 == 0 {
			var panicked *agentPanicError
			require.ErrorAs(t, err, &panicked, "branch %d panicked", i)
			assert.Equal(t, fmt.Sprintf("agent-%d", i), panicked.agentID, "branch %d's failure names its own agent", i)
		} else {
			assert.NoError(t, err, "branch %d did not panic", i)
		}
	}
	assert.Equal(t, branches/2, logs.Len(), "each panic is logged once")
	assert.Len(t, tracer.GetSpans(), branches, "every branch span ends once")
}
