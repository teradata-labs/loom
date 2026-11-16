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
package agent

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/teradata-labs/loom/pkg/eventlog"
	llmtypes "github.com/teradata-labs/loom/pkg/types"
)

// A crash resume (ResumeSession) is an entry into the conversation loop that
// holds the session, so it starts from a current copy of the session and
// counts one turn. Object a resumes with a copy from before b's turn: it must
// see b's turn. Object b then takes a turn: it must see the resumed turn.
func TestResumeSession_CountsItsTurnAndStartsFromACurrentCopy(t *testing.T) {
	store := turnStore(t)
	a, llmA, b, llmB := twoObjects(t, store)
	ctx := context.Background()

	_, err := a.Chat(ctx, "s1", "one")
	require.NoError(t, err, "turn one on a")
	_, err = b.Chat(ctx, "s1", "two")
	require.NoError(t, err, "turn two on b")
	before, err := store.TurnCount(ctx, "s1")
	require.NoError(t, err, "read the turn count")

	// The process died after it stored the person's words of the next turn.
	require.NoError(t, store.SaveMessage(ctx, "s1", &Message{Role: "user", Content: "crashed"}, true), "store the crashed turn's words")

	_, err = a.ResumeSession(ctx, "s1")
	require.NoError(t, err, "the crash resume")
	seen := llmA.lastCall()
	assert.Contains(t, seen, "reply to two", "the resume ran on a's copy from before b's turn")
	assert.Contains(t, seen, "crashed", "the resume must answer the crashed turn")

	after, err := store.TurnCount(ctx, "s1")
	require.NoError(t, err, "read the turn count")
	assert.Equal(t, before+1, after, "the crash resume must count one turn")

	_, err = b.Chat(ctx, "s1", "three")
	require.NoError(t, err, "turn three on b")
	assert.Contains(t, llmB.lastCall(), "reply to crashed", "b kept a copy from before the resumed turn")
}

// A crash resume that is refused changes nothing in the session, so it does
// not count a turn: other agent objects keep their copy. Here the last turn
// finished, so there is nothing to resume.
func TestResumeSession_ARefusedResumeCountsNoTurn(t *testing.T) {
	store := turnStore(t)
	a, _, _, _ := twoObjects(t, store)
	ctx := context.Background()

	_, err := a.Chat(ctx, "s1", "one")
	require.NoError(t, err, "turn one on a")
	before, err := store.TurnCount(ctx, "s1")
	require.NoError(t, err, "read the turn count")

	_, err = a.ResumeSession(ctx, "s1")
	require.Error(t, err, "a session whose last turn finished has nothing to resume")
	assert.True(t, errors.Is(err, ErrNothingParked) || errors.Is(err, ErrNotParkedTail),
		"the refusal says there is nothing to resume: %v", err)

	after, err := store.TurnCount(ctx, "s1")
	require.NoError(t, err, "read the turn count")
	assert.Equal(t, before, after, "a refused resume must not count a turn")
}

// A crash resume that stops at an ExecutionGap (a call whose intent is
// recorded and whose result is not) before it writes a row of the batch
// changes nothing in the session, so it does not count a turn either.
func TestResumeSession_AGapBeforeAnyWriteCountsNoTurn(t *testing.T) {
	store := turnStore(t)
	log := &recordingEventLog{}
	cfg := DefaultConfig()
	cfg.PatternConfig = DefaultPatternConfig()
	cfg.PatternConfig.UseLLMClassifier = false
	ag := NewAgent(&mockBackend{}, &mockSimpleLLM{}, WithConfig(cfg), WithMemory(NewMemoryWithStore(store)), WithEventLog(log))
	tool := &crashingTool{}
	ag.tools.Register(tool)
	ctx := context.Background()

	sess := ag.memory.GetOrCreateSessionWithAgent(ctx, "s-gap-turns", ag.config.Name, "")
	ag.appendMessage(ctx, sess, Message{Role: "user", Content: "run crashy"}, true)
	ag.appendMessage(ctx, sess, Message{Role: "assistant",
		ToolCalls: []llmtypes.ToolCall{{ID: "c1", Name: "crashy", Input: map[string]interface{}{}}}}, false)
	recordTailBatch(t, log, sess, 0)
	require.NoError(t, log.RecordIntent(ctx, sess.ID, 0, 0, eventlog.EventToolCallIntent, "c1", []byte(`{"tool_name":"crashy"}`)), "record the call's intent")
	before, err := store.TurnCount(ctx, sess.ID)
	require.NoError(t, err, "read the turn count")

	_, err = ag.ResumeSession(ctx, sess.ID)
	var gap *ExecutionGap
	require.ErrorAs(t, err, &gap, "the resume stops at the gap")
	assert.Zero(t, tool.calls, "the call of unknown outcome is not run again")

	after, err := store.TurnCount(ctx, sess.ID)
	require.NoError(t, err, "read the turn count")
	assert.Equal(t, before, after, "a resume that stops at a gap before any write must not count a turn")
}
