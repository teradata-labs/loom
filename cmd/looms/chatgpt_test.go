// Copyright 2026 Teradata
// SPDX-License-Identifier: Apache-2.0
package main

import (
	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"go.uber.org/zap"
	"testing"
)

func TestChatGPTServerConstructionPaths(t *testing.T) {
	cfg := LLMConfig{Provider: "chatgpt", ChatGPTModel: "subscription-model", ChatGPTProfile: "personal"}
	p, err := createProviderWithRateLimit(cfg, zap.NewNop())
	if err != nil || p.Name() != "chatgpt" || p.Model() != "subscription-model" {
		t.Fatalf("default: %v %v", p, err)
	}
	p, err = createLLMProviderFromProtoConfig(&loomv1.LLMConfig{Provider: "chatgpt", Model: "override"}, &Config{LLM: cfg}, zap.NewNop())
	if err != nil || p.Model() != "override" {
		t.Fatalf("agent override: %v %v", p, err)
	}
	if got := getDefaultModelForProvider(&Config{LLM: cfg}); got != "subscription-model" {
		t.Fatal(got)
	}
	cfg.ChatGPTProfile = "../invalid"
	if _, err = createProviderWithRateLimit(cfg, zap.NewNop()); err == nil {
		t.Fatal("accepted invalid profile")
	}
}

func TestChatGPTAgentConstructionDoesNotFallBack(t *testing.T) {
	if customLLMFallbackAllowed("chatgpt") {
		t.Fatal("allowed subscription fallback")
	}
	cfg := &Config{LLM: LLMConfig{Provider: "openai", OpenAIAPIKey: "api-key"}}
	if _, err := resolveAgentRoleLLM(&loomv1.LLMConfig{Provider: "chatgpt"}, nil, cfg, zap.NewNop()); err == nil {
		t.Fatal("missing ChatGPT model silently selected default provider")
	}
}
