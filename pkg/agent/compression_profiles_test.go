// Copyright © 2026 Teradata Corporation - All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package agent

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
)

func TestProfileDefaults(t *testing.T) {
	tests := []struct {
		name                  string
		profile               loomv1.WorkloadProfile
		expectedMaxL1         int
		expectedMinL1         int
		expectedWarning       int
		expectedCritical      int
		expectedNormalBatch   int
		expectedWarningBatch  int
		expectedCriticalBatch int
	}{
		{
			name:                  "balanced profile",
			profile:               loomv1.WorkloadProfile_WORKLOAD_PROFILE_BALANCED,
			expectedMaxL1:         6400, // 8 messages @ 800 tokens each
			expectedMinL1:         4,
			expectedWarning:       60,
			expectedCritical:      90,
			expectedNormalBatch:   3,
			expectedWarningBatch:  5,
			expectedCriticalBatch: 7,
		},
		{
			name:                  "data_intensive profile",
			profile:               loomv1.WorkloadProfile_WORKLOAD_PROFILE_DATA_INTENSIVE,
			expectedMaxL1:         4000, // 5 messages @ 800 tokens each
			expectedMinL1:         3,
			expectedWarning:       45,
			expectedCritical:      80,
			expectedNormalBatch:   2,
			expectedWarningBatch:  4,
			expectedCriticalBatch: 6,
		},
		{
			name:                  "conversational profile",
			profile:               loomv1.WorkloadProfile_WORKLOAD_PROFILE_CONVERSATIONAL,
			expectedMaxL1:         9600, // 12 messages @ 800 tokens each
			expectedMinL1:         6,
			expectedWarning:       70,
			expectedCritical:      92,
			expectedNormalBatch:   4,
			expectedWarningBatch:  6,
			expectedCriticalBatch: 8,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			profile, exists := ProfileDefaults[tt.profile]
			require.True(t, exists, "Profile should exist in defaults")

			assert.Equal(t, tt.expectedMaxL1, profile.MaxL1Tokens)
			assert.Equal(t, tt.expectedMinL1, profile.MinL1Messages)
			assert.Equal(t, tt.expectedWarning, profile.WarningThresholdPercent)
			assert.Equal(t, tt.expectedCritical, profile.CriticalThresholdPercent)
			assert.Equal(t, tt.expectedNormalBatch, profile.NormalBatchSize)
			assert.Equal(t, tt.expectedWarningBatch, profile.WarningBatchSize)
			assert.Equal(t, tt.expectedCriticalBatch, profile.CriticalBatchSize)

			// Validate that defaults pass validation
			err := profile.Validate()
			assert.NoError(t, err, "Default profile should be valid")
		})
	}
}

func TestResolveCompressionProfile_NilConfig(t *testing.T) {
	profile, err := ResolveCompressionProfile(nil)
	require.NoError(t, err)

	// Should return balanced profile as default
	expected := ProfileDefaults[loomv1.WorkloadProfile_WORKLOAD_PROFILE_BALANCED]
	assert.Equal(t, expected, profile)
}

func TestResolveCompressionProfile_ProfileOnly(t *testing.T) {
	tests := []struct {
		name            string
		workloadProfile loomv1.WorkloadProfile
		expectedName    string
	}{
		{
			name:            "data_intensive",
			workloadProfile: loomv1.WorkloadProfile_WORKLOAD_PROFILE_DATA_INTENSIVE,
			expectedName:    "data_intensive",
		},
		{
			name:            "conversational",
			workloadProfile: loomv1.WorkloadProfile_WORKLOAD_PROFILE_CONVERSATIONAL,
			expectedName:    "conversational",
		},
		{
			name:            "balanced",
			workloadProfile: loomv1.WorkloadProfile_WORKLOAD_PROFILE_BALANCED,
			expectedName:    "balanced",
		},
		{
			name:            "unspecified defaults to balanced",
			workloadProfile: loomv1.WorkloadProfile_WORKLOAD_PROFILE_UNSPECIFIED,
			expectedName:    "balanced",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			config := &loomv1.MemoryCompressionConfig{
				WorkloadProfile: tt.workloadProfile,
			}

			profile, err := ResolveCompressionProfile(config)
			require.NoError(t, err)
			assert.Equal(t, tt.expectedName, profile.Name)
		})
	}
}

func TestResolveCompressionProfile_Overrides(t *testing.T) {
	// Start with data_intensive profile, override maxL1Messages
	config := &loomv1.MemoryCompressionConfig{
		WorkloadProfile: loomv1.WorkloadProfile_WORKLOAD_PROFILE_DATA_INTENSIVE,
		MaxL1Messages:   10, // Override default 5 messages → 8000 tokens
	}

	profile, err := ResolveCompressionProfile(config)
	require.NoError(t, err)

	assert.Equal(t, 8000, profile.MaxL1Tokens, "Should use overridden value: 10 messages × 800")
	assert.Equal(t, 3, profile.MinL1Messages, "Should use profile default")
	assert.Equal(t, 45, profile.WarningThresholdPercent, "Should use profile default")
}

func TestResolveCompressionProfile_FullCustomization(t *testing.T) {
	config := &loomv1.MemoryCompressionConfig{
		WorkloadProfile:          loomv1.WorkloadProfile_WORKLOAD_PROFILE_BALANCED,
		MaxL1Messages:            15, // 15 messages → 12000 tokens
		MinL1Messages:            7,
		WarningThresholdPercent:  55,
		CriticalThresholdPercent: 80,
		BatchSizes: &loomv1.MemoryCompressionBatchSizes{
			Normal:   2,
			Warning:  4,
			Critical: 6,
		},
	}

	profile, err := ResolveCompressionProfile(config)
	require.NoError(t, err)

	assert.Equal(t, 12000, profile.MaxL1Tokens, "Should be 15 messages × 800 tokens")
	assert.Equal(t, 7, profile.MinL1Messages)
	assert.Equal(t, 55, profile.WarningThresholdPercent)
	assert.Equal(t, 80, profile.CriticalThresholdPercent)
	assert.Equal(t, 2, profile.NormalBatchSize)
	assert.Equal(t, 4, profile.WarningBatchSize)
	assert.Equal(t, 6, profile.CriticalBatchSize)
}

func TestCompressionProfile_Validate(t *testing.T) {
	tests := []struct {
		name        string
		profile     CompressionProfile
		expectError bool
		errorMsg    string
	}{
		{
			name: "valid profile",
			profile: CompressionProfile{
				MaxL1Tokens:              6400, // ~8 messages worth
				MinL1Messages:            4,
				WarningThresholdPercent:  60,
				CriticalThresholdPercent: 75,
				NormalBatchSize:          3,
				WarningBatchSize:         5,
				CriticalBatchSize:        7,
			},
			expectError: false,
		},
		{
			name: "max_l1_tokens zero",
			profile: CompressionProfile{
				MaxL1Tokens:              0,
				MinL1Messages:            4,
				WarningThresholdPercent:  60,
				CriticalThresholdPercent: 75,
				NormalBatchSize:          3,
				WarningBatchSize:         5,
				CriticalBatchSize:        7,
			},
			expectError: true,
			errorMsg:    "max_l1_tokens must be positive",
		},
		{
			name: "max_l1_tokens too large",
			profile: CompressionProfile{
				MaxL1Tokens:              250000, // > 200K limit
				MinL1Messages:            4,
				WarningThresholdPercent:  60,
				CriticalThresholdPercent: 75,
				NormalBatchSize:          3,
				WarningBatchSize:         5,
				CriticalBatchSize:        7,
			},
			expectError: true,
			errorMsg:    "max_l1_tokens too large",
		},
		{
			name: "min_l1_messages too large",
			profile: CompressionProfile{
				MaxL1Tokens:              6400,
				MinL1Messages:            25, // > 20 limit
				WarningThresholdPercent:  60,
				CriticalThresholdPercent: 75,
				NormalBatchSize:          3,
				WarningBatchSize:         5,
				CriticalBatchSize:        7,
			},
			expectError: true,
			errorMsg:    "min_l1_messages too large",
		},
		{
			name: "warning_threshold out of range",
			profile: CompressionProfile{
				MaxL1Tokens:              6400,
				MinL1Messages:            4,
				WarningThresholdPercent:  150,
				CriticalThresholdPercent: 75,
				NormalBatchSize:          3,
				WarningBatchSize:         5,
				CriticalBatchSize:        7,
			},
			expectError: true,
			errorMsg:    "warning_threshold_percent must be 0-100",
		},
		{
			name: "critical_threshold <= warning_threshold",
			profile: CompressionProfile{
				MaxL1Tokens:              6400,
				MinL1Messages:            4,
				WarningThresholdPercent:  70,
				CriticalThresholdPercent: 60,
				NormalBatchSize:          3,
				WarningBatchSize:         5,
				CriticalBatchSize:        7,
			},
			expectError: true,
			errorMsg:    "critical_threshold_percent (60) must be greater than warning_threshold_percent (70)",
		},
		{
			name: "warning_batch_size < normal_batch_size",
			profile: CompressionProfile{
				MaxL1Tokens:              6400,
				MinL1Messages:            4,
				WarningThresholdPercent:  60,
				CriticalThresholdPercent: 75,
				NormalBatchSize:          5,
				WarningBatchSize:         3,
				CriticalBatchSize:        7,
			},
			expectError: true,
			errorMsg:    "warning_batch_size (3) should be >= normal_batch_size (5)",
		},
		{
			name: "critical_batch_size too large",
			profile: CompressionProfile{
				MaxL1Tokens:              6400,
				MinL1Messages:            4,
				WarningThresholdPercent:  60,
				CriticalThresholdPercent: 75,
				NormalBatchSize:          3,
				WarningBatchSize:         5,
				CriticalBatchSize:        25,
			},
			expectError: true,
			errorMsg:    "critical_batch_size too large",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.profile.Validate()
			if tt.expectError {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.errorMsg)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestResolveCompressionProfile_InvalidProfileReturnsError(t *testing.T) {
	// Create a config that will result in an invalid profile
	config := &loomv1.MemoryCompressionConfig{
		WorkloadProfile:          loomv1.WorkloadProfile_WORKLOAD_PROFILE_BALANCED,
		MaxL1Messages:            2,  // 2 messages → 1600 tokens (will pass, too small validation is 0)
		MinL1Messages:            25, // Too large (> 20)
		WarningThresholdPercent:  60,
		CriticalThresholdPercent: 75,
	}

	_, err := ResolveCompressionProfile(config)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid compression profile")
}

// TestWorkloadProfilesMoveTheReliefMarks pins the point of a workload profile:
// it selects where relief starts and how deep it sheds. The three profiles were
// briefly identical (60/90), which made the admin-facing selector inert — the
// dropdown turned and nothing changed. This asserts they are distinct and that
// the distinction reaches the marks a session actually uses.
func TestWorkloadProfilesMoveTheReliefMarks(t *testing.T) {
	const window, reserve = 200000, 20000
	usable := window - reserve

	markFor := func(p loomv1.WorkloadProfile) (start, release int) {
		sm := NewSegmentedMemoryWithCompression("ROM", window, reserve, ProfileDefaults[p])
		sm.mu.Lock()
		defer sm.mu.Unlock()
		return sm.startMarkLocked(0), sm.releaseMarkLocked(0)
	}

	dataStart, dataRelease := markFor(loomv1.WorkloadProfile_WORKLOAD_PROFILE_DATA_INTENSIVE)
	balStart, balRelease := markFor(loomv1.WorkloadProfile_WORKLOAD_PROFILE_BALANCED)
	convStart, convRelease := markFor(loomv1.WorkloadProfile_WORKLOAD_PROFILE_CONVERSATIONAL)

	// Bursty workloads start earliest and shed deepest; conversational starts
	// latest and sheds least, keeping recency.
	assert.Less(t, dataStart, balStart, "data_intensive begins relief before balanced")
	assert.Less(t, balStart, convStart, "conversational begins relief after balanced")
	assert.Less(t, dataRelease, balRelease, "data_intensive sheds deeper than balanced")
	assert.Less(t, balRelease, convRelease, "conversational sheds shallower than balanced")

	// Every mark stays below usable — a mark at or above it would sit beyond
	// the provider's refusal line and never fire.
	for _, m := range []int{dataStart, balStart, convStart} {
		assert.Less(t, m, usable, "a start mark must stay under usable context")
	}

	// And the band never inverts.
	assert.Less(t, dataRelease, dataStart)
	assert.Less(t, balRelease, balStart)
	assert.Less(t, convRelease, convStart)
}

// K — the recent turns a fold keeps — is set from an agent file
// (memory.memory_compression.protected_recent_turns), reaches memory through
// the compression profile, defaults to 16 (unchanged), and yields to a value the
// agent's Config sets in code.
func TestProtectedRecentTurnsIsSetFromTheAgentFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a.yaml")
	require.NoError(t, os.WriteFile(path, []byte(`agent:
  name: a
  memory:
    type: memory
    memory_compression:
      workload_profile: balanced
      protected_recent_turns: 6
`), 0o600))
	cfg, err := LoadAgentConfig(path)
	require.NoError(t, err)
	mc := cfg.GetMemory().GetMemoryCompression()
	require.NotNil(t, mc, "the file's memory_compression did not load")
	assert.Equal(t, int32(6), mc.GetProtectedRecentTurns())

	profile, err := ResolveCompressionProfile(mc)
	require.NoError(t, err)
	assert.Equal(t, 6, profile.ProtectedRecentTurns)

	sm := NewSegmentedMemoryWithCompression("ROM", 200000, 20000, profile)
	sm.mu.Lock()
	assert.Equal(t, 6, sm.protectedTurnsLocked(), "the profile's K did not reach memory")
	sm.mu.Unlock()

	sm.SetProtectedRecentTurns(3)
	sm.mu.Lock()
	assert.Equal(t, 3, sm.protectedTurnsLocked(), "the agent's Config does not take precedence")
	sm.mu.Unlock()

	unset := NewSegmentedMemory("ROM", 200000, 20000)
	unset.mu.Lock()
	assert.Equal(t, 16, unset.protectedTurnsLocked(), "the default is main's 16")
	unset.mu.Unlock()
}

// max_failed_fold_rounds loads from an agent file with presence: unset is the
// default (1), 0 means the fold never stops arming, and a negative value is
// refused.
func TestMaxFailedFoldRoundsIsSetFromTheAgentFile(t *testing.T) {
	load := func(t *testing.T, line string) (CompressionProfile, error) {
		t.Helper()
		path := filepath.Join(t.TempDir(), "a.yaml")
		require.NoError(t, os.WriteFile(path, []byte(`agent:
  name: a
  memory:
    type: memory
    memory_compression:
      workload_profile: balanced
`+line), 0o600))
		cfg, err := LoadAgentConfig(path)
		if err != nil {
			// A refused value fails the load itself (E5/E6).
			return CompressionProfile{}, err
		}
		return ResolveCompressionProfile(cfg.GetMemory().GetMemoryCompression())
	}
	for _, tc := range []struct {
		name string
		line string
		want int
	}{
		{"unset is the default", "", 1},
		{"zero never stops", "      max_failed_fold_rounds: 0\n", 0},
		{"three", "      max_failed_fold_rounds: 3\n", 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			profile, err := load(t, tc.line)
			require.NoError(t, err)
			sm := NewSegmentedMemoryWithCompression("ROM", 200000, 20000, profile)
			assert.Equal(t, tc.want, sm.MaxFailedFoldRounds())
		})
	}
	_, err := load(t, "      max_failed_fold_rounds: -1\n")
	require.Error(t, err, "a negative cap was accepted")
	assert.Contains(t, err.Error(), "memory_compression.max_failed_fold_rounds", "the load error names the key")
	assert.Equal(t, 1, NewSegmentedMemory("ROM", 200000, 20000).MaxFailedFoldRounds(), "the default is 1")
}
