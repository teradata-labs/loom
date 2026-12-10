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
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"
	"google.golang.org/protobuf/proto"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/observability"
	"github.com/teradata-labs/loom/pkg/shuttle"
	llmtypes "github.com/teradata-labs/loom/pkg/types"
)

// meeting holds its first `want` callers until all of them have arrived. The
// tests of this file use it to have that many children of one delegate state
// inside their step at the same moment, so that each of them parks: without
// it, a fast child could park before the engine starts the next one, and the
// engine then does not start it. A caller after the first `want` is not held.
type meeting struct {
	mu      sync.Mutex
	want    int
	arrived int
	all     chan struct{}
}

func newMeeting(want int) *meeting {
	return &meeting{want: want, all: make(chan struct{})}
}

// arrive counts the caller and holds it while fewer than `want` have
// arrived. It gives up after ten seconds, or when ctx is done, so a test that
// never fills the meeting fails on its assertions and does not hang.
func (m *meeting) arrive(ctx context.Context) {
	m.mu.Lock()
	m.arrived++
	held := m.arrived <= m.want
	if m.arrived == m.want {
		close(m.all)
	}
	m.mu.Unlock()
	if !held {
		return
	}
	select {
	case <-m.all:
	case <-ctx.Done():
	case <-time.After(10 * time.Second):
	}
}

// forkTools is the ToolExecutor of a fork: `list` names the items, and
// `check` is each child's work. It counts the calls of `check` for each item,
// which is the side effect the tests hold to once.
type forkTools struct {
	mu    sync.Mutex
	meet  *meeting
	items string
	calls map[string]int
	// reply is what the call number `call` (from 1) of `check` returns for item.
	reply func(item string, call int) *shuttle.Result
}

func (f *forkTools) Execute(ctx context.Context, name string, params map[string]interface{}) (*shuttle.Result, error) {
	switch name {
	case "list":
		return &shuttle.Result{Success: true, Data: fmt.Sprintf(`{"signal": "listed", "items": %q}`, f.items)}, nil
	case "check":
		item, _ := params["item"].(string)
		f.meet.arrive(ctx)
		f.mu.Lock()
		f.calls[item]++
		call := f.calls[item]
		f.mu.Unlock()
		return f.reply(item, call), nil
	}
	return &shuttle.Result{Success: true, Data: ""}, nil
}

// called is how many times `check` ran for each item.
func (f *forkTools) called() map[string]int {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make(map[string]int, len(f.calls))
	for k, v := range f.calls {
		out[k] = v
	}
	return out
}

// checkSaid is a successful result of `check` that ends with word.
func checkSaid(item string, call int, word string) *shuttle.Result {
	return &shuttle.Result{Success: true, Data: fmt.Sprintf("%s call %d\n%s", item, call, word)}
}

// checkState is a child's CHECK: the tool `check`, told its item.
func checkState(gate *loomv1.HITLGate, route map[string]*loomv1.Transition) *loomv1.WorkflowState {
	return &loomv1.WorkflowState{
		Body:     &loomv1.WorkflowState_Tool{Tool: &loomv1.ToolState{Tool: "check", Params: map[string]string{"item": "{item}"}}},
		HitlGate: gate,
		Route:    route,
	}
}

// forkOver is a machine whose LIST names the items and whose FORK runs child
// once for each, atOnce at a time.
func forkOver(id string, child *loomv1.WorkflowPattern, atOnce int32) *loomv1.WorkflowPattern {
	p := wrap(&loomv1.StateMachinePattern{EntryState: "LIST", States: map[string]*loomv1.WorkflowState{
		"LIST": {Body: &loomv1.WorkflowState_Tool{Tool: &loomv1.ToolState{Tool: "list"}},
			Route: map[string]*loomv1.Transition{"listed": to("FORK")}},
		"FORK": {Body: &loomv1.WorkflowState_Delegate{Delegate: &loomv1.DelegateState{Workflow: child, ItemsKey: "items", MaxParallel: atOnce}},
			Route: map[string]*loomv1.Transition{"fanned": to("DONE"), "done": to("DONE")}},
		"DONE": {Terminal: true},
	}})
	p.WorkflowId = id
	return p
}

// cold is ckpt as another process reads it: written and read again.
func cold(t *testing.T, ckpt *loomv1.WorkflowCheckpoint) *loomv1.WorkflowCheckpoint {
	t.Helper()
	body, err := proto.Marshal(ckpt)
	require.NoError(t, err, "write the checkpoint")
	out := &loomv1.WorkflowCheckpoint{}
	require.NoError(t, proto.Unmarshal(body, out), "read the checkpoint")
	return out
}

// shownAt is what the park of ckpt puts to a person: the child it is about
// (the item of the first child run below the top run, or the item the top
// run's own stop names), the path of states, the reason, and the text.
func shownAt(t *testing.T, top string, ckpt *loomv1.WorkflowCheckpoint) (item, where string, reason loomv1.SuspendReason, text string) {
	t.Helper()
	park := ParkOf(ckpt)
	at := park.At
	if inner := ckpt.GetNestedCheckpoint(); inner != nil {
		item = strings.TrimPrefix(inner.GetWorkflowId(), top+"-FORK-")
	} else {
		_, words := stopOf(ckpt)
		item, _, _ = strings.Cut(words, "=")
	}
	text = at.GetPendingGate().GetStageOutput() + "\n" + at.GetError()
	if results := at.GetAllResults(); len(results) > 0 {
		text += "\n" + results[len(results)-1].GetOutput()
	}
	return item, park.Where(), park.Reason(), text
}

// Two children of one delegate state run at the same time and both stop for
// a person. Each stop is put to a person, in the order of the list, and a
// child is run again only by the decision on its own stop: the stop of the
// second child is shown as it was when it stopped, and its step does not run
// while the first child's stop is answered. Every resume is made by another
// orchestrator from the checkpoint as a file holds it, as `looms workflow
// resume` does.
func TestParallelChildrenThatBothStopAreEachHeardAndNoneRunsAgainForASibling(t *testing.T) {
	t.Parallel()
	gate := func() *loomv1.HITLGate { return &loomv1.HITLGate{PromptTemplate: "Approve this check? {{output}}"} }
	checked := map[string]*loomv1.Transition{"checked": to("DONE")}
	leaf := func(st *loomv1.WorkflowState) *loomv1.WorkflowPattern {
		return wrap(&loomv1.StateMachinePattern{EntryState: "CHECK", States: map[string]*loomv1.WorkflowState{
			"CHECK": st, "DONE": {Terminal: true}}})
	}
	tests := []struct {
		name string
		// child is the workflow FORK runs for each item.
		child func() *loomv1.WorkflowPattern
		// reply is what `check` returns.
		reply func(item string, call int) *shuttle.Result
		// where and reason are the park of each child, as a person reads it.
		where  string
		reason loomv1.SuspendReason
		// callsWhenAnswered is how many times `check` has run for a child
		// once its own stop was approved: 1 when the approval goes on from
		// the answer, 2 when the approval runs the step again.
		callsWhenAnswered int
	}{
		{
			name:  "a gate after a tool with a side effect",
			child: func() *loomv1.WorkflowPattern { return leaf(checkState(gate(), checked)) },
			reply: func(item string, call int) *shuttle.Result { return checkSaid(item, call, "checked") },
			where: "FORK › CHECK", reason: loomv1.SuspendReason_SUSPEND_REASON_GATE, callsWhenAnswered: 1,
		},
		{
			name:  "a step that could not run",
			child: func() *loomv1.WorkflowPattern { return leaf(checkState(nil, checked)) },
			reply: func(item string, call int) *shuttle.Result {
				if call == 1 {
					return &shuttle.Result{Success: false, Error: &shuttle.Error{Code: "LEDGER", Message: fmt.Sprintf("no ledger for %s call %d", item, call)}}
				}
				return checkSaid(item, call, "checked")
			},
			where: "FORK › CHECK", reason: loomv1.SuspendReason_SUSPEND_REASON_ERROR, callsWhenAnswered: 2,
		},
		{
			name: "the transition bound",
			child: func() *loomv1.WorkflowPattern {
				p := leaf(checkState(nil, map[string]*loomv1.Transition{"again": to("CHECK"), "checked": to("DONE")}))
				p.GetStateMachine().MaxTransitions = 1
				p.GetStateMachine().LoopbackStates = []string{"CHECK"}
				return p
			},
			reply: func(item string, call int) *shuttle.Result {
				if call == 1 {
					return checkSaid(item, call, "again")
				}
				return checkSaid(item, call, "checked")
			},
			where: "FORK › CHECK", reason: loomv1.SuspendReason_SUSPEND_REASON_MAX_TRANSITIONS, callsWhenAnswered: 2,
		},
		{
			name: "a gate in a child of the child",
			child: func() *loomv1.WorkflowPattern {
				return wrap(&loomv1.StateMachinePattern{EntryState: "INNER", States: map[string]*loomv1.WorkflowState{
					"INNER": {Body: delegateTo(leaf(checkState(gate(), checked))), Route: map[string]*loomv1.Transition{"done": to("DONE")}},
					"DONE":  {Terminal: true}}})
			},
			reply: func(item string, call int) *shuttle.Result { return checkSaid(item, call, "checked") },
			where: "FORK › INNER › CHECK", reason: loomv1.SuspendReason_SUSPEND_REASON_GATE, callsWhenAnswered: 1,
		},
		{
			name:  "a word the child does not route",
			child: func() *loomv1.WorkflowPattern { return leaf(checkState(nil, checked)) },
			reply: func(item string, call int) *shuttle.Result {
				if call == 1 {
					return checkSaid(item, call, "stuck")
				}
				return checkSaid(item, call, "checked")
			},
			// The stop of such a child is the word of FORK itself, which
			// this machine does not route: the top run stops at FORK.
			where: "FORK", reason: loomv1.SuspendReason_SUSPEND_REASON_UNROUTABLE, callsWhenAnswered: 2,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			const id = "siblings"
			tools := &forkTools{meet: newMeeting(2), items: "a,b", calls: map[string]int{}, reply: tt.reply}
			host := func() *Orchestrator {
				return NewOrchestrator(Config{PatternPolicy: PatternPolicy{Operator: true}, Logger: zaptest.NewLogger(t),
					Tracer: observability.NewNoOpTracer(), ToolExecutor: tools})
			}
			spec := func() *loomv1.WorkflowPattern { return forkOver(id, tt.child(), 2) }

			_, err := host().ExecutePattern(ctx, spec())
			var first *WorkflowSuspended
			require.ErrorAs(t, err, &first, "the run must park: both children stopped")
			require.Equal(t, map[string]int{"a": 1, "b": 1}, tools.called(), "both children ran their step before the park")
			item, where, reason, text := shownAt(t, id, first.Checkpoint)
			assert.Equal(t, "a", item, "the first park is of the first child of the list")
			assert.Equal(t, tt.where, where, "where the first park is")
			assert.Equal(t, tt.reason, reason, "why the first park is")
			assert.Contains(t, text, "a call 1", "the first park shows what the first child's step said")

			_, err = host().ResumeWorkflow(ctx, spec(), cold(t, first.Checkpoint), approve())
			var second *WorkflowSuspended
			require.ErrorAs(t, err, &second, "the stop of the second child must be put to a person: the run parks again")
			assert.Equal(t, 1, tools.called()["b"],
				"the step of the second child ran again, and nobody had decided on its stop: the decision was on its sibling's")
			assert.Equal(t, tt.callsWhenAnswered, tools.called()["a"], "the first child, whose stop was approved")
			item, where, reason, text = shownAt(t, id, second.Checkpoint)
			assert.Equal(t, "b", item, "the second park is of the second child")
			assert.Equal(t, tt.where, where, "where the second park is")
			assert.Equal(t, tt.reason, reason, "why the second park is")
			assert.Contains(t, text, "b call 1", "the second park shows what the second child's step said when it stopped")

			result, err := host().ResumeWorkflow(ctx, spec(), cold(t, second.Checkpoint), approve())
			require.NoError(t, err, "both stops are answered: the run ends")
			assert.Equal(t, "DONE", result.GetMetadata()["terminal_state"], "the run ends at DONE")
			assert.Equal(t, map[string]int{"a": tt.callsWhenAnswered, "b": tt.callsWhenAnswered}, tools.called(),
				"each child's step ran once, and once more only where the approval of its own stop runs it again")
		})
	}
}

// A REVISE of the first child's gate runs that child's step again, by the
// person's decision, and the child parks at its gate again. Its sibling
// stays as it stopped through both resumes and is heard after it.
func TestARevisedChildIsHeardAgainBeforeItsParkedSibling(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const id = "revised"
	tools := &forkTools{meet: newMeeting(2), items: "a,b", calls: map[string]int{},
		reply: func(item string, call int) *shuttle.Result { return checkSaid(item, call, "checked") }}
	orch := NewOrchestrator(Config{PatternPolicy: PatternPolicy{Operator: true}, Logger: zaptest.NewLogger(t),
		Tracer: observability.NewNoOpTracer(), ToolExecutor: tools})
	spec := func() *loomv1.WorkflowPattern {
		return forkOver(id, wrap(&loomv1.StateMachinePattern{EntryState: "CHECK", States: map[string]*loomv1.WorkflowState{
			"CHECK": checkState(&loomv1.HITLGate{PromptTemplate: "Approve? {{output}}"}, map[string]*loomv1.Transition{"checked": to("DONE")}),
			"DONE":  {Terminal: true}}}), 2)
	}

	_, err := orch.ExecutePattern(ctx, spec())
	var first *WorkflowSuspended
	require.ErrorAs(t, err, &first, "the run must park")

	_, err = orch.ResumeWorkflow(ctx, spec(), first.Checkpoint,
		&loomv1.GateDecision{Action: loomv1.GateAction_GATE_ACTION_REVISE, Feedback: "check it against the ledger"})
	var again *WorkflowSuspended
	require.ErrorAs(t, err, &again, "the revised child parks at its gate again")
	item, _, _, text := shownAt(t, id, again.Checkpoint)
	assert.Equal(t, "a", item, "the revised child is heard again before its sibling")
	assert.Contains(t, text, "a call 2", "the park shows the revised answer")
	assert.Equal(t, map[string]int{"a": 2, "b": 1}, tools.called(), "the revision ran the first child's step, and not its sibling's")

	_, err = orch.ResumeWorkflow(ctx, spec(), again.Checkpoint, approve())
	var second *WorkflowSuspended
	require.ErrorAs(t, err, &second, "the sibling's gate is put to a person")
	item, _, _, text = shownAt(t, id, second.Checkpoint)
	assert.Equal(t, "b", item, "the sibling is heard next")
	assert.Contains(t, text, "b call 1", "the sibling's park shows the answer it stopped with")

	_, err = orch.ResumeWorkflow(ctx, spec(), second.Checkpoint, approve())
	require.NoError(t, err, "the run ends")
	assert.Equal(t, map[string]int{"a": 2, "b": 1}, tools.called(), "no step ran that a person did not ask for")
}

// With three items and two children at a time, the third child does not
// start while a child before it in the list waits for a person, and it is
// started once they are answered. No child's step runs twice.
func TestAChildAfterAParkedSiblingWaitsForIt(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const id = "three"
	tools := &forkTools{meet: newMeeting(2), items: "a,b,c", calls: map[string]int{},
		reply: func(item string, call int) *shuttle.Result { return checkSaid(item, call, "checked") }}
	orch := NewOrchestrator(Config{PatternPolicy: PatternPolicy{Operator: true}, Logger: zaptest.NewLogger(t),
		Tracer: observability.NewNoOpTracer(), ToolExecutor: tools})
	spec := func() *loomv1.WorkflowPattern {
		return forkOver(id, wrap(&loomv1.StateMachinePattern{EntryState: "CHECK", States: map[string]*loomv1.WorkflowState{
			"CHECK": checkState(&loomv1.HITLGate{PromptTemplate: "Approve? {{output}}"}, map[string]*loomv1.Transition{"checked": to("DONE")}),
			"DONE":  {Terminal: true}}}), 2)
	}

	ckpt := (*loomv1.WorkflowCheckpoint)(nil)
	_, err := orch.ExecutePattern(ctx, spec())
	for _, want := range []struct {
		item  string
		calls map[string]int
	}{
		{"a", map[string]int{"a": 1, "b": 1}},
		{"b", map[string]int{"a": 1, "b": 1}},
		{"c", map[string]int{"a": 1, "b": 1, "c": 1}},
	} {
		var parked *WorkflowSuspended
		require.ErrorAs(t, err, &parked, "the gate of %s must be put to a person", want.item)
		ckpt = parked.Checkpoint
		item, _, _, text := shownAt(t, id, ckpt)
		assert.Equal(t, want.item, item, "the parks come in the order of the list")
		assert.Contains(t, text, want.item+" call 1", "the park shows the child's first answer")
		assert.Equal(t, want.calls, tools.called(), "the steps that have run when %s is heard", want.item)
		_, err = orch.ResumeWorkflow(ctx, spec(), ckpt, approve())
	}
	require.NoError(t, err, "the three gates are answered: the run ends")
	assert.Equal(t, map[string]int{"a": 1, "b": 1, "c": 1}, tools.called(), "each child's step ran once")
}

// meetingModel is an answers model whose CHECK turns arrive at a meeting
// before they answer, so that two children are inside CHECK together.
type meetingModel struct {
	*answers
	meet *meeting
}

func (m *meetingModel) Chat(ctx context.Context, msgs []llmtypes.Message, tools []shuttle.Tool) (*llmtypes.LLMResponse, error) {
	if found := atStep.FindStringSubmatch(msgs[len(msgs)-1].Content); found != nil && found[1] == "CHECK" {
		m.meet.arrive(ctx)
	}
	return m.answers.Chat(ctx, msgs, tools)
}

// The same holds for an agent step: a model's answer that a person was never
// shown is not replaced by a second answer. Two children run CHECK at the
// same time and both stop, at a gate or on their cost ceiling. The second
// park shows the answer the second child gave before the first park, and the
// model is called once for each child.
func TestParallelAgentStepsThatBothStopAreAnsweredOnceEach(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		gate   *loomv1.HITLGate
		cap    float64
		reason loomv1.SuspendReason
	}{
		{name: "a gate", gate: &loomv1.HITLGate{PromptTemplate: "Approve the check? {{output}}"},
			reason: loomv1.SuspendReason_SUSPEND_REASON_GATE},
		// One turn costs turnCost, which is above the child's ceiling.
		{name: "the cost ceiling", cap: turnCost / 2, reason: loomv1.SuspendReason_SUSPEND_REASON_COST_CAP},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			const id = "agents"
			turns := map[string]int{}
			model := &meetingModel{meet: newMeeting(2), answers: &answers{}}
			model.say = func(step string, _ int, told string) string {
				if step == "PLAN" {
					return "two of them\n" + `{"signal":"planned","items":"a,b"}`
				}
				item := "b"
				if strings.Contains(told, "the order for a") {
					item = "a"
				}
				turns[item]++ // say is called with the model's lock held
				return fmt.Sprintf("answer %d for %s\n", turns[item], item) + `{"signal":"checked"}`
			}
			store := machineStore(t)
			host := func() *Orchestrator {
				orch := NewOrchestrator(Config{PatternPolicy: PatternPolicy{Operator: true}, Logger: zaptest.NewLogger(t), Tracer: observability.NewNoOpTracer()})
				orch.RegisterAgent("worker", machineAgent(t, "worker", store, model))
				return orch
			}
			spec := func() *loomv1.WorkflowPattern {
				child := wrap(&loomv1.StateMachinePattern{EntryState: "CHECK", MaxCostUsd: tt.cap, States: map[string]*loomv1.WorkflowState{
					"CHECK": {Body: &loomv1.WorkflowState_Agent{Agent: &loomv1.AgentState{AgentId: "worker", Instructions: "check the order for {item}"}},
						Vocab: []string{"checked"}, HitlGate: tt.gate, Route: map[string]*loomv1.Transition{"checked": to("DONE")}},
					"DONE": {Terminal: true}}})
				sm := overEach(child)
				sm.States["EACH"].GetDelegate().MaxParallel = 2
				p := wrap(sm)
				p.WorkflowId = id
				return p
			}
			heard := func(ckpt *loomv1.WorkflowCheckpoint) (string, loomv1.SuspendReason, string) {
				park := ParkOf(ckpt)
				results := park.At.GetAllResults()
				require.NotEmpty(t, results, "the parked child's checkpoint holds the answer of its step")
				return strings.TrimPrefix(ckpt.GetNestedCheckpoint().GetWorkflowId(), id+"-EACH-"), park.Reason(), results[len(results)-1].GetOutput()
			}

			_, err := host().ExecutePattern(ctx, spec())
			var first *WorkflowSuspended
			require.ErrorAs(t, err, &first, "the run must park: both children stopped")
			require.Equal(t, 2, len(model.told("CHECK")), "both children ran CHECK before the park")
			item, reason, answer := heard(first.Checkpoint)
			assert.Equal(t, "a", item, "the first park is of the first child")
			assert.Equal(t, tt.reason, reason, "why the first park is")
			assert.Contains(t, answer, "answer 1 for a", "the first park shows the first child's answer")

			_, err = host().ResumeWorkflow(ctx, spec(), cold(t, first.Checkpoint), approve())
			var second *WorkflowSuspended
			require.ErrorAs(t, err, &second, "the stop of the second child must be put to a person")
			assert.Equal(t, 2, len(model.told("CHECK")), "CHECK of the second child ran again while its sibling's stop was answered")
			item, reason, answer = heard(second.Checkpoint)
			assert.Equal(t, "b", item, "the second park is of the second child")
			assert.Equal(t, tt.reason, reason, "why the second park is")
			assert.Contains(t, answer, "answer 1 for b", "the second park shows the answer the second child gave first, not a new one")

			result, err := host().ResumeWorkflow(ctx, spec(), cold(t, second.Checkpoint), approve())
			require.NoError(t, err, "both stops are answered: the run ends")
			assert.Equal(t, "DONE", result.GetMetadata()["terminal_state"], "the run ends at DONE")
			assert.Equal(t, 2, len(model.told("CHECK")), "the model answered once for each child")
		})
	}
}

// designerModel is a pipeline stage's model: it arrives at a meeting, then
// answers with the number of its call.
type designerModel struct {
	meet  *meeting
	mu    sync.Mutex
	calls int
}

func (m *designerModel) Name() string  { return "designer" }
func (m *designerModel) Model() string { return "designer" }
func (m *designerModel) Chat(ctx context.Context, _ []llmtypes.Message, _ []shuttle.Tool) (*llmtypes.LLMResponse, error) {
	m.meet.arrive(ctx)
	m.mu.Lock()
	defer m.mu.Unlock()
	m.calls++
	return &llmtypes.LLMResponse{Content: fmt.Sprintf("design %d", m.calls), StopReason: "end_turn",
		Usage: llmtypes.Usage{TotalTokens: 10, CostUSD: 0.001}}, nil
}

func (m *designerModel) called() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.calls
}

// Children that are pipelines stop at a stage gate, and have no record of a
// state to be taken up from. Two of them that stop together are each put to
// a person, and the gated stage of each runs once.
func TestParallelPipelineChildrenThatBothStopAtAGateAreEachHeard(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const id = "pipelines"
	model := &designerModel{meet: newMeeting(2)}
	tools := &forkTools{meet: newMeeting(0), items: "a,b", calls: map[string]int{}}
	orch := NewOrchestrator(Config{PatternPolicy: PatternPolicy{Operator: true}, Logger: zaptest.NewLogger(t),
		Tracer: observability.NewNoOpTracer(), ToolExecutor: tools})
	orch.RegisterAgent("designer", createMockAgent(t, "designer", model))
	spec := func() *loomv1.WorkflowPattern {
		return forkOver(id, &loomv1.WorkflowPattern{Pattern: &loomv1.WorkflowPattern_Pipeline{Pipeline: &loomv1.PipelinePattern{
			InitialPrompt: "design the table",
			Stages:        []*loomv1.PipelineStage{{AgentId: "designer", PromptTemplate: "{{previous}}", HitlGate: &loomv1.HITLGate{}}},
		}}}, 2)
	}
	gateOf := func(ckpt *loomv1.WorkflowCheckpoint) (string, string) {
		inner := ckpt.GetNestedCheckpoint()
		require.NotNil(t, inner, "the run parks around a child's checkpoint")
		return strings.TrimPrefix(inner.GetWorkflowId(), id+"-FORK-"), inner.GetPendingGate().GetStageOutput()
	}

	_, err := orch.ExecutePattern(ctx, spec())
	var first *WorkflowSuspended
	require.ErrorAs(t, err, &first, "the run must park: both pipelines stopped at their gate")
	require.Equal(t, 2, model.called(), "both pipelines ran their gated stage before the park")
	item, shown := gateOf(first.Checkpoint)
	assert.Equal(t, "a", item, "the first park is of the first child")
	designs := []string{shown}

	_, err = orch.ResumeWorkflow(ctx, spec(), first.Checkpoint, approve())
	var second *WorkflowSuspended
	require.ErrorAs(t, err, &second, "the gate of the second pipeline must be put to a person")
	item, shown = gateOf(second.Checkpoint)
	assert.Equal(t, "b", item, "the second park is of the second child")
	designs = append(designs, shown)
	assert.ElementsMatch(t, []string{"design 1", "design 2"}, designs, "the two parks show the two answers that were given before the first park")
	assert.Equal(t, 2, model.called(), "the gated stage of the second pipeline did not run again")

	_, err = orch.ResumeWorkflow(ctx, spec(), second.Checkpoint, approve())
	require.NoError(t, err, "both gates are answered: the run ends")
	assert.Equal(t, 2, model.called(), "each pipeline's stage ran once")
}

// The state that holds the stopped children can itself be in a child run.
// Its note is then in that child's checkpoint, which the run above holds
// while it is parked, so it goes through a resume in another process with
// the rest: the top run parks around the child run, which parks around the
// first of its two children. Each of the two gates is put to a person, and
// each gated step runs once.
func TestChildrenThatStopTogetherInAChildRunAreEachHeard(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const id = "deep"
	tools := &forkTools{meet: newMeeting(2), items: "a,b", calls: map[string]int{},
		reply: func(item string, call int) *shuttle.Result { return checkSaid(item, call, "checked") }}
	host := func() *Orchestrator {
		return NewOrchestrator(Config{PatternPolicy: PatternPolicy{Operator: true}, Logger: zaptest.NewLogger(t),
			Tracer: observability.NewNoOpTracer(), ToolExecutor: tools})
	}
	spec := func() *loomv1.WorkflowPattern {
		fork := forkOver("", wrap(&loomv1.StateMachinePattern{EntryState: "CHECK", States: map[string]*loomv1.WorkflowState{
			"CHECK": checkState(&loomv1.HITLGate{PromptTemplate: "Approve? {{output}}"}, map[string]*loomv1.Transition{"checked": to("DONE")}),
			"DONE":  {Terminal: true}}}), 2)
		p := running(fork)
		p.WorkflowId = id
		return p
	}
	heard := func(ckpt *loomv1.WorkflowCheckpoint) (string, string, string) {
		park := ParkOf(ckpt)
		return strings.TrimPrefix(park.At.GetWorkflowId(), id+"-RUN-FORK-"), park.Where(), park.At.GetPendingGate().GetStageOutput()
	}

	_, err := host().ExecutePattern(ctx, spec())
	var first *WorkflowSuspended
	require.ErrorAs(t, err, &first, "the run must park: both children of the child run stopped")
	item, where, shown := heard(first.Checkpoint)
	assert.Equal(t, []string{"a", "RUN › FORK › CHECK"}, []string{item, where}, "the first park is of the first child, through the child run")
	assert.Contains(t, shown, "a call 1", "the first park shows the first child's answer")

	_, err = host().ResumeWorkflow(ctx, spec(), cold(t, first.Checkpoint), approve())
	var second *WorkflowSuspended
	require.ErrorAs(t, err, &second, "the gate of the second child must be put to a person")
	item, where, shown = heard(second.Checkpoint)
	assert.Equal(t, []string{"b", "RUN › FORK › CHECK"}, []string{item, where}, "the second park is of the second child")
	assert.Contains(t, shown, "b call 1", "the second park shows the answer the second child stopped with")
	assert.Equal(t, map[string]int{"a": 1, "b": 1}, tools.called(), "no gated step ran again")

	result, err := host().ResumeWorkflow(ctx, spec(), cold(t, second.Checkpoint), approve())
	require.NoError(t, err, "both gates are answered: the run ends")
	assert.Equal(t, "DONE", result.GetMetadata()["terminal_state"], "the run ends at DONE")
	assert.Equal(t, map[string]int{"a": 1, "b": 1}, tools.called(), "each gated step ran once")
}
