// Copyright 2026 Teradata
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package main

import (
	"testing"

	"github.com/stretchr/testify/assert"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
)

// `loom chat --stream` prints one line for each one-line stage. The context
// fold's line is the server's message in brackets, with nothing put in front
// of it: the message already says "Context folded".
func TestStageNotice(t *testing.T) {
	const fold = "Context folded (fold 1 of this turn, about 9054 tokens after)"
	tests := []struct {
		name    string
		stage   loomv1.ExecutionStage
		message string
		want    string
	}{
		{name: "context fold", stage: loomv1.ExecutionStage_EXECUTION_STAGE_CONTEXT_FOLD, message: fold, want: "[" + fold + "]"},
		{name: "pattern selection", stage: loomv1.ExecutionStage_EXECUTION_STAGE_PATTERN_SELECTION, message: "sql", want: "[Pattern Selection: sql]"},
		{name: "schema discovery", stage: loomv1.ExecutionStage_EXECUTION_STAGE_SCHEMA_DISCOVERY, message: "12 tables", want: "[Schema Discovery: 12 tables]"},
		{name: "human in the loop", stage: loomv1.ExecutionStage_EXECUTION_STAGE_HUMAN_IN_THE_LOOP, message: "approve?", want: "[Waiting for human input: approve?]"},
		{name: "guardrail check", stage: loomv1.ExecutionStage_EXECUTION_STAGE_GUARDRAIL_CHECK, message: "ok", want: "[Guardrail Check: ok]"},
		{name: "self-correction", stage: loomv1.ExecutionStage_EXECUTION_STAGE_SELF_CORRECTION, message: "retry", want: "[Self-Correction: retry]"},
		{name: "failed", stage: loomv1.ExecutionStage_EXECUTION_STAGE_FAILED, message: "boom", want: "[Failed: boom]"},
		// Stages streamChat prints itself, and stages with no line.
		{name: "llm generation", stage: loomv1.ExecutionStage_EXECUTION_STAGE_LLM_GENERATION, message: "Generating response (turn 1)", want: ""},
		{name: "tool execution", stage: loomv1.ExecutionStage_EXECUTION_STAGE_TOOL_EXECUTION, message: "Executing tool: step", want: ""},
		{name: "completed", stage: loomv1.ExecutionStage_EXECUTION_STAGE_COMPLETED, message: "done", want: ""},
		{name: "unspecified", stage: loomv1.ExecutionStage_EXECUTION_STAGE_UNSPECIFIED, message: "x", want: ""},
		{name: "a stage this build does not know", stage: loomv1.ExecutionStage(999), message: "x", want: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := stageNotice(&loomv1.WeaveProgress{Stage: tt.stage, Message: tt.message})
			assert.Equal(t, tt.want, got, "the line for stage %s", tt.stage)
		})
	}
	assert.Equal(t, "", stageNotice(nil), "a nil message has no line")
}
