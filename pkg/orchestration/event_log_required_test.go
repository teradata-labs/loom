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
	"github.com/teradata-labs/loom/pkg/agent"
	"github.com/teradata-labs/loom/pkg/observability"
)

// A state machine runs one turn at a time per session under the session
// lease, and it takes the event log as its proof of the lease. A machine whose
// agent has no event log is refused before any state runs: by CanWalk, at Execute,
// and at Resume. The error ends with the host's remedy: DefaultEventLogRemedy
// for an embedder, or the text the host set (looms serve names its config
// key). With an event log the same machine walks.
func TestAStateMachineRefusesAnAgentWithoutAnEventLog(t *testing.T) {
	model := &answers{say: func(string, int, string) string { return "done\n" + `{"signal":"ok"}` }}
	store := machineStore(t)
	cfg := agent.DefaultConfig()
	cfg.PatternConfig = agent.DefaultPatternConfig()
	cfg.PatternConfig.UseLLMClassifier = false
	noLog := agent.NewAgent(&mockBackend{}, model, agent.WithName("worker"), agent.WithConfig(cfg),
		agent.WithMemory(agent.NewMemoryWithStore(store)))
	require.False(t, noLog.HasEventLog(), "the agent under test has no event log")

	orch := NewOrchestrator(Config{PatternPolicy: PatternPolicy{Operator: true}, Logger: zaptest.NewLogger(t), Tracer: observability.NewNoOpTracer()})
	orch.RegisterAgent("worker", noLog)
	ctx := context.Background()
	p := oneStep("ASK")
	p.WorkflowId = "no-event-log"

	err := orch.CanWalk(ctx, p)
	require.ErrorIs(t, err, ErrNoEventLog, "CanWalk must refuse the machine")
	var canWalkRefusal *NotWalkable
	assert.ErrorAs(t, err, &canWalkRefusal, "CanWalk's refusal is a NotWalkable")
	assert.ErrorContains(t, err, DefaultEventLogRemedy, "with no remedy set, the refusal names the embedder's fix")
	assert.NotContains(t, err.Error(), "execution_log", "an embedder has no execution_log setting")
	assert.ErrorContains(t, err, `"worker"`, "the refusal must name the agent")

	orch.SetEventLogRemedy("set execution_log.enabled: true in /etc/loom/looms.yaml")
	err = orch.CanWalk(ctx, p)
	require.ErrorIs(t, err, ErrNoEventLog, "a host remedy does not change the error kind")
	assert.ErrorContains(t, err, "set execution_log.enabled: true in /etc/loom/looms.yaml", "the refusal ends with the host's remedy")
	assert.NotContains(t, err.Error(), DefaultEventLogRemedy, "the host's remedy replaces the embedder's")

	_, err = orch.ExecutePattern(ctx, p)
	require.ErrorIs(t, err, ErrNoEventLog, "Execute must refuse the machine")
	var notWalkable *NotWalkable
	assert.ErrorAs(t, err, &notWalkable, "the refusal is a NotWalkable")
	assert.Empty(t, model.told("ASK"), "no state may run when the machine is refused")

	exec := NewStateMachineExecutor(orch, p.GetStateMachine(), p.WorkflowId)
	_, err = exec.Resume(ctx, &loomv1.WorkflowCheckpoint{WorkflowId: p.WorkflowId, StatePath: []string{"ASK"}},
		&loomv1.GateDecision{Action: loomv1.GateAction_GATE_ACTION_APPROVE})
	require.ErrorIs(t, err, ErrNoEventLog, "Resume must refuse the machine")
	var resumeRefusal *NotWalkable
	assert.ErrorAs(t, err, &resumeRefusal, "Resume's refusal is a NotWalkable")
	assert.Empty(t, model.told("ASK"), "no state may run when a resume is refused")

	withLog := NewOrchestrator(Config{PatternPolicy: PatternPolicy{Operator: true}, Logger: zaptest.NewLogger(t), Tracer: observability.NewNoOpTracer()})
	withLog.RegisterAgent("worker", machineAgent(t, "worker", store, model))
	require.NoError(t, withLog.CanWalk(ctx, p), "an agent with an event log may run the machine")
	_, err = withLog.ExecutePattern(ctx, p)
	require.NoError(t, err, "the same machine walks when the agent has an event log")
}
