// Copyright 2026 Teradata
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
package sidebar

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/teradata-labs/loom/internal/session"
)

// TestCurrentModelBlock_NoHardcodedDefault is a regression test for #170:
// before any model source is known, the sidebar used to render the hardcoded
// "Claude Sonnet 4" default as the active model — wrong whenever the selected
// agent was configured with a different model. It must instead show a neutral
// placeholder, and the real model once one is available.
func TestCurrentModelBlock_NoHardcodedDefault(t *testing.T) {
	t.Run("placeholder when no model source is known", func(t *testing.T) {
		s := &sidebarCmp{}
		out := s.currentModelBlock()
		assert.NotContains(t, out, "Claude Sonnet 4",
			"must not display the hardcoded default model as active")
		assert.Contains(t, out, "detecting model",
			"should show a neutral placeholder until the model resolves")
	})

	t.Run("uses the session model from the LLM cost report", func(t *testing.T) {
		s := &sidebarCmp{session: session.Session{Model: "claude-opus-4-5", Provider: "anthropic"}}
		out := s.currentModelBlock()
		assert.Contains(t, out, "anthropic/claude-opus-4-5")
		assert.NotContains(t, out, "detecting model")
	})

	t.Run("uses the selected agent's configured model", func(t *testing.T) {
		s := &sidebarCmp{
			currentAgent: "weaver",
			agents:       []AgentInfo{{ID: "weaver", ModelInfo: "anthropic/claude-opus-4-5"}},
		}
		out := s.currentModelBlock()
		assert.Contains(t, out, "anthropic/claude-opus-4-5")
		assert.NotContains(t, out, "detecting model")
	})
}

// Found in a demo rehearsal: the label was the raw "bedrock/global.anthropic.
// claude-opus-5-5", which wrapped mid-word, and an agent inheriting the server
// default showed "detecting model…" because the page holds the agent's name.
func TestCurrentModelBlock_EffectiveModel(t *testing.T) {
	t.Run("session model uses the catalog name", func(t *testing.T) {
		s := &sidebarCmp{session: session.Session{Model: "global.anthropic.claude-opus-5-5", Provider: "bedrock"}}
		out := s.currentModelBlock()
		assert.Contains(t, out, "Claude Opus 5.5")
		assert.NotContains(t, out, "global.anthropic")
	})

	t.Run("current agent matched by name", func(t *testing.T) {
		s := &sidebarCmp{
			currentAgent: "weaver",
			agents:       []AgentInfo{{ID: "82814143-51d4-4654-8de1-ff41dae676a8", Name: "weaver", ModelInfo: "Claude Opus 5.5 (Bedrock, global)"}},
		}
		out := s.currentModelBlock()
		assert.Contains(t, out, "Claude Opus 5.5")
		assert.NotContains(t, out, "detecting model")
	})

	t.Run("agent model wins over the provider-pool name", func(t *testing.T) {
		s := &sidebarCmp{
			currentAgent:   "td-analyst",
			activeProvider: "default-pool",
			agents:         []AgentInfo{{ID: "x", Name: "td-analyst", ModelInfo: "Claude Opus 5.5 (Bedrock, global)"}},
		}
		out := s.currentModelBlock()
		assert.Contains(t, out, "Claude Opus 5.5")
		assert.NotContains(t, out, "default-pool")
	})

	t.Run("provider-pool name when no agent model is known", func(t *testing.T) {
		s := &sidebarCmp{currentAgent: "td-analyst", activeProvider: "gemini-flash"}
		assert.Contains(t, s.currentModelBlock(), "gemini-flash")
	})
}

func TestFormatCost_AsteriskWhenEstimated(t *testing.T) {
	assert.Equal(t, "$1.25", formatCost(1.25, false))
	assert.Equal(t, "$1.25*", formatCost(1.25, true))
}
