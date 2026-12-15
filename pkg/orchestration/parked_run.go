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
	"errors"
	"fmt"
	"strings"
	"time"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/checkpoint"
)

// ParkedRun says where and why a run parked. A host that does not keep the
// run's checkpoint reads it from the error of ExecutePattern (ParkedRunOf):
// looms serve (ExecuteWorkflow, StreamWorkflow) and its scheduler cannot
// resume a run, so they report the park and do not report a failure of
// their own. A host that keeps checkpoints takes the checkpoint from the
// *WorkflowSuspended itself.
type ParkedRun struct {
	// WorkflowID is the id of the run that parked.
	WorkflowID string
	// StatePath is the state the run waits at, for a state machine; empty
	// for a pipeline, which waits at a stage gate.
	StatePath []string
	// Reason is why the run parked.
	Reason loomv1.SuspendReason
	// Where is the engine's own sentence about the park
	// (WorkflowSuspended.Error): the place, the reason, and for a step that
	// could not run its error.
	Where string
}

// NoResumeRemedy ends the report of a parked run on a host that keeps no
// checkpoint: how the operator runs the workflow so that a park can be
// resumed.
const NoResumeRemedy = "run the workflow with `looms workflow run`, which keeps the checkpoint, and take it up with `looms workflow resume`"

// ParkedRunOf reports whether err is, or wraps, a run that parked
// (*WorkflowSuspended), and where it parked.
func ParkedRunOf(err error) (ParkedRun, bool) {
	var parked *WorkflowSuspended
	if !errors.As(err, &parked) || parked.Checkpoint == nil {
		return ParkedRun{}, false
	}
	ckpt := parked.Checkpoint
	return ParkedRun{
		WorkflowID: ckpt.GetWorkflowId(),
		StatePath:  ckpt.GetStatePath(),
		Reason:     ckpt.GetSuspendReason(),
		Where:      parked.Error(),
	}, true
}

// NotKeptText is what a host that keeps no checkpoint says about the park:
// that the run parked, where and why, that the host did not keep the
// checkpoint, and how to run the workflow so that a park can be resumed. The
// host stores it as the run's error and sends it in its refusal.
func (p ParkedRun) NotKeptText() string {
	return "workflow parked: " + p.Where +
		"; this host does not keep the checkpoint, so the run cannot be resumed here; " + NoResumeRemedy
}

// patternTypeStateMachine is WorkflowCheckpoint.pattern_type of a state
// machine's checkpoint. Only a state machine parks for a reason other than a
// gate, and only its checkpoint has a state path, a suspend reason and an
// error.
const patternTypeStateMachine = "state_machine"

// ParkPathSeparator joins the states of a park's path, the top run first
// (Park.Where). It is the separator the engine uses for the path of a step
// deep in children (raisedFrom).
const ParkPathSeparator = " › "

// Park is where and why a state machine's run stopped with a checkpoint: the
// path of states from the top run down to the run that stopped, and that
// run's own checkpoint. A run that parked because a child parked
// (SUSPEND_REASON_NESTED) holds the child's checkpoint, and a person's
// decision goes to that child, so the child's reason is the one a person
// answers.
//
// ParkOf builds it. The engine reads it to say what a REJECT rejected
// (GateRejected), and `looms workflow run` and `looms workflow resume` read it
// to say why a run parked.
type Park struct {
	// Path is the place each run stands at, the top run first: its state,
	// for a state machine; the gated stage, for a child that is a pipeline
	// or an iterative workflow.
	Path []string
	// At is the checkpoint of the run that stopped: the innermost one.
	At *loomv1.WorkflowCheckpoint
}

// ParkOf walks a state machine's checkpoint down its nested checkpoints to
// the run that stopped. It stops at a SUSPEND_REASON_NESTED checkpoint only
// when that checkpoint holds no child checkpoint.
func ParkOf(ckpt *loomv1.WorkflowCheckpoint) Park {
	p := Park{At: ckpt}
	for {
		p.Path = append(p.Path, placeIn(p.At))
		inner := p.At.GetNestedCheckpoint()
		if p.At.GetSuspendReason() != loomv1.SuspendReason_SUSPEND_REASON_NESTED || inner == nil {
			return p
		}
		p.At = inner
	}
}

// placeIn names where one run stands: its state, for a state machine; the
// gated stage, for a child that is a pipeline or an iterative workflow.
// ParkOf calls it for each run of the path.
func placeIn(ckpt *loomv1.WorkflowCheckpoint) string {
	if path := ckpt.GetStatePath(); len(path) > 0 {
		return strings.Join(path, ParkPathSeparator)
	}
	if gate := ckpt.GetPendingGate(); gate != nil {
		return fmt.Sprintf("stage %d (%s)", gate.GetStageNumber(), gate.GetStageAgentId())
	}
	return "(no state recorded)"
}

// Where is the path as one line.
func (p Park) Where() string { return strings.Join(p.Path, ParkPathSeparator) }

// IsGate reports whether the run that stopped waits at a person's gate. A
// child that is a pipeline or an iterative workflow has no suspend reason: it
// stops only at a gate.
func (p Park) IsGate() bool {
	if p.At.GetPatternType() != patternTypeStateMachine {
		return p.At.GetPendingGate() != nil
	}
	return p.At.GetSuspendReason() == loomv1.SuspendReason_SUSPEND_REASON_GATE
}

// Reason is why the run that stopped parked: SUSPEND_REASON_GATE for a
// person's gate, of a state or of a child pipeline's stage; else the suspend
// reason of that run's checkpoint.
func (p Park) Reason() loomv1.SuspendReason {
	if p.IsGate() {
		return loomv1.SuspendReason_SUSPEND_REASON_GATE
	}
	return p.At.GetSuspendReason()
}

// ParkReasonName is a short name of a reason a run parked, for a one-line
// message: "the cost ceiling", "a step that could not run", "a timer wait".
// GateRejected and
// the `looms workflow` commands say a park's reason with it.
func ParkReasonName(reason loomv1.SuspendReason) string {
	switch reason {
	case loomv1.SuspendReason_SUSPEND_REASON_GATE:
		return "a gate"
	case loomv1.SuspendReason_SUSPEND_REASON_UNROUTABLE:
		return "an unrouted signal"
	case loomv1.SuspendReason_SUSPEND_REASON_COST_CAP:
		return "the cost ceiling"
	case loomv1.SuspendReason_SUSPEND_REASON_MAX_TRANSITIONS:
		return "the transition bound"
	case loomv1.SuspendReason_SUSPEND_REASON_BUBBLED:
		return "a bubbled signal"
	case loomv1.SuspendReason_SUSPEND_REASON_ERROR:
		return "a step that could not run"
	case loomv1.SuspendReason_SUSPEND_REASON_TIMER:
		return "a timer wait"
	case loomv1.SuspendReason_SUSPEND_REASON_NESTED:
		// ParkOf stops at a NESTED checkpoint only when it holds no child
		// checkpoint.
		return "a child run that parked"
	default:
		// SUSPEND_REASON_UNSPECIFIED: a checkpoint a host kept on an edge
		// marked `checkpoint: true`. The run did not park.
		return "an edge checkpoint"
	}
}

// WalkID is the id of the walk that a state machine's top checkpoint belongs
// to, or "" for a checkpoint that has none (a pipeline's, an iterative
// workflow's, or one written before walks had ids). A top run keeps one walk
// id from its start through every resume, among its own variables, so two
// checkpoints with the same workflow ID and different walk ids are of two
// runs. `looms workflow resume` reads it to tell whether a checkpoint and the
// record stored for its workflow ID are of one run.
func WalkID(ckpt *loomv1.WorkflowCheckpoint) string {
	return checkpoint.WalkID(ckpt)
}

// ErrRunFinished is the reason Orchestrator.ResumeWorkflow refuses a record
// whose run_finished_at_ms is set: the record is the note that a run has
// finished (FinishedRecord), and it holds no position to take a run up from.
var ErrRunFinished = errors.New("the run of this record has finished")

// FinishedRecord is the note that the run of ckpt finished at finishedAt: a
// record with ckpt's workflow ID, pattern type, tenant, walk id and creation
// time, with run_finished_at_ms set, and with no position, results or
// variables of the run. A host that keeps checkpoints stores it in the place
// of the run's last checkpoint when the run has ended, so that it can refuse
// a resume of an older checkpoint of that run. `looms workflow resume` does
// so for a state machine. Orchestrator.ResumeWorkflow refuses the record
// itself (ErrRunFinished).
func FinishedRecord(ckpt *loomv1.WorkflowCheckpoint, finishedAt time.Time) *loomv1.WorkflowCheckpoint {
	record := &loomv1.WorkflowCheckpoint{
		CheckpointVersion: CheckpointVersion,
		WorkflowId:        ckpt.GetWorkflowId(),
		PatternType:       ckpt.GetPatternType(),
		TenantUserId:      ckpt.GetTenantUserId(),
		CreatedAtMs:       ckpt.GetCreatedAtMs(),
		RunFinishedAtMs:   finishedAt.UnixMilli(),
	}
	if walk := WalkID(ckpt); walk != "" {
		record.Vars = map[string]string{walkVar: walk}
	}
	return record
}
