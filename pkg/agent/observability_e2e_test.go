package agent

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/teradata-labs/loom/pkg/llm"
	llmtypes "github.com/teradata-labs/loom/pkg/llm/types"
	"github.com/teradata-labs/loom/pkg/observability"
)

// TestDeterministicFullTurnObservability runs a complete agent turn over a
// scripted LLM (two tool rounds then a final answer) under a mock tracer and
// verifies the span hierarchy, session.id inheritance, tool execution and
// per-call token accounting — the deterministic substitute for a live model
// turn when Ollama is unavailable.
func TestDeterministicFullTurnObservability(t *testing.T) {
	tr := observability.NewMockTracer()

	mockLLM := &mockToolCallingLLM{responses: []mockLLMResponse{
		{toolCalls: []llmtypes.ToolCall{probeCall("c1", "probe_a", "first")}},
		{toolCalls: []llmtypes.ToolCall{probeCall("c2", "probe_b", "second")}},
		{content: "final answer"},
	}}

	cfg := DefaultConfig()
	cfg.PatternConfig = DefaultPatternConfig()
	cfg.PatternConfig.UseLLMClassifier = false
	ag := NewAgent(&mockBackend{}, llm.NewInstrumentedProvider(mockLLM, tr), WithConfig(cfg), WithTracer(tr))
	pa := &dispatchProbeTool{name: "probe_a"}
	pb := &dispatchProbeTool{name: "probe_b"}
	ag.RegisterTool(pa)
	ag.RegisterTool(pb)

	resp, err := ag.Chat(context.Background(), "s-e2e", "run the tools")
	require.NoError(t, err)
	require.NotNil(t, resp)
	require.Equal(t, "final answer", resp.Content)

	// Both tools executed exactly once, with their scripted inputs.
	require.Equal(t, []string{"first"}, pa.executed())
	require.Equal(t, []string{"second"}, pb.executed())

	// Span inventory: three LLM calls (two tool rounds + the final answer)
	// and two tool executions, each nested under an agent turn span.
	spans := tr.GetSpans()
	names := map[string]int{}
	for _, s := range spans {
		names[s.Name]++
	}
	require.Equal(t, 3, names[observability.SpanLLMCompletion], "three llm.completion spans")
	require.Equal(t, 2, names["agent.tool_execution"], "two agent.tool_execution spans")
	require.GreaterOrEqual(t, names["agent.chat"], 1, "an agent turn span")

	// session.id is inherited by every recorded span so a backend can
	// correlate spans with the Loom session.
	for _, s := range spans {
		require.Equal(t, "s-e2e", s.Attributes[observability.AttrSessionID], "span %q inherits session.id", s.Name)
	}

	// Per-call usage: the scripted LLM reports 50 input / 25 output tokens per
	// call, so each llm.completion span carries them.
	for _, s := range spans {
		if s.Name != observability.SpanLLMCompletion {
			continue
		}
		require.Equal(t, 50, s.Attributes["llm.tokens.input"], "llm.completion input tokens")
		require.Equal(t, 25, s.Attributes["llm.tokens.output"], "llm.completion output tokens")
	}

	// Parent/child: every llm.completion and tool span is nested under an
	// agent turn span, not emitted as a sibling root.
	for _, s := range spans {
		if s.Name == observability.SpanLLMCompletion || s.Name == "agent.tool_execution" {
			require.NotEmpty(t, s.ParentID, "span %q has a parent", s.Name)
		}
	}
}
