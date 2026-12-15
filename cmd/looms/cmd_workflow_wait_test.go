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
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/orchestration"
)

// `looms workflow run` and `looms workflow resume` for a state machine with
// a wait state: what a park prints, the resume with no decision flag before
// and after the time, the decision flags, and --wait-timers. The commands
// run in a child process, as TestAFailedWorkflowCommandExportsItsTrace runs
// them, because a refused resume ends its process with status 1.

// The environment of the child process of the tests in this file.
const (
	// waitChildCommand is the command the child runs: "run" or "resume".
	waitChildCommand = "LOOMS_TEST_WORKFLOW_WAIT_COMMAND"
	// waitChildDir holds the child's workflow file and checkpoint file.
	waitChildDir = "LOOMS_TEST_WORKFLOW_WAIT_DIR"
	// waitChildFlags is the flags of the command, separated by commas:
	// approve, reject, revise and wait-timers.
	waitChildFlags = "LOOMS_TEST_WORKFLOW_WAIT_FLAGS"
	// waitChildTimeout is --timeout of the command, in seconds.
	waitChildTimeout = "LOOMS_TEST_WORKFLOW_WAIT_TIMEOUT"
)

// The files of a child, in its directory.
const (
	waitWorkflowFile   = "cool-down.yaml"
	waitCheckpointFile = "cool-down.checkpoint.pb"
)

// waitMachine is a state machine whose one step is a wait of seconds. It
// names no agent and no tool, so the command calls no model.
func waitMachine(seconds int) string {
	return fmt.Sprintf(`apiVersion: loom/v1
kind: Workflow
metadata:
  name: cool-down
  description: A wait, and then the end.
spec:
  type: state-machine
  entry_state: COOL_DOWN
  states:
    COOL_DOWN:
      wait:
        seconds: %d
      route:
        done: DONE
    DONE:
      terminal: true
`, seconds)
}

// TestWorkflowWaitCommandChildProcess is the body of a child process, and
// not a test of its own. The tests of this file start this test binary again
// with waitChildCommand set, and this function then runs the handler of
// `looms workflow run` or `looms workflow resume` with the flags of
// waitChildFlags, as the binary does: the handler ends the process itself
// when the command fails. Without waitChildCommand it is skipped.
func TestWorkflowWaitCommandChildProcess(t *testing.T) {
	command := os.Getenv(waitChildCommand)
	if command == "" {
		t.Skip("runs only as the child process of the tests of a state machine's wait")
	}
	dir := os.Getenv(waitChildDir)

	// What looms.yaml would hold. The model is never called: the machine has
	// no agent state.
	config = &Config{}
	config.LLM.Provider = "ollama"
	config.LLM.OllamaEndpoint = "http://127.0.0.1:9"
	workflowUser = ""
	workflowSuspendTo = filepath.Join(dir, waitCheckpointFile)
	timeout, err := strconv.Atoi(os.Getenv(waitChildTimeout))
	if err != nil {
		t.Fatalf("%s: %v", waitChildTimeout, err)
	}
	workflowTimeout = timeout
	resumeApprove, resumeReject, resumeRevise, resumeWorkflowID, workflowWaitTimers = false, false, "", "", false
	for _, flag := range strings.Split(os.Getenv(waitChildFlags), ",") {
		switch flag {
		case "":
		case "approve":
			resumeApprove = true
		case "reject":
			resumeReject = true
		case "revise":
			resumeRevise = "wait a day more"
		case "wait-timers":
			workflowWaitTimers = true
		default:
			t.Fatalf("unknown flag %q", flag)
		}
	}

	workflow := filepath.Join(dir, waitWorkflowFile)
	switch command {
	case "run":
		runWorkflow(runCmd, []string{workflow})
	case "resume":
		runResume(resumeCmd, []string{workflow, filepath.Join(dir, waitCheckpointFile)})
	default:
		t.Fatalf("unknown command %q", command)
	}
	// The handler returned, so the command did not fail: the process ends
	// with status 0, and the parent test says so.
}

// waitCommand is one test's directory, with the workflow file of a wait of
// seconds, in a data directory of its own.
type waitCommand struct {
	t   *testing.T
	dir string
}

// newWaitCommand isolates the storage of the test, gives the store its
// tables (`looms workflow resume` reads the stored record of a run before it
// takes the checkpoint up) and writes the workflow file.
func newWaitCommand(t *testing.T, seconds int) *waitCommand {
	t.Helper()
	isolateWorkflowStorage(t)
	migrateWorkflowStorage(t)
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, waitWorkflowFile), []byte(waitMachine(seconds)), 0o600), "write the workflow file")
	return &waitCommand{t: t, dir: dir}
}

// workflow and checkpoint are the two files of the command.
func (c *waitCommand) workflow() string   { return filepath.Join(c.dir, waitWorkflowFile) }
func (c *waitCommand) checkpoint() string { return filepath.Join(c.dir, waitCheckpointFile) }

// run starts the command in a child process, with a --timeout of timeout
// seconds and the flags, and returns what it printed and its exit status.
func (c *waitCommand) run(command string, timeout int, flags ...string) (string, int) {
	c.t.Helper()
	child := exec.Command(os.Args[0], "-test.run=^TestWorkflowWaitCommandChildProcess$", "-test.count=1") // #nosec G204 -- this test binary, with fixed arguments
	child.Env = append(os.Environ(),
		waitChildCommand+"="+command,
		waitChildDir+"="+c.dir,
		waitChildFlags+"="+strings.Join(flags, ","),
		waitChildTimeout+"="+strconv.Itoa(timeout),
		// The child exports no trace.
		"LOOM_OTLP_ENDPOINT=", "OTEL_EXPORTER_OTLP_ENDPOINT=", "OTEL_EXPORTER_OTLP_TRACES_ENDPOINT=",
	)
	out, err := child.CombinedOutput()
	if err == nil {
		return string(out), 0
	}
	var exit *exec.ExitError
	require.ErrorAs(c.t, err, &exit, "the child process ran; its output:\n%s", out)
	return string(out), exit.ExitCode()
}

// parked runs `looms workflow run` until it parks at the wait, and returns
// what it printed and the checkpoint it wrote.
func (c *waitCommand) parked() (string, *loomv1.WorkflowCheckpoint) {
	c.t.Helper()
	out, status := c.run("run", 60)
	require.Equal(c.t, 0, status, "a run that parks ends with status 0; its output:\n%s", out)
	ckpt, err := readCheckpointFile(c.checkpoint())
	require.NoError(c.t, err, "the park wrote its checkpoint file; the output:\n%s", out)
	require.Equal(c.t, loomv1.SuspendReason_SUSPEND_REASON_TIMER, ckpt.GetSuspendReason(), "precondition: the run parked at its wait")
	return out, ckpt
}

// checkpointBytes is the checkpoint file as it is on disk.
func (c *waitCommand) checkpointBytes() []byte {
	c.t.Helper()
	raw, err := os.ReadFile(c.checkpoint())
	require.NoError(c.t, err, "read the checkpoint file")
	return raw
}

// stored is the record the storage backend holds under workflowID.
func (c *waitCommand) stored(workflowID string) *loomv1.WorkflowCheckpoint {
	c.t.Helper()
	var opens atomic.Int32
	ckpt, err := loadStoredCheckpoint(context.Background(), realOpener(&opens), workflowID)
	require.NoError(c.t, err, "read the stored record")
	return ckpt
}

// A run that reaches a wait state parks. The command prints until when the
// run waits and the commands that take it up, the one with no decision flag
// first, and writes the checkpoint. It offers no --revise.
func TestWorkflowRun_AWaitParksAndSaysUntilWhen(t *testing.T) {
	c := newWaitCommand(t, 3600)
	start := time.Now()
	out, ckpt := c.parked()
	end := time.Now()

	resumeAt := time.UnixMilli(ckpt.GetResumeAtMs())
	assert.False(t, resumeAt.Before(start.Add(time.Hour).Truncate(time.Millisecond)), "the wait ends an hour after the run entered it, not before")
	assert.False(t, resumeAt.After(end.Add(time.Hour)), "the wait ends an hour after the run entered it, not after")
	assert.Equal(t, []string{"COOL_DOWN"}, ckpt.GetStatePath(), "the run stands at the wait state")

	resume := "looms workflow resume " + c.workflow() + " " + c.checkpoint()
	for _, want := range []string{
		"⏸  WORKFLOW PARKED — WAITING FOR A TIME",
		"State:  COOL_DOWN",
		"Reason: A wait state (wait) waits until " + orchestration.WaitTimeText(resumeAt) + ". The run may go on then. No command of looms takes it up by itself.",
		"💾 Checkpoint written: " + c.checkpoint(),
		"  " + resume + "\n      Go on when the time has passed. Before that the command refuses, says when the run may go on, and changes nothing.",
		"  " + resume + " --approve\n      Go on now, also before the time. The wait state does not run again.",
		"  " + resume + " --reject\n      End the run. Nothing more runs.",
		"  looms workflow resume " + c.workflow() + " --workflow-id " + ckpt.GetWorkflowId() + "\n",
	} {
		assert.Contains(t, out, want, "the park's text")
	}
	assert.NotContains(t, out, "--revise", "a wait takes no revision, so the command offers none")
	assert.NotContains(t, out, "WORKFLOW COMPLETED", "the run did not go on")

	stored := c.stored(ckpt.GetWorkflowId())
	require.NotNil(t, stored, "the checkpoint is in the storage backend too")
	assert.Equal(t, ckpt.GetResumeAtMs(), stored.GetResumeAtMs(), "the stored record has the time")
}

// A resume with no decision flag before the time is refused. The command
// says when the run may go on, ends with the status of a refused resume, and
// leaves the checkpoint file and the stored record as they were. The same
// checkpoint is then taken up with --approve, before the time.
func TestWorkflowResume_BeforeTheTimeIsRefusedAndChangesNothing(t *testing.T) {
	c := newWaitCommand(t, 3600)
	_, ckpt := c.parked()
	fileBefore, storedBefore := c.checkpointBytes(), c.stored(ckpt.GetWorkflowId())

	out, status := c.run("resume", 60)
	assert.Equal(t, 1, status, "a refused resume ends with status 1; its output:\n%s", out)
	assert.Contains(t, out, "❌ the run waits for a time that has not come: the run waits at COOL_DOWN until "+orchestration.WaitTimeText(time.UnixMilli(ckpt.GetResumeAtMs()))+", which is in ",
		"the refusal says where the run waits and until when")
	assert.Contains(t, out, "It may go on then: run this command again. To go on now, add --approve; to end the run, add --reject. Nothing was changed",
		"the refusal says what to do")
	assert.NotContains(t, out, "Resuming workflow", "nothing was started")
	assert.NotContains(t, out, "WORKFLOW COMPLETED", "the run did not go on")
	assert.Equal(t, fileBefore, c.checkpointBytes(), "the checkpoint file is not changed")
	assert.True(t, proto.Equal(storedBefore, c.stored(ckpt.GetWorkflowId())), "the stored record is not changed")

	t.Run("--revise is refused and changes nothing", func(t *testing.T) {
		out, status := c.run("resume", 60, "revise")
		assert.Equal(t, 1, status, "a refused resume ends with status 1; its output:\n%s", out)
		assert.Contains(t, out, "❌ --revise does not apply: the run waits for a time at COOL_DOWN, and a timer wait takes approve or reject. Nothing was changed",
			"the refusal says why")
		assert.NotContains(t, out, "Resuming workflow", "nothing was started")
		assert.Equal(t, fileBefore, c.checkpointBytes(), "the checkpoint file is not changed")
		assert.True(t, proto.Equal(storedBefore, c.stored(ckpt.GetWorkflowId())), "the stored record is not changed")
	})

	t.Run("--approve goes on before the time", func(t *testing.T) {
		require.True(t, time.Now().Before(time.UnixMilli(ckpt.GetResumeAtMs())), "precondition: the time has not come")
		out, status := c.run("resume", 60, "approve")
		require.Equal(t, 0, status, "the resume takes the run up; its output:\n%s", out)
		assert.Contains(t, out, "   Parked at: COOL_DOWN (a timer wait), decision: GATE_ACTION_APPROVE", "the line before the decision is applied")
		assert.Contains(t, out, "--approve ends the wait now.", "the command says that the wait is ended early")
		assert.Contains(t, out, "WORKFLOW COMPLETED", "the run went on to its end")
		finished := c.stored(ckpt.GetWorkflowId())
		require.NotNil(t, finished, "the stored record of the run")
		assert.NotZero(t, finished.GetRunFinishedAtMs(), "the stored record says that the run finished")
	})
}

// A resume with no decision flag after the time goes on. The wait is one
// second, and the test waits for its time before it resumes.
func TestWorkflowResume_AfterTheTimeGoesOn(t *testing.T) {
	c := newWaitCommand(t, 1)
	_, ckpt := c.parked()
	resumeAt := time.UnixMilli(ckpt.GetResumeAtMs())
	time.Sleep(time.Until(resumeAt) + 50*time.Millisecond)
	require.False(t, time.Now().Before(resumeAt), "precondition: the time has passed")

	out, status := c.run("resume", 60)
	require.Equal(t, 0, status, "the resume takes the run up; its output:\n%s", out)
	assert.Contains(t, out, "   Parked at: COOL_DOWN (a timer wait), decision: GATE_ACTION_APPROVE", "the command approves for the clock")
	assert.Contains(t, out, "   The time of the wait has passed ("+orchestration.WaitTimeText(resumeAt)+"): the run goes on.", "the command says why it goes on")
	assert.Contains(t, out, "WORKFLOW COMPLETED", "the run went on to its end")
	assert.NotContains(t, out, "WORKFLOW PARKED", "the run did not park again")
}

// --reject ends a run that waits.
func TestWorkflowResume_RejectEndsARunThatWaits(t *testing.T) {
	c := newWaitCommand(t, 3600)
	_, ckpt := c.parked()

	out, status := c.run("resume", 60, "reject")
	require.Equal(t, 0, status, "a rejection is not a failure of the command; its output:\n%s", out)
	assert.Contains(t, out, "🛑 Workflow rejected at state COOL_DOWN, where it parked on a timer wait. No further states run.", "what was rejected")
	assert.Contains(t, out, "   The run waited until "+orchestration.WaitTimeText(time.UnixMilli(ckpt.GetResumeAtMs()))+".", "the command says until when the run waited")
	assert.NotContains(t, out, "WORKFLOW COMPLETED", "nothing ran")
	finished := c.stored(ckpt.GetWorkflowId())
	require.NotNil(t, finished, "the stored record of the run")
	assert.NotZero(t, finished.GetRunFinishedAtMs(), "the stored record says that the run finished")
}

// With --wait-timers the command sleeps in the wait state and goes on: the
// run does not park and writes no checkpoint. A --timeout that is shorter
// than the wait ends the run as it ends every run, with status 1 and no
// checkpoint.
func TestWorkflowRun_WaitTimersSleepsThroughAWait(t *testing.T) {
	t.Run("a wait of one second goes on without a park", func(t *testing.T) {
		c := newWaitCommand(t, 1)
		start := time.Now()
		out, status := c.run("run", 60, "wait-timers")
		took := time.Since(start)
		require.Equal(t, 0, status, "the run ends; its output:\n%s", out)
		assert.Contains(t, out, "WORKFLOW COMPLETED", "the run went on to its end")
		assert.NotContains(t, out, "WORKFLOW PARKED", "the run did not park")
		assert.GreaterOrEqual(t, took, time.Second, "the command slept for the length of the wait")
		assert.NoFileExists(t, c.checkpoint(), "no checkpoint is written")
	})

	t.Run("without the flag the same run parks", func(t *testing.T) {
		c := newWaitCommand(t, 1)
		out, status := c.run("run", 60)
		require.Equal(t, 0, status, "a run that parks ends with status 0; its output:\n%s", out)
		assert.Contains(t, out, "WORKFLOW PARKED — WAITING FOR A TIME", "the run parked")
		assert.FileExists(t, c.checkpoint(), "the checkpoint is written")
	})

	t.Run("a wait that ends after the timeout parks the run, with the flag too", func(t *testing.T) {
		// The engine can see that the wait ends after the run's deadline.
		// It parks, as it does without the flag: a sleep into the deadline
		// would end the run with no checkpoint.
		c := newWaitCommand(t, 3600)
		start := time.Now()
		out, status := c.run("run", 30, "wait-timers")
		took := time.Since(start)
		assert.Equal(t, 0, status, "a run that parks ends with status 0; its output:\n%s", out)
		assert.Contains(t, out, "WORKFLOW PARKED", "the run parked at its wait")
		assert.NotContains(t, out, "Execution failed", "the run did not fail")
		assert.Less(t, took, 25*time.Second, "the command did not sleep into its timeout")
		ckpt, err := readCheckpointFile(c.checkpoint())
		require.NoError(t, err, "the park wrote its checkpoint file")
		assert.Equal(t, loomv1.SuspendReason_SUSPEND_REASON_TIMER, ckpt.GetSuspendReason(), "the park is a wait")
	})
}

// waitLongerThanAStart is a wait, in seconds, that outlasts the start of the
// command's child process on a developer machine and on the CI runners.
const waitLongerThanAStart = 8

// `looms workflow resume --wait-timers` with no decision flag sleeps until
// the time of the wait the run is parked at and then goes on, when that time
// is inside --timeout. When it is not, the command refuses at once and
// changes nothing.
func TestWorkflowResume_WaitTimersSleepsUntilTheParkedWaitIsOver(t *testing.T) {
	t.Run("a wait inside the timeout: the command sleeps and the run goes on", func(t *testing.T) {
		// The wait is longer than a child process takes to start, so that
		// the command meets a wait that is not over. Without the sleep the
		// command would refuse (status 1).
		c := newWaitCommand(t, waitLongerThanAStart)
		_, ckpt := c.parked()
		resumeAt := time.UnixMilli(ckpt.GetResumeAtMs())
		require.True(t, time.Now().Before(resumeAt), "precondition: the time has not come")

		out, status := c.run("resume", 60, "wait-timers")
		require.Equal(t, 0, status, "the resume takes the run up; its output:\n%s", out)
		assert.False(t, time.Now().Before(resumeAt), "the command returned only after the time")
		if strings.Contains(out, "The time of the wait has passed") && !strings.Contains(out, "the command sleeps until then") {
			// On a machine so slow that the child started after the wait
			// ended, the command had nothing to sleep through.
			t.Logf("the child process started after the wait ended; the sleep was not exercised here")
		} else {
			assert.Contains(t, out, "--wait-timers: the command sleeps until then.", "the command says that it sleeps")
		}
		assert.Contains(t, out, "   Parked at: COOL_DOWN (a timer wait), decision: GATE_ACTION_APPROVE", "the command approves for the clock")
		assert.Contains(t, out, "WORKFLOW COMPLETED", "the run went on to its end")
	})

	t.Run("a wait past the timeout: refused at once, nothing changed", func(t *testing.T) {
		c := newWaitCommand(t, 3600)
		c.parked()
		fileBefore := c.checkpointBytes()

		start := time.Now()
		out, status := c.run("resume", 60, "wait-timers")
		assert.Equal(t, 1, status, "the resume is refused; its output:\n%s", out)
		assert.Contains(t, out, "the wait ends after the command's --timeout", "the refusal")
		assert.Contains(t, out, "--timeout is 1m0s", "the refusal names the timeout")
		assert.Less(t, time.Since(start), 30*time.Second, "the command did not sleep")
		assert.Equal(t, fileBefore, c.checkpointBytes(), "the checkpoint file is not changed")
	})
}

// sleepThroughParkedWait sleeps only for a run that waits for a time, resumed
// with --wait-timers and no decision flag, before the time, and only when
// the time is inside --timeout.
func TestSleepThroughParkedWait(t *testing.T) {
	t.Parallel()
	at := time.Date(2027, 1, 31, 9, 0, 0, 0, time.UTC)
	wait := timerCheckpoint("COOL_DOWN", at)
	inChild := machineCheckpoint("DEV", loomv1.SuspendReason_SUSPEND_REASON_NESTED)
	inChild.NestedCheckpoint = timerCheckpoint("C_WAIT", at)
	gate := machineCheckpoint("WRITE", loomv1.SuspendReason_SUSPEND_REASON_GATE)
	approve := &loomv1.GateDecision{Action: loomv1.GateAction_GATE_ACTION_APPROVE}

	tests := []struct {
		name     string
		ckpt     *loomv1.WorkflowCheckpoint
		decision *loomv1.GateDecision
		flag     bool
		takeOver bool
		timeout  time.Duration
		now      time.Time
		// wantSleep is how long the command sleeps; wantIs the refusal.
		wantSleep time.Duration
		wantIs    error
	}{
		{name: "a wait, the flag, no decision, 90 s before the time, a timeout of an hour",
			ckpt: wait, flag: true, timeout: time.Hour, now: at.Add(-90 * time.Second), wantSleep: 90 * time.Second},
		{name: "the same with no timeout", ckpt: wait, flag: true, now: at.Add(-90 * time.Second), wantSleep: 90 * time.Second},
		{name: "a wait in a child", ckpt: inChild, flag: true, timeout: time.Hour, now: at.Add(-time.Minute), wantSleep: time.Minute},
		{name: "a wait that ends after the timeout", ckpt: wait, flag: true, timeout: time.Minute, now: at.Add(-90 * time.Second), wantIs: errWaitPastTimeout},
		{name: "a wait that ends at the timeout", ckpt: wait, flag: true, timeout: 90 * time.Second, now: at.Add(-90 * time.Second), wantIs: errWaitPastTimeout},
		{name: "without the flag", ckpt: wait, timeout: time.Hour, now: at.Add(-90 * time.Second)},
		{name: "with a decision flag", ckpt: wait, decision: approve, flag: true, timeout: time.Hour, now: at.Add(-90 * time.Second)},
		{name: "at the time", ckpt: wait, flag: true, timeout: time.Hour, now: at},
		{name: "after the time", ckpt: wait, flag: true, timeout: time.Hour, now: at.Add(time.Second)},
		{name: "a park that is not a wait", ckpt: gate, flag: true, timeout: time.Hour, now: at.Add(-90 * time.Second)},
		{name: "--take-over before the time: refused before the sleep", ckpt: wait, flag: true, takeOver: true, timeout: time.Hour, now: at.Add(-90 * time.Second), wantIs: errTakeOverWithSleep},
		{name: "--take-over after the time: no sleep, so nothing to refuse", ckpt: wait, flag: true, takeOver: true, timeout: time.Hour, now: at.Add(time.Second)},
		{name: "--take-over with a decision flag: no sleep", ckpt: wait, decision: approve, flag: true, takeOver: true, timeout: time.Hour, now: at.Add(-90 * time.Second)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var slept []time.Duration
			clock := tt.now
			got, err := sleepThroughParkedWait(tt.ckpt, tt.decision, tt.flag, tt.takeOver, tt.timeout,
				func() time.Time { return clock },
				func(d time.Duration) { slept = append(slept, d); clock = clock.Add(d) })
			if tt.wantIs != nil {
				require.ErrorIs(t, err, tt.wantIs)
				assert.Contains(t, err.Error(), "Nothing was changed")
				assert.Empty(t, slept, "a refused resume does not sleep")
				assert.Zero(t, got)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.wantSleep, got, "what the command reports as slept")
			if tt.wantSleep == 0 {
				assert.Empty(t, slept, "the command does not sleep")
			} else {
				assert.Equal(t, []time.Duration{tt.wantSleep}, slept, "the command sleeps once, until the time")
			}
		})
	}
}

// The wait's time is a wall-clock time. A sleep that ends early by the wall
// clock (the clock was set back during it) is followed by another: the
// command sleeps until the clock says that the wait is over, and does not
// refuse a wait it was asked to sleep out.
func TestSleepThroughParkedWait_AClockThatIsSetBackSleepsAgain(t *testing.T) {
	t.Parallel()
	at := time.Date(2027, 1, 31, 9, 0, 0, 0, time.UTC)
	clock := at.Add(-90 * time.Second)
	var slept []time.Duration
	got, err := sleepThroughParkedWait(timerCheckpoint("COOL_DOWN", at), nil, true, false, time.Hour,
		func() time.Time { return clock },
		func(d time.Duration) {
			slept = append(slept, d)
			if len(slept) == 1 {
				// The first sleep ends 30 s short by the wall clock.
				clock = clock.Add(d - 30*time.Second)
				return
			}
			clock = clock.Add(d)
		})
	require.NoError(t, err)
	assert.Equal(t, []time.Duration{90 * time.Second, 30 * time.Second}, slept, "the command sleeps again for what is left")
	assert.Equal(t, 90*time.Second, got, "what the command reports as slept, by its clock")
	assert.False(t, clock.Before(at), "the command returns only when the clock has reached the time")
}

// A sleep that ends at or after --timeout leaves nothing of the timeout for
// the run: the timer was late, or the clock was set forward during the
// sleep. The command is refused with the refusal of a wait that ends after
// the timeout, and not with a storage error about a claim whose end is
// before its start, which is what the person saw before.
func TestSleepThroughParkedWait_ASleepThatUsesUpTheTimeoutIsRefused(t *testing.T) {
	t.Parallel()
	at := time.Date(2027, 1, 31, 9, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name string
		// late is how much later than asked the sleep ends.
		late   time.Duration
		wantIs error
	}{
		{name: "the sleep ends on time: 30 s of the timeout are left", late: 0},
		{name: "the sleep ends 29 s late: 1 s is left", late: 29 * time.Second},
		{name: "the sleep ends 30 s late: nothing is left", late: 30 * time.Second, wantIs: errWaitPastTimeout},
		{name: "the sleep ends a minute late", late: time.Minute, wantIs: errWaitPastTimeout},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			clock := at.Add(-90 * time.Second)
			got, err := sleepThroughParkedWait(timerCheckpoint("COOL_DOWN", at), nil, true, false, 2*time.Minute,
				func() time.Time { return clock },
				func(d time.Duration) { clock = clock.Add(d + tc.late) })
			assert.Equal(t, 90*time.Second+tc.late, got, "what the command reports as slept")
			if tc.wantIs == nil {
				require.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, tc.wantIs)
			assert.Contains(t, err.Error(), "no time is left for the run", "the refusal says why")
			assert.Contains(t, err.Error(), "Nothing was changed")
		})
	}
}

// `looms workflow resume --wait-timers --take-over` before the time is
// refused before it sleeps, and changes nothing: after a sleep the claim on
// the run may be one that a live command made meanwhile, and taking that
// over ran the steps after the wait twice.
func TestResume_TakeOverDoesNotGoWithASleepForAWait(t *testing.T) {
	resumeClaimSetup(t)
	origWaitTimers := workflowWaitTimers
	t.Cleanup(func() { workflowWaitTimers = origWaitTimers })
	workflowPath, marksPath := waitThenMarkMachine(t, 3600)
	checkpointPath := filepath.Join(t.TempDir(), waitCheckpointFile)
	pattern := runUntilPark(t, workflowPath, checkpointPath)
	before, err := os.ReadFile(checkpointPath) // #nosec G304 -- a path this test made under its own temporary directory
	require.NoError(t, err, "read the checkpoint file")

	workflowWaitTimers, resumeTakeOver, workflowTimeout = true, true, 7200
	rt := workflowProcess(t)
	defer rt.Close()
	// The command's clock is the test's, so that a sleep, if the command
	// took one, would end and the checks below would say what it then did.
	clock := time.Now()
	rt.now = func() time.Time { return clock }
	slept := 0
	rt.sleep = func(d time.Duration) { slept++; clock = clock.Add(d) }
	var resumeErr error
	out := captureStdout(t, func() { resumeErr = rt.resume(workflowPath, pattern, checkpointPath, "", nil) })
	require.ErrorIs(t, resumeErr, errTakeOverWithSleep, "the command is refused; its output:\n%s", out)
	assert.Zero(t, slept, "the command did not sleep")
	assert.Zero(t, marksIn(t, marksPath), "no step after the wait ran")
	after, err := os.ReadFile(checkpointPath) // #nosec G304 -- as above
	require.NoError(t, err, "read the checkpoint file again")
	assert.Equal(t, before, after, "the checkpoint file is not changed")

	// With --approve the same command takes the run over now, as its
	// refusal says.
	rt.now, rt.sleep = nil, nil
	out = captureStdout(t, func() {
		resumeErr = rt.resume(workflowPath, pattern, checkpointPath, "", &loomv1.GateDecision{Action: loomv1.GateAction_GATE_ACTION_APPROVE})
	})
	require.NoError(t, resumeErr, "--approve --take-over goes on; its output:\n%s", out)
	assert.Equal(t, 1, marksIn(t, marksPath), "the step after the wait ran once")
}

// waitThenMarkMachine writes a state machine that waits, then runs a step
// with a side effect (MARK appends one line to a file), then an agent step,
// and returns the workflow file and the file MARK appends to. A test counts
// the lines to see how often the steps after the wait ran, and holds a run
// at the agent step's model call (holdResume).
func waitThenMarkMachine(t *testing.T, seconds int) (workflowPath, marksPath string) {
	t.Helper()
	marksPath = filepath.Join(os.Getenv("LOOM_DATA_DIR"), "wait-marks.txt")
	spec := fmt.Sprintf(`apiVersion: loom/v1
kind: Workflow
metadata:
  name: wait-then-mark
  description: A wait, then a step with a side effect, then an agent step.
spec:
  type: state-machine
  entry_state: COOL_DOWN
  states:
    COOL_DOWN:
      wait:
        seconds: %d
      route:
        done: MARK

    MARK:
      tool:
        name: shell_execute
        params:
          command: "echo mark >> %s && echo marked"
      route:
        marked: WRITE

    WRITE:
      agent:
        agent_id: note-writer
        instructions: Write one sentence.
      vocab:
        - written
      route:
        written: DONE

    DONE:
      terminal: true
`, seconds, marksPath)
	workflowPath = filepath.Join(t.TempDir(), "wait-then-mark.yaml")
	require.NoError(t, os.WriteFile(workflowPath, []byte(spec), 0o600), "write the workflow file")
	return workflowPath, marksPath
}

// While `looms workflow resume --wait-timers` sleeps it holds no claim, so
// another command can reject the run, take it up and finish it, or be
// running its steps when the sleeping command wakes. The sleeping command
// claims the run when it wakes, and is then refused: it must not go on with
// its checkpoint. Before, it looked at the run only before the sleep, so a
// run rejected during the sleep went on, and a run approved during it ran
// the steps after the wait twice.
func TestResume_WaitTimersClaimsTheRunWhenItWakes(t *testing.T) {
	approve := &loomv1.GateDecision{Action: loomv1.GateAction_GATE_ACTION_APPROVE}
	reject := &loomv1.GateDecision{Action: loomv1.GateAction_GATE_ACTION_REJECT}
	for _, tc := range []struct {
		name string
		// during is what another command does while this one sleeps: nil is
		// nothing; a decision is a resume that ends before this one wakes;
		// held is a resume with --approve that is still running the steps
		// when this one wakes.
		during *loomv1.GateDecision
		held   bool
		// wantIs is the refusal of the command that slept; nil is none.
		wantIs error
		// marks is how often the step after the wait ran in all.
		marks int
	}{
		{name: "no other command: the run goes on", marks: 1},
		{name: "the run is rejected during the sleep", during: reject, wantIs: errCheckpointSuperseded, marks: 0},
		{name: "the run is approved and finishes during the sleep", during: approve, wantIs: errCheckpointSuperseded, marks: 1},
		{name: "another command is still running the steps when this one wakes", held: true, wantIs: errRunClaimed, marks: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resumeClaimSetup(t)
			origWaitTimers := workflowWaitTimers
			t.Cleanup(func() { workflowWaitTimers = origWaitTimers })
			workflowPath, marksPath := waitThenMarkMachine(t, 3600)
			checkpointPath := filepath.Join(t.TempDir(), waitCheckpointFile)
			pattern := runUntilPark(t, workflowPath, checkpointPath)

			// The command's clock is the test's: the sleep takes no time,
			// and the other command acts during it.
			workflowWaitTimers = true
			workflowTimeout = 7200
			rt := workflowProcess(t)
			defer rt.Close()
			clock := time.Now()
			rt.now = func() time.Time { return clock }
			var otherErr error
			var other *heldResume
			rt.sleep = func(d time.Duration) {
				clock = clock.Add(d)
				switch {
				case tc.held:
					// The other command is not a sleeper: it approves, which
					// goes on before the time.
					workflowWaitTimers = false
					other = holdResume(t, workflowPath, pattern, checkpointPath)
					workflowWaitTimers = true
				case tc.during != nil:
					cmd := workflowProcess(t)
					defer cmd.Close()
					otherErr = cmd.resume(workflowPath, pattern, checkpointPath, "", tc.during)
				}
			}

			// A command that is refused ends at once. One that is not would
			// run the steps and wait for the session the held run uses: the
			// bound makes a lost refusal a failure and not a hang.
			var err error
			var out string
			if _, soon := endsWithinAMinute(func() {
				out = captureStdout(t, func() { err = rt.resume(workflowPath, pattern, checkpointPath, "", nil) })
			}); !soon {
				if other != nil {
					other.llm.open()
				}
				t.Fatal("the command that slept did not end within a minute: it was not refused, and waits for the run that the other command holds")
			}
			require.NoError(t, otherErr, "precondition: the other command's decision was taken")
			if tc.held {
				require.True(t, other.inside, "precondition: the other command is inside its run; it ended with: %v", other.err)
			}
			assert.Contains(t, out, "--wait-timers: the command sleeps until then.", "precondition: the command slept")
			if tc.wantIs == nil {
				require.NoError(t, err, "the run goes on when its time has come")
			} else {
				require.ErrorIs(t, err, tc.wantIs, "the command that slept is refused")
			}
			if tc.held {
				require.NoError(t, other.finish(), "the other command's run goes on to its end")
			}
			assert.Equal(t, tc.marks, marksIn(t, marksPath), "how often the step after the wait ran")
		})
	}
}

// Two `looms workflow resume --wait-timers` commands for one parked run wake
// at the same instant: both wait for the same time. Exactly one takes the
// run up, and the step after the wait runs once. Without a claim this was
// not a rare race but the usual outcome: both passed the look at the stored
// record, and both ran.
func TestResume_TwoCommandsThatWaitForOneRunWakeTogether(t *testing.T) {
	resumeClaimSetup(t)
	origWaitTimers := workflowWaitTimers
	t.Cleanup(func() { workflowWaitTimers = origWaitTimers })
	workflowPath, marksPath := waitThenMarkMachine(t, 3600)
	checkpointPath := filepath.Join(t.TempDir(), waitCheckpointFile)
	pattern := runUntilPark(t, workflowPath, checkpointPath)
	workflowWaitTimers = true
	workflowTimeout = 7200

	// Each command is a goroutine here, and a process of its own in use. A
	// command sets process-wide flag variables when it starts (the tenant
	// of the checkpoint), so the commands are started one after the other,
	// each up to its sleep; from the wake on they run at the same time, as
	// two processes would.
	const commands = 2
	var ended sync.WaitGroup
	wake := make(chan struct{})
	errs := make([]error, commands)
	ended.Add(commands)
	_, soon := endsWithinAMinute(func() {
		captureStdout(t, func() {
			startAndWake(t, commands, errs, &ended, wake, workflowPath, pattern, checkpointPath)
		})
	})
	require.True(t, soon, "the two commands did not end within a minute: neither was refused, and one waits for the session the other uses")

	went := 0
	for i, err := range errs {
		if err == nil {
			went++
			continue
		}
		assert.True(t, errors.Is(err, errRunClaimed) || errors.Is(err, errCheckpointSuperseded),
			"command %d is refused because the other one holds or finished the run; it ended with: %v", i, err)
	}
	assert.Equal(t, 1, went, "exactly one command takes the run up")
	assert.Equal(t, 1, marksIn(t, marksPath), "the step after the wait ran once")
}

// startAndWake starts the commands of
// TestResume_TwoCommandsThatWaitForOneRunWakeTogether, each up to its sleep,
// wakes them together and waits until all have ended.
func startAndWake(t *testing.T, commands int, errs []error, ended *sync.WaitGroup, wake chan struct{},
	workflowPath string, pattern *loomv1.WorkflowPattern, checkpointPath string) {
	t.Helper()
	{
		for i := range commands {
			rt := workflowProcess(t)
			clock := time.Now()
			rt.now = func() time.Time { return clock }
			asleep := make(chan struct{})
			var once sync.Once
			rt.sleep = func(d time.Duration) {
				clock = clock.Add(d)
				once.Do(func() { close(asleep) })
				<-wake
			}
			done := make(chan struct{})
			go func() {
				defer ended.Done()
				defer close(done)
				defer rt.Close()
				errs[i] = rt.resume(workflowPath, pattern, checkpointPath, "", nil)
			}()
			select {
			case <-asleep:
			case <-done:
				// The command ended before it slept; the checks below say why.
			}
		}
		close(wake)
		ended.Wait()
	}
}

// A resume with no decision flag of a park that is not a wait is refused as
// it was before a wait state existed, with the same text and status.
func TestWorkflowResume_NoDecisionFlagIsStillRefusedForAnyOtherPark(t *testing.T) {
	c := newWaitCommand(t, 3600)
	parked, err := proto.Marshal(&loomv1.WorkflowCheckpoint{
		CheckpointVersion: orchestration.CheckpointVersion,
		WorkflowId:        "cool-down-error",
		PatternType:       "state_machine",
		StatePath:         []string{"COOL_DOWN"},
		SuspendReason:     loomv1.SuspendReason_SUSPEND_REASON_ERROR,
		Error:             "the step could not run",
		CreatedAtMs:       time.Now().UnixMilli(),
	})
	require.NoError(t, err, "build the checkpoint")
	require.NoError(t, os.WriteFile(c.checkpoint(), parked, 0o600), "write the checkpoint file")

	out, status := c.run("resume", 60)
	assert.Equal(t, 1, status, "the resume is refused; its output:\n%s", out)
	assert.Contains(t, out, `❌ exactly one of --approve, --revise "feedback", or --reject is required`, "the refusal, as before")
	assert.NotContains(t, out, "Resuming workflow", "nothing was started")
	assert.Equal(t, parked, c.checkpointBytes(), "the checkpoint file is not changed")
}

// timerCheckpoint is a state machine's checkpoint that waits at state until
// at.
func timerCheckpoint(state string, at time.Time) *loomv1.WorkflowCheckpoint {
	ckpt := machineCheckpoint(state, loomv1.SuspendReason_SUSPEND_REASON_TIMER)
	ckpt.ResumeAtMs = at.UnixMilli()
	return ckpt
}

// resumeDecisionFor settles the decision of a resume from the flags and the
// checkpoint: one row for each case of a run that waits, at the top and in
// a child, and for a park of another reason.
func TestResumeDecisionFor(t *testing.T) {
	t.Parallel()
	at := time.Date(2027, 1, 31, 9, 0, 0, 0, time.UTC)
	before, after := at.Add(-90*time.Minute), at.Add(time.Second)
	wait := timerCheckpoint("COOL_DOWN", at)
	inChild := machineCheckpoint("DEV", loomv1.SuspendReason_SUSPEND_REASON_NESTED)
	inChild.NestedCheckpoint = timerCheckpoint("C_WAIT", at)
	gate := machineCheckpoint("WRITE", loomv1.SuspendReason_SUSPEND_REASON_GATE)
	decision := func(action loomv1.GateAction) *loomv1.GateDecision {
		return &loomv1.GateDecision{Action: action, Feedback: "words"}
	}

	tests := []struct {
		name     string
		ckpt     *loomv1.WorkflowCheckpoint
		decision *loomv1.GateDecision
		now      time.Time
		// want is the action of the decision that is applied; wantBy its
		// decided_by.
		want   loomv1.GateAction
		wantBy string
		// wantErr is the refusal, and wantIs an error it wraps.
		wantErr string
		wantIs  error
	}{
		{name: "a wait, no flag, after the time", ckpt: wait, now: after,
			want: loomv1.GateAction_GATE_ACTION_APPROVE, wantBy: waitDecidedBy},
		{name: "a wait, no flag, at the time", ckpt: wait, now: at,
			want: loomv1.GateAction_GATE_ACTION_APPROVE, wantBy: waitDecidedBy},
		{name: "a wait, no flag, before the time", ckpt: wait, now: before, wantIs: errWaitNotDue,
			wantErr: "the run waits for a time that has not come: the run waits at COOL_DOWN until 2027-01-31T09:00:00Z, which is in 1h30m0s. " +
				"It may go on then: run this command again. To go on now, add --approve; to end the run, add --reject. Nothing was changed"},
		{name: "a wait, no flag, a millisecond before the time", ckpt: wait, now: at.Add(-time.Millisecond), wantIs: errWaitNotDue,
			wantErr: "the run waits for a time that has not come: the run waits at COOL_DOWN until 2027-01-31T09:00:00Z, which is in less than 1s. " +
				"It may go on then: run this command again. To go on now, add --approve; to end the run, add --reject. Nothing was changed"},
		{name: "a wait, --approve, before the time", ckpt: wait, decision: decision(loomv1.GateAction_GATE_ACTION_APPROVE), now: before,
			want: loomv1.GateAction_GATE_ACTION_APPROVE},
		{name: "a wait, --approve, after the time", ckpt: wait, decision: decision(loomv1.GateAction_GATE_ACTION_APPROVE), now: after,
			want: loomv1.GateAction_GATE_ACTION_APPROVE},
		{name: "a wait, --reject, before the time", ckpt: wait, decision: decision(loomv1.GateAction_GATE_ACTION_REJECT), now: before,
			want: loomv1.GateAction_GATE_ACTION_REJECT},
		{name: "a wait, --revise, before the time", ckpt: wait, decision: decision(loomv1.GateAction_GATE_ACTION_REVISE), now: before,
			wantIs:  orchestration.ErrWaitDecision,
			wantErr: "--revise does not apply: the run waits for a time at COOL_DOWN, and a timer wait takes approve or reject. Nothing was changed"},
		{name: "a wait, --revise, after the time", ckpt: wait, decision: decision(loomv1.GateAction_GATE_ACTION_REVISE), now: after,
			wantIs:  orchestration.ErrWaitDecision,
			wantErr: "--revise does not apply: the run waits for a time at COOL_DOWN, and a timer wait takes approve or reject. Nothing was changed"},
		{name: "a wait in a child, no flag, after the time", ckpt: inChild, now: after,
			want: loomv1.GateAction_GATE_ACTION_APPROVE, wantBy: waitDecidedBy},
		{name: "a wait in a child, no flag, before the time", ckpt: inChild, now: before, wantIs: errWaitNotDue,
			wantErr: "the run waits for a time that has not come: the run waits at DEV › C_WAIT until 2027-01-31T09:00:00Z, which is in 1h30m0s. " +
				"It may go on then: run this command again. To go on now, add --approve; to end the run, add --reject. Nothing was changed"},
		{name: "a wait in a child, --revise", ckpt: inChild, decision: decision(loomv1.GateAction_GATE_ACTION_REVISE), now: after,
			wantIs:  orchestration.ErrWaitDecision,
			wantErr: "--revise does not apply: the run waits for a time at DEV › C_WAIT, and a timer wait takes approve or reject. Nothing was changed"},
		{name: "a gate, no flag", ckpt: gate, now: after, wantIs: errOneResumeDecision,
			wantErr: `exactly one of --approve, --revise "feedback", or --reject is required`},
		{name: "a gate, --revise", ckpt: gate, decision: decision(loomv1.GateAction_GATE_ACTION_REVISE), now: after,
			want: loomv1.GateAction_GATE_ACTION_REVISE},
		{name: "a pipeline's gate, no flag", ckpt: gatedCheckpoint("pipeline-1"), now: after, wantIs: errOneResumeDecision,
			wantErr: `exactly one of --approve, --revise "feedback", or --reject is required`},
		{name: "a pipeline's gate, --approve", ckpt: gatedCheckpoint("pipeline-1"), decision: decision(loomv1.GateAction_GATE_ACTION_APPROVE), now: after,
			want: loomv1.GateAction_GATE_ACTION_APPROVE},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := resumeDecisionFor(tt.ckpt, tt.decision, tt.now)
			if tt.wantErr != "" {
				require.Error(t, err, "the resume is refused")
				assert.Equal(t, tt.wantErr, err.Error(), "the refusal")
				assert.True(t, errors.Is(err, tt.wantIs), "the refusal wraps %v", tt.wantIs)
				assert.Nil(t, got, "a refused resume has no decision")
				return
			}
			require.NoError(t, err, "the resume is taken")
			assert.Equal(t, tt.want, got.GetAction(), "the decision that is applied")
			assert.Equal(t, tt.wantBy, got.GetDecidedBy(), "who decided")
			if tt.decision != nil {
				assert.Same(t, tt.decision, got, "a decision the flags gave is applied as it is")
			}
		})
	}
}

// buildResumeDecision gives no decision and no error for a command with no
// decision flag, and refuses more than one.
func TestBuildResumeDecision(t *testing.T) {
	origApprove, origReject, origRevise := resumeApprove, resumeReject, resumeRevise
	t.Cleanup(func() { resumeApprove, resumeReject, resumeRevise = origApprove, origReject, origRevise })
	for _, tc := range []struct {
		name            string
		approve, reject bool
		revise          string
		want            loomv1.GateAction
		wantNone        bool
		wantErr         bool
	}{
		{name: "no flag", wantNone: true},
		{name: "--approve", approve: true, want: loomv1.GateAction_GATE_ACTION_APPROVE},
		{name: "--reject", reject: true, want: loomv1.GateAction_GATE_ACTION_REJECT},
		{name: "--revise", revise: "again", want: loomv1.GateAction_GATE_ACTION_REVISE},
		{name: "--approve and --reject", approve: true, reject: true, wantErr: true},
		{name: "all three", approve: true, reject: true, revise: "again", wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resumeApprove, resumeReject, resumeRevise = tc.approve, tc.reject, tc.revise
			got, err := buildResumeDecision()
			switch {
			case tc.wantErr:
				require.ErrorIs(t, err, errOneResumeDecision, "more than one decision flag is refused")
				assert.Nil(t, got, "a refusal has no decision")
			case tc.wantNone:
				require.NoError(t, err, "no decision flag is not refused here")
				assert.Nil(t, got, "no decision flag gives no decision")
			default:
				require.NoError(t, err, "one decision flag")
				assert.Equal(t, tc.want, got.GetAction(), "the decision of the flag")
				assert.Equal(t, tc.revise, got.GetFeedback(), "the feedback of --revise")
			}
		})
	}
}

// The text of a park at a wait, at the top and in a child: the banner, the
// state path, until when, and the commands in their order, the one with no
// decision flag first and no --revise.
func TestRenderPark_AWaitSaysUntilWhenAndHowToTakeTheRunUp(t *testing.T) {
	t.Parallel()
	const file = "looms workflow resume wf.yaml wf.checkpoint.pb --user alice"
	at := time.Date(2027, 1, 31, 9, 0, 0, 250_000_000, time.UTC)
	inChild := machineCheckpoint("DEV", loomv1.SuspendReason_SUSPEND_REASON_NESTED)
	inChild.NestedCheckpoint = timerCheckpoint("C_WAIT", at)
	target := resumeTarget{workflowPath: "wf.yaml", checkpointPath: "wf.checkpoint.pb", user: "alice", stored: true}

	for _, tc := range []struct {
		name string
		ckpt *loomv1.WorkflowCheckpoint
		want []string
	}{
		{name: "a wait", ckpt: timerCheckpoint("COOL_DOWN", at), want: []string{
			"⏸  WORKFLOW PARKED — WAITING FOR A TIME",
			"State:  COOL_DOWN",
			"Reason: A wait state (wait) waits until 2027-01-31T09:00:00.25Z. The run may go on then. No command of looms takes it up by itself.",
			"💾 Checkpoint written: wf.checkpoint.pb",
			"Take the run up with one of:",
			"  " + file,
			"      Go on when the time has passed. Before that the command refuses, says when the run may go on, and changes nothing.",
			"  " + file + " --approve",
			"      Go on now, also before the time. The wait state does not run again.",
			"  " + file + " --reject",
			"      End the run. Nothing more runs.",
			"If wf.checkpoint.pb is lost, the checkpoint is also stored under workflow ID machine-1:",
			"  looms workflow resume wf.yaml --workflow-id machine-1 --user alice",
		}},
		{name: "a wait in a child", ckpt: inChild, want: []string{
			"⏸  WORKFLOW PARKED — WAITING FOR A TIME",
			"State:  DEV › C_WAIT",
			"        The last state is in a child run. Your decision goes to that child.",
			"Reason: A wait state (wait) waits until 2027-01-31T09:00:00.25Z. The run may go on then. No command of looms takes it up by itself.",
			"  " + file,
			"  " + file + " --approve",
			"  " + file + " --reject",
			"  looms workflow resume wf.yaml --workflow-id machine-1 --user alice",
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			out := renderSuspension(tc.ckpt, target)
			lines := strings.Split(out, "\n")
			from := 0
			for _, want := range tc.want {
				found := -1
				for i := from; i < len(lines); i++ {
					if lines[i] == want {
						found = i
						break
					}
				}
				require.NotEqual(t, -1, found, "the output must have the line %q after line %d:\n%s", want, from, out)
				from = found + 1
			}
			assert.NotContains(t, out, "--revise", "a wait takes no revision")
			assert.NotContains(t, out, "asks:", "a wait asks no question")
			assert.NotContains(t, out, "Error:", "a wait is not an error")
		})
	}
}

// The lines `looms workflow resume` prints for a run that waits, before it
// applies a decision.
func TestWaitResumeNotice(t *testing.T) {
	t.Parallel()
	at := time.Date(2027, 1, 31, 9, 0, 0, 0, time.UTC)
	wait := orchestration.TimerPark{Path: []string{"COOL_DOWN"}, ResumeAt: at}
	for _, tc := range []struct {
		name   string
		action loomv1.GateAction
		now    time.Time
		want   string
	}{
		{name: "approve after the time", action: loomv1.GateAction_GATE_ACTION_APPROVE, now: at.Add(time.Minute),
			want: "   The time of the wait has passed (2027-01-31T09:00:00Z): the run goes on."},
		{name: "approve before the time", action: loomv1.GateAction_GATE_ACTION_APPROVE, now: at.Add(-48 * time.Hour),
			want: "   The run waits until 2027-01-31T09:00:00Z, which is in 48h0m0s: --approve ends the wait now."},
		{name: "reject", action: loomv1.GateAction_GATE_ACTION_REJECT, now: at.Add(-48 * time.Hour),
			want: "   The run waited until 2027-01-31T09:00:00Z."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.want, waitResumeNotice(wait, tc.action, tc.now), "the line")
		})
	}
	assert.Equal(t, "   Parked at: COOL_DOWN (a timer wait), decision: GATE_ACTION_APPROVE",
		resumeNotice(timerCheckpoint("COOL_DOWN", at), loomv1.GateAction_GATE_ACTION_APPROVE), "the line that names the park")
	assert.Equal(t, "\n🛑 Workflow rejected at state COOL_DOWN, where it parked on a timer wait. No further states run.",
		rejectedNotice(timerCheckpoint("COOL_DOWN", at)), "the line for --reject")
}
