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
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
)

// The state machine fixtures and what each one must contain.
//
// testdata/machines/*.yaml and testdata/walks/ are written by hand for this
// repository (see testdata/README.md). The tables below are a second,
// independent statement of the same machines. loopyaml_test.go compares the
// loaded YAML to them, loopreplay_test.go walks the YAML with the written
// walks, and devlead_fidelity_test.go walks one of them with scripted agents.
// A fixture and its table are changed together, by hand.

// wantEdge is one routed (state, signal) pair of a fixture.
type wantEdge struct {
	// target is the next state. Empty when via computes it.
	target string
	// via is the tool that computes the destination.
	via string
	// hook is the tool the edge calls on the way out.
	hook string
	// enter is where the child of the target state takes up.
	enter      string
	dismiss    []string
	checkpoint bool
}

// wantDelegate is the body of a state that runs a child machine.
type wantDelegate struct {
	// named is the child's name; empty when the child is written into the state.
	named string
	// inlineEntry and inlineStates describe a child written into the state.
	inlineEntry  string
	inlineStates []string
	itemsKey     string
	dirTemplate  string
	step         bool
	maxParallel  int32
	minBudgetUSD float64
	vars         map[string]string
}

// wantBody is the body of one non-terminal state of a fixture.
type wantBody struct {
	// agent, tool or delegate: exactly one is set.
	agent        string
	instructions string
	suffix       string
	forkOf       string
	tool         string
	params       map[string]string
	// args are a tool's typed arguments, as the loader holds them: a number
	// is a float64 and a binding is its mapping. outputVar is the run
	// variable that keeps the tool's output.
	args      map[string]interface{}
	outputVar string
	// status says the tool state routes on its status (route_on: status).
	status   bool
	delegate *wantDelegate
	vocab    []string
	gate     *loomv1.HITLGate
}

// wantMachine is the whole expected content of one fixture.
type wantMachine struct {
	entry          string
	maxTransitions int32
	maxCostUSD     float64
	logicSeat      string
	loopback       []string
	bubble         []string
	signalFields   map[string][]string
	terminals      []string
	bodies         map[string]wantBody
	routes         map[[2]string]wantEdge
	// unrouted lists signals a state may answer with that no edge routes. A
	// walk that meets one stops; routing one would take a decision from the
	// caller.
	unrouted [][2]string
}

// machineFixtures is the table of every file in testdata/machines.
var machineFixtures = map[string]wantMachine{
	"review": {
		entry:        "DRAFT",
		loopback:     []string{"REVIEW", "REVISE"},
		signalFields: map[string][]string{"blocked": {"reason"}},
		terminals:    []string{"DONE", "STOPPED"},
		bodies: map[string]wantBody{
			"DRAFT":   {agent: "author", instructions: "write-draft", vocab: []string{"drafted", "blocked"}},
			"REVIEW":  {agent: "reviewer", instructions: "review-draft", vocab: []string{"approved", "changes", "blocked"}},
			"REVISE":  {agent: "author", instructions: "revise-draft", vocab: []string{"revised", "withdrawn"}},
			"PUBLISH": {tool: "publish", vocab: []string{"published", "failed"}},
		},
		routes: map[[2]string]wantEdge{
			{"DRAFT", "drafted"}:     {target: "REVIEW"},
			{"REVIEW", "approved"}:   {target: "PUBLISH", hook: "record-approval"},
			{"REVIEW", "changes"}:    {target: "REVISE"},
			{"REVISE", "revised"}:    {target: "REVIEW"},
			{"REVISE", "withdrawn"}:  {target: "STOPPED"},
			{"PUBLISH", "published"}: {target: "DONE", dismiss: []string{"*"}, checkpoint: true},
			{"PUBLISH", "failed"}:    {target: "REVISE"},
		},
		unrouted: [][2]string{{"DRAFT", "blocked"}, {"REVIEW", "blocked"}},
	},

	"batch": {
		entry:     "LIST",
		loopback:  []string{"WORK", "CHECK", "REWORK"},
		bubble:    []string{"unclear", "out-of-scope"},
		terminals: []string{"DONE"},
		bodies: map[string]wantBody{
			"LIST":      {tool: "list-items", vocab: []string{"listed", "empty"}},
			"WORK":      {agent: "worker", instructions: "do-item", suffix: "{item}", vocab: []string{"finished", "unclear"}},
			"CHECK":     {agent: "checker", instructions: "check-item", vocab: []string{"accepted", "rejected", "out-of-scope"}},
			"REWORK":    {agent: "worker", instructions: "fix-item", suffix: "{item}", vocab: []string{"finished"}},
			"SUMMARIZE": {tool: "summarize", vocab: []string{"summarized"}},
		},
		routes: map[[2]string]wantEdge{
			{"LIST", "listed"}:          {target: "WORK", hook: "item=first"},
			{"LIST", "empty"}:           {target: "DONE"},
			{"WORK", "finished"}:        {target: "CHECK"},
			{"CHECK", "accepted"}:       {via: "next-item", hook: "item=commit", dismiss: []string{"worker"}},
			{"CHECK", "rejected"}:       {target: "REWORK"},
			{"REWORK", "finished"}:      {target: "CHECK"},
			{"SUMMARIZE", "summarized"}: {target: "DONE", dismiss: []string{"*"}, checkpoint: true},
		},
		unrouted: [][2]string{{"WORK", "unclear"}, {"CHECK", "out-of-scope"}},
	},

	"release": {
		entry:      "PLAN",
		maxCostUSD: 25.0,
		terminals:  []string{"DONE", "ABANDONED"},
		bodies: map[string]wantBody{
			"PLAN":        {agent: "lead", instructions: "write-plan"},
			"PLAN_REVIEW": {agent: "plan_reviewer", instructions: "review-plan"},
			"ANNOUNCE":    {tool: "announce"},
			"BUILD":       {delegate: &wantDelegate{inlineEntry: "COMPILE", inlineStates: []string{"COMPILE", "BUILT"}}},
			"ACCEPT":      {agent: "lead", instructions: "accept-unit"},
			"RECOVER":     {agent: "lead", instructions: "recover-unit"},
			"INSPECT":     {tool: "inspect"},
			"DOCUMENT":    {agent: "writer", instructions: "write-notes"},
			"PROOFREAD":   {agent: "editor", instructions: "proofread-notes"},
			"SIGN_OFF":    {delegate: &wantDelegate{inlineEntry: "AUDIT", inlineStates: []string{"AUDIT", "PASSED"}}},
		},
		routes: map[[2]string]wantEdge{
			{"PLAN", "planned"}:        {target: "PLAN_REVIEW"},
			{"PLAN_REVIEW", "changes"}: {target: "PLAN"},
			{"PLAN_REVIEW", "agreed"}:  {target: "ANNOUNCE"},
			{"ANNOUNCE", "announced"}:  {target: "BUILD", hook: "unit=first"},
			{"BUILD", "built"}:         {target: "ACCEPT", checkpoint: true},
			{"BUILD", "skipped"}:       {via: "next-unit"},
			{"BUILD", "failed"}:        {target: "RECOVER"},
			{"ACCEPT", "accepted"}:     {via: "next-unit"},
			{"ACCEPT", "rework"}:       {target: "BUILD", hook: "unit=again"},
			{"ACCEPT", "replan"}:       {target: "PLAN"},
			{"RECOVER", "resolved"}:    {target: "BUILD"},
			{"RECOVER", "replan"}:      {target: "PLAN"},
			{"INSPECT", "inspected"}:   {target: "DOCUMENT"},
			{"DOCUMENT", "written"}:    {target: "PROOFREAD"},
			{"PROOFREAD", "changes"}:   {target: "DOCUMENT"},
			{"PROOFREAD", "clean"}:     {target: "SIGN_OFF", hook: "notes=commit"},
			{"SIGN_OFF", "passed"}:     {target: "DONE", dismiss: []string{"*"}, checkpoint: true},
			{"SIGN_OFF", "reopened"}:   {target: "BUILD", hook: "unit=first"},
		},
		// The states of this machine declare no vocabulary, so these are the
		// signals the walks and the scripted run use that nothing routes.
		unrouted: [][2]string{{"BUILD", "needs-person"}, {"ACCEPT", "needs-person"}, {"SIGN_OFF", "needs-person"}},
	},

	"lookup": {
		entry:     "FIND",
		terminals: []string{"DONE", "FAILED"},
		bodies: map[string]wantBody{
			"FIND": {tool: "find-customer"},
			"LOOKUP": {tool: "query-orders", outputVar: "orders", status: true, args: map[string]interface{}{
				"sql":    "select id, total from orders where customer_id = ? and region = ?",
				"params": []interface{}{map[string]interface{}{"$var": "customer_id", "$as": "number"}, map[string]interface{}{"$var": "region"}},
				"limit":  50.0,
			}},
			"REVIEW": {tool: "review-orders", args: map[string]interface{}{
				"orders":   map[string]interface{}{"$var": "orders"},
				"customer": map[string]interface{}{"$var": "customer_id", "$as": "number"},
			}},
			"REPORT": {tool: "report-failure", params: map[string]string{"reason": "{loom_message}"}},
		},
		routes: map[[2]string]wantEdge{
			{"FIND", "found"}:      {target: "LOOKUP"},
			{"LOOKUP", "ok"}:       {target: "REVIEW"},
			{"LOOKUP", "error"}:    {target: "REPORT"},
			{"REVIEW", "reviewed"}: {target: "DONE"},
			{"REPORT", "reported"}: {target: "FAILED"},
		},
		// REVIEW routes on its signal, so a word its route does not name
		// stops the walk. LOOKUP routes on its status, and stops on no word.
		unrouted: [][2]string{{"REVIEW", "needs-person"}},
	},

	"fanout": {
		entry:          "SPLIT",
		maxTransitions: 40,
		logicSeat:      "COORDINATE",
		terminals:      []string{"DONE", "DROPPED"},
		bodies: map[string]wantBody{
			"SPLIT": {tool: "split", params: map[string]string{"size": "3", "into": "{loom_dir}/parts"}},
			"PARTS": {delegate: &wantDelegate{
				named:        "part",
				itemsKey:     "parts",
				dirTemplate:  "parts/{item}",
				step:         true,
				maxParallel:  2,
				minBudgetUSD: 0.5,
				vars:         map[string]string{"mode": "strict"},
			}},
			"MERGE": {
				agent: "merger", instructions: "merge-parts", forkOf: "coordinator",
				gate: &loomv1.HITLGate{
					PromptTemplate:      "Merge these parts?",
					RequestType:         "approval",
					TimeoutSeconds:      60,
					MaxRevisions:        2,
					OnTimeout:           loomv1.GateTimeoutAction_GATE_TIMEOUT_ACTION_REJECT,
					ReviseTargetStageId: "SPLIT",
				},
			},
			"COORDINATE": {agent: "coordinator", instructions: "coordinate"},
		},
		routes: map[[2]string]wantEdge{
			{"SPLIT", "split"}:        {target: "PARTS"},
			{"PARTS", "done"}:         {target: "MERGE"},
			{"PARTS", "stopped"}:      {target: "PARTS", enter: "CHECK"},
			{"MERGE", "merged"}:       {target: "DONE"},
			{"COORDINATE", "abandon"}: {target: "DROPPED"},
		},
	},
}

// walkedFixtures are the machines testdata/walks has walks for. fanout is
// loader coverage only: walking it needs a named child and a person at a gate.
// lookup has no written walk: a walk answers each tool with a signal word, and
// lookup's tool returns rows or fails. lookup_fixture_test.go walks it.
var walkedFixtures = []string{"batch", "release", "review"}

// loadMachineFixture loads testdata/machines/<name>.yaml through the same
// loader a caller uses, and returns the state machine in it.
func loadMachineFixture(t *testing.T, name string) *loomv1.StateMachinePattern {
	t.Helper()
	pattern, err := LoadWorkflowFromYAML(filepath.Join("testdata", "machines", name+".yaml"))
	require.NoError(t, err, "fixture %s must load", name)
	sm := pattern.GetStateMachine()
	require.NotNil(t, sm, "fixture %s must be a state machine", name)
	return sm
}
