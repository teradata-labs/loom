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
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
)

// waitMachine is a state-machine spec whose state COOL_DOWN has the wait
// mapping wait and the rest of the state rest (YAML lines at the indent of
// `wait:`), and whose terminal state is FIN.
func waitMachine(wait, rest string) string {
	return "type: state-machine\nentry_state: COOL_DOWN\nstates:\n  COOL_DOWN:\n    wait: " + wait + "\n" + rest + "  FIN: {terminal: true}\n"
}

// doneToFin is the route a wait state needs, as the rest of waitMachine.
const doneToFin = "    route: {done: FIN}\n"

// TestWaitIsRefusedByTheCheckAndTheLoaderAlike has one row per refusal of a
// wait state. Each spec goes to CheckStateMachineSpec (what pkg/validation
// calls) and to LoadStateMachine (what pkg/orchestration calls): both give
// the same text. A row with wantMachine is a defect that
// ValidateStateMachine finds, so the engine refuses the same machine with
// the same text when it gets the proto; the other rows are what only the
// YAML shows.
func TestWaitIsRefusedByTheCheckAndTheLoaderAlike(t *testing.T) {
	t.Parallel()
	const prefix = "invalid workflow structure: "
	tests := []struct {
		name        string
		spec        string
		want        string
		wantMachine bool
	}{
		{name: "none of the three fields",
			spec:        waitMachine(`{}`, doneToFin),
			want:        prefix + `state "COOL_DOWN" wait: needs one of seconds, until and from_var; it has none`,
			wantMachine: true},
		{name: "seconds and until",
			spec:        waitMachine(`{seconds: 60, until: "2027-01-31T09:00:00Z"}`, doneToFin),
			want:        prefix + `state "COOL_DOWN" wait: takes one of seconds, until and from_var; it has seconds and until`,
			wantMachine: true},
		{name: "all three fields",
			spec:        waitMachine(`{seconds: 60, until: "2027-01-31T09:00:00Z", from_var: delay}`, doneToFin),
			want:        prefix + `state "COOL_DOWN" wait: takes one of seconds, until and from_var; it has seconds and until and from_var`,
			wantMachine: true},
		{name: "seconds below 1",
			spec:        waitMachine(`{seconds: -5}`, doneToFin),
			want:        prefix + `state "COOL_DOWN" wait.seconds: must be from 1 to 315360000 (MaxWaitSeconds, ten years of 365 days), got -5`,
			wantMachine: true},
		{name: "seconds above the bound",
			spec:        waitMachine(`{seconds: 315360001}`, doneToFin),
			want:        prefix + `state "COOL_DOWN" wait.seconds: must be from 1 to 315360000 (MaxWaitSeconds, ten years of 365 days), got 315360001`,
			wantMachine: true},
		{name: "seconds far above the int32 range",
			spec:        waitMachine(`{seconds: 99999999999}`, doneToFin),
			want:        prefix + `state "COOL_DOWN" wait.seconds: must be from 1 to 315360000 (MaxWaitSeconds, ten years of 365 days), got 99999999999`,
			wantMachine: true},
		{name: "an until that is not RFC 3339",
			spec:        waitMachine(`{until: "tomorrow at nine"}`, doneToFin),
			want:        prefix + `state "COOL_DOWN" wait.until: must be a time in RFC 3339, for example 2027-01-31T09:00:00Z; got "tomorrow at nine"`,
			wantMachine: true},
		{name: "an until with no zone",
			spec:        waitMachine(`{until: "2027-01-31T09:00:00"}`, doneToFin),
			want:        prefix + `state "COOL_DOWN" wait.until: must be a time in RFC 3339, for example 2027-01-31T09:00:00Z; got "2027-01-31T09:00:00"`,
			wantMachine: true},
		{name: "a from_var that is blank",
			spec:        waitMachine(`{from_var: "   "}`, doneToFin),
			want:        prefix + `state "COOL_DOWN" wait.from_var: must name a run variable; it is blank`,
			wantMachine: true},
		{name: "a gate on a wait state",
			spec:        waitMachine(`{seconds: 60}`, "    hitl_gate: {prompt_template: \"go on?\"}\n"+doneToFin),
			want:        prefix + `state "COOL_DOWN" is a wait state and has a hitl_gate; a wait state takes no gate`,
			wantMachine: true},
		{name: "a vocab on a wait state",
			spec:        waitMachine(`{seconds: 60}`, "    vocab: [done]\n"+doneToFin),
			want:        prefix + `state "COOL_DOWN" is a wait state and has a vocab; a wait state ends with "done" and no other word`,
			wantMachine: true},
		{name: "a terminal wait state",
			spec:        waitMachine(`{seconds: 60}`, "    terminal: true\n"+doneToFin),
			want:        prefix + `state "COOL_DOWN" is a wait state and is terminal; a wait state goes on along its route "done"`,
			wantMachine: true},
		{name: "a route other than done",
			spec:        waitMachine(`{seconds: 60}`, "    route: {done: FIN, late: FIN}\n"),
			want:        prefix + `state "COOL_DOWN" route.late: a wait state routes "done" and no other word`,
			wantMachine: true},
		{name: "the first of two routes other than done, in order",
			spec:        waitMachine(`{seconds: 60}`, "    route: {zeta: FIN, done: FIN, alpha: FIN}\n"),
			want:        prefix + `state "COOL_DOWN" route.alpha: a wait state routes "done" and no other word`,
			wantMachine: true},
		{name: "no done route",
			spec:        waitMachine(`{seconds: 60}`, "    route: {ok: FIN}\n"),
			want:        prefix + `state "COOL_DOWN" route.ok: a wait state routes "done" and no other word`,
			wantMachine: true},
		{name: "no route at all",
			spec:        waitMachine(`{seconds: 60}`, ""),
			want:        prefix + `state "COOL_DOWN" route: a wait state needs the route "done"`,
			wantMachine: true},

		// The loader: what only the YAML shows.
		{name: "a key the wait does not have",
			spec: waitMachine(`{second: 60}`, doneToFin),
			want: prefix + `spec.states.COOL_DOWN.wait.second: unknown key; the keys here are from_var, seconds, until`},
		{name: "a quoted number of seconds",
			spec: waitMachine(`{seconds: "60"}`, doneToFin),
			want: prefix + `spec.states.COOL_DOWN.wait.seconds: must be an integer, got the string "60"`},
		{name: "seconds with a fraction",
			spec: waitMachine(`{seconds: 1.5}`, doneToFin),
			want: prefix + `spec.states.COOL_DOWN.wait.seconds: must be an integer, got the number 1.5`},
		{name: "seconds written as zero",
			spec: waitMachine(`{seconds: 0}`, doneToFin),
			want: prefix + `spec.states.COOL_DOWN.wait.seconds: must be from 1 to 315360000 (MaxWaitSeconds, ten years of 365 days), got 0`},
		{name: "seconds written as zero beside an until",
			spec: waitMachine(`{seconds: 0, until: "2027-01-31T09:00:00Z"}`, doneToFin),
			want: prefix + `spec.states.COOL_DOWN.wait.seconds: must be from 1 to 315360000 (MaxWaitSeconds, ten years of 365 days), got 0`},
		{name: "an until written as an empty string",
			spec: waitMachine(`{until: ""}`, doneToFin),
			want: prefix + `spec.states.COOL_DOWN.wait.until: must be a time in RFC 3339, for example 2027-01-31T09:00:00Z; it is empty`},
		{name: "an until that is a date with no quotes",
			spec: waitMachine(`{until: 2027-01-31}`, doneToFin),
			want: prefix + `spec.states.COOL_DOWN.wait.until: must be a time in RFC 3339 written in quotes, for example "2027-01-31T09:00:00Z"; without quotes YAML reads it as a date and not as text`},
		{name: "an until that is a time with no quotes",
			spec: "type: state-machine\nentry_state: COOL_DOWN\nstates:\n  COOL_DOWN:\n    wait:\n      until: 2027-01-31T09:00:00Z\n" + doneToFin + "  FIN: {terminal: true}\n",
			want: prefix + `spec.states.COOL_DOWN.wait.until: must be a time in RFC 3339 written in quotes, for example "2027-01-31T09:00:00Z"; without quotes YAML reads it as a date and not as text`},
		{name: "an until that is a number",
			spec: waitMachine(`{until: 1800000000}`, doneToFin),
			want: prefix + `spec.states.COOL_DOWN.wait.until: must be a string, got the number 1800000000`},
		{name: "a from_var written as an empty string",
			spec: waitMachine(`{from_var: ""}`, doneToFin),
			want: prefix + `spec.states.COOL_DOWN.wait.from_var: must name a run variable; it is empty`},
		{name: "a from_var that is a number",
			spec: waitMachine(`{from_var: 7}`, doneToFin),
			want: prefix + `spec.states.COOL_DOWN.wait.from_var: must be a string, got the number 7`},
		{name: "a wait that is not a mapping",
			spec: waitMachine(`60`, doneToFin),
			want: prefix + `spec.states.COOL_DOWN.wait: must be a mapping, got the number 60`},
		{name: "a wait beside a tool",
			spec: waitMachine(`{seconds: 60}`, "    tool: {name: q}\n"+doneToFin),
			want: prefix + `state "COOL_DOWN" declares more than one body`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			checkErr := CheckStateMachineSpec(specOf(t, tt.spec))
			require.Error(t, checkErr, "CheckStateMachineSpec must refuse the spec")
			assert.Equal(t, tt.want, checkErr.Error(), "the refusal, with the path of the key")
			assert.ErrorIs(t, checkErr, ErrInvalidWorkflow, "the refusal must be an ErrInvalidWorkflow")
			assert.Equal(t, tt.wantMachine, errors.Is(checkErr, ErrInvalidMachine), "only a defect of the definition is an ErrInvalidMachine")

			pattern, loadErr := LoadStateMachine(specOf(t, tt.spec), refuseOther)
			require.Error(t, loadErr, "LoadStateMachine must refuse the spec")
			assert.Nil(t, pattern, "a refused spec gives no pattern")
			assert.Equal(t, checkErr.Error(), loadErr.Error(), "the check and the loader must give the same text")
		})
	}
}

// TestValidateStateMachineChecksAWait: a machine that a host builds as a
// proto message is refused with the text the loader gives (less its
// prefix), and each of the three forms of a wait is accepted. A manager's
// routes are added after the check (SeatRoutes), so a machine with a manager
// and a wait state is accepted, and seating it gives the wait state its
// escalation and the manager a word for it.
func TestValidateStateMachineChecksAWait(t *testing.T) {
	t.Parallel()
	to := func(state string) *loomv1.Transition {
		return &loomv1.Transition{Target: &loomv1.Transition_NextState{NextState: state}}
	}
	done := func() map[string]*loomv1.Transition { return map[string]*loomv1.Transition{WaitDoneRoute: to("FIN")} }
	machine := func(st *loomv1.WorkflowState) *loomv1.StateMachinePattern {
		return &loomv1.StateMachinePattern{EntryState: "COOL_DOWN", States: map[string]*loomv1.WorkflowState{
			"COOL_DOWN": st,
			"FIN":       {Terminal: true},
		}}
	}
	wait := func(w *loomv1.WaitState) *loomv1.WorkflowState {
		return &loomv1.WorkflowState{Body: &loomv1.WorkflowState_Wait{Wait: w}, Route: done()}
	}
	with := func(st *loomv1.WorkflowState, change func(*loomv1.WorkflowState)) *loomv1.WorkflowState {
		change(st)
		return st
	}
	managed := machine(wait(&loomv1.WaitState{Seconds: 60}))
	managed.LogicSeat = "LEAD"
	managed.States["LEAD"] = &loomv1.WorkflowState{Body: &loomv1.WorkflowState_Agent{Agent: &loomv1.AgentState{AgentId: "lead"}}}

	tests := []struct {
		name string
		sm   *loomv1.StateMachinePattern
		want string // "" when the machine is accepted
	}{
		{name: "seconds", sm: machine(wait(&loomv1.WaitState{Seconds: 172800}))},
		{name: "seconds, the least", sm: machine(wait(&loomv1.WaitState{Seconds: 1}))},
		{name: "seconds, the most", sm: machine(wait(&loomv1.WaitState{Seconds: MaxWaitSeconds}))},
		{name: "until", sm: machine(wait(&loomv1.WaitState{Until: "2027-01-31T09:00:00Z"}))},
		{name: "until, with an offset and a fraction", sm: machine(wait(&loomv1.WaitState{Until: "2027-01-31T09:00:00.250+09:00"}))},
		{name: "until, in the past", sm: machine(wait(&loomv1.WaitState{Until: "2001-01-31T09:00:00Z"}))},
		{name: "from_var", sm: machine(wait(&loomv1.WaitState{FromVar: "delay"}))},
		{name: "in a machine with a manager", sm: managed},

		{name: "none of the three fields", sm: machine(wait(&loomv1.WaitState{})),
			want: `state "COOL_DOWN" wait: needs one of seconds, until and from_var; it has none`},
		{name: "seconds and from_var", sm: machine(wait(&loomv1.WaitState{Seconds: 60, FromVar: "delay"})),
			want: `state "COOL_DOWN" wait: takes one of seconds, until and from_var; it has seconds and from_var`},
		{name: "until and from_var", sm: machine(wait(&loomv1.WaitState{Until: "2027-01-31T09:00:00Z", FromVar: "delay"})),
			want: `state "COOL_DOWN" wait: takes one of seconds, until and from_var; it has until and from_var`},
		{name: "seconds below 1", sm: machine(wait(&loomv1.WaitState{Seconds: -1})),
			want: `state "COOL_DOWN" wait.seconds: must be from 1 to 315360000 (MaxWaitSeconds, ten years of 365 days), got -1`},
		{name: "seconds above the bound", sm: machine(wait(&loomv1.WaitState{Seconds: MaxWaitSeconds + 1})),
			want: `state "COOL_DOWN" wait.seconds: must be from 1 to 315360000 (MaxWaitSeconds, ten years of 365 days), got 315360001`},
		{name: "an until that is not RFC 3339", sm: machine(wait(&loomv1.WaitState{Until: "31 January 2027"})),
			want: `state "COOL_DOWN" wait.until: must be a time in RFC 3339, for example 2027-01-31T09:00:00Z; got "31 January 2027"`},
		{name: "a from_var that is blank", sm: machine(wait(&loomv1.WaitState{FromVar: " \t"})),
			want: `state "COOL_DOWN" wait.from_var: must name a run variable; it is blank`},
		{name: "a gate", sm: machine(with(wait(&loomv1.WaitState{Seconds: 60}), func(st *loomv1.WorkflowState) { st.HitlGate = &loomv1.HITLGate{} })),
			want: `state "COOL_DOWN" is a wait state and has a hitl_gate; a wait state takes no gate`},
		{name: "a vocab", sm: machine(with(wait(&loomv1.WaitState{Seconds: 60}), func(st *loomv1.WorkflowState) { st.Vocab = []string{"done"} })),
			want: `state "COOL_DOWN" is a wait state and has a vocab; a wait state ends with "done" and no other word`},
		{name: "terminal", sm: machine(with(wait(&loomv1.WaitState{Seconds: 60}), func(st *loomv1.WorkflowState) { st.Terminal = true })),
			want: `state "COOL_DOWN" is a wait state and is terminal; a wait state goes on along its route "done"`},
		{name: "a route other than done", sm: machine(with(wait(&loomv1.WaitState{Seconds: 60}), func(st *loomv1.WorkflowState) { st.Route["late"] = to("FIN") })),
			want: `state "COOL_DOWN" route.late: a wait state routes "done" and no other word`},
		{name: "the manager's word written in", sm: machine(with(wait(&loomv1.WaitState{Seconds: 60}), func(st *loomv1.WorkflowState) { st.Route[EscalateSignal] = to("FIN") })),
			want: `state "COOL_DOWN" route.escalate: a wait state routes "done" and no other word`},
		{name: "no done route", sm: machine(with(wait(&loomv1.WaitState{Seconds: 60}), func(st *loomv1.WorkflowState) { st.Route = nil })),
			want: `state "COOL_DOWN" route: a wait state needs the route "done"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := ValidateStateMachine(tt.sm)
			if tt.want == "" {
				require.NoError(t, err, "the machine has no defect")
				return
			}
			require.Error(t, err, "the machine must be refused")
			assert.Equal(t, tt.want, err.Error(), "the refusal, with the path of the key")
			assert.ErrorIs(t, err, ErrInvalidMachine, "the refusal is a defect of the definition")
		})
	}

	seated, err := SeatRoutes(managed, nil)
	require.NoError(t, err, "the managed machine is seated")
	assert.Equal(t, "LEAD", seated.GetStates()["COOL_DOWN"].GetRoute()[EscalateSignal].GetNextState(),
		"a wait step that could not run escalates to the manager")
	assert.Equal(t, "COOL_DOWN", seated.GetStates()["LEAD"].GetRoute()["cool_down"].GetNextState(),
		"the manager has a word for the wait step")
	assert.NotContains(t, managed.GetStates()["COOL_DOWN"].GetRoute(), EscalateSignal, "the spec itself is not touched")
}

// TestWaitLoads: each of the three forms of a wait loads into its field, a
// key with no value is a key that is not there, a whole number of seconds
// written as a float is taken, and the route key is lower-cased before the
// check.
func TestWaitLoads(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, wait, rest string
		want             *loomv1.WaitState
	}{
		{name: "seconds", wait: `{seconds: 172800}`, rest: doneToFin, want: &loomv1.WaitState{Seconds: 172800}},
		{name: "seconds, written as a float", wait: `{seconds: 2.592e+06}`, rest: doneToFin, want: &loomv1.WaitState{Seconds: 2592000}},
		{name: "seconds, the most", wait: fmt.Sprintf(`{seconds: %d}`, MaxWaitSeconds), rest: doneToFin, want: &loomv1.WaitState{Seconds: MaxWaitSeconds}},
		{name: "until", wait: `{until: "2027-01-31T09:00:00Z"}`, rest: doneToFin, want: &loomv1.WaitState{Until: "2027-01-31T09:00:00Z"}},
		{name: "from_var", wait: `{from_var: delay}`, rest: doneToFin, want: &loomv1.WaitState{FromVar: "delay"}},
		{name: "from_var, with the other keys written with no value", wait: `{from_var: delay, seconds: , until: }`, rest: doneToFin, want: &loomv1.WaitState{FromVar: "delay"}},
		{name: "the route key in another case", wait: `{seconds: 60}`, rest: "    route: {Done: FIN}\n", want: &loomv1.WaitState{Seconds: 60}},
		{name: "the route as an edge", wait: `{seconds: 60}`, rest: "    route: {done: {next_state: FIN, hook: {name: note}}}\n", want: &loomv1.WaitState{Seconds: 60}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			pattern, err := LoadStateMachine(specOf(t, waitMachine(tc.wait, tc.rest)), refuseOther)
			require.NoError(t, err, "the machine loads")
			st := pattern.GetStateMachine().GetStates()["COOL_DOWN"]
			got := st.GetWait()
			require.NotNil(t, got, "the state's body is a wait")
			assert.Equal(t, tc.want.GetSeconds(), got.GetSeconds(), "seconds")
			assert.Equal(t, tc.want.GetUntil(), got.GetUntil(), "until")
			assert.Equal(t, tc.want.GetFromVar(), got.GetFromVar(), "from_var")
			assert.Contains(t, st.GetRoute(), WaitDoneRoute, "the route has done")
		})
	}
}

// TestMaxWaitSecondsCannotOverflowATime: the bound of a number of seconds is
// ten years of 365 days, and that many seconds is a time.Duration with room
// to spare, so a time plus the longest wait is a time.
func TestMaxWaitSecondsCannotOverflowATime(t *testing.T) {
	t.Parallel()
	assert.Equal(t, int64(315360000), MaxWaitSeconds, "ten years of 365 days")
	longest := time.Duration(MaxWaitSeconds) * time.Second
	assert.Equal(t, float64(MaxWaitSeconds), longest.Seconds(), "the longest wait is held exactly as a Duration")
	start := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
	assert.Equal(t, 2036, start.Add(longest).Year(), "a time plus the longest wait is a time ten years on")
}

// TestWaitFromVarAndParseWaitTime: the engine and the check read a wait's
// variable name and its time through these two functions.
func TestWaitFromVarAndParseWaitTime(t *testing.T) {
	t.Parallel()
	assert.Equal(t, "delay", WaitFromVar(&loomv1.WaitState{FromVar: "  delay\t"}), "surrounding spaces of the name are removed")
	assert.Empty(t, WaitFromVar(nil), "a nil wait names no variable")

	for _, tc := range []struct {
		name, text string
		want       time.Time
		wantErr    bool
	}{
		{name: "UTC", text: "2027-01-31T09:00:00Z", want: time.Date(2027, 1, 31, 9, 0, 0, 0, time.UTC)},
		{name: "an offset", text: "2027-01-31T18:00:00+09:00", want: time.Date(2027, 1, 31, 9, 0, 0, 0, time.UTC)},
		{name: "a fraction of a second", text: "2027-01-31T09:00:00.5Z", want: time.Date(2027, 1, 31, 9, 0, 0, 500_000_000, time.UTC)},
		{name: "surrounding spaces", text: " 2027-01-31T09:00:00Z\n", want: time.Date(2027, 1, 31, 9, 0, 0, 0, time.UTC)},
		{name: "a date alone", text: "2027-01-31", wantErr: true},
		{name: "no zone", text: "2027-01-31T09:00:00", wantErr: true},
		{name: "a number", text: "172800", wantErr: true},
		{name: "empty", text: "", wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := ParseWaitTime(tc.text)
			if tc.wantErr {
				require.Error(t, err, "the text is not a time in RFC 3339")
				return
			}
			require.NoError(t, err, "the text is a time in RFC 3339")
			assert.True(t, tc.want.Equal(got), "the time read: want %s, got %s", tc.want, got)
		})
	}
}
