// Copyright 2026 Teradata
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
package postgres

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/teradata-labs/loom/pkg/agent"
	llmtypes "github.com/teradata-labs/loom/pkg/llm/types"
	"github.com/teradata-labs/loom/pkg/shuttle"
)

// stepsLLM returns its steps in order.
type stepsLLM struct {
	mu    sync.Mutex
	steps []func(ctx context.Context) (*llmtypes.LLMResponse, error)
	calls int
}

func (s *stepsLLM) Chat(ctx context.Context, _ []llmtypes.Message, _ []shuttle.Tool) (*llmtypes.LLMResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	i := s.calls
	s.calls++
	if i < len(s.steps) {
		return s.steps[i](ctx)
	}
	return &llmtypes.LLMResponse{Content: "done"}, nil
}
func (s *stepsLLM) Name() string  { return "pg-steps" }
func (s *stepsLLM) Model() string { return "pg-steps-v1" }

// pgClosingReply is a turn's last reply: words, the thinking that led to
// them, and a stop reason that is not the default.
func pgClosingReply(context.Context) (*llmtypes.LLMResponse, error) {
	return &llmtypes.LLMResponse{
		Content:    "resumed answer",
		Thinking:   "why this answer",
		StopReason: "max_tokens",
		Usage:      llmtypes.Usage{InputTokens: 50, OutputTokens: 25, TotalTokens: 75},
	}, nil
}

// askForTool asks a person before the named tool runs.
type askForTool struct{ tool string }

func (h askForTool) Matches(r shuttle.AdmissionRequest) bool { return r.ToolName == h.tool }
func (h askForTool) Evaluate(shuttle.AdmissionRequest) shuttle.Decision {
	return shuttle.Decision{Kind: shuttle.Ask}
}

// F11 on Postgres, under the caller's row-security context: the closing row
// of a resumed turn keeps the thinking text of the reply it was made from and
// why the provider ended it, as the closing row of a turn that ran through
// does. Both resume paths, read back from the messages table.
func TestResumedTurn_TheClosingRowKeepsItsThinkingAndStopReason_Postgres(t *testing.T) {
	f := newEventLogFixture(t)
	newSession := func(t *testing.T) (context.Context, string, *SessionStore, *agent.Config) {
		t.Helper()
		sessionID := "f11-sess-" + uuid.NewString()
		ctx := ContextWithUserID(context.Background(), "f11-user-"+uuid.NewString())
		t.Cleanup(func() {
			_, _ = f.admin.Exec(context.Background(), "DELETE FROM sessions WHERE id = $1", sessionID)
		})
		cfg := agent.DefaultConfig()
		cfg.PatternConfig = agent.DefaultPatternConfig()
		cfg.PatternConfig.UseLLMClassifier = false
		return ctx, sessionID, NewSessionStore(f.app, nil, zap.NewNop()), cfg
	}
	requireClosingRow := func(t *testing.T, ctx context.Context, sessions *SessionStore, sessionID string) {
		t.Helper()
		msgs, err := sessions.LoadMessages(ctx, sessionID)
		require.NoError(t, err, "the session's rows are readable by their owner")
		var row *agent.Message
		for i := len(msgs) - 1; i >= 0 && row == nil; i-- {
			if msgs[i].Role == "assistant" {
				row = &msgs[i]
			}
		}
		require.NotNil(t, row, "the session has no assistant row")
		require.Equal(t, "resumed answer", row.Content, "the newest assistant row is not the resumed turn's reply")
		require.Equal(t, "why this answer", row.Thinking, "the resumed turn's closing row lost its thinking text")
		require.Equal(t, "max_tokens", row.StopReason, "the resumed turn's closing row lost its stop reason")
	}

	t.Run("resumed after the process died", func(t *testing.T) {
		ctx, sessionID, sessions, cfg := newSession(t)
		turnCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		died := &stepsLLM{steps: []func(context.Context) (*llmtypes.LLMResponse, error){
			func(context.Context) (*llmtypes.LLMResponse, error) { cancel(); return nil, context.Canceled },
		}}
		first := agent.NewAgent(nil, died, agent.WithConfig(cfg), agent.WithName("f11-agent"),
			agent.WithMemory(agent.NewMemoryWithStore(sessions)), agent.WithEventLog(f.store))
		_, err := first.Chat(turnCtx, sessionID, "hello")
		require.Error(t, err, "the turn did not die; the test does not reach the resume")

		second := agent.NewAgent(nil, &stepsLLM{steps: []func(context.Context) (*llmtypes.LLMResponse, error){pgClosingReply}},
			agent.WithConfig(cfg), agent.WithName("f11-agent"),
			agent.WithMemory(agent.NewMemoryWithStore(sessions)), agent.WithEventLog(f.store))
		resp, err := second.ResumeSession(ctx, sessionID)
		require.NoError(t, err)
		require.Equal(t, "resumed answer", resp.Content)
		requireClosingRow(t, ctx, sessions, sessionID)
	})

	t.Run("resumed after a park", func(t *testing.T) {
		ctx, sessionID, sessions, cfg := newSession(t)
		requests := shuttle.NewInMemoryHumanRequestStore()
		llm := &stepsLLM{steps: []func(context.Context) (*llmtypes.LLMResponse, error){
			func(context.Context) (*llmtypes.LLMResponse, error) {
				return &llmtypes.LLMResponse{ToolCalls: []llmtypes.ToolCall{
					{ID: "c-write", Name: "export_csv", Input: map[string]interface{}{"v": "w"}},
				}}, nil
			},
			pgClosingReply,
		}}
		ag := agent.NewAgent(nil, llm, agent.WithConfig(cfg), agent.WithName("f11-agent"),
			agent.WithMemory(agent.NewMemoryWithStore(sessions)), agent.WithEventLog(f.store),
			agent.WithHITLPark(requests, 0, agent.NewProgressNotifier()),
			agent.WithAdmissionHooks(shuttle.NewChain([]shuttle.Hook{askForTool{tool: "export_csv"}}, nil, nil)))
		tool := &shuttle.MockTool{MockName: "export_csv", MockExecute: func(context.Context, map[string]interface{}) (*shuttle.Result, error) {
			return &shuttle.Result{Success: true, Data: "ok"}, nil
		}}
		ag.RegisterTool(tool)

		_, err := ag.Chat(ctx, sessionID, "go")
		var parked *agent.TurnParkedError
		require.True(t, errors.As(err, &parked), "the turn did not park; the test does not reach the resume: %v", err)
		reqs, err := requests.ListBySession(ctx, sessionID)
		require.NoError(t, err)
		require.Len(t, reqs, 1, "one parked request")
		items := make([]string, 0, len(reqs[0].Params))
		for k := range reqs[0].Params {
			items = append(items, k)
		}

		resp, err := ag.ResumeChat(ctx, sessionID, agent.ParkDecision{RequestID: reqs[0].ID, ItemIDs: items, Approved: true}, nil)
		require.NoError(t, err)
		require.Equal(t, "resumed answer", resp.Content)
		require.Equal(t, 1, tool.ExecuteCount, "the approved call ran once")
		requireClosingRow(t, ctx, sessions, sessionID)
	})
}
