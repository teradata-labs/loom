// Copyright 2026 Teradata
// SPDX-License-Identifier: Apache-2.0
package factory

import (
	"github.com/teradata-labs/loom/pkg/llm/chatgpt"
	"testing"
)

func TestChatGPTFactoryKeepsSubscriptionModelSeparate(t *testing.T) {
	f := NewProviderFactory(FactoryConfig{DefaultProvider: "openai", DefaultModel: "api-model", OpenAIAPIKey: "api-key", ChatGPTModel: "subscription-model"})
	raw, err := f.CreateProvider("chatgpt", "")
	if err != nil {
		t.Fatal(err)
	}
	c, ok := raw.(*chatgpt.Client)
	if !ok || c.Model() != "subscription-model" {
		t.Fatalf("wrong provider: %+v", raw)
	}
	raw, err = f.CreateProvider("chatgpt", "override")
	if err != nil || raw.(*chatgpt.Client).Model() != "override" {
		t.Fatal("explicit model ignored")
	}
	f = NewProviderFactory(FactoryConfig{OpenAIAPIKey: "api-key"})
	if _, err = f.CreateProvider("chatgpt", ""); err == nil {
		t.Fatal("inherited API credentials/model")
	}
}

func TestChatGPTFactoryDefaultModel(t *testing.T) {
	f := NewProviderFactory(FactoryConfig{DefaultProvider: "chatgpt", DefaultModel: "account-model"})
	p, err := f.CreateProvider("", "")
	if err != nil || p.(*chatgpt.Client).Model() != "account-model" {
		t.Fatalf("%v %v", p, err)
	}
}
