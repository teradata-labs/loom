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
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/teradata-labs/loom/pkg/shuttle"
)

// plainFolding is foldingStream without its streaming call, so a turn with a
// progress callback takes the provider's non-streaming path.
type plainFolding struct{ f *foldingStream }

func (p *plainFolding) Name() string  { return p.f.Name() }
func (p *plainFolding) Model() string { return p.f.Model() }
func (p *plainFolding) Chat(ctx context.Context, msgs []Message, tools []shuttle.Tool) (*LLMResponse, error) {
	return p.f.Chat(ctx, msgs, tools)
}

// reportAgent is foldingAgent's agent over model, with a tracer that keeps
// the loop's span events: they are the record the report is checked against.
func reportAgent(t *testing.T, model LLMProvider) (*Agent, *spanKeepingTracer) {
	t.Helper()
	tracer := &spanKeepingTracer{}
	ag := switchAgent(t, model, false, WithTracer(tracer))
	return ag, tracer
}

// A turn that folds says so twice: once per applied fold on the progress
// callback, when the fold is applied, and once on the response, with the
// counts for the turn. A turn in which no fold armed says nothing.
//
// The expected figures come from the loop's own span events (fold.applied,
// fold.unusable), which this change leaves as they were, and the fold counts
// are pinned per row: on the 12,000-token window of the fixture, eleven steps
// fold once and twelve fold twice.
func TestFoldReport_TheResponseAndTheProgressStream(t *testing.T) {
	tests := []struct {
		name         string
		steps        int
		toolFolds    int // fold asks answered with tool calls, which cannot be used
		wantKey      bool
		wantApplied  int
		wantUnusable int
	}{
		{name: "no fold armed", steps: 6, wantKey: false},
		{name: "one fold", steps: 11, wantKey: true, wantApplied: 1},
		{name: "two folds", steps: 12, wantKey: true, wantApplied: 2},
		{name: "one unusable reply, then two folds", steps: 12, toolFolds: 1, wantKey: true, wantApplied: 2, wantUnusable: 1},
		// Two unusable replies are one failed round, and after one failed round
		// the fold stays off for the turn (max_failed_fold_rounds, default 1).
		{name: "a fold armed and no reply was usable", steps: 12, toolFolds: 100, wantKey: true, wantApplied: 0, wantUnusable: 2},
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
				ag, tracer := reportAgent(t, provider)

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

				applied := tracer.eventsNamed("fold.applied")
				unusable := tracer.eventsNamed("fold.unusable")
				require.Len(t, applied, tt.wantApplied, "fold.applied span events; the fixture does not reach the case")
				require.Len(t, unusable, tt.wantUnusable, "fold.unusable span events; the fixture does not reach the case")
				assert.Equal(t, tt.wantKey, len(tracer.eventsNamed("fold.armed")) > 0, "whether a fold armed in the turn")

				// The response.
				value, present := resp.Metadata[MetadataContextFold]
				require.Equal(t, tt.wantKey, present, "Response.Metadata[%q] present", MetadataContextFold)
				if tt.wantKey {
					report, ok := value.(map[string]interface{})
					require.True(t, ok, "the value is %T, not the documented map", value)
					wantAfter := 0
					if len(applied) > 0 {
						wantAfter = applied[len(applied)-1].Attributes["estimate_tokens"].(int)
						assert.Positive(t, wantAfter, "the estimate after the last fold")
					}
					assert.Equal(t, map[string]interface{}{
						"folds_applied":  tt.wantApplied,
						"folds_unusable": tt.wantUnusable,
						"tokens_after":   wantAfter,
					}, report, "the report on the response")
				}

				// The progress stream: one event per applied fold, in the order
				// the folds were applied, each with its number and estimate.
				mu.Lock()
				defer mu.Unlock()
				var got []string
				lastGeneration := -1
				for i, e := range events {
					if e.Stage == StageLLMGeneration {
						lastGeneration = i
					}
					if e.Stage != StageContextFold {
						continue
					}
					got = append(got, e.Message)
					assert.Empty(t, e.PartialContent, "a fold event carries reply text")
					assert.False(t, e.IsTokenStream, "a fold event is marked as a token stream")
					assert.False(t, e.Droppable, "a fold event may be dropped under backpressure")
					assert.False(t, e.Timestamp.IsZero(), "a fold event has no timestamp")
					assert.Greater(t, i, 0, "a fold event came before any call of the turn")
				}
				var want []string
				if mode.progress {
					for i, ev := range applied {
						want = append(want, foldProgressMessage(i+1, ev.Attributes["estimate_tokens"].(int)))
					}
				}
				assert.Equal(t, want, got, "progress events with Stage StageContextFold")
				for _, e := range events {
					assert.NotContains(t, e.PartialContent, "STATE-OF-WORK-SUMMARY", "the fold's summary was streamed to the client")
					assert.NotContains(t, e.Message, "STATE-OF-WORK-SUMMARY", "the fold's summary is in a progress message")
				}
				if len(got) > 0 {
					assert.Greater(t, lastGeneration, 0, "the turn did not go on to generate after its folds")
				}
			})
		}
	}
}

// The report is the turn's: a later turn of the same session counts only its
// own folds, and a turn that ends at its budget reports its folds on the
// synthesized response.
func TestFoldReport_IsPerTurnAndSurvivesSynthesis(t *testing.T) {
	ctx := context.Background()

	t.Run("a later turn reports only its own folds", func(t *testing.T) {
		model := &foldingStream{steps: 12}
		ag, tracer := reportAgent(t, model)
		first, err := ag.Chat(ctx, "s-two-turns", "do the long job")
		require.NoError(t, err, "the first turn failed")
		firstApplied := len(tracer.eventsNamed("fold.applied"))
		require.Equal(t, 2, firstApplied, "the first turn did not fold twice; the test does not reach the case")
		firstReport, ok := first.Metadata[MetadataContextFold].(map[string]interface{})
		require.True(t, ok, "the first turn has no report")
		require.Equal(t, 2, firstReport["folds_applied"], "the first turn's report")

		// The model has taken all its steps, so the next turn is its fold call
		// and its answer.
		second, err := ag.Chat(ctx, "s-two-turns", "thanks")
		require.NoError(t, err, "the second turn failed")
		applied := tracer.eventsNamed("fold.applied")
		require.Len(t, applied, firstApplied+1, "the second turn did not fold once; the test does not reach the case")
		assert.Equal(t, map[string]interface{}{
			"folds_applied":  1,
			"folds_unusable": 0,
			"tokens_after":   applied[len(applied)-1].Attributes["estimate_tokens"].(int),
		}, second.Metadata[MetadataContextFold], "the second turn's report counts the folds of the first turn")
	})

	t.Run("a turn that ends at its budget", func(t *testing.T) {
		model := &foldingStream{steps: 24}
		ag, tracer := reportAgent(t, model)
		ag.config.MaxTurns = 14 // the first fold call is pass 12
		resp, err := ag.Chat(ctx, "s-budget", "do the long job")
		require.NoError(t, err, "the turn failed")
		require.Equal(t, true, resp.Metadata["synthesized"], "the turn did not end at its budget")
		applied := tracer.eventsNamed("fold.applied")
		require.NotEmpty(t, applied, "the turn did not fold before its budget")
		assert.Equal(t, map[string]interface{}{
			"folds_applied":  len(applied),
			"folds_unusable": 0,
			"tokens_after":   applied[len(applied)-1].Attributes["estimate_tokens"].(int),
		}, resp.Metadata[MetadataContextFold], "the report on the synthesized response")
	})
}

// A fold call is a billed provider call with no row of its own. The turn's
// totals count it like any other call, whether its reply was applied or could
// not be used: Response.TurnUsage has its tokens and its cost, and
// Response.TurnLLMCalls counts it.
func TestFoldReport_FoldCallsAreInTheTurnTotals(t *testing.T) {
	tests := []struct {
		name      string
		toolFolds int
	}{
		{name: "every fold reply applied", toolFolds: 0},
		{name: "one fold reply unusable", toolFolds: 1},
		{name: "no fold reply usable", toolFolds: 100},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			model := &foldingStream{steps: 12, toolFolds: tt.toolFolds}
			ag, _ := reportAgent(t, model)
			resp, err := ag.Chat(context.Background(), "s-totals", "do the long job")
			require.NoError(t, err, "the turn failed")

			foldCalls := 0
			for _, isFold := range model.foldAt {
				if isFold {
					foldCalls++
				}
			}
			require.Positive(t, foldCalls, "the turn made no fold call; the test does not reach the case")
			calls := len(model.sent) // every call of the fixture is billed 100 in, 10 out, 110 total, callCost
			require.Equal(t, model.taken+1+foldCalls, calls, "the fixture made a call the test does not account for")

			assert.Equal(t, calls, resp.TurnLLMCalls, "TurnLLMCalls does not count the fold calls")
			assert.Equal(t, 100*calls, resp.TurnUsage.InputTokens, "TurnUsage.InputTokens does not hold the fold calls' input")
			assert.Equal(t, 10*calls, resp.TurnUsage.OutputTokens, "TurnUsage.OutputTokens does not hold the fold calls' output")
			assert.Equal(t, 110*calls, resp.TurnUsage.TotalTokens, "TurnUsage.TotalTokens does not hold the fold calls' tokens")
			assert.InDelta(t, callCost*float64(calls), resp.TurnUsage.CostUSD, 1e-9, "TurnUsage.CostUSD does not hold the fold calls' cost")
		})
	}
}

// The foldReport type by itself: what record writes for each state.
func TestFoldReport_Record(t *testing.T) {
	tests := []struct {
		name string
		run  func(r *foldReport)
		want map[string]interface{} // nil: the key is not set
	}{
		{name: "nothing armed", run: func(*foldReport) {}, want: nil},
		{name: "armed, nothing applied", run: func(r *foldReport) { r.noteArmed(); r.noteUnusable(); r.noteUnusable() },
			want: map[string]interface{}{"folds_applied": 0, "folds_unusable": 2, "tokens_after": 0}},
		{name: "two applied: the last estimate is reported", run: func(r *foldReport) {
			r.noteArmed()
			assert.Equal(t, 1, r.noteApplied(700), "number of the first fold")
			r.noteArmed()
			r.noteUnusable()
			assert.Equal(t, 2, r.noteApplied(500), "number of the second fold")
		}, want: map[string]interface{}{"folds_applied": 2, "folds_unusable": 1, "tokens_after": 500}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var r foldReport
			tt.run(&r)
			// A response whose Metadata is nil gets a map; the other keys of
			// one that has a map are kept.
			bare := &Response{}
			r.record(bare)
			kept := &Response{Metadata: map[string]interface{}{"turns": 3}}
			r.record(kept)
			if tt.want == nil {
				assert.Nil(t, bare.Metadata, "a turn with no fold got a Metadata map")
				assert.Equal(t, map[string]interface{}{"turns": 3}, kept.Metadata, "a turn with no fold got a key")
				return
			}
			assert.Equal(t, tt.want, bare.Metadata[MetadataContextFold], "the report on a response with no Metadata")
			assert.Equal(t, tt.want, kept.Metadata[MetadataContextFold], "the report on a response with Metadata")
			assert.Equal(t, 3, kept.Metadata["turns"], "another key of the response was lost")
		})
	}
	assert.NotPanics(t, func() {
		r := foldReport{armed: true}
		r.record(nil)
	}, "record on a nil response")
	assert.Equal(t, "context_fold", MetadataContextFold, "the documented key changed")
	assert.Equal(t, "Context folded (fold 2 of this turn, about 500 tokens after)", foldProgressMessage(2, 500), "the documented progress message changed")
}
