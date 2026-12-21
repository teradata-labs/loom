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

import "strings"

// appsBaseURL is the base URL of the server's HTTP port as a browser on this
// machine reaches it. httpAddr is the address the server binds
// (ServerConfig.Network.HttpAddress); a wildcard bind address becomes
// localhost. The scheme is https when the server has TLS enabled, because the
// HTTP port then serves HTTPS only.
func appsBaseURL(httpAddr string, tlsEnabled bool) string {
	httpAddr = strings.Replace(httpAddr, "0.0.0.0", "localhost", 1)
	httpAddr = strings.Replace(httpAddr, "[::]", "localhost", 1)
	httpAddr = strings.Replace(httpAddr, "::", "localhost", 1)
	if tlsEnabled {
		return "https://" + httpAddr
	}
	return "http://" + httpAddr
}
