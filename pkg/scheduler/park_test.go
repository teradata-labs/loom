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

package scheduler

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
)

// gatedWorkflow is a schedule whose one pipeline stage has a human gate: the
// stage runs, and the run parks at the gate.
func gatedWorkflow(id string) *loomv1.ScheduledWorkflow {
	sched := agentWorkflow(id)
	sched.Pattern.GetPipeline().GetStages()[0].HitlGate = &loomv1.HITLGate{PromptTemplate: "approve the draft"}
	return sched
}

// The scheduler keeps no checkpoint and has no resume path. A scheduled run
// that parks is recorded as failed, the only state the history has for a run
// that did not finish, and its error says that the run parked, where, and
// that it cannot be resumed on this host. The scheduler logs the park at
// Warn with the execution id and the run id, and not as an error.
func TestExecuteWorkflowRecordsAParkAsAParkThatCannotBeResumed(t *testing.T) {
	t.Parallel()

	h := newAgentTestScheduler(t, &answeringLLM{})
	s := h.scheduler
	core, logs := observer.New(zapcore.WarnLevel)
	s.logger = zap.New(core)
	ctx := context.Background()
	sched := gatedWorkflow("sched-parked")
	require.NoError(t, s.store.Create(ctx, sched), "create the schedule")

	s.executeWorkflow(ctx, sched, "exec-parked", nil)

	history, err := s.store.GetExecutionHistory(ctx, sched.Id, 10)
	require.NoError(t, err, "read the history")
	require.Len(t, history, 1, "the run is recorded once")
	assert.Equal(t, "failed", history[0].Status, "a parked run did not finish")
	assert.Contains(t, history[0].Error, "workflow parked", "the recorded error says the run parked")
	assert.Contains(t, history[0].Error, "awaiting human decision at stage 1", "the recorded error says where")
	assert.Contains(t, history[0].Error, "cannot be resumed here", "the recorded error says the run cannot be resumed on this host")

	got, err := s.store.Get(ctx, sched.Id)
	require.NoError(t, err, "read the schedule")
	assert.Equal(t, "failed", got.Stats.LastStatus, "the schedule's last status")
	assert.Contains(t, got.Stats.LastError, "workflow parked", "the schedule's last error says the run parked")

	assert.Empty(t, logs.FilterLevelExact(zapcore.ErrorLevel).All(), "a park is not logged as an error")
	warns := logs.FilterMessageSnippet("checkpoint is not kept").All()
	require.Len(t, warns, 1, "a park is logged once at Warn")
	assert.Equal(t, zapcore.WarnLevel, warns[0].Level, "the level of the park's log line")
	fields := warns[0].ContextMap()
	assert.Equal(t, "exec-parked", fields["execution_id"], "the log line has the execution id")
	assert.Equal(t, sched.Id, fields["schedule_id"], "the log line has the schedule id")
	assert.NotEmpty(t, fields["workflow_id"], "the log line has the run id")
}
