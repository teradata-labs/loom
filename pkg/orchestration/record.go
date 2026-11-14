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
	"maps"
	"strings"
	"sync"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
)

// A run's own record.
//
// Every run — the top one and every child a state delegates to — has one
// record of where it stands: the step, what it has worked out, the words its
// next turn reads, and the word it stopped on. A loop that cannot go on stops
// where it stands, on its own record. The loop above it holds no copy of that
// place: it reports the stop in its own loop, and when the answer comes back
// it writes the answer on the stopped run's record and takes the run up from
// it. A run taken up any other way — after a death, after the walk went
// elsewhere first — is taken up from its record with its own words.
//
// The host keeps the records when it can (a RunObserver that is also a
// PlaceReader and a RecordObserver); otherwise the engine keeps them for the
// life of the orchestrator.

// Place is a run's record as the engine reads it.
type Place struct {
	StatePath []string
	Vars      map[string]string
	// Message is the words the run's next turn reads.
	Message string
	// StopWord is the word the step it stands at stopped on; empty while it walks.
	StopWord string
	// Ended says the run reached a terminal; Terminal is which.
	Ended    bool
	Terminal string
}

// At is the step a place stands at.
func (p Place) At() string {
	if len(p.StatePath) == 0 {
		return ""
	}
	return p.StatePath[len(p.StatePath)-1]
}

// PlaceReader is a host that keeps every run's record.
type PlaceReader interface {
	// PlaceOf is a run's record; false when the run has none.
	PlaceOf(ctx context.Context, runID string) (Place, bool)
	// Answer writes the words a stopped run is taken up with, and what it
	// has worked out, on its record.
	Answer(ctx context.Context, runID, message string, vars map[string]string) error
}

// RecordObserver is told what the engine writes on a run's record besides
// its transitions.
type RecordObserver interface {
	// Entering: the run is entering a step, with these words.
	Entering(ctx context.Context, workflowID, state, message string)
	// StoppedOn: the step the run stands at stopped on a word its loop does
	// not route; vars is what the run had worked out.
	StoppedOn(ctx context.Context, workflowID, state, word string, vars map[string]string)
	// Noted: what the run has worked out changed inside a step.
	Noted(ctx context.Context, workflowID, state string, vars map[string]string)
}

// runRecord is where the engine keeps and reads runs' records.
type runRecord interface {
	PlaceReader
	RecordObserver
}

// record is the host's record keeper when it keeps records, else the engine's.
func (o *Orchestrator) record() runRecord {
	if r, ok := o.observer.(runRecord); ok {
		return r
	}
	return o.places
}

// observedVars is the copy of a run's variables that obs is handed in
// Transitioned and ChildEnded; obs owns it. A record keeper (runRecord: the
// engine's memRecords, or a host that keeps every run's record) is where a
// run is taken up from, as from a checkpoint, and gets every variable. Any
// other observer gets the run's variables without the engine's notes (names
// that begin with ownPrefix, "__"): those are the engine's own, may change
// between versions, and are not what the run has worked out.
func observedVars(obs RunObserver, vars map[string]string) map[string]string {
	if _, keeper := obs.(runRecord); keeper {
		return maps.Clone(vars)
	}
	out := make(map[string]string, len(vars))
	for k, v := range vars {
		if !strings.HasPrefix(k, ownPrefix) {
			out[k] = v
		}
	}
	return out
}

// observers is everything told what a walk does: the host's observer, and
// the engine's own records when the host keeps none.
func (o *Orchestrator) observers() []RunObserver {
	var out []RunObserver
	if o.observer != nil {
		out = append(out, o.observer)
	}
	if _, ok := o.observer.(runRecord); !ok {
		out = append(out, o.places)
	}
	return out
}

// memRecords keeps runs' records in memory, for an orchestrator whose host
// keeps none.
//
// A record is kept while its run can still be taken up, and no longer: a run
// started fresh drops what an earlier run of the same id left (forget,
// forgetChildren), and a top run that reaches a terminal drops its own tree.
// Without that, a second run under a reused id would take a child of the
// first up where it stood and skip the states before it, and the map would
// grow for the life of the orchestrator.
//
// Records are keyed by the walk and the run id (recordKey). Two top runs with
// one id can walk at the same time on one orchestrator: the scheduler's
// RESUME mode gives every run of a schedule the schedule's id. Keyed by the
// run id alone, the second run's child took up the first run's child where it
// stood, and the second run's fresh start dropped the first run's records.
type memRecords struct {
	mu   sync.Mutex
	runs map[string]*Place
	// children is each run's children by key, as the engine reported them
	// (ChildStarted, ChildEnded). A child's id begins with its parent's, but
	// so may an unrelated run's: the tree is kept, not guessed from names.
	children map[string]map[string]struct{}
	// walking counts the top walks in progress, by walk (beginWalk).
	walking map[string]int
}

func newMemRecords() *memRecords {
	return &memRecords{runs: map[string]*Place{}, children: map[string]map[string]struct{}{}, walking: map[string]int{}}
}

// walkKey carries the walk a context belongs to: one top run, from its fresh
// start through every resume, and every child beneath it.
type walkKey struct{}

// walkVar is the variable a top run keeps its walk under, so a resume from
// its checkpoint is the same walk and finds the records it left.
const walkVar = ownPrefix + "walk"

// withWalk is ctx inside walk.
func withWalk(ctx context.Context, walk string) context.Context {
	return context.WithValue(ctx, walkKey{}, walk)
}

// walkOf is the walk ctx is inside, or "" for a context outside every walk.
func walkOf(ctx context.Context) string {
	w, _ := ctx.Value(walkKey{}).(string)
	return w
}

// recordSep joins a walk and a run id in a record key. A run id does not
// hold it.
const recordSep = "\x1f"

// recordKey is where memRecords keeps the record of run id in the walk of ctx.
func recordKey(ctx context.Context, id string) string {
	return walkOf(ctx) + recordSep + id
}

// beginWalk counts a top walk in progress; endWalk ends the count. The
// executor calls both around a top run's walk, so a fresh start of another
// walk with the same id does not drop this walk's records (forget).
func (m *memRecords) beginWalk(walk string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.walking[walk]++
}

func (m *memRecords) endWalk(walk string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.walking[walk]--; m.walking[walk] <= 0 {
		delete(m.walking, walk)
	}
}

// link notes that child is a child of parent. Callers hold mu.
func (m *memRecords) link(parent, child string) {
	if m.children[parent] == nil {
		m.children[parent] = map[string]struct{}{}
	}
	m.children[parent][child] = struct{}{}
}

// forget drops the record of run id in the walk of ctx and of every run
// beneath it, and no other walk's. ended calls it for a top run that reached
// a terminal: another walk of the same id may be parked, and its records are
// what it is taken up from.
func (m *memRecords) forget(ctx context.Context, id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.drop(recordKey(ctx, id))
}

// forgetFresh is forget for a top run that is started fresh. It also drops
// what an earlier walk of the same id left, unless that walk is still in
// progress: a parked run that a fresh run of its id replaced is not taken up
// again. Execute calls it.
func (m *memRecords) forgetFresh(ctx context.Context, id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.drop(recordKey(ctx, id))
	suffix := recordSep + id
	for key := range m.runs {
		walk, ok := strings.CutSuffix(key, suffix)
		if ok && m.walking[walk] == 0 {
			m.drop(key)
		}
	}
}

// forgetChildren drops the records of every run beneath a run, and keeps the
// run's own. The walk calls it for a child that is started fresh: its own
// record was just opened by ChildStarted, and what the children of an earlier
// walk of it left is not this walk's to take up.
func (m *memRecords) forgetChildren(ctx context.Context, id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	key := recordKey(ctx, id)
	for child := range m.children[key] {
		m.drop(child)
	}
	delete(m.children, key)
}

// drop removes a run's record and its tree, by key. Callers hold mu.
func (m *memRecords) drop(key string) {
	for child := range m.children[key] {
		m.drop(child)
	}
	delete(m.children, key)
	delete(m.runs, key)
}

// at is the record under key, made when there is none. Callers hold mu.
func (m *memRecords) at(key string) *Place {
	p := m.runs[key]
	if p == nil {
		p = &Place{}
		m.runs[key] = p
	}
	return p
}

func (m *memRecords) PlaceOf(ctx context.Context, id string) (Place, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	p, ok := m.runs[recordKey(ctx, id)]
	if !ok {
		return Place{}, false
	}
	out := *p
	out.StatePath = append([]string(nil), p.StatePath...)
	out.Vars = maps.Clone(p.Vars)
	return out, true
}

func (m *memRecords) Answer(ctx context.Context, id, message string, vars map[string]string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	p := m.at(recordKey(ctx, id))
	p.Message = message
	p.Vars = maps.Clone(vars)
	return nil
}

func (m *memRecords) Entering(ctx context.Context, id, state, message string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	p := m.at(recordKey(ctx, id))
	p.StatePath, p.Message, p.StopWord = []string{state}, message, ""
	p.Ended, p.Terminal = false, ""
}

func (m *memRecords) StoppedOn(ctx context.Context, id, state, word string, vars map[string]string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	p := m.at(recordKey(ctx, id))
	p.StatePath, p.StopWord, p.Vars = []string{state}, word, maps.Clone(vars)
}

func (m *memRecords) Noted(ctx context.Context, id, state string, vars map[string]string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	p := m.at(recordKey(ctx, id))
	p.StatePath, p.Vars = []string{state}, maps.Clone(vars)
}

func (m *memRecords) ChildStarted(ctx context.Context, parentID, _ string, child *loomv1.WorkflowPattern) {
	m.mu.Lock()
	defer m.mu.Unlock()
	key := recordKey(ctx, child.GetWorkflowId())
	m.link(recordKey(ctx, parentID), key)
	p := m.at(key)
	// The child begins with what it is given and, sent back in, with what it
	// had worked out: its record says both from the start.
	*p = Place{StatePath: []string{EntryOf(ctx, child.GetStateMachine())}, Vars: seedWorked(ctx, maps.Clone(RunVarsFromContext(ctx)))}
}

func (m *memRecords) Transitioned(ctx context.Context, id, _, _, entering string, vars map[string]string, _ float64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	p := m.at(recordKey(ctx, id))
	p.StatePath, p.Vars, p.StopWord = []string{entering}, maps.Clone(vars), ""
}

func (m *memRecords) ChildEnded(ctx context.Context, parentID, parentState, childID, terminal string, parentVars map[string]string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	key := recordKey(ctx, childID)
	m.link(recordKey(ctx, parentID), key)
	c := m.at(key)
	c.Ended, c.Terminal, c.StatePath, c.StopWord = true, terminal, nil, ""
	p := m.at(recordKey(ctx, parentID))
	p.StatePath, p.Vars = []string{parentState}, maps.Clone(parentVars)
}

// The engine's notes on a run's record about its children.

// askedKey marks the state whose child stopped and was reported in this
// loop: the value names the child's item.
func askedKey(state string) string { return "__asked:" + state }

// answeringKey marks that the state is entered with the answer to what its
// child asked.
func answeringKey(state string) string { return "__answering:" + state }

// enterChildKey is where a route's enter is kept for the state it enters.
func enterChildKey(state string) string { return "__enter:" + state }

// returnKey is where a step a manager sent the walk to remembers the step
// that asked, to return to it when it ends done.
func returnKey(state string) string { return "__return:" + state }

// messageKey is where a park keeps the words its state was entered with.
const messageKey = "__message"

// asked is the item an asked note names.
func asked(note string) string { return strings.TrimPrefix(note, "item:") }

// EscalatedSignal is what a state that runs a child loop ends with when that
// child stopped on a word its loop does not route, or ended in a way the
// state does not route: the work below cannot go on. The state's own route
// table says who judges it.
const EscalatedSignal = "escalated"

// heldPrefixes are the engine's notes on a run's record that are about a
// walk in hand: none of them is carried when a run that ended is sent back in.
var heldPrefixes = []string{keptPrefix, "__stopped:", "__stopped_vars:", "__enter:", "__budget:",
	"__asked:", "__answering:", "__return:", messageKey}

// sentBackIn is what a run that ran to done starts with when a route sends it
// back in at a step that runs a set: what it had worked out, with that step's
// last child no longer finished, so the step runs it again. Nil when the step
// has no list, or its last child had not finished.
func sentBackIn(worked map[string]string, at string) map[string]string {
	if worked == nil {
		return nil
	}
	// A list that cannot be read is no list here: the step that ran it read
	// it whole (delegationItems) before the run could end, so this is a
	// list a run never walked.
	list, err := parseList(worked[listKeyFor(at)])
	if err != nil || len(list) == 0 {
		return nil
	}
	last := list[len(list)-1].Item
	out := make(map[string]string, len(worked))
next:
	for k, v := range worked {
		for _, p := range heldPrefixes {
			if strings.HasPrefix(k, p) {
				continue next
			}
		}
		out[k] = v
	}
	done := parseOutcomes(worked[outcomesKeyFor(at)])
	if _, ok := done[last]; !ok {
		return nil
	}
	delete(done, last)
	out[outcomesKeyFor(at)] = summarise(done)
	return out
}

// sentInKey marks a child's context as sent back in at a step a route named.
type sentInKey struct{}

func withSentIn(ctx context.Context, on bool) context.Context {
	return context.WithValue(ctx, sentInKey{}, on)
}

func sentInOf(ctx context.Context) bool {
	on, _ := ctx.Value(sentInKey{}).(bool)
	return on
}

// runIDKey carries the run whose step an agent turn belongs to.
type runIDKey struct{}

// WithRunID says the turn in hand is a step of this run.
func WithRunID(ctx context.Context, runID string) context.Context {
	return context.WithValue(ctx, runIDKey{}, runID)
}

// RunIDFromContext is the run whose step the turn in hand is, if any: what a
// tool a step calls needs to read that run's record.
//
// Embedder API: no code in this repository calls it; it is kept for hosts that
// embed loom. TestRunIDFromContextNamesTheRunOfTheStep pins the contract.
func RunIDFromContext(ctx context.Context) string {
	id, _ := ctx.Value(runIDKey{}).(string)
	return id
}
