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

// tools.web_browse reaches the tool through the variables it reads; unset
// fields leave the variables as they were.
func TestExportConfigToEnv_WebBrowse(t *testing.T) {
	t.Setenv(builtin.WebBrowseProviderEnv, "")
	t.Setenv(builtin.WebBrowseMaxScreenshotsEnv, "")
	t.Setenv(builtin.AnchorAPIKeyEnv, "")
	t.Setenv("LOOM_WEB_BROWSE_ANCHOR_ENDPOINT", "")
	t.Setenv("LOOM_WEB_BROWSE_TIMEOUT_SECONDS", "")

	cfg := &Config{}
	exportConfigToEnv(cfg)
	assert.Empty(t, os.Getenv(builtin.WebBrowseProviderEnv), "unset config exports nothing")
	assert.Empty(t, os.Getenv(builtin.AnchorAPIKeyEnv))
	assert.Empty(t, os.Getenv("LOOM_WEB_BROWSE_ANCHOR_ENDPOINT"))
	assert.Empty(t, os.Getenv("LOOM_WEB_BROWSE_TIMEOUT_SECONDS"))

	cfg.Tools.WebBrowse = WebBrowseConfig{
		Provider:                 " Anchor ",
		MaxScreenshotsPerSession: 7,
		AnchorAPIKey:             "sk-anchor",
		Endpoints:                WebBrowseEndpointsConfig{Anchor: "https://anchor.internal"},
		TimeoutSeconds:           120,
	}
	exportConfigToEnv(cfg)
	assert.Equal(t, "anchor", os.Getenv(builtin.WebBrowseProviderEnv))
	assert.Equal(t, "7", os.Getenv(builtin.WebBrowseMaxScreenshotsEnv))
	assert.Equal(t, "sk-anchor", os.Getenv(builtin.AnchorAPIKeyEnv))
	assert.Equal(t, "https://anchor.internal", os.Getenv("LOOM_WEB_BROWSE_ANCHOR_ENDPOINT"))
	assert.Equal(t, "120", os.Getenv("LOOM_WEB_BROWSE_TIMEOUT_SECONDS"))
}

// An unknown tools.web_browse.provider stops `looms serve` at startup; unset or
// a known provider (any case, spaces around it) passes.
func TestValidate_WebBrowseProvider(t *testing.T) {
	cfg := func(provider string) *Config {
		c := &Config{
			Server:  ServerConfig{Port: 60051},
			LLM:     LLMConfig{Provider: "ollama", OllamaEndpoint: "http://localhost:11434", OllamaModel: "test"},
			Storage: StorageBackendConfig{Backend: "sqlite", SQLite: SQLiteConfig{Path: "/tmp/test.db"}},
		}
		c.Tools.WebBrowse.Provider = provider
		return c
	}
	for _, ok := range []string{"", "anchor", " Anchor "} {
		assert.NoError(t, cfg(ok).Validate(), ok)
	}
	err := cfg("browserbase").Validate()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "tools.web_browse.provider")
	c := cfg("anchor")
	c.Tools.WebBrowse.MaxScreenshotsPerSession = -1
	require.ErrorContains(t, c.Validate(), "max_screenshots_per_session")
}

func TestListAvailableSecretKeys_AnchorBrowser(t *testing.T) {
	assert.Contains(t, ListAvailableSecretKeys(), "anchorbrowser_api_key")
}
