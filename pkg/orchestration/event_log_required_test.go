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
	"time"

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

// The session lease is opt-in (agent.WithSessionLeases, session_lease.enabled
// on the hosts), and an agent can hold it without an event log. The engine
// asks for the event log and nothing less, so such an agent is refused like
// one with no lease at all. An agent built with an event log alone holds the
// lease on the log's store: a turn in a session that another holder has is
// refused as busy.
func TestAStateMachineTakesTheEventLogNotTheLeaseAlone(t *testing.T) {
	model := &answers{say: func(string, int, string) string { return "done\n" + `{"signal":"ok"}` }}
	store := machineStore(t)
	leases := machineEventLog(t, store)
	cfg := agent.DefaultConfig()
	cfg.PatternConfig = agent.DefaultPatternConfig()
	cfg.PatternConfig.UseLLMClassifier = false
	ctx := context.Background()

	tests := []struct {
		name string
		// opt is how the agent gets the lock, beside its memory.
		opt      agent.Option
		wantWalk bool
	}{
		{name: "the lease without an event log is refused", opt: agent.WithSessionLeases(leases), wantWalk: false},
		{name: "an event log alone walks", opt: agent.WithEventLog(leases), wantWalk: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			worker := agent.NewAgent(&mockBackend{}, model, agent.WithName("worker"), agent.WithConfig(cfg),
				agent.WithMemory(agent.NewMemoryWithStore(store)), tt.opt)
			orch := NewOrchestrator(Config{PatternPolicy: PatternPolicy{Operator: true}, Logger: zaptest.NewLogger(t), Tracer: observability.NewNoOpTracer()})
			orch.RegisterAgent("worker", worker)
			p := oneStep("ASK")
			p.WorkflowId = "lease-or-log-" + map[bool]string{true: "log", false: "lease"}[tt.wantWalk]

			err := orch.CanWalk(ctx, p)
			if !tt.wantWalk {
				require.ErrorIs(t, err, ErrNoEventLog, "an agent that holds the lease without a log must be refused")
				return
			}
			require.NoError(t, err, "an agent with an event log may run the machine")

			// The lock the engine relies on: with the event log and no
			// WithSessionLeases, a session another holder has is busy.
			// The lease row references the session's row, so the session
			// has a turn first.
			session := p.WorkflowId + "-worker"
			_, err = worker.Chat(ctx, session, "a first turn")
			require.NoError(t, err, "the session's first turn")
			won, err := leases.AcquireSessionLease(ctx, session, "another-holder", time.Hour)
			require.NoError(t, err, "take the lease as another holder")
			require.True(t, won, "the lease must be free before the test takes it")
			_, err = worker.Chat(ctx, session, "a turn while the session is held")
			require.ErrorIs(t, err, agent.ErrSessionBusy, "an event log alone must hold the session lease")
			require.NoError(t, leases.ReleaseSessionLease(ctx, session, "another-holder"), "release the lease")

			_, err = orch.ExecutePattern(ctx, p)
			require.NoError(t, err, "the machine walks once the session is free")
		})
	}
}
