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

package server

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/orchestration"
)

// parkedAt is the error the engine returns for a run that parked at state
// for reason, as ExecuteWorkflow receives it.
func parkedAt(state string, reason loomv1.SuspendReason, stepError string) error {
	return fmt.Errorf("orchestrator execution failed: %w", &orchestration.WorkflowSuspended{Checkpoint: &loomv1.WorkflowCheckpoint{
		WorkflowId:    "run-7",
		StatePath:     []string{state},
		SuspendReason: reason,
		Error:         stepError,
	}})
}

// looms serve keeps no checkpoint and has no resume path. A run that parks
// (a gate, a cost ceiling, a transition bound, a step that could not run, a
// wait state whose time has not come) is not an internal error of the
// server: workflowFailure answers
// FailedPrecondition, and the status says that the run parked, where, that
// it cannot be resumed on this host, and how to run it so that it can. The
// park is logged at Warn with the execution id and the run id, and not as an
// error. The two refusals that end a walk where it would have parked are
// FailedPrecondition too: a child's missing record, and run records too
// large for a checkpoint. None of them is a status that this server
// documents as "retry later" (isTransientOutcome: ResourceExhausted,
// Unavailable, Aborted, Canceled, DeadlineExceeded). Each is deterministic: a
// client that sends the run again runs it from its first state, pays again,
// and stops at the same place.
func TestWorkflowFailure_AParkAndTheRefusalsBesideItAreNotInternal(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want codes.Code
		// text are parts of the status message.
		text []string
		// parked says the failure is a park: logged at Warn, not at Error.
		parked bool
	}{
		{
			name:   "a park at a gate",
			err:    parkedAt("REVIEW", loomv1.SuspendReason_SUSPEND_REASON_GATE, ""),
			want:   codes.FailedPrecondition,
			text:   []string{"workflow parked", "REVIEW", "SUSPEND_REASON_GATE", "cannot be resumed here", "looms workflow run"},
			parked: true,
		},
		{
			name:   "a park on the cost ceiling",
			err:    parkedAt("BUILD", loomv1.SuspendReason_SUSPEND_REASON_COST_CAP, ""),
			want:   codes.FailedPrecondition,
			text:   []string{"workflow parked", "BUILD", "SUSPEND_REASON_COST_CAP", "cannot be resumed here"},
			parked: true,
		},
		{
			name:   "a park on the transition bound",
			err:    parkedAt("LOOP", loomv1.SuspendReason_SUSPEND_REASON_MAX_TRANSITIONS, ""),
			want:   codes.FailedPrecondition,
			text:   []string{"workflow parked", "LOOP", "SUSPEND_REASON_MAX_TRANSITIONS", "cannot be resumed here"},
			parked: true,
		},
		{
			name:   "a park at a step that could not run",
			err:    parkedAt("PLAN", loomv1.SuspendReason_SUSPEND_REASON_ERROR, "the model could not be reached"),
			want:   codes.FailedPrecondition,
			text:   []string{"workflow parked", "PLAN", "the model could not be reached", "cannot be resumed here"},
			parked: true,
		},
		{
			name: "a park at a wait state",
			err: fmt.Errorf("orchestrator execution failed: %w", &orchestration.WorkflowSuspended{Checkpoint: &loomv1.WorkflowCheckpoint{
				WorkflowId:    "run-7",
				PatternType:   "state_machine",
				StatePath:     []string{"COOL_DOWN"},
				SuspendReason: loomv1.SuspendReason_SUSPEND_REASON_TIMER,
				ResumeAtMs:    time.Date(2027, 1, 31, 9, 0, 0, 0, time.UTC).UnixMilli(),
			}}),
			want:   codes.FailedPrecondition,
			text:   []string{"workflow parked", "COOL_DOWN", "until 2027-01-31T09:00:00Z", "a timer wait", "cannot be resumed here", "looms workflow run"},
			parked: true,
		},
		{
			name: "a stopped child whose record is missing",
			err:  fmt.Errorf("orchestrator execution failed: state %q: %w", "CALL", orchestration.ErrChildRecordMissing),
			want: codes.FailedPrecondition,
			text: []string{orchestration.ErrChildRecordMissing.Error(), "CALL"},
		},
		{
			name: "run records too large for a checkpoint",
			err:  fmt.Errorf("orchestrator execution failed: %w", orchestration.ErrRecordsTooLarge),
			want: codes.FailedPrecondition,
			text: []string{orchestration.ErrRecordsTooLarge.Error()},
		},
		{
			name: "a step error whose park could not be written",
			err: fmt.Errorf("orchestrator execution failed: %w (and the state could not be checkpointed: %w)",
				fmt.Errorf("state %q agent chat failed", "PLAN"), orchestration.ErrRecordsTooLarge),
			want: codes.FailedPrecondition,
			text: []string{"agent chat failed", orchestration.ErrRecordsTooLarge.Error()},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			core, logs := observer.New(zapcore.DebugLevel)
			s := &MultiAgentServer{logger: zap.New(core)}

			got := s.workflowFailure("exec-1", tt.err)

			assert.Equal(t, tt.want, status.Code(got), "the status code")
			assert.False(t, isTransientOutcome(got), "the status must not be one the server documents as retry later: the same run fails again at the same place")
			for _, part := range tt.text {
				assert.Contains(t, status.Convert(got).Message(), part, "the status message")
			}
			warns := logs.FilterLevelExact(zapcore.WarnLevel).All()
			errs := logs.FilterLevelExact(zapcore.ErrorLevel).All()
			if !tt.parked {
				assert.Len(t, errs, 1, "a failure is logged once at Error")
				assert.Empty(t, warns, "a failure is not logged as a park")
				return
			}
			assert.Empty(t, errs, "a park is not logged as an error")
			require.Len(t, warns, 1, "a park is logged once at Warn")
			fields := warns[0].ContextMap()
			assert.Contains(t, warns[0].Message, "checkpoint is not kept", "the log line says the checkpoint is not kept")
			assert.Equal(t, "exec-1", fields["execution_id"], "the log line has the execution id")
			assert.Equal(t, "run-7", fields["workflow_id"], "the log line has the run id")
			assert.Equal(t, tt.err.(interface{ Unwrap() error }).Unwrap().(*orchestration.WorkflowSuspended).Checkpoint.GetSuspendReason().String(),
				fields["reason"], "the log line has the reason of the park")
		})
	}
}

// gatedMachine is an inline state machine whose agent step "looker" has a
// human gate: the step runs, and the run parks at the gate.
func gatedMachine() *loomv1.ExecuteWorkflowRequest {
	req := inlineMachine("", "")
	req.Pattern.GetStateMachine().GetStates()["LOOK"].HitlGate = &loomv1.HITLGate{PromptTemplate: "approve the look"}
	return req
}

// A state machine that parks at a gate under ExecuteWorkflow: the caller gets
// FailedPrecondition and not Internal, and the stored execution says that
// the run parked and where, and that it cannot be resumed on this host.
func TestExecuteWorkflow_AMachineThatParksIsNotAnInternalError(t *testing.T) {
	s, llm := policyServer(t, orchestration.PatternPolicy{})

	_, err := s.ExecuteWorkflow(context.Background(), gatedMachine())

	require.Error(t, err, "a run that parked has no result")
	asked, _ := llm.state()
	require.NotZero(t, asked, "the gated step ran before the gate")
	assert.Equal(t, codes.FailedPrecondition, status.Code(err), "the status code")
	msg := status.Convert(err).Message()
	assert.Contains(t, msg, "workflow parked", "the status says the run parked")
	assert.Contains(t, msg, "LOOK", "the status names the state")
	assert.Contains(t, msg, "cannot be resumed here", "the status says the run cannot be resumed on this host")

	stored := s.workflowStore.List(WorkflowStatusFailed)
	require.Len(t, stored, 1, "the run is stored once")
	assert.Contains(t, stored[0].Error, "workflow parked", "the stored error says the run parked")
	assert.Contains(t, stored[0].Error, "LOOK", "the stored error names the state")
	assert.Contains(t, stored[0].Error, "cannot be resumed here", "the stored error says the run cannot be resumed on this host")
	assert.NotContains(t, stored[0].Error, "orchestrator execution failed", "a park is not stored as a failed execution of the orchestrator")
}

// The same park under StreamWorkflow: the last progress message says that
// the run parked, not that it failed, and the status is FailedPrecondition.
func TestStreamWorkflow_AMachineThatParksIsNotAnInternalError(t *testing.T) {
	s, _ := policyServer(t, orchestration.PatternPolicy{})
	stream := &mockStreamWorkflowServer{ctx: context.Background()}

	err := s.StreamWorkflow(gatedMachine(), stream)

	require.Error(t, err, "a run that parked has no result")
	assert.Equal(t, codes.FailedPrecondition, status.Code(err), "the status code")
	require.NotEmpty(t, stream.messages, "the stream has progress messages")
	last := stream.messages[len(stream.messages)-1].GetMessage()
	assert.Contains(t, last, "workflow parked", "the last progress message says the run parked")
	assert.NotContains(t, last, "Workflow failed", "the last progress message does not say the run failed")

	stored := s.workflowStore.List(WorkflowStatusFailed)
	require.Len(t, stored, 1, "the run is stored once")
	assert.Contains(t, stored[0].Error, "workflow parked", "the stored error says the run parked")
}

// waitingMachine is an inline state machine whose agent step "looker" is
// followed by the wait state PAUSE.
func waitingMachine(wait *loomv1.WaitState) *loomv1.ExecuteWorkflowRequest {
	req := inlineMachine("", "")
	states := req.Pattern.GetStateMachine().GetStates()
	states["LOOK"].Route["done"] = &loomv1.Transition{Target: &loomv1.Transition_NextState{NextState: "PAUSE"}}
	states["PAUSE"] = &loomv1.WorkflowState{
		Body:  &loomv1.WorkflowState_Wait{Wait: wait},
		Route: map[string]*loomv1.Transition{"done": {Target: &loomv1.Transition_NextState{NextState: "END"}}},
	}
	return req
}

// looms serve keeps no checkpoint and does not wait in the process. A state
// machine that reaches a wait state whose time has not come ends there as it
// ends at a gate: the caller gets FailedPrecondition at once, with the time
// in the message, and the stored execution has the same text. A wait whose
// time has passed is not a park, so the run goes on to its end.
func TestExecuteWorkflow_AMachineThatWaits(t *testing.T) {
	t.Run("a wait whose time has not come ends the run", func(t *testing.T) {
		s, llm := policyServer(t, orchestration.PatternPolicy{})
		start := time.Now()

		_, err := s.ExecuteWorkflow(context.Background(), waitingMachine(&loomv1.WaitState{Seconds: 3600}))

		require.Error(t, err, "a run that parked has no result")
		assert.Less(t, time.Since(start), time.Minute, "the server did not sleep for the wait")
		asked, _ := llm.state()
		require.NotZero(t, asked, "the step before the wait ran")
		assert.Equal(t, codes.FailedPrecondition, status.Code(err), "the status code")
		msg := status.Convert(err).Message()
		assert.Contains(t, msg, "workflow parked: workflow waiting at [PAUSE] until ", "the status says where the run waits")
		assert.Contains(t, msg, "(a timer wait)", "the status says why the run parked")
		assert.Contains(t, msg, "cannot be resumed here", "the status says the run cannot be resumed on this host")

		stored := s.workflowStore.List(WorkflowStatusFailed)
		require.Len(t, stored, 1, "the run is stored once")
		assert.Equal(t, msg, stored[0].Error, "the stored error is the text of the status")
	})

	t.Run("a wait whose time has passed goes on", func(t *testing.T) {
		s, _ := policyServer(t, orchestration.PatternPolicy{})

		resp, err := s.ExecuteWorkflow(context.Background(), waitingMachine(&loomv1.WaitState{Until: "2001-02-03T04:05:06Z"}))

		require.NoError(t, err, "the run does not park")
		assert.Equal(t, "END", resp.GetResult().GetMetadata()["terminal_state"], "the run ends at its terminal")
		assert.Empty(t, s.workflowStore.List(WorkflowStatusFailed), "no run is stored as failed")
	})
}
