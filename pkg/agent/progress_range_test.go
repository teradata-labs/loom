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
	"math"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The progress figure of a loop stage stays in the stage's band and never
// goes down, for every pass count a turn can reach and beyond. Before, the
// loop added 10 for each pass with no bound, so pass 9 reported 110.
func TestLoopProgress_StaysInItsBandAndNeverGoesDown(t *testing.T) {
	stages := []struct {
		name     string
		figure   func(int) int32
		min, max int32
		want     map[int]int32 // pinned figures
	}{
		{name: "generation", figure: generationProgress, min: 20, max: 40,
			want: map[int]int32{1: 30, 2: 40, 3: 40, 9: 40, 12: 40, 50: 40}},
		{name: "tool execution", figure: toolProgress, min: 50, max: 80,
			want: map[int]int32{1: 55, 2: 60, 5: 75, 6: 80, 7: 80, 11: 80, 50: 80}},
	}
	for _, st := range stages {
		t.Run(st.name, func(t *testing.T) {
			prev := st.figure(0)
			assert.Equal(t, st.min, prev, "the figure before the first repeat")
			for n := 1; n <= 50; n++ {
				got := st.figure(n)
				assert.GreaterOrEqual(t, got, st.min, "repeat %d is under the stage's band", n)
				assert.LessOrEqual(t, got, st.max, "repeat %d is over the stage's band", n)
				assert.LessOrEqual(t, got, int32(100), "repeat %d is over 100", n)
				assert.GreaterOrEqual(t, got, prev, "repeat %d went down from repeat %d", n, n-1)
				if want, pinned := st.want[n]; pinned {
					assert.Equal(t, want, got, "the figure of repeat %d", n)
				}
				prev = got
			}
			for _, n := range []int{-1, math.MinInt, 1 << 20, math.MaxInt32, math.MaxInt} {
				got := st.figure(n)
				assert.GreaterOrEqual(t, got, st.min, "repeat %d is under the stage's band", n)
				assert.LessOrEqual(t, got, st.max, "repeat %d is over the stage's band", n)
			}
		})
	}

	// The helper itself, on arguments its two callers do not use.
	assert.Equal(t, int32(7), loopProgress(7, 0, 90, 5), "a step of 0 holds the base")
	assert.Equal(t, int32(7), loopProgress(7, 3, 7, 5), "a band of one value holds it")
	assert.Equal(t, int32(13), loopProgress(7, 3, 14, 2), "inside the band")
	assert.Equal(t, int32(14), loopProgress(7, 3, 14, 3), "a step past the band is held at its top")
}

// No progress event of a long turn is outside 0-100, the fold events
// included, and the figure of each repeating stage never goes down. The turn
// runs 40 steps and folds many times: 41 loop passes and more.
func TestProgressEventsOfALongTurnStayInRange(t *testing.T) {
	modes := []struct {
		name   string
		stream bool
	}{
		{name: "provider does not stream", stream: false},
		{name: "provider streams", stream: true},
	}
	for _, mode := range modes {
		t.Run(mode.name, func(t *testing.T) {
			model := &foldingStream{steps: 40}
			var provider LLMProvider = model
			if !mode.stream {
				provider = &plainFolding{f: model}
			}
			ag := switchAgent(t, provider, false)

			var mu sync.Mutex
			var events []ProgressEvent
			resp, err := ag.ChatWithProgress(context.Background(), "s-long", "do the long job", func(e ProgressEvent) {
				mu.Lock()
				defer mu.Unlock()
				events = append(events, e)
			})
			require.NoError(t, err, "the turn failed")
			require.Equal(t, "final answer", resp.Content, "the turn did not end with the model's answer")

			mu.Lock()
			defer mu.Unlock()
			var passes, tools, folds int
			var lastPass, lastTool int32
			for i, e := range events {
				assert.GreaterOrEqual(t, e.Progress, int32(0), "event %d (%s, %q) is under 0", i, e.Stage, e.Message)
				assert.LessOrEqual(t, e.Progress, int32(100), "event %d (%s, %q) is over 100", i, e.Stage, e.Message)
				switch {
				case e.Stage == StageLLMGeneration && strings.HasPrefix(e.Message, "Generating response (turn "):
					passes++
					assert.GreaterOrEqual(t, e.Progress, lastPass, "the generation figure went down at pass %d", passes)
					assert.LessOrEqual(t, e.Progress, generationProgressMax, "the generation figure of pass %d is over its band", passes)
					lastPass = e.Progress
				case e.Stage == StageToolExecution && (e.IsToolStarted || e.IsToolCompleted):
					tools++
					assert.GreaterOrEqual(t, e.Progress, lastTool, "the tool figure went down at tool event %d", tools)
					assert.LessOrEqual(t, e.Progress, toolProgressMax, "the tool figure of tool event %d is over its band", tools)
					lastTool = e.Progress
				case e.Stage == StageContextFold:
					folds++
					assert.Equal(t, lastPass, e.Progress, "fold %d does not carry the figure of its loop pass", folds)
				}
			}
			require.Greater(t, passes, 40, "loop passes; the turn is not long enough to pass 100 without the bound")
			require.Equal(t, 80, tools, "tool started and completed events")
			require.Greater(t, folds, 10, "fold events; the turn does not reach the case")
		})
	}
}
