// Copyright 2026 Teradata
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package agent

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/llm"
	"github.com/teradata-labs/loom/pkg/observability"
	"github.com/teradata-labs/loom/pkg/shuttle"
)

// The automatic fold switch (Config.DisableAutoFold,
// memory_compression.disable_auto_fold). Each test runs the same session with
// the switch on (the default) and off, so the "on" rows pin that the switch
// changes nothing when it is not set.

// switchAgent is an agent over a session store with the small window
// foldingAgent uses, with the automatic fold on or off.
func switchAgent(t *testing.T, model LLMProvider, disable bool, opts ...Option) *Agent {
	t.Helper()
	ag, _ := switchAgentStore(t, model, disable, opts...)
	return ag
}

// switchAgentStore is switchAgent with the session store it runs on, for a
// test that reads the stored rows.
func switchAgentStore(t *testing.T, model LLMProvider, disable bool, opts ...Option) (*Agent, *SessionStore) {
	t.Helper()
	store, err := NewSessionStore(filepath.Join(t.TempDir(), "s.db"), observability.NewNoOpTracer())
	require.NoError(t, err, "the session store did not open")
	t.Cleanup(func() { _ = store.Close() })
	cfg := DefaultConfig()
	cfg.PatternConfig = DefaultPatternConfig()
	cfg.PatternConfig.UseLLMClassifier = false
	cfg.MaxContextTokens = 12000
	cfg.ReservedOutputTokens = 2000
	cfg.MaxIterations = 100
	cfg.MaxTurns = 200
	cfg.MaxToolExecutions = 100
	cfg.DisableAutoFold = disable
	ag := NewAgent(&mockBackend{}, model, append([]Option{WithConfig(cfg), WithMemory(NewMemoryWithStore(store))}, opts...)...)
	ag.RegisterTool(&shuttle.MockTool{
		MockName: "step",
		MockExecute: func(context.Context, map[string]interface{}) (*shuttle.Result, error) {
			return &shuttle.Result{Success: true, Data: "ok"}, nil
		},
	})
	return ag, store
}

// growPastTheMark adds settled tool traffic to the session until its past is
// over the start mark, and ends it with an assistant row of text so that no
// step is in flight. It returns the session's memory.
func growPastTheMark(t *testing.T, ag *Agent, sessionID string) *SegmentedMemory {
	t.Helper()
	segMem := growSettledTraffic(t, ag, sessionID, 40)
	require.True(t, segMem.NeedsFold(), "the session is not past the start mark; the test does not reach the fold")
	return segMem
}

// growSettledTraffic adds calls settled tool calls with large results to the
// session and ends it with an assistant row of text so that no step is in
// flight. Each call and its result are about 2,400 bytes: about 1,200 tokens
// by the cheap byte bound and about half that by the tokenizer. It returns
// the session's memory.
func growSettledTraffic(t *testing.T, ag *Agent, sessionID string, calls int) *SegmentedMemory {
	t.Helper()
	ctx := context.Background()
	sess := ag.memory.GetOrCreateSessionWithAgent(ctx, sessionID, ag.config.Name, "")
	rows := strings.Repeat("id=12345 name=widget qty=7 status=open\n", 60)
	for i := 0; i < calls; i++ {
		id := fmt.Sprintf("r%d", i)
		ag.appendMessage(ctx, sess, Message{Role: "assistant", ToolCalls: []ToolCall{{ID: id, Name: "step"}}}, false)
		ag.appendMessage(ctx, sess, Message{Role: "tool", ToolUseID: id, Content: rows}, false)
	}
	ag.appendMessage(ctx, sess, Message{Role: "assistant", Content: "every table is read"}, false)
	segMem, ok := sess.SegmentedMem.(*SegmentedMemory)
	require.True(t, ok, "the session has no segmented memory")
	return segMem
}

// servedWindowAgent is an agent with the automatic fold off whose memory
// budgets against the 200,000 default (no max_context_tokens) and whose
// model is served with a 12,000-token window (max_model_context_tokens): the
// agent of an operator who states only the served window.
func servedWindowAgent(t *testing.T, model LLMProvider) *Agent {
	t.Helper()
	store, err := NewSessionStore(filepath.Join(t.TempDir(), "s.db"), observability.NewNoOpTracer())
	require.NoError(t, err, "the session store did not open")
	t.Cleanup(func() { _ = store.Close() })
	cfg := DefaultConfig()
	cfg.PatternConfig = DefaultPatternConfig()
	cfg.PatternConfig.UseLLMClassifier = false
	cfg.MaxModelContextTokens = 12000
	cfg.ReservedOutputTokens = 2000
	cfg.MaxIterations = 100
	cfg.MaxTurns = 200
	cfg.MaxToolExecutions = 100
	cfg.DisableAutoFold = true
	ag := NewAgent(&mockBackend{}, model, WithConfig(cfg), WithMemory(NewMemoryWithStore(store)))
	ag.RegisterTool(&shuttle.MockTool{
		MockName: "step",
		MockExecute: func(context.Context, map[string]interface{}) (*shuttle.Result, error) {
			return &shuttle.Result{Success: true, Data: "ok"}, nil
		},
	})
	return ag
}

// growBetweenTheMarks adds settled tool traffic to the session until its
// estimate is over the start mark a relief pass uses after a refusal (the
// mark lowered by pressureRecoveryPenalty) and still under the start mark
// itself, so no fold arms. It ends with an assistant row of text so that no
// step is in flight, and returns the session's memory.
func growBetweenTheMarks(t *testing.T, ag *Agent, sessionID string) *SegmentedMemory {
	t.Helper()
	ctx := context.Background()
	sess := ag.memory.GetOrCreateSessionWithAgent(ctx, sessionID, ag.config.Name, "")
	segMem, ok := sess.SegmentedMem.(*SegmentedMemory)
	require.True(t, ok, "the session has no segmented memory")
	marks := func() (relief, start int) {
		segMem.mu.Lock()
		defer segMem.mu.Unlock()
		return segMem.startMarkLocked(pressureRecoveryPenalty), segMem.startMarkLocked(0)
	}
	relief, start := marks()
	require.Less(t, relief, start, "the refusal does not lower the start mark; the fixture has no room between the marks")
	rows := strings.Repeat("id=12345 name=widget qty=7 status=open\n", 10)
	for i := 0; segMem.estimate() < relief+(start-relief)/2; i++ {
		require.Less(t, i, 500, "the session never reached the relief pass's start mark")
		id := fmt.Sprintf("u%d", i)
		ag.appendMessage(ctx, sess, Message{Role: "assistant", ToolCalls: []ToolCall{{ID: id, Name: "step"}}}, false)
		ag.appendMessage(ctx, sess, Message{Role: "tool", ToolUseID: id, Content: rows}, false)
	}
	ag.appendMessage(ctx, sess, Message{Role: "assistant", Content: "every table is read"}, false)
	estimate := segMem.estimate()
	require.GreaterOrEqual(t, estimate, relief, "the session is under the relief pass's start mark")
	require.Less(t, estimate, start, "the session is over the start mark; a fold would arm")
	require.False(t, segMem.NeedsFold(), "a fold would arm; the test does not reach the relief pass alone")
	return segMem
}

// A session past the start mark arms a fold on its next call. With the switch
// off it does not: no request the provider receives carries the fold ask, and
// the summary stays as it was.
func TestAutoFoldSwitch_AtTheMark(t *testing.T) {
	tests := []struct {
		name      string
		disable   bool
		wantFolds int
	}{
		{name: "on (default): the next call is a fold call", disable: false, wantFolds: 1},
		{name: "off: no fold is armed", disable: true, wantFolds: 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			model := &foldingStream{}
			ag := switchAgent(t, model, tt.disable)
			_, err := ag.Chat(ctx, "s-mark", "do the long job")
			require.NoError(t, err, "the first turn failed")
			segMem := growPastTheMark(t, ag, "s-mark")

			resp, err := ag.Chat(ctx, "s-mark", "next")
			require.NoError(t, err, "the turn past the mark failed")
			assert.Equal(t, "final answer", resp.Content, "the turn did not end with the model's answer")

			asks := 0
			for _, sent := range model.sent {
				for _, m := range sent {
					if strings.Contains(m.Content, "Context maintenance: summarise the work so far") {
						asks++
					}
				}
			}
			assert.Equal(t, tt.wantFolds, asks, "requests that carry the fold ask")
			assert.Equal(t, tt.wantFolds, model.folds, "fold replies the provider gave")
			assert.Equal(t, tt.wantFolds, segMem.summary.n, "summary version after the turn")
		})
	}
}

// The failed-round cap (max_failed_fold_rounds) limits how often a fold is
// asked for again after unusable replies. With the switch off no fold is
// asked for, so the cap has nothing to count: whatever its value, the provider
// gets no fold ask and the turn has no fold event in its trace.
func TestAutoFoldSwitch_TheFailedRoundCapHasNoEffectWhenOff(t *testing.T) {
	rounds := func(n int) *int { return &n }
	tests := []struct {
		name string
		cap  *int
	}{
		{name: "cap not set (default 1)", cap: nil},
		{name: "cap 0 (never stop)", cap: rounds(0)},
		{name: "cap 3", cap: rounds(3)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			// A model that answers every fold ask with tool calls: with the
			// switch on, each ask is an unusable reply the cap counts.
			model := &foldingStream{toolFolds: 1 << 20}
			profile := ProfileDefaults[loomv1.WorkloadProfile_WORKLOAD_PROFILE_BALANCED]
			profile.MaxFailedFoldRounds = tt.cap
			tracer := &spanKeepingTracer{}
			ag := switchAgent(t, model, true, WithCompressionProfile(&profile), WithTracer(tracer))
			_, err := ag.Chat(ctx, "s-cap", "do the long job")
			require.NoError(t, err, "the first turn failed")
			segMem := growPastTheMark(t, ag, "s-cap")
			if tt.cap != nil {
				require.Equal(t, *tt.cap, segMem.MaxFailedFoldRounds(), "the cap did not reach the session; the case does not test it")
			}

			var mu sync.Mutex
			var events []ProgressEvent
			resp, err := ag.ChatWithProgress(ctx, "s-cap", "next", func(e ProgressEvent) {
				mu.Lock()
				defer mu.Unlock()
				events = append(events, e)
			})
			require.NoError(t, err, "the turn past the mark failed")
			mu.Lock()
			assert.Empty(t, foldEvents(events), "a fold was announced with the switch off")
			mu.Unlock()
			assert.Equal(t, "final answer", resp.Content, "the turn did not end with the model's answer")
			assert.NotContains(t, model.foldAt, true, "a fold was asked for with the switch off")
			for _, name := range []string{"fold.armed", "fold.applied", "fold.unusable", "fold.disarmed", "fold.relief_applied"} {
				assert.Empty(t, tracer.eventsNamed(name), "span event %s with the switch off", name)
			}
			assert.NotContains(t, resp.Metadata, MetadataAutoCompaction, "a turn with the switch off reports a compaction")
		})
	}
}

// refusingModel answers its first answers calls and then refuses calls as too
// long, as a provider does: every later call, or only the next limit calls
// when limit is set.
type refusingModel struct {
	mu      sync.Mutex
	answers int
	limit   int
	calls   int
	refused int
}

func (m *refusingModel) Name() string  { return "refusing" }
func (m *refusingModel) Model() string { return "refusing-model" }

func (m *refusingModel) Chat(context.Context, []Message, []shuttle.Tool) (*LLMResponse, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.calls++
	if m.calls > m.answers && (m.limit == 0 || m.refused < m.limit) {
		m.refused++
		return nil, fmt.Errorf("API error (status 400): prompt is too long: %w", llm.ErrContextTooLong)
	}
	return &LLMResponse{Content: "final answer", StopReason: "end_turn", Usage: Usage{InputTokens: 100, OutputTokens: 10}}, nil
}

func (m *refusingModel) refusals() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.refused
}

// A prompt the provider refuses as too long gets one relief pass and one
// resend. With the switch off it gets neither: the provider is called once,
// the compressor that the relief pass folds with is never called, and the turn
// ends with the same recoverable context_exhausted error.
func TestAutoFoldSwitch_ARefusedPrompt(t *testing.T) {
	tests := []struct {
		name         string
		disable      bool
		wantRefusals int
		wantRelief   bool
	}{
		{name: "on (default): one relief pass and one resend", disable: false, wantRefusals: 2, wantRelief: true},
		{name: "off: no relief pass and no resend", disable: true, wantRefusals: 1, wantRelief: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			model := &refusingModel{answers: 1}
			tracer := &spanKeepingTracer{}
			ag := switchAgent(t, model, tt.disable, WithTracer(tracer))
			comp := &countingCompressor{}
			ag.memory.SetCompressor(comp)
			_, err := ag.Chat(ctx, "s-refused", "do the long job")
			require.NoError(t, err, "the first turn failed")
			segMem := growPastTheMark(t, ag, "s-refused")

			_, err = ag.Chat(ctx, "s-refused", "next")
			require.Error(t, err, "a refused prompt did not end the turn")
			var rec *RecoverableError
			require.ErrorAs(t, err, &rec, "the refusal is not the recoverable error a host handles")
			assert.Equal(t, "context_exhausted", rec.ErrorType, "error type of a refused prompt")
			assert.ErrorIs(t, err, llm.ErrContextTooLong, "the provider's refusal is not the cause")
			assert.False(t, rec.Retryable, "context_exhausted carries no recovery action")
			assert.Contains(t, rec.RecoveryPayload, "estimate", "the error does not carry the estimate")
			assert.Contains(t, rec.RecoveryPayload, "target", "the error does not carry the target")

			assert.Equal(t, tt.wantRefusals, model.refusals(), "provider calls of the refused turn")
			// The trace says why a turn did not fold: the loop span carries
			// the switch, and the refusal names the skipped relief pass.
			skipped := tracer.eventsNamed("turn.relief_skipped")
			marked := 0
			tracer.mu.Lock()
			for _, sp := range tracer.spans {
				if sp.Name == "agent.conversation_loop" && sp.Attributes["fold.auto_disabled"] == true {
					marked++
				}
			}
			tracer.mu.Unlock()
			if tt.wantRelief {
				assert.Positive(t, comp.calls, "the relief pass did not fold")
				assert.Positive(t, segMem.summary.n, "the relief pass wrote no summary")
				assert.Empty(t, skipped, "a relief pass that ran is traced as skipped")
				assert.Zero(t, marked, "a turn with the fold on is traced as fold.auto_disabled")
				return
			}
			require.Len(t, skipped, 1, "the skipped relief pass is not traced once")
			assert.Equal(t, "auto_fold_disabled", skipped[0].Attributes["reason"], "reason of the skipped relief pass")
			assert.Equal(t, "loop", skipped[0].Attributes["at"], "where the relief pass was skipped")
			assert.Equal(t, 2, marked, "both turns of the session are traced as fold.auto_disabled")
			assert.Zero(t, comp.calls, "the relief pass folded with the automatic fold off")
			assert.Zero(t, segMem.summary.n, "a summary was written with the automatic fold off")
			assert.Positive(t, rec.RecoveryPayload["estimate"], "the estimate of the refused context")
			assert.Positive(t, rec.RecoveryPayload["target"], "the release mark of the refused context")
		})
	}
}

// The synthesis send that ends a turn at its budget gets the same relief pass
// on a refusal. With the switch off it is not sent again, and the turn answers
// with the budget message as it does when the resend is refused too.
func TestAutoFoldSwitch_ARefusedSynthesis(t *testing.T) {
	tests := []struct {
		name        string
		disable     bool
		wantCalls   int
		wantContent string
	}{
		{name: "on (default): relief pass and one resend", disable: false, wantCalls: 2, wantContent: "synthesized answer"},
		{name: "off: no resend", disable: true, wantCalls: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			model := &synthesisRefusalLLM{mockToolCallingLLM: mockToolCallingLLM{alwaysCallTools: true}, refusals: 1}
			patternCfg := DefaultPatternConfig()
			patternCfg.UseLLMClassifier = false
			tracer := &spanKeepingTracer{}
			ag := NewAgent(&mockBackend{}, model, WithConfig(&Config{
				MaxTurns:          3,
				MaxToolExecutions: 50,
				PatternConfig:     patternCfg,
				DisableAutoFold:   tt.disable,
			}), WithTracer(tracer))
			ag.RegisterTool(&mockCalculatorTool{})

			resp, err := ag.Chat(context.Background(), "s-synth-switch", "keep calling tools")
			require.NoError(t, err, "a refused synthesis failed the turn")
			assert.Equal(t, tt.wantCalls, model.calls(), "synthesis calls")
			// The trace names the skipped relief pass, as the loop's does.
			skipped := tracer.eventsNamed("turn.relief_skipped")
			if tt.wantContent != "" {
				assert.Equal(t, tt.wantContent, resp.Content, "the resend's answer was not returned")
				assert.Empty(t, skipped, "a relief pass that ran is traced as skipped")
				return
			}
			require.Len(t, skipped, 1, "the skipped relief pass is not traced once")
			assert.Equal(t, "auto_fold_disabled", skipped[0].Attributes["reason"], "reason of the skipped relief pass")
			assert.Equal(t, "synthesis", skipped[0].Attributes["at"], "where the relief pass was skipped")
			assert.NotEqual(t, "synthesized answer", resp.Content, "a resend answered with the automatic fold off")
			assert.Contains(t, resp.Metadata, "synthesis_error", "the refusal is not reported on the response")
		})
	}
}

// The step check is not a fold, so the switch does not change it. A step that
// returns more than the window holds is replaced with a note before the send;
// a step the count said fits, and the provider then refuses, is replaced after
// the refusal. Off, that second case skips the relief pass and its resend,
// which is one provider call fewer.
func TestAutoFoldSwitch_TheStepIsStillFitted(t *testing.T) {
	prose := strings.Repeat("The quarterly report shows revenue growth across every region, led by the western offices. ", 66)
	tests := []struct {
		name        string
		fanOut      int
		resultBytes int
		prose       bool
		disable     bool
		wantCalls   int
		wantNotes   int
	}{
		{name: "before the send, on (default)", fanOut: 40, resultBytes: 4000, disable: false, wantCalls: 2, wantNotes: 40},
		{name: "before the send, off", fanOut: 40, resultBytes: 4000, disable: true, wantCalls: 2, wantNotes: 40},
		{name: "after a refusal, on (default)", fanOut: 10, prose: true, disable: false, wantCalls: 4, wantNotes: 10},
		{name: "after a refusal, off", fanOut: 10, prose: true, disable: true, wantCalls: 3, wantNotes: 10},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			model := &windowedModel{limit: 19000, fanOut: tt.fanOut}
			ag, store := windowedAgent(t, model, tt.resultBytes)
			ag.config.DisableAutoFold = tt.disable
			if tt.prose {
				ag.RegisterTool(&shuttle.MockTool{
					MockName: "rows",
					MockExecute: func(context.Context, map[string]interface{}) (*shuttle.Result, error) {
						return &shuttle.Result{Success: true, Data: prose}, nil
					},
				})
			}

			resp, err := ag.Chat(context.Background(), "s-step-switch", "read every table")
			require.NoError(t, err, "a step too large to send ended the turn")
			assert.Equal(t, "narrowed and done", resp.Content, "the model did not answer after the note")
			assert.True(t, model.told, "the model was never told its step was too large")
			assert.Equal(t, tt.wantCalls, model.calls, "provider calls")

			msgs, err := store.LoadMessages(context.Background(), "s-step-switch")
			require.NoError(t, err, "the stored rows did not load")
			notes := 0
			for _, m := range msgs {
				if m.Role == "tool" && strings.Contains(m.Content, "together too large for the context") {
					notes++
				}
			}
			assert.Equal(t, tt.wantNotes, notes, "stored results replaced with the note")
		})
	}
}

// A compaction the caller asks for is not automatic, so the switch does not
// stop it: CompactSession folds the older turns either way.
func TestAutoFoldSwitch_ARequestedCompactionStillFolds(t *testing.T) {
	tests := []struct {
		name    string
		disable bool
	}{
		{name: "on (default)", disable: false},
		{name: "off", disable: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sm := toolTurnMemory(t, 200000, 20000, 6)
			comp := &countingCompressor{}
			sm.SetCompressor(comp)
			ag := reliefSeamAgent(t, &capturingLLM{}, "s-compact-switch", sm)
			ag.config.DisableAutoFold = tt.disable

			res, err := ag.CompactSession(context.Background(), "s-compact-switch", CompactOptions{KeepTurns: 2})
			require.NoError(t, err, "the requested compaction failed")
			assert.True(t, res.Compacted, "the requested compaction changed nothing")
			assert.True(t, res.TurnsFolded, "the requested compaction did not fold")
			assert.Equal(t, 1, comp.calls, "summary calls of the requested compaction")
			assert.Equal(t, 1, res.SummaryVersion, "summary version after the compaction")
			assert.Less(t, res.TokensAfter, res.TokensBefore, "the compaction did not shorten the context")
		})
	}
}

// A session that already holds a fold is loaded by the same rule whatever the
// switch says: the calls whose results are folded are dropped, and the loaded
// context is the one the fold left in memory.
func TestAutoFoldSwitch_ASessionWithFoldsLoadsTheSame(t *testing.T) {
	ctx := context.Background()
	db := filepath.Join(t.TempDir(), "s.db")
	ag, _ := storedAgent(t, db, &talkingCaller{})
	for i := 1; i <= 6; i++ {
		_, err := ag.Chat(ctx, "s-fold-switch", fmt.Sprintf("question %d", i))
		require.NoError(t, err, "turn %d failed", i)
	}
	sess, ok := ag.GetSession("s-fold-switch")
	require.True(t, ok, "the session is not in memory")
	live := sess.SegmentedMem.(*SegmentedMemory)
	live.SetProtectedRecentTurns(6)
	applied, _ := live.ApplyFoldReply(ctx, "the work so far")
	require.True(t, applied, "the fold did not commit")
	want := contextShape(live.GetMessagesForLLM())
	require.Contains(t, strings.Join(want, "\n"), "assistant|||let me check", "the fixture has no kept row that lost its call")

	tests := []struct {
		name    string
		disable bool
	}{
		{name: "on (default)", disable: false},
		{name: "off", disable: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			loader, _ := storedAgent(t, db, &talkingCaller{})
			loader.config.DisableAutoFold = tt.disable
			sm, ok := loader.memory.GetOrCreateSessionWithAgent(ctx, "s-fold-switch", loader.config.Name, "").SegmentedMem.(*SegmentedMemory)
			require.True(t, ok, "the loaded session has no segmented memory")
			got := contextShape(sm.GetMessagesForLLM())
			assert.Equal(t, want, got, "the loaded session compiles a different context")
			assert.NotContains(t, strings.Join(got, "\n"), syntheticFailedResult, "a folded result is reported as a call that did not complete")
			assert.Equal(t, 1, sm.summary.n, "the loaded session lost its summary")
		})
	}
}

// With the switch off nothing sheds before a send. A provider that cuts an
// over-long prompt to its window and does not refuse it (Ollama) then answers
// from what is left and reports nothing. The first send of a turn whose
// estimate is above the usable window writes one warning with both figures,
// however many sends the turn makes. A turn under the window writes none, and
// a turn with the fold on writes none: it folds.
//
// The usable window is the smaller of the memory's and the provider's. An
// agent that states only the served window (max_model_context_tokens), with
// the memory at its 200,000 default, is far under the memory's line when the
// provider starts to cut; it is warned at the provider's line.
func TestAutoFoldSwitch_AFoldOffTurnAboveTheWindowWarnsOnce(t *testing.T) {
	tests := []struct {
		name    string
		disable bool
		// servedOnly builds the agent with max_model_context_tokens 12000
		// and no max_context_tokens (servedWindowAgent).
		servedOnly bool
		// calls is how many settled tool calls a servedOnly row adds
		// (growSettledTraffic).
		calls int
		grow  bool
		want  int
	}{
		{name: "off, above the usable window: one warning for the turn", disable: true, grow: true, want: 1},
		{name: "off, under the window: none", disable: true, grow: false, want: 0},
		{name: "on (default), past the mark: none", disable: false, grow: true, want: 0},
		{name: "off, only the served window set, above it: one warning", disable: true, servedOnly: true, calls: 40, grow: true, want: 1},
		// The byte bound of the estimate counts about twice the real
		// tokens. Eight calls put it above the provider's line (10,000) with
		// the tokenized count under it: the warning must believe the
		// tokenized count.
		{name: "off, only the served window set, the byte bound above the line and the tokenized count under it: none", disable: true, servedOnly: true, calls: 8, grow: true, want: 0},
		{name: "off, only the served window set, under it: none", disable: true, servedOnly: true, grow: false, want: 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			core, logs := observer.New(zapcore.WarnLevel)
			restore := zap.ReplaceGlobals(zap.New(core))
			defer restore()

			ctx := context.Background()
			model := &foldingStream{}
			var ag *Agent
			if tt.servedOnly {
				ag = servedWindowAgent(t, model)
			} else {
				ag = switchAgent(t, model, tt.disable)
			}
			_, err := ag.Chat(ctx, "s-warn", "do the long job")
			require.NoError(t, err, "the first turn failed")
			wantUsable := 0
			if tt.grow {
				var segMem *SegmentedMemory
				if tt.servedOnly {
					segMem = growSettledTraffic(t, ag, "s-warn", tt.calls)
					estimate, memoryLine, over := segMem.overUsableWindow(0)
					require.False(t, over, "precondition: the estimate (%d) must be under the memory's own line (%d), so that only the provider's line can warn", estimate, memoryLine)
					require.Equal(t, 198_000, memoryLine, "precondition: the memory budgets against the 200,000 default less the 2,000 reserved")
				} else {
					segMem = growPastTheMark(t, ag, "s-warn")
				}
				ceiling, _, _ := ag.promptCeiling(segMem)
				require.Equal(t, 10_000, ceiling, "precondition: the provider's prompt ceiling")
				estimate, usable, over := segMem.overUsableWindow(ceiling)
				if tt.servedOnly && tt.want == 0 {
					require.Greater(t, segMem.estimate(), ceiling, "precondition: the byte bound is above the provider's line")
					require.False(t, over, "precondition: the tokenized count (%d) is under the provider's line (%d)", estimate, usable)
					require.Less(t, estimate, segMem.estimate(), "precondition: the reported figure is the tokenized count, below the byte bound")
				} else {
					require.True(t, over, "precondition: the estimate (%d) is not above the usable window (%d)", estimate, usable)
				}
				wantUsable = usable
			}
			// Three more steps, so the turn makes four sends.
			model.mu.Lock()
			model.steps = model.taken + 3
			sendsBefore := len(model.sent)
			model.mu.Unlock()

			_, err = ag.Chat(ctx, "s-warn", "next")
			require.NoError(t, err, "the turn failed")
			model.mu.Lock()
			sends := len(model.sent) - sendsBefore
			model.mu.Unlock()
			require.GreaterOrEqual(t, sends, 4, "the turn made fewer sends than the test needs to show the warning is written once")

			lines := logs.FilterMessageSnippet("automatic fold is off").All()
			require.Len(t, lines, tt.want, "warnings for the turn")
			if tt.want == 0 {
				return
			}
			fields := lines[0].ContextMap()
			assert.Equal(t, zapcore.WarnLevel, lines[0].Level, "the line's level")
			assert.Equal(t, "s-warn", fields["session_id"], "the line names the session")
			assert.Equal(t, ag.config.Name, fields["agent"], "the line names the agent")
			assert.Equal(t, int64(wantUsable), fields["usable_window_tokens"], "the usable window in the line")
			assert.Greater(t, fields["estimate_tokens"], fields["usable_window_tokens"], "the estimate in the line is above the usable window")
			if tt.servedOnly {
				// Forty calls are about 33,000 tokens by the tokenizer and
				// about 50,000 by the byte bound: the line reports the first.
				assert.Less(t, fields["estimate_tokens"], int64(40_000), "the estimate in the line is the tokenized count, not the byte bound")
			}
		})
	}
}
