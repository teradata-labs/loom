// Copyright © 2026 Teradata Corporation - All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package main

import (
	"path/filepath"
	"strings"
	"testing"

	"go.uber.org/zap"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/orchestration"
)

// questionCheckpoint is a checkpoint taken when stage 2's agent asked a person
// a question.
func questionCheckpoint(workflowID string) *loomv1.WorkflowCheckpoint {
	return &loomv1.WorkflowCheckpoint{
		CheckpointVersion: 1,
		WorkflowId:        workflowID,
		NextStageIndex:    1,
		PendingGate: &loomv1.HITLGateRequest{
			StageAgentId: "asker", StageNumber: 2,
			RequestType: orchestration.AgentQuestionRequestType, Question: "which schema?",
		},
	}
}

// setDecisionFlags sets the four decision flags and restores them after.
func setDecisionFlags(t *testing.T, approve, reject bool, revise, answer string) {
	t.Helper()
	oa, oj, ov, on := resumeApprove, resumeReject, resumeRevise, resumeAnswer
	t.Cleanup(func() { resumeApprove, resumeReject, resumeRevise, resumeAnswer = oa, oj, ov, on })
	resumeApprove, resumeReject, resumeRevise, resumeAnswer = approve, reject, revise, answer
}

// --answer is how a question checkpoint is answered: an APPROVE carrying the
// answer, which is the only decision the orchestrator accepts for a question
// besides REJECT. Before --answer existed, --approve sent no answer (refused
// as blank) and --revise was refused, so the CLI could only reject.
func TestBuildResumeDecision_AnswerIsAnApproveCarryingTheAnswer(t *testing.T) {
	setDecisionFlags(t, false, false, "", "use the sales schema")
	d, err := buildResumeDecision()
	if err != nil {
		t.Fatal(err)
	}
	if d.GetAction() != loomv1.GateAction_GATE_ACTION_APPROVE || d.GetFeedback() != "use the sales schema" {
		t.Fatalf("decision = %v %q, want APPROVE with the answer", d.GetAction(), d.GetFeedback())
	}
	if err := checkResumeDecisionFits(questionCheckpoint("wf")); err != nil {
		t.Fatalf("--answer refused on a question checkpoint: %v", err)
	}
}

func TestBuildResumeDecision_AnswerCountsAsADecisionFlag(t *testing.T) {
	setDecisionFlags(t, true, false, "", "sales")
	if _, err := buildResumeDecision(); err == nil || !strings.Contains(err.Error(), "--answer") {
		t.Fatalf("--approve with --answer: err = %v, want the exactly-one error naming --answer", err)
	}
	setDecisionFlags(t, false, false, "", "   ")
	if _, err := buildResumeDecision(); err == nil {
		t.Fatal("a blank --answer was accepted")
	}
}

func TestCheckResumeDecisionFits(t *testing.T) {
	for _, tc := range []struct {
		name            string
		approve, reject bool
		revise, answer  string
		ckpt            *loomv1.WorkflowCheckpoint
		wantErr         string
	}{
		{name: "approve on a question points at --answer", approve: true, ckpt: questionCheckpoint("wf"), wantErr: "--answer"},
		{name: "revise on a question points at --answer", revise: "x", ckpt: questionCheckpoint("wf"), wantErr: "--answer"},
		{name: "reject on a question", reject: true, ckpt: questionCheckpoint("wf")},
		{name: "answer on a gate is refused", answer: "x", ckpt: gatedCheckpoint("wf"), wantErr: "--approve"},
		{name: "approve on a gate", approve: true, ckpt: gatedCheckpoint("wf")},
		{name: "revise on a gate", revise: "x", ckpt: gatedCheckpoint("wf")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setDecisionFlags(t, tc.approve, tc.reject, tc.revise, tc.answer)
			err := checkResumeDecisionFits(tc.ckpt)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("refused: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("err = %v, want one mentioning %s", err, tc.wantErr)
			}
		})
	}
}

// The resume commands printed for a question tell the person to answer, not
// to approve or revise (both would be refused).
func TestWriteCheckpointAndPrintGate_QuestionPrintsAnswer(t *testing.T) {
	origSuspend, origUser := workflowSuspendTo, workflowUser
	t.Cleanup(func() { workflowSuspendTo, workflowUser = origSuspend, origUser })
	isolateWorkflowStorage(t)
	workflowUser = ""
	workflowSuspendTo = filepath.Join(t.TempDir(), "wf.checkpoint.pb")
	rt := &workflowRuntime{logger: zap.NewNop()}

	out := captureStdout(t, func() { writeCheckpointAndPrintGate(rt, "wf.yaml", questionCheckpoint("pipeline-3f2b9c1e")) })

	if !strings.Contains(out, `--answer "<your answer>"`) {
		t.Errorf("no --answer command printed:\n%s", out)
	}
	for line := range strings.SplitSeq(out, "\n") {
		if strings.Contains(line, "looms workflow resume") && (strings.Contains(line, "--approve") || strings.Contains(line, "--revise")) {
			t.Errorf("a question checkpoint prints a command that would be refused: %q", line)
		}
	}
}
