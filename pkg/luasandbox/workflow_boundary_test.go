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
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A workflow stage accepts a script's result only when Outcome is ok. These
// cases are the ones a review collection script meets: a broken host, a
// cancelled stage, a deadline, a tool that keeps running after it was
// cancelled. In each the script tries to hide the failure (pcall, xpcall, a
// fallback value), and in each the run must end with a non-ok outcome and no
// Value, so nothing downstream can mistake it for collected evidence.
func TestFailedOrCancelledHostYieldsNoAcceptedResult(t *testing.T) {
	const hide = `
local ok, r = pcall(tools.call, "x")
local ok2 = xpcall(function() return tools.must("x") end, function() return "handled" end)
return {status = "collected", files = {"a.go"}}`

	type tc struct {
		host    func() Host
		ctx     func() (context.Context, context.CancelFunc)
		src     string
		outcome Outcome
		limit   string
	}
	bg := func() (context.Context, context.CancelFunc) { return context.WithCancel(context.Background()) }
	cancelSoon := func() (context.Context, context.CancelFunc) {
		ctx, cancel := context.WithCancel(context.Background())
		time.AfterFunc(50*time.Millisecond, cancel)
		return ctx, cancel
	}
	deadline := func() (context.Context, context.CancelFunc) {
		return context.WithTimeout(context.Background(), 50*time.Millisecond)
	}
	cases := map[string]tc{
		"host error":             {host: func() Host { return errHost{newFakeHost()} }, ctx: bg, src: hide, outcome: OutcomeHostError},
		"host panic":             {host: func() Host { return panicHost{newFakeHost()} }, ctx: bg, src: hide, outcome: OutcomeHostError},
		"nil result":             {host: func() Host { return nilHost{newFakeHost()} }, ctx: bg, src: hide, outcome: OutcomeHostError},
		"cancel during a call":   {host: func() Host { return newFakeHost().with("x", blocking) }, ctx: cancelSoon, src: hide, outcome: OutcomeCancelled},
		"deadline during a call": {host: func() Host { return newFakeHost().with("x", blocking) }, ctx: deadline, src: hide, outcome: OutcomeCancelled},
		"late success after cancel": {
			host: func() Host {
				return newFakeHost().with("x", func(context.Context, map[string]any) (*CallResult, error) {
					time.Sleep(200 * time.Millisecond) // ignores cancellation
					return &CallResult{OK: true, Data: "fresh evidence"}, nil
				})
			},
			ctx: cancelSoon, src: hide, outcome: OutcomeCancelled,
		},
		"cancel while computing after a good call": {
			host:    func() Host { return newFakeHost().with("x", text("ok")) },
			ctx:     cancelSoon,
			src:     `local r = tools.call("x") local n = 0 while true do n = n + 1 end return r`,
			outcome: OutcomeCancelled,
		},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := c.ctx()
			defer cancel()
			lim := small()
			lim.CPUTicks = 1 << 40
			res := Run(ctx, Program{Source: c.src}, lim, c.host())
			require.Equal(t, c.outcome, res.Outcome, "error: %s", res.Error)
			assert.Nil(t, res.Value, "a non-ok run must carry no value a stage could accept")
			assert.NotEqual(t, OutcomeOK, res.Outcome)
			assert.NotContains(t, res.Error, "exploded", "panic text stays out of the model-facing error")
		})
	}
}

// After a cancellation no further tool call starts, even if the script loops
// over calls inside pcall.
func TestNoToolCallStartsAfterCancellation(t *testing.T) {
	var started atomic.Int32
	h := newFakeHost().with("x", func(ctx context.Context, _ map[string]any) (*CallResult, error) {
		started.Add(1)
		<-ctx.Done()
		return nil, ctx.Err()
	})
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(50*time.Millisecond, cancel)
	lim := small()
	res := Run(ctx, Program{Source: `for i = 1, 5 do pcall(tools.call, "x") end return "done"`}, lim, h)
	require.Equal(t, OutcomeCancelled, res.Outcome, res.Error)
	assert.Nil(t, res.Value)
	assert.Equal(t, int32(1), started.Load(), "calls started: %v", h.callNames())
}

// A tool that answers ok=false is data, not a host failure: the run is ok and
// the script's value carries the failure, so the stage's own contract (the
// evidence schema) decides. This keeps a denied or missing tool distinct from
// a broken host.
func TestToolLevelFailureIsDataNotAcceptance(t *testing.T) {
	h := newFakeHost().with("x", failing("DENIED", "not allowed"))
	res := Run(context.Background(), Program{Source: `local r = tools.call("x") return {ok = r.ok, code = r.error.code}`}, small(), h)
	require.Equal(t, OutcomeOK, res.Outcome, res.Error)
	assert.Equal(t, map[string]any{"ok": false, "code": "DENIED"}, res.Value)
	require.Len(t, res.Calls, 1)
	assert.False(t, res.Calls[0].OK)
	assert.Equal(t, "DENIED", res.Calls[0].Code)
}
