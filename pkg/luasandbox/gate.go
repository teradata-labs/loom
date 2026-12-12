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
	"math"
	"os"
	"path"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
)

// Gate bounds concurrent runs per process and per key (a user or an agent).
// It never blocks: callers that find it full fail fast and fall back to
// direct tool calls, so a busy gate can never hold up a turn.
type Gate struct {
	mu        sync.Mutex
	maxTotal  int
	maxPerKey int
	total     int
	perKey    map[string]int
}

// NewGate returns a gate admitting maxTotal runs at once, at most maxPerKey
// for any one key. Values below 1 become 1.
func NewGate(maxTotal, maxPerKey int) *Gate {
	return &Gate{maxTotal: max(maxTotal, 1), maxPerKey: max(maxPerKey, 1), perKey: map[string]int{}}
}

// TryAcquire takes a slot for key. When ok is false no slot was taken.
// release returns the slot; calling it more than once is harmless.
func (g *Gate) TryAcquire(key string) (release func(), ok bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.total >= g.maxTotal || g.perKey[key] >= g.maxPerKey {
		return func() {}, false
	}
	g.total++
	g.perKey[key]++
	var once sync.Once
	return func() {
		once.Do(func() {
			g.mu.Lock()
			defer g.mu.Unlock()
			g.total--
			if g.perKey[key]--; g.perKey[key] <= 0 {
				delete(g.perKey, key)
			}
		})
	}, true
}

// Resize changes the limits. Runs already admitted keep their slots; new runs
// are refused until usage drops below the new limits.
func (g *Gate) Resize(maxTotal, maxPerKey int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.maxTotal, g.maxPerKey = max(maxTotal, 1), max(maxPerKey, 1)
}

// Stats reports slots in use and the current limits.
func (g *Gate) Stats() (inUse, maxTotal, maxPerKey int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.total, g.maxTotal, g.maxPerKey
}

// Capacity derivation constants.
const (
	// PeakMemoryOverhead is the worst measured ratio of a budget-killed run's
	// peak resident memory to its memory budget, rounded up. With the
	// vendored golua charging tables what they allocate, tables measure 0.8x
	// to 1.25x; the remaining gap is strings (headers are not charged, 2.3x)
	// and closures (2.7x), plus growth by doubling in string buffers.
	// GOMEMLIMIT does not lower any of it.
	PeakMemoryOverhead = 3.0
	// ScriptMemoryShare is the fraction of process memory concurrent runs may
	// use in the worst case.
	ScriptMemoryShare = 0.4
	// MinSlots and MaxSlots bound DeriveCapacity's slot count.
	MinSlots = 2
	MaxSlots = 16
	// minDerivedMemory is the smallest per-run budget DeriveCapacity returns.
	minDerivedMemory = 16 << 20
)

// DeriveCapacity sizes the gate from the process memory limit: as many
// concurrent runs (MinSlots to MaxSlots) as fit when every one sits at its
// worst-case peak (PeakMemoryOverhead times its budget) and together they use
// at most ScriptMemoryShare of memLimit. When even MinSlots runs do not fit at
// perRunBytes, it lowers the per-run budget instead of the slot count, but
// never below minDerivedMemory. When MinSlots runs do not fit even at
// minDerivedMemory it returns 0 slots: the process is too small to run
// scripts safely, and the caller must not admit any.
func DeriveCapacity(memLimit, perRunBytes uint64) (slots int, runBytes uint64) {
	if perRunBytes == 0 {
		perRunBytes = DefaultLimits().MemoryBytes
	}
	budget := ScriptMemoryShare * float64(memLimit)
	n := int(math.Floor(budget / (PeakMemoryOverhead * float64(perRunBytes))))
	if n >= MinSlots {
		return min(n, MaxSlots), perRunBytes
	}
	fit := uint64(budget / (PeakMemoryOverhead * MinSlots))
	if fit < minDerivedMemory {
		return 0, 0
	}
	return MinSlots, min(fit, perRunBytes)
}

// ProcessMemoryLimit returns the memory the process may use: the smallest
// cgroup memory limit on the path from the process's own cgroup to the root,
// else GOMEMLIMIT when set, else 1 GiB.
//
// The process's own cgroup comes from /proc/self/cgroup. In a container with a
// cgroup namespace that is the root of /sys/fs/cgroup; under systemd it is the
// service's cgroup (for example /system.slice/looms.service), whose
// memory.max holds a MemoryMax= setting, while the host's root cgroup has no
// limit file at all. Reading only the root files missed such a limit and the
// gate then planned against a larger process than the one it runs in.
func ProcessMemoryLimit() uint64 {
	// #nosec G304 -- fixed kernel path; tests call cgroupLimitFiles directly
	self, _ := os.ReadFile(procSelfCgroup)
	if v, ok := cgroupMemoryLimit(cgroupLimitFiles(string(self), cgroupMountRoot)); ok {
		return v
	}
	if l := debug.SetMemoryLimit(-1); l > 0 && l < math.MaxInt64 {
		return uint64(l)
	}
	return 1 << 30
}

const (
	procSelfCgroup  = "/proc/self/cgroup"
	cgroupMountRoot = "/sys/fs/cgroup"
)

// cgroupLimitFiles lists the memory-limit files that bound a process whose
// /proc/self/cgroup content is self, for cgroup v2 (memory.max) and v1
// (memory/memory.limit_in_bytes), from the process's own cgroup up to the
// root. With no usable cgroup line it lists the two root files, which is the
// view inside a container with a cgroup namespace.
func cgroupLimitFiles(self, root string) []string {
	var files []string
	// The cgroup path from the kernel is slash-separated on every OS; walk it
	// with package path so the loop ends at "/" wherever the tests run.
	walk := func(base, rel, leaf string) {
		dir := path.Clean("/" + rel)
		for {
			files = append(files, filepath.Join(base, filepath.FromSlash(dir), leaf))
			if dir == "/" {
				return
			}
			dir = path.Dir(dir)
		}
	}
	for _, line := range strings.Split(self, "\n") {
		parts := strings.SplitN(strings.TrimSpace(line), ":", 3)
		if len(parts) != 3 || strings.Contains(parts[2], "..") {
			continue
		}
		switch {
		case parts[0] == "0" && parts[1] == "":
			walk(root, parts[2], "memory.max")
		case hasController(parts[1], "memory"):
			walk(filepath.Join(root, "memory"), parts[2], "memory.limit_in_bytes")
		}
	}
	if len(files) == 0 {
		return []string{filepath.Join(root, "memory.max"), filepath.Join(root, "memory", "memory.limit_in_bytes")}
	}
	return files
}

func hasController(list, name string) bool {
	for _, c := range strings.Split(list, ",") {
		if c == name {
			return true
		}
	}
	return false
}

// cgroupMemoryLimit returns the smallest finite limit among the readable files.
// An unreadable file, "max", a value of 2^60 or more (cgroup v1's unlimited
// sentinel), zero and unparseable content all mean "no limit at this level".
func cgroupMemoryLimit(files []string) (uint64, bool) {
	var best uint64
	found := false
	for _, p := range files {
		// #nosec G304 -- p is a cgroup limit file built by cgroupLimitFiles from the kernel's /proc/self/cgroup; tests substitute temp files
		b, err := os.ReadFile(filepath.Clean(p))
		if err != nil {
			continue
		}
		v, err := strconv.ParseUint(strings.TrimSpace(string(b)), 10, 64)
		if err != nil || v == 0 || v >= 1<<60 {
			continue
		}
		if !found || v < best {
			best, found = v, true
		}
	}
	return best, found
}
