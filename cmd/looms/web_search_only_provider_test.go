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
	for _, ok := range []string{"", "brave", " Tavily ", "serpapi", "DUCKDUCKGO"} {
		assert.NoError(t, cfg(ok).Validate(), ok)
	}
	err := cfg("bravee").Validate()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "tools.web_search.only_provider")
	assert.Contains(t, err.Error(), `"bravee"`)
}
