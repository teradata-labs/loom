// Copyright © 2026 Teradata Corporation - All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package orchestration

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"strings"
	"time"

	"github.com/xeipuuv/gojsonschema"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/agent"
	"github.com/teradata-labs/loom/pkg/decision"
	"github.com/teradata-labs/loom/pkg/decision/sites"
	"github.com/teradata-labs/loom/pkg/llm/catalog"
	"github.com/teradata-labs/loom/pkg/types"
	"go.uber.org/zap"
)

// PipelineExecutor executes a pipeline pattern.
type PipelineExecutor struct {
	orchestrator *Orchestrator
	pattern      *loomv1.PipelinePattern
	workflowID   string

	// fingerprintOverride replaces the executor's own pattern fingerprint in
	// checkpoints. Set by the iterative executor's plain-pipeline fallback so
	// suspension/resume verify against the host-visible iterative pattern.
	fingerprintOverride string

	// askSalt/askStageIndex give the stage re-run after an agent question its
	// own session id (see stageSessionID). Set only by resumeAgentQuestion.
	askSalt       string
	askStageIndex int

	// answeredSalts maps the index of every stage that ran on a person's
	// answer earlier in the run to the session salt it ran under (read from
	// its result's metadata, see answerSaltMetadataKey). A stage rewound to by
	// a later gate's REVISE re-runs under it: its unsalted session still ends
	// in the parked tool call.
	answeredSalts map[int]string

	// aux collects the LLM calls this executor makes itself (run_usage.go).
	aux auxUsage
}

// NewPipelineExecutor creates a new pipeline executor.
func NewPipelineExecutor(orchestrator *Orchestrator, pattern *loomv1.PipelinePattern, workflowID string) *PipelineExecutor {
	return &PipelineExecutor{
		orchestrator: orchestrator,
		pattern:      pattern,
		workflowID:   workflowID,
	}
}

// pipelineState is the inter-stage loop state of a pipeline run. It is built
// fresh by Execute and rehydrated from a WorkflowCheckpoint by Resume — HITL
// gates only fire at stage boundaries, so this fully describes a run.
type pipelineState struct {
	// Index of the stage to execute first.
	startIndex int

	// One result per executed stage pass, in execution order. A stage
	// attempt that a retry replaced is not here; its cost goes to the
	// executor's aux collector (run_usage.go), which a checkpoint carries as
	// carried_usage. A failed attempt whose retry parked on a question is
	// still kept here as attempt history, as it was before carried_usage.
	allResults []*loomv1.AgentResult

	// Full output per completed stage of the current pass, index-aligned.
	stageOutputs []string

	// Input for the next stage ({{previous}}).
	currentInput string

	// agent_id -> model name.
	modelsUsed map[string]string

	// Stages that continued with unvalidated output.
	validationWarnings []string

	// REVISE round-trips consumed per gated stage (agent_id -> count).
	gateRevisions map[string]int32

	// Feedback to thread into the next executed stage's prompt (consumed once).
	revisionFeedback string

	// Human-readable source of revisionFeedback for the prompt header.
	revisionSource string

	// Every answer a person has given the stage at askStageIndex, oldest
	// first (set only by resumeAgentQuestion). A checkpoint taken when that
	// stage asks again carries them (WorkflowCheckpoint.stage_answers), since
	// each answered re-run starts a fresh session.
	stageAnswers []string
}

// Metadata keys recorded on the result of a stage that ran on a person's
// answer: the session salt it ran under and every answer it had (a JSON array,
// oldest first). They ride all_results into every later checkpoint, gate
// checkpoints included, so a stage that a later REVISE rewinds to re-runs
// outside its parked session and still sees its answers. Per stage: each
// asking stage's answers are on its own result.
const (
	answerSaltMetadataKey    = "answer_session_salt"
	answerAnswersMetadataKey = "stage_answers"
)

// recordedAnswers returns the session salt and answers recorded on the latest
// result of stage idx that ran on an answer, or "" and nil.
func recordedAnswers(results []*loomv1.AgentResult, idx int) (string, []string) {
	for j := len(results) - 1; j >= 0; j-- {
		res := results[j]
		md := res.GetMetadata()
		if si, ok := resultStageIndex(res); !ok || si != idx || md[answerSaltMetadataKey] == "" {
			continue
		}
		var answers []string
		if err := json.Unmarshal([]byte(md[answerAnswersMetadataKey]), &answers); err != nil {
			answers = nil
		}
		return md[answerSaltMetadataKey], answers
	}
	return "", nil
}

// answersFor returns the session salt and the answers stage idx has had: the
// stage being re-run on an answer now, or one that ran on an answer earlier
// in the run (from results).
func (e *PipelineExecutor) answersFor(idx int, state *pipelineState, results []*loomv1.AgentResult) (string, []string) {
	if e.askSalt != "" && idx == e.askStageIndex {
		return e.askSalt, state.stageAnswers
	}
	return recordedAnswers(results, idx)
}

// pipelineFingerprint returns the fingerprint recorded in checkpoints taken
// by this executor.
func (e *PipelineExecutor) pipelineFingerprint() (string, error) {
	if e.fingerprintOverride != "" {
		return e.fingerprintOverride, nil
	}
	return pipelinePatternFingerprint(e.pattern)
}

// validateStagesAndAgents checks the pipeline is non-empty and every stage
// agent resolves.
func (e *PipelineExecutor) validateStagesAndAgents(ctx context.Context) error {
	if len(e.pattern.Stages) == 0 {
		return fmt.Errorf("pipeline has no stages")
	}
	for i, stage := range e.pattern.Stages {
		if _, err := e.orchestrator.GetAgent(ctx, stage.AgentId); err != nil {
			return fmt.Errorf("agent not found for stage %d: %s: %w", i, stage.AgentId, err)
		}
	}
	return nil
}

// Execute runs the pipeline and returns the result.
func (e *PipelineExecutor) Execute(ctx context.Context) (*loomv1.WorkflowResult, error) {
	startTime := time.Now()

	// Use the workflow ID provided at construction (stable or random)
	workflowID := e.workflowID

	// Start workflow-level span
	ctx, workflowSpan := e.orchestrator.tracer.StartSpan(ctx, "workflow.pipeline")
	defer e.orchestrator.tracer.EndSpan(workflowSpan)

	if workflowSpan != nil {
		workflowSpan.SetAttribute("workflow.type", "pipeline")
		workflowSpan.SetAttribute("workflow.id", workflowID)
		workflowSpan.SetAttribute("pipeline.initial_prompt", truncateForLog(e.pattern.InitialPrompt, 100))
		workflowSpan.SetAttribute("pipeline.stage_count", fmt.Sprintf("%d", len(e.pattern.Stages)))
		workflowSpan.SetAttribute("pipeline.pass_full_history", fmt.Sprintf("%t", e.pattern.PassFullHistory))
	}

	e.orchestrator.logger.Info("Starting pipeline execution",
		zap.Int("stages", len(e.pattern.Stages)))

	if err := e.validateStagesAndAgents(ctx); err != nil {
		return nil, err
	}

	state := &pipelineState{
		startIndex:    0,
		allResults:    make([]*loomv1.AgentResult, 0, len(e.pattern.Stages)),
		stageOutputs:  make([]string, 0, len(e.pattern.Stages)),
		currentInput:  e.pattern.InitialPrompt,
		modelsUsed:    make(map[string]string),
		gateRevisions: make(map[string]int32),
	}

	return e.executeFrom(ctx, startTime, workflowID, state)
}

// Resume continues a suspended pipeline from a WorkflowCheckpoint after a
// human gate decision. REJECT is handled by Orchestrator.ResumeWorkflow; this
// method applies APPROVE (continue at the next stage) and REVISE (jump back
// to the gate's revise target with feedback threaded into its prompt).
func (e *PipelineExecutor) Resume(ctx context.Context, ckpt *loomv1.WorkflowCheckpoint, decision *loomv1.GateDecision) (*loomv1.WorkflowResult, error) {
	startTime := time.Now()

	if err := e.checkResume(ctx, ckpt, decision); err != nil {
		return nil, err
	}
	// What the run used before it suspended and no checkpointed result
	// carries: the executor's own calls and a parked turn's (run_usage.go).
	e.aux.seed(ckpt.GetCarriedUsage())

	workflowID := ckpt.WorkflowId
	if workflowID == "" {
		workflowID = e.workflowID
	}

	ctx, workflowSpan := e.orchestrator.tracer.StartSpan(ctx, "workflow.pipeline.resume")
	defer e.orchestrator.tracer.EndSpan(workflowSpan)
	if workflowSpan != nil {
		workflowSpan.SetAttribute("workflow.type", "pipeline")
		workflowSpan.SetAttribute("workflow.id", workflowID)
		workflowSpan.SetAttribute("resume.decision", decision.Action.String())
		workflowSpan.SetAttribute("resume.next_stage_index", fmt.Sprintf("%d", ckpt.NextStageIndex))
	}

	// A question checkpoint points BACK at the asking stage (checkResume
	// checked it as one), so it does not take the gate path below.
	if IsAgentQuestionCheckpoint(ckpt) {
		return e.resumeAgentQuestion(ctx, startTime, workflowID, ckpt, decision)
	}

	gatedIndex := int(ckpt.NextStageIndex) - 1
	state := &pipelineState{
		allResults:         ckpt.AllResults,
		stageOutputs:       make([]string, 0, len(e.pattern.Stages)),
		modelsUsed:         maps.Clone(ckpt.ModelsUsed),
		validationWarnings: ckpt.ValidationWarnings,
		gateRevisions:      maps.Clone(ckpt.GateRevisionCounts),
	}
	if state.modelsUsed == nil {
		state.modelsUsed = make(map[string]string)
	}
	if state.gateRevisions == nil {
		state.gateRevisions = make(map[string]int32)
	}
	for _, snap := range ckpt.StageSnapshots {
		state.stageOutputs = append(state.stageOutputs, snap.FullOutput)
	}

	switch decision.Action {
	case loomv1.GateAction_GATE_ACTION_APPROVE:
		state.startIndex = gatedIndex + 1
		state.currentInput = e.deriveInputFromOutput(gatedIndex+1, state.stageOutputs[gatedIndex])

	case loomv1.GateAction_GATE_ACTION_REVISE:
		// checkResume proved the gate, the feedback, the target and the
		// revision budget.
		gate := e.pattern.Stages[gatedIndex].HitlGate
		target, err := resolveReviseTarget(e.pattern.Stages, gatedIndex, gate)
		if err != nil {
			return nil, fmt.Errorf("resume: %w", err)
		}
		state.gateRevisions[e.pattern.Stages[gatedIndex].AgentId]++
		state.startIndex = target
		state.stageOutputs = state.stageOutputs[:target]
		if target == 0 {
			state.currentInput = e.pattern.InitialPrompt
		} else {
			state.currentInput = e.deriveInputFromOutput(target, state.stageOutputs[target-1])
		}
		state.revisionFeedback = decision.Feedback
		state.revisionSource = "human reviewer"

	default:
		return nil, fmt.Errorf("resume: unsupported gate decision %s", decision.Action)
	}

	// Restore agent-written SharedMemory and re-seed stage-N-output keys so
	// shared_memory_read and truncation notices keep working after resume.
	restoreWorkflowMemory(ctx, e.orchestrator, ckpt)

	e.orchestrator.logger.Info("Resuming pipeline execution",
		zap.String("workflow_id", workflowID),
		zap.String("decision", decision.Action.String()),
		zap.Int("start_stage", state.startIndex+1))

	return e.executeFrom(ctx, startTime, workflowID, state)
}

// resumeAgentQuestion continues a pipeline suspended on an agent's question
// (see AgentQuestionRequestType). APPROVE re-runs the asking stage with the
// person's answer (decision.Feedback) threaded into its prompt; the stage has
// no hitl_gate and no gate revision is consumed. REVISE is meaningless for a
// question (checkQuestionDecision refuses it), and REJECT never gets here
// (Orchestrator.ResumeWorkflow ends it).
func (e *PipelineExecutor) resumeAgentQuestion(ctx context.Context, startTime time.Time, workflowID string, ckpt *loomv1.WorkflowCheckpoint, decision *loomv1.GateDecision) (*loomv1.WorkflowResult, error) {
	// checkResume proved the checkpoint, the asking stage and the answer.
	idx := int(ckpt.NextStageIndex)

	// Unique per suspension, so asking again after this answer and being
	// answered again never reuses the session that is parked.
	stamp := ckpt.CreatedAtMs
	if stamp == 0 {
		stamp = time.Now().UnixMilli()
	}
	e.askStageIndex = idx
	e.askSalt = fmt.Sprintf("-answer%d", stamp)

	// The re-run starts a fresh session, so it sees only what its prompt
	// carries: every answer the stage has had, not just this one.
	answers := append(append([]string(nil), ckpt.GetStageAnswers()...), decision.Feedback)

	state := &pipelineState{
		allResults:         ckpt.AllResults,
		stageOutputs:       make([]string, 0, len(e.pattern.Stages)),
		modelsUsed:         maps.Clone(ckpt.ModelsUsed),
		validationWarnings: ckpt.ValidationWarnings,
		gateRevisions:      maps.Clone(ckpt.GateRevisionCounts),
		startIndex:         idx,
		revisionFeedback:   formatStageAnswers(answers),
		revisionSource:     agentAnswerSource,
		stageAnswers:       answers,
	}
	if state.modelsUsed == nil {
		state.modelsUsed = make(map[string]string)
	}
	if state.gateRevisions == nil {
		state.gateRevisions = make(map[string]int32)
	}
	for _, snap := range ckpt.StageSnapshots {
		state.stageOutputs = append(state.stageOutputs, snap.FullOutput)
	}
	if idx == 0 {
		state.currentInput = e.pattern.InitialPrompt
	} else {
		state.currentInput = e.deriveInputFromOutput(idx, state.stageOutputs[idx-1])
	}

	restoreWorkflowMemory(ctx, e.orchestrator, ckpt)

	e.orchestrator.logger.Info("Resuming pipeline on an agent's answer",
		zap.String("workflow_id", workflowID),
		zap.Int("start_stage", idx+1))

	return e.executeFrom(ctx, startTime, workflowID, state)
}

// checkResume runs every check Resume makes before a stage executes, and
// changes nothing (Orchestrator.validateResume calls it ahead of any board
// write): the definition is the one the checkpoint was taken against, its
// agents are registered, the checkpoint is well formed, a revision has
// feedback, a target and budget left, and an agent's question gets an answer.
func (e *PipelineExecutor) checkResume(ctx context.Context, ckpt *loomv1.WorkflowCheckpoint, decision *loomv1.GateDecision) error {
	fp, err := e.pipelineFingerprint()
	if err != nil {
		return fmt.Errorf("resume: failed to fingerprint pipeline: %w", err)
	}
	if fp != ckpt.ConfigFingerprint {
		return fmt.Errorf("resume: workflow definition changed since suspension (fingerprint %s != checkpoint %s) — re-run the workflow instead", fp, ckpt.ConfigFingerprint)
	}
	if err := e.validateStagesAndAgents(ctx); err != nil {
		return err
	}
	if IsAgentQuestionCheckpoint(ckpt) {
		return checkQuestionDecision(e.pattern.Stages, ckpt, decision)
	}
	return checkGateDecision(e.pattern.Stages, ckpt, decision)
}

// checkQuestionDecision checks a checkpoint taken on an agent's question (see
// AgentQuestionRequestType) and the answer to it. The checkpoint points back at
// the asking stage, with only the stages before it completed; the decision must
// approve with a non-blank answer. REVISE is refused: the stage has no gate and
// no output to send back.
func checkQuestionDecision(stages []*loomv1.PipelineStage, ckpt *loomv1.WorkflowCheckpoint, decision *loomv1.GateDecision) error {
	idx := int(ckpt.NextStageIndex)
	if idx < 0 || idx >= len(stages) || len(ckpt.StageSnapshots) != idx {
		return fmt.Errorf("resume: corrupt question checkpoint (next_stage_index=%d, snapshots=%d, stages=%d)",
			ckpt.NextStageIndex, len(ckpt.StageSnapshots), len(stages))
	}
	if asking := ckpt.GetPendingGate().GetStageAgentId(); asking != stages[idx].AgentId {
		return fmt.Errorf("resume: corrupt question checkpoint (asking stage %q is not stage %d, %q)",
			asking, idx+1, stages[idx].AgentId)
	}
	switch decision.GetAction() {
	case loomv1.GateAction_GATE_ACTION_APPROVE:
	case loomv1.GateAction_GATE_ACTION_REVISE:
		return fmt.Errorf("resume: a question from stage %s can only be answered (approve with the answer) or rejected, not revised", stages[idx].AgentId)
	default:
		return fmt.Errorf("resume: unsupported decision %s for a question", decision.GetAction())
	}
	if strings.TrimSpace(decision.GetFeedback()) == "" {
		return fmt.Errorf("resume: an answer is required to continue stage %s", stages[idx].AgentId)
	}
	return nil
}

// checkGateDecision checks a checkpoint's gate position against the stages and
// a decision against that gate. Shared by the pipeline and iterative resumes.
func checkGateDecision(stages []*loomv1.PipelineStage, ckpt *loomv1.WorkflowCheckpoint, decision *loomv1.GateDecision) error {
	gatedIndex := int(ckpt.NextStageIndex) - 1
	if gatedIndex < 0 || gatedIndex >= len(stages) || len(ckpt.StageSnapshots) != gatedIndex+1 {
		return fmt.Errorf("resume: corrupt checkpoint (next_stage_index=%d, snapshots=%d, stages=%d)",
			ckpt.NextStageIndex, len(ckpt.StageSnapshots), len(stages))
	}

	switch decision.GetAction() {
	case loomv1.GateAction_GATE_ACTION_APPROVE:
		return nil
	case loomv1.GateAction_GATE_ACTION_REVISE:
		gate := stages[gatedIndex].HitlGate
		if gate == nil {
			return fmt.Errorf("resume: checkpointed gate stage %s has no hitl_gate", stages[gatedIndex].AgentId)
		}
		if strings.TrimSpace(decision.Feedback) == "" {
			return fmt.Errorf("resume: REVISE decision requires feedback")
		}
		if _, err := resolveReviseTarget(stages, gatedIndex, gate); err != nil {
			return fmt.Errorf("resume: %w", err)
		}
		gatedAgentID := stages[gatedIndex].AgentId
		if ckpt.GetGateRevisionCounts()[gatedAgentID]+1 > maxGateRevisions(gate) {
			return fmt.Errorf("resume: gate on stage %s exceeded max_revisions (%d)", gatedAgentID, maxGateRevisions(gate))
		}
		return nil
	default:
		return fmt.Errorf("resume: unsupported gate decision %s", decision.GetAction())
	}
}

// deriveInputFromOutput computes the {{previous}} input the next stage would
// have received after the given stage completed (truncated with a SharedMemory
// pointer when a store is available, full text otherwise).
func (e *PipelineExecutor) deriveInputFromOutput(stageNum int, fullOutput string) string {
	if e.orchestrator.sharedMemory == nil {
		return fullOutput
	}
	out, _ := truncateStageOutput(fullOutput, MaxStageOutputBytes, fmt.Sprintf("stage-%d-output", stageNum))
	return out
}

// buildCheckpoint captures the durable suspension state at the gate on stage
// gatedIndex (whose output is the last entry of state.stageOutputs).
func (e *PipelineExecutor) buildCheckpoint(ctx context.Context, workflowID string, state *pipelineState, gatedIndex int, gateReq *loomv1.HITLGateRequest) (*loomv1.WorkflowCheckpoint, error) {
	fp, err := e.pipelineFingerprint()
	if err != nil {
		return nil, fmt.Errorf("failed to fingerprint pipeline for checkpoint: %w", err)
	}
	snaps := make([]*loomv1.CheckpointStageSnapshot, 0, len(state.stageOutputs))
	for idx, out := range state.stageOutputs {
		snaps = append(snaps, &loomv1.CheckpointStageSnapshot{
			AgentId:    e.pattern.Stages[idx].AgentId,
			FullOutput: out,
		})
	}
	return &loomv1.WorkflowCheckpoint{
		CheckpointVersion:  CheckpointVersion,
		ConfigFingerprint:  fp,
		WorkflowId:         workflowID,
		PatternType:        "pipeline",
		NextStageIndex:     int32(gatedIndex + 1), // #nosec G115 -- stage counts are tiny
		StageSnapshots:     snaps,
		AllResults:         state.allResults,
		ModelsUsed:         maps.Clone(state.modelsUsed),
		ValidationWarnings: state.validationWarnings,
		GateRevisionCounts: maps.Clone(state.gateRevisions),
		PendingGate:        gateReq,
		CarriedUsage:       e.aux.snapshot(),
		SharedMemory:       snapshotWorkflowMemory(ctx, e.orchestrator),
		CreatedAtMs:        time.Now().UnixMilli(),
	}, nil
}

// suspendOnAgentQuestion turns a parked stage turn into a durable suspension.
// The checkpoint points back at stage index i (NextStageIndex = i) with only
// the stages completed before it, so Resume re-runs the asking stage: the turn
// never finished, so there is no output of its own to keep. The slices are the
// executor's loop-local ones: stageOutputs must hold exactly the i stages that
// completed before the asking stage; allResults is attempt history.
func (e *PipelineExecutor) suspendOnAgentQuestion(
	ctx context.Context,
	workflowID string,
	state *pipelineState,
	i int,
	allResults []*loomv1.AgentResult,
	stageOutputs []string,
	modelsUsed map[string]string,
	validationWarnings []string,
	parkErr error,
) error {
	stage := e.pattern.Stages[i]
	if len(stageOutputs) != i {
		return fmt.Errorf("stage %d parked but %d earlier stage outputs are recorded; cannot checkpoint: %w", i+1, len(stageOutputs), parkErr)
	}
	state.allResults = allResults
	state.stageOutputs = stageOutputs
	state.modelsUsed = modelsUsed
	state.validationWarnings = validationWarnings

	gateReq := &loomv1.HITLGateRequest{
		WorkflowId:   workflowID,
		StageAgentId: stage.AgentId,
		StageNumber:  int32(i + 1), // #nosec G115 -- stage counts are tiny
		Question:     parkErr.Error(),
		RequestType:  AgentQuestionRequestType,
	}
	// The parked turn returned no result, so its calls are counted here and
	// carried in the checkpoint; the host reads the request by id, not text.
	var parked *agent.TurnParkedError
	if errors.As(parkErr, &parked) {
		e.aux.addParked(parked)
		gateReq.ParkedRequestId = parked.RequestID
		gateReq.ParkedSessionId = parked.SessionID
	}
	// buildCheckpoint points at gatedIndex+1. The asking stage has no output,
	// so name the stage before it: the checkpoint then points back at i.
	ckpt, err := e.buildCheckpoint(ctx, workflowID, state, i-1, gateReq)
	if err != nil {
		return err
	}
	// The stage asking again after an answer (now, or in an earlier pass a
	// later gate rewound) keeps the answers it already has; the next resume
	// adds its own to them.
	if _, answers := e.answersFor(i, state, allResults); len(answers) > 0 {
		ckpt.StageAnswers = append([]string(nil), answers...)
	}
	e.orchestrator.logger.Info("Pipeline suspended on an agent question",
		zap.String("workflow_id", workflowID),
		zap.String("stage", stage.AgentId),
		zap.Int("stage_num", i+1))
	e.orchestrator.emitProgress(WorkflowProgressEvent{
		PatternType:    "pipeline",
		Message:        fmt.Sprintf("Stage %d of %d is waiting for an answer", i+1, len(e.pattern.Stages)),
		Progress:       int32(float64(i) / float64(len(e.pattern.Stages)) * 100), // #nosec G115
		CurrentAgentID: stage.AgentId,
		PartialResults: allResults,
		HITLRequest:    gateReq,
	})
	return &WorkflowSuspended{Checkpoint: ckpt}
}

// executeFrom runs pipeline stages starting at state.startIndex until
// completion, suspension (HITL gate), rejection, or failure.
func (e *PipelineExecutor) executeFrom(ctx context.Context, startTime time.Time, workflowID string, state *pipelineState) (*loomv1.WorkflowResult, error) {
	allResults := state.allResults
	stageOutputs := state.stageOutputs
	currentInput := state.currentInput
	modelsUsed := state.modelsUsed
	validationWarnings := state.validationWarnings

	// Stages that ran on an answer in an earlier pass keep their session salt.
	e.answeredSalts = make(map[int]string)
	for idx := range e.pattern.Stages {
		if salt, _ := recordedAnswers(allResults, idx); salt != "" {
			e.answeredSalts[idx] = salt
		}
	}

	for i := state.startIndex; i < len(e.pattern.Stages); {
		stage := e.pattern.Stages[i]
		stageNum := i + 1

		// Start stage-level span
		ctx, stageSpan := e.orchestrator.tracer.StartSpan(ctx, fmt.Sprintf("pipeline.stage.%d", stageNum))
		if stageSpan != nil {
			stageSpan.SetAttribute("stage.number", fmt.Sprintf("%d", stageNum))
			stageSpan.SetAttribute("stage.agent_id", stage.AgentId)
		}

		e.orchestrator.logger.Info("Executing pipeline stage",
			zap.Int("stage", stageNum),
			zap.Int("total_stages", len(e.pattern.Stages)),
			zap.String("agent_id", stage.AgentId))

		// Build prompt for this stage. Revision feedback (from a HITL gate
		// REVISE decision) is threaded into the first stage executed after
		// the jump, then consumed; the call also blanks stray placeholders.
		// The feedback is kept for this stage's output-validation retry,
		// which builds its prompt afresh: a person's answer that the failed
		// output never repeated would otherwise be lost to the retry.
		// A stage that ran on a person's answer and is reached again (a later
		// gate's REVISE rewound to it, or to a stage before it) gets its
		// answers again: its re-run starts from its prompt alone.
		stageFeedback, stageFeedbackSource := state.revisionFeedback, state.revisionSource
		_, stageAnswers := e.answersFor(i, state, allResults)
		addFeedback := func(p string) string {
			p = injectRevisionFeedback(p, stageFeedback, stageFeedbackSource)
			if len(stageAnswers) > 0 && (stageFeedback == "" || stageFeedbackSource != agentAnswerSource) {
				p = injectRevisionFeedback(p, formatStageAnswers(stageAnswers), agentAnswerSource)
			}
			return p
		}
		prompt := addFeedback(e.buildStagePrompt(stage, currentInput, stageOutputs))
		state.revisionFeedback = ""

		// Execute stage with agent span. Capability leveling is opt-in per
		// stage: with no leveling policy (or one that is disabled) this is the
		// unchanged path, and the stage's OutputPolicy stays unenforced exactly
		// as it was before leveling existed.
		var (
			result         *loomv1.AgentResult
			model          string
			err            error
			levelingReport *LevelingReport
		)
		if stage.GetLevelingPolicy().GetEnabled() {
			result, model, levelingReport, err = e.executeStageWithLeveling(ctx, workflowID, stage, prompt, stageNum)
		} else {
			result, model, err = e.executeStageWithSpan(ctx, workflowID, stage, prompt, stageNum)
		}

		e.orchestrator.tracer.EndSpan(stageSpan)

		if err != nil {
			// An agent that asked a person a question ends its turn parked.
			// That is a pause, not a failure: suspend with a checkpoint that
			// points back at this stage so the answer re-runs it.
			var parked *agent.TurnParkedError
			if errors.As(err, &parked) {
				return nil, e.suspendOnAgentQuestion(ctx, workflowID, state, i, allResults, stageOutputs, modelsUsed, validationWarnings, err)
			}
			return nil, fmt.Errorf("stage %d failed: %w", stageNum, err)
		}

		// Track model used
		if model != "" {
			modelsUsed[stage.AgentId] = model
		}

		allResults = append(allResults, result)
		stageOutputs = append(stageOutputs, result.Output)

		// Emit progress with the completed stage's full result so polling
		// clients can display agent outputs incrementally.
		totalStages := int32(len(e.pattern.Stages)) // #nosec G115
		stagePct := int32(float64(stageNum) / float64(totalStages) * 100)
		nextAgentID := ""
		if stageNum < len(e.pattern.Stages) {
			nextAgentID = e.pattern.Stages[stageNum].AgentId
		}
		e.orchestrator.emitProgress(WorkflowProgressEvent{
			PatternType:    "pipeline",
			Message:        fmt.Sprintf("Stage %d of %d completed", stageNum, totalStages),
			Progress:       stagePct,
			CurrentAgentID: nextAgentID,
			PartialResults: allResults,
		})

		if levelingReport != nil {
			// Leveling already validated (and, where configured, retried and
			// escalated) against this stage's contract. Running the legacy block
			// too would validate the same output a second time.
			validationWarnings = append(validationWarnings, levelingStageWarnings(stage, stageNum, levelingReport)...)
		} else {
			// Validate output — schema first (cheap), then LLM validation (expensive)
			var validationFailure string

			if stage.OutputSchema != "" {
				extractedJSON, schemaErr := e.validateStageOutputSchema(result.Output, stage.OutputSchema)
				if schemaErr != nil {
					validationFailure = fmt.Sprintf("JSON Schema validation failed: %s", schemaErr.Error())
				} else if extractedJSON != result.Output {
					// Normalize output: replace prose+JSON with just the extracted JSON
					// so downstream stages receive clean structured data.
					result.Output = extractedJSON
					allResults[len(allResults)-1].Output = extractedJSON
					stageOutputs[len(stageOutputs)-1] = extractedJSON
				}
			}

			if validationFailure == "" && stage.ValidationPrompt != "" {
				valid, valErr := e.validateStageOutput(ctx, workflowID, stage, result.Output, stageNum)
				if valErr != nil {
					e.orchestrator.logger.Warn("Stage validation error",
						zap.Int("stage", stageNum),
						zap.Error(valErr))
				} else if !valid {
					validationFailure = fmt.Sprintf("LLM validation failed against criteria: %s", stage.ValidationPrompt)
				}
			}

			if validationFailure != "" {
				if stage.RetryPolicy != nil && stage.RetryPolicy.MaxRetries > 0 {
					// Pass prior stage outputs (excluding current failed output) to avoid
					// leaking the failed output into {{history}} in the retry prompt.
					priorOutputs := stageOutputs[:len(stageOutputs)-1]
					retryResult, retryModel, retryErr := e.retryStage(ctx, workflowID, stage, currentInput, priorOutputs, stageNum, result.Output, validationFailure, addFeedback)
					if retryErr != nil {
						// The retry attempt parked on a question: the stage
						// asks again, so it re-runs from scratch on the answer.
						// The failed first attempt is not a completed stage
						// (its output is dropped), but it stays in all_results
						// as attempt history, as a revised stage's superseded
						// attempt does: the run is about to suspend, and the
						// aux collector a replaced attempt's cost goes to is
						// not checkpointed, so this is the only way the run's
						// cost still counts it.
						return nil, e.suspendOnAgentQuestion(ctx, workflowID, state, i, allResults, stageOutputs[:len(stageOutputs)-1], modelsUsed, validationWarnings, retryErr)
					}
					if retryResult != nil {
						// The retry replaces the failed attempt's result; keep
						// the replaced attempt's calls in the run's cost.
						e.aux.addResultCost(result.Cost)
						result = retryResult
						allResults[len(allResults)-1] = result
						stageOutputs[len(stageOutputs)-1] = result.Output
						if retryModel != "" {
							modelsUsed[stage.AgentId] = retryModel
						}
					} else {
						// Graceful degradation: retries exhausted, continue with unvalidated output
						validationWarnings = append(validationWarnings,
							fmt.Sprintf("stage %d (%s): %s", stageNum, stage.AgentId, validationFailure))
					}
				} else {
					return nil, fmt.Errorf("stage %d output validation failed: %s", stageNum, validationFailure)
				}
			}
		}

		// Record the answers this stage ran on (see answerSaltMetadataKey).
		if salt, answers := e.answersFor(i, state, allResults); salt != "" && len(answers) > 0 {
			if encoded, err := json.Marshal(answers); err == nil {
				if result.Metadata == nil {
					result.Metadata = make(map[string]string, 2)
				}
				result.Metadata[answerSaltMetadataKey] = salt
				result.Metadata[answerAnswersMetadataKey] = string(encoded)
				e.answeredSalts[i] = salt
			}
		}

		// HITL gate: evaluated after the stage's output passes validation and
		// before the next stage starts. Default (no handler) is durable
		// suspension via WorkflowSuspended; an inline handler may decide
		// approve/revise/reject in-process.
		if stage.HitlGate != nil {
			// Sync loop-local slices back into state so the checkpoint (and
			// revise bookkeeping) sees the current pass, not stale slices.
			state.allResults = allResults
			state.stageOutputs = stageOutputs
			state.modelsUsed = modelsUsed
			state.validationWarnings = validationWarnings

			gateReq := buildGateRequest(workflowID, stage, stageNum, result.Output)
			e.orchestrator.emitProgress(WorkflowProgressEvent{
				PatternType:    "pipeline",
				Message:        fmt.Sprintf("Stage %d of %d awaiting human review", stageNum, len(e.pattern.Stages)),
				Progress:       int32(float64(stageNum) / float64(len(e.pattern.Stages)) * 100), // #nosec G115
				CurrentAgentID: stage.AgentId,
				PartialResults: allResults,
				HITLRequest:    gateReq,
			})

			decision, gateErr := evaluateHITLGate(ctx, e.orchestrator, stage.HitlGate, gateReq)
			if gateErr != nil {
				return nil, gateErr
			}
			if decision == nil {
				ckpt, ckptErr := e.buildCheckpoint(ctx, workflowID, state, i, gateReq)
				if ckptErr != nil {
					return nil, ckptErr
				}
				e.orchestrator.logger.Info("Pipeline suspended at HITL gate",
					zap.String("workflow_id", workflowID),
					zap.String("stage", stage.AgentId),
					zap.Int("stage_num", stageNum))
				return nil, &WorkflowSuspended{Checkpoint: ckpt}
			}

			switch decision.Action {
			case loomv1.GateAction_GATE_ACTION_APPROVE:
				// Fall through to advance normally.

			case loomv1.GateAction_GATE_ACTION_REJECT:
				return nil, &GateRejected{StageAgentID: stage.AgentId, Feedback: decision.Feedback}

			case loomv1.GateAction_GATE_ACTION_REVISE:
				target, terr := resolveReviseTarget(e.pattern.Stages, i, stage.HitlGate)
				if terr != nil {
					return nil, terr
				}
				state.gateRevisions[stage.AgentId]++
				if state.gateRevisions[stage.AgentId] > maxGateRevisions(stage.HitlGate) {
					return nil, fmt.Errorf("gate on stage %s exceeded max_revisions (%d)", stage.AgentId, maxGateRevisions(stage.HitlGate))
				}
				stageOutputs = stageOutputs[:target]
				if target == 0 {
					currentInput = e.pattern.InitialPrompt
				} else {
					currentInput = e.deriveInputFromOutput(target, stageOutputs[target-1])
				}
				state.revisionFeedback = decision.Feedback
				state.revisionSource = "human reviewer"
				e.orchestrator.logger.Info("Gate revision: restarting stage",
					zap.String("gated_stage", stage.AgentId),
					zap.Int("target_stage", target+1),
					zap.Int32("revision", state.gateRevisions[stage.AgentId]))
				i = target
				continue

			default:
				return nil, fmt.Errorf("gate on stage %s received unsupported decision %s", stage.AgentId, decision.Action)
			}
		}

		// Update input for next stage. Hybrid context passing: stash the FULL stage
		// output in SharedMemory (key stage-N-output) so a later stage can fetch it
		// by reference, and pass the next stage a truncated summary when the output
		// is large (> MaxStageOutputBytes). Small outputs pass through inline,
		// unchanged. stageOutputs keeps the full text (final output + {{history}}).
		// When SharedMemory is unavailable, fall back to full inline (original
		// behavior) so no existing deployment regresses.
		if e.orchestrator.sharedMemory != nil {
			stageMemoryKey := fmt.Sprintf("stage-%d-output", stageNum)
			if err := e.storeStageOutputInMemory(ctx, stageMemoryKey, stage.AgentId, result.Output); err != nil {
				e.orchestrator.logger.Warn("failed to stash stage output in SharedMemory; passing full output inline",
					zap.Int("stage", stageNum), zap.Error(err))
				currentInput = result.Output
			} else {
				currentInput, _ = truncateStageOutput(result.Output, MaxStageOutputBytes, stageMemoryKey)
			}
		} else {
			currentInput = result.Output
		}

		i++
	}

	// The final output is the last stage's output
	if len(stageOutputs) == 0 {
		return nil, fmt.Errorf("pipeline produced no stage outputs")
	}
	finalOutput := stageOutputs[len(stageOutputs)-1]

	// Calculate total cost (calculateCost adds the executor's own calls).
	cost := e.calculateCost(allResults)

	duration := time.Since(startTime)
	e.orchestrator.logger.Info("Pipeline completed",
		zap.Duration("duration", duration),
		zap.Float64("total_cost_usd", cost.TotalCostUsd))

	metadata := map[string]string{
		"stage_count":       fmt.Sprintf("%d", len(e.pattern.Stages)),
		"pass_full_history": fmt.Sprintf("%t", e.pattern.PassFullHistory),
	}
	if len(validationWarnings) > 0 {
		metadata["validation_warnings"] = strings.Join(validationWarnings, "; ")
	}

	return &loomv1.WorkflowResult{
		PatternType:  "pipeline",
		AgentResults: allResults,
		MergedOutput: finalOutput,
		Metadata:     metadata,
		DurationMs:   duration.Milliseconds(),
		Cost:         cost,
		ModelsUsed:   modelsUsed,
	}, nil
}

// buildStagePrompt constructs the prompt for a pipeline stage.
func (e *PipelineExecutor) buildStagePrompt(stage *loomv1.PipelineStage, previousOutput string, allOutputs []string) string {
	prompt := e.buildStagePromptWithContext(stage, previousOutput, allOutputs, nil)
	// When prior stages' full outputs are stashed in SharedMemory, tell the agent
	// how to fetch them by key so it can recover full upstream context even when
	// {{previous}} was truncated. Only the plain pipeline path adds this header;
	// the iterative executor adds its own (it calls buildStagePromptWithContext
	// directly, bypassing this wrapper).
	if e.orchestrator.sharedMemory != nil && len(allOutputs) > 0 {
		return e.buildSharedMemoryContextHeader(len(allOutputs)) + prompt
	}
	return prompt
}

// storeStageOutputInMemory stashes a stage's full output in the WORKFLOW
// SharedMemory namespace under the given key, for on-demand retrieval by later
// stages via shared_memory_read.
func (e *PipelineExecutor) storeStageOutputInMemory(ctx context.Context, key, agentID, output string) error {
	if e.orchestrator.sharedMemory == nil {
		return fmt.Errorf("SharedMemory not available")
	}
	_, err := e.orchestrator.sharedMemory.Put(ctx, &loomv1.PutSharedMemoryRequest{
		Namespace: loomv1.SharedMemoryNamespace_SHARED_MEMORY_NAMESPACE_WORKFLOW,
		Key:       key,
		Value:     []byte(output),
		AgentId:   agentID,
		Metadata: map[string]string{
			"type":      "stage_output",
			"agent_id":  agentID,
			"full_size": fmt.Sprintf("%d", len(output)),
		},
	})
	return err
}

// buildSharedMemoryContextHeader lists the SharedMemory keys holding prior
// stages' full outputs, with the call to fetch them.
func (e *PipelineExecutor) buildSharedMemoryContextHeader(stageCount int) string {
	var b strings.Builder
	b.WriteString("## AVAILABLE CONTEXT (SharedMemory)\n")
	b.WriteString("Full outputs from previous stages are stored in SharedMemory.\n")
	b.WriteString("Use `shared_memory_read(namespace=\"workflow\", key=\"stage-N-output\")` to fetch any stage's complete output (use this if a stage's input below looks truncated).\n\n")
	b.WriteString("Available keys:\n")
	for i := 1; i <= stageCount; i++ {
		b.WriteString(fmt.Sprintf("- `stage-%d-output`\n", i))
	}
	b.WriteString("\n---\n\n")
	return b.String()
}

// buildStagePromptWithContext constructs the prompt with optional structured context.
func (e *PipelineExecutor) buildStagePromptWithContext(stage *loomv1.PipelineStage, previousOutput string, allOutputs []string, structuredCtx *StructuredContext) string {
	prompt := stage.PromptTemplate

	// Replace {{previous}} placeholder with the previous stage's output
	if strings.Contains(prompt, "{{previous}}") {
		prompt = strings.ReplaceAll(prompt, "{{previous}}", previousOutput)
	}

	// Replace {{history}} placeholder with all previous outputs
	if strings.Contains(prompt, "{{history}}") {
		history := e.buildHistoryString(allOutputs)
		prompt = strings.ReplaceAll(prompt, "{{history}}", history)
	}

	// Replace {{structured_context}} placeholder with JSON context
	if strings.Contains(prompt, "{{structured_context}}") {
		if structuredCtx != nil {
			contextJSON, err := structuredCtx.ToJSON()
			if err != nil {
				// Log error but continue with empty context
				contextJSON = "{}"
			}
			prompt = strings.ReplaceAll(prompt, "{{structured_context}}", contextJSON)
		} else {
			// No structured context available
			prompt = strings.ReplaceAll(prompt, "{{structured_context}}", "{}")
		}
	}

	// If pass_full_history is enabled and no placeholders, append history
	if e.pattern.PassFullHistory && len(allOutputs) > 0 {
		if !strings.Contains(stage.PromptTemplate, "{{previous}}") && !strings.Contains(stage.PromptTemplate, "{{history}}") {
			history := e.buildHistoryString(allOutputs)
			prompt = fmt.Sprintf("%s\n\nPrevious stages:\n%s", prompt, history)
		}
	}

	// If prompt template is empty, use the previous output (or initial prompt) directly
	if prompt == "" {
		prompt = previousOutput
	}

	return prompt
}

// buildHistoryString creates a formatted string of all previous outputs.
func (e *PipelineExecutor) buildHistoryString(outputs []string) string {
	if len(outputs) == 0 {
		return ""
	}

	var builder strings.Builder
	for i, output := range outputs {
		builder.WriteString(fmt.Sprintf("Stage %d output:\n%s\n\n", i+1, output))
	}
	return builder.String()
}

// executeStageWithSpan runs a single pipeline stage with agent-level tracing.
func (e *PipelineExecutor) executeStageWithSpan(ctx context.Context, workflowID string, stage *loomv1.PipelineStage, prompt string, stageNum int) (*loomv1.AgentResult, string, error) {
	// Get agent from orchestrator
	ag, err := e.orchestrator.GetAgent(ctx, stage.AgentId)
	if err != nil {
		return nil, "", err
	}

	// Generate unique session ID for this pipeline stage
	sessionID := e.stageSessionID(workflowID, stage, stageNum)

	return e.runStageAgent(ctx, ag, stage, sessionID, prompt, stageNum)
}

// stageSessionID is the session ID a stage's first (or only) chat runs under.
//
// The stage that is re-run on a person's answer gets a session of its own
// (askSalt): the session it asked in still ends in the parked tool batch and
// owns a pending request, so a host that keeps its agents (and their sessions)
// across the suspension would refuse the new turn, and the model would see an
// unfinished tool call. The answer reaches the re-run through its prompt.
func (e *PipelineExecutor) stageSessionID(workflowID string, stage *loomv1.PipelineStage, stageNum int) string {
	id := fmt.Sprintf("%s-stage%d-%s", workflowID, stageNum, stage.AgentId)
	if e.askSalt != "" && stageNum-1 == e.askStageIndex {
		id += e.askSalt
	} else if salt := e.answeredSalts[stageNum-1]; salt != "" {
		// Ran on an answer in an earlier pass: never the parked session.
		id += salt
	}
	return id
}

// runStageAgent runs one stage chat under an agent span and builds its
// AgentResult. sessionID is a parameter rather than derived here so the output
// validator (and, through it, capability leveling) can drive retries in a fresh
// or continued session while every attempt keeps the same tracing and metadata.
func (e *PipelineExecutor) runStageAgent(
	ctx context.Context,
	ag *agent.Agent,
	stage *loomv1.PipelineStage,
	sessionID string,
	prompt string,
	stageNum int,
) (*loomv1.AgentResult, string, error) {
	startTime := time.Now()

	// Create trace span for agent execution
	ctx, agentSpan := e.orchestrator.tracer.StartSpan(ctx, fmt.Sprintf("pipeline.agent.%s", stage.AgentId))
	defer e.orchestrator.tracer.EndSpan(agentSpan)

	if agentSpan != nil {
		agentSpan.SetAttribute("agent.id", stage.AgentId)
		agentSpan.SetAttribute("agent.name", ag.GetName())
		agentSpan.SetAttribute("agent.session_id", sessionID)
		agentSpan.SetAttribute("stage.number", fmt.Sprintf("%d", stageNum))
	}

	// Execute agent conversation. If a progress callback exists in the
	// context, use ChatWithProgress so tool calls and thinking stream
	// through to the caller (e.g., workflow UI).
	var (
		response *agent.Response
		err      error
	)
	if progressCb := agent.ProgressCallbackFromContext(ctx); progressCb != nil {
		response, err = ag.ChatWithProgress(ctx, sessionID, prompt, progressCb)
	} else {
		response, err = ag.Chat(ctx, sessionID, prompt)
	}
	if err != nil {
		return nil, "", fmt.Errorf("agent chat failed: %w", err)
	}

	// Get model information
	model := ag.GetLLMModel()
	provider := ag.GetLLMProviderName()

	// Track model and tools in span
	if agentSpan != nil {
		if model != "" {
			agentSpan.SetAttribute("agent.model", model)
			agentSpan.SetAttribute("agent.provider", provider)
		}
		if len(response.ToolExecutions) > 0 {
			agentSpan.SetAttribute("tools_used", fmt.Sprintf("%d", len(response.ToolExecutions)))
			toolNames := extractToolNames(response.ToolExecutions)
			agentSpan.SetAttribute("tool_names", strings.Join(toolNames, ","))
		}
	}

	duration := time.Since(startTime)

	// Build result
	meta := map[string]string{
		"stage":      fmt.Sprintf("%d", stageNum),
		"agent_name": ag.GetName(),
	}
	if response.Thinking != "" {
		meta["thinking"] = response.Thinking
	}
	result := &loomv1.AgentResult{
		AgentId:         stage.AgentId,
		Output:          response.Content,
		Metadata:        meta,
		ConfidenceScore: 1.0,
		DurationMs:      duration.Milliseconds(),
		Cost: &loomv1.AgentExecutionCost{
			TotalTokens:  types.SafeInt32(response.TurnUsage.TotalTokens),
			InputTokens:  types.SafeInt32(response.TurnUsage.InputTokens),
			OutputTokens: types.SafeInt32(response.TurnUsage.OutputTokens),
			CostUsd:      response.TurnUsage.CostUSD,
			LlmCalls:     types.SafeInt32(response.TurnLLMCalls),
		},
	}

	return result, model, nil
}

// executeStageWithLeveling runs a stage through the capability-leveling
// executor. It is reached only when stage.leveling_policy.enabled is true, so
// the stage's OutputPolicy is enforced here (and only here) because leveling
// was explicitly asked for.
//
// The returned report is non-nil on success and describes what leveling did;
// the caller turns it into validation warnings. The base session ID handed to
// the executor is the stage's own session ID, so the first attempt runs in
// exactly the session a non-leveled stage would have used.
func (e *PipelineExecutor) executeStageWithLeveling(
	ctx context.Context,
	workflowID string,
	stage *loomv1.PipelineStage,
	prompt string,
	stageNum int,
) (*loomv1.AgentResult, string, *LevelingReport, error) {
	policy, err := LevelingPolicyFromProto(stage.GetLevelingPolicy())
	if err != nil {
		return nil, "", nil, fmt.Errorf("stage %d (%s): %w", stageNum, stage.AgentId, err)
	}
	outputPolicy, err := effectiveLevelingOutputPolicy(stage)
	if err != nil {
		return nil, "", nil, fmt.Errorf("stage %d (%s): %w", stageNum, stage.AgentId, err)
	}
	if err := validateLevelingOutputPolicy(outputPolicy); err != nil {
		return nil, "", nil, fmt.Errorf("stage %d (%s): %w", stageNum, stage.AgentId, err)
	}
	if stage.ValidationPrompt != "" {
		return nil, "", nil, fmt.Errorf(
			"stage %d (%s): leveling_policy cannot be combined with the legacy validation_prompt — leveling has no semantic-prompt signal, so the criteria would be silently dropped; move the criteria into output_policy.output_schema or disable leveling on this stage",
			stageNum, stage.AgentId)
	}

	ag, err := e.orchestrator.GetAgent(ctx, stage.AgentId)
	if err != nil {
		return nil, "", nil, err
	}

	sessionID := e.stageSessionID(workflowID, stage, stageNum)
	primary := LevelingRung{
		Provider: ag.GetLLMProviderName(),
		Model:    ag.GetLLMModel(),
		Execute: func(ctx context.Context, attemptSessionID, attemptPrompt string) (*loomv1.AgentResult, error) {
			result, _, execErr := e.runStageAgent(ctx, ag, stage, attemptSessionID, attemptPrompt, stageNum)
			return result, execErr
		},
		Feedback: func(ctx context.Context, attemptSessionID, feedback string) (*loomv1.AgentResult, error) {
			result, _, execErr := e.runStageAgent(ctx, ag, stage, attemptSessionID, feedback, stageNum)
			return result, execErr
		},
	}

	ladder, err := resolveLevelingLadder(ag, stage.AgentId, primary, stage.GetLevelingPolicy().GetLadder(), e.orchestrator.tracer)
	if err != nil {
		return nil, "", nil, fmt.Errorf("stage %d (%s): %w", stageNum, stage.AgentId, err)
	}

	leveler := NewLevelingExecutor(nil, policy, e.orchestrator.tracer, e.orchestrator.logger)
	result, report, err := leveler.Execute(ctx, outputPolicy, ladder, prompt, sessionID)
	if err != nil {
		return nil, "", report, err
	}
	backfillLevelingResultMetadata(result, map[string]string{
		"stage":      fmt.Sprintf("%d", stageNum),
		"agent_name": ag.GetName(),
	})
	adoptLevelingCost(result, report)
	return result, levelingWinningModel(result, ag.GetLLMModel()), report, nil
}

// levelingStageWarnings turns a leveling report into the stage-prefixed
// validation warnings the pipeline result carries. A report with Passed=false
// is graceful degradation, not an error: the executor already exhausted the
// rungs or the cost ceiling and returned the best output it obtained.
//
// A short circuit has two quite different causes and the warning names which
// one happened: a primary the catalog places at mid or frontier is strong
// enough that escalating is not expected to help, while an unclassified primary
// short-circuits because the catalog has no entry for it — nothing was measured
// about its capability, so calling it "strong" would tell the operator the
// opposite of the truth. Adding the model to the catalog (or setting
// tier_policies for the unknown tier) is what turns that case into a decision.
func levelingStageWarnings(stage *loomv1.PipelineStage, stageNum int, report *LevelingReport) []string {
	warnings := make([]string, 0, len(report.Warnings)+1)
	for _, w := range report.Warnings {
		warnings = append(warnings, fmt.Sprintf("stage %d (%s): %s", stageNum, stage.AgentId, w))
	}
	if !report.Passed {
		cause := "leveling exhausted its rungs"
		switch {
		case report.ShortCircuited && report.Tier == catalog.TierUnknown:
			cause = "leveling short-circuited on an unclassified primary (model not in the catalog) and did not escalate"
		case report.ShortCircuited:
			cause = "leveling short-circuited on a strong primary and did not escalate"
		}
		warnings = append(warnings, fmt.Sprintf(
			"stage %d (%s): continuing with unvalidated output — %s (tier=%s, escalations=%d, budget_exhausted=%t)",
			stageNum, stage.AgentId, cause, report.Tier.String(), report.Escalations, report.BudgetExhausted))
	}
	return warnings
}

// validateStageOutput validates a stage's output using the validation prompt.
// Uses the orchestrator's merge LLM (GetMergeLLM) which resolves through the
// fallback chain: explicit LLM -> orchestrator role LLM from agents -> error.
//
// Decision layer (site stage.validation): the stage agent's decision layer is
// borrowed the way the conditional executor borrows the condition agent's.
// With a live band the decider judges first and, when its band says to act,
// the LLM validator is skipped; otherwise the LLM decides and the decider's
// answer is recorded against the scraped verdict. A TIGHTEN_ONLY band (the
// default when the band leaves mode unset, sites.ValidationDefaultMode) lets
// the decider fail an output but never pass one: a confident "valid" still
// runs the LLM. mode: replace lets it pass outputs too.
func (e *PipelineExecutor) validateStageOutput(ctx context.Context, workflowID string, stage *loomv1.PipelineStage, output string, stageNum int) (bool, error) {
	sessionID := fmt.Sprintf("%s-stage%d-%s-validation", workflowID, stageNum, stage.AgentId)

	// The stage agent may be missing only when validation runs against a
	// stage that was never executed; the layer is then simply off.
	stageAgent, _ := e.orchestrator.GetAgent(ctx, stage.AgentId)

	dreq, dout, verdict, acted := e.liveValidation(ctx, stageAgent, sessionID, stage.ValidationPrompt, output)
	if acted {
		e.orchestrator.logger.Info("Stage output judged by decision layer",
			zap.Int("stage", stageNum),
			zap.Bool("valid", verdict),
			zap.Float64("confidence", dout.Confidence),
			zap.Duration("latency", dout.Latency))
		stageAgent.RecordDecisionAsync(ctx, sessionID, dreq, dout, nil)
		return verdict, nil
	}

	valid, err := e.validateStageOutputLLM(ctx, sessionID, stage, output)
	if err != nil {
		if dreq != nil {
			// The live answer was paid for; record it, with no reference
			// because the validator produced none.
			stageAgent.RecordDecisionAsync(ctx, sessionID, dreq, dout, nil)
		}
		return valid, err
	}
	refs := sites.ValidationReference(valid)
	switch {
	case dreq != nil:
		// Live band, decider did not clear it (or may only tighten): reuse
		// the answer in hand.
		stageAgent.RecordDecisionAsync(ctx, sessionID, dreq, dout, refs)
	case stageAgent != nil && stageAgent.DecisionRouter() != nil:
		if req, rerr := sites.ValidationRequest(stage.ValidationPrompt, output); rerr == nil {
			stageAgent.RunDecisionShadow(ctx, sessionID, req, refs)
		} else {
			e.orchestrator.logger.Debug("decision shadow: validation not asked", zap.Error(rerr))
		}
	}
	return valid, nil
}

// liveValidation is the decision layer's live path for stage.validation.
// acted is true when the stage agent's band for the site is live, the
// decider cleared it, and the band's mode allows the verdict: REPLACE acts on
// either verdict, TIGHTEN_ONLY (the default for an unset mode) only on
// "invalid". When the decider answered
// but the site must still run the LLM, req and out come back non-nil so the
// caller records them against the LLM's verdict.
func (e *PipelineExecutor) liveValidation(ctx context.Context, stageAgent *agent.Agent, sessionID, requirement, output string) (req *loomv1.DecisionRequest, out decision.Outcome, valid bool, acted bool) {
	if stageAgent == nil {
		return nil, decision.Outcome{}, false, false
	}
	router := stageAgent.DecisionRouter()
	if router == nil || router.Band(sites.SiteStageValidation).Shadow {
		return nil, decision.Outcome{}, false, false
	}
	req, err := sites.ValidationRequest(requirement, output)
	if err != nil {
		// Not asked (an over-limit requirement or output included): the LLM
		// validator decides.
		e.orchestrator.logger.Debug("decision: validation not asked, validator decides", zap.Error(err))
		return nil, decision.Outcome{}, false, false
	}
	out = stageAgent.LiveDecide(ctx, sessionID, req)
	if !out.Act() {
		return req, out, false, false
	}
	valid, ok := sites.ValidationVerdict(out.Response, out.Band)
	if !ok {
		// No usable or decisive answer: the LLM validator decides.
		out.Path = loomv1.DecisionPath_DECISION_PATH_FALLBACK
		return req, out, false, false
	}
	if valid && out.Band.ModeOr(sites.ValidationDefaultMode) == loomv1.DecisionBandMode_DECISION_BAND_MODE_TIGHTEN_ONLY {
		// A gate may only tighten: the decider cannot pass an output on its
		// own, so the LLM still decides and the row is a fallback.
		out.Path = loomv1.DecisionPath_DECISION_PATH_FALLBACK
		return req, out, false, false
	}
	return req, out, valid, true
}

// validateStageOutputLLM is the generative validator: the stage's validation
// prompt with the output substituted in, judged by scraping the reply.
func (e *PipelineExecutor) validateStageOutputLLM(ctx context.Context, sessionID string, stage *loomv1.PipelineStage, output string) (bool, error) {
	validationLLM := e.orchestrator.GetMergeLLM()
	if validationLLM == nil {
		return true, fmt.Errorf("LLM provider required for validation (configure orchestrator LLM or agent orchestrator role LLM)")
	}

	// Build validation prompt
	validationPrompt := strings.ReplaceAll(stage.ValidationPrompt, sites.OutputPlaceholder, output)

	// Create a wrapper context
	validationSession := &agent.Session{
		ID:        sessionID,
		Messages:  []agent.Message{},
		CreatedAt: time.Now(),
		UpdatedAt: time.Now(),
	}

	agentCtx := &mergeContext{
		Context: ctx,
		session: validationSession,
		tracer:  e.orchestrator.tracer,
	}

	// Build messages for LLM
	messages := []agent.Message{
		{
			Role:      "user",
			Content:   validationPrompt,
			Timestamp: time.Now(),
		},
	}

	// Call LLM for validation using resolved orchestrator LLM
	response, err := validationLLM.Chat(agentCtx, messages, nil)
	if err != nil {
		return false, fmt.Errorf("validation LLM call failed: %w", err)
	}
	e.aux.addCall(response.Usage)

	// Simple validation: check if response contains "valid" or "yes"
	// In a real implementation, this could be more sophisticated
	content := strings.ToLower(response.Content)
	return strings.Contains(content, "valid") || strings.Contains(content, "yes") || strings.Contains(content, "true"), nil
}

// calculateCost aggregates costs from all stage results.
func (e *PipelineExecutor) calculateCost(results []*loomv1.AgentResult) *loomv1.WorkflowCost {
	cost := &loomv1.WorkflowCost{
		AgentCostsUsd: make(map[string]float64),
	}

	for _, result := range results {
		if result.Cost != nil {
			cost.TotalCostUsd += result.Cost.CostUsd
			cost.TotalTokens += result.Cost.TotalTokens
			cost.LlmCalls += resultLLMCalls(result.Cost)

			// Aggregate by agent
			if existing, ok := cost.AgentCostsUsd[result.AgentId]; ok {
				cost.AgentCostsUsd[result.AgentId] = existing + result.Cost.CostUsd
			} else {
				cost.AgentCostsUsd[result.AgentId] = result.Cost.CostUsd
			}
		}
	}

	e.aux.applyTo(cost)
	return cost
}

// validateStageOutputSchema validates stage output against a JSON Schema.
// Returns (extractedJSON, nil) if valid, ("", error) if invalid.
// When the output contains JSON embedded in prose, the extracted JSON is returned
// so the caller can normalize result.Output for downstream stages.
func (e *PipelineExecutor) validateStageOutputSchema(output string, schema string) (string, error) {
	// Try to extract JSON from mixed text+JSON output
	jsonStr := extractJSONFromText(output)
	if jsonStr == "" {
		return "", fmt.Errorf("no valid JSON found in output")
	}

	schemaLoader := gojsonschema.NewStringLoader(schema)
	documentLoader := gojsonschema.NewStringLoader(jsonStr)

	result, err := gojsonschema.Validate(schemaLoader, documentLoader)
	if err != nil {
		return "", fmt.Errorf("schema validation error: %w", err)
	}

	if !result.Valid() {
		var violations []string
		for _, err := range result.Errors() {
			violations = append(violations, err.String())
		}
		return "", fmt.Errorf("schema violations: %s", strings.Join(violations, "; "))
	}

	return jsonStr, nil
}

// retryStage retries a pipeline stage after validation failure. Each retry uses
// a fresh session ID and includes the failure reason in the prompt. Returns nil
// if all retries are exhausted (caller should use graceful degradation). The
// error is non-nil only when a retry attempt parked on a question for a person
// (agent.TurnParkedError): that must suspend the run, not be retried or
// swallowed like an ordinary failed attempt.
func (e *PipelineExecutor) retryStage(
	ctx context.Context,
	workflowID string,
	stage *loomv1.PipelineStage,
	previousInput string,
	allOutputs []string,
	stageNum int,
	failedOutput string,
	validationFailure string,
	addFeedback func(string) string,
) (*loomv1.AgentResult, string, error) {
	maxRetries := cappedRetries(stage.RetryPolicy.MaxRetries)

	for attempt := 1; attempt <= maxRetries; attempt++ {
		if ctx.Err() != nil {
			return nil, "", nil
		}
		// Build retry prompt with validation feedback. The feedback the failed
		// attempt was given (a person's answer, a reviewer's revision) goes in
		// again: nothing guarantees the failed output repeated it.
		basePrompt := addFeedback(e.buildStagePrompt(stage, previousInput, allOutputs))
		retryPrompt := e.buildStageRetryPrompt(basePrompt, failedOutput, validationFailure, stage.OutputSchema, stage.RetryPolicy.IncludeValidValues, attempt, maxRetries)

		// Fresh session ID for retry
		retryWorkflowID := fmt.Sprintf("%s-stage%d-%s-retry%d", workflowID, stageNum, stage.AgentId, attempt)

		e.orchestrator.logger.Info("Retrying pipeline stage",
			zap.Int("stage", stageNum),
			zap.Int("attempt", attempt),
			zap.Int("max_retries", maxRetries),
			zap.String("failure", truncateForLog(validationFailure, 100)))

		result, model, err := e.executeStageWithSpan(ctx, retryWorkflowID, stage, retryPrompt, stageNum)
		if err != nil {
			var parked *agent.TurnParkedError
			if errors.As(err, &parked) {
				return nil, "", err
			}
			e.orchestrator.logger.Warn("Stage retry execution failed",
				zap.Int("stage", stageNum),
				zap.Int("attempt", attempt),
				zap.Error(err))
			continue
		}

		// Re-validate — schema first, then LLM
		var retryValidationFailure string
		if stage.OutputSchema != "" {
			extractedJSON, schemaErr := e.validateStageOutputSchema(result.Output, stage.OutputSchema)
			if schemaErr != nil {
				retryValidationFailure = fmt.Sprintf("JSON Schema validation failed: %s", schemaErr.Error())
			} else if extractedJSON != result.Output {
				result.Output = extractedJSON
			}
		}
		if retryValidationFailure == "" && stage.ValidationPrompt != "" {
			valid, valErr := e.validateStageOutput(ctx, retryWorkflowID, stage, result.Output, stageNum)
			if valErr != nil {
				e.orchestrator.logger.Warn("Stage retry validation error",
					zap.Int("stage", stageNum),
					zap.Int("attempt", attempt),
					zap.Error(valErr))
			} else if !valid {
				retryValidationFailure = fmt.Sprintf("LLM validation failed against criteria: %s", stage.ValidationPrompt)
			}
		}

		if retryValidationFailure == "" {
			e.orchestrator.logger.Info("Stage passed validation after retry",
				zap.Int("stage", stageNum),
				zap.Int("attempt", attempt))
			return result, model, nil
		}

		// This attempt failed validation and its result is dropped; keep its
		// calls in the run's cost.
		e.aux.addResultCost(result.Cost)

		// Update failure info for next retry prompt
		failedOutput = result.Output
		validationFailure = retryValidationFailure
	}

	e.orchestrator.logger.Warn("Stage failed validation after all retries, continuing with last output",
		zap.Int("stage", stageNum),
		zap.Int("retries", maxRetries))
	return nil, "", nil
}

// buildStageRetryPrompt constructs a retry prompt that explains what went wrong
// and shows the expected output format. When includeValidValues is true (the default),
// the JSON schema or validation criteria is included in the prompt.
func (e *PipelineExecutor) buildStageRetryPrompt(originalPrompt, failedOutput, validationFailure, schema string, includeValidValues bool, attempt, maxRetries int) string {
	var sb strings.Builder

	sb.WriteString(fmt.Sprintf("⚠️ OUTPUT VALIDATION FAILED (retry %d of %d)\n\n", attempt, maxRetries))

	// Show failed output (truncated)
	truncated := failedOutput
	if len(truncated) > 500 {
		truncated = truncated[:500] + "... (truncated)"
	}
	sb.WriteString("YOUR PREVIOUS OUTPUT:\n---\n")
	sb.WriteString(truncated)
	sb.WriteString("\n---\n\n")

	// Explain why it failed
	sb.WriteString("WHY IT FAILED:\n")
	sb.WriteString(validationFailure)
	sb.WriteString("\n\n")

	// Include schema/criteria when includeValidValues is true (default behavior).
	// Proto3 bool default is false; callers should pass true unless explicitly disabled.
	if includeValidValues && schema != "" {
		sb.WriteString("REQUIRED JSON SCHEMA:\n")
		sb.WriteString(schema)
		sb.WriteString("\n\n")
		sb.WriteString("WHAT TO DO:\n")
		sb.WriteString("1. Your output MUST be valid JSON conforming to the schema above.\n")
		sb.WriteString("2. Output ONLY the JSON object — no markdown, no explanation, no code fences.\n")
		sb.WriteString("3. Ensure all required fields are present and have the correct types.\n\n")
	} else {
		sb.WriteString("WHAT TO DO:\n")
		sb.WriteString("1. Re-read the original task below.\n")
		sb.WriteString("2. Ensure your output satisfies the validation criteria.\n")
		sb.WriteString("3. If the validation expects a specific format (JSON, structured data, etc.),\n")
		sb.WriteString("   output ONLY that format with no surrounding explanation.\n\n")
	}

	sb.WriteString("ORIGINAL TASK:\n")
	sb.WriteString(originalPrompt)

	return sb.String()
}
