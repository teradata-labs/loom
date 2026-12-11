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
	"slices"
	"sort"
	"strings"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/orchestration/workflowdef"
)

// The checks of a state machine that need only its definition (no agents, no
// tools, no event log, no resolver) are in the leaf package workflowdef, with
// the strict YAML loader. They are made wherever a definition is accepted
// (the YAML loader, pkg/validation) and again by the engine before any state
// runs (StateMachineExecutor.validate), through one function, so a machine is
// refused with the same error at every place. This file keeps the names a
// host uses, and the one check of a definition that needs a host: the
// workflows a machine names (CheckNamedWorkflows).

// ErrInvalidMachine marks every refusal of ValidateStateMachine. The YAML
// loader returns it beside ErrInvalidWorkflow, and the engine returns it
// inside a *NotWalkable, so a host tells a defect of the definition from a
// refusal that depends on the host (an agent with no event log, a tool no
// agent has, a folder the host does not allow) with errors.Is. It is
// workflowdef.ErrInvalidMachine, the same value.
var ErrInvalidMachine = workflowdef.ErrInvalidMachine

// ValidateStateMachine reports the first defect of a state machine that its
// definition alone shows, as an error that is an ErrInvalidMachine; nil when
// there is none. It needs no host: it reads no agent, no tool, no event log
// and no named workflow. It is workflowdef.ValidateStateMachine, which lists
// the checks and their order.
//
// The YAML loader (convertStateMachinePattern, through
// workflowdef.LoadStateMachine), pkg/validation (through
// workflowdef.CheckStateMachineSpec) and the engine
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
	return workflowdef.ValidateStateMachine(sm)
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
			return workflowdef.Defectf("state %q delegates to %q, which delegates to itself through %s",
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
