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
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/agent"
	"github.com/teradata-labs/loom/pkg/observability"
	"github.com/teradata-labs/loom/pkg/orchestration/workflowdef"
	"github.com/teradata-labs/loom/pkg/shuttle"
	"github.com/teradata-labs/loom/pkg/types"
	"go.uber.org/zap"
	"google.golang.org/protobuf/proto"
)

const (
	// DismissAll is the dismiss entry that ends every live session.
	DismissAll = "*"

	// defaultMaxTransitions bounds a walk whose graph does not converge. It is
	// deliberately generous: the bound exists to turn a runaway into a
	// suspension a human can look at, not to cap normal work.
	defaultMaxTransitions = 100

	// totalTransitionFactor bounds every walk absolutely: since it last
	// started or resumed, a walk takes at most this many times its loopback
	// bound in transitions. Loopback counting deliberately ignores states the
	// author did not list, so a long legitimate walk is never mistaken for a
	// stall; this ceiling is what still stops a cycle through unlisted states.
	// It sits far above any real walk — the longest recorded is under a sixth
	// of it — and scales with the author's own bound.
	totalTransitionFactor = 10
)

// StateMachineExecutor walks a StateMachinePattern.
//
// The other executors run an arrangement of agents once. This one walks a
// graph: the pattern is the graph, a run is the path, and the same state may
// be visited any number of times. Routing is a map lookup on a signal the
// state already produced, so a healthy transition makes no LLM call and costs
// nothing — models appear only inside agent-bodied states, and at the
// exceptions the route table cannot resolve.
type StateMachineExecutor struct {
	orchestrator *Orchestrator
	// spec is the machine as its author wrote it; pattern is the machine as
	// it runs — the spec with its manager seated, from the moment the machine
	// is taken up.
	spec       *loomv1.StateMachinePattern
	pattern    *loomv1.StateMachinePattern
	workflowID string

	// The directory this run acts on. The world a process operates on is a
	// directory: tool states run in it, and a child run gets one beneath it.
	dir string
}

// NewStateMachineExecutor creates a new state machine executor.
func NewStateMachineExecutor(orchestrator *Orchestrator, pattern *loomv1.StateMachinePattern, workflowID string) *StateMachineExecutor {
	return &StateMachineExecutor{
		orchestrator: orchestrator,
		spec:         pattern,
		pattern:      pattern,
		workflowID:   workflowID,
		dir:          pattern.GetDir(),
	}
}

// tools is the ToolExecutor of this run: the orchestrator's executor,
// narrowed to the tools of the agents this machine names when the executor
// is AgentTools (toolsFor): the agents this machine names and the agents
// its parent runs name (ctx). validate and every tool state, edge hook and
// computed destination use it, so a machine cannot use a tool of an agent
// that only another workflow on the same orchestrator names. It is nil when
// the orchestrator has no executor.
func (e *StateMachineExecutor) tools(ctx context.Context) ToolExecutor {
	return e.orchestrator.policyFor(ctx).guard(toolsFor(ctx, e.orchestrator.toolExecutor, e.pattern), e.orchestrator.logger)
}

// machineState is the walk state of a run. It is built fresh by Execute and
// rehydrated from a WorkflowCheckpoint by Resume; suspension only happens
// between states, so this fully describes a run.
type machineState struct {
	// State to enter next.
	current string

	// last is the state the walk last left: when the walk ends, the one that
	// ended it.
	last string

	// statusRouteInto is the state that the walk's last move entered by the
	// reserved route (`ok`, `error`) of a tool state that routes on its
	// status, and "" when the last move was any other: a word of a state's
	// own, an escalation. leave sets it at every move. It is not last: a
	// gate's REVISE can send the walk to another state with no move, and
	// last then still names the state before. noteEmptyList reads it. It is
	// not in a checkpoint: it serves one log line, and a checkpoint has no
	// field for it. A walk that parked after such a move and before the
	// state it entered ran (a transition bound) is resumed with no mark, so
	// the line of that state is the Info line and not the warning.
	statusRouteInto string

	// Transitions taken so far.
	transitions int32

	// What the loop keeps across states: the items it is working through, what
	// its children finished as, where its cursor is.
	vars map[string]string

	// Re-entries per loopback state. Stalling is a property of a cycle, not of
	// a long run: counting every move would park a healthy epic and miss a
	// review that has bounced six times.
	visits map[string]int32

	// Append-only execution history for cost accounting.
	allResults []*loomv1.AgentResult

	// entered is where the current state's results begin in allResults: what
	// it has spent is everything from here. It moves on once a transition out
	// of the state is recorded, so what one visit spent is recorded once.
	entered int
	// carry is how many results at the end of allResults belong to the state
	// about to be entered: the visit it is re-entered for had spent them before
	// it stopped part-way, or before it was asked to restate its signal.
	carry int

	// One snapshot per state visited, in visit order.
	snapshots []*loomv1.CheckpointStageSnapshot

	// agent_id -> model name.
	modelsUsed map[string]string

	// REVISE round-trips consumed per gated state (state name -> count).
	// Keyed by state, not agent: one role commonly owns several gated states,
	// and an agent-keyed budget would let a revision in one exhaust another's.
	gateRevisions map[string]int32

	// The prose the last state handed forward. A state's output does two jobs:
	// its final line routes, and everything above it is what the next state
	// needs to know. Conflating them means either a router parsing prose or a
	// handoff squeezed into one word.
	message string

	// Feedback to thread into the next state's prompt (consumed once).
	revisionFeedback string

	// A person's answer to the park this walk was resumed from, when the park
	// was a child's: the decision the kept child is taken up with. It is for
	// the state the walk is resumed into, and is gone once that state has run.
	answer *loomv1.GateDecision

	// An answer the loop cannot use goes back to the agent that gave it, once
	// per answer. sendBack is what the agent is told, consumed by its next
	// turn; sentBack says the answer now awaited is the one sent back for.
	sendBack string
	sentBack bool

	// ran is a visit the walk is taken up after: the body of the state the
	// run stands at ran before the park, and what it concluded is on the
	// checkpoint. The walk goes on from that answer and does not run the body
	// again. Set by Resume, spent by the first pass of the walk.
	ran *visit

	// Ceilings in force. Taken from the pattern on a fresh run and from the
	// checkpoint's grants on a resumed one.
	costCeiling       float64
	transitionCeiling int32
}

// visit is a state's body having run: the word it concluded with and what it
// said. The walk builds one each time a body runs. Resume builds one from the
// checkpoint when the park came after the body ran, so that approving the
// park goes on from the answer the run already paid for.
type visit struct {
	signal string
	output string
	// failed says the body could not run and the answer is the engine's
	// escalation of that failure, not the step's own words.
	failed bool
	// approved says a person approved this answer at the state's gate before
	// the walk was resumed: it is not sent back, and the gate is not asked
	// again.
	approved bool
	// reserved is the route key the engine gave the visit: for a tool state
	// that routes on its status (route_on: status), okRoute for a call that
	// succeeded and errorRoute for a call that failed; for a wait state,
	// waitDoneRoute. It is "" when the word was read from the state's
	// output: for a tool state that routes on its signal, and for every
	// agent and delegate state. With it set, signal is that key and the
	// output is data, not a reply: no line of it is a signal line, its
	// `vars` set no variable, and the whole of it is what the next state
	// reads (leave). For a wait state the output is the message the state
	// was entered with.
	reserved string
	// parkUntil is the time a wait state's wait ends, when the run parks
	// for it: the walk parks with it once the visit is on the record
	// (suspendTimer). It is the zero time for every other visit, and for a
	// wait that is over. It is not read from a checkpoint: a resumed walk
	// goes on from the visit and does not park for it again.
	parkUntil time.Time
}

// failureKey marks, on a result, the engine's escalation of a step that
// could not run. Resume reads it to rebuild the visit a park came after.
const failureKey = "could_not_run"

// ranBefore is the visit the run stands after, read from a checkpoint: the
// last result of the state it stands at, with the word the walk stamped on it
// when the body ended. Nil when the checkpoint holds no finished visit of that
// state — the state has no body, or the checkpoint was written before results
// were stamped — and the state is then entered again.
func ranBefore(ckpt *loomv1.WorkflowCheckpoint, current string) *visit {
	results := ckpt.GetAllResults()
	if len(results) == 0 {
		return nil
	}
	last := results[len(results)-1].GetMetadata()
	if last["state_path"] != current || last["signal"] == "" {
		return nil
	}
	return &visit{
		signal:   last["signal"],
		output:   results[len(results)-1].GetOutput(),
		failed:   last[failureKey] == "true",
		reserved: last[reservedRouteKey],
	}
}

// approvedAt is the visit a gate park came after, approved: the answer the
// gate showed the person. The word is the one the walk stamped when the body
// ended; a checkpoint with no stamped result for the state is read from the
// output the gate kept.
func approvedAt(ckpt *loomv1.WorkflowCheckpoint, current string) *visit {
	v := ranBefore(ckpt, current)
	if v == nil {
		gated := ckpt.GetPendingGate().GetStageOutput()
		v = &visit{signal: signalOf(gated), output: gated}
	}
	v.approved = true
	return v
}

// Execute walks the machine from its entry state.
func (e *StateMachineExecutor) Execute(ctx context.Context) (*loomv1.WorkflowResult, error) {
	startTime := time.Now()

	ctx, workflowSpan := e.orchestrator.tracer.StartSpan(ctx, "workflow.state_machine")
	defer e.orchestrator.tracer.EndSpan(workflowSpan)
	if workflowSpan != nil {
		workflowSpan.SetAttribute("workflow.type", "state_machine")
		workflowSpan.SetAttribute("workflow.id", e.workflowID)
		workflowSpan.SetAttribute("machine.entry_state", e.pattern.GetEntryState())
		workflowSpan.SetAttribute("machine.state_count", fmt.Sprintf("%d", len(e.pattern.GetStates())))
	}

	err := checkStartVars(RunVarsFromContext(ctx))
	if err == nil {
		err = e.validate(ctx)
	}
	if err != nil {
		// A refusal (a policy refusal among them) marks the run's span, so a
		// trace shows why the run did not walk.
		if workflowSpan != nil {
			workflowSpan.RecordError(err)
		}
		return nil, &NotWalkable{err}
	}
	ctx = withHostDirs(ctx)

	state := &machineState{
		current:           entryOf(ctx, e.pattern),
		modelsUsed:        make(map[string]string),
		gateRevisions:     make(map[string]int32),
		visits:            map[string]int32{},
		vars:              seedWorked(ctx, seedRunVars(ctx, map[string]string{})),
		message:           InitialMessageFromContext(ctx),
		costCeiling:       e.pattern.GetMaxCostUsd(),
		transitionCeiling: e.maxTransitions(),
	}

	// A run started from its entry state with nothing carried in is a fresh
	// run. What an earlier run of the same id left on the engine's records is
	// not this run's to take up: a top run is a new walk, so it cannot see
	// another walk's records, and a child — whose record its parent has just
	// opened — drops its children's. A parked walk of the same id keeps its
	// records. A run sent back in at a step keeps them: taking its earlier
	// children up is what it was sent back in for.
	fresh := false
	if at, _ := ctx.Value(enterKey{}).(string); at == "" && !carriesWorked(ctx) {
		// A fresh run is a new walk, whatever its variables say.
		fresh = true
		delete(state.vars, walkVar)
	}
	ctx = e.joinWalk(ctx, state)
	if fresh {
		if isNested(ctx) {
			e.orchestrator.places.forgetChildren(ctx, e.workflowID)
		} else {
			e.orchestrator.places.forget(ctx, e.workflowID)
		}
	}

	// Where this walk was told to start, and what it held when it was sent
	// back in, are for this walk only; the loops it delegates to start where
	// their own definitions say, with what they are given.
	ctx = withEnter(ctx, "")
	ctx = withWorked(ctx, nil)

	e.orchestrator.logger.Info("Starting state machine execution",
		zap.String("workflow_id", e.workflowID),
		zap.String("entry_state", state.current),
		zap.Int("states", len(e.pattern.GetStates())))

	defer e.countWalk(ctx)()
	result, err := e.walk(ctx, startTime, state)
	// The machine's own span follows the rule of the workflow.execution span
	// above it: a park leaves it unset, every other error marks it.
	recordPatternError(workflowSpan, err)
	return result, err
}

// countWalk counts a top run's walk in progress (beginWalk) and returns the
// call that ends the count (endWalk). Execute and Resume defer that call, so
// the engine's own records of the walk are dropped however the top run
// returns. A run that is over is taken up by nobody. A parked run is taken
// up from its checkpoint, which carries the records (recordsVar). A run that
// returned an error and no checkpoint (its context ended, a refusal such as
// ErrChildRecordMissing, a checkpoint refused with ErrRecordsTooLarge, a
// resume decision the checkpoint cannot take) has nothing to be taken up
// from. So a long-lived orchestrator does not keep the records of its parked
// or failed runs. A child's records, at every depth, are its top run's to
// drop: for a child, countWalk counts nothing and its call does nothing.
func (e *StateMachineExecutor) countWalk(ctx context.Context) func() {
	if isNested(ctx) {
		return func() {}
	}
	walk := walkOf(ctx)
	e.orchestrator.places.beginWalk(walk)
	return func() { e.orchestrator.places.endWalk(walk) }
}

// countResume counts a resumed top run's walk in progress and gives the
// engine the records its checkpoint carries (saved, the checkpoint's
// recordsVar), in one step (memRecords.resumeWalk). It returns the call that
// ends the count (endWalk), which Resume defers. When another run of the walk
// is in progress on this orchestrator (a second resume of one checkpoint at
// the same time), the records in memory are that run's, they are kept, and
// this run shares them. For a child, and for a host that keeps the records
// itself, nothing is restored; a child counts nothing, as in countWalk. When
// saved cannot be read, nothing is counted and Resume refuses.
func (e *StateMachineExecutor) countResume(ctx context.Context, saved string) (func(), error) {
	if isNested(ctx) {
		return func() {}, nil
	}
	if !e.orchestrator.keepsRecords() {
		saved = ""
	}
	walk := walkOf(ctx)
	restored, err := e.orchestrator.places.resumeWalk(walk, saved)
	if err != nil {
		return nil, err
	}
	if saved != "" && !restored {
		e.orchestrator.logger.Info("Another run of the walk is in progress; this resume shares its records in memory, not the checkpoint's",
			zap.String("workflow_id", e.workflowID))
	}
	return func() { e.orchestrator.places.endWalk(walk) }, nil
}

// joinWalk puts ctx inside the walk this run belongs to, which keys the
// engine's records (memRecords). A top run keeps its walk among its own
// variables (walkVar), so a resume from its checkpoint is the same walk; a
// top run without one, fresh or from an older checkpoint, starts a new walk.
// A child is inside its parent's walk already. Execute and Resume call it.
func (e *StateMachineExecutor) joinWalk(ctx context.Context, state *machineState) context.Context {
	if isNested(ctx) && walkOf(ctx) != "" {
		return ctx
	}
	walk := state.vars[walkVar]
	if walk == "" {
		walk = uuid.NewString()
		state.vars[walkVar] = walk
	}
	return withWalk(ctx, walk)
}

// Resume continues a suspended machine from a WorkflowCheckpoint.
//
// APPROVE means "carry on from here": at a gate it routes on the recorded
// signal, and at a ceiling it grants one further ceiling's worth. A cost
// ceiling is checked after a state's body ran, so the state that reached it
// has an answer: approving goes on from that answer, and the state is not
// run — and paid for — a second time. REVISE
// re-enters the state the run stopped in, with the decision's feedback in the
// prompt — including for an unroutable signal, where steering the worker until
// it emits something the table accepts is the whole recovery. On a cost-cap
// park REVISE first grants the same further ceiling as APPROVE (grantCost),
// so the state it runs again is not stopped by the ceiling it already passed.
//
// A run that parked at a wait state (SUSPEND_REASON_TIMER) goes on along the
// state's route `done` with APPROVE, whatever the clock says: the host
// decides whether it is time (TimerParkOf). REVISE is refused with
// ErrWaitDecision.
//
// A run that stopped inside a child is resumed by entering the state that
// delegated: it keeps the child as it stopped and takes it up with the
// decision. A machine resumed as someone's child opens with what its parent
// sent it back with, the way a machine started as a child does.
//
// The checkpoint is read and never changed: the walk works on a copy of it.
//
// The machine resumed is the definition it is given, as that definition
// stands now: a checkpoint is a position and what the run has worked out, and
// holds no copy of the machine. A run goes on under a definition changed
// since it stopped; the one thing a changed definition can refuse is the
// position — a run standing in a state the definition no longer has stays
// where it is, and the refusal names the state. No fingerprint of the machine
// is kept or compared (WorkflowCheckpoint.config_fingerprint is empty for a
// state machine): a host that must not resume a run on an edited workflow
// checks that itself before it calls ResumeWorkflow.
func (e *StateMachineExecutor) Resume(ctx context.Context, ckpt *loomv1.WorkflowCheckpoint, decision *loomv1.GateDecision) (*loomv1.WorkflowResult, error) {
	startTime := time.Now()

	if err := e.validate(ctx); err != nil {
		// The resume's span opens below, once the checkpoint is read; a
		// refusal (a policy refusal among them) is traced on a span of the
		// same name, so a trace shows why the run was not taken up.
		_, refusedSpan := e.orchestrator.tracer.StartSpan(ctx, "workflow.state_machine.resume")
		if refusedSpan != nil {
			refusedSpan.SetAttribute("workflow.id", e.workflowID)
			refusedSpan.RecordError(err)
		}
		e.orchestrator.tracer.EndSpan(refusedSpan)
		return nil, &NotWalkable{err}
	}

	ctx = withHostDirs(ctx)

	if ckpt == nil {
		return nil, fmt.Errorf("resume: no checkpoint")
	}
	if decision == nil {
		return nil, fmt.Errorf("resume: no decision")
	}
	// The checkpoint is the caller's record of the run, and Resume only reads
	// it. The walk takes the checkpoint's variables and results as its own and
	// writes into them — before the decision is checked, too — so it works on
	// a copy: a resume that is refused leaves the caller a checkpoint it can
	// resume again, with the words its state was entered with still in it.
	ckpt, _ = proto.Clone(ckpt).(*loomv1.WorkflowCheckpoint)

	if len(ckpt.StatePath) == 0 {
		return nil, fmt.Errorf("resume: checkpoint has no state path")
	}
	current := ckpt.StatePath[0]
	st, ok := e.pattern.GetStates()[current]
	if !ok {
		return nil, fmt.Errorf("resume: the run stands at state %q, which this definition does not have", current)
	}

	ctx, workflowSpan := e.orchestrator.tracer.StartSpan(ctx, "workflow.state_machine.resume")
	defer e.orchestrator.tracer.EndSpan(workflowSpan)
	if workflowSpan != nil {
		workflowSpan.SetAttribute("workflow.id", ckpt.WorkflowId)
		workflowSpan.SetAttribute("resume.state", current)
		workflowSpan.SetAttribute("resume.reason", ckpt.SuspendReason.String())
		workflowSpan.SetAttribute("resume.decision", decision.Action.String())
	}

	state := &machineState{
		current:    current,
		allResults: ckpt.AllResults,
		// What the checkpoint holds was spent and reported before the stop.
		entered:           len(ckpt.AllResults),
		snapshots:         ckpt.StageSnapshots,
		modelsUsed:        ckpt.ModelsUsed,
		gateRevisions:     ckpt.GateRevisionCounts,
		vars:              ckpt.Vars,
		message:           InitialMessageFromContext(ctx),
		costCeiling:       e.pattern.GetMaxCostUsd(),
		transitionCeiling: e.maxTransitions(),
	}
	if state.modelsUsed == nil {
		state.modelsUsed = make(map[string]string)
	}
	if state.gateRevisions == nil {
		state.gateRevisions = make(map[string]int32)
	}
	state.visits = map[string]int32{}
	if state.vars == nil {
		state.vars = map[string]string{}
	}
	// The checkpoint's vars are what the run has worked out; the seed is only
	// what it started with, so it fills gaps and never overwrites.
	state.vars = seedWorked(ctx, seedRunVars(ctx, state.vars))
	// A resume is the same walk as the run it takes up: it finds the records
	// that run left.
	ctx = e.joinWalk(ctx, state)
	// A top run's checkpoint carries its walk's records when the engine keeps
	// them: they go back to the engine, so a run resumed in another process
	// takes its children up where they stopped. They are not a variable of
	// the run. The run is counted and the records are given back in one step
	// (countResume), and the count ends when the resume returns: a resume
	// refused below (a decision the checkpoint cannot take) also drops what
	// it restored.
	saved := state.vars[recordsVar]
	delete(state.vars, recordsVar)
	endWalk, err := e.countResume(ctx, saved)
	if err != nil {
		return nil, fmt.Errorf("resume: the run records the checkpoint carries cannot be read: %w", err)
	}
	defer endWalk()
	// What this walk held when it was sent back in is for this walk only.
	ctx = withWorked(ctx, nil)
	// A child stands where it stopped on its own record. A child a state held
	// when the checkpoint was written (keep) is not where it stands, and is
	// let go: the state held it for one entry, and that entry is over. A
	// person's decision on a child that parked the tree is held again below
	// (answerNested), for the entry this resume makes.
	for key := range state.vars {
		if strings.HasPrefix(key, keptPrefix) {
			delete(state.vars, key)
		}
	}
	if state.message == "" {
		// Taken up with no words handed to it: it reads the words it stood with.
		state.message = state.vars[messageKey]
	}
	delete(state.vars, messageKey)
	if ckpt.GrantedCostUsd > 0 {
		state.costCeiling = ckpt.GrantedCostUsd
	}
	// The bound on re-entries is the machine's own, as it is defined now. It is
	// compared with counts that start again at every resume (visits), so each
	// resume has one bound's worth of re-entries: a grant carried over from the
	// checkpoint, or one that grew with the length of the run, would let every
	// resume loop longer than the one before.
	state.transitions = int32(len(ckpt.StageSnapshots)) // #nosec G115 -- visit counts are tiny

	restoreWorkflowMemory(ctx, e.orchestrator, ckpt)

	switch decision.Action {
	case loomv1.GateAction_GATE_ACTION_APPROVE:
		switch ckpt.SuspendReason {
		case loomv1.SuspendReason_SUSPEND_REASON_GATE:
			// The body already ran, and the gate stopped the walk before anything
			// was done with what it said. The walk goes on from that answer, past
			// the gate, and does with it everything it does with any state's
			// answer (leave): a terminal state ends the run, what the state worked
			// out is kept, its word is routed, the move is counted and the host
			// is told. A word the table does not route — the state escalated, say
			// — is not made routable by approving it: the run stops there as it
			// would have without a gate.
			state.ran = approvedAt(ckpt, current)

		case loomv1.SuspendReason_SUSPEND_REASON_COST_CAP:
			e.grantCost(state)
			// The state that reached the ceiling ran, and its answer stands:
			// the walk goes on from it. Entering the state again would spend
			// the grant on work already done, and a state that costs more
			// than the ceiling could never be passed.
			state.ran = ranBefore(ckpt, current)
			e.orchestrator.logger.Info("Resuming past cost cap",
				zap.Float64("granted_usd", state.costCeiling),
				zap.Bool("answer_kept", state.ran != nil))

		case loomv1.SuspendReason_SUSPEND_REASON_MAX_TRANSITIONS:
			// The grant is one further bound, and the walk already has it:
			// the counts it is compared with start again here.

		case loomv1.SuspendReason_SUSPEND_REASON_UNROUTABLE:
			// Re-enter unchanged: the worker gets another turn to emit a
			// signal the table accepts.

		case loomv1.SuspendReason_SUSPEND_REASON_BUBBLED:
			// The word was the owning scope's to settle, and whoever owns it
			// has said to carry on: the step is entered again and gets another
			// turn, as a step that said a word nothing routes does.

		case loomv1.SuspendReason_SUSPEND_REASON_ERROR:
			// Re-enter unchanged: whatever stopped the state from running — a
			// model that could not be reached, a credential that had expired —
			// is what the person resuming has dealt with.

		case loomv1.SuspendReason_SUSPEND_REASON_UNSPECIFIED:
			// An edge checkpoint: the walk never parked, it died — killed,
			// crashed, the machine asleep — after crossing an edge marked to be
			// kept. It records the state being entered; enter it.

		case loomv1.SuspendReason_SUSPEND_REASON_TIMER:
			// The wait is over, or a person ends it early. The engine does
			// not read the clock here: the host that keeps the checkpoint
			// is the one that knows whether it is time (TimerParkOf). The
			// walk goes on from the visit of the wait, along its route
			// `done`, with the message the state was entered with.
			state.ran = e.waitedAt(state, ckpt, current)
			e.orchestrator.logger.Info("Resuming past a wait state",
				zap.String("workflow_id", ckpt.WorkflowId),
				zap.String("state", current),
				zap.String("resume_at", WaitTimeText(time.UnixMilli(ckpt.GetResumeAtMs()))),
				zap.Bool("before_its_time", time.Now().Before(time.UnixMilli(ckpt.GetResumeAtMs()))))

		case loomv1.SuspendReason_SUSPEND_REASON_NESTED:
			if err := e.answerNested(state, st, current, decision, ckpt.NestedCheckpoint); err != nil {
				return nil, err
			}

		default:
			return nil, fmt.Errorf("resume: suspend reason %s cannot be approved", ckpt.SuspendReason)
		}

	case loomv1.GateAction_GATE_ACTION_REVISE:
		if ckpt.SuspendReason == loomv1.SuspendReason_SUSPEND_REASON_TIMER {
			// A wait has no answer to revise, and feedback has no step to
			// reach. The refusal comes before anything of the walk is
			// changed, so the checkpoint can be resumed again.
			return nil, fmt.Errorf("resume: state %q waits for a time: %w; REVISE does not apply to it", current, ErrWaitDecision)
		}
		if strings.TrimSpace(decision.Feedback) == "" {
			return nil, fmt.Errorf("resume: REVISE decision requires feedback")
		}
		if ckpt.SuspendReason == loomv1.SuspendReason_SUSPEND_REASON_COST_CAP {
			// A person who answers a cost-cap park with anything but REJECT
			// has decided that the run goes on: REVISE grants what APPROVE
			// grants, and then the state runs again with the feedback. Under
			// the old ceiling the state would be paid for again and the run
			// would park on the ceiling again; a delegate state would have no
			// budget left to give its child. A turn that itself spends more
			// than the grant parks on the new ceiling. A run parked around a
			// child's cost-cap park (NESTED) gives the decision to the child,
			// whose own resume comes here.
			e.grantCost(state)
			e.orchestrator.logger.Info("Revising past cost cap",
				zap.String("workflow_id", ckpt.WorkflowId),
				zap.String("state", current),
				zap.Float64("granted_usd", state.costCeiling))
		}
		if ckpt.SuspendReason == loomv1.SuspendReason_SUSPEND_REASON_NESTED {
			if err := e.answerNested(state, st, current, decision, ckpt.NestedCheckpoint); err != nil {
				return nil, err
			}
			break
		}
		if st.GetDelegate() != nil && ckpt.SuspendReason != loomv1.SuspendReason_SUSPEND_REASON_GATE {
			// A state that runs a child, stopped because that child stopped:
			// the person's words are the answer to what the child asked.
			state.message = decision.Feedback
			if state.vars[askedKey(current)] != "" {
				state.vars[answeringKey(current)] = "1"
			}
			break
		}
		if ckpt.SuspendReason == loomv1.SuspendReason_SUSPEND_REASON_GATE {
			gate := st.GetHitlGate()
			if gate == nil {
				return nil, fmt.Errorf("resume: checkpointed gate state %q has no hitl_gate", current)
			}
			if target := gate.GetReviseTargetStageId(); target != "" {
				if _, ok := e.pattern.GetStates()[target]; !ok {
					return nil, fmt.Errorf("resume: revise target %q is not a state in this machine", target)
				}
				state.current = target
			}
			state.gateRevisions[current]++
			if state.gateRevisions[current] > maxGateRevisions(gate) {
				return nil, fmt.Errorf("resume: gate on state %s exceeded max_revisions (%d)", current, maxGateRevisions(gate))
			}
		}
		state.revisionFeedback = decision.Feedback

	default:
		return nil, fmt.Errorf("resume: unsupported gate decision %s", decision.Action)
	}

	e.orchestrator.logger.Info("Resuming state machine execution",
		zap.String("workflow_id", ckpt.WorkflowId),
		zap.String("state", state.current),
		zap.String("decision", decision.Action.String()))

	if state.ran != nil && state.transitions > 0 {
		// The visit the walk goes on from is on the record, and its move has
		// not been made: the walk counts that move when it makes it.
		state.transitions--
	}
	state.carry = unfinished(state.allResults)
	result, err := e.walk(ctx, startTime, state)
	// The machine's own span follows the rule of the workflow.execution span
	// above it: a park leaves it unset, every other error marks it.
	recordPatternError(workflowSpan, err)
	return result, err
}

// walk is the machine itself: run the state, route on what it emitted, repeat.
func (e *StateMachineExecutor) walk(ctx context.Context, startTime time.Time, state *machineState) (*loomv1.WorkflowResult, error) {
	ceiling := state.transitions + totalTransitionFactor*e.maxTransitions()
	for {
		// A cancelled walk stops between states, whatever the states it runs
		// do with their context.
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		st, ok := e.pattern.GetStates()[state.current]
		if !ok {
			return nil, fmt.Errorf("state machine entered unknown state %q", state.current)
		}

		var signal, output, reserved string
		failed, approved := false, false
		if ran := state.ran; ran != nil {
			// The body ran before the park this walk was resumed from. Its
			// answer is taken as it stands: nothing is entered, nothing is
			// spent, and the ceiling it reached was granted past.
			state.ran = nil
			state.carry = 0
			signal, output, failed, approved, reserved = ran.signal, ran.output, ran.failed, ran.approved, ran.reserved
		} else {
			state.entered = len(state.allResults) - state.carry
			state.carry = 0
			// The run's record says where it stands and the words its turn reads,
			// before the turn is taken: a run taken up from its record reads them.
			e.orchestrator.record().Entering(ctx, e.workflowID, state.current, state.message)
			body, err := e.runState(ctx, state, st, state.current)
			signal, output, reserved = body.signal, body.output, body.reserved
			// A person's answer is for the park the walk was resumed from: the
			// state entered first, and no state after it.
			state.answer = nil
			if err == nil {
				// What a state concluded belongs with what it did. Duration, cost
				// and who ran it were already recorded; without the signal the
				// record cannot say why the run went where it went next, which is
				// the only question anyone asks of a finished walk.
				stamp(state, signal)
			}
			if err != nil {
				var nested *nestedSuspension
				if errors.As(err, &nested) {
					return nil, e.suspendNested(ctx, state, nested.inner)
				}
				// A person's answer that could not be applied refuses the resume:
				// the run is left parked as it was, not parked anew on an error.
				var refused *refusedAnswer
				if errors.As(err, &refused) {
					return nil, refused.err
				}
				// A child the host's policy refused, or a stopped child whose
				// record is gone, ends the walk with that refusal: it is not a
				// step that could not run, and no manager or person can fix it
				// from inside the run.
				var refusal *walkRefusal
				if errors.As(err, &refusal) {
					if isNested(ctx) {
						// The parent that ran this child refuses too, at
						// every depth, and does not take it as a child
						// that failed (runChildren).
						return nil, refusal
					}
					return nil, refusal.err
				}
				// A step that could not run is a step that cannot go on: it
				// escalates like any other, with what went wrong — to its loop's
				// manager, or, in a loop with none, up to the nearest manager
				// above. Only the manager's own step, or a run with no manager
				// at all, stops the run for a person.
				word := e.escalationOf(ctx, state.current, st)
				if word == "" {
					return nil, e.suspendOnError(ctx, state, err)
				}
				signal, output = e.escalateFailure(ctx, state, word, err)
				failed = true
			}

			// A wait state whose time has not come parks the run here, with
			// its visit on the record: a resume goes on from that visit
			// (Resume, waitedAt), and the body does not run again.
			if !body.parkUntil.IsZero() {
				return nil, e.suspendTimer(ctx, state, body.parkUntil)
			}

			// The ceiling is checked once the body has run and its answer is
			// on the record: approving the park goes on from that answer
			// (Resume, ranBefore).
			if state.costCeiling > 0 && e.spend(state) > state.costCeiling {
				return nil, e.suspend(ctx, state, loomv1.SuspendReason_SUSPEND_REASON_COST_CAP, nil)
			}
		}

		// An answer the loop cannot use — a last line it cannot read, a word
		// that is not the step's, a word without what it must carry — goes back
		// to the agent that gave it, once, with the line and what is wrong
		// with it. Still unusable, it is the step's escalation, and goes where
		// the step's own escalation goes. It comes before anything is done
		// with the answer: a person at the step's gate is asked about an answer
		// the loop can use, or about the escalation.
		if st.GetAgent() != nil && !failed && !approved {
			if reason := e.unusable(e.orchestrator.texts(ctx), st, signal, output); reason != "" {
				if !state.sentBack {
					state.sentBack = true
					state.sendBack = sendBackText(e.orchestrator.texts(ctx), signalText(output), reason)
					e.orchestrator.logger.Info("Answer sent back",
						zap.String("state", state.current), zap.String("reason", reason))
					state.carry = len(state.allResults) - state.entered
					continue
				}
				signal, output = e.escalateUnusable(ctx, state, output, reason)
			}
			state.sentBack = false
		}

		if gate := st.GetHitlGate(); gate != nil && !failed && !approved {
			req := buildGateRequestFor(gateRequestSubject{
				WorkflowID: e.workflowID,
				Gate:       gate,
				AgentID:    stateAgentID(st, state.current),
				StatePath:  state.current,
				Ordinal:    int(state.transitions),
				Descriptor: fmt.Sprintf("state %s", state.current),
				Output:     output,
			})
			e.orchestrator.emitProgress(WorkflowProgressEvent{
				PatternType:    "state_machine",
				WorkflowID:     e.workflowID,
				Message:        fmt.Sprintf("State %s awaiting human review", state.current),
				CurrentAgentID: stateAgentID(st, state.current),
				PartialResults: state.allResults,
				HITLRequest:    req,
			})

			decision, err := evaluateHITLGate(ctx, e.orchestrator, gate, req)
			if err != nil {
				return nil, err
			}
			if decision == nil {
				return nil, e.suspend(ctx, state, loomv1.SuspendReason_SUSPEND_REASON_GATE, req)
			}
			switch decision.Action {
			case loomv1.GateAction_GATE_ACTION_REJECT:
				return nil, &GateRejected{
					StageAgentID: state.current,
					Feedback:     decision.Feedback,
					StatePath:    []string{state.current},
					Reason:       loomv1.SuspendReason_SUSPEND_REASON_GATE,
				}
			case loomv1.GateAction_GATE_ACTION_REVISE:
				e.reportStop(ctx, state)
				state.gateRevisions[state.current]++
				if state.gateRevisions[state.current] > maxGateRevisions(gate) {
					return nil, fmt.Errorf("gate on state %s exceeded max_revisions (%d)", state.current, maxGateRevisions(gate))
				}
				state.revisionFeedback = decision.Feedback
				if target := gate.GetReviseTargetStageId(); target != "" {
					if _, ok := e.pattern.GetStates()[target]; !ok {
						return nil, fmt.Errorf("gate on state %s names unknown revise target %q", state.current, target)
					}
					state.current = target
				}
				continue
			}
		}

		done, err := e.leave(ctx, state, st, visit{signal: signal, output: output, failed: failed, reserved: reserved}, ceiling)
		if err != nil {
			return nil, err
		}
		if done {
			// A top run that is over holds no stopped child any more.
			e.dropUnheardAtEnd(ctx, state)
			return e.result(state, output, startTime), nil
		}
	}
}

// leave is everything the walk does with a state whose body has run and whose
// answer stands: it ends the run at a terminal state, keeps what the state
// worked out, routes its word, hands its words to the state after it, tells the
// host of the move and counts it against the walk's bounds. It reports true
// when the state is terminal and the run is over; an error is the walk's stop.
//
// It is the one place this is done. A walk in flight comes here after the
// body, and a walk resumed after an approved gate or a granted cost ceiling
// comes here with the answer its checkpoint kept, so a resumed run does with
// an answer exactly what an unbroken run does.
func (e *StateMachineExecutor) leave(ctx context.Context, state *machineState, st *loomv1.WorkflowState, v visit, ceiling int32) (bool, error) {
	signal, output, failed, reserved := v.signal, v.output, v.failed, v.reserved
	if st.GetTerminal() {
		return true, nil
	}

	// A state may set run state on its way out: the list of repos a round
	// will fan over, the task a cursor has reached. It rides the same JSON
	// line the signal does, because a state that has just worked something
	// out is the only thing that knows it.
	if dropped := applyVars(state, stateWords(st, output, reserved), st.GetAgent() != nil, RunVarsFromContext(ctx)); len(dropped) > 0 {
		e.orchestrator.logger.Warn("A state wrote engine variables; they were dropped",
			zap.String("workflow_id", e.workflowID), zap.String("state", state.current), zap.Strings("vars", dropped))
	}

	if _, routed := st.GetRoute()[normalizeSignal(signal)]; !routed &&
		isNested(ctx) && contains(e.pattern.GetBubbleSignals(), normalizeSignal(signal)) {
		// The scope that started this run owns this decision.
		return false, e.suspend(ctx, state, loomv1.SuspendReason_SUSPEND_REASON_BUBBLED, nil)
	}

	next, err := e.resolveTransition(ctx, state, st, state.current, signal, output)
	if err != nil && !errors.Is(err, errUnroutable) && !failed {
		// What runs on the way out — a commit after the step — failing is
		// the step failing: it escalates the same way.
		if word := e.escalationOf(ctx, state.current, st); word != "" {
			signal, output = e.escalateFailure(ctx, state, word, err)
			failed = true
			next, err = e.resolveTransition(ctx, state, st, state.current, signal, output)
		}
	}
	if err != nil {
		if errors.Is(err, errUnroutable) {
			// A stop on a word nothing routes is heard by the loop above:
			// what this step can end with goes with it, and the run's own
			// record says where it stopped and on what.
			noteEnds(state, st)
			e.orchestrator.record().StoppedOn(ctx, e.workflowID, state.current, normalizeSignal(signal), state.vars)
			return false, e.suspend(ctx, state, loomv1.SuspendReason_SUSPEND_REASON_UNROUTABLE, nil)
		}
		return false, e.suspendOnError(ctx, state, err)
	}
	next = e.leaving(state, state.current, next, signal)
	state.last = state.current

	e.takeList(state, next, stateWords(st, output, reserved))
	switch {
	case failed:
		// Read before reserved: when a hook failed, the answer is the
		// engine's escalation, whatever the state routes on.
		state.message = e.raisedHere(ctx, state.current, st) + "\n\n" + handoff(output, "")
	case st.GetDelegate() != nil:
		// A list state's output is not a seat's reply with a signal line at
		// the end: it is the record of how its children finished, and that
		// whole record is what the next state opens with.
		state.message = output
	case reserved != "":
		// A tool state that routes on its status, or a wait state: the
		// engine gave the word (okRoute, errorRoute, waitDoneRoute), so no
		// line of the output is a signal line. The whole output is what the
		// next state opens with: the rows a tool returned, the error text
		// of a call that failed, or the message a wait state was entered
		// with. Cut as a reply is cut, it would lose its last line.
		state.message = output
	case st.GetAgent() != nil && normalizeSignal(signal) == EscalateSignal && e.managersWordFor(state.current) != "":
		// A step's escalation to its machine's manager says where it came
		// from before what was said, as one raised from below does.
		state.message = e.raisedHere(ctx, state.current, st)
		if said := handoff(output, e.listField(next)); said != "" {
			state.message += "\n\n" + e.orchestrator.texts(ctx).render(TextItSaid, map[string]string{"said": said})
		}
	default:
		state.message = handoff(output, e.listField(next))
	}
	if st.GetRoute()[normalizeSignal(signal)].GetCheckpoint() {
		if err := e.edgeCheckpoint(ctx, state, next); err != nil {
			return false, e.suspendOnError(ctx, state, err)
		}
	}
	var spent float64
	for _, r := range state.allResults[state.entered:] {
		if r.Cost != nil {
			spent += r.Cost.CostUsd
		}
	}
	// Each observer gets its own copy of the vars: one that keeps the map
	// must not race with the walk's later writes.
	for _, obs := range e.orchestrator.observers() {
		obs.Transitioned(ctx, e.workflowID, state.current, normalizeSignal(signal), next, observedVars(obs, state.vars), spent)
	}
	// The visit is recorded: a stop before the next state runs has spent
	// nothing of its own.
	state.entered = len(state.allResults)
	// An escalation of such a state (a hook that failed) needs no case of
	// its own: it goes to the manager, which is an agent state and has no
	// list to walk.
	state.statusRouteInto = ""
	if reserved != "" && st.GetTool() != nil {
		// A wait state has a reserved route too, and is not a tool state
		// that failed to hand a list on: it hands on what it was given.
		state.statusRouteInto = next
	}
	state.current = next
	state.transitions++
	if state.transitions >= ceiling {
		e.orchestrator.logger.Info("State machine reached its transition ceiling",
			zap.String("state", next), zap.Int32("transitions", state.transitions))
		return false, e.suspend(ctx, state, loomv1.SuspendReason_SUSPEND_REASON_MAX_TRANSITIONS, nil)
	}
	if e.isLoopback(next) {
		state.visits[next]++ // 1 after the first re-entry, which is what ⟲ means
		if state.visits[next] >= state.transitionCeiling {
			e.orchestrator.logger.Info("State machine stalled",
				zap.String("state", next), zap.Int32("entries", state.visits[next]))
			return false, e.suspend(ctx, state, loomv1.SuspendReason_SUSPEND_REASON_MAX_TRANSITIONS, nil)
		}
	}
	return false, nil
}

// endsKey is where a step that stopped on a word nothing routes leaves what
// it can end with, on the record of its last turn.
const endsKey = "ends"

// noteEnds leaves, on the last result of the visit under way, the words the
// step can end with and where each leads.
func noteEnds(state *machineState, st *loomv1.WorkflowState) {
	if n := len(state.allResults); n > state.entered {
		last := state.allResults[n-1]
		if last.Metadata == nil {
			last.Metadata = map[string]string{}
		}
		last.Metadata[endsKey] = endsOf(st)
	}
}

// endsOf is the words a step's routes take, each with the state it leads to.
func endsOf(st *loomv1.WorkflowState) string {
	words := routeKeys(st)
	sort.Strings(words)
	ends := make([]string, 0, len(words))
	for _, word := range words {
		if next := st.GetRoute()[word].GetNextState(); next != "" {
			ends = append(ends, word+" → "+next)
		} else {
			ends = append(ends, word)
		}
	}
	return strings.Join(ends, " · ")
}

// canEndWith is the line that tells whoever hears an escalation what the step
// that raised it can end with: its own words (ends, as endsOf writes them),
// and the escalation that reaches the hearer. raisedHere and raisedText call
// it.
func canEndWith(texts engineTexts, ends string) string {
	if ends == "" {
		return texts.render(TextCanEndWithOnlyEscalate, map[string]string{"escalate": EscalateSignal})
	}
	return texts.render(TextCanEndWith, map[string]string{"ends": ends, "escalate": EscalateSignal})
}

// raisedHere is where an escalation of one of the machine's own steps came
// from, as its manager is told: the step, what it can end with, and the
// manager's word that sends the walk back to it. A step whose escalation goes
// to a manager above this machine has no word here, and the line is left out.
func (e *StateMachineExecutor) raisedHere(ctx context.Context, name string, st *loomv1.WorkflowState) string {
	texts := e.orchestrator.texts(ctx)
	routed, ok := proto.Clone(st).(*loomv1.WorkflowState)
	if !ok {
		routed = &loomv1.WorkflowState{}
	}
	delete(routed.Route, EscalateSignal)
	lines := []string{
		texts.render(TextRaisedFrom, map[string]string{"path": name}),
		canEndWith(texts, endsOf(routed)),
	}
	if word := e.managersWordFor(name); word != "" {
		lines = append(lines, texts.render(TextManagerWordHere, map[string]string{"word": word}))
	}
	return strings.Join(lines, "\n")
}

// stamp marks the results of the visit under way with what the state
// concluded, the visit it was and the state it is.
func stamp(state *machineState, signal string) {
	for _, r := range state.allResults[state.entered:] {
		if r.Metadata == nil {
			r.Metadata = map[string]string{}
		}
		r.Metadata["signal"] = signal
		// visits is incremented on the way into a state, so it already is
		// the visit number — except for the entry state, which nothing
		// moved into.
		visit := state.visits[state.current]
		if visit == 0 {
			visit = 1
		}
		r.Metadata["visit"] = fmt.Sprintf("%d", visit)
		r.Metadata["state_path"] = state.current
	}
}

// unusable is why the loop cannot use an agent step's answer, or "" when it
// can: the last line cannot be read, its word is not one of the step's, or the
// word came without what the loop's spec says it carries. A word of the step
// that nothing routes is usable — that is the step's own judgement, and stops
// the run where it stands.
func (e *StateMachineExecutor) unusable(texts engineTexts, st *loomv1.WorkflowState, signal, output string) string {
	word := normalizeSignal(signal)
	if _, routed := st.GetRoute()[word]; !routed {
		if allowed := stateVocab(st); len(allowed) > 0 && !contains(allowed, word) {
			return whyUnread(texts, output)
		}
	}
	if missing := e.missingFields(signal, output); len(missing) > 0 {
		return texts.render(TextReasonMissingFields, map[string]string{"word": strconv.Quote(word), "fields": strings.Join(missing, ", ")})
	}
	return ""
}

// whyUnread is what is wrong with a last line that gave no word of the step.
// unusable calls it; the text is the reason of the send-back turn.
func whyUnread(texts engineTexts, output string) string {
	text := signalText(output)
	if text == "" {
		return texts.render(TextReasonEmpty, nil)
	}
	if strings.HasPrefix(text, "{") {
		var payload map[string]any
		if err := json.Unmarshal([]byte(text), &payload); err != nil {
			return texts.render(TextReasonNotJSON, map[string]string{"error": err.Error()})
		}
		word, ok := payload["signal"].(string)
		if !ok {
			return texts.render(TextReasonNoSignal, nil)
		}
		return texts.render(TextReasonNotAWord, map[string]string{"word": strconv.Quote(word)})
	}
	return texts.render(TextReasonNotAWordPlain, nil)
}

// signalText is the end of an answer as the loop read it for its signal: the
// last line, or the whole JSON object that ends there.
func signalText(output string) string {
	lines := strings.Split(strings.TrimRight(output, "\n"), "\n")
	end := signalLineIndex(lines)
	if end < 0 {
		return ""
	}
	return strings.TrimSpace(strings.Join(lines[payloadStart(lines, end):end+1], "\n"))
}

// invalidResponse is what an agent is told when its answer is sent back, in
// the engine's default text.
func invalidResponse(line, reason string) string {
	return sendBackText(engineTexts{}, line, reason)
}

// sendBackText is what an agent is told when its answer is sent back
// (TextSendBack).
func sendBackText(texts engineTexts, line, reason string) string {
	return texts.render(TextSendBack, map[string]string{"line": line, "reason": reason})
}

// escalateUnusable makes an answer that is still unusable after it was sent
// back the step's escalation. The agent's answer stays in the record as it was
// given; the escalation is the engine's, recorded after it, and says what
// whoever hears it needs: the step, the line, what is wrong with it, and what
// the step said.
func (e *StateMachineExecutor) escalateUnusable(ctx context.Context, state *machineState, output, reason string) (string, string) {
	name := state.current
	texts := e.orchestrator.texts(ctx)
	said := texts.render(TextUnusableEscalation, map[string]string{"state": name, "line": signalText(output), "reason": reason})
	// What the step said is above its last line; an agent that sent only the
	// line again said it in the answer that was sent back.
	words := handoff(output, "")
	for i := len(state.allResults) - 2; words == "" && i >= state.entered; i-- {
		words = handoff(state.allResults[i].GetOutput(), "")
	}
	if words != "" {
		said += "\n" + texts.render(TextUnusableSaid, map[string]string{"said": words})
	}
	escalation := said + "\n" + `{"signal":"` + EscalateSignal + `"}`
	e.record(state, name, name, &loomv1.AgentResult{
		AgentId:         name,
		Output:          escalation,
		Metadata:        map[string]string{"state": name},
		ConfidenceScore: 1.0,
		Cost:            &loomv1.AgentExecutionCost{},
	})
	stamp(state, EscalateSignal)
	e.orchestrator.logger.Info("Unusable answer escalated",
		zap.String("state", name), zap.String("reason", reason))
	return EscalateSignal, escalation
}

// escalationOf is the word a step that could not run escalates with, or ""
// when it stops the run instead: the run was stopped, the step is the
// manager's own, or there is no manager to hear it — none in this machine and
// none above it. The word goes where the step's escalation goes: its machine's
// manager, or, unrouted, up to the nearest manager above.
func (e *StateMachineExecutor) escalationOf(ctx context.Context, name string, st *loomv1.WorkflowState) string {
	if ctx.Err() != nil || name == e.pattern.GetLogicSeat() {
		return ""
	}
	if e.managersWordFor(name) == "" && !managedAbove(ctx) {
		return ""
	}
	if st.GetDelegate() != nil {
		return EscalatedSignal
	}
	return EscalateSignal
}

// escalateFailure makes a step that could not run the step's escalation. The
// escalation is the engine's, recorded as the step's result, and says what the
// manager needs: the step, and what stopped it.
func (e *StateMachineExecutor) escalateFailure(ctx context.Context, state *machineState, word string, cause error) (string, string) {
	name := state.current
	escalation := e.orchestrator.texts(ctx).render(TextCouldNotRun, map[string]string{"state": name, "cause": cause.Error()}) +
		"\n" + `{"signal":"` + word + `"}`
	e.record(state, name, name, &loomv1.AgentResult{
		AgentId:         name,
		Output:          escalation,
		Metadata:        map[string]string{"state": name, failureKey: "true"},
		ConfidenceScore: 1.0,
		Cost:            &loomv1.AgentExecutionCost{},
	})
	stamp(state, word)
	e.orchestrator.logger.Info("Step that could not run escalated",
		zap.String("state", name), zap.Error(cause))
	return word, escalation
}

// errUnroutable marks a signal the state's route does not contain. It is not a
// failure: an unroutable signal is exactly the case a machine cannot decide and
// a human or supervising agent must.
var errUnroutable = errors.New("signal is not in the state's route")

// resolveTransition walks the edge — dismissals, hook, then the move — and
// returns the state to enter next. An edge marked checkpoint is recorded by
// leave once the edge is walked (edgeCheckpoint), not here: only then are the
// destination, the words and the list of the state being entered known.
func (e *StateMachineExecutor) resolveTransition(ctx context.Context, state *machineState, st *loomv1.WorkflowState, from, signal, output string) (string, error) {
	tr, ok := st.GetRoute()[normalizeSignal(signal)]
	if !ok {
		e.orchestrator.logger.Info("Unroutable signal",
			zap.String("state", from),
			zap.String("signal", signal),
			zap.Strings("legal", routeKeys(st)))
		return "", fmt.Errorf("%w: state %q emitted %q, legal signals are %v", errUnroutable, from, signal, routeKeys(st))
	}

	for _, name := range tr.GetDismiss() {
		// A dismiss names a conversation, and a conversation keyed by a cursor is
		// named with it: `tester-{suite}` is one surface's tester. Read literally
		// the name matches nothing, and dismissing an unknown role is a no-op by
		// design — so the seam meant to bound a per-surface conversation never
		// ended one.
		name = interpolateRun(name, map[string]string{ParamDir: e.dir}, state.vars)
		if err := e.dismiss(ctx, state, name); err != nil {
			return "", err
		}
	}

	if hook := tr.GetHook(); hook != nil {
		if _, err := e.runTool(ctx, toolAsHook, hook, from, normalizeSignal(signal), output, state.vars); err != nil {
			return "", err
		}
	}

	next := tr.GetNextState()
	// Where the child of the state this route enters takes up, when the
	// route says. Kept for that state's entry, which spends it.
	if state.vars == nil {
		state.vars = map[string]string{}
	}
	delete(state.vars, enterChildKey(next))
	if at := tr.GetEnter(); at != "" {
		state.vars[enterChildKey(next)] = at
	}
	if computed := tr.GetNextTool(); computed != nil {
		resolved, err := e.runTool(ctx, toolAsNext, computed, from, normalizeSignal(signal), output, state.vars)
		if err != nil {
			return "", err
		}
		next = signalOf(resolved.output)
	}

	// Host code is deterministic, but it is still not trusted to name a state
	// that exists — a dangling target should say so, not walk into a nil body.
	if _, ok := e.pattern.GetStates()[next]; !ok {
		return "", fmt.Errorf("state %q signal %q routes to unknown state %q", from, signal, next)
	}
	return next, nil
}

// dismiss says a role is not needed for now: its session leaves memory and its
// history stays in storage. The next entry into that role finds the history and
// resumes it, so a dismissal never costs a seat what it has already worked out.
func (e *StateMachineExecutor) dismiss(_ context.Context, state *machineState, name string) error {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil
	}
	if name == DismissAll {
		for _, ag := range e.orchestrator.registeredAgents() {
			for _, s := range ag.ListSessions() {
				if e.ownSeatSession(state, s.ID) {
					ag.DeleteSession(s.ID)
				}
			}
		}
		for k := range state.vars {
			if strings.HasPrefix(k, seatPrefix) {
				delete(state.vars, k)
			}
		}
		return nil
	}
	// A name is one conversation of this run: the one whose id is the run's id
	// and the name — `devlead`, or `tester-unit` for a seat keyed by a suite
	// (sessionID). It is matched whole. Matched as a prefix, `dev` would also
	// end `<run>-dev-<suite>`, and the conversations of any other run whose
	// id begins `<run>-dev`. The seat that holds the conversation is whichever
	// one has it: a keyed name is not an agent's id, so the agent is not looked
	// up by it. A name no seat holds is a no-op, not an error: terminal edges
	// routinely dismiss roles a given path never used.
	id := e.workflowID + "-" + name
	for _, ag := range e.orchestrator.registeredAgents() {
		for _, s := range ag.ListSessions() {
			if s.ID == id {
				ag.DeleteSession(s.ID)
			}
		}
	}
	delete(state.vars, seatKey(id))
	return nil
}

// seatPrefix opens the name of the variable that records one conversation
// this run opened for one of its own seats. The record is among the
// machine's own variables, so it goes with the checkpoint and is there after
// a resume.
const seatPrefix = ownPrefix + "seat:"

// seatKey is where the run records that it opened conversation id for a seat.
func seatKey(id string) string { return seatPrefix + id }

// noteSeat records that this run opened conversation id for agent state b.
// runAgentState calls it for every turn. A conversation a run variable names
// (session:<agent>) is not the run's, and is not recorded.
func (e *StateMachineExecutor) noteSeat(state *machineState, b *loomv1.AgentState, id string) {
	if strings.TrimSpace(state.vars[SessionVarPrefix+b.GetAgentId()]) != "" {
		return
	}
	state.vars[seatKey(id)] = "1"
}

// ownSeatSession says id is a conversation this run opened for one of its own
// seats. The run records each one (noteSeat) when a seat takes a turn in it,
// and this is an exact match on that record. dismiss calls it for DismissAll,
// and runAgentState calls it before it stamps the run's id. A match on a
// prefix such as <run>-<agent>- would also end the conversations of another
// run whose id is <run>-<agent>, and of this run's children, which end their
// own. A conversation a run variable names (session:<agent>) is not recorded,
// so it is not ended and not stamped.
func (e *StateMachineExecutor) ownSeatSession(state *machineState, id string) bool {
	return state.vars[seatKey(id)] != ""
}

// runState executes a state's body and returns the visit: its routing signal,
// its output and, for a tool state, the route key the engine gave it
// (visit.reserved).
func (e *StateMachineExecutor) runState(ctx context.Context, state *machineState, st *loomv1.WorkflowState, name string) (visit, error) {
	ctx, span := e.orchestrator.tracer.StartSpan(ctx, fmt.Sprintf("state_machine.state.%s", name))
	defer e.orchestrator.tracer.EndSpan(span)
	if span != nil {
		span.SetAttribute("state.name", name)
		span.SetAttribute("state.transition", fmt.Sprintf("%d", state.transitions))
	}

	e.orchestrator.emitProgress(WorkflowProgressEvent{
		PatternType:    "state_machine",
		WorkflowID:     e.workflowID,
		Message:        fmt.Sprintf("Entering state %s", name),
		StatePath:      []string{name},
		CurrentAgentID: stateAgentID(st, name),
		PartialResults: state.allResults,
	})

	switch body := st.GetBody().(type) {
	case *loomv1.WorkflowState_Agent:
		signal, output, err := e.runAgentState(ctx, state, st, body.Agent, name, span)
		return visit{signal: signal, output: output}, err

	case *loomv1.WorkflowState_Tool:
		return e.runToolState(ctx, state, st, body.Tool, name, span)

	case *loomv1.WorkflowState_Delegate:
		signal, output, err := e.runDelegateState(ctx, state, body.Delegate, name)
		return visit{signal: signal, output: output}, err

	case *loomv1.WorkflowState_Wait:
		return e.runWaitState(ctx, state, body.Wait, name, span)

	default:
		if st.GetTerminal() {
			// A terminal state may simply end the run.
			return visit{output: e.lastOutput(state)}, nil
		}
		return visit{}, fmt.Errorf("state %q has no body and is not terminal", name)
	}
}

// stepMarker is the first line of a state's instructions when they are sent. It
// is how a later entry tells, from the conversation itself, whether this seat
// has been given this state's instructions: it survives a restart with the
// stored history, goes with a dismissed conversation, and is absent from a
// fork's copy of another seat's states. The newline ends the name, so one
// state's marker never matches another state whose name it begins.
func stepMarker(state string) string {
	return "Step " + state + "\n\n"
}

// hostDirsKey carries the folders the host named when it started the top run
// of a tree: every absolute path among the variables that run was started
// with. They go down the tree unchanged, whatever each parent gives its
// children.
type hostDirsKey struct{}

// withHostDirs notes the host's folders, once, where the top run of a tree is
// started or resumed. A run below it finds them already noted and keeps them:
// what a parent gives a child is spelled from variables a model may have
// written, and is not the host's word.
func withHostDirs(ctx context.Context) context.Context {
	if _, noted := ctx.Value(hostDirsKey{}).([]string); noted {
		return ctx
	}
	dirs := []string{}
	for _, v := range RunVarsFromContext(ctx) {
		if filepath.IsAbs(v) {
			dirs = append(dirs, filepath.Clean(v))
		}
	}
	sort.Strings(dirs)
	return context.WithValue(ctx, hostDirsKey{}, dirs)
}

// within says dir is root or a folder beneath it. Both are absolute and clean.
func within(root, dir string) bool {
	rel, err := filepath.Rel(root, dir)
	return err == nil && filepath.IsLocal(rel)
}

// agentDir is the directory this machine's agent states work in, as its spec
// declares it: written with the run's variables, and beneath the run's own
// directory when relative. Empty when the spec declares none. A variable the
// run does not have is an error — a directory half-named is no directory.
//
// The directory is contained, by the rule a child's folder is held to
// (childDir): it is spelled with variables, and a variable may be a model's
// words. A relative directory must stay beneath the run's own. An absolute
// one must be the run's own directory, a folder the host started the run with
// (withHostDirs), or a folder beneath one of those. Anything else — a
// variable that climbs out with "..", or names "/etc" — is refused, and the
// step does not run.
func (e *StateMachineExecutor) agentDir(ctx context.Context, vars map[string]string) (string, error) {
	declared := strings.TrimSpace(e.pattern.GetAgentDir())
	if declared == "" {
		return "", nil
	}
	dir := interpolateRun(declared, map[string]string{ParamDir: e.dir, ParamRun: e.workflowID}, vars)
	if strings.ContainsAny(dir, "{}") {
		return "", fmt.Errorf("agent_dir %q names a variable this run does not have", declared)
	}
	policy := e.orchestrator.policyFor(ctx)
	if !filepath.IsAbs(dir) {
		if dir != "" && !filepath.IsLocal(dir) {
			return "", fmt.Errorf("agent_dir %q is %q, which is not under the run's folder", declared, dir)
		}
		if e.dir == "" {
			// A folder relative to nothing is relative to the server's
			// working directory: the step's shell and file tools would work
			// wherever the process started.
			return "", fmt.Errorf("agent_dir %q is %q, which is relative, and the run has no dir to place it under: give the run a dir", declared, dir)
		}
		return policy.allowDir("agent_dir", filepath.Join(e.dir, dir))
	}
	dir = filepath.Clean(dir)
	// Both sides are compared with their symlinks resolved, as allowDir
	// judges them: the run's dir was resolved by validate, so a literal path
	// written through a link (/var on macOS is /private/var) would otherwise
	// not be seen under it.
	resolved, err := resolvePath(dir)
	if err != nil {
		return "", fmt.Errorf("agent_dir %q is %q, which cannot be resolved: %w", declared, dir, err)
	}
	roots, _ := ctx.Value(hostDirsKey{}).([]string)
	if filepath.IsAbs(e.dir) {
		roots = append([]string{filepath.Clean(e.dir)}, roots...)
	}
	for _, root := range roots {
		r, err := resolvePath(root)
		if err != nil {
			continue
		}
		if within(r, resolved) {
			// The folder is where the step's tools work, so it is held to
			// the host's allowed folders too, after symlinks.
			return policy.allowDir("agent_dir", dir)
		}
	}
	return "", fmt.Errorf("agent_dir %q is %q, which is not under the run's folder or a folder the run was started with", declared, dir)
}

// seatBusyRetry is how long a step waits before trying again a seat whose
// conversation is taking a turn elsewhere.
var seatBusyRetry = 2 * time.Second

// The values of the span attribute agent.prompt_kind: what the prompt of an
// agent state's turn carries. runAgentState sets it.
const (
	// promptKindInstructions: the step's instructions, with everything that
	// goes with them (the way out, the message in flight, a person's
	// feedback, the working folder, the legal signals). Every turn that the
	// walk enters the state for carries them, the first turn of a
	// conversation and every later one.
	promptKindInstructions = "instructions"
	// promptKindSendBack: only the engine's words about an answer it sent
	// back (sendBackText). The instructions are not sent again on that turn.
	promptKindSendBack = "send_back"
)

// runAgentState takes one agent turn. This is the only body that costs tokens.
//
// The turn's span has agent.prompt_kind (promptKindInstructions or
// promptKindSendBack) and agent.session_existed: whether the seat's
// conversation was in memory or in storage before this turn. False means that
// this turn opens the conversation, after a fork when the seat has one.
func (e *StateMachineExecutor) runAgentState(ctx context.Context, state *machineState, st *loomv1.WorkflowState, b *loomv1.AgentState, name string, span *observability.Span) (string, string, error) {
	startTime := time.Now()

	ag, err := e.orchestrator.GetAgent(ctx, b.GetAgentId())
	if err != nil {
		return "", "", fmt.Errorf("state %q: %w", name, err)
	}

	sessionID := e.sessionID(b, state.vars)
	e.noteSeat(state, b, sessionID)

	// Whether this conversation has happened before, in memory or in storage,
	// decides one thing: a seat's first turn forks the conversation its fork
	// names. Reading memory alone would make every cold resume look like a
	// first turn and fork again. It does not decide the prompt.
	seen, err := ag.SessionExists(ctx, sessionID)
	if err != nil {
		return "", "", fmt.Errorf("state %q: could not check session %q: %w", name, sessionID, err)
	}
	if !seen {
		if err := e.fork(ctx, ag, b, sessionID, state.vars); err != nil {
			return "", "", fmt.Errorf("state %q: %w", name, err)
		}
	}
	// Every turn carries the step's instructions, with its item and the run's
	// variables named, and then the words the turn is for: a step never relies
	// on its conversation to know which job, and which item, this turn is.
	marker := stepMarker(name)
	prompt := marker + b.GetInstructions()
	// The machine's manager is not a step of the walk and is not told it
	// is one: its escalation is the park, and what that means is the
	// host's to say.
	if name != e.pattern.GetLogicSeat() {
		prompt = marker + withTheWayOutText(st, b.GetInstructions(), e.orchestrator.texts(ctx))
	}
	// A prompt is told where it is working and what the run has worked out, the
	// same way a tool's arguments are. Without it an agent cannot be pointed at
	// its own directory, and every child of a set would be sent to the same
	// place — which is not a prompting mistake, it is the engine failing to say
	// where the work is.
	prompt = interpolateRun(prompt, map[string]string{
		ParamDir:     e.dir,
		ParamState:   name,
		ParamMessage: state.message,
		ParamRun:     e.workflowID,
	}, state.vars)
	texts := e.orchestrator.texts(ctx)
	if state.message != "" {
		prompt = prompt + "\n\n" + texts.render(TextMessageInFlight, map[string]string{"message": state.message})
	}
	if state.revisionFeedback != "" {
		prompt = injectRevisionFeedback(prompt, state.revisionFeedback, "human reviewer")
		state.revisionFeedback = ""
	}
	// Where this machine's agents work is its spec's to say. The turn's tools
	// start there, and the step is told the same directory — one declaration,
	// enforced and stated, so the two cannot differ.
	agentDir, err := e.agentDir(ctx, state.vars)
	if err != nil {
		return "", "", fmt.Errorf("state %q: %w", name, err)
	}
	if agentDir != "" {
		ctx = shuttle.ContextWithWorkDir(ctx, agentDir)
		prompt += "\n\n" + texts.render(TextWorkingFolder, map[string]string{"dir": agentDir})
	}
	prompt += signalContractText(texts, e.pattern, st)
	// An answer sent back is the whole turn: the step has its instructions and
	// what came to it, and is told only what was wrong with what it sent. It
	// is the one turn that does not carry the instructions.
	promptKind := promptKindInstructions
	if state.sendBack != "" {
		prompt, state.sendBack = state.sendBack, ""
		promptKind = promptKindSendBack
	}

	if span != nil {
		span.SetAttribute("state.body", "agent")
		span.SetAttribute("agent.id", b.GetAgentId())
		span.SetAttribute("agent.session_id", sessionID)
		span.SetAttribute("agent.prompt_kind", promptKind)
		span.SetAttribute("agent.session_existed", seen)
	}

	// A tool the step calls can read the run's record by its id.
	ctx = WithRunID(ctx, e.workflowID)
	var response *agent.Response
	for {
		if progressCb := agent.ProgressCallbackFromContext(ctx); progressCb != nil {
			response, err = ag.ChatWithProgress(ctx, sessionID, prompt, stampedWith(progressCb, e.workflowID, name))
		} else {
			response, err = ag.Chat(ctx, sessionID, prompt)
		}
		if !errors.Is(err, agent.ErrSessionBusy) {
			break
		}
		// The seat's conversation is taking a turn elsewhere — the person
		// talking with it. Nothing is wrong, so the step waits its turn rather
		// than stopping the run.
		select {
		case <-ctx.Done():
			err = ctx.Err()
		case <-time.After(seatBusyRetry):
			continue
		}
		break
	}
	// Stamp the workflow id onto the session so cost/token roll-ups can find
	// every phase-agent session of this run with one WHERE clause — a turn that
	// failed spent money too. Idempotent on subsequent visits; a stamp error is
	// logged but not fatal. A conversation a run variable names
	// (session:<agent>) was not made by this run and can serve several runs:
	// the stamp is written once and keeps the first run, so a roll-up of a
	// later run would miss its turns there and the first run would carry
	// them. Such a conversation is not stamped; what this run spent in it is
	// in this run's results (AgentResult.cost) all the same.
	if e.workflowID != "" && e.ownSeatSession(state, sessionID) {
		if err := ag.StampSessionRunID(ctx, sessionID, e.workflowID); err != nil {
			e.orchestrator.logger.Warn("stamp run_id failed; roll-ups will miss this session",
				zap.String("session_id", sessionID),
				zap.String("run_id", e.workflowID),
				zap.Error(err))
		}
	}
	if err != nil {
		// What the turn spent before it failed is this visit's too.
		var failed *agent.TurnFailed
		if errors.As(err, &failed) {
			e.record(state, name, b.GetAgentId(), &loomv1.AgentResult{
				AgentId:    b.GetAgentId(),
				Metadata:   map[string]string{"state": name, "agent_name": ag.GetName(), "failed": "true"},
				DurationMs: time.Since(startTime).Milliseconds(),
				Cost: &loomv1.AgentExecutionCost{
					TotalTokens:  types.SafeInt32(failed.Spent.TotalTokens),
					InputTokens:  types.SafeInt32(failed.Spent.InputTokens),
					OutputTokens: types.SafeInt32(failed.Spent.OutputTokens),
					CostUsd:      failed.Spent.CostUSD,
					LlmCalls:     types.SafeInt32(failed.Calls),
				},
			})
		}
		return "", "", fmt.Errorf("state %q agent chat failed: %w", name, err)
	}

	model := ag.GetLLMModel()
	if model != "" {
		state.modelsUsed[b.GetAgentId()] = model
	}

	meta := map[string]string{"state": name, "agent_name": ag.GetName()}
	if response.Thinking != "" {
		meta["thinking"] = response.Thinking
	}
	spent := response.TurnUsage
	if spent.TotalTokens == 0 && spent.CostUSD == 0 {
		spent = response.Usage
	}
	result := &loomv1.AgentResult{
		AgentId:         b.GetAgentId(),
		Output:          response.Content,
		Metadata:        meta,
		ConfidenceScore: 1.0,
		DurationMs:      time.Since(startTime).Milliseconds(),
		// The turn's cost is every call the seat made — the reads, the tool
		// rounds, the answer — not the last one. A response built outside the
		// conversation loop carries only its single call.
		Cost: &loomv1.AgentExecutionCost{
			TotalTokens:  types.SafeInt32(spent.TotalTokens),
			InputTokens:  types.SafeInt32(spent.InputTokens),
			OutputTokens: types.SafeInt32(spent.OutputTokens),
			CostUsd:      spent.CostUSD,
			LlmCalls:     types.SafeInt32(response.TurnLLMCalls),
		},
	}
	e.record(state, name, b.GetAgentId(), result)
	return signalOf(response.Content), response.Content, nil
}

// forkParent is the conversation a seat continues: the one a run var names
// for its agent, else the one the spec says it thinks on from, by that seat's
// id in this run.
func (e *StateMachineExecutor) forkParent(b *loomv1.AgentState, vars map[string]string) string {
	if parent := strings.TrimSpace(vars[ForkVarPrefix+b.GetAgentId()]); parent != "" {
		return parent
	}
	if from := strings.TrimSpace(b.GetForkOf()); from != "" {
		return e.workflowID + "-" + from
	}
	return ""
}

// fork gives a seat that has never spoken in this run the memory of a
// conversation the run names for it. A parent that is named and does not exist
// is a cold start, not a failure: a lead run on a plan nobody groomed here has
// no architect to remember, and its brief is written to stand alone.
func (e *StateMachineExecutor) fork(ctx context.Context, ag *agent.Agent, b *loomv1.AgentState, sessionID string, vars map[string]string) error {
	parent := e.forkParent(b, vars)
	if parent == "" || parent == sessionID {
		return nil
	}
	agentID := b.GetAgentId()
	exists, err := ag.SessionExists(ctx, parent)
	if err != nil {
		return fmt.Errorf("could not check fork parent %q: %w", parent, err)
	}
	if !exists {
		e.orchestrator.logger.Info("fork parent absent; minting cold",
			zap.String("agent", agentID), zap.String("parent", parent))
		return nil
	}
	if err := ag.ForkSession(ctx, parent, sessionID); err != nil {
		return fmt.Errorf("fork %q from %q: %w", sessionID, parent, err)
	}
	e.orchestrator.logger.Info("forked",
		zap.String("agent", agentID), zap.String("session_id", sessionID), zap.String("parent", parent))
	return nil
}

// runToolState performs work that needs no judgement. It costs nothing and is
// reproducible, which is why a real process spends most of its states here.
//
// It returns the visit. A tool state routes in one of two ways
// (ToolState.route_on).
//
// On the signal, the default: the word is read from the tool's output, as an
// agent's is from its reply, and the route's keys are plain words, `ok` and
// `error` among them. A call that does not succeed returns its error, and
// the walk escalates it or parks on it.
//
// On the status (statusRouted): the engine gives the word, and does not read
// the output for one.
//
//   - A call that succeeded takes okRoute, whatever its output is.
//   - A call that failed (toolCall.failed: the tool reported failure, or the
//     executor returned an error for the call itself) takes errorRoute when
//     the route has it. The visit's output is then the error text the park
//     would have carried, and the result says that the call failed
//     (callFailedKey). With no errorRoute the error is returned, as on the
//     signal.
//   - A refusal and a run that is being stopped (toolCall.refusal) are not a
//     failed call: the error is returned whatever the route says. Two of
//     them are the engine's own. Args that it could not resolve
//     (refusalArgs): the tool did not run. An output too large for the
//     state's output_var (refusalOutputTooLarge): the tool ran and
//     succeeded, and a route that ran it again would repeat a call that
//     succeeded.
//
// A hook and a computed destination do not come here.
//
// In both modes, a state with an output_var keeps the output of a call that
// succeeded in that run variable (keepOutput).
//
// span is the state's span (runState). It gets state.route_on and
// state.reserved_route for a state that routed on its status, and
// state.output_var with state.output_var_bytes when the output was kept. For
// the engine's own two refusals it records the error and gets state.refusal;
// keepOutput adds the size and the bound. For an output too large the tool's
// span has ended as a success by then, so no other span says why the state
// stopped.
func (e *StateMachineExecutor) runToolState(ctx context.Context, state *machineState, st *loomv1.WorkflowState, t *loomv1.ToolState, name string, span *observability.Span) (visit, error) {
	startTime := time.Now()

	status := statusRouted(t)
	_, hasError := st.GetRoute()[errorRoute]
	metadata := map[string]string{"state": name, "tool": t.GetTool()}
	if status && span != nil {
		span.SetAttribute("state.route_on", routeOnStatus)
	}

	call, err := e.runTool(ctx, toolAsBody, t, name, "", state.message, state.vars)
	if err == nil {
		if err = e.keepOutput(state, t, name, call.output, metadata, span); err != nil {
			// The tool ran and succeeded, and its output cannot be kept.
			// The engine stops the state: the call did not fail.
			call = toolCall{refusal: refusalOutputTooLarge}
		}
	}
	if span != nil && (call.refusal == refusalArgs || call.refusal == refusalOutputTooLarge) {
		span.RecordError(err)
		span.SetAttribute("state.refusal", call.refusal)
	}
	var v visit
	switch {
	case err == nil && status:
		// The output is data: it is not read for a word.
		v = visit{signal: okRoute, output: call.output, reserved: okRoute}
	case err == nil:
		v = visit{signal: signalOf(call.output), output: call.output}
	case status && call.failed && hasError:
		v = visit{signal: errorRoute, output: err.Error(), reserved: errorRoute}
		metadata[callFailedKey] = "true"
		e.orchestrator.logger.Info("A tool state's call failed and took its error route",
			zap.String("workflow_id", e.workflowID),
			zap.String("state", name),
			zap.String("tool", t.GetTool()),
			zap.Error(err))
	default:
		if status && hasError && call.refusal != "" {
			// The run stops here although the state routes `error`: without
			// this line the trace alone says why the route was not taken.
			e.orchestrator.logger.Warn("A tool state's call was refused or stopped, or the engine could not make it or keep its output; its error route is for a tool that ran and failed",
				zap.String("workflow_id", e.workflowID),
				zap.String("state", name),
				zap.String("tool", t.GetTool()),
				zap.String("refusal", call.refusal),
				zap.Error(err))
		}
		return visit{}, err
	}
	if v.reserved != "" {
		metadata[reservedRouteKey] = v.reserved
		if span != nil {
			span.SetAttribute("state.reserved_route", v.reserved)
		}
	}

	e.record(state, name, name, &loomv1.AgentResult{
		AgentId:         name,
		Output:          v.output,
		Metadata:        metadata,
		ConfidenceScore: 1.0,
		DurationMs:      time.Since(startTime).Milliseconds(),
		Cost:            &loomv1.AgentExecutionCost{},
	})
	return v, nil
}

// statusRouted reports whether a tool state routes on whether its call
// succeeded (route_on: status) and not on the signal in its output.
func statusRouted(t *loomv1.ToolState) bool {
	return t.GetRouteOn() == loomv1.ToolRouteOn_TOOL_ROUTE_ON_STATUS
}

// routeOnStatus is the value of the span attribute state.route_on for a tool
// state that routes on its status, and the word the YAML key takes
// (workflowdef.RouteOnStatus).
const routeOnStatus = workflowdef.RouteOnStatus

// outputTooLargeNote ends the error of an output too large for a state's
// output_var. The stop is a park on an error, or the step's escalation to a
// manager, and both can run the state again (Resume with APPROVE or REVISE;
// the manager's word for the step). The tool then runs a second time although
// its first call succeeded, so whoever decides is told.
const outputTooLargeNote = "The tool ran and succeeded: running this state again calls it again"

// outputVarKey is the metadata key, on a tool state's result, of the run
// variable that keeps the state's output (ToolState.output_var).
const outputVarKey = "output_var"

// keepOutput writes the output of a tool state's call that succeeded to the
// run variable the state names (ToolState.output_var), and does nothing for
// a state that names none. runToolState calls it before the route is
// settled, so the state the route leads to reads the variable.
//
// The write is the engine's, not a model's. It is held to the rule that
// applyVars has for a tool state's own `vars`: it can replace a variable the
// run was started with, which an agent state's `vars` cannot. The names the
// engine itself reads are refused in the definition (checkOutputVar in
// workflowdef), before any state runs.
//
// An output larger than MaxOutputVarBytes is not stored and not cut, and the
// variable keeps what it held: the error gives the size and the bound, and
// the span gets them too (state.output_var, state.output_var_bytes,
// state.output_var_max_bytes: the size has one name, kept or not). The
// error also says that the tool ran and succeeded and that running the state
// again calls it again: a person who resumes the park, and a manager that
// sends the walk back to the state, decide that with the text in front of
// them. The engine has no way to take the state up after the call.
//
// metadata is the state's result metadata and span the state's span: both
// get the name of the variable when the output was kept.
func (e *StateMachineExecutor) keepOutput(state *machineState, t *loomv1.ToolState, name, output string, metadata map[string]string, span *observability.Span) error {
	variable := workflowdef.OutputVar(t)
	if variable == "" {
		return nil
	}
	if len(output) > MaxOutputVarBytes {
		e.orchestrator.logger.Error("A tool state's output is larger than a run variable may keep; it was not stored",
			zap.String("workflow_id", e.workflowID),
			zap.String("state", name),
			zap.String("tool", t.GetTool()),
			zap.String("output_var", variable),
			zap.Int("output_var_bytes", len(output)),
			zap.Int("output_var_max_bytes", MaxOutputVarBytes))
		if span != nil {
			span.SetAttribute("state.output_var", variable)
			span.SetAttribute("state.output_var_bytes", len(output))
			span.SetAttribute("state.output_var_max_bytes", MaxOutputVarBytes)
		}
		return fmt.Errorf("state %q tool %q: the output is %d bytes, and output_var %q keeps at most %d bytes (MaxOutputVarBytes); it was not stored. %s",
			name, t.GetTool(), len(output), variable, MaxOutputVarBytes, outputTooLargeNote)
	}
	if state.vars == nil {
		state.vars = map[string]string{}
	}
	state.vars[variable] = output
	metadata[outputVarKey] = variable
	if span != nil {
		span.SetAttribute("state.output_var", variable)
		span.SetAttribute("state.output_var_bytes", len(output))
	}
	return nil
}

// nestedSuspension carries an inner pattern's checkpoint outward so the state
// it suspended in can be recorded around it.
type nestedSuspension struct {
	state string
	inner *loomv1.WorkflowCheckpoint
}

func (n *nestedSuspension) Error() string {
	return fmt.Sprintf("nested workflow suspended in state %s", n.state)
}

// answerNested is a person's decision for a run that parked inside a child.
// The state that delegated keeps the child as it parked and is entered again:
// it takes the child up with the decision, and goes on as it does on any
// entry — the children that finished stay finished, the rest of a set runs,
// and a child that stops again is handled as a child that stops is.
func (e *StateMachineExecutor) answerNested(state *machineState, st *loomv1.WorkflowState, name string, decision *loomv1.GateDecision, inner *loomv1.WorkflowCheckpoint) error {
	if st.GetDelegate() == nil {
		return fmt.Errorf("resume: state %q does not delegate", name)
	}
	if inner == nil {
		return fmt.Errorf("resume: nested suspension in state %q has no nested checkpoint", name)
	}
	if err := e.keep(state, name, inner); err != nil {
		return fmt.Errorf("resume: %w", err)
	}
	state.answer = decision
	return nil
}

// suspendNested records the outer position around a sub-workflow's checkpoint.
func (e *StateMachineExecutor) suspendNested(ctx context.Context, state *machineState, inner *loomv1.WorkflowCheckpoint) error {
	ckpt, err := e.buildCheckpoint(ctx, state, loomv1.SuspendReason_SUSPEND_REASON_NESTED, nil)
	if err != nil {
		return err
	}
	ckpt.NestedCheckpoint = inner
	e.orchestrator.logger.Info("State machine suspended inside a nested workflow",
		zap.String("workflow_id", e.workflowID),
		zap.String("state", state.current))
	return &WorkflowSuspended{Checkpoint: ckpt}
}

// suspendOnError stops the walk at a state that could not run, keeping
// everything before it. No run ends because a step broke: a broken step is one
// more place a person or a supervising agent takes over, and what they resume is
// this state, not the run from its beginning. A live chain reached its design
// gate fifty minutes in, hit an engine defect there, and had to be paid for again
// from the first state because the error left nothing to resume.
//
// A walk that was stopped on purpose is not an error to recover from; its
// context is done, and that is reported as it is.
//
// When the park's checkpoint cannot be built (ErrRecordsTooLarge), the run
// ends on an error that wraps both the step's error and that refusal.
func (e *StateMachineExecutor) suspendOnError(ctx context.Context, state *machineState, cause error) error {
	if ctx.Err() != nil {
		return cause
	}
	e.reportStop(ctx, state)
	ckpt, err := e.buildCheckpoint(ctx, state, loomv1.SuspendReason_SUSPEND_REASON_ERROR, nil)
	if err != nil {
		// Both errors stay reachable (errors.Is): the step's error, and why
		// the park was not written (ErrRecordsTooLarge keeps its sentinel).
		return fmt.Errorf("%w (and the state could not be checkpointed: %w)", cause, err)
	}
	ckpt.Error = cause.Error()
	e.orchestrator.logger.Warn("State machine stopped at a state that could not run",
		zap.String("workflow_id", e.workflowID),
		zap.String("state", state.current),
		zap.Error(cause))
	return &WorkflowSuspended{Checkpoint: ckpt}
}

// stampedWith is a seat's progress callback that says which loop and step
// each event came from. A step inside a child loop stamps first; the loops
// above it leave its stamp alone.
func stampedWith(cb agent.ProgressCallback, runID, state string) agent.ProgressCallback {
	return func(ev agent.ProgressEvent) {
		if ev.RunID == "" {
			ev.RunID, ev.State = runID, state
		}
		cb(ev)
	}
}

// reportStop tells the observer about a visit that ended without a
// transition: the state finished — it said what it concluded — and the walk
// stopped there, at a gate, an escalation, a ceiling, or a signal it could not
// route, or a person sent it back. A state stopped part-way — its model could
// not be reached, a child it handed work to is waiting — has not finished its
// visit: nothing is reported, and what it spent is carried into the visit's
// one record when it ends.
func (e *StateMachineExecutor) reportStop(ctx context.Context, state *machineState) {
	obs, ok := e.orchestrator.observer.(StopObserver)
	if !ok || state.entered >= len(state.allResults) || unfinished(state.allResults) > 0 {
		return
	}
	var spent float64
	for _, r := range state.allResults[state.entered:] {
		if r.Cost != nil {
			spent += r.Cost.CostUsd
		}
	}
	obs.Stopped(ctx, e.workflowID, state.current, state.allResults[len(state.allResults)-1].GetMetadata()["signal"], spent)
	state.entered = len(state.allResults)
}

// unfinished is how many results at the end of a walk's record belong to a
// visit that has not finished: a state's results are stamped with it when the
// state finishes, so the unstamped tail is what a visit stopped part-way had
// spent.
func unfinished(results []*loomv1.AgentResult) int {
	n := 0
	for i := len(results) - 1; i >= 0 && results[i].GetMetadata()["state_path"] == ""; i-- {
		n++
	}
	return n
}

// suspend builds the checkpoint and returns it as the WorkflowSuspended error
// callers of ExecutePattern already handle.
func (e *StateMachineExecutor) suspend(ctx context.Context, state *machineState, reason loomv1.SuspendReason, gate *loomv1.HITLGateRequest) error {
	e.reportStop(ctx, state)
	ckpt, err := e.buildCheckpoint(ctx, state, reason, gate)
	if err != nil {
		return err
	}
	e.orchestrator.logger.Info("State machine suspended",
		zap.String("workflow_id", e.workflowID),
		zap.String("state", state.current),
		zap.String("reason", reason.String()))
	return &WorkflowSuspended{Checkpoint: ckpt}
}

// edgeCheckpoint hands the host the checkpoint of an edge marked checkpoint:
// the walk as it stands once the edge is walked, at the state the edge enters.
// leave calls it after the words and the list for that state are settled, so
// a run that dies after the edge and is taken up from this checkpoint enters
// the state with what the walk would have entered it with. The edge's hook
// and dismissals have run by then; a dismissed conversation is still in
// storage, where a resumed run finds it.
//
// The checkpoint is built only for a host that keeps it (CheckpointObserver).
// The engine keeps no checkpoint itself, so without such a host there is
// nothing to build: a build that can fail (ErrRecordsTooLarge) must not fail
// the run for a checkpoint that would be thrown away.
func (e *StateMachineExecutor) edgeCheckpoint(ctx context.Context, state *machineState, next string) error {
	keeper, ok := e.orchestrator.observer.(CheckpointObserver)
	if !ok {
		return nil
	}
	// The record is of this walk standing where it will be taken up: a copy
	// that differs only in that. buildCheckpoint copies what it reads.
	at := *state
	at.current = next
	ckpt, err := e.buildCheckpoint(ctx, &at, loomv1.SuspendReason_SUSPEND_REASON_UNSPECIFIED, nil)
	if err != nil {
		return fmt.Errorf("transition checkpoint failed: %w", err)
	}
	keeper.Checkpointed(ctx, ckpt)
	return nil
}

// buildCheckpoint is the walk as a checkpoint: where it stands, what it has
// worked out and what it has spent. Every park and every edge checkpoint is
// built here.
//
// The checkpoint is a copy. Its maps and lists are not the walk's: an edge
// checkpoint is handed to the host while the walk goes on, and a walk that
// wrote into a checkpoint already handed over would change a record the host
// believes is settled. For the same reason nothing here writes into the walk:
// the words the state was entered with go into the checkpoint's variables
// only.
func (e *StateMachineExecutor) buildCheckpoint(ctx context.Context, state *machineState, reason loomv1.SuspendReason, gate *loomv1.HITLGateRequest) (*loomv1.WorkflowCheckpoint, error) {
	vars := make(map[string]string, len(state.vars)+2)
	for k, v := range state.vars {
		vars[k] = v
	}
	// A top run's checkpoint carries its walk's records when the engine keeps
	// them (recordsVar): a resume in another process has nothing else to take
	// a stopped child up from.
	delete(vars, recordsVar)
	if !isNested(ctx) && e.orchestrator.keepsRecords() {
		saved, err := e.orchestrator.places.snapshot(walkOf(ctx), e.workflowID)
		if err != nil {
			var big *recordsTooLarge
			if errors.As(err, &big) {
				// The run fails where it would have parked, or at the edge
				// whose checkpoint a host keeps. Without this line the
				// failure is only in the error the caller gets.
				e.orchestrator.logger.Error("The checkpoint was not written: the run records are larger than a checkpoint may carry",
					zap.String("workflow_id", e.workflowID),
					zap.String("state", state.current),
					zap.String("reason", reason.String()),
					zap.Int("child_runs", big.runs),
					zap.Int("records_bytes", big.bytes),
					zap.Int("max_records_bytes", MaxRecordsBytes),
					zap.Error(err))
			}
			return nil, fmt.Errorf("the run records could not be written into the checkpoint: %w", err)
		}
		if saved != "" {
			vars[recordsVar] = saved
		}
	}
	// A park keeps the words the state it stopped at was entered with: taken
	// up from the park, the state reads them again.
	if state.message != "" {
		vars[messageKey] = state.message
	} else {
		delete(vars, messageKey)
	}
	snapshots := make([]*loomv1.CheckpointStageSnapshot, len(state.snapshots))
	for i, snap := range state.snapshots {
		snapshots[i] = proto.Clone(snap).(*loomv1.CheckpointStageSnapshot)
	}
	results := make([]*loomv1.AgentResult, len(state.allResults))
	for i, r := range state.allResults {
		results[i] = proto.Clone(r).(*loomv1.AgentResult)
	}
	models := make(map[string]string, len(state.modelsUsed))
	for k, v := range state.modelsUsed {
		models[k] = v
	}
	revisions := make(map[string]int32, len(state.gateRevisions))
	for k, v := range state.gateRevisions {
		revisions[k] = v
	}
	return &loomv1.WorkflowCheckpoint{
		CheckpointVersion:  CheckpointVersion,
		WorkflowId:         e.workflowID,
		PatternType:        "state_machine",
		StatePath:          []string{state.current},
		SuspendReason:      reason,
		StageSnapshots:     snapshots,
		AllResults:         results,
		ModelsUsed:         models,
		GateRevisionCounts: revisions,
		PendingGate:        gate,
		GrantedCostUsd:     state.costCeiling,
		GrantedTransitions: state.transitionCeiling,
		Vars:               vars,
		SharedMemory:       snapshotWorkflowMemory(ctx, e.orchestrator),
		CreatedAtMs:        time.Now().UnixMilli(),
	}, nil
}

func (e *StateMachineExecutor) result(state *machineState, output string, startTime time.Time) *loomv1.WorkflowResult {
	return &loomv1.WorkflowResult{
		PatternType:  "state_machine",
		AgentResults: state.allResults,
		MergedOutput: output,
		Metadata: map[string]string{
			"terminal_state": state.current,
			"transitions":    fmt.Sprintf("%d", state.transitions),
			"last_state":     state.last,
			"vars":           varsJSON(state.vars),
		},
		DurationMs: time.Since(startTime).Milliseconds(),
		Cost:       machineCost(state.allResults),
	}
}

// ErrNoEventLog is the reason a state machine is not walkable when one of its
// agent states names an agent built without an event log
// (agent.Agent.HasEventLog). A state machine relies on one turn at a time per
// session: a seat's step and the conversation a person holds with that seat
// share a session. That rule is the session lease, and an agent built with an
// event log holds the lease on the log's store. The engine asks for the event
// log and nothing less: an agent that holds the lease without a log
// (agent.WithSessionLeases) is refused too. validate refuses the machine
// before any state runs, at Execute and at Resume, and CanWalk reports it to a
// host. The fix is to give every agent the machine names an event log. How to
// do that is the host's to say: the refusal ends with Config.EventLogRemedy,
// or with DefaultEventLogRemedy when the host set none.
var ErrNoEventLog = errors.New("a state machine needs an event log on every agent it runs")

// DefaultEventLogRemedy is how an embedder gives an agent an event log. The
// ErrNoEventLog refusal ends with it when Config.EventLogRemedy is empty.
const DefaultEventLogRemedy = "build every agent the machine names with agent.WithEventLog"

// NotWalkable is a machine the engine will not walk as it is defined: a
// manager that cannot be seated, a seat nobody fills, a route to a state that
// is not there, an agent with no event log. Nothing of it has run. Execute,
// Resume and CanWalk return it, so a host tells a refused definition from a
// failed run with errors.As.
type NotWalkable struct{ Err error }

func (n *NotWalkable) Error() string { return n.Err.Error() }
func (n *NotWalkable) Unwrap() error { return n.Err }

// CanWalk says why a workflow cannot be walked as it is defined, without
// walking it, as a *NotWalkable; nil when it can. A host asks before it takes a run up, so a
// definition the engine would refuse is refused before the run is touched.
func (o *Orchestrator) CanWalk(ctx context.Context, pattern *loomv1.WorkflowPattern) error {
	sm := pattern.GetStateMachine()
	if sm == nil {
		return nil
	}
	if err := NewStateMachineExecutor(o, sm, pattern.GetWorkflowId()).validate(ctx); err != nil {
		return &NotWalkable{err}
	}
	return nil
}

// validate rejects a machine that cannot be walked, before anything runs.
//
// The checks that need only the definition come first, and are
// ValidateStateMachine: the YAML loader makes the same ones, so a machine
// refused here for its definition is refused at load with the same error.
// The checks after it need the host: what its policy allows, a ToolExecutor
// and its tools, and each agent and its event log.
func (e *StateMachineExecutor) validate(ctx context.Context) error {
	if err := ValidateStateMachine(e.spec); err != nil {
		return err
	}
	// The manager is seated here, when the machine is taken up — started or
	// resumed — and so for every machine at every depth: a child is taken up
	// the same way. The children it names are not read for it: how a named
	// child can end is read when the state that runs it is entered. (The
	// policy check below reads them to check them, and nothing else.)
	seated, err := seated(e.spec, nil, e.orchestrator.texts(ctx))
	if err != nil {
		return err
	}
	e.pattern = seated
	// What the host allows, checked before any state runs, at every depth: a
	// child's folder is under its parent's, but a link made inside the
	// parent's folder can lead out of it. A machine's dir is held to the
	// allowed folders whatever its source; a remote machine's tool states
	// are held to the tools the host listed.
	policy := e.orchestrator.policyFor(ctx)
	if e.dir != "" {
		dir, err := policy.placeDir(e.dir)
		if err != nil {
			return err
		}
		e.dir = dir
	}
	if err := policy.checkRemoteTools(e.pattern); err != nil {
		return err
	}
	// The children it delegates to are held to the same list now, as far as
	// their definitions can be found: a child refused only when its state
	// starts it would let the states before that one run first.
	chain, _ := ctx.Value(delegatedKey{}).([]string)
	if err := e.checkChildTools(ctx, e.pattern, policy, foundByName(ctx), chain); err != nil {
		return err
	}
	if err := validateToolCoverage(e.pattern, e.tools(ctx)); err != nil {
		return err
	}

	// Each agent the machine names must exist and have an event log. The
	// states are read in name order, so the same machine is refused for the
	// same agent each time.
	names := make([]string, 0, len(e.pattern.GetStates()))
	for name := range e.pattern.GetStates() {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		b := e.pattern.GetStates()[name].GetAgent()
		if b == nil {
			continue
		}
		ag, err := e.orchestrator.GetAgent(ctx, b.GetAgentId())
		if err != nil {
			return fmt.Errorf("state %q: %w", name, err)
		}
		if !ag.HasEventLog() {
			return fmt.Errorf("state %q: agent %q: %w; %s", name, b.GetAgentId(), ErrNoEventLog, e.orchestrator.noEventLogRemedy())
		}
	}
	// The agents the machine names are loaded by now, so an executor that
	// lends their tools (AgentTools) can say which tools it has.
	return validateToolsKnown(e.pattern, e.tools(ctx))
}

// isLoopback reports whether re-entering this state counts toward the stall
// bound. A machine that declares none is counted everywhere, which is the safe
// reading when nobody has said which states form its cycles.
func (e *StateMachineExecutor) isLoopback(name string) bool {
	declared := e.pattern.GetLoopbackStates()
	if len(declared) == 0 {
		return true
	}
	for _, s := range declared {
		if s == name {
			return true
		}
	}
	return false
}

func (e *StateMachineExecutor) maxTransitions() int32 {
	if n := e.pattern.GetMaxTransitions(); n > 0 {
		return n
	}
	return defaultMaxTransitions
}

// sessionID keys a session by role, and by suite when the state declares one.
// There is no positional component: a role visited from several states is one
// conversation, which is what lets a lead accumulate context across a cycle.
//
// The suffix is interpolated against the run, because its whole purpose is to
// name a cursor: `{suite}` is what makes one tester several conversations, one
// per surface. Read literally it is one conversation keyed "{suite}", which is
// the collapse it exists to prevent — and it read literally, in a live run, until
// this line.
//
// A seat the run was given a conversation for (SessionVarPrefix) takes its turns
// there instead: the conversation is named by whoever started the run, not
// derived from it.
func (e *StateMachineExecutor) sessionID(b *loomv1.AgentState, vars map[string]string) string {
	if own := strings.TrimSpace(vars[SessionVarPrefix+b.GetAgentId()]); own != "" {
		return own
	}
	id := e.workflowID + "-" + b.GetAgentId()
	suffix := interpolateRun(b.GetSessionKeySuffix(), map[string]string{ParamDir: e.dir}, vars)
	if suffix = strings.TrimSpace(suffix); suffix != "" {
		id += "-" + suffix
	}
	return id
}

func (e *StateMachineExecutor) record(state *machineState, stateName, agentID string, result *loomv1.AgentResult) {
	state.allResults = append(state.allResults, result)
	state.snapshots = append(state.snapshots, &loomv1.CheckpointStageSnapshot{
		AgentId:    agentID,
		FullOutput: result.Output,
	})
}

func (e *StateMachineExecutor) spend(state *machineState) float64 {
	var total float64
	for _, r := range state.allResults {
		if r.Cost != nil {
			total += r.Cost.CostUsd
		}
	}
	return total
}

// grantCost raises the walk's cost ceiling to what the run has spent plus one
// further max_cost_usd. Resume calls it for an APPROVE and for a REVISE of a
// cost-cap park. The ceiling is written into every later checkpoint as
// granted_cost_usd (buildCheckpoint), so both decisions record the same grant.
func (e *StateMachineExecutor) grantCost(state *machineState) {
	state.costCeiling = e.spend(state) + e.pattern.GetMaxCostUsd()
}

func (e *StateMachineExecutor) lastOutput(state *machineState) string {
	if len(state.snapshots) == 0 {
		return ""
	}
	return state.snapshots[len(state.snapshots)-1].FullOutput
}

// nestedKey marks a context as running inside another machine's state. Only a
// nested run bubbles: at the top there is no owning scope to bubble to.
type nestedKey struct{}

func markNested(ctx context.Context) context.Context {
	return context.WithValue(ctx, nestedKey{}, true)
}

func isNested(ctx context.Context) bool {
	v, _ := ctx.Value(nestedKey{}).(bool)
	return v
}

// managedKey marks a context as running beneath a machine with a manager, at
// any depth: a step there that cannot go on has someone above to hear it.
type managedKey struct{}

// handDown is the context a child of this machine runs in: nested, with this
// run's tool scope, and beneath a manager when this machine has one or runs
// beneath one itself.
func (e *StateMachineExecutor) handDown(ctx context.Context) context.Context {
	ctx = markNested(ctx)
	// The child inherits this run's tool scope (scopeAgents).
	ctx = withToolScope(ctx, scopeAgents(ctx, e.pattern))
	if e.pattern.GetLogicSeat() != "" {
		ctx = context.WithValue(ctx, managedKey{}, true)
	}
	return ctx
}

func managedAbove(ctx context.Context) bool {
	v, _ := ctx.Value(managedKey{}).(bool)
	return v
}

// ownWords is the part of a state's output the engine reads for variables and
// for a list: all of it for an agent or a tool state, none of it for a state
// that runs a child. A delegate state's output is the engine's record of how
// its children ended, and it ends with what a child's model said — the answer
// of the step that ended the child. That text is a model's, written for the
// child's own loop: read as this machine's signal object, its `vars` would
// write this machine's variables with no guard (the state is not an agent
// state), and its list would become a walk of this machine. What a child
// worked out stays on the child's own record.
func ownWords(st *loomv1.WorkflowState, output string) string {
	if st.GetDelegate() != nil {
		return ""
	}
	return output
}

// stateWords is what leave reads a state's variables and a list from: its
// own words (ownWords), and nothing for a tool state that routed on its
// status (reserved is the visit's reserved route, "" in every other case).
// The output of such a state is data, or the engine's report of a call that
// failed, and not a reply with a signal object at its end. A tool that
// returns rows must not write run variables, or start a walk over a list, by
// returning an object with a `vars` field or with the field a list state
// names.
func stateWords(st *loomv1.WorkflowState, output, reserved string) string {
	if reserved != "" {
		return ""
	}
	return ownWords(st, output)
}

// applyVars keeps what a state worked out on its way out: the `vars` of the
// object it ended on. The walk and Resume call it with ownWords, so a delegate
// state never reaches it with a child's text. It returns the engine's names
// (ownPrefix) that the output tried to write: no state may write them, a
// tool state included, and leave logs them.
func applyVars(state *machineState, output string, byModel bool, started map[string]string) (dropped []string) {
	payload := parseSignalPayload(output)
	raw, ok := payload["vars"].(map[string]any)
	if !ok {
		return nil
	}
	if state.vars == nil {
		state.vars = map[string]string{}
	}
	for k, v := range raw {
		if strings.HasPrefix(k, ownPrefix) {
			dropped = append(dropped, k)
			continue
		}
		if byModel && (engineKey(k) || reservedParam(k)) {
			continue
		}
		if _, set := started[k]; byModel && set {
			continue
		}
		state.vars[k] = fmt.Sprintf("%v", v)
	}
	sort.Strings(dropped)
	return dropped
}

// ErrEngineVariable is the refusal of a run started with a variable whose
// name begins with "__". Those names are the engine's notes on a walk (its
// walk id, the conversations its seats opened, its lists and budgets), and
// only the engine writes them. Execute returns it inside NotWalkable.
var ErrEngineVariable = errors.New(`a variable whose name begins with "__" is the engine's own and cannot be given to a run`)

// checkStartVars refuses a run whose starting variables (WithRunVars) name
// an engine variable. Execute calls it before validate, for a top run and for
// every child. Resume does not: a host may hand a checkpoint's variables back
// as the run's variables, and the engine's notes are taken from the
// checkpoint only (seedRunVars leaves them out).
func checkStartVars(vars map[string]string) error {
	names := make([]string, 0, len(vars))
	for k := range vars {
		if strings.HasPrefix(k, ownPrefix) {
			names = append(names, k)
		}
	}
	if len(names) == 0 {
		return nil
	}
	sort.Strings(names)
	return fmt.Errorf("run variable %q: %w", names[0], ErrEngineVariable)
}

// reservedParam is a name the engine fills itself wherever a state speaks.
// It is workflowdef.ReservedParam.
func reservedParam(k string) bool {
	return workflowdef.ReservedParam(k)
}

// engineKey is a variable a model may not write: the engine's own notes on the
// walk, and the conversation a seat is placed in. Nor may a model write a name
// the run was started with, or one the engine fills (applyVars). A tool state is the spec
// author's code and may name a seat's parent; an agent state is a model's
// words, and a model writing these could clear a child's budget or move a seat
// into someone else's conversation.
func engineKey(k string) bool {
	return strings.HasPrefix(k, "__") || strings.HasPrefix(k, SessionVarPrefix) || strings.HasPrefix(k, ForkVarPrefix)
}

// signalContractText is the engine telling a seat, at the end of every turn, which
// signals this state may end on. The legal set is the spec's knowledge; left to
// a prompt's prose it is forgotten on a resume, misremembered after a long
// turn, or never written, and each of those costs a retry or a park. It rides
// last because that is where a long prompt is read most reliably.
//
// The text is the registry's (TextSignalContract, then one TextSignalFields
// line for each signal that carries fields); the engine adds the blank line
// before it and a new line before each fields line.
func signalContractText(texts engineTexts, sm *loomv1.StateMachinePattern, st *loomv1.WorkflowState) string {
	allowed := stateVocab(st)
	if len(allowed) == 0 {
		return ""
	}
	sort.Strings(allowed)
	var b strings.Builder
	b.WriteString("\n\n")
	b.WriteString(texts.render(TextSignalContract, map[string]string{"signals": quoted(allowed)}))
	for _, sig := range allowed {
		if req, ok := sm.GetSignalFields()[sig]; ok && len(req.GetFields()) > 0 {
			b.WriteString("\n")
			b.WriteString(texts.render(TextSignalFields, map[string]string{"signal": sig, "fields": quoted(req.GetFields())}))
		}
	}
	return b.String()
}

func quoted(words []string) string {
	out := make([]string, len(words))
	for i, w := range words {
		out[i] = strconv.Quote(w)
	}
	return "[" + strings.Join(out, ", ") + "]"
}

// stateVocab is the set of signals a state may legitimately emit. A state that
// declares none is taken at its route: every signal it can produce is one it
// can act on.
//
// An agent state may always escalate. A spec says the outcomes a state can
// reach; nobody can write the ones it cannot, so the way out is not the
// author's to remember — a seat with only successes to choose from answers
// with the nearest one, and a loop whose seats can only succeed goes round
// until a ceiling stops it. This is the engine's rule, applied when the state
// runs, so it holds for every machine at every depth.
//
// It is workflowdef.StateVocab: the loader reads the same set, to refuse a
// signal_fields entry that no agent state can end with.
func stateVocab(st *loomv1.WorkflowState) []string {
	return workflowdef.StateVocab(st)
}

// EscalateSignal is what an agent state says when none of the words it was
// given is true. A state that routes it keeps its own handling; unrouted, it
// stops the run where it stands, for whoever asked for the work.
const EscalateSignal = workflowdef.EscalateSignal

// withTheWayOut adds the way out to a step's instructions, once, in the
// engine's default text.
func withTheWayOut(st *loomv1.WorkflowState, instructions string) string {
	return withTheWayOutText(st, instructions, engineTexts{})
}

// withTheWayOutText adds the way out (TextEscalateInstruction), which tells a
// step its own name and how to say it cannot do the work, to a step's
// instructions, once. Instructions that already hold the way out, or that
// already say "This step is {loom_state}.", are not given it again.
func withTheWayOutText(st *loomv1.WorkflowState, instructions string, texts engineTexts) string {
	wayOut := texts.render(TextEscalateInstruction, nil)
	switch {
	case !contains(stateVocab(st), EscalateSignal),
		strings.Contains(instructions, wayOut),
		strings.Contains(instructions, "This step is {loom_state}."):
		return instructions
	}
	return instructions + "\n\n" + wayOut
}

func contains(haystack []string, needle string) bool {
	for _, s := range haystack {
		if s == needle {
			return true
		}
	}
	return false
}

// missingFields reports which of a signal's contracted payload fields the
// state's output failed to carry. A state emits its signal as a bare word or as
// a JSON object; only the JSON form can carry fields, so a bare word is missing
// all of them.
func (e *StateMachineExecutor) missingFields(signal, output string) []string {
	req, ok := e.pattern.GetSignalFields()[normalizeSignal(signal)]
	if !ok || len(req.GetFields()) == 0 {
		return nil
	}
	payload := parseSignalPayload(output)
	var missing []string
	for _, f := range req.GetFields() {
		if v, ok := payload[f]; !ok || strings.TrimSpace(fmt.Sprintf("%v", v)) == "" {
			missing = append(missing, f)
		}
	}
	return missing
}

// SignalPayload is the object a state ended on, for callers outside the engine
// that need the fields it carries — a bounce's `problem`, a park's reason.
//
// Embedder API: no code in this repository calls it; it is kept for hosts that
// embed loom. TestSignalPayloadReadsTheObjectAStateEndedOn pins the
// contract.
func SignalPayload(output string) map[string]any { return parseSignalPayload(output) }

// parseSignalPayload reads the JSON object a state may end with. Anything else
// carries no fields.
func parseSignalPayload(output string) map[string]any {
	if payload := parseJSONObject(signalLine(output)); payload != nil {
		return payload
	}
	// A payload with a list or a nested object in it does not fit on one line,
	// and a model asked for one JSON object writes it out pretty-printed — so the
	// last line is "}" or "]}" and reading only that line finds no signal at all.
	// The state then parks as unroutable, which reads as a worker that answered
	// wrongly rather than an engine that read one line of an answer.
	return parseTrailingJSONObject(output)
}

// parseTrailingJSONObject reads a JSON object that ENDS at the output's last
// meaningful line, however many lines it spans. It grows the window upwards from
// that line and takes the first complete object, which is the innermost one that
// closes there — the signal's own object rather than some document that happens
// to enclose it.
func parseTrailingJSONObject(output string) map[string]any {
	lines := strings.Split(output, "\n")
	end := signalLineIndex(lines)
	if end < 0 || !strings.HasSuffix(strings.TrimSpace(lines[end]), "}") {
		return nil
	}
	// A signal object is small. Bounding the window keeps a long document with a
	// brace at the end from being parsed as one, and keeps the cost fixed.
	const maxSpan = 200
	for start := end; start >= 0 && end-start < maxSpan; start-- {
		if !strings.HasPrefix(strings.TrimSpace(lines[start]), "{") {
			continue
		}
		if payload := parseJSONObject(strings.Join(lines[start:end+1], "\n")); payload != nil {
			return payload
		}
	}
	return nil
}

// payloadStart is the first line of the JSON object that ends at `end`, or `end`
// itself when the signal is a bare word or a one-line object.
func payloadStart(lines []string, end int) int {
	if end < 0 || !strings.HasSuffix(strings.TrimSpace(lines[end]), "}") {
		return end
	}
	const maxSpan = 200
	for start := end; start >= 0 && end-start < maxSpan; start-- {
		if !strings.HasPrefix(strings.TrimSpace(lines[start]), "{") {
			continue
		}
		if parseJSONObject(strings.Join(lines[start:end+1], "\n")) != nil {
			return start
		}
	}
	return end
}

func parseJSONObject(s string) map[string]any {
	s = strings.TrimSpace(s)
	if !strings.HasPrefix(s, "{") {
		return nil
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(s), &payload); err != nil {
		return nil
	}
	return payload
}

// signalLine is the line carrying the routing signal: the last line that is
// neither blank nor a code fence.
//
// The fence is the whole reason this is not simply the last line. A state's
// contract is to end with its signal, and a model asked for one JSON object
// routinely wraps it in ```…``` — which made the closing fence the signal, so
// the payload never parsed and the machine routed on "```". Nothing in a loop's
// vocabulary matches that, so the state parked as unroutable and the run looked
// like a worker that had answered wrongly rather than an engine that had read
// the wrong line.
func signalLine(output string) string {
	lines := strings.Split(output, "\n")
	if i := signalLineIndex(lines); i >= 0 {
		return strings.TrimSpace(lines[i])
	}
	return ""
}

// signalLineIndex is signalLine as a position, so the handoff can be everything
// above it without the two disagreeing about where the signal starts.
func signalLineIndex(lines []string) int {
	for i := len(lines) - 1; i >= 0; i-- {
		t := strings.TrimSpace(lines[i])
		if t == "" || isCodeFence(t) {
			continue
		}
		return i
	}
	return -1
}

// isCodeFence reports a line that is only a fence — ``` or ~~~, with or without
// a language tag. A line that merely contains one is prose and is left alone.
func isCodeFence(t string) bool {
	if !strings.HasPrefix(t, "```") && !strings.HasPrefix(t, "~~~") {
		return false
	}
	return !strings.ContainsAny(strings.TrimLeft(t, "`~"), " \t")
}

// handoff is everything above the signal line: the prose a state hands to
// whichever state runs next.
func handoff(output, listField string) string {
	lines := strings.Split(strings.TrimRight(output, "\n"), "\n")
	i := signalLineIndex(lines)
	if i < 0 {
		return ""
	}
	// A pretty-printed payload spans several lines, and the signal is the whole
	// object rather than the "}" it ends on. Handing the object's own first lines
	// forward would give the next state half a JSON document as its brief.
	i = payloadStart(lines, i)
	// Everything above the signal, less the fence that was opened to hold it —
	// left in, the handoff ends on a dangling ``` that the next state reads as
	// content.
	above := lines[:i]
	for len(above) > 0 {
		t := strings.TrimSpace(above[len(above)-1])
		if t == "" || isCodeFence(t) {
			above = above[:len(above)-1]
			continue
		}
		break
	}
	message := strings.TrimSpace(strings.Join(above, "\n"))
	// A signal object carries more than its routing word. A reviewer asked to end
	// on {"signal":"deltas","deltas":[…]} puts its findings exactly there, and a
	// handoff that stops at the prose tells the next seat "four fixes are still
	// outstanding" and none of the four. What routes the walk (signal) and what
	// the run remembers (vars) are the engine's; everything else in the object
	// was written for whoever acts next.
	if carried := carriedFields(output, listField); carried != "" {
		if message != "" {
			message += "\n\n"
		}
		message += carried
	}
	return message
}

// carriedFields renders the fields of a state's signal object that are content
// rather than control.
func carriedFields(output, listField string) string {
	payload := parseSignalPayload(output)
	delete(payload, "signal")
	delete(payload, "vars")
	if listField != "" {
		// The list a seat hands the engine is the engine's; the next seat reads
		// how the walk over it ended, not the list itself.
		delete(payload, listField)
	}
	if len(payload) == 0 {
		return ""
	}
	body, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return ""
	}
	return string(body)
}

// lastNonEmptyLine is the routing signal convention: a state ends its output
// with a single routing word. Prose above it is the handoff content and is
// never parsed.
func signalOf(output string) string {
	if payload := parseSignalPayload(output); payload != nil {
		if sig, ok := payload["signal"].(string); ok {
			return sig
		}
	}
	return signalLine(output)
}

func lastNonEmptyLine(s string) string {
	lines := strings.Split(s, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if t := strings.TrimSpace(lines[i]); t != "" {
			return t
		}
	}
	return ""
}

// normalizeSignal folds the trivial differences between what a model writes
// and what a route table declares. It is workflowdef.NormalizeSignal.
func normalizeSignal(s string) string {
	return workflowdef.NormalizeSignal(s)
}

// routeKeys are the signals a state routes, in no order. It is
// workflowdef.RouteKeys.
func routeKeys(st *loomv1.WorkflowState) []string {
	return workflowdef.RouteKeys(st)
}

func stateAgentID(st *loomv1.WorkflowState, fallback string) string {
	if b := st.GetAgent(); b != nil {
		return b.GetAgentId()
	}
	return fallback
}

func machineCost(results []*loomv1.AgentResult) *loomv1.WorkflowCost {
	cost := &loomv1.WorkflowCost{AgentCostsUsd: make(map[string]float64)}
	for _, r := range results {
		if r.Cost == nil {
			continue
		}
		cost.TotalCostUsd += r.Cost.CostUsd
		cost.TotalTokens += r.Cost.TotalTokens
		cost.LlmCalls += machineResultCalls(r.Cost)
		cost.AgentCostsUsd[r.AgentId] += r.Cost.CostUsd
	}
	return cost
}

// machineResultCalls is the number of LLM calls behind one result of a state
// machine, for machineCost and spentBy. A result that states its calls (an
// agent turn, a delegated child's whole run) counts them. A result with tokens
// and no count comes from a producer that predates llm_calls and counts one,
// as resultLLMCalls does. A result with neither, such as a tool state's, made
// no LLM call and counts none.
func machineResultCalls(c *loomv1.AgentExecutionCost) int32 {
	if c.GetLlmCalls() > 0 {
		return c.GetLlmCalls()
	}
	if c.GetTotalTokens() > 0 {
		return 1
	}
	return 0
}

// nestedSignal is what a finished sub-workflow reports to the state that ran
// it. A nested machine reports the terminal state it reached — "delivered",
// "blocked" — which is the outcome the outer graph routes on. Routing on the
// inner worker's last line instead would leak the sub-workflow's private
// vocabulary into its caller's route table, so every change inside the nested
// machine would silently become a change to the machine that calls it.
//
// Other pattern types have no terminal state, so their merged output is all
// there is.
func nestedSignal(sub *loomv1.WorkflowResult) string {
	if terminal := sub.GetMetadata()["terminal_state"]; terminal != "" {
		return terminal
	}
	return lastNonEmptyLine(sub.MergedOutput)
}

// sinceResume is what a child spent after it was resumed: its whole spend
// less what it had spent when it stopped. Nil when that is nothing.
func sinceResume(whole, before *loomv1.AgentExecutionCost) *loomv1.AgentExecutionCost {
	if whole == nil {
		return nil
	}
	c := &loomv1.AgentExecutionCost{CostUsd: whole.CostUsd, TotalTokens: whole.TotalTokens, LlmCalls: whole.LlmCalls}
	if before != nil {
		c.CostUsd -= before.CostUsd
		c.TotalTokens -= before.TotalTokens
		c.LlmCalls -= before.LlmCalls
	}
	// A delta with calls but no cost or tokens (a free or unpriced model) is
	// kept: the calls were made since the resume.
	if c.CostUsd <= 0 && c.TotalTokens <= 0 && c.LlmCalls <= 0 {
		return nil
	}
	c.CostUsd = max(c.CostUsd, 0)
	c.TotalTokens = max(c.TotalTokens, 0)
	c.LlmCalls = max(c.LlmCalls, 0)
	return c
}

func nestedCost(sub *loomv1.WorkflowResult) *loomv1.AgentExecutionCost {
	if sub.Cost == nil {
		return &loomv1.AgentExecutionCost{}
	}
	return &loomv1.AgentExecutionCost{
		TotalTokens: sub.Cost.TotalTokens,
		CostUsd:     sub.Cost.TotalCostUsd,
		LlmCalls:    sub.Cost.LlmCalls,
	}
}

// leaving is the move out of a state, as the run's record must show it, and
// the state it goes to. A state that runs a child and reported that child's
// stop is entered with the answer when the walk comes back to it straight
// from the state its report went to. A state a manager sends the walk to,
// while another state waits on its answer, returns the walk to that state
// when it ends done.
func (e *StateMachineExecutor) leaving(state *machineState, from, next, signal string) string {
	if state.vars == nil {
		state.vars = map[string]string{}
	}
	if back := state.vars[returnKey(from)]; back != "" {
		delete(state.vars, returnKey(from))
		if normalizeSignal(signal) == DoneSignal && next != back {
			if _, ok := e.pattern.GetStates()[back]; ok {
				next = back
			}
		}
	}
	states := e.pattern.GetStates()
	if states[next].GetDelegate() != nil && state.vars[askedKey(next)] != "" {
		if judge := states[next].GetRoute()[EscalatedSignal].GetNextState(); judge != "" && judge == from {
			state.vars[answeringKey(next)] = "1"
		}
	}
	if seat := e.pattern.GetLogicSeat(); seat != "" && from == seat && states[next].GetDelegate() != nil {
		for name := range states {
			if name != next && state.vars[askedKey(name)] != "" {
				state.vars[returnKey(next)] = name
				break
			}
		}
	}
	return next
}
