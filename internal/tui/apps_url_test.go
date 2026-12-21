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
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestAppsBaseURL(t *testing.T) {
	tests := []struct {
		name     string
		httpAddr string
		tls      bool
		want     string
	}{
		{"plain HTTP", "127.0.0.1:5006", false, "http://127.0.0.1:5006"},
		{"server TLS enabled", "127.0.0.1:5006", true, "https://127.0.0.1:5006"},
		{"IPv4 wildcard", "0.0.0.0:5006", false, "http://localhost:5006"},
		{"IPv4 wildcard with TLS", "0.0.0.0:5006", true, "https://localhost:5006"},
		{"bracketed IPv6 wildcard", "[::]:5006", true, "https://localhost:5006"},
		{"hostname", "loom.example.com:5006", true, "https://loom.example.com:5006"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, appsBaseURL(tt.httpAddr, tt.tls))
		})
	}
}
