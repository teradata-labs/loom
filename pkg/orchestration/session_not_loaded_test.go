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
	"errors"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/agent"
	"github.com/teradata-labs/loom/pkg/observability"
)

// downLoadStore is a session store whose LoadSession fails while down is
// set: a store outage that begins after the session was written. Every other
// call reaches the store.
type downLoadStore struct {
	*agent.SessionStore
	down atomic.Bool
}

func (s *downLoadStore) LoadSession(ctx context.Context, id string) (*agent.Session, error) {
	if s.down.Load() {
		return nil, errors.New("dial tcp: connection refused")
	}
	return s.SessionStore.LoadSession(ctx, id)
}

// rowsOf is how many message rows a session has in the store.
func rowsOf(t *testing.T, store *agent.SessionStore, sessionID string) int {
	t.Helper()
	rows, err := store.ListMessagesBySeqRange(context.Background(), sessionID, 0, 1<<62)
	require.NoError(t, err, "read the rows of %s", sessionID)
	return len(rows)
}

// A state machine enters an agent's session through Chat, through
// ChatWithProgress when the run has a progress callback, and through
// ForkSession for a seat that continues another conversation. When the store
// cannot load the session, each entry refuses: the agent ends the turn with
// agent.ErrSessionNotLoaded, the model is not called, and no row is written
// to the stored session. A fork whose parent cannot be loaded is not made.
// The engine parks the walk at the step, as for every step that could not
// run, and the park names the refusal. A resume after the store answers
// again runs the step.
func TestAStateMachineRefusesASessionTheStoreCannotLoad(t *testing.T) {
	seed := func(t *testing.T, store *agent.SessionStore, sessionID string) {
		t.Helper()
		ctx := context.Background()
		require.NoError(t, store.SaveSession(ctx, &agent.Session{ID: sessionID, AgentID: "worker", Context: map[string]interface{}{}}),
			"seed the session row")
		require.NoError(t, store.SaveMessage(ctx, sessionID, &agent.Message{Role: "user", Content: "earlier question"}, true),
			"seed the user row")
		require.NoError(t, store.SaveMessage(ctx, sessionID, &agent.Message{Role: "assistant", Content: "earlier answer"}, false),
			"seed the assistant row")
	}
	forked := wrap(&loomv1.StateMachinePattern{EntryState: "ASK", States: map[string]*loomv1.WorkflowState{
		"ASK": {Body: &loomv1.WorkflowState_Agent{Agent: &loomv1.AgentState{AgentId: "worker", Instructions: "do it", ForkOf: "designer"}},
			Vocab: []string{"ok"}, Route: map[string]*loomv1.Transition{"ok": to("DONE")}},
		"DONE": {Terminal: true},
	}})

	tests := []struct {
		name string
		// pattern is the machine; seeded is the stored session the entry reads.
		pattern *loomv1.WorkflowPattern
		seeded  string
		ctx     func() context.Context
		// notLoaded is whether the park names agent.ErrSessionNotLoaded. A
		// fork reads its parent with LoadSession and the park names that
		// error.
		notLoaded bool
		// absent is a session the refused entry must not have created.
		absent string
	}{
		{
			name:      "Chat",
			pattern:   oneStep("ASK"),
			seeded:    "unloaded-worker",
			ctx:       context.Background,
			notLoaded: true,
		},
		{
			name:    "ChatWithProgress",
			pattern: oneStep("ASK"),
			seeded:  "unloaded-worker",
			ctx: func() context.Context {
				return agent.ContextWithProgressCallback(context.Background(), func(agent.ProgressEvent) {})
			},
			notLoaded: true,
		},
		{
			name:    "ForkSession",
			pattern: forked,
			seeded:  "unloaded-designer",
			ctx:     context.Background,
			absent:  "unloaded-worker",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			model := &answers{say: func(string, int, string) string { return "done\n" + `{"signal":"ok"}` }}
			sqlite := machineStore(t)
			seed(t, sqlite, tc.seeded)
			store := &downLoadStore{SessionStore: sqlite}
			cfg := agent.DefaultConfig()
			cfg.PatternConfig = agent.DefaultPatternConfig()
			cfg.PatternConfig.UseLLMClassifier = false
			worker := agent.NewAgent(&mockBackend{}, model, agent.WithName("worker"), agent.WithConfig(cfg),
				agent.WithMemory(agent.NewMemoryWithStore(store)), agent.WithEventLog(machineEventLog(t, sqlite)))
			orch := NewOrchestrator(Config{PatternPolicy: PatternPolicy{Operator: true}, Logger: zaptest.NewLogger(t), Tracer: observability.NewNoOpTracer()})
			orch.RegisterAgent("worker", worker)
			tc.pattern.WorkflowId = "unloaded"
			before := rowsOf(t, sqlite, tc.seeded)

			store.down.Store(true)
			_, err := orch.ExecutePattern(tc.ctx(), tc.pattern)
			var stopped *WorkflowSuspended
			require.ErrorAs(t, err, &stopped, "a step on a session the store cannot load must park the walk")
			require.Equal(t, loomv1.SuspendReason_SUSPEND_REASON_ERROR, stopped.Checkpoint.GetSuspendReason(), "the park is a step that could not run")
			require.Equal(t, []string{"ASK"}, stopped.Checkpoint.GetStatePath(), "the park stands at the step")
			if tc.notLoaded {
				assert.Contains(t, stopped.Checkpoint.GetError(), agent.ErrSessionNotLoaded.Error(), "the park must name the agent's refusal")
			} else {
				assert.Contains(t, stopped.Checkpoint.GetError(), "load fork parent", "the park must name the fork that was not made")
			}
			assert.Empty(t, model.told("ASK"), "the model was called on a session that was not loaded")
			assert.Equal(t, before, rowsOf(t, sqlite, tc.seeded), "a refused entry wrote to the stored session")
			if tc.absent != "" {
				exists, err := sqlite.SessionExists(context.Background(), tc.absent)
				require.NoError(t, err, "check for the fork")
				assert.False(t, exists, "a fork was made from a parent that could not be loaded")
			}

			store.down.Store(false)
			_, err = orch.ResumeWorkflow(tc.ctx(), tc.pattern, stopped.Checkpoint,
				&loomv1.GateDecision{Action: loomv1.GateAction_GATE_ACTION_APPROVE})
			require.NoError(t, err, "the walk goes on once the store answers")
			assert.Len(t, model.told("ASK"), 1, "the step ran once after the store came back")
		})
	}
}
