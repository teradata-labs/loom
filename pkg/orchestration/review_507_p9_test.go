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
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/observability"
)

// --- P9: a walk that ends on an error with no checkpoint drops its records ---

// The owner decision of 2026-11-17: a top run that returns an error and no
// checkpoint drops its walk's records from memory, as a parked run does.
// Before, only a terminal and a park dropped them, so every failed run of a
// long-lived orchestrator (the looms serve scheduler) left its records in
// memory with no reader. Each case ends a walk on a different error exit,
// and the orchestrator then holds no record, no tree and no walk count.
func TestAWalkThatEndsOnAnErrorWithNoCheckpointLeavesNoRecords(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		// run ends a walk on an error with no checkpoint, and returns the
		// orchestrator it ran on and the error.
		run  func(t *testing.T) (*Orchestrator, error)
		want error
	}{
		{
			name: "the context ends while a child runs",
			run: func(t *testing.T) (*Orchestrator, error) {
				ctx, stop := context.WithCancel(context.Background())
				t.Cleanup(stop)
				orch := NewOrchestrator(Config{
					PatternPolicy: PatternPolicy{Operator: true},
					Logger:        zaptest.NewLogger(t), Tracer: observability.NewNoOpTracer(),
					ToolExecutor: each{"work": "done"},
					ProgressCallback: func(ev WorkflowProgressEvent) {
						if ev.WorkflowID == "p9-stop-RUN" && ev.Message == "Entering state DONE" {
							stop()
						}
					},
				})
				child := wrap(&loomv1.StateMachinePattern{EntryState: "WORK", States: map[string]*loomv1.WorkflowState{
					"WORK": {Body: actionState("work"), Route: map[string]*loomv1.Transition{"done": to("DONE")}},
					"DONE": {Terminal: true}}})
				p := wrap(&loomv1.StateMachinePattern{EntryState: "RUN", States: map[string]*loomv1.WorkflowState{
					"RUN": {Body: delegateTo(child), Route: map[string]*loomv1.Transition{"done": to("END")}},
					"END": {Terminal: true}}})
				p.WorkflowId = "p9-stop"
				_, err := orch.ExecutePattern(ctx, p)
				return orch, err
			},
			want: context.Canceled,
		},
		{
			name: "a stopped child's record is missing at resume",
			run: func(t *testing.T) (*Orchestrator, error) {
				tools := newRecordTools()
				bare := withoutRecord(t, parkAlpha(t, recordOrchestrator(t, tools)), "FAN-alpha")
				orch := recordOrchestrator(t, tools)
				_, err := orch.ResumeWorkflow(context.Background(), parkPeerPattern(), bare, approve())
				return orch, err
			},
			want: ErrChildRecordMissing,
		},
		{
			name: "a stopped grandchild's record is missing at resume (depth 2)",
			run: func(t *testing.T) (*Orchestrator, error) {
				tools := newRecordTools()
				_, err := recordOrchestrator(t, tools).ExecutePattern(context.Background(), twoLevels())
				var parked *WorkflowSuspended
				require.ErrorAs(t, err, &parked, "precondition: alpha stops at REVIEW and the tree parks")
				bare := withoutRecord(t, parked.Checkpoint, "FAN-alpha")
				orch := recordOrchestrator(t, tools)
				_, err = orch.ResumeWorkflow(context.Background(), twoLevels(), bare, approve())
				return orch, err
			},
			want: ErrChildRecordMissing,
		},
		{
			name: "the records are too large for the park's checkpoint",
			run: func(t *testing.T) (*Orchestrator, error) {
				tools := &bigVarTools{recordTools: recordTools{calls: map[string]int{}}, size: MaxRecordsBytes + 1}
				orch := recordOrchestrator(t, tools)
				_, err := orch.ExecutePattern(context.Background(), parkPeerPattern())
				return orch, err
			},
			want: ErrRecordsTooLarge,
		},
		{
			name: "the host's policy refuses a child found when its state starts it",
			run: func(t *testing.T) (*Orchestrator, error) {
				find := WorkflowsIn(savedHelper(t))
				var once sync.Once
				late := func(ctx context.Context, name string) (*loomv1.WorkflowPattern, error) {
					miss := false
					once.Do(func() { miss = true })
					if miss {
						return nil, errors.New("the store is not reachable yet")
					}
					return find(ctx, name)
				}
				orch := NewOrchestrator(Config{PatternPolicy: PatternPolicy{Operator: true, RemoteTools: []string{"prep"}},
					Logger: zaptest.NewLogger(t), Tracer: observability.NewNoOpTracer(), ToolExecutor: &trustTools{}, WorkflowResolver: late})
				p := firstThenDelegate(&loomv1.DelegateState{WorkflowName: "helper"})
				p.WorkflowId = "p9-late"
				_, err := orch.ExecutePattern(context.Background(), p)
				return orch, err
			},
			want: ErrRemoteToolNotAllowed,
		},
		{
			name: "a resume decision the checkpoint cannot take, after its records were restored",
			run: func(t *testing.T) (*Orchestrator, error) {
				tools := newRecordTools()
				ckpt := parkAlpha(t, recordOrchestrator(t, tools))
				require.NotEmpty(t, ckpt.GetVars()[recordsVar], "precondition: the checkpoint carries records to restore")
				orch := recordOrchestrator(t, tools)
				_, err := orch.ResumeWorkflow(context.Background(), parkPeerPattern(), ckpt,
					&loomv1.GateDecision{Action: loomv1.GateAction_GATE_ACTION_REVISE})
				return orch, err
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			orch, err := tc.run(t)
			require.Error(t, err, "precondition: the walk ends on an error")
			if tc.want != nil {
				require.ErrorIs(t, err, tc.want, "precondition: the walk ends on the error of this case")
			}
			var parked *WorkflowSuspended
			require.False(t, errors.As(err, &parked), "precondition: the error carries no checkpoint")

			orch.places.mu.Lock()
			runs, children, walking := len(orch.places.runs), len(orch.places.children), len(orch.places.walking)
			orch.places.mu.Unlock()
			assert.Zero(t, runs, "no record of the walk is left in memory")
			assert.Zero(t, children, "no tree of the walk is left in memory")
			assert.Zero(t, walking, "no walk is counted as in progress")
		})
	}
}
