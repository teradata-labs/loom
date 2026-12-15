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
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/agent"
	loomconfig "github.com/teradata-labs/loom/pkg/config"
	"github.com/teradata-labs/loom/pkg/orchestration"
)

// Only the file named on the command line is the operator's own, and not
// when it is in the saved-workflows folder, which a remote caller of looms
// serve can write through the weaver. --trust makes such a file the
// operator's own. Symlinks are resolved before the file is judged.
func TestWorkflowFileTrusted(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	saved := filepath.Join(root, "workflows")
	require.NoError(t, os.MkdirAll(filepath.Join(saved, "team"), 0o750), "make the saved-workflows folder")
	write := func(path string) string {
		require.NoError(t, os.WriteFile(path, []byte("kind: Workflow\n"), 0o600), "write %s", path)
		return path
	}
	outside := write(filepath.Join(root, "mine.yaml"))
	inside := write(filepath.Join(saved, "helper.yaml"))
	nested := write(filepath.Join(saved, "team", "deep.yaml"))
	link := filepath.Join(root, "link.yaml")
	require.NoError(t, os.Symlink(inside, link), "link a file outside the folder to a saved workflow")
	savedLink := filepath.Join(root, "saved-link")
	require.NoError(t, os.Symlink(saved, savedLink), "link a folder to the saved-workflows folder")

	tests := []struct {
		name  string
		path  string
		saved string
		trust bool
		want  bool
	}{
		{name: "a file outside the saved-workflows folder is the operator's", path: outside, saved: saved, want: true},
		{name: "a saved workflow is remote", path: inside, saved: saved},
		{name: "a saved workflow in a subfolder is remote", path: nested, saved: saved},
		{name: "a link outside the folder to a saved workflow is remote", path: link, saved: saved},
		{name: "a saved workflow reached through a linked folder is remote", path: filepath.Join(savedLink, "helper.yaml"), saved: saved},
		{name: "a saved-workflows folder given through a link still holds its files", path: inside, saved: savedLink},
		{name: "--trust makes a saved workflow the operator's", path: inside, saved: saved, trust: true, want: true},
		{name: "with no saved-workflows folder no file is in it", path: outside, saved: filepath.Join(root, "none"), want: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := workflowFileTrusted(tt.path, tt.saved, tt.trust)
			require.NoError(t, err, "the file's place can be judged")
			assert.Equal(t, tt.want, got, "trust of %s", tt.path)
		})
	}

	_, err := workflowFileTrusted(filepath.Join(root, "missing.yaml"), saved, false)
	assert.Error(t, err, "a file that cannot be resolved is not judged trusted")
}

// The shipped sample's CHECK state runs shell_execute. Run through the
// runtime of looms workflow run from the saved-workflows folder, it is held to
// workflows.remote_tool_state_tools (empty) and refused before any state runs;
// with --trust it walks to its terminal.
func TestWorkflowRun_ASavedFileIsRemoteUnlessTrusted(t *testing.T) {
	for _, trust := range []bool{false, true} {
		t.Run(map[bool]string{false: "without --trust", true: "with --trust"}[trust], func(t *testing.T) {
			llm := &noteLLM{}
			isolateWorkflowStorage(t)
			installSampleAgents(t)
			raw, err := os.ReadFile(filepath.Join(sampleMachineDir, "workflows", "note-and-check.yaml")) // #nosec G304 -- a fixed path in this repository
			require.NoError(t, err, "read the sample")
			require.NoError(t, os.MkdirAll(savedWorkflowsDir(), 0o750), "make the saved-workflows folder")
			path := filepath.Join(savedWorkflowsDir(), "note-and-check.yaml")
			require.NoError(t, os.WriteFile(path, raw, 0o600), "save the sample as a saved workflow")
			pattern, err := orchestration.LoadWorkflowFromYAML(path)
			require.NoError(t, err, "load the saved sample")

			trusted, err := workflowFileTrusted(path, savedWorkflowsDir(), trust)
			require.NoError(t, err, "judge the file")
			require.Equal(t, trust, trusted, "a saved file is trusted only with --trust")

			rt, err := newWorkflowRuntime()
			require.NoError(t, err, "newWorkflowRuntime")
			t.Cleanup(rt.Close)
			rt.newLLM = func() (agent.LLMProvider, string) { return llm, "scripted" }
			require.NoError(t, rt.startOrchestrator(pattern, false, trusted), "start the orchestrator as looms workflow run does")

			ctx := rt.runContext(context.Background())
			err = rt.orchestrator.CanWalk(ctx, pattern)
			if !trust {
				require.ErrorIs(t, err, orchestration.ErrRemoteToolNotAllowed, "a saved file's shell_execute is not listed")
				assert.ErrorContains(t, err, "--trust", "the refusal names --trust")
				_, err = rt.orchestrator.ExecutePattern(ctx, pattern)
				require.ErrorIs(t, err, orchestration.ErrRemoteToolNotAllowed, "the run is refused")
				assert.Empty(t, llm.turns(), "no state runs")
				return
			}
			require.NoError(t, err, "a trusted file can be walked")
			_, err = rt.orchestrator.ExecutePattern(ctx, pattern)
			require.NoError(t, err, "a trusted file walks to its terminal")
			assert.Len(t, llm.turns(), 1, "its agent state ran")
		})
	}
}

// stopOnceMachine is a state machine for the CLI runtime: the agent step
// WRITE names the sample's agent (so the tool states may use its
// shell_execute), then FAN runs an inline child whose PREP appends a line to
// prep.log and whose REVIEW stops once on "hitl", a word the child's loop
// does not route. The run parks with the child standing at REVIEW.
func stopOnceMachine(dir string) string {
	return `apiVersion: loom/v1
kind: Workflow
metadata:
  name: stop-once
spec:
  type: state-machine
  entry_state: WRITE
  states:
    WRITE:
      agent:
        agent_id: note-writer
        instructions: Write one sentence.
      vocab: [written]
      route:
        written: FAN
    FAN:
      delegate:
        workflow:
          type: state-machine
          entry_state: PREP
          states:
            PREP:
              tool:
                name: shell_execute
                params:
                  command: "echo prep >> ` + dir + `/prep.log; echo ok"
              vocab: [ok]
              route:
                ok: REVIEW
            REVIEW:
              tool:
                name: shell_execute
                params:
                  command: "if [ -f ` + dir + `/reviewed ]; then echo ok; else touch ` + dir + `/reviewed; echo hitl; fi"
              vocab: [ok, hitl]
              route:
                ok: DONE
            DONE:
              terminal: true
      vocab: [done]
      route:
        done: DONE
    DONE:
      terminal: true
`
}

// The reviewer's Q-A: looms workflow resume runs in a new process, where the
// engine's records of the first process are gone, so a stopped child ran
// again from its entry. The checkpoint file the CLI writes now carries the
// records: a resume by a second runtime, from that file, takes the child up
// at REVIEW, and PREP runs once.
func TestWorkflowResume_AStoppedChildIsTakenUpInANewProcess(t *testing.T) {
	isolateWorkflowStorage(t)
	installSampleAgents(t)
	work := filepath.Join(loomconfig.GetLoomDataDir(), "work")
	require.NoError(t, os.MkdirAll(work, 0o750), "make the work folder")
	file := filepath.Join(t.TempDir(), "stop-once.yaml")
	require.NoError(t, os.WriteFile(file, []byte(stopOnceMachine(work)), 0o600), "write the workflow")
	ckptPath := filepath.Join(t.TempDir(), "stop-once.checkpoint.pb")

	process := func() *workflowRuntime {
		pattern, err := orchestration.LoadWorkflowFromYAML(file)
		require.NoError(t, err, "load the workflow")
		rt, err := newWorkflowRuntime()
		require.NoError(t, err, "newWorkflowRuntime")
		rt.newLLM = func() (agent.LLMProvider, string) { return &noteLLM{}, "scripted" }
		require.NoError(t, rt.startOrchestrator(pattern, false, true), "start the orchestrator as the CLI does")
		return rt
	}
	pattern, err := orchestration.LoadWorkflowFromYAML(file)
	require.NoError(t, err, "load the workflow")

	first := process()
	_, err = first.orchestrator.ExecutePattern(first.runContext(context.Background()), pattern)
	var parked *orchestration.WorkflowSuspended
	require.ErrorAs(t, err, &parked, "the child stops at REVIEW and the run parks")
	_, err = persistCheckpoint(context.Background(), first.openCheckpoints, first.logger, ckptPath, parked.Checkpoint)
	require.NoError(t, err, "write the checkpoint file as looms workflow run does")
	first.Close()

	second := process()
	t.Cleanup(second.Close)
	ckpt, err := readCheckpointFile(ckptPath)
	require.NoError(t, err, "read the checkpoint file as looms workflow resume does")
	_, err = second.orchestrator.ResumeWorkflow(second.runContext(context.Background()), pattern, ckpt,
		&loomv1.GateDecision{Action: loomv1.GateAction_GATE_ACTION_APPROVE})
	require.NoError(t, err, "the resume in the second process runs to the terminal")

	log, err := os.ReadFile(filepath.Join(work, "prep.log")) // #nosec G304 -- a file this test made
	require.NoError(t, err, "read what PREP wrote")
	assert.Equal(t, "prep\n", string(log), "PREP ran once: the child was taken up at REVIEW, not run again from its entry")
}

// The remedy that looms serve's refusal ends with is the text serve really
// builds (WorkflowsConfig.patternPolicy with forRun false), not a text the
// test supplies: it names workflows.remote_tool_state_tools and the restart,
// and it does not carry the path of the config file, because it goes to a
// remote caller. The shipped example's CHECK state calls shell_execute,
// which the serve defaults do not list.
func TestServePolicy_TheShippedExampleIsRefusedWithServesRemedy(t *testing.T) {
	rt, pattern := startSampleRuntime(t, &noteLLM{})
	cfgPath := filepath.Join(t.TempDir(), "looms.yaml")
	var empty WorkflowsConfig
	rt.orchestrator.SetPatternPolicy(empty.patternPolicy(cfgPath, false))

	err := rt.orchestrator.CanWalk(rt.runContext(context.Background()), pattern)
	require.ErrorIs(t, err, orchestration.ErrRemoteToolNotAllowed, "the serve defaults list no tool")
	assert.ErrorContains(t, err, "add the tool to workflows.remote_tool_state_tools in the looms.yaml of this server (the server log names the file) and restart looms serve",
		"the refusal ends with the remedy looms serve sets")
	assert.NotContains(t, err.Error(), cfgPath, "a refusal that goes to a remote caller must not carry the path of the server's config file")
	assert.NotContains(t, err.Error(), filepath.Dir(cfgPath), "nor the folder the file is in")
}
