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
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// W6.4.4: source, argument, return-value and allocation limits hold at their
// boundaries. Every cut is reported; nothing is cut silently; invalid UTF-8
// and structured results survive; a killed run still carries its budget record.

func TestBounds_OversizedSourceIsAnExplicitRefusal(t *testing.T) {
	lim := small()
	lim.MaxSourceBytes = 1024
	src := "return 1 " + strings.Repeat("-- padding\n", 200)
	require.Greater(t, len(src), 1024)
	res := Run(context.Background(), Program{Source: src}, lim, newFakeHost())
	assert.Equal(t, OutcomeScriptError, res.Outcome)
	assert.Contains(t, res.Error, "limit is 1024")
	assert.Nil(t, res.Value, "an oversized source never runs, so nothing is returned")
}

func TestBounds_OversizedReturnValueIsCutAndReported(t *testing.T) {
	lim := small()
	lim.MaxResultBytes = 1024
	res := Run(context.Background(), Program{Source: `return string.rep("x", 5000)`}, lim, newFakeHost())
	require.Equal(t, OutcomeOK, res.Outcome, res.Error)
	assert.True(t, res.Truncated.Value, "the cut must be reported")
	s, ok := res.Value.(string)
	require.True(t, ok, "a cut string is still a string: %T", res.Value)
	assert.NotEmpty(t, s)
	assert.Less(t, len(s), 5000)
}

func TestBounds_StructuredResultOverLimitIsReportedNotSilentlyDropped(t *testing.T) {
	lim := small()
	lim.MaxResultBytes = 512
	res := Run(context.Background(), Program{Source: `local t = {} for i = 1, 500 do t[i] = {k = i, s = "vvvvvvvv"} end return {items = t, n = 500}`}, lim, newFakeHost())
	require.Equal(t, OutcomeOK, res.Outcome, res.Error)
	assert.True(t, res.Truncated.Value, "a structured value over the limit reports the cut")
}

func TestBounds_OutputIsCappedWithMarkerAndStaysValidUTF8(t *testing.T) {
	lim := small()
	lim.MaxOutputBytes = 512
	res := Run(context.Background(), Program{Source: `for i = 1, 200 do print("ééééé-" .. i) end return 1`}, lim, newFakeHost())
	require.Equal(t, OutcomeOK, res.Outcome, res.Error)
	assert.True(t, res.Truncated.Output)
	assert.True(t, utf8.ValidString(res.Output), "truncation never splits a rune")
	assert.LessOrEqual(t, len(res.Output), 512)
}

func TestBounds_OversizedCallResultIsCutAndReported(t *testing.T) {
	lim := small()
	lim.MaxCallResultBytes = 1024
	h := newFakeHost().with("big", text(strings.Repeat("y", 5000)))
	res := Run(context.Background(), Program{Source: `local r = tools.call("big", {}) return type(r.data)`}, lim, h)
	require.Equal(t, OutcomeOK, res.Outcome, res.Error)
	assert.True(t, res.Truncated.CallResults, "a cut call result is reported")
	assert.Equal(t, "string", res.Value)
}

func TestBounds_OversizedCallArgumentsAreAnExplicitError(t *testing.T) {
	lim := small()
	lim.MaxCallResultBytes = 1024
	h := newFakeHost().with("echo", echo)
	res := Run(context.Background(), Program{Source: `tools.call("echo", {big = string.rep("z", 5000)}) return 1`}, lim, h)
	assert.Equal(t, OutcomeScriptError, res.Outcome, res.Error)
	assert.Contains(t, res.Error, "arguments")
	assert.Empty(t, h.callNames(), "oversized arguments never reach the host")
}

func TestBounds_InvalidUTF8InReturnValueSurvives(t *testing.T) {
	res := runSrc(t, `return "\xff\xfe-ok"`, nil)
	require.Equal(t, OutcomeOK, res.Outcome, res.Error)
	s, ok := res.Value.(string)
	require.True(t, ok)
	assert.Contains(t, s, "-ok")
	assert.False(t, res.Truncated.Value)
}

func TestBounds_KilledRunCarriesItsBudgetRecord(t *testing.T) {
	lim := small()
	lim.CPUTicks = 1_000_000
	res := Run(context.Background(), Program{Source: `local x = 0 while true do x = x + 1 end`}, lim, newFakeHost())
	require.Equal(t, OutcomeBudgetExceeded, res.Outcome, res.Error)
	assert.Equal(t, LimitCPU, res.Limit)
	assert.Greater(t, res.Used.CPUTicks, uint64(0), "the budget record is kept on a kill")
	assert.Greater(t, res.Used.WallMillis, int64(0))
}
