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
	"slices"
	"strings"

	"google.golang.org/protobuf/proto"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
)

// This file holds what the engine and the loader both need to know about the
// signals of a machine: the words the engine itself gives a state, and the
// routes a manager adds. The loader needs them for one check
// (checkSignalFieldsAreRead); the engine in pkg/orchestration runs a machine
// with them. They are here, and not in pkg/orchestration, so that the check
// is made by one implementation at every place a definition is accepted.
// pkg/orchestration documents how a manager works (manager.go).

// The signals and the terminal name that the engine gives a meaning.
// pkg/orchestration exports each one under the same name, and says there
// what the engine does with it.
const (
	// EscalateSignal is what an agent state says when none of the words it
	// was given is true.
	EscalateSignal = "escalate"
	// EscalatedSignal is what a state that runs a child ends with when the
	// work below it cannot go on.
	EscalatedSignal = "escalated"
	// DoneTerminal is the name of the terminal state that means a child
	// machine finished its work, compared without case.
	DoneTerminal = "DONE"
)

// SeatRoutes is a machine with the routes and the words its manager
// (logic_seat) gives it: the escalation of every agent, tool and wait step,
// and every end but done of a step that runs one child machine, goes to the
// manager, and the manager has one route to each step, keyed by the step's
// name in lower case. A step that routes a word itself keeps its own route.
// A machine that names no manager is returned as it is. The spec itself is
// not touched: the result is a copy.
//
// find is how a child the machine delegates to by name is found, to learn how
// that child can end. It may be nil, and a child it cannot find is passed
// over.
//
// It does not write the manager's instructions: orchestration.Seated (and
// the engine, with its prompt registry) calls it and adds the step map.
// checkSignalFieldsAreRead calls it to learn which signals an agent state
// can end with.
func SeatRoutes(spec *loomv1.StateMachinePattern, find func(name string) (*loomv1.WorkflowPattern, error)) (*loomv1.StateMachinePattern, error) {
	seat := strings.TrimSpace(spec.GetLogicSeat())
	if seat == "" {
		return spec, nil
	}
	if err := checkLogicSeat(spec); err != nil {
		return nil, err
	}
	sm, _ := proto.Clone(spec).(*loomv1.StateMachinePattern)
	manager := sm.GetStates()[seat]
	if manager.Route == nil {
		manager.Route = map[string]*loomv1.Transition{}
	}
	// A manager whose words were its routes' — it declared none — keeps them
	// as words when the steps' words are added.
	if len(manager.Vocab) == 0 {
		manager.Vocab = RouteKeys(manager)
		slices.Sort(manager.Vocab)
	}
	names := make([]string, 0, len(sm.GetStates()))
	for name := range sm.GetStates() {
		names = append(names, name)
	}
	slices.Sort(names)
	sendsTo := func(name string) {
		word := strings.ToLower(name)
		if manager.Route[word] == nil {
			manager.Route[word] = &loomv1.Transition{Target: &loomv1.Transition_NextState{NextState: name}}
		}
		if !slices.Contains(manager.Vocab, word) {
			manager.Vocab = append(manager.Vocab, word)
		}
	}
	for _, name := range names {
		st := sm.GetStates()[name]
		if name == seat {
			continue
		}
		d := st.GetDelegate()
		if d == nil && st.GetAgent() == nil && st.GetTool() == nil && st.GetWait() == nil {
			continue
		}
		if st.Route == nil {
			st.Route = map[string]*loomv1.Transition{}
		}
		// A step that runs one child machine ends with how that machine ended.
		// Every end but done is a step that could not go on, and it goes to the
		// manager, who may send the machine back into that step by its name.
		if d != nil && d.GetItemsKey() == "" {
			child := d.GetWorkflow()
			if child == nil && d.GetWorkflowName() != "" && find != nil {
				child, _ = find(d.GetWorkflowName())
			}
			for _, end := range ChildEnds(child) {
				if st.Route[end] == nil {
					st.Route[end] = &loomv1.Transition{Target: &loomv1.Transition_NextState{NextState: seat}}
				}
			}
		}
		// An agent step's escalation is its own, and a command step's and a
		// wait step's is that it could not run; a delegating step's is a stop
		// of the work below it that nothing below routed.
		word := EscalateSignal
		if d != nil {
			word = EscalatedSignal
		}
		if st.Route[word] == nil {
			st.Route[word] = &loomv1.Transition{Target: &loomv1.Transition_NextState{NextState: seat}}
		}
		sendsTo(name)
	}
	return sm, nil
}

// ChildEnds are the words a child machine can end with other than done: its
// terminal states, as the engine hands them to the parent. SeatRoutes and
// the engine's delegate state call it.
func ChildEnds(child *loomv1.WorkflowPattern) []string {
	var out []string
	for name, st := range child.GetStateMachine().GetStates() {
		if st.GetTerminal() && !strings.EqualFold(name, DoneTerminal) {
			out = append(out, strings.ToLower(name))
		}
	}
	slices.Sort(out)
	return out
}

// StateVocab is the set of signals a state may legitimately emit. A state
// that declares none is taken at its route: every signal it can produce is
// one it can act on.
//
// An agent state may always escalate. A spec says the outcomes a state can
// reach; nobody can write the ones it cannot, so the way out is not the
// author's to remember — a seat with only successes to choose from answers
// with the nearest one, and a loop whose seats can only succeed goes round
// until a ceiling stops it. This is the engine's rule, applied when the state
// runs, so it holds for every machine at every depth.
//
// The engine calls it when a state runs, and checkSignalFieldsAreRead when a
// definition is loaded.
func StateVocab(st *loomv1.WorkflowState) []string {
	var out []string
	if v := st.GetVocab(); len(v) > 0 {
		out = make([]string, 0, len(v)+1)
		for _, s := range v {
			out = append(out, NormalizeSignal(s))
		}
	} else {
		out = RouteKeys(st)
	}
	if st.GetAgent() != nil && len(out) > 0 && !slices.Contains(out, EscalateSignal) {
		out = append(out, EscalateSignal)
	}
	return out
}

// NormalizeSignal folds the trivial differences between what a model writes
// and what a route table declares. The engine calls it for every signal it
// reads, and the loader for a signal_fields key.
func NormalizeSignal(s string) string {
	return strings.ToLower(strings.TrimRight(strings.TrimSpace(s), ".!"))
}

// RouteKeys are the signals a state routes, in no order. SeatRoutes,
// StateVocab and the engine call it.
func RouteKeys(st *loomv1.WorkflowState) []string {
	keys := make([]string, 0, len(st.GetRoute()))
	for k := range st.GetRoute() {
		keys = append(keys, k)
	}
	return keys
}
