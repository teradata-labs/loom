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
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/agent"
	"github.com/teradata-labs/loom/pkg/observability"
)

// machineYAML is a state-machine workflow file with spec as the body of its
// `spec:` block (the lines after `type: state-machine`).
func machineYAML(spec string) []byte {
	return []byte("apiVersion: loom/v1\nkind: Workflow\nmetadata:\n  name: checked\nspec:\n  type: state-machine\n" + spec)
}

// workerStep is an agent state of the agent "worker" that routes `done`.
func workerStep(next string) *loomv1.WorkflowState {
	return &loomv1.WorkflowState{Body: agentState("worker", "do it"), Route: map[string]*loomv1.Transition{"done": to(next)}}
}

// definitionDefects has one row per check of ValidateStateMachine: the same
// defect written as YAML and built as a message, and the text of the refusal.
var definitionDefects = []struct {
	name    string
	yaml    string
	machine *loomv1.StateMachinePattern
	want    string
}{
	{
		name: "logic_seat is not a state",
		yaml: `  entry_state: DO
  logic_seat: NOPE
  states:
    DO: {agent: {agent_id: worker}, route: {done: FIN}}
    FIN: {terminal: true}
`,
		machine: &loomv1.StateMachinePattern{EntryState: "DO", LogicSeat: "NOPE", States: map[string]*loomv1.WorkflowState{
			"DO": workerStep("FIN"), "FIN": {Terminal: true}}},
		want: `logic_seat "NOPE" is not a state of this loop`,
	},
	{
		name: "logic_seat is not an agent state",
		yaml: `  entry_state: DO
  logic_seat: FIN
  states:
    DO: {agent: {agent_id: worker}, route: {done: FIN}}
    FIN: {terminal: true}
`,
		machine: &loomv1.StateMachinePattern{EntryState: "DO", LogicSeat: "FIN", States: map[string]*loomv1.WorkflowState{
			"DO": workerStep("FIN"), "FIN": {Terminal: true}}},
		want: `logic_seat "FIN" is not an agent state`,
	},
	{
		name:    "no states",
		yaml:    "  entry_state: DO\n  states: {}\n",
		machine: &loomv1.StateMachinePattern{EntryState: "DO"},
		want:    "state machine has no states",
	},
	{
		name: "no entry_state",
		yaml: `  states:
    FIN: {terminal: true}
`,
		machine: &loomv1.StateMachinePattern{States: map[string]*loomv1.WorkflowState{"FIN": {Terminal: true}}},
		want:    "state machine has no entry_state",
	},
	{
		name: "entry_state is not a state",
		yaml: `  entry_state: NOPE
  states:
    FIN: {terminal: true}
`,
		machine: &loomv1.StateMachinePattern{EntryState: "NOPE", States: map[string]*loomv1.WorkflowState{"FIN": {Terminal: true}}},
		want:    `entry_state "NOPE" is not a state in this machine`,
	},
	{
		name: "a state with no body that is not terminal",
		yaml: `  entry_state: DO
  states:
    DO: {route: {done: FIN}}
    FIN: {terminal: true}
`,
		machine: &loomv1.StateMachinePattern{EntryState: "DO", States: map[string]*loomv1.WorkflowState{
			"DO": {Route: map[string]*loomv1.Transition{"done": to("FIN")}}, "FIN": {Terminal: true}}},
		want: `state "DO" has no body and is not terminal`,
	},
	{
		name: "an agent body with no agent_id",
		yaml: `  entry_state: DO
  states:
    DO: {agent: {instructions: do it}, route: {done: FIN}}
    FIN: {terminal: true}
`,
		machine: &loomv1.StateMachinePattern{EntryState: "DO", States: map[string]*loomv1.WorkflowState{
			"DO":  {Body: agentState("", "do it"), Route: map[string]*loomv1.Transition{"done": to("FIN")}},
			"FIN": {Terminal: true}}},
		want: `state "DO" has an agent body with no agent_id`,
	},
	{
		name: "a route to a state that is not there",
		yaml: `  entry_state: DO
  states:
    DO: {agent: {agent_id: worker}, route: {done: GHOST}}
    FIN: {terminal: true}
`,
		machine: &loomv1.StateMachinePattern{EntryState: "DO", States: map[string]*loomv1.WorkflowState{
			"DO": workerStep("GHOST"), "FIN": {Terminal: true}}},
		want: `state "DO" signal "done" routes to unknown state "GHOST"`,
	},
	{
		name: "an edge with enter whose destination runs no child",
		yaml: `  entry_state: DO
  states:
    DO: {agent: {agent_id: worker}, route: {done: {next_state: CHECK, enter: PROVE}}}
    CHECK: {agent: {agent_id: worker}, route: {done: FIN}}
    FIN: {terminal: true}
`,
		machine: &loomv1.StateMachinePattern{EntryState: "DO", States: map[string]*loomv1.WorkflowState{
			"DO": {Body: agentState("worker", "do it"), Route: map[string]*loomv1.Transition{
				"done": {Target: &loomv1.Transition_NextState{NextState: "CHECK"}, Enter: "PROVE"}}},
			"CHECK": workerStep("FIN"), "FIN": {Terminal: true}}},
		want: `state "DO" signal "done" says where a child takes up, and "CHECK" runs no child`,
	},
	{
		name: "an edge with neither a destination nor a tool",
		yaml: `  entry_state: DO
  states:
    DO: {agent: {agent_id: worker}, route: {done: {checkpoint: true}}}
    FIN: {terminal: true}
`,
		machine: &loomv1.StateMachinePattern{EntryState: "DO", States: map[string]*loomv1.WorkflowState{
			"DO":  {Body: agentState("worker", "do it"), Route: map[string]*loomv1.Transition{"done": {Checkpoint: true}}},
			"FIN": {Terminal: true}}},
		want: `state "DO" signal "done" has neither a destination nor a tool to compute one`,
	},
	{
		name: "a gate whose revise target is not a state",
		yaml: `  entry_state: DO
  states:
    DO:
      agent: {agent_id: worker}
      hitl_gate: {revise_target_stage_id: GHOST}
      route: {done: FIN}
    FIN: {terminal: true}
`,
		machine: &loomv1.StateMachinePattern{EntryState: "DO", States: map[string]*loomv1.WorkflowState{
			"DO": {Body: agentState("worker", "do it"), HitlGate: &loomv1.HITLGate{ReviseTargetStageId: "GHOST"},
				Route: map[string]*loomv1.Transition{"done": to("FIN")}},
			"FIN": {Terminal: true}}},
		want: `state "DO" gate names unknown revise target "GHOST"`,
	},
	{
		name: "no terminal state",
		yaml: `  entry_state: DO
  states:
    DO: {agent: {agent_id: worker}, route: {done: DO}}
`,
		machine: &loomv1.StateMachinePattern{EntryState: "DO", States: map[string]*loomv1.WorkflowState{"DO": workerStep("DO")}},
		want:    "state machine has no terminal state — a walk could never end",
	},
	{
		name: "two delegate states whose children could share an id",
		yaml: `  entry_state: RUN
  states:
    RUN: {delegate: {workflow: task, items_key: items}, route: {fanned: RUN-a}}
    RUN-a: {delegate: {workflow: task}, route: {done: FIN}}
    FIN: {terminal: true}
`,
		machine: &loomv1.StateMachinePattern{EntryState: "RUN", States: map[string]*loomv1.WorkflowState{
			"RUN": {Body: &loomv1.WorkflowState_Delegate{Delegate: &loomv1.DelegateState{WorkflowName: "task", ItemsKey: "items"}},
				Route: map[string]*loomv1.Transition{"fanned": to("RUN-a")}},
			"RUN-a": {Body: &loomv1.WorkflowState_Delegate{Delegate: &loomv1.DelegateState{WorkflowName: "task"}},
				Route: map[string]*loomv1.Transition{"done": to("FIN")}},
			"FIN": {Terminal: true}}},
		want: `states "RUN" and "RUN-a" both run children, and "RUN-a" is "RUN" followed by "-"`,
	},
	{
		name: "a defect of a child written into a delegate state",
		yaml: `  entry_state: DEV
  states:
    DEV:
      delegate:
        workflow:
          type: state-machine
          entry_state: DO
          logic_seat: FIN
          states:
            DO: {agent: {agent_id: worker}, route: {done: FIN}}
            FIN: {terminal: true}
      route: {done: FIN}
    FIN: {terminal: true}
`,
		machine: &loomv1.StateMachinePattern{EntryState: "DEV", States: map[string]*loomv1.WorkflowState{
			"DEV": {Body: delegateTo(wrap(&loomv1.StateMachinePattern{EntryState: "DO", LogicSeat: "FIN",
				States: map[string]*loomv1.WorkflowState{"DO": workerStep("FIN"), "FIN": {Terminal: true}}})),
				Route: map[string]*loomv1.Transition{"done": to("FIN")}},
			"FIN": {Terminal: true}}},
		want: `state "DEV" delegated workflow: `,
	},
	{
		name: "a wait state with none of its three fields",
		yaml: `  entry_state: DO
  states:
    DO: {wait: {}, route: {done: FIN}}
    FIN: {terminal: true}
`,
		machine: &loomv1.StateMachinePattern{EntryState: "DO", States: map[string]*loomv1.WorkflowState{
			"DO": {Body: &loomv1.WorkflowState_Wait{Wait: &loomv1.WaitState{}}, Route: map[string]*loomv1.Transition{"done": to("FIN")}}, "FIN": {Terminal: true}}},
		want: `state "DO" wait: needs one of seconds, until and from_var; it has none`,
	},
	{
		name: "a wait state with two of its three fields",
		yaml: `  entry_state: DO
  states:
    DO: {wait: {seconds: 60, from_var: delay}, route: {done: FIN}}
    FIN: {terminal: true}
`,
		machine: &loomv1.StateMachinePattern{EntryState: "DO", States: map[string]*loomv1.WorkflowState{
			"DO": {Body: &loomv1.WorkflowState_Wait{Wait: &loomv1.WaitState{Seconds: 60, FromVar: "delay"}}, Route: map[string]*loomv1.Transition{"done": to("FIN")}}, "FIN": {Terminal: true}}},
		want: `state "DO" wait: takes one of seconds, until and from_var; it has seconds and from_var`,
	},
	{
		name: "a wait state whose seconds are above the bound",
		yaml: `  entry_state: DO
  states:
    DO: {wait: {seconds: 315360001}, route: {done: FIN}}
    FIN: {terminal: true}
`,
		machine: &loomv1.StateMachinePattern{EntryState: "DO", States: map[string]*loomv1.WorkflowState{
			"DO": {Body: &loomv1.WorkflowState_Wait{Wait: &loomv1.WaitState{Seconds: 315360001}}, Route: map[string]*loomv1.Transition{"done": to("FIN")}}, "FIN": {Terminal: true}}},
		want: `state "DO" wait.seconds: must be from 1 to 315360000 (MaxWaitSeconds, ten years of 365 days), got 315360001`,
	},
	{
		name: "a wait state whose until is not a time",
		yaml: `  entry_state: DO
  states:
    DO: {wait: {until: "next week"}, route: {done: FIN}}
    FIN: {terminal: true}
`,
		machine: &loomv1.StateMachinePattern{EntryState: "DO", States: map[string]*loomv1.WorkflowState{
			"DO": {Body: &loomv1.WorkflowState_Wait{Wait: &loomv1.WaitState{Until: "next week"}}, Route: map[string]*loomv1.Transition{"done": to("FIN")}}, "FIN": {Terminal: true}}},
		want: `state "DO" wait.until: must be a time in RFC 3339, for example 2027-01-31T09:00:00Z; got "next week"`,
	},
	{
		name: "a wait state whose from_var is blank",
		yaml: `  entry_state: DO
  states:
    DO: {wait: {from_var: "  "}, route: {done: FIN}}
    FIN: {terminal: true}
`,
		machine: &loomv1.StateMachinePattern{EntryState: "DO", States: map[string]*loomv1.WorkflowState{
			"DO": {Body: &loomv1.WorkflowState_Wait{Wait: &loomv1.WaitState{FromVar: "  "}}, Route: map[string]*loomv1.Transition{"done": to("FIN")}}, "FIN": {Terminal: true}}},
		want: `state "DO" wait.from_var: must name a run variable; it is blank`,
	},
	{
		name: "a wait state with a gate",
		yaml: `  entry_state: DO
  states:
    DO: {wait: {seconds: 60}, route: {done: FIN}, hitl_gate: {prompt_template: go on}}
    FIN: {terminal: true}
`,
		machine: &loomv1.StateMachinePattern{EntryState: "DO", States: map[string]*loomv1.WorkflowState{
			"DO": {Body: &loomv1.WorkflowState_Wait{Wait: &loomv1.WaitState{Seconds: 60}}, Route: map[string]*loomv1.Transition{"done": to("FIN")}, HitlGate: &loomv1.HITLGate{PromptTemplate: "go on"}}, "FIN": {Terminal: true}}},
		want: `state "DO" is a wait state and has a hitl_gate; a wait state takes no gate`,
	},
	{
		name: "a wait state with a route other than done",
		yaml: `  entry_state: DO
  states:
    DO: {wait: {seconds: 60}, route: {done: FIN, late: FIN}}
    FIN: {terminal: true}
`,
		machine: &loomv1.StateMachinePattern{EntryState: "DO", States: map[string]*loomv1.WorkflowState{
			"DO": {Body: &loomv1.WorkflowState_Wait{Wait: &loomv1.WaitState{Seconds: 60}}, Route: map[string]*loomv1.Transition{"done": to("FIN"), "late": to("FIN")}}, "FIN": {Terminal: true}}},
		want: `state "DO" route.late: a wait state routes "done" and no other word`,
	},
	{
		name: "a wait state with no done route",
		yaml: `  entry_state: DO
  states:
    DO: {wait: {seconds: 60}, route: {}}
    FIN: {terminal: true}
`,
		machine: &loomv1.StateMachinePattern{EntryState: "DO", States: map[string]*loomv1.WorkflowState{
			"DO": {Body: &loomv1.WorkflowState_Wait{Wait: &loomv1.WaitState{Seconds: 60}}, Route: map[string]*loomv1.Transition{}}, "FIN": {Terminal: true}}},
		want: `state "DO" route: a wait state needs the route "done"`,
	},
}

// TestADefinitionDefectIsRefusedAtLoadAndByTheEngine: a machine whose
// definition alone shows a defect is refused by the YAML loader (`looms
// workflow validate`, a dry run, a saved workflow that looms serve loads)
// and by the engine before any state runs, with the same sentinel and the
// same text. Before, the loader made only some of these checks: a logic_seat
// that is not an agent state, an `enter` edge to a state that runs no child
// and two delegate states whose children could share an id passed `validate`
// and were refused by `run`.
func TestADefinitionDefectIsRefusedAtLoadAndByTheEngine(t *testing.T) {
	t.Parallel()
	for _, tt := range definitionDefects {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			t.Run("the function", func(t *testing.T) {
				err := ValidateStateMachine(tt.machine)
				require.ErrorIs(t, err, ErrInvalidMachine, "the defect must be an ErrInvalidMachine")
				assert.ErrorContains(t, err, tt.want, "the refusal must say what is wrong")
			})

			t.Run("the loader", func(t *testing.T) {
				_, err := LoadWorkflowFromYAMLBytes(machineYAML(tt.yaml))
				require.Error(t, err, "the loader must refuse the machine")
				assert.ErrorIs(t, err, ErrInvalidMachine, "the loader's refusal must be an ErrInvalidMachine")
				assert.ErrorIs(t, err, ErrInvalidWorkflow, "the loader's refusal must stay an ErrInvalidWorkflow")
				assert.ErrorContains(t, err, tt.want, "the loader must give the engine's text")
			})

			t.Run("the engine", func(t *testing.T) {
				model := &answers{say: func(string, int, string) string { return "x\n" + `{"signal":"done"}` }}
				orch := orchestratorWith(t, model)
				p := wrap(tt.machine)
				p.WorkflowId = "defect"

				_, err := orch.ExecutePattern(context.Background(), p)
				require.Error(t, err, "the engine must refuse the machine")
				var refused *NotWalkable
				require.ErrorAs(t, err, &refused, "the refusal must be a NotWalkable: nothing ran")
				assert.ErrorIs(t, err, ErrInvalidMachine, "the engine's refusal must be an ErrInvalidMachine")
				assert.ErrorContains(t, err, tt.want, "the engine must give the same text as the loader")
				assert.Empty(t, model.prompts, "no state may run")
				assert.ErrorIs(t, orch.CanWalk(context.Background(), p), ErrInvalidMachine, "CanWalk must refuse it too")
			})
		})
	}
}

// TestHostChecksAreStillMadeAtRun: what needs the host is not a defect of the
// definition. The loader accepts the machine, ValidateStateMachine accepts it,
// and the engine refuses it before any state runs with an error that is not
// an ErrInvalidMachine.
func TestHostChecksAreStillMadeAtRun(t *testing.T) {
	t.Parallel()
	const agentMachine = `  entry_state: DO
  states:
    DO: {agent: {agent_id: worker}, route: {done: FIN}}
    FIN: {terminal: true}
`
	const toolMachine = `  entry_state: DO
  states:
    DO: {tool: {name: publish}, route: {done: FIN}}
    FIN: {terminal: true}
`
	withEventLog := func(t *testing.T, model *answers) *agent.Agent {
		return machineAgent(t, "worker", machineStore(t), model)
	}
	tests := []struct {
		name     string
		yaml     string
		agent    func(t *testing.T, model *answers) *agent.Agent
		wantIs   error
		wantText string
	}{
		{
			name: "an agent with no event log",
			yaml: agentMachine,
			agent: func(t *testing.T, model *answers) *agent.Agent {
				return agent.NewAgent(&mockBackend{}, model, agent.WithName("worker"))
			},
			wantIs:   ErrNoEventLog,
			wantText: `agent "worker"`,
		},
		{
			name:     "an agent the host does not have",
			yaml:     agentMachine,
			wantText: `state "DO"`,
		},
		{
			name:     "a tool state with no ToolExecutor",
			yaml:     toolMachine,
			agent:    withEventLog,
			wantText: `state "DO" calls tool "publish" but no ToolExecutor is configured`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			p, err := LoadWorkflowFromYAMLBytes(machineYAML(tt.yaml))
			require.NoError(t, err, "the loader must accept a definition with no defect")
			require.NoError(t, ValidateStateMachine(p.GetStateMachine()), "the definition has no defect")
			p.WorkflowId = "host-check"

			model := &answers{say: func(string, int, string) string { return "x\n" + `{"signal":"done"}` }}
			orch := NewOrchestrator(Config{PatternPolicy: PatternPolicy{Operator: true}, Logger: zaptest.NewLogger(t), Tracer: observability.NewNoOpTracer()})
			if tt.agent != nil {
				orch.RegisterAgent("worker", tt.agent(t, model))
			}

			_, err = orch.ExecutePattern(context.Background(), p)
			var refused *NotWalkable
			require.ErrorAs(t, err, &refused, "the engine must refuse the machine before any state runs")
			assert.NotErrorIs(t, err, ErrInvalidMachine, "a refusal that depends on the host is not a defect of the definition")
			if tt.wantIs != nil {
				assert.ErrorIs(t, err, tt.wantIs, "the refusal must keep its own sentinel")
			}
			assert.ErrorContains(t, err, tt.wantText, "the refusal must say what the host lacks")
			assert.Empty(t, model.prompts, "no state may run")
		})
	}
}

// savedWorkflows writes each file as <name>.yaml into a new folder and
// returns a resolver over it.
func savedWorkflows(t *testing.T, files map[string]string) WorkflowResolver {
	t.Helper()
	dir := t.TempDir()
	for name, spec := range files {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name+".yaml"), machineYAML(spec), 0o600), "write the saved workflow %s", name)
	}
	return WorkflowsIn(dir)
}

// delegatesTo is the spec of a machine with one delegate state that names a
// workflow.
func delegatesTo(name string) string {
	return "  entry_state: RUN\n  states:\n    RUN: {delegate: {workflow: " + name + "}, route: {done: FIN}}\n    FIN: {terminal: true}\n"
}

// TestCheckNamedWorkflows: the workflows a machine names are read before a
// run, as far as they can be found. A name that reaches itself is refused
// with the chain; the engine refuses it only when the state that closes the
// chain is entered.
func TestCheckNamedWorkflows(t *testing.T) {
	t.Parallel()
	notFound := func(err error) bool { return errors.Is(err, ErrWorkflowNotFound) }
	const leaf = "  entry_state: FIN\n  states:\n    FIN: {terminal: true}\n"

	tests := []struct {
		name         string
		top          string
		saved        map[string]string
		wantErr      string
		wantInvalid  bool
		wantFound    []string
		wantNotFound []string
	}{
		{
			name:      "named workflows that are there are read and checked",
			top:       delegatesTo("a"),
			saved:     map[string]string{"a": delegatesTo("b"), "b": leaf},
			wantFound: []string{"a", "b"},
		},
		{
			name:         "a name with no saved workflow is reported, not refused",
			top:          delegatesTo("gone"),
			saved:        map[string]string{},
			wantNotFound: []string{"gone"},
		},
		{
			name:        "a name that delegates to itself",
			top:         delegatesTo("self"),
			saved:       map[string]string{"self": delegatesTo("self")},
			wantErr:     `state "RUN" delegates to "self": state "RUN" delegates to "self", which delegates to itself through self -> self`,
			wantInvalid: true,
		},
		{
			name:        "a name that reaches itself through another",
			top:         delegatesTo("a"),
			saved:       map[string]string{"a": delegatesTo("b"), "b": delegatesTo("a")},
			wantErr:     `which delegates to itself through a -> b -> a`,
			wantInvalid: true,
		},
		{
			name:        "a named machine with a defect of its definition",
			top:         delegatesTo("bad"),
			saved:       map[string]string{"bad": "  entry_state: DO\n  logic_seat: FIN\n  states:\n    DO: {agent: {agent_id: worker}, route: {done: FIN}}\n    FIN: {terminal: true}\n"},
			wantErr:     `state "RUN" delegates to "bad": load workflow "bad": invalid workflow structure: logic_seat "FIN" is not an agent state`,
			wantInvalid: true,
		},
		{
			name: "a name inside a child written into a state",
			top: `  entry_state: DEV
  states:
    DEV:
      delegate:
        workflow:
          type: state-machine
          entry_state: RUN
          states:
            RUN: {delegate: {workflow: self}, route: {done: FIN}}
            FIN: {terminal: true}
      route: {done: FIN}
    FIN: {terminal: true}
`,
			saved:       map[string]string{"self": delegatesTo("self")},
			wantErr:     `state "DEV" delegated workflow: state "RUN" delegates to "self": `,
			wantInvalid: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			top, err := LoadWorkflowFromYAMLBytes(machineYAML(tt.top))
			require.NoError(t, err, "the top machine has no defect of its own")

			got, err := CheckNamedWorkflows(context.Background(), top.GetStateMachine(), savedWorkflows(t, tt.saved), notFound)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr, "the refusal must name the states and the chain")
				assert.Equal(t, tt.wantInvalid, errors.Is(err, ErrInvalidMachine), "whether the refusal is an ErrInvalidMachine")
				return
			}
			require.NoError(t, err, "nothing to refuse")
			assert.Equal(t, tt.wantFound, got.Found, "the names read and checked")
			assert.Equal(t, tt.wantNotFound, got.NotFound, "the names with no saved workflow")
		})
	}
}

// TestCheckNamedWorkflows_StopsWhenTheContextIsDone: the walk reads files, so
// it stops for a cancelled context.
func TestCheckNamedWorkflows_StopsWhenTheContextIsDone(t *testing.T) {
	t.Parallel()
	top, err := LoadWorkflowFromYAMLBytes(machineYAML(delegatesTo("a")))
	require.NoError(t, err, "load the top machine")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err = CheckNamedWorkflows(ctx, top.GetStateMachine(), savedWorkflows(t, nil), nil)
	assert.ErrorIs(t, err, context.Canceled, "a cancelled walk must say so")
}
