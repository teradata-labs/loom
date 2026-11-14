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
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/observability"
	"github.com/teradata-labs/loom/pkg/shuttle"
)

// concurrencyTools lists items for a fan and records how many children work at
// the same moment.
type concurrencyTools struct {
	items string

	mu      sync.Mutex
	running int
	most    int
	ran     int
}

func (c *concurrencyTools) Execute(_ context.Context, name string, _ map[string]interface{}) (*shuttle.Result, error) {
	switch name {
	case "list_repos":
		return &shuttle.Result{Success: true, Data: fmt.Sprintf(`{"signal": "listed", "repos": %q}`, c.items)}, nil
	case "review":
		c.mu.Lock()
		c.running++
		c.ran++
		if c.running > c.most {
			c.most = c.running
		}
		c.mu.Unlock()
		// Long enough for the children that may start to start.
		time.Sleep(30 * time.Millisecond)
		c.mu.Lock()
		c.running--
		c.mu.Unlock()
		return &shuttle.Result{Success: true, Data: "reviewed\nclear"}, nil
	}
	return &shuttle.Result{Success: true, Data: ""}, nil
}

// A delegate state with no max_parallel runs its children at most
// DefaultMaxParallelChildren at a time: the list is a model's words, and its
// length is not bounded. Every child still runs.
func TestAFanWithoutMaxParallelRunsAtMostTheDefaultAtOnce(t *testing.T) {
	t.Parallel()
	const items = 3 * DefaultMaxParallelChildren
	names := make([]string, 0, items)
	for i := 0; i < items; i++ {
		names = append(names, fmt.Sprintf("r%02d", i))
	}
	tools := &concurrencyTools{items: strings.Join(names, ",")}
	dir := t.TempDir()
	orch := NewOrchestrator(Config{Logger: zaptest.NewLogger(t), Tracer: observability.NewNoOpTracer(), ToolExecutor: tools,
		PatternPolicy: PatternPolicy{DirRoots: []string{dir}, Operator: true}})

	p := fanPattern(tools.items)
	p.GetStateMachine().Dir = dir
	require.Zero(t, p.GetStateMachine().GetStates()["FAN"].GetDelegate().GetMaxParallel(), "precondition: max_parallel is unset")

	res, err := orch.ExecutePattern(context.Background(), p)
	require.NoError(t, err, "the fan must finish")
	assert.Equal(t, "DONE", res.Metadata["terminal_state"], "the fan must reach DONE")
	assert.Equal(t, items, tools.ran, "every child must run")
	assert.LessOrEqual(t, tools.most, DefaultMaxParallelChildren, "more children ran at once than the default cap")
	assert.Greater(t, tools.most, 1, "the children must still run in parallel")
}

// A child placed by a dir_template under a run with no folder would be made
// relative to the server's working directory. The engine refuses it.
func TestAChildIsNotPlacedRelativeToTheServersWorkingDirectory(t *testing.T) {
	t.Parallel()
	e := &StateMachineExecutor{}
	_, err := e.childDir(&loomv1.DelegateState{DirTemplate: "repos/{item}"}, listEntry{Item: "loom"})
	require.Error(t, err, "a run with no folder cannot place a child in a sub-folder")
	assert.ErrorContains(t, err, "no folder", "the refusal must say why")

	dir, err := e.childDir(&loomv1.DelegateState{}, listEntry{Item: "loom"})
	require.NoError(t, err, "a child with no folder of its own works where its parent works")
	assert.Empty(t, dir, "a parent with no folder gives its child none")
}

// dismiss("*") ends the conversations of this run's own seats only. Another run
// whose id begins with this run's id and a hyphen keeps its conversations, and
// so does a conversation a run variable seated a step in.
func TestDismissAllEndsOnlyThisRunsSeats(t *testing.T) {
	t.Parallel()
	store := machineStore(t)
	ag := machineAgent(t, "worker", store, newRecordingLLMProvider())
	orch := NewOrchestrator(Config{PatternPolicy: PatternPolicy{Operator: true}, Logger: zaptest.NewLogger(t), Tracer: observability.NewNoOpTracer()})
	orch.RegisterAgent("worker", ag)

	sm := &loomv1.StateMachinePattern{EntryState: "WORK", States: map[string]*loomv1.WorkflowState{
		"WORK":  {Body: &loomv1.WorkflowState_Agent{Agent: &loomv1.AgentState{AgentId: "worker"}}, Route: map[string]*loomv1.Transition{"done": to("KEYED")}},
		"KEYED": {Body: &loomv1.WorkflowState_Agent{Agent: &loomv1.AgentState{AgentId: "worker", SessionKeySuffix: "{suite}"}}, Route: map[string]*loomv1.Transition{"done": to("END")}},
		"END":   {Terminal: true},
	}}
	e := NewStateMachineExecutor(orch, sm, "r1")

	ctx := context.Background()
	for _, id := range []string{"r1-worker", "r1-worker-unit", "r1-b-worker", "r1-WORK-child-worker", "planning"} {
		require.NotNil(t, ag.CreateSession(ctx, id, id), "open conversation %s", id)
	}
	// The run opened its two seats; the walk records them as noteSeat does.
	state := &machineState{vars: map[string]string{SessionVarPrefix + "manager": "planning"}}
	keyed := sm.GetStates()["KEYED"].GetAgent()
	e.noteSeat(state, sm.GetStates()["WORK"].GetAgent(), "r1-worker")
	e.noteSeat(state, keyed, "r1-worker-unit")
	require.NoError(t, e.dismiss(ctx, state, DismissAll), "dismiss all")
	assert.NotContains(t, state.vars, seatKey("r1-worker"), "the record of an ended seat must go")

	left := map[string]bool{}
	for _, s := range ag.ListSessions() {
		left[s.ID] = true
	}
	assert.False(t, left["r1-worker"], "the run's own seat must be ended")
	assert.False(t, left["r1-worker-unit"], "the run's keyed seat must be ended")
	assert.True(t, left["r1-b-worker"], "a conversation of run r1-b was ended by run r1")
	assert.True(t, left["r1-WORK-child-worker"], "a child's conversation is the child's to end")
	assert.True(t, left["planning"], "a conversation the run was given is not the run's to end")
}

// A conversation a run variable seats a step in (session:<agent>) is not
// stamped with the run's id: the stamp is written once, so a second run in the
// same conversation would have its turns counted for the first. The run's own
// seats are stamped.
func TestARunDoesNotStampAConversationItWasGiven(t *testing.T) {
	store := machineStore(t)
	manager := &hearingLLM{replies: []string{"planned", "settled\nclose"}}
	managerAgent := machineAgent(t, "manager", store, manager)
	ctx := context.Background()
	_, err := managerAgent.Chat(ctx, "planning", "plan the greeter")
	require.NoError(t, err, "the person's own turn")

	orch := NewOrchestrator(Config{PatternPolicy: PatternPolicy{Operator: true}, Logger: zaptest.NewLogger(t), Tracer: observability.NewNoOpTracer()})
	orch.RegisterAgent("worker", costedAgent(t, "worker", store, call{say: "stuck\nescalate"}))
	orch.RegisterAgent("manager", managerAgent)
	p := escalatedToManager()
	p.WorkflowId = "stamp"

	_, err = orch.ExecutePattern(WithRunVars(ctx, map[string]string{SessionVarPrefix + "manager": "planning"}), p)
	require.NoError(t, err, "the run must finish")

	inRun, err := store.SessionsInRun(ctx, "stamp")
	require.NoError(t, err, "list the run's sessions")
	assert.Contains(t, inRun, "stamp-worker", "the run's own seat must be stamped")
	assert.NotContains(t, inRun, "planning", "a conversation the run was given was stamped with the run's id")
}

// A state machine's gate names the state it stands at. Its stage_number is the
// count of transitions taken, which is no place in the machine. A pipeline's
// gate still names its stage.
func TestASuspendedGateNamesWhereTheRunStands(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		ckpt    *loomv1.WorkflowCheckpoint
		want    string
		mustNot string
	}{
		{
			name: "state machine",
			ckpt: &loomv1.WorkflowCheckpoint{
				StatePath:   []string{"P_REVIEW"},
				PendingGate: &loomv1.HITLGateRequest{StageNumber: 4, StageAgentId: "plan_reviewer"},
			},
			want: "at [P_REVIEW] (plan_reviewer)", mustNot: "stage 4",
		},
		{
			name: "pipeline",
			ckpt: &loomv1.WorkflowCheckpoint{
				PendingGate: &loomv1.HITLGateRequest{StageNumber: 2, StageAgentId: "writer"},
			},
			want: "at stage 2 (writer)",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			msg := (&WorkflowSuspended{Checkpoint: tt.ckpt}).Error()
			assert.Contains(t, msg, tt.want, "where the run stands")
			if tt.mustNot != "" {
				assert.NotContains(t, msg, tt.mustNot, "a transition count is not a stage")
			}
		})
	}
}

// The variables a stopped child worked out are read back when the child is
// taken up. A value that cannot be read is an error, not an empty set.
func TestStoppedChildVariablesThatCannotBeReadAreAnError(t *testing.T) {
	t.Parallel()
	got, err := decodeVars(varsJSON(map[string]string{"cursor": "4"}))
	require.NoError(t, err, "read what varsJSON wrote")
	assert.Equal(t, map[string]string{"cursor": "4"}, got, "the variables round-trip")

	empty, err := decodeVars("")
	require.NoError(t, err, "no variables is not an error")
	assert.Empty(t, empty, "no variables")

	_, err = decodeVars(`{"cursor": `)
	assert.Error(t, err, "a value that cannot be read must be an error")
}
