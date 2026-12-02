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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
)

// Every turn of the `answers` model costs turnCost (0.5). The machines below
// have a ceiling of capOf (1.25), so the third agent turn of a run is the
// first that takes the spending past the ceiling.
const capOf = 1.25

// said is an answers model whose every step ends with `done`.
func said() *answers {
	return &answers{say: func(string, int, string) string { return "x\n" + `{"signal":"done"}` }}
}

// step is an agent step of "worker" that routes `done` to next.
func step(next string) *loomv1.WorkflowState {
	return &loomv1.WorkflowState{Body: agentState("worker", "do it"), Route: map[string]*loomv1.Transition{"done": to(next)}}
}

// fourSteps is A -> B -> C -> D -> FIN with a cost ceiling. D has a gate, so
// a run that gets past C parks at D with its ceiling on the checkpoint.
func fourSteps(id string, maxCost float64) *loomv1.WorkflowPattern {
	d := step("FIN")
	d.HitlGate = &loomv1.HITLGate{PromptTemplate: "ok?"}
	p := wrap(&loomv1.StateMachinePattern{EntryState: "A", MaxCostUsd: maxCost, States: map[string]*loomv1.WorkflowState{
		"A": step("B"), "B": step("C"), "C": step("D"), "D": d, "FIN": {Terminal: true}}})
	p.WorkflowId = id
	return p
}

// parkedOnTheCap runs fourSteps until it parks on its cost ceiling at C.
func parkedOnTheCap(t *testing.T, id string) (*Orchestrator, *answers, *loomv1.WorkflowPattern, *loomv1.WorkflowCheckpoint) {
	t.Helper()
	model := said()
	orch := orchestratorWith(t, model)
	p := fourSteps(id, capOf)

	_, err := orch.ExecutePattern(context.Background(), p)
	var parked *WorkflowSuspended
	require.ErrorAs(t, err, &parked, "the run must park")
	require.Equal(t, loomv1.SuspendReason_SUSPEND_REASON_COST_CAP, parked.Checkpoint.GetSuspendReason(), "the park is on the cost ceiling")
	require.Equal(t, []string{"C"}, parked.Checkpoint.GetStatePath(), "the third turn is the one that passes the ceiling")
	require.InDelta(t, capOf, parked.Checkpoint.GetGrantedCostUsd(), 1e-9, "the ceiling in force at the park")
	require.Len(t, model.told("C"), 1, "C ran once before the park")
	return orch, model, p, parked.Checkpoint
}

// TestAReviseOnACostCapParkGrantsWhatAnApproveGrants: a person who answers a
// cost-cap park with anything but REJECT has decided that the run goes on.
// REVISE ran the state again under the old ceiling, so the state was paid for
// again and the run parked on the ceiling again. It now raises the ceiling to
// what was spent plus one max_cost_usd, as APPROVE does, and then runs the
// state again with the feedback.
func TestAReviseOnACostCapParkGrantsWhatAnApproveGrants(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	// What both decisions grant: the 1.5 spent at the park, plus one ceiling.
	const granted = 3*turnCost + capOf

	t.Run("REVISE runs the state once more with the feedback and does not park on the ceiling again", func(t *testing.T) {
		t.Parallel()
		orch, model, p, ckpt := parkedOnTheCap(t, "cap-revise")

		_, err := orch.ResumeWorkflow(ctx, p, ckpt, &loomv1.GateDecision{Action: loomv1.GateAction_GATE_ACTION_REVISE, Feedback: "be brief"})
		var next *WorkflowSuspended
		require.ErrorAs(t, err, &next, "the run parks at D's gate")
		assert.Equal(t, loomv1.SuspendReason_SUSPEND_REASON_GATE, next.Checkpoint.GetSuspendReason(),
			"the run must go on past C to D's gate, not park on the ceiling again")
		assert.Equal(t, []string{"D"}, next.Checkpoint.GetStatePath(), "the run stands at D")
		require.Len(t, model.told("C"), 2, "C must run once more")
		assert.Contains(t, model.told("C")[1], "be brief", "C's second turn must carry the feedback")
		assert.Len(t, model.told("A"), 1, "A must not run again")
		assert.Len(t, model.told("B"), 1, "B must not run again")
		assert.Len(t, model.told("D"), 1, "D must run once")
		assert.InDelta(t, granted, next.Checkpoint.GetGrantedCostUsd(), 1e-9,
			"granted_cost_usd must be what was spent at the park plus one max_cost_usd")
	})

	t.Run("APPROVE on the same park writes the same granted_cost_usd", func(t *testing.T) {
		t.Parallel()
		orch, model, p, ckpt := parkedOnTheCap(t, "cap-approve")

		_, err := orch.ResumeWorkflow(ctx, p, ckpt, &loomv1.GateDecision{Action: loomv1.GateAction_GATE_ACTION_APPROVE})
		var next *WorkflowSuspended
		require.ErrorAs(t, err, &next, "the run parks at D's gate")
		assert.Equal(t, loomv1.SuspendReason_SUSPEND_REASON_GATE, next.Checkpoint.GetSuspendReason(), "the run goes on to D's gate")
		assert.Len(t, model.told("C"), 1, "APPROVE goes on from C's answer: C must not run again")
		assert.InDelta(t, granted, next.Checkpoint.GetGrantedCostUsd(), 1e-9, "what APPROVE grants")
	})

	t.Run("REJECT ends the run and nothing runs", func(t *testing.T) {
		t.Parallel()
		orch, model, p, ckpt := parkedOnTheCap(t, "cap-reject")

		_, err := orch.ResumeWorkflow(ctx, p, ckpt, &loomv1.GateDecision{Action: loomv1.GateAction_GATE_ACTION_REJECT, Feedback: "too dear"})
		var rejected *GateRejected
		require.ErrorAs(t, err, &rejected, "REJECT must end the run as before")
		assert.Equal(t, "too dear", rejected.Feedback, "the feedback is kept")
		assert.Len(t, model.told("C"), 1, "C must not run again")
		assert.Empty(t, model.told("D"), "D must not run")
		assert.InDelta(t, capOf, ckpt.GetGrantedCostUsd(), 1e-9, "the checkpoint is not changed")
	})

	t.Run("REVISE parks on the ceiling again when that turn itself spends past the new ceiling", func(t *testing.T) {
		t.Parallel()
		// One turn costs 0.5 and the ceiling is 0.25: the first turn passes
		// it, and the turn REVISE runs costs more than the one further
		// ceiling it was granted.
		const small = 0.25
		model := said()
		orch := orchestratorWith(t, model)
		p := fourSteps("cap-small", small)
		_, err := orch.ExecutePattern(ctx, p)
		var first *WorkflowSuspended
		require.ErrorAs(t, err, &first, "the run must park")
		require.Equal(t, []string{"A"}, first.Checkpoint.GetStatePath(), "the first turn passes the ceiling")

		_, err = orch.ResumeWorkflow(ctx, p, first.Checkpoint, &loomv1.GateDecision{Action: loomv1.GateAction_GATE_ACTION_REVISE, Feedback: "be brief"})
		var again *WorkflowSuspended
		require.ErrorAs(t, err, &again, "the run must park again")
		assert.Equal(t, loomv1.SuspendReason_SUSPEND_REASON_COST_CAP, again.Checkpoint.GetSuspendReason(), "the turn spent past the new ceiling")
		assert.Equal(t, []string{"A"}, again.Checkpoint.GetStatePath(), "the run stands at A")
		assert.Len(t, model.told("A"), 2, "A ran once more")
		assert.InDelta(t, turnCost+small, again.Checkpoint.GetGrantedCostUsd(), 1e-9,
			"the ceiling in force is what was spent at the first park plus one max_cost_usd")
	})
}

// TestAReviseOnACostCapParkOfAChildGrantsTheChild: a run that parked because
// its child parked on the child's cost ceiling gives the decision to the
// child. REVISE must grant the child one further ceiling, as APPROVE does,
// and run the child's state again with the feedback.
func TestAReviseOnACostCapParkOfAChildGrantsTheChild(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	model := said()
	orch := orchestratorWith(t, model)
	child := wrap(&loomv1.StateMachinePattern{EntryState: "X", MaxCostUsd: capOf, States: map[string]*loomv1.WorkflowState{
		"X": step("Y"), "Y": step("Z"), "Z": step("DONE"), "DONE": {Terminal: true}}})
	p := wrap(&loomv1.StateMachinePattern{EntryState: "DEV", States: map[string]*loomv1.WorkflowState{
		"DEV": {Body: delegateTo(child), Route: map[string]*loomv1.Transition{"done": to("FIN")}},
		"FIN": {Terminal: true}}})
	p.WorkflowId = "cap-child"

	_, err := orch.ExecutePattern(ctx, p)
	var parked *WorkflowSuspended
	require.ErrorAs(t, err, &parked, "the run must park")
	require.Equal(t, loomv1.SuspendReason_SUSPEND_REASON_NESTED, parked.Checkpoint.GetSuspendReason(), "the parent parks around its child")
	inner := parked.Checkpoint.GetNestedCheckpoint()
	require.Equal(t, loomv1.SuspendReason_SUSPEND_REASON_COST_CAP, inner.GetSuspendReason(), "the child parked on its cost ceiling")
	require.Equal(t, []string{"Z"}, inner.GetStatePath(), "the child's third turn passes its ceiling")

	result, err := orch.ResumeWorkflow(ctx, p, parked.Checkpoint, &loomv1.GateDecision{Action: loomv1.GateAction_GATE_ACTION_REVISE, Feedback: "be brief"})
	require.NoError(t, err, "the child must go on under its raised ceiling and the run must end")
	assert.Equal(t, "FIN", result.GetMetadata()["terminal_state"], "the run ends at FIN")
	require.Len(t, model.told("Z"), 2, "the child's Z must run once more")
	assert.Contains(t, model.told("Z")[1], "be brief", "Z's second turn must carry the feedback")
	assert.Len(t, model.told("X"), 1, "X must not run again")
	assert.Len(t, model.told("Y"), 1, "Y must not run again")
}

// TestAReviseOnACostCapParkAtADelegateStateGrantsBeforeTheChildRuns: for a
// delegate state, a REVISE's feedback is the message the state is entered
// with. On a cost-cap park the ceiling must be raised first: the child's
// budget is a share of what the parent has left, and under the old ceiling
// nothing is left.
func TestAReviseOnACostCapParkAtADelegateStateGrantsBeforeTheChildRuns(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	model := said()
	orch := orchestratorWith(t, model)
	child := wrap(&loomv1.StateMachinePattern{EntryState: "X", States: map[string]*loomv1.WorkflowState{
		"X": step("DONE"), "DONE": {Terminal: true}}})
	gated := step("FIN")
	gated.HitlGate = &loomv1.HITLGate{PromptTemplate: "ok?"}
	p := wrap(&loomv1.StateMachinePattern{EntryState: "RUN", MaxCostUsd: capOf, States: map[string]*loomv1.WorkflowState{
		"RUN": {Body: delegateTo(child), Route: map[string]*loomv1.Transition{"done": to("B")}},
		"B":   gated, "FIN": {Terminal: true}}})
	p.WorkflowId = "cap-delegate"
	// The run stands at RUN, parked on the ceiling, with 1.5 spent.
	const spent = 1.5
	ckpt := &loomv1.WorkflowCheckpoint{
		CheckpointVersion: CheckpointVersion,
		WorkflowId:        p.WorkflowId,
		PatternType:       "state_machine",
		StatePath:         []string{"RUN"},
		SuspendReason:     loomv1.SuspendReason_SUSPEND_REASON_COST_CAP,
		GrantedCostUsd:    capOf,
		AllResults:        []*loomv1.AgentResult{{AgentId: "earlier", Cost: &loomv1.AgentExecutionCost{CostUsd: spent}}},
	}

	_, err := orch.ResumeWorkflow(ctx, p, ckpt, &loomv1.GateDecision{Action: loomv1.GateAction_GATE_ACTION_REVISE, Feedback: "go on with the rest"})
	var next *WorkflowSuspended
	require.ErrorAs(t, err, &next, "the run parks at B's gate")
	assert.Equal(t, loomv1.SuspendReason_SUSPEND_REASON_GATE, next.Checkpoint.GetSuspendReason(),
		"the child must run under the raised ceiling and the run must reach B's gate")
	assert.Equal(t, []string{"B"}, next.Checkpoint.GetStatePath(), "the run stands at B")
	require.Len(t, model.told("X"), 1, "the child's step must run")
	assert.Contains(t, model.told("X")[0], "go on with the rest", "the feedback is the message the child opens with")
	assert.InDelta(t, spent+capOf, next.Checkpoint.GetGrantedCostUsd(), 1e-9, "granted_cost_usd is what was spent plus one max_cost_usd")
}

// TestAReviseOnAParkThatIsNotACostCapGrantsNothing: the grant is for a
// cost-cap park only. A child that parked on a bubbled signal is run again
// with the feedback under the ceiling it had.
func TestAReviseOnAParkThatIsNotACostCapGrantsNothing(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	model := &answers{say: func(step string, _ int, _ string) string {
		if step == "ASK" {
			return "which one?\n" + `{"signal":"unclear"}`
		}
		return "x\n" + `{"signal":"done"}`
	}}
	orch := orchestratorWith(t, model)
	child := wrap(&loomv1.StateMachinePattern{EntryState: "ASK", MaxCostUsd: 10, BubbleSignals: []string{"unclear"},
		States: map[string]*loomv1.WorkflowState{
			"ASK":  {Body: agentState("worker", "ask"), Vocab: []string{"done", "unclear"}, Route: map[string]*loomv1.Transition{"done": to("DONE")}},
			"DONE": {Terminal: true}}})
	p := wrap(&loomv1.StateMachinePattern{EntryState: "DEV", States: map[string]*loomv1.WorkflowState{
		"DEV": {Body: delegateTo(child), Route: map[string]*loomv1.Transition{"done": to("FIN")}},
		"FIN": {Terminal: true}}})
	p.WorkflowId = "bubbled"

	_, err := orch.ExecutePattern(ctx, p)
	var parked *WorkflowSuspended
	require.ErrorAs(t, err, &parked, "the run must park")
	inner := parked.Checkpoint.GetNestedCheckpoint()
	require.Equal(t, loomv1.SuspendReason_SUSPEND_REASON_BUBBLED, inner.GetSuspendReason(), "the child parked on a bubbled signal")
	require.InDelta(t, 10.0, inner.GetGrantedCostUsd(), 1e-9, "the child's ceiling at the park")

	_, err = orch.ResumeWorkflow(ctx, p, parked.Checkpoint, &loomv1.GateDecision{Action: loomv1.GateAction_GATE_ACTION_REVISE, Feedback: "the first one"})
	var again *WorkflowSuspended
	require.ErrorAs(t, err, &again, "the child asks again, so the run parks again")
	inner = again.Checkpoint.GetNestedCheckpoint()
	require.Equal(t, loomv1.SuspendReason_SUSPEND_REASON_BUBBLED, inner.GetSuspendReason(), "the child parked on the bubbled signal again")
	require.Len(t, model.told("ASK"), 2, "ASK ran once more")
	assert.Contains(t, model.told("ASK")[1], "the first one", "ASK's second turn carries the feedback")
	assert.InDelta(t, 10.0, inner.GetGrantedCostUsd(), 1e-9, "a park that is not a cost cap grants no further ceiling")
}
