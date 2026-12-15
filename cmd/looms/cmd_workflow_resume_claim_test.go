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

package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
	"google.golang.org/protobuf/proto"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/agent"
	"github.com/teradata-labs/loom/pkg/checkpoint"
	llmtypes "github.com/teradata-labs/loom/pkg/llm/types"
	"github.com/teradata-labs/loom/pkg/observability"
	"github.com/teradata-labs/loom/pkg/orchestration"
	"github.com/teradata-labs/loom/pkg/shuttle"
)

var (
	approveDecision = &loomv1.GateDecision{Action: loomv1.GateAction_GATE_ACTION_APPROVE}
	rejectDecision  = &loomv1.GateDecision{Action: loomv1.GateAction_GATE_ACTION_REJECT}
)

// claimForTest is a claim as `looms workflow resume` makes it now, with a
// deadline two minutes on.
func claimForTest() *loomv1.ResumeClaim {
	now := time.Now().UnixMilli()
	return newResumeClaim(now, now+120_000)
}

// resumeClaimSetup is resumeGuardSetup, and it also restores --take-over
// when the test ends.
func resumeClaimSetup(t *testing.T) {
	t.Helper()
	resumeGuardSetup(t)
	orig := resumeTakeOver
	t.Cleanup(func() { resumeTakeOver = orig })
	resumeTakeOver = false
}

// gatedLLM is the scripted model of the sample with a gate in front of its
// first turn: the turn tells the test that it was reached (reached) and then
// waits until the test opens the gate (open) or the turn's context ends. A
// test holds a run inside a state with it, at a place that it knows, without
// a sleep.
type gatedLLM struct {
	noteLLM
	reached  chan struct{}
	gate     chan struct{}
	onReach  sync.Once
	openOnce sync.Once
	// deadline is the deadline of the context the first turn ran under, and
	// hasDeadline whether it had one. They are set before reached is closed.
	deadline    time.Time
	hasDeadline bool
}

func newGatedLLM() *gatedLLM {
	return &gatedLLM{reached: make(chan struct{}), gate: make(chan struct{})}
}

func (m *gatedLLM) Chat(ctx context.Context, messages []llmtypes.Message, tools []shuttle.Tool) (*llmtypes.LLMResponse, error) {
	m.onReach.Do(func() {
		m.deadline, m.hasDeadline = ctx.Deadline()
		close(m.reached)
	})
	select {
	case <-m.gate:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return m.noteLLM.Chat(ctx, messages, tools)
}

// open lets the held turn, and every later one, go on.
func (m *gatedLLM) open() { m.openOnce.Do(func() { close(m.gate) }) }

// processWith is the runtime of one `looms workflow` command whose model is
// llm.
func processWith(t *testing.T, llm agent.LLMProvider) *workflowRuntime {
	t.Helper()
	rt, err := newWorkflowRuntime()
	require.NoError(t, err, "newWorkflowRuntime")
	rt.newLLM = func() (agent.LLMProvider, string) { return llm, "scripted" }
	return rt
}

// heldResume is a resume that a test holds inside its run: the run has gone
// on from its checkpoint and waits at the first model call after it.
type heldResume struct {
	llm  *gatedLLM
	done chan struct{}
	// inside is whether the run reached the model call. It is false when
	// the resume ended before that; err then says why.
	inside bool
	err    error
}

// holdResume starts `looms workflow resume <file> <checkpoint> --approve` on
// a goroutine of its own, as a second process would be, and returns when the
// run waits at its first model call, or when the resume has ended. The test
// ends it with finish; a test that fails before that does not leave it
// waiting.
func holdResume(t *testing.T, workflowPath string, pattern *loomv1.WorkflowPattern, checkpointFile string) *heldResume {
	t.Helper()
	h := &heldResume{llm: newGatedLLM(), done: make(chan struct{})}
	rt := processWith(t, h.llm)
	t.Cleanup(func() {
		h.llm.open()
		<-h.done
	})
	go func() {
		defer close(h.done)
		defer rt.Close()
		h.err = rt.resume(workflowPath, pattern, checkpointFile, "", approveDecision)
	}()
	select {
	case <-h.llm.reached:
		h.inside = true
	case <-h.done:
	}
	return h
}

// finish lets the held run go on and returns what its resume returned.
func (h *heldResume) finish() error {
	h.llm.open()
	<-h.done
	return h.err
}

// endsWithinAMinute runs fn on a goroutine and reports whether it ended
// within a minute; done is closed when it has ended. A resume that is
// refused ends at once. One that is not refused runs the steps, and waits
// for the session that the held run uses: without the bound, a test of a
// refusal would hang when the refusal is gone.
func endsWithinAMinute(fn func()) (done <-chan struct{}, soon bool) {
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		fn()
	}()
	select {
	case <-ended:
		return ended, true
	case <-time.After(time.Minute):
		return ended, false
	}
}

// storedRecord is the record stored under workflowID for the tenant of the
// test, or nil.
func storedRecord(t *testing.T, workflowID string) *loomv1.WorkflowCheckpoint {
	t.Helper()
	var opens atomic.Int32
	var got *loomv1.WorkflowCheckpoint
	err := withCheckpointStore(context.Background(), realOpener(&opens), "", func(ctx context.Context, store checkpoint.CheckpointStore) error {
		var err error
		got, err = store.LoadCheckpoint(ctx, workflowID)
		return err
	})
	require.NoError(t, err, "read the stored record")
	return got
}

// plantClaim writes claim to the stored record of ckpt, as a command does
// that took the run up. A test that never releases it has the store of a
// command that was killed.
func plantClaim(t *testing.T, ckpt *loomv1.WorkflowCheckpoint, claim *loomv1.ResumeClaim) {
	t.Helper()
	var opens atomic.Int32
	err := withCheckpointStore(context.Background(), realOpener(&opens), ckpt.GetTenantUserId(), func(ctx context.Context, store checkpoint.CheckpointStore) error {
		claimed, err := store.(checkpoint.CheckpointClaimer).ClaimCheckpoint(ctx, checkpoint.ClaimRequest{Expected: ckpt, Claim: claim, TakeOver: true})
		if err == nil && !claimed {
			err = fmt.Errorf("the stored record is not the one of this checkpoint")
		}
		return err
	})
	require.NoError(t, err, "plant the claim of another command")
}

// otherCommandsClaim is a claim that another command made a minute ago.
// endsIn is how long it still holds from now; 0 is a claim with no end, and a
// negative value is a claim whose end has passed.
func otherCommandsClaim(endsIn time.Duration) *loomv1.ResumeClaim {
	now := time.Now()
	claim := &loomv1.ResumeClaim{
		Claimant:    "host build-7, process 4242, claim 0badc0de",
		ClaimedAtMs: now.Add(-time.Minute).UnixMilli(),
	}
	if endsIn != 0 {
		claim.ExpiresAtMs = now.Add(endsIn).UnixMilli()
	}
	return claim
}

// writeCheckpoint writes ckpt to a file of the test, as a park does.
func writeCheckpoint(t *testing.T, name string, ckpt *loomv1.WorkflowCheckpoint) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	raw, err := proto.Marshal(ckpt)
	require.NoError(t, err, "marshal %s", name)
	require.NoError(t, os.WriteFile(path, raw, 0o600), "write %s", name)
	return path
}

// plainStore is a checkpoint store that cannot claim: it has the three
// methods of checkpoint.CheckpointStore and no other, as a store written
// against that interface in another repository has.
type plainStore struct{ checkpoint.CheckpointStore }

// plainOpener is the opener of the workflow commands, with a store that
// cannot claim.
func plainOpener(ctx context.Context, userID string) (*checkpointHandle, error) {
	h, err := openCheckpointStore(ctx, observability.NewNoOpTracer(), userID)
	if err != nil {
		return nil, err
	}
	h.store = plainStore{h.store}
	return h, nil
}

// Two resumes of one checkpoint overlap: the first is inside the run (MARK
// has run, REVIEW waits for its model) when the second starts. Before the
// claim both passed the check, both ran, and MARK ran twice. Now the second
// is refused with the claimant of the first, by checkpoint file and by
// workflow ID, and changes nothing; the first parks at its second gate, and
// the record of that park carries no claim.
func TestResume_TwoResumesThatOverlap(t *testing.T) {
	resumeClaimSetup(t)
	workflowPath, marksPath := markMachine(t, true)
	dir := t.TempDir()
	first, second := filepath.Join(dir, "first.checkpoint.pb"), filepath.Join(dir, "second.checkpoint.pb")

	pattern := runUntilPark(t, workflowPath, first)
	firstCkpt, err := readCheckpointFile(first)
	require.NoError(t, err, "read the first checkpoint")
	workflowID := firstCkpt.GetWorkflowId()
	require.Nil(t, storedRecord(t, workflowID).GetResumeClaim(), "a parked run is claimed by nobody")

	rtB := workflowProcess(t)
	var errA, errByFile, errByID error
	workflowSuspendTo = second
	// The first command adopts the tenant the checkpoint records. The second
	// then reads the same tenant, and so does not write the flag variable
	// while the first command runs.
	workflowUser = firstCkpt.GetTenantUserId()
	before := time.Now().UnixMilli()

	var claim *loomv1.ResumeClaim
	var held *heldResume
	refusedAtOnce := false
	out := captureStdout(t, func() {
		held = holdResume(t, workflowPath, pattern, first)
		if !held.inside {
			return
		}
		// The first command is inside the run.
		whileHeld := storedRecord(t, workflowID)
		claim = whileHeld.GetResumeClaim()

		var secondEnded <-chan struct{}
		secondEnded, refusedAtOnce = endsWithinAMinute(func() {
			errByFile = rtB.resume(workflowPath, pattern, first, "", approveDecision)
			errByID = rtB.resume(workflowPath, pattern, "", workflowID, approveDecision)
			rtB.Close()
		})
		if refusedAtOnce {
			assert.True(t, proto.Equal(whileHeld, storedRecord(t, workflowID)), "a refused resume must not change the stored record")
			assert.Equal(t, 1, marksIn(t, marksPath), "the step after the gate ran once while the first command held the run")
		}

		errA = held.finish()
		<-secondEnded
	})
	require.True(t, held.inside, "the first resume must reach the state after MARK; it ended with: %v", held.err)
	require.True(t, refusedAtOnce, "a second resume must be refused at once while the first holds the run; it went on and ran the steps")
	llm := held.llm

	require.NotNil(t, claim, "the command that took the run up must have its claim on the stored record while it runs")
	assert.Regexp(t, fmt.Sprintf(`^host \S+, process %d, claim [0-9a-f]{8}$`, os.Getpid()), claim.GetClaimant(),
		"the claimant is the host, the process and a token")
	assert.GreaterOrEqual(t, claim.GetClaimedAtMs(), before, "the claim says when it was made")
	assert.Equal(t, claim.GetClaimedAtMs()+int64(workflowTimeout)*1000, claim.GetExpiresAtMs(), "the claim ends at the command's deadline, now plus --timeout")
	require.True(t, llm.hasDeadline, "the run has a deadline")
	assert.False(t, llm.deadline.After(time.UnixMilli(claim.GetExpiresAtMs())),
		"the run must end no later than its claim does: the run's deadline is %s and the claim ends at %s",
		llm.deadline.UTC().Format(time.RFC3339Nano), time.UnixMilli(claim.GetExpiresAtMs()).UTC().Format(time.RFC3339Nano))

	for name, refused := range map[string]error{"the checkpoint file": errByFile, "the workflow ID": errByID} {
		require.ErrorIs(t, refused, errRunClaimed, "a second resume by %s must be refused while the first holds the run", name)
		assert.ErrorContains(t, refused, "another command is resuming this run", "%s: the refusal says why", name)
		assert.ErrorContains(t, refused, claim.GetClaimant(), "%s: the refusal names the claimant", name)
		assert.ErrorContains(t, refused, "up at "+checkpointTime(claim.GetClaimedAtMs()), "%s: the refusal says since when", name)
		assert.ErrorContains(t, refused, "holds until "+checkpointTime(claim.GetExpiresAtMs()), "%s: the refusal says until when", name)
		assert.ErrorContains(t, refused, "--take-over", "%s: the refusal names the flag for a command that was killed", name)
		assert.NotErrorIs(t, refused, errCheckpointSuperseded, "%s: the checkpoint is the newest of its run", name)
	}

	require.NoError(t, errA, "the first resume goes on")
	assert.Equal(t, 1, strings.Count(out, "Resuming workflow:"), "one command took the run up")
	assert.Contains(t, out, "WORKFLOW PARKED", "the first resume parks at the second gate")
	assert.Equal(t, 1, marksIn(t, marksPath), "the step with a side effect ran once")

	secondCkpt, err := readCheckpointFile(second)
	require.NoError(t, err, "the first resume wrote the checkpoint of its park")
	assert.Nil(t, secondCkpt.GetResumeClaim(), "a checkpoint file carries no claim")
	stored := storedRecord(t, workflowID)
	assert.Equal(t, secondCkpt.GetCreatedAtMs(), stored.GetCreatedAtMs(), "the stored record is the checkpoint of the second park")
	assert.Nil(t, stored.GetResumeClaim(), "the record of a park carries no claim: the run can be taken up again")

	// The run goes on from its newest checkpoint, by its ID.
	out, err = resumeApproved(t, workflowPath, pattern, "", workflowID, filepath.Join(dir, "unused.checkpoint.pb"))
	require.NoError(t, err, "the newest checkpoint is resumed")
	assert.Contains(t, out, "WORKFLOW COMPLETED", "the run finishes")
	assert.Equal(t, 1, marksIn(t, marksPath), "MARK ran once in the whole run")
	assert.Nil(t, storedRecord(t, workflowID).GetResumeClaim(), "the note that the run finished carries no claim")
}

// A resume that does not park the run again and does not finish it releases
// its claim, so the same checkpoint can be resumed. One row for each way
// out: the timeout ended the run, the orchestrator could not start, the
// engine refused the resume.
func TestResume_AResumeThatFailsReleasesItsClaim(t *testing.T) {
	tests := []struct {
		name string
		// fail runs a resume of the first checkpoint that fails, and returns
		// its error.
		fail func(t *testing.T, workflowPath string, pattern *loomv1.WorkflowPattern, first string) error
		// wantMarks is how many times MARK had run when the resume failed;
		// orFewer allows fewer.
		wantMarks int
		orFewer   bool
	}{
		{
			name: "the timeout ended the run",
			fail: func(t *testing.T, workflowPath string, pattern *loomv1.WorkflowPattern, first string) error {
				// REVIEW waits for a model that answers only when its
				// context ends, so --timeout is what ends the run. The
				// timeout counts from the claim, so on a slow machine it
				// can end the run before MARK has run.
				workflowTimeout = 5
				rt := processWith(t, newGatedLLM())
				defer rt.Close()
				var err error
				captureStdout(t, func() { err = rt.resume(workflowPath, pattern, first, "", approveDecision) })
				workflowTimeout = 120
				assert.ErrorContains(t, err, "context deadline exceeded", "the failure is the timeout")
				return err
			},
			wantMarks: 1,
			orFewer:   true,
		},
		{
			name: "the orchestrator could not start",
			fail: func(t *testing.T, workflowPath string, pattern *loomv1.WorkflowPattern, first string) error {
				// A prompts source that the config does not know: the
				// orchestrator's prompt registry cannot be built.
				config.Prompts.Source = "no-such-source"
				defer func() { config.Prompts.Source = "" }()
				rt := workflowProcess(t)
				defer rt.Close()
				var err error
				captureStdout(t, func() { err = rt.resume(workflowPath, pattern, first, "", approveDecision) })
				assert.ErrorContains(t, err, "failed to create prompt registry", "the failure is the orchestrator's start")
				return err
			},
		},
		{
			name: "the engine refused the resume",
			fail: func(t *testing.T, workflowPath string, _ *loomv1.WorkflowPattern, first string) error {
				// The machine as it is now no longer has the state the run
				// stands in.
				raw, err := os.ReadFile(workflowPath) // #nosec G304 -- a path this test made under its own temporary directory
				require.NoError(t, err, "read the workflow file")
				edited := filepath.Join(t.TempDir(), "edited.yaml")
				require.NoError(t, os.WriteFile(edited, []byte(strings.ReplaceAll(string(raw), "WRITE", "DRAFT")), 0o600), "write the edited workflow")
				editedPattern, err := orchestration.LoadWorkflowFromYAML(edited)
				require.NoError(t, err, "load the edited workflow")
				rt := workflowProcess(t)
				defer rt.Close()
				captureStdout(t, func() { err = rt.resume(edited, editedPattern, first, "", approveDecision) })
				return err
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resumeClaimSetup(t)
			workflowPath, marksPath := markMachine(t, true)
			dir := t.TempDir()
			first, second := filepath.Join(dir, "first.checkpoint.pb"), filepath.Join(dir, "second.checkpoint.pb")
			pattern := runUntilPark(t, workflowPath, first)
			firstCkpt, err := readCheckpointFile(first)
			require.NoError(t, err, "read the first checkpoint")
			workflowID := firstCkpt.GetWorkflowId()
			workflowSuspendTo = second

			failed := tt.fail(t, workflowPath, pattern, first)

			require.Error(t, failed, "the resume must fail")
			assert.NotErrorIs(t, failed, errRunClaimed, "the resume was not refused for a claim")
			assert.NotErrorIs(t, failed, errCheckpointSuperseded, "the resume was not refused for its checkpoint")
			assert.NoFileExists(t, second, "a resume that failed wrote no checkpoint")
			if marks := marksIn(t, marksPath); tt.orFewer {
				assert.LessOrEqual(t, marks, tt.wantMarks, "how far the failed resume came, at most")
			} else {
				assert.Equal(t, tt.wantMarks, marks, "how far the failed resume came")
			}
			stored := storedRecord(t, workflowID)
			require.NotNil(t, stored, "the stored checkpoint must still be there")
			assert.Equal(t, firstCkpt.GetCreatedAtMs(), stored.GetCreatedAtMs(), "the stored checkpoint is still the first one")
			assert.Nil(t, stored.GetResumeClaim(), "a resume that failed must release its claim")

			// The same checkpoint is resumed, with no flag.
			out, err := resumeApproved(t, workflowPath, pattern, first, "", second)
			require.NoError(t, err, "the same checkpoint must be resumable after a resume that failed")
			assert.Contains(t, out, "WORKFLOW PARKED", "the run parks at its second gate")
		})
	}
}

// A command that was killed released nothing: its claim stays on the stored
// record. The run can be taken up again once the claim's end has passed, or
// at once with --take-over, and never without the flag while the claim
// holds.
func TestResume_AfterACommandWasKilled(t *testing.T) {
	tests := []struct {
		name     string
		claim    *loomv1.ResumeClaim
		takeOver bool
		// wantRefused is a text of the refusal; "" means the resume goes on.
		wantRefused string
	}{
		{name: "the claim still holds", claim: otherCommandsClaim(time.Hour), wantRefused: "holds until"},
		{name: "the claim has no end", claim: otherCommandsClaim(0), wantRefused: "has no end"},
		{name: "the claim's end has passed", claim: otherCommandsClaim(-time.Second)},
		{name: "the claim still holds, with --take-over", claim: otherCommandsClaim(time.Hour), takeOver: true},
		{name: "the claim has no end, with --take-over", claim: otherCommandsClaim(0), takeOver: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resumeClaimSetup(t)
			workflowPath, marksPath := markMachine(t, false)
			first := filepath.Join(t.TempDir(), "first.checkpoint.pb")
			pattern := runUntilPark(t, workflowPath, first)
			firstCkpt, err := readCheckpointFile(first)
			require.NoError(t, err, "read the first checkpoint")
			workflowID := firstCkpt.GetWorkflowId()
			plantClaim(t, firstCkpt, tt.claim)
			held := storedRecord(t, workflowID)
			resumeTakeOver = tt.takeOver

			out, err := resumeApproved(t, workflowPath, pattern, first, "", filepath.Join(t.TempDir(), "unused.checkpoint.pb"))

			if tt.wantRefused != "" {
				require.ErrorIs(t, err, errRunClaimed, "a claim that holds is never overridden without --take-over")
				assert.ErrorContains(t, err, tt.claim.GetClaimant(), "the refusal names the claimant")
				assert.ErrorContains(t, err, tt.wantRefused, "the refusal says until when the claim holds")
				assert.ErrorContains(t, err, "--take-over", "the refusal names the flag")
				assert.NotContains(t, out, "Resuming workflow", "nothing ran")
				assert.Equal(t, 0, marksIn(t, marksPath), "the step after the gate did not run")
				assert.True(t, proto.Equal(held, storedRecord(t, workflowID)), "a refused resume must not change the stored record")
				return
			}
			require.NoError(t, err, "the run must be taken up")
			assert.Contains(t, out, "WORKFLOW COMPLETED", "the run finishes")
			assert.Equal(t, 1, marksIn(t, marksPath), "the step after the gate ran")
			stored := storedRecord(t, workflowID)
			assert.NotZero(t, stored.GetRunFinishedAtMs(), "the note that the run finished is stored")
			assert.Nil(t, stored.GetResumeClaim(), "the note carries no claim, the killed command's included")
		})
	}
}

// A rejection claims the run as every decision does. While another command
// holds the run, a rejection is refused with the same text and does not end
// the record of the run: that command's steps are running. With --take-over,
// or with no claim, it ends the run.
func TestResume_RejectOfAClaimedRun(t *testing.T) {
	tests := []struct {
		name        string
		claim       *loomv1.ResumeClaim // nil plants none
		takeOver    bool
		wantRefused bool
	}{
		{name: "another command holds the run", claim: otherCommandsClaim(time.Hour), wantRefused: true},
		{name: "another command holds the run with no end", claim: otherCommandsClaim(0), wantRefused: true},
		{name: "another command holds the run, with --take-over", claim: otherCommandsClaim(time.Hour), takeOver: true},
		{name: "the other command's claim has ended", claim: otherCommandsClaim(-time.Second)},
		{name: "nobody holds the run"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resumeClaimSetup(t)
			migrateWorkflowStorage(t)
			workflowPath, _ := markMachine(t, false)
			pattern, err := orchestration.LoadWorkflowFromYAML(workflowPath)
			require.NoError(t, err, "load the workflow")
			const id = "machine-reject-claimed"
			parked := machineRecord(id, "w1", 2000)
			saveStored(t, parked)
			parkedPath := writeCheckpoint(t, "parked.pb", parked)
			if tt.claim != nil {
				plantClaim(t, parked, tt.claim)
			}
			held := storedRecord(t, id)
			resumeTakeOver = tt.takeOver

			rt := workflowProcess(t)
			defer rt.Close()
			var resumeErr error
			out := captureStdout(t, func() { resumeErr = rt.resume(workflowPath, pattern, parkedPath, "", rejectDecision) })

			stored := storedRecord(t, id)
			if tt.wantRefused {
				require.ErrorIs(t, resumeErr, errRunClaimed, "a rejection of a run that another command holds must be refused")
				assert.ErrorContains(t, resumeErr, "another command is resuming this run", "the refusal has the text of a refused resume")
				assert.ErrorContains(t, resumeErr, tt.claim.GetClaimant(), "the refusal names the claimant")
				assert.NotContains(t, out, "Workflow rejected", "the command must not report that it ended the run")
				assert.Zero(t, stored.GetRunFinishedAtMs(), "the refused rejection must not end the record of the run")
				assert.True(t, proto.Equal(held, stored), "the refused rejection must not change the stored record")
				return
			}
			require.NoError(t, resumeErr, "the rejection ends the run")
			assert.Contains(t, out, "Workflow rejected", "the command says that the run was rejected")
			assert.NotZero(t, stored.GetRunFinishedAtMs(), "a rejected run has finished")
			assert.Nil(t, stored.GetResumeClaim(), "the note that the run finished carries no claim")
		})
	}
}

// With --timeout 0 the command has no deadline, and its claim has no end:
// it holds until the run parks again or finishes, and a second resume is
// refused however long that takes.
func TestResume_TimeoutZeroClaimsWithNoEnd(t *testing.T) {
	resumeClaimSetup(t)
	workflowPath, marksPath := markMachine(t, true)
	dir := t.TempDir()
	first, second := filepath.Join(dir, "first.checkpoint.pb"), filepath.Join(dir, "second.checkpoint.pb")
	pattern := runUntilPark(t, workflowPath, first)
	firstCkpt, err := readCheckpointFile(first)
	require.NoError(t, err, "read the first checkpoint")
	workflowID := firstCkpt.GetWorkflowId()

	rtB := workflowProcess(t)
	var errA, errB error
	workflowSuspendTo = second
	workflowUser = firstCkpt.GetTenantUserId()
	workflowTimeout = 0

	var claim *loomv1.ResumeClaim
	var held *heldResume
	refusedAtOnce := false
	captureStdout(t, func() {
		held = holdResume(t, workflowPath, pattern, first)
		if !held.inside {
			return
		}
		claim = storedRecord(t, workflowID).GetResumeClaim()
		var secondEnded <-chan struct{}
		secondEnded, refusedAtOnce = endsWithinAMinute(func() {
			errB = rtB.resume(workflowPath, pattern, first, "", approveDecision)
			rtB.Close()
		})
		errA = held.finish()
		<-secondEnded
	})
	require.True(t, held.inside, "the first resume must reach the state after MARK; it ended with: %v", held.err)
	require.True(t, refusedAtOnce, "a second resume must be refused at once while the claim with no end holds; it went on and ran the steps")
	llm := held.llm

	require.NotNil(t, claim, "the command claims the run with --timeout 0 too")
	assert.False(t, llm.hasDeadline, "with --timeout 0 the run has no deadline")
	assert.NotZero(t, claim.GetClaimedAtMs(), "the claim says when it was made")
	assert.Zero(t, claim.GetExpiresAtMs(), "with --timeout 0 the claim has no end")
	require.ErrorIs(t, errB, errRunClaimed, "a second resume is refused while the claim with no end holds")
	assert.ErrorContains(t, errB, "has no end", "the refusal says that the claim has no end")
	require.NoError(t, errA, "the first resume goes on")
	assert.Equal(t, 1, marksIn(t, marksPath), "the step with a side effect ran once")
	assert.Nil(t, storedRecord(t, workflowID).GetResumeClaim(), "the park ends the claim with no end")
}

// TestTakeUpRun_Claims has one row per case of the claim: what is claimed,
// what is refused, and what is left alone.
func TestTakeUpRun_Claims(t *testing.T) {
	const id = "machine-1"
	finished := func(of *loomv1.WorkflowCheckpoint) *loomv1.WorkflowCheckpoint {
		return orchestration.FinishedRecord(of, time.UnixMilli(of.GetCreatedAtMs()+5000))
	}
	withClaim := func(ckpt *loomv1.WorkflowCheckpoint, claim *loomv1.ResumeClaim) *loomv1.WorkflowCheckpoint {
		ckpt.ResumeClaim = claim
		return ckpt
	}
	tests := []struct {
		name     string
		ckpt     *loomv1.WorkflowCheckpoint
		stored   *loomv1.WorkflowCheckpoint // nil stores nothing
		takeOver bool
		// wantClaimed: the claim is on the stored record afterwards.
		wantClaimed bool
		// wantRefused is the refusal; nil means the resume goes on.
		wantRefused error
		// wantText is a text of the refusal.
		wantText string
	}{
		{name: "the stored checkpoint is this one", ckpt: machineRecord(id, "w1", 1000), stored: machineRecord(id, "w1", 1000), wantClaimed: true},
		{name: "nothing is stored: nothing to claim", ckpt: machineRecord(id, "w1", 1000)},
		{name: "an older checkpoint of the run is stored: not this one", ckpt: machineRecord(id, "w1", 2000), stored: machineRecord(id, "w1", 1000)},
		{name: "a checkpoint of another run is stored: not this one", ckpt: machineRecord(id, "w1", 1000), stored: machineRecord(id, "w2", 1000)},
		{name: "another command holds the run", ckpt: machineRecord(id, "w1", 1000),
			stored:      withClaim(machineRecord(id, "w1", 1000), otherCommandsClaim(time.Hour)),
			wantRefused: errRunClaimed, wantText: "host build-7, process 4242, claim 0badc0de took the run of workflow ID machine-1 up at"},
		{name: "another command holds the run with no end", ckpt: machineRecord(id, "w1", 1000),
			stored:      withClaim(machineRecord(id, "w1", 1000), otherCommandsClaim(0)),
			wantRefused: errRunClaimed, wantText: "its claim has no end"},
		{name: "the other command's claim has ended", ckpt: machineRecord(id, "w1", 1000),
			stored: withClaim(machineRecord(id, "w1", 1000), otherCommandsClaim(-time.Second)), wantClaimed: true},
		{name: "--take-over replaces a claim that holds", ckpt: machineRecord(id, "w1", 1000),
			stored: withClaim(machineRecord(id, "w1", 1000), otherCommandsClaim(time.Hour)), takeOver: true, wantClaimed: true},
		{name: "--take-over does not resume a finished run", ckpt: machineRecord(id, "w1", 1000), stored: finished(machineRecord(id, "w1", 2000)),
			takeOver: true, wantRefused: errCheckpointSuperseded, wantText: "finished"},
		{name: "--take-over does not resume an older checkpoint", ckpt: machineRecord(id, "w1", 1000), stored: machineRecord(id, "w1", 2000),
			takeOver: true, wantRefused: errCheckpointSuperseded, wantText: "newer checkpoint"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			isolateWorkflowStorage(t)
			migrateWorkflowStorage(t)
			if tt.stored != nil {
				saveStored(t, tt.stored)
			}
			var opens atomic.Int32
			claim := claimForTest()

			claimed, err := takeUpRun(context.Background(), realOpener(&opens), "machine.yaml", tt.ckpt, claim, tt.takeOver)

			assert.Equal(t, tt.wantClaimed, claimed, "whether the run was claimed")
			stored := storedRecord(t, id)
			if tt.wantClaimed {
				require.NoError(t, err, "the resume must go on")
				assert.True(t, proto.Equal(claim, stored.GetResumeClaim()), "the stored record carries this command's claim")
				return
			}
			assert.True(t, proto.Equal(tt.stored, stored), "a claim that was not made must leave the stored record as it was")
			if tt.wantRefused == nil {
				require.NoError(t, err, "the resume must go on, unclaimed")
				return
			}
			require.ErrorIs(t, err, tt.wantRefused, "the resume must be refused")
			assert.ErrorContains(t, err, tt.wantText, "the refusal says why")
		})
	}
}

// With a store that cannot claim, the command only reads the stored record,
// as it did before there was a claim: an older checkpoint and a finished run
// are refused, nothing is written, and two commands that take one checkpoint
// up both pass. A whole resume works on such a store.
func TestTakeUpRun_AStoreThatCannotClaim(t *testing.T) {
	const id = "machine-1"
	finished := orchestration.FinishedRecord(machineRecord(id, "w1", 2000), time.UnixMilli(7000))
	tests := []struct {
		name        string
		ckpt        *loomv1.WorkflowCheckpoint
		stored      *loomv1.WorkflowCheckpoint
		wantRefused string
	}{
		{name: "nothing is stored", ckpt: machineRecord(id, "w1", 1000)},
		{name: "the stored checkpoint is this one", ckpt: machineRecord(id, "w1", 1000), stored: machineRecord(id, "w1", 1000)},
		{name: "the stored checkpoint of the run is newer", ckpt: machineRecord(id, "w1", 1000), stored: machineRecord(id, "w1", 2000), wantRefused: "newer checkpoint"},
		{name: "the run finished", ckpt: machineRecord(id, "w1", 1000), stored: finished, wantRefused: "finished"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			isolateWorkflowStorage(t)
			migrateWorkflowStorage(t)
			if tt.stored != nil {
				saveStored(t, tt.stored)
			}
			// Two commands, one after the other: with no claim, the first
			// leaves nothing that the second could be refused for.
			for _, command := range []string{"the first command", "the second command"} {
				claimed, err := takeUpRun(context.Background(), plainOpener, "machine.yaml", tt.ckpt, claimForTest(), false)
				assert.False(t, claimed, "%s: a store that cannot claim claims nothing", command)
				if tt.wantRefused == "" {
					require.NoError(t, err, "%s: the resume must go on", command)
				} else {
					require.ErrorIs(t, err, errCheckpointSuperseded, "%s: the checkpoint must be refused", command)
					assert.ErrorContains(t, err, tt.wantRefused, "%s: the refusal says why", command)
				}
				assert.True(t, proto.Equal(tt.stored, storedRecord(t, id)), "%s: the stored record must be as it was", command)
			}
		})
	}

	t.Run("a whole resume", func(t *testing.T) {
		resumeClaimSetup(t)
		workflowPath, marksPath := markMachine(t, false)
		first := filepath.Join(t.TempDir(), "first.checkpoint.pb")
		pattern := runUntilPark(t, workflowPath, first)
		firstCkpt, err := readCheckpointFile(first)
		require.NoError(t, err, "read the first checkpoint")

		rt := workflowProcess(t)
		defer rt.Close()
		rt.openCheckpoints = plainOpener
		out := captureStdout(t, func() { err = rt.resume(workflowPath, pattern, first, "", approveDecision) })
		require.NoError(t, err, "the resume goes on")
		assert.Contains(t, out, "WORKFLOW COMPLETED", "the run finishes")
		assert.Equal(t, 1, marksIn(t, marksPath), "the step after the gate ran")
		assert.NotZero(t, storedRecord(t, firstCkpt.GetWorkflowId()).GetRunFinishedAtMs(), "the note that the run finished is stored, as before")

		captureStdout(t, func() { err = rt.resume(workflowPath, pattern, first, "", approveDecision) })
		require.ErrorIs(t, err, errCheckpointSuperseded, "a resume of the finished run is refused, as before")
	})
}

// releaseRunClaim removes this command's claim and no other, and says what
// a release that failed means.
func TestReleaseRunClaim(t *testing.T) {
	const id = "machine-1"
	t.Run("this command's claim is removed", func(t *testing.T) {
		isolateWorkflowStorage(t)
		migrateWorkflowStorage(t)
		ckpt := machineRecord(id, "w1", 1000)
		saveStored(t, ckpt)
		var opens atomic.Int32
		claim := claimForTest()
		claimed, err := takeUpRun(context.Background(), realOpener(&opens), "machine.yaml", ckpt, claim, false)
		require.NoError(t, err, "claim the run")
		require.True(t, claimed, "the run is claimed")

		releaseRunClaim(context.Background(), realOpener(&opens), rtLogger(t), ckpt, claim)

		assert.True(t, proto.Equal(ckpt, storedRecord(t, id)), "the stored record is the checkpoint again, with no claim")
	})

	t.Run("a claim that another command took over is left alone", func(t *testing.T) {
		isolateWorkflowStorage(t)
		migrateWorkflowStorage(t)
		ckpt := machineRecord(id, "w1", 1000)
		saveStored(t, ckpt)
		var opens atomic.Int32
		mine, theirs := claimForTest(), claimForTest()
		require.NotEqual(t, mine.GetClaimant(), theirs.GetClaimant(), "two commands of one process still have two claimant texts")
		_, err := takeUpRun(context.Background(), realOpener(&opens), "machine.yaml", ckpt, mine, false)
		require.NoError(t, err, "the first command claims the run")
		claimed, err := takeUpRun(context.Background(), realOpener(&opens), "machine.yaml", ckpt, theirs, true)
		require.NoError(t, err, "the second command takes the run over")
		require.True(t, claimed, "the take-over is written")

		releaseRunClaim(context.Background(), realOpener(&opens), rtLogger(t), ckpt, mine)

		assert.True(t, proto.Equal(theirs, storedRecord(t, id).GetResumeClaim()), "the claim of the command that took over must still be there")
	})

	t.Run("a release that fails is logged with what it means", func(t *testing.T) {
		isolateWorkflowStorage(t)
		core, logs := observer.New(zapcore.WarnLevel)
		down := func(context.Context, string) (*checkpointHandle, error) { return nil, assert.AnError }
		claim := claimForTest()

		releaseRunClaim(context.Background(), down, zap.New(core), machineRecord(id, "w1", 1000), claim)

		require.Equal(t, 1, logs.Len(), "one warning")
		entry := logs.All()[0]
		assert.Contains(t, entry.Message, "failed to release this command's claim", "the warning says what failed")
		assert.Contains(t, entry.Message, "--take-over", "the warning says what the next resume needs")
		fields := entry.ContextMap()
		assert.Equal(t, id, fields["workflow_id"], "the warning names the run")
		assert.Equal(t, claim.GetClaimant(), fields["claimant"], "the warning names the claim")
		assert.Equal(t, claim.GetExpiresAtMs(), fields["expires_at_ms"], "the warning says when the claim ends")
	})

	t.Run("a store that cannot claim has nothing to release", func(t *testing.T) {
		isolateWorkflowStorage(t)
		migrateWorkflowStorage(t)
		ckpt := machineRecord(id, "w1", 1000)
		saveStored(t, ckpt)
		core, logs := observer.New(zapcore.WarnLevel)

		releaseRunClaim(context.Background(), plainOpener, zap.New(core), ckpt, claimForTest())

		assert.Zero(t, logs.Len(), "no warning")
		assert.True(t, proto.Equal(ckpt, storedRecord(t, id)), "the stored record is as it was")
	})
}

// A resume by workflow ID reads the stored record, which can carry the claim
// of a command that was killed and whose claim has ended. That claim is not
// a part of the checkpoint: the park that follows writes a file and a record
// with no claim.
func TestResume_ByWorkflowIDDoesNotCarryAnOldClaimOn(t *testing.T) {
	resumeClaimSetup(t)
	workflowPath, _ := markMachine(t, true)
	dir := t.TempDir()
	first, second := filepath.Join(dir, "first.checkpoint.pb"), filepath.Join(dir, "second.checkpoint.pb")
	pattern := runUntilPark(t, workflowPath, first)
	firstCkpt, err := readCheckpointFile(first)
	require.NoError(t, err, "read the first checkpoint")
	workflowID := firstCkpt.GetWorkflowId()
	plantClaim(t, firstCkpt, otherCommandsClaim(-time.Second))

	out, err := resumeApproved(t, workflowPath, pattern, "", workflowID, second)

	require.NoError(t, err, "a claim whose end has passed does not forbid the resume")
	require.Contains(t, out, "WORKFLOW PARKED", "the run parks at its second gate")
	secondCkpt, err := readCheckpointFile(second)
	require.NoError(t, err, "read the second checkpoint")
	assert.Nil(t, secondCkpt.GetResumeClaim(), "the checkpoint file of the park carries no claim")
	assert.Nil(t, storedRecord(t, workflowID).GetResumeClaim(), "the stored record of the park carries no claim")
}

// A checkpoint that is written is one that nothing has taken up: the file
// and the stored record of a park carry no claim, whatever the checkpoint
// that was passed in carries.
func TestPersistCheckpoint_WritesNoClaim(t *testing.T) {
	isolateWorkflowStorage(t)
	migrateWorkflowStorage(t)
	const id = "machine-1"
	ckpt := machineRecord(id, "w1", 1000)
	ckpt.ResumeClaim = otherCommandsClaim(time.Hour)
	path := filepath.Join(t.TempDir(), "park.checkpoint.pb")
	var opens atomic.Int32

	stored, err := persistCheckpoint(context.Background(), realOpener(&opens), rtLogger(t), path, ckpt)

	require.NoError(t, err, "the checkpoint is written")
	require.True(t, stored, "the checkpoint is stored")
	inFile, err := readCheckpointFile(path)
	require.NoError(t, err, "read the checkpoint file")
	assert.Nil(t, inFile.GetResumeClaim(), "the checkpoint file carries no claim")
	assert.Nil(t, storedRecord(t, id).GetResumeClaim(), "the stored record carries no claim")
	assert.NotNil(t, ckpt.GetResumeClaim(), "the caller's checkpoint is not changed")
}

// The claimant text is made for a person and for the release: it names the
// host and the process, never a user, and no two commands write the same.
func TestNewResumeClaim(t *testing.T) {
	a, b := newResumeClaim(1000, 61_000), newResumeClaim(1000, 0)
	assert.Regexp(t, fmt.Sprintf(`^host \S+, process %d, claim [0-9a-f]{8}$`, os.Getpid()), a.GetClaimant(), "host, process and token")
	assert.NotEqual(t, a.GetClaimant(), b.GetClaimant(), "the token makes each command's text its own")
	assert.Equal(t, int64(1000), a.GetClaimedAtMs(), "when the claim was made")
	assert.Equal(t, int64(61_000), a.GetExpiresAtMs(), "the command's deadline")
	assert.Zero(t, b.GetExpiresAtMs(), "no deadline: a claim with no end")
	require.NoError(t, checkpoint.ClaimRequest{Expected: &loomv1.WorkflowCheckpoint{WorkflowId: "wf"}, Claim: a}.Validate(), "the stores accept the claim")
}

// TestTakeUpRun_Postgres runs the claim of the command against the
// PostgreSQL store, as TestLoadStoredCheckpoint_Postgres runs the read: the
// store that the postgres backend hands the command can claim, one tenant's
// claim is not seen by another, and a release lets the run be claimed again.
func TestTakeUpRun_Postgres(t *testing.T) {
	dsn := os.Getenv("TEST_POSTGRES_URL")
	if dsn == "" {
		t.Skip("TEST_POSTGRES_URL not set; skipping PostgreSQL test")
	}
	isolateWorkflowStorage(t)
	config.Storage.Backend = "postgres"
	config.Storage.Postgres.DSN = dsn
	migrateWorkflowStorage(t)

	id := fmt.Sprintf("machine-%d", time.Now().UnixNano())
	alice, bob := fmt.Sprintf("alice-%d", time.Now().UnixNano()), fmt.Sprintf("bob-%d", time.Now().UnixNano())
	var opens atomic.Int32
	t.Cleanup(func() {
		for _, u := range []string{alice, bob} {
			workflowUser = u
			consumeStoredCheckpoint(context.Background(), realOpener(&opens), zap.NewNop(), &loomv1.WorkflowCheckpoint{WorkflowId: id})
		}
	})
	ckpt := machineRecord(id, "w1", 1000)

	workflowUser = alice
	saveStored(t, ckpt)
	first, second := claimForTest(), claimForTest()
	claimed, err := takeUpRun(context.Background(), realOpener(&opens), "machine.yaml", ckpt, first, false)
	require.NoError(t, err, "alice claims her run")
	require.True(t, claimed, "the PostgreSQL store can claim, and the claim is written")
	assert.True(t, proto.Equal(first, storedRecord(t, id).GetResumeClaim()), "alice's stored record carries the claim")

	claimed, err = takeUpRun(context.Background(), realOpener(&opens), "machine.yaml", ckpt, second, false)
	require.ErrorIs(t, err, errRunClaimed, "a second command of alice is refused while the first holds the run")
	assert.ErrorContains(t, err, first.GetClaimant(), "the refusal names the claimant")
	assert.False(t, claimed, "the second command claims nothing")

	// bob has no record under this workflow ID: alice's claim forbids him
	// nothing, and he claims nothing of hers.
	workflowUser = bob
	claimed, err = takeUpRun(context.Background(), realOpener(&opens), "machine.yaml", ckpt, second, false)
	require.NoError(t, err, "alice's claim is not seen by bob")
	assert.False(t, claimed, "bob has no record to claim")
	releaseRunClaim(context.Background(), realOpener(&opens), rtLogger(t), ckpt, first)

	workflowUser = alice
	assert.True(t, proto.Equal(first, storedRecord(t, id).GetResumeClaim()), "bob's release must not remove alice's claim")
	releaseRunClaim(context.Background(), realOpener(&opens), rtLogger(t), ckpt, first)
	assert.Nil(t, storedRecord(t, id).GetResumeClaim(), "alice's release removes her claim")
	claimed, err = takeUpRun(context.Background(), realOpener(&opens), "machine.yaml", ckpt, second, false)
	require.NoError(t, err, "the run can be claimed again after the release")
	assert.True(t, claimed, "the second command's claim is written")
}
