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

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/teradata-labs/loom/pkg/luasandbox"
	"github.com/teradata-labs/loom/pkg/shuttle"
)

// W6.4.2: the exact allow, deny and reserved-name rules hold in the selected
// path, including recursion, malformed patterns and a tool registered after
// the provider projection was recorded.

func TestLuaRules_ToolRegisteredAfterProjectionIsNotVisible(t *testing.T) {
	known := &luaTestTool{name: "known"}
	late := &luaTestTool{name: "late"}
	ag := newLuaTestAgent(t, shuttle.NewChain([]shuttle.Hook{&luaRecordingHook{}}, nil, nil), known)

	t.Run("in the projection but registered after the host was built", func(t *testing.T) {
		h := newTestHost(t, ag, luaCtx([]string{"known", "late"}), LuaHostOptions{})
		ag.RegisterTool(late)
		res, err := h.CallTool(context.Background(), "late", nil)
		require.NoError(t, err)
		require.False(t, res.OK)
		assert.Equal(t, luasandbox.CodeToolNotVisible, res.Error.Code)
		assert.EqualValues(t, 0, late.runs.Load())
	})
	t.Run("registered after the projection and not in it", func(t *testing.T) {
		h := newTestHost(t, ag, luaCtx([]string{"known"}), LuaHostOptions{})
		res, err := h.CallTool(context.Background(), "late", nil)
		require.NoError(t, err)
		require.False(t, res.OK)
		assert.Equal(t, luasandbox.CodeToolNotVisible, res.Error.Code)
		tools, err := h.ListTools(context.Background())
		require.NoError(t, err)
		require.Len(t, tools, 1)
		assert.Equal(t, "known", tools[0].Name)
	})
}

func TestLuaRules_RecursionIsHardDeniedThroughRunLua(t *testing.T) {
	// Even when the reserved names are in the projection, a script cannot start
	// another script or manage scripts.
	_, tool := newLuaToolAgent(t, RunLuaToolOptions{})
	res, err := tool.Execute(runLuaCtx("manage_lua_scripts", "lua_report"), map[string]interface{}{
		"script": `local a = tools.call("run_lua", {script = "return 1"})
local b = tools.call("manage_lua_scripts", {action = "list"})
local c = tools.call("lua_report", {})
return {a.error.code, b.error.code, c.error.code}`,
	})
	require.NoError(t, err)
	require.True(t, res.Success, "%+v", res.Error)
	assert.Equal(t, []any{luasandbox.CodeHardDenied, luasandbox.CodeHardDenied, luasandbox.CodeHardDenied}, res.Data)
}

func TestLuaRules_MalformedPatternsRefuseTheRun(t *testing.T) {
	for _, pat := range []string{"[", "[a-", "\\", " "} {
		t.Run(pat, func(t *testing.T) {
			for _, list := range []string{"allow", "deny", "deny_for_shared"} {
				pol := luasandbox.Policy{}
				switch list {
				case "allow":
					pol.Allow = []string{pat}
				case "deny":
					pol.Deny = []string{pat}
				default:
					pol.DenyForShared = []string{pat}
				}
				_, tool := newLuaToolAgent(t, RunLuaToolOptions{Policy: staticLuaPolicy(pol)})
				res, err := tool.Execute(runLuaCtx(), map[string]interface{}{"script": "return 1"})
				require.NoError(t, err)
				assert.Equal(t, LuaCodePolicyDenied, res.Error.Code, "%s list with pattern %q must refuse the run", list, pat)
			}
		})
	}
}

func TestLuaRules_AllowListIsExactInTheSelectedPath(t *testing.T) {
	a := &luaTestTool{name: "read_note"}
	b := &luaTestTool{name: "read_notes_all"}
	_, tool := newLuaToolAgent(t, RunLuaToolOptions{Policy: staticLuaPolicy(luasandbox.Policy{Allow: []string{"read_note"}})}, a, b)
	res, err := tool.Execute(runLuaCtx("read_note", "read_notes_all"), map[string]interface{}{
		"script": `local x = tools.call("read_note", {q = "a"}) local y = tools.call("read_notes_all", {}) return {x.ok, y.error.code}`,
	})
	require.NoError(t, err)
	require.True(t, res.Success, "%+v", res.Error)
	assert.Equal(t, []any{true, luasandbox.CodeToolNotVisible}, res.Data, "an allow entry matches exactly, not as a prefix")
	assert.EqualValues(t, 0, b.runs.Load())
}
