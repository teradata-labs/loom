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
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// table.concat on a table without a metatable takes the exact-size path;
// a table with an (empty) metatable takes the general path. Both must give
// the same result or the same error for every argument shape.
func TestConcatPathsAgree(t *testing.T) {
	const src = `
local cases = {
  {{"a", "b", "c"}},
  {{"a", "b", "c"}, ", "},
  {{"a", "b", "c"}, "-", 2},
  {{"a", "b", "c"}, "-", 2, 3},
  {{"a", "b", "c"}, "-", 3, 2},
  {{"a", "b", "c"}, "-", 1, 5},
  {{1, 2.5, "x", 3}, "|"},
  {{"a", true, "c"}},
  {{"a", {}, "c"}, ","},
  {{}},
  {{""}, "sep"},
  {{"a", "", "b"}, ""},
  {{"x"}, "", math.maxinteger, math.maxinteger},
  {{"x"}, "", math.mininteger, math.mininteger + 1},
}
local function run(c, meta)
  local t = {}
  for k, v in pairs(c[1]) do t[k] = v end
  if meta then setmetatable(t, {}) end
  local args = {t}
  for k = 2, #c do args[k] = c[k] end
  local ok, r = pcall(table.concat, table.unpack(args, 1, #c))
  return (ok and "ok:" or "err:") .. tostring(r)
end
local out = {}
for i, c in ipairs(cases) do
  out[i] = {run(c, false), run(c, true)}
end
return out`
	res := runSrc(t, src, nil)
	require.Equal(t, OutcomeOK, res.Outcome, res.Error)
	rows := res.Value.([]any)
	require.Len(t, rows, 14)
	for i, r := range rows {
		pair := r.([]any)
		assert.Equal(t, pair[1], pair[0], "case %d: raw path %q, general path %q", i+1, pair[0], pair[1])
	}
	assert.Equal(t, "ok:a, b, c", rows[1].([]any)[0])
	assert.Contains(t, rows[7].([]any)[0], "invalid value (", "a non-string value is an error")
}

// A budget-killed table.concat of a plain table stops before it allocates
// the result: the Go heap grows by about one piece, not by a multiple of
// the budget as the growing-buffer path did.
func TestConcatChargesBeforeAllocating(t *testing.T) {
	lim := small()
	lim.Wall = 30 * time.Second
	runtime.GC()
	stop := sampleHeapPeak()
	res := Run(context.Background(), Program{Source: `local s = string.rep("x", 1e6) local t = {} for i = 1, 100 do t[i] = s end return #table.concat(t)`}, lim, newFakeHost())
	base, peak := stop()
	require.Equal(t, OutcomeBudgetExceeded, res.Outcome, res.Error)
	assert.Equal(t, LimitMemory, res.Limit)
	grew := peak - min(base, peak)
	assert.Less(t, grew, lim.MemoryBytes/2, "heap grew %d MiB for a %d MiB budget", grew>>20, lim.MemoryBytes>>20)
}
