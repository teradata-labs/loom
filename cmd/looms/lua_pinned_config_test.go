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

package main

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/teradata-labs/loom/pkg/agent"
)

// W6.4.1: tools.lua.pinned flows into run_lua's pinned-script mode, and a
// malformed pin aborts serve.
func TestNewLuaRuntime_PinnedScripts(t *testing.T) {
	base := LuaToolsConfig{Enabled: true, Limits: LuaLimitsConfig{MaxConcurrentRunsPerKey: 2}}

	t.Run("generic defaults leave pins off", func(t *testing.T) {
		c := base
		c.Pinned = LuaPinnedConfig{InlineAllowed: true}
		rt, err := newLuaRuntime(c, luaGuards{}, 4<<30, t.TempDir(), zap.NewNop())
		require.NoError(t, err)
		require.NotNil(t, rt)
		assert.Nil(t, rt.options.Pinned)
	})
	t.Run("a reviewed-script profile pins by hash and refuses inline", func(t *testing.T) {
		c := base
		c.Pinned = LuaPinnedConfig{InlineAllowed: false, Scripts: map[string]string{"collect-v1": agent.SourceHash("return 1")}}
		rt, err := newLuaRuntime(c, luaGuards{}, 4<<30, t.TempDir(), zap.NewNop())
		require.NoError(t, err)
		require.NotNil(t, rt.options.Pinned)
		assert.False(t, rt.options.Pinned.InlineAllowed)
		assert.Equal(t, agent.SourceHash("return 1"), rt.options.Pinned.Hashes["collect-v1"])
	})
	t.Run("a malformed pin fails closed at startup", func(t *testing.T) {
		c := base
		c.Pinned = LuaPinnedConfig{Scripts: map[string]string{"collect-v1": "not-a-sha256"}}
		_, err := newLuaRuntime(c, luaGuards{}, 4<<30, t.TempDir(), zap.NewNop())
		require.Error(t, err)
		assert.Contains(t, err.Error(), "tools.lua.pinned")
	})
}
