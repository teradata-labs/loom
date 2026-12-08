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

package server

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/agent"
	llmtypes "github.com/teradata-labs/loom/pkg/llm/types"
	"github.com/teradata-labs/loom/pkg/shuttle"
)

const foldSummaryForStream = "STATE-OF-WORK-SUMMARY"

// stepFoldingLLM works in steps, each one a long reply and one tool call,
// until it has taken steps of them, then answers. It answers the fold ask
// with a summary.
type stepFoldingLLM struct {
	mu    sync.Mutex
	steps int
	taken int
	folds int
}

func (m *stepFoldingLLM) Name() string  { return "step-folding" }
func (m *stepFoldingLLM) Model() string { return "step-folding-model" }

func (m *stepFoldingLLM) Chat(_ context.Context, msgs []llmtypes.Message, _ []shuttle.Tool) (*llmtypes.LLMResponse, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	usage := llmtypes.Usage{InputTokens: 100, OutputTokens: 10, TotalTokens: 110}
	if strings.Contains(msgs[len(msgs)-1].Content, "Context maintenance: summarise the work so far") {
		m.folds++
		return &llmtypes.LLMResponse{Content: `{"summary": "` + foldSummaryForStream + `"}`, StopReason: "end_turn", Usage: usage}, nil
	}
	if m.taken >= m.steps {
		return &llmtypes.LLMResponse{Content: "final answer", StopReason: "end_turn", Usage: usage}, nil
	}
	m.taken++
	return &llmtypes.LLMResponse{
		Content:    strings.Repeat("working the step through carefully. ", 120),
		StopReason: "tool_use",
		Usage:      usage,
		ToolCalls:  []llmtypes.ToolCall{{ID: fmt.Sprintf("s%d", m.taken), Name: "step", Input: map[string]interface{}{}}},
	}, nil
}

func (m *stepFoldingLLM) foldCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.folds
}

// newStepFoldingAgent is an agent with a 12,000-token window, small enough
// that a turn of a dozen steps folds.
func newStepFoldingAgent(t *testing.T, model *stepFoldingLLM) *agent.Agent {
	t.Helper()
	cfg := agent.DefaultConfig()
	cfg.PatternConfig = agent.DefaultPatternConfig()
	cfg.PatternConfig.UseLLMClassifier = false
	cfg.MaxContextTokens = 12000
	cfg.ReservedOutputTokens = 2000
	cfg.MaxIterations = 100
	cfg.MaxTurns = 200
	cfg.MaxToolExecutions = 100
	ag := agent.NewAgent(&mockBackend{}, model, agent.WithConfig(cfg))
	ag.RegisterTool(&shuttle.MockTool{
		MockName: "step",
		MockExecute: func(context.Context, map[string]interface{}) (*shuttle.Result, error) {
			return &shuttle.Result{Success: true, Data: "ok"}, nil
		},
	})
	return ag
}

// The agent's fold stage has its own value on the wire. Every other stage
// keeps the value it had.
func TestConvertAgentStageToProto(t *testing.T) {
	tests := []struct {
		stage agent.ExecutionStage
		want  loomv1.ExecutionStage
	}{
		{agent.StagePatternSelection, loomv1.ExecutionStage_EXECUTION_STAGE_PATTERN_SELECTION},
		{agent.StageSchemaDiscovery, loomv1.ExecutionStage_EXECUTION_STAGE_SCHEMA_DISCOVERY},
		{agent.StageLLMGeneration, loomv1.ExecutionStage_EXECUTION_STAGE_LLM_GENERATION},
		{agent.StageToolExecution, loomv1.ExecutionStage_EXECUTION_STAGE_TOOL_EXECUTION},
		{agent.StageSynthesis, loomv1.ExecutionStage_EXECUTION_STAGE_LLM_GENERATION},
		{agent.StageHumanInTheLoop, loomv1.ExecutionStage_EXECUTION_STAGE_HUMAN_IN_THE_LOOP},
		{agent.StageGuardrailCheck, loomv1.ExecutionStage_EXECUTION_STAGE_GUARDRAIL_CHECK},
		{agent.StageSelfCorrection, loomv1.ExecutionStage_EXECUTION_STAGE_SELF_CORRECTION},
		{agent.StageCompleted, loomv1.ExecutionStage_EXECUTION_STAGE_COMPLETED},
		{agent.StageFailed, loomv1.ExecutionStage_EXECUTION_STAGE_FAILED},
		{agent.StageContextFold, loomv1.ExecutionStage_EXECUTION_STAGE_CONTEXT_FOLD},
		{agent.ExecutionStage("not a stage"), loomv1.ExecutionStage_EXECUTION_STAGE_UNSPECIFIED},
	}
	for _, tt := range tests {
		t.Run(string(tt.stage), func(t *testing.T) {
			assert.Equal(t, tt.want, convertAgentStageToProto(tt.stage), "proto stage of %q", tt.stage)
		})
	}
	assert.Equal(t, int32(10), int32(loomv1.ExecutionStage_EXECUTION_STAGE_CONTEXT_FOLD), "the wire number of the fold stage changed")
}

// A client of StreamWeave learns of each fold when it is applied: one
// EXECUTION_STAGE_CONTEXT_FOLD message per fold, numbered in order, before the
// stream's COMPLETED message, on both servers. The fold's summary is on no
// message.
func TestStreamWeave_SendsOneMessagePerAppliedFold(t *testing.T) {
	servers := []struct {
		name   string
		stream func(ag *agent.Agent, s *mockStreamWeaveServer, sessionID string) error
	}{
		{
			name: "single-agent server",
			stream: func(ag *agent.Agent, s *mockStreamWeaveServer, sessionID string) error {
				return NewServer(ag, nil).StreamWeave(&loomv1.WeaveRequest{Query: "do the long job", SessionId: sessionID}, s)
			},
		},
		{
			name: "multi-agent server",
			stream: func(ag *agent.Agent, s *mockStreamWeaveServer, sessionID string) error {
				srv := NewMultiAgentServer(map[string]*agent.Agent{"agent-1": ag}, nil)
				return srv.StreamWeave(&loomv1.WeaveRequest{Query: "do the long job", SessionId: sessionID}, s)
			},
		},
	}
	tests := []struct {
		name      string
		steps     int
		wantFolds int
	}{
		{name: "no fold", steps: 6, wantFolds: 0},
		{name: "one fold", steps: 11, wantFolds: 1},
		{name: "two folds", steps: 12, wantFolds: 2},
	}
	for _, srv := range servers {
		for _, tt := range tests {
			t.Run(srv.name+"/"+tt.name, func(t *testing.T) {
				model := &stepFoldingLLM{steps: tt.steps}
				ag := newStepFoldingAgent(t, model)
				stream := &mockStreamWeaveServer{ctx: context.Background()}

				require.NoError(t, srv.stream(ag, stream, "s-stream-fold"), "StreamWeave failed")
				require.Equal(t, tt.wantFolds, model.foldCount(), "folds of the turn; the fixture does not reach the case")

				stream.mu.Lock()
				defer stream.mu.Unlock()
				require.NotEmpty(t, stream.messages, "the stream sent nothing")
				last := len(stream.messages) - 1
				require.Equal(t, loomv1.ExecutionStage_EXECUTION_STAGE_COMPLETED, stream.messages[last].Stage, "the stream did not end with COMPLETED")

				var folds []string
				for i, msg := range stream.messages {
					assert.NotContains(t, msg.Message, foldSummaryForStream, "the fold's summary is in a message")
					assert.GreaterOrEqual(t, msg.Progress, int32(0), "message %d (%s) has a progress under 0", i, msg.Stage)
					assert.LessOrEqual(t, msg.Progress, int32(100), "message %d (%s) has a progress over 100", i, msg.Stage)
					assert.NotContains(t, msg.PartialContent, foldSummaryForStream, "the fold's summary was streamed")
					if msg.Stage != loomv1.ExecutionStage_EXECUTION_STAGE_CONTEXT_FOLD {
						continue
					}
					folds = append(folds, msg.Message)
					assert.Less(t, i, last, "a fold message came after COMPLETED")
					assert.Empty(t, msg.PartialContent, "a fold message carries reply text")
					assert.False(t, msg.IsTokenStream, "a fold message is marked as a token stream")
					assert.Nil(t, msg.HitlRequest, "a fold message carries a human request")
					assert.Positive(t, msg.Timestamp, "a fold message has no timestamp")
				}
				require.Len(t, folds, tt.wantFolds, "EXECUTION_STAGE_CONTEXT_FOLD messages")
				for i, message := range folds {
					prefix := fmt.Sprintf("Context folded (fold %d of this turn, about ", i+1)
					assert.True(t, strings.HasPrefix(message, prefix), "fold message %d is %q, want prefix %q", i+1, message, prefix)
					assert.True(t, strings.HasSuffix(message, " tokens after)"), "fold message %d is %q", i+1, message)
				}
			})
		}
	}
}
