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
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/teradata-labs/loom/pkg/llm"
	"github.com/teradata-labs/loom/pkg/observability"
	"github.com/teradata-labs/loom/pkg/shuttle"
)

// What a turn tells its host about the folds it committed: the response's
// Metadata[MetadataAutoCompaction] and one StageContextFold progress event
// per committed fold. The expected figures are read from the loop's span
// events (fold.armed, fold.applied, fold.unusable, fold.relief_applied).

// plainFolding is foldingStream without its streaming call, so a turn with a
// progress callback takes the provider's non-streaming path.
type plainFolding struct{ f *foldingStream }

func (p *plainFolding) Name() string  { return p.f.Name() }
func (p *plainFolding) Model() string { return p.f.Model() }
func (p *plainFolding) Chat(ctx context.Context, msgs []Message, tools []shuttle.Tool) (*LLMResponse, error) {
	return p.f.Chat(ctx, msgs, tools)
}

// reportAgent is switchAgent's agent over model with the fold on, the store it
// runs on, and a tracer that keeps the loop's span events.
func reportAgent(t *testing.T, model LLMProvider) (*Agent, *SessionStore, *spanKeepingTracer) {
	t.Helper()
	tracer := &spanKeepingTracer{}
	ag, store := switchAgentStore(t, model, false, WithTracer(tracer))
	return ag, store, tracer
}

// committedFold is one fold the loop's span says it committed: by the in-loop
// fold (fold.applied) or by a relief pass (fold.relief_applied).
type committedFold struct {
	before, after int
}

// committedFolds reads the committed folds of every turn the tracer saw, in
// order. An in-loop fold's "before" is the estimate of the fold.armed event
// in front of it; a relief pass carries its own.
func committedFolds(tr *spanKeepingTracer) []committedFold {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	var out []committedFold
	for _, sp := range tr.spans {
		lastArmed := 0
		for _, ev := range sp.Events {
			switch ev.Name {
			case "fold.armed":
				lastArmed = ev.Attributes["estimate_tokens"].(int)
			case "fold.applied":
				out = append(out, committedFold{before: lastArmed, after: ev.Attributes["estimate_tokens"].(int)})
			case "fold.relief_applied":
				out = append(out, committedFold{before: ev.Attributes["before_tokens"].(int), after: ev.Attributes["estimate_tokens"].(int)})
			}
		}
	}
	return out
}

// wantNotice is the documented map for a turn that committed folds and had
// unusable fold replies.
func wantNotice(folds []committedFold, unusable int) map[string]interface{} {
	before, after := folds[0].before, folds[len(folds)-1].after
	return map[string]interface{}{
		"tokens_before":        before,
		"tokens_after":         after,
		"tokens_saved":         max(before-after, 0),
		"turns_folded":         true,
		"tool_results_stubbed": false,
		"folds_applied":        len(folds),
		"folds_unusable":       unusable,
	}
}

// foldEvents returns the StageContextFold events among events, in order.
func foldEvents(events []ProgressEvent) []ProgressEvent {
	var out []ProgressEvent
	for _, e := range events {
		if e.Stage == StageContextFold {
			out = append(out, e)
		}
	}
	return out
}

// A turn that commits a fold says so twice: once per fold on the progress
// callback, when the fold commits, and once on the response, with the seven
// documented entries. A turn that commits none says nothing in metadata, also
// when a fold armed and every reply was unusable.
//
// The fold counts are pinned per row: on the 12,000-token window of the
// fixture, eleven steps fold once and twelve fold twice.
func TestFoldReport_TheResponseAndTheProgressStream(t *testing.T) {
	tests := []struct {
		name         string
		steps        int
		toolFolds    int // fold asks answered with tool calls, which cannot be used
		wantApplied  int
		wantUnusable int
	}{
		{name: "no fold armed", steps: 6},
		{name: "one fold", steps: 11, wantApplied: 1},
		{name: "two folds", steps: 12, wantApplied: 2},
		{name: "one unusable reply, then two folds", steps: 12, toolFolds: 1, wantApplied: 2, wantUnusable: 1},
		// Two unusable replies are one failed round, and after one failed round
		// the fold stays off for the turn (max_failed_fold_rounds, default 1).
		{name: "a fold armed and no reply was usable", steps: 12, toolFolds: 100, wantApplied: 0, wantUnusable: 2},
	}
	modes := []struct {
		name     string
		progress bool // the turn has a progress callback
		stream   bool // the provider streams its replies
	}{
		{name: "Chat", progress: false, stream: true},
		{name: "ChatWithProgress, provider does not stream", progress: true, stream: false},
		{name: "ChatWithProgress, provider streams", progress: true, stream: true},
	}
	for _, tt := range tests {
		for _, mode := range modes {
			t.Run(tt.name+"/"+mode.name, func(t *testing.T) {
				model := &foldingStream{steps: tt.steps, toolFolds: tt.toolFolds}
				var provider LLMProvider = model
				if !mode.stream {
					provider = &plainFolding{f: model}
				}
				ag, _, tracer := reportAgent(t, provider)

				var mu sync.Mutex
				var events []ProgressEvent
				var resp *Response
				var err error
				if mode.progress {
					resp, err = ag.ChatWithProgress(context.Background(), "s-report", "do the long job", func(e ProgressEvent) {
						mu.Lock()
						defer mu.Unlock()
						events = append(events, e)
					})
				} else {
					resp, err = ag.Chat(context.Background(), "s-report", "do the long job")
				}
				require.NoError(t, err, "the turn failed")
				require.Equal(t, "final answer", resp.Content, "the turn did not end with the model's answer")

				folds := committedFolds(tracer)
				unusable := tracer.eventsNamed("fold.unusable")
				require.Len(t, folds, tt.wantApplied, "committed folds; the fixture does not reach the case")
				require.Len(t, unusable, tt.wantUnusable, "fold.unusable span events; the fixture does not reach the case")

				// The response: present only when a fold committed.
				value, present := resp.Metadata[MetadataAutoCompaction]
				require.Equal(t, tt.wantApplied > 0, present, "Response.Metadata[%q] present", MetadataAutoCompaction)
				if present {
					assert.Equal(t, wantNotice(folds, tt.wantUnusable), value, "the notice on the response")
					assert.Positive(t, folds[0].before, "the first fold armed with no estimate")
				}

				// The progress stream: one event per committed fold, in the
				// order the folds committed, each with its number and estimate.
				mu.Lock()
				defer mu.Unlock()
				var got []string
				for _, e := range foldEvents(events) {
					got = append(got, e.Message)
					assert.Empty(t, e.PartialContent, "a fold event carries reply text")
					assert.False(t, e.IsTokenStream, "a fold event is marked as a token stream")
					assert.False(t, e.Droppable, "a fold event may be dropped under backpressure")
					assert.False(t, e.Timestamp.IsZero(), "a fold event has no timestamp")
				}
				var want []string
				if mode.progress {
					for i, f := range folds {
						want = append(want, foldProgressMessage(i+1, f.after))
					}
				}
				assert.Equal(t, want, got, "progress events with Stage StageContextFold")
				for _, e := range events {
					assert.NotContains(t, e.PartialContent, "STATE-OF-WORK-SUMMARY", "the fold's summary was streamed to the client")
					assert.NotContains(t, e.Message, "STATE-OF-WORK-SUMMARY", "the fold's summary is in a progress message")
				}
			})
		}
	}
}

// budgetModel calls a tool on every call that has tools, the fold ask
// included, so no fold reply is usable and the turn runs to its budget. It
// refuses the first synthesis send (the call with no tools) as too long and
// answers the next.
type budgetModel struct {
	mu        sync.Mutex
	calls     int
	synthSent int
}

func (m *budgetModel) Name() string  { return "budget" }
func (m *budgetModel) Model() string { return "budget-model" }

func (m *budgetModel) Chat(_ context.Context, _ []Message, tools []shuttle.Tool) (*LLMResponse, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.calls++
	usage := Usage{InputTokens: 100, OutputTokens: 10, TotalTokens: 110}
	if len(tools) == 0 {
		m.synthSent++
		if m.synthSent == 1 {
			return nil, fmt.Errorf("API error (status 400): prompt is too long: %w", llm.ErrContextTooLong)
		}
		return &LLMResponse{Content: "synthesized answer", StopReason: "end_turn", Usage: usage}, nil
	}
	return &LLMResponse{StopReason: "tool_use", Usage: usage,
		ToolCalls: []ToolCall{{ID: fmt.Sprintf("b%d", m.calls), Name: "step", Input: map[string]interface{}{}}}}, nil
}

// A relief pass after a provider refusal commits a fold too, through the
// compressor. It is counted in the notice and announced like an in-loop fold,
// in the loop and on the synthesis send that ends a turn at its budget.
func TestFoldReport_AReliefPassIsCountedAndAnnounced(t *testing.T) {
	ctx := context.Background()

	t.Run("in the loop", func(t *testing.T) {
		// The second turn's first call is refused once; every reply after it
		// is plain text, so a fold reply is unusable.
		model := &refusingModel{answers: 1, limit: 1}
		tracer := &spanKeepingTracer{}
		ag := switchAgent(t, model, false, WithTracer(tracer))
		comp := &countingCompressor{}
		ag.memory.SetCompressor(comp)
		_, err := ag.Chat(ctx, "s-relief", "do the long job")
		require.NoError(t, err, "the first turn failed")
		growPastTheMark(t, ag, "s-relief")

		var mu sync.Mutex
		var events []ProgressEvent
		resp, err := ag.ChatWithProgress(ctx, "s-relief", "next", func(e ProgressEvent) {
			mu.Lock()
			defer mu.Unlock()
			events = append(events, e)
		})
		require.NoError(t, err, "the turn failed after its relief pass")
		require.Equal(t, 1, model.refusals(), "the provider did not refuse once; the test does not reach the relief pass")
		require.Positive(t, comp.calls, "the relief pass did not fold")
		relief := tracer.eventsNamed("fold.relief_applied")
		require.Len(t, relief, 1, "relief passes that shed")
		require.Empty(t, tracer.eventsNamed("fold.applied"), "an in-loop fold committed; the test must count the relief pass alone")

		folds := committedFolds(tracer)
		unusable := len(tracer.eventsNamed("fold.unusable"))
		assert.Equal(t, wantNotice(folds, unusable), resp.Metadata[MetadataAutoCompaction], "the notice on the response")
		assert.Greater(t, folds[0].before, folds[0].after, "the relief pass did not shorten the context")

		mu.Lock()
		defer mu.Unlock()
		got := foldEvents(events)
		require.Len(t, got, 1, "progress events with Stage StageContextFold")
		assert.Equal(t, foldProgressMessage(1, folds[0].after), got[0].Message, "the relief pass's progress message")
	})

	t.Run("in the loop, on a turn in which no fold armed", func(t *testing.T) {
		// The session is under the start mark, so no fold arms, and over the
		// mark the relief pass uses, which the refusal lowers. The turn's first
		// send is an ordinary one; the provider refuses it once. The relief
		// pass is then the first fold of the turn, and tokens_before is the
		// estimate in front of it: nothing else in the turn sets that figure.
		model := &refusingModel{answers: 1, limit: 1}
		tracer := &spanKeepingTracer{}
		ag := switchAgent(t, model, false, WithTracer(tracer))
		comp := &countingCompressor{}
		ag.memory.SetCompressor(comp)
		_, err := ag.Chat(ctx, "s-relief-under", "do the long job")
		require.NoError(t, err, "the first turn failed")
		growBetweenTheMarks(t, ag, "s-relief-under")

		var mu sync.Mutex
		var events []ProgressEvent
		resp, err := ag.ChatWithProgress(ctx, "s-relief-under", "next", func(e ProgressEvent) {
			mu.Lock()
			defer mu.Unlock()
			events = append(events, e)
		})
		require.NoError(t, err, "the turn failed after its relief pass")
		require.Equal(t, "final answer", resp.Content, "the resend after the relief pass did not answer")
		require.Equal(t, 1, model.refusals(), "the provider did not refuse once; the test does not reach the relief pass")
		require.Empty(t, tracer.eventsNamed("fold.armed"), "a fold armed; the test must reach the relief pass with no armed estimate")
		require.Positive(t, comp.calls, "the relief pass did not fold")
		relief := tracer.eventsNamed("fold.relief_applied")
		require.Len(t, relief, 1, "relief passes that shed")
		before := relief[0].Attributes["before_tokens"].(int)
		after := relief[0].Attributes["estimate_tokens"].(int)

		notice, ok := resp.Metadata[MetadataAutoCompaction].(map[string]interface{})
		require.True(t, ok, "the turn has no notice")
		assert.Positive(t, notice["tokens_before"], "tokens_before of a turn whose first fold is a relief pass")
		assert.Equal(t, before, notice["tokens_before"], "tokens_before is not the estimate in front of the relief pass")
		assert.Equal(t, after, notice["tokens_after"], "tokens_after is not the estimate after the relief pass")
		assert.Equal(t, before-after, notice["tokens_saved"], "tokens_saved")
		assert.Positive(t, notice["tokens_saved"], "the relief pass saved nothing")
		assert.Equal(t, wantNotice(committedFolds(tracer), 0), resp.Metadata[MetadataAutoCompaction], "the notice on the response")

		mu.Lock()
		defer mu.Unlock()
		got := foldEvents(events)
		require.Len(t, got, 1, "progress events with Stage StageContextFold")
		assert.Equal(t, foldProgressMessage(1, after), got[0].Message, "the relief pass's progress message")
	})

	t.Run("on the synthesis send", func(t *testing.T) {
		model := &budgetModel{}
		tracer := &spanKeepingTracer{}
		ag := switchAgent(t, model, false, WithTracer(tracer))
		ag.config.MaxTurns = 3
		comp := &countingCompressor{}
		ag.memory.SetCompressor(comp)
		growPastTheMark(t, ag, "s-relief-synth")

		var mu sync.Mutex
		var events []ProgressEvent
		resp, err := ag.ChatWithProgress(ctx, "s-relief-synth", "next", func(e ProgressEvent) {
			mu.Lock()
			defer mu.Unlock()
			events = append(events, e)
		})
		require.NoError(t, err, "the turn failed")
		require.Equal(t, "synthesized answer", resp.Content, "the resend after the relief pass did not answer")
		require.Positive(t, comp.calls, "the relief pass did not fold")
		relief := tracer.eventsNamed("fold.relief_applied")
		require.Len(t, relief, 1, "relief passes that shed")
		assert.Equal(t, "synthesis", relief[0].Attributes["at"], "where the relief pass ran")
		require.Empty(t, tracer.eventsNamed("fold.applied"), "an in-loop fold committed; the test must count the relief pass alone")

		folds := committedFolds(tracer)
		unusable := len(tracer.eventsNamed("fold.unusable"))
		require.Equal(t, 2, unusable, "unusable fold replies before the fold stopped arming")
		assert.Equal(t, wantNotice(folds, unusable), resp.Metadata[MetadataAutoCompaction], "the notice on the synthesized response")

		mu.Lock()
		defer mu.Unlock()
		got := foldEvents(events)
		require.Len(t, got, 1, "progress events with Stage StageContextFold")
		assert.Equal(t, foldProgressMessage(1, folds[0].after), got[0].Message, "the relief pass's progress message")
		assert.Equal(t, synthesisStageProgress, got[0].Progress, "the fold event does not carry the synthesis stage's figure")
	})
}

// A relief pass runs after every refusal, but it commits a fold only when it
// sheds. On a context under the start mark it sheds nothing: the turn is not
// counted as compacted and no event is sent.
func TestFoldReport_AReliefPassThatShedsNothingIsNotCounted(t *testing.T) {
	ctx := context.Background()
	collect := func(events *[]ProgressEvent, mu *sync.Mutex) ProgressCallback {
		return func(e ProgressEvent) {
			mu.Lock()
			defer mu.Unlock()
			*events = append(*events, e)
		}
	}

	t.Run("in the loop", func(t *testing.T) {
		model := &refusingModel{answers: 0, limit: 1}
		tracer := &spanKeepingTracer{}
		ag := switchAgent(t, model, false, WithTracer(tracer))
		var mu sync.Mutex
		var events []ProgressEvent
		resp, err := ag.ChatWithProgress(ctx, "s-no-shed", "a short question", collect(&events, &mu))
		require.NoError(t, err, "the resend after the relief pass failed")
		require.Equal(t, 1, model.refusals(), "the provider did not refuse once; the test does not reach the relief pass")
		require.Equal(t, 2, model.calls, "the prompt was not sent again after the relief pass")
		assert.Empty(t, tracer.eventsNamed("fold.relief_applied"), "a relief pass that shed nothing is traced as a fold")
		assert.NotContains(t, resp.Metadata, MetadataAutoCompaction, "a relief pass that shed nothing is reported as a compaction")
		mu.Lock()
		defer mu.Unlock()
		assert.Empty(t, foldEvents(events), "a relief pass that shed nothing was announced")
	})

	t.Run("on the synthesis send", func(t *testing.T) {
		model := &synthesisRefusalLLM{mockToolCallingLLM: mockToolCallingLLM{alwaysCallTools: true}, refusals: 1}
		patternCfg := DefaultPatternConfig()
		patternCfg.UseLLMClassifier = false
		tracer := &spanKeepingTracer{}
		ag := NewAgent(&mockBackend{}, model, WithConfig(&Config{MaxTurns: 3, MaxToolExecutions: 50, PatternConfig: patternCfg}), WithTracer(tracer))
		ag.RegisterTool(&mockCalculatorTool{})
		var mu sync.Mutex
		var events []ProgressEvent
		resp, err := ag.ChatWithProgress(ctx, "s-no-shed-synth", "keep calling tools", collect(&events, &mu))
		require.NoError(t, err, "the turn failed")
		require.Equal(t, 2, model.calls(), "the synthesis send was not sent again after the relief pass")
		require.Equal(t, "synthesized answer", resp.Content, "the resend did not answer")
		assert.Empty(t, tracer.eventsNamed("fold.relief_applied"), "a relief pass that shed nothing is traced as a fold")
		assert.NotContains(t, resp.Metadata, MetadataAutoCompaction, "a relief pass that shed nothing is reported as a compaction")
		mu.Lock()
		defer mu.Unlock()
		assert.Empty(t, foldEvents(events), "a relief pass that shed nothing was announced")
	})
}

// A compaction the caller asks for is not a fold of a turn: it reports through
// its CompactResult, and the next turn of the session carries no notice of it.
func TestFoldReport_ARequestedCompactionIsNotATurnsFold(t *testing.T) {
	ctx := context.Background()
	sm := toolTurnMemory(t, 200000, 20000, 6)
	sm.SetCompressor(&countingCompressor{})
	tracer := &spanKeepingTracer{}
	ag := reliefSeamAgent(t, &capturingLLM{response: "answered"}, "s-requested", sm, WithTracer(tracer))

	res, err := ag.CompactSession(ctx, "s-requested", CompactOptions{KeepTurns: 2})
	require.NoError(t, err, "the requested compaction failed")
	require.True(t, res.Compacted, "the requested compaction changed nothing")
	assert.True(t, res.TurnsFolded, "CompactResult.TurnsFolded")
	assert.Less(t, res.TokensAfter, res.TokensBefore, "CompactResult's figures")
	assert.Equal(t, 1, res.SummaryVersion, "CompactResult.SummaryVersion")
	assert.Empty(t, tracer.eventsNamed("fold.applied"), "a requested compaction is traced as an in-loop fold")
	assert.Empty(t, tracer.eventsNamed("fold.relief_applied"), "a requested compaction is traced as a relief pass")

	var mu sync.Mutex
	var events []ProgressEvent
	resp, err := ag.ChatWithProgress(ctx, "s-requested", "next", func(e ProgressEvent) {
		mu.Lock()
		defer mu.Unlock()
		events = append(events, e)
	})
	require.NoError(t, err, "the turn after the compaction failed")
	assert.NotContains(t, resp.Metadata, MetadataAutoCompaction, "the turn reports a fold it did not commit")
	mu.Lock()
	defer mu.Unlock()
	assert.Empty(t, foldEvents(events), "the turn announced a fold it did not commit")
}

// The notice is the turn's: a later turn of the same session counts only its
// own folds, and a turn that ends at its budget reports its folds on the
// synthesized response.
func TestFoldReport_IsPerTurnAndSurvivesSynthesis(t *testing.T) {
	ctx := context.Background()

	t.Run("a later turn reports only its own folds", func(t *testing.T) {
		model := &foldingStream{steps: 12}
		ag, _, tracer := reportAgent(t, model)
		first, err := ag.Chat(ctx, "s-two-turns", "do the long job")
		require.NoError(t, err, "the first turn failed")
		firstFolds := committedFolds(tracer)
		require.Len(t, firstFolds, 2, "the first turn did not fold twice; the test does not reach the case")
		require.Equal(t, wantNotice(firstFolds, 0), first.Metadata[MetadataAutoCompaction], "the first turn's notice")

		// The model has taken all its steps, so the next turn is its fold call
		// and its answer.
		second, err := ag.Chat(ctx, "s-two-turns", "thanks")
		require.NoError(t, err, "the second turn failed")
		all := committedFolds(tracer)
		require.Len(t, all, 3, "the second turn did not fold once; the test does not reach the case")
		assert.Equal(t, wantNotice(all[2:], 0), second.Metadata[MetadataAutoCompaction], "the second turn's notice counts the folds of the first turn")
	})

	t.Run("a turn that ends at its budget", func(t *testing.T) {
		model := &foldingStream{steps: 24}
		ag, _, tracer := reportAgent(t, model)
		ag.config.MaxTurns = 14 // the first fold call is pass 12
		resp, err := ag.Chat(ctx, "s-budget", "do the long job")
		require.NoError(t, err, "the turn failed")
		require.Equal(t, true, resp.Metadata["synthesized"], "the turn did not end at its budget")
		folds := committedFolds(tracer)
		require.NotEmpty(t, folds, "the turn did not fold before its budget")
		assert.Equal(t, wantNotice(folds, 0), resp.Metadata[MetadataAutoCompaction], "the notice on the synthesized response")
	})
}

// A fold call is a billed provider call with no row of its own. The turn's
// totals count it like any other call, whether its reply was applied or could
// not be used: Response.TurnUsage has its tokens and its cost, and
// Response.TurnLLMCalls counts it. The session's rows hold its cost too: on
// the next row the loop writes, or on the synthesis row when the fold call is
// the last loop pass before the turn budget.
func TestFoldReport_FoldCallsAreInTheTurnTotalsAndTheRows(t *testing.T) {
	// firstFoldPass is the loop pass of the first fold call on the fixture.
	const firstFoldPass = 12
	tests := []struct {
		name      string
		steps     int
		toolFolds int
		maxTurns  int // 0: the fixture's turn cap
		wantSynth bool
	}{
		{name: "every fold reply applied", steps: 12},
		{name: "one fold reply unusable", steps: 12, toolFolds: 1},
		{name: "no fold reply usable", steps: 12, toolFolds: 100},
		{name: "the fold call is the last loop pass before the budget", steps: 24, maxTurns: firstFoldPass, wantSynth: true},
		{name: "an unusable fold reply is the last loop pass before the budget", steps: 24, toolFolds: 100, maxTurns: firstFoldPass, wantSynth: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			model := &foldingStream{steps: tt.steps, toolFolds: tt.toolFolds}
			ag, store, _ := reportAgent(t, model)
			if tt.maxTurns > 0 {
				ag.config.MaxTurns = tt.maxTurns
			}
			resp, err := ag.Chat(context.Background(), "s-totals", "do the long job")
			require.NoError(t, err, "the turn failed")
			require.Equal(t, tt.wantSynth, resp.Metadata["synthesized"] == true, "whether the turn ended at its budget")

			foldCalls := 0
			for _, isFold := range model.foldAt {
				if isFold {
					foldCalls++
				}
			}
			require.Positive(t, foldCalls, "the turn made no fold call; the test does not reach the case")
			if tt.wantSynth {
				require.True(t, model.foldAt[tt.maxTurns-1], "pass %d is not a fold call; the test does not reach the case", tt.maxTurns)
			}
			calls := len(model.sent) // every call of the fixture is billed 100 in, 10 out, 110 total, callCost

			assert.Equal(t, calls, resp.TurnLLMCalls, "TurnLLMCalls does not count the fold calls")
			assert.Equal(t, 100*calls, resp.TurnUsage.InputTokens, "TurnUsage.InputTokens does not hold the fold calls' input")
			assert.Equal(t, 10*calls, resp.TurnUsage.OutputTokens, "TurnUsage.OutputTokens does not hold the fold calls' output")
			assert.Equal(t, 110*calls, resp.TurnUsage.TotalTokens, "TurnUsage.TotalTokens does not hold the fold calls' tokens")
			assert.InDelta(t, callCost*float64(calls), resp.TurnUsage.CostUSD, 1e-9, "TurnUsage.CostUSD does not hold the fold calls' cost")

			rows, err := store.SessionCost(context.Background(), "s-totals")
			require.NoError(t, err, "the session's rows did not load")
			assert.InDelta(t, resp.TurnUsage.CostUSD, rows, 1e-9, "the session's rows do not sum to what the turn spent")
		})
	}
}

// The foldNotice type by itself: what record writes for each state, and what
// announce sends.
func TestFoldReport_Record(t *testing.T) {
	tests := []struct {
		name string
		run  func(n *foldNotice)
		want map[string]interface{} // nil: the key is not set
	}{
		{name: "nothing armed", run: func(*foldNotice) {}, want: nil},
		{name: "armed, only unusable replies: no key", run: func(n *foldNotice) { n.armed(900); n.unusableReply(); n.unusableReply() }, want: nil},
		{name: "two committed: the first before and the last after", run: func(n *foldNotice) {
			n.armed(900)
			n.applied(700)
			n.armed(800)
			n.unusableReply()
			n.applied(500)
		}, want: map[string]interface{}{
			"tokens_before": 900, "tokens_after": 500, "tokens_saved": 400,
			"turns_folded": true, "tool_results_stubbed": false,
			"folds_applied": 2, "folds_unusable": 1,
		}},
		{name: "a fold that left more than it started with saves nothing", run: func(n *foldNotice) { n.armed(400); n.applied(450) },
			want: map[string]interface{}{
				"tokens_before": 400, "tokens_after": 450, "tokens_saved": 0,
				"turns_folded": true, "tool_results_stubbed": false,
				"folds_applied": 1, "folds_unusable": 0,
			}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var n foldNotice
			tt.run(&n)
			// A response whose Metadata is nil gets a map; the other keys of
			// one that has a map are kept.
			bare := &Response{}
			n.record(bare)
			kept := &Response{Metadata: map[string]interface{}{"turns": 3}}
			n.record(kept)
			if tt.want == nil {
				assert.Nil(t, bare.Metadata, "a turn with no committed fold got a Metadata map")
				assert.Equal(t, map[string]interface{}{"turns": 3}, kept.Metadata, "a turn with no committed fold got a key")
				return
			}
			assert.Equal(t, tt.want, bare.Metadata[MetadataAutoCompaction], "the notice on a response with no Metadata")
			assert.Equal(t, tt.want, kept.Metadata[MetadataAutoCompaction], "the notice on a response with Metadata")
			assert.Equal(t, 3, kept.Metadata["turns"], "another key of the response was lost")
		})
	}

	t.Run("announce counts the fold and sends one event", func(t *testing.T) {
		var events []ProgressEvent
		ctx := &agentContext{Context: context.Background(), tracer: observability.NewNoOpTracer(),
			progressCallback: func(e ProgressEvent) { events = append(events, e) }}
		var n foldNotice
		n.armed(900)
		n.announce(ctx, 40, 700)
		n.announce(ctx, 50, 500)
		require.Len(t, events, 2, "events sent")
		for i, want := range []struct {
			progress int32
			message  string
		}{{40, foldProgressMessage(1, 700)}, {50, foldProgressMessage(2, 500)}} {
			assert.Equal(t, StageContextFold, events[i].Stage, "stage of event %d", i+1)
			assert.Equal(t, want.progress, events[i].Progress, "progress of event %d", i+1)
			assert.Equal(t, want.message, events[i].Message, "message of event %d", i+1)
		}
		resp := &Response{}
		n.record(resp)
		assert.Equal(t, 2, resp.Metadata[MetadataAutoCompaction].(map[string]interface{})["folds_applied"], "folds counted by announce")

		// A turn with no progress callback counts the fold and sends nothing.
		quiet := &agentContext{Context: context.Background(), tracer: observability.NewNoOpTracer()}
		assert.NotPanics(t, func() { n.announce(quiet, 60, 300) }, "announce with no progress callback")
		assert.Equal(t, 3, n.count, "a fold with no callback was not counted")
	})

	assert.NotPanics(t, func() {
		n := foldNotice{count: 1}
		n.record(nil)
	}, "record on a nil response")
	assert.Equal(t, "auto_compaction", MetadataAutoCompaction, "the documented key changed")
	assert.Equal(t, "Context folded (fold 2 of this turn, about 500 tokens after)", foldProgressMessage(2, 500), "the documented progress message changed")
}
