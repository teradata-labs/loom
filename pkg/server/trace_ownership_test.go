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

// Cross-user isolation of the local GetTrace store (#601): a stored trace
// belongs to the caller whose request produced it, and GetTrace applies the
// same per-user rule as the session RPCs. A foreign trace is indistinguishable
// from a trace that does not exist.
package server

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/agent"
	llmtypes "github.com/teradata-labs/loom/pkg/llm/types"
	"github.com/teradata-labs/loom/pkg/observability"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// weaveAs runs one unary Weave turn as user and returns the trace ID of its
// server.Weave span.
func weaveAs(t *testing.T, user string) (*MultiAgentServer, string) {
	t.Helper()
	ag := createTestAgent()
	srv := NewMultiAgentServer(map[string]*agent.Agent{"agent-1": ag}, nil)
	tracer := observability.NewMockTracer()
	srv.SetTracer(tracer)

	_, err := srv.Weave(ctxFor(user), &loomv1.WeaveRequest{Query: "hello"})
	require.NoError(t, err)

	span := tracer.GetSpanByName("server.Weave")
	require.NotNil(t, span, "Weave recorded no server.Weave span")
	require.NotEmpty(t, span.TraceID)
	return srv, span.TraceID
}

// TestGetTraceForeignTraceIsNotFound is the repro of #601: user A runs an
// agent, user B asks for A's trace ID. B gets NotFound with the same message
// as an unknown ID; A still gets the trace.
func TestGetTraceForeignTraceIsNotFound(t *testing.T) {
	srv, traceID := weaveAs(t, "user-a")

	_, err := srv.GetTrace(ctxFor("user-b"), &loomv1.GetTraceRequest{TraceId: traceID})
	require.Error(t, err, "user-b read user-a's trace")
	assert.Equal(t, codes.NotFound, status.Code(err))

	assert.Equal(t, fmt.Sprintf("trace %q not found", traceID), status.Convert(err).Message(),
		"a foreign trace must read exactly like an unknown one")

	got, err := srv.GetTrace(ctxFor("user-a"), &loomv1.GetTraceRequest{TraceId: traceID})
	require.NoError(t, err, "the owner lost access to their own trace")
	assert.Equal(t, traceID, got.GetId())
	assert.NotEmpty(t, got.GetSpans())
}

// TestGetTraceForeignErrorTraceIsNotFound covers the Weave error path: a
// turn whose agent call fails still records its server.Weave span, owned by
// the caller.
func TestGetTraceForeignErrorTraceIsNotFound(t *testing.T) {
	ag := createTestAgentWithLLM(&mockLLMProvider{shouldError: true, errorMsg: "llm unavailable"})
	srv := NewMultiAgentServer(map[string]*agent.Agent{"agent-1": ag}, nil)
	tracer := observability.NewMockTracer()
	srv.SetTracer(tracer)

	_, err := srv.Weave(ctxFor("user-a"), &loomv1.WeaveRequest{Query: "hello"})
	require.Error(t, err, "the turn was expected to fail")
	span := tracer.GetSpanByName("server.Weave")
	require.NotNil(t, span, "the failed turn recorded no server.Weave span")
	require.Equal(t, observability.StatusError, span.Status.Code, "the span is not the error-path span")

	_, err = srv.GetTrace(ctxFor("user-b"), &loomv1.GetTraceRequest{TraceId: span.TraceID})
	assert.Equal(t, codes.NotFound, status.Code(err), "user-b read user-a's error trace")
	_, err = srv.GetTrace(ctxFor("user-a"), &loomv1.GetTraceRequest{TraceId: span.TraceID})
	require.NoError(t, err, "the owner lost access to their error trace")
}

// TestResumeSessionTraceIsOwned covers the second producer: the
// server.ResumeSession span is owned by the caller that resumed the session.
func TestResumeSessionTraceIsOwned(t *testing.T) {
	stores := newResumeStores(t)
	probe := &resumeProbeTool{}
	// The crashed turn runs as user-a, so the stored session is user-a's.
	ctx, cancel := context.WithCancel(ctxFor("user-a"))
	crashLLM := &resumeLLM{cancel: cancel, script: []*llmtypes.LLMResponse{
		{ToolCalls: []llmtypes.ToolCall{{ID: "call-1", Name: "probe", Input: map[string]interface{}{}}}},
		nil,
	}}
	_, err := stores.agent(crashLLM, probe).Chat(ctx, "s-owned", "probe it")
	cancel()
	require.Error(t, err)

	srv := stores.server(t, stores.agent(&resumeLLM{}, probe))
	tracer := observability.NewMockTracer()
	srv.SetTracer(tracer)

	_, err = srv.ResumeSession(ctxFor("user-a"), &loomv1.ResumeSessionRequest{SessionId: "s-owned"})
	require.NoError(t, err)
	span := tracer.GetSpanByName("server.ResumeSession")
	require.NotNil(t, span, "no server span for the resume")

	_, err = srv.GetTrace(ctxFor("user-b"), &loomv1.GetTraceRequest{TraceId: span.TraceID})
	assert.Equal(t, codes.NotFound, status.Code(err), "user-b read user-a's resume trace")
	_, err = srv.GetTrace(ctxFor("user-a"), &loomv1.GetTraceRequest{TraceId: span.TraceID})
	require.NoError(t, err, "the resuming caller lost access to its trace")
}

// TestGetTraceOwnerFollowsTenancyMode checks the trace rule against the
// session rule (ownerAccessibleBy) in both tenancy modes.
func TestGetTraceOwnerFollowsTenancyMode(t *testing.T) {
	tests := []struct {
		name    string
		enforce bool
		owner   string // identity of the request that produced the trace
		caller  string
		want    codes.Code
	}{
		{"single-tenant: owner", false, "user-a", "user-a", codes.OK},
		{"single-tenant: other user", false, "user-a", "user-b", codes.NotFound},
		{"single-tenant: anonymous caller", false, "user-a", "", codes.OK},
		{"single-tenant: unowned trace", false, "", "user-b", codes.OK},
		{"enforced: owner", true, "user-a", "user-a", codes.OK},
		{"enforced: other user", true, "user-a", "user-b", codes.NotFound},
		{"enforced: anonymous caller", true, "user-a", "", codes.NotFound},
		{"enforced: unowned trace", true, "", "user-b", codes.NotFound},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := newTestServerWithTracer(t)
			srv.SetEnforceSessionOwnership(tt.enforce)
			srv.RecordTraceSpanContext(ctxFor(tt.owner), &observability.Span{
				TraceID: "trace-1", SpanID: "span-1", Name: "server.Weave",
				Attributes: map[string]interface{}{},
			})

			_, err := srv.GetTrace(ctxFor(tt.caller), &loomv1.GetTraceRequest{TraceId: "trace-1"})
			assert.Equal(t, tt.want, status.Code(err))
		})
	}
}

// TestRecordTraceSpanKeepsTraceOwner checks that a span recorded under a
// different identity does not join an existing trace: the trace's owner is
// fixed by its first span, so another caller's content cannot reach it.
func TestRecordTraceSpanKeepsTraceOwner(t *testing.T) {
	srv := newTestServerWithTracer(t)
	span := func(id string) *observability.Span {
		return &observability.Span{TraceID: "trace-1", SpanID: id, Attributes: map[string]interface{}{}}
	}

	srv.RecordTraceSpanContext(ctxFor("user-a"), span("a-1"))
	srv.RecordTraceSpanContext(ctxFor("user-b"), span("b-1"))
	srv.RecordTraceSpanContext(ctxFor("user-a"), span("a-2"))

	got, err := srv.GetTrace(ctxFor("user-a"), &loomv1.GetTraceRequest{TraceId: "trace-1"})
	require.NoError(t, err)
	ids := make([]string, 0, len(got.GetSpans()))
	for _, s := range got.GetSpans() {
		ids = append(ids, s.GetId())
	}
	assert.Equal(t, []string{"a-1", "a-2"}, ids)

	_, err = srv.GetTrace(ctxFor("user-b"), &loomv1.GetTraceRequest{TraceId: "trace-1"})
	assert.Equal(t, codes.NotFound, status.Code(err))
}

// TestRecordTraceSpanWithoutContextIsUnowned checks the context-free
// RecordTraceSpan, kept for existing callers: its traces have no owner, so
// they follow the rule for unowned sessions.
func TestRecordTraceSpanWithoutContextIsUnowned(t *testing.T) {
	srv := newTestServerWithTracer(t)
	srv.RecordTraceSpan(&observability.Span{TraceID: "legacy", SpanID: "s", Attributes: map[string]interface{}{}})

	// Single-tenant: an unowned trace stays readable, as before #601.
	_, err := srv.GetTrace(ctxFor("user-b"), &loomv1.GetTraceRequest{TraceId: "legacy"})
	require.NoError(t, err)

	// Enforced: an unowned trace is readable by nobody.
	srv.SetEnforceSessionOwnership(true)
	_, err = srv.GetTrace(ctxFor("user-b"), &loomv1.GetTraceRequest{TraceId: "legacy"})
	assert.Equal(t, codes.NotFound, status.Code(err))
}
