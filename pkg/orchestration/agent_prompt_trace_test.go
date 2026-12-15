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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/observability"
)

// The span of an agent state's turn says what the turn's prompt carried
// (agent.prompt_kind) and whether the seat's conversation existed before the
// turn (agent.session_existed). The two are separate facts: a turn in a
// conversation that exists still carries the step's instructions, and only a
// turn that answers a send-back does not.
//
// One seat serves two states in one conversation. Its first answer is a word
// that the step does not have, so the engine sends it back once.
func TestAgentTurnSpanSaysWhatThePromptCarried(t *testing.T) {
	model := &answers{say: func(step string, turn int, _ string) string {
		if step == "FIRST" && turn == 0 {
			return "maybe"
		}
		return "ok"
	}}
	tracer := observability.NewMockTracer()
	orch := NewOrchestrator(Config{PatternPolicy: PatternPolicy{Operator: true}, Logger: zaptest.NewLogger(t), Tracer: tracer})
	orch.RegisterAgent("worker", machineAgent(t, "worker", machineStore(t), model))

	step := func(instructions, next string) *loomv1.WorkflowState {
		return &loomv1.WorkflowState{
			Body:  &loomv1.WorkflowState_Agent{Agent: &loomv1.AgentState{AgentId: "worker", Instructions: instructions}},
			Vocab: []string{"ok"}, Route: map[string]*loomv1.Transition{"ok": to(next)},
		}
	}
	p := wrap(&loomv1.StateMachinePattern{EntryState: "FIRST", States: map[string]*loomv1.WorkflowState{
		"FIRST":  step("write the note", "SECOND"),
		"SECOND": step("check the note", "DONE"),
		"DONE":   {Terminal: true},
	}})
	p.WorkflowId = "prompt-trace"

	_, err := orch.ExecutePattern(context.Background(), p)
	require.NoError(t, err, "the machine must walk to its terminal")

	first := tracer.GetSpansByName("state_machine.state.FIRST")
	second := tracer.GetSpansByName("state_machine.state.SECOND")
	require.Len(t, first, 2, "FIRST takes two turns: its answer is sent back once")
	require.Len(t, second, 1, "SECOND takes one turn")

	tests := []struct {
		name        string
		span        *observability.Span
		wantKind    string
		wantExisted bool
		// prompt is the turn's prompt, and carries says what it must hold.
		prompt  string
		carries string
		without string
	}{
		{name: "the first turn of the conversation", span: first[0], wantKind: "instructions", wantExisted: false,
			prompt: model.told("FIRST")[0], carries: "write the note"},
		{name: "the turn that answers a send-back", span: first[1], wantKind: "send_back", wantExisted: true,
			prompt: model.told("")[0], without: "write the note"},
		{name: "a later state's turn in the same conversation", span: second[0], wantKind: "instructions", wantExisted: true,
			prompt: model.told("SECOND")[0], carries: "check the note"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.wantKind, tt.span.Attributes["agent.prompt_kind"], "what the prompt carried")
			assert.Equal(t, tt.wantExisted, tt.span.Attributes["agent.session_existed"], "whether the conversation existed before the turn")
			if tt.carries != "" {
				assert.Contains(t, tt.prompt, tt.carries, "a turn of kind instructions must carry the step's instructions")
			}
			if tt.without != "" {
				assert.NotContains(t, tt.prompt, tt.without, "a send-back turn must not carry the instructions again")
			}
		})
	}
}
