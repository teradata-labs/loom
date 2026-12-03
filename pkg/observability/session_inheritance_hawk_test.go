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

//go:build hawk

package observability

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestSessionIDInheritance_HawkTracer(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(server.Close)

	tr, err := NewHawkTracer(HawkConfig{
		Endpoint:      server.URL,
		BatchSize:     1000,
		FlushInterval: time.Hour,
	})
	if err != nil {
		t.Fatalf("NewHawkTracer: %v", err)
	}
	t.Cleanup(func() { _ = tr.Close() })
	assertSessionInheritance(t, tr)
}
