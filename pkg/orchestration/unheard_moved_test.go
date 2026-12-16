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
	"fmt"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/observability"
)

// A list entry can give its child a folder (`dir`). The engine takes a
// child's folder from the list as it is at each entry, for a child it
// starts and for a child it takes up: a held child is no exception. Here
// the first list places the child for b in one/b, and the child stops at
// its gate there. The next list places it in two/b. The gate still shows
// the answer the child gave in one/b, and its gated step is not run again.
// Approved, the child goes on in two/b: the step after its gate runs there.
// What the child wrote before it stopped is in the folder it had then.
func TestAHeldChildThatANewListMovesGoesOnInTheNewFolder(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const id = "moved"
	tools := newScriptTools(2, func(tool, item string, call int) string {
		switch tool {
		case "list":
			if call == 1 {
				return `{"signal": "listed", "items": [{"item": "a", "dir": "one/a"}, {"item": "b", "dir": "one/b"}]}`
			}
			return `{"signal": "listed", "items": [{"item": "a", "dir": "one/a"}, {"item": "b", "dir": "two/b"}]}`
		case "pre":
			switch {
			case item == "b":
				return "go"
			case call == 1:
				return "the fixture for a is missing\nstuck"
			}
			return "skip"
		case "confirm":
			return fmt.Sprintf("%s call %d\nconfirmed", item, call)
		case "ship":
			return "shipped"
		case "replan":
			return "relist"
		}
		return ""
	})
	orch := NewOrchestrator(Config{PatternPolicy: PatternPolicy{Operator: true}, Logger: zap.NewNop(),
		Tracer: observability.NewNoOpTracer(), ToolExecutor: tools})
	spec := func() *loomv1.WorkflowPattern {
		p := replanning(id)
		sm := p.GetStateMachine()
		sm.Dir = "moved-held-child"
		child := sm.GetStates()["FORK"].GetDelegate().GetWorkflow().GetStateMachine()
		child.GetStates()["GATED"].Route["confirmed"] = to("SHIP")
		child.States["SHIP"] = &loomv1.WorkflowState{
			Body:  &loomv1.WorkflowState_Tool{Tool: &loomv1.ToolState{Tool: "ship", Params: map[string]string{"item": "{item}"}}},
			Route: map[string]*loomv1.Transition{"shipped": to("DONE")}}
		return p
	}
	folder := func(sub string) string { return filepath.Join(testLoomDataDir, "moved-held-child", sub) }

	_, err := orch.ExecutePattern(ctx, spec())
	var parked *WorkflowSuspended
	require.ErrorAs(t, err, &parked, "the gate of the held child is put to a person")
	require.Equal(t, 2, tools.called()["list:"], "precondition: the second list was written")
	park := ParkOf(parked.Checkpoint)
	require.Equal(t, id+"-FORK-b", park.At.GetWorkflowId(), "the park is of the child for b")
	assert.Contains(t, park.At.GetPendingGate().GetStageOutput(), "b call 1", "the gate shows the answer the child gave in its first folder")
	assert.Equal(t, []string{folder("one/b")}, tools.ranIn("confirm", "b"), "the gated step ran once, in the folder of the first list")

	result, err := orch.ResumeWorkflow(ctx, spec(), parked.Checkpoint, approve())
	require.NoError(t, err, "the gate is answered: the run ends")
	assert.Equal(t, "DONE", result.GetMetadata()["terminal_state"], "the run ends at DONE")
	assert.Equal(t, []string{folder("one/b")}, tools.ranIn("confirm", "b"), "the gated step is not run again in the new folder")
	assert.Equal(t, []string{folder("two/b")}, tools.ranIn("ship", "b"), "the step after the gate runs in the folder the list gives now")
}
