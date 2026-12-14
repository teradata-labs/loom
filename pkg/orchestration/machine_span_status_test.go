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
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/observability"
	"github.com/teradata-labs/loom/pkg/shuttle"
)

// oneGatedStep is a machine whose one step runs the tool "work". With gate,
// a person decides at that step before the run ends.
func oneGatedStep(id string, gate *loomv1.HITLGate) *loomv1.WorkflowPattern {
	p := wrap(&loomv1.StateMachinePattern{EntryState: "RUN", States: map[string]*loomv1.WorkflowState{
		"RUN": {Body: &loomv1.WorkflowState_Tool{Tool: &loomv1.ToolState{Tool: "work"}},
			HitlGate: gate, Route: map[string]*loomv1.Transition{"done": to("FIN")}},
		"FIN": {Terminal: true},
	}})
	p.WorkflowId = id
	return p
}

// machineSpan is the one span of name in the tracer.
func machineSpan(t *testing.T, tracer *observability.MockTracer, name string) *observability.Span {
	t.Helper()
	spans := tracer.GetSpansByName(name)
	require.Len(t, spans, 1, "one %s span", name)
	return spans[0]
}

// A machine's own span (workflow.state_machine) follows the rule of the
// workflow.execution span above it: a park leaves it unset and carries
// workflow.suspended, and every other error the walk ends on marks it.
// Before, the span was marked only for the engine's own refusals, so a run
// ended by its deadline (the --timeout of `looms workflow run`) or by a
// person's rejection showed a machine span with no error under a
// workflow.execution span that had one.
func TestAMachinesSpanIsMarkedWithTheErrorItsWalkEndedOn(t *testing.T) {
	t.Parallel()
	done := func(context.Context, string, map[string]interface{}) (*shuttle.Result, error) {
		return &shuttle.Result{Success: true, Data: `{"signal":"done"}`}, nil
	}
	reject := func() HITLHandler {
		return &scriptedHITLHandler{decisions: []*loomv1.GateDecision{{Action: loomv1.GateAction_GATE_ACTION_REJECT, Feedback: "not this one"}}}
	}
	for _, tc := range []struct {
		name string
		gate *loomv1.HITLGate
		// handler answers the gate; nil parks the run there.
		handler func() HITLHandler
		// tool runs the step; ends is the call that ends the run's context.
		tool func(ends context.CancelFunc) toolExecutorFunc
		// timeout bounds the run's context; 0 is no bound.
		timeout time.Duration
		// wantErr is the error the run ends on; nil is a run that reaches
		// its terminal or parks.
		wantErr error
		parked  bool
		marked  bool
	}{
		{name: "a run that reaches its terminal",
			tool: func(context.CancelFunc) toolExecutorFunc { return done }},
		{name: "a run that parks at a gate", gate: &loomv1.HITLGate{}, parked: true,
			tool: func(context.CancelFunc) toolExecutorFunc { return done }},
		{name: "a run whose deadline passes while a step runs", timeout: 20 * time.Millisecond,
			tool: func(context.CancelFunc) toolExecutorFunc {
				return func(ctx context.Context, _ string, _ map[string]interface{}) (*shuttle.Result, error) {
					<-ctx.Done()
					return nil, ctx.Err()
				}
			},
			wantErr: context.DeadlineExceeded, marked: true},
		{name: "a run cancelled after a step that succeeded",
			tool: func(ends context.CancelFunc) toolExecutorFunc {
				return func(ctx context.Context, name string, params map[string]interface{}) (*shuttle.Result, error) {
					ends()
					return done(ctx, name, params)
				}
			},
			wantErr: context.Canceled, marked: true},
		{name: "a run a person rejects at a gate", gate: &loomv1.HITLGate{}, handler: reject,
			tool:    func(context.CancelFunc) toolExecutorFunc { return done },
			wantErr: &GateRejected{}, marked: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx, ends := context.WithCancel(context.Background())
			defer ends()
			if tc.timeout > 0 {
				var stop context.CancelFunc
				ctx, stop = context.WithTimeout(ctx, tc.timeout)
				defer stop()
			}
			tracer := observability.NewMockTracer()
			cfg := Config{PatternPolicy: PatternPolicy{Operator: true}, Logger: zaptest.NewLogger(t),
				Tracer: tracer, ToolExecutor: tc.tool(ends)}
			if tc.handler != nil {
				cfg.HITLHandler = tc.handler()
			}
			_, err := NewOrchestrator(cfg).ExecutePattern(ctx, oneGatedStep("span-run", tc.gate))

			var parked *WorkflowSuspended
			var rejected *GateRejected
			switch {
			case tc.parked:
				require.ErrorAs(t, err, &parked, "precondition: the run parks")
			case tc.wantErr == nil:
				require.NoError(t, err, "precondition: the run reaches its terminal")
			case errors.As(tc.wantErr, &rejected):
				require.ErrorAs(t, err, &rejected, "precondition: the run ends on the person's rejection")
			default:
				require.ErrorIs(t, err, tc.wantErr, "precondition: the run ends on the error of this case")
			}

			for _, name := range []string{"workflow.state_machine", observability.SpanWorkflowExecution} {
				span := machineSpan(t, tracer, name)
				if tc.marked {
					assert.Equal(t, observability.StatusError, span.Status.Code, "%s is marked with the failure", name)
					assert.Equal(t, err.Error(), span.Status.Message, "%s says why the run ended", name)
				} else {
					assert.NotEqual(t, observability.StatusError, span.Status.Code, "%s is not marked as a failure", name)
				}
				_, suspended := span.Attributes["workflow.suspended"]
				assert.Equal(t, tc.parked, suspended, "only a park carries workflow.suspended on %s", name)
			}
		})
	}
}

// A resumed walk's span (workflow.state_machine.resume) follows the same
// rule: a resume whose context has ended marks it, an approval that takes
// the run to its terminal leaves it unset. (A rejection given to
// ResumeWorkflow runs nothing and opens no span: the orchestrator logs it.)
func TestAResumedMachinesSpanIsMarkedWithTheErrorItsWalkEndedOn(t *testing.T) {
	t.Parallel()
	done := toolExecutorFunc(func(context.Context, string, map[string]interface{}) (*shuttle.Result, error) {
		return &shuttle.Result{Success: true, Data: `{"signal":"done"}`}, nil
	})
	for _, tc := range []struct {
		name string
		// ended is a resume whose context is cancelled before it starts.
		ended bool
	}{
		{name: "an approval that takes the run to its terminal"},
		{name: "an approval on a context that has ended", ended: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			pattern := oneGatedStep("span-resume", &loomv1.HITLGate{})
			first := NewOrchestrator(Config{PatternPolicy: PatternPolicy{Operator: true}, Logger: zaptest.NewLogger(t),
				Tracer: observability.NewNoOpTracer(), ToolExecutor: done})
			_, err := first.ExecutePattern(context.Background(), pattern)
			var parked *WorkflowSuspended
			require.ErrorAs(t, err, &parked, "precondition: the run parks at its gate")

			ctx, ends := context.WithCancel(context.Background())
			defer ends()
			if tc.ended {
				ends()
			}
			tracer := observability.NewMockTracer()
			orch := NewOrchestrator(Config{PatternPolicy: PatternPolicy{Operator: true}, Logger: zaptest.NewLogger(t),
				Tracer: tracer, ToolExecutor: done})
			_, err = orch.ResumeWorkflow(ctx, pattern, parked.Checkpoint, approve())

			span := machineSpan(t, tracer, "workflow.state_machine.resume")
			if tc.ended {
				require.ErrorIs(t, err, context.Canceled, "precondition: the resumed walk ends on its context")
				var refused *NotWalkable
				require.False(t, errors.As(err, &refused), "precondition: the resume was not refused before its walk")
				assert.Equal(t, observability.StatusError, span.Status.Code, "the resume's span is marked with the failure")
				assert.Equal(t, err.Error(), span.Status.Message, "the resume's span says why the run ended")
			} else {
				require.NoError(t, err, "precondition: the resumed run reaches its terminal")
				assert.NotEqual(t, observability.StatusError, span.Status.Code, "the resume's span is not marked as a failure")
			}
			_, suspended := span.Attributes["workflow.suspended"]
			assert.False(t, suspended, "a run that ended is not marked as parked")
		})
	}
}
