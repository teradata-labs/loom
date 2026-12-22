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

package tui

import (
	"net"
	"net/netip"
)

// appsBaseURL is the base URL of the server's HTTP port as a browser on this
// machine reaches it. httpAddr is the address the server binds
// (ServerConfig.Network.HttpAddress). A bind address with no host or with a
// wildcard host (0.0.0.0, ::) names every interface, which a browser cannot
// open, so it becomes localhost; any other host, an IPv6 literal included,
// is kept as it is. The scheme is https when the server has TLS enabled,
// because the HTTP port then serves HTTPS only.
func appsBaseURL(httpAddr string, tlsEnabled bool) string {
	scheme := "http://"
	if tlsEnabled {
		scheme = "https://"
	}
	host, port, err := net.SplitHostPort(httpAddr)
	if err != nil {
		// Not host:port; nothing to rewrite safely.
		return scheme + httpAddr
	}
	if host == "" {
		host = "localhost"
	} else if ip, err := netip.ParseAddr(host); err == nil && ip.IsUnspecified() {
		host = "localhost"
	}
	return scheme + net.JoinHostPort(host, port)
}
