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
)

const pinnedSrc = `return {collected = true, n = 3}`

func pinnedResolver(source string) ScriptResolver {
	return func(_ context.Context, name string) (ResolvedScript, error) {
		return ResolvedScript{Name: name, Source: source, Trust: luasandbox.TrustOwn}, nil
	}
}

// W6.4.1: a profile that promises a reviewed script refuses inline source and
// any script whose source is not the pinned one.
func TestRunLuaTool_PinnedRefusesInlineAndChangedSource(t *testing.T) {
	pins := &PinnedScripts{InlineAllowed: false, Hashes: map[string]string{"collect-v1": SourceHash(pinnedSrc)}}

	t.Run("inline source is refused", func(t *testing.T) {
		_, tool := newLuaToolAgent(t, RunLuaToolOptions{Pinned: pins, Resolve: pinnedResolver(pinnedSrc)})
		res, err := tool.Execute(runLuaCtx(), map[string]interface{}{"script": "return 1"})
		require.NoError(t, err)
		require.False(t, res.Success)
		assert.Equal(t, LuaCodePolicyDenied, res.Error.Code)
		assert.Contains(t, res.Error.Message, "reviewed script")
	})
	t.Run("the pinned script with the reviewed source runs", func(t *testing.T) {
		_, tool := newLuaToolAgent(t, RunLuaToolOptions{Pinned: pins, Resolve: pinnedResolver(pinnedSrc)})
		res, err := tool.Execute(runLuaCtx(), map[string]interface{}{"name": "collect-v1"})
		require.NoError(t, err)
		require.True(t, res.Success, "%+v", res.Error)
		assert.Equal(t, map[string]any{"collected": true, "n": int64(3)}, res.Data)
	})
	t.Run("a changed source is refused", func(t *testing.T) {
		_, tool := newLuaToolAgent(t, RunLuaToolOptions{Pinned: pins, Resolve: pinnedResolver(pinnedSrc + " -- edited")})
		res, err := tool.Execute(runLuaCtx(), map[string]interface{}{"name": "collect-v1"})
		require.NoError(t, err)
		require.False(t, res.Success)
		assert.Equal(t, LuaCodePolicyDenied, res.Error.Code)
		assert.Contains(t, res.Error.Message, "differs from the reviewed version")
	})
	t.Run("an unpinned name is refused", func(t *testing.T) {
		_, tool := newLuaToolAgent(t, RunLuaToolOptions{Pinned: pins, Resolve: pinnedResolver(pinnedSrc)})
		res, err := tool.Execute(runLuaCtx(), map[string]interface{}{"name": "other"})
		require.NoError(t, err)
		require.False(t, res.Success)
		assert.Equal(t, LuaCodePolicyDenied, res.Error.Code)
		assert.Contains(t, res.Error.Message, "not a pinned reviewed script")
	})
}

// Generic defaults stay compatible: with no pins, inline source and any saved
// script run as before.
func TestRunLuaTool_NoPinsKeepsGenericBehavior(t *testing.T) {
	_, tool := newLuaToolAgent(t, RunLuaToolOptions{Resolve: pinnedResolver(pinnedSrc)})
	res, err := tool.Execute(runLuaCtx(), map[string]interface{}{"script": "return 7"})
	require.NoError(t, err)
	require.True(t, res.Success, "%+v", res.Error)
	assert.Equal(t, int64(7), res.Data)

	res, err = tool.Execute(runLuaCtx(), map[string]interface{}{"name": "anything"})
	require.NoError(t, err)
	require.True(t, res.Success, "%+v", res.Error)
}

// With InlineAllowed, inline runs without a pin while named scripts are still
// held to their pins.
func TestRunLuaTool_PinnedWithInlineAllowed(t *testing.T) {
	pins := &PinnedScripts{InlineAllowed: true, Hashes: map[string]string{"collect-v1": SourceHash(pinnedSrc)}}
	_, tool := newLuaToolAgent(t, RunLuaToolOptions{Pinned: pins, Resolve: pinnedResolver("return 'drifted'")})
	res, err := tool.Execute(runLuaCtx(), map[string]interface{}{"script": "return 1"})
	require.NoError(t, err)
	require.True(t, res.Success, "%+v", res.Error)

	res, err = tool.Execute(runLuaCtx(), map[string]interface{}{"name": "collect-v1"})
	require.NoError(t, err)
	require.False(t, res.Success)
	assert.Equal(t, LuaCodePolicyDenied, res.Error.Code)
}

func TestPinnedScriptsValidate(t *testing.T) {
	var none *PinnedScripts
	assert.NoError(t, none.Validate())
	assert.NoError(t, (&PinnedScripts{Hashes: map[string]string{"a": SourceHash("x")}}).Validate())
	assert.Error(t, (&PinnedScripts{Hashes: map[string]string{"a": "abc"}}).Validate())
	assert.Error(t, (&PinnedScripts{Hashes: map[string]string{"": SourceHash("x")}}).Validate())

	// A malformed pin set fails closed at run time.
	_, tool := newLuaToolAgent(t, RunLuaToolOptions{Pinned: &PinnedScripts{Hashes: map[string]string{"a": "bad"}}, Resolve: pinnedResolver(pinnedSrc)})
	res, err := tool.Execute(runLuaCtx(), map[string]interface{}{"name": "a"})
	require.NoError(t, err)
	assert.Equal(t, LuaCodePolicyDenied, res.Error.Code)
}
