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

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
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
