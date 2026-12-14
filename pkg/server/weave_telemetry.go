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
package server

import (
	"context"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/agent"
	"github.com/teradata-labs/loom/pkg/observability"
	"github.com/teradata-labs/loom/pkg/tracedb"
	"github.com/teradata-labs/loom/pkg/types"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// attrGRPCStatusCode is the OTel semantic-convention key for the gRPC status
// code a request ended with.
const attrGRPCStatusCode = "rpc.grpc.status_code"

// startWeaveSpan starts the request's root span ("server.Weave" or
// "server.StreamWeave") when tracer is non-nil. Callers start it before
// session-ownership resolution, so session_store.load_session and every other
// in-process span of the turn share its trace. It records query.length and the
// request's session ID when the request names one; the resolved session and
// agent are added with setWeaveSpanRouting.
func startWeaveSpan(
	ctx context.Context,
	tracer observability.Tracer,
	spanName string,
	req *loomv1.WeaveRequest,
) (context.Context, *observability.Span) {
	if tracer == nil {
		return ctx, nil
	}
	opts := []observability.SpanOption{
		observability.WithAttribute("query.length", len(req.GetQuery())),
	}
	if req.GetSessionId() != "" {
		opts = append(opts, observability.WithAttribute(observability.AttrSessionID, req.GetSessionId()))
	}
	if project := weaveProject(req); project != "" {
		opts = append(opts, observability.WithAttribute(tracedb.AttrLoomProject, project))
	}
	return tracer.StartSpan(ctx, spanName, opts...)
}

// maxWeaveProjectLen bounds the project label a client attaches to a request.
const maxWeaveProjectLen = 256

// weaveProject is the project the client says the request runs in (request
// context key "project"), trimmed, with control characters removed and cut
// to maxWeaveProjectLen bytes. It only labels the caller's own trace so the
// trace can be listed under its project; it grants nothing and is not part
// of the prompt.
func weaveProject(req *loomv1.WeaveRequest) string {
	raw := strings.TrimSpace(req.GetContext()["project"])
	if raw == "" {
		return ""
	}
	var b strings.Builder
	for _, r := range raw {
		if unicode.IsControl(r) {
			continue
		}
		if b.Len()+utf8.RuneLen(r) > maxWeaveProjectLen {
			break
		}
		b.WriteRune(r)
	}
	return strings.TrimSpace(b.String())
}

// setWeaveSpanAgent records the name of the agent that runs the turn as
// gen_ai.agent.id, the key the trace index groups agents by. agent.id keeps
// the registry's ID.
func setWeaveSpanAgent(span *observability.Span, ag *agent.Agent) {
	if span == nil || ag == nil {
		return
	}
	if name := strings.TrimSpace(ag.GetName()); name != "" {
		span.SetAttribute(tracedb.AttrAgent, name)
	}
}

// setWeaveSpanRouting records the turn's session ID and the selected or owner
// agent's ID on the root span. An empty agentID (agent not resolved) is left
// out rather than recorded as "".
func setWeaveSpanRouting(span *observability.Span, sessionID, agentID string) {
	if span == nil {
		return
	}
	if sessionID != "" {
		span.SetAttribute(observability.AttrSessionID, sessionID)
	}
	if agentID != "" {
		span.SetAttribute("agent.id", agentID)
	}
}

// endWeaveSpan ends the root span with the request's outcome: on error, error
// status, the error message and the gRPC status code; on success, OK status
// and code 0. Callers run it from one defer so every return ends the span
// exactly once.
func endWeaveSpan(tracer observability.Tracer, span *observability.Span, err error) {
	if span == nil {
		return
	}
	if err != nil {
		span.RecordError(err)
		span.SetAttribute(attrGRPCStatusCode, int(weaveStatusCode(err)))
	} else {
		span.Status = observability.Status{Code: observability.StatusOK}
		span.SetAttribute(attrGRPCStatusCode, int(codes.OK))
	}
	tracer.EndSpan(span)
}

// weaveStatusCode returns the gRPC code a Weave error reaches the client
// with: the status code of a status error, Canceled or DeadlineExceeded for a
// bare context error, else Unknown (what grpc-go sends for a plain error).
func weaveStatusCode(err error) codes.Code {
	if st, ok := status.FromError(err); ok {
		return st.Code()
	}
	return status.FromContextError(err).Code()
}

// recordWeaveSpanUsage records the completed turn's response length and usage
// totals on the root span. The totals are Response.TurnUsage: every
// successful provider call of the turn counted once, including cached input
// tokens where the provider reports them. Loom's own memory calls are not part
// of it; their llm.completion spans carry their cost.
func recordWeaveSpanUsage(span *observability.Span, resp *agent.Response) {
	if span == nil || resp == nil {
		return
	}
	usage := resp.TurnUsage
	span.SetAttribute("response.length", len(resp.Content))
	span.SetAttribute("usage.input_tokens", usage.InputTokens)
	span.SetAttribute("usage.output_tokens", usage.OutputTokens)
	span.SetAttribute("usage.total_tokens", usage.TotalTokens)
	span.SetAttribute("usage.cost_usd", usage.CostUSD)
	span.SetAttribute("usage.llm_calls", resp.TurnLLMCalls)
	if usage.CacheReadInputTokens > 0 {
		span.SetAttribute("usage.cache_read_input_tokens", usage.CacheReadInputTokens)
	}
	if usage.CacheCreationInputTokens > 0 {
		span.SetAttribute("usage.cache_creation_input_tokens", usage.CacheCreationInputTokens)
	}
}

// resolveWeaveTraceID returns the root span's trace ID when the server has a
// tracer, else the trace ID the agent recorded for its turn span in
// resp.Metadata["trace_id"], else "".
func resolveWeaveTraceID(span *observability.Span, resp *agent.Response) string {
	if span != nil && span.TraceID != "" {
		return span.TraceID
	}
	if resp != nil && resp.Metadata != nil {
		if tid, ok := resp.Metadata["trace_id"].(string); ok {
			return tid
		}
	}
	return ""
}

// buildWeaveCostInfo builds CostInfo from the final LLM call's usage
// (resp.Usage), as Weave has always reported it. The root span records the
// whole turn's totals (recordWeaveSpanUsage).
func buildWeaveCostInfo(provider, model string, resp *agent.Response) *loomv1.CostInfo {
	var usage agent.Usage
	if resp != nil {
		usage = resp.Usage
	}
	return &loomv1.CostInfo{
		// Scalar cost sources cannot distinguish a recorded zero from unknown.
		TotalCostUsd:         usage.CostUSD,
		TotalCostUsdRecorded: usage.CostUSD != 0,
		LlmCost: &loomv1.LLMCost{
			Provider:                 provider,
			Model:                    model,
			InputTokens:              types.SafeInt32(usage.InputTokens),
			OutputTokens:             types.SafeInt32(usage.OutputTokens),
			CostUsd:                  usage.CostUSD,
			CacheReadInputTokens:     types.SafeInt32(usage.CacheReadInputTokens),
			CacheCreationInputTokens: types.SafeInt32(usage.CacheCreationInputTokens),
			CostEstimated:            usage.CostEstimated,
		},
	}
}

// buildExecutionMetadata fills ExecutionMetadata from the agent response and
// the measured request duration. llm_calls is Response.TurnLLMCalls, the
// calls TurnUsage sums; tool_executions is the turn's count.
func buildExecutionMetadata(resp *agent.Response, contextState *loomv1.ContextState, duration time.Duration) *loomv1.ExecutionMetadata {
	if resp == nil {
		return nil
	}
	toolExecs, ok := resp.Metadata["tool_executions"].(int)
	if !ok {
		toolExecs = len(resp.ToolExecutions)
	}
	var patternName string
	if contextState != nil {
		patternName = contextState.ActivePattern
	}
	return &loomv1.ExecutionMetadata{
		PatternName:     patternName,
		LlmCalls:        types.SafeInt32(resp.TurnLLMCalls),
		ToolExecutions:  types.SafeInt32(toolExecs),
		TotalDurationMs: duration.Milliseconds(),
	}
}
