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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Mutual TLS is not implemented. A configuration that asks for client
// certificates is refused at startup, by validateTLS and through Validate,
// so no server starts that admits clients the operator meant to keep out.
func TestValidateTLS_RequireClientCertIsRefused(t *testing.T) {
	validBase := func() *Config {
		return &Config{
			Server:  ServerConfig{Port: 60051},
			LLM:     LLMConfig{Provider: "ollama", OllamaEndpoint: "http://localhost:11434", OllamaModel: "test"},
			Storage: StorageBackendConfig{Backend: "sqlite", SQLite: SQLiteConfig{Path: "/tmp/test.db"}},
		}
	}
	tests := []struct {
		name              string
		tlsEnabled        bool
		mode              string
		requireClientCert bool
		wantErr           bool
	}{
		{"TLS off", false, "", false, false},
		{"TLS on, no client certificates asked for", true, "manual", false, false},
		{"TLS on, manual mode, client certificates required", true, "manual", true, true},
		{"TLS on, self-signed mode, client certificates required", true, "self-signed", true, true},
		{"TLS off, client certificates required", false, "manual", true, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := validBase()
			cfg.Server.TLS.Enabled = tt.tlsEnabled
			cfg.Server.TLS.Mode = tt.mode
			cfg.Server.TLS.Manual.RequireClientCert = tt.requireClientCert

			for name, err := range map[string]error{"validateTLS": cfg.validateTLS(), "Validate": cfg.Validate()} {
				if !tt.wantErr {
					assert.NoError(t, err, name)
					continue
				}
				require.Error(t, err, name)
				assert.Contains(t, err.Error(), "server.tls.manual.require_client_cert", name)
				assert.Contains(t, err.Error(), "mutual TLS is not implemented", name)
			}
		})
	}
}
