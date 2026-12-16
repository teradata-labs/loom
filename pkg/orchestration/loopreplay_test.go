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
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/observability"
	"github.com/teradata-labs/loom/pkg/shuttle"
	"go.uber.org/zap/zaptest"
)

// Written walks, replayed through the engine.
//
// testdata/walks/<machine>/<case>.jsonl is a walk written by hand: each line
// names the state the engine must enter, the signal that state answers with,
// and what the engine must do with it (see testdata/README.md). The harness
// answers every state with its written signal and the engine does the rest.
// The engine's own report of each transition (RunObserver.Transitioned), each
// hook and destination tool it calls, each checkpoint it writes and the way
// each run stops are compared with the file, line by line.
//
// No model is called: every state body is replaced by one replay tool, so the
// routing table is what is under test. devlead_fidelity_test.go walks a
// fixture with agents and child machines in place.

// walkStep is one line of a walk file.
type walkStep struct {
	From       string `json:"from"`
	Signal     string `json:"signal"`
	To         string `json:"to"`
	Hook       string `json:"hook"`
	Via        string `json:"via"`
	Checkpoint bool   `json:"checkpoint"`
	Parks      bool   `json:"parks"`
	Ends       bool   `json:"ends"`
}

// loadWalks reads every walk file of one machine, keyed by file name. A line
// that does not parse, or that names a field the format does not have, fails
// the test: a walk that is silently shortened checks less than it says.
func loadWalks(t *testing.T, machine string) map[string][]walkStep {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join("testdata", "walks", machine, "*.jsonl"))
	require.NoError(t, err, "glob walks of %s", machine)
	require.NotEmpty(t, paths, "machine %s has no walk in testdata/walks", machine)

	walks := map[string][]walkStep{}
	for _, path := range paths {
		raw, err := os.ReadFile(path) // #nosec G304 -- path comes from a glob under testdata
		require.NoError(t, err, "read %s", path)
		var steps []walkStep
		for n, line := range strings.Split(string(raw), "\n") {
			if strings.TrimSpace(line) == "" {
				continue
			}
			var step walkStep
			dec := json.NewDecoder(strings.NewReader(line))
			dec.DisallowUnknownFields()
			require.NoError(t, dec.Decode(&step), "%s line %d", path, n+1)
			require.NotEmpty(t, step.From, "%s line %d has no from", path, n+1)
			require.NotEmpty(t, step.Signal, "%s line %d has no signal", path, n+1)
			require.NotEqual(t, step.Parks, step.To != "", "%s line %d: a line parks or names where it goes", path, n+1)
			steps = append(steps, step)
		}
		require.NotEmpty(t, steps, "%s holds no step", path)
		walks[filepath.Base(path)] = steps
	}
	return walks
}

// replayBodyTool is the one tool every state body is replaced with.
const replayBodyTool = "replay_body"

// seenStep is what the engine did on the way out of one visit.
type seenStep struct {
	to         string
	hook       string
	via        string
	checkpoint bool
}

// walkReplayer answers the engine from a written walk and records what the
// engine did. It is the run's ToolExecutor and its RunObserver. The engine
// calls it from one goroutine per run; the mutex keeps the race detector's
// reading of that honest.
type walkReplayer struct {
	mu     sync.Mutex
	steps  []walkStep
	cursor int
	seen   []seenStep
	hooks  map[string]bool
	vias   map[string]bool
}

// newWalkReplayer builds a replayer for one walk over one machine. The hook
// and destination tools are read from the machine, so a tool call is known
// for what it is by its name.
func newWalkReplayer(sm *loomv1.StateMachinePattern, steps []walkStep) *walkReplayer {
	r := &walkReplayer{
		steps: steps,
		seen:  make([]seenStep, len(steps)),
		hooks: map[string]bool{},
		vias:  map[string]bool{},
	}
	for _, st := range sm.GetStates() {
		for _, tr := range st.GetRoute() {
			if h := tr.GetHook(); h != nil {
				r.hooks[h.GetTool()] = true
			}
			if v := tr.GetNextTool(); v != nil {
				r.vias[v.GetTool()] = true
			}
		}
	}
	return r
}

// Execute answers a state body with the written signal, a destination tool
// with the written next state, and a hook with nothing.
func (r *walkReplayer) Execute(_ context.Context, toolName string, params map[string]interface{}) (*shuttle.Result, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if toolName == replayBodyTool {
		state, _ := params[ParamState].(string)
		if r.cursor >= len(r.steps) {
			return nil, fmt.Errorf("replay: the walk is over and the engine entered %s", state)
		}
		step := r.steps[r.cursor]
		if step.From != state {
			return nil, fmt.Errorf("replay: the walk enters %s and the engine entered %s", step.From, state)
		}
		r.cursor++
		return &shuttle.Result{Success: true, Data: "output of " + state + "\n" + step.Signal}, nil
	}

	if r.cursor == 0 {
		return nil, fmt.Errorf("replay: tool %q called before any state ran", toolName)
	}
	leaving := r.cursor - 1
	switch {
	case r.vias[toolName]:
		r.seen[leaving].via = toolName
		return &shuttle.Result{Success: true, Data: r.steps[leaving].To}, nil
	case r.hooks[toolName]:
		r.seen[leaving].hook = toolName
		return &shuttle.Result{Success: true, Data: ""}, nil
	}
	return nil, fmt.Errorf("replay: the machine names no tool %q", toolName)
}

// Transitioned records where the engine says it went.
func (r *walkReplayer) Transitioned(_ context.Context, _, _, _, entering string, _ map[string]string, _ float64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.cursor > 0 {
		r.seen[r.cursor-1].to = entering
	}
}

// Checkpointed records that the edge being crossed wrote a checkpoint.
func (r *walkReplayer) Checkpointed(_ context.Context, _ *loomv1.WorkflowCheckpoint) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.cursor > 0 {
		r.seen[r.cursor-1].checkpoint = true
	}
}

// ChildStarted is part of RunObserver. No body is a child here.
func (r *walkReplayer) ChildStarted(context.Context, string, string, *loomv1.WorkflowPattern) {}

// ChildEnded is part of RunObserver. No body is a child here.
func (r *walkReplayer) ChildEnded(context.Context, string, string, string, string, map[string]string) {
}

func (r *walkReplayer) position() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.cursor
}

// replayable is a fixture with every state body replaced by the replay tool.
func replayable(t *testing.T, machine string, steps int) *loomv1.StateMachinePattern {
	t.Helper()
	sm := loadMachineFixture(t, machine)
	for _, st := range sm.GetStates() {
		if !st.GetTerminal() {
			st.Body = &loomv1.WorkflowState_Tool{Tool: &loomv1.ToolState{Tool: replayBodyTool}}
		}
	}
	// Room for the whole walk: the stall bound is not what these walks test.
	sm.MaxTransitions = int32(steps + 8) // #nosec G115 -- a walk file has tens of lines
	return sm
}

// TestMachineWalks_EngineFollowsTheWrittenWalk replays every written walk and
// compares what the engine did with every line of it.
func TestMachineWalks_EngineFollowsTheWrittenWalk(t *testing.T) {
	t.Parallel()

	for _, machine := range walkedFixtures {
		walks := loadWalks(t, machine)
		names := make([]string, 0, len(walks))
		for name := range walks {
			names = append(names, name)
		}
		sort.Strings(names)

		for _, name := range names {
			steps := walks[name]
			t.Run(machine+"/"+name, func(t *testing.T) {
				t.Parallel()

				sm := replayable(t, machine, len(steps))
				replayer := newWalkReplayer(sm, steps)
				orch := NewOrchestrator(Config{
					PatternPolicy: PatternPolicy{Operator: true},
					Logger:        zaptest.NewLogger(t),
					Tracer:        observability.NewNoOpTracer(),
					ToolExecutor:  replayer,
					RunObserver:   replayer,
				})

				// One run per segment: a line after a park or an end starts
				// a new run at its own state.
				for segment := 0; replayer.position() < len(steps); segment++ {
					require.Less(t, segment, len(steps), "the replay made no progress")
					start := replayer.position()
					sm.EntryState = steps[start].From
					pattern := &loomv1.WorkflowPattern{
						Pattern:    &loomv1.WorkflowPattern_StateMachine{StateMachine: sm},
						WorkflowId: fmt.Sprintf("walk-%s-%d", strings.TrimSuffix(name, ".jsonl"), segment),
					}
					result, err := orch.ExecutePattern(context.Background(), pattern)

					end := replayer.position()
					require.Greater(t, end, start, "the run entered no state (err=%v)", err)
					last := steps[end-1]

					var suspended *WorkflowSuspended
					switch {
					case errors.As(err, &suspended):
						require.True(t, last.Parks,
							"line %d (%s/%s): the engine stopped (%s) where the walk goes on to %q",
							end, last.From, last.Signal, suspended.Checkpoint.GetSuspendReason(), last.To)
						assert.Equal(t, loomv1.SuspendReason_SUSPEND_REASON_UNROUTABLE,
							suspended.Checkpoint.GetSuspendReason(),
							"line %d: a signal nothing routes must stop the run as unroutable", end)
						assert.Equal(t, []string{last.From}, suspended.Checkpoint.GetStatePath(),
							"line %d: the stop must say where the run stands", end)
					case err != nil:
						require.NoError(t, err, "line %d (%s/%s)", end, last.From, last.Signal)
					default:
						require.True(t, last.Ends,
							"line %d (%s/%s): the run ended where the walk does not end", end, last.From, last.Signal)
						assert.Equal(t, last.To, result.GetMetadata()["terminal_state"],
							"line %d: the run ended in the wrong terminal state", end)
						assert.Equal(t, fmt.Sprint(end-start), result.GetMetadata()["transitions"],
							"line %d: the run must count one transition per line of its segment", end)
					}

					for i := start; i < end-1; i++ {
						assert.False(t, steps[i].Parks || steps[i].Ends,
							"line %d (%s/%s): the walk stops here and the engine went on", i+1, steps[i].From, steps[i].Signal)
					}
				}

				for i, step := range steps {
					got := replayer.seen[i]
					assert.Equal(t, step.To, got.to, "line %d (%s/%s): where the engine went", i+1, step.From, step.Signal)
					assert.Equal(t, step.Hook, got.hook, "line %d (%s/%s): hook called", i+1, step.From, step.Signal)
					assert.Equal(t, step.Via, got.via, "line %d (%s/%s): destination tool called", i+1, step.From, step.Signal)
					assert.Equal(t, step.Checkpoint, got.checkpoint, "line %d (%s/%s): checkpoint written", i+1, step.From, step.Signal)
				}
			})
		}
	}
}

// TestMachineWalks_CoverEveryEdge is the coverage floor: every routed edge of
// a walked machine is crossed by a walk, every walk line that goes on names an
// edge of the machine, and every unrouted signal of the table stops a walk.
func TestMachineWalks_CoverEveryEdge(t *testing.T) {
	t.Parallel()

	for _, machine := range walkedFixtures {
		t.Run(machine, func(t *testing.T) {
			t.Parallel()
			want := machineFixtures[machine]

			crossed := map[[2]string]bool{}
			parked := map[[2]string]bool{}
			for name, steps := range loadWalks(t, machine) {
				for i, step := range steps {
					key := [2]string{step.From, normalizeSignal(step.Signal)}
					if step.Parks {
						_, routed := want.routes[key]
						assert.False(t, routed, "%s line %d parks on %s/%s, which the machine routes", name, i+1, key[0], key[1])
						parked[key] = true
						continue
					}
					edge, routed := want.routes[key]
					require.True(t, routed, "%s line %d crosses %s/%s, which the machine does not route", name, i+1, key[0], key[1])
					if edge.target != "" {
						assert.Equal(t, edge.target, step.To, "%s line %d: the table sends %s/%s elsewhere", name, i+1, key[0], key[1])
					}
					assert.Equal(t, edge.hook, step.Hook, "%s line %d: hook of %s/%s", name, i+1, key[0], key[1])
					assert.Equal(t, edge.via, step.Via, "%s line %d: destination tool of %s/%s", name, i+1, key[0], key[1])
					assert.Equal(t, edge.checkpoint, step.Checkpoint, "%s line %d: checkpoint of %s/%s", name, i+1, key[0], key[1])
					crossed[key] = true
				}
			}
			for key := range want.routes {
				assert.True(t, crossed[key], "no walk crosses %s/%s", key[0], key[1])
			}
			stops := 0
			for _, key := range want.unrouted {
				if parked[key] {
					stops++
				}
			}
			assert.NotZero(t, stops, "no walk of %s stops on a signal the table leaves unrouted", machine)
		})
	}
}
