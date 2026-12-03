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
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/observability"
	"github.com/teradata-labs/loom/pkg/shuttle"
)

// --- A parked walk keeps its records when another walk of its id ends -------

// parkPeerTools runs two walks of one id. The first walk (B) stops its
// child alpha at REVIEW; the second (A) runs through. inBReview, aListing
// and the go channels order the two walks.
type parkPeerTools struct {
	mu                  sync.Mutex
	calls               map[string]int
	inBReview, aListing chan struct{}
	bGo, aGo            chan struct{}
}

func (p *parkPeerTools) Execute(_ context.Context, name string, _ map[string]interface{}) (*shuttle.Result, error) {
	p.mu.Lock()
	p.calls[name]++
	n := p.calls[name]
	p.mu.Unlock()
	switch name {
	case "list_repos":
		if n == 2 {
			close(p.aListing)
			<-p.aGo
		}
		return &shuttle.Result{Success: true, Data: `{"signal": "listed", "repos": "alpha"}`}, nil
	case "review":
		if n == 1 {
			close(p.inBReview)
			<-p.bGo
			return &shuttle.Result{Success: true, Data: "needs a look\nhitl"}, nil
		}
		return &shuttle.Result{Success: true, Data: "review done\nreviewed"}, nil
	}
	return &shuttle.Result{Success: true, Data: name + " done\nok"}, nil
}

// parkPeerPattern is overlapPattern with a REVIEW that may also stop on
// "hitl", a word its loop does not route. Its REVIEW routes "reviewed" and
// not "ok": a tool state whose route has "ok" takes it for every output the
// route does not name (runToolState), so it would not stop on "hitl".
func parkPeerPattern() *loomv1.WorkflowPattern {
	p := overlapPattern()
	child := p.GetStateMachine().GetStates()["FAN"].GetDelegate().GetWorkflow()
	review := child.GetStateMachine().GetStates()["REVIEW"]
	review.Vocab = []string{"reviewed", "hitl"}
	review.Route = map[string]*loomv1.Transition{"reviewed": to("CHECK")}
	return p
}

func (p *parkPeerTools) count(name string) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls[name]
}

// Two walks of one id on one orchestrator. Walk B parks while walk A is in
// progress, then A runs to its terminal. B, resumed, takes its child up at
// REVIEW, where it stopped. Before, A's end dropped the records of every
// walk of the id that was not in progress, B's included: B's child then ran
// again from PREP, so PREP ran three times, and the answer was lost.
func TestAParkedWalkKeepsItsRecordsWhenAnotherWalkOfItsIDEnds(t *testing.T) {
	t.Parallel()
	tools := &parkPeerTools{calls: map[string]int{},
		inBReview: make(chan struct{}), aListing: make(chan struct{}), bGo: make(chan struct{}), aGo: make(chan struct{})}
	orch := NewOrchestrator(Config{PatternPolicy: PatternPolicy{Operator: true}, Logger: zaptest.NewLogger(t),
		Tracer: observability.NewNoOpTracer(), ToolExecutor: tools})

	var errB, errA error
	doneB, doneA := make(chan struct{}), make(chan struct{})
	go func() { defer close(doneB); _, errB = orch.ExecutePattern(context.Background(), parkPeerPattern()) }()
	waitFor(t, tools.inBReview, "walk B's child reaches REVIEW")
	go func() { defer close(doneA); _, errA = orch.ExecutePattern(context.Background(), parkPeerPattern()) }()
	waitFor(t, tools.aListing, "walk A starts fresh while B walks")
	close(tools.bGo)
	waitFor(t, doneB, "walk B parks")
	var parked *WorkflowSuspended
	require.ErrorAs(t, errB, &parked, "walk B's child stopped at REVIEW and parked the run")
	close(tools.aGo)
	waitFor(t, doneA, "walk A ends")
	require.NoError(t, errA, "walk A runs to its terminal")
	require.Equal(t, 2, tools.count("prep"), "precondition: each walk's child ran PREP once")

	_, err := orch.ResumeWorkflow(context.Background(), parkPeerPattern(), parked.Checkpoint, approve())
	require.NoError(t, err, "walk B, resumed, runs to its terminal")
	assert.Equal(t, 2, tools.count("prep"), "walk B's child must be taken up at REVIEW, not run again from PREP")
	assert.Equal(t, 3, tools.count("review"), "walk B's child runs REVIEW again when it is taken up")
}

// waitFor fails the test when ch is not closed within ten seconds.
func waitFor(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out: %s", what)
	}
}
