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
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/observability"
	"go.uber.org/zap/zaptest"
)

// The release fixture, walked with its bodies in place.
//
// loopyaml_test.go proves testdata/machines/release.yaml loads as written and
// loopreplay_test.go proves the engine follows its routing table. Both leave
// the bodies out. Here the fixture runs as a caller would run it: scripted
// agents take the agent states, a scripted ToolExecutor takes the tool states,
// hooks and destination tools, and the two delegate states run the child
// machines written into them.

// releasePattern loads the release fixture as a pattern with a run id.
func releasePattern(t *testing.T, runID string) *loomv1.WorkflowPattern {
	t.Helper()
	pattern, err := LoadWorkflowFromYAML(filepath.Join("testdata", "machines", "release.yaml"))
	require.NoError(t, err, "release fixture must load")
	pattern.WorkflowId = runID
	return pattern
}

// TestReleaseFixture_WalksWithAgentsAndChildren drives the fixture from PLAN
// to DONE and checks the path, the order of the tool calls, what each agent
// was sent, and that the last edge dismisses every conversation of the run.
func TestReleaseFixture_WalksWithAgentsAndChildren(t *testing.T) {
	t.Parallel()

	store := machineStore(t)
	actions := newScriptedActions()
	actions.signals = map[string]string{
		"announce":  "announced",
		"run-build": "compiled",
		"inspect":   "inspected",
		"audit":     "clean",
	}
	// The lead accepts the unit and the destination tool says no unit is
	// left, so the walk goes on to INSPECT.
	actions.advances = map[string][]string{"next-unit": {"INSPECT"}}

	orch := NewOrchestrator(Config{
		PatternPolicy: PatternPolicy{Operator: true},
		Logger:        zaptest.NewLogger(t),
		Tracer:        observability.NewNoOpTracer(),
		ToolExecutor:  actions,
	})
	leadLLM := newRecordingLLMProvider(
		"plan v1\nplanned",       // PLAN, first entry
		"plan v2\nplanned",       // PLAN, after the reviewer asked for changes
		"unit is good\naccepted", // ACCEPT
	)
	orch.RegisterAgent("lead", machineAgent(t, "lead", store, leadLLM))
	orch.RegisterAgent("plan_reviewer", machineAgent(t, "plan_reviewer", store,
		newRecordingLLMProvider("needs work\nchanges", "good\nagreed")))
	orch.RegisterAgent("writer", machineAgent(t, "writer", store,
		newRecordingLLMProvider("notes\nwritten")))
	orch.RegisterAgent("editor", machineAgent(t, "editor", store,
		newRecordingLLMProvider("no errors\nclean")))

	result, err := orch.ExecutePattern(context.Background(), releasePattern(t, "release-walk"))
	require.NoError(t, err, "the walk must reach a terminal state")

	// PLAN -> PLAN_REVIEW -> PLAN -> PLAN_REVIEW -> ANNOUNCE -> BUILD
	//   -> ACCEPT -> (next-unit) INSPECT -> DOCUMENT -> PROOFREAD -> SIGN_OFF
	//   -> DONE: eleven edges.
	assert.Equal(t, "DONE", result.Metadata["terminal_state"], "terminal state")
	assert.Equal(t, "11", result.Metadata["transitions"], "number of transitions")

	// The child machines' terminals are the delegate states' signals: BUILT
	// routes as "built" and PASSED as "passed". Each tool body ran once, in
	// the order of the path.
	assert.Equal(t, []string{"announce", "run-build", "inspect", "audit"}, actions.actionCalls,
		"tool states and child tool states, in order")
	assert.Equal(t, []string{"next-unit"}, actions.advanceCalls, "destination tool calls")
	// A checkpoint edge is the engine's own work and calls no tool.
	assert.Equal(t, []string{"unit=first", "notes=commit"}, actions.transitionCalls, "edge hook calls")

	// The lead is one agent over PLAN, PLAN again and ACCEPT, and each visit
	// carries the instructions of its state.
	prompts := leadLLM.recordedPrompts()
	require.Len(t, prompts, 3, "the lead takes three turns")
	assert.Contains(t, prompts[0], "write-plan", "first entry carries the state's instructions")
	assert.Contains(t, prompts[1], "Step PLAN\n\nwrite-plan", "a return carries its step and instructions")
	assert.Contains(t, prompts[2], "accept-unit", "a different state carries its own instructions")

	// SIGN_OFF/passed dismisses every conversation of the run.
	for _, role := range []string{"lead", "plan_reviewer", "writer", "editor"} {
		ag, err := orch.GetAgent(context.Background(), role)
		require.NoError(t, err, "agent %s is registered", role)
		for _, s := range ag.ListSessions() {
			assert.NotContains(t, s.ID, "release-walk",
				"the last edge dismisses every agent; session %s is still held", s.ID)
		}
	}
}

// TestReleaseFixture_UnroutedChildSignalStopsTheRun checks the negative case:
// a child that answers with a signal its machine does not route stops, the
// delegate state reports that as an escalation, and the parent, which routes
// nothing for it, stops as unroutable. No default branch resolves it.
func TestReleaseFixture_UnroutedChildSignalStopsTheRun(t *testing.T) {
	t.Parallel()

	store := machineStore(t)
	actions := newScriptedActions()
	actions.signals = map[string]string{"announce": "announced", "run-build": "needs-person"}

	orch := NewOrchestrator(Config{
		PatternPolicy: PatternPolicy{Operator: true},
		Logger:        zaptest.NewLogger(t),
		Tracer:        observability.NewNoOpTracer(),
		ToolExecutor:  actions,
	})
	orch.RegisterAgent("lead", machineAgent(t, "lead", store,
		newRecordingLLMProvider("plan\nplanned")))
	orch.RegisterAgent("plan_reviewer", machineAgent(t, "plan_reviewer", store,
		newRecordingLLMProvider("good\nagreed")))
	orch.RegisterAgent("writer", machineAgent(t, "writer", store, newRecordingLLMProvider()))
	orch.RegisterAgent("editor", machineAgent(t, "editor", store, newRecordingLLMProvider()))

	_, err := orch.ExecutePattern(context.Background(), releasePattern(t, "release-stop"))
	require.Error(t, err, "the run must stop")

	var suspended *WorkflowSuspended
	require.ErrorAs(t, err, &suspended, "the stop must be a suspension that carries a checkpoint")
	assert.Equal(t, loomv1.SuspendReason_SUSPEND_REASON_UNROUTABLE, suspended.Checkpoint.SuspendReason,
		"a child stopped on an unrouted signal must surface as unroutable")
	assert.Equal(t, []string{"BUILD"}, suspended.Checkpoint.StatePath, "the run stands at the delegate state")
	word, said := stopOf(suspended.Checkpoint)
	assert.Equal(t, EscalatedSignal, word, "the delegate state reports the child's stop as an escalation")
	assert.Contains(t, said, "needs-person", "the stop must carry the signal the child stopped on")
	assert.Equal(t, []string{"announce", "run-build"}, actions.actionCalls, "no state after BUILD ran")
}
