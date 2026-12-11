// Copyright © 2026 Teradata Corporation - All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package orchestration

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/agent"
	"github.com/teradata-labs/loom/pkg/communication"
	llmtypes "github.com/teradata-labs/loom/pkg/llm/types"
	"github.com/teradata-labs/loom/pkg/observability"
	"github.com/teradata-labs/loom/pkg/shuttle"
	"github.com/teradata-labs/loom/pkg/storage/sqlite"
	"github.com/teradata-labs/loom/pkg/task"
)

// rewindRig is a tracked orchestrator with a message bus (iterative restarts
// need one) whose task manager publishes its events, so a test can see every
// completion the board recorded, not only the final statuses.
type rewindRig struct {
	orch      *Orchestrator
	mgr       *task.Manager
	bus       *communication.MessageBus
	completed *communication.Subscription
}

// newRewindRig builds the rig. wrap, when set, wraps the SQLite task store the
// manager uses (to inject a failure or a cancellation).
func newRewindRig(t *testing.T, agents map[string]agent.LLMProvider, wrap func(*sqlite.TaskStore) task.TaskStore) *rewindRig {
	t.Helper()
	logger, tracer := zaptest.NewLogger(t), observability.NewNoOpTracer()
	db, err := sql.Open("sqlite3", filepath.Join(t.TempDir(), "tasks.db")+"?_fk=1&_journal_mode=WAL")
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	mig, err := sqlite.NewMigrator(db, tracer)
	require.NoError(t, err)
	require.NoError(t, mig.MigrateUp(context.Background()))

	bus := communication.NewMessageBus(communication.NewMemoryStore(5*time.Minute), nil, tracer, logger)
	t.Cleanup(func() { _ = bus.Close() })
	completed, err := bus.Subscribe(context.Background(), "test-observer", task.TopicTaskCompleted, nil, 1000)
	require.NoError(t, err)

	store := sqlite.NewTaskStore(db, tracer)
	var ts task.TaskStore = store
	if wrap != nil {
		ts = wrap(store)
	}
	mgr := task.NewManager(ts, bus, tracer, logger)
	shared, err := communication.NewSharedMemoryStore(tracer, logger)
	require.NoError(t, err)
	orch := NewOrchestrator(Config{Logger: logger, Tracer: tracer, TaskManager: mgr, MessageBus: bus, SharedMemory: shared})
	for id, llm := range agents {
		orch.RegisterAgent(id, createMockAgent(t, id, llm))
	}
	return &rewindRig{orch: orch, mgr: mgr, bus: bus, completed: completed}
}

// completions drains the task.completed events published so far and returns
// the ids of the tasks they name, in order.
func (r *rewindRig) completions() []string {
	var ids []string
	for {
		select {
		case msg := <-r.completed.Channel:
			ids = append(ids, msg.GetMetadata()["task_id"])
		default:
			return ids
		}
	}
}

// boardStages returns one board's stage rows in stage order, and its root.
func boardStages(t *testing.T, mgr *task.Manager, boardID string) ([]*task.Task, *task.Task) {
	t.Helper()
	rows, _, err := mgr.ListTasks(context.Background(), task.ListTasksOpts{BoardID: boardID, Limit: 100})
	require.NoError(t, err)
	var stages []*task.Task
	var root *task.Task
	for _, tk := range rows {
		if isWorkflowRootTask(tk) {
			root = tk
			continue
		}
		stages = append(stages, tk)
	}
	sort.Slice(stages, func(a, b int) bool { return stageIndexOf(stages[a]) < stageIndexOf(stages[b]) })
	require.NotNil(t, root)
	return stages, root
}

// requireNeverDone asserts a row was never closed: no DONE status, no "closed"
// history entry.
func requireNeverDone(t *testing.T, mgr *task.Manager, tk *task.Task, msg string) {
	t.Helper()
	require.NotEqual(t, loomv1.TaskStatus_TASK_STATUS_DONE, tk.Status, msg)
	history, err := mgr.GetHistory(context.Background(), tk.ID)
	require.NoError(t, err)
	for _, h := range history {
		require.NotEqual(t, "closed", h.Action, "%s (history: %+v)", msg, h)
		require.NotEqual(t, task.StatusName(loomv1.TaskStatus_TASK_STATUS_DONE), h.NewStatus, "%s (history: %+v)", msg, h)
	}
}

func approveGate() *loomv1.GateDecision {
	return &loomv1.GateDecision{Action: loomv1.GateAction_GATE_ACTION_APPROVE}
}

// Two gates, and the second sends the run back to the first gated stage. The
// first gate fires again on the rerun, so the run suspends at stage 1 with
// stage 2 not yet re-run. The checkpoint's all_results still holds stage 2's
// superseded attempt, and recording it closed stage 2 DONE with stale output:
// with a stage 3 after it the board showed a finished stage that had not run
// and stage 3's predecessor finished; with only two stages every child was
// DONE, so the root auto-closed DONE while the run waited for review, and the
// next resume found no waiting board and ran untracked.
func TestTrackedGate_RewindToAnEarlierGateDoesNotCompleteLaterStages(t *testing.T) {
	for _, tc := range []struct {
		name   string
		stages int
	}{{"three stages", 3}, {"two stages", 2}} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			r := newRewindRig(t, map[string]agent.LLMProvider{
				"analyst":  newRecordingLLMProvider("req v1", "req v2"),
				"designer": newRecordingLLMProvider("design v1", "design v2"),
				"executor": newRecordingLLMProvider("done"),
			}, nil)
			stages := []*loomv1.PipelineStage{
				{AgentId: "analyst", PromptTemplate: "A: {{previous}}", HitlGate: &loomv1.HITLGate{}},
				{AgentId: "designer", PromptTemplate: "B: {{previous}}", HitlGate: &loomv1.HITLGate{ReviseTargetStageId: "analyst"}},
				{AgentId: "executor", PromptTemplate: "C: {{previous}}"},
			}[:tc.stages]
			pattern := pipeline(stages...)

			s1 := suspendGated(t, r.orch, pattern)
			_, err := r.orch.ResumeWorkflow(ctx, pattern, s1.Checkpoint, approveGate())
			var s2 *WorkflowSuspended
			require.ErrorAs(t, err, &s2)
			require.Equal(t, int32(2), s2.Checkpoint.GetPendingGate().GetStageNumber())
			rows, _ := stagesInOrder(t, r.mgr)
			stageA := rows[0]
			require.Equal(t, []string{stageA.ID}, r.completions(), "only the approved stage 1 completed so far")

			_, err = r.orch.ResumeWorkflow(ctx, pattern, s2.Checkpoint,
				&loomv1.GateDecision{Action: loomv1.GateAction_GATE_ACTION_REVISE, Feedback: "redo the requirements"})
			var s3 *WorkflowSuspended
			require.ErrorAs(t, err, &s3)
			require.Equal(t, int32(1), s3.Checkpoint.GetPendingGate().GetStageNumber(), "the rerun of stage 1 is under review again")

			rows, root := stagesInOrder(t, r.mgr)
			require.Len(t, rows, tc.stages)
			require.Equal(t, loomv1.TaskStatus_TASK_STATUS_DONE, rows[0].Status)
			require.Equal(t, 1, closeCount(t, r.mgr, rows[0].ID), "stage 1 is not closed again")
			requireNeverDone(t, r.mgr, rows[1], "stage 2 has not re-run since the revision; it is not done")
			require.Equal(t, loomv1.TaskStatus_TASK_STATUS_IN_PROGRESS, rows[1].Status, "stage 2 stays claimed by the run")
			require.NotContains(t, rows[1].Notes, "design v1", "the superseded attempt is not recorded as stage 2's output")
			if tc.stages == 3 {
				require.Equal(t, loomv1.TaskStatus_TASK_STATUS_OPEN, rows[2].Status)
				require.False(t, r.mgr.IsReady(ctx, rows[2].ID), "stage 3's predecessor has not finished")
			}
			require.Equal(t, loomv1.TaskStatus_TASK_STATUS_BLOCKED, root.Status, "the run waits at the review of stage 1")
			require.Equal(t, awaitingReviewNote, root.Notes)
			requireNeverDone(t, r.mgr, root, "the root must not auto-close while the run waits")
			require.Empty(t, r.completions(), "the rewind records no completion")

			// The run carries on tracked to the end.
			_, err = r.orch.ResumeWorkflow(ctx, pattern, s3.Checkpoint, approveGate())
			var s4 *WorkflowSuspended
			require.ErrorAs(t, err, &s4)
			require.Equal(t, int32(2), s4.Checkpoint.GetPendingGate().GetStageNumber())
			_, err = r.orch.ResumeWorkflow(ctx, pattern, s4.Checkpoint, approveGate())
			require.NoError(t, err)

			rows, root = stagesInOrder(t, r.mgr)
			for i, st := range rows {
				require.Equal(t, loomv1.TaskStatus_TASK_STATUS_DONE, st.Status, "stage %d", i+1)
				require.Equal(t, 1, closeCount(t, r.mgr, st.ID), "stage %d is closed exactly once", i+1)
			}
			require.Contains(t, rows[0].Notes, "req v2")
			require.Contains(t, rows[1].Notes, "design v2", "stage 2 records the attempt that was approved")
			require.Equal(t, loomv1.TaskStatus_TASK_STATUS_DONE, root.Status)
		})
	}
}

// After the rewind above, the review is on stage 1 again. Stage 2's
// "Waiting for your review" note was left behind, so the board showed two
// stages under review. Once stage 2 reruns and gates again it gets the note
// back.
func TestTrackedGate_RewindMovesTheReviewNote(t *testing.T) {
	ctx := context.Background()
	r := newRewindRig(t, map[string]agent.LLMProvider{
		"analyst":  newRecordingLLMProvider("req v1", "req v2"),
		"designer": newRecordingLLMProvider("design v1", "design v2"),
		"executor": newRecordingLLMProvider("done"),
	}, nil)
	pattern := pipeline(
		&loomv1.PipelineStage{AgentId: "analyst", PromptTemplate: "A: {{previous}}", HitlGate: &loomv1.HITLGate{}},
		&loomv1.PipelineStage{AgentId: "designer", PromptTemplate: "B: {{previous}}", HitlGate: &loomv1.HITLGate{ReviseTargetStageId: "analyst"}},
		&loomv1.PipelineStage{AgentId: "executor", PromptTemplate: "C: {{previous}}"},
	)
	s1 := suspendGated(t, r.orch, pattern)
	_, err := r.orch.ResumeWorkflow(ctx, pattern, s1.Checkpoint, approveGate())
	var s2 *WorkflowSuspended
	require.ErrorAs(t, err, &s2)
	rows, _ := stagesInOrder(t, r.mgr)
	require.Equal(t, awaitingReviewNote, rows[1].Notes, "rig sanity: stage 2 is under review")

	_, err = r.orch.ResumeWorkflow(ctx, pattern, s2.Checkpoint,
		&loomv1.GateDecision{Action: loomv1.GateAction_GATE_ACTION_REVISE, Feedback: "redo"})
	var s3 *WorkflowSuspended
	require.ErrorAs(t, err, &s3)

	rows, root := stagesInOrder(t, r.mgr)
	require.NotEqual(t, awaitingReviewNote, rows[1].Notes, "stage 2 is no longer under review")
	require.Equal(t, loomv1.TaskStatus_TASK_STATUS_IN_PROGRESS, rows[1].Status, "clearing the note keeps the row's status")
	require.Equal(t, awaitingReviewNote, root.Notes, "the run still waits")
	history, err := r.mgr.GetHistory(ctx, rows[1].ID)
	require.NoError(t, err)
	for _, h := range history {
		if h.Action == "created" {
			continue
		}
		require.NotEqual(t, task.StatusName(loomv1.TaskStatus_TASK_STATUS_OPEN), h.NewStatus, "the stage was not released (history: %+v)", h)
	}

	_, err = r.orch.ResumeWorkflow(ctx, pattern, s3.Checkpoint, approveGate())
	var s4 *WorkflowSuspended
	require.ErrorAs(t, err, &s4)
	rows, _ = stagesInOrder(t, r.mgr)
	require.Equal(t, awaitingReviewNote, rows[1].Notes, "stage 2 is under review again after its rerun")
}

// restartingLLM answers its first call after asking the iterative pipeline to
// restart from an earlier stage, as a stage agent's publish_restart tool does.
// The short wait lets the executor's subscriber queue the request before the
// stage returns, so the restart is handled right after this stage.
type restartingLLM struct {
	mu     sync.Mutex
	bus    *communication.MessageBus
	self   string
	target string
	calls  int
}

func (p *restartingLLM) Chat(ctx context.Context, _ []llmtypes.Message, _ []shuttle.Tool) (*llmtypes.LLMResponse, error) {
	p.mu.Lock()
	p.calls++
	first := p.calls == 1
	p.mu.Unlock()
	if first {
		payload, err := json.Marshal(&loomv1.RestartRequest{
			RequesterStageId: p.self, TargetStageId: p.target, Reason: "the requirements are wrong", Iteration: 1,
			TimestampMs: time.Now().UnixMilli(),
		})
		if err != nil {
			return nil, err
		}
		if _, _, err := p.bus.Publish(ctx, "workflow.restart", &loomv1.BusMessage{
			Id: "restart-1", Topic: "workflow.restart", FromAgent: p.self,
			Payload:  &loomv1.MessagePayload{Data: &loomv1.MessagePayload_Value{Value: payload}},
			Metadata: map[string]string{"type": "restart_request"},
		}); err != nil {
			return nil, err
		}
		time.Sleep(300 * time.Millisecond)
	}
	return &llmtypes.LLMResponse{Content: "deploy attempt", StopReason: "stop"}, nil
}
func (*restartingLLM) Name() string  { return "restarting" }
func (*restartingLLM) Model() string { return "restarting-1" }

// The iterative pipeline rewinds the same way, through a REVISE that targets
// an earlier gated stage and through a restart a later stage requests. Either
// way the run suspends at the earlier gate with later stages' attempts still in
// all_results, and those stages have not re-run.
func TestTrackedGate_IterativeRewindsDoNotCompleteLaterStages(t *testing.T) {
	iterative := func(stages ...*loomv1.PipelineStage) *loomv1.WorkflowPattern {
		return &loomv1.WorkflowPattern{Pattern: &loomv1.WorkflowPattern_Iterative{Iterative: &loomv1.IterativeWorkflowPattern{
			Pipeline:      &loomv1.PipelinePattern{InitialPrompt: "Create an orders table", Stages: stages},
			MaxIterations: 3,
			RestartPolicy: &loomv1.RestartPolicy{Enabled: true, PreserveOutputs: true},
		}}}
	}

	t.Run("revise to an earlier gate", func(t *testing.T) {
		ctx := context.Background()
		r := newRewindRig(t, map[string]agent.LLMProvider{
			"analyst":  newRecordingLLMProvider("req v1", "req v2"),
			"designer": newRecordingLLMProvider("design v1", "design v2"),
			"executor": newRecordingLLMProvider("done"),
		}, nil)
		pattern := iterative(
			&loomv1.PipelineStage{AgentId: "analyst", PromptTemplate: "A: {{previous}}", HitlGate: &loomv1.HITLGate{}},
			&loomv1.PipelineStage{AgentId: "designer", PromptTemplate: "B: {{previous}}", HitlGate: &loomv1.HITLGate{ReviseTargetStageId: "analyst"}},
		)
		s1 := suspendGated(t, r.orch, pattern)
		_, err := r.orch.ResumeWorkflow(ctx, pattern, s1.Checkpoint, approveGate())
		var s2 *WorkflowSuspended
		require.ErrorAs(t, err, &s2)
		_, err = r.orch.ResumeWorkflow(ctx, pattern, s2.Checkpoint,
			&loomv1.GateDecision{Action: loomv1.GateAction_GATE_ACTION_REVISE, Feedback: "redo"})
		var s3 *WorkflowSuspended
		require.ErrorAs(t, err, &s3)
		require.Equal(t, int32(1), s3.Checkpoint.GetPendingGate().GetStageNumber())

		rows, root := stagesInOrder(t, r.mgr)
		requireNeverDone(t, r.mgr, rows[1], "stage 2 has not re-run")
		require.Equal(t, loomv1.TaskStatus_TASK_STATUS_BLOCKED, root.Status)
		requireNeverDone(t, r.mgr, root, "the root must not auto-close while the run waits")
	})

	t.Run("restart requested by a later stage", func(t *testing.T) {
		ctx := context.Background()
		restarting := &restartingLLM{self: "executor", target: "analyst"}
		r := newRewindRig(t, map[string]agent.LLMProvider{
			"analyst":  newRecordingLLMProvider("req v1", "req v2"),
			"designer": newRecordingLLMProvider("design v1", "design v2"),
			"executor": restarting,
		}, nil)
		restarting.bus = r.bus
		pattern := iterative(
			&loomv1.PipelineStage{AgentId: "analyst", PromptTemplate: "A: {{previous}}", HitlGate: &loomv1.HITLGate{}},
			&loomv1.PipelineStage{AgentId: "designer", PromptTemplate: "B: {{previous}}"},
			&loomv1.PipelineStage{AgentId: "executor", PromptTemplate: "C: {{previous}}"},
		)
		s1 := suspendGated(t, r.orch, pattern)
		_, err := r.orch.ResumeWorkflow(ctx, pattern, s1.Checkpoint, approveGate())
		var s2 *WorkflowSuspended
		require.ErrorAs(t, err, &s2, "the restart reran stage 1, whose gate fired again")
		require.Equal(t, int32(1), s2.Checkpoint.GetPendingGate().GetStageNumber())
		require.Equal(t, int32(2), s2.Checkpoint.GetIteration(), "rig sanity: the run restarted")

		rows, root := stagesInOrder(t, r.mgr)
		require.Equal(t, loomv1.TaskStatus_TASK_STATUS_DONE, rows[0].Status)
		requireNeverDone(t, r.mgr, rows[1], "stage 2 has not re-run since the restart")
		requireNeverDone(t, r.mgr, rows[2], "stage 3 asked for the restart; it is not done")
		require.Equal(t, loomv1.TaskStatus_TASK_STATUS_BLOCKED, root.Status)
		requireNeverDone(t, r.mgr, root, "the root must not auto-close while the run waits")
		require.Equal(t, []string{rows[0].ID}, r.completions(), "only stage 1's approval completed anything")
	})
}

// okThenFail answers its first call and fails every later one.
type okThenFail struct {
	mu sync.Mutex
	n  int
}

func (p *okThenFail) Chat(context.Context, []llmtypes.Message, []shuttle.Tool) (*llmtypes.LLMResponse, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.n++
	if p.n == 1 {
		return &llmtypes.LLMResponse{Content: "requirements", StopReason: "stop"}, nil
	}
	return nil, errors.New("provider down")
}
func (*okThenFail) Name() string  { return "okthenfail" }
func (*okThenFail) Model() string { return "okthenfail-1" }

// A scheduled workflow reuses its workflow id on every execution. Execution 1
// is paused at a review; execution 2 of the same workflow starts and fails at
// stage 1. Execution 2 adopted execution 1's board as "resumable", and its
// failure cancelled the paused run's rows. Execution 2 gets its own board, and
// execution 1's board is untouched and finishes when it is approved.
func TestTrackedGate_NextExecutionDoesNotAdoptARunWaitingForReview(t *testing.T) {
	ctx := context.Background()
	r := newRewindRig(t, map[string]agent.LLMProvider{
		"analyst":  &okThenFail{},
		"designer": newRecordingLLMProvider("CREATE TABLE orders (...)"),
		"executor": newRecordingLLMProvider("Table created successfully"),
	}, nil)
	pattern := gatedPipelinePattern(&loomv1.HITLGate{})
	pattern.WorkflowId = "nightly-orders"

	first := suspendGated(t, r.orch, pattern)
	boards, err := r.mgr.ListBoards(ctx)
	require.NoError(t, err)
	require.Len(t, boards, 1)
	firstBoard := boards[0].ID
	pausedRows, pausedRoot := boardStages(t, r.mgr, firstBoard)
	histories := map[string]int{pausedRoot.ID: historyLen(t, r.mgr, pausedRoot.ID)}
	for _, st := range pausedRows {
		histories[st.ID] = historyLen(t, r.mgr, st.ID)
	}
	r.completions()

	_, err = r.orch.ExecutePattern(ctx, pattern)
	require.Error(t, err)
	require.NotErrorAs(t, err, new(*WorkflowSuspended))

	boards, err = r.mgr.ListBoards(ctx)
	require.NoError(t, err)
	require.Len(t, boards, 2, "the second execution runs on its own board")
	var secondBoard string
	for _, b := range boards {
		if b.ID != firstBoard {
			secondBoard = b.ID
		}
	}
	_, secondRoot := boardStages(t, r.mgr, secondBoard)
	require.Equal(t, loomv1.TaskStatus_TASK_STATUS_CANCELLED, secondRoot.Status, "the failed execution's own run is cancelled")

	rows, root := boardStages(t, r.mgr, firstBoard)
	require.Equal(t, loomv1.TaskStatus_TASK_STATUS_BLOCKED, root.Status, "the paused run still waits for its reviewer")
	require.Equal(t, awaitingReviewNote, root.Notes)
	require.Equal(t, loomv1.TaskStatus_TASK_STATUS_DONE, rows[0].Status)
	require.Equal(t, loomv1.TaskStatus_TASK_STATUS_IN_PROGRESS, rows[1].Status)
	require.Equal(t, loomv1.TaskStatus_TASK_STATUS_OPEN, rows[2].Status)
	for id, n := range histories {
		require.Equal(t, n, historyLen(t, r.mgr, id), "nothing is written to the paused run's rows")
	}
	require.Empty(t, r.completions(), "the failed execution completed nothing")

	_, err = r.orch.ResumeWorkflow(ctx, pattern, first.Checkpoint, approveGate())
	require.NoError(t, err)
	rows, root = boardStages(t, r.mgr, firstBoard)
	for i, st := range rows {
		require.Equal(t, loomv1.TaskStatus_TASK_STATUS_DONE, st.Status, "stage %d", i+1)
	}
	require.Contains(t, rows[2].Notes, "Table created successfully")
	require.Equal(t, loomv1.TaskStatus_TASK_STATUS_DONE, root.Status, "the approved run finished; its board says so")
}

// cancelOnCancelStore cancels the caller's context the first time anything is
// cancelled on the board: a caller that hangs up once the rejection is decided.
type cancelOnCancelStore struct {
	*sqlite.TaskStore
	cancel context.CancelFunc
}

func (s *cancelOnCancelStore) CancelTask(ctx context.Context, id, reason string) (*task.Task, error) {
	s.cancel()
	return s.TaskStore.CancelTask(ctx, id, reason)
}

// A rejection settles the board even when the caller's context is cancelled
// meanwhile. The root was closed on a detached context, but the stages were
// cancelled on the request's: a caller that went away left the stage under
// review IN_PROGRESS and the next one OPEN under a cancelled root, forever.
func TestTrackedResume_RejectionSettlesStagesAfterTheCallerCancels(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r := newRewindRig(t, map[string]agent.LLMProvider{
		"analyst":  newRecordingLLMProvider("requirements"),
		"designer": newRecordingLLMProvider("CREATE TABLE orders (...)"),
		"executor": newRecordingLLMProvider("Table created successfully"),
	}, func(s *sqlite.TaskStore) task.TaskStore { return &cancelOnCancelStore{TaskStore: s, cancel: cancel} })
	pattern := gatedPipelinePattern(&loomv1.HITLGate{})
	suspended := suspendGated(t, r.orch, pattern)

	_, err := r.orch.ResumeWorkflow(ctx, pattern, suspended.Checkpoint,
		&loomv1.GateDecision{Action: loomv1.GateAction_GATE_ACTION_REJECT, Feedback: "wrong table"})
	var rejected *GateRejected
	require.ErrorAs(t, err, &rejected)
	require.Error(t, ctx.Err(), "rig sanity: the caller's context was cancelled during the settle")

	rows, root := stagesInOrder(t, r.mgr)
	require.Equal(t, loomv1.TaskStatus_TASK_STATUS_CANCELLED, root.Status)
	require.Equal(t, loomv1.TaskStatus_TASK_STATUS_DONE, rows[0].Status)
	for i, st := range rows[1:] {
		require.Equal(t, loomv1.TaskStatus_TASK_STATUS_CANCELLED, st.Status, "stage %d", i+2)
		require.Equal(t, "rejected at review: wrong table", st.CloseReason, "stage %d", i+2)
	}
}

// A stage that once waited on an answer to its agent's question carries
// "Waiting for your answer" until something rewrites its notes. When the run
// next waits on a different stage, that note is as stale as a review note: the
// board must show one stage waiting, not two.
func TestTrackedSuspension_ClearsAStaleAnswerNote(t *testing.T) {
	ctx := context.Background()
	r := newRewindRig(t, map[string]agent.LLMProvider{
		"analyst":  newRecordingLLMProvider("req v1"),
		"designer": newRecordingLLMProvider("design v1"),
	}, nil)
	pattern := pipeline(
		&loomv1.PipelineStage{AgentId: "analyst", PromptTemplate: "A: {{previous}}", HitlGate: &loomv1.HITLGate{}},
		&loomv1.PipelineStage{AgentId: "designer", PromptTemplate: "B: {{previous}}"},
	)
	s1 := suspendGated(t, r.orch, pattern)
	rows, root := stagesInOrder(t, r.mgr)
	rows[1].Notes = awaitingAnswerNote
	_, err := r.mgr.UpdateTask(ctx, rows[1], nil)
	require.NoError(t, err)

	tracked := NewTaskTrackedOrchestrator(r.orch, r.mgr, observability.NewNoOpTracer(), zaptest.NewLogger(t))
	rows, _ = stagesInOrder(t, r.mgr)
	tracked.recordSuspension(ctx, root.BoardID, rows, s1.Checkpoint)

	rows, _ = stagesInOrder(t, r.mgr)
	require.Equal(t, awaitingReviewNote, rows[0].Notes, "stage 1 is the one waiting")
	require.Empty(t, rows[1].Notes, "stage 2 is not waiting for an answer any more")
}
