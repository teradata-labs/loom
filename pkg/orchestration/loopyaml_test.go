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
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
)

// The loader, checked against fixtures.
//
// Each file in testdata/machines is loaded through LoadWorkflowFromYAML and
// compared, key for key and edge for edge, to its table in
// machine_fixtures_test.go. The YAML and the table are both written by hand:
// a difference is a loader defect or a fixture edited without its table.

// TestMachineFixtures_LoadAsWritten checks every fixture loads to exactly the
// machine its table describes: no key lost, no edge added.
func TestMachineFixtures_LoadAsWritten(t *testing.T) {
	t.Parallel()

	names := make([]string, 0, len(machineFixtures))
	for name := range machineFixtures {
		names = append(names, name)
	}
	sort.Strings(names)

	for _, name := range names {
		want := machineFixtures[name]
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			sm := loadMachineFixture(t, name)

			t.Run("machine keys", func(t *testing.T) {
				assert.Equal(t, want.entry, sm.GetEntryState(), "entry_state")
				assert.Equal(t, want.maxTransitions, sm.GetMaxTransitions(), "max_transitions")
				assert.InDelta(t, want.maxCostUSD, sm.GetMaxCostUsd(), 0.0001, "max_cost_usd")
				assert.Equal(t, want.logicSeat, sm.GetLogicSeat(), "logic_seat")
				assert.ElementsMatch(t, want.loopback, sm.GetLoopbackStates(),
					"loopback_states: the wrong set makes a healthy walk stop as stalled")
				assert.ElementsMatch(t, want.bubble, sm.GetBubbleSignals(),
					"bubble_signals: a bubbling signal belongs to whoever started the run")

				assert.Len(t, sm.GetSignalFields(), len(want.signalFields), "signal_fields: number of signals")
				for signal, fields := range want.signalFields {
					got, ok := sm.GetSignalFields()[signal]
					require.True(t, ok, "signal %q lost its required fields", signal)
					assert.ElementsMatch(t, fields, got.GetFields(), "signal_fields[%s]", signal)
				}
			})

			t.Run("states", func(t *testing.T) {
				for _, terminal := range want.terminals {
					st, ok := sm.GetStates()[terminal]
					require.True(t, ok, "terminal %s is missing", terminal)
					assert.True(t, st.GetTerminal(), "%s must be terminal", terminal)
					assert.Nil(t, st.GetBody(), "terminal %s must have no body", terminal)
				}
				assert.Len(t, sm.GetStates(), len(want.bodies)+len(want.terminals),
					"the fixture declares a state its table does not, or the reverse")

				for stateName, body := range want.bodies {
					st, ok := sm.GetStates()[stateName]
					require.True(t, ok, "state %s is missing", stateName)
					assert.False(t, st.GetTerminal(), "%s has a body and must not be terminal", stateName)
					assertBody(t, stateName, body, st)
				}
			})

			t.Run("every routed edge", func(t *testing.T) {
				for key, edge := range want.routes {
					state, signal := key[0], key[1]
					st, ok := sm.GetStates()[state]
					require.True(t, ok, "state %s is missing", state)
					tr, ok := st.GetRoute()[signal]
					require.True(t, ok, "%s/%s is in the table and not in the fixture", state, signal)

					assert.Equal(t, edge.target, tr.GetNextState(), "%s/%s next_state", state, signal)
					if edge.via == "" {
						assert.Nil(t, tr.GetNextTool(), "%s/%s must not compute its destination", state, signal)
					} else {
						require.NotNil(t, tr.GetNextTool(), "%s/%s must compute its destination", state, signal)
						assert.Equal(t, edge.via, tr.GetNextTool().GetTool(), "%s/%s next_tool", state, signal)
					}
					if edge.hook == "" {
						assert.Nil(t, tr.GetHook(), "%s/%s must have no hook", state, signal)
					} else {
						require.NotNil(t, tr.GetHook(), "%s/%s must have a hook", state, signal)
						assert.Equal(t, edge.hook, tr.GetHook().GetTool(), "%s/%s hook", state, signal)
					}
					assert.Equal(t, edge.checkpoint, tr.GetCheckpoint(), "%s/%s checkpoint", state, signal)
					assert.Equal(t, edge.enter, tr.GetEnter(), "%s/%s enter", state, signal)
					assert.ElementsMatch(t, edge.dismiss, tr.GetDismiss(), "%s/%s dismiss", state, signal)
				}
			})

			t.Run("no edge the table does not have", func(t *testing.T) {
				for stateName, st := range sm.GetStates() {
					for signal := range st.GetRoute() {
						_, ok := want.routes[[2]string{stateName, signal}]
						assert.True(t, ok, "%s/%s is routed in the fixture and not in the table", stateName, signal)
					}
				}
			})

			t.Run("unrouted signals stay unrouted", func(t *testing.T) {
				for _, key := range want.unrouted {
					st, ok := sm.GetStates()[key[0]]
					require.True(t, ok, "state %s is missing", key[0])
					_, routed := st.GetRoute()[key[1]]
					assert.False(t, routed,
						"%s/%s must stop the walk: a route for it takes a decision from the caller", key[0], key[1])
					if vocab := st.GetVocab(); len(vocab) > 0 {
						assert.Contains(t, vocab, key[1],
							"%s/%s must be a signal the state may give, or it is a malfunction and not a stop", key[0], key[1])
					}
				}
			})
		})
	}
}

// assertBody compares one loaded state body to its row in the table.
func assertBody(t *testing.T, stateName string, want wantBody, st *loomv1.WorkflowState) {
	t.Helper()

	assert.ElementsMatch(t, want.vocab, st.GetVocab(), "%s vocab", stateName)
	if want.gate == nil {
		assert.Nil(t, st.GetHitlGate(), "%s must have no gate", stateName)
	} else {
		got := st.GetHitlGate()
		require.NotNil(t, got, "%s must have a gate", stateName)
		assert.Equal(t, want.gate.GetPromptTemplate(), got.GetPromptTemplate(), "%s gate prompt_template", stateName)
		assert.Equal(t, want.gate.GetRequestType(), got.GetRequestType(), "%s gate request_type", stateName)
		assert.Equal(t, want.gate.GetTimeoutSeconds(), got.GetTimeoutSeconds(), "%s gate timeout_seconds", stateName)
		assert.Equal(t, want.gate.GetMaxRevisions(), got.GetMaxRevisions(), "%s gate max_revisions", stateName)
		assert.Equal(t, want.gate.GetOnTimeout(), got.GetOnTimeout(), "%s gate on_timeout", stateName)
		assert.Equal(t, want.gate.GetReviseTargetStageId(), got.GetReviseTargetStageId(), "%s gate revise_target_stage_id", stateName)
	}

	switch {
	case want.agent != "":
		b := st.GetAgent()
		require.NotNil(t, b, "%s must be an agent state", stateName)
		assert.Equal(t, want.agent, b.GetAgentId(), "%s agent_id", stateName)
		assert.Equal(t, want.instructions, b.GetInstructions(), "%s instructions", stateName)
		assert.Equal(t, want.suffix, b.GetSessionKeySuffix(), "%s session_key_suffix", stateName)
		assert.Equal(t, want.forkOf, b.GetForkOf(), "%s fork_of", stateName)

	case want.tool != "":
		b := st.GetTool()
		require.NotNil(t, b, "%s must be a tool state", stateName)
		assert.Equal(t, want.tool, b.GetTool(), "%s tool name", stateName)
		assert.Len(t, b.GetParams(), len(want.params), "%s tool params", stateName)
		for k, v := range want.params {
			assert.Equal(t, v, b.GetParams()[k], "%s tool param %s", stateName, k)
		}
		if want.args == nil {
			assert.Nil(t, b.GetArgs(), "%s must have no args", stateName)
		} else {
			assert.Equal(t, want.args, b.GetArgs().AsMap(), "%s tool args", stateName)
		}
		assert.Equal(t, want.outputVar, b.GetOutputVar(), "%s tool output_var", stateName)
		assert.Equal(t, want.status, b.GetRouteOn() == loomv1.ToolRouteOn_TOOL_ROUTE_ON_STATUS, "%s tool route_on: status", stateName)

	case want.delegate != nil:
		b := st.GetDelegate()
		require.NotNil(t, b, "%s must be a delegate state", stateName)
		d := want.delegate
		assert.Equal(t, d.named, b.GetWorkflowName(), "%s delegate workflow name", stateName)
		assert.Equal(t, d.itemsKey, b.GetItemsKey(), "%s delegate items_key", stateName)
		assert.Equal(t, d.dirTemplate, b.GetDirTemplate(), "%s delegate dir_template", stateName)
		assert.Equal(t, d.step, b.GetStep(), "%s delegate step", stateName)
		assert.Equal(t, d.maxParallel, b.GetMaxParallel(), "%s delegate max_parallel", stateName)
		assert.InDelta(t, d.minBudgetUSD, b.GetMinBudgetUsd(), 0.0001, "%s delegate min_budget_usd", stateName)
		assert.Len(t, b.GetVars(), len(d.vars), "%s delegate vars", stateName)
		for k, v := range d.vars {
			assert.Equal(t, v, b.GetVars()[k], "%s delegate var %s", stateName, k)
		}
		if d.named != "" {
			assert.Nil(t, b.GetWorkflow(), "%s names its child and must not also carry one", stateName)
			return
		}
		child := b.GetWorkflow().GetStateMachine()
		require.NotNil(t, child, "%s must carry a child state machine", stateName)
		assert.Equal(t, d.inlineEntry, child.GetEntryState(), "%s child entry_state", stateName)
		got := make([]string, 0, len(child.GetStates()))
		for name := range child.GetStates() {
			got = append(got, name)
		}
		assert.ElementsMatch(t, d.inlineStates, got, "%s child states", stateName)

	default:
		t.Fatalf("table row for %s names no body", stateName)
	}
}

// TestMachineFixtures_EveryFileHasATable keeps the directory and the table in
// step: a fixture with no table is a file nothing checks.
func TestMachineFixtures_EveryFileHasATable(t *testing.T) {
	t.Parallel()

	paths, err := filepath.Glob(filepath.Join("testdata", "machines", "*.yaml"))
	require.NoError(t, err, "glob testdata/machines")
	require.NotEmpty(t, paths, "testdata/machines holds no fixture")

	var files []string
	for _, path := range paths {
		files = append(files, strings.TrimSuffix(filepath.Base(path), ".yaml"))
	}
	tables := make([]string, 0, len(machineFixtures))
	for name := range machineFixtures {
		tables = append(tables, name)
	}
	assert.ElementsMatch(t, tables, files, "testdata/machines and machineFixtures must name the same machines")

	for _, name := range walkedFixtures {
		entries, err := os.ReadDir(filepath.Join("testdata", "walks", name))
		require.NoError(t, err, "testdata/walks/%s must exist", name)
		assert.NotEmpty(t, entries, "machine %s is listed as walked and has no walk", name)
	}
}
