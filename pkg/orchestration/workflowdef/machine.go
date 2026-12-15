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
	"fmt"
	"sort"
	"strings"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
)

// This file holds the checks of a state machine that need only its
// definition: no agents, no tools, no event log, no resolver. They are made
// wherever a definition is accepted (the YAML loader, pkg/validation) and
// again by the engine before any state runs (StateMachineExecutor.validate in
// pkg/orchestration), through one function, so a machine is refused with the
// same error at every place.

// ErrInvalidMachine marks every refusal of ValidateStateMachine. The YAML
// loader returns it beside ErrInvalidWorkflow, and the engine returns it
// inside a *NotWalkable, so a host tells a defect of the definition from a
// refusal that depends on the host (an agent with no event log, a tool no
// agent has, a folder the host does not allow) with errors.Is.
// pkg/orchestration exports it as orchestration.ErrInvalidMachine (the same
// value).
var ErrInvalidMachine = errors.New("the state machine's definition is not valid")

// machineDefect is one defect of a definition. Its text is the defect alone,
// with no prefix, so the engine's refusals read as they did before the checks
// were shared; errors.Is(err, ErrInvalidMachine) finds it.
type machineDefect struct{ msg string }

func (d *machineDefect) Error() string { return d.msg }

// Is reports that a machineDefect is an ErrInvalidMachine.
func (d *machineDefect) Is(target error) bool { return target == ErrInvalidMachine }

// Defectf builds a refusal that is an ErrInvalidMachine, with the formatted
// text and no prefix. The checks of this package call it, and so does a check
// of a definition that cannot be here because it needs a host:
// orchestration.CheckNamedWorkflows, which reads the saved workflows.
func Defectf(format string, args ...any) error {
	return &machineDefect{msg: fmt.Sprintf(format, args...)}
}

// ValidateStateMachine reports the first defect of a state machine that its
// definition alone shows, as an error that is an ErrInvalidMachine; nil when
// there is none. It needs no host: it reads no agent, no tool, no event log
// and no named workflow.
//
// It checks, in this order:
//
//   - logic_seat names a state, and that state is an agent state;
//   - the machine has states, and entry_state names one;
//   - every state that is not terminal has a body, and an agent body has an
//     agent_id;
//   - a tool (a state's body, an edge's hook or next_tool) gives params or
//     args and not both, and its args keep the "$" rule; only a state's body
//     has an output_var, and its name is one a state may write; only a
//     state's body has a route_on (checkToolCall);
//   - a tool state that routes on its status has the route `ok`, may have
//     `error`, and has no other route (checkStatusRoutes);
//   - a wait state sets exactly one of seconds, until and from_var, with a
//     value the engine can read; it has no gate and no vocab, is not
//     terminal, and has the route `done` and no other (checkWait);
//   - every edge has a destination state that exists, or a tool that computes
//     one; an edge with `enter` goes to a delegate state;
//   - a gate's revise_target_stage_id names a state;
//   - the machine has a terminal state;
//   - no two delegate states could give two children one id;
//   - every child machine written into a delegate state passes the same
//     checks.
//
// The YAML loader (LoadStateMachine, so pkg/validation too) and the engine
// (StateMachineExecutor.validate, so Execute, Resume and CanWalk) call it. A
// host that builds the proto message itself can call it, as
// orchestration.ValidateStateMachine, before it stores or runs the machine.
//
// What it does not check needs the host, and the engine checks it before any
// state runs: that each agent exists and has an event log, that a
// ToolExecutor is there and has each tool, and what PatternPolicy allows (the
// folders, a remote machine's tools). A workflow that a delegate state names
// is read when that state is entered; orchestration.CheckNamedWorkflows reads
// it earlier.
func ValidateStateMachine(sm *loomv1.StateMachinePattern) error {
	if err := checkLogicSeat(sm); err != nil {
		return err
	}
	states := sm.GetStates()
	if len(states) == 0 {
		return Defectf("state machine has no states")
	}
	entry := sm.GetEntryState()
	if entry == "" {
		return Defectf("state machine has no entry_state")
	}
	if _, ok := states[entry]; !ok {
		return Defectf("entry_state %q is not a state in this machine", entry)
	}

	names := make([]string, 0, len(states))
	for name := range states {
		names = append(names, name)
	}
	sort.Strings(names)

	terminals := 0
	for _, name := range names {
		st := states[name]
		if st.GetTerminal() {
			terminals++
		} else if st.GetBody() == nil {
			return Defectf("state %q has no body and is not terminal", name)
		}
		if b := st.GetAgent(); b != nil && b.GetAgentId() == "" {
			return Defectf("state %q has an agent body with no agent_id", name)
		}
		if err := checkToolCall(fmt.Sprintf("state %q tool", name), st.GetTool(), true); err != nil {
			return err
		}
		if err := checkStatusRoutes(name, st); err != nil {
			return err
		}
		if err := checkWait(name, st); err != nil {
			return err
		}
		signals := make([]string, 0, len(st.GetRoute()))
		for signal := range st.GetRoute() {
			signals = append(signals, signal)
		}
		sort.Strings(signals)
		for _, signal := range signals {
			tr := st.GetRoute()[signal]
			if next := tr.GetNextState(); next != "" {
				to, ok := states[next]
				if !ok {
					return Defectf("state %q signal %q routes to unknown state %q", name, signal, next)
				}
				if tr.GetEnter() != "" && to.GetDelegate() == nil {
					return Defectf("state %q signal %q says where a child takes up, and %q runs no child", name, signal, next)
				}
			} else if tr.GetNextTool() == nil {
				return Defectf("state %q signal %q has neither a destination nor a tool to compute one", name, signal)
			}
			if err := checkToolCall(fmt.Sprintf("state %q signal %q hook", name, signal), tr.GetHook(), false); err != nil {
				return err
			}
			if err := checkToolCall(fmt.Sprintf("state %q signal %q next_tool", name, signal), tr.GetNextTool(), false); err != nil {
				return err
			}
		}
		if target := st.GetHitlGate().GetReviseTargetStageId(); target != "" {
			if _, ok := states[target]; !ok {
				return Defectf("state %q gate names unknown revise target %q", name, target)
			}
		}
	}
	if terminals == 0 {
		return Defectf("state machine has no terminal state — a walk could never end")
	}
	if err := distinctChildIDs(sm); err != nil {
		return err
	}
	// A child written into a state is a part of this definition: it is
	// refused here, before any state of its parent runs, and not when the
	// state that runs it is entered.
	for _, name := range names {
		child := states[name].GetDelegate().GetWorkflow().GetStateMachine()
		if child == nil {
			continue
		}
		if err := ValidateStateMachine(child); err != nil {
			return fmt.Errorf("state %q delegated workflow: %w", name, err)
		}
	}
	return nil
}

// checkLogicSeat refuses a machine whose logic_seat does not name an agent
// state. ValidateStateMachine and SeatRoutes call it.
func checkLogicSeat(sm *loomv1.StateMachinePattern) error {
	seat := strings.TrimSpace(sm.GetLogicSeat())
	if seat == "" {
		return nil
	}
	manager, ok := sm.GetStates()[seat]
	if !ok {
		return Defectf("logic_seat %q is not a state of this loop", seat)
	}
	if manager.GetAgent() == nil {
		return Defectf("logic_seat %q is not an agent state", seat)
	}
	return nil
}

// distinctChildIDs refuses a machine in which two states that run children
// could give two different children the same id. A child's id is its parent's
// id, the state that runs it and its item, joined by "-" (childID in
// pkg/orchestration), so a state named "RUN-a" and a state "RUN" running an
// item "a" name the same child. The two would share one record, one set of
// conversations and one folder. A state that runs children may therefore not
// be named as another such state followed by "-". ValidateStateMachine calls
// it.
func distinctChildIDs(sm *loomv1.StateMachinePattern) error {
	var delegating []string
	for name, st := range sm.GetStates() {
		if st.GetDelegate() != nil {
			delegating = append(delegating, name)
		}
	}
	sort.Strings(delegating)
	for _, short := range delegating {
		for _, long := range delegating {
			if strings.HasPrefix(long, short+"-") {
				return Defectf("states %q and %q both run children, and %q is %q followed by \"-\": a child of one could have the id of a child of the other",
					short, long, long, short)
			}
		}
	}
	return nil
}
