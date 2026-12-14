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
	"fmt"
	"math/rand/v2"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// upstreamExpand is golua v0.3.0's gsub string-replacement expansion, kept
// here as the reference: a Go regexp "%." over the replacement at every
// match. caps[0] is the whole match; a pattern without captures uses it as
// %1 too.
func upstreamExpand(repl string, caps []string) (string, string) {
	var errMsg string
	out := regexp.MustCompile("%.").ReplaceAllStringFunc(repl, func(x string) string {
		if errMsg != "" {
			return ""
		}
		b := x[1]
		switch {
		case '0' <= b && b <= '9':
			idx := int(b - '0')
			if idx > len(caps)-1 {
				errMsg = fmt.Sprintf("invalid capture index %%%d", idx)
				return ""
			}
			return caps[idx]
		case b == '%':
			return x[1:]
		default:
			errMsg = "invalid use of '%'"
		}
		return x[1:]
	})
	return out, errMsg
}

// TestGsubReplacementMatchesUpstream runs string.gsub through the engine and
// compares each result and error with the upstream expansion, for fixed edge
// cases and seeded random replacements over the characters that matter.
func TestGsubReplacementMatchesUpstream(t *testing.T) {
	const src = `
local out = {}
for i, r in ipairs(args.repls) do
  local ok, v = pcall(string.gsub, args.subject, args.pattern, r)
  out[i] = ok and ("ok:" .. v) or ("err:" .. tostring(v))
end
return out`
	fixed := []string{
		"", "plain", "%%", "%0", "%1", "%2", "%3", "%9", "%", "a%", "%\n", "%%\n", "%%%",
		"%a", "%x%1", "%1%x", "%3%x", "%x%3", "%é", "%\xff", "x%0y%1z%2", "%%1", "%%%1", "%\n%1",
	}
	alphabet := []string{"%", "%", "%", "0", "1", "2", "3", "a", "\n", "é", "\xff", "z"}
	r := rand.New(rand.NewPCG(6, 3))
	repls := append([]string{}, fixed...)
	for i := 0; i < 400; i++ {
		var b strings.Builder
		for j := r.IntN(8); j > 0; j-- {
			b.WriteString(alphabet[r.IntN(len(alphabet))])
		}
		repls = append(repls, b.String())
	}
	for _, c := range []struct {
		name, subject, pattern string
		caps                   []string
	}{
		{"two captures", "ab", "^(a)(b)$", []string{"ab", "a", "b"}},
		{"no capture", "ab", "^ab$", []string{"ab", "ab"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			list := make([]any, len(repls))
			for i, s := range repls {
				list[i] = s
			}
			lim := small()
			lim.MaxResultBytes = 1 << 20
			res := Run(context.Background(), Program{Source: src, Args: map[string]any{"subject": c.subject, "pattern": c.pattern, "repls": list}}, lim, newFakeHost())
			require.Equal(t, OutcomeOK, res.Outcome, res.Error)
			got, ok := res.Value.([]any)
			require.True(t, ok, "%T", res.Value)
			require.Len(t, got, len(repls))
			for i, repl := range repls {
				want, wantErr := upstreamExpand(repl, c.caps)
				g := got[i].(string)
				if wantErr != "" {
					if assert.True(t, strings.HasPrefix(g, "err:"), "repl %q: got %q, want error %q", repl, g, wantErr) {
						assert.Contains(t, g, wantErr, "repl %q", repl)
					}
					continue
				}
				assert.Equal(t, "ok:"+want, g, "repl %q", repl)
			}
		})
	}
}

// A gsub whose substitutions are all empty returns "", as reference Lua
// does. Upstream golua returned the input string whenever the result was
// empty, so stripping every character left the text unchanged.
func TestGsubEmptyResult(t *testing.T) {
	for src, want := range map[string]any{
		`return (("ab"):gsub("ab", ""))`:                         "",
		`return (("ab"):gsub(".", ""))`:                          "",
		`return (("ab"):gsub(".", {a = "", b = ""}))`:            "",
		`return (("ab"):gsub(".", function() return "" end))`:    "",
		`return (("ab"):gsub("x", ""))`:                          "ab", // no match
		`return (("aXb"):gsub("X", ""))`:                         "ab",
		`return (("ab"):gsub(".", {}))`:                          "ab", // nil keeps the match
		`return (("ab"):gsub(".", function() return false end))`: "ab",
		`return select(2, ("ab"):gsub(".", ""))`:                 int64(2),
	} {
		res := runSrc(t, src, nil)
		require.Equal(t, OutcomeOK, res.Outcome, "%s: %s", src, res.Error)
		assert.Equal(t, want, res.Value, src)
	}
}

// Each gsub match is charged CPU, so the CPU budget bounds a gsub-heavy
// script in proportion to its work, not only the wall budget.
func TestGsubChargesCPUPerMatch(t *testing.T) {
	const n = 10_000
	res := runSrc(t, fmt.Sprintf(`return #(string.rep("x", %d):gsub(".", "y"))`, n), nil)
	require.Equal(t, OutcomeOK, res.Outcome, res.Error)
	assert.GreaterOrEqual(t, res.Used.CPUTicks, uint64(n*16), "ticks %d for %d matches", res.Used.CPUTicks, n)

	// A budget that a plain loop of the same tick count respects also stops
	// the gsub loop well before its wall budget.
	lim := small()
	lim.CPUTicks = 1_000_000
	lim.Wall = 30 * time.Second
	stopped := Run(context.Background(), Program{Source: `local s = string.rep("x", 1e6) local r = s:gsub(".", "y") return #r`}, lim, newFakeHost())
	require.Equal(t, OutcomeBudgetExceeded, stopped.Outcome, stopped.Error)
	assert.Equal(t, LimitCPU, stopped.Limit)
}

// The ticks a gsub-heavy script is charged per second stay within a small
// factor of plain Lua's. Upstream ran a Go regexp over the replacement at
// every match and charged 2 ticks for about 200 ns of work, so gsub ran at
// a sixth to a tenth of plain Lua's rate and outlasted CPU budgets. Best of
// three runs, so a busy machine does not fail the test.
func TestGsubTicksPerSecondNearPlainLua(t *testing.T) {
	rate := func(src string) float64 {
		best := 0.0
		for i := 0; i < 3; i++ {
			lim := small()
			lim.CPUTicks, lim.Wall, lim.MemoryBytes = 1<<40, 5*time.Minute, 64<<20
			start := time.Now()
			res := Run(context.Background(), Program{Source: src}, lim, newFakeHost())
			el := time.Since(start).Seconds()
			require.Equal(t, OutcomeOK, res.Outcome, res.Error)
			best = max(best, float64(res.Used.CPUTicks)/el)
		}
		return best
	}
	plain := rate(`local x = 0 for i = 1, 2e6 do x = x + i end return x`)
	short := rate(`local s = string.rep("x", 2e5) return #(s:gsub(".", "y"))`)
	expand := rate(`local s = string.rep("x", 1e5) return #(s:gsub(".", "%0%0%0%0%0%0%0%0"))`)
	t.Logf("ticks/s: plain %.3g, gsub short %.3g, gsub expanding %.3g", plain, short, expand)
	assert.Greater(t, short, plain/4, "short replacement")
	assert.Greater(t, expand, plain/4, "expanding replacement")
}
