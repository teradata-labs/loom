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
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"google.golang.org/protobuf/proto"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/observability"
	"github.com/teradata-labs/loom/pkg/shuttle"
)

// keepsItsOutput is a child whose CHECK keeps its tool's output in the run
// variable `rows` (output_var) and has a gate with the default question.
func keepsItsOutput() *loomv1.WorkflowPattern {
	st := checkState(&loomv1.HITLGate{}, map[string]*loomv1.Transition{"checked": to("DONE")})
	st.GetTool().OutputVar = "rows"
	return wrap(&loomv1.StateMachinePattern{EntryState: "CHECK", States: map[string]*loomv1.WorkflowState{
		"CHECK": st, "DONE": {Terminal: true}}})
}

// fullOutput is an output of exactly MaxOutputVarBytes that ends with word:
// the most a child's output_var keeps.
func fullOutput(word string) string {
	return strings.Repeat("r", MaxOutputVarBytes-len(word)-1) + "\n" + word
}

// What it costs to hold stopped children, measured: eight children run at
// once, each keeps a 64 KiB output in a variable (the most output_var takes),
// and all eight stop at a gate. The run parks eight times, in list order,
// each child's step runs once, and no park fails for its size, with the
// state in the top run and with the state in a child run.
//
// The sizes are the figures the reference gives. A held checkpoint of such a
// child is 0.26 MB (the size of the 64 KiB output four times), and 0.35 MB
// in the note. The first checkpoint of the
// run is 2.7 MB, 2.45 MB of it the note for the seven children that wait,
// and each answer takes one child out. The engine before this change wrote
// 0.26 MB at the first park and ran the last child's step eight times.
//
// With the state in a child run, the note is in that run's checkpoint and
// not in its record: written there too (savedPlaceOf), the records of the
// walk are 2.5 MB at the second park, above MaxRecordsBytes, and the run
// fails after the first answer was applied.
func TestEightChildrenWithFullOutputVarsThatAllStopAreEachHeard(t *testing.T) {
	t.Parallel()
	items := []string{"a", "b", "c", "d", "e", "f", "g", "h"}
	tests := []struct {
		name string
		// spec is the run; forkIn is the checkpoint of the run whose FORK
		// holds the children, in the top run's checkpoint.
		spec   func(id string) *loomv1.WorkflowPattern
		forkIn func(top *loomv1.WorkflowCheckpoint) *loomv1.WorkflowCheckpoint
		where  string
	}{
		{name: "the state is in the top run", where: "FORK › CHECK",
			spec:   func(id string) *loomv1.WorkflowPattern { return forkOver(id, keepsItsOutput(), 8) },
			forkIn: func(top *loomv1.WorkflowCheckpoint) *loomv1.WorkflowCheckpoint { return top }},
		{name: "the state is in a child run", where: "RUN › FORK › CHECK",
			spec: func(id string) *loomv1.WorkflowPattern {
				p := running(forkOver("", keepsItsOutput(), 8))
				p.WorkflowId = id
				return p
			},
			forkIn: func(top *loomv1.WorkflowCheckpoint) *loomv1.WorkflowCheckpoint { return top.GetNestedCheckpoint() }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			const id = "wide"
			tools := &forkTools{meet: newMeeting(len(items)), items: strings.Join(items, ","), calls: map[string]int{},
				reply: func(string, int) *shuttle.Result { return &shuttle.Result{Success: true, Data: fullOutput("checked")} }}
			host := func() *Orchestrator {
				return NewOrchestrator(Config{PatternPolicy: PatternPolicy{Operator: true}, Logger: zap.NewNop(),
					Tracer: observability.NewNoOpTracer(), ToolExecutor: tools})
			}
			once := map[string]int{}
			for _, item := range items {
				once[item] = 1
			}

			_, err := host().ExecutePattern(ctx, tt.spec(id))
			for n, item := range items {
				var parked *WorkflowSuspended
				require.ErrorAs(t, err, &parked, "park %d: the gate of %s must be put to a person", n+1, item)
				ckpt := parked.Checkpoint
				park := ParkOf(ckpt)
				require.Equal(t, tt.where, park.Where(), "park %d: where", n+1)
				require.True(t, strings.HasSuffix(park.At.GetWorkflowId(), "-FORK-"+item), "park %d is of %s, in list order; it is of %s", n+1, item, park.At.GetWorkflowId())
				require.Equal(t, once, tools.called(), "park %d: each child's step has run once", n+1)

				held, readErr := decodeUnheard(tt.forkIn(ckpt).GetVars()[unheardKey("FORK")])
				require.NoError(t, readErr, "park %d: read the note", n+1)
				assert.Len(t, held, len(items)-n-1, "park %d: the children that still wait are held", n+1)
				note, records := len(tt.forkIn(ckpt).GetVars()[unheardKey("FORK")]), len(ckpt.GetVars()[recordsVar])
				t.Logf("park %d (%s): checkpoint %d bytes; note of the %d held children %d bytes; records %d bytes; the heard child's checkpoint %d bytes",
					n+1, item, proto.Size(ckpt), len(held), note, records, proto.Size(park.At))
				assert.LessOrEqual(t, records, MaxRecordsBytes, "park %d: the records are within their bound", n+1)
				if n == 0 {
					// The figures of the reference, with room for a change of a few percent.
					assert.InDelta(t, 0.2625e6, proto.Size(park.At), 0.015e6, "a held checkpoint of a child with a full output_var and a gate")
					assert.InDelta(t, 2.45e6, note, 0.15e6, "the note of seven such children")
					assert.InDelta(t, 2.71e6, proto.Size(ckpt), 0.15e6, "the first checkpoint of the run")
				}
				for run, saved := range savedRecordsOf(t, ckpt).Runs {
					for name := range saved.Vars {
						assert.False(t, strings.HasPrefix(name, unheardPrefix),
							"park %d: the record of %s carries %s, which no resume reads from it", n+1, run, name)
					}
				}
				_, err = host().ResumeWorkflow(ctx, tt.spec(id), cold(t, ckpt), approve())
			}
			require.NoError(t, err, "the eight gates are answered: the run ends")
			assert.Equal(t, once, tools.called(), "each child's step ran once")
		})
	}
}

// savedRecordsOf is the run records a top run's checkpoint carries.
func savedRecordsOf(t *testing.T, ckpt *loomv1.WorkflowCheckpoint) savedRecords {
	t.Helper()
	var saved savedRecords
	if raw := ckpt.GetVars()[recordsVar]; raw != "" {
		require.NoError(t, json.Unmarshal([]byte(raw), &saved), "read the checkpoint's records")
	}
	return saved
}

// The limit that is left. A child run that stops on a word nothing routes is
// taken up from its record, so the checkpoints it holds for its children are
// written there, and they count toward MaxRecordsBytes. Here one child stops
// on such a word in a child run that does not route it, beside seven
// children with full output variables that stop at their gates. The run
// does not park with records it cannot write: it fails where it would have
// parked, and the error says what to change.
//
// When the child that stops on the word is the first of the list, nothing
// was answered before the failure. When it is the second, the failure comes
// on the resume that approved the first child's gate: that resume returns
// the error, and the checkpoint the caller holds is the one before it.
func TestHeldChildrenOfAChildRunThatStopsOnAnUnroutedWordAreHeldToTheRecordsBound(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		// stuck is the child that stops on the word nothing routes.
		stuck string
		// parks is how many times the run parks before it fails.
		parks int
		// records is the size of the walk's records at the failure.
		records float64
	}{
		{name: "the first child stops on the word", stuck: "a", parks: 0, records: 3.06e6},
		{name: "the second child stops on the word, after the first was approved", stuck: "b", parks: 1, records: 2.69e6},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			tools := newScriptTools(8, func(tool, item string, _ int) string {
				switch tool {
				case "list":
					return `{"signal": "listed", "items": "a,b,c,d,e,f,g,h"}`
				case "pre":
					if item == tt.stuck {
						return "the ledger for " + item + " is missing\nstuck"
					}
					return "go"
				case "confirm":
					return fullOutput("confirmed")
				}
				return ""
			})
			host := func() *Orchestrator {
				return NewOrchestrator(Config{PatternPolicy: PatternPolicy{Operator: true}, Logger: zap.NewNop(),
					Tracer: observability.NewNoOpTracer(), ToolExecutor: tools})
			}
			// The child that stops on the word stops in PRE, before any
			// gate; the others keep the output of their gated step.
			spec := func() *loomv1.WorkflowPattern {
				child := gatedAfterPre()
				child.GetStateMachine().GetStates()["GATED"].GetTool().OutputVar = "rows"
				p := running(forkOver("", child, 8))
				p.WorkflowId = "wide-stuck"
				return p
			}

			_, err := host().ExecutePattern(ctx, spec())
			for n := 0; n < tt.parks; n++ {
				var parked *WorkflowSuspended
				require.ErrorAs(t, err, &parked, "park %d: the run parks while the records fit", n+1)
				_, err = host().ResumeWorkflow(ctx, spec(), cold(t, parked.Checkpoint), approve())
			}
			require.ErrorIs(t, err, ErrRecordsTooLarge, "the run fails where it would have parked")
			var parked *WorkflowSuspended
			assert.NotErrorAs(t, err, &parked, "no checkpoint is handed back")
			assert.ErrorContains(t, err, "or set max_parallel: 1 on a delegate state of a child run whose children stop together",
				"the error names the change that takes the held checkpoints away")
			assert.ErrorContains(t, err, "no checkpoint was written", "the error says that nothing was written")
			var big *recordsTooLarge
			if assert.ErrorAs(t, err, &big, "the error carries what was measured") {
				t.Logf("the records of the walk: %d bytes for %d child runs", big.bytes, big.runs)
				assert.InDelta(t, tt.records, big.bytes, 0.2e6, "the records with the held checkpoints")
			}
		})
	}
}
