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
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/server"
	loomtls "github.com/teradata-labs/loom/pkg/tls"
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

// serveTLSConfig fills in the block of the configured mode and no other, and
// says so when it does not know the mode.
func TestServeTLSConfig(t *testing.T) {
	cfg := TLSConfig{
		Manual:      ManualTLSConfig{CertFile: "c.pem", KeyFile: "k.pem", CAFile: "ca.pem"},
		LetsEncrypt: LetsEncryptConfig{Domains: []string{"loom.example"}, Email: "ops@loom.example", HTTPChallengePort: 80, RenewBeforeDays: 30, AutoRenew: true, AcceptTOS: true},
		SelfSigned:  SelfSignedTLSConfig{Hostnames: []string{"localhost"}, IPAddresses: []string{"127.0.0.1"}, ValidityDays: 90, Organization: "Loom"},
	}

	tests := []struct {
		mode  string
		known bool
		check func(t *testing.T, got *loomv1.TLSConfig)
	}{
		{"manual", true, func(t *testing.T, got *loomv1.TLSConfig) {
			assert.Equal(t, "c.pem", got.GetManual().GetCertFile())
			assert.Equal(t, "k.pem", got.GetManual().GetKeyFile())
			assert.Equal(t, "ca.pem", got.GetManual().GetCaFile())
			assert.Nil(t, got.GetLetsencrypt())
			assert.Nil(t, got.GetSelfSigned())
		}},
		{"letsencrypt", true, func(t *testing.T, got *loomv1.TLSConfig) {
			le := got.GetLetsencrypt()
			assert.Equal(t, []string{"loom.example"}, le.GetDomains())
			assert.Equal(t, "ops@loom.example", le.GetEmail())
			assert.Equal(t, int32(80), le.GetHttpChallengePort())
			assert.Equal(t, int32(30), le.GetRenewBeforeDays())
			assert.True(t, le.GetAutoRenew())
			assert.True(t, le.GetAcceptTos())
			assert.Nil(t, got.GetManual())
			assert.Nil(t, got.GetSelfSigned())
		}},
		{"self-signed", true, func(t *testing.T, got *loomv1.TLSConfig) {
			ss := got.GetSelfSigned()
			assert.Equal(t, []string{"localhost"}, ss.GetHostnames())
			assert.Equal(t, []string{"127.0.0.1"}, ss.GetIpAddresses())
			assert.Equal(t, int32(90), ss.GetValidityDays())
			assert.Equal(t, "Loom", ss.GetOrganization())
			assert.Nil(t, got.GetManual())
			assert.Nil(t, got.GetLetsencrypt())
		}},
		{"acme", false, nil},
		{"", false, nil},
	}
	for _, tt := range tests {
		t.Run("mode "+tt.mode, func(t *testing.T) {
			cfg.Mode = tt.mode
			got, known := serveTLSConfig(cfg)
			require.Equal(t, tt.known, known)
			if !tt.known {
				assert.Nil(t, got)
				return
			}
			assert.True(t, got.GetEnabled())
			assert.Equal(t, tt.mode, got.GetMode())
			tt.check(t, got)
		})
	}
}

// GetServerConfig reports the configuration the certificate was made from.
// The TLS manager applies its defaults to the value it is given, and
// runServe hands the server that same value: a self-signed validity_days
// left out is reported as the 365 days the certificate has, not as 0.
func TestServeTLSConfig_ReportedConfigHasTheManagersDefaults(t *testing.T) {
	tlsConfig, known := serveTLSConfig(TLSConfig{Mode: "self-signed"})
	require.True(t, known)
	manager, err := loomtls.NewManager(tlsConfig)
	require.NoError(t, err)

	svc := server.NewMultiAgentServer(nil, nil)
	svc.ConfigureTLS(manager, &loomv1.ServerConfig{Tls: tlsConfig})
	got, err := svc.GetServerConfig(context.Background(), &loomv1.GetServerConfigRequest{})
	require.NoError(t, err)
	assert.Equal(t, int32(365), got.GetTls().GetSelfSigned().GetValidityDays())
	assert.Equal(t, []string{"localhost"}, got.GetTls().GetSelfSigned().GetHostnames())
}

// runServe converts the TLS configuration once, in serveTLSConfig, so the
// manager and GetServerConfig share one value. This test reads the package:
// no other function builds a TLS configuration message.
func TestServeTLSConfig_IsTheOnlyConversion(t *testing.T) {
	messages := map[string]bool{"TLSConfig": true, "ManualTLSConfig": true, "LetsEncryptConfig": true, "SelfSignedConfig": true}
	uses := selectorUses(t, "github.com/teradata-labs/loom/gen/go/loom/v1", func(name string) bool { return messages[name] })
	require.NotEmpty(t, uses["serveTLSConfig"], "the scan found the conversion")
	delete(uses, "serveTLSConfig")
	// runServe declares the variable that carries the converted value.
	assert.Len(t, uses["runServe"], 1, "runServe names a TLS configuration message once, for its variable: %v", uses["runServe"])
	delete(uses, "runServe")
	assert.Empty(t, uses, "only serveTLSConfig builds a TLS configuration message")
}
