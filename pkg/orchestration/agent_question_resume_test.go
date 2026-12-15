// Copyright © 2026 Teradata Corporation - All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package orchestration

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"
	"google.golang.org/protobuf/proto"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/communication"
	"github.com/teradata-labs/loom/pkg/observability"
	"github.com/teradata-labs/loom/pkg/task"
)

// taskEvents attaches a message bus to the manager and returns a reader of
// every task event published since, as "topic:task_id".
func taskEvents(t *testing.T, mgr *task.Manager) func() []string {
	t.Helper()
	bus := communication.NewMessageBus(communication.NewMemoryStore(5*time.Minute), nil, observability.NewNoOpTracer(), zaptest.NewLogger(t))
	t.Cleanup(func() { _ = bus.Close() })
	mgr.SetBus(bus)
	sub, err := bus.Subscribe(context.Background(), "test-observer", "task.*", nil, 1000)
	require.NoError(t, err)
	var seen []string
	return func() []string {
		for {
			select {
			case msg := <-sub.Channel:
				var tk struct{ ID string }
				_ = json.Unmarshal(msg.GetPayload().GetValue(), &tk)
				seen = append(seen, msg.GetTopic()+":"+tk.ID)
			default:
				return append([]string(nil), seen...)
			}
		}
	}
}

// boardByAgent returns the single board's stage rows keyed by agent id, and
// its root, for a board of any size.
func boardByAgent(t *testing.T, mgr *task.Manager) (map[string]*task.Task, *task.Task) {
	t.Helper()
	ctx := context.Background()
	boards, err := mgr.ListBoards(ctx)
	require.NoError(t, err)
	require.Len(t, boards, 1)
	rows, _, err := mgr.ListTasks(ctx, task.ListTasksOpts{BoardID: boards[0].ID, Limit: 100})
	require.NoError(t, err)
	stages := map[string]*task.Task{}
	var root *task.Task
	for _, tk := range rows {
		if isWorkflowRootTask(tk) {
			root = tk
			continue
		}
		stages[tk.Metadata[agentIDMetadataKey]] = tk
	}
	require.NotNil(t, root)
	return stages, root
}

func historyActions(t *testing.T, mgr *task.Manager, taskID string) []string {
	t.Helper()
	history, err := mgr.GetHistory(context.Background(), taskID)
	require.NoError(t, err)
	actions := make([]string, 0, len(history))
	for _, h := range history {
		actions = append(actions, h.Action)
	}
	return actions
}

// roundTrip serializes a checkpoint as a host stores it and reads it back.
func roundTrip(t *testing.T, ckpt *loomv1.WorkflowCheckpoint) *loomv1.WorkflowCheckpoint {
	t.Helper()
	b, err := proto.Marshal(ckpt)
	require.NoError(t, err)
	out := &loomv1.WorkflowCheckpoint{}
	require.NoError(t, proto.Unmarshal(b, out))
	return out
}

// A refused answer (blank, or REVISE) on a TRACKED run leaves the run exactly
// as it was: still waiting, nothing cancelled, nothing recorded, no event. A
// valid answer on the same checkpoint then finishes the run normally. The
// refusal used to come from inside the executor, after the tracked wrapper had
// already moved the root back to work, and the wrapper settled it as a failed
// run: root and asking stage cancelled for good.
func TestTrackedAgentQuestion_RefusedAnswerLeavesTheRunWaiting(t *testing.T) {
	orch, mgr, _, pattern := newQuestionTrackedRig(t)
	suspended := suspendGated(t, orch, pattern)
	ckpt := suspended.Checkpoint
	require.True(t, IsAgentQuestionCheckpoint(ckpt))

	events := taskEvents(t, mgr)
	stagesBefore, rootBefore := boardRows(t, mgr)
	rootHistory := historyActions(t, mgr, rootBefore.ID)
	askingHistory := historyActions(t, mgr, stagesBefore["designer"].ID)

	refusals := []struct {
		name     string
		decision *loomv1.GateDecision
		want     string
	}{
		{"whitespace answer", approve("  \n\t"), "answer is required"},
		{"empty answer", approve(""), "answer is required"},
		{"revise", &loomv1.GateDecision{Action: loomv1.GateAction_GATE_ACTION_REVISE, Feedback: "do it again"}, "can only be answered"},
	}
	for _, r := range refusals {
		_, err := orch.ResumeWorkflow(context.Background(), pattern, roundTrip(t, ckpt), r.decision)
		require.ErrorContains(t, err, r.want, r.name)

		stages, root := boardRows(t, mgr)
		require.Equal(t, loomv1.TaskStatus_TASK_STATUS_BLOCKED, root.Status, "%s: the run still waits for an answer", r.name)
		require.Equal(t, awaitingAnswerNote, root.Notes, r.name)
		require.Equal(t, loomv1.TaskStatus_TASK_STATUS_IN_PROGRESS, stages["designer"].Status, "%s: the asking stage is not cancelled", r.name)
		require.Equal(t, awaitingAnswerNote, stages["designer"].Notes, r.name)
		require.Equal(t, loomv1.TaskStatus_TASK_STATUS_DONE, stages["analyst"].Status, r.name)
		require.Equal(t, loomv1.TaskStatus_TASK_STATUS_OPEN, stages["executor"].Status, r.name)
		require.Equal(t, rootHistory, historyActions(t, mgr, root.ID), "%s: nothing is recorded on the run's task", r.name)
		require.Equal(t, askingHistory, historyActions(t, mgr, stages["designer"].ID), "%s: nothing is recorded on the asking stage", r.name)
		require.Empty(t, events(), "%s: a refused answer publishes no task event", r.name)
	}

	_, err := orch.ResumeWorkflow(context.Background(), pattern, roundTrip(t, ckpt), approve("use sales"))
	require.NoError(t, err)
	stages, root := boardRows(t, mgr)
	for agentID, tk := range stages {
		require.Equal(t, loomv1.TaskStatus_TASK_STATUS_DONE, tk.Status, "%s must be done once the run completes", agentID)
	}
	require.Contains(t, stages["designer"].Notes, "DDL using schema sales")
	require.Equal(t, loomv1.TaskStatus_TASK_STATUS_DONE, root.Status)
	require.NotContains(t, historyActions(t, mgr, root.ID), "cancelled")
	require.NotContains(t, historyActions(t, mgr, stages["designer"].ID), "cancelled")
}

// A stage that asks twice keeps its first answer when it is re-run on the
// second: each answered re-run starts a fresh session, so the answers must
// travel in the checkpoint, through the host's serialization.
func TestAgentQuestion_SecondQuestionKeepsTheFirstAnswer(t *testing.T) {
	r := newQuestionRig(t, false)
	r.askingLLM.script = []askStep{
		askCall("which schema?"),
		askCall("the table exists; overwrite it?"),
		{content: "DDL using schema sales, replacing the table"},
	}

	first := roundTrip(t, r.suspend(t).Checkpoint)
	require.Empty(t, first.StageAnswers, "nothing has been answered yet")

	_, err := r.orch.ResumeWorkflow(context.Background(), r.pattern, first, approve("use the sales schema"))
	var again *WorkflowSuspended
	require.ErrorAs(t, err, &again, "the answered stage asks a second question")
	second := roundTrip(t, again.Checkpoint)
	require.Equal(t, int32(r.askerIndex), second.NextStageIndex)
	require.Equal(t, []string{"use the sales schema"}, second.StageAnswers, "the first answer is kept for the next re-run")

	result, err := r.orch.ResumeWorkflow(context.Background(), r.pattern, second, approve("yes, overwrite it"))
	require.NoError(t, err)
	require.Equal(t, "Table created successfully", result.MergedOutput)

	prompts := r.askingLLM.recordedPrompts()
	require.Len(t, prompts, 3)
	require.Contains(t, prompts[1], "use the sales schema")
	last := prompts[2]
	require.Contains(t, last, "use the sales schema", "the second re-run still has the first answer")
	require.Contains(t, last, "yes, overwrite it")
	require.Less(t, strings.Index(last, "use the sales schema"), strings.Index(last, "yes, overwrite it"), "answers are given oldest first")
	require.Equal(t, 1, strings.Count(last, "ANSWER TO YOUR QUESTION"), "one answer section, not one per answer")
}

// When the answered attempt fails output validation and its output does not
// repeat the answer, the retry is still given the answer: it builds its prompt
// afresh from the stage input and the failed output.
func TestAgentQuestion_ValidationRetryAfterAnAnswerKeepsTheAnswer(t *testing.T) {
	llm := &askingLLM{script: []askStep{
		askCall("which schema?"),
		{content: "not json"},
		{content: `{"schema":"sales"}`},
	}}
	orch := NewOrchestrator(Config{Logger: zaptest.NewLogger(t), Tracer: observability.NewNoOpTracer()})
	orch.RegisterAgent("asker", newParkingAgent(t, "asker", llm))
	pattern := &loomv1.WorkflowPattern{Pattern: &loomv1.WorkflowPattern_Pipeline{Pipeline: &loomv1.PipelinePattern{
		InitialPrompt: "Create an orders table",
		Stages: []*loomv1.PipelineStage{
			{AgentId: "asker", PromptTemplate: "{{previous}}", OutputSchema: `{"type":"object"}`, RetryPolicy: &loomv1.OutputRetryPolicy{MaxRetries: 1}},
		},
	}}}
	_, err := orch.ExecutePattern(context.Background(), pattern)
	var suspended *WorkflowSuspended
	require.ErrorAs(t, err, &suspended)

	result, err := orch.ResumeWorkflow(context.Background(), pattern, roundTrip(t, suspended.Checkpoint), approve("use the sales schema"))
	require.NoError(t, err)
	require.Equal(t, `{"schema":"sales"}`, result.MergedOutput)

	prompts := llm.recordedPrompts()
	require.Len(t, prompts, 3, "ask, answered attempt, validation retry")
	require.Contains(t, prompts[1], "use the sales schema")
	require.Contains(t, prompts[2], "use the sales schema", "the validation retry still has the answer")
	require.Contains(t, prompts[2], "ANSWER TO YOUR QUESTION")
}

// A stage sent back by a review gate that then asks a question must not be
// recorded as completed with the output the reviewer sent back: the
// checkpoint's results still hold that superseded attempt. Checked on the
// board's history and events, not only its final status, and with the asking
// stage as the last child, where closing it also closed the run.
func TestTrackedAgentQuestion_AfterARevisionTheAskingStageIsNotCompleted(t *testing.T) {
	for _, tc := range []struct {
		name      string
		lastChild bool
	}{{"middle stage", false}, {"last stage", true}} {
		t.Run(tc.name, func(t *testing.T) {
			orch, mgr := newGatedTrackedRig(t)
			llm := &askingLLM{script: []askStep{{content: "CREATE TABLE orders (...)"}, askCall("which schema?")}}
			orch.RegisterAgent("designer", newParkingAgent(t, "designer", llm))
			stages := []*loomv1.PipelineStage{
				{AgentId: "analyst", PromptTemplate: "Analyze: {{previous}}"},
				{AgentId: "designer", PromptTemplate: "Design DDL for: {{previous}}", HitlGate: &loomv1.HITLGate{}},
			}
			if !tc.lastChild {
				stages = append(stages, &loomv1.PipelineStage{AgentId: "executor", PromptTemplate: "Execute exactly: {{previous}}"})
			}
			pattern := &loomv1.WorkflowPattern{Pattern: &loomv1.WorkflowPattern_Pipeline{Pipeline: &loomv1.PipelinePattern{
				InitialPrompt: "Create an orders table",
				Stages:        stages,
			}}}

			atGate := suspendGated(t, orch, pattern)
			require.False(t, IsAgentQuestionCheckpoint(atGate.Checkpoint))
			events := taskEvents(t, mgr)

			_, err := orch.ResumeWorkflow(context.Background(), pattern, roundTrip(t, atGate.Checkpoint),
				&loomv1.GateDecision{Action: loomv1.GateAction_GATE_ACTION_REVISE, Feedback: "use MULTISET"})
			var asked *WorkflowSuspended
			require.ErrorAs(t, err, &asked, "the revised turn asks a question")
			require.True(t, IsAgentQuestionCheckpoint(asked.Checkpoint))
			require.Len(t, asked.Checkpoint.AllResults, 2, "sanity: the superseded attempt is still in the results")

			rows, root := boardByAgent(t, mgr)
			designer := rows["designer"]
			require.Equal(t, loomv1.TaskStatus_TASK_STATUS_IN_PROGRESS, designer.Status)
			require.Equal(t, awaitingAnswerNote, designer.Notes)
			require.NotContains(t, historyActions(t, mgr, designer.ID), "closed", "the asking stage was never completed")
			require.Equal(t, loomv1.TaskStatus_TASK_STATUS_BLOCKED, root.Status, "the run waits for the answer")
			require.Equal(t, awaitingAnswerNote, root.Notes)
			require.NotContains(t, historyActions(t, mgr, root.ID), "auto-closed")
			require.NotContains(t, historyActions(t, mgr, root.ID), "closed")
			for _, ev := range events() {
				require.NotEqual(t, task.TopicTaskCompleted+":"+designer.ID, ev, "no completion event for the asking stage")
				require.NotEqual(t, task.TopicTaskCompleted+":"+root.ID, ev, "no completion event for the run")
			}
			require.Equal(t, loomv1.TaskStatus_TASK_STATUS_DONE, rows["analyst"].Status)
		})
	}
}
