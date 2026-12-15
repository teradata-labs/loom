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
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/observability"
)

// --- Q14 / N3: a nested child's policy refusal --------------------------------

// firstThenDelegate is a top machine whose PREP tool state runs "prep", and
// then whose GO state delegates as d says.
func firstThenDelegate(d *loomv1.DelegateState) *loomv1.WorkflowPattern {
	return wrap(&loomv1.StateMachinePattern{EntryState: "PREP", States: map[string]*loomv1.WorkflowState{
		"PREP": {Body: &loomv1.WorkflowState_Tool{Tool: &loomv1.ToolState{Tool: "prep"}},
			Vocab: []string{"ok"}, Route: map[string]*loomv1.Transition{"ok": to("GO")}},
		"GO": {Body: &loomv1.WorkflowState_Delegate{Delegate: d},
			Vocab: []string{"done"}, Route: map[string]*loomv1.Transition{"done": to("END")}},
		"END": {Terminal: true}}})
}

// Each child the definitions name, inline or found by name, at any depth, is
// checked against the remote-tool list before any state runs. The refusal is
// a NotWalkable that keeps ErrRemoteToolNotAllowed, and PREP does not run.
func TestANestedChildWithAnUnlistedToolIsRefusedBeforeAnyStateRuns(t *testing.T) {
	t.Parallel()
	saved := savedHelper(t)
	inline := func() *loomv1.DelegateState { return &loomv1.DelegateState{Workflow: wrap(shellMachine())} }
	tests := []struct {
		name     string
		operator bool
		pattern  *loomv1.WorkflowPattern
		says     string
	}{
		{name: "a remote machine's inline child", pattern: firstThenDelegate(inline()),
			says: `state "GO" delegates to the workflow written into it`},
		{name: "a remote machine's inline child two levels down",
			pattern: firstThenDelegate(&loomv1.DelegateState{Workflow: delegating(inline())}),
			says:    `state "GO" delegates to the workflow written into it: state "GO" delegates to the workflow written into it`},
		{name: "a trusted machine's child found by name", operator: true,
			pattern: firstThenDelegate(&loomv1.DelegateState{WorkflowName: "helper"}),
			says:    `state "GO" delegates to the workflow "helper", found by name`},
		{name: "a trusted machine's inline child's child found by name", operator: true,
			pattern: firstThenDelegate(&loomv1.DelegateState{Workflow: delegating(&loomv1.DelegateState{WorkflowName: "helper"})}),
			says:    `"helper", found by name`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tools := &trustTools{}
			orch := NewOrchestrator(Config{PatternPolicy: PatternPolicy{Operator: tt.operator, RemoteTools: []string{"prep"}},
				Logger: zaptest.NewLogger(t), Tracer: observability.NewNoOpTracer(), ToolExecutor: tools, WorkflowResolver: WorkflowsIn(saved)})
			require.ErrorIs(t, orch.CanWalk(context.Background(), tt.pattern), ErrRemoteToolNotAllowed, "CanWalk refuses the definition")
			_, err := orch.ExecutePattern(context.Background(), tt.pattern)
			require.ErrorIs(t, err, ErrRemoteToolNotAllowed, "the refusal keeps its sentinel")
			var nw *NotWalkable
			assert.ErrorAs(t, err, &nw, "the refusal is a NotWalkable: nothing of the run ran")
			assert.ErrorContains(t, err, tt.says, "the refusal names the path to the child")
			assert.Empty(t, tools.called(), "no state runs, PREP included")
		})
	}
}

// A child that the resolver cannot find when the run starts is checked when
// its state starts it. Its refusal ends the walk with the sentinel, matchable
// with errors.Is: it is not a park (WorkflowSuspended) and not escalated as a
// step that could not run. The states before it have run.
func TestAChildFoundOnlyWhenItsStateStartsIsRefusedWithTheSentinel(t *testing.T) {
	t.Parallel()
	saved := savedHelper(t)
	find := WorkflowsIn(saved)
	var asked atomic.Int32
	late := func(ctx context.Context, name string) (*loomv1.WorkflowPattern, error) {
		if asked.Add(1) == 1 {
			return nil, errors.New("the store is not reachable yet")
		}
		return find(ctx, name)
	}
	tools := &trustTools{}
	orch := NewOrchestrator(Config{PatternPolicy: PatternPolicy{Operator: true, RemoteTools: []string{"prep"}},
		Logger: zaptest.NewLogger(t), Tracer: observability.NewNoOpTracer(), ToolExecutor: tools, WorkflowResolver: late})

	_, err := orch.ExecutePattern(context.Background(), firstThenDelegate(&loomv1.DelegateState{WorkflowName: "helper"}))
	require.ErrorIs(t, err, ErrRemoteToolNotAllowed, "the late refusal keeps its sentinel through the child")
	var parked *WorkflowSuspended
	assert.False(t, errors.As(err, &parked), "a policy refusal is not a park")
	assert.Equal(t, []string{"prep"}, tools.called(), "PREP ran before the child was found; the child's shell_execute did not")
	assert.GreaterOrEqual(t, asked.Load(), int32(2), "precondition: the child was found only when GO started it")
}
