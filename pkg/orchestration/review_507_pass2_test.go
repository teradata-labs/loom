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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/observability"
)

// dismiss("*") ends the conversations this run opened for its seats, and no
// other. A seat "dev" keyed by a suite and a seat "dev-lead" both run. The
// conversation r1-dev-x belongs to another run, whose id is r1-dev, and its
// seat x. Its id begins with the keyed seat's base "r1-dev-", so a match on
// that prefix ended it too.
func TestDismissAllMatchesTheRunsOwnSeatsExactly(t *testing.T) {
	t.Parallel()
	store := machineStore(t)
	dev := machineAgent(t, "dev", store, &hearingLLM{})
	lead := machineAgent(t, "dev-lead", store, &hearingLLM{})
	orch := NewOrchestrator(Config{Logger: zaptest.NewLogger(t), Tracer: observability.NewNoOpTracer()})
	orch.RegisterAgent("dev", dev)
	orch.RegisterAgent("dev-lead", lead)

	ctx := context.Background()
	require.NotNil(t, dev.CreateSession(ctx, "r1-dev-x", "r1-dev-x"), "open the other run's conversation")

	p := wrap(&loomv1.StateMachinePattern{EntryState: "DEV", States: map[string]*loomv1.WorkflowState{
		"DEV": {
			Body:  &loomv1.WorkflowState_Agent{Agent: &loomv1.AgentState{AgentId: "dev", SessionKeySuffix: "{suite}"}},
			Route: map[string]*loomv1.Transition{"done": to("LEAD")},
		},
		"LEAD": {
			Body: &loomv1.WorkflowState_Agent{Agent: &loomv1.AgentState{AgentId: "dev-lead"}},
			Route: map[string]*loomv1.Transition{"done": {
				Target: &loomv1.Transition_NextState{NextState: "END"}, Dismiss: []string{DismissAll},
			}},
		},
		"END": {Terminal: true},
	}})
	p.WorkflowId = "r1"

	_, err := orch.ExecutePattern(WithRunVars(ctx, map[string]string{"suite": "unit"}), p)
	require.NoError(t, err, "the run must finish")

	left := map[string]bool{}
	for _, s := range dev.ListSessions() {
		left[s.ID] = true
	}
	for _, s := range lead.ListSessions() {
		left[s.ID] = true
	}
	assert.False(t, left["r1-dev-unit"], "the run's keyed seat must be ended")
	assert.False(t, left["r1-dev-lead"], "the run's dev-lead seat must be ended")
	assert.True(t, left["r1-dev-x"], "a conversation of run r1-dev was ended by run r1")
}
