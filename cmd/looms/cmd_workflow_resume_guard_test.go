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
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest"
	"google.golang.org/protobuf/proto"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/agent"
	"github.com/teradata-labs/loom/pkg/checkpoint"
	"github.com/teradata-labs/loom/pkg/orchestration"
)

// markMachine writes a state machine whose MARK state has a side effect: it
// appends one line to a file. WRITE is an agent state with a person's gate,
// and MARK runs after that gate is approved. With twoGates, an agent state
// REVIEW with a second gate follows MARK, so the run parks twice. It returns
// the workflow file and the file MARK appends to.
func markMachine(t *testing.T, twoGates bool) (workflowPath, marksPath string) {
	t.Helper()
	marksPath = filepath.Join(os.Getenv("LOOM_DATA_DIR"), "marks.txt")
	afterMark, review := "DONE", ""
	if twoGates {
		afterMark = "REVIEW"
		review = `
    REVIEW:
      agent:
        agent_id: note-writer
        instructions: Read the note again.
      vocab:
        - written
      hitl_gate:
        prompt_template: "Is the note still good? {{output}}"
      route:
        written: DONE
`
	}
	spec := fmt.Sprintf(`apiVersion: loom/v1
kind: Workflow
metadata:
  name: gate-then-mark
  description: A gate, then a step with a side effect.
spec:
  type: state-machine
  entry_state: WRITE
  states:
    WRITE:
      agent:
        agent_id: note-writer
        instructions: Write one sentence.
      vocab:
        - written
      hitl_gate:
        prompt_template: "Is the note good? {{output}}"
      route:
        written: MARK

    MARK:
      tool:
        name: shell_execute
        params:
          command: "echo mark >> %s && echo marked"
      route:
        marked: %s
%s
    DONE:
      terminal: true
`, marksPath, afterMark, review)
	workflowPath = filepath.Join(t.TempDir(), "gate-then-mark.yaml")
	require.NoError(t, os.WriteFile(workflowPath, []byte(spec), 0o600), "write the workflow file")
	return workflowPath, marksPath
}

// marksIn is how many times MARK ran: the lines of its file.
func marksIn(t *testing.T, marksPath string) int {
	t.Helper()
	raw, err := os.ReadFile(marksPath) // #nosec G304 -- a path this test made under its own temporary directory
	if os.IsNotExist(err) {
		return 0
	}
	require.NoError(t, err, "read the marks file")
	return len(strings.Fields(string(raw)))
}

// workflowProcess is the runtime of one `looms workflow` command, with a
// scripted model. Each command of a test gets its own, as each real command
// is its own process, and closes it before the next one starts.
func workflowProcess(t *testing.T) *workflowRuntime {
	t.Helper()
	rt, err := newWorkflowRuntime()
	require.NoError(t, err, "newWorkflowRuntime")
	llm := &noteLLM{}
	rt.newLLM = func() (agent.LLMProvider, string) { return llm, "scripted" }
	return rt
}

// runUntilPark is `looms workflow run <file> --suspend-to <checkpointPath>`
// for a run that parks: it starts the run and writes the checkpoint of the
// park, as the command does.
func runUntilPark(t *testing.T, workflowPath, checkpointPath string) *loomv1.WorkflowPattern {
	t.Helper()
	pattern, err := orchestration.LoadWorkflowFromYAML(workflowPath)
	require.NoError(t, err, "load the workflow")
	rt := workflowProcess(t)
	defer rt.Close()
	require.NoError(t, rt.startOrchestrator(pattern, false, true), "start the orchestrator")
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	result, err := rt.orchestrator.ExecutePattern(rt.runContext(ctx), pattern)
	var parked *orchestration.WorkflowSuspended
	require.ErrorAs(t, err, &parked, "the run must park at its first gate")
	workflowSuspendTo = checkpointPath
	var outcome error
	captureStdout(t, func() { outcome = handleWorkflowOutcome(rt, workflowPath, result, err, 0) })
	require.NoError(t, outcome, "the park is written to its checkpoint file")
	return pattern
}

// resumeApproved is `looms workflow resume <file> <checkpoint> --approve
// --suspend-to <nextCheckpoint>`, or with workflowID in place of the
// checkpoint file. It returns what the command printed and its error.
func resumeApproved(t *testing.T, workflowPath string, pattern *loomv1.WorkflowPattern, checkpointFile, workflowID, nextCheckpoint string) (string, error) {
	t.Helper()
	rt := workflowProcess(t)
	defer rt.Close()
	workflowSuspendTo = nextCheckpoint
	var err error
	out := captureStdout(t, func() {
		err = rt.resume(workflowPath, pattern, checkpointFile, workflowID, &loomv1.GateDecision{Action: loomv1.GateAction_GATE_ACTION_APPROVE})
	})
	return out, err
}

// resumeGuardSetup isolates the storage of a test, installs the sample agent
// and restores the command's flag variables when the test ends.
func resumeGuardSetup(t *testing.T) {
	t.Helper()
	isolateWorkflowStorage(t)
	installSampleAgents(t)
	origSuspendTo, origTimeout := workflowSuspendTo, workflowTimeout
	t.Cleanup(func() { workflowSuspendTo, workflowTimeout = origSuspendTo, origTimeout })
	workflowTimeout = 120
}

// A run parks at a gate, is resumed from its checkpoint file and finishes.
// The checkpoint file is still there. A second resume of it must not run the
// step after the gate again: that step has a side effect. Review finding F4
// of PR #746.
func TestResume_ACheckpointOfAFinishedRunIsRefused(t *testing.T) {
	resumeGuardSetup(t)
	workflowPath, marksPath := markMachine(t, false)
	first := filepath.Join(t.TempDir(), "first.checkpoint.pb")

	pattern := runUntilPark(t, workflowPath, first)
	require.Equal(t, 0, marksIn(t, marksPath), "MARK runs after the gate, not before")

	out, err := resumeApproved(t, workflowPath, pattern, first, "", filepath.Join(t.TempDir(), "unused.checkpoint.pb"))
	require.NoError(t, err, "the first resume takes the run up")
	require.Contains(t, out, "WORKFLOW COMPLETED", "the first resume finishes the run")
	require.Equal(t, 1, marksIn(t, marksPath), "MARK ran once")

	out, err = resumeApproved(t, workflowPath, pattern, first, "", filepath.Join(t.TempDir(), "unused.checkpoint.pb"))
	assert.Equal(t, 1, marksIn(t, marksPath), "the step after the gate must not run a second time")
	assert.NotContains(t, out, "WORKFLOW COMPLETED", "nothing ran")
	require.Error(t, err, "a resume of a checkpoint of a run that has finished must be refused")
	assert.ErrorContains(t, err, "finished", "the refusal says why")
	assert.ErrorContains(t, err, "looms workflow run", "the refusal says what to do")
}

// A run parks twice. After the second park, the first checkpoint file is
// older than the checkpoint stored for the run. A resume of it must not run
// the step between the two parks again, and must leave the stored checkpoint
// as it is. The stored checkpoint is then resumed and the run finishes; after
// that, neither file nor the workflow ID resumes anything.
func TestResume_AnOlderCheckpointOfARunIsRefused(t *testing.T) {
	resumeGuardSetup(t)
	workflowPath, marksPath := markMachine(t, true)
	dir := t.TempDir()
	first, second, third := filepath.Join(dir, "first.checkpoint.pb"), filepath.Join(dir, "second.checkpoint.pb"), filepath.Join(dir, "third.checkpoint.pb")
	var opens atomic.Int32

	pattern := runUntilPark(t, workflowPath, first)
	firstCkpt, err := readCheckpointFile(first)
	require.NoError(t, err, "read the first checkpoint")
	workflowID := firstCkpt.GetWorkflowId()
	require.NotEmpty(t, workflowID, "the checkpoint names its workflow ID")

	out, err := resumeApproved(t, workflowPath, pattern, first, "", second)
	require.NoError(t, err, "the first resume takes the run up")
	require.Contains(t, out, "WORKFLOW PARKED", "the run parks again at its second gate")
	require.Equal(t, 1, marksIn(t, marksPath), "MARK ran once, between the two parks")
	secondCkpt, err := readCheckpointFile(second)
	require.NoError(t, err, "read the second checkpoint")
	stored, err := loadStoredCheckpoint(context.Background(), realOpener(&opens), workflowID)
	require.NoError(t, err, "the second checkpoint is stored under the workflow ID")
	require.Equal(t, secondCkpt.GetCreatedAtMs(), stored.GetCreatedAtMs(), "the stored checkpoint is the second one")

	// The first checkpoint again, after the run went on.
	out, err = resumeApproved(t, workflowPath, pattern, first, "", third)
	assert.Equal(t, 1, marksIn(t, marksPath), "the step between the parks must not run a second time")
	assert.NotContains(t, out, "WORKFLOW PARKED", "nothing ran")
	assert.NoFileExists(t, third, "a refused resume writes no checkpoint")
	require.Error(t, err, "a resume of a checkpoint older than the stored one must be refused")
	assert.ErrorContains(t, err, "newer checkpoint", "the refusal says why")
	assert.ErrorContains(t, err, "--workflow-id "+workflowID, "the refusal names the resume of the newest checkpoint")
	stored, err = loadStoredCheckpoint(context.Background(), realOpener(&opens), workflowID)
	require.NoError(t, err, "the stored checkpoint must still be there")
	assert.Equal(t, secondCkpt.GetCreatedAtMs(), stored.GetCreatedAtMs(), "a refused resume must not replace the stored checkpoint")

	// The newest checkpoint finishes the run.
	out, err = resumeApproved(t, workflowPath, pattern, second, "", third)
	require.NoError(t, err, "the newest checkpoint is resumed")
	require.Contains(t, out, "WORKFLOW COMPLETED", "the run finishes")
	require.Equal(t, 1, marksIn(t, marksPath), "MARK did not run again")

	// Nothing of the finished run resumes.
	for name, source := range map[string][2]string{
		"the first checkpoint file":  {first, ""},
		"the second checkpoint file": {second, ""},
		"the workflow ID":            {"", workflowID},
	} {
		out, err = resumeApproved(t, workflowPath, pattern, source[0], source[1], third)
		require.Error(t, err, "%s of a finished run must be refused", name)
		assert.ErrorContains(t, err, "finished", "%s: the refusal says why", name)
		assert.NotContains(t, out, "WORKFLOW COMPLETED", "%s: nothing ran", name)
	}
	assert.Equal(t, 1, marksIn(t, marksPath), "MARK ran once in the whole run")
}

// machineRecord is a state machine's top checkpoint as the guard reads it:
// its workflow ID, its walk and when it was created.
func machineRecord(workflowID, walk string, createdAtMs int64) *loomv1.WorkflowCheckpoint {
	ckpt := &loomv1.WorkflowCheckpoint{
		CheckpointVersion: orchestration.CheckpointVersion,
		WorkflowId:        workflowID,
		PatternType:       stateMachinePatternType,
		StatePath:         []string{"WRITE"},
		SuspendReason:     loomv1.SuspendReason_SUSPEND_REASON_GATE,
		CreatedAtMs:       createdAtMs,
	}
	if walk != "" {
		// "__walk" is the variable a top run keeps its walk id under
		// (orchestration.WalkID reads it).
		ckpt.Vars = map[string]string{"__walk": walk}
	}
	return ckpt
}

// TestTakeUpRun has one row per case of the rule that is older than the
// claim: a state machine's checkpoint is refused when the record stored under
// its workflow ID is of the same run and is newer, or says that the run
// finished. TestTakeUpRun_Claims has the rows of the claim.
func TestTakeUpRun(t *testing.T) {
	const id = "machine-1"
	finished := func(of *loomv1.WorkflowCheckpoint) *loomv1.WorkflowCheckpoint {
		return orchestration.FinishedRecord(of, time.UnixMilli(of.GetCreatedAtMs()+5000))
	}
	pipeline := &loomv1.WorkflowCheckpoint{WorkflowId: id, PatternType: "pipeline", CreatedAtMs: 1000}
	tests := []struct {
		name   string
		ckpt   *loomv1.WorkflowCheckpoint
		stored *loomv1.WorkflowCheckpoint // nil stores nothing
		// wantRefused is a word of the refusal; "" means the resume goes on.
		wantRefused string
	}{
		{name: "nothing is stored", ckpt: machineRecord(id, "w1", 1000)},
		{name: "the stored checkpoint is this one", ckpt: machineRecord(id, "w1", 1000), stored: machineRecord(id, "w1", 1000)},
		{name: "the stored checkpoint of the run is newer", ckpt: machineRecord(id, "w1", 1000), stored: machineRecord(id, "w1", 2000),
			wantRefused: "newer checkpoint"},
		{name: "the stored checkpoint of the run is older (its newer one was not stored)", ckpt: machineRecord(id, "w1", 2000), stored: machineRecord(id, "w1", 1000)},
		{name: "a newer checkpoint of another run with the same workflow ID", ckpt: machineRecord(id, "w1", 1000), stored: machineRecord(id, "w2", 2000)},
		{name: "the run finished", ckpt: machineRecord(id, "w1", 1000), stored: finished(machineRecord(id, "w1", 2000)),
			wantRefused: "finished"},
		{name: "the run finished, and this is its last checkpoint", ckpt: machineRecord(id, "w1", 2000), stored: finished(machineRecord(id, "w1", 2000)),
			wantRefused: "finished"},
		{name: "another run with the same workflow ID finished", ckpt: machineRecord(id, "w1", 1000), stored: finished(machineRecord(id, "w2", 2000))},
		{name: "no walk id: the workflow ID alone says it is the run", ckpt: machineRecord(id, "", 1000), stored: machineRecord(id, "w1", 2000),
			wantRefused: "newer checkpoint"},
		{name: "a pipeline's checkpoint is not checked", ckpt: pipeline, stored: machineRecord(id, "w1", 2000)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			isolateWorkflowStorage(t)
			migrateWorkflowStorage(t)
			if tt.stored != nil {
				saveStored(t, tt.stored)
			}
			var opens atomic.Int32
			_, err := takeUpRun(context.Background(), realOpener(&opens), "machine.yaml", tt.ckpt, claimForTest(), false)
			if tt.wantRefused == "" {
				require.NoError(t, err, "the resume must go on")
				return
			}
			require.ErrorIs(t, err, errCheckpointSuperseded, "the checkpoint must be refused")
			assert.ErrorContains(t, err, tt.wantRefused, "the refusal says why")
			assert.ErrorContains(t, err, id, "the refusal names the workflow ID")
			assert.ErrorContains(t, err, "machine.yaml", "the refusal names the workflow file of the command to use")
		})
	}
}

// With no checkpoint store the guard has nothing to read, and the resume goes
// on. A store that cannot be read is an error, and not the refusal of a stale
// checkpoint: the command cannot tell.
func TestTakeUpRun_WithoutAReadableStore(t *testing.T) {
	isolateWorkflowStorage(t)
	ckpt := machineRecord("machine-1", "w1", 1000)

	claimed, err := takeUpRun(context.Background(), nil, "machine.yaml", ckpt, claimForTest(), false)
	require.NoError(t, err, "no store: nothing to compare")
	assert.False(t, claimed, "no store: nothing to claim")

	down := func(context.Context, string) (*checkpointHandle, error) { return nil, assert.AnError }
	_, err = takeUpRun(context.Background(), down, "machine.yaml", ckpt, claimForTest(), false)
	require.ErrorIs(t, err, assert.AnError, "the cause is kept")
	assert.NotErrorIs(t, err, errCheckpointSuperseded, "a store that cannot be read is not a stale checkpoint")
	assert.ErrorContains(t, err, "cannot tell whether this checkpoint is the newest", "the error says what could not be checked")
	assert.NotContains(t, err.Error(), "no checkpoint table yet", "the hint about a store that was never set up is for that case only")

	// A data directory in which no workflow has run has no checkpoint table
	// (a checkpoint file moved to another machine). The resume is still
	// refused, and the error says what sets the store up.
	var opens atomic.Int32
	_, err = takeUpRun(context.Background(), realOpener(&opens), "machine.yaml", ckpt, claimForTest(), false)
	require.Error(t, err, "a store with no checkpoint table cannot be compared with")
	assert.NotErrorIs(t, err, errCheckpointSuperseded, "a store that was never set up is not a stale checkpoint")
	assert.ErrorContains(t, err, "no checkpoint table yet", "the error names the cause in plain words")
	assert.ErrorContains(t, err, "looms workflow run", "the error names what creates the table")
	opens.Store(0)

	// A pipeline's checkpoint does not open the store at all.
	claimed, err = takeUpRun(context.Background(), realOpener(&opens), "pipeline.yaml",
		&loomv1.WorkflowCheckpoint{WorkflowId: "p", PatternType: "pipeline"}, claimForTest(), false)
	require.NoError(t, err, "a pipeline's checkpoint is not checked")
	assert.False(t, claimed, "a pipeline's run is not claimed")
	assert.Zero(t, opens.Load(), "a pipeline's resume from a file must not open the storage backend for this check")
}

// TestFinishStoredCheckpoint: a finished state machine leaves the note that
// its run finished in the place of its stored checkpoint. A record of another
// run under the same workflow ID is left alone. A pipeline's stored
// checkpoint is deleted, as before.
func TestFinishStoredCheckpoint(t *testing.T) {
	const id = "machine-1"
	tests := []struct {
		name   string
		ckpt   *loomv1.WorkflowCheckpoint
		stored *loomv1.WorkflowCheckpoint
		// want reads the record that is stored afterwards; nil means none.
		want func(t *testing.T, got *loomv1.WorkflowCheckpoint)
	}{
		{name: "the run's stored checkpoint becomes the note", ckpt: machineRecord(id, "w1", 2000), stored: machineRecord(id, "w1", 2000),
			want: func(t *testing.T, got *loomv1.WorkflowCheckpoint) {
				assert.NotZero(t, got.GetRunFinishedAtMs(), "the record must say that the run finished")
				assert.Equal(t, "w1", orchestration.WalkID(got), "the note keeps the walk id")
				assert.Equal(t, int64(2000), got.GetCreatedAtMs(), "the note keeps the time of the last checkpoint")
				assert.Empty(t, got.GetStatePath(), "the note holds no position")
			}},
		{name: "with nothing stored the note is stored", ckpt: machineRecord(id, "w1", 2000),
			want: func(t *testing.T, got *loomv1.WorkflowCheckpoint) {
				assert.NotZero(t, got.GetRunFinishedAtMs(), "the record must say that the run finished")
			}},
		{name: "another run's checkpoint is left as it is", ckpt: machineRecord(id, "w1", 1000), stored: machineRecord(id, "w2", 2000),
			want: func(t *testing.T, got *loomv1.WorkflowCheckpoint) {
				assert.Zero(t, got.GetRunFinishedAtMs(), "the other run has not finished")
				assert.Equal(t, "w2", orchestration.WalkID(got), "the other run's checkpoint must still be stored")
			}},
		{name: "a pipeline's stored checkpoint is deleted", ckpt: &loomv1.WorkflowCheckpoint{WorkflowId: id, PatternType: "pipeline"},
			stored: &loomv1.WorkflowCheckpoint{WorkflowId: id, PatternType: "pipeline"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			isolateWorkflowStorage(t)
			migrateWorkflowStorage(t)
			if tt.stored != nil {
				saveStored(t, tt.stored)
			}
			var opens atomic.Int32
			finishStoredCheckpoint(context.Background(), realOpener(&opens), rtLogger(t), tt.ckpt)

			var got *loomv1.WorkflowCheckpoint
			err := withCheckpointStore(context.Background(), realOpener(&opens), "", func(ctx context.Context, store checkpoint.CheckpointStore) error {
				var err error
				got, err = store.LoadCheckpoint(ctx, id)
				return err
			})
			require.NoError(t, err, "read what is stored afterwards")
			if tt.want == nil {
				assert.Nil(t, got, "nothing must be stored afterwards")
				return
			}
			require.NotNil(t, got, "a record must be stored afterwards")
			tt.want(t, got)
		})
	}
}

// A rejection is a decision too. A rejection of a checkpoint that is older
// than the stored one is refused, and the stored checkpoint stays. A
// rejection of the newest checkpoint ends the run: the note that it finished
// is stored, and a later resume is refused.
func TestResume_RejectOfAnOlderCheckpointIsRefused(t *testing.T) {
	resumeGuardSetup(t)
	migrateWorkflowStorage(t)
	workflowPath, _ := markMachine(t, false)
	pattern, err := orchestration.LoadWorkflowFromYAML(workflowPath)
	require.NoError(t, err, "load the workflow")
	const id = "machine-reject"
	older, newest := machineRecord(id, "w1", 1000), machineRecord(id, "w1", 2000)
	saveStored(t, newest)
	dir := t.TempDir()
	write := func(name string, ckpt *loomv1.WorkflowCheckpoint) string {
		path := filepath.Join(dir, name)
		raw, err := proto.Marshal(ckpt)
		require.NoError(t, err, "marshal %s", name)
		require.NoError(t, os.WriteFile(path, raw, 0o600), "write %s", name)
		return path
	}
	olderPath, newestPath := write("older.pb", older), write("newest.pb", newest)
	reject := &loomv1.GateDecision{Action: loomv1.GateAction_GATE_ACTION_REJECT}
	var opens atomic.Int32

	rt := workflowProcess(t)
	defer rt.Close()
	var resumeErr error
	captureStdout(t, func() { resumeErr = rt.resume(workflowPath, pattern, olderPath, "", reject) })
	require.ErrorIs(t, resumeErr, errCheckpointSuperseded, "a rejection of an older checkpoint must be refused")
	stored, err := loadStoredCheckpoint(context.Background(), realOpener(&opens), id)
	require.NoError(t, err, "the stored checkpoint must still be there")
	assert.Zero(t, stored.GetRunFinishedAtMs(), "the refused rejection must not end the run")
	assert.Equal(t, int64(2000), stored.GetCreatedAtMs(), "the stored checkpoint must be unchanged")

	out := captureStdout(t, func() { resumeErr = rt.resume(workflowPath, pattern, newestPath, "", reject) })
	require.NoError(t, resumeErr, "a rejection of the newest checkpoint ends the run")
	assert.Contains(t, out, "Workflow rejected", "the command says that the run was rejected")
	stored, err = loadStoredCheckpoint(context.Background(), realOpener(&opens), id)
	require.NoError(t, err, "the note that the run finished must be stored")
	assert.NotZero(t, stored.GetRunFinishedAtMs(), "a rejected run has finished")

	captureStdout(t, func() { resumeErr = rt.resume(workflowPath, pattern, newestPath, "", reject) })
	require.ErrorIs(t, resumeErr, errCheckpointSuperseded, "a second decision on a finished run must be refused")
	assert.ErrorContains(t, resumeErr, "finished", "the refusal says why")
}

// rtLogger is a logger for a call that needs one and whose lines the test
// does not read.
func rtLogger(t *testing.T) *zap.Logger {
	t.Helper()
	return zaptest.NewLogger(t)
}
