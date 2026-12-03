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
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/shuttle"
)

// --- A checkpoint leaves out the handoff message of an ended child -----------

// endedTools runs parkPeerPattern over three children: list_repos names
// alpha, beta and gamma. Each child's PREP keeps a variable ("blob", of vars
// bytes) and hands REVIEW the words "prepared <run id>". Its CHECK hands the
// terminal a message of words bytes: that is the message on the record of a
// child that has ended. A child whose run id ends with stops stops once at
// REVIEW on "hitl", a word its loop does not route; stopWords is the size of
// the message that child's PREP hands REVIEW, when it is not zero.
type endedTools struct {
	recordTools
	words, vars int
	stops       string
	stopWords   int
	// told is the message each step of each run was entered with, by
	// "<tool>:<run id>", one entry per call.
	told map[string][]string
}

func newEndedTools(words, vars int, stops string) *endedTools {
	return &endedTools{recordTools: recordTools{calls: map[string]int{}}, words: words, vars: vars, stops: stops,
		told: map[string][]string{}}
}

func (e *endedTools) Execute(_ context.Context, name string, params map[string]interface{}) (*shuttle.Result, error) {
	run, _ := params[ParamRun].(string)
	message, _ := params[ParamMessage].(string)
	key := name + ":" + run
	e.mu.Lock()
	e.calls[name]++
	e.told[key] = append(e.told[key], message)
	n := len(e.told[key])
	e.mu.Unlock()
	stops := e.stops != "" && strings.HasSuffix(run, e.stops)
	switch name {
	case "list_repos":
		return &shuttle.Result{Success: true, Data: `{"signal": "listed", "repos": "alpha,beta,gamma"}`}, nil
	case "prep":
		body, err := json.Marshal(map[string]any{"signal": "ok", "vars": map[string]string{"blob": strings.Repeat("v", e.vars)}})
		if err != nil {
			return nil, err
		}
		words := "prepared " + run
		if stops && e.stopWords > 0 {
			words = strings.Repeat("s", e.stopWords)
		}
		return &shuttle.Result{Success: true, Data: words + "\n" + string(body)}, nil
	case "review":
		if stops && n == 1 {
			return &shuttle.Result{Success: true, Data: "needs a look\nhitl"}, nil
		}
		return &shuttle.Result{Success: true, Data: "review done\nreviewed"}, nil
	case "check":
		return &shuttle.Result{Success: true, Data: strings.Repeat("w", e.words) + "\nok"}, nil
	}
	return &shuttle.Result{Success: true, Data: name + " done\nok"}, nil
}

// heard is the messages the step of tool name in run was entered with.
func (e *endedTools) heard(name, run string) []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.told[name+":"+run]...)
}

// gatedDelivering is delivering("PROVE") with a gate on ACCEPT: the run parks
// each time ACCEPT has judged a delivered task, before its word is routed.
func gatedDelivering(id string) *loomv1.WorkflowPattern {
	p := delivering("PROVE")
	p.WorkflowId = id
	p.GetStateMachine().GetStates()["ACCEPT"].HitlGate = &loomv1.HITLGate{PromptTemplate: "Accept the task"}
	return p
}

// parkAtAccept runs gatedDelivering(id) with model until its first park: task
// "a" ran to DONE, ACCEPT answered "deltas" (rejectsOnce), and the gate on
// ACCEPT stopped the walk before the route sent "a" back in at PROVE.
func parkAtAccept(t *testing.T, id string, model *answers) *loomv1.WorkflowCheckpoint {
	t.Helper()
	_, err := orchestratorWith(t, model).ExecutePattern(context.Background(), gatedDelivering(id))
	var parked *WorkflowSuspended
	require.ErrorAs(t, err, &parked, "precondition: the run parks at the gate on ACCEPT")
	require.Equal(t, []string{"ACCEPT"}, parked.Checkpoint.GetStatePath(), "precondition: the run stands at ACCEPT")
	return parked.Checkpoint
}

// savedIn is the records that ckpt carries, as the engine wrote them.
func savedIn(t *testing.T, ckpt *loomv1.WorkflowCheckpoint) savedRecords {
	t.Helper()
	raw := ckpt.GetVars()[recordsVar]
	require.NotEmpty(t, raw, "precondition: the checkpoint carries the records of the walk's children")
	var saved savedRecords
	require.NoError(t, json.Unmarshal([]byte(raw), &saved), "precondition: the records can be read")
	return saved
}

// The checkpoint of a walk carries the record of an ended child without its
// message, and with everything else: that it ended, its terminal and its
// variables. A child that has not ended keeps its message. Before, the
// message of every ended child was written too, and no resume reads it.
func TestACheckpointLeavesOutTheMessageOfEndedChildren(t *testing.T) {
	t.Parallel()

	t.Run("a fan-out with two ended children and one stopped child", func(t *testing.T) {
		t.Parallel()
		const words, vars = 4096, 256
		tools := newEndedTools(words, vars, "gamma")
		ckpt := parkAlpha(t, recordOrchestrator(t, tools))
		saved := savedIn(t, ckpt)
		require.Len(t, saved.Runs, 3, "precondition: the checkpoint carries the record of each of the three children")

		for _, item := range []string{"alpha", "beta"} {
			id := childID("fan", "FAN", item)
			require.Len(t, tools.heard("check", id), 1, "precondition: %s ran its last step, whose words are %d bytes", item, words)
			place := saved.Runs[id]
			require.True(t, place.Ended, "precondition: %s has ended", item)
			// Lengths, not texts: a failure must not print the message.
			assert.Zero(t, len(place.Message), "the record of %s, which has ended, carries no message", item)
			assert.Equal(t, "CLEAR", place.Terminal, "the record of %s keeps its terminal", item)
			assert.Len(t, place.Vars["blob"], vars, "the record of %s keeps its variables", item)
		}
		gamma := saved.Runs[childID("fan", "FAN", "gamma")]
		assert.False(t, gamma.Ended, "gamma, which stopped, has not ended")
		assert.Equal(t, []string{"REVIEW"}, gamma.StatePath, "gamma stands at REVIEW")
		assert.Equal(t, "prepared "+childID("fan", "FAN", "gamma"), gamma.Message, "a child that has not ended keeps its message")

		raw := ckpt.GetVars()[recordsVar]
		assert.False(t, strings.Contains(raw, strings.Repeat("w", 64)), "no part of an ended child's message is in the records")
		assert.Less(t, len(raw), words, "the records of three children are smaller than the message of one ended child")
	})

	t.Run("a DONE child and its ended children, parked before a route sends it back in", func(t *testing.T) {
		t.Parallel()
		model := &answers{}
		model.say = rejectsOnce(model)
		saved := savedIn(t, parkAtAccept(t, "absent", model))
		task := saved.Runs[childID("absent", "EACH", "a")]
		require.True(t, task.Ended, "precondition: the task a has ended")
		assert.Equal(t, DoneTerminal, task.Terminal, "the record of the task keeps its terminal")
		assert.NotEmpty(t, task.Vars[listKeyFor("PROVE")], "the record of the task keeps the list its PROVE step walked")
		assert.NotEmpty(t, task.Vars[outcomesKeyFor("PROVE")], "the record of the task keeps how its suites ended")
		for id, place := range saved.Runs {
			require.True(t, place.Ended, "precondition: the run %s has ended", id)
			assert.Empty(t, place.Message, "the record of %s, which has ended, carries no message", id)
		}
	})
}

// snapshot writes an ended run's record without its message and leaves the
// record in memory whole; a run that has not ended is written whole. The
// records read back (resumeWalk) are the ones written.
func TestSnapshotLeavesOutTheMessageOfAnEndedRunOnly(t *testing.T) {
	t.Parallel()
	const walk, top = "walk-1", "top"
	for _, tc := range []struct {
		name string
		// ended is the terminal the run ended at; "" is a run that has not
		// ended and stands at REVIEW.
		ended   string
		vars    map[string]string
		message string
		want    string
	}{
		{name: "a run that ended at its terminal", ended: "CLEAR", vars: map[string]string{"blob": "kept"}, message: "the last step's words"},
		{name: "a run that ended as FAILED", ended: "FAILED", message: "the words of the step that failed"},
		{name: "a run that ended with no message", ended: "CLEAR"},
		{name: "a run that stands at a step", vars: map[string]string{"blob": "kept"}, message: "the words its next turn reads",
			want: "the words its next turn reads"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := withWalk(context.Background(), walk)
			const id = "top-FAN-alpha"
			m := newMemRecords()
			m.Entering(ctx, id, "REVIEW", tc.message)
			m.Noted(ctx, id, "REVIEW", tc.vars)
			if tc.ended != "" {
				m.ChildEnded(ctx, top, "FAN", id, tc.ended, nil)
			}

			raw, err := m.snapshot(walk, top)
			require.NoError(t, err, "the records are under the bound")
			var saved savedRecords
			require.NoError(t, json.Unmarshal([]byte(raw), &saved), "the records can be read")
			require.Contains(t, saved.Runs, id, "the snapshot carries the run's record")
			got := saved.Runs[id]
			assert.Equal(t, tc.want, got.Message, "the message the snapshot carries for the run")
			assert.Equal(t, tc.ended != "", got.Ended, "whether the run ended")
			assert.Equal(t, tc.ended, got.Terminal, "the terminal the run ended at")
			assert.Equal(t, tc.vars, got.Vars, "the variables of the run")
			if tc.ended != "" && tc.message != "" {
				assert.NotContains(t, raw, tc.message, "no part of the ended run's message is in the snapshot")
			}

			inMemory, ok := m.PlaceOf(ctx, id)
			require.True(t, ok, "the record is still in memory")
			assert.Equal(t, tc.message, inMemory.Message, "the record in memory keeps its message")

			restored := newMemRecords()
			took, err := restored.resumeWalk(walk, raw)
			require.NoError(t, err, "the snapshot is read back")
			require.True(t, took, "the snapshot is restored")
			back, ok := restored.PlaceOf(ctx, id)
			require.True(t, ok, "the restored walk has the run's record")
			assert.Equal(t, tc.want, back.Message, "the message of the restored record")
			assert.Equal(t, tc.ended != "", back.Ended, "whether the restored record says the run ended")
			assert.Equal(t, tc.ended, back.Terminal, "the terminal of the restored record")
			assert.Equal(t, tc.vars, back.Vars, "the variables of the restored record")
		})
	}
}

// A resume from a checkpoint whose ended children carry no message does what
// a resume did before: (a) a child that ended is not run again and its
// outcome stands; (b) a child that is still stopped is taken up where it
// stopped, with its own words; (c) a DONE child that a route with enter sends
// back in is taken up at the step the route names, with what it had worked
// out. Each resume runs on a new orchestrator, as a new process does.
func TestAResumeFromACheckpointWithoutEndedMessagesBehavesAsBefore(t *testing.T) {
	t.Parallel()

	t.Run("ended children stand and the stopped child is taken up", func(t *testing.T) {
		t.Parallel()
		tools := newEndedTools(4096, 256, "gamma")
		ckpt := parkAlpha(t, recordOrchestrator(t, tools))
		require.Equal(t, 3, tools.count("prep"), "precondition: each child ran PREP once")
		require.Equal(t, 2, tools.count("check"), "precondition: alpha and beta ran to their terminal")

		result, err := recordOrchestrator(t, tools).ResumeWorkflow(context.Background(), parkPeerPattern(), ckpt, approve())
		require.NoError(t, err, "the resumed run reaches its terminal")
		assert.Equal(t, "DONE", result.GetMetadata()["terminal_state"], "the run ends at DONE")

		// (a) The children that ended.
		assert.Equal(t, 3, tools.count("prep"), "no child runs again from PREP")
		for _, item := range []string{"alpha", "beta"} {
			id := childID("fan", "FAN", item)
			assert.Len(t, tools.heard("review", id), 1, "%s, which ended, does not run REVIEW again", item)
			assert.Len(t, tools.heard("check", id), 1, "%s, which ended, does not run CHECK again", item)
		}
		// (b) The child that was still stopped.
		gamma := childID("fan", "FAN", "gamma")
		assert.Equal(t, []string{"prepared " + gamma, "prepared " + gamma}, tools.heard("review", gamma),
			"gamma is taken up at REVIEW with the words it stopped with")
		assert.Len(t, tools.heard("check", gamma), 1, "gamma goes on to CHECK once")
		// What the state that ran the children hands on: how each ended.
		var fan *loomv1.AgentResult
		for _, r := range result.GetAgentResults() {
			if r.GetAgentId() == "FAN" {
				fan = r
			}
		}
		require.NotNil(t, fan, "the run's results have the state that ran the children")
		assert.Equal(t, "alpha=CLEAR\nbeta=CLEAR\ngamma=CLEAR", fan.GetOutput(),
			"the state hands on the outcome of every child, the ended ones included")
	})

	t.Run("a DONE child sent back in by a route with enter", func(t *testing.T) {
		t.Parallel()
		model := &answers{}
		model.say = rejectsOnce(model)
		ckpt := parkAtAccept(t, "sent-back-resumed", model)
		require.Len(t, model.told("CODE"), 1, "precondition: the task a was coded once")
		require.Len(t, model.told("JUDGE"), 2, "precondition: the suites of a were judged once each")

		// Every visit of ACCEPT parks at its gate: approve each park until
		// the run ends. Three parks are left: a again, then b.
		var err error
		for range 4 {
			_, err = orchestratorWith(t, model).ResumeWorkflow(context.Background(), gatedDelivering("sent-back-resumed"), ckpt, approve())
			var parked *WorkflowSuspended
			if !errors.As(err, &parked) {
				break
			}
			require.Equal(t, []string{"ACCEPT"}, parked.Checkpoint.GetStatePath(), "the run parks only at the gate on ACCEPT")
			ckpt = parked.Checkpoint
		}
		require.NoError(t, err, "the resumed run reaches its terminal")

		// (c) As in TestADeliveredChildSentBackIsTakenUpAtTheStepTheRouteNames.
		assert.Len(t, model.told("CODE"), 2, "a is not coded again: it is taken up at the step the route names")
		var readers []string
		for _, told := range model.told("JUDGE") {
			if at := strings.Index(told, "judge suite "); at >= 0 && strings.Contains(told, "THE-FINDING") {
				readers = append(readers, told[at:at+16])
			}
		}
		assert.Equal(t, []string{"judge suite e2e\n"}, readers, "the finding is read by the judge of the last suite alone")
		assert.Len(t, model.told("JUDGE"), 5, "a: unit, e2e, e2e again; b: unit, e2e")
	})
}

// The bound (MaxRecordsBytes) counts an ended child's record without its
// message, and a child that has not ended with its message. Ended children
// whose messages alone pass the bound park; before, that park was refused
// with ErrRecordsTooLarge. Variables count for every child, ended or not.
func TestTheRecordsBoundCountsNoMessageOfAnEndedChild(t *testing.T) {
	t.Parallel()
	const over = MaxRecordsBytes/2 + 1 // two of them pass the bound
	for _, tc := range []struct {
		name  string
		tools func() *endedTools
		fits  bool
	}{
		{name: "the messages of two ended children pass the bound", fits: true,
			tools: func() *endedTools { return newEndedTools(over, 16, "gamma") }},
		{name: "the variables of two ended children pass the bound",
			tools: func() *endedTools { return newEndedTools(16, over, "gamma") }},
		{name: "the message of the stopped child passes the bound",
			tools: func() *endedTools {
				tools := newEndedTools(16, 16, "gamma")
				tools.stopWords = MaxRecordsBytes + 1
				return tools
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tools := tc.tools()
			_, err := recordOrchestrator(t, tools).ExecutePattern(context.Background(), parkPeerPattern())
			require.Equal(t, 2, tools.count("check"), "precondition: alpha and beta ran to their terminal")
			var parked *WorkflowSuspended
			if tc.fits {
				require.ErrorAs(t, err, &parked, "the walk parks: the messages of its ended children are not counted")
				raw := parked.Checkpoint.GetVars()[recordsVar]
				assert.Less(t, len(raw), 4096, "the records carry the three children without the two messages")
				return
			}
			require.ErrorIs(t, err, ErrRecordsTooLarge, "the walk is refused a checkpoint")
			assert.False(t, errors.As(err, &parked), "no checkpoint is handed back")
		})
	}
}
