// Copyright © 2026 Teradata Corporation - All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package orchestration

import (
	"context"
	"database/sql"
	"path/filepath"
	"runtime/debug"
	"sort"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/agent"
	llmtypes "github.com/teradata-labs/loom/pkg/llm/types"
	"github.com/teradata-labs/loom/pkg/observability"
	"github.com/teradata-labs/loom/pkg/shuttle"
	"github.com/teradata-labs/loom/pkg/storage/sqlite"
	"github.com/teradata-labs/loom/pkg/task"
)

// newReviewRig is a tracked orchestrator over a fresh SQLite board store with
// the given agents registered.
func newReviewRig(t *testing.T, agents map[string]agent.LLMProvider) (*Orchestrator, *task.Manager) {
	t.Helper()
	db, err := sql.Open("sqlite3", filepath.Join(t.TempDir(), "tasks.db")+"?_fk=1&_journal_mode=WAL")
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	mig, err := sqlite.NewMigrator(db, observability.NewNoOpTracer())
	require.NoError(t, err)
	require.NoError(t, mig.MigrateUp(context.Background()))
	mgr := task.NewManager(sqlite.NewTaskStore(db, observability.NewNoOpTracer()), nil, observability.NewNoOpTracer(), zaptest.NewLogger(t))
	orch := NewOrchestrator(Config{Logger: zaptest.NewLogger(t), Tracer: observability.NewNoOpTracer(), TaskManager: mgr})
	for id, llm := range agents {
		orch.RegisterAgent(id, createMockAgent(t, id, llm))
	}
	return orch, mgr
}

// stagesInOrder returns the single board's stage rows in stage order, and its
// root. Keyed by position, not agent: the same agent can run several stages.
func stagesInOrder(t *testing.T, mgr *task.Manager) ([]*task.Task, *task.Task) {
	t.Helper()
	ctx := context.Background()
	boards, err := mgr.ListBoards(ctx)
	require.NoError(t, err)
	require.Len(t, boards, 1)
	rows, _, err := mgr.ListTasks(ctx, task.ListTasksOpts{BoardID: boards[0].ID, Limit: 100})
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

func historyLen(t *testing.T, mgr *task.Manager, id string) int {
	t.Helper()
	h, err := mgr.GetHistory(context.Background(), id)
	require.NoError(t, err)
	return len(h)
}

// closeCount counts a row's "closed" history entries. CloseTask writes one on
// every close, together with its completion event and graph-memory record, so
// a count of one proves the row was closed once.
func closeCount(t *testing.T, mgr *task.Manager, id string) int {
	t.Helper()
	h, err := mgr.GetHistory(context.Background(), id)
	require.NoError(t, err)
	n := 0
	for _, e := range h {
		if e.Action == "closed" {
			n++
		}
	}
	return n
}

func pipeline(stages ...*loomv1.PipelineStage) *loomv1.WorkflowPattern {
	return &loomv1.WorkflowPattern{Pattern: &loomv1.WorkflowPattern_Pipeline{Pipeline: &loomv1.PipelinePattern{
		InitialPrompt: "Create an orders table", Stages: stages,
	}}}
}

// F1. A tracked resume whose run has no board (a checkpoint from before boards
// recorded the run's id, or from an untracked run) fell back to the PUBLIC
// ResumeWorkflow, which wrapped it in tracking again: it never reached the
// executor. The stack limit turns that recursion into a quick failure.
func TestTrackedResume_WithNoBoardReachesTheExecutor(t *testing.T) {
	defer debug.SetMaxStack(debug.SetMaxStack(64 << 20))

	orch, mgr := newGatedTrackedRig(t)
	pattern := gatedPipelinePattern(&loomv1.HITLGate{})
	// Suspend without tracking, so no board records this run.
	_, err := orch.ExecutePattern(context.WithValue(context.Background(), taskTrackingKey{}, true), pattern)
	var suspended *WorkflowSuspended
	require.ErrorAs(t, err, &suspended)

	// The deadline bounds the recursion: once it passes, every board lookup
	// fails at once and the runaway wrapping hits the stack limit in seconds
	// instead of crawling through the database. A working resume takes
	// milliseconds.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	result, err := orch.ResumeWorkflow(ctx, pattern, suspended.Checkpoint,
		&loomv1.GateDecision{Action: loomv1.GateAction_GATE_ACTION_APPROVE})
	require.NoError(t, err)
	require.Contains(t, result.GetMergedOutput(), "Table created successfully", "the resume must reach the executor")

	boards, err := mgr.ListBoards(context.Background())
	require.NoError(t, err)
	require.Empty(t, boards, "a run with no board resumes untracked")
}

// F2. A refused resume must leave the board as it was. Approving the LAST gate
// with an edited definition used to close the gated stage (and with it, the
// run's root) before the executor refused the fingerprint; a valid retry then
// found a finished run.
func TestTrackedResume_RefusedResumeLeavesTheRunWaiting(t *testing.T) {
	orch, mgr := newReviewRig(t, map[string]agent.LLMProvider{
		"analyst":  newRecordingLLMProvider("requirements: orders table"),
		"designer": newRecordingLLMProvider("CREATE TABLE orders (...)"),
		"executor": newRecordingLLMProvider("Table created successfully"),
	})
	pattern := pipeline(
		&loomv1.PipelineStage{AgentId: "analyst", PromptTemplate: "Analyze: {{previous}}"},
		&loomv1.PipelineStage{AgentId: "designer", PromptTemplate: "Design: {{previous}}"},
		&loomv1.PipelineStage{AgentId: "executor", PromptTemplate: "Execute: {{previous}}", HitlGate: &loomv1.HITLGate{}},
	)
	suspended := suspendGated(t, orch, pattern)
	ctx := context.Background()

	stages, root := stagesInOrder(t, mgr)
	require.Len(t, stages, 3)
	gated := stages[2]
	require.Equal(t, loomv1.TaskStatus_TASK_STATUS_IN_PROGRESS, gated.Status)
	rootHistory, gatedHistory := historyLen(t, mgr, root.ID), historyLen(t, mgr, gated.ID)

	edited := pipeline(
		&loomv1.PipelineStage{AgentId: "analyst", PromptTemplate: "Analyze: {{previous}}"},
		&loomv1.PipelineStage{AgentId: "designer", PromptTemplate: "Design: {{previous}}"},
		&loomv1.PipelineStage{AgentId: "executor", PromptTemplate: "Execute NOW: {{previous}}", HitlGate: &loomv1.HITLGate{}},
	)
	refusals := map[string]struct {
		pattern  *loomv1.WorkflowPattern
		decision *loomv1.GateDecision
	}{
		"edited definition":       {edited, &loomv1.GateDecision{Action: loomv1.GateAction_GATE_ACTION_APPROVE}},
		"revise without feedback": {pattern, &loomv1.GateDecision{Action: loomv1.GateAction_GATE_ACTION_REVISE}},
	}
	for name, r := range refusals {
		_, err := orch.ResumeWorkflow(ctx, r.pattern, suspended.Checkpoint, r.decision)
		require.Error(t, err, name)

		stages, root = stagesInOrder(t, mgr)
		require.Equal(t, loomv1.TaskStatus_TASK_STATUS_BLOCKED, root.Status, "%s: the run must still wait for review", name)
		require.Equal(t, awaitingReviewNote, root.Notes, name)
		require.Equal(t, loomv1.TaskStatus_TASK_STATUS_IN_PROGRESS, stages[2].Status, "%s: the gated stage must not be recorded", name)
		require.Equal(t, awaitingReviewNote, stages[2].Notes, name)
		require.Equal(t, rootHistory, historyLen(t, mgr, root.ID), "%s: nothing may be written to the run's task", name)
		require.Equal(t, gatedHistory, historyLen(t, mgr, gated.ID), "%s: nothing may be written to the gated stage", name)
	}

	// The valid retry finds the original waiting state and finishes the run.
	_, err := orch.ResumeWorkflow(ctx, pattern, suspended.Checkpoint,
		&loomv1.GateDecision{Action: loomv1.GateAction_GATE_ACTION_APPROVE})
	require.NoError(t, err)
	stages, root = stagesInOrder(t, mgr)
	require.Equal(t, loomv1.TaskStatus_TASK_STATUS_DONE, root.Status)
	require.Equal(t, loomv1.TaskStatus_TASK_STATUS_DONE, stages[2].Status)
	require.Contains(t, stages[2].Notes, "Table created successfully")
}

// F3. Two stages run by the same agent are told apart by the stage the
// pipeline stamps on each result. By agent id alone the first stage's result
// read as the gated one, so the stage before the gate was never recorded; and
// after a revision that rewinds over that (already DONE) stage, its rerun
// claimed the row still under review.
func TestTrackedGate_SameAgentInTwoStagesAndARewind(t *testing.T) {
	orch, mgr := newReviewRig(t, map[string]agent.LLMProvider{
		"designer": newRecordingLLMProvider("draft one", "draft two", "draft one, revised", "draft two, revised"),
		"executor": newRecordingLLMProvider("Table created successfully"),
	})
	pattern := pipeline(
		&loomv1.PipelineStage{AgentId: "designer", PromptTemplate: "Draft: {{previous}}"},
		&loomv1.PipelineStage{AgentId: "designer", PromptTemplate: "Refine: {{previous}}",
			HitlGate: &loomv1.HITLGate{ReviseTargetStageId: "designer"}},
		&loomv1.PipelineStage{AgentId: "executor", PromptTemplate: "Execute: {{previous}}"},
	)
	ctx := context.Background()
	suspended := suspendGated(t, orch, pattern)

	stages, root := stagesInOrder(t, mgr)
	require.Len(t, stages, 3)
	require.Equal(t, loomv1.TaskStatus_TASK_STATUS_DONE, stages[0].Status, "the stage before the gate is done")
	require.Contains(t, stages[0].Notes, "draft one")
	require.Equal(t, loomv1.TaskStatus_TASK_STATUS_IN_PROGRESS, stages[1].Status)
	require.Equal(t, awaitingReviewNote, stages[1].Notes)
	require.Equal(t, loomv1.TaskStatus_TASK_STATUS_BLOCKED, root.Status)
	firstClose := stages[0].ClosedAt

	// The revision rewinds to stage 1, which reruns, then stops at the gate again.
	_, err := orch.ResumeWorkflow(ctx, pattern, suspended.Checkpoint,
		&loomv1.GateDecision{Action: loomv1.GateAction_GATE_ACTION_REVISE, Feedback: "tighter"})
	var again *WorkflowSuspended
	require.ErrorAs(t, err, &again)

	stages, root = stagesInOrder(t, mgr)
	require.Equal(t, loomv1.TaskStatus_TASK_STATUS_DONE, stages[0].Status)
	require.Equal(t, firstClose, stages[0].ClosedAt, "the rewound stage is not closed twice")
	// The rerun's output replaces the first attempt's on the rewound row: the
	// earlier "draft one" alone does not satisfy this.
	require.Contains(t, stages[0].Notes, "draft one, revised", "the rewound stage shows what its rerun wrote")
	require.Equal(t, 1, closeCount(t, mgr, stages[0].ID), "the rewound stage is closed exactly once")
	require.Equal(t, loomv1.TaskStatus_TASK_STATUS_IN_PROGRESS, stages[1].Status,
		"the rerun of stage 1 must not be recorded on the stage under review")
	require.Equal(t, awaitingReviewNote, stages[1].Notes)
	require.Equal(t, loomv1.TaskStatus_TASK_STATUS_OPEN, stages[2].Status)
	require.Equal(t, loomv1.TaskStatus_TASK_STATUS_BLOCKED, root.Status)
	// The row's status alone does not prove it: the suspension's note write
	// saves the whole row, and would restore a stale IN_PROGRESS over a close.
	history, err := mgr.GetHistory(ctx, stages[1].ID)
	require.NoError(t, err)
	for _, h := range history {
		require.NotEqual(t, task.StatusName(loomv1.TaskStatus_TASK_STATUS_DONE), h.NewStatus,
			"the stage under review was closed by another stage's rerun (history: %+v)", h)
	}

	_, err = orch.ResumeWorkflow(ctx, pattern, again.Checkpoint,
		&loomv1.GateDecision{Action: loomv1.GateAction_GATE_ACTION_APPROVE})
	require.NoError(t, err)
	stages, root = stagesInOrder(t, mgr)
	require.Contains(t, stages[0].Notes, "draft one, revised", "stage 1 keeps its rerun's output after the approval")
	require.NotContains(t, stages[0].Notes, "draft two", "the approved output belongs to stage 2, not stage 1")
	require.Equal(t, firstClose, stages[0].ClosedAt, "the rewound stage is not closed again by the approval")
	require.Equal(t, 1, closeCount(t, mgr, stages[0].ID), "the rewound stage is closed exactly once")
	require.Contains(t, stages[1].Notes, "draft two, revised", "stage 2 keeps the attempt the reviewer approved")
	for i, st := range stages {
		require.Equal(t, loomv1.TaskStatus_TASK_STATUS_DONE, st.Status, "stage %d", i+1)
	}
	require.Equal(t, loomv1.TaskStatus_TASK_STATUS_DONE, root.Status)
}

// Stages wait OPEN behind their predecessor (AddSequenceDependency), so the
// store's OPEN-and-unclaimed check alone let another agent claim a later stage
// by id while the run was paused at a review. On main those stages were
// BLOCKED and refused. The claim is refused again; the stage stays OPEN and
// unclaimed, with nothing recorded; and the run still finishes normally.
func TestTrackedGate_WaitingStageCannotBeClaimedOutOfOrder(t *testing.T) {
	orch, mgr := newReviewRig(t, map[string]agent.LLMProvider{
		"analyst":  newRecordingLLMProvider("requirements: orders table"),
		"designer": newRecordingLLMProvider("CREATE TABLE orders (...)"),
		"executor": newRecordingLLMProvider("Table created successfully"),
	})
	pattern := pipeline(
		&loomv1.PipelineStage{AgentId: "analyst", PromptTemplate: "Analyze: {{previous}}"},
		&loomv1.PipelineStage{AgentId: "designer", PromptTemplate: "Design: {{previous}}", HitlGate: &loomv1.HITLGate{}},
		&loomv1.PipelineStage{AgentId: "executor", PromptTemplate: "Execute: {{previous}}"},
	)
	ctx := context.Background()
	suspended := suspendGated(t, orch, pattern)

	stages, _ := stagesInOrder(t, mgr)
	require.Len(t, stages, 3)
	require.Equal(t, loomv1.TaskStatus_TASK_STATUS_IN_PROGRESS, stages[1].Status, "stage 2 is under review")
	waiting := stages[2]
	require.Equal(t, loomv1.TaskStatus_TASK_STATUS_OPEN, waiting.Status, "stage 3 waits OPEN, not BLOCKED")
	historyBefore := historyLen(t, mgr, waiting.ID)

	_, err := mgr.ClaimTask(ctx, waiting.ID, "another-agent", "another-session")
	require.ErrorIs(t, err, task.ErrTaskNotReady, "a stage whose predecessor is unfinished cannot be claimed")

	stages, _ = stagesInOrder(t, mgr)
	require.Equal(t, loomv1.TaskStatus_TASK_STATUS_OPEN, stages[2].Status)
	require.Empty(t, stages[2].ClaimedBySession)
	require.Equal(t, historyBefore, historyLen(t, mgr, waiting.ID), "a refused claim records nothing")

	_, err = orch.ResumeWorkflow(ctx, pattern, suspended.Checkpoint,
		&loomv1.GateDecision{Action: loomv1.GateAction_GATE_ACTION_APPROVE})
	require.NoError(t, err)
	stages, root := stagesInOrder(t, mgr)
	for i, st := range stages {
		require.Equal(t, loomv1.TaskStatus_TASK_STATUS_DONE, st.Status, "stage %d", i+1)
	}
	require.Contains(t, stages[2].Notes, "Table created successfully")
	require.Equal(t, loomv1.TaskStatus_TASK_STATUS_DONE, root.Status)
}

// cancellingLLM cancels the run's context and fails, the way a caller that
// stops a run mid-stage looks to the stage.
type cancellingLLM struct{ cancel context.CancelFunc }

func (c cancellingLLM) Chat(ctx context.Context, _ []llmtypes.Message, _ []shuttle.Tool) (*llmtypes.LLMResponse, error) {
	c.cancel()
	return nil, context.Canceled
}
func (cancellingLLM) Name() string  { return "cancelling" }
func (cancellingLLM) Model() string { return "cancelling-1" }

// F4. When the leg after an approval fails, the stages it never reached are
// cancelled too. Only the running stage used to be cancelled: the next one
// stayed OPEN, and with its predecessor cancelled it read as ready work. The
// same holds when the run failed because its context was cancelled.
func TestTrackedResume_FailedLegSettlesEveryUnfinishedStage(t *testing.T) {
	for _, tc := range []struct {
		name      string
		cancelled bool
	}{{"stage error", false}, {"context cancelled", true}} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var failing agent.LLMProvider = failingLLMProvider{}
			if tc.cancelled {
				failing = cancellingLLM{cancel: cancel}
			}
			orch, mgr := newReviewRig(t, map[string]agent.LLMProvider{
				"analyst":  newRecordingLLMProvider("requirements"),
				"designer": newRecordingLLMProvider("CREATE TABLE orders (...)"),
				"executor": failing,
				"reporter": newRecordingLLMProvider("report"),
			})
			pattern := pipeline(
				&loomv1.PipelineStage{AgentId: "analyst", PromptTemplate: "{{previous}}"},
				&loomv1.PipelineStage{AgentId: "designer", PromptTemplate: "{{previous}}", HitlGate: &loomv1.HITLGate{}},
				&loomv1.PipelineStage{AgentId: "executor", PromptTemplate: "{{previous}}"},
				&loomv1.PipelineStage{AgentId: "reporter", PromptTemplate: "{{previous}}"},
			)
			suspended := suspendGated(t, orch, pattern)

			_, err := orch.ResumeWorkflow(ctx, pattern, suspended.Checkpoint,
				&loomv1.GateDecision{Action: loomv1.GateAction_GATE_ACTION_APPROVE})
			require.Error(t, err)

			stages, root := stagesInOrder(t, mgr)
			require.Len(t, stages, 4)
			require.Equal(t, loomv1.TaskStatus_TASK_STATUS_DONE, stages[0].Status)
			require.Equal(t, loomv1.TaskStatus_TASK_STATUS_DONE, stages[1].Status, "the approved stage stays done")
			require.Equal(t, loomv1.TaskStatus_TASK_STATUS_CANCELLED, stages[2].Status, "the stage that failed")
			require.Equal(t, loomv1.TaskStatus_TASK_STATUS_CANCELLED, stages[3].Status, "a stage the run never reached")
			require.Contains(t, stages[3].CloseReason, "workflow failed")
			require.Equal(t, loomv1.TaskStatus_TASK_STATUS_CANCELLED, root.Status)

			boards, err := mgr.ListBoards(context.Background())
			require.NoError(t, err)
			ready, err := mgr.GetReadyFront(context.Background(), boards[0].ID, task.ReadyFrontOpts{})
			require.NoError(t, err)
			require.Empty(t, ready, "nothing of a failed run may be offered as ready work")
		})
	}
}
