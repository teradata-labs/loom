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
	"encoding/json"
	"os"
	"runtime"
	"runtime/debug"
	"runtime/metrics"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestMeasureMemoryHeadroom measures, for each kind of memory bomb, how far
// the Go process's memory grows past a run's Lua allocation budget, and
// checks the worst ratio against PeakMemoryOverhead, which DeriveCapacity
// uses to size the gate. It is opt-in (LUASANDBOX_MEASURE=1) because each
// case allocates several times its budget; it prints one JSON line per case
// for the engine profile. The budget is the Lua allocation limit only: it
// does not cover model charges or the host's other memory.
func TestMeasureMemoryHeadroom(t *testing.T) {
	if os.Getenv("LUASANDBOX_MEASURE") != "1" {
		t.Skip("set LUASANDBOX_MEASURE=1 to measure memory headroom")
	}
	const budget = 32 << 20
	cases := []struct{ name, src string }{
		{"table growth", `local t = {} for i = 1, 1e8 do t[i] = i end`},
		{"small strings", `local t = {} for i = 1, 1e8 do t[i] = tostring(i) end`},
		{"closures", `local t = {} for i = 1, 1e8 do t[i] = function() return i end end`},
		{"string doubling", `local s = "x" for i = 1, 40 do s = s .. s end return #s`},
		{"table.concat", `local s = string.rep("x", 1e6) local t = {} for i = 1, 100 do t[i] = s end return #table.concat(t)`},
		{"gsub expansion", `local s = string.rep("x", 1e7) return #s:gsub(".", "%0%0%0%0")`},
		{"string keys", `local t = {} for i = 1, 1e8 do t["k" .. i] = true end`},
	}
	read := func(names ...string) []uint64 {
		s := make([]metrics.Sample, len(names))
		for i, n := range names {
			s[i].Name = n
		}
		metrics.Read(s)
		out := make([]uint64, len(names))
		for i := range s {
			out[i] = s[i].Value.Uint64()
		}
		return out
	}
	const heap, total, released = "/memory/classes/heap/objects:bytes", "/memory/classes/total:bytes", "/memory/classes/heap/released:bytes"
	worst := 0.0
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			runtime.GC()
			debug.FreeOSMemory()
			b := read(heap, total, released)
			baseHeap, baseRes := b[0], b[1]-b[2]
			var (
				mu                sync.Mutex
				peakHeap, peakRes = baseHeap, baseRes
				done              = make(chan struct{})
				wg                sync.WaitGroup
			)
			wg.Add(1)
			go func() {
				defer wg.Done()
				tick := time.NewTicker(500 * time.Microsecond)
				defer tick.Stop()
				for {
					select {
					case <-done:
						return
					case <-tick.C:
						v := read(heap, total, released)
						mu.Lock()
						peakHeap, peakRes = max(peakHeap, v[0]), max(peakRes, v[1]-v[2])
						mu.Unlock()
					}
				}
			}()
			lim := small()
			lim.MemoryBytes, lim.CPUTicks, lim.Wall = budget, 1<<40, 5*time.Minute
			res := Run(context.Background(), Program{Source: c.src}, lim, newFakeHost())
			close(done)
			wg.Wait()
			require.Equal(t, OutcomeBudgetExceeded, res.Outcome, res.Error)
			require.Equal(t, LimitMemory, res.Limit, res.Error)
			heapRatio := float64(peakHeap-baseHeap) / budget
			resRatio := float64(peakRes-baseRes) / budget
			worst = max(worst, heapRatio, resRatio)
			line, _ := json.Marshal(map[string]any{
				"case": c.name, "goos": runtime.GOOS, "goarch": runtime.GOARCH, "go": runtime.Version(), "race": raceEnabled,
				"budget_bytes": budget, "charged_bytes": res.Used.MemoryBytes,
				"heap_growth_bytes": peakHeap - baseHeap, "heap_ratio": heapRatio,
				"process_growth_bytes": peakRes - baseRes, "process_ratio": resRatio,
			})
			t.Log(string(line))
		})
	}
	t.Logf(`{"worst_ratio": %.2f, "peak_memory_overhead": %.1f}`, worst, PeakMemoryOverhead)
	if raceEnabled {
		// The race runtime changes allocation and release timing: process
		// memory measured 3.8x to 4.5x for table.concat under -race against
		// 2.0x without it, while heap ratios matched. Production binaries are
		// not race builds, so the factor is checked on normal builds only.
		t.Log("race build: ratios recorded, PeakMemoryOverhead not checked")
		return
	}
	assert.LessOrEqual(t, worst, PeakMemoryOverhead, "DeriveCapacity's overhead factor must cover the worst measured case")
}
