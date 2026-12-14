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

package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/teradata-labs/loom/pkg/storage/postgres"
)

// The SSE weave stream bypasses the gRPC user-ID interceptor. With a default
// user configured it runs as that user, like every other route; an identity
// already on the request is kept; with no default configured nothing is added.
func TestDirectHandler_AppliesDefaultUserID(t *testing.T) {
	seen := func(h *HTTPServer, ctx context.Context) string {
		var got string
		handler := h.directHandler(func(_ http.ResponseWriter, r *http.Request) { got = postgres.UserIDFromContext(r.Context()) }, true)
		handler(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/v1/weave:stream", nil).WithContext(ctx))
		return got
	}

	h := NewHTTPServer(nil, "127.0.0.1:0", "127.0.0.1:0", nil)
	assert.Empty(t, seen(h, context.Background()), "no default configured: no identity is invented")

	h.SetDefaultUserID("default-user")
	assert.Equal(t, "default-user", seen(h, context.Background()))
	assert.Equal(t, "alice", seen(h, postgres.ContextWithUserID(context.Background(), "alice")), "an established identity wins")
}
