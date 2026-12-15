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
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/checkpoint"
	"github.com/teradata-labs/loom/pkg/orchestration/workflowdef"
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
// A take-up from a record enters the step the run stands at, so the step
// runs again. That is the answer to a stop only for the run whose stop was
// heard. Children of one state that stopped in the same entry as the child
// that was heard are therefore not taken up from their records: the state
// holds each as it stopped, with its checkpoint, until it is heard in its
// turn (unheardKey in delegate.go).
//
// The host keeps the records when it can (a RunObserver that is also a
// PlaceReader and a RecordObserver). Otherwise the engine keeps them in
// memory (memRecords), and every checkpoint of a top run carries its walk's
// records (recordsVar), so a run resumed in another process, or on another
// orchestrator, takes its children up where they stopped.
//
// A child that stopped is never run again from its entry because its record
// is missing: the state that ran it notes it (waitingKey), and a re-entry
// that cannot find the record refuses (ErrChildRecordMissing).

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

// keepsRecords reports whether the engine keeps runs' records itself
// (memRecords), because the host keeps none. Only then does a top run's
// checkpoint carry them (recordsVar).
func (o *Orchestrator) keepsRecords() bool {
	_, host := o.observer.(runRecord)
	return !host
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
// Records are keyed by the walk and the run id (recordKey). Every fresh top
// run is a new walk, so two top runs with one id never share a record: the
// scheduler's RESUME mode gives every run of a schedule the schedule's id,
// and two of them can walk at the same time on one orchestrator.
//
// A walk's records are kept in memory while the walk is in progress. When
// its top run ends, the walk's records are dropped (endWalk): at a terminal,
// at a park, and at an error that wrote no checkpoint. A park's checkpoint
// carries them (recordsVar), and Resume gives them back (resumeWalk), in this
// process or in another one. An error with no checkpoint leaves nothing to
// take the walk up from. So a long-lived orchestrator (the looms serve
// scheduler) does not grow with its parked or failed runs. A fresh run of
// the same id never drops another walk's records: they are not its to drop.
// A child started fresh drops what its own earlier children left
// (forgetChildren).
//
// Two resumes of one checkpoint at the same time are two runs of one walk,
// and share its records: the first restores them and the second uses them as
// they stand (resumeWalk). A stopped child that the other run has ended by
// then is not run again: its record's end is its outcome (runChildren).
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
// its checkpoint is the same walk and finds the records it left. The name is
// defined in pkg/checkpoint, the leaf package, because a checkpoint store
// reads the walk id too, to tell whether a stored record is of the run that
// is about to be resumed (checkpoint.ApplyClaim), and a store cannot import
// this package. It is one of the engine's own names: it begins with
// ownPrefix (TestWalkVarIsAnEngineName).
const walkVar = checkpoint.WalkVar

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
// executor calls both around a fresh top run (countWalk), so the records are
// dropped only when the last run of the walk returns. A resume counts its run
// of the walk in resumeWalk, in one step with giving the records back.
func (m *memRecords) beginWalk(walk string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.walking[walk]++
}

// endWalk ends the count of a top walk in progress. When no other run of the
// walk is in progress (two resumes of one checkpoint can run at once), it
// also drops every record of the walk, however the top run ended: at a
// terminal (nobody takes it up), at a park (its checkpoint carries the
// records, recordsVar), or with an error that wrote no checkpoint (its
// context ended, a refusal such as ErrChildRecordMissing or a policy
// refusal, a checkpoint refused with ErrRecordsTooLarge). An error with no
// checkpoint leaves nothing to take the walk up from, so its records in
// memory have no reader. The call that countWalk returns calls it when a top
// run returns.
func (m *memRecords) endWalk(walk string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.walking[walk]--; m.walking[walk] > 0 {
		return
	}
	delete(m.walking, walk)
	m.dropWalk(walk)
}

// dropWalk drops every record of walk and the links between them. Callers
// hold mu.
func (m *memRecords) dropWalk(walk string) {
	prefix := walk + recordSep
	for key := range m.runs {
		if strings.HasPrefix(key, prefix) {
			delete(m.runs, key)
		}
	}
	for key := range m.children {
		if strings.HasPrefix(key, prefix) {
			delete(m.children, key)
		}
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
// beneath it, and no other walk's. Execute calls it for a top run started
// fresh: that is a new walk, so there is normally nothing to drop, and
// another walk of the same id is not touched.
func (m *memRecords) forget(ctx context.Context, id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.drop(recordKey(ctx, id))
}

// recordsVar is the checkpoint variable that carries a top run's walk's
// records (savedRecords, as JSON), when the engine keeps them. buildCheckpoint
// writes it; Resume reads it, gives the records back to memRecords
// (resumeWalk) and removes it from the run's variables.
const recordsVar = ownPrefix + "records"

// savedRecords is the form recordsVar holds: every record of one walk but
// the top run's own, by run id, and which runs are whose children.
type savedRecords struct {
	Runs     map[string]savedPlace `json:"runs"`
	Children map[string][]string   `json:"children,omitempty"`
}

// savedPlace is a Place as recordsVar holds it. The record of a run that has
// ended is held without its message (savedPlaceOf).
type savedPlace struct {
	StatePath []string          `json:"state_path,omitempty"`
	Vars      map[string]string `json:"vars,omitempty"`
	Message   string            `json:"message,omitempty"`
	StopWord  string            `json:"stop_word,omitempty"`
	Ended     bool              `json:"ended,omitempty"`
	Terminal  string            `json:"terminal,omitempty"`
}

// savedPlaceOf is the record p as a checkpoint holds it: whole for a run that
// has not ended, and without its message for a run that has ended. snapshot
// calls it for every record it writes.
//
// The message of an ended run is the words its last step was entered with:
// what the step before it handed over. No run is taken up with it. A run that
// has ended is not run again (runChildren takes the end on its record as its
// outcome, or it is not among the children still to run), or it is started
// again, and ChildStarted opens a new record for it. A DONE child that a
// route sends back in (sentBackIn) is started with its variables and the
// words of its parent's state. The two places that read a record's message
// (runChildren, for a child its state holds and for a child taken up where it
// stands) read the record of a child that stopped, which has not ended. So
// the message is left out: it can be most of an ended child's record, and the
// records of a checkpoint are bounded (MaxRecordsBytes). Its variables stay:
// sentBackIn reads them. The record in memory is not changed.
//
// The checkpoints that a run holds for its children that stopped and were
// not heard (unheardPrefix) are written only for a run that stopped on a
// word nothing routes (StopWord). That run is taken up from this record
// (runChildren), and without them its held children would be taken up from
// theirs and run their steps again. Every other run that holds such
// checkpoints stopped with a checkpoint of its own, which the run above it
// holds (kept, unheard, or nested_checkpoint) and takes it up from, and
// which has the same variables: the copy here is read by no resume. It can
// be several times the size of all the other records. With eight children
// that each keep a 64 KiB output and stop at a gate together, the note is
// 2.45 MB at the first park, and written here too, the checkpoint of a run
// whose state is in a child run would hold it twice.
func savedPlaceOf(p *Place) savedPlace {
	saved := savedPlace{StatePath: p.StatePath, Vars: p.Vars, Message: p.Message,
		StopWord: p.StopWord, Ended: p.Ended, Terminal: p.Terminal}
	if p.Ended {
		saved.Message = ""
	}
	if p.StopWord == "" {
		saved.Vars = withoutUnheard(p.Vars)
	}
	return saved
}

// withoutUnheard is vars without the checkpoints a run holds for its stopped
// children (unheardPrefix), at any depth: a run that ran one child which
// ended other than DONE keeps that child's variables, as JSON, under
// stoppedVarsKey, and the child's own notes are in them. It returns vars
// itself when there is no such checkpoint, and a copy otherwise: vars is a
// record's own map. savedPlaceOf and unheardBytes call it.
func withoutUnheard(vars map[string]string) map[string]string {
	var out map[string]string
	change := func(k string, v *string) {
		if out == nil {
			out = maps.Clone(vars)
		}
		if v == nil {
			delete(out, k)
			return
		}
		out[k] = *v
	}
	for k, v := range vars {
		switch {
		case strings.HasPrefix(k, unheardPrefix):
			change(k, nil)
		case strings.HasPrefix(k, stoppedVarsPrefix):
			inner, err := decodeVars(v)
			if err != nil || len(inner) == 0 {
				continue
			}
			if without := withoutUnheard(inner); len(without) != len(inner) || varsJSON(without) != v {
				again := varsJSON(without)
				change(k, &again)
			}
		}
	}
	if out == nil {
		return vars
	}
	return out
}

// snapshot is the records of walk as recordsVar holds them, without the
// record of top (the run whose checkpoint carries them: the checkpoint is
// that record). It is "" when the walk has no other record. The record of a
// run that has ended is written without its message (savedPlaceOf); the
// records in memory stay whole. buildCheckpoint calls it for a top run.
func (m *memRecords) snapshot(walk, top string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	prefix := walk + recordSep
	out := savedRecords{Runs: map[string]savedPlace{}}
	held := 0
	for key, p := range m.runs {
		id, ok := strings.CutPrefix(key, prefix)
		if !ok || id == top {
			continue
		}
		saved := savedPlaceOf(p)
		out.Runs[id] = saved
		held += unheardBytes(saved.Vars)
	}
	if len(out.Runs) == 0 {
		return "", nil
	}
	for key, kids := range m.children {
		parent, ok := strings.CutPrefix(key, prefix)
		if !ok {
			continue
		}
		for kid := range kids {
			if id, ok := strings.CutPrefix(kid, prefix); ok {
				if out.Children == nil {
					out.Children = map[string][]string{}
				}
				out.Children[parent] = append(out.Children[parent], id)
			}
		}
		slices.Sort(out.Children[parent])
	}
	body, err := json.Marshal(out)
	if err != nil {
		return "", err
	}
	// The checkpoints a run holds for its stopped children are not counted
	// (unheardBytes says why).
	if counted := len(body) - held; counted > MaxRecordsBytes {
		return "", &recordsTooLarge{runs: len(out.Runs), bytes: counted}
	}
	return string(body), nil
}

// unheardBytes is the size, as JSON, of the checkpoints that vars holds for
// a run's children that stopped and were not heard (unheardPrefix). snapshot
// leaves it out of what it holds to MaxRecordsBytes.
//
// savedPlaceOf writes such checkpoints only for a run that stopped on a word
// nothing routes: that run is taken up from its record, and without them its
// held children would run their steps again. Counted, they made the park of
// that run fail (ErrRecordsTooLarge). The run can reach that park in a
// resume that has already applied a person's decision: the child whose gate
// was approved went on, and then no checkpoint was written. The caller's
// newest checkpoint was the one from before the decision, and each resume
// of it ran that child's later steps again and failed again. Whether a run
// will stop on such a word is not known before the decision is applied, so
// the refusal cannot be made earlier.
//
// The same checkpoints have no bound when the state that holds them is in
// the top run, or in a run that parked with a checkpoint of its own: they
// are then in a checkpoint's variables. Leaving them out of the count here
// gives every place the same rule. The bound still holds everything else in
// the records.
//
// A run's variables can hold such checkpoints one level down too: the
// variables of a child that ended other than DONE are kept whole under
// stoppedVarsKey, the child's notes among them. They are left out of the
// count in the same way: what is counted is the size of the variables
// without every held checkpoint, at any depth (withoutUnheard).
func unheardBytes(vars map[string]string) int {
	without := withoutUnheard(vars)
	n := 0
	for k, v := range vars {
		kept, ok := without[k]
		if ok && kept == v {
			continue
		}
		whole, err := json.Marshal(v)
		if err != nil {
			continue
		}
		n += len(whole)
		if ok {
			// A copy of a child's variables: what is left of it is counted.
			if rest, err := json.Marshal(kept); err == nil {
				n -= len(rest)
			}
		}
	}
	return n
}

// recordsTooLarge is the ErrRecordsTooLarge refusal of one checkpoint, with
// what was measured: the child runs whose records the walk holds, and the
// size of those records as JSON, without the checkpoints a run holds for its
// stopped children (unheardBytes). snapshot returns it; buildCheckpoint reads
// the numbers for its log line. errors.Is(err, ErrRecordsTooLarge) holds.
type recordsTooLarge struct {
	runs  int
	bytes int
}

// Error names the size, the bound and what to do.
func (r *recordsTooLarge) Error() string {
	return fmt.Sprintf("the records of the walk's %d child runs are %d bytes: %s (%d bytes); %s",
		r.runs, r.bytes, ErrRecordsTooLarge.Error(), MaxRecordsBytes, recordsTooLargeRemedy)
}

// Unwrap keeps the sentinel reachable through every wrap.
func (r *recordsTooLarge) Unwrap() error { return ErrRecordsTooLarge }

// recordsTooLargeRemedy ends an ErrRecordsTooLarge refusal. The records of
// children that have finished are counted too, without their last message
// (savedPlaceOf).
const recordsTooLargeRemedy = "give the walk fewer children, or keep less in the children's variables " +
	"(the records of children that have finished are counted, without their last message); no checkpoint was written"

// MaxRecordsBytes bounds the run records a top run's checkpoint carries
// (recordsVar), as JSON: 1 MiB. A checkpoint goes to a file, to a storage
// backend row and over gRPC, whose default message limit is 4 MiB; the
// records are one part of it, next to the run's results and variables. A walk
// whose records are larger is not checkpointed (ErrRecordsTooLarge): a
// checkpoint without them could not take its stopped children up, and a
// checkpoint with part of them would take some up and refuse the rest.
//
// What counts toward the bound is what snapshot writes. For every child run
// of the walk, at every depth: its position, its variables, the word it
// stopped on, and whether and where it ended. For a child run that has not
// ended, also the words its next turn reads (its message). The message of a
// child run that has ended is not written and not counted (savedPlaceOf).
// The links between parents and children are counted too. The checkpoints a
// run holds for its children that stopped and were not heard (unheardPrefix)
// are among its variables. They are written only for a run that stopped on
// a word nothing routes (savedPlaceOf), and they are not counted
// (unheardBytes).
const MaxRecordsBytes = 1 << 20

// MaxOutputVarBytes bounds the output that a tool state keeps in a run
// variable (ToolState.output_var): 64 KiB. A larger output is not stored and
// not cut: the state stops with the size and this bound in its message
// (runToolState), because a later state that read part of the rows would not
// know it. The tool succeeded, so the stop is not a failed call: it takes no
// `error` route.
//
// A run's variables have no other bound. They go whole into its checkpoint
// (WorkflowCheckpoint.vars), into the result's `vars` metadata and to the
// run's observers. The variables of a child run are in its record, and the
// records of a walk are bounded at MaxRecordsBytes: sixteen outputs of this
// size in the children of one walk reach that bound, and the checkpoint is
// then refused (ErrRecordsTooLarge). The output is also in the state's
// result and, until the next state leaves, in the run's message, so a
// checkpoint can hold it three times.
const MaxOutputVarBytes = 64 << 10

// ErrRecordsTooLarge is the refusal to write a checkpoint whose run records
// are larger than MaxRecordsBytes. The park or the edge checkpoint fails with
// it, and nothing is written: the run is not left with a checkpoint that
// lacks the records of its children. The fix is a walk with fewer children,
// or children that keep less in their variables: the record of every child of
// the walk is counted, finished or not (a finished child's record without
// its last message, MaxRecordsBytes). The refusal is logged at Error level
// with the run id, the size and the bound (buildCheckpoint), and marks the
// run's spans, as every error a walk ends on does (recordPatternError).
var ErrRecordsTooLarge = errors.New("the run records are larger than a checkpoint may carry")

// resumeWalk counts a resume's run of walk in progress and, when no other
// run of the walk is in progress, gives the walk the records raw holds
// (snapshot) in place of what the engine holds for it: the checkpoint being
// resumed is the run's record. The count and the restore are one step under
// mu. Two resumes of one checkpoint that start at the same time are counted
// one after the other: the first restores the records, and the second finds
// the walk in progress and shares the first one's records (restored is
// false). Counted and restored in two steps, both resumes counted first and
// neither restored, so both refused with ErrChildRecordMissing.
//
// raw is "" for a checkpoint that carries no records: the run is counted and
// nothing is restored. When raw cannot be read, nothing is counted and
// nothing is changed. After any other return the caller owes one endWalk,
// which also drops what was restored here when the resume ends on an error
// with no checkpoint. Resume calls it for a top run (countResume).
func (m *memRecords) resumeWalk(walk, raw string) (restored bool, err error) {
	var in savedRecords
	if raw != "" {
		if err := json.Unmarshal([]byte(raw), &in); err != nil {
			return false, err
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.walking[walk]++
	if raw == "" || m.walking[walk] > 1 {
		return false, nil
	}
	m.dropWalk(walk)
	prefix := walk + recordSep
	for id, p := range in.Runs {
		m.runs[prefix+id] = &Place{StatePath: p.StatePath, Vars: p.Vars, Message: p.Message,
			StopWord: p.StopWord, Ended: p.Ended, Terminal: p.Terminal}
	}
	for parent, kids := range in.Children {
		for _, kid := range kids {
			m.link(prefix+parent, prefix+kid)
		}
	}
	return true, nil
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
const EscalatedSignal = workflowdef.EscalatedSignal

// heldPrefixes are the engine's notes on a run's record that are about a
// walk in hand: none of them is carried when a run that ended is sent back in.
var heldPrefixes = []string{keptPrefix, "__stopped:", "__stopped_vars:", "__enter:", "__budget:",
	"__asked:", "__answering:", "__return:", waitingPrefix, unheardPrefix, messageKey, recordsVar}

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
