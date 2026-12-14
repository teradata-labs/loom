// Copyright 2026 Teradata
// SPDX-License-Identifier: Apache-2.0
package agent

import (
	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"go.uber.org/zap"
	"testing"
)

func TestChatGPTRegistryAndFallbackPolicy(t *testing.T) {
	if LLMProviderAllowsFallback("chatgpt") {
		t.Fatal("subscription provider must not silently switch billing source")
	}
	r := &Registry{logger: zap.NewNop()}
	p, err := r.createLLMProvider(&loomv1.LLMConfig{Provider: "chatgpt", Model: "account-model"})
	if err != nil || p.Name() != "chatgpt" {
		t.Fatalf("%v %v", p, err)
	}
}
