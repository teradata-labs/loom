// Copyright © 2026 Teradata Corporation - All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package orchestration

import (
	"context"
	"path/filepath"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"
	"google.golang.org/protobuf/proto"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/agent"
	llmtypes "github.com/teradata-labs/loom/pkg/llm/types"
	"github.com/teradata-labs/loom/pkg/observability"
	"github.com/teradata-labs/loom/pkg/shuttle"
	"github.com/teradata-labs/loom/pkg/task"
)

// askStep is one scripted LLM turn: plain content, or a contact_human call.
type askStep struct {
	content   string
	toolCalls []llmtypes.ToolCall
}

// askingLLM scripts a stage agent that asks a person a question and records
// the user prompt of every call, so a test can read what the re-run received.
type askingLLM struct {
	mu      sync.Mutex
	script  []askStep
	calls   int
	prompts []string
	// sawToolCall[i] reports whether call i's history held a tool call or a
	// tool result: a turn run in the session the stage parked in does.
	sawToolCall []bool
}

func (m *askingLLM) Chat(_ context.Context, messages []llmtypes.Message, _ []shuttle.Tool) (*llmtypes.LLMResponse, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	saw := false
	for _, msg := range messages {
		if len(msg.ToolCalls) > 0 || msg.Role == "tool" {
			saw = true
		}
	}
	m.sawToolCall = append(m.sawToolCall, saw)
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Role == "user" {
			m.prompts = append(m.prompts, messages[i].Content)
			break
		}
	}
	step := askStep{content: "final answer"}
	if m.calls < len(m.script) {
		step = m.script[m.calls]
	}
	m.calls++
	return &llmtypes.LLMResponse{
		Content:    step.content,
		ToolCalls:  step.toolCalls,
		StopReason: "stop",
		Usage:      llmtypes.Usage{InputTokens: 10, OutputTokens: 20, TotalTokens: 30, CostUSD: 0.001},
	}, nil
}

func (m *askingLLM) Name() string  { return "asking-mock" }
func (m *askingLLM) Model() string { return "asking-mock-model" }

func (m *askingLLM) recordedPrompts() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.prompts...)
}

func askCall(question string) askStep {
	return askStep{toolCalls: []llmtypes.ToolCall{
		{ID: "ask-1", Name: "contact_human", Input: map[string]interface{}{"question": question}},
	}}
}

// newParkingAgent builds a REAL agent with park enabled and a registered
// contact_human, so the turn ends in agent.TurnParkedError exactly as in
// production. Park requires a session store.
func newParkingAgent(t *testing.T, name string, llm agent.LLMProvider) *agent.Agent {
	t.Helper()
	cfg := agent.DefaultConfig()
	cfg.PatternConfig = agent.DefaultPatternConfig()
	cfg.PatternConfig.UseLLMClassifier = false

	sessions, err := agent.NewSessionStore(filepath.Join(t.TempDir(), "park.db"), observability.NewNoOpTracer())
	require.NoError(t, err)
	t.Cleanup(func() { _ = sessions.Close() })

	store := shuttle.NewInMemoryHumanRequestStore()
	ag := agent.NewAgent(&mockBackend{}, llm,
		agent.WithName(name),
		agent.WithConfig(cfg),
		agent.WithMemory(agent.NewMemoryWithStore(sessions)),
		agent.WithHITLPark(store, 0, agent.NewProgressNotifier()),
	)
	ag.RegisterTool(shuttle.NewContactHumanTool(shuttle.ContactHumanConfig{Store: store}))
	return ag
}

// questionPipeline is analyst -> asker -> executor (asker at index 1) or, with
// askerFirst, asker -> executor (asker at index 0). No stage has a hitl_gate.
func questionPipeline(askerFirst bool) *loomv1.WorkflowPattern {
	stages := []*loomv1.PipelineStage{
		{AgentId: "asker", PromptTemplate: "Work on: {{previous}}"},
		{AgentId: "executor", PromptTemplate: "Execute exactly: {{previous}}"},
	}
	if !askerFirst {
		stages = append([]*loomv1.PipelineStage{{AgentId: "analyst", PromptTemplate: "Analyze: {{previous}}"}}, stages...)
	}
	return &loomv1.WorkflowPattern{Pattern: &loomv1.WorkflowPattern_Pipeline{Pipeline: &loomv1.PipelinePattern{
		InitialPrompt: "Create an orders table",
		Stages:        stages,
	}}}
}

type questionRig struct {
	orch                                 *Orchestrator
	analystLLM, askerLLM, executorLLM    *recordingLLMProvider
	askingLLM                            *askingLLM
	pattern                              *loomv1.WorkflowPattern
	askerIndex                           int
	completedBefore                      int
	executorOutput, askerOutputAfterAnsw string
}

func newQuestionRig(t *testing.T, askerFirst bool) *questionRig {
	t.Helper()
	r := &questionRig{
		analystLLM:  newRecordingLLMProvider("requirements: orders table"),
		executorLLM: newRecordingLLMProvider("Table created successfully"),
		askingLLM:   &askingLLM{script: []askStep{askCall("which schema?"), {content: "DDL using schema sales"}}},
		pattern:     questionPipeline(askerFirst),
	}
	r.orch = NewOrchestrator(Config{Logger: zaptest.NewLogger(t), Tracer: observability.NewNoOpTracer()})
	r.orch.RegisterAgent("analyst", createMockAgent(t, "analyst", r.analystLLM))
	r.orch.RegisterAgent("asker", newParkingAgent(t, "asker", r.askingLLM))
	r.orch.RegisterAgent("executor", createMockAgent(t, "executor", r.executorLLM))
	r.askerIndex, r.completedBefore = 1, 1
	if askerFirst {
		r.askerIndex, r.completedBefore = 0, 0
	}
	return r
}

func (r *questionRig) suspend(t *testing.T) *WorkflowSuspended {
	t.Helper()
	result, err := r.orch.ExecutePattern(context.Background(), r.pattern)
	require.Nil(t, result)
	var suspended *WorkflowSuspended
	require.ErrorAs(t, err, &suspended, "a parked stage must suspend the run, not fail it")
	return suspended
}

func approve(answer string) *loomv1.GateDecision {
	return &loomv1.GateDecision{Action: loomv1.GateAction_GATE_ACTION_APPROVE, Feedback: answer}
}

func TestAgentQuestion_SuspendsPointingBackAtTheAskingStage(t *testing.T) {
	for _, tc := range []struct {
		name       string
		askerFirst bool
	}{{"later stage", false}, {"first stage", true}} {
		t.Run(tc.name, func(t *testing.T) {
			r := newQuestionRig(t, tc.askerFirst)
			ckpt := r.suspend(t).Checkpoint

			require.Equal(t, int32(r.askerIndex), ckpt.NextStageIndex, "the checkpoint points back at the asking stage")
			require.Len(t, ckpt.StageSnapshots, r.completedBefore, "only stages completed before the asker are snapshotted")
			require.Len(t, ckpt.AllResults, r.completedBefore, "the asking stage contributes no result")
			require.True(t, IsAgentQuestionCheckpoint(ckpt))
			require.Equal(t, AgentQuestionRequestType, ckpt.PendingGate.RequestType)
			require.Equal(t, "asker", ckpt.PendingGate.StageAgentId)
			require.Equal(t, int32(r.askerIndex+1), ckpt.PendingGate.StageNumber)
			require.Empty(t, r.executorLLM.recordedPrompts(), "later stages must not run while the question is open")

			fp, err := WorkflowFingerprint(r.pattern)
			require.NoError(t, err)
			require.Equal(t, fp, ckpt.ConfigFingerprint)
		})
	}
}

func TestAgentQuestion_ApproveReRunsAskingStageWithTheAnswer(t *testing.T) {
	for _, tc := range []struct {
		name       string
		askerFirst bool
	}{{"later stage", false}, {"first stage", true}} {
		t.Run(tc.name, func(t *testing.T) {
			r := newQuestionRig(t, tc.askerFirst)
			ckpt := r.suspend(t).Checkpoint

			result, err := r.orch.ResumeWorkflow(context.Background(), r.pattern, ckpt, approve("use the sales schema"))
			require.NoError(t, err)
			require.Equal(t, "Table created successfully", result.MergedOutput)

			prompts := r.askingLLM.recordedPrompts()
			require.Len(t, prompts, 2, "the asking stage runs again, it is not skipped")
			require.Contains(t, prompts[1], "use the sales schema", "the answer reaches the re-run prompt")
			require.Contains(t, prompts[1], "ANSWER TO YOUR QUESTION")
			require.NotContains(t, prompts[1], "REVISION FEEDBACK", "the stage was not sent back for revision")
			require.NotContains(t, prompts[1], "previous output", "an asking stage has no previous output")

			require.Len(t, result.AgentResults, r.completedBefore+2, "every stage's result is in the final result")
			require.Equal(t, "asker", result.AgentResults[r.askerIndex].AgentId)
			require.Equal(t, "DDL using schema sales", result.AgentResults[r.askerIndex].Output)
			exec := r.executorLLM.recordedPrompts()
			require.Len(t, exec, 1)
			require.Contains(t, exec[0], "DDL using schema sales", "the re-run's output feeds the next stage")
			if !tc.askerFirst {
				require.Len(t, r.analystLLM.recordedPrompts(), 1, "completed stages are not re-run")
			}
		})
	}
}

func TestAgentQuestion_ResumeDecisions(t *testing.T) {
	r := newQuestionRig(t, false)
	ckpt := r.suspend(t).Checkpoint

	t.Run("empty answer is refused", func(t *testing.T) {
		for _, a := range []string{"", "  \n"} {
			_, err := r.orch.ResumeWorkflow(context.Background(), r.pattern, ckpt, approve(a))
			require.ErrorContains(t, err, "answer is required")
		}
	})
	t.Run("revise is refused", func(t *testing.T) {
		_, err := r.orch.ResumeWorkflow(context.Background(), r.pattern, ckpt,
			&loomv1.GateDecision{Action: loomv1.GateAction_GATE_ACTION_REVISE, Feedback: "x"})
		require.ErrorContains(t, err, "can only be answered")
	})
	t.Run("reject names the asking stage and runs nothing", func(t *testing.T) {
		_, err := r.orch.ResumeWorkflow(context.Background(), r.pattern, ckpt,
			&loomv1.GateDecision{Action: loomv1.GateAction_GATE_ACTION_REJECT, Feedback: "no"})
		var rejected *GateRejected
		require.ErrorAs(t, err, &rejected)
		require.Equal(t, "asker", rejected.StageAgentID)
		require.Empty(t, r.executorLLM.recordedPrompts())
		require.Len(t, r.askingLLM.recordedPrompts(), 1, "the asking stage must not re-run on a rejection")
	})
	t.Run("a checkpoint that does not match the pattern is refused", func(t *testing.T) {
		bad := proto.Clone(ckpt).(*loomv1.WorkflowCheckpoint)
		bad.StageSnapshots = nil
		_, err := r.orch.ResumeWorkflow(context.Background(), r.pattern, bad, approve("x"))
		require.ErrorContains(t, err, "corrupt question checkpoint")
	})
}

// A question must not use up the gate revision budget or need a hitl_gate on
// its stage, and an ordinary gate checkpoint still resumes the old way.
func TestAgentQuestion_DoesNotTouchGateRevisions(t *testing.T) {
	r := newQuestionRig(t, false)
	ckpt := r.suspend(t).Checkpoint
	require.Empty(t, ckpt.GateRevisionCounts)

	_, err := r.orch.ResumeWorkflow(context.Background(), r.pattern, ckpt, approve("sales"))
	require.NoError(t, err)
}

// A stage that fails for any other reason still fails the run.
func TestAgentQuestion_OrdinaryStageErrorStillFails(t *testing.T) {
	orch := NewOrchestrator(Config{Logger: zaptest.NewLogger(t), Tracer: observability.NewNoOpTracer()})
	orch.RegisterAgent("asker", createMockAgent(t, "asker", &errLLM{}))
	_, err := orch.ExecutePattern(context.Background(), &loomv1.WorkflowPattern{Pattern: &loomv1.WorkflowPattern_Pipeline{Pipeline: &loomv1.PipelinePattern{
		InitialPrompt: "x",
		Stages:        []*loomv1.PipelineStage{{AgentId: "asker", PromptTemplate: "{{previous}}"}},
	}}})
	var suspended *WorkflowSuspended
	require.NotErrorAs(t, err, &suspended)
	require.ErrorContains(t, err, "stage 1 failed")
}

type errLLM struct{}

func (errLLM) Chat(context.Context, []llmtypes.Message, []shuttle.Tool) (*llmtypes.LLMResponse, error) {
	return nil, context.DeadlineExceeded
}
func (errLLM) Name() string  { return "err" }
func (errLLM) Model() string { return "err" }

// A retry attempt (after output validation failed) that parks must suspend the
// run: retryStage used to log and swallow every attempt error.
func TestAgentQuestion_ParkOnValidationRetrySuspends(t *testing.T) {
	llm := &askingLLM{script: []askStep{{content: "not json"}, askCall("which schema?"), {content: `{"schema":"sales"}`}}}
	orch := NewOrchestrator(Config{Logger: zaptest.NewLogger(t), Tracer: observability.NewNoOpTracer()})
	analyst := newRecordingLLMProvider("requirements")
	orch.RegisterAgent("analyst", createMockAgent(t, "analyst", analyst))
	orch.RegisterAgent("asker", newParkingAgent(t, "asker", llm))
	pattern := &loomv1.WorkflowPattern{Pattern: &loomv1.WorkflowPattern_Pipeline{Pipeline: &loomv1.PipelinePattern{
		InitialPrompt: "x",
		Stages: []*loomv1.PipelineStage{
			{AgentId: "analyst", PromptTemplate: "{{previous}}"},
			{AgentId: "asker", PromptTemplate: "{{previous}}", OutputSchema: `{"type":"object"}`, RetryPolicy: &loomv1.OutputRetryPolicy{MaxRetries: 1}},
		},
	}}}
	_, err := orch.ExecutePattern(context.Background(), pattern)
	var suspended *WorkflowSuspended
	require.ErrorAs(t, err, &suspended)
	ckpt := suspended.Checkpoint
	require.Equal(t, int32(1), ckpt.NextStageIndex)
	require.Len(t, ckpt.StageSnapshots, 1, "the failed first attempt is not a completed stage")
	require.Len(t, ckpt.AllResults, 2, "the failed first attempt stays in the attempt history")
	require.Equal(t, "not json", ckpt.AllResults[1].GetOutput())
	require.True(t, IsAgentQuestionCheckpoint(ckpt))

	result, err := orch.ResumeWorkflow(context.Background(), pattern, roundTrip(t, ckpt), approve("sales"))
	require.NoError(t, err)
	require.Equal(t, `{"schema":"sales"}`, result.MergedOutput)

	// The run's cost counts the failed first attempt (0.001) as well as the
	// answered re-run (0.001); dropping it from the history lost it, since the
	// run suspended before any collector could carry it.
	var askerCost float64
	var askerCalls int32
	for _, r := range result.GetAgentResults() {
		if r.GetAgentId() == "asker" {
			askerCost += r.GetCost().GetCostUsd()
			askerCalls += r.GetCost().GetLlmCalls()
		}
	}
	require.InDelta(t, 0.002, askerCost, 1e-9, "both asker attempts are counted")
	require.Equal(t, int32(2), askerCalls)
	require.GreaterOrEqual(t, result.GetCost().GetTotalCostUsd(), askerCost-1e-9, "the run's total includes them")
	require.InDelta(t, askerCost, result.GetCost().GetAgentCostsUsd()["asker"], 1e-9, "the per-agent cost includes the failed attempt")
}

// A parked primary under capability leveling goes through the validator's
// "execution failed: %w" wrap and must still be recognised.
func TestAgentQuestion_ParkUnderLevelingSuspends(t *testing.T) {
	llm := &askingLLM{script: []askStep{askCall("which schema?"), {content: "ok"}}}
	orch := NewOrchestrator(Config{Logger: zaptest.NewLogger(t), Tracer: observability.NewNoOpTracer()})
	orch.RegisterAgent("asker", newParkingAgent(t, "asker", llm))
	pattern := &loomv1.WorkflowPattern{Pattern: &loomv1.WorkflowPattern_Pipeline{Pipeline: &loomv1.PipelinePattern{
		InitialPrompt: "x",
		Stages:        []*loomv1.PipelineStage{{AgentId: "asker", PromptTemplate: "{{previous}}", LevelingPolicy: &loomv1.LevelingPolicy{Enabled: true}}},
	}}}
	_, err := orch.ExecutePattern(context.Background(), pattern)
	var suspended *WorkflowSuspended
	require.ErrorAs(t, err, &suspended)
	require.Equal(t, int32(0), suspended.Checkpoint.NextStageIndex)
	require.True(t, IsAgentQuestionCheckpoint(suspended.Checkpoint))
}

// With the restart policy disabled the iterative pattern runs as the plain
// pipeline executor, so a question suspends and resumes like a pipeline's.
func TestAgentQuestion_IterativeWithoutRestartPolicyDelegatesToPipeline(t *testing.T) {
	llm := &askingLLM{script: []askStep{askCall("which schema?"), {content: "done with sales"}}}
	orch := NewOrchestrator(Config{Logger: zaptest.NewLogger(t), Tracer: observability.NewNoOpTracer()})
	orch.RegisterAgent("asker", newParkingAgent(t, "asker", llm))
	pattern := &loomv1.WorkflowPattern{Pattern: &loomv1.WorkflowPattern_Iterative{Iterative: &loomv1.IterativeWorkflowPattern{
		Pipeline: &loomv1.PipelinePattern{
			InitialPrompt: "x",
			Stages:        []*loomv1.PipelineStage{{AgentId: "asker", PromptTemplate: "{{previous}}"}},
		},
		MaxIterations: 1,
	}}}
	_, err := orch.ExecutePattern(context.Background(), pattern)
	var suspended *WorkflowSuspended
	require.ErrorAs(t, err, &suspended)
	result, err := orch.ResumeWorkflow(context.Background(), pattern, suspended.Checkpoint, approve("sales"))
	require.NoError(t, err)
	require.Equal(t, "done with sales", result.MergedOutput)
}

// The iterative executor has no question suspension of its own: with its
// restart policy ENABLED a parked stage fails the run, as any stage error does.
func TestAgentQuestion_IterativeRestartLoopFailsOnPark(t *testing.T) {
	llm := &askingLLM{script: []askStep{askCall("which schema?")}}
	orch := NewOrchestrator(Config{Logger: zaptest.NewLogger(t), Tracer: observability.NewNoOpTracer()})
	orch.RegisterAgent("asker", newParkingAgent(t, "asker", llm))
	_, err := orch.ExecutePattern(context.Background(), &loomv1.WorkflowPattern{Pattern: &loomv1.WorkflowPattern_Iterative{Iterative: &loomv1.IterativeWorkflowPattern{
		Pipeline: &loomv1.PipelinePattern{
			InitialPrompt: "x",
			Stages:        []*loomv1.PipelineStage{{AgentId: "asker", PromptTemplate: "{{previous}}"}},
		},
		MaxIterations: 1,
		RestartPolicy: &loomv1.RestartPolicy{Enabled: true},
	}}})
	require.Error(t, err)
	var suspended *WorkflowSuspended
	require.NotErrorAs(t, err, &suspended)
}

func TestInjectRevisionFeedback_AnswerHeaderIsNotARevision(t *testing.T) {
	got := injectRevisionFeedback("do it", "use sales", agentAnswerSource)
	require.Contains(t, got, "ANSWER TO YOUR QUESTION")
	require.Contains(t, got, "use sales")
	require.NotContains(t, got, "sent back for revision")
}

// ---- task tracking ----

func newQuestionTrackedRig(t *testing.T) (*Orchestrator, *task.Manager, *askingLLM, *loomv1.WorkflowPattern) {
	t.Helper()
	orch, mgr := newGatedTrackedRig(t)
	llm := &askingLLM{script: []askStep{askCall("which schema?"), {content: "DDL using schema sales"}}}
	orch.RegisterAgent("designer", newParkingAgent(t, "designer", llm))
	return orch, mgr, llm, gatedPipelinePattern(nil) // designer asks; no hitl_gate anywhere
}

func TestTrackedAgentQuestion_BoardWaitsThenSettlesAfterTheAnswer(t *testing.T) {
	orch, mgr, _, pattern := newQuestionTrackedRig(t)
	suspended := suspendGated(t, orch, pattern)
	require.True(t, IsAgentQuestionCheckpoint(suspended.Checkpoint))

	stages, root := boardRows(t, mgr)
	require.Equal(t, loomv1.TaskStatus_TASK_STATUS_BLOCKED, root.Status, "the run waits on a person")
	require.Equal(t, awaitingAnswerNote, root.Notes)
	require.Equal(t, loomv1.TaskStatus_TASK_STATUS_DONE, stages["analyst"].Status, "work finished before the question stays done")
	require.Equal(t, loomv1.TaskStatus_TASK_STATUS_IN_PROGRESS, stages["designer"].Status)
	require.Equal(t, awaitingAnswerNote, stages["designer"].Notes, "the asking stage must not say it waits for a review")
	require.Equal(t, loomv1.TaskStatus_TASK_STATUS_OPEN, stages["executor"].Status)

	// Mid-resume the asking stage is not done: it has produced nothing yet.
	// (Settled below once the run finishes.)
	_, err := orch.ResumeWorkflow(context.Background(), pattern, suspended.Checkpoint, approve("use sales"))
	require.NoError(t, err)

	stages, root = boardRows(t, mgr)
	for agentID, tk := range stages {
		require.Equal(t, loomv1.TaskStatus_TASK_STATUS_DONE, tk.Status, "%s must be done once the run completes", agentID)
	}
	require.Contains(t, stages["designer"].Notes, "DDL using schema sales", "the stage keeps the output of its re-run")
	require.NotEqual(t, awaitingAnswerNote, stages["designer"].Notes)
	require.Equal(t, loomv1.TaskStatus_TASK_STATUS_DONE, root.Status)
	require.NotEqual(t, awaitingAnswerNote, root.Notes)
}

// Answering must not record the asking stage as approved/done before it has
// run again: its first (parked) attempt has no result, so a DONE here would be
// a fabricated approval. The re-run stage's own output arrives with the run.
func TestTrackedAgentQuestion_ResumeRecordsNoApprovalForTheAskingStage(t *testing.T) {
	orch, mgr, llm, pattern := newQuestionTrackedRig(t)
	suspended := suspendGated(t, orch, pattern)

	// Make the re-run park again so the board is read mid-way: nothing about
	// the asking stage may have been recorded DONE by the resume itself.
	llm.mu.Lock()
	llm.script = []askStep{askCall("which schema?"), askCall("and which database?")}
	llm.calls = 1
	llm.mu.Unlock()

	_, err := orch.ResumeWorkflow(context.Background(), pattern, suspended.Checkpoint, approve("use sales"))
	var again *WorkflowSuspended
	require.ErrorAs(t, err, &again, "the answered stage asked again")
	require.Equal(t, int32(1), again.Checkpoint.NextStageIndex)

	stages, root := boardRows(t, mgr)
	require.Equal(t, loomv1.TaskStatus_TASK_STATUS_IN_PROGRESS, stages["designer"].Status, "an answer is not an approval; the stage has produced nothing")
	require.Equal(t, loomv1.TaskStatus_TASK_STATUS_BLOCKED, root.Status)
	require.Equal(t, loomv1.TaskStatus_TASK_STATUS_DONE, stages["analyst"].Status)
	require.Equal(t, loomv1.TaskStatus_TASK_STATUS_OPEN, stages["executor"].Status)
}

// Guard test: even if a checkpoint's results carried one for the asking stage
// (a producer stamping task_index), answering must not record it as approved —
// the stage has not produced an output the person could have approved.
func TestTrackedAgentQuestion_ResumeIgnoresAResultForTheAskingStage(t *testing.T) {
	orch, mgr, llm, pattern := newQuestionTrackedRig(t)
	suspended := suspendGated(t, orch, pattern)

	llm.mu.Lock()
	llm.script = []askStep{askCall("again?")}
	llm.calls = 0
	llm.mu.Unlock()

	ckpt := proto.Clone(suspended.Checkpoint).(*loomv1.WorkflowCheckpoint)
	ckpt.AllResults = append(ckpt.AllResults, &loomv1.AgentResult{
		AgentId:  "designer",
		Output:   "stray",
		Metadata: map[string]string{"task_index": "1"},
	})
	_, err := orch.ResumeWorkflow(context.Background(), pattern, ckpt, approve("use sales"))
	var again *WorkflowSuspended
	require.ErrorAs(t, err, &again)

	stages, _ := boardRows(t, mgr)
	require.Equal(t, loomv1.TaskStatus_TASK_STATUS_IN_PROGRESS, stages["designer"].Status)
}

func TestTrackedAgentQuestion_RejectCancelsUnfinishedStages(t *testing.T) {
	orch, mgr, _, pattern := newQuestionTrackedRig(t)
	suspended := suspendGated(t, orch, pattern)

	_, err := orch.ResumeWorkflow(context.Background(), pattern, suspended.Checkpoint,
		&loomv1.GateDecision{Action: loomv1.GateAction_GATE_ACTION_REJECT, Feedback: "never mind"})
	var rejected *GateRejected
	require.ErrorAs(t, err, &rejected)
	require.Equal(t, "designer", rejected.StageAgentID)

	stages, root := boardRows(t, mgr)
	require.Equal(t, loomv1.TaskStatus_TASK_STATUS_DONE, stages["analyst"].Status)
	require.Equal(t, loomv1.TaskStatus_TASK_STATUS_CANCELLED, stages["designer"].Status)
	require.Equal(t, loomv1.TaskStatus_TASK_STATUS_CANCELLED, stages["executor"].Status)
	require.Equal(t, loomv1.TaskStatus_TASK_STATUS_CANCELLED, root.Status)
}

// An earlier stage run by the SAME agent as the asking stage still finishes
// DONE on the board: gatedResult matches by agent id and would drop it.
func TestTrackedAgentQuestion_EarlierStageOfTheSameAgentStaysDone(t *testing.T) {
	orch, mgr := newGatedTrackedRig(t)
	llm := &askingLLM{script: []askStep{{content: "first pass"}, askCall("which schema?"), askCall("and which database?")}}
	orch.RegisterAgent("designer", newParkingAgent(t, "designer", llm))
	pattern := &loomv1.WorkflowPattern{Pattern: &loomv1.WorkflowPattern_Pipeline{Pipeline: &loomv1.PipelinePattern{
		InitialPrompt: "x",
		Stages: []*loomv1.PipelineStage{
			{AgentId: "designer", PromptTemplate: "{{previous}}"},
			{AgentId: "designer", PromptTemplate: "{{previous}}"},
		},
	}}}
	_, err := orch.ExecutePattern(context.Background(), pattern)
	var suspended *WorkflowSuspended
	require.ErrorAs(t, err, &suspended)
	require.Equal(t, int32(1), suspended.Checkpoint.NextStageIndex)

	rowsByIndex := func() map[int]*task.Task {
		boards, err := mgr.ListBoards(context.Background())
		require.NoError(t, err)
		rows, _, err := mgr.ListTasks(context.Background(), task.ListTasksOpts{BoardID: boards[0].ID, Limit: 100})
		require.NoError(t, err)
		byIndex := map[int]*task.Task{}
		for _, tk := range rows {
			if isStageTask(tk) {
				byIndex[stageIndexOf(tk)] = tk
			}
		}
		return byIndex
	}
	byIndex := rowsByIndex()
	require.Equal(t, loomv1.TaskStatus_TASK_STATUS_DONE, byIndex[0].Status, "the stage that finished before the question is done")
	require.Equal(t, loomv1.TaskStatus_TASK_STATUS_IN_PROGRESS, byIndex[1].Status)

	// Answer it; the re-run asks again. The shared agent id must not make the
	// resume treat the earlier stage's result as "the approved one" and mark the
	// asking stage done (the first free row for that agent).
	_, err = orch.ResumeWorkflow(context.Background(), pattern, suspended.Checkpoint, approve("sales"))
	var again *WorkflowSuspended
	require.ErrorAs(t, err, &again)
	byIndex = rowsByIndex()
	require.Equal(t, loomv1.TaskStatus_TASK_STATUS_DONE, byIndex[0].Status)
	require.Equal(t, loomv1.TaskStatus_TASK_STATUS_IN_PROGRESS, byIndex[1].Status, "an answer is not an approval of the asking stage")
}

// The turn that parked returned no result, so its LLM calls were in no total.
// The checkpoint carries them (carried_usage), and the resumed run adds them:
// the run reports every call, the park included. The checkpoint also names the
// human request, so a host need not parse the question text.
func TestAgentQuestion_ParkedTurnIsInTheRunsCostAndNamesItsRequest(t *testing.T) {
	r := newQuestionRig(t, false)
	ckpt := r.suspend(t).Checkpoint

	gate := ckpt.GetPendingGate()
	require.NotEmpty(t, gate.GetParkedRequestId())
	require.Contains(t, gate.GetQuestion(), gate.GetParkedRequestId(), "the id is the one the park notice names")
	require.NotEmpty(t, gate.GetParkedSessionId())

	carried := ckpt.GetCarriedUsage()
	require.NotNil(t, carried, "the parked turn's usage rides in the checkpoint")
	require.Equal(t, int32(1), carried.GetLlmCalls(), "the asker made one call before it parked")
	require.InDelta(t, 0.001, carried.GetCostUsd(), 1e-9)

	result, err := r.orch.ResumeWorkflow(context.Background(), r.pattern, roundTrip(t, ckpt), approve("use the sales schema"))
	require.NoError(t, err)

	var resultCalls int32
	var resultCost float64
	for _, res := range result.GetAgentResults() {
		resultCalls += resultLLMCalls(res.GetCost())
		resultCost += res.GetCost().GetCostUsd()
	}
	require.Equal(t, resultCalls+1, result.GetCost().GetLlmCalls(), "the run counts the parked call too")
	require.InDelta(t, resultCost+0.001, result.GetCost().GetTotalCostUsd(), 1e-9)
}
