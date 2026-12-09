// Copyright © 2026 Teradata Corporation - All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package agent

// The closing row of a turn keeps the thinking text of the reply it was made
// from and why the provider ended it. A turn that was parked and resumed
// (ResumeChat), or resumed after the process died (ResumeSession), closes with
// the same row as a turn that ran through (Chat). These tests read the row
// back from the store, not from the session in memory.

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	llmtypes "github.com/teradata-labs/loom/pkg/llm/types"
	"github.com/teradata-labs/loom/pkg/shuttle"
)

// closingReplyStep is a turn's last reply: words, the thinking that led to
// them, and a stop reason that is not the default.
func closingReplyStep() func(context.Context) (*llmtypes.LLMResponse, error) {
	return func(context.Context) (*llmtypes.LLMResponse, error) {
		return &llmtypes.LLMResponse{
			Content:    "resumed answer",
			Thinking:   "why this answer",
			StopReason: "max_tokens",
			Usage:      llmtypes.Usage{InputTokens: 50, OutputTokens: 25, TotalTokens: 75},
		}, nil
	}
}

// storedClosingRow is the session's newest assistant row, as the store holds it.
func storedClosingRow(t *testing.T, sessions *SessionStore, sessionID string) Message {
	t.Helper()
	msgs, err := sessions.LoadMessages(context.Background(), sessionID)
	require.NoError(t, err, "the session's rows must load")
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role == "assistant" {
			return msgs[i]
		}
	}
	t.Fatal("the session has no assistant row")
	return Message{}
}

func TestResumeSession_TheClosingRowKeepsItsThinkingAndStopReason(t *testing.T) {
	recorder := &recordingEventLog{}
	sessions := newSQLiteSessions(t)

	turnCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	first := newEventLogAgent(t, &scriptedLLM{steps: []func(context.Context) (*llmtypes.LLMResponse, error){crashStep(cancel)}},
		sessions, recorder)
	_, err := first.Chat(turnCtx, "s-f11-crash", "hello")
	require.Error(t, err, "the turn did not die; the test does not reach the resume")

	second := newEventLogAgent(t, &scriptedLLM{steps: []func(context.Context) (*llmtypes.LLMResponse, error){closingReplyStep()}},
		sessions, recorder)
	resp, err := second.ResumeSession(context.Background(), "s-f11-crash")
	require.NoError(t, err)
	require.Equal(t, "resumed answer", resp.Content)

	row := storedClosingRow(t, sessions, "s-f11-crash")
	require.Equal(t, "resumed answer", row.Content, "the newest assistant row is not the resumed turn's reply")
	assert.Equal(t, "why this answer", row.Thinking, "the resumed turn's closing row lost its thinking text")
	assert.Equal(t, "max_tokens", row.StopReason, "the resumed turn's closing row lost its stop reason")
}

func TestResumeChat_TheClosingRowKeepsItsThinkingAndStopReason(t *testing.T) {
	sessions := newSQLiteSessions(t)
	cfg := DefaultConfig()
	cfg.PatternConfig = DefaultPatternConfig()
	cfg.PatternConfig.UseLLMClassifier = false
	requests := shuttle.NewInMemoryHumanRequestStore()
	llm := &scriptedLLM{steps: []func(context.Context) (*llmtypes.LLMResponse, error){
		toolCallStep(llmtypes.ToolCall{ID: "c-write", Name: "export_csv", Input: map[string]interface{}{"v": "w"}}),
		closingReplyStep(),
	}}
	ag := NewAgent(&mockBackend{}, llm, WithConfig(cfg), WithMemory(NewMemoryWithStore(sessions)),
		WithHITLPark(requests, 0, NewProgressNotifier()),
		WithAdmissionHooks(shuttle.NewChain([]shuttle.Hook{scopedAskHook{tool: "export_csv"}}, nil, nil)))
	tool := &countingTool{name: "export_csv"}
	ag.RegisterTool(tool)
	f := &parkFixture{ag: ag, store: requests, sessions: sessions, tools: map[string]*countingTool{"export_csv": tool}}

	_, err := ag.Chat(context.Background(), "s-f11-park", "go")
	var parked *TurnParkedError
	require.True(t, errors.As(err, &parked), "the turn did not park; the test does not reach the resume: %v", err)
	hr := f.pendingParked(t, "s-f11-park")

	resp, err := ag.ResumeChat(context.Background(), "s-f11-park", ParkDecision{
		RequestID: hr.ID, ItemIDs: paramKeys(hr), Approved: true,
	}, nil)
	require.NoError(t, err)
	require.Equal(t, "resumed answer", resp.Content)
	require.Equal(t, int64(1), int64(tool.runs.Load()), "the approved call ran once")

	row := storedClosingRow(t, sessions, "s-f11-park")
	require.Equal(t, "resumed answer", row.Content, "the newest assistant row is not the resumed turn's reply")
	assert.Equal(t, "why this answer", row.Thinking, "the resumed turn's closing row lost its thinking text")
	assert.Equal(t, "max_tokens", row.StopReason, "the resumed turn's closing row lost its stop reason")
}
