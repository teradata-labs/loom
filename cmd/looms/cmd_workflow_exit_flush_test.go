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
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"go.uber.org/zap"
	"google.golang.org/protobuf/proto"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/orchestration"
)

// The environment of the child process of TestAFailedWorkflowCommandExportsItsTrace.
const (
	// exitChildCommand is the command the child runs: "run" or "resume".
	exitChildCommand = "LOOMS_TEST_WORKFLOW_EXIT_COMMAND"
	// exitChildOTLP is the OTLP endpoint the child exports to.
	exitChildOTLP = "LOOMS_TEST_WORKFLOW_EXIT_OTLP"
	// exitChildDir holds the child's workflow file and checkpoint file.
	exitChildDir = "LOOMS_TEST_WORKFLOW_EXIT_DIR"
)

// slowMachine is a state machine whose first state runs longer than the
// command's --timeout of one second, so the run fails after that state
// started. NOTE is never reached; it names the agent whose tools the tool
// state runs with.
const slowMachine = `apiVersion: loom/v1
kind: Workflow
metadata:
  name: slow-run
  description: A tool state that outlasts the command's timeout.
spec:
  type: state-machine
  entry_state: SLOW
  states:
    SLOW:
      tool:
        name: shell_execute
        params:
          command: "sleep 5"
      route:
        finished: NOTE
    NOTE:
      agent:
        agent_id: note-writer
        instructions: Write one sentence.
      vocab: [written]
      route:
        written: DONE
    DONE:
      terminal: true
`

// TestWorkflowCommandChildProcess is the body of a child process, and not a
// test of its own. TestAFailedWorkflowCommandExportsItsTrace starts this test
// binary again with exitChildCommand set, and this function then runs the
// handler of `looms workflow run` or `looms workflow resume` as the binary
// does: the handler ends the process itself when the command fails. Without
// exitChildCommand it is skipped.
func TestWorkflowCommandChildProcess(t *testing.T) {
	command := os.Getenv(exitChildCommand)
	if command == "" {
		t.Skip("runs only as the child process of TestAFailedWorkflowCommandExportsItsTrace")
	}
	dir := os.Getenv(exitChildDir)

	// What looms.yaml would hold. The model is never called: the run fails
	// in its first state, which is a tool state.
	config = &Config{}
	config.LLM.Provider = "ollama"
	config.LLM.OllamaEndpoint = "http://127.0.0.1:9"
	config.Observability.Enabled = true
	config.Observability.Mode = "otel"
	config.Observability.OTLPEndpoint = os.Getenv(exitChildOTLP)
	config.Observability.OTLPInsecure = true
	workflowUser = ""
	workflowTimeout = 1
	workflowSuspendTo = filepath.Join(dir, "next.checkpoint.pb")

	workflow := filepath.Join(dir, "slow.yaml")
	switch command {
	case "run":
		runWorkflow(runCmd, []string{workflow})
	case "resume":
		resumeApprove = true
		runResume(resumeCmd, []string{workflow, filepath.Join(dir, "slow.checkpoint.pb")})
	default:
		t.Fatalf("unknown command %q", command)
	}
	// The handler returned, so the command did not fail: the process ends
	// with status 0, and the parent test says so.
}

// spanSink is an OTLP/HTTP receiver that keeps every span it is sent.
type spanSink struct {
	srv   *httptest.Server
	mu    sync.Mutex
	spans []*tracepb.Span
}

func newSpanSink(t *testing.T) *spanSink {
	t.Helper()
	sink := &spanSink{}
	sink.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 16<<20))
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		var payload coltracepb.ExportTraceServiceRequest
		if err := proto.Unmarshal(body, &payload); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		sink.mu.Lock()
		for _, rs := range payload.GetResourceSpans() {
			for _, ss := range rs.GetScopeSpans() {
				sink.spans = append(sink.spans, ss.GetSpans()...)
			}
		}
		sink.mu.Unlock()
		w.Header().Set("Content-Type", "application/x-protobuf")
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(sink.srv.Close)
	return sink
}

// named is the spans the sink holds with this name.
func (s *spanSink) named(name string) []*tracepb.Span {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []*tracepb.Span
	for _, span := range s.spans {
		if span.GetName() == name {
			out = append(out, span)
		}
	}
	return out
}

func (s *spanSink) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.spans)
}

// A `looms workflow run` or `looms workflow resume` whose run fails exports
// the spans of what ran, the failure among them, before the process ends
// with status 1. The command is run in a child process, because it ends its
// process. Before the fix the handler called os.Exit(1) while the runtime's
// Close, which shuts the OTLP tracer down and so sends the spans, was still
// deferred: the failed run exported nothing.
//
// Which span carries the failure is the engine's: the span of the tool call
// that was stopped, the span of the run itself (workflow.state_machine, or
// workflow.state_machine.resume), and for a run also workflow.execution. A
// resume has no workflow.execution span.
func TestAFailedWorkflowCommandExportsItsTrace(t *testing.T) {
	tests := []struct {
		command string
		// runSpan is the span of the run itself.
		runSpan string
		// failed is the spans that carry the failure.
		failed []string
	}{
		{command: "run", runSpan: "workflow.state_machine", failed: []string{"state_machine.tool", "workflow.state_machine", "workflow.execution"}},
		{command: "resume", runSpan: "workflow.state_machine.resume", failed: []string{"state_machine.tool", "workflow.state_machine.resume"}},
	}
	for _, tt := range tests {
		t.Run(tt.command, func(t *testing.T) {
			isolateWorkflowStorage(t)
			// `looms workflow resume` reads the stored record of the run
			// before it takes the checkpoint up, so the store needs its tables.
			migrateWorkflowStorage(t)
			installSampleAgents(t)
			sink := newSpanSink(t)

			dir := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(dir, "slow.yaml"), []byte(slowMachine), 0o600), "write the workflow file")
			// A park on a step that could not run: APPROVE runs SLOW again.
			parked, err := proto.Marshal(&loomv1.WorkflowCheckpoint{
				CheckpointVersion: orchestration.CheckpointVersion,
				WorkflowId:        "slow-run-parked",
				PatternType:       "state_machine",
				StatePath:         []string{"SLOW"},
				SuspendReason:     loomv1.SuspendReason_SUSPEND_REASON_ERROR,
				Error:             "the step could not run",
				CreatedAtMs:       time.Now().UnixMilli(),
			})
			require.NoError(t, err, "build the checkpoint")
			require.NoError(t, os.WriteFile(filepath.Join(dir, "slow.checkpoint.pb"), parked, 0o600), "write the checkpoint file")

			child := exec.Command(os.Args[0], "-test.run=^TestWorkflowCommandChildProcess$", "-test.count=1") // #nosec G204 -- this test binary, with fixed arguments
			child.Env = append(os.Environ(),
				exitChildCommand+"="+tt.command,
				exitChildOTLP+"="+sink.srv.URL+"/v1/traces",
				exitChildDir+"="+dir,
				// The child exports where this test says, and nowhere else.
				"LOOM_OTLP_ENDPOINT=", "OTEL_EXPORTER_OTLP_ENDPOINT=", "OTEL_EXPORTER_OTLP_TRACES_ENDPOINT=",
				"LOOM_OTLP_HEADERS=", "OTEL_EXPORTER_OTLP_HEADERS=", "OTEL_EXPORTER_OTLP_TRACES_HEADERS=",
			)
			out, err := child.CombinedOutput()
			var exit *exec.ExitError
			require.ErrorAs(t, err, &exit, "the command must fail; its output:\n%s", out)
			require.Equal(t, 1, exit.ExitCode(), "the exit status of a failed run; its output:\n%s", out)
			require.Contains(t, string(out), "Execution failed", "precondition: the run was taken up and failed; its output:\n%s", out)

			assert.NotZero(t, sink.count(), "the failed run exported no span")
			assert.Len(t, sink.named("state_machine.state.SLOW"), 1, "the span of the state that ran")
			assert.Len(t, sink.named(tt.runSpan), 1, "the span of the run")
			for _, name := range tt.failed {
				spans := sink.named(name)
				if assert.Len(t, spans, 1, "the span %s", name) {
					assert.Equal(t, tracepb.Status_STATUS_CODE_ERROR, spans[0].GetStatus().GetCode(), "the span %s carries the failure", name)
				}
			}
		})
	}
}

// captureStderr is what fn writes to stderr.
func captureStderr(t *testing.T, fn func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	require.NoError(t, err, "open a pipe for stderr")
	orig := os.Stderr
	os.Stderr = w
	done := make(chan string)
	go func() {
		b, _ := io.ReadAll(r)
		done <- string(b)
	}()
	defer func() { os.Stderr = orig }()
	fn()
	_ = w.Close()
	os.Stderr = orig
	return <-done
}

// Every way `looms workflow run` and `looms workflow resume` can fail comes
// back to the caller as an error, with the text the command printed before:
// none ends the process itself. The process ends in one place
// (exitOnWorkflowFailure), after the runtime is closed. A case that ended
// the process here would end this test binary.
func TestWorkflowCommandFailuresComeBackToTheCaller(t *testing.T) {
	isolateWorkflowStorage(t)
	isolateGatewayEnv(t)
	isolateAWSEnv(t)
	origSuspend, origApprove, origReject, origRevise, origID := workflowSuspendTo, resumeApprove, resumeReject, resumeRevise, resumeWorkflowID
	t.Cleanup(func() {
		workflowSuspendTo, resumeApprove, resumeReject, resumeRevise, resumeWorkflowID = origSuspend, origApprove, origReject, origRevise, origID
	})
	resumeApprove, resumeReject, resumeRevise, resumeWorkflowID = false, false, "", ""

	dir := t.TempDir()
	missing := filepath.Join(dir, "no-such-workflow.yaml")
	machine := filepath.Join(dir, "slow.yaml")
	require.NoError(t, os.WriteFile(machine, []byte(slowMachine), 0o600), "write the workflow file")
	boom := errors.New("the model could not be reached")
	// A provider that is configured and cannot be built (a model id the
	// gateway does not take), which allows no other provider in its place.
	unbuildable := LLMConfig{Provider: "vercel", VercelGatewayModel: "gpt-5", VercelGatewayAPIKey: testGatewayKey}

	tests := []struct {
		name string
		// fail runs one way out of the command and returns its error.
		fail func(t *testing.T) error
		// printed says the command printed the failure itself, so the exit
		// point prints nothing more; stderr is that text.
		printed bool
		stderr  string
		// is, when set, is an error the failure must wrap.
		is error
	}{
		{name: "a run that failed", printed: true, stderr: "\n❌ Execution failed: the model could not be reached\n", is: boom,
			fail: func(*testing.T) error { return handleWorkflowOutcome(nil, machine, nil, boom, 0) }},
		{name: "a park whose checkpoint cannot be written", printed: true, stderr: "❌ Failed to persist checkpoint: failed to write checkpoint",
			fail: func(*testing.T) error {
				workflowSuspendTo = filepath.Join(dir, "no-such-folder", "wf.checkpoint.pb")
				return writeCheckpointAndPrintGate(&workflowRuntime{logger: zap.NewNop()}, machine, gatedCheckpoint("exit-park"))
			}},
		{name: "run: a workflow file that cannot be loaded", printed: true, stderr: "❌ Failed to load workflow:",
			fail: func(*testing.T) error { return executeWorkflow(missing) }},
		{name: "run: a provider that cannot be built", printed: true, stderr: "Not falling back",
			fail: func(*testing.T) error {
				config.LLM = unbuildable
				return executeWorkflow(machine)
			}},
		{name: "resume: no decision", stderr: "",
			fail: func(*testing.T) error { return resumeWorkflow(machine, filepath.Join(dir, "wf.checkpoint.pb")) }},
		{name: "resume: a workflow file that cannot be loaded", printed: true, stderr: "❌ Failed to load workflow:",
			fail: func(*testing.T) error {
				resumeApprove = true
				return resumeWorkflow(missing, filepath.Join(dir, "wf.checkpoint.pb"))
			}},
		{name: "resume: a checkpoint file that cannot be read", stderr: "",
			fail: func(*testing.T) error {
				resumeApprove = true
				return resumeWorkflow(machine, filepath.Join(dir, "no-such.checkpoint.pb"))
			}},
		{name: "resume: a provider that cannot be built, with the runtime open", printed: true, stderr: "Not falling back",
			fail: func(t *testing.T) error {
				config.LLM = unbuildable
				rt, err := newWorkflowRuntime()
				require.NoError(t, err, "newWorkflowRuntime")
				defer rt.Close()
				pattern, err := orchestration.LoadWorkflowFromYAML(machine)
				require.NoError(t, err, "load the workflow")
				return rt.startOrchestrator(pattern, false, true)
			}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			config.LLM = LLMConfig{}
			workflowSuspendTo = filepath.Join(dir, "wf.checkpoint.pb")
			resumeApprove = false

			var err error
			stderr := captureStderr(t, func() { captureStdout(t, func() { err = tt.fail(t) }) })
			require.Error(t, err, "the failure comes back to the caller")
			var printed *printedFailure
			assert.Equal(t, tt.printed, errors.As(err, &printed), "whether the command printed the failure itself")
			if tt.printed {
				assert.Contains(t, stderr, tt.stderr, "what the command printed")
			} else {
				assert.Empty(t, stderr, "the exit point prints this failure; nothing is printed before it")
			}
			if tt.is != nil {
				assert.ErrorIs(t, err, tt.is, "the cause stays reachable")
			}
		})
	}
}
