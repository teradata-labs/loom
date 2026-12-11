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
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/observability"
)

// GetPatternType names each pattern with the name its executor writes in
// WorkflowResult.pattern_type. A state machine is "state_machine", not
// "unknown".
func TestGetPatternTypeNamesEachPattern(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		pattern *loomv1.WorkflowPattern
		want    string
	}{
		{name: "debate", pattern: &loomv1.WorkflowPattern{Pattern: &loomv1.WorkflowPattern_Debate{}}, want: "debate"},
		{name: "fork join", pattern: &loomv1.WorkflowPattern{Pattern: &loomv1.WorkflowPattern_ForkJoin{}}, want: "fork_join"},
		{name: "pipeline", pattern: &loomv1.WorkflowPattern{Pattern: &loomv1.WorkflowPattern_Pipeline{}}, want: "pipeline"},
		{name: "parallel", pattern: &loomv1.WorkflowPattern{Pattern: &loomv1.WorkflowPattern_Parallel{}}, want: "parallel"},
		{name: "conditional", pattern: &loomv1.WorkflowPattern{Pattern: &loomv1.WorkflowPattern_Conditional{}}, want: "conditional"},
		{name: "iterative", pattern: &loomv1.WorkflowPattern{Pattern: &loomv1.WorkflowPattern_Iterative{}}, want: "iterative_pipeline"},
		{name: "swarm", pattern: &loomv1.WorkflowPattern{Pattern: &loomv1.WorkflowPattern_Swarm{}}, want: "swarm"},
		{name: "state machine", pattern: &loomv1.WorkflowPattern{Pattern: &loomv1.WorkflowPattern_StateMachine{}}, want: "state_machine"},
		{name: "no pattern", pattern: &loomv1.WorkflowPattern{}, want: "unknown"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.want, GetPatternType(tc.pattern), "GetPatternType names the pattern")
		})
	}
}

// A state machine's progress events carry the same pattern type as its
// result, so a host's progress stream and its task board name the pattern.
func TestAStateMachineReportsItsPatternTypeInProgress(t *testing.T) {
	store := machineStore(t)
	model := &answers{say: func(string, int, string) string { return `{"signal":"ok"}` }}
	worker := machineAgent(t, "worker", store, model)

	var mu sync.Mutex
	var types []string
	orch := NewOrchestrator(Config{
		PatternPolicy: PatternPolicy{Operator: true},
		Logger:        zaptest.NewLogger(t),
		Tracer:        observability.NewNoOpTracer(),
		ProgressCallback: func(ev WorkflowProgressEvent) {
			mu.Lock()
			defer mu.Unlock()
			types = append(types, ev.PatternType)
		},
	})
	orch.RegisterAgent("worker", worker)

	p := wrap(&loomv1.StateMachinePattern{EntryState: "WORK", States: map[string]*loomv1.WorkflowState{
		"WORK": {Body: &loomv1.WorkflowState_Agent{Agent: &loomv1.AgentState{AgentId: "worker", Instructions: "say ok"}},
			Route: map[string]*loomv1.Transition{"ok": to("DONE")}},
		"DONE": {Terminal: true},
	}})
	p.WorkflowId = "pattern-type"
	result, err := orch.ExecutePattern(context.Background(), p)
	require.NoError(t, err, "the machine runs")
	assert.Equal(t, result.GetPatternType(), GetPatternType(p), "GetPatternType matches the result's pattern type")

	mu.Lock()
	defer mu.Unlock()
	require.NotEmpty(t, types, "the orchestrator reports progress")
	for i, got := range types {
		assert.Equal(t, "state_machine", got, "progress event %d names the state machine", i)
	}
}
