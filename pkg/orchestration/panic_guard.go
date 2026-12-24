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

	"github.com/teradata-labs/loom/pkg/observability"
	"go.uber.org/zap"
)

// Panic containment for the goroutines this package starts.
//
// A panic on a goroutine an executor started is not on the caller's
// goroutine, so no recover of the host can catch it: the process ends, and a
// host that serves many runs loses all of them. Every such goroutine
// therefore defers recoverPanic, the only recover in this package.
//
// What a recovered panic leaves behind:
//   - the caller gets an error that says a panic happened and names the
//     agent. It never holds the panic value, which can be a prompt or a
//     secret, because the executors copy a failed agent's error into results,
//     merged output and progress messages;
//   - the log gets one error-level entry with the panic's Go type, its value
//     and the stack;
//   - the goroutine's span gets error status, the same value and the stack.
//
// The value is logged, as pkg/server does (zap.Any("panic", r)) and as
// pkg/luasandbox keeps it in the detail meant for server logs. Here it first
// passes observability.RedactPreview, the bounded preview spans already use:
// recognized credentials and PII are removed and at most
// observability.DefaultMaxContentLength runes are kept.
//
// runtime.Goexit also ends a goroutine without a result, and recover does not
// see it. The goroutine cannot be kept, so nothing can be returned to the
// executor. The guard reports it (one error-level log entry, error status on
// the span), and each executor presets the agent's slot to an
// *agentNoResultError before it runs the agent, as pkg/agent's dispatchBatch
// does for a tool.

const (
	// panicLogMessage is the message of the one log entry a recovered panic
	// produces.
	panicLogMessage = "Recovered a panic on a workflow goroutine"

	// panicErrorType is the error.type attribute of a span that ended in a
	// panic. Spans that ended in an ordinary error have "error".
	panicErrorType = "panic"

	// goexitLogMessage is the message of the one log entry for an agent's
	// goroutine that ended through runtime.Goexit, and goexitErrorType is the
	// error.type attribute of its span.
	goexitLogMessage = "A workflow goroutine ended without returning (runtime.Goexit)"
	goexitErrorType  = "goexit"

	// attrPanicValue is the span attribute that holds the redacted, bounded
	// panic value; attrPanicType holds the value's Go type.
	attrPanicValue = "panic.value"
	attrPanicType  = "panic.type"

	// maxPanicStackBytes bounds the stack kept for the log and the span. The
	// panicking frames are at the top, so a deeper stack loses its far end.
	maxPanicStackBytes = 16 << 10

	// restartListenerPanicSpan is the span started to report a panic of the
	// iterative pipeline's restart listener, which has no span of its own.
	restartListenerPanicSpan = "iterative.restart_listener.panic"
)

// errRestartListenerPanicked is the failure logged and traced when the
// iterative pipeline's restart listener panics. No caller receives it: the
// run goes on without restart coordination.
var errRestartListenerPanicked = errors.New("restart listener panicked")

// agentPanicError is the failure of an agent whose goroutine panicked. It
// names the agent and never holds the panic value. The executors wrap it with
// %w, so errors.As finds it in a failed run's error.
type agentPanicError struct {
	agentID string
}

// Error implements error.
func (e *agentPanicError) Error() string {
	return fmt.Sprintf("agent %s panicked", e.agentID)
}

// agentNoResultError is the failure of an agent whose goroutine ended without
// returning a result or an error, which is what runtime.Goexit does. The
// executors preset it for each agent and wrap it with %w.
type agentNoResultError struct {
	agentID string
}

// Error implements error.
func (e *agentNoResultError) Error() string {
	return fmt.Sprintf("agent %s ended without a result", e.agentID)
}

// panicGuard describes one guarded goroutine to recoverPanic.
type panicGuard struct {
	// failure is the error a recovered panic turns into: stored in *out,
	// logged, and recorded on the span. It must not hold the panic value.
	failure error
	// out receives failure. Nil when no caller waits for an error.
	out *error
	// fields identify the goroutine in the log entry.
	fields []zap.Field

	// Where the panic goes in the trace. With neither set it is only logged.
	//
	// span is the open span the guarded goroutine owns; the panic is
	// recorded on it and the owner ends it.
	span *observability.Span
	// spanName is for a goroutine with no span of its own: a span of this
	// name is started under ctx for the report and ended at once. ctx must
	// be set when spanName is.
	spanName string
	ctx      context.Context

	// returned and noResult make the guard report a goroutine that ends
	// through runtime.Goexit. returned points at a flag that the guarded
	// function sets once its work has returned. When the guard runs with no
	// panic and the flag still false, the goroutine is ending that way, and
	// noResult is logged and recorded on the span. Nil returned: not checked.
	returned *bool
	noResult error
}

// recoverPanic turns a panic of the goroutine it is deferred on into g.failure
// and reports it. It must be deferred directly (defer o.recoverPanic(g)):
// recover works only in the deferred function itself. For a goroutine that
// ends through runtime.Goexit it reports g.noResult (see panicGuard.returned).
// Otherwise it does nothing.
//
// The parallel, fork-join and swarm executors reach it through
// runAgentBranch; the iterative pipeline's restart listener defers it itself.
func (o *Orchestrator) recoverPanic(g panicGuard) {
	r := recover()
	if r == nil {
		if g.returned != nil && !*g.returned {
			o.reportGoroutineEnd(g, g.noResult, goexitLogMessage, goexitErrorType, nil, nil)
		}
		return
	}
	// Set the caller's error first: if the report below panics too, the
	// caller still sees a failure and not a success.
	if g.out != nil {
		*g.out = g.failure
	}

	valueType := fmt.Sprintf("%T", r)
	value := observability.RedactPreview(fmt.Sprintf("%v", r))
	o.reportGoroutineEnd(g, g.failure, panicLogMessage, panicErrorType,
		[]zap.Field{zap.String("panic_type", valueType), zap.String("panic", value)},
		map[string]string{attrPanicValue: value, attrPanicType: valueType})
}

// reportGoroutineEnd writes the one error-level log entry and the span record
// for a guarded goroutine that ended in a panic or through runtime.Goexit.
// recoverPanic calls it from the deferred call, before the stack unwinds, so
// the frames that ended the goroutine are still on the stack it captures.
func (o *Orchestrator) reportGoroutineEnd(g panicGuard, failure error, message, errorType string, logFields []zap.Field, spanAttrs map[string]string) {
	buf := make([]byte, maxPanicStackBytes)
	stack := string(buf[:runtime.Stack(buf, false)])

	fields := make([]zap.Field, 0, len(g.fields)+len(logFields)+2)
	fields = append(fields, g.fields...)
	fields = append(fields, zap.Error(failure))
	fields = append(fields, logFields...)
	fields = append(fields, zap.String("stack", stack))
	o.logger.Error(message, fields...)

	span := g.span
	if span == nil && g.spanName != "" {
		_, span = o.tracer.StartSpan(g.ctx, g.spanName)
		defer o.tracer.EndSpan(span)
	}
	if span != nil {
		span.RecordError(failure)
		span.SetAttribute(observability.AttrErrorType, errorType)
		span.SetAttribute(observability.AttrErrorStack, stack)
		for k, v := range spanAttrs {
			span.SetAttribute(k, v)
		}
	}
}

// runAgentBranch runs fn, the work of one agent in a pattern that gives each
// agent its own goroutine (a parallel task, a fork-join branch, an
// independent swarm vote), under a span named spanName, and returns fn's
// error.
//
// A panic in fn or in the tracer becomes the agent's failure, an
// *agentPanicError, so the pattern ends the way it ends when the agent
// returns an error. The span still ends, with the panic recorded on it. See
// recoverPanic for what is logged.
//
// A goroutine that ends through runtime.Goexit does not return from here, so
// the executor gets nothing back: the guard logs it and records it on the
// span, and the executor must preset the agent's slot to an
// *agentNoResultError before the call.
func (o *Orchestrator) runAgentBranch(
	ctx context.Context,
	spanName string,
	agentID string,
	fn func(ctx context.Context, span *observability.Span) error,
) (err error) {
	guard := panicGuard{
		failure: &agentPanicError{agentID: agentID},
		out:     &err,
		fields:  []zap.Field{zap.String("agent_id", agentID), zap.String("span", spanName)},
	}
	// Outer guard, deferred first so it runs last: a panic of the tracer
	// while it starts or ends the span, or of the inner guard's own report.
	// It does not touch the tracer.
	defer o.recoverPanic(guard)

	ctx, span := o.tracer.StartSpan(ctx, spanName)
	defer o.tracer.EndSpan(span)

	// Inner guard: it runs before the span ends, so the panic is on the span
	// when the tracer exports it. It also reports runtime.Goexit, which
	// leaves returned false.
	returned := false
	guard.span = span
	guard.returned = &returned
	guard.noResult = &agentNoResultError{agentID: agentID}
	defer o.recoverPanic(guard)

	err = fn(ctx, span)
	returned = true
	return err
}
