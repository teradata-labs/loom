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
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"
	"google.golang.org/protobuf/proto"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/observability"
	"github.com/teradata-labs/loom/pkg/shuttle"
)

// --- F44: a parked walk leaves no records in memory --------------------------

// The reviewer's growth repro: 50 parked fresh runs of one id on one
// long-lived orchestrator (the looms serve scheduler) left 100 records in
// memory. A walk's records are dropped when its top run stops, so none are
// left; the last park is still taken up from its checkpoint.
func TestParkedWalksLeaveNoRecordsOnALongLivedOrchestrator(t *testing.T) {
	t.Parallel()
	tools := newRecordTools()
	orch := recordOrchestrator(t, tools)
	var last *loomv1.WorkflowCheckpoint
	for range 50 {
		tools.mu.Lock()
		tools.calls = map[string]int{}
		tools.mu.Unlock()
		last = parkAlpha(t, orch)
	}
	orch.places.mu.Lock()
	runs, children, walking := len(orch.places.runs), len(orch.places.children), len(orch.places.walking)
	orch.places.mu.Unlock()
	assert.Zero(t, runs, "no record of a parked walk is left in memory")
	assert.Zero(t, children, "no tree of a parked walk is left in memory")
	assert.Zero(t, walking, "no walk is counted as in progress")

	_, err := orch.ResumeWorkflow(context.Background(), parkPeerPattern(), last, approve())
	require.NoError(t, err, "the last parked run is taken up from its checkpoint")
	assert.Equal(t, 1, tools.count("prep"), "its child is taken up at REVIEW, not run again from PREP")
}

// --- Q15 / Q-N2: a missing record two levels down -----------------------------

// twoLevels is a top machine whose GO state runs parkPeerPattern inline: GO
// runs the machine "mid", whose FAN runs the child alpha, which stops at
// REVIEW. The stop parks the whole tree.
func twoLevels() *loomv1.WorkflowPattern {
	p := delegating(&loomv1.DelegateState{Workflow: parkPeerPattern()})
	p.WorkflowId = "deep"
	return p
}

// withoutRecord is ckpt with the record of every run whose id ends with
// suffix removed from the records it carries.
func withoutRecord(t *testing.T, ckpt *loomv1.WorkflowCheckpoint, suffix string) *loomv1.WorkflowCheckpoint {
	t.Helper()
	out, ok := proto.Clone(ckpt).(*loomv1.WorkflowCheckpoint)
	require.True(t, ok, "clone the checkpoint")
	var saved savedRecords
	require.NoError(t, json.Unmarshal([]byte(out.GetVars()[recordsVar]), &saved), "read the records")
	removed := 0
	for id := range saved.Runs {
		if strings.HasSuffix(id, suffix) {
			delete(saved.Runs, id)
			removed++
		}
	}
	require.Equal(t, 1, removed, "precondition: the checkpoint carries the record of the run ending %q", suffix)
	body, err := json.Marshal(saved)
	require.NoError(t, err, "write the records")
	out.Vars[recordsVar] = string(body)
	return out
}

// A stopped grandchild whose record is missing refuses the whole resume, as
// a stopped child at depth one does. Before, the middle child's walk returned
// the refusal as a plain error: the top state took it as a child that FAILED,
// and the run parked again.
func TestAMissingRecordTwoLevelsDownRefusesTheResume(t *testing.T) {
	t.Parallel()
	tools := newRecordTools()
	_, err := recordOrchestrator(t, tools).ExecutePattern(context.Background(), twoLevels())
	var parked *WorkflowSuspended
	require.ErrorAs(t, err, &parked, "precondition: alpha stops at REVIEW and the tree parks")
	bare := withoutRecord(t, parked.Checkpoint, "FAN-alpha")

	_, err = recordOrchestrator(t, tools).ResumeWorkflow(context.Background(), twoLevels(), bare, approve())
	require.ErrorIs(t, err, ErrChildRecordMissing, "the resume refuses, two levels down")
	assert.False(t, errors.As(err, &parked), "the refusal is not a new park")
	assert.Contains(t, err.Error(), `child "alpha"`, "the refusal names the grandchild")
	assert.Equal(t, 1, tools.count("prep"), "alpha does not run again from PREP")
	assert.Equal(t, 1, tools.count("review"), "alpha does not run at all")
}

// --- B2: the refusal is on the run's span ------------------------------------

// A resume refused for a missing record, and a run refused for a child found
// only when its state starts it, mark the top run's span with the refusal.
func TestAWalkRefusalIsRecordedOnTheTopRunsSpan(t *testing.T) {
	t.Parallel()
	errorOn := func(tracer *observability.MockTracer, name, id string) *observability.Span {
		for _, s := range tracer.GetSpansByName(name) {
			if s.Attributes["workflow.id"] == id && s.Status.Code == observability.StatusError {
				return s
			}
		}
		return nil
	}

	t.Run("a missing record at resume", func(t *testing.T) {
		tools := newRecordTools()
		ckpt := parkAlpha(t, recordOrchestrator(t, tools))
		bare := withoutRecord(t, ckpt, "FAN-alpha")
		tracer := observability.NewMockTracer()
		orch := NewOrchestrator(Config{PatternPolicy: PatternPolicy{Operator: true}, Logger: zaptest.NewLogger(t),
			Tracer: tracer, ToolExecutor: tools})
		_, err := orch.ResumeWorkflow(context.Background(), parkPeerPattern(), bare, approve())
		require.ErrorIs(t, err, ErrChildRecordMissing, "precondition: the resume refuses")
		span := errorOn(tracer, "workflow.state_machine.resume", ckpt.GetWorkflowId())
		require.NotNil(t, span, "the top run's resume span is marked")
		assert.Contains(t, span.Status.Message, ErrChildRecordMissing.Error(), "the span says why")
	})

	t.Run("a policy refusal of a child found late", func(t *testing.T) {
		saved := savedHelper(t)
		find := WorkflowsIn(saved)
		var once sync.Once
		late := func(ctx context.Context, name string) (*loomv1.WorkflowPattern, error) {
			miss := false
			once.Do(func() { miss = true })
			if miss {
				return nil, errors.New("the store is not reachable yet")
			}
			return find(ctx, name)
		}
		tracer := observability.NewMockTracer()
		orch := NewOrchestrator(Config{PatternPolicy: PatternPolicy{Operator: true, RemoteTools: []string{"prep"}},
			Logger: zaptest.NewLogger(t), Tracer: tracer, ToolExecutor: &trustTools{}, WorkflowResolver: late})
		p := firstThenDelegate(&loomv1.DelegateState{WorkflowName: "helper"})
		p.WorkflowId = "late-top"
		_, err := orch.ExecutePattern(context.Background(), p)
		require.ErrorIs(t, err, ErrRemoteToolNotAllowed, "precondition: the late child is refused")
		span := errorOn(tracer, "workflow.state_machine", "late-top")
		require.NotNil(t, span, "the top run's span is marked")
		assert.Contains(t, span.Status.Message, ErrRemoteToolNotAllowed.Error(), "the span says why")
	})
}

// --- Q17 / Q-N1 / OQ2: the records a checkpoint carries are bounded ----------

// bigVarTools gives the child a variable of size bytes at PREP, and stops it
// once at REVIEW.
type bigVarTools struct {
	recordTools
	size int
}

func (b *bigVarTools) Execute(ctx context.Context, name string, params map[string]interface{}) (*shuttle.Result, error) {
	if name == "prep" {
		body, err := json.Marshal(map[string]any{"signal": "ok", "vars": map[string]string{"blob": strings.Repeat("x", b.size)}})
		if err != nil {
			return nil, err
		}
		return &shuttle.Result{Success: true, Data: string(body)}, nil
	}
	return b.recordTools.Execute(ctx, name, params)
}

// A walk whose records are larger than MaxRecordsBytes is not checkpointed:
// the park fails with ErrRecordsTooLarge, which names the size, and no
// checkpoint is handed back. A walk under the bound parks as before.
func TestACheckpointWhoseRecordsAreTooLargeIsNotWritten(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		size int
		fits bool
	}{
		{name: "under the bound", size: MaxRecordsBytes / 4, fits: true},
		{name: "over the bound", size: MaxRecordsBytes + 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tools := &bigVarTools{recordTools: recordTools{calls: map[string]int{}}, size: tc.size}
			_, err := recordOrchestrator(t, tools).ExecutePattern(context.Background(), parkPeerPattern())
			var parked *WorkflowSuspended
			if tc.fits {
				require.ErrorAs(t, err, &parked, "a walk under the bound parks")
				assert.LessOrEqual(t, len(parked.Checkpoint.GetVars()[recordsVar]), MaxRecordsBytes, "its records fit the bound")
				return
			}
			require.ErrorIs(t, err, ErrRecordsTooLarge, "a walk over the bound is refused a checkpoint")
			assert.False(t, errors.As(err, &parked), "no checkpoint is handed back")
			assert.Contains(t, err.Error(), "bytes", "the refusal names the size")
		})
	}
}

// --- N4 (user impact): a single child is named by its state ------------------

// A state that runs one child has no item: the refusal names the state and
// says "its child", not `child ""`.
func TestAMissingRecordOfASingleChildNamesTheState(t *testing.T) {
	t.Parallel()
	tools := newRecordTools()
	single := func() *loomv1.WorkflowPattern {
		child := parkPeerPattern().GetStateMachine().GetStates()["FAN"].GetDelegate().GetWorkflow()
		p := delegating(&loomv1.DelegateState{Workflow: child})
		p.WorkflowId = "single"
		return p
	}
	_, err := recordOrchestrator(t, tools).ExecutePattern(context.Background(), single())
	var parked *WorkflowSuspended
	require.ErrorAs(t, err, &parked, "precondition: the child stops at REVIEW and the run parks")
	bare := withoutRecord(t, parked.Checkpoint, "single-GO")

	_, err = recordOrchestrator(t, tools).ResumeWorkflow(context.Background(), single(), bare, approve())
	require.ErrorIs(t, err, ErrChildRecordMissing, "the resume refuses")
	assert.Contains(t, err.Error(), `state "GO": its child (run "single-GO") stopped at "REVIEW"`, "the state names its one child")
	assert.NotContains(t, err.Error(), `child ""`, "no empty item is named")
}

// --- N4 (design fit): the call-time guard of a child found by name -----------

// yoloSeen records, for each tool call, whether a permission checker in YOLO
// mode would apply YOLO to it (PermissionChecker.YOLOFor).
type yoloSeen struct {
	mu   sync.Mutex
	yolo map[string]bool
	pc   *shuttle.PermissionChecker
}

func (y *yoloSeen) Execute(ctx context.Context, name string, _ map[string]interface{}) (*shuttle.Result, error) {
	y.mu.Lock()
	defer y.mu.Unlock()
	y.yolo[name] = y.pc.YOLOFor(ctx)
	return &shuttle.Result{Success: true, Data: "ran\nok"}, nil
}

// A listed tool of a child found by name runs with YOLO withheld, under a
// trusted top machine too: the call-time guard (tools, policyFor) treats the
// child as remote. The top machine's own tool keeps YOLO. The check before
// the walk lets both run, because both tools are listed; only the guard at
// the call tells them apart.
func TestAChildFoundByNameRunsItsListedToolWithYOLOWithheld(t *testing.T) {
	t.Parallel()
	kept := &shelf{}
	kept.put("prober", wrap(&loomv1.StateMachinePattern{EntryState: "RUN", States: map[string]*loomv1.WorkflowState{
		"RUN": {Body: &loomv1.WorkflowState_Tool{Tool: &loomv1.ToolState{Tool: "probe"}},
			Vocab: []string{"ok"}, Route: map[string]*loomv1.Transition{"ok": to("DONE")}},
		"DONE": {Terminal: true}}}))
	tools := &yoloSeen{yolo: map[string]bool{}, pc: shuttle.NewPermissionChecker(shuttle.PermissionConfig{YOLO: true})}
	orch := NewOrchestrator(Config{PatternPolicy: PatternPolicy{Operator: true, RemoteTools: []string{"probe"}},
		Logger: zaptest.NewLogger(t), Tracer: observability.NewNoOpTracer(), ToolExecutor: tools, WorkflowResolver: kept.find})
	top := wrap(&loomv1.StateMachinePattern{EntryState: "PREP", States: map[string]*loomv1.WorkflowState{
		"PREP": {Body: &loomv1.WorkflowState_Tool{Tool: &loomv1.ToolState{Tool: "prep"}},
			Vocab: []string{"ok"}, Route: map[string]*loomv1.Transition{"ok": to("GO")}},
		"GO": {Body: &loomv1.WorkflowState_Delegate{Delegate: &loomv1.DelegateState{WorkflowName: "prober"}},
			Vocab: []string{"done"}, Route: map[string]*loomv1.Transition{"done": to("END")}},
		"END": {Terminal: true}}})

	_, err := orch.ExecutePattern(context.Background(), top)
	require.NoError(t, err, "both tools are allowed, and the run ends")
	tools.mu.Lock()
	defer tools.mu.Unlock()
	assert.True(t, tools.yolo["prep"], "the trusted top machine's own tool keeps YOLO")
	assert.False(t, tools.yolo["probe"], "the child found by name runs its tool with YOLO withheld")
}
