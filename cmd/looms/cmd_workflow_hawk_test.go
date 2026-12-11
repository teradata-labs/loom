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

package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// hawkSink is a Hawk endpoint that keeps the name of every span it is sent.
type hawkSink struct {
	srv   *httptest.Server
	mu    sync.Mutex
	names []string
}

func newHawkSink(t *testing.T) *hawkSink {
	t.Helper()
	sink := &hawkSink{}
	sink.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 16<<20))
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		var payload struct {
			Spans []struct {
				Name string `json:"name"`
			} `json:"spans"`
		}
		if err := json.Unmarshal(body, &payload); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		sink.mu.Lock()
		for _, span := range payload.Spans {
			sink.names = append(sink.names, span.Name)
		}
		sink.mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(sink.srv.Close)
	return sink
}

func (s *hawkSink) spans() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.names...)
}

// With observability.mode: service, the workflow runtime's tracer is the
// Hawk tracer, which keeps spans in a buffer and sends them on a timer (ten
// seconds by default). Close of the runtime sends what the buffer still
// holds. Before, the runtime had no closer for that tracer: a `looms
// workflow` command that ended within ten seconds of its last span, which
// is every exit, lost the spans since the last send.
//
// The test needs the build tag hawk: without it there is no Hawk tracer.
func TestWorkflowRuntimeCloseSendsTheHawkTracersBufferedSpans(t *testing.T) {
	isolateWorkflowStorage(t)
	sink := newHawkSink(t)
	config.Observability.Enabled = true
	config.Observability.Mode = "service"
	config.Observability.HawkEndpoint = sink.srv.URL

	rt, err := newWorkflowRuntime()
	require.NoError(t, err, "newWorkflowRuntime")
	closed := false
	t.Cleanup(func() {
		if !closed {
			rt.Close()
		}
	})

	_, span := rt.tracer.StartSpan(context.Background(), "workflow.execution")
	rt.tracer.EndSpan(span)
	require.Empty(t, sink.spans(), "precondition: the span is in the buffer, and the timer has not sent it")

	rt.Close()
	closed = true
	assert.Equal(t, []string{"workflow.execution"}, sink.spans(), "Close sends the span that was in the buffer")
}
