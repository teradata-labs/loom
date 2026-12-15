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
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/observability"
	"github.com/teradata-labs/loom/pkg/orchestration/workflowdef"
	"go.uber.org/zap"
	"google.golang.org/protobuf/proto"
)

// FannedSignal is what a state reports when it delegated to more than one
// child. With several children there is no single outcome to route on, so the
// terminals are written to run state and the step after this one decides what
// they add up to — a judgement that belongs to the process, not the engine.
const FannedSignal = "fanned"

// SteppedSignal is what a stepping list state reports after each entry: the
// entry's outcome is the message, and the state after this one judges it
// before the walk re-enters for the next.
const SteppedSignal = "stepped"

// DoneTerminal is the name of the terminal state that means a child machine
// finished its work, compared without case. A child that ends in it is done:
// its parent goes on and sends no end of it to its manager, a list does not
// report it as a child to look at, and a child sent back in after it is
// entered again at the step its route names. A child that ends in any other
// terminal reports that terminal, lower-cased, as its word (childEnds).
// DoneSignal is the same word as a signal: a state a manager sent the walk
// to returns the walk to the state that waits on its answer when it ends on
// it (leaving).
const (
	DoneTerminal = workflowdef.DoneTerminal
	DoneSignal   = "done"
)

// recordChildOutcome remembers one child's terminal, so re-entering the set
// runs only what still has to run.
func (e *StateMachineExecutor) recordChildOutcome(state *machineState, d *loomv1.DelegateState, name, item, terminal string) {
	done := e.outcomes(state, name)
	done[item] = terminal
	e.setOutcomes(state, name, done)
}

// runDelegateState hands the work to another workflow, once or once per item.
//
// One child and a hundred are the same step. Writing the single case on its own
// is what hides the questions a set asks: which items are in play, where each
// runs, what each may spend, how many run at once, and what they all finished
// as. Every one of those is the parent's own state.
func (e *StateMachineExecutor) runDelegateState(ctx context.Context, state *machineState, d *loomv1.DelegateState, name string) (string, string, error) {
	// The child is the one written into the state, or the one of the name the
	// state gives — found now, so what runs is the child as it is defined when
	// the state is entered. A child that cannot be found stops the run here.
	template, ctx, err := e.childOf(ctx, d, name)
	if err != nil {
		if state.answer != nil {
			// A person's answer is waiting on this state's child: it cannot be
			// applied, and is not spent. The child it was kept for goes back
			// to where the answer found it.
			delete(state.vars, keptKey(name))
			return "", "", &refusedAnswer{err}
		}
		return "", "", err
	}
	startTime := time.Now()
	entries, fanned, err := e.delegationItems(state, d, name)
	if err != nil {
		return "", "", err
	}
	// The children of this state that stopped and that it has not reported
	// yet are held as they stopped, in its note (unheardKey; the two rules of
	// the note are on unheardPrefix). This entry runs none of them. It
	// reports the ones its list names, in their turn, and says which ones
	// the list does not name. It changes the note only through
	// changeUnheard, and an empty list, which ends the entry here, does not
	// change it.
	unheard, err := e.readUnheard(state, name)
	if err != nil {
		return "", "", err
	}
	e.warnOffList(ctx, name, entries, unheard)
	if len(entries) == 0 {
		// Nothing to do is an outcome, not an error: a round where no repo moved
		// and a task set that turned out empty both arrive here.
		e.noteEmptyList(state, d, name)
		return FannedSignal, "", nil
	}
	if !fanned {
		// A managed machine hears every end of a child it runs alone that is
		// not done. How the child can end is read off the child as it is
		// defined now, when the state runs it.
		e.routeEndsToManager(name, template)
	}
	if err := distinctItems(name, template, entries); err != nil {
		return "", "", err
	}
	done := e.outcomes(state, name)
	pending := make([]listEntry, 0, len(entries))
	for _, en := range entries {
		if _, finished := done[en.Item]; !finished {
			pending = append(pending, en)
		}
	}
	// One entry at a time, each judged by the state after this one before the
	// next begins: the walk ends after each entry and re-entry runs the next.
	stepping := d.GetStep() && len(pending) > 0
	if stepping {
		pending = pending[:1]
	}
	budget, err := e.settledBudget(state, d, name, len(pending))
	if err != nil {
		return "", "", fmt.Errorf("state %q: %w", name, err)
	}
	e.orchestrator.logger.Info("Delegating",
		zap.String("state", name),
		zap.Int("items", len(entries)),
		zap.Int("to_run", len(pending)),
		zap.Float64("budget_each_usd", budget))

	single := !fanned && len(entries) == 1
	if single && !stepping {
		// A child that ended last time other than done and is entered again
		// takes up at the step that ended it. What it ended with is spent by
		// this entry.
		if at := state.vars[stoppedAtKey(name)]; at != "" {
			worked, err := decodeVars(state.vars[stoppedVarsKey(name)])
			if err != nil {
				// Taken up without them, the child would start its step again
				// with nothing it had worked out, and nobody would know why.
				return "", "", fmt.Errorf("state %q: the variables of the child that stopped could not be read: %w", name, err)
			}
			ctx = withReentry(ctx, at, worked)
		}
		delete(state.vars, stoppedAtKey(name))
		delete(state.vars, stoppedVarsKey(name))
	}
	// A person's decision on a child that parked the whole tree is taken up
	// with that child.
	kept, err := e.takeKept(state, name)
	if err != nil {
		return "", "", err
	}
	// The children of this state that stopped stand on their own records. A
	// record that is gone refuses the entry: run again from its entry, the
	// child would repeat what it did before it stopped.
	waiting, err := decodeWaiting(state.vars[waitingKey(name)])
	if err != nil {
		return "", "", fmt.Errorf("state %q: the note of its stopped children cannot be read: %w", name, err)
	}
	delete(state.vars, waitingKey(name))
	// The children this entry does not run: the ones in the note, and the
	// ones behind them in the list.
	hold := heldBack(pending, unheard, kept)
	if err := e.checkWaiting(ctx, name, pending, waiting, kept, unheard); err != nil {
		e.orchestrator.logger.Error("A stopped child cannot be taken up: its record is missing",
			zap.String("workflow_id", e.workflowID), zap.String("state", name), zap.Error(err))
		return "", "", &walkRefusal{err}
	}
	// The words of this entry. Entered with the answer to what a child of
	// this state asked, they are that child's alone: written on its record,
	// and it is taken up with them. Any other entry takes a stopped child up
	// with its own words, and the first child started opens with the words
	// the state was entered with.
	note := state.vars[askedKey(name)]
	answering := note != "" && state.vars[answeringKey(name)] != ""
	delete(state.vars, askedKey(name))
	delete(state.vars, answeringKey(name))
	opening := state.message
	if answering {
		opening = ""
		if who := asked(note); e.runsFirst(d, pending, who) {
			e.answer(ctx, childID(e.workflowID, name, who), state.message)
		}
	}
	if note != "" {
		e.orchestrator.record().Noted(ctx, e.workflowID, name, state.vars)
	}
	enterAt := state.vars[enterChildKey(name)]
	if enterAt != "" {
		// The route that entered this state names a step of the child's loop
		// to take a delivered child up at: the loop must have it, and it must
		// be a step that runs children.
		if st := template.GetStateMachine().GetStates()[enterAt]; st == nil || st.GetDelegate() == nil {
			return "", "", fmt.Errorf("state %q: the route that entered it sends a child back in at %q, which is not a step of its loop that runs children", name, enterAt)
		}
	}
	results, stopped, ended, failed, blocked := e.runChildren(ctx, state, d, template, name, pending, hold, unheard, budget, kept, waiting, opening, enterAt)
	if ctx.Err() != nil {
		// The walk is being stopped: nothing of this entry is an outcome, and
		// every child stands where it stood on its own record.
		return "", "", ctx.Err()
	}
	// The note after this entry is the note as it was, without the children
	// this entry ran to an outcome or to a new stop, and with the children
	// that stopped in it. It is written before anything else is decided, so
	// an entry that ends early (a child that could not be run) loses none.
	ran := make([]string, 0, len(results)+len(stopped))
	for item := range results {
		ran = append(ran, item)
	}
	for item := range stopped {
		ran = append(ran, item)
	}
	unheard, err = e.changeUnheard(state, name, ran, stopped)
	if err != nil {
		return "", "", err
	}
	// standing is every child of the list that stands stopped and has not
	// been reported: the ones that stopped in this entry and the ones held
	// from before. It is read from the note, not from what was dispatched.
	standing := map[string]*loomv1.WorkflowCheckpoint{}
	for _, en := range entries {
		if ckpt, held := unheard[en.Item]; held {
			standing[en.Item] = ckpt
		}
	}
	e.noteWaiting(state, name, entries, waiting, results, standing)
	if blocked == nil {
		delete(state.vars, enterChildKey(name))
	}
	for item, terminal := range results {
		done[item] = terminal
	}
	e.setOutcomes(state, name, done)
	if blocked != nil {
		var refused *walkRefusal
		if isPolicyRefusal(blocked.err) || errors.As(blocked.err, &refused) {
			// The host does not allow the child (a child found by name only
			// when its state started it, so validate could not check it),
			// or the child's own walk was refused (a stopped grandchild
			// whose record is missing). The walk ends with the refusal,
			// which keeps its sentinel.
			e.orchestrator.logger.Error("A delegated child was refused",
				zap.String("workflow_id", e.workflowID), zap.String("state", name), zap.Error(blocked.err))
			return "", "", &walkRefusal{blocked.err}
		}
		// A child could not be run at all. Nothing of the others is lost: the
		// ones that stopped stand where they stopped, on their own records.
		switch {
		case !blocked.kept:
		case kept.answer:
			// A person's answer could not be applied. It is not spent, and the
			// run's variables are as they were before it was tried.
			return "", "", &refusedAnswer{blocked.err}
		default:
			if err := e.keep(state, name, kept.ckpt); err != nil {
				// The child is still held on its own record; only this run's
				// copy of where it stopped is lost. Say both.
				e.orchestrator.logger.Error("Could not keep the stopped child",
					zap.String("state", name), zap.String("run_id", e.workflowID), zap.Error(err))
				return "", "", errors.Join(blocked.err, err)
			}
		}
		return "", "", blocked.err
	}
	if len(standing) > 0 {
		// Children of the list stand stopped. The first in the order the
		// items were given is reported, and leaves the note with that: from
		// here on it is the park's nested checkpoint, or it stands on its
		// record with this state's word for its stop. The rest stay in the
		// note, each with its checkpoint: a later entry does not run them,
		// and reports the next one. A child is run again only by the answer
		// to its own stop. Taken up from its record instead, a child that
		// stopped after its step ran (a gate, a ceiling, a word nothing
		// routes, a failed call) ran that step a second time, and nobody was
		// shown its first stop.
		var item string
		var suspended *loomv1.WorkflowCheckpoint
		for _, en := range entries {
			if ckpt, ok := standing[en.Item]; ok {
				item, suspended = en.Item, ckpt
				break
			}
		}
		if suspended != nil {
			if _, err := e.changeUnheard(state, name, []string{item}, nil); err != nil {
				return "", "", err
			}
			delete(standing, item)
			if len(standing) > 0 {
				held := make([]string, 0, len(standing))
				for other := range standing {
					held = append(held, other)
				}
				sort.Strings(held)
				e.orchestrator.logger.Info(unheardHeldText,
					zap.String("workflow_id", e.workflowID),
					zap.String("state", name),
					zap.String("heard", item),
					zap.Strings("held", held))
			}
			// A child that stopped on a word its loop does not route cannot go
			// on: this state says so in its own loop, whose table says who
			// judges it. Whatever else a child stops on — a gate, a ceiling, a
			// step that could not run, a wait — parks the tree for a person.
			if suspended.GetSuspendReason() == loomv1.SuspendReason_SUSPEND_REASON_UNROUTABLE {
				return e.escalated(ctx, state, name, fanned, len(entries), item, suspended, startTime)
			}
			return "", "", &nestedSuspension{state: name, inner: suspended}
		}
	}

	// How the children finished is this state's output, and so the message the
	// next state opens with: one "<item>=<terminal>" per line.
	signal, output := FannedSignal, summarise(done)
	switch {
	case stepping:
		// A set walked one entry at a time is, each time it is entered, a state
		// that ran one child, and it answers as one. An entry that ran to done
		// is stepped: the state after judges what it delivered before the next
		// begins. An entry that ended any other way did not deliver, and the
		// state answers with that end — the word the spec routes a stopped
		// child by — rather than with the word for one that did.
		item := pending[0].Item
		signal, output = SteppedSignal, item+"="+done[item]
		if !strings.EqualFold(done[item], DoneTerminal) {
			signal, output = e.endedOtherwise(name, done[item], output, ended[item])
		}
	case single:
		// A single child answers its parent directly: its terminal is the
		// signal, which is how a phase reports what it concluded. A child that
		// ended any way but done also hands up the whole of what the step that
		// ended it said, and remembers where it stopped, so whoever the parent
		// sends it to can judge it and send it back to that step.
		terminal := done[entries[0].Item]
		signal, output = terminal, terminal
		if r := ended[entries[0].Item]; r != nil && !strings.EqualFold(terminal, DoneTerminal) {
			signal, output = e.endedOtherwise(name, terminal, terminal, r)
			if at := r.GetMetadata()["last_state"]; at != "" {
				state.vars[stoppedAtKey(name)] = at
				state.vars[stoppedVarsKey(name)] = r.GetMetadata()["vars"]
			}
		}
	case uniform(done, entries) && e.routes(name, done[entries[0].Item]):
		// A set whose children all ended the same way answers with that word
		// when the spec routes it: suites all green route as green. A mixed
		// set, or a spec that routes only "fanned", is fanned, left to the
		// state after to read.
		signal = normalizeSignal(done[entries[0].Item])
	}
	// A child that could not run at all has FAILED as its outcome, and why
	// goes with it: whoever reads this state's output — the state after it, or
	// the person it stops for — is told what stopped the child.
	if why := whyFailed(failed); why != "" {
		output += "\n\n" + why
	}

	// The state that delegated is a state the run entered, and it has to appear
	// in its own walk. Without a record of it, the parent's history skips
	// straight from the step before to the step after, and the hours its
	// children spent are unaccounted for in the one place someone looks.
	e.record(state, name, name, &loomv1.AgentResult{
		AgentId: name,
		Output:  output,
		Metadata: map[string]string{
			"state":    name,
			"children": fmt.Sprintf("%d", len(entries)),
		},
		ConfidenceScore: 1.0,
		DurationMs:      time.Since(startTime).Milliseconds(),
		Cost:            &loomv1.AgentExecutionCost{},
	})
	return signal, output, nil
}

// runsFirst says the child of this item is the one this entry runs first —
// for a set run together, one of those it runs. An answer is written on its
// record only then: written on a child this entry does not take up, it would
// be read later as an answer to a question asked again.
func (e *StateMachineExecutor) runsFirst(d *loomv1.DelegateState, pending []listEntry, item string) bool {
	if len(pending) == 0 {
		return false
	}
	if d.GetStep() || d.GetMaxParallel() == 1 {
		return pending[0].Item == item
	}
	for _, en := range pending {
		if en.Item == item {
			return true
		}
	}
	return false
}

// answer writes the words a stopped child is taken up with on its record. A
// child that is itself a state that reported its own child's stop passes them
// on: it is taken up answering.
func (e *StateMachineExecutor) answer(ctx context.Context, id, words string) {
	rec := e.orchestrator.record()
	place, ok := rec.PlaceOf(ctx, id)
	if !ok || place.Ended || len(place.StatePath) == 0 {
		return
	}
	vars := place.Vars
	if vars == nil {
		vars = map[string]string{}
	}
	if at := place.At(); vars[askedKey(at)] != "" {
		vars[answeringKey(at)] = "1"
	}
	if err := rec.Answer(ctx, id, words, vars); err != nil {
		e.orchestrator.logger.Warn("An answer could not be written on the record of the child it is for",
			zap.String("child", id), zap.Error(err))
	}
}

// listEntry is one thing a list state delegates over: its item, and where the
// child works when the list said so.
type listEntry struct {
	Item string
	Dir  string
	// Vars is what else the list said about this entry — its repo, its
	// surface — handed to the child as constants the spec declared.
	Vars map[string]string
}

// listKeyFor is where the engine keeps the list a state was handed.
func listKeyFor(name string) string { return "__list:" + name }

// takeList notices a list arriving with a transition into a list state and
// keeps it as that state's walk. A list is the one structured thing a seat
// hands the engine besides its word: it rides on the signal line under the
// field the state names. A new list is a fresh walk — what an earlier list
// finished as is forgotten, and the children's share of the budget is settled
// again — while a re-entry without one continues the walk in progress.
func (e *StateMachineExecutor) takeList(state *machineState, next, output string) {
	if d := e.pattern.GetStates()[next].GetDelegate(); d != nil && d.GetItemsKey() == "" && state.vars[keptKey(next)] == "" && state.vars[askedKey(next)] == "" {
		// A set of one entered by a transition is a fresh walk every time: a
		// verification asked for again is run again. A resume, which re-enters
		// without a transition, continues a walk in progress — and so does an
		// entry whose child stopped and was reported.
		delete(state.vars, outcomesKeyFor(next))
		delete(state.vars, "__budget:"+next)
	}
	payload := parseSignalPayload(output)
	if len(payload) == 0 {
		return
	}
	// A list is for every list state that walks that name, not only the next
	// one: the suites a plan names are written by one state and proved by
	// another, and the plan says them once.
	for name, st := range e.pattern.GetStates() {
		d := st.GetDelegate()
		if d == nil || d.GetItemsKey() == "" {
			continue
		}
		raw, ok := payload[d.GetItemsKey()]
		if !ok || raw == nil {
			continue
		}
		rendered := ""
		switch v := raw.(type) {
		case string:
			rendered = v
		default:
			if body, err := json.Marshal(v); err == nil {
				rendered = string(body)
			}
		}
		if strings.TrimSpace(rendered) == "" {
			continue
		}
		if state.vars == nil {
			state.vars = map[string]string{}
		}
		state.vars[listKeyFor(name)] = rendered
		delete(state.vars, outcomesKeyFor(name))
		delete(state.vars, "__budget:"+name)
	}
}

// noteEmptyList logs that the delegate state name has no entry to run and
// ends with FannedSignal. runDelegateState calls it. Without the line, a
// walk that ran no child and a walk that had nothing to run look the same in
// a log.
//
// It is Info for an empty list, with the state the walk last left. It is
// Warn when the walk entered this state by the route of a tool state that
// routes on its status (machineState.statusRouteInto): the output of such a
// state is data, and the engine does not read it for the list (stateWords),
// so a definition that means that tool to hand the list over runs no child,
// each time. The warning names that tool state. A delegate state that a
// manager or a gate's REVISE sent the walk to is not blamed on a tool state
// that the walk left before. It is not a refusal of the definition, because
// an earlier state can set the list.
func (e *StateMachineExecutor) noteEmptyList(state *machineState, d *loomv1.DelegateState, name string) {
	fields := []zap.Field{
		zap.String("workflow_id", e.workflowID),
		zap.String("state", name),
		zap.String("items_key", d.GetItemsKey()),
	}
	if state.statusRouteInto == name {
		e.orchestrator.logger.Warn("A delegate state has no list to walk and runs no child; the tool state it was entered from cannot start one",
			append(fields, zap.String("entered_from", state.last), zap.String("reason",
				"a tool state with route_on: status hands its output on as data, and the engine does not read it for a list; route that tool state on its signal, or set the list in an earlier state"))...)
		return
	}
	e.orchestrator.logger.Info("A delegate state has no list to walk and runs no child",
		append(fields, zap.String("last_state", state.last))...)
}

// listField is the field a list rides on into the state named, if any, so a
// handover can leave it out of the words the next seat reads.
func (e *StateMachineExecutor) listField(next string) string {
	return e.pattern.GetStates()[next].GetDelegate().GetItemsKey()
}

// delegationItems resolves what to delegate over. No items key means one child,
// which is the set of one. A list the engine cannot read whole is an error, so
// the state stops (runState escalates it or parks the run) and no child runs.
func (e *StateMachineExecutor) delegationItems(state *machineState, d *loomv1.DelegateState, name string) ([]listEntry, bool, error) {
	if d.GetItemsKey() == "" {
		return []listEntry{{}}, false, nil
	}
	entries, err := parseList(state.vars[listKeyFor(name)])
	if err != nil {
		return nil, true, fmt.Errorf("state %q: the list in %q could not be used: %w", name, d.GetItemsKey(), err)
	}
	return entries, true, nil
}

// parseList reads a list as a seat wrote it: a JSON array, or items separated
// by commas. A signal rides one line, so a seat naming its items there cannot
// separate them with newlines, and both read the same. A JSON array holds
// strings (each is an item) and objects ({"item": …, "dir": …, and the
// constants the spec declared}), mixed or not.
//
// A value that starts with "[" is a JSON array or an error: split on commas it
// gave items such as `["a"`. An entry that is not a string or an object, or
// that names no item, is an error too: dropped, the set reported finished
// while one entry never ran. delegationItems and sentBackIn call it.
func parseList(raw string) ([]listEntry, error) {
	raw = strings.TrimSpace(raw)
	if strings.HasPrefix(raw, "[") {
		var entries []json.RawMessage
		if err := json.Unmarshal([]byte(raw), &entries); err != nil {
			return nil, fmt.Errorf("the list starts with \"[\" but is not a JSON array: %w", err)
		}
		out := make([]listEntry, 0, len(entries))
		for i, rawEntry := range entries {
			en, err := listEntryOf(rawEntry)
			if err != nil {
				return nil, fmt.Errorf("entry %d: %w", i+1, err)
			}
			out = append(out, en)
		}
		return out, nil
	}
	var items []listEntry
	for _, item := range strings.FieldsFunc(raw, func(r rune) bool {
		return r == '\n' || r == ','
	}) {
		if v := strings.TrimSpace(item); v != "" {
			items = append(items, listEntry{Item: v})
		}
	}
	return items, nil
}

// listEntryOf reads one entry of a JSON list: a string is the item; an object
// gives the item, the place and the constants. parseList calls it.
func listEntryOf(raw json.RawMessage) (listEntry, error) {
	text := strings.TrimSpace(string(raw))
	if strings.HasPrefix(text, `"`) {
		var item string
		if err := json.Unmarshal(raw, &item); err != nil {
			return listEntry{}, fmt.Errorf("the item could not be read: %w", err)
		}
		if item = strings.TrimSpace(item); item == "" {
			return listEntry{}, errors.New("the item is empty")
		}
		return listEntry{Item: item}, nil
	}
	var obj map[string]any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if !strings.HasPrefix(text, "{") || dec.Decode(&obj) != nil {
		return listEntry{}, fmt.Errorf("an entry is a string or an object, not %s", firstLineOf(text))
	}
	en := listEntry{Vars: map[string]string{}}
	// The fields are read in name order, and every bad one is named, so the
	// refusal of an entry with two bad fields is the same on every run.
	keys := make([]string, 0, len(obj))
	for k := range obj {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var bad []error
	for _, k := range keys {
		value, present, err := entryField(k, obj[k])
		if err != nil {
			bad = append(bad, err)
			continue
		}
		if !present {
			continue
		}
		switch k {
		case "item":
			en.Item = value
		case "dir":
			en.Dir = value
		default:
			en.Vars[k] = value
		}
	}
	if len(bad) > 0 {
		return listEntry{}, fieldErrors(bad)
	}
	if en.Item == "" {
		return listEntry{}, errors.New(`the entry has no "item"`)
	}
	return en, nil
}

// fieldErrors is the refusal of a list entry with bad fields: each field's
// error, in field-name order, on one line joined by "; ". Each error stays
// matchable with errors.Is and errors.As. listEntryOf returns it.
type fieldErrors []error

func (f fieldErrors) Error() string {
	texts := make([]string, len(f))
	for i, err := range f {
		texts[i] = err.Error()
	}
	return strings.Join(texts, "; ")
}

func (f fieldErrors) Unwrap() []error { return f }

// entryField is the text of field k of a list entry object. A JSON null is
// an absent field (present is false): a model often writes null for a field
// it has no value for, and its text "<nil>" would name a child or a folder.
// "item" and "dir" must be a string, or for "item" a number; any other field
// may also be true or false. An object or an array is refused: its Go text
// ("map[...]") is not what the model wrote. listEntryOf calls it.
func entryField(k string, v any) (value string, present bool, err error) {
	switch x := v.(type) {
	case nil:
		return "", false, nil
	case string:
		value = strings.TrimSpace(x)
	case json.Number:
		if k == "dir" {
			return "", false, fmt.Errorf("%q is a number, not a folder", k)
		}
		value = x.String()
	case bool:
		if k == "item" || k == "dir" {
			return "", false, fmt.Errorf("%q is true or false, not a string", k)
		}
		value = strconv.FormatBool(x)
	default:
		return "", false, fmt.Errorf("%q is an object or an array, not a string", k)
	}
	return value, true, nil
}

// childBudget divides what the parent has left between the children still to
// run. A floor exists because a child squeezed below what its work costs does
// not fail cleanly — it stops halfway, having spent the money.
func (e *StateMachineExecutor) childBudget(state *machineState, d *loomv1.DelegateState, pending int) (float64, error) {
	if pending == 0 || state.costCeiling <= 0 {
		return 0, nil
	}
	remaining := state.costCeiling - e.spend(state)
	if remaining <= 0 {
		return 0, fmt.Errorf("no budget left to delegate with")
	}
	each := remaining / float64(pending)
	if floor := d.GetMinBudgetUsd(); floor > 0 && each < floor {
		return 0, fmt.Errorf("$%.2f left over %d children is $%.2f each, below the $%.2f a child needs — raise the cap or cut the set",
			remaining, pending, each, floor)
	}
	return each, nil
}

// settledBudget is what a child gets, decided once for the set and remembered.
// Recomputing it on re-entry would divide what is left now among children
// that were promised a share of what was left then — and refuse a child taken
// up again when its promised share no longer fits.
func (e *StateMachineExecutor) settledBudget(state *machineState, d *loomv1.DelegateState, name string, pending int) (float64, error) {
	key := "__budget:" + name
	if v, ok := state.vars[key]; ok {
		var settled float64
		if _, err := fmt.Sscanf(v, "%g", &settled); err == nil {
			return settled, nil
		}
	}
	budget, err := e.childBudget(state, d, pending)
	if err != nil {
		return 0, err
	}
	if state.vars == nil {
		state.vars = map[string]string{}
	}
	state.vars[key] = fmt.Sprintf("%g", budget)
	return budget, nil
}

// DefaultMaxParallelChildren is how many children of one delegate state run
// at once when the state sets no max_parallel. The list of items is often a
// model's words, so its length is not bounded; without a cap every item would
// start a child, an agent turn and its goroutines at the same moment. The
// children past the cap wait for a free slot, in the order of the list.
const DefaultMaxParallelChildren = 8

// runChildren runs the pending children, up to max_parallel at a time, and
// returns what each finished as. Every suspension is carried back: a parked
// child is the parent's business, and the ones that finished are not re-run.
//
// kept is the child this state holds where it stopped, if it holds one: it is
// taken up there rather than started. Every child that stops is returned as
// it stopped. A child that cannot be run at all — a kept one that cannot be
// taken up, one whose machine cannot be walked — is returned as what blocks
// the state, and is nobody's outcome.
//
// waiting is the state's note of its children that stopped before this entry
// (waitingKey). A child in it whose record says it has ended is not run: the
// end on its record is its outcome (see the case below).
//
// hold is the children this entry does not run (heldBack): the ones the
// state holds in its note, and the ones behind them in the list. stopped,
// which it returns, has only the children that this entry ran and that
// stopped in it: what the state holds is read from the note, and not from
// what this loop came to. note is passed for one check: a child in it is
// never taken up from its record (runChild).
func (e *StateMachineExecutor) runChildren(ctx context.Context, state *machineState, d *loomv1.DelegateState, template *loomv1.WorkflowPattern, name string, pending []listEntry, hold map[string]bool, note unheardNote, budget float64, kept *keptChild, waiting map[string]string, opening, enterAt string) (map[string]string, map[string]*loomv1.WorkflowCheckpoint, map[string]*loomv1.WorkflowResult, map[string]string, *blockedChild) {
	var (
		mu      sync.Mutex
		results = map[string]string{}
		ended   = map[string]*loomv1.WorkflowResult{}
		failed  = map[string]string{}
		stopped = map[string]*loomv1.WorkflowCheckpoint{}
		blocked *blockedChild
		wg      sync.WaitGroup
	)

	limit := int(d.GetMaxParallel())
	if limit <= 0 {
		limit = DefaultMaxParallelChildren
	}
	if limit > len(pending) {
		limit = len(pending)
	}
	slots := make(chan struct{}, limit)
	rec := e.orchestrator.record()

	// Where the child works is the parent's to say. The run's placing variables
	// come down the tree from the top, and a parent that has re-placed itself —
	// a hole that made itself a unit for the task loop it delegates to — hands
	// its own values down, not the top's.
	ctx = handDown(ctx, inheritedRunVars(ctx, state.vars, d.GetInherit()))
	// What a child started opens with is the turn before it: the words this
	// state was entered with for the first, and, one after another, what the
	// child before it ended with. A child taken up where it stopped opens with
	// its own words, from its own record.
	words := opening

	for i, en := range pending {
		if hold[en.Item] {
			// The state holds it as it stopped, or it is behind a child the
			// state holds: it is not run in this entry.
			continue
		}
		// Dispatch in the order the items were given: the next child starts only
		// when a slot frees, so a set walked one at a time is walked in order —
		// which is what a list ordered by dependency relies on.
		slots <- struct{}{}
		// A child that stopped has stopped the set: the children after it wait.
		// Nothing that has not started starts; whatever was already running
		// finishes. Otherwise a set walked one at a time would run every child
		// up to its own stop before anyone was asked anything.
		mu.Lock()
		halted := len(stopped) > 0 || blocked != nil
		opens := words
		mu.Unlock()
		if halted || ctx.Err() != nil {
			<-slots
			break
		}
		wg.Add(1)
		go func(i int, en listEntry, opens string) {
			item := en.Item
			defer wg.Done()
			defer func() { <-slots }()
			// A child that panics — in a tool, in a model's client — fails as a
			// child: it has FAILED as its outcome, with the panic as the reason,
			// and its parent routes on that. Unrecovered, a panic on this
			// goroutine ends the process and every run in it. The deferred
			// unlock below has run by the time this does.
			defer func() {
				if r := recover(); r != nil {
					e.orchestrator.logger.Error("Delegated child panicked",
						zap.String("workflow_id", e.workflowID),
						zap.String("state", name),
						zap.String("item", item),
						zap.Any("panic", r),
						zap.Stack("stack"))
					mu.Lock()
					defer mu.Unlock()
					results[item] = "FAILED"
					failed[item] = fmt.Sprintf("panic: %v", r)
				}
			}()

			// The parent's variables, as they stand: a child that finishes
			// writes its outcome into them under mu, while this one reads.
			mu.Lock()
			parentVars := make(map[string]string, len(state.vars))
			for k, v := range state.vars {
				parentVars[k] = v
			}
			mu.Unlock()
			id := childID(e.workflowID, name, item)
			var mine *keptChild
			var takeUp *Place
			childCtx := handMessage(ctx, opens)
			if kept != nil && kept.item == item {
				mine = kept
				own := ""
				if place, ok := rec.PlaceOf(ctx, id); ok {
					own = place.Message
				}
				childCtx = handMessage(ctx, own)
			} else if place, ok := rec.PlaceOf(ctx, id); ok {
				_, stoppedBefore := waiting[item]
				switch {
				case !place.Ended && len(place.StatePath) > 0:
					// It stopped, or its walk died: it is taken up where its
					// own record says it stands.
					takeUp = &place
				case place.Ended && stoppedBefore:
					// This state noted the child as stopped, and its record
					// says it has ended since: another run took it up from
					// that record and ended it (a second resume of one
					// checkpoint while the first is in progress shares the
					// first one's records). The end on its record is its
					// outcome here. Started again, it would run from its
					// entry and repeat what it did before it stopped. The
					// run that ended it told the observers.
					e.orchestrator.logger.Info("A stopped child has ended on its record; its end is taken as its outcome and it is not run again",
						zap.String("workflow_id", e.workflowID), zap.String("state", name),
						zap.String("item", item), zap.String("child_run_id", id), zap.String("terminal", place.Terminal))
					mu.Lock()
					defer mu.Unlock()
					results[item] = place.Terminal
					e.recordChildOutcome(state, d, name, item, place.Terminal)
					return
				case i == 0 && enterAt != "" && place.Ended && strings.EqualFold(place.Terminal, DoneTerminal):
					// Sent back in after it ran to done: taken up at the step
					// the route names, which runs its last child again.
					if again := sentBackIn(place.Vars, enterAt); again != nil {
						childCtx = withSentIn(withReentry(childCtx, enterAt, again), true)
					}
				}
			}
			_, inNote := note[item]
			terminal, cost, ckpt, result, err := e.runChild(childCtx, d, template, name, en, budget, parentVars, mine, takeUp, inNote)
			mu.Lock()
			defer mu.Unlock()
			if result != nil {
				ended[item] = result
				if limit == 1 {
					words = handoff(result.GetMergedOutput(), "")
				}
			}
			if cost != nil {
				// What a child spent is what the parent spent. A budget that
				// cannot see its children's cost is not a budget: the whole
				// point of dividing it is that the total is bounded.
				state.allResults = append(state.allResults, &loomv1.AgentResult{
					AgentId:  name + ":" + item,
					Metadata: map[string]string{"state": name, "delegated": item},
					Cost:     cost,
				})
			}
			var cannot *cannotRun
			var refused *walkRefusal
			switch {
			case err == nil && ckpt == nil && result != nil:
				// The child reached a terminal. That stands whether or not the
				// walk is being stopped: left unrecorded, a child that ended as
				// the stop arrived would stand on its record as still running,
				// and would be run again when its parent is taken up.
				results[item] = terminal
			case ctx.Err() != nil:
				// The walk is being stopped: the child did not fail and did
				// not stop; it stands where its own record says.
			case ckpt != nil:
				stopped[item] = ckpt
			case errors.As(err, &cannot), errors.As(err, &refused):
				// A child that could not be run, or whose own walk was
				// refused (a stopped grandchild whose record is missing),
				// stops this state: it is nobody's outcome.
				if blocked == nil {
					blocked = &blockedChild{err: err, kept: mine != nil}
				}
			case err != nil:
				// A child that failed outright still has an outcome its parent
				// can route on; hiding it would strand the whole set.
				results[item] = "FAILED"
				failed[item] = err.Error()
				e.orchestrator.logger.Warn("Delegated child failed",
					zap.String("state", name), zap.String("item", item), zap.Error(err))
			default:
				results[item] = terminal
			}
			// A child that reached a terminal is recorded the moment it does,
			// not when the whole set returns: the set may never return in this
			// process, and whoever picks the run up must know which children
			// are done. mu serialises this with the other children.
			if t, ok := results[item]; ok {
				e.recordChildOutcome(state, d, name, item, t)
				// Each observer gets its own copy, taken under mu: one that
				// keeps the map must not race with the next child's write.
				for _, obs := range e.orchestrator.observers() {
					obs.ChildEnded(ctx, e.workflowID, name, id, t, observedVars(obs, state.vars))
				}
			}
		}(i, en, opens)
	}
	wg.Wait()
	return results, stopped, ended, failed, blocked
}

// blockedChild is a child of a state that could not be run at all, and so
// stops the state rather than being one of its outcomes; kept says it was the
// child the state held where it stopped.
type blockedChild struct {
	err  error
	kept bool
}

// cannotRun is a child that could not be run at all.
type cannotRun struct{ err error }

func (c *cannotRun) Error() string { return c.err.Error() }
func (c *cannotRun) Unwrap() error { return c.err }

// whyFailed says why the children that could not run could not: the reason
// alone for a single child, one "<item>: <reason>" per line for a set.
func whyFailed(failed map[string]string) string {
	items := make([]string, 0, len(failed))
	for item := range failed {
		items = append(items, item)
	}
	sort.Strings(items)
	lines := make([]string, 0, len(items))
	for _, item := range items {
		if item == "" {
			lines = append(lines, failed[item])
			continue
		}
		lines = append(lines, item+": "+failed[item])
	}
	return strings.Join(lines, "\n")
}

// runChild runs one child in its own directory, with its own budget and its own
// workflow id — so its sessions, its checkpoint and its spend are its own.
//
// A kept child is the same child — the same directory, budget and id, told the
// same things — taken up from where it stopped instead of started.
//
// inNote says the state holds this child in its note (unheardKey). Such a
// child is never taken up from its record: see the take-up below.
func (e *StateMachineExecutor) runChild(ctx context.Context, d *loomv1.DelegateState, template *loomv1.WorkflowPattern, name string, en listEntry, budget float64, parentVars map[string]string, kept *keptChild, takeUp *Place, inNote bool) (string, *loomv1.AgentExecutionCost, *loomv1.WorkflowCheckpoint, *loomv1.WorkflowResult, error) {
	item := en.Item
	child, err := e.childPattern(d, template, name, en, budget)
	if err != nil {
		return "", nil, nil, nil, err
	}

	// Give the child its place before asking it to work there. Delegating means
	// handing over a piece of the world, and a directory that does not exist is
	// not a piece of the world — every tool the child runs would refuse.
	if dir := child.GetStateMachine().GetDir(); dir != "" {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			return "", nil, nil, nil, fmt.Errorf("could not make %s for %q: %w", dir, item, err)
		}
	}

	// A child is told what it is before it works: the constants this delegation
	// carries, and its own item — the repo, the seat, the cluster it was fanned
	// out for. They ride beside what it inherits from the parent.
	given := map[string]string{}
	for k, v := range RunVarsFromContext(ctx) {
		given[k] = v
	}
	// A constant is spelled from what the parent holds — its placing, its own
	// item, what its list said — so a delegation can say `task: "{item}"` and
	// name the parent's item for a child that walks that task's suites.
	spelling := map[string]string{}
	for k, v := range parentVars {
		spelling[k] = v
	}
	for k, v := range given {
		spelling[k] = v
	}
	for k, v := range d.GetVars() {
		given[k] = interpolateRun(v, map[string]string{ParamRun: e.workflowID}, spelling)
	}
	// What the list said about this entry fills the constants the spec
	// declared for it; a field the spec did not declare is not the child's.
	for k, v := range en.Vars {
		if _, declared := d.GetVars()[k]; declared {
			given[k] = v
		}
	}
	if item != "" {
		given["item"] = item
	}
	// Sent back into a child that stopped, the child takes up where it
	// stopped: at the step that ended it, holding what it had worked out, with
	// what it is sent back with in front of that step.
	if at, worked := reentryOf(ctx); at != "" {
		// What it had worked out is its own, and it goes back into the child's
		// variables (withWorked), not among what the child is given: a model
		// cannot write a name its run was started with, and a child that could
		// not write its own earlier variables could not move its cursor. What
		// the parent gives now wins over what the child held under the same
		// name.
		held := make(map[string]string, len(worked))
		for k, v := range worked {
			if _, placed := given[k]; !placed {
				held[k] = v
			}
		}
		ctx = withWorked(ctx, held)
		if sentInOf(ctx) {
			// A route named the step: the child's loop must have it, and it
			// must be a step that runs children.
			if st, ok := child.GetStateMachine().GetStates()[at]; !ok || st.GetDelegate() == nil {
				return "", nil, nil, nil, &cannotRun{fmt.Errorf("state %q: its route sends %s back in at %q, which is not a step of its loop that runs children", name, item, at)}
			}
		}
		ctx = withEnter(ctx, at)
		// The re-entry is this child's alone: the loops it runs begin where
		// they begin.
		ctx = withReentry(ctx, "", nil)
		ctx = withSentIn(ctx, false)
	}
	ctx = WithRunVars(ctx, given)

	if kept != nil {
		// What it spent before it stopped reached the parent then; what it
		// spends from here is added now.
		result, err := e.orchestrator.ResumeWorkflow(e.handDown(ctx), child, kept.ckpt, kept.decision)
		if err != nil {
			var s *WorkflowSuspended
			if errors.As(err, &s) {
				return "", sinceResume(spentBy(s.Checkpoint), spentBy(kept.ckpt)), s.Checkpoint, nil, nil
			}
			return "", nil, nil, nil, &cannotRun{fmt.Errorf("resume: delegated workflow in state %q failed: %w", name, err)}
		}
		return nestedSignal(result), sinceResume(nestedCost(result), spentBy(kept.ckpt)), nil, result, nil
	}

	if takeUp != nil {
		// This is the one place where a child is taken up from its record.
		// The take-up enters the step the child stands at, so that step
		// runs again. A child that the state holds in its note stopped
		// after its step ran, and nobody has answered it: it is never taken
		// up here (the second rule of the note, on unheardPrefix). The
		// state does not send such a child here (heldBack). If a defect
		// ever does, the walk ends with this error, and the step does not
		// run a second time.
		if inNote && kept == nil {
			err := fmt.Errorf("state %q: its child %q (run %q) is held as it stopped, and the engine was about to take it up from its record at %q, which runs that step again: %w; the child was not run",
				name, item, child.GetWorkflowId(), takeUp.At(), ErrHeldChildTakenUp)
			e.orchestrator.logger.Error("A held child was about to be taken up from its record; the walk ends",
				zap.String("workflow_id", e.workflowID), zap.String("state", name),
				zap.String("item", item), zap.String("child_run_id", child.GetWorkflowId()), zap.Error(err))
			return "", nil, nil, nil, &walkRefusal{err}
		}
		// Taken up where its own record says it stands, with its own words.
		ckpt := &loomv1.WorkflowCheckpoint{
			CheckpointVersion: CheckpointVersion,
			WorkflowId:        child.GetWorkflowId(),
			PatternType:       "state_machine",
			StatePath:         []string{takeUp.At()},
			Vars:              takeUp.Vars,
			CreatedAtMs:       time.Now().UnixMilli(),
		}
		result, err := e.orchestrator.ResumeWorkflow(e.handDown(handMessage(ctx, takeUp.Message)), child, ckpt,
			&loomv1.GateDecision{Action: loomv1.GateAction_GATE_ACTION_APPROVE})
		if err != nil {
			var s *WorkflowSuspended
			if errors.As(err, &s) {
				return "", spentBy(s.Checkpoint), s.Checkpoint, nil, nil
			}
			var unwalkable *NotWalkable
			if (errors.As(err, &unwalkable) || strings.HasPrefix(err.Error(), "resume:")) && ctx.Err() == nil {
				return "", nil, nil, nil, &cannotRun{fmt.Errorf("state %q: its child %s cannot be taken up where it stands: %w", name, item, err)}
			}
			return "", nil, nil, nil, err
		}
		return nestedSignal(result), nestedCost(result), nil, result, nil
	}

	for _, obs := range e.orchestrator.observers() {
		obs.ChildStarted(ctx, e.workflowID, name, child)
	}
	result, err := e.orchestrator.ExecutePattern(e.handDown(ctx), child)
	if err != nil {
		var s *WorkflowSuspended
		if errors.As(err, &s) {
			// A parked child has already spent what it spent; that must reach
			// the parent even though the child has not finished.
			return "", spentBy(s.Checkpoint), s.Checkpoint, nil, nil
		}
		// A child whose machine cannot be walked as it is defined has not
		// failed at its work: it never began. It stops this state, saying why,
		// and is run when the state is entered again.
		var unwalkable *NotWalkable
		if errors.As(err, &unwalkable) && ctx.Err() == nil {
			return "", nil, nil, nil, &cannotRun{fmt.Errorf("state %q: its child %s cannot be walked: %w", name, item, err)}
		}
		return "", nil, nil, nil, err
	}
	return nestedSignal(result), nestedCost(result), nil, result, nil
}

// routes reports whether a state's routing table has a word.
func (e *StateMachineExecutor) routes(name, word string) bool {
	_, ok := e.pattern.GetStates()[name].GetRoute()[normalizeSignal(word)]
	return ok
}

// uniform reports whether every entry ended the same way.
func uniform(done map[string]string, entries []listEntry) bool {
	if len(entries) == 0 {
		return false
	}
	first := done[entries[0].Item]
	for _, en := range entries[1:] {
		if done[en.Item] != first {
			return false
		}
	}
	return first != ""
}

// spentBy totals what a suspended run had spent when it parked.
func spentBy(ckpt *loomv1.WorkflowCheckpoint) *loomv1.AgentExecutionCost {
	total := &loomv1.AgentExecutionCost{}
	for _, r := range ckpt.GetAllResults() {
		if r.Cost != nil {
			total.CostUsd += r.Cost.CostUsd
			total.TotalTokens += r.Cost.TotalTokens
			total.LlmCalls += machineResultCalls(r.Cost)
		}
	}
	return total
}

// childPattern builds the workflow a child actually runs: its own directory,
// its own budget, its own id. A child taken up again is built the same way,
// on the budget that was settled for it.
func (e *StateMachineExecutor) childPattern(d *loomv1.DelegateState, template *loomv1.WorkflowPattern, name string, en listEntry, budget float64) (*loomv1.WorkflowPattern, error) {
	child, ok := proto.Clone(template).(*loomv1.WorkflowPattern)
	if !ok {
		return nil, fmt.Errorf("could not copy the child workflow")
	}
	child.WorkflowId = childID(e.workflowID, name, en.Item)
	if sm := child.GetStateMachine(); sm != nil {
		dir, err := e.childDir(d, en)
		if err != nil {
			return nil, err
		}
		sm.Dir = dir
		// A child's ceiling is its own or its share of the parent's, whichever is
		// less. Its own is what the work should cost; the share is what is left to
		// spend. Taking the share alone hands the first child of a long run the
		// whole remaining balance.
		if budget > 0 && (sm.GetMaxCostUsd() <= 0 || budget < sm.GetMaxCostUsd()) {
			sm.MaxCostUsd = budget
		}
	}
	return child, nil
}

// distinctItems refuses a list in which the child of one item could have the
// id of a child that another item's child runs. Ids are joined by "-"
// (childID): with items "api" and "api-BUILD", the child for "api-BUILD" has
// the id that the child for "api" gives the child of its own state BUILD. An
// item is a model's words, so this is checked when the list is run, against
// the states of the child that run children.
func distinctItems(state string, template *loomv1.WorkflowPattern, entries []listEntry) error {
	var inner []string
	for name, st := range template.GetStateMachine().GetStates() {
		if st.GetDelegate() != nil {
			inner = append(inner, name)
		}
	}
	if len(inner) == 0 || len(entries) < 2 {
		return nil
	}
	sort.Strings(inner)
	for _, short := range entries {
		for _, long := range entries {
			rest, ok := strings.CutPrefix(long.Item, short.Item+"-")
			if !ok {
				continue
			}
			for _, name := range inner {
				if rest == name || strings.HasPrefix(rest, name+"-") {
					return fmt.Errorf("state %q: items %q and %q cannot be run as one list: the child for %q runs children at %q, and one of them would have the id of the child for %q",
						state, short.Item, long.Item, short.Item, name, long.Item)
				}
			}
		}
	}
	return nil
}

// childID is the id of a child run: its parent's id, the state that runs it,
// and its item. The parts are joined by "-" and are not escaped; validate
// (distinctChildIDs in workflowdef) and runDelegateState (distinctItems)
// refuse the machines and lists in which two children of one tree would get
// the same id.
func childID(workflowID, state, item string) string {
	id := workflowID + "-" + state
	if item != "" {
		id += "-" + item
	}
	return id
}

// itemOf recovers which child a checkpoint belongs to. The id says so: a child
// is named for the parent, the state that delegated, and the item.
func itemOf(workflowID, state, childWorkflowID string) string {
	base := childID(workflowID, state, "")
	if childWorkflowID == base {
		return "" // the set of one: there is no item to name
	}
	return strings.TrimPrefix(childWorkflowID, base+"-")
}

// childDir is where a child works: where the list said, else where the
// state's template says, else where the parent works. The place is always
// under the parent's folder: a list is a model's words, and a place that
// climbs out of the parent's folder or names an absolute one is refused
// rather than created.
func (e *StateMachineExecutor) childDir(d *loomv1.DelegateState, en listEntry) (string, error) {
	sub := en.Dir
	if sub == "" {
		if d.GetDirTemplate() == "" {
			return e.dir, nil
		}
		if strings.ContainsAny(en.Item, `/\`) || en.Item == ".." {
			return "", fmt.Errorf("child %q is not one name, so it cannot be spelled into a folder", en.Item)
		}
		sub = strings.ReplaceAll(d.GetDirTemplate(), "{item}", en.Item)
	}
	if filepath.IsAbs(sub) || !filepath.IsLocal(sub) {
		return "", fmt.Errorf("child %q is placed at %q, which is not under its parent's folder", en.Item, sub)
	}
	if e.dir == "" {
		// A folder relative to nothing is relative to the server's working
		// directory: the child would be made wherever the process started.
		return "", fmt.Errorf("child %q is placed at %q, but its parent's run has no folder to place it under: give the top run a dir", en.Item, sub)
	}
	return filepath.Join(e.dir, sub), nil
}

// outcomes reads what the children have finished as so far, so a re-entered
// delegation runs only what still has to run.
func outcomesKeyFor(name string) string { return "__outcomes:" + name }

func (e *StateMachineExecutor) outcomes(state *machineState, name string) map[string]string {
	return parseOutcomes(state.vars[outcomesKeyFor(name)])
}

// parseOutcomes reads what summarise wrote: one "<item>=<terminal>" per line.
// An item is a model's words and may hold an equals sign; a terminal is the
// name of a state, or the engine's own FAILED. The line is cut at its last
// equals sign, so the item is read back whole — cut at the first, an item
// such as "retries=3" is never found among the finished, and its child runs
// again at every entry.
func parseOutcomes(summary string) map[string]string {
	out := map[string]string{}
	for _, line := range strings.Split(summary, "\n") {
		line = strings.TrimSpace(line)
		if at := strings.LastIndex(line, "="); at >= 0 {
			out[line[:at]] = line[at+1:]
		}
	}
	return out
}

// setOutcomes remembers what the children finished as. It is kept under an
// internal key whether or not the process asked for one, because that record is
// what stops a re-entered set paying for its finished children a second time;
// the declared key is the copy the next state reads.
func (e *StateMachineExecutor) setOutcomes(state *machineState, name string, done map[string]string) {
	if state.vars == nil {
		state.vars = map[string]string{}
	}
	state.vars[outcomesKeyFor(name)] = summarise(done)
}

// summarise renders the children's outcomes as run state the next step reads.
func summarise(done map[string]string) string {
	items := make([]string, 0, len(done))
	for item := range done {
		items = append(items, item)
	}
	sort.Strings(items)
	lines := make([]string, 0, len(items))
	for _, item := range items {
		lines = append(lines, item+"="+done[item])
	}
	return strings.Join(lines, "\n")
}

// inheritedRunVars is the run's placing variables as the parent now holds
// them: what came down from above, overridden by the variables the delegating
// state declares (DelegateState.inherit) as the parent's own states have set
// them.
//
// Which of a parent's variables place its children is the spec's to say: the
// engine knows no variable by name. A name the spec does not list is not
// handed down, however the parent came to hold it — what a step gives the
// next is its handover, the message in flight, never a value substituted into
// the child's text.
func inheritedRunVars(ctx context.Context, parentVars map[string]string, declared []string) map[string]string {
	out := map[string]string{}
	for k, v := range RunVarsFromContext(ctx) {
		// What the engine keeps for a machine — its lists, its children's
		// outcomes, a child it holds — is that machine's alone. A machine taken
		// up again is given all its variables back, and none of those is its
		// children's to inherit: a child with a state of the same name would
		// read its parent's walk as its own.
		if strings.HasPrefix(k, ownPrefix) {
			continue
		}
		out[k] = v
	}
	for _, k := range declared {
		if strings.HasPrefix(k, ownPrefix) {
			continue
		}
		if v := parentVars[k]; v != "" {
			out[k] = v
		}
	}
	return out
}

// stoppedAtKey and stoppedVarsKey are where a parent keeps where its single
// child stopped and what the child had worked out, until it is entered again.
func stoppedAtKey(state string) string   { return "__stopped:" + state }
func stoppedVarsKey(state string) string { return stoppedVarsPrefix + state }

// stoppedVarsPrefix opens the name of every variable a state keeps the
// variables of its single child under (stoppedVarsKey).
const stoppedVarsPrefix = "__stopped_vars:"

type enterKey struct{}
type reentryKey struct{}

type reentry struct {
	at     string
	worked map[string]string
}

// withEnter tells the next walk started with this context to begin at a state
// of its own rather than its entry state.
func withEnter(ctx context.Context, state string) context.Context {
	return context.WithValue(ctx, enterKey{}, state)
}

// EntryOf is where a walk started with this context begins: the state it was
// told to begin at, when the machine has it, and its entry state otherwise.
// A child taken up again begins at the step that ended it.
func EntryOf(ctx context.Context, p *loomv1.StateMachinePattern) string {
	return entryOf(ctx, p)
}

// entryOf is where a walk begins: the state it was told to begin at, when the
// machine has it, and its entry state otherwise.
func entryOf(ctx context.Context, p *loomv1.StateMachinePattern) string {
	if at, _ := ctx.Value(enterKey{}).(string); at != "" {
		if _, ok := p.GetStates()[at]; ok {
			return at
		}
	}
	return p.GetEntryState()
}

// workedKey carries, to the one walk a child sent back in begins, what that
// child had worked out when it ended.
type workedKey struct{}

// withWorked hands the next walk started or resumed with this context the
// variables it held when it last ended. They are the walk's own — it may
// change them — and so they travel apart from the variables the run is
// started with (WithRunVars), which a model's output cannot write.
func withWorked(ctx context.Context, worked map[string]string) context.Context {
	return context.WithValue(ctx, workedKey{}, worked)
}

// carriesWorked says the walk about to begin was sent back in with what it
// had worked out.
func carriesWorked(ctx context.Context) bool {
	worked, _ := ctx.Value(workedKey{}).(map[string]string)
	return worked != nil
}

// seedWorked puts what a walk sent back in had worked out into its variables,
// under every name the walk does not already hold: what it was started with,
// and what a checkpoint kept, both stand.
func seedWorked(ctx context.Context, vars map[string]string) map[string]string {
	worked, _ := ctx.Value(workedKey{}).(map[string]string)
	if len(worked) == 0 {
		return vars
	}
	if vars == nil {
		vars = make(map[string]string, len(worked))
	}
	for k, v := range worked {
		if _, held := vars[k]; !held {
			vars[k] = v
		}
	}
	return vars
}

func withReentry(ctx context.Context, at string, worked map[string]string) context.Context {
	return context.WithValue(ctx, reentryKey{}, reentry{at: at, worked: worked})
}

func reentryOf(ctx context.Context) (string, map[string]string) {
	r, _ := ctx.Value(reentryKey{}).(reentry)
	return r.at, r.worked
}

// varsJSON and decodeVars carry a walk's variables across the end of a child.
func varsJSON(vars map[string]string) string {
	if len(vars) == 0 {
		return ""
	}
	b, err := json.Marshal(vars)
	if err != nil {
		return ""
	}
	return string(b)
}

// decodeVars reads what varsJSON wrote. A value that cannot be read is an
// error, as keptAt's is: the run does not go on as if the child had worked
// out nothing.
func decodeVars(s string) (map[string]string, error) {
	out := map[string]string{}
	if s == "" {
		return out, nil
	}
	if err := json.Unmarshal([]byte(s), &out); err != nil {
		return nil, fmt.Errorf("decode run variables: %w", err)
	}
	return out, nil
}

// ownPrefix opens the name of every variable the engine keeps for a machine's
// own walk.
const ownPrefix = workflowdef.EngineVarPrefix

// A kept child.
//
// A child that stops is normally the whole tree's stop: the parent records
// its position around the child's and parks. A state that takes up its
// child's stop itself — an escalation it routes, a park a person has answered
// — keeps the child instead: the child's checkpoint, whole, among the
// machine's own variables, so it is there after a restart and goes wherever
// the machine's position goes. The next entry into the state takes the child
// up from it.

// A child that parked the whole tree for a person — a gate, a ceiling, a step
// that could not run — is held by the state that ran it until the person's
// decision comes back, and is taken up with that decision. A child that
// stopped beside it in the same entry is held as it stopped until it is heard
// in its turn (unheardKey). Every other stop is on the child's own record.

// keptPrefix opens the name of every variable a state holds a kept child
// under.
const keptPrefix = "__kept:"

// keptKey is where a state holds a child that parked the tree for a person.
func keptKey(state string) string { return keptPrefix + state }

// keptChild is a child a state holds where it stopped: the item it was
// delegated for, its checkpoint, and the decision it is taken up with.
type keptChild struct {
	item     string
	ckpt     *loomv1.WorkflowCheckpoint
	decision *loomv1.GateDecision
	// answer says the decision is a person's answer to the park this walk
	// was resumed from. A child that cannot be taken up then refuses the
	// resume, and the run stays parked as it was.
	answer bool
}

// keep holds a stopped child for the state that delegated to it.
func (e *StateMachineExecutor) keep(state *machineState, name string, ckpt *loomv1.WorkflowCheckpoint) error {
	body, err := encodeCheckpoint(ckpt)
	if err != nil {
		return fmt.Errorf("state %q: the stopped child could not be kept: %w", name, err)
	}
	if state.vars == nil {
		state.vars = map[string]string{}
	}
	state.vars[keptKey(name)] = body
	return nil
}

// keptAt is the child a state holds where it stopped, or nil. A value that
// cannot be read is an error: the child is not let go because of it.
func (e *StateMachineExecutor) keptAt(state *machineState, name string) (*loomv1.WorkflowCheckpoint, error) {
	raw := state.vars[keptKey(name)]
	if raw == "" {
		return nil, nil
	}
	ckpt, err := decodeCheckpoint(raw)
	if err != nil {
		return nil, fmt.Errorf("state %q: the child kept for it cannot be read: %w", name, err)
	}
	return ckpt, nil
}

// takeKept takes the child a state holds, to be run with the children still
// to run, with the person's decision on the park the walk was resumed from. A
// held child the walk has moved past — a new list without its item — is
// among none of the children to run, and is let go.
func (e *StateMachineExecutor) takeKept(state *machineState, name string) (*keptChild, error) {
	ckpt, err := e.keptAt(state, name)
	if ckpt == nil || err != nil {
		return nil, err
	}
	delete(state.vars, keptKey(name))
	kept := &keptChild{item: itemOf(e.workflowID, name, ckpt.GetWorkflowId()), ckpt: ckpt, decision: state.answer, answer: state.answer != nil}
	if kept.decision == nil {
		kept.decision = &loomv1.GateDecision{Action: loomv1.GateAction_GATE_ACTION_APPROVE}
	}
	return kept, nil
}

// encodeCheckpoint is a child's checkpoint as a run variable holds it: the
// proto message, in base64. keep and noteUnheard write it, and
// decodeCheckpoint reads it.
func encodeCheckpoint(ckpt *loomv1.WorkflowCheckpoint) (string, error) {
	body, err := proto.Marshal(ckpt)
	if err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(body), nil
}

// decodeCheckpoint reads what encodeCheckpoint wrote. keptAt and
// decodeUnheard call it.
func decodeCheckpoint(raw string) (*loomv1.WorkflowCheckpoint, error) {
	body, err := base64.StdEncoding.DecodeString(raw)
	if err != nil {
		return nil, err
	}
	ckpt := &loomv1.WorkflowCheckpoint{}
	if err := proto.Unmarshal(body, ckpt); err != nil {
		return nil, err
	}
	return ckpt, nil
}

// escalated is a child's stop as this state's own word: the work below cannot
// go on. The child stands where it stopped, on its own record; this state
// notes which child it reported, so that the answer, when the walk comes back
// with it, is written on that child's record.
func (e *StateMachineExecutor) escalated(ctx context.Context, state *machineState, name string, fanned bool, children int, item string, ckpt *loomv1.WorkflowCheckpoint, startTime time.Time) (string, string, error) {
	output := EscalatedSignal
	if fanned {
		output = item + "=" + EscalatedSignal
	}
	// Whoever hears it is told where it came from before what was said: the
	// step that stopped, down through every loop between, what that step can
	// end with, and the word that reaches it. The same facts go on the
	// result's metadata, so a state above that reports this one's stop reads
	// them there and not from the text.
	from := e.raisedFrom(name, item, ckpt)
	output += "\n\n" + e.raisedText(ctx, from, e.managersWordFor(name))
	state.vars[askedKey(name)] = "item:" + item
	meta := map[string]string{
		"state":    name,
		"children": fmt.Sprintf("%d", children),
	}
	from.note(meta)
	e.record(state, name, name, &loomv1.AgentResult{
		AgentId:         name,
		Output:          output,
		Metadata:        meta,
		ConfidenceScore: 1.0,
		DurationMs:      time.Since(startTime).Milliseconds(),
		Cost:            &loomv1.AgentExecutionCost{},
	})
	return EscalatedSignal, output, nil
}

// endedOtherwise is how a state answers for a child that ended any way but
// done: with that end, and with the whole of what the step that ended it said.
// An end the state does not route is a word nobody expected of it, and so it
// is the state's escalation — heard by the machine's manager, or by the
// nearest one above.
func (e *StateMachineExecutor) endedOtherwise(name, terminal, output string, ended *loomv1.WorkflowResult) (string, string) {
	if said := strings.TrimSpace(ended.GetMergedOutput()); said != "" {
		output += "\n\n" + said
	}
	if !e.routes(name, terminal) {
		return EscalatedSignal, output
	}
	return terminal, output
}

// The metadata keys of a result that reports a child's escalation (escalated):
// where it came from, what the step that raised it can end with, and what that
// step said. A state above reads them from its child's last result, so the
// engine never reads its own rendered text back.
const (
	raisedPathKey      = "raised_path"
	raisedEndsKey      = "raised_ends"
	raisedEndsKnownKey = "raised_ends_known"
	raisedSaidKey      = "raised_said"
)

// raised is where an escalation came from, as the engine keeps it: the path
// of states down to the step that raised it, each with the item it ran; the
// words that step can end with (endsOf), and whether they are known; and
// what the step said.
type raised struct {
	path      string
	ends      string
	endsKnown bool
	said      string
}

// note writes r on the metadata of the result that reports it.
func (r raised) note(meta map[string]string) {
	meta[raisedPathKey] = r.path
	meta[raisedEndsKey] = r.ends
	if r.endsKnown {
		meta[raisedEndsKnownKey] = "true"
	}
	meta[raisedSaidKey] = r.said
}

// raisedFrom is where an escalation a state raises for a child came from: the
// states down to the step that stopped, each with the item it was running;
// what that step can end with; and what it said. A child that is itself a
// state reporting its own child's stop has it on its last result's metadata
// (raised.note): this state's place goes in front of that path.
func (e *StateMachineExecutor) raisedFrom(name, item string, ckpt *loomv1.WorkflowCheckpoint) raised {
	here := name
	if item != "" {
		here += " (" + item + ")"
	}
	word, said, ends := "", "", ""
	var meta map[string]string
	if results := ckpt.GetAllResults(); len(results) > 0 {
		last := results[len(results)-1]
		meta = last.GetMetadata()
		word = normalizeSignal(meta["signal"])
		said = strings.TrimSpace(last.GetOutput())
		ends = meta[endsKey]
	}
	if below := meta[raisedPathKey]; word == EscalatedSignal && below != "" {
		return raised{
			path:      here + ParkPathSeparator + below,
			ends:      meta[raisedEndsKey],
			endsKnown: meta[raisedEndsKnownKey] == "true",
			said:      meta[raisedSaidKey],
		}
	}
	return raised{
		path:      here + ParkPathSeparator + firstOf(ckpt.GetStatePath()),
		ends:      ends,
		endsKnown: ends != "" || word != "",
		said:      said,
	}
}

// raisedText is r as the hearer of the escalation reads it. In a machine with
// a manager, word is the manager's word that reaches the step that raised it,
// and reaches that step and no other; "" leaves the line out.
func (e *StateMachineExecutor) raisedText(ctx context.Context, r raised, word string) string {
	texts := e.orchestrator.texts(ctx)
	lines := []string{texts.render(TextRaisedFrom, map[string]string{"path": r.path})}
	if r.endsKnown {
		lines = append(lines, canEndWith(texts, r.ends))
	}
	if word != "" {
		lines = append(lines, texts.render(TextManagerWordBelow, map[string]string{"word": word}))
	}
	text := strings.Join(lines, "\n")
	if r.said != "" {
		text += "\n\n" + texts.render(TextItSaid, map[string]string{"said": r.said})
	}
	return text
}

// firstOf is the last state of a path: where a run stands.
func firstOf(path []string) string {
	if len(path) == 0 {
		return ""
	}
	return path[len(path)-1]
}

// managersWordFor is the word the machine's manager sends the walk to a state
// with, when the state's escalation is the manager's to hear; "" otherwise.
func (e *StateMachineExecutor) managersWordFor(name string) string {
	seat := e.pattern.GetLogicSeat()
	st := e.pattern.GetStates()[name]
	if seat == "" || st == nil {
		return ""
	}
	word := EscalateSignal
	if st.GetDelegate() != nil {
		word = EscalatedSignal
	}
	if st.GetRoute()[word].GetNextState() != seat {
		return ""
	}
	return routedWord(e.pattern.GetStates()[seat], name)
}

// routeEndsToManager gives a managed machine's state that runs one child a
// route to the manager for each end of that child that is not done and that
// the state does not route itself — as the child is defined when the state
// runs it.
func (e *StateMachineExecutor) routeEndsToManager(name string, child *loomv1.WorkflowPattern) {
	seat := e.pattern.GetLogicSeat()
	st := e.pattern.GetStates()[name]
	if seat == "" || name == seat || st == nil || e.pattern == e.spec {
		return
	}
	for _, end := range childEnds(child) {
		if st.Route[end] == nil {
			if st.Route == nil {
				st.Route = map[string]*loomv1.Transition{}
			}
			st.Route[end] = &loomv1.Transition{Target: &loomv1.Transition_NextState{NextState: seat}}
		}
	}
}

// refusedAnswer is a person's answer to a park that could not be applied:
// the child it was for could not be taken up. The resume is refused, and the
// run is left as it was parked.
type refusedAnswer struct{ err error }

func (r *refusedAnswer) Error() string { return r.err.Error() }
func (r *refusedAnswer) Unwrap() error { return r.err }

// walkRefusal is a stop that ends the walk with err as it is: a child the
// host's policy refused (isPolicyRefusal), or a stopped child whose record is
// gone (ErrChildRecordMissing). No manager is asked and no park is written;
// a resume that meets one leaves the run parked as it was.
type walkRefusal struct{ err error }

func (r *walkRefusal) Error() string { return r.err.Error() }
func (r *walkRefusal) Unwrap() error { return r.err }

// ErrChildRecordMissing is the refusal of a state whose child stopped, when
// the child's record (where it stands and what it has worked out) cannot be
// found. The child is not run again from its entry, which would repeat what
// it did before it stopped. The refusal names the state, the child, its run
// id and the step it stopped at.
var ErrChildRecordMissing = errors.New("the record of a child that stopped cannot be found")

// childRecordRemedy ends an ErrChildRecordMissing refusal.
const childRecordRemedy = "resume from the last checkpoint the run wrote (a top run's checkpoint carries the engine's records), " +
	"or give the orchestrator a RunObserver that keeps every run's record (PlaceReader and RecordObserver)"

// waitingPrefix opens the note a state keeps of the children it ran that
// stopped and stand on their own records: each child's item, and the step it
// stopped at.
const waitingPrefix = "__waiting:"

func waitingKey(state string) string { return waitingPrefix + state }

// decodeWaiting reads a waiting note; "" is no note.
func decodeWaiting(raw string) (map[string]string, error) {
	out := map[string]string{}
	if raw == "" {
		return out, nil
	}
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return nil, err
	}
	return out, nil
}

// checkWaiting refuses the entry of state name when a child it is about to
// run stopped before (waiting) and has no record to be taken up from. A
// child held with its checkpoint (kept) is taken up from that checkpoint and
// needs no record. A child that nobody has heard yet (unheard) is not run by
// this entry, and its record is checked by the entry that takes it up.
// runDelegateState calls it before any child runs.
func (e *StateMachineExecutor) checkWaiting(ctx context.Context, name string, pending []listEntry, waiting map[string]string, kept *keptChild, unheard unheardNote) error {
	if len(waiting) == 0 {
		return nil
	}
	rec := e.orchestrator.record()
	for _, en := range pending {
		at, stopped := waiting[en.Item]
		if !stopped || (kept != nil && kept.item == en.Item) {
			continue
		}
		if _, held := unheard[en.Item]; held {
			continue
		}
		id := childID(e.workflowID, name, en.Item)
		if place, ok := rec.PlaceOf(ctx, id); ok && (place.Ended || len(place.StatePath) > 0) {
			continue
		}
		child := "its child"
		if en.Item != "" {
			// A state that runs one child has no item: the state names it.
			child = fmt.Sprintf("its child %q", en.Item)
		}
		return fmt.Errorf("state %q: %s (run %q) stopped at %q, and %w; it is not run again from its entry; %s",
			name, child, id, at, ErrChildRecordMissing, childRecordRemedy)
	}
	return nil
}

// noteWaiting writes the waiting note of state name after an entry: the
// children that stopped in it, with the step each stopped at, and the ones
// from the note before that this entry did not run and that are still in
// the list. A child that reached an outcome leaves the note.
// runDelegateState calls it once runChildren returns.
func (e *StateMachineExecutor) noteWaiting(state *machineState, name string, entries []listEntry, before, results map[string]string, stopped map[string]*loomv1.WorkflowCheckpoint) {
	listed := make(map[string]bool, len(entries))
	for _, en := range entries {
		listed[en.Item] = true
	}
	next := map[string]string{}
	for item, at := range before {
		if _, ended := results[item]; !ended && listed[item] {
			next[item] = at
		}
	}
	for item, ckpt := range stopped {
		at := ""
		if path := ckpt.GetStatePath(); len(path) > 0 {
			at = path[0]
		}
		next[item] = at
	}
	if len(next) == 0 {
		return
	}
	body, err := json.Marshal(next)
	if err != nil {
		// A map of strings always marshals; the note is a guard, and the
		// children still stand on their records.
		e.orchestrator.logger.Error("The note of the stopped children could not be written",
			zap.String("workflow_id", e.workflowID), zap.String("state", name), zap.Error(err))
		return
	}
	state.vars[waitingKey(name)] = string(body)
}

// unheardPrefix opens the note a delegate state keeps of its children that
// stopped and that it has not reported yet: each child's item, and its
// checkpoint as it stopped (encodeCheckpoint).
//
// A delegate state reports one stopped child at a time: the first in the
// order of its list. With max_parallel above 1, more than one child can
// stop in one entry. The others are held in the note until each is reported
// in its turn, from the checkpoint the note holds, so the park of that child
// shows what its step said when it stopped. The child goes on only with the
// answer to its own stop.
//
// The note is the one source of truth for the children a state holds, and
// two rules keep it so.
//
// Rule 1: a child leaves the note for two reasons only.
//
//   - The state reports it (runDelegateState). From then on the child is
//     the nested checkpoint of the run's park, and is resumed from it with
//     the person's decision; or, when it stopped on a word nothing routes,
//     it stands on its record with the state's own word for its stop, and
//     is taken up with the answer to that.
//   - The top run ends (dropUnheardAtEnd). Nobody takes the run up again.
//
// An entry that runs a child of the note (only the kept child can be one)
// takes the old checkpoint out, and the child comes back only if it stops
// again. Nothing else removes a child: not a list that does not name it,
// not an empty list, not an entry that ends early, not the order in which
// an entry starts its children. Every change of the note is made by
// changeUnheard, as (the note as it is) minus (the children that leave)
// plus (the children that stopped), and every read is readUnheard. No
// other code writes the variable, and none builds the note from the
// children that a loop came to.
//
// Rule 2: a child that is in the note is never taken up from its record. A
// take-up from a record enters the step the child stands at, and the step
// runs again. runChild, the one place that takes a child up from a record,
// refuses it with ErrHeldChildTakenUp.
//
// The note is a run variable, so it is in every checkpoint of the run. Three
// places hold copies of a run's variables and treat the note on purpose: a
// run that ended DONE and is sent back in starts without it (heldPrefixes,
// sentBackIn); the run records of a checkpoint carry it only for a run that
// is taken up from its record (savedPlaceOf); and its size is not counted
// toward the bound of those records (unheardBytes). It is held to no size
// bound of its own: a held checkpoint has the child's results and
// variables, and for a child that parked around its own child, that
// child's checkpoint.
const unheardPrefix = "__unheard:"

// unheardKey is where state keeps its unheard note.
func unheardKey(state string) string { return unheardPrefix + state }

// unheardNote is the note of one state: the children it holds, by item,
// each as it stopped.
type unheardNote map[string]*loomv1.WorkflowCheckpoint

// ErrHeldChildTakenUp is the refusal of a take-up from its record of a
// child that its state holds as it stopped (rule 2 of the note, on
// unheardPrefix). It is a defect of the engine when it happens: the walk
// ends with it, and the child's step does not run a second time. The
// refusal names the state, the child, its run id and the step it stands
// at; it is logged at Error level and marks the run's span.
var ErrHeldChildTakenUp = errors.New("a child that its state holds as it stopped is not taken up from its record")

// decodeUnheard reads an unheard note; "" is no note. readUnheard calls it
// for a run's own note, and dropUnheardAtEnd for each note of a run that
// ended.
func decodeUnheard(raw string) (unheardNote, error) {
	out := unheardNote{}
	if raw == "" {
		return out, nil
	}
	var encoded map[string]string
	if err := json.Unmarshal([]byte(raw), &encoded); err != nil {
		return nil, err
	}
	for item, body := range encoded {
		ckpt, err := decodeCheckpoint(body)
		if err != nil {
			return nil, fmt.Errorf("child %q: %w", item, err)
		}
		out[item] = ckpt
	}
	return out, nil
}

// readUnheard is the note of state name as the run's variables hold it now.
// It is the one read of the variable; changeUnheard is the one write.
// runDelegateState calls it at every entry.
func (e *StateMachineExecutor) readUnheard(state *machineState, name string) (unheardNote, error) {
	note, err := decodeUnheard(state.vars[unheardKey(name)])
	if err != nil {
		return nil, fmt.Errorf("state %q: the note of its children that stopped and were not reported cannot be read: %w", name, err)
	}
	return note, nil
}

// changeUnheard is the one place that writes the note of state name. The
// new note is the note as the run's variables hold it now, without the
// children in leave, and with the children in join, each as it stopped. It
// returns the new note. With no child left, the variable is removed.
//
// It reads the note again from the variables each time, so that no caller
// can write a note it put together itself (rule 1, on unheardPrefix). The
// callers, and what leaves: runDelegateState once its children have run
// (the ones that ran to an outcome or to a new stop; the ones that stopped
// join) and when it reports a child (that child); dropUnheardAtEnd (every
// child, when the top run ends).
func (e *StateMachineExecutor) changeUnheard(state *machineState, name string, leave []string, join map[string]*loomv1.WorkflowCheckpoint) (unheardNote, error) {
	note, err := e.readUnheard(state, name)
	if err != nil {
		return nil, err
	}
	for _, item := range leave {
		delete(note, item)
	}
	for item, ckpt := range join {
		note[item] = ckpt
	}
	if len(note) == 0 {
		delete(state.vars, unheardKey(name))
		return note, nil
	}
	encoded := make(map[string]string, len(note))
	for item, ckpt := range note {
		body, err := encodeCheckpoint(ckpt)
		if err != nil {
			return nil, fmt.Errorf("state %q: the stopped child %q could not be held as it stopped: %w", name, item, err)
		}
		encoded[item] = body
	}
	body, err := json.Marshal(encoded)
	if err != nil {
		return nil, fmt.Errorf("state %q: the note of its children that stopped and were not reported could not be written: %w", name, err)
	}
	if state.vars == nil {
		state.vars = map[string]string{}
	}
	state.vars[unheardKey(name)] = string(body)
	return note, nil
}

// heldBack is the children of pending that an entry does not run: the ones
// the state holds in its note, wherever they are in the list, and every
// child behind the first of them. A child that stopped has stopped the set:
// the children after it wait, as they do within one entry (runChildren).
// The kept child is the one the entry has the answer for: it runs.
// runDelegateState calls it before runChildren, so what is held back does
// not depend on how far the dispatch loop comes.
func heldBack(pending []listEntry, note unheardNote, kept *keptChild) map[string]bool {
	hold := map[string]bool{}
	behind := false
	for _, en := range pending {
		if kept != nil && kept.item == en.Item {
			continue
		}
		if _, held := note[en.Item]; held {
			hold[en.Item], behind = true, true
			continue
		}
		if behind {
			hold[en.Item] = true
		}
	}
	return hold
}

// warnOffList says, at an entry of state name, which children of its note
// the list (entries) does not name. runDelegateState calls it before it
// looks at the list.
//
// A held child that the list does not name stays in the note (rule 1, on
// unheardPrefix). It is not on the list, so the entry does not run it and
// does not report it; its stop is put to nobody for as long as no list
// names it. The engine says so at each such entry: a warning for each
// child, with the run, the state, the child's item and run id, and where
// and why it stopped, and an event of the same fields on the state's span
// (UnheardOffListEvent). When a later list names the child again, it is
// reported from the note, with the answer it stopped with.
func (e *StateMachineExecutor) warnOffList(ctx context.Context, name string, entries []listEntry, note unheardNote) {
	listed := make(map[string]bool, len(entries))
	for _, en := range entries {
		listed[en.Item] = true
	}
	var gone []string
	for item := range note {
		if !listed[item] {
			gone = append(gone, item)
		}
	}
	sort.Strings(gone)
	span := observability.SpanFromContext(ctx)
	for _, item := range gone {
		park := ParkOf(note[item])
		id := childID(e.workflowID, name, item)
		e.orchestrator.logger.Warn(unheardOffListText,
			zap.String("workflow_id", e.workflowID),
			zap.String("state", name),
			zap.String("item", item),
			zap.String("child_run_id", id),
			zap.String("stopped_at", park.Where()),
			zap.String("suspend_reason", park.Reason().String()))
		if span != nil {
			span.AddEvent(UnheardOffListEvent, map[string]interface{}{
				"workflow.id":          e.workflowID,
				"state.name":           name,
				"child.item":           item,
				"child.run_id":         id,
				"child.stopped_at":     park.Where(),
				"child.suspend_reason": park.Reason().String(),
			})
		}
	}
}

// UnheardOffListEvent is the name of the event that a delegate state's span
// (state_machine.state.<STATE>) carries, at each entry, for each child that
// the state holds as it stopped and that its list does not name
// (warnOffList).
const UnheardOffListEvent = "state_machine.unheard_child_off_list"

// unheardOffListText is the warning warnOffList logs for such a child.
const unheardOffListText = "A child that stopped and was not heard is not on its state's list: the state keeps it as it stopped, and its stop is put to nobody until a list names it again"

// unheardHeldText is the Info line runDelegateState logs when it reports
// one stopped child and holds others of its list.
const unheardHeldText = "Children of a state stopped together: one is heard now, and the others are held as they stopped"

// UnheardDroppedEvent is the name of the event that the span of a top run
// carries for each child that the run still held, as it stopped, when it
// ended (dropUnheardAtEnd).
const UnheardDroppedEvent = "state_machine.unheard_child_dropped"

// unheardKeptAtEndText is the warning dropUnheardAtEnd logs for a child run
// that ended while a state of it held children.
const unheardKeptAtEndText = "A child run ended while it held children that had stopped and were not heard: they stay among what it had worked out, and their stops are put to nobody unless the state that ran it takes it up again"

// unheardDroppedText is the warning dropUnheardAtEnd logs for such a child.
const unheardDroppedText = "The run ended while it held a child that had stopped and was not heard: the stop was put to nobody, and the checkpoint is dropped"

// dropUnheardAtEnd takes every child out of every note of a top run that
// has reached its terminal, and says so: a warning for each child, and an
// event of the same fields on the run's span. It is the second of the two
// reasons a child leaves a note (rule 1, on unheardPrefix). walk calls it
// before it builds the result, so the result's `vars` do not carry the
// checkpoints of a walk that is over. The run got to its end without them:
// a list stopped naming the child and no later one named it, or the
// state's own route for a stop took the walk on.
//
// A child run that ends keeps its notes. A child run that ended other than
// DONE is taken up again with what it had worked out (stoppedVarsKey), the
// children it holds among it; one that ended DONE and is sent back in
// starts without them (sentBackIn).
func (e *StateMachineExecutor) dropUnheardAtEnd(ctx context.Context, state *machineState) {
	var names []string
	for key := range state.vars {
		if name, ok := strings.CutPrefix(key, unheardPrefix); ok {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	if isNested(ctx) {
		// A child run keeps its notes. Its end is still said: unless the
		// state that ran it takes it up again, the stops of the children it
		// holds are put to nobody.
		if len(names) > 0 {
			e.orchestrator.logger.Warn(unheardKeptAtEndText,
				zap.String("workflow_id", e.workflowID),
				zap.String("terminal_state", state.current),
				zap.Strings("states", names))
		}
		return
	}
	span := observability.SpanFromContext(ctx)
	for _, name := range names {
		held, err := e.readUnheard(state, name)
		if err != nil {
			// A note that cannot be read names no child to drop. It stays
			// where it is: the run is over, and nothing reads it again.
			e.orchestrator.logger.Warn("The run ended with a note of held children that cannot be read; it is left in the run's variables",
				zap.String("workflow_id", e.workflowID), zap.String("state", name), zap.Error(err))
			continue
		}
		items := make([]string, 0, len(held))
		for item := range held {
			items = append(items, item)
		}
		sort.Strings(items)
		if _, err := e.changeUnheard(state, name, items, nil); err != nil {
			e.orchestrator.logger.Warn("The run ended, and its note of held children could not be emptied",
				zap.String("workflow_id", e.workflowID), zap.String("state", name), zap.Error(err))
			continue
		}
		for _, item := range items {
			park := ParkOf(held[item])
			id := childID(e.workflowID, name, item)
			e.orchestrator.logger.Warn(unheardDroppedText,
				zap.String("workflow_id", e.workflowID),
				zap.String("state", name),
				zap.String("item", item),
				zap.String("child_run_id", id),
				zap.String("stopped_at", park.Where()),
				zap.String("suspend_reason", park.Reason().String()))
			if span != nil {
				span.AddEvent(UnheardDroppedEvent, map[string]interface{}{
					"workflow.id":          e.workflowID,
					"state.name":           name,
					"child.item":           item,
					"child.run_id":         id,
					"child.stopped_at":     park.Where(),
					"child.suspend_reason": park.Reason().String(),
				})
			}
		}
	}
}

// childOf is the workflow a delegating state runs, and the context its
// children run under.
//
// A child written into the state is that. A child given by name is found now,
// by whoever hosts the engine, so the one that runs is the one defined when
// the state is entered — each time it is entered. Names are followed down the
// tree: a workflow that reaches itself again through the workflows it
// delegates to would never end, and is refused where it closes, with the
// chain named.
//
// A child found by name is never the operator's (PatternPolicy.Operator):
// the context it returns marks it, and everything beneath it, as found by
// name (withFoundByName), so the child's tool states are held to the remote
// list whatever the host's trust in the definition that named it.
func (e *StateMachineExecutor) childOf(ctx context.Context, d *loomv1.DelegateState, state string) (*loomv1.WorkflowPattern, context.Context, error) {
	if inline := d.GetWorkflow(); inline != nil {
		return inline, ctx, nil
	}
	name := d.GetWorkflowName()
	if name == "" {
		return nil, ctx, fmt.Errorf("state %q delegates but names no workflow", state)
	}
	chain, _ := ctx.Value(delegatedKey{}).([]string)
	for _, above := range chain {
		if above == name {
			return nil, ctx, fmt.Errorf("state %q delegates to %q, which delegates to itself through %s",
				state, name, strings.Join(append(append([]string(nil), chain...), name), " -> "))
		}
	}
	found, err := e.orchestrator.workflowNamed(ctx, name)
	if err != nil {
		return nil, ctx, fmt.Errorf("state %q delegates to %q: %w", state, name, err)
	}
	return found, withFoundByName(context.WithValue(ctx, delegatedKey{}, append(append([]string(nil), chain...), name))), nil
}

// delegatedKey carries the names of the workflows delegated to by name, from
// the top of the tree down to the machine walking.
type delegatedKey struct{}

// WithWorkflowName says the workflow about to be run or resumed is the one of
// this name, so a workflow that delegates back to it by name is refused where
// the chain closes rather than one level inside itself.
//
// Embedder API: no code in this repository calls it; it is kept for hosts that
// embed loom. A host that runs a saved workflow by its name sets it.
// TestAWorkflowRunUnderItsNameThatDelegatesToItselfIsRefusedAtOnce pins the
// contract.
func WithWorkflowName(ctx context.Context, name string) context.Context {
	if name == "" {
		return ctx
	}
	return context.WithValue(ctx, delegatedKey{}, []string{name})
}
