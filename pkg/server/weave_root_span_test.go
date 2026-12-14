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

// Tests for the server.Weave / server.StreamWeave root spans and the trace
// IDs returned on WeaveResponse and terminal WeaveProgress events.
package server

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/agent"
	llmtypes "github.com/teradata-labs/loom/pkg/llm/types"
	"github.com/teradata-labs/loom/pkg/observability"
	"github.com/teradata-labs/loom/pkg/shuttle"
	"github.com/teradata-labs/loom/pkg/tracedb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// twoCallToolLLM makes two provider calls per turn: the first asks for
// noop_tool, the second answers. Both report usage, including cached input.
type twoCallToolLLM struct {
	mu      sync.Mutex
	calls   int
	content []string
}

// prompts returns the content of every message the LLM was sent.
func (m *twoCallToolLLM) prompts() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.content...)
}

func (m *twoCallToolLLM) Chat(_ context.Context, msgs []llmtypes.Message, _ []shuttle.Tool) (*llmtypes.LLMResponse, error) {
	m.mu.Lock()
	m.calls++
	for _, msg := range msgs {
		m.content = append(m.content, msg.Content)
	}
	call := m.calls
	m.mu.Unlock()

	if call%2 == 1 {
		return &llmtypes.LLMResponse{
			StopReason: "tool_use",
			ToolCalls: []llmtypes.ToolCall{
				{ID: "call_1", Name: "noop_tool", Input: map[string]interface{}{"q": "x"}},
			},
			Usage: llmtypes.Usage{
				InputTokens:              100,
				OutputTokens:             25,
				TotalTokens:              125,
				CacheReadInputTokens:     400,
				CacheCreationInputTokens: 50,
				CostUSD:                  0.004,
			},
		}, nil
	}
	return &llmtypes.LLMResponse{
		Content:    "final answer after tool",
		StopReason: "end_turn",
		Usage: llmtypes.Usage{
			InputTokens:          20,
			OutputTokens:         10,
			TotalTokens:          30,
			CacheReadInputTokens: 450,
			CostUSD:              0.002,
		},
	}, nil
}

func (m *twoCallToolLLM) Name() string  { return "mock-provider" }
func (m *twoCallToolLLM) Model() string { return "mock-model" }

func (m *twoCallToolLLM) callCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.calls
}

// blockingLLM blocks every call until release is closed or the call's
// context ends; started is closed on the first call.
type blockingLLM struct {
	started     chan struct{}
	release     chan struct{}
	startedOnce sync.Once
}

func newBlockingLLM() *blockingLLM {
	return &blockingLLM{started: make(chan struct{}), release: make(chan struct{})}
}

func (m *blockingLLM) Chat(ctx context.Context, _ []llmtypes.Message, _ []shuttle.Tool) (*llmtypes.LLMResponse, error) {
	m.startedOnce.Do(func() { close(m.started) })
	select {
	case <-m.release:
		return &llmtypes.LLMResponse{
			Content:    "released answer",
			StopReason: "end_turn",
			Usage:      llmtypes.Usage{InputTokens: 5, OutputTokens: 5, TotalTokens: 10},
		}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (m *blockingLLM) Name() string  { return "mock-provider" }
func (m *blockingLLM) Model() string { return "mock-model" }

type noopTestTool struct{}

func (noopTestTool) Name() string                     { return "noop_tool" }
func (noopTestTool) Description() string              { return "no-op tool for tests" }
func (noopTestTool) Backend() string                  { return "" }
func (noopTestTool) InputSchema() *shuttle.JSONSchema { return &shuttle.JSONSchema{Type: "object"} }
func (noopTestTool) Execute(context.Context, map[string]interface{}) (*shuttle.Result, error) {
	return &shuttle.Result{Success: true, Data: "ok"}, nil
}

// failingSendStream is a StreamWeave stream whose every Send fails.
type failingSendStream struct {
	mockStreamWeaveStream
}

func (f *failingSendStream) Send(*loomv1.WeaveProgress) error {
	return status.Error(codes.Unavailable, "transport closed")
}

func newTwoCallAgent(t *testing.T, tr observability.Tracer) (*agent.Agent, *twoCallToolLLM) {
	t.Helper()
	llm := &twoCallToolLLM{}
	ag := agent.NewAgent(&mockBackend{}, llm, agent.WithTracer(tr))
	ag.RegisterTool(noopTestTool{})
	return ag, llm
}

// rootSpan returns the one recorded span named name, failing if there is not
// exactly one (a root span must end exactly once).
func rootSpan(t *testing.T, tr *observability.MockTracer, name string) *observability.Span {
	t.Helper()
	spans := tr.GetSpansByName(name)
	require.Len(t, spans, 1, "%s must end exactly once", name)
	return spans[0]
}

// assertTurnShape checks the root span and the turn's spans of a successful
// two-call tool turn. chatSpan is the agent entry point's span name.
func assertTurnShape(t *testing.T, tr *observability.MockTracer, root *observability.Span, chatSpan, traceID, sessionID, agentID string) {
	t.Helper()
	assert.Equal(t, root.TraceID, traceID, "returned trace ID is the root span's")
	assert.Empty(t, root.ParentID, "root span has no parent")
	assert.Equal(t, observability.StatusOK, root.Status.Code)
	assert.Equal(t, int(codes.OK), root.Attributes[attrGRPCStatusCode])

	assert.Equal(t, sessionID, root.Attributes[observability.AttrSessionID])
	assert.Equal(t, agentID, root.Attributes["agent.id"])
	assert.Contains(t, root.Attributes, "query.length")

	// Turn usage: both provider calls, each once, cached input included.
	assert.Equal(t, 120, root.Attributes["usage.input_tokens"])
	assert.Equal(t, 35, root.Attributes["usage.output_tokens"])
	assert.Equal(t, 155, root.Attributes["usage.total_tokens"])
	assert.Equal(t, 850, root.Attributes["usage.cache_read_input_tokens"])
	assert.Equal(t, 50, root.Attributes["usage.cache_creation_input_tokens"])
	assert.Equal(t, 2, root.Attributes["usage.llm_calls"])
	assert.InDelta(t, 0.006, root.Attributes["usage.cost_usd"], 1e-9)

	// The agent's turn spans share the root's trace.
	for _, name := range []string{chatSpan, "agent.conversation_loop", "agent.tool_execution"} {
		spans := tr.GetSpansByName(name)
		require.NotEmpty(t, spans, "%s must be recorded", name)
		for _, s := range spans {
			assert.Equal(t, root.TraceID, s.TraceID, "%s must share the root's trace", name)
		}
	}
	chat := tr.GetSpanByName(chatSpan)
	assert.Equal(t, root.SpanID, chat.ParentID, "%s is a child of the root span", chatSpan)
}

// lastCallCost asserts CostInfo carries the final LLM call's usage
// (twoCallToolLLM's second call), as on main.
func lastCallCost(t *testing.T, cost *loomv1.CostInfo) {
	t.Helper()
	require.NotNil(t, cost)
	require.NotNil(t, cost.LlmCost)
	require.True(t, cost.TotalCostUsdRecorded, "a known cost is present")
	assert.InDelta(t, 0.002, cost.GetTotalCostUsd(), 1e-9)
	assert.InDelta(t, 0.002, cost.LlmCost.CostUsd, 1e-9)
	assert.Equal(t, int32(20), cost.LlmCost.InputTokens)
	assert.Equal(t, int32(10), cost.LlmCost.OutputTokens)
	assert.Equal(t, int32(450), cost.LlmCost.CacheReadInputTokens)
	assert.Equal(t, int32(0), cost.LlmCost.CacheCreationInputTokens)
}

func assertTwoCallMetadata(t *testing.T, md *loomv1.ExecutionMetadata) {
	t.Helper()
	require.NotNil(t, md)
	assert.Equal(t, int32(2), md.LlmCalls)
	assert.Equal(t, int32(1), md.ToolExecutions)
	assert.GreaterOrEqual(t, md.TotalDurationMs, int64(0))
}

// assertNoTraceIDBeforeTerminal checks that only the last event carries a
// trace ID.
func assertNoTraceIDBeforeTerminal(t *testing.T, progress []*loomv1.WeaveProgress) {
	t.Helper()
	for i, p := range progress[:len(progress)-1] {
		assert.Empty(t, p.TraceId, "intermediate event %d (%s) must not carry a trace ID", i, p.Stage)
	}
}

func TestMultiAgentServer_Weave_RootSpanAndTraceID(t *testing.T) {
	tr := observability.NewMockTracer()
	store, err := agent.NewSessionStore(filepath.Join(t.TempDir(), "sessions.db"), tr)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	ag, llm := newTwoCallAgent(t, tr)
	srv := NewMultiAgentServer(map[string]*agent.Agent{"default": ag}, store)
	srv.SetTracer(tr)

	// A session ID not in memory makes findSessionOwner load it from the
	// store; that load must nest under the root span.
	resp, err := srv.Weave(context.Background(), &loomv1.WeaveRequest{
		Query:     "run tool then answer",
		SessionId: "sess-root-unary",
	})
	require.NoError(t, err)
	require.NotEmpty(t, resp.TraceId)
	assert.Equal(t, 2, llm.callCount())

	root := rootSpan(t, tr, "server.Weave")
	assertTurnShape(t, tr, root, "agent.chat", resp.TraceId, "sess-root-unary", resp.AgentId)

	loads := tr.GetSpansByName("session_store.load_session")
	require.NotEmpty(t, loads, "findSessionOwner must load the session")
	assert.Equal(t, root.TraceID, loads[0].TraceID, "session load shares the root's trace")
	assert.Equal(t, root.SpanID, loads[0].ParentID, "session load is a child of the root span")

	lastCallCost(t, resp.Cost)
	assertTwoCallMetadata(t, resp.Metadata)

	// GetTrace finds the root span by the returned ID.
	tr2, err := srv.GetTrace(context.Background(), &loomv1.GetTraceRequest{TraceId: resp.TraceId})
	require.NoError(t, err)
	require.Len(t, tr2.Spans, 1)
	assert.Equal(t, "server.Weave", tr2.Spans[0].Name)
}

func TestMultiAgentServer_StreamWeave_RootSpanAndTraceID(t *testing.T) {
	tr := observability.NewMockTracer()
	store, err := agent.NewSessionStore(filepath.Join(t.TempDir(), "sessions.db"), tr)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	ag, _ := newTwoCallAgent(t, tr)
	srv := NewMultiAgentServer(map[string]*agent.Agent{"default": ag}, store)
	srv.SetTracer(tr)

	stream := &mockStreamWeaveStream{ctx: context.Background()}
	require.NoError(t, srv.StreamWeave(&loomv1.WeaveRequest{
		Query:     "stream tool turn",
		SessionId: "sess-root-stream",
	}, stream))
	require.NotEmpty(t, stream.progress)

	last := stream.progress[len(stream.progress)-1]
	require.Equal(t, loomv1.ExecutionStage_EXECUTION_STAGE_COMPLETED, last.Stage)
	require.NotEmpty(t, last.TraceId)
	assertNoTraceIDBeforeTerminal(t, stream.progress)

	root := rootSpan(t, tr, "server.StreamWeave")
	assertTurnShape(t, tr, root, "agent.chat_with_progress", last.TraceId, "sess-root-stream", root.Attributes["agent.id"].(string))
	assert.NotEmpty(t, root.Attributes["agent.id"])

	loads := tr.GetSpansByName("session_store.load_session")
	require.NotEmpty(t, loads, "findSessionOwner must load the session")
	assert.Equal(t, root.SpanID, loads[0].ParentID, "session load is a child of the root span")

	lastCallCost(t, last.Cost)
}

func TestServer_WeaveAndStreamWeave_RootSpanAndTraceID(t *testing.T) {
	tr := observability.NewMockTracer()
	ag, _ := newTwoCallAgent(t, tr)
	srv := NewServer(ag, nil)
	srv.SetTracer(tr)

	resp, err := srv.Weave(context.Background(), &loomv1.WeaveRequest{
		Query:     "single server weave",
		SessionId: "sess-single-unary",
	})
	require.NoError(t, err)
	require.NotEmpty(t, resp.TraceId)
	root := rootSpan(t, tr, "server.Weave")
	assertTurnShape(t, tr, root, "agent.chat", resp.TraceId, "sess-single-unary", ag.GetID())
	lastCallCost(t, resp.Cost)
	assertTwoCallMetadata(t, resp.Metadata)

	tr.Reset()
	stream := &mockStreamWeaveStream{ctx: context.Background()}
	require.NoError(t, srv.StreamWeave(&loomv1.WeaveRequest{
		Query:     "single server stream",
		SessionId: "sess-single-stream",
	}, stream))
	require.NotEmpty(t, stream.progress)
	last := stream.progress[len(stream.progress)-1]
	require.Equal(t, loomv1.ExecutionStage_EXECUTION_STAGE_COMPLETED, last.Stage)
	require.NotEmpty(t, last.TraceId)
	assertNoTraceIDBeforeTerminal(t, stream.progress)
	sroot := rootSpan(t, tr, "server.StreamWeave")
	assertTurnShape(t, tr, sroot, "agent.chat_with_progress", last.TraceId, "sess-single-stream", ag.GetID())
	lastCallCost(t, last.Cost)
	assert.NotEqual(t, resp.TraceId, last.TraceId, "each request is its own trace")
}

// Without a server tracer, the trace ID comes from the agent's turn span.
func TestWeave_TraceIDFromAgentWhenServerHasNoTracer(t *testing.T) {
	tr := observability.NewMockTracer()
	ag, _ := newTwoCallAgent(t, tr)

	resp, err := NewServer(ag, nil).Weave(context.Background(), &loomv1.WeaveRequest{Query: "q"})
	require.NoError(t, err)
	assert.Equal(t, tr.GetSpanByName("agent.chat").TraceID, resp.TraceId)

	resp, err = NewMultiAgentServer(map[string]*agent.Agent{"default": ag}, nil).
		Weave(context.Background(), &loomv1.WeaveRequest{Query: "q"})
	require.NoError(t, err)
	assert.NotEmpty(t, resp.TraceId)
	assert.Empty(t, tr.GetSpansByName("server.Weave"), "no server tracer, no root span")
}

// assertErrorRoot checks a root span ended once with error status and code.
func assertErrorRoot(t *testing.T, tr *observability.MockTracer, name string, code codes.Code) {
	t.Helper()
	root := rootSpan(t, tr, name)
	assert.Equal(t, observability.StatusError, root.Status.Code)
	assert.NotEmpty(t, root.Status.Message)
	assert.Equal(t, int(code), root.Attributes[attrGRPCStatusCode])
}

func TestWeaveRootSpan_EarlyReturnsRecordError(t *testing.T) {
	tr := observability.NewMockTracer()
	ag, _ := newTwoCallAgent(t, tr)
	multi := NewMultiAgentServer(map[string]*agent.Agent{"default": ag}, nil)
	multi.SetTracer(tr)
	single := NewServer(ag, nil)
	single.SetTracer(tr)

	// Unknown agent: returned before any turn runs.
	_, err := multi.Weave(context.Background(), &loomv1.WeaveRequest{Query: "q", AgentId: "does-not-exist"})
	require.Error(t, err)
	assertErrorRoot(t, tr, "server.Weave", status.Code(err))
	assert.NotContains(t, rootSpan(t, tr, "server.Weave").Attributes, "agent.id", "an unresolved agent is left out")

	tr.Reset()
	stream := &mockStreamWeaveStream{ctx: context.Background()}
	err = multi.StreamWeave(&loomv1.WeaveRequest{Query: "q", AgentId: "does-not-exist"}, stream)
	require.Error(t, err)
	assertErrorRoot(t, tr, "server.StreamWeave", status.Code(err))
	assert.Empty(t, stream.progress)

	// Replay override disabled: rejected after the span started.
	replay := &loomv1.WeaveRequest{Query: "q", ReplayAssistantMessage: "scripted"}
	for _, tc := range []struct {
		name string
		run  func() error
		span string
	}{
		{"multi unary", func() error { _, err := multi.Weave(context.Background(), replay); return err }, "server.Weave"},
		{"multi stream", func() error {
			return multi.StreamWeave(replay, &mockStreamWeaveStream{ctx: context.Background()})
		}, "server.StreamWeave"},
		{"single unary", func() error { _, err := single.Weave(context.Background(), replay); return err }, "server.Weave"},
		{"single stream", func() error {
			return single.StreamWeave(replay, &mockStreamWeaveStream{ctx: context.Background()})
		}, "server.StreamWeave"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tr.Reset()
			err := tc.run()
			require.Error(t, err)
			assertErrorRoot(t, tr, tc.span, status.Code(err))
		})
	}
}

func TestStreamWeaveRootSpan_AgentFailure(t *testing.T) {
	tr := observability.NewMockTracer()
	// failingLLM (spawn_task_test.go) fails every call.
	ag := agent.NewAgent(&mockBackend{}, failingLLM{}, agent.WithTracer(tr))

	// The multi-agent server sends a FAILED event before the error status;
	// that event carries the trace ID.
	multi := NewMultiAgentServer(map[string]*agent.Agent{"default": ag}, nil)
	multi.SetTracer(tr)
	stream := &mockStreamWeaveStream{ctx: context.Background()}
	err := multi.StreamWeave(&loomv1.WeaveRequest{Query: "q"}, stream)
	require.Error(t, err)
	require.NotEmpty(t, stream.progress)
	last := stream.progress[len(stream.progress)-1]
	require.Equal(t, loomv1.ExecutionStage_EXECUTION_STAGE_FAILED, last.Stage)
	root := rootSpan(t, tr, "server.StreamWeave")
	assert.Equal(t, root.TraceID, last.TraceId)
	assertErrorRoot(t, tr, "server.StreamWeave", status.Code(err))

	// The single-agent server returns the error status only.
	tr.Reset()
	single := NewServer(ag, nil)
	single.SetTracer(tr)
	stream = &mockStreamWeaveStream{ctx: context.Background()}
	err = single.StreamWeave(&loomv1.WeaveRequest{Query: "q"}, stream)
	require.Error(t, err)
	for _, p := range stream.progress {
		assert.Empty(t, p.TraceId)
	}
	assertErrorRoot(t, tr, "server.StreamWeave", status.Code(err))

	// Unary: the error is returned as a status, with no response.
	tr.Reset()
	resp, err := multi.Weave(context.Background(), &loomv1.WeaveRequest{Query: "q"})
	require.Error(t, err)
	assert.Nil(t, resp)
	assertErrorRoot(t, tr, "server.Weave", status.Code(err))
}

func TestStreamWeaveRootSpan_ClientCancellation(t *testing.T) {
	for _, tc := range []struct {
		name  string
		build func(ag *agent.Agent, tr observability.Tracer) loomv1.LoomServiceServer
	}{
		{"multi", func(ag *agent.Agent, tr observability.Tracer) loomv1.LoomServiceServer {
			s := NewMultiAgentServer(map[string]*agent.Agent{"default": ag}, nil)
			s.SetTracer(tr)
			return s
		}},
		{"single", func(ag *agent.Agent, tr observability.Tracer) loomv1.LoomServiceServer {
			s := NewServer(ag, nil)
			s.SetTracer(tr)
			return s
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tr := observability.NewMockTracer()
			llm := newBlockingLLM()
			ag := agent.NewAgent(&mockBackend{}, llm, agent.WithTracer(tr))
			srv := tc.build(ag, tr)

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan error, 1)
			go func() {
				done <- srv.StreamWeave(&loomv1.WeaveRequest{Query: "q"}, &mockStreamWeaveStream{ctx: ctx})
			}()
			<-llm.started
			cancel()

			var err error
			select {
			case err = <-done:
			case <-time.After(10 * time.Second):
				t.Fatal("StreamWeave did not return after cancellation")
			}
			require.Error(t, err)
			assert.Equal(t, codes.Canceled, weaveStatusCode(err))
			assertErrorRoot(t, tr, "server.StreamWeave", codes.Canceled)
		})
	}
}

func TestStreamWeaveRootSpan_SendFailure(t *testing.T) {
	tr := observability.NewMockTracer()
	ag, _ := newTwoCallAgent(t, tr)
	for _, tc := range []struct {
		name string
		srv  loomv1.LoomServiceServer
	}{
		{"multi", func() loomv1.LoomServiceServer {
			s := NewMultiAgentServer(map[string]*agent.Agent{"default": ag}, nil)
			s.SetTracer(tr)
			return s
		}()},
		{"single", func() loomv1.LoomServiceServer {
			s := NewServer(ag, nil)
			s.SetTracer(tr)
			return s
		}()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tr.Reset()
			stream := &failingSendStream{mockStreamWeaveStream{ctx: context.Background()}}
			err := tc.srv.StreamWeave(&loomv1.WeaveRequest{Query: "q"}, stream)
			require.Error(t, err)
			assertErrorRoot(t, tr, "server.StreamWeave", codes.Unavailable)
		})
	}
}

func TestStreamWeave_DedupeJoinerGetsOwnersTraceID(t *testing.T) {
	tr := observability.NewMockTracer()
	llm := newBlockingLLM()
	ag := agent.NewAgent(&mockBackend{}, llm, agent.WithTracer(tr))
	srv := NewMultiAgentServer(map[string]*agent.Agent{"default": ag}, nil)
	srv.SetTracer(tr)

	ctx := keyedCtx("user-a", "key-trace")
	req := &loomv1.WeaveRequest{Query: "q"}
	owner := &mockStreamWeaveStream{ctx: ctx}
	ownerDone := make(chan error, 1)
	go func() { ownerDone <- srv.StreamWeave(req, owner) }()
	<-llm.started

	joiner := &mockStreamWeaveStream{ctx: ctx}
	joinerDone := make(chan error, 1)
	go func() { joinerDone <- srv.StreamWeave(req, joiner) }()

	close(llm.release)
	require.NoError(t, <-ownerDone)
	require.NoError(t, <-joinerDone)

	ownerLast := owner.progress[len(owner.progress)-1]
	require.Equal(t, loomv1.ExecutionStage_EXECUTION_STAGE_COMPLETED, ownerLast.Stage)
	require.NotEmpty(t, ownerLast.TraceId)
	require.Len(t, joiner.progress, 1, "a joiner receives one COMPLETED event")
	assert.Equal(t, ownerLast.TraceId, joiner.progress[0].TraceId)
	// The joiner starts no root span of its own.
	assert.Equal(t, ownerLast.TraceId, rootSpan(t, tr, "server.StreamWeave").TraceID)

	// A unary duplicate of a finished keyed run gets the same trace ID too.
	first, err := srv.Weave(keyedCtx("user-a", "key-unary"), &loomv1.WeaveRequest{Query: "u"})
	require.NoError(t, err)
	second, err := srv.Weave(keyedCtx("user-a", "key-unary"), &loomv1.WeaveRequest{Query: "u"})
	require.NoError(t, err)
	require.NotEmpty(t, first.TraceId)
	assert.Equal(t, first.TraceId, second.TraceId)
	assert.Len(t, tr.GetSpansByName("server.Weave"), 1, "the duplicate starts no root span")
}

func TestWeaveStatusCode(t *testing.T) {
	assert.Equal(t, codes.NotFound, weaveStatusCode(status.Error(codes.NotFound, "x")))
	assert.Equal(t, codes.Canceled, weaveStatusCode(context.Canceled))
	assert.Equal(t, codes.DeadlineExceeded, weaveStatusCode(context.DeadlineExceeded))
	assert.Equal(t, codes.Unknown, weaveStatusCode(errors.New("plain")))
}

// TestServer_ConcurrentSetTracerAndWeave runs SetTracer while turns run; the
// race detector checks the tracer field is guarded.
func TestServer_ConcurrentSetTracerAndWeave(t *testing.T) {
	ag := agent.NewAgent(&mockBackend{}, &mockLLMForMultiAgent{})
	srv := NewServer(ag, nil)
	multi := NewMultiAgentServer(map[string]*agent.Agent{"default": ag}, nil)

	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			for j := 0; j < 10; j++ {
				tr := observability.NewMockTracer()
				srv.SetTracer(tr)
				multi.SetTracer(tr)
			}
		}()
		go func(i int) {
			defer wg.Done()
			for j := 0; j < 5; j++ {
				_, err := srv.Weave(context.Background(), &loomv1.WeaveRequest{Query: "q"})
				assert.NoError(t, err)
				_, err = multi.Weave(context.Background(), &loomv1.WeaveRequest{Query: "q"})
				assert.NoError(t, err)
			}
		}(i)
	}
	wg.Wait()
}

// The root span of a turn names the project the client sent in the request
// context and the agent that ran it, so live traces list under that project
// and agent. The project label is cleaned and bounded and never reaches the
// prompt.
func TestWeaveRootSpan_RecordsProjectAndAgentName(t *testing.T) {
	for _, tc := range []struct {
		name    string
		project string
		want    string
	}{
		{"named project", "  new test project  ", "new test project"},
		{"control characters are dropped", "proj\x00ect\nname", "projectname"},
		{"no project", "", ""},
		{"bounded", strings.Repeat("é", 200), strings.Repeat("é", maxWeaveProjectLen/2)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, streaming := range []bool{false, true} {
				tr := observability.NewMockTracer()
				llm := &twoCallToolLLM{}
				ag := agent.NewAgent(&mockBackend{}, llm, agent.WithTracer(tr), agent.WithName("weaver"))
				ag.RegisterTool(noopTestTool{})
				srv := NewMultiAgentServer(map[string]*agent.Agent{"default": ag}, nil)
				srv.SetTracer(tr)
				req := &loomv1.WeaveRequest{Query: "run tool then answer", Context: map[string]string{"project": tc.project}}
				rootName := "server.Weave"
				if streaming {
					rootName = "server.StreamWeave"
					require.NoError(t, srv.StreamWeave(req, &mockStreamWeaveStream{ctx: context.Background()}))
				} else {
					_, err := srv.Weave(context.Background(), req)
					require.NoError(t, err)
				}
				root := rootSpan(t, tr, rootName)
				got, _ := root.Attributes[tracedb.AttrLoomProject].(string)
				assert.Equal(t, tc.want, got, rootName)
				assert.Equal(t, "weaver", root.Attributes[tracedb.AttrAgent], rootName)
				for _, prompt := range llm.prompts() {
					if tc.want != "" {
						assert.NotContains(t, prompt, tc.want, "the project label is not part of the prompt")
					}
				}
			}
		})
	}
}
