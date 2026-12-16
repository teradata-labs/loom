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
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"

	"github.com/teradata-labs/loom/pkg/observability"
	"github.com/teradata-labs/loom/pkg/shuttle"
	llmtypes "github.com/teradata-labs/loom/pkg/types"
)

// --- Embedder API contracts ---------------------------------------------------

// runIDTool records the run id it is called under (RunIDFromContext).
type runIDTool struct {
	mu  sync.Mutex
	saw []string
}

func (r *runIDTool) Name() string                     { return "who_runs" }
func (r *runIDTool) Description() string              { return "who_runs" }
func (r *runIDTool) Backend() string                  { return "" }
func (r *runIDTool) InputSchema() *shuttle.JSONSchema { return &shuttle.JSONSchema{Type: "object"} }
func (r *runIDTool) Execute(ctx context.Context, _ map[string]interface{}) (*shuttle.Result, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.saw = append(r.saw, RunIDFromContext(ctx))
	return &shuttle.Result{Success: true, Data: "noted"}, nil
}

// callsOnce is a model that calls one tool, then ends its step on "done". It
// keeps every message it was shown.
type callsOnce struct {
	mu    sync.Mutex
	tool  string
	shown []string
}

func (m *callsOnce) Name() string  { return "calls-once" }
func (m *callsOnce) Model() string { return "calls-once" }
func (m *callsOnce) Chat(_ context.Context, msgs []llmtypes.Message, _ []shuttle.Tool) (*llmtypes.LLMResponse, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	answered := false
	for _, msg := range msgs {
		m.shown = append(m.shown, msg.Content)
		if msg.Role == "tool" {
			answered = true
		}
	}
	if m.tool != "" && !answered {
		return &llmtypes.LLMResponse{StopReason: "tool_use", ToolCalls: []llmtypes.ToolCall{{ID: "c1", Name: m.tool, Input: map[string]interface{}{}}}}, nil
	}
	return &llmtypes.LLMResponse{Content: "looked\ndone", StopReason: "end_turn"}, nil
}

func (m *callsOnce) saw(text string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, s := range m.shown {
		if strings.Contains(s, text) {
			return true
		}
	}
	return false
}

// RunIDFromContext is embedder API: a tool that an agent step calls reads
// the id of the run whose step it is. Outside a step it is empty.
func TestRunIDFromContextNamesTheRunOfTheStep(t *testing.T) {
	assert.Empty(t, RunIDFromContext(context.Background()), "outside a step there is no run")
	assert.Equal(t, "r1", RunIDFromContext(WithRunID(context.Background(), "r1")), "WithRunID round-trips")

	tool := &runIDTool{}
	seat := machineAgent(t, "looker", machineStore(t), &callsOnce{tool: "who_runs"})
	seat.RegisterTool(tool)
	orch := NewOrchestrator(Config{Logger: zaptest.NewLogger(t), Tracer: observability.NewNoOpTracer()})
	orch.RegisterAgent("looker", seat)
	_, err := orch.ExecutePattern(context.Background(), lookMachine("run-77", "", ""))
	require.NoError(t, err, "the run finishes")
	tool.mu.Lock()
	defer tool.mu.Unlock()
	assert.Equal(t, []string{"run-77"}, tool.saw, "the tool the step called read the run's id")
}

// SignalPayload is embedder API: the object a state's output ended on, for a
// caller outside the engine. Text with no object carries no fields.
func TestSignalPayloadReadsTheObjectAStateEndedOn(t *testing.T) {
	t.Parallel()
	got := SignalPayload("the build failed\n" + `{"signal":"bounce","problem":"tests fail"}`)
	require.NotNil(t, got, "an output that ends on an object has a payload")
	assert.Equal(t, "bounce", got["signal"], "the signal")
	assert.Equal(t, "tests fail", got["problem"], "a field it carries")
	assert.Empty(t, SignalPayload("just words\ndone"), "an output with no object carries no fields")
}

// A host that starts a run with fork:<agent> seats that agent in a copy of
// the named conversation: the seat's first turn sees what the parent said,
// and the parent is left as it was. fork: is embedder API, written by a host
// through WithRunVars.
func TestAHostGivenForkSeatsTheAgentInACopyOfTheConversation(t *testing.T) {
	store := machineStore(t)
	model := &callsOnce{}
	seat := machineAgent(t, "looker", store, model)
	_, err := seat.Chat(context.Background(), "designer-session", "the word is ZEBRA")
	require.NoError(t, err, "the parent conversation")

	orch := NewOrchestrator(Config{Logger: zaptest.NewLogger(t), Tracer: observability.NewNoOpTracer()})
	orch.RegisterAgent("looker", seat)
	ctx := WithRunVars(context.Background(), map[string]string{ForkVarPrefix + "looker": "designer-session"})
	model.mu.Lock()
	model.shown = nil
	model.mu.Unlock()
	_, err = orch.ExecutePattern(ctx, lookMachine("forked", "", ""))
	require.NoError(t, err, "the run finishes")
	assert.True(t, model.saw("the word is ZEBRA"), "the forked seat's turn sees the parent's words")
	has, err := seat.SessionHasUserTurnWithPrefix(context.Background(), "designer-session", "look")
	require.NoError(t, err, "read the parent")
	assert.False(t, has, "the parent conversation is left as it was")
}
