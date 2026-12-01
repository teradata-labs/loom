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

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest"
	"go.uber.org/zap/zaptest/observer"
	"google.golang.org/protobuf/proto"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/observability"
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
