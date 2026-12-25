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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/teradata-labs/loom/pkg/shuttle/builtin"
)

// tools.web_search.only_provider reaches the tool, trimmed and lower-cased;
// unset, the variable is left as it was.
func TestExportConfigToEnv_WebSearchDefaultProvider(t *testing.T) {
	t.Setenv(builtin.WebSearchDefaultProviderEnv, "")

	cfg := &Config{}
	exportConfigToEnv(cfg)
	assert.Empty(t, os.Getenv(builtin.WebSearchDefaultProviderEnv), "unset config exports nothing")

	cfg.Tools.WebSearch.DefaultProvider = "  Keenable "
	exportConfigToEnv(cfg)
	assert.Equal(t, "keenable", os.Getenv(builtin.WebSearchDefaultProviderEnv))
}

func TestValidate_WebSearchDefaultProvider(t *testing.T) {
	cfg := func(def string) *Config {
		c := &Config{
			Server:  ServerConfig{Port: 60051},
			LLM:     LLMConfig{Provider: "ollama", OllamaEndpoint: "http://localhost:11434", OllamaModel: "test"},
			Storage: StorageBackendConfig{Backend: "sqlite", SQLite: SQLiteConfig{Path: "/tmp/test.db"}},
		}
		c.Tools.WebSearch.DefaultProvider = def
		return c
	}
	for _, ok := range []string{"", "keenable", "tavily", " brave "} {
		assert.NoError(t, cfg(ok).Validate(), ok)
	}
	err := cfg("notaprovider").Validate()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "tools.web_search.default_provider")
}

func TestExportConfigToEnv_WebSearchOnlyProvider(t *testing.T) {
	t.Setenv(builtin.WebSearchOnlyProviderEnv, "")

	cfg := &Config{}
	exportConfigToEnv(cfg)
	assert.Empty(t, os.Getenv(builtin.WebSearchOnlyProviderEnv), "unset config exports nothing")

	cfg.Tools.WebSearch.OnlyProvider = "  Brave "
	exportConfigToEnv(cfg)
	assert.Equal(t, "brave", os.Getenv(builtin.WebSearchOnlyProviderEnv))
}

// A value that is not a provider stops `looms serve` at startup, so the
// operator sees it there and not as a failed search; unset or any known
// provider (any case, spaces around it) passes.
func TestValidate_WebSearchOnlyProvider(t *testing.T) {
	cfg := func(only string) *Config {
		c := &Config{
			Server:  ServerConfig{Port: 60051},
			LLM:     LLMConfig{Provider: "ollama", OllamaEndpoint: "http://localhost:11434", OllamaModel: "test"},
			Storage: StorageBackendConfig{Backend: "sqlite", SQLite: SQLiteConfig{Path: "/tmp/test.db"}},
		}
		c.Tools.WebSearch.OnlyProvider = only
		return c
	}
	for _, ok := range []string{"", "keenable", "brave", " Tavily ", "serpapi", "DUCKDUCKGO"} {
		assert.NoError(t, cfg(ok).Validate(), ok)
	}
	err := cfg("bravee").Validate()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "tools.web_search.only_provider")
	assert.Contains(t, err.Error(), `"bravee"`)
}

func TestGetSecretMappings_WebSearchAPIKeys(t *testing.T) {
	tests := []struct {
		keyringKey string
		get        func(*Config) string
	}{
		{"keenable_api_key", func(c *Config) string { return c.Tools.WebSearch.KeenableAPIKey }},
		{"brave_search_api_key", func(c *Config) string { return c.Tools.WebSearch.BraveAPIKey }},
		{"tavily_api_key", func(c *Config) string { return c.Tools.WebSearch.TavilyAPIKey }},
	}
	mappings := GetSecretMappings()
	for _, tt := range tests {
		t.Run(tt.keyringKey, func(t *testing.T) {
			idx := -1
			for i, m := range mappings {
				if m.KeyringKey == tt.keyringKey {
					idx = i
					break
				}
			}
			require.NotEqual(t, -1, idx, "%s must be a keyring secret", tt.keyringKey)
			cfg := &Config{}
			assert.False(t, mappings[idx].IsSet(cfg))
			const fake = "fake-test-credential-not-a-secret"
			mappings[idx].Setter(cfg, fake)
			assert.Equal(t, fake, tt.get(cfg))
			assert.True(t, mappings[idx].IsSet(cfg))
		})
	}
}

func TestExportConfigToEnv_WebSearchAPIKeys(t *testing.T) {
	tests := []struct {
		name   string
		set    func(*Config)
		env    string
		expect string
	}{
		{
			name: "keenable",
			set:  func(c *Config) { c.Tools.WebSearch.KeenableAPIKey = "kn-from-config" },
			env:  "KEENABLE_API_KEY", expect: "kn-from-config",
		},
		{
			name: "brave",
			set:  func(c *Config) { c.Tools.WebSearch.BraveAPIKey = "brave-from-config" },
			env:  "BRAVE_API_KEY", expect: "brave-from-config",
		},
		{
			name: "tavily",
			set:  func(c *Config) { c.Tools.WebSearch.TavilyAPIKey = "tvly-from-config" },
			env:  "TAVILY_API_KEY", expect: "tvly-from-config",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv(tt.env, "")
			cfg := &Config{}
			tt.set(cfg)
			exportConfigToEnv(cfg)
			assert.Equal(t, tt.expect, os.Getenv(tt.env))
		})
	}
}
