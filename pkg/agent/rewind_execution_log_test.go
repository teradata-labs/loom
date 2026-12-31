// Copyright 2026 Teradata
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
package agent

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/teradata-labs/loom/pkg/eventlog"
	llmtypes "github.com/teradata-labs/loom/pkg/llm/types"
)

// A rewind and the execution log.
//
// A rewind frees the turn numbers of the turns it removes, and the turn that
// comes next takes the first of them. ResumeSession decides whether a
// recorded model response answers the turn a session ends in by that number.
// So the steps recorded for an undone turn leave with the turn, and the steps
// recorded for the turns that remain stay: a call of theirs whose outcome is
// unknown must still stop a resume.

func rewindLogRig(t *testing.T) (*Agent, *recordingEventLog, *crashingTool, *scriptedLLM) {
	t.Helper()
	recorder := &recordingEventLog{}
	tool := &crashingTool{}
	llm := &scriptedLLM{}
	return newEventLogAgent(t, llm, newSQLiteSessions(t), recorder, tool), recorder, tool, llm
}

func crashyCall(id string) []llmtypes.ToolCall {
	return []llmtypes.ToolCall{{ID: id, Name: "crashy", Input: map[string]interface{}{"n": 1}}}
}

func recordedCall(t *testing.T, id string) []byte {
	t.Helper()
	payload, err := json.Marshal(LLMResponse{Content: "running it", ToolCalls: crashyCall(id)})
	require.NoError(t, err)
	return payload
}

func stepsLeft(t *testing.T, log eventlog.EventLogStore, sessionID string) map[int]bool {
	t.Helper()
	events, err := log.LoadEvents(context.Background(), sessionID)
	require.NoError(t, err)
	steps := map[int]bool{}
	for _, e := range events {
		steps[e.StepIndex] = true
	}
	return steps
}

// A turn dies after its response, one tool call, is recorded and before the
// call runs. The host undoes the turn. The next turn takes its number and
// dies before its first model call is recorded. A resume of that turn asks
// the model: the undone turn's call is not its answer and does not run.
func TestRewind_AnUndoneTurnsRecordedCallIsNotRunForTheTurnThatTakesItsNumber(t *testing.T) {
	ag, recorder, tool, llm := rewindLogRig(t)
	ctx := context.Background()
	const sid = "s-rewind-replay"
	sess := ag.memory.GetOrCreateSessionWithAgent(ctx, sid, ag.config.Name, "")
	ag.appendMessage(ctx, sess, Message{Role: "user", Content: "first"}, true)
	ag.appendMessage(ctx, sess, Message{Role: "assistant", Content: "ok"}, false)

	ag.appendMessage(ctx, sess, Message{Role: "user", Content: "run crashy"}, true)
	undoneTurn := lastMessageTurn(sess)
	recordLLMResponse(t, recorder, sid, 0, undoneTurn, recordedCall(t, "c1"))

	undone, err := ag.RewindSession(ctx, sid, 1)
	require.NoError(t, err)
	require.Equal(t, 1, undone)
	require.Empty(t, stepsLeft(t, recorder, sid), "the undone turn's recorded step outlived the turn")

	sess = ag.memory.GetOrCreateSessionWithAgent(ctx, sid, ag.config.Name, "")
	ag.appendMessage(ctx, sess, Message{Role: "user", Content: "a different request"}, true)
	require.Equal(t, undoneTurn, lastMessageTurn(sess), "fixture: the next turn takes the undone turn's number")

	resp, err := ag.ResumeSession(ctx, sid)
	require.NoError(t, err)
	require.Equal(t, "done", resp.Content)
	require.Zero(t, tool.calls, "the undone turn's recorded call ran as the answer to the turn that took its number")
	require.Equal(t, 1, llm.calls, "the model was not asked for the new turn's answer")
}

// A turn that died with a call started and no result recorded is undone. Its
// steps go with it, so they do not refuse the resume of a later turn of the
// session as a batch that was never saved.
func TestRewind_AnUndoneTurnThatDiedMidBatchDoesNotRefuseALaterResume(t *testing.T) {
	ag, recorder, tool, llm := rewindLogRig(t)
	ctx := context.Background()
	const sid = "s-rewind-midbatch"
	sess := ag.memory.GetOrCreateSessionWithAgent(ctx, sid, ag.config.Name, "")
	ag.appendMessage(ctx, sess, Message{Role: "user", Content: "run crashy"}, true)
	ag.appendMessage(ctx, sess, Message{Role: "assistant", Content: "running it", ToolCalls: crashyCall("c1")}, false)
	recordLLMResponse(t, recorder, sid, 0, lastMessageTurn(sess), recordedCall(t, "c1"))
	require.NoError(t, recorder.RecordIntent(ctx, sid, 0, 0, eventlog.EventToolCallIntent, "c1", []byte(`{"tool_name":"crashy"}`)))

	undone, err := ag.RewindSession(ctx, sid, 1)
	require.NoError(t, err)
	require.Equal(t, 1, undone)

	sess = ag.memory.GetOrCreateSessionWithAgent(ctx, sid, ag.config.Name, "")
	ag.appendMessage(ctx, sess, Message{Role: "user", Content: "a different request"}, true)

	resp, err := ag.ResumeSession(ctx, sid)
	require.NoError(t, err)
	require.Equal(t, "done", resp.Content)
	require.Zero(t, tool.calls)
	require.Equal(t, 1, llm.calls)
}

// The turn under the undone one started a call whose outcome is unknown. Its
// step is not the undone turn's and is kept: a resume still stops on that
// call for an operator, and does not run it.
func TestRewind_AStepOfATurnThatRemainsIsKept(t *testing.T) {
	ag, recorder, tool, _ := rewindLogRig(t)
	ctx := context.Background()
	const sid = "s-rewind-kept"
	sess := ag.memory.GetOrCreateSessionWithAgent(ctx, sid, ag.config.Name, "")
	ag.appendMessage(ctx, sess, Message{Role: "user", Content: "run crashy"}, true)
	ag.appendMessage(ctx, sess, Message{Role: "assistant", Content: "running it", ToolCalls: crashyCall("c1")}, false)
	recordLLMResponse(t, recorder, sid, 0, lastMessageTurn(sess), recordedCall(t, "c1"))
	require.NoError(t, recorder.RecordIntent(ctx, sid, 0, 0, eventlog.EventToolCallIntent, "c1", []byte(`{"tool_name":"crashy"}`)))

	// A later turn began above it and died after its own response was recorded.
	ag.appendMessage(ctx, sess, Message{Role: "user", Content: "a later turn"}, true)
	recordLLMResponse(t, recorder, sid, 1, lastMessageTurn(sess), recordedCall(t, "c2"))

	undone, err := ag.RewindSession(ctx, sid, 1)
	require.NoError(t, err)
	require.Equal(t, 1, undone)
	require.Equal(t, map[int]bool{0: true}, stepsLeft(t, recorder, sid), "only the undone turn's step is removed")

	_, err = ag.ResumeSession(ctx, sid)
	var gap *ExecutionGap
	require.True(t, errors.As(err, &gap), "resume = %v, want an ExecutionGap for c1", err)
	require.Equal(t, "c1", gap.ToolUseID)
	require.Zero(t, tool.calls, "a call whose outcome is unknown was run again")
}

// A step recorded without the turn it answers (a loom from before the turn
// was recorded) cannot be placed, so a rewind keeps it. ResumeSession never
// replays such a step, so its call does not run for the turn that comes next.
func TestRewind_AStepWithNoTurnRecordedIsKeptAndIsNotReplayed(t *testing.T) {
	ag, recorder, tool, _ := rewindLogRig(t)
	ctx := context.Background()
	const sid = "s-rewind-noturn"
	sess := ag.memory.GetOrCreateSessionWithAgent(ctx, sid, ag.config.Name, "")
	ag.appendMessage(ctx, sess, Message{Role: "user", Content: "run crashy"}, true)
	require.NoError(t, recorder.RecordIntent(ctx, sid, 0, 0, eventlog.EventLLMCallIntent, "", []byte(`{"model":"test"}`)))
	require.NoError(t, recorder.RecordResult(ctx, sid, 0, 0, eventlog.EventLLMCallResult, "", recordedCall(t, "c1")))

	undone, err := ag.RewindSession(ctx, sid, 1)
	require.NoError(t, err)
	require.Equal(t, 1, undone)
	require.Equal(t, map[int]bool{0: true}, stepsLeft(t, recorder, sid))

	sess = ag.memory.GetOrCreateSessionWithAgent(ctx, sid, ag.config.Name, "")
	ag.appendMessage(ctx, sess, Message{Role: "user", Content: "a different request"}, true)

	_, err = ag.ResumeSession(ctx, sid)
	require.NoError(t, err)
	require.Zero(t, tool.calls, "a step with no turn recorded was replayed")
}
