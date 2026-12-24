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
	"os"
	"path/filepath"
	"testing"

	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/teradata-labs/loom/pkg/agent"
)

// execution_log.unknown_outcome decides what a resume does with a call whose
// outcome is unknown. The default is "stop"; runServe refuses anything else
// at startup with `execution_log.unknown_outcome must be "stop" or "fail"`.
// These tests pin the default the server ships with and the exact predicate
// that refusal applies.
func TestExecutionLogUnknownOutcomeConfig(t *testing.T) {
	t.Run("default is stop", func(t *testing.T) {
		viper.Reset()
		t.Cleanup(viper.Reset)
		cfgPath := filepath.Join(t.TempDir(), "looms.yaml")
		require.NoError(t, os.WriteFile(cfgPath, []byte("server:\n  port: 60051\n"), 0o600))
		cfg, err := LoadConfig(cfgPath)
		require.NoError(t, err)
		assert.Equal(t, "stop", cfg.ExecutionLog.UnknownOutcome,
			"an unset execution_log.unknown_outcome defaults to stop")
	})

	t.Run("fail is accepted", func(t *testing.T) {
		viper.Reset()
		t.Cleanup(viper.Reset)
		cfgPath := filepath.Join(t.TempDir(), "looms.yaml")
		require.NoError(t, os.WriteFile(cfgPath,
			[]byte("server:\n  port: 60051\nexecution_log:\n  unknown_outcome: fail\n"), 0o600))
		cfg, err := LoadConfig(cfgPath)
		require.NoError(t, err)
		assert.Equal(t, "fail", cfg.ExecutionLog.UnknownOutcome)
	})

	t.Run("the startup refusal predicate", func(t *testing.T) {
		for _, tc := range []struct {
			value string
			valid bool
		}{
			{"stop", true},
			{"fail", true},
			{"bogus", false},
			// The zero value is the default policy, not a refusal case.
			{"", true},
		} {
			policy := agent.UnknownOutcomePolicy(tc.value)
			assert.Equal(t, tc.valid, policy.Valid(),
				"unknown_outcome %q: valid=%t", tc.value, tc.valid)
		}
	})
}
