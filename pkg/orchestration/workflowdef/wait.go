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
	"sort"
	"strings"
	"time"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
)

// This file holds what the definition of a wait state says (WaitState): the
// word it routes, the bound of a length of time, and the checks that the
// definition alone shows. The engine that runs a wait state is in
// pkg/orchestration (wait_state.go), and reads the same names here.

// WaitDoneRoute is the one route of a wait state: the word the engine gives
// the state when its wait is over. The state's output is not read for it.
// pkg/orchestration reads it here, so the check and the engine use one word.
const WaitDoneRoute = "done"

// MaxWaitSeconds is the longest wait a number of seconds can ask for: ten
// years of 365 days, 315360000 seconds. It bounds WaitState.seconds, and the
// number a from_var variable holds when the state is entered. The bound is
// there so that a length of time can never overflow a time: a time.Duration
// holds about 292 years, and this is far below it. A wait for a point in
// time (until) has no such bound: it names the time itself.
// pkg/orchestration exports it as orchestration.MaxWaitSeconds (the same
// value).
const MaxWaitSeconds int64 = 10 * 365 * 24 * 60 * 60

// The three fields of a wait state, by the names a definition writes them
// with. A refusal names them.
const (
	waitSecondsKey = "seconds"
	waitUntilKey   = "until"
	waitFromVarKey = "from_var"
)

// WaitFromVar is the name of the run variable that a wait state reads its
// time from: WaitState.from_var without its surrounding spaces, or "" when
// the state names none. checkWait and the engine (runWaitState in
// pkg/orchestration) read the name here, so both use the same one.
func WaitFromVar(w *loomv1.WaitState) string {
	return strings.TrimSpace(w.GetFromVar())
}

// ParseWaitTime reads a point in time that a wait state waits for: a time
// in RFC 3339, with surrounding spaces removed. checkWait calls it for
// WaitState.until, and the engine calls it for until and for the value of a
// from_var variable, so a time that the check accepts is a time the engine
// reads.
func ParseWaitTime(text string) (time.Time, error) {
	return time.Parse(time.RFC3339, strings.TrimSpace(text))
}

// checkWait refuses a wait state name whose definition is not one the
// engine can run. It checks a state of any other kind for nothing.
// ValidateStateMachine calls it with the state as the definition has it,
// before a manager's routes are added (SeatRoutes).
//
// A wait state sets exactly one of seconds, until and from_var. seconds is
// from 1 to MaxWaitSeconds. until is a time in RFC 3339. from_var is not
// blank. The state has no hitl_gate and no vocab, it is not terminal, and
// its route has WaitDoneRoute and no other key: the engine gives the state
// no other word, so another edge could not be taken, and a gate would ask a
// person about an answer the state does not give.
func checkWait(name string, st *loomv1.WorkflowState) error {
	w := st.GetWait()
	if w == nil {
		return nil
	}
	var set []string
	if w.GetSeconds() != 0 {
		set = append(set, waitSecondsKey)
	}
	if w.GetUntil() != "" {
		set = append(set, waitUntilKey)
	}
	if w.GetFromVar() != "" {
		set = append(set, waitFromVarKey)
	}
	switch len(set) {
	case 0:
		return Defectf("state %q wait: needs one of %s, %s and %s; it has none", name, waitSecondsKey, waitUntilKey, waitFromVarKey)
	case 1:
	default:
		return Defectf("state %q wait: takes one of %s, %s and %s; it has %s", name, waitSecondsKey, waitUntilKey, waitFromVarKey, strings.Join(set, " and "))
	}
	switch set[0] {
	case waitSecondsKey:
		if n := w.GetSeconds(); n < 1 || n > MaxWaitSeconds {
			return Defectf("state %q wait.%s: must be from 1 to %d (MaxWaitSeconds, ten years of 365 days), got %d", name, waitSecondsKey, MaxWaitSeconds, n)
		}
	case waitUntilKey:
		if _, err := ParseWaitTime(w.GetUntil()); err != nil {
			return Defectf("state %q wait.%s: must be a time in RFC 3339, for example 2027-01-31T09:00:00Z; got %q", name, waitUntilKey, w.GetUntil())
		}
	case waitFromVarKey:
		if WaitFromVar(w) == "" {
			return Defectf("state %q wait.%s: must name a run variable; it is blank", name, waitFromVarKey)
		}
	}
	if st.GetHitlGate() != nil {
		return Defectf("state %q is a wait state and has a hitl_gate; a wait state takes no gate", name)
	}
	if len(st.GetVocab()) > 0 {
		return Defectf("state %q is a wait state and has a vocab; a wait state ends with %q and no other word", name, WaitDoneRoute)
	}
	if st.GetTerminal() {
		return Defectf("state %q is a wait state and is terminal; a wait state goes on along its route %q", name, WaitDoneRoute)
	}
	keys := make([]string, 0, len(st.GetRoute()))
	for key := range st.GetRoute() {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		if key != WaitDoneRoute {
			return Defectf("state %q route.%s: a wait state routes %q and no other word", name, key, WaitDoneRoute)
		}
	}
	if _, has := st.GetRoute()[WaitDoneRoute]; !has {
		return Defectf("state %q route: a wait state needs the route %q", name, WaitDoneRoute)
	}
	return nil
}
