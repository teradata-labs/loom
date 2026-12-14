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

package agent

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/teradata-labs/loom/pkg/luasandbox"
	"github.com/teradata-labs/loom/pkg/shuttle"
)

// W6.4.6: the server gate and the per-agent gate are enforced through the real
// run_lua path, and refused and failed runs return their slots.

func waitInUse(t *testing.T, gate *luasandbox.Gate, want int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if inUse, _, _ := gate.Stats(); inUse == want {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	inUse, _, _ := gate.Stats()
	t.Fatalf("gate in use = %d, want %d", inUse, want)
}

func TestLuaGate_PerAgentKeysAreIndependentAndServerCapHolds(t *testing.T) {
	gate := luasandbox.NewGate(4, 1) // server cap 4, one run per agent
	hold := make(chan struct{})
	slow := &luaTestTool{name: "slow", result: func(map[string]interface{}) *shuttle.Result {
		<-hold
		return &shuttle.Result{Success: true, Data: "late"}
	}}
	keyed := func(key string) RunLuaToolOptions {
		return RunLuaToolOptions{Gate: gate, GateKey: func(context.Context) string { return key }}
	}
	_, toolA := newLuaToolAgent(t, keyed("agent-a"), slow)
	_, toolB := newLuaToolAgent(t, keyed("agent-b"), slow)

	// Agent A holds its one slot in a long-running script.
	done := make(chan *shuttle.Result, 1)
	go func() {
		res, _ := toolA.Execute(runLuaCtx("slow"), map[string]interface{}{"script": `tools.call("slow") return "a"`})
		done <- res
	}()
	waitInUse(t, gate, 1)

	// A second run on agent A is refused fast as busy: the per-agent cap.
	res, err := toolA.Execute(runLuaCtx(), map[string]interface{}{"script": "return 1"})
	require.NoError(t, err)
	assert.Equal(t, LuaCodeBusy, res.Error.Code)

	// Agent B is not affected by A's slot: per-agent keys are independent.
	res, err = toolB.Execute(runLuaCtx(), map[string]interface{}{"script": "return 2"})
	require.NoError(t, err)
	require.True(t, res.Success, "%+v", res.Error)

	close(hold)
	first := <-done
	require.True(t, first.Success, "%+v", first.Error)
	inUse, _, _ := gate.Stats()
	assert.Equal(t, 0, inUse, "every run returns its slot")
}

func TestLuaGate_FailedRunsReturnSlots(t *testing.T) {
	gate := luasandbox.NewGate(2, 2)
	tiny := luasandbox.Policy{Limits: luasandbox.Limits{MemoryBytes: 1 << 20}}
	_, tool := newLuaToolAgent(t, RunLuaToolOptions{Gate: gate, Policy: staticLuaPolicy(tiny)})
	for _, script := range []string{
		`error("boom")`, // script error
		`local t = {} for i = 1, 1e7 do t[i] = {} end`, // memory budget
		`return (`, // compile error
	} {
		res, err := tool.Execute(runLuaCtx(), map[string]interface{}{"script": script})
		require.NoError(t, err)
		assert.False(t, res.Success)
		inUse, _, _ := gate.Stats()
		assert.Equal(t, 0, inUse, "a failed run must return its slot: %q", script)
	}
}
