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

// Package catalog is the single source of truth for built-in LLM model
// metadata (context window, max output tokens, pricing, capabilities).
//
// This package exists so consumers outside the factory (e.g. the agent
// package resolving token budgets) can read catalog entries without
// depending on provider client packages.
package catalog

import (
	"context"
	"strings"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
)

// BuildCatalog returns the static catalog of all known models across providers.
// Callers get a fresh map each time; the pointed-to ModelInfo entries are
// freshly allocated and safe to mutate by the caller.
//
// Fields:
//   - ShowInDropdown: false for bedrock, bedrock-mantle and azure-openai (endpoint-configured, not user-selected)
//   - IsReasoning: true for o-series, Magistral, extended/adaptive thinking models
//   - Capabilities: "text", "vision", "tool-use", "thinking", "image-gen"
func BuildCatalog() map[string][]*loomv1.ModelInfo {
	cat := map[string][]*loomv1.ModelInfo{
		// ── Anthropic ──────────────────────────────────────────────────────────────
		// Verified against https://platform.claude.com/docs/en/docs/about-claude/models/overview
		// on 2026-04-22; the Claude 5 family (Fable 5/5.1, Opus 5/5.5, Sonnet 5)
		// added 2026-09-30 from Anthropic's published first-party rates. Deprecated Sonnet 4 / Opus 4 (20250514) intentionally omitted.
		"anthropic": {
			{
				// Most capable widely released model. Thinking is always on.
				Id:                  "claude-fable-5-1",
				Name:                "Claude Fable 5.1",
				Provider:            "anthropic",
				Capabilities:        []string{"text", "vision", "tool-use", "thinking"},
				ContextWindow:       1_000_000,
				MaxOutputTokens:     128_000,
				CostPer_1MInputUsd:  10.0,
				CostPer_1MOutputUsd: 50.0,
				IsReasoning:         true,
				ShowInDropdown:      true,
			},
			{
				// Superseded by Fable 5.1 at the same price; still served.
				Id:                  "claude-fable-5",
				Name:                "Claude Fable 5",
				Provider:            "anthropic",
				Capabilities:        []string{"text", "vision", "tool-use", "thinking"},
				ContextWindow:       1_000_000,
				MaxOutputTokens:     128_000,
				CostPer_1MInputUsd:  10.0,
				CostPer_1MOutputUsd: 50.0,
				IsReasoning:         true,
				ShowInDropdown:      false,
			},
			{
				// Launching. Cheaper than Opus 5; thinking cannot be disabled, effort defaults to medium.
				Id:                  "claude-opus-5-5",
				Name:                "Claude Opus 5.5",
				Provider:            "anthropic",
				Capabilities:        []string{"text", "vision", "tool-use", "thinking"},
				ContextWindow:       1_000_000,
				MaxOutputTokens:     128_000,
				CostPer_1MInputUsd:  4.0,
				CostPer_1MOutputUsd: 20.0,
				IsReasoning:         true,
				ShowInDropdown:      false,
			},
			{
				Id:                  "claude-opus-5",
				Name:                "Claude Opus 5",
				Provider:            "anthropic",
				Capabilities:        []string{"text", "vision", "tool-use", "thinking"},
				ContextWindow:       1_000_000,
				MaxOutputTokens:     128_000,
				CostPer_1MInputUsd:  5.0,
				CostPer_1MOutputUsd: 25.0,
				IsReasoning:         true,
				ShowInDropdown:      true,
			},
			{
				Id:                  "claude-sonnet-5",
				Name:                "Claude Sonnet 5",
				Provider:            "anthropic",
				Capabilities:        []string{"text", "vision", "tool-use", "thinking"},
				ContextWindow:       1_000_000,
				MaxOutputTokens:     128_000,
				CostPer_1MInputUsd:  2.0,
				CostPer_1MOutputUsd: 10.0,
				IsReasoning:         true,
				ShowInDropdown:      true,
			},
			{
				// Uses adaptive thinking (not extended thinking).
				Id:                  "claude-opus-4-7",
				Name:                "Claude Opus 4.7",
				Provider:            "anthropic",
				Capabilities:        []string{"text", "vision", "tool-use", "thinking"},
				ContextWindow:       1_000_000,
				MaxOutputTokens:     128_000,
				CostPer_1MInputUsd:  5.0,
				CostPer_1MOutputUsd: 25.0,
				IsReasoning:         true,
				ShowInDropdown:      true,
			},
			{
				Id:                  "claude-opus-4-6",
				Name:                "Claude Opus 4.6",
				Provider:            "anthropic",
				Capabilities:        []string{"text", "vision", "tool-use", "thinking"},
				ContextWindow:       1_000_000,
				MaxOutputTokens:     128_000,
				CostPer_1MInputUsd:  5.0,
				CostPer_1MOutputUsd: 25.0,
				IsReasoning:         true,
				ShowInDropdown:      true,
			},
			{
				Id:                  "claude-sonnet-4-6",
				Name:                "Claude Sonnet 4.6",
				Provider:            "anthropic",
				Capabilities:        []string{"text", "vision", "tool-use", "thinking"},
				ContextWindow:       1_000_000,
				MaxOutputTokens:     64_000,
				CostPer_1MInputUsd:  3.0,
				CostPer_1MOutputUsd: 15.0,
				IsReasoning:         true,
				ShowInDropdown:      true,
			},
			{
				Id:                  "claude-opus-4-5-20251101",
				Name:                "Claude Opus 4.5",
				Provider:            "anthropic",
				Capabilities:        []string{"text", "vision", "tool-use", "thinking"},
				ContextWindow:       200_000,
				MaxOutputTokens:     64_000,
				CostPer_1MInputUsd:  5.0,
				CostPer_1MOutputUsd: 25.0,
				IsReasoning:         true,
				ShowInDropdown:      true,
			},
			{
				Id:                  "claude-sonnet-4-5-20250929",
				Name:                "Claude Sonnet 4.5",
				Provider:            "anthropic",
				Capabilities:        []string{"text", "vision", "tool-use", "thinking"},
				ContextWindow:       200_000,
				MaxOutputTokens:     64_000,
				CostPer_1MInputUsd:  3.0,
				CostPer_1MOutputUsd: 15.0,
				IsReasoning:         true,
				ShowInDropdown:      true,
			},
			{
				Id:                  "claude-haiku-4-5-20251001",
				Name:                "Claude Haiku 4.5",
				Provider:            "anthropic",
				Capabilities:        []string{"text", "vision", "tool-use", "thinking"},
				ContextWindow:       200_000,
				MaxOutputTokens:     64_000,
				CostPer_1MInputUsd:  1.0,
				CostPer_1MOutputUsd: 5.0,
				IsReasoning:         true,
				ShowInDropdown:      true,
			},
			{
				Id:                  "claude-opus-4-1-20250805",
				Name:                "Claude Opus 4.1",
				Provider:            "anthropic",
				Capabilities:        []string{"text", "vision", "tool-use", "thinking"},
				ContextWindow:       200_000,
				MaxOutputTokens:     32_000,
				CostPer_1MInputUsd:  15.0,
				CostPer_1MOutputUsd: 75.0,
				IsReasoning:         true,
				ShowInDropdown:      true,
			},
		},

		// ── OpenAI ─────────────────────────────────────────────────────────────────
		// Pricing + context cross-checked against OpenRouter's openai/* catalog on
		// 2026-04-22 (platform.openai.com was behind a 403). The GPT-5.x family
		// ladder is current; earlier gpt-5-mini (272k) was dropped in favor of
		// gpt-5.4-mini. gpt-5 itself moved from 272k/$2.50 to 400k/$1.25.
		"openai": {
			{
				// GPT-5.4 Pro — premium reasoning tier.
				Id:                  "gpt-5.4-pro",
				Name:                "GPT-5.4 Pro",
				Provider:            "openai",
				Capabilities:        []string{"text", "vision", "tool-use", "thinking"},
				ContextWindow:       1_048_576,
				MaxOutputTokens:     128_000,
				CostPer_1MInputUsd:  30.0,
				CostPer_1MOutputUsd: 180.0,
				IsReasoning:         true,
				ShowInDropdown:      true,
			},
			{
				Id:                  "gpt-5.4",
				Name:                "GPT-5.4",
				Provider:            "openai",
				Capabilities:        []string{"text", "vision", "tool-use", "thinking"},
				ContextWindow:       1_048_576,
				MaxOutputTokens:     128_000,
				CostPer_1MInputUsd:  2.50,
				CostPer_1MOutputUsd: 15.0,
				IsReasoning:         true,
				ShowInDropdown:      true,
			},
			{
				Id:                  "gpt-5.4-mini",
				Name:                "GPT-5.4 Mini",
				Provider:            "openai",
				Capabilities:        []string{"text", "vision", "tool-use"},
				ContextWindow:       400_000,
				MaxOutputTokens:     128_000,
				CostPer_1MInputUsd:  0.75,
				CostPer_1MOutputUsd: 4.50,
				ShowInDropdown:      true,
			},
			{
				Id:                  "gpt-5.4-nano",
				Name:                "GPT-5.4 Nano",
				Provider:            "openai",
				Capabilities:        []string{"text", "tool-use"},
				ContextWindow:       400_000,
				MaxOutputTokens:     128_000,
				CostPer_1MInputUsd:  0.20,
				CostPer_1MOutputUsd: 1.25,
				ShowInDropdown:      true,
			},
			{
				Id:                  "gpt-5.3-codex",
				Name:                "GPT-5.3 Codex",
				Provider:            "openai",
				Capabilities:        []string{"text", "tool-use", "thinking"},
				ContextWindow:       400_000,
				MaxOutputTokens:     128_000,
				CostPer_1MInputUsd:  1.75,
				CostPer_1MOutputUsd: 14.0,
				IsReasoning:         true,
				ShowInDropdown:      true,
			},
			{
				Id:                  "gpt-5.3-chat",
				Name:                "GPT-5.3 Chat",
				Provider:            "openai",
				Capabilities:        []string{"text", "vision", "tool-use"},
				ContextWindow:       128_000,
				MaxOutputTokens:     32_768,
				CostPer_1MInputUsd:  1.75,
				CostPer_1MOutputUsd: 14.0,
				ShowInDropdown:      true,
			},
			{
				Id:                  "gpt-5.2",
				Name:                "GPT-5.2",
				Provider:            "openai",
				Capabilities:        []string{"text", "vision", "tool-use", "thinking"},
				ContextWindow:       400_000,
				MaxOutputTokens:     128_000,
				CostPer_1MInputUsd:  1.75,
				CostPer_1MOutputUsd: 14.0,
				IsReasoning:         true,
				ShowInDropdown:      true,
			},
			{
				Id:                  "gpt-5.1",
				Name:                "GPT-5.1",
				Provider:            "openai",
				Capabilities:        []string{"text", "vision", "tool-use", "thinking"},
				ContextWindow:       400_000,
				MaxOutputTokens:     128_000,
				CostPer_1MInputUsd:  1.25,
				CostPer_1MOutputUsd: 10.0,
				IsReasoning:         true,
				ShowInDropdown:      true,
			},
			{
				// gpt-5: context + pricing refreshed from the 2026-04 OpenRouter listing.
				Id:                  "gpt-5",
				Name:                "GPT-5",
				Provider:            "openai",
				Capabilities:        []string{"text", "vision", "tool-use", "thinking"},
				ContextWindow:       400_000,
				MaxOutputTokens:     128_000,
				CostPer_1MInputUsd:  1.25,
				CostPer_1MOutputUsd: 10.0,
				IsReasoning:         true,
				ShowInDropdown:      true,
			},
			{
				Id:                  "gpt-4.1",
				Name:                "GPT-4.1",
				Provider:            "openai",
				Capabilities:        []string{"text", "vision", "tool-use"},
				ContextWindow:       1_047_576,
				MaxOutputTokens:     32_768,
				CostPer_1MInputUsd:  2.0,
				CostPer_1MOutputUsd: 8.0,
				ShowInDropdown:      true,
			},
			{
				Id:                  "gpt-4.1-mini",
				Name:                "GPT-4.1 Mini",
				Provider:            "openai",
				Capabilities:        []string{"text", "vision", "tool-use"},
				ContextWindow:       1_047_576,
				MaxOutputTokens:     32_768,
				CostPer_1MInputUsd:  0.40,
				CostPer_1MOutputUsd: 1.60,
				ShowInDropdown:      true,
			},
			{
				Id:                  "gpt-4.1-nano",
				Name:                "GPT-4.1 Nano",
				Provider:            "openai",
				Capabilities:        []string{"text", "vision", "tool-use"},
				ContextWindow:       1_047_576,
				MaxOutputTokens:     32_768,
				CostPer_1MInputUsd:  0.10,
				CostPer_1MOutputUsd: 0.40,
				ShowInDropdown:      true,
			},
			{
				Id:                  "o3-pro",
				Name:                "o3-pro",
				Provider:            "openai",
				Capabilities:        []string{"text", "vision", "tool-use", "thinking"},
				ContextWindow:       200_000,
				MaxOutputTokens:     100_000,
				CostPer_1MInputUsd:  20.0,
				CostPer_1MOutputUsd: 80.0,
				IsReasoning:         true,
				ShowInDropdown:      true,
			},
			{
				// o3 pricing refreshed: $2/$8 per 2026-04 OpenRouter (was $10/$40).
				Id:                  "o3",
				Name:                "o3",
				Provider:            "openai",
				Capabilities:        []string{"text", "vision", "tool-use", "thinking"},
				ContextWindow:       200_000,
				MaxOutputTokens:     100_000,
				CostPer_1MInputUsd:  2.0,
				CostPer_1MOutputUsd: 8.0,
				IsReasoning:         true,
				ShowInDropdown:      true,
			},
			{
				Id:                  "o3-mini",
				Name:                "o3-mini",
				Provider:            "openai",
				Capabilities:        []string{"text", "tool-use", "thinking"},
				ContextWindow:       200_000,
				MaxOutputTokens:     100_000,
				CostPer_1MInputUsd:  1.10,
				CostPer_1MOutputUsd: 4.40,
				IsReasoning:         true,
				ShowInDropdown:      true,
			},
			{
				Id:                  "o4-mini",
				Name:                "o4-mini",
				Provider:            "openai",
				Capabilities:        []string{"text", "vision", "tool-use", "thinking"},
				ContextWindow:       200_000,
				MaxOutputTokens:     100_000,
				CostPer_1MInputUsd:  1.10,
				CostPer_1MOutputUsd: 4.40,
				IsReasoning:         true,
				ShowInDropdown:      true,
			},
		},

		// ── Google Gemini ───────────────────────────────────────────────────────────
		// 2.5 family is GA. Gemini 3.x is preview as of 2026-04 — included because
		// OpenRouter was routing real traffic to the preview endpoints on 2026-04-22.
		"gemini": {
			{
				Id:                  "gemini-3.1-pro-preview",
				Name:                "Gemini 3.1 Pro (Preview)",
				Provider:            "gemini",
				Capabilities:        []string{"text", "vision", "tool-use", "thinking"},
				ContextWindow:       1_048_576,
				MaxOutputTokens:     65_536,
				CostPer_1MInputUsd:  2.0,
				CostPer_1MOutputUsd: 12.0,
				IsReasoning:         true,
				ShowInDropdown:      true,
			},
			{
				Id:                  "gemini-3.1-flash-lite-preview",
				Name:                "Gemini 3.1 Flash-Lite (Preview)",
				Provider:            "gemini",
				Capabilities:        []string{"text", "vision", "tool-use", "thinking"},
				ContextWindow:       1_048_576,
				MaxOutputTokens:     32_768,
				CostPer_1MInputUsd:  0.25,
				CostPer_1MOutputUsd: 1.50,
				IsReasoning:         true,
				ShowInDropdown:      true,
			},
			{
				Id:                  "gemini-3-pro-preview",
				Name:                "Gemini 3 Pro (Preview)",
				Provider:            "gemini",
				Capabilities:        []string{"text", "vision", "tool-use", "thinking"},
				ContextWindow:       1_048_576,
				MaxOutputTokens:     65_536,
				CostPer_1MInputUsd:  2.0,
				CostPer_1MOutputUsd: 12.0,
				IsReasoning:         true,
				ShowInDropdown:      true,
			},
			{
				Id:                  "gemini-3-flash-preview",
				Name:                "Gemini 3 Flash (Preview)",
				Provider:            "gemini",
				Capabilities:        []string{"text", "vision", "tool-use", "thinking"},
				ContextWindow:       1_048_576,
				MaxOutputTokens:     32_768,
				CostPer_1MInputUsd:  0.50,
				CostPer_1MOutputUsd: 3.0,
				IsReasoning:         true,
				ShowInDropdown:      true,
			},
			{
				Id:                  "gemini-2.5-pro",
				Name:                "Gemini 2.5 Pro",
				Provider:            "gemini",
				Capabilities:        []string{"text", "vision", "tool-use", "thinking"},
				ContextWindow:       1_048_576,
				MaxOutputTokens:     65_536,
				CostPer_1MInputUsd:  1.25,
				CostPer_1MOutputUsd: 10.0,
				IsReasoning:         true,
				ShowInDropdown:      true,
			},
			{
				Id:                  "gemini-2.5-flash",
				Name:                "Gemini 2.5 Flash",
				Provider:            "gemini",
				Capabilities:        []string{"text", "vision", "tool-use", "thinking"},
				ContextWindow:       1_048_576,
				MaxOutputTokens:     65_536,
				CostPer_1MInputUsd:  0.30,
				CostPer_1MOutputUsd: 2.50,
				IsReasoning:         true,
				ShowInDropdown:      true,
			},
			{
				Id:                  "gemini-2.5-flash-lite",
				Name:                "Gemini 2.5 Flash-Lite",
				Provider:            "gemini",
				Capabilities:        []string{"text", "vision", "tool-use"},
				ContextWindow:       1_048_576,
				MaxOutputTokens:     32_768,
				CostPer_1MInputUsd:  0.10,
				CostPer_1MOutputUsd: 0.40,
				ShowInDropdown:      true,
			},
		},

		// ── Mistral ────────────────────────────────────────────────────────────────
		// Prices + contexts cross-checked against OpenRouter's mistralai/* listing
		// on 2026-04-22. The dated IDs (e.g. mistral-large-2512) are the canonical
		// snapshots; -latest aliases are kept because most existing configs use
		// them and they track whatever dated snapshot Mistral currently serves.
		"mistral": {
			{
				Id:                  "mistral-large-latest",
				Name:                "Mistral Large (latest)",
				Provider:            "mistral",
				Capabilities:        []string{"text", "vision", "tool-use"},
				ContextWindow:       262_144,
				MaxOutputTokens:     8_192,
				CostPer_1MInputUsd:  0.50,
				CostPer_1MOutputUsd: 1.50,
				ShowInDropdown:      true,
			},
			{
				Id:                  "mistral-large-2512",
				Name:                "Mistral Large 3 (Dec 2025)",
				Provider:            "mistral",
				Capabilities:        []string{"text", "vision", "tool-use"},
				ContextWindow:       262_144,
				MaxOutputTokens:     8_192,
				CostPer_1MInputUsd:  0.50,
				CostPer_1MOutputUsd: 1.50,
				ShowInDropdown:      true,
			},
			{
				Id:                  "mistral-medium-latest",
				Name:                "Mistral Medium (latest)",
				Provider:            "mistral",
				Capabilities:        []string{"text", "vision", "tool-use"},
				ContextWindow:       131_072,
				MaxOutputTokens:     8_192,
				CostPer_1MInputUsd:  0.40,
				CostPer_1MOutputUsd: 2.0,
				ShowInDropdown:      true,
			},
			{
				Id:                  "mistral-medium-3.1",
				Name:                "Mistral Medium 3.1",
				Provider:            "mistral",
				Capabilities:        []string{"text", "vision", "tool-use"},
				ContextWindow:       131_072,
				MaxOutputTokens:     8_192,
				CostPer_1MInputUsd:  0.40,
				CostPer_1MOutputUsd: 2.0,
				ShowInDropdown:      true,
			},
			{
				Id:                  "mistral-small-latest",
				Name:                "Mistral Small (latest)",
				Provider:            "mistral",
				Capabilities:        []string{"text", "vision", "tool-use"},
				ContextWindow:       131_072,
				MaxOutputTokens:     8_192,
				CostPer_1MInputUsd:  0.075,
				CostPer_1MOutputUsd: 0.20,
				ShowInDropdown:      true,
			},
			{
				Id:                  "magistral-medium-latest",
				Name:                "Magistral Medium (latest)",
				Provider:            "mistral",
				Capabilities:        []string{"text", "tool-use", "thinking"},
				ContextWindow:       128_000,
				MaxOutputTokens:     40_960,
				CostPer_1MInputUsd:  2.0,
				CostPer_1MOutputUsd: 8.0,
				IsReasoning:         true,
				ShowInDropdown:      true,
			},
			{
				Id:                  "magistral-small-latest",
				Name:                "Magistral Small (latest)",
				Provider:            "mistral",
				Capabilities:        []string{"text", "tool-use", "thinking"},
				ContextWindow:       128_000,
				MaxOutputTokens:     40_960,
				CostPer_1MInputUsd:  0.50,
				CostPer_1MOutputUsd: 1.50,
				IsReasoning:         true,
				ShowInDropdown:      true,
			},
			{
				Id:                  "ministral-14b-2512",
				Name:                "Ministral 3 14B",
				Provider:            "mistral",
				Capabilities:        []string{"text", "vision", "tool-use"},
				ContextWindow:       262_144,
				MaxOutputTokens:     8_192,
				CostPer_1MInputUsd:  0.20,
				CostPer_1MOutputUsd: 0.20,
				ShowInDropdown:      true,
			},
			{
				Id:                  "ministral-8b-2512",
				Name:                "Ministral 3 8B",
				Provider:            "mistral",
				Capabilities:        []string{"text", "vision", "tool-use"},
				ContextWindow:       262_144,
				MaxOutputTokens:     8_192,
				CostPer_1MInputUsd:  0.15,
				CostPer_1MOutputUsd: 0.15,
				ShowInDropdown:      true,
			},
			{
				Id:                  "ministral-3b-2512",
				Name:                "Ministral 3 3B",
				Provider:            "mistral",
				Capabilities:        []string{"text", "tool-use"},
				ContextWindow:       131_072,
				MaxOutputTokens:     8_192,
				CostPer_1MInputUsd:  0.10,
				CostPer_1MOutputUsd: 0.10,
				ShowInDropdown:      true,
			},
			{
				Id:                  "codestral-latest",
				Name:                "Codestral (latest)",
				Provider:            "mistral",
				Capabilities:        []string{"text", "tool-use"},
				ContextWindow:       256_000,
				MaxOutputTokens:     8_192,
				CostPer_1MInputUsd:  0.30,
				CostPer_1MOutputUsd: 0.90,
				ShowInDropdown:      true,
			},
			{
				Id:                  "devstral-medium-latest",
				Name:                "Devstral Medium",
				Provider:            "mistral",
				Capabilities:        []string{"text", "tool-use"},
				ContextWindow:       131_072,
				MaxOutputTokens:     8_192,
				CostPer_1MInputUsd:  0.40,
				CostPer_1MOutputUsd: 2.0,
				ShowInDropdown:      true,
			},
			{
				Id:                  "devstral-small-latest",
				Name:                "Devstral Small",
				Provider:            "mistral",
				Capabilities:        []string{"text", "tool-use"},
				ContextWindow:       131_072,
				MaxOutputTokens:     8_192,
				CostPer_1MInputUsd:  0.10,
				CostPer_1MOutputUsd: 0.30,
				ShowInDropdown:      true,
			},
		},

		// ── Ollama (self-hosted) ────────────────────────────────────────────────────
		// These are static defaults. DiscoverOllamaModels() replaces this list at
		// runtime with whatever is actually installed on the local Ollama instance.
		// Updated 2026-04-22 — added llama4 (Meta multimodal MoE), gemma4, phi4-mini,
		// qwen3.5 (multimodal reasoning).
		"ollama": {
			{
				Id:                  "llama4",
				Name:                "Llama 4 (Ollama)",
				Provider:            "ollama",
				Capabilities:        []string{"text", "vision", "tool-use"},
				ContextWindow:       128_000,
				MaxOutputTokens:     8_192,
				CostPer_1MInputUsd:  0.0,
				CostPer_1MOutputUsd: 0.0,
				ShowInDropdown:      true,
			},
			{
				Id:                  "llama3.3",
				Name:                "Llama 3.3 (Ollama)",
				Provider:            "ollama",
				Capabilities:        []string{"text", "tool-use"},
				ContextWindow:       128_000,
				MaxOutputTokens:     8_192,
				CostPer_1MInputUsd:  0.0,
				CostPer_1MOutputUsd: 0.0,
				ShowInDropdown:      true,
			},
			{
				Id:                  "llama3.2",
				Name:                "Llama 3.2 (Ollama)",
				Provider:            "ollama",
				Capabilities:        []string{"text", "tool-use"},
				ContextWindow:       128_000,
				MaxOutputTokens:     8_192,
				CostPer_1MInputUsd:  0.0,
				CostPer_1MOutputUsd: 0.0,
				ShowInDropdown:      true,
			},
			{
				Id:                  "llama3.2-vision",
				Name:                "Llama 3.2 Vision (Ollama)",
				Provider:            "ollama",
				Capabilities:        []string{"text", "vision"},
				ContextWindow:       128_000,
				MaxOutputTokens:     8_192,
				CostPer_1MInputUsd:  0.0,
				CostPer_1MOutputUsd: 0.0,
				ShowInDropdown:      true,
			},
			{
				Id:                  "llama3.1",
				Name:                "Llama 3.1 (Ollama)",
				Provider:            "ollama",
				Capabilities:        []string{"text", "tool-use"},
				ContextWindow:       128_000,
				MaxOutputTokens:     8_192,
				CostPer_1MInputUsd:  0.0,
				CostPer_1MOutputUsd: 0.0,
				ShowInDropdown:      true,
			},
			{
				Id:                  "qwen3.5",
				Name:                "Qwen 3.5 (Ollama)",
				Provider:            "ollama",
				Capabilities:        []string{"text", "vision", "tool-use", "thinking"},
				ContextWindow:       128_000,
				MaxOutputTokens:     8_192,
				CostPer_1MInputUsd:  0.0,
				CostPer_1MOutputUsd: 0.0,
				IsReasoning:         true,
				ShowInDropdown:      true,
			},
			{
				Id:                  "qwen3",
				Name:                "Qwen 3 (Ollama)",
				Provider:            "ollama",
				Capabilities:        []string{"text", "tool-use", "thinking"},
				ContextWindow:       128_000,
				MaxOutputTokens:     8_192,
				CostPer_1MInputUsd:  0.0,
				CostPer_1MOutputUsd: 0.0,
				IsReasoning:         true,
				ShowInDropdown:      true,
			},
			{
				Id:                  "qwen2.5",
				Name:                "Qwen 2.5 (Ollama)",
				Provider:            "ollama",
				Capabilities:        []string{"text", "tool-use"},
				ContextWindow:       128_000,
				MaxOutputTokens:     8_192,
				CostPer_1MInputUsd:  0.0,
				CostPer_1MOutputUsd: 0.0,
				ShowInDropdown:      true,
			},
			{
				Id:                  "deepseek-r1",
				Name:                "DeepSeek R1 (Ollama)",
				Provider:            "ollama",
				Capabilities:        []string{"text", "thinking"},
				ContextWindow:       128_000,
				MaxOutputTokens:     8_192,
				CostPer_1MInputUsd:  0.0,
				CostPer_1MOutputUsd: 0.0,
				IsReasoning:         true,
				ShowInDropdown:      true,
			},
			{
				Id:                  "deepseek-v3",
				Name:                "DeepSeek V3 (Ollama)",
				Provider:            "ollama",
				Capabilities:        []string{"text", "tool-use"},
				ContextWindow:       128_000,
				MaxOutputTokens:     8_192,
				CostPer_1MInputUsd:  0.0,
				CostPer_1MOutputUsd: 0.0,
				ShowInDropdown:      true,
			},
			{
				Id:                  "phi4-mini",
				Name:                "Phi 4 Mini (Ollama)",
				Provider:            "ollama",
				Capabilities:        []string{"text", "tool-use"},
				ContextWindow:       128_000,
				MaxOutputTokens:     8_192,
				CostPer_1MInputUsd:  0.0,
				CostPer_1MOutputUsd: 0.0,
				ShowInDropdown:      true,
			},
			{
				Id:                  "phi4",
				Name:                "Phi 4 (Ollama)",
				Provider:            "ollama",
				Capabilities:        []string{"text", "tool-use"},
				ContextWindow:       16_000,
				MaxOutputTokens:     4_096,
				CostPer_1MInputUsd:  0.0,
				CostPer_1MOutputUsd: 0.0,
				ShowInDropdown:      true,
			},
			{
				Id:                  "gemma4",
				Name:                "Gemma 4 (Ollama)",
				Provider:            "ollama",
				Capabilities:        []string{"text", "vision", "thinking"},
				ContextWindow:       256_000,
				MaxOutputTokens:     8_192,
				CostPer_1MInputUsd:  0.0,
				CostPer_1MOutputUsd: 0.0,
				IsReasoning:         true,
				ShowInDropdown:      true,
			},
			{
				Id:                  "gemma3",
				Name:                "Gemma 3 (Ollama)",
				Provider:            "ollama",
				Capabilities:        []string{"text", "vision"},
				ContextWindow:       128_000,
				MaxOutputTokens:     8_192,
				CostPer_1MInputUsd:  0.0,
				CostPer_1MOutputUsd: 0.0,
				ShowInDropdown:      true,
			},
		},

		// ── AWS Bedrock ─────────────────────────────────────────────────────────────
		// ShowInDropdown=false — Bedrock is endpoint-configured
		// via deployment settings, not selected from a user-facing model picker.
		// Both us.* (regional) and global.* (dynamic routing) forms are listed where
		// applicable: lookup is an exact match on the full id, nothing strips the prefix.
		"bedrock": {
			// Non-Anthropic families served through Converse. Rates are the
			// us-west-2 on-demand rates of the AWS Price List,
			// https://pricing.us-east-1.amazonaws.com/offers/v1.0/aws/AmazonBedrock/current/us-west-2/index.json;
			// these entries carry no cache multipliers of their own; cache tokens
			// Converse reports for them, if any, price at the Anthropic multipliers
			// in calculateCost.
			{
				Id:                  "zai.glm-5",
				Name:                "GLM-5 (Bedrock)",
				Provider:            "bedrock",
				Capabilities:        []string{"text", "tool-use"},
				ContextWindow:       200_000,
				MaxOutputTokens:     96_000,
				CostPer_1MInputUsd:  1.0,
				CostPer_1MOutputUsd: 3.2,
				ShowInDropdown:      false,
			},
			{
				Id:                  "zai.glm-4.7",
				Name:                "GLM-4.7 (Bedrock)",
				Provider:            "bedrock",
				Capabilities:        []string{"text", "tool-use"},
				ContextWindow:       200_000,
				MaxOutputTokens:     96_000,
				CostPer_1MInputUsd:  0.6,
				CostPer_1MOutputUsd: 2.2,
				ShowInDropdown:      false,
			},
			{
				Id:                  "zai.glm-4.7-flash",
				Name:                "GLM-4.7 Flash (Bedrock)",
				Provider:            "bedrock",
				Capabilities:        []string{"text", "tool-use"},
				ContextWindow:       200_000,
				MaxOutputTokens:     96_000,
				CostPer_1MInputUsd:  0.07,
				CostPer_1MOutputUsd: 0.4,
				ShowInDropdown:      false,
			},
			{
				Id:                  "deepseek.v3.2",
				Name:                "DeepSeek V3.2 (Bedrock)",
				Provider:            "bedrock",
				Capabilities:        []string{"text", "tool-use"},
				ContextWindow:       128_000,
				MaxOutputTokens:     32_000,
				CostPer_1MInputUsd:  0.62,
				CostPer_1MOutputUsd: 1.85,
				ShowInDropdown:      false,
			},
			{
				Id:                  "deepseek.v3-v1:0",
				Name:                "DeepSeek V3.1 (Bedrock)",
				Provider:            "bedrock",
				Capabilities:        []string{"text", "tool-use"},
				ContextWindow:       128_000,
				MaxOutputTokens:     32_000,
				CostPer_1MInputUsd:  0.58,
				CostPer_1MOutputUsd: 1.68,
				ShowInDropdown:      false,
			},
			{
				Id:                  "us.deepseek.r1-v1:0",
				Name:                "DeepSeek R1 (Bedrock)",
				Provider:            "bedrock",
				Capabilities:        []string{"text", "thinking"},
				ContextWindow:       128_000,
				MaxOutputTokens:     32_000,
				CostPer_1MInputUsd:  1.35,
				CostPer_1MOutputUsd: 5.4,
				IsReasoning:         true,
				ShowInDropdown:      false,
			},
			// Claude 5 inference-profile ids are un-suffixed (no "-v1:0"), so
			// they need their own rows: the "-v1:0" rows below never match them.
			// Rates are Anthropic's first-party card; ClaudeFamilyPricing prices
			// any Claude 5 profile id not listed here (e.g. 5.5 / 5.1) the same.
			{
				Id:                  "us.anthropic.claude-fable-5",
				Name:                "Claude Fable 5 (Bedrock)",
				Provider:            "bedrock",
				Capabilities:        []string{"text", "vision", "tool-use", "thinking"},
				ContextWindow:       1_000_000,
				MaxOutputTokens:     128_000,
				CostPer_1MInputUsd:  10.0,
				CostPer_1MOutputUsd: 50.0,
				IsReasoning:         true,
				ShowInDropdown:      false,
			},
			{
				Id:                  "global.anthropic.claude-fable-5",
				Name:                "Claude Fable 5 (Bedrock, global)",
				Provider:            "bedrock",
				Capabilities:        []string{"text", "vision", "tool-use", "thinking"},
				ContextWindow:       1_000_000,
				MaxOutputTokens:     128_000,
				CostPer_1MInputUsd:  10.0,
				CostPer_1MOutputUsd: 50.0,
				IsReasoning:         true,
				ShowInDropdown:      false,
			},
			{
				Id:                  "us.anthropic.claude-opus-5",
				Name:                "Claude Opus 5 (Bedrock)",
				Provider:            "bedrock",
				Capabilities:        []string{"text", "vision", "tool-use", "thinking"},
				ContextWindow:       1_000_000,
				MaxOutputTokens:     128_000,
				CostPer_1MInputUsd:  5.0,
				CostPer_1MOutputUsd: 25.0,
				IsReasoning:         true,
				ShowInDropdown:      false,
			},
			{
				Id:                  "global.anthropic.claude-opus-5",
				Name:                "Claude Opus 5 (Bedrock, global)",
				Provider:            "bedrock",
				Capabilities:        []string{"text", "vision", "tool-use", "thinking"},
				ContextWindow:       1_000_000,
				MaxOutputTokens:     128_000,
				CostPer_1MInputUsd:  5.0,
				CostPer_1MOutputUsd: 25.0,
				IsReasoning:         true,
				ShowInDropdown:      false,
			},
			{
				Id:                  "us.anthropic.claude-sonnet-5",
				Name:                "Claude Sonnet 5 (Bedrock)",
				Provider:            "bedrock",
				Capabilities:        []string{"text", "vision", "tool-use", "thinking"},
				ContextWindow:       1_000_000,
				MaxOutputTokens:     128_000,
				CostPer_1MInputUsd:  2.0,
				CostPer_1MOutputUsd: 10.0,
				IsReasoning:         true,
				ShowInDropdown:      false,
			},
			{
				Id:                  "global.anthropic.claude-sonnet-5",
				Name:                "Claude Sonnet 5 (Bedrock, global)",
				Provider:            "bedrock",
				Capabilities:        []string{"text", "vision", "tool-use", "thinking"},
				ContextWindow:       1_000_000,
				MaxOutputTokens:     128_000,
				CostPer_1MInputUsd:  2.0,
				CostPer_1MOutputUsd: 10.0,
				IsReasoning:         true,
				ShowInDropdown:      false,
			},
			{
				Id:                  "us.anthropic.claude-opus-4-7-v1:0",
				Name:                "Claude Opus 4.7 (Bedrock)",
				Provider:            "bedrock",
				Capabilities:        []string{"text", "vision", "tool-use", "thinking"},
				ContextWindow:       1_000_000,
				MaxOutputTokens:     128_000,
				CostPer_1MInputUsd:  5.0,
				CostPer_1MOutputUsd: 25.0,
				IsReasoning:         true,
				ShowInDropdown:      false,
			},
			{
				Id:                  "global.anthropic.claude-opus-4-7-v1:0",
				Name:                "Claude Opus 4.7 (Bedrock, global)",
				Provider:            "bedrock",
				Capabilities:        []string{"text", "vision", "tool-use", "thinking"},
				ContextWindow:       1_000_000,
				MaxOutputTokens:     128_000,
				CostPer_1MInputUsd:  5.0,
				CostPer_1MOutputUsd: 25.0,
				IsReasoning:         true,
				ShowInDropdown:      false,
			},
			{
				Id:                  "us.anthropic.claude-opus-4-6-v1",
				Name:                "Claude Opus 4.6 (Bedrock)",
				Provider:            "bedrock",
				Capabilities:        []string{"text", "vision", "tool-use", "thinking"},
				ContextWindow:       1_000_000,
				MaxOutputTokens:     128_000,
				CostPer_1MInputUsd:  5.0,
				CostPer_1MOutputUsd: 25.0,
				IsReasoning:         true,
				ShowInDropdown:      false,
			},
			{
				Id:                  "us.anthropic.claude-sonnet-4-6-v1:0",
				Name:                "Claude Sonnet 4.6 (Bedrock)",
				Provider:            "bedrock",
				Capabilities:        []string{"text", "vision", "tool-use", "thinking"},
				ContextWindow:       1_000_000,
				MaxOutputTokens:     64_000,
				CostPer_1MInputUsd:  3.0,
				CostPer_1MOutputUsd: 15.0,
				IsReasoning:         true,
				ShowInDropdown:      false,
			},
			{
				Id:                  "us.anthropic.claude-opus-4-5-20251101-v1:0",
				Name:                "Claude Opus 4.5 (Bedrock)",
				Provider:            "bedrock",
				Capabilities:        []string{"text", "vision", "tool-use", "thinking"},
				ContextWindow:       200_000,
				MaxOutputTokens:     64_000,
				CostPer_1MInputUsd:  5.0,
				CostPer_1MOutputUsd: 25.0,
				IsReasoning:         true,
				ShowInDropdown:      false,
			},
			{
				Id:                  "us.anthropic.claude-sonnet-4-5-20250929-v1:0",
				Name:                "Claude Sonnet 4.5 (Bedrock)",
				Provider:            "bedrock",
				Capabilities:        []string{"text", "vision", "tool-use", "thinking"},
				ContextWindow:       200_000,
				MaxOutputTokens:     64_000,
				CostPer_1MInputUsd:  3.0,
				CostPer_1MOutputUsd: 15.0,
				IsReasoning:         true,
				ShowInDropdown:      false,
			},
			{
				Id:                  "us.anthropic.claude-haiku-4-5-20251001-v1:0",
				Name:                "Claude Haiku 4.5 (Bedrock)",
				Provider:            "bedrock",
				Capabilities:        []string{"text", "vision", "tool-use", "thinking"},
				ContextWindow:       200_000,
				MaxOutputTokens:     64_000,
				CostPer_1MInputUsd:  1.0,
				CostPer_1MOutputUsd: 5.0,
				IsReasoning:         true,
				ShowInDropdown:      false,
			},
			{
				Id:                  "us.anthropic.claude-opus-4-1-20250805-v1:0",
				Name:                "Claude Opus 4.1 (Bedrock)",
				Provider:            "bedrock",
				Capabilities:        []string{"text", "vision", "tool-use", "thinking"},
				ContextWindow:       200_000,
				MaxOutputTokens:     32_000,
				CostPer_1MInputUsd:  15.0,
				CostPer_1MOutputUsd: 75.0,
				IsReasoning:         true,
				ShowInDropdown:      false,
			},
		},

		// ── Azure OpenAI ───────────────────────────────────────────────────────────
		// ShowInDropdown=false — Azure deployments are endpoint-configured, not
		// selected from a user-facing model picker. Mirrors the OpenAI entries above
		// for the model IDs typically deployed on Azure (same specs + pricing).
		"azure-openai": {
			{
				Id:                  "gpt-5.4",
				Name:                "GPT-5.4 (Azure)",
				Provider:            "azure-openai",
				Capabilities:        []string{"text", "vision", "tool-use", "thinking"},
				ContextWindow:       1_048_576,
				MaxOutputTokens:     128_000,
				CostPer_1MInputUsd:  2.50,
				CostPer_1MOutputUsd: 15.0,
				IsReasoning:         true,
				ShowInDropdown:      false,
			},
			{
				Id:                  "gpt-5.4-mini",
				Name:                "GPT-5.4 Mini (Azure)",
				Provider:            "azure-openai",
				Capabilities:        []string{"text", "vision", "tool-use"},
				ContextWindow:       400_000,
				MaxOutputTokens:     128_000,
				CostPer_1MInputUsd:  0.75,
				CostPer_1MOutputUsd: 4.50,
				ShowInDropdown:      false,
			},
			{
				Id:                  "gpt-5.3-chat",
				Name:                "GPT-5.3 Chat (Azure)",
				Provider:            "azure-openai",
				Capabilities:        []string{"text", "vision", "tool-use"},
				ContextWindow:       128_000,
				MaxOutputTokens:     32_768,
				CostPer_1MInputUsd:  1.75,
				CostPer_1MOutputUsd: 14.0,
				ShowInDropdown:      false,
			},
			{
				Id:                  "gpt-5",
				Name:                "GPT-5 (Azure)",
				Provider:            "azure-openai",
				Capabilities:        []string{"text", "vision", "tool-use", "thinking"},
				ContextWindow:       400_000,
				MaxOutputTokens:     128_000,
				CostPer_1MInputUsd:  1.25,
				CostPer_1MOutputUsd: 10.0,
				IsReasoning:         true,
				ShowInDropdown:      false,
			},
			{
				Id:                  "gpt-4.1",
				Name:                "GPT-4.1 (Azure)",
				Provider:            "azure-openai",
				Capabilities:        []string{"text", "vision", "tool-use"},
				ContextWindow:       1_047_576,
				MaxOutputTokens:     32_768,
				CostPer_1MInputUsd:  2.0,
				CostPer_1MOutputUsd: 8.0,
				ShowInDropdown:      false,
			},
			{
				Id:                  "gpt-4.1-mini",
				Name:                "GPT-4.1 Mini (Azure)",
				Provider:            "azure-openai",
				Capabilities:        []string{"text", "vision", "tool-use"},
				ContextWindow:       1_047_576,
				MaxOutputTokens:     32_768,
				CostPer_1MInputUsd:  0.40,
				CostPer_1MOutputUsd: 1.60,
				ShowInDropdown:      false,
			},
			{
				Id:                  "o3",
				Name:                "o3 (Azure)",
				Provider:            "azure-openai",
				Capabilities:        []string{"text", "vision", "tool-use", "thinking"},
				ContextWindow:       200_000,
				MaxOutputTokens:     100_000,
				CostPer_1MInputUsd:  2.0,
				CostPer_1MOutputUsd: 8.0,
				IsReasoning:         true,
				ShowInDropdown:      false,
			},
			{
				Id:                  "o4-mini",
				Name:                "o4-mini (Azure)",
				Provider:            "azure-openai",
				Capabilities:        []string{"text", "vision", "tool-use", "thinking"},
				ContextWindow:       200_000,
				MaxOutputTokens:     100_000,
				CostPer_1MInputUsd:  1.10,
				CostPer_1MOutputUsd: 4.40,
				IsReasoning:         true,
				ShowInDropdown:      false,
			},
		},

		// ── AWS Bedrock Mantle ──────────────────────────────────────────────────────
		// Ids are bedrock-mantle ids: bare, with no us./global. inference-profile
		// prefix (Mantle has no cross-region profiles and answers 404 to those).
		// Every row is a model AWS documents on the bedrock-mantle endpoint
		// (bedrock/latest/userguide/models-endpoint-availability.html). All but
		// Claude 5.5 / Fable 5.1 / Mythos 5 / Haiku 5.5 and Grok 4.6 were also
		// listed live by GET /v1/models in us-east-1 on 2026-11-04.
		//
		// Rates (verified 2026-11-05):
		//   - Claude: Anthropic's first-party card × 1.10. AWS bills the same
		//     per-token rate on both endpoints (endpoints.html, "Pricing"), and a
		//     bare Mantle id is a regional, single-Region endpoint, which for
		//     Claude 4.5 and later carries a 10 percent premium over the global
		//     endpoint (platform.claude.com/docs/en/build-with-claude/
		//     claude-in-amazon-bedrock, "Regions"). The anthropic client that
		//     prices these rows applies no BedrockEndpointMultiplier, so the
		//     premium is counted once. Haiku 5.5 is the card × 1.10 for prompts
		//     up to 100K tokens; above that RequestPricing returns the
		//     long-context card scaled by the same premium, $0.55/$2.75
		//     (scaleLongContextCard).
		//   - Everything else: the AWS Price List API for AmazonBedrock, offer
		//     version 20261102165015, "<id>-mantle-…-tokens-standard" SKUs
		//     (us-west-2 and us-east-1 are identical). Standard tier only: flex,
		//     priority and batch are not modelled. Grok 4.6 also has a cheaper
		//     "-global" SKU that a bare Mantle id does not reach.
		//
		// ContextWindow / MaxOutputTokens are the AWS model cards
		// (model-card-<vendor>-<model>.html), stated in K and written as K×1000.
		// Where a card states no output cap (Gemma 4, Voxtral, Grok) the row
		// carries a cap AWS states for a sibling model and says so inline.
		// "thinking"/IsReasoning follow the card's Reasoning line. GPT-5.x/6.x are
		// on Mantle but have no price-list SKU yet, so they are not listed and the
		// openai client prices them by its fallback. ShowInDropdown=false —
		// endpoint-configured like bedrock. See pkg/llm/bedrockmantle.
		"bedrock-mantle": {
			{
				Id:                  "anthropic.claude-fable-5-1",
				Name:                "Claude Fable 5.1 (Bedrock Mantle)",
				Provider:            "bedrock-mantle",
				Capabilities:        []string{"text", "vision", "tool-use", "thinking"},
				ContextWindow:       1_000_000,
				MaxOutputTokens:     128_000,
				CostPer_1MInputUsd:  11.0,
				CostPer_1MOutputUsd: 55.0,
				IsReasoning:         true,
				ShowInDropdown:      false,
			},
			{
				Id:                  "anthropic.claude-fable-5",
				Name:                "Claude Fable 5 (Bedrock Mantle)",
				Provider:            "bedrock-mantle",
				Capabilities:        []string{"text", "vision", "tool-use", "thinking"},
				ContextWindow:       1_000_000,
				MaxOutputTokens:     128_000,
				CostPer_1MInputUsd:  11.0,
				CostPer_1MOutputUsd: 55.0,
				IsReasoning:         true,
				ShowInDropdown:      false,
			},
			{
				// Mantle-only per AWS; limited availability (verification required).
				Id:                  "anthropic.claude-mythos-5",
				Name:                "Claude Mythos 5 (Bedrock Mantle)",
				Provider:            "bedrock-mantle",
				Capabilities:        []string{"text", "vision", "tool-use", "thinking"},
				ContextWindow:       1_000_000,
				MaxOutputTokens:     128_000,
				CostPer_1MInputUsd:  11.0,
				CostPer_1MOutputUsd: 55.0,
				IsReasoning:         true,
				ShowInDropdown:      false,
			},
			{
				Id:                  "anthropic.claude-opus-5-5",
				Name:                "Claude Opus 5.5 (Bedrock Mantle)",
				Provider:            "bedrock-mantle",
				Capabilities:        []string{"text", "vision", "tool-use", "thinking"},
				ContextWindow:       1_000_000,
				MaxOutputTokens:     128_000,
				CostPer_1MInputUsd:  4.40,
				CostPer_1MOutputUsd: 22.0,
				IsReasoning:         true,
				ShowInDropdown:      false,
			},
			{
				Id:                  "anthropic.claude-opus-5",
				Name:                "Claude Opus 5 (Bedrock Mantle)",
				Provider:            "bedrock-mantle",
				Capabilities:        []string{"text", "vision", "tool-use", "thinking"},
				ContextWindow:       1_000_000,
				MaxOutputTokens:     128_000,
				CostPer_1MInputUsd:  5.50,
				CostPer_1MOutputUsd: 27.50,
				IsReasoning:         true,
				ShowInDropdown:      false,
			},
			{
				Id:                  "anthropic.claude-opus-4-8",
				Name:                "Claude Opus 4.8 (Bedrock Mantle)",
				Provider:            "bedrock-mantle",
				Capabilities:        []string{"text", "vision", "tool-use", "thinking"},
				ContextWindow:       1_000_000,
				MaxOutputTokens:     128_000,
				CostPer_1MInputUsd:  5.50,
				CostPer_1MOutputUsd: 27.50,
				IsReasoning:         true,
				ShowInDropdown:      false,
			},
			{
				Id:                  "anthropic.claude-opus-4-7",
				Name:                "Claude Opus 4.7 (Bedrock Mantle)",
				Provider:            "bedrock-mantle",
				Capabilities:        []string{"text", "vision", "tool-use", "thinking"},
				ContextWindow:       1_000_000,
				MaxOutputTokens:     128_000,
				CostPer_1MInputUsd:  5.50,
				CostPer_1MOutputUsd: 27.50,
				IsReasoning:         true,
				ShowInDropdown:      false,
			},
			{
				Id:                  "anthropic.claude-sonnet-5-5",
				Name:                "Claude Sonnet 5.5 (Bedrock Mantle)",
				Provider:            "bedrock-mantle",
				Capabilities:        []string{"text", "vision", "tool-use", "thinking"},
				ContextWindow:       1_000_000,
				MaxOutputTokens:     128_000,
				CostPer_1MInputUsd:  2.20,
				CostPer_1MOutputUsd: 11.0,
				IsReasoning:         true,
				ShowInDropdown:      false,
			},
			{
				Id:                  "anthropic.claude-sonnet-5",
				Name:                "Claude Sonnet 5 (Bedrock Mantle)",
				Provider:            "bedrock-mantle",
				Capabilities:        []string{"text", "vision", "tool-use", "thinking"},
				ContextWindow:       1_000_000,
				MaxOutputTokens:     128_000,
				CostPer_1MInputUsd:  2.20,
				CostPer_1MOutputUsd: 11.0,
				IsReasoning:         true,
				ShowInDropdown:      false,
			},
			{
				// Card for prompts up to 100K tokens; $0.55/$2.75 above that.
				Id:                  "anthropic.claude-haiku-5-5",
				Name:                "Claude Haiku 5.5 (Bedrock Mantle)",
				Provider:            "bedrock-mantle",
				Capabilities:        []string{"text", "vision", "tool-use", "thinking"},
				ContextWindow:       1_000_000,
				MaxOutputTokens:     128_000,
				CostPer_1MInputUsd:  0.11,
				CostPer_1MOutputUsd: 0.55,
				IsReasoning:         true,
				ShowInDropdown:      false,
			},
			{
				Id:                  "anthropic.claude-haiku-4-5",
				Name:                "Claude Haiku 4.5 (Bedrock Mantle)",
				Provider:            "bedrock-mantle",
				Capabilities:        []string{"text", "vision", "tool-use", "thinking"},
				ContextWindow:       200_000,
				MaxOutputTokens:     64_000,
				CostPer_1MInputUsd:  1.10,
				CostPer_1MOutputUsd: 5.50,
				IsReasoning:         true,
				ShowInDropdown:      false,
			},
			{
				// Legacy on AWS: EOL 2027-03-30.
				Id:                  "deepseek.v3.1",
				Name:                "DeepSeek-V3.1 (Bedrock Mantle)",
				Provider:            "bedrock-mantle",
				Capabilities:        []string{"text", "tool-use"},
				ContextWindow:       128_000,
				MaxOutputTokens:     8_000,
				CostPer_1MInputUsd:  0.58,
				CostPer_1MOutputUsd: 1.68,
				ShowInDropdown:      false,
			},
			{
				Id:                  "deepseek.v3.2",
				Name:                "DeepSeek V3.2 (Bedrock Mantle)",
				Provider:            "bedrock-mantle",
				Capabilities:        []string{"text", "tool-use"},
				ContextWindow:       164_000,
				MaxOutputTokens:     8_000,
				CostPer_1MInputUsd:  0.62,
				CostPer_1MOutputUsd: 1.85,
				ShowInDropdown:      false,
			},
			{
				// Legacy on AWS: EOL 2027-03-30.
				Id:                  "google.gemma-3-4b-it",
				Name:                "Gemma 3 4B IT (Bedrock Mantle)",
				Provider:            "bedrock-mantle",
				Capabilities:        []string{"text", "vision", "tool-use"},
				ContextWindow:       128_000,
				MaxOutputTokens:     8_000,
				CostPer_1MInputUsd:  0.04,
				CostPer_1MOutputUsd: 0.08,
				ShowInDropdown:      false,
			},
			{
				// Legacy on AWS: EOL 2027-03-30.
				Id:                  "google.gemma-3-12b-it",
				Name:                "Gemma 3 12B IT (Bedrock Mantle)",
				Provider:            "bedrock-mantle",
				Capabilities:        []string{"text", "vision", "tool-use"},
				ContextWindow:       128_000,
				MaxOutputTokens:     8_000,
				CostPer_1MInputUsd:  0.09,
				CostPer_1MOutputUsd: 0.29,
				ShowInDropdown:      false,
			},
			{
				// Legacy on AWS: EOL 2027-03-30.
				Id:                  "google.gemma-3-27b-it",
				Name:                "Gemma 3 27B (Bedrock Mantle)",
				Provider:            "bedrock-mantle",
				Capabilities:        []string{"text", "vision", "tool-use"},
				ContextWindow:       128_000,
				MaxOutputTokens:     8_000,
				CostPer_1MInputUsd:  0.23,
				CostPer_1MOutputUsd: 0.38,
				ShowInDropdown:      false,
			},
			{
				// Mantle-only, served on /openai/v1. No output cap on the card; 8K is the cap AWS states for every Gemma 3 size.
				Id:                  "google.gemma-4-e2b",
				Name:                "Gemma 4 E2B (Bedrock Mantle)",
				Provider:            "bedrock-mantle",
				Capabilities:        []string{"text", "vision", "tool-use", "thinking"},
				ContextWindow:       128_000,
				MaxOutputTokens:     8_000,
				CostPer_1MInputUsd:  0.04,
				CostPer_1MOutputUsd: 0.08,
				IsReasoning:         true,
				ShowInDropdown:      false,
			},
			{
				// Mantle-only, served on /openai/v1. No output cap on the card; 8K as for Gemma 3.
				Id:                  "google.gemma-4-26b-a4b",
				Name:                "Gemma 4 26B-A4B (Bedrock Mantle)",
				Provider:            "bedrock-mantle",
				Capabilities:        []string{"text", "vision", "tool-use", "thinking"},
				ContextWindow:       256_000,
				MaxOutputTokens:     8_000,
				CostPer_1MInputUsd:  0.13,
				CostPer_1MOutputUsd: 0.40,
				IsReasoning:         true,
				ShowInDropdown:      false,
			},
			{
				// Mantle-only, served on /openai/v1. No output cap on the card; 8K as for Gemma 3.
				Id:                  "google.gemma-4-31b",
				Name:                "Gemma 4 31B (Bedrock Mantle)",
				Provider:            "bedrock-mantle",
				Capabilities:        []string{"text", "vision", "tool-use", "thinking"},
				ContextWindow:       256_000,
				MaxOutputTokens:     8_000,
				CostPer_1MInputUsd:  0.14,
				CostPer_1MOutputUsd: 0.40,
				IsReasoning:         true,
				ShowInDropdown:      false,
			},
			{
				// Legacy on AWS.
				Id:                  "minimax.minimax-m2",
				Name:                "MiniMax M2 (Bedrock Mantle)",
				Provider:            "bedrock-mantle",
				Capabilities:        []string{"text", "tool-use"},
				ContextWindow:       1_000_000,
				MaxOutputTokens:     8_000,
				CostPer_1MInputUsd:  0.30,
				CostPer_1MOutputUsd: 1.20,
				ShowInDropdown:      false,
			},
			{
				// Legacy on AWS.
				Id:                  "minimax.minimax-m2.1",
				Name:                "MiniMax M2.1 (Bedrock Mantle)",
				Provider:            "bedrock-mantle",
				Capabilities:        []string{"text", "tool-use"},
				ContextWindow:       196_000,
				MaxOutputTokens:     8_000,
				CostPer_1MInputUsd:  0.30,
				CostPer_1MOutputUsd: 1.20,
				ShowInDropdown:      false,
			},
			{
				Id:                  "minimax.minimax-m2.5",
				Name:                "MiniMax M2.5 (Bedrock Mantle)",
				Provider:            "bedrock-mantle",
				Capabilities:        []string{"text", "tool-use"},
				ContextWindow:       196_000,
				MaxOutputTokens:     8_000,
				CostPer_1MInputUsd:  0.30,
				CostPer_1MOutputUsd: 1.20,
				ShowInDropdown:      false,
			},
			{
				// Legacy on AWS.
				Id:                  "mistral.devstral-2-123b",
				Name:                "Devstral 2 123B (Bedrock Mantle)",
				Provider:            "bedrock-mantle",
				Capabilities:        []string{"text", "tool-use"},
				ContextWindow:       256_000,
				MaxOutputTokens:     32_000,
				CostPer_1MInputUsd:  0.40,
				CostPer_1MOutputUsd: 2.0,
				ShowInDropdown:      false,
			},
			{
				Id:                  "mistral.magistral-small-2509",
				Name:                "Magistral Small 2509 (Bedrock Mantle)",
				Provider:            "bedrock-mantle",
				Capabilities:        []string{"text", "vision", "tool-use", "thinking"},
				ContextWindow:       128_000,
				MaxOutputTokens:     40_000,
				CostPer_1MInputUsd:  0.50,
				CostPer_1MOutputUsd: 1.50,
				IsReasoning:         true,
				ShowInDropdown:      false,
			},
			{
				Id:                  "mistral.ministral-3-14b-instruct",
				Name:                "Ministral 3 14B (Bedrock Mantle)",
				Provider:            "bedrock-mantle",
				Capabilities:        []string{"text", "vision", "tool-use"},
				ContextWindow:       128_000,
				MaxOutputTokens:     8_000,
				CostPer_1MInputUsd:  0.20,
				CostPer_1MOutputUsd: 0.20,
				ShowInDropdown:      false,
			},
			{
				Id:                  "mistral.ministral-3-8b-instruct",
				Name:                "Ministral 3 8B (Bedrock Mantle)",
				Provider:            "bedrock-mantle",
				Capabilities:        []string{"text", "vision", "tool-use"},
				ContextWindow:       128_000,
				MaxOutputTokens:     8_000,
				CostPer_1MInputUsd:  0.15,
				CostPer_1MOutputUsd: 0.15,
				ShowInDropdown:      false,
			},
			{
				Id:                  "mistral.ministral-3-3b-instruct",
				Name:                "Ministral 3 3B (Bedrock Mantle)",
				Provider:            "bedrock-mantle",
				Capabilities:        []string{"text", "vision", "tool-use"},
				ContextWindow:       128_000,
				MaxOutputTokens:     8_000,
				CostPer_1MInputUsd:  0.10,
				CostPer_1MOutputUsd: 0.10,
				ShowInDropdown:      false,
			},
			{
				Id:                  "mistral.mistral-large-3-675b-instruct",
				Name:                "Mistral Large 3 (Bedrock Mantle)",
				Provider:            "bedrock-mantle",
				Capabilities:        []string{"text", "vision", "tool-use"},
				ContextWindow:       256_000,
				MaxOutputTokens:     32_000,
				CostPer_1MInputUsd:  0.50,
				CostPer_1MOutputUsd: 1.50,
				ShowInDropdown:      false,
			},
			{
				// Speech + text input. No output cap on the card; 8K is the cap AWS states for the Ministral 3 sizes. Legacy on AWS.
				Id:                  "mistral.voxtral-mini-3b-2507",
				Name:                "Voxtral Mini 3B 2507 (Bedrock Mantle)",
				Provider:            "bedrock-mantle",
				Capabilities:        []string{"text", "tool-use"},
				ContextWindow:       32_000,
				MaxOutputTokens:     8_000,
				CostPer_1MInputUsd:  0.04,
				CostPer_1MOutputUsd: 0.04,
				ShowInDropdown:      false,
			},
			{
				// Speech + text input. No output cap on the card; 8K as for Ministral 3. Legacy on AWS.
				Id:                  "mistral.voxtral-small-24b-2507",
				Name:                "Voxtral Small 24B 2507 (Bedrock Mantle)",
				Provider:            "bedrock-mantle",
				Capabilities:        []string{"text", "tool-use"},
				ContextWindow:       32_000,
				MaxOutputTokens:     8_000,
				CostPer_1MInputUsd:  0.10,
				CostPer_1MOutputUsd: 0.30,
				ShowInDropdown:      false,
			},
			{
				// Legacy on AWS.
				Id:                  "moonshotai.kimi-k2-thinking",
				Name:                "Kimi K2 Thinking (Bedrock Mantle)",
				Provider:            "bedrock-mantle",
				Capabilities:        []string{"text", "tool-use", "thinking"},
				ContextWindow:       256_000,
				MaxOutputTokens:     16_000,
				CostPer_1MInputUsd:  0.60,
				CostPer_1MOutputUsd: 2.50,
				IsReasoning:         true,
				ShowInDropdown:      false,
			},
			{
				Id:                  "moonshotai.kimi-k2.5",
				Name:                "Kimi K2.5 (Bedrock Mantle)",
				Provider:            "bedrock-mantle",
				Capabilities:        []string{"text", "vision", "tool-use"},
				ContextWindow:       256_000,
				MaxOutputTokens:     16_000,
				CostPer_1MInputUsd:  0.60,
				CostPer_1MOutputUsd: 3.0,
				ShowInDropdown:      false,
			},
			{
				// Legacy on AWS.
				Id:                  "nvidia.nemotron-nano-9b-v2",
				Name:                "Nemotron Nano 9B v2 (Bedrock Mantle)",
				Provider:            "bedrock-mantle",
				Capabilities:        []string{"text", "tool-use"},
				ContextWindow:       128_000,
				MaxOutputTokens:     8_000,
				CostPer_1MInputUsd:  0.06,
				CostPer_1MOutputUsd: 0.23,
				ShowInDropdown:      false,
			},
			{
				// Legacy on AWS.
				Id:                  "nvidia.nemotron-nano-12b-v2",
				Name:                "Nemotron Nano 12B v2 VL (Bedrock Mantle)",
				Provider:            "bedrock-mantle",
				Capabilities:        []string{"text", "vision", "tool-use"},
				ContextWindow:       128_000,
				MaxOutputTokens:     8_000,
				CostPer_1MInputUsd:  0.20,
				CostPer_1MOutputUsd: 0.60,
				ShowInDropdown:      false,
			},
			{
				Id:                  "nvidia.nemotron-nano-3-30b",
				Name:                "Nemotron Nano 3 30B (Bedrock Mantle)",
				Provider:            "bedrock-mantle",
				Capabilities:        []string{"text", "tool-use", "thinking"},
				ContextWindow:       256_000,
				MaxOutputTokens:     8_000,
				CostPer_1MInputUsd:  0.06,
				CostPer_1MOutputUsd: 0.24,
				IsReasoning:         true,
				ShowInDropdown:      false,
			},
			{
				Id:                  "nvidia.nemotron-super-3-120b",
				Name:                "Nemotron 3 Super 120B (Bedrock Mantle)",
				Provider:            "bedrock-mantle",
				Capabilities:        []string{"text", "tool-use", "thinking"},
				ContextWindow:       256_000,
				MaxOutputTokens:     32_000,
				CostPer_1MInputUsd:  0.15,
				CostPer_1MOutputUsd: 0.65,
				IsReasoning:         true,
				ShowInDropdown:      false,
			},
			{
				Id:                  "openai.gpt-oss-20b",
				Name:                "gpt-oss-20b (Bedrock Mantle)",
				Provider:            "bedrock-mantle",
				Capabilities:        []string{"text", "tool-use", "thinking"},
				ContextWindow:       128_000,
				MaxOutputTokens:     16_000,
				CostPer_1MInputUsd:  0.07,
				CostPer_1MOutputUsd: 0.30,
				IsReasoning:         true,
				ShowInDropdown:      false,
			},
			{
				Id:                  "openai.gpt-oss-120b",
				Name:                "gpt-oss-120b (Bedrock Mantle)",
				Provider:            "bedrock-mantle",
				Capabilities:        []string{"text", "tool-use", "thinking"},
				ContextWindow:       128_000,
				MaxOutputTokens:     16_000,
				CostPer_1MInputUsd:  0.15,
				CostPer_1MOutputUsd: 0.60,
				IsReasoning:         true,
				ShowInDropdown:      false,
			},
			{
				Id:                  "openai.gpt-oss-safeguard-20b",
				Name:                "gpt-oss-safeguard-20b (Bedrock Mantle)",
				Provider:            "bedrock-mantle",
				Capabilities:        []string{"text", "tool-use", "thinking"},
				ContextWindow:       128_000,
				MaxOutputTokens:     16_000,
				CostPer_1MInputUsd:  0.07,
				CostPer_1MOutputUsd: 0.20,
				IsReasoning:         true,
				ShowInDropdown:      false,
			},
			{
				Id:                  "openai.gpt-oss-safeguard-120b",
				Name:                "gpt-oss-safeguard-120b (Bedrock Mantle)",
				Provider:            "bedrock-mantle",
				Capabilities:        []string{"text", "tool-use", "thinking"},
				ContextWindow:       128_000,
				MaxOutputTokens:     16_000,
				CostPer_1MInputUsd:  0.15,
				CostPer_1MOutputUsd: 0.60,
				IsReasoning:         true,
				ShowInDropdown:      false,
			},
			{
				Id:                  "qwen.qwen3-32b",
				Name:                "Qwen3 32B (Bedrock Mantle)",
				Provider:            "bedrock-mantle",
				Capabilities:        []string{"text", "tool-use", "thinking"},
				ContextWindow:       32_000,
				MaxOutputTokens:     8_000,
				CostPer_1MInputUsd:  0.15,
				CostPer_1MOutputUsd: 0.60,
				IsReasoning:         true,
				ShowInDropdown:      false,
			},
			{
				Id:                  "qwen.qwen3-235b-a22b-2507",
				Name:                "Qwen3 235B A22B 2507 (Bedrock Mantle)",
				Provider:            "bedrock-mantle",
				Capabilities:        []string{"text", "tool-use", "thinking"},
				ContextWindow:       256_000,
				MaxOutputTokens:     8_000,
				CostPer_1MInputUsd:  0.22,
				CostPer_1MOutputUsd: 0.88,
				IsReasoning:         true,
				ShowInDropdown:      false,
			},
			{
				// Legacy on AWS: EOL 2027-03-30.
				Id:                  "qwen.qwen3-coder-30b-a3b-instruct",
				Name:                "Qwen3 Coder 30B A3B Instruct (Bedrock Mantle)",
				Provider:            "bedrock-mantle",
				Capabilities:        []string{"text", "tool-use"},
				ContextWindow:       256_000,
				MaxOutputTokens:     16_000,
				CostPer_1MInputUsd:  0.15,
				CostPer_1MOutputUsd: 0.60,
				ShowInDropdown:      false,
			},
			{
				// Legacy on AWS: EOL 2027-03-30.
				Id:                  "qwen.qwen3-coder-480b-a35b-instruct",
				Name:                "Qwen3 Coder 480B A35B Instruct (Bedrock Mantle)",
				Provider:            "bedrock-mantle",
				Capabilities:        []string{"text", "tool-use"},
				ContextWindow:       256_000,
				MaxOutputTokens:     16_000,
				CostPer_1MInputUsd:  0.45,
				CostPer_1MOutputUsd: 1.80,
				ShowInDropdown:      false,
			},
			{
				Id:                  "qwen.qwen3-coder-next",
				Name:                "Qwen3 Coder Next (Bedrock Mantle)",
				Provider:            "bedrock-mantle",
				Capabilities:        []string{"text", "tool-use"},
				ContextWindow:       256_000,
				MaxOutputTokens:     16_000,
				CostPer_1MInputUsd:  0.50,
				CostPer_1MOutputUsd: 1.20,
				ShowInDropdown:      false,
			},
			{
				Id:                  "qwen.qwen3-next-80b-a3b-instruct",
				Name:                "Qwen3 Next 80B A3B (Bedrock Mantle)",
				Provider:            "bedrock-mantle",
				Capabilities:        []string{"text", "tool-use", "thinking"},
				ContextWindow:       256_000,
				MaxOutputTokens:     8_000,
				CostPer_1MInputUsd:  0.14,
				CostPer_1MOutputUsd: 1.20,
				IsReasoning:         true,
				ShowInDropdown:      false,
			},
			{
				Id:                  "qwen.qwen3-vl-235b-a22b-instruct",
				Name:                "Qwen3 VL 235B A22B (Bedrock Mantle)",
				Provider:            "bedrock-mantle",
				Capabilities:        []string{"text", "vision", "tool-use"},
				ContextWindow:       256_000,
				MaxOutputTokens:     8_000,
				CostPer_1MInputUsd:  0.53,
				CostPer_1MOutputUsd: 2.66,
				ShowInDropdown:      false,
			},
			{
				Id:                  "writer.palmyra-vision-7b",
				Name:                "Palmyra Vision 7B (Bedrock Mantle)",
				Provider:            "bedrock-mantle",
				Capabilities:        []string{"text", "vision", "tool-use"},
				ContextWindow:       4_000,
				MaxOutputTokens:     4_000,
				CostPer_1MInputUsd:  0.15,
				CostPer_1MOutputUsd: 0.60,
				ShowInDropdown:      false,
			},
			{
				// Mantle-only, served on /openai/v1. Card states no cap; 131072 is its documented max_completion_tokens default.
				Id:                  "xai.grok-4.3",
				Name:                "Grok 4.3 (Bedrock Mantle)",
				Provider:            "bedrock-mantle",
				Capabilities:        []string{"text", "vision", "tool-use", "thinking"},
				ContextWindow:       1_000_000,
				MaxOutputTokens:     131_072,
				CostPer_1MInputUsd:  1.25,
				CostPer_1MOutputUsd: 2.50,
				IsReasoning:         true,
				ShowInDropdown:      false,
			},
			{
				// Served on /openai/v1. Regional standard SKU (a "-global" SKU at $2.00/$6.00 exists but a bare Mantle id is in-Region). No output cap on the card; Grok 4.3's documented default is used.
				Id:                  "xai.grok-4.6",
				Name:                "Grok 4.6 (Bedrock Mantle)",
				Provider:            "bedrock-mantle",
				Capabilities:        []string{"text", "vision", "tool-use", "thinking"},
				ContextWindow:       500_000,
				MaxOutputTokens:     131_072,
				CostPer_1MInputUsd:  2.20,
				CostPer_1MOutputUsd: 6.60,
				IsReasoning:         true,
				ShowInDropdown:      false,
			},
			{
				// Legacy on AWS: EOL 2027-03-30.
				Id:                  "zai.glm-4.7",
				Name:                "GLM 4.7 (Bedrock Mantle)",
				Provider:            "bedrock-mantle",
				Capabilities:        []string{"text", "tool-use"},
				ContextWindow:       203_000,
				MaxOutputTokens:     128_000,
				CostPer_1MInputUsd:  0.60,
				CostPer_1MOutputUsd: 2.20,
				ShowInDropdown:      false,
			},
			{
				// Legacy on AWS: EOL 2027-03-30.
				Id:                  "zai.glm-4.7-flash",
				Name:                "GLM 4.7 Flash (Bedrock Mantle)",
				Provider:            "bedrock-mantle",
				Capabilities:        []string{"text", "tool-use"},
				ContextWindow:       203_000,
				MaxOutputTokens:     128_000,
				CostPer_1MInputUsd:  0.07,
				CostPer_1MOutputUsd: 0.40,
				ShowInDropdown:      false,
			},
			{
				Id:                  "zai.glm-5",
				Name:                "GLM 5 (Bedrock Mantle)",
				Provider:            "bedrock-mantle",
				Capabilities:        []string{"text", "tool-use"},
				ContextWindow:       200_000,
				MaxOutputTokens:     128_000,
				CostPer_1MInputUsd:  1.0,
				CostPer_1MOutputUsd: 3.20,
				ShowInDropdown:      false,
			},
		},
	}
	cat["bedrock"] = append(cat["bedrock"], bedrockClaudeTwinRows(cat["anthropic"])...)
	return cat
}

// NormalizeProvider returns the canonical form of a provider name as used in
// catalog keys. Callers may pass "azureopenai" or "azure-openai" interchangeably.
func NormalizeProvider(provider string) string {
	if provider == "azureopenai" {
		return "azure-openai"
	}
	return provider
}

// BaseModelID strips a trailing ":tag" qualifier from a model ID, returning the
// bare model name. Ollama identifies installed models as "name:tag"
// ("llama3.1:latest", "qwen3:30b") while the catalog keys Ollama entries on the
// bare name, so the two inventories disagree on spelling for the same model.
//
// Only the last colon is considered, and only when no "/" follows it, because a
// colon before a path separator is a registry port rather than a tag separator
// ("localhost:5000/library/llama3" has no tag). An ID with no tag, or one
// beginning with a colon, is returned unchanged.
//
// The result is a substring of the input, so this allocates nothing.
func BaseModelID(modelID string) string {
	i := strings.LastIndexByte(modelID, ':')
	if i <= 0 {
		return modelID
	}
	if strings.IndexByte(modelID[i:], '/') >= 0 {
		return modelID
	}
	return modelID[:i]
}

// Lookup returns the ModelInfo for a given provider + model ID, or nil when
// the pair is not in the currently registered default source. This is the
// package-level convenience form; it delegates to DefaultSource().Lookup with
// context.Background.
//
// At startup the default source is the built-in StaticSource. Callers can
// extend it via Register — for example to consult a DB-backed catalog first
// and fall back to the built-in map:
//
//	catalog.Register(catalog.MultiSource{
//	    catalog.NewCachedSource(myDBSource, 5*time.Minute),
//	    catalog.StaticSource(),
//	})
//
// Each Source performs an exact-match lookup. Lookup adds exactly one fallback
// on top of that: when the exact ID is not found anywhere in the registered
// source and the ID carries a ":tag" qualifier, the whole source is consulted a
// second time with BaseModelID(modelID). An exact match therefore always wins
// over a tag-stripped one — including an exact match in a later chain entry.
//
// The full compatibility contract of that fallback, stated in both directions:
//
//   - Lookups that already succeed are unchanged. The fallback runs only after a
//     nil return, so it can never override or reorder a hit.
//   - Lookups that previously FAILED may now succeed. That is a behavior change,
//     not a no-op: a tagged ID such as "llama3.1:latest" used to return nil and
//     send its callers to their own fallbacks, and now returns the catalog entry
//     for "llama3.1". Callers that branch on a nil ModelInfo therefore take a
//     different branch than before for tagged IDs — including the context-limit
//     and output-reservation paths (agent.ResolveContextLimits,
//     agent.EffectiveOutputReservation) and the factory's per-request output cap
//     (ProviderFactory.resolveMaxOutput), which now use the catalog's
//     ContextWindow / MaxOutputTokens for tagged IDs instead of the legacy
//     prefix table, provider defaults, or fallbackMaxOutputTokens. Reservations
//     for tagged models can grow or shrink accordingly.
//
// Both passes go through the same Source value so a concurrent Register cannot
// split them across two different catalogs. Callers needing any other relaxation
// (prefix or version-suffix matching) must still handle it above this call.
func Lookup(provider, modelID string) *loomv1.ModelInfo {
	src := DefaultSource()
	ctx := context.Background()
	if info := src.Lookup(ctx, provider, modelID); info != nil {
		return info
	}
	if base := BaseModelID(modelID); base != modelID {
		return src.Lookup(ctx, provider, base)
	}
	return nil
}

// DisplayName returns the catalog's human-readable name for a provider's
// model (e.g. "Claude Opus 5.5 (Bedrock, global)"), or "" when the model is
// not catalogued. Callers that must show something fall back to the raw ID.
func DisplayName(provider, modelID string) string {
	if provider == "" || modelID == "" {
		return ""
	}
	if m := Lookup(NormalizeProvider(provider), modelID); m != nil {
		return m.GetName()
	}
	return ""
}

// SupportsVision reports whether a catalogued model accepts image input.
// known is false when the model is not in the catalog, so callers can let
// the provider decide instead of refusing on a guess.
func SupportsVision(provider, modelID string) (vision, known bool) {
	m := Lookup(NormalizeProvider(provider), modelID)
	if m == nil {
		return false, false
	}
	for _, c := range m.GetCapabilities() {
		if c == "vision" {
			return true, true
		}
	}
	return false, true
}

// Label is the text a UI shows for a model: the catalog name when there is
// one, otherwise "provider/model", otherwise the bare model ID.
func Label(provider, modelID string) string {
	if name := DisplayName(provider, modelID); name != "" {
		return name
	}
	if provider != "" && modelID != "" {
		return provider + "/" + modelID
	}
	return modelID
}
