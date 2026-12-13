// Copyright 2026 Teradata
// SPDX-License-Identifier: Apache-2.0

package judges

import (
	"testing"

	"github.com/stretchr/testify/require"
	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/agent"
)

// Run in the default build as well as the optional Hawk build.
func TestAgentJudgeDoesNotFabricateVerdict(t *testing.T) {
	judge, err := NewAgentJudge(&agent.Agent{}, &loomv1.JudgeConfig{Name: "agent"}, nil)
	require.NoError(t, err)
	result, err := judge.Evaluate(t.Context(), &loomv1.EvaluationContext{Prompt: "test", Response: "unjudged"})
	require.ErrorIs(t, err, ErrAgentJudgeUnavailable)
	require.Nil(t, result)
}
