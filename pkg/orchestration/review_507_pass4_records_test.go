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
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"
	"google.golang.org/protobuf/proto"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/observability"
	"github.com/teradata-labs/loom/pkg/shuttle"
)

// --- Q12 / Q-A: a stopped child's record -------------------------------------

// recordTools counts the tool calls of parkPeerPattern. The first REVIEW
// stops the child on "hitl", a word its loop does not route, so the run
// parks with the child standing on its own record at REVIEW.
type recordTools struct {
	mu    sync.Mutex
	calls map[string]int
}

func newRecordTools() *recordTools { return &recordTools{calls: map[string]int{}} }

func (p *recordTools) Execute(_ context.Context, name string, _ map[string]interface{}) (*shuttle.Result, error) {
	p.mu.Lock()
	p.calls[name]++
	n := p.calls[name]
	p.mu.Unlock()
	switch name {
	case "list_repos":
		return &shuttle.Result{Success: true, Data: `{"signal": "listed", "repos": "alpha"}`}, nil
	case "review":
		if n == 1 {
			return &shuttle.Result{Success: true, Data: "needs a look\nhitl"}, nil
		}
	}
	return &shuttle.Result{Success: true, Data: name + " done\nok"}, nil
}

func (p *recordTools) count(name string) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls[name]
}

func recordOrchestrator(t *testing.T, tools ToolExecutor) *Orchestrator {
	t.Helper()
	return NewOrchestrator(Config{PatternPolicy: PatternPolicy{Operator: true}, Logger: zaptest.NewLogger(t),
		Tracer: observability.NewNoOpTracer(), ToolExecutor: tools})
}

// parkAlpha runs parkPeerPattern on orch until it parks, and returns the
// checkpoint.
func parkAlpha(t *testing.T, orch *Orchestrator) *loomv1.WorkflowCheckpoint {
	t.Helper()
	_, err := orch.ExecutePattern(context.Background(), parkPeerPattern())
	var parked *WorkflowSuspended
	require.ErrorAs(t, err, &parked, "precondition: the child stops at REVIEW and the run parks")
	return parked.Checkpoint
}

// The reviewer's Q12 repro: walk 1 parks, walk 2 of the same id starts fresh
// and ends, walk 1 is resumed. Before, walk 2's fresh start dropped walk 1's
// records, and walk 1's child ran again from PREP (prep=3). A fresh run no
// longer drops another walk's records: walk 1's child is taken up at REVIEW.
func TestAFreshRunOfTheSameIDKeepsAParkedWalksRecords(t *testing.T) {
	t.Parallel()
	tools := newRecordTools()
	orch := recordOrchestrator(t, tools)
	ckpt := parkAlpha(t, orch)
	_, err := orch.ExecutePattern(context.Background(), parkPeerPattern())
	require.NoError(t, err, "walk 2 runs to its terminal")
	require.Equal(t, 2, tools.count("prep"), "precondition: each walk ran PREP once")
	// The checkpoint carries the records too, so the resume alone does not
	// show what the fresh run did to the engine's own: read them first.
	walk1 := withWalk(context.Background(), ckpt.GetVars()[walkVar])
	place, kept := orch.places.PlaceOf(walk1, childID(ckpt.GetWorkflowId(), "FAN", "alpha"))
	require.True(t, kept, "walk 2's fresh start and its end leave walk 1's child record in memory")
	assert.Equal(t, "REVIEW", place.At(), "walk 1's child still stands where it stopped")

	_, err = orch.ResumeWorkflow(context.Background(), parkPeerPattern(), ckpt, approve())
	require.NoError(t, err, "walk 1, resumed, runs to its terminal")
	assert.Equal(t, 2, tools.count("prep"), "walk 1's child is taken up at REVIEW, not run again from PREP")
	assert.Equal(t, 3, tools.count("review"), "walk 1's child runs REVIEW again when it is taken up")
}

// The reviewer's Q-A repro: a resume on another orchestrator (looms workflow
// resume is a new process) found no record and ran the child again from PREP.
// The checkpoint of a top run now carries its walk's records, so the child is
// taken up at REVIEW. The records are not one of the run's variables.
func TestAResumeOnAnotherOrchestratorTakesTheChildUpFromTheCheckpointsRecords(t *testing.T) {
	t.Parallel()
	tools := newRecordTools()
	ckpt := parkAlpha(t, recordOrchestrator(t, tools))
	require.Contains(t, ckpt.GetVars(), recordsVar, "the checkpoint carries the walk's records")
	require.Contains(t, ckpt.GetVars()[waitingKey("FAN")], `"alpha":"REVIEW"`, "the parent notes where its child stopped")

	result, err := recordOrchestrator(t, tools).ResumeWorkflow(context.Background(), parkPeerPattern(), ckpt, approve())
	require.NoError(t, err, "the resume on a new orchestrator runs to the terminal")
	assert.Equal(t, 1, tools.count("prep"), "the child is not run again from PREP")
	assert.Equal(t, 2, tools.count("review"), "the child is taken up at REVIEW")
	assert.NotContains(t, result.GetMetadata()["vars"], recordsVar, "the records are not a variable of the run")
}

// A resume that cannot find a stopped child's record refuses: it names the
// state, the child, its run id, the step it stopped at and the sentinel. It
// is not a park, and the child does not run again from its entry. The
// checkpoint is unchanged, so the same resume with the records works.
func TestAResumeWhoseStoppedChildHasNoRecordRefuses(t *testing.T) {
	t.Parallel()
	tools := newRecordTools()
	ckpt := parkAlpha(t, recordOrchestrator(t, tools))
	bare, ok := proto.Clone(ckpt).(*loomv1.WorkflowCheckpoint)
	require.True(t, ok, "clone the checkpoint")
	delete(bare.Vars, recordsVar)
	before := proto.Clone(bare)

	_, err := recordOrchestrator(t, tools).ResumeWorkflow(context.Background(), parkPeerPattern(), bare, approve())
	require.ErrorIs(t, err, ErrChildRecordMissing, "the resume refuses")
	var parked *WorkflowSuspended
	assert.False(t, errors.As(err, &parked), "the refusal is not a new park")
	for _, part := range []string{`state "FAN"`, `child "alpha"`, `stopped at "REVIEW"`, "not run again from its entry"} {
		assert.Contains(t, err.Error(), part, "the refusal names %s", part)
	}
	assert.Equal(t, 1, tools.count("prep"), "the child does not run again from PREP")
	assert.Equal(t, 1, tools.count("review"), "the child does not run at all")
	assert.True(t, proto.Equal(before, bare), "the resume leaves the checkpoint as it was")

	_, err = recordOrchestrator(t, tools).ResumeWorkflow(context.Background(), parkPeerPattern(), ckpt, approve())
	require.NoError(t, err, "the same resume with the records works")
	assert.Equal(t, 1, tools.count("prep"), "and still does not run PREP again")
}

// The note of a state's stopped children follows them: a child that reaches
// an outcome leaves it, and a set with no stopped child keeps none.
func TestTheWaitingNoteFollowsTheStoppedChildren(t *testing.T) {
	t.Parallel()
	tools := newRecordTools()
	orch := recordOrchestrator(t, tools)
	ckpt := parkAlpha(t, orch)
	require.NotEmpty(t, ckpt.GetVars()[waitingKey("FAN")], "precondition: the note names the stopped child")
	result, err := orch.ResumeWorkflow(context.Background(), parkPeerPattern(), ckpt, approve())
	require.NoError(t, err, "the resume ends")
	assert.False(t, strings.Contains(result.GetMetadata()["vars"], waitingPrefix), "a child that reached its terminal leaves the note")
}
