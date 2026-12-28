// Copyright 2026 Teradata
// SPDX-License-Identifier: Apache-2.0

package agent

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"

	llmtypes "github.com/teradata-labs/loom/pkg/llm/types"
	"github.com/teradata-labs/loom/pkg/observability"
	"github.com/teradata-labs/loom/pkg/shuttle/builtin"
)

// Force a failed browser start and check the span through the actual executor,
// including the two ways a turn can resume without going through Chat.
func TestWebBrowseRecoveryTracer(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		_, _ = w.Write([]byte(`{"data":{"items":[]}}`))
	}))
	defer server.Close()
	t.Setenv("LOOM_WEB_BROWSE_ANCHOR_ENDPOINT", server.URL)
	t.Setenv(builtin.WebBrowseProviderEnv, "anchor")
	t.Setenv(builtin.AnchorAPIKeyEnv, "fake")
	call := llmtypes.ToolCall{ID: "browser-start", Name: "web_browse", Input: map[string]interface{}{"action": "start"}}
	newAgent := func(t *testing.T, sessions SessionStorage, log *recordingEventLog) *Agent {
		return newEventLogAgent(t, &scriptedLLM{steps: []func(context.Context) (*llmtypes.LLMResponse, error){
			toolCallStep(call),
			func(context.Context) (*llmtypes.LLMResponse, error) {
				return &llmtypes.LLMResponse{Content: "done"}, nil
			},
		}}, sessions, log, builtin.NewWebBrowseTool())
	}
	check := func(t *testing.T, tracer *observability.MockTracer) {
		t.Helper()
		span := tracer.GetSpanByName("web_browse.recovery")
		require.NotNil(t, span)
		require.Equal(t, "no_match", span.Attributes["outcome"])
	}
	t.Run("chat", func(t *testing.T) {
		a := newAgent(t, newSQLiteSessions(t), &recordingEventLog{})
		tracer := observability.NewMockTracer()
		WithTracer(tracer)(a)
		_, err := a.Chat(t.Context(), "browse-chat", "open browser")
		require.NoError(t, err)
		check(t, tracer)
	})
	t.Run("resume parked", func(t *testing.T) {
		script := append(formScript()[:1], mockLLMResponse{toolCalls: []llmtypes.ToolCall{call}}, mockLLMResponse{content: "done"})
		f := newFormFixture(t, nil, newFormTool(true), script)
		f.ag.RegisterTool(builtin.NewWebBrowseTool())
		tracer := observability.NewMockTracer()
		WithTracer(tracer)(f.ag)
		hr := parkForm(t, f, "browse-park")
		_, err := f.ag.ResumeChat(t.Context(), "browse-park", ParkDecision{
			RequestID: hr.ID, ItemIDs: paramKeys(hr), Approved: true,
			Answers: map[string]string{"c-form": `{"name":"example"}`},
		}, nil)
		require.NoError(t, err)
		check(t, tracer)
	})
	t.Run("resume after crash", func(t *testing.T) {
		log, sessions := &recordingEventLog{}, newSQLiteSessions(t)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		first := newEventLogAgent(t, &scriptedLLM{steps: []func(context.Context) (*llmtypes.LLMResponse, error){
			crashStep(cancel),
		}}, sessions, log, builtin.NewWebBrowseTool())
		_, err := first.Chat(ctx, "browse-crash", "open browser")
		require.Error(t, err)
		second := newAgent(t, sessions, log)
		tracer := observability.NewMockTracer()
		WithTracer(tracer)(second)
		_, err = second.ResumeSession(t.Context(), "browse-crash")
		require.NoError(t, err)
		check(t, tracer)
	})
}
