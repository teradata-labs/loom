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

package luasandbox

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// W6.4.5: wall-time and CPU cancellation inside Lua and inside host calls end
// with the correct explicit outcome — an infinite loop and a slow host
// operation each stop as "cancelled" when the caller ends the run, as the
// "wall" budget when the run's own budget ends it, and a slow nested call
// alone ends only that call with TOOL_CALL_TIMEOUT while the script goes on.
func TestCancelOutcomes_LoopsAndSlowHostsStopExplicitly(t *testing.T) {
	loop := `local x = 0 while true do x = x + 1 end`
	slowCall := `pcall(tools.call, "slow") return 1`

	cases := []struct {
		name     string
		src      string
		lim      func() Limits
		cancelIn time.Duration // 0: no caller cancellation
		want     Outcome
		limit    string
		within   time.Duration
	}{
		{"infinite loop vs wall budget", loop, func() Limits {
			l := small()
			l.Wall, l.CPUTicks = 150*time.Millisecond, 1<<40
			return l
		}, 0, OutcomeBudgetExceeded, LimitWall, 400 * time.Millisecond},
		{"infinite loop vs caller cancel", loop, func() Limits {
			l := small()
			l.Wall, l.CPUTicks = 10*time.Second, 1<<40
			return l
		}, 50 * time.Millisecond, OutcomeCancelled, "", 300 * time.Millisecond},
		{"slow host vs caller cancel", slowCall, func() Limits {
			l := small()
			l.Wall, l.ToolCallTimeout = 10*time.Second, 10*time.Second
			return l
		}, 50 * time.Millisecond, OutcomeCancelled, "", 300 * time.Millisecond},
		{"slow host vs wall budget", slowCall, func() Limits {
			l := small()
			l.Wall, l.ToolCallTimeout = 150*time.Millisecond, 10*time.Second
			return l
		}, 0, OutcomeBudgetExceeded, LimitWall, 400 * time.Millisecond},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if tc.cancelIn > 0 {
				go func() { time.Sleep(tc.cancelIn); cancel() }()
			}
			h := newFakeHost().with("slow", blocking)
			start := time.Now()
			res := Run(ctx, Program{Source: tc.src}, tc.lim(), h)
			assert.Equal(t, tc.want, res.Outcome, "error: %s", res.Error)
			assert.Equal(t, tc.limit, res.Limit)
			assert.Less(t, time.Since(start), slack(tc.within))
			assert.Greater(t, res.Used.WallMillis, int64(0), "the budget record survives the stop")
		})
	}
}

func TestCancelOutcomes_SlowNestedCallTimesOutAloneAndTheScriptContinues(t *testing.T) {
	lim := small()
	lim.Wall, lim.ToolCallTimeout = 5*time.Second, 100*time.Millisecond
	h := newFakeHost().with("slow", blocking).with("fast", text("ok"))
	start := time.Now()
	res := Run(context.Background(), Program{Source: `local r = tools.call("slow") local f = tools.call("fast") return {r.error.code, f.data}`}, lim, h)
	require.Equal(t, OutcomeOK, res.Outcome, res.Error)
	assert.Equal(t, []any{CodeToolCallTimeout, "ok"}, res.Value)
	require.Len(t, res.Calls, 2)
	assert.Equal(t, CodeToolCallTimeout, res.Calls[0].Code)
	assert.False(t, res.Calls[0].OK)
	assert.True(t, res.Calls[1].OK)
	assert.Less(t, time.Since(start), slack(600*time.Millisecond))
}
