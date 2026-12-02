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

package workflowdef

import (
	"errors"
	"math"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
)

// edgeTo is an edge to a state.
func edgeTo(state string) *loomv1.Transition {
	return &loomv1.Transition{Target: &loomv1.Transition_NextState{NextState: state}}
}

// agentBody is the body of an agent state of the agent id.
func agentBody(id string) *loomv1.WorkflowState_Agent {
	return &loomv1.WorkflowState_Agent{Agent: &loomv1.AgentState{AgentId: id, Instructions: "do it"}}
}

// managed is a machine with a manager (LEAD), an agent step, a tool step, a
// step that runs one child machine with two ends, a step that runs a list,
// and a terminal state.
func managed() *loomv1.StateMachinePattern {
	child := &loomv1.WorkflowPattern{Pattern: &loomv1.WorkflowPattern_StateMachine{StateMachine: &loomv1.StateMachinePattern{
		EntryState: "A",
		States: map[string]*loomv1.WorkflowState{
			"A":      {Body: agentBody("worker"), Route: map[string]*loomv1.Transition{"done": edgeTo("Done")}},
			"Done":   {Terminal: true},
			"FAILED": {Terminal: true},
		},
	}}}
	return &loomv1.StateMachinePattern{
		EntryState: "WRITE",
		LogicSeat:  " LEAD ",
		States: map[string]*loomv1.WorkflowState{
			"WRITE": {Body: agentBody("worker"), Route: map[string]*loomv1.Transition{"done": edgeTo("CHECK")}},
			"CHECK": {Body: &loomv1.WorkflowState_Tool{Tool: &loomv1.ToolState{Tool: "check"}}, Route: map[string]*loomv1.Transition{"checked": edgeTo("ONE")}},
			"ONE": {Body: &loomv1.WorkflowState_Delegate{Delegate: &loomv1.DelegateState{Workflow: child}},
				Route: map[string]*loomv1.Transition{"done": edgeTo("NAMED")}},
			"NAMED": {Body: &loomv1.WorkflowState_Delegate{Delegate: &loomv1.DelegateState{WorkflowName: "saved"}},
				Route: map[string]*loomv1.Transition{"done": edgeTo("LIST"), "escalated": edgeTo("FIN")}},
			"LIST": {Body: &loomv1.WorkflowState_Delegate{Delegate: &loomv1.DelegateState{WorkflowName: "saved", ItemsKey: "units"}},
				Route: map[string]*loomv1.Transition{"fanned": edgeTo("FIN")}},
			"LEAD": {Body: agentBody("lead"), Route: map[string]*loomv1.Transition{"stop": edgeTo("FIN")}},
			"FIN":  {Terminal: true},
		},
	}
}

// TestSeatRoutesGivesTheManagerItsRoutes: each step's trouble goes to the
// manager, the manager can send the machine to each step by its name, a step
// that routes a word itself keeps its route, and the spec is not touched.
func TestSeatRoutesGivesTheManagerItsRoutes(t *testing.T) {
	t.Parallel()
	spec := managed()
	before, _ := proto.Clone(spec).(*loomv1.StateMachinePattern)

	var asked []string
	find := func(name string) (*loomv1.WorkflowPattern, error) {
		asked = append(asked, name)
		return &loomv1.WorkflowPattern{Pattern: &loomv1.WorkflowPattern_StateMachine{StateMachine: &loomv1.StateMachinePattern{
			States: map[string]*loomv1.WorkflowState{"DONE": {Terminal: true}, "BLOCKED": {Terminal: true}},
		}}}, nil
	}
	sm, err := SeatRoutes(spec, find)
	require.NoError(t, err, "a machine whose logic_seat is an agent state must be seated")
	require.True(t, proto.Equal(before, spec), "SeatRoutes must not change the spec it is given")
	require.NotSame(t, spec, sm, "a machine with a manager must be returned as a copy")

	next := func(state, signal string) string { return sm.GetStates()[state].GetRoute()[signal].GetNextState() }
	tests := []struct {
		name   string
		state  string
		signal string
		want   string
	}{
		{"an agent step's escalation goes to the manager", "WRITE", EscalateSignal, "LEAD"},
		{"a tool step's escalation goes to the manager", "CHECK", EscalateSignal, "LEAD"},
		{"a delegating step's stop of the work below goes to the manager", "ONE", EscalatedSignal, "LEAD"},
		{"an end of a child written into the step, other than done, goes to the manager", "ONE", "failed", "LEAD"},
		{"the done end of a child is not routed to the manager", "ONE", "done", "NAMED"},
		{"an end of a named child that find gives goes to the manager", "NAMED", "blocked", "LEAD"},
		{"a step that routes a word itself keeps its route", "NAMED", EscalatedSignal, "FIN"},
		{"a list step's stop goes to the manager", "LIST", EscalatedSignal, "LEAD"},
		{"the manager can send the machine to an agent step", "LEAD", "write", "WRITE"},
		{"the manager can send the machine to a tool step", "LEAD", "check", "CHECK"},
		{"the manager can send the machine to a delegating step", "LEAD", "one", "ONE"},
		{"the manager keeps its own route", "LEAD", "stop", "FIN"},
		{"the manager's own escalation stays unrouted", "LEAD", EscalateSignal, ""},
		{"the manager has no route to a terminal state", "LEAD", "fin", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, next(tt.state, tt.signal), "state %s, signal %q", tt.state, tt.signal)
		})
	}
	assert.Equal(t, []string{"saved"}, asked, "find is asked for the child of a step that runs one named child, and not for a list")
	assert.Equal(t, []string{"stop", "check", "list", "named", "one", "write"}, sm.GetStates()["LEAD"].GetVocab(),
		"the manager's words are its own routes, then each step's name in lower case")
	assert.Equal(t, "do it", sm.GetStates()["LEAD"].GetAgent().GetInstructions(), "SeatRoutes must not write the manager's instructions")
	assert.Empty(t, sm.GetStates()["LIST"].GetRoute()["blocked"].GetNextState(), "a list step does not end with its children's ends")
}

// TestSeatRoutesWithNoManagerOrABadOne: a machine that names no manager is
// returned as it is, and a logic_seat that is not an agent state is refused
// with the text ValidateStateMachine gives.
func TestSeatRoutesWithNoManagerOrABadOne(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		seat    string
		wantErr string
	}{
		{name: "no manager", seat: ""},
		{name: "only blanks", seat: "  "},
		{name: "a logic_seat that is not a state", seat: "NOPE", wantErr: `logic_seat "NOPE" is not a state of this loop`},
		{name: "a logic_seat that is not an agent state", seat: "FIN", wantErr: `logic_seat "FIN" is not an agent state`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			spec := managed()
			spec.LogicSeat = tt.seat
			sm, err := SeatRoutes(spec, nil)
			if tt.wantErr == "" {
				require.NoError(t, err, "a machine with no manager must be accepted")
				assert.Same(t, spec, sm, "a machine with no manager is returned as it is")
				return
			}
			require.ErrorIs(t, err, ErrInvalidMachine, "the refusal must be an ErrInvalidMachine")
			assert.Equal(t, tt.wantErr, err.Error(), "the refusal must be ValidateStateMachine's")
			assert.Equal(t, err.Error(), ValidateStateMachine(spec).Error(), "ValidateStateMachine must give the same text")
		})
	}
}

// TestStateVocabAndNormalizeSignal: the signals a state may end with, and the
// form a signal is compared in.
func TestStateVocabAndNormalizeSignal(t *testing.T) {
	t.Parallel()
	route := map[string]*loomv1.Transition{"done": edgeTo("FIN")}
	vocab := []struct {
		name string
		st   *loomv1.WorkflowState
		want []string
	}{
		{"an agent state with a route may also escalate", &loomv1.WorkflowState{Body: agentBody("worker"), Route: route}, []string{"done", EscalateSignal}},
		{"an agent state's declared words are normalized", &loomv1.WorkflowState{Body: agentBody("worker"), Vocab: []string{" Done. ", "Again!"}}, []string{"done", "again", EscalateSignal}},
		{"an agent state that declares escalate has it once", &loomv1.WorkflowState{Body: agentBody("worker"), Vocab: []string{"done", "escalate"}}, []string{"done", "escalate"}},
		{"an agent state with no route and no words may end with any signal", &loomv1.WorkflowState{Body: agentBody("worker")}, []string{}},
		{"a tool state is not given escalate", &loomv1.WorkflowState{Body: &loomv1.WorkflowState_Tool{Tool: &loomv1.ToolState{Tool: "check"}}, Route: route}, []string{"done"}},
	}
	for _, tt := range vocab {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, StateVocab(tt.st), "the state's words")
		})
	}

	signals := []struct{ in, want string }{
		{"done", "done"},
		{" Done ", "done"},
		{"DONE.", "done"},
		{"done!!", "done"},
		{"", ""},
	}
	for _, tt := range signals {
		assert.Equal(t, tt.want, NormalizeSignal(tt.in), "NormalizeSignal(%q)", tt.in)
	}
}

// TestChildEnds: the words a child machine can end with other than done.
func TestChildEnds(t *testing.T) {
	t.Parallel()
	machine := func(states ...string) *loomv1.WorkflowPattern {
		sm := &loomv1.StateMachinePattern{States: map[string]*loomv1.WorkflowState{"A": {Body: agentBody("worker")}}}
		for _, name := range states {
			sm.States[name] = &loomv1.WorkflowState{Terminal: true}
		}
		return &loomv1.WorkflowPattern{Pattern: &loomv1.WorkflowPattern_StateMachine{StateMachine: sm}}
	}
	tests := []struct {
		name  string
		child *loomv1.WorkflowPattern
		want  []string
	}{
		{"no child", nil, nil},
		{"a child that is not a state machine", &loomv1.WorkflowPattern{Pattern: &loomv1.WorkflowPattern_Pipeline{Pipeline: &loomv1.PipelinePattern{}}}, nil},
		{"a child that ends only in done", machine("DONE"), nil},
		{"done is compared without case", machine("Done", "FAILED"), []string{"failed"}},
		{"the ends are in lower case and sorted", machine("DONE", "Stuck", "BLOCKED"), []string{"blocked", "stuck"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, ChildEnds(tt.child), "the child's ends")
		})
	}
}

// TestParseHITLGate: the values of a hitl_gate block, for a pipeline stage
// and for a state.
func TestParseHITLGate(t *testing.T) {
	t.Parallel()
	gateOf := func(gate interface{}) map[string]interface{} { return map[string]interface{}{"hitl_gate": gate} }
	tests := []struct {
		name    string
		stage   map[string]interface{}
		want    *loomv1.HITLGate
		wantErr string
	}{
		{name: "no gate", stage: map[string]interface{}{"agent_id": "designer"}},
		{name: "a gate with no value", stage: gateOf(nil)},
		{name: "an empty gate", stage: gateOf(map[string]interface{}{}), want: &loomv1.HITLGate{}},
		{
			name: "every key",
			stage: gateOf(map[string]interface{}{"prompt_template": "ok?", "request_type": "approval", "revise_target_stage_id": "designer",
				"timeout_seconds": 60, "max_revisions": int64(3), "on_timeout": "approve"}),
			want: &loomv1.HITLGate{PromptTemplate: "ok?", RequestType: "approval", ReviseTargetStageId: "designer",
				TimeoutSeconds: 60, MaxRevisions: 3, OnTimeout: loomv1.GateTimeoutAction_GATE_TIMEOUT_ACTION_APPROVE},
		},
		{
			name:  "int32 values, and a number an int32 cannot hold",
			stage: gateOf(map[string]interface{}{"timeout_seconds": int32(30), "max_revisions": int64(math.MaxInt64), "on_timeout": "reject"}),
			want:  &loomv1.HITLGate{TimeoutSeconds: 30, MaxRevisions: math.MaxInt32, OnTimeout: loomv1.GateTimeoutAction_GATE_TIMEOUT_ACTION_REJECT},
		},
		{
			name:  "int64 timeout, int32 revisions, on_timeout fail",
			stage: gateOf(map[string]interface{}{"timeout_seconds": int64(90), "max_revisions": int32(1), "on_timeout": "fail"}),
			want:  &loomv1.HITLGate{TimeoutSeconds: 90, MaxRevisions: 1, OnTimeout: loomv1.GateTimeoutAction_GATE_TIMEOUT_ACTION_FAIL},
		},
		{
			// A definition that came through JSON holds its numbers as floats,
			// and YAML writes a float of a million or more as 2.592e+06.
			name:  "whole numbers held as floats",
			stage: gateOf(map[string]interface{}{"timeout_seconds": float64(2592000), "max_revisions": float64(2)}),
			want:  &loomv1.HITLGate{TimeoutSeconds: 2592000, MaxRevisions: 2},
		},
		{
			name:  "keys written with no value are keys that are not there",
			stage: gateOf(map[string]interface{}{"timeout_seconds": nil, "max_revisions": nil, "on_timeout": nil}),
			want:  &loomv1.HITLGate{},
		},
		{name: "a gate that is not a mapping", stage: gateOf("yes"), wantErr: "hitl_gate must be an object"},
		{name: "a quoted timeout", stage: gateOf(map[string]interface{}{"timeout_seconds": "60"}), wantErr: "hitl_gate.timeout_seconds must be an integer, got string"},
		{name: "a fraction for max_revisions", stage: gateOf(map[string]interface{}{"max_revisions": 1.5}), wantErr: "hitl_gate.max_revisions must be an integer, got float64"},
		{name: "an on_timeout that is not a string", stage: gateOf(map[string]interface{}{"on_timeout": 1}), wantErr: "hitl_gate.on_timeout must be a string"},
		{name: "an on_timeout that is not an action", stage: gateOf(map[string]interface{}{"on_timeout": "maybe"}), wantErr: `hitl_gate.on_timeout must be one of fail, reject, approve (got "maybe")`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := ParseHITLGate(tt.stage)
			if tt.wantErr != "" {
				require.Error(t, err, "the gate must be refused")
				assert.Equal(t, tt.wantErr, err.Error(), "the refusal must say what is wrong")
				assert.Nil(t, got, "a refused gate gives no gate")
				return
			}
			require.NoError(t, err, "the gate must be read")
			assert.True(t, proto.Equal(tt.want, got), "the gate read: want %v, got %v", tt.want, got)
		})
	}
}

// TestDefectfIsAnErrInvalidMachine: a refusal built with Defectf has the
// text alone and is found with errors.Is, also through a wrap.
func TestDefectfIsAnErrInvalidMachine(t *testing.T) {
	t.Parallel()
	err := Defectf("state %q delegates to %q", "RUN", "self")
	assert.Equal(t, `state "RUN" delegates to "self"`, err.Error(), "the text is the defect alone")
	assert.ErrorIs(t, err, ErrInvalidMachine, "a defect is an ErrInvalidMachine")
	assert.NotErrorIs(t, err, ErrInvalidWorkflow, "a defect is not an ErrInvalidWorkflow until the loader says so")
	wrapped := errors.Join(ErrInvalidWorkflow, err)
	assert.ErrorIs(t, wrapped, ErrInvalidMachine, "a wrapped defect is still an ErrInvalidMachine")
}
