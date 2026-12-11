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
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
)

// A gate's timeout_seconds does nothing on a gate that `looms workflow`
// parked: nothing reads the checkpoint until a person resumes it. The
// command says so in a warning when it writes the checkpoint of such a gate,
// for a state machine and for a pipeline, and says nothing for a gate with
// no timeout or for a park that is not a gate.
func TestAParkAtAGateWithATimeoutIsWarnedAbout(t *testing.T) {
	gate := func(seconds int32) *loomv1.HITLGateRequest {
		return &loomv1.HITLGateRequest{StageAgentId: "designer", StageNumber: 1, TimeoutSeconds: seconds}
	}
	machineGate := func(seconds int32) *loomv1.WorkflowCheckpoint {
		return &loomv1.WorkflowCheckpoint{CheckpointVersion: 1, WorkflowId: "wf-CHECK", PatternType: "state_machine",
			StatePath: []string{"CHECK"}, SuspendReason: loomv1.SuspendReason_SUSPEND_REASON_GATE, PendingGate: gate(seconds)}
	}
	tests := []struct {
		name string
		ckpt *loomv1.WorkflowCheckpoint
		// parkedAt is the place the warning names; "" is no warning.
		parkedAt string
		seconds  int32
	}{
		{name: "a pipeline's stage gate with a timeout", parkedAt: "stage 1 (designer)", seconds: 1800,
			ckpt: &loomv1.WorkflowCheckpoint{CheckpointVersion: 1, WorkflowId: "wf", PendingGate: gate(1800)}},
		{name: "a state machine's gate with a timeout", parkedAt: "CHECK", seconds: 60, ckpt: machineGate(60)},
		{name: "a gate with a timeout in a child run", parkedAt: "FORK › CHECK", seconds: 30,
			ckpt: &loomv1.WorkflowCheckpoint{CheckpointVersion: 1, WorkflowId: "wf", PatternType: "state_machine",
				StatePath: []string{"FORK"}, SuspendReason: loomv1.SuspendReason_SUSPEND_REASON_NESTED, NestedCheckpoint: machineGate(30)}},
		{name: "a gate with no timeout", ckpt: machineGate(0)},
		{name: "a park that is not a gate",
			ckpt: &loomv1.WorkflowCheckpoint{CheckpointVersion: 1, WorkflowId: "wf", PatternType: "state_machine",
				StatePath: []string{"CHECK"}, SuspendReason: loomv1.SuspendReason_SUSPEND_REASON_ERROR, Error: "the step could not run"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			origSuspend := workflowSuspendTo
			t.Cleanup(func() { workflowSuspendTo = origSuspend })
			isolateWorkflowStorage(t)
			workflowSuspendTo = filepath.Join(t.TempDir(), "wf.checkpoint.pb")
			core, logs := observer.New(zap.WarnLevel)
			rt := &workflowRuntime{logger: zap.New(core)}

			var err error
			captureStdout(t, func() { err = writeCheckpointAndPrintGate(rt, "wf.yaml", tt.ckpt) })
			require.NoError(t, err, "the checkpoint is written")

			warned := logs.FilterMessageSnippet("does not enforce it on a parked gate").All()
			if tt.parkedAt == "" {
				assert.Empty(t, warned, "no warning for this park")
				return
			}
			require.Len(t, warned, 1, "one warning for the park")
			fields := warned[0].ContextMap()
			assert.Equal(t, tt.ckpt.GetWorkflowId(), fields["workflow_id"], "the warning names the run")
			assert.Equal(t, tt.parkedAt, fields["parked_at"], "the warning names where the gate is")
			assert.EqualValues(t, tt.seconds, fields["timeout_seconds"], "the warning names the timeout")
		})
	}
}

// The terminal prompt of `looms workflow run` does not read its context, so
// a gate's timeout_seconds does not end it: it takes the person's answer
// after the bound the engine gave it has passed. For a gate that names a
// timeout the prompt says that it does not time out.
func TestTheTerminalPromptSaysThatItDoesNotTimeOut(t *testing.T) {
	tests := []struct {
		name    string
		seconds int32
		notice  string
	}{
		{name: "a gate with a timeout", seconds: 5,
			notice: "Note: this gate names timeout_seconds: 5. This prompt does not time out, and on_timeout is not applied: it waits for your answer.\n"},
		{name: "a gate with no timeout"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r, w, err := os.Pipe()
			require.NoError(t, err, "open a pipe for stdin")
			_, err = w.WriteString("a\n")
			require.NoError(t, err, "write the answer")
			require.NoError(t, w.Close(), "close the answer")
			orig := os.Stdin
			os.Stdin = r
			t.Cleanup(func() { os.Stdin = orig; _ = r.Close() })

			// The bound the engine gives the handler has passed already.
			ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
			defer cancel()
			var decision *loomv1.GateDecision
			out := captureStdout(t, func() {
				decision, err = terminalGateHandler{}.RequestDecision(ctx, &loomv1.HITLGateRequest{
					StageAgentId: "designer", StageNumber: 1, Question: "Approve?", StageOutput: "the draft", TimeoutSeconds: tt.seconds})
			})
			require.NoError(t, err, "the prompt takes the answer")
			assert.Equal(t, loomv1.GateAction_GATE_ACTION_APPROVE, decision.GetAction(), "the answer on stdin is the decision")
			assert.Equal(t, tt.notice, gateTimeoutNotice(&loomv1.HITLGateRequest{TimeoutSeconds: tt.seconds}), "the notice for this gate")
			if tt.notice == "" {
				assert.NotContains(t, out, "timeout_seconds", "a gate with no timeout prints no notice")
				return
			}
			assert.Contains(t, out, tt.notice, "the prompt prints the notice")
		})
	}
}
