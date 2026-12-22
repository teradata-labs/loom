// Copyright 2026 Teradata
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package main

import (
	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
)

// serveTLSConfig converts the server.tls block of the configuration into the
// proto message the TLS manager is built from, with the block of the
// configured mode filled in. known is false for a mode it does not know.
//
// runServe builds this once: the manager gets it and applies its defaults to
// it, and GetServerConfig reports the same value. Two separate conversions
// would let the reported configuration differ from the one in use (a
// self-signed validity_days left out is 365 in the certificate and would be
// 0 in the report).
func serveTLSConfig(cfg TLSConfig) (tlsConfig *loomv1.TLSConfig, known bool) {
	tlsConfig = &loomv1.TLSConfig{
		Enabled: true,
		Mode:    cfg.Mode,
	}
	switch cfg.Mode {
	case "manual":
		tlsConfig.Manual = &loomv1.ManualTLSConfig{
			CertFile: cfg.Manual.CertFile,
			KeyFile:  cfg.Manual.KeyFile,
			CaFile:   cfg.Manual.CAFile,
		}
	case "letsencrypt":
		tlsConfig.Letsencrypt = &loomv1.LetsEncryptConfig{
			Domains:           cfg.LetsEncrypt.Domains,
			Email:             cfg.LetsEncrypt.Email,
			AcmeDirectoryUrl:  cfg.LetsEncrypt.ACMEDirectoryURL,
			HttpChallengePort: cfg.LetsEncrypt.HTTPChallengePort,
			CacheDir:          cfg.LetsEncrypt.CacheDir,
			AutoRenew:         cfg.LetsEncrypt.AutoRenew,
			RenewBeforeDays:   cfg.LetsEncrypt.RenewBeforeDays,
			AcceptTos:         cfg.LetsEncrypt.AcceptTOS,
		}
	case "self-signed":
		tlsConfig.SelfSigned = &loomv1.SelfSignedConfig{
			Hostnames:    cfg.SelfSigned.Hostnames,
			IpAddresses:  cfg.SelfSigned.IPAddresses,
			ValidityDays: cfg.SelfSigned.ValidityDays,
			Organization: cfg.SelfSigned.Organization,
		}
	default:
		return nil, false
	}
	return tlsConfig, true
}
