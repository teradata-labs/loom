// Copyright 2026 Teradata
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package agent

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/validation"
)

// The automatic fold is on unless a config turns it off: the zero value of the
// Go field, of the proto field and of an agent file with no key all mean on.
func TestAutoFoldSwitch_TheDefaultIsOn(t *testing.T) {
	assert.False(t, DefaultConfig().DisableAutoFold, "DefaultConfig turns the automatic fold off")
	assert.False(t, (&Config{}).DisableAutoFold, "a zero Config turns the automatic fold off")
	assert.False(t, (&loomv1.MemoryCompressionConfig{}).GetDisableAutoFold(), "a zero proto config turns the automatic fold off")
	var absent *loomv1.AgentConfig
	assert.False(t, absent.GetMemory().GetMemoryCompression().GetDisableAutoFold(), "a nil config turns the automatic fold off")

	ag := NewAgent(&mockBackend{}, &capturingLLM{})
	assert.False(t, ag.autoFoldOff(), "an agent built with no config has the automatic fold off")
}

// An agent file sets the switch under memory.memory_compression, in the legacy
// shape and in the k8s shape. A file that does not set it, or sets it to
// false, keeps the fold on. The validator of agent files accepts the key.
func TestAutoFoldSwitch_AnAgentFileSetsIt(t *testing.T) {
	const legacy = `
agent:
  name: switch-agent
  llm:
    provider: anthropic
    model: claude-sonnet-4-5-20250929
  memory:
    type: memory
    memory_compression:
      workload_profile: balanced
%s`
	const k8s = `
apiVersion: loom/v1
kind: Agent
metadata:
  name: switch-agent
spec:
  system_prompt: Answer the question.
  llm:
    provider: anthropic
    model: claude-sonnet-4-5-20250929
  memory:
    type: memory
    memory_compression:
      workload_profile: balanced
%s`
	tests := []struct {
		name string
		line string
		want bool
	}{
		{name: "key absent", line: "", want: false},
		{name: "false", line: "      disable_auto_fold: false\n", want: false},
		{name: "true", line: "      disable_auto_fold: true\n", want: true},
	}
	for _, shape := range []struct {
		name, doc string
		validated bool
	}{{"legacy", legacy, false}, {"k8s", k8s, true}} {
		for _, tt := range tests {
			t.Run(shape.name+"/"+tt.name, func(t *testing.T) {
				doc := fmt.Sprintf(shape.doc, tt.line)
				config, err := LoadConfigFromString(doc)
				require.NoError(t, err, "the agent file did not load")
				require.NotNil(t, config.GetMemory().GetMemoryCompression(), "the memory_compression block was dropped")
				assert.Equal(t, tt.want, config.Memory.MemoryCompression.DisableAutoFold, "disable_auto_fold as loaded")
				assert.Equal(t, loomv1.WorkloadProfile_WORKLOAD_PROFILE_BALANCED, config.Memory.MemoryCompression.WorkloadProfile,
					"the key changed another field of the block")
				assert.Equal(t, tt.want, RegistryAgentConfig(config, nil).DisableAutoFold, "the runtime Config built from the file")

				// The validator reads the k8s shape only.
				if shape.validated {
					res := validation.ValidateYAMLContent(doc, "switch-agent.yaml")
					assert.True(t, res.Valid, "the agent file validator refused the key: %v", res.Errors)
				}
			})
		}
	}
}

// The field keeps its value through the proto wire form, through protojson
// (the gRPC gateway's form) and through a saved agent file. The saved file
// carries the whole block, so the failed-round cap beside the switch keeps its
// value and its presence too: unset stays unset, and 0 stays 0.
func TestAutoFoldSwitch_RoundTrips(t *testing.T) {
	tests := []struct {
		name   string
		want   bool
		rounds *int32
	}{
		{name: "on", want: false},
		{name: "off", want: true},
		{name: "off, failed-round cap 0", want: true, rounds: proto.Int32(0)},
		{name: "on, failed-round cap 3", want: false, rounds: proto.Int32(3)},
	}
	for _, tt := range tests {
		want := tt.want
		t.Run(tt.name, func(t *testing.T) {
			config := createTestAgentConfig("round-trip")
			config.Memory.MemoryCompression = &loomv1.MemoryCompressionConfig{
				WorkloadProfile:          loomv1.WorkloadProfile_WORKLOAD_PROFILE_DATA_INTENSIVE,
				MaxL1Messages:            6,
				MinL1Messages:            3,
				WarningThresholdPercent:  40,
				CriticalThresholdPercent: 70,
				ProtectedRecentTurns:     9,
				BatchSizes:               &loomv1.MemoryCompressionBatchSizes{Normal: 2, Warning: 4, Critical: 6},
				DisableAutoFold:          want,
				MaxFailedFoldRounds:      tt.rounds,
			}

			wire, err := proto.Marshal(config)
			require.NoError(t, err, "proto marshal failed")
			var fromWire loomv1.AgentConfig
			require.NoError(t, proto.Unmarshal(wire, &fromWire), "proto unmarshal failed")
			assert.Equal(t, want, fromWire.GetMemory().GetMemoryCompression().GetDisableAutoFold(), "after the proto wire form")

			js, err := protojson.Marshal(config)
			require.NoError(t, err, "protojson marshal failed")
			var fromJSON loomv1.AgentConfig
			require.NoError(t, protojson.Unmarshal(js, &fromJSON), "protojson unmarshal failed")
			assert.Equal(t, want, fromJSON.GetMemory().GetMemoryCompression().GetDisableAutoFold(), "after protojson")

			// A saved agent file carries the whole block: before, SaveAgentConfig
			// wrote no memory_compression, so a saved "off" loaded as "on".
			path := filepath.Join(t.TempDir(), "round-trip.yaml")
			require.NoError(t, SaveAgentConfig(config, path), "the agent file did not save")
			loaded, err := LoadAgentConfig(path)
			require.NoError(t, err, "the saved agent file did not load")
			got := loaded.GetMemory().GetMemoryCompression()
			require.NotNil(t, got, "the saved agent file has no memory_compression block")
			assert.True(t, proto.Equal(config.Memory.MemoryCompression, got),
				"memory_compression after a save and a load: want %v, got %v", config.Memory.MemoryCompression, got)
			assert.Equal(t, tt.rounds != nil, got.MaxFailedFoldRounds != nil,
				"whether max_failed_fold_rounds is set after a save and a load")
		})
	}

	t.Run("a config with no block saves none", func(t *testing.T) {
		config := createTestAgentConfig("no-block")
		path := filepath.Join(t.TempDir(), "no-block.yaml")
		require.NoError(t, SaveAgentConfig(config, path), "the agent file did not save")
		loaded, err := LoadAgentConfig(path)
		require.NoError(t, err, "the saved agent file did not load")
		assert.Nil(t, loaded.GetMemory().GetMemoryCompression(), "a block appeared that the config did not have")
	})
}

// SaveAgentConfig writes the memory_compression block, and LoadAgentConfig
// refuses a block that does not validate. The two use one check, so they
// agree in both directions: a block the loader accepts is saved and loads
// again, and a block the loader refuses is not saved and no file is written
// or changed.
func TestSaveAgentConfig_ChecksTheBlockAsTheLoaderDoes(t *testing.T) {
	tests := []struct {
		name    string
		mc      *loomv1.MemoryCompressionConfig
		wantErr string // "" = the block is valid
	}{
		{name: "no block", mc: nil},
		{name: "empty block", mc: &loomv1.MemoryCompressionConfig{}},
		{name: "switch off with valid thresholds", mc: &loomv1.MemoryCompressionConfig{DisableAutoFold: true, WarningThresholdPercent: 50, CriticalThresholdPercent: 80}},
		{name: "critical under warning", mc: &loomv1.MemoryCompressionConfig{DisableAutoFold: true, WarningThresholdPercent: 90, CriticalThresholdPercent: 50},
			wantErr: "critical_threshold_percent"},
		{name: "negative protected_recent_turns", mc: &loomv1.MemoryCompressionConfig{ProtectedRecentTurns: -1},
			wantErr: "protected_recent_turns"},
		{name: "negative max_failed_fold_rounds", mc: &loomv1.MemoryCompressionConfig{MaxFailedFoldRounds: proto.Int32(-2)},
			wantErr: "max_failed_fold_rounds"},
		{name: "min_l1_messages over its limit", mc: &loomv1.MemoryCompressionConfig{MinL1Messages: 21},
			wantErr: "min_l1_messages"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			config := createTestAgentConfig("checked")
			config.Memory.MemoryCompression = tt.mc
			loaderErr := ValidateAgentConfig(config)

			// A file that already holds a valid config: a refused save must
			// leave it as it is.
			path := filepath.Join(t.TempDir(), "checked.yaml")
			require.NoError(t, SaveAgentConfig(createTestAgentConfig("checked"), path), "the first save failed")
			before, err := os.ReadFile(path)
			require.NoError(t, err, "the saved file is not readable")

			saveErr := SaveAgentConfig(config, path)
			after, err := os.ReadFile(path)
			require.NoError(t, err, "the file is gone after the save")

			if tt.wantErr == "" {
				require.NoError(t, loaderErr, "the loader refuses a block the test calls valid")
				require.NoError(t, saveErr, "a block the loader accepts was not saved")
				loaded, err := LoadAgentConfig(path)
				require.NoError(t, err, "a file SaveAgentConfig wrote does not load")
				assert.True(t, proto.Equal(tt.mc, loaded.GetMemory().GetMemoryCompression()),
					"memory_compression after a save and a load: want %v, got %v", tt.mc, loaded.GetMemory().GetMemoryCompression())
				return
			}
			require.ErrorContains(t, loaderErr, tt.wantErr, "the loader accepts a block the test calls invalid")
			require.Error(t, saveErr, "a block the loader refuses was saved")
			assert.ErrorContains(t, saveErr, tt.wantErr, "the save error does not name the key")
			assert.ErrorContains(t, saveErr, loaderErr.Error(), "the save error is not the loader's")
			assert.Equal(t, string(before), string(after), "a refused save changed the file")

			// A refused save writes no new file either.
			fresh := filepath.Join(t.TempDir(), "fresh.yaml")
			require.Error(t, SaveAgentConfig(config, fresh), "a block the loader refuses was saved to a new file")
			_, statErr := os.Stat(fresh)
			assert.ErrorIs(t, statErr, os.ErrNotExist, "a refused save left a file behind")
		})
	}
}

// RegistryAgentConfig is the one builder of a registry agent's runtime Config
// (registry, looms serve at cold start and on hot reload). It carries the
// switch from the agent's config, beside the other keys of the block and
// without them.
func TestAutoFoldSwitch_RegistryAgentConfigCarriesIt(t *testing.T) {
	tests := []struct {
		name string
		mc   *loomv1.MemoryCompressionConfig
		mem  bool
		want bool
	}{
		{name: "no memory block", mem: false, want: false},
		{name: "no memory_compression block", mem: true, want: false},
		{name: "block without the switch", mem: true, mc: &loomv1.MemoryCompressionConfig{ProtectedRecentTurns: 8}, want: false},
		{name: "switch set", mem: true, mc: &loomv1.MemoryCompressionConfig{DisableAutoFold: true}, want: true},
		{name: "switch set beside the failed-round cap", mem: true,
			mc: &loomv1.MemoryCompressionConfig{DisableAutoFold: true, MaxFailedFoldRounds: proto.Int32(3)}, want: true},
		{name: "failed-round cap without the switch", mem: true,
			mc: &loomv1.MemoryCompressionConfig{MaxFailedFoldRounds: proto.Int32(0)}, want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			config := &loomv1.AgentConfig{Name: "switch"}
			if tt.mem {
				config.Memory = &loomv1.MemoryConfig{Type: "memory", MemoryCompression: tt.mc}
			}
			assert.Equal(t, tt.want, RegistryAgentConfig(config, nil).DisableAutoFold, "Config.DisableAutoFold")
		})
	}
	assert.False(t, RegistryAgentConfig(nil, nil).DisableAutoFold, "a nil config turns the automatic fold off")
}

// The registry builds its agents with the switch from the agent file, and a
// hot reload of the file moves the switch on the rebuilt agent, both ways.
func TestAutoFoldSwitch_FollowsAHotReload(t *testing.T) {
	registry, tmpDir := createTestRegistry(t)
	ctx := context.Background()
	agentsDir := filepath.Join(tmpDir, "agents")
	require.NoError(t, os.MkdirAll(agentsDir, 0o750), "the agents directory was not made")
	path := filepath.Join(agentsDir, "switched.yaml")
	config := createTestAgentConfig("switched")
	require.NoError(t, SaveAgentConfig(config, path), "the agent file did not save")
	require.NoError(t, registry.LoadAgents(ctx), "the registry did not load the agent file")

	ag, err := registry.CreateAgent(ctx, "switched")
	require.NoError(t, err, "the registry did not build the agent")
	assert.False(t, ag.autoFoldOff(), "an agent file with no switch built an agent with the fold off")

	for _, want := range []bool{true, false} {
		config.Memory.MemoryCompression = &loomv1.MemoryCompressionConfig{DisableAutoFold: want}
		require.NoError(t, SaveAgentConfig(config, path), "the agent file did not save")
		require.NoError(t, registry.ReloadAgent(ctx, "switched"), "the hot reload failed")
		reloaded, err := registry.GetAgent(ctx, "switched")
		require.NoError(t, err, "the reloaded agent is not in the registry")
		assert.Equal(t, want, reloaded.autoFoldOff(), "the switch on the agent rebuilt by the hot reload")
	}
}
