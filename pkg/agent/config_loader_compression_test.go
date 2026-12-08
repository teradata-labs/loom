// Copyright © 2026 Teradata Corporation - All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package agent

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"google.golang.org/protobuf/proto"
)

func TestLoadConfigFromString_MemoryCompression_DataIntensive(t *testing.T) {
	yamlConfig := `
agent:
  name: test-agent
  description: Test agent with data_intensive compression
  llm:
    provider: anthropic
    model: claude-sonnet-4-5-20250929
  memory:
    type: sqlite
    path: /tmp/test.db
    memory_compression:
      workload_profile: data_intensive
`

	config, err := LoadConfigFromString(yamlConfig)
	require.NoError(t, err)

	assert.Equal(t, "test-agent", config.Name)
	assert.NotNil(t, config.Memory)
	assert.NotNil(t, config.Memory.MemoryCompression)
	assert.Equal(t, loomv1.WorkloadProfile_WORKLOAD_PROFILE_DATA_INTENSIVE, config.Memory.MemoryCompression.WorkloadProfile)
}

func TestLoadConfigFromString_MemoryCompression_Conversational(t *testing.T) {
	yamlConfig := `
agent:
  name: test-agent
  llm:
    provider: anthropic
    model: claude-sonnet-4-5-20250929
  memory:
    type: memory
    memory_compression:
      workload_profile: conversational
`

	config, err := LoadConfigFromString(yamlConfig)
	require.NoError(t, err)

	assert.NotNil(t, config.Memory.MemoryCompression)
	assert.Equal(t, loomv1.WorkloadProfile_WORKLOAD_PROFILE_CONVERSATIONAL, config.Memory.MemoryCompression.WorkloadProfile)
}

func TestLoadConfigFromString_MemoryCompression_Balanced(t *testing.T) {
	yamlConfig := `
agent:
  name: test-agent
  llm:
    provider: anthropic
    model: claude-sonnet-4-5-20250929
  memory:
    type: memory
    memory_compression:
      workload_profile: balanced
`

	config, err := LoadConfigFromString(yamlConfig)
	require.NoError(t, err)

	assert.NotNil(t, config.Memory.MemoryCompression)
	assert.Equal(t, loomv1.WorkloadProfile_WORKLOAD_PROFILE_BALANCED, config.Memory.MemoryCompression.WorkloadProfile)
}

func TestLoadConfigFromString_MemoryCompression_CustomValues(t *testing.T) {
	yamlConfig := `
agent:
  name: test-agent
  llm:
    provider: anthropic
    model: claude-sonnet-4-5-20250929
  memory:
    type: memory
    memory_compression:
      workload_profile: balanced
      max_l1_messages: 15
      min_l1_messages: 7
      warning_threshold_percent: 55
      critical_threshold_percent: 80
      batch_sizes:
        normal: 2
        warning: 4
        critical: 6
`

	config, err := LoadConfigFromString(yamlConfig)
	require.NoError(t, err)

	assert.NotNil(t, config.Memory.MemoryCompression)
	assert.Equal(t, loomv1.WorkloadProfile_WORKLOAD_PROFILE_BALANCED, config.Memory.MemoryCompression.WorkloadProfile)
	assert.Equal(t, int32(15), config.Memory.MemoryCompression.MaxL1Messages)
	assert.Equal(t, int32(7), config.Memory.MemoryCompression.MinL1Messages)
	assert.Equal(t, int32(55), config.Memory.MemoryCompression.WarningThresholdPercent)
	assert.Equal(t, int32(80), config.Memory.MemoryCompression.CriticalThresholdPercent)

	assert.NotNil(t, config.Memory.MemoryCompression.BatchSizes)
	assert.Equal(t, int32(2), config.Memory.MemoryCompression.BatchSizes.Normal)
	assert.Equal(t, int32(4), config.Memory.MemoryCompression.BatchSizes.Warning)
	assert.Equal(t, int32(6), config.Memory.MemoryCompression.BatchSizes.Critical)
}

func TestLoadConfigFromString_MemoryCompression_NoProfile(t *testing.T) {
	yamlConfig := `
agent:
  name: test-agent
  llm:
    provider: anthropic
    model: claude-sonnet-4-5-20250929
  memory:
    type: memory
`

	config, err := LoadConfigFromString(yamlConfig)
	require.NoError(t, err)

	// Memory compression config should be nil when not specified
	assert.Nil(t, config.Memory.MemoryCompression)
}

func TestLoadConfigFromString_MemoryCompression_UnknownProfile(t *testing.T) {
	yamlConfig := `
agent:
  name: test-agent
  llm:
    provider: anthropic
    model: claude-sonnet-4-5-20250929
  memory:
    type: memory
    memory_compression:
      workload_profile: unknown_profile
`

	// An unknown profile fails the load; it no longer resolves to balanced
	// without a word.
	_, err := LoadConfigFromString(yamlConfig)
	require.Error(t, err, "an unknown workload_profile must fail the load")
	assert.Contains(t, err.Error(), "memory_compression.workload_profile", "the error names the key")
	assert.Contains(t, err.Error(), "unknown_profile", "the error names the value")
}

func TestParseMemoryCompressionConfig_ProfileEnumMapping(t *testing.T) {
	tests := []struct {
		name            string
		profileString   string
		expectedProfile loomv1.WorkloadProfile
	}{
		{
			name:            "data_intensive",
			profileString:   "data_intensive",
			expectedProfile: loomv1.WorkloadProfile_WORKLOAD_PROFILE_DATA_INTENSIVE,
		},
		{
			name:            "conversational",
			profileString:   "conversational",
			expectedProfile: loomv1.WorkloadProfile_WORKLOAD_PROFILE_CONVERSATIONAL,
		},
		{
			name:            "balanced",
			profileString:   "balanced",
			expectedProfile: loomv1.WorkloadProfile_WORKLOAD_PROFILE_BALANCED,
		},
		{
			name:            "empty defaults to unspecified",
			profileString:   "",
			expectedProfile: loomv1.WorkloadProfile_WORKLOAD_PROFILE_UNSPECIFIED,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			yamlConfig := &MemoryCompressionConfigYAML{
				WorkloadProfile: tt.profileString,
			}

			protoConfig, err := parseMemoryCompressionConfig(yamlConfig)
			require.NoError(t, err)
			require.NotNil(t, protoConfig)
			assert.Equal(t, tt.expectedProfile, protoConfig.WorkloadProfile)
		})
	}
}

// TestLoadConfigFromString_MemoryCompression_BadValueFailsLoad pins E5/E6: one
// bad memory_compression value fails the load with an error that names the key
// and the value. Before the fix, parseMemoryCompressionConfig returned nil and
// the agent ran on the balanced defaults with no log line.
func TestLoadConfigFromString_MemoryCompression_BadValueFailsLoad(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		block    string
		contains []string
	}{
		{
			name:     "max_l1_messages outside int32",
			block:    "max_l1_messages: 9999999999",
			contains: []string{"memory_compression.max_l1_messages", "9999999999"},
		},
		{
			name:     "batch size outside int32",
			block:    "batch_sizes:\n        normal: 9999999999",
			contains: []string{"memory_compression.batch_sizes.normal", "9999999999"},
		},
		{
			name:     "max_failed_fold_rounds outside int32",
			block:    "max_failed_fold_rounds: 9999999999",
			contains: []string{"memory_compression.max_failed_fold_rounds", "9999999999"},
		},
		{
			name:     "negative protected_recent_turns",
			block:    "protected_recent_turns: -2",
			contains: []string{"memory_compression.protected_recent_turns", "-2"},
		},
		{
			name:     "negative max_failed_fold_rounds",
			block:    "max_failed_fold_rounds: -1",
			contains: []string{"memory_compression.max_failed_fold_rounds", "-1"},
		},
		{
			name:     "negative min_l1_messages",
			block:    "min_l1_messages: -5",
			contains: []string{"memory_compression.min_l1_messages", "-5"},
		},
		{
			name:     "wrong type",
			block:    "max_l1_messages: lots",
			contains: []string{"lots", "int"},
		},
		{
			name:     "values that do not resolve to a valid profile",
			block:    "warning_threshold_percent: 80\n      critical_threshold_percent: 60",
			contains: []string{"memory_compression", "critical_threshold_percent (60)"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			yamlConfig := `
agent:
  name: test-agent
  memory:
    type: memory
    memory_compression:
      ` + tt.block + "\n"
			cfg, err := LoadConfigFromString(yamlConfig)
			require.Error(t, err, "a bad memory_compression value must fail the load")
			assert.Nil(t, cfg, "a failed load returns no config")
			for _, want := range tt.contains {
				assert.Contains(t, err.Error(), want, "the load error names the key and value")
			}
		})
	}
}

// TestLoadConfigFromString_MemoryCompression_ValidBlockLoads pins that a valid
// block still loads every value, and that max_failed_fold_rounds keeps its
// presence: unset stays nil, an explicit 0 stays 0 (never stop).
func TestLoadConfigFromString_MemoryCompression_ValidBlockLoads(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		block      string
		wantRounds *int32
	}{
		{name: "rounds unset", block: "max_l1_messages: 40", wantRounds: nil},
		{name: "rounds zero means never stop", block: "max_l1_messages: 40\n      max_failed_fold_rounds: 0", wantRounds: proto.Int32(0)},
		{name: "rounds three", block: "max_l1_messages: 40\n      max_failed_fold_rounds: 3", wantRounds: proto.Int32(3)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			cfg, err := LoadConfigFromString(`
agent:
  name: test-agent
  memory:
    type: memory
    memory_compression:
      workload_profile: data_intensive
      min_l1_messages: 4
      warning_threshold_percent: 50
      critical_threshold_percent: 70
      protected_recent_turns: 3
      batch_sizes:
        normal: 2
        warning: 4
        critical: 6
      ` + tt.block + "\n")
			require.NoError(t, err, "a valid block must load")
			mc := cfg.GetMemory().GetMemoryCompression()
			require.NotNil(t, mc, "a valid block must not be dropped")
			assert.Equal(t, int32(40), mc.GetMaxL1Messages(), "max_l1_messages")
			assert.Equal(t, int32(4), mc.GetMinL1Messages(), "min_l1_messages")
			assert.Equal(t, int32(3), mc.GetProtectedRecentTurns(), "protected_recent_turns")
			assert.Equal(t, int32(6), mc.GetBatchSizes().GetCritical(), "batch_sizes.critical")
			if tt.wantRounds == nil {
				assert.Nil(t, mc.MaxFailedFoldRounds, "unset rounds keeps no presence")
			} else {
				require.NotNil(t, mc.MaxFailedFoldRounds, "set rounds keeps presence")
				assert.Equal(t, *tt.wantRounds, mc.GetMaxFailedFoldRounds(), "max_failed_fold_rounds")
			}
		})
	}
}

// TestValidateAgentConfig_RejectsUnresolvableCompression pins that a config
// that did not come through the YAML loader (a stored config or an RPC) is
// rejected when its memory_compression block does not resolve.
func TestValidateAgentConfig_RejectsUnresolvableCompression(t *testing.T) {
	t.Parallel()
	cfg := &loomv1.AgentConfig{
		Name: "test-agent",
		Memory: &loomv1.MemoryConfig{MemoryCompression: &loomv1.MemoryCompressionConfig{
			WarningThresholdPercent: 90, CriticalThresholdPercent: 50,
		}},
	}
	err := ValidateAgentConfig(cfg)
	require.Error(t, err, "an unresolvable block must fail validation")
	assert.Contains(t, err.Error(), "memory_compression", "the error names the block")

	cfg.Memory.MemoryCompression.CriticalThresholdPercent = 95
	assert.NoError(t, ValidateAgentConfig(cfg), "a resolvable block passes")
}

// TestValidateAgentConfig_RejectsNegativeCompressionValues pins that a proto
// config (an RPC config, a stored config) cannot carry a negative
// memory_compression value that the YAML loader refuses. Before, only
// ResolveCompressionProfile ran, which reads a value that is not above zero
// as "unset": the config passed and the agent ran on the profile default.
// The error names the key, as the loader's does. Zero stays valid in every
// key.
func TestValidateAgentConfig_RejectsNegativeCompressionValues(t *testing.T) {
	t.Parallel()
	neg := int32(-1)
	zero := int32(0)
	tests := []struct {
		name    string
		mc      *loomv1.MemoryCompressionConfig
		wantKey string // empty: the block is valid
	}{
		{"max_l1_messages", &loomv1.MemoryCompressionConfig{MaxL1Messages: -5}, "memory_compression.max_l1_messages"},
		{"min_l1_messages", &loomv1.MemoryCompressionConfig{MinL1Messages: -5}, "memory_compression.min_l1_messages"},
		{"warning_threshold_percent", &loomv1.MemoryCompressionConfig{WarningThresholdPercent: -5}, "memory_compression.warning_threshold_percent"},
		{"critical_threshold_percent", &loomv1.MemoryCompressionConfig{CriticalThresholdPercent: -5}, "memory_compression.critical_threshold_percent"},
		{"protected_recent_turns", &loomv1.MemoryCompressionConfig{ProtectedRecentTurns: -5}, "memory_compression.protected_recent_turns"},
		{"max_failed_fold_rounds", &loomv1.MemoryCompressionConfig{MaxFailedFoldRounds: &neg}, "memory_compression.max_failed_fold_rounds"},
		{"batch_sizes.normal", &loomv1.MemoryCompressionConfig{BatchSizes: &loomv1.MemoryCompressionBatchSizes{Normal: -5}}, "memory_compression.batch_sizes.normal"},
		{"batch_sizes.warning", &loomv1.MemoryCompressionConfig{BatchSizes: &loomv1.MemoryCompressionBatchSizes{Warning: -5}}, "memory_compression.batch_sizes.warning"},
		{"batch_sizes.critical", &loomv1.MemoryCompressionConfig{BatchSizes: &loomv1.MemoryCompressionBatchSizes{Critical: -5}}, "memory_compression.batch_sizes.critical"},
		{"a valid block", &loomv1.MemoryCompressionConfig{
			WorkloadProfile: loomv1.WorkloadProfile_WORKLOAD_PROFILE_DATA_INTENSIVE,
			MaxL1Messages:   12, MinL1Messages: 4, WarningThresholdPercent: 50, CriticalThresholdPercent: 80,
			ProtectedRecentTurns: 8, MaxFailedFoldRounds: &zero,
			BatchSizes: &loomv1.MemoryCompressionBatchSizes{Normal: 2, Warning: 4, Critical: 6},
		}, ""},
		{"every key zero (the profile defaults)", &loomv1.MemoryCompressionConfig{
			MaxFailedFoldRounds: &zero, BatchSizes: &loomv1.MemoryCompressionBatchSizes{},
		}, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			cfg := &loomv1.AgentConfig{Name: "test-agent", Memory: &loomv1.MemoryConfig{MemoryCompression: tt.mc}}
			err := ValidateAgentConfig(cfg)
			if tt.wantKey == "" {
				assert.NoError(t, err, "a block with no negative value must pass")
				return
			}
			require.Error(t, err, "a negative value must fail validation")
			assert.Contains(t, err.Error(), tt.wantKey, "the error must name the key")
			assert.Contains(t, err.Error(), "must not be negative", "the error must say what is wrong")
		})
	}
}

// TestRegistryBuildAgent_RefusesUnresolvableCompression pins that the
// registry fails the build of a stored config whose memory_compression block
// does not resolve, instead of building the agent on the balanced defaults.
func TestRegistryBuildAgent_RefusesUnresolvableCompression(t *testing.T) {
	registry, dir := createTestRegistry(t)

	cfg := createTestAgentConfig("compression-agent")
	// A per-agent SQLite store: the compression branch runs only when the
	// agent has a session store.
	dbPath := filepath.Join(dir, "sessions.db")
	cfg.Memory = &loomv1.MemoryConfig{Type: "sqlite", Path: dbPath, MemoryCompression: &loomv1.MemoryCompressionConfig{
		WarningThresholdPercent: 90, CriticalThresholdPercent: 50,
	}}
	ag, err := registry.buildAgent(context.Background(), cfg)
	require.Error(t, err, "an unresolvable block must fail the build")
	assert.Nil(t, ag, "no agent is built")
	assert.Contains(t, err.Error(), "memory_compression", "the error names the block")

	// The build opened the agent's own SQLite store before it read the
	// block, and it must close it again: an agent that is not built must
	// not leave its database file open. An open store keeps its write-ahead
	// log file; closing the last connection removes it. (On Windows the
	// open file also cannot be deleted, which is how this was found.)
	_, statErr := os.Stat(dbPath)
	require.NoError(t, statErr, "precondition: the refused build created the store's file")
	_, walErr := os.Stat(dbPath + "-wal")
	assert.True(t, os.IsNotExist(walErr), "the store of the agent that was not built is still open: its -wal file exists (stat error: %v)", walErr)

	cfg.Memory.MemoryCompression.CriticalThresholdPercent = 95
	ag, err = registry.buildAgent(context.Background(), cfg)
	require.NoError(t, err, "a resolvable block builds")
	require.NotNil(t, ag, "the agent is built")
	// The built agent owns its store; close it before the test's directory
	// is removed.
	t.Cleanup(func() { assert.NoError(t, ag.memory.store.Close(), "closing the built agent's store") })
	_, walErr = os.Stat(dbPath + "-wal")
	assert.NoError(t, walErr, "control: the store of the built agent is open, so its -wal file exists")
}
