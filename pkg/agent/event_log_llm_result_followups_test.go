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
package agent

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/teradata-labs/loom/pkg/eventlog"
	"github.com/teradata-labs/loom/pkg/llm"
	"github.com/teradata-labs/loom/pkg/shuttle"
	llmtypes "github.com/teradata-labs/loom/pkg/types"
)

// refuseThenToolCallLLM refuses its first call with ErrContextTooLong, then
// answers with a tool call: the resend after a relief pass is the second place
// the loop records an llm_call_result.
type refuseThenToolCallLLM struct {
	mu    sync.Mutex
	calls int
}

func (l *refuseThenToolCallLLM) Chat(context.Context, []llmtypes.Message, []shuttle.Tool) (*llmtypes.LLMResponse, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.calls++
	if l.calls == 1 {
		return nil, fmt.Errorf("prompt is too long: %w", llm.ErrContextTooLong)
	}
	return &llmtypes.LLMResponse{ToolCalls: []llmtypes.ToolCall{{ID: "c1", Name: "counter", Input: map[string]interface{}{}}}}, nil
}
func (l *refuseThenToolCallLLM) Name() string  { return "mock-refuse-then-tool" }
func (l *refuseThenToolCallLLM) Model() string { return "mock-v1" }

// The resend after a relief pass obeys the same rule as the first send: its tool
// calls do not run until its llm_call_result is durable.
func TestRunConversationLoop_LLMResultWriteFailureAfterReliefStopsBeforeTools(t *testing.T) {
	log := &failingLLMResultLog{recordingEventLog: &recordingEventLog{}}
	tool := &execCountTool{}
	l := &refuseThenToolCallLLM{}
	ag := reliefSeamAgent(t, l, "s-llm-result-relief", NewSegmentedMemory("ROM", 12000, 1000), WithEventLog(log))
	ag.tools.Register(tool)

	_, err := ag.Chat(context.Background(), "s-llm-result-relief", strings.Repeat("lorem ipsum ", 5300))
	require.Error(t, err, "Chat succeeded although the llm_call_result could not be recorded")
	assert.Equal(t, 2, l.calls, "one refusal, one resend")
	assert.Zero(t, tool.runs.Load(), "the tool must not run before its response is recorded")
}

// A registry hands its unknown-outcome policy to every agent it builds, next to
// the event log; without it a configured "fail" would silently become "stop".
func TestRegistry_BuiltAgentCarriesUnknownOutcomePolicy(t *testing.T) {
	dir := t.TempDir()
	reg, err := NewRegistry(RegistryConfig{
		ConfigDir:            dir,
		DBPath:               dir + "/registry.db",
		LLMProvider:          &mockLLMProvider{},
		Logger:               zap.NewNop(),
		EventLogStore:        &recordingEventLog{},
		UnknownOutcomePolicy: UnknownOutcomeFail,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = reg.Close() })

	ag, err := reg.buildAgent(context.Background(), createTestAgentConfig("outcome-policy"))
	require.NoError(t, err)
	assert.Equal(t, UnknownOutcomeFail, ag.unknownOutcome)
}

// failLLMResultLogAfter fails every llm_call_result write after the first pass
// attempts, standing in for the store going away mid-turn.
type failLLMResultLogAfter struct {
	*recordingEventLog
	pass     int
	attempts atomic.Int32
}

func (f *failLLMResultLogAfter) RecordResult(ctx context.Context, sessionID string, stepIndex, batchPosition int, eventType eventlog.EventType, toolUseID string, payload []byte) error {
	if eventType == eventlog.EventLLMCallResult && f.attempts.Add(1) > int32(f.pass) {
		return errors.New("event log unavailable")
	}
	return f.recordingEventLog.RecordResult(ctx, sessionID, stepIndex, batchPosition, eventType, toolUseID, payload)
}

// refuseTwiceThenToolCallLLM answers the opening step with a tool call, then
// refuses twice — the relief resend and the resend after the step's replaced
// results — so the third recording site (the step_results_too_large resend)
// runs, and answers it with a second tool call before finishing with text.
type refuseTwiceThenToolCallLLM struct {
	mu    sync.Mutex
	calls int
}

func (l *refuseTwiceThenToolCallLLM) Chat(context.Context, []llmtypes.Message, []shuttle.Tool) (*llmtypes.LLMResponse, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.calls++
	if l.calls == 1 {
		return &llmtypes.LLMResponse{ToolCalls: []llmtypes.ToolCall{{ID: "c1", Name: "counter", Input: map[string]interface{}{}}}}, nil
	}
	if l.calls <= 3 {
		return nil, fmt.Errorf("prompt is too long: %w", llm.ErrContextTooLong)
	}
	if l.calls == 4 {
		return &llmtypes.LLMResponse{ToolCalls: []llmtypes.ToolCall{{ID: "c2", Name: "counter", Input: map[string]interface{}{}}}}, nil
	}
	return &llmtypes.LLMResponse{Content: "done", StopReason: "end_turn"}, nil
}
func (l *refuseTwiceThenToolCallLLM) Name() string  { return "mock-refuse-twice-then-tool" }
func (l *refuseTwiceThenToolCallLLM) Model() string { return "mock-v1" }

// The resend after the step's replaced results obeys the same rule as the
// other two recording sites: its tool calls do not run until its
// llm_call_result is durable. Dropping that error would dispatch a batch
// whose record was never written.
func TestRunConversationLoop_LLMResultWriteFailureAfterReplacedResultsStopsBeforeTools(t *testing.T) {
	log := &failLLMResultLogAfter{recordingEventLog: &recordingEventLog{}, pass: 1}
	tool := &execCountTool{}
	l := &refuseTwiceThenToolCallLLM{}
	ag := reliefSeamAgent(t, l, "s-llm-result-replaced", NewSegmentedMemory("ROM", 12000, 1000), WithEventLog(log))
	ag.tools.Register(tool)

	// The first tool call gives the step in flight its results — the rows the
	// second refusal replaces with the step_results_too_large note.
	_, err := ag.Chat(context.Background(), "s-llm-result-replaced", "do it")
	require.Error(t, err, "Chat succeeded although the resent result could not be recorded")
	assert.Equal(t, 4, l.calls, "one tool step, two refusals, one resend after the replaced results")
	assert.Equal(t, int32(1), tool.runs.Load(), "only the first batch's tool may run; the resent response's call must not")
}
