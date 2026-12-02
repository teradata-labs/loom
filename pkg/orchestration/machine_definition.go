// Copyright 2026 Teradata

package orchestration

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
)

// This file holds the checks of a state machine that need only its
// definition: no agents, no tools, no event log, no resolver. They are made
// wherever a definition is accepted (the YAML loader) and again by the engine
// before any state runs (StateMachineExecutor.validate), through one
// function, so a machine is refused with the same error at both places.

// ErrInvalidMachine marks every refusal of ValidateStateMachine. The YAML
// loader returns it beside ErrInvalidWorkflow, and the engine returns it
// inside a *NotWalkable, so a host tells a defect of the definition from a
// refusal that depends on the host (an agent with no event log, a tool no
// agent has, a folder the host does not allow) with errors.Is.
var ErrInvalidMachine = errors.New("the state machine's definition is not valid")

// machineDefect is one defect of a definition. Its text is the defect alone,
// with no prefix, so the engine's refusals read as they did before the checks
// were shared; errors.Is(err, ErrInvalidMachine) finds it.
type machineDefect struct{ msg string }

func (d *machineDefect) Error() string { return d.msg }

// Is reports that a machineDefect is an ErrInvalidMachine.
func (d *machineDefect) Is(target error) bool { return target == ErrInvalidMachine }

// defect builds a machineDefect.
func defect(format string, args ...any) error {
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
//   - every edge has a destination state that exists, or a tool that computes
//     one; an edge with `enter` goes to a delegate state;
//   - a gate's revise_target_stage_id names a state;
//   - the machine has a terminal state;
//   - no two delegate states could give two children one id;
//   - every child machine written into a delegate state passes the same
//     checks.
//
// The YAML loader (convertStateMachinePattern) and the engine
// (StateMachineExecutor.validate, so Execute, Resume and CanWalk) call it. A
// host that builds the proto message itself can call it before it stores or
// runs the machine.
//
// What it does not check needs the host, and the engine checks it before any
// state runs: that each agent exists and has an event log, that a
// ToolExecutor is there and has each tool, and what PatternPolicy allows (the
// folders, a remote machine's tools). A workflow that a delegate state names
// is read when that state is entered; CheckNamedWorkflows reads it earlier.
func ValidateStateMachine(sm *loomv1.StateMachinePattern) error {
	if err := checkLogicSeat(sm); err != nil {
		return err
	}
	states := sm.GetStates()
	if len(states) == 0 {
		return defect("state machine has no states")
	}
	entry := sm.GetEntryState()
	if entry == "" {
		return defect("state machine has no entry_state")
	}
	if _, ok := states[entry]; !ok {
		return defect("entry_state %q is not a state in this machine", entry)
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
			return defect("state %q has no body and is not terminal", name)
		}
		if b := st.GetAgent(); b != nil && b.GetAgentId() == "" {
			return defect("state %q has an agent body with no agent_id", name)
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
					return defect("state %q signal %q routes to unknown state %q", name, signal, next)
				}
				if tr.GetEnter() != "" && to.GetDelegate() == nil {
					return defect("state %q signal %q says where a child takes up, and %q runs no child", name, signal, next)
				}
			} else if tr.GetNextTool() == nil {
				return defect("state %q signal %q has neither a destination nor a tool to compute one", name, signal)
			}
		}
		if target := st.GetHitlGate().GetReviseTargetStageId(); target != "" {
			if _, ok := states[target]; !ok {
				return defect("state %q gate names unknown revise target %q", name, target)
			}
		}
	}
	if terminals == 0 {
		return defect("state machine has no terminal state — a walk could never end")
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
// state. ValidateStateMachine and seated call it.
func checkLogicSeat(sm *loomv1.StateMachinePattern) error {
	seat := strings.TrimSpace(sm.GetLogicSeat())
	if seat == "" {
		return nil
	}
	manager, ok := sm.GetStates()[seat]
	if !ok {
		return defect("logic_seat %q is not a state of this loop", seat)
	}
	if manager.GetAgent() == nil {
		return defect("logic_seat %q is not an agent state", seat)
	}
	return nil
}

// distinctChildIDs refuses a machine in which two states that run children
// could give two different children the same id. A child's id is its parent's
// id, the state that runs it and its item, joined by "-" (childID), so a state
// named "RUN-a" and a state "RUN" running an item "a" name the same child. The
// two would share one record, one set of conversations and one folder. A
// state that runs children may therefore not be named as another such state
// followed by "-". ValidateStateMachine calls it.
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
				return defect("states %q and %q both run children, and %q is %q followed by \"-\": a child of one could have the id of a child of the other",
					short, long, long, short)
			}
		}
	}
	return nil
}

// NamedWorkflows is what CheckNamedWorkflows read.
type NamedWorkflows struct {
	// Found are the names it read and checked, sorted.
	Found []string
	// NotFound are the names find could not give, sorted. They are not
	// checked: the engine looks a name up each time its state is entered, so
	// a workflow saved later is found then.
	NotFound []string
}

// CheckNamedWorkflows reads the workflows that the delegate states of sm
// name, and the ones those name, with find, before any run. It returns the
// first refusal: a name that reaches itself through the workflows it delegates
// to, with the chain (the engine refuses it when the state that closes the
// chain is entered, childOf), or a state machine found by name that
// ValidateStateMachine refuses. Both are ErrInvalidMachine. An error of find
// other than "not there" is not hidden: a name whose workflow cannot be read
// (for example a file the loader refuses) is returned as the refusal, with
// the state and the name.
//
// isNotFound says whether an error of find means that no workflow has the
// name. For WorkflowsIn it is errors.Is(err, ErrWorkflowNotFound).
//
// It is for a host that checks a definition without running it: `looms
// workflow validate` and `looms workflow run --dry-run` call it with the
// saved-workflows folder. The engine does not call it: it reads a named
// workflow when the state that names it is entered.
func CheckNamedWorkflows(ctx context.Context, sm *loomv1.StateMachinePattern, find WorkflowResolver, isNotFound func(error) bool) (NamedWorkflows, error) {
	c := &namedCheck{find: find, isNotFound: isNotFound, found: map[string]bool{}, notFound: map[string]bool{}}
	if err := c.walk(ctx, sm, nil); err != nil {
		return NamedWorkflows{}, err
	}
	out := NamedWorkflows{}
	for name := range c.found {
		out.Found = append(out.Found, name)
	}
	for name := range c.notFound {
		out.NotFound = append(out.NotFound, name)
	}
	sort.Strings(out.Found)
	sort.Strings(out.NotFound)
	return out, nil
}

// namedCheck is one CheckNamedWorkflows walk.
type namedCheck struct {
	find       WorkflowResolver
	isNotFound func(error) bool
	// found are the names read and checked whole: nothing below them closes
	// a chain, so they are not walked again.
	found    map[string]bool
	notFound map[string]bool
}

// walk checks the delegate states of sm. chain is the names followed from
// the top down to sm.
func (c *namedCheck) walk(ctx context.Context, sm *loomv1.StateMachinePattern, chain []string) error {
	names := make([]string, 0, len(sm.GetStates()))
	for name, st := range sm.GetStates() {
		if st.GetDelegate() != nil {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	for _, state := range names {
		if err := ctx.Err(); err != nil {
			return err
		}
		d := sm.GetStates()[state].GetDelegate()
		if inline := d.GetWorkflow(); inline != nil {
			if child := inline.GetStateMachine(); child != nil {
				if err := c.walk(ctx, child, chain); err != nil {
					return fmt.Errorf("state %q delegated workflow: %w", state, err)
				}
			}
			continue
		}
		name := d.GetWorkflowName()
		if name == "" {
			continue
		}
		if slices.Contains(chain, name) {
			return defect("state %q delegates to %q, which delegates to itself through %s",
				state, name, strings.Join(append(append([]string(nil), chain...), name), " -> "))
		}
		if c.found[name] || c.notFound[name] {
			continue
		}
		child, err := c.find(ctx, name)
		if err != nil && c.isNotFound != nil && c.isNotFound(err) {
			c.notFound[name] = true
			continue
		}
		if err != nil {
			return fmt.Errorf("state %q delegates to %q: %w", state, name, err)
		}
		if child == nil {
			c.notFound[name] = true
			continue
		}
		if machine := child.GetStateMachine(); machine != nil {
			if err := ValidateStateMachine(machine); err != nil {
				return fmt.Errorf("state %q delegates to %q: %w", state, name, err)
			}
			if err := c.walk(ctx, machine, append(append([]string(nil), chain...), name)); err != nil {
				return fmt.Errorf("state %q delegates to %q: %w", state, name, err)
			}
		}
		c.found[name] = true
	}
	return nil
}
