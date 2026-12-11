// Copyright © 2026 Teradata Corporation - All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package orchestration

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/agent"
	"github.com/teradata-labs/loom/pkg/observability"
)

// askThenGatePipeline is asker (stage 1, no gate) -> designer (stage 2, gated,
// REVISE rewinds to the asker).
func askThenGatePipeline() *loomv1.WorkflowPattern {
	return &loomv1.WorkflowPattern{Pattern: &loomv1.WorkflowPattern_Pipeline{Pipeline: &loomv1.PipelinePattern{
		InitialPrompt: "Create an orders table",
		Stages: []*loomv1.PipelineStage{
			{AgentId: "asker", PromptTemplate: "Work on: {{previous}}"},
			{AgentId: "designer", PromptTemplate: "Design: {{previous}}", HitlGate: &loomv1.HITLGate{ReviseTargetStageId: "asker"}},
		},
	}}}
}

// askThenGateRun asks at stage 1, answers it, and stops at stage 2's gate.
func askThenGateRun(t *testing.T, llm *askingLLM) (*Orchestrator, *loomv1.WorkflowPattern, *loomv1.WorkflowCheckpoint) {
	t.Helper()
	orch := NewOrchestrator(Config{Logger: zaptest.NewLogger(t), Tracer: observability.NewNoOpTracer()})
	orch.RegisterAgent("asker", newParkingAgent(t, "asker", llm))
	orch.RegisterAgent("designer", createMockAgent(t, "designer", newRecordingLLMProvider("design v1", "design v2")))
	pattern := askThenGatePipeline()

	_, err := orch.ExecutePattern(context.Background(), pattern)
	var asked *WorkflowSuspended
	require.ErrorAs(t, err, &asked)
	require.True(t, IsAgentQuestionCheckpoint(asked.Checkpoint))

	_, err = orch.ResumeWorkflow(context.Background(), pattern, roundTrip(t, asked.Checkpoint), approve("use the sales schema"))
	var atGate *WorkflowSuspended
	require.ErrorAs(t, err, &atGate)
	require.False(t, IsAgentQuestionCheckpoint(atGate.Checkpoint))
	require.Equal(t, int32(2), atGate.Checkpoint.GetPendingGate().GetStageNumber())
	return orch, pattern, roundTrip(t, atGate.Checkpoint)
}

func reviseTo(feedback string) *loomv1.GateDecision {
	return &loomv1.GateDecision{Action: loomv1.GateAction_GATE_ACTION_REVISE, Feedback: feedback}
}

// A stage that asked and was answered, then rewound to by a later gate's
// REVISE, re-runs outside the session it parked in (that one still ends in the
// unanswered contact_human call) and still has its answer. A gate checkpoint
// carried neither, so the re-run went back to the parked session with only the
// reviewer's feedback.
func TestAgentQuestion_RewindToAnAnsweredStageKeepsItsAnswerAndLeavesTheParkedSession(t *testing.T) {
	llm := &askingLLM{script: []askStep{askCall("which schema?"), {content: "DDL v1"}, {content: "DDL v2"}}}
	orch, pattern, atGate := askThenGateRun(t, llm)

	_, err := orch.ResumeWorkflow(context.Background(), pattern, atGate, reviseTo("add a created_at column"))
	var again *WorkflowSuspended
	require.ErrorAs(t, err, &again, "stage 2's gate fires again on its rerun")

	prompts := llm.recordedPrompts()
	require.Len(t, prompts, 3, "ask, answered re-run, rewound re-run")
	rewound := prompts[2]
	require.Contains(t, rewound, "add a created_at column", "the reviewer's feedback reaches the rewound stage")
	require.Contains(t, rewound, "use the sales schema", "the stage's earlier answer reaches the rewound stage")
	require.Contains(t, rewound, "ANSWER TO YOUR QUESTION")
	require.Equal(t, []bool{false, false, false}, llm.sawToolCall,
		"no run of the stage sees the parked contact_human call: the rewound re-run is not in the parked session")
}

// On a tracked run, the failed first attempt now kept in the attempt history
// when its retry asks a question is not recorded as the asking stage's
// output: the stage waits for the answer, and after it closes once with the
// answered re-run's output.
func TestTrackedAgentQuestion_ParkOnValidationRetryKeepsTheFailedAttemptOffTheBoard(t *testing.T) {
	ctx := context.Background()
	r := newRewindRig(t, map[string]agent.LLMProvider{"analyst": newRecordingLLMProvider("requirements")}, nil)
	llm := &askingLLM{script: []askStep{{content: "not json"}, askCall("which schema?"), {content: `{"schema":"sales"}`}}}
	r.orch.RegisterAgent("asker", newParkingAgent(t, "asker", llm))
	pattern := pipeline(
		&loomv1.PipelineStage{AgentId: "analyst", PromptTemplate: "{{previous}}"},
		&loomv1.PipelineStage{AgentId: "asker", PromptTemplate: "{{previous}}", OutputSchema: `{"type":"object"}`, RetryPolicy: &loomv1.OutputRetryPolicy{MaxRetries: 1}},
	)
	asked := suspendGated(t, r.orch, pattern)
	require.True(t, IsAgentQuestionCheckpoint(asked.Checkpoint))

	rows, root := stagesInOrder(t, r.mgr)
	require.Equal(t, loomv1.TaskStatus_TASK_STATUS_DONE, rows[0].Status)
	requireNeverDone(t, r.mgr, rows[1], "the asking stage waits for its answer")
	require.Equal(t, awaitingAnswerNote, rows[1].Notes)
	require.NotContains(t, rows[1].Notes, "not json")
	require.Equal(t, loomv1.TaskStatus_TASK_STATUS_BLOCKED, root.Status)

	_, err := r.orch.ResumeWorkflow(ctx, pattern, roundTrip(t, asked.Checkpoint), approve("sales"))
	require.NoError(t, err)
	rows, root = stagesInOrder(t, r.mgr)
	require.Equal(t, loomv1.TaskStatus_TASK_STATUS_DONE, rows[1].Status)
	require.Equal(t, 1, closeCount(t, r.mgr, rows[1].ID))
	require.Contains(t, rows[1].Notes, `{"schema":"sales"}`)
	require.NotContains(t, rows[1].Notes, "not json")
	require.Equal(t, loomv1.TaskStatus_TASK_STATUS_DONE, root.Status)
}

// The rewound stage asking again keeps the answer it had before the rewind:
// the new question checkpoint lists it in stage_answers, and the next re-run
// has both answers.
func TestAgentQuestion_RewoundStageAskingAgainKeepsItsEarlierAnswer(t *testing.T) {
	llm := &askingLLM{script: []askStep{askCall("which schema?"), {content: "DDL v1"}, askCall("overwrite?"), {content: "DDL v2"}}}
	orch, pattern, atGate := askThenGateRun(t, llm)

	_, err := orch.ResumeWorkflow(context.Background(), pattern, atGate, reviseTo("add a created_at column"))
	var askedAgain *WorkflowSuspended
	require.ErrorAs(t, err, &askedAgain)
	require.True(t, IsAgentQuestionCheckpoint(askedAgain.Checkpoint))
	require.Equal(t, []string{"use the sales schema"}, roundTrip(t, askedAgain.Checkpoint).StageAnswers)

	_, err = orch.ResumeWorkflow(context.Background(), pattern, roundTrip(t, askedAgain.Checkpoint), approve("yes, overwrite"))
	var last *WorkflowSuspended
	require.ErrorAs(t, err, &last, "stage 2's gate again")
	prompts := llm.recordedPrompts()
	require.Len(t, prompts, 4)
	require.Contains(t, prompts[3], "use the sales schema")
	require.Contains(t, prompts[3], "yes, overwrite")
}
