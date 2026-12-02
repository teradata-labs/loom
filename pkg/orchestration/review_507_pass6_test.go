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
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest"
	"go.uber.org/zap/zaptest/observer"
	"google.golang.org/protobuf/proto"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/observability"
	"github.com/teradata-labs/loom/pkg/shuttle"
)

// --- F52 / F54: two resumes of one checkpoint at the same time ----------------

// Two resumes of one checkpoint start at the same time on one orchestrator
// (an embedder's two approvals of one gate). The checkpoint carries the
// stopped child's record, so neither resume refuses with
// ErrChildRecordMissing, and the child is not run again from its entry (PREP)
// by either of them. Before, both resumes counted the walk first, neither
// restored the records, and both refused; with the count after the restore,
// the second resume started the child again from PREP when the first one had
// already ended it.
func TestTwoResumesOfOneCheckpointAtOnceTakeTheChildUpOnce(t *testing.T) {
	t.Parallel()
	ckpt := parkAlpha(t, recordOrchestrator(t, newRecordTools()))
	require.NotEmpty(t, ckpt.GetVars()[recordsVar], "precondition: the checkpoint carries the child's record")

	const rounds = 300
	shared, endedByTheOther := 0, 0
	for round := range rounds {
		// The park ran list_repos, PREP and REVIEW once each: the tools of
		// the resumes count on from there, so REVIEW does not stop again.
		tools := &recordTools{calls: map[string]int{"list_repos": 1, "prep": 1, "review": 1}}
		core, logs := observer.New(zap.InfoLevel)
		orch := NewOrchestrator(Config{PatternPolicy: PatternPolicy{Operator: true}, Logger: zap.New(core),
			Tracer: observability.NewNoOpTracer(), ToolExecutor: tools})
		errs := make([]error, 2)
		start := make(chan struct{})
		var wg sync.WaitGroup
		for g := range errs {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				_, errs[g] = orch.ResumeWorkflow(context.Background(), parkPeerPattern(), ckpt, approve())
			}()
		}
		close(start)
		wg.Wait()

		for g, err := range errs {
			require.NotErrorIs(t, err, ErrChildRecordMissing, "round %d: resume %d refused, although the checkpoint carries the record", round, g)
			require.NoError(t, err, "round %d: resume %d runs to the terminal", round, g)
		}
		require.Equal(t, 1, tools.count("prep"), "round %d: the stopped child is not run again from PREP", round)
		assert.GreaterOrEqual(t, tools.count("review"), 2, "round %d: the child is taken up at REVIEW", round)

		orch.places.mu.Lock()
		runs, children, walking := len(orch.places.runs), len(orch.places.children), len(orch.places.walking)
		orch.places.mu.Unlock()
		require.Zero(t, runs+children+walking, "round %d: both resumes ended, and no record, tree or walk count is left", round)
		shared += logs.FilterMessageSnippet("this resume shares its records").Len()
		endedByTheOther += logs.FilterMessageSnippet("its end is taken as its outcome").Len()
	}
	// How the rounds interleaved depends on the scheduler: reported, not asserted.
	t.Logf("%d rounds: the second resume shared the first one's records in %d, and found the child ended in %d",
		rounds, shared, endedByTheOther)
}

// The second form of the same defect, in a fixed order: the first resume
// takes the stopped child up and ends it, and stands at the top run's
// terminal while the second resume of the same checkpoint starts. The second
// resume shares the first one's records, which say the child has ended. It
// takes that end as the child's outcome. Before, it started the child again
// from PREP: a child the checkpoint noted as stopped ran from its entry.
func TestASecondResumeDoesNotRunAChildTheFirstResumeEndedAgain(t *testing.T) {
	t.Parallel()
	ckpt := parkAlpha(t, recordOrchestrator(t, newRecordTools()))
	tools := &recordTools{calls: map[string]int{"list_repos": 1, "prep": 1, "review": 1}}

	atDone, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	orch := NewOrchestrator(Config{PatternPolicy: PatternPolicy{Operator: true}, Logger: zaptest.NewLogger(t),
		Tracer: observability.NewNoOpTracer(), ToolExecutor: tools,
		ProgressCallback: func(ev WorkflowProgressEvent) {
			if ev.WorkflowID == "fan" && ev.Message == "Entering state DONE" {
				first := false
				once.Do(func() { first = true })
				if first {
					close(atDone)
					<-release
				}
			}
		}})
	t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release)
		}
	})

	var errFirst error
	firstDone := make(chan struct{})
	go func() {
		defer close(firstDone)
		_, errFirst = orch.ResumeWorkflow(context.Background(), parkPeerPattern(), ckpt, approve())
	}()
	waitFor(t, atDone, "the first resume ended the child and stands at the top run's terminal")
	require.Equal(t, 1, tools.count("prep"), "precondition: the first resume took the child up at REVIEW")
	require.Equal(t, 2, tools.count("review"), "precondition: the first resume ran REVIEW once")

	result, err := orch.ResumeWorkflow(context.Background(), parkPeerPattern(), ckpt, approve())
	require.NoError(t, err, "the second resume runs to the terminal")
	assert.Equal(t, 1, tools.count("prep"), "the second resume does not run the child again from PREP")
	assert.Equal(t, 2, tools.count("review"), "the second resume does not run the ended child at all")
	assert.Contains(t, result.GetMergedOutput(), "alpha=CLEAR", "the second resume reports the end the child's record holds")

	close(release)
	waitFor(t, firstDone, "the first resume returns")
	require.NoError(t, errFirst, "the first resume runs to the terminal")

	orch.places.mu.Lock()
	runs, children, walking := len(orch.places.runs), len(orch.places.children), len(orch.places.walking)
	orch.places.mu.Unlock()
	assert.Zero(t, runs+children+walking, "both resumes ended, and no record, tree or walk count is left")
}

// The same rule for a host that keeps the records itself (a RunObserver that
// is also a PlaceReader and a RecordObserver): its records outlive the run.
// A checkpoint resumed a second time, after the first resume ended the
// stopped child, notes the child as stopped while the host's record says it
// has ended. The second resume takes that end as the child's outcome. Before,
// it started the child again from PREP.
func TestAHostsRecordOfAnEndedChildIsItsOutcomeWhenTheCheckpointIsResumedAgain(t *testing.T) {
	t.Parallel()
	tools := newRecordTools()
	keeper := &keeperObserver{memRecords: newMemRecords()}
	orch := NewOrchestrator(Config{PatternPolicy: PatternPolicy{Operator: true}, Logger: zaptest.NewLogger(t),
		Tracer: observability.NewNoOpTracer(), ToolExecutor: tools, RunObserver: keeper})
	ckpt := parkAlpha(t, orch)
	require.NotContains(t, ckpt.GetVars(), recordsVar, "precondition: the host keeps the records, and the checkpoint carries none")

	_, err := orch.ResumeWorkflow(context.Background(), parkPeerPattern(), ckpt, approve())
	require.NoError(t, err, "the first resume runs to the terminal")
	require.Equal(t, 1, tools.count("prep"), "precondition: the first resume took the child up at REVIEW")
	require.Equal(t, 2, tools.count("review"), "precondition: the first resume ran REVIEW once")

	result, err := orch.ResumeWorkflow(context.Background(), parkPeerPattern(), ckpt, approve())
	require.NoError(t, err, "the second resume of the same checkpoint runs to the terminal")
	assert.Equal(t, 1, tools.count("prep"), "the second resume does not run the child again from PREP")
	assert.Equal(t, 2, tools.count("review"), "the second resume does not run the ended child at all")
	assert.Contains(t, result.GetMergedOutput(), "alpha=CLEAR", "the second resume reports the end the host's record holds")
}

// A checkpoint whose records cannot be read refuses the resume before
// anything runs. The refused resume is not counted as a run of the walk and
// leaves no record in memory, so a later resume of a good checkpoint of the
// same walk restores its records.
func TestAResumeWhoseRecordsCannotBeReadCountsNoWalk(t *testing.T) {
	t.Parallel()
	tools := newRecordTools()
	ckpt := parkAlpha(t, recordOrchestrator(t, tools))
	broken, ok := proto.Clone(ckpt).(*loomv1.WorkflowCheckpoint)
	require.True(t, ok, "clone the checkpoint")
	broken.Vars[recordsVar] = `{"runs":`

	orch := recordOrchestrator(t, tools)
	_, err := orch.ResumeWorkflow(context.Background(), parkPeerPattern(), broken, approve())
	require.ErrorContains(t, err, "the run records the checkpoint carries cannot be read", "the resume refuses")
	assert.Equal(t, 1, tools.count("review"), "nothing ran")
	orch.places.mu.Lock()
	runs, children, walking := len(orch.places.runs), len(orch.places.children), len(orch.places.walking)
	orch.places.mu.Unlock()
	assert.Zero(t, runs+children, "no record is left in memory")
	assert.Zero(t, walking, "the refused resume is not counted as a run of the walk")

	_, err = orch.ResumeWorkflow(context.Background(), parkPeerPattern(), ckpt, approve())
	require.NoError(t, err, "the good checkpoint of the same walk is resumed on the same orchestrator")
	assert.Equal(t, 1, tools.count("prep"), "its child is taken up at REVIEW, not run again from PREP")
}

// --- F53 / F55: a checkpoint refused for size leaves a trace -----------------

// growTools stops the child at REVIEW twice. The second time, the child
// also keeps a variable of size bytes, so a park that fitted the bound the
// first time does not fit it the second time.
type growTools struct {
	recordTools
	size int
}

func (g *growTools) Execute(ctx context.Context, name string, params map[string]interface{}) (*shuttle.Result, error) {
	if name == "review" {
		g.mu.Lock()
		g.calls[name]++
		n := g.calls[name]
		g.mu.Unlock()
		if n == 2 {
			body, err := json.Marshal(map[string]any{"signal": "hitl", "vars": map[string]string{"blob": strings.Repeat("x", g.size)}})
			if err != nil {
				return nil, err
			}
			return &shuttle.Result{Success: true, Data: string(body)}, nil
		}
		return &shuttle.Result{Success: true, Data: "needs a look\nhitl"}, nil
	}
	return g.recordTools.Execute(ctx, name, params)
}

// A run whose child records pass MaxRecordsBytes fails where it would have
// parked. Before, every span ended unset and the engine logged nothing at
// Warn or above, so a trace showed a success. The refusal now marks the top
// run's span, is logged once at Error level with the run id, the size and the
// bound, and its text says what to do.
func TestACheckpointRefusedForSizeMarksTheSpanAndIsLogged(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		// run ends a top run of parkPeerPattern on ErrRecordsTooLarge with
		// this tracer and logger.
		run  func(t *testing.T, tracer observability.Tracer, logger *zap.Logger) error
		span string
	}{
		{
			name: "a fresh run that would park",
			run: func(t *testing.T, tracer observability.Tracer, logger *zap.Logger) error {
				tools := &bigVarTools{recordTools: recordTools{calls: map[string]int{}}, size: MaxRecordsBytes + 1}
				_, err := NewOrchestrator(Config{PatternPolicy: PatternPolicy{Operator: true}, Logger: logger,
					Tracer: tracer, ToolExecutor: tools}).ExecutePattern(context.Background(), parkPeerPattern())
				return err
			},
			span: "workflow.state_machine",
		},
		{
			name: "a resumed run that would park again",
			run: func(t *testing.T, tracer observability.Tracer, logger *zap.Logger) error {
				tools := &growTools{recordTools: recordTools{calls: map[string]int{}}, size: MaxRecordsBytes + 1}
				ckpt := parkAlpha(t, recordOrchestrator(t, tools))
				_, err := NewOrchestrator(Config{PatternPolicy: PatternPolicy{Operator: true}, Logger: logger,
					Tracer: tracer, ToolExecutor: tools}).ResumeWorkflow(context.Background(), parkPeerPattern(), ckpt, approve())
				return err
			},
			span: "workflow.state_machine.resume",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tracer := observability.NewMockTracer()
			core, logs := observer.New(zap.DebugLevel)
			err := tc.run(t, tracer, zap.New(core))
			require.ErrorIs(t, err, ErrRecordsTooLarge, "precondition: the run fails where it would have parked")
			var parked *WorkflowSuspended
			require.False(t, errors.As(err, &parked), "precondition: no checkpoint is handed back")
			assert.Contains(t, err.Error(), "give the walk fewer children, or keep less in the children's variables", "the error says what to do")
			assert.Contains(t, err.Error(), "no checkpoint was written", "the error says that nothing was written")

			var marked []*observability.Span
			for _, s := range tracer.GetSpansByName(tc.span) {
				if s.Attributes["workflow.id"] == "fan" && s.Status.Code == observability.StatusError {
					marked = append(marked, s)
				}
			}
			require.Len(t, marked, 1, "the top run's span %q is marked with the error", tc.span)
			assert.Contains(t, marked[0].Status.Message, ErrRecordsTooLarge.Error(), "the span says why")

			lines := logs.FilterLevelExact(zap.ErrorLevel).FilterMessageSnippet("The checkpoint was not written").All()
			require.Len(t, lines, 1, "the refusal is logged once at Error level")
			fields := lines[0].ContextMap()
			assert.Equal(t, "fan", fields["workflow_id"], "the line names the run")
			assert.Equal(t, "FAN", fields["state"], "the line names the state the run stood at")
			assert.EqualValues(t, 1, fields["child_runs"], "the line counts the child runs")
			assert.Greater(t, fields["records_bytes"], int64(MaxRecordsBytes), "the line gives the size of the records")
			assert.EqualValues(t, MaxRecordsBytes, fields["max_records_bytes"], "the line gives the bound")
			assert.Contains(t, fields["error"], ErrRecordsTooLarge.Error(), "the line carries the error")
			for k, v := range fields {
				if text, ok := v.(string); ok {
					assert.Less(t, len(text), 1024, "the field %q does not carry the child's variables", k)
				}
			}
		})
	}
}

// --- F54: an edge checkpoint that nothing keeps does not fail the run --------

// edgeAfterChild is a top machine whose GO state runs one child (PREP, which
// bigVarTools gives a variable) and leaves on an edge to END. marked says
// whether that edge is marked checkpoint.
func edgeAfterChild(marked bool) *loomv1.WorkflowPattern {
	child := wrap(&loomv1.StateMachinePattern{EntryState: "PREP", States: map[string]*loomv1.WorkflowState{
		"PREP": {Body: actionState("prep"), Vocab: []string{"ok"}, Route: map[string]*loomv1.Transition{"ok": to("DONE")}},
		"DONE": {Terminal: true}}})
	edge := to("END")
	edge.Checkpoint = marked
	p := wrap(&loomv1.StateMachinePattern{EntryState: "GO", States: map[string]*loomv1.WorkflowState{
		"GO":  {Body: delegateTo(child), Vocab: []string{"done"}, Route: map[string]*loomv1.Transition{"done": edge}},
		"END": {Terminal: true}}})
	p.WorkflowId = "edge"
	return p
}

// An edge marked checkpoint builds a checkpoint only when a host keeps it
// (CheckpointObserver). Before, the checkpoint was built first and thrown
// away when no host kept it, so a run whose child records passed the bound
// failed with ErrRecordsTooLarge for a checkpoint that nothing wrote; the
// same workflow with a plain edge passed. No shipped host keeps edge
// checkpoints. A host that keeps them still gets the refusal over the bound,
// and the checkpoint with the records under it.
func TestAnEdgeCheckpointIsBuiltOnlyForAHostThatKeepsIt(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		marked bool
		keeper bool
		size   int
		want   error
	}{
		{name: "a plain edge, records over the bound", size: MaxRecordsBytes + 1},
		{name: "a marked edge that no host keeps, records over the bound", marked: true, size: MaxRecordsBytes + 1},
		{name: "a marked edge that a host keeps, records over the bound", marked: true, keeper: true, size: MaxRecordsBytes + 1, want: ErrRecordsTooLarge},
		{name: "a marked edge that a host keeps, records under the bound", marked: true, keeper: true, size: 64},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tools := &bigVarTools{recordTools: recordTools{calls: map[string]int{}}, size: tc.size}
			cfg := Config{PatternPolicy: PatternPolicy{Operator: true}, Logger: zaptest.NewLogger(t),
				Tracer: observability.NewNoOpTracer(), ToolExecutor: tools}
			host := &keepsCheckpoints{}
			if tc.keeper {
				cfg.RunObserver = host
			}
			result, err := NewOrchestrator(cfg).ExecutePattern(context.Background(), edgeAfterChild(tc.marked))
			host.mu.Lock()
			saved := host.saved
			host.mu.Unlock()
			if tc.want != nil {
				require.ErrorIs(t, err, tc.want, "a host that keeps the edge checkpoint is refused one without the records")
				var parked *WorkflowSuspended
				assert.False(t, errors.As(err, &parked), "no checkpoint is handed back")
				assert.Empty(t, saved, "the host is handed no checkpoint")
				return
			}
			require.NoError(t, err, "the run reaches its terminal")
			require.NotNil(t, result, "the run has a result")
			if !tc.keeper {
				return
			}
			require.Len(t, saved, 1, "the host is handed the edge's checkpoint")
			assert.Equal(t, []string{"END"}, saved[0].GetStatePath(), "the checkpoint stands at the state the edge enters")
			assert.NotEmpty(t, saved[0].GetVars()[recordsVar], "the checkpoint carries the child's record")
		})
	}
}

// --- A park on a step error that is refused for size keeps both errors -------

// errStepBroke is the error of the tool that breakTools breaks.
var errStepBroke = errors.New("the build service cannot be reached")

// breakTools is bigVarTools whose "break" tool cannot run.
type breakTools struct {
	bigVarTools
}

func (b *breakTools) Execute(ctx context.Context, name string, params map[string]interface{}) (*shuttle.Result, error) {
	if name == "break" {
		return nil, errStepBroke
	}
	return b.bigVarTools.Execute(ctx, name, params)
}

// A step that cannot run, in a machine with no manager, parks the run on the
// error (suspendOnError). When the records are over the bound, that park's
// checkpoint is refused, and the run ends on an error that keeps both: the
// step's error and ErrRecordsTooLarge. Before, the checkpoint failure was
// wrapped with %v, so errors.Is(err, ErrRecordsTooLarge) was false, against
// the CHANGELOG, and the run's span was not marked.
func TestAParkOnAStepErrorRefusedForSizeKeepsBothErrors(t *testing.T) {
	t.Parallel()
	// GO runs one child, which keeps a variable of the case's size, and
	// BREAK is a tool state whose tool returns an error.
	pattern := func() *loomv1.WorkflowPattern {
		p := edgeAfterChild(false)
		sm := p.GetStateMachine()
		sm.States["GO"].Route = map[string]*loomv1.Transition{"done": to("BREAK")}
		sm.States["BREAK"] = &loomv1.WorkflowState{Body: actionState("break"), Vocab: []string{"ok"},
			Route: map[string]*loomv1.Transition{"ok": to("END")}}
		return p
	}
	for _, tc := range []struct {
		name string
		size int
		fits bool
	}{
		{name: "records under the bound: the run parks on the step error", size: 64, fits: true},
		{name: "records over the bound: the run ends on both errors", size: MaxRecordsBytes + 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tools := &breakTools{bigVarTools{recordTools: recordTools{calls: map[string]int{}}, size: tc.size}}
			tracer := observability.NewMockTracer()
			_, err := NewOrchestrator(Config{PatternPolicy: PatternPolicy{Operator: true}, Logger: zaptest.NewLogger(t),
				Tracer: tracer, ToolExecutor: tools}).ExecutePattern(context.Background(), pattern())
			var parked *WorkflowSuspended
			if tc.fits {
				require.ErrorAs(t, err, &parked, "precondition: a step that cannot run parks the run")
				assert.Equal(t, loomv1.SuspendReason_SUSPEND_REASON_ERROR, parked.Checkpoint.GetSuspendReason(), "the park is the park on a step error")
				assert.Contains(t, parked.Checkpoint.GetError(), errStepBroke.Error(), "the checkpoint keeps the step's error")
				return
			}
			require.Error(t, err, "the run ends on an error")
			require.False(t, errors.As(err, &parked), "no checkpoint is handed back")
			assert.ErrorIs(t, err, ErrRecordsTooLarge, "the refusal of the checkpoint keeps its sentinel")
			assert.ErrorIs(t, err, errStepBroke, "the step's error is still reachable")

			marked := false
			for _, s := range tracer.GetSpansByName("workflow.state_machine") {
				if s.Attributes["workflow.id"] == "edge" && s.Status.Code == observability.StatusError {
					marked = true
				}
			}
			assert.True(t, marked, "the top run's span is marked, because the sentinel is reachable")
		})
	}
}

// --- ExecutePattern marks its workflow.execution span when a pattern fails ---

// A pattern that fails marks the workflow.execution span of ExecutePattern
// with the error. Before, the span ended unset for every failure, so a trace
// showed a failed run as a success at the top span. A park (a
// *WorkflowSuspended) is not a failure: the run is taken up later. Its span
// stays unset and carries workflow.suspended. A run that ends at its terminal
// leaves the span unset with no such attribute.
func TestExecutePatternMarksItsSpanWhenAPatternFails(t *testing.T) {
	t.Parallel()
	// pipeline is a three-stage pipeline whose second stage has the gate.
	// The orchestrator has an agent for each stage name but "missing".
	pipeline := func(second string, gate *loomv1.HITLGate) *loomv1.WorkflowPattern {
		p := gatedPipelinePattern(gate)
		p.GetPipeline().Stages[1].AgentId = second
		return p
	}
	reject := &scriptedHITLHandler{decisions: []*loomv1.GateDecision{{Action: loomv1.GateAction_GATE_ACTION_REJECT, Feedback: "not this table"}}}
	for _, tc := range []struct {
		name    string
		pattern *loomv1.WorkflowPattern
		handler HITLHandler
		// wantErr is a part of the error the run ends on; "" is a run that
		// reaches its terminal.
		wantErr string
		parked  bool
		marked  bool
	}{
		{name: "a pipeline that runs to its end", pattern: pipeline("designer", nil)},
		{name: "a pipeline whose stage names an agent that is not registered", pattern: pipeline("missing", nil),
			wantErr: "agent not found", marked: true},
		{name: "a pipeline that a person rejects at a gate", pattern: pipeline("designer", &loomv1.HITLGate{}), handler: reject,
			wantErr: "not this table", marked: true},
		{name: "a pipeline that parks at a gate", pattern: pipeline("designer", &loomv1.HITLGate{}),
			wantErr: "suspended", parked: true},
		{name: "a pattern of no known type", pattern: &loomv1.WorkflowPattern{},
			wantErr: "unknown workflow pattern type", marked: true},
		// A debate goes to the collaboration engine, whose span is the only
		// workflow.execution span of the run.
		{name: "a debate with one agent", pattern: &loomv1.WorkflowPattern{Pattern: &loomv1.WorkflowPattern_Debate{
			Debate: &loomv1.DebatePattern{Topic: "indexes or partitions", AgentIds: []string{"analyst"}, Rounds: 1}}},
			wantErr: "debate requires at least 2 agents", marked: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tracer := observability.NewMockTracer()
			orch := NewOrchestrator(Config{PatternPolicy: PatternPolicy{Operator: true}, Logger: zaptest.NewLogger(t),
				Tracer: tracer, HITLHandler: tc.handler})
			for _, id := range []string{"analyst", "designer", "executor"} {
				orch.RegisterAgent(id, createMockAgent(t, id, newMockLLMProvider(id+" output")))
			}
			_, err := orch.ExecutePattern(context.Background(), tc.pattern)
			var parked *WorkflowSuspended
			if tc.wantErr == "" {
				require.NoError(t, err, "precondition: the run reaches its terminal")
			} else {
				require.ErrorContains(t, err, tc.wantErr, "precondition: the run ends on the error of this case")
				require.Equal(t, tc.parked, errors.As(err, &parked), "precondition: whether the error is a park")
			}

			spans := tracer.GetSpansByName(observability.SpanWorkflowExecution)
			require.Len(t, spans, 1, "ExecutePattern opens one workflow.execution span")
			span := spans[0]
			if tc.marked {
				assert.Equal(t, observability.StatusError, span.Status.Code, "the span is marked with the failure")
				assert.Contains(t, span.Status.Message, tc.wantErr, "the span says why the pattern failed")
			} else {
				assert.NotEqual(t, observability.StatusError, span.Status.Code, "the span is not marked as a failure")
			}
			_, suspended := span.Attributes["workflow.suspended"]
			assert.Equal(t, tc.parked, suspended, "only a park carries workflow.suspended")
		})
	}
}
