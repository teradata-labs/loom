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
//go:build hawk

package observability

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// bodyCountingTransport counts the response bodies that are open, and
// records that count at the start of every request.
type bodyCountingTransport struct {
	base http.RoundTripper
	open atomic.Int32

	mu            sync.Mutex
	openAtAttempt []int32
}

func (c *bodyCountingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	c.mu.Lock()
	c.openAtAttempt = append(c.openAtAttempt, c.open.Load())
	c.mu.Unlock()

	resp, err := c.base.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	c.open.Add(1)
	resp.Body = &countedBody{ReadCloser: resp.Body, closed: func() { c.open.Add(-1) }}
	return resp, nil
}

func (c *bodyCountingTransport) attempts() []int32 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]int32(nil), c.openAtAttempt...)
}

// countedBody reports its first Close.
type countedBody struct {
	io.ReadCloser
	once   sync.Once
	closed func()
}

func (b *countedBody) Close() error {
	err := b.ReadCloser.Close()
	b.once.Do(b.closed)
	return err
}

// TestHawkTracer_RetryClosesEachResponseBodyBeforeTheNextAttempt is the
// regression test for the response bodies of failed export attempts.
// flushNow closed the body with a defer inside its retry loop. A defer runs
// when the function returns, so the body of every failed attempt stayed
// open through the backoff sleeps and the later attempts. An open body
// holds its connection, so each retry also opened a new connection.
func TestHawkTracer_RetryClosesEachResponseBodyBeforeTheNextAttempt(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		// statuses are what the server answers, in order.
		statuses []int
		// wantErr is a fragment of the Flush error; empty means success.
		wantErr string
	}{
		{name: "two 503 then 200", statuses: []int{503, 503, 200}},
		{name: "three 500 then 202", statuses: []int{500, 500, 500, 202}},
		{name: "every attempt fails", statuses: []int{503, 503, 503, 503}, wantErr: "hawk export failed after 4 attempts"},
		{name: "a 400 stops the retries", statuses: []int{503, 400}, wantErr: "non-retryable status 400"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var requests, connections atomic.Int32
			server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				n := int(requests.Add(1))
				status := http.StatusOK
				if n <= len(tt.statuses) {
					status = tt.statuses[n-1]
				}
				w.WriteHeader(status)
				// A body the client must drain before the connection can
				// be used again.
				_, _ = io.WriteString(w, strings.Repeat("hawk says no. ", 40))
			}))
			server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
				if state == http.StateNew {
					connections.Add(1)
				}
			}
			server.Start()
			t.Cleanup(server.Close)

			transport := &bodyCountingTransport{base: &http.Transport{}}
			t.Cleanup(transport.base.(*http.Transport).CloseIdleConnections)

			tracer, err := NewHawkTracer(HawkConfig{
				Endpoint:      server.URL,
				BatchSize:     100,           // EndSpan must not start a flush of its own
				FlushInterval: 1 * time.Hour, // nor the background flusher
				MaxRetries:    3,
				RetryBackoff:  20 * time.Millisecond,
				HTTPClient:    &http.Client{Transport: transport, Timeout: 10 * time.Second},
			})
			require.NoError(t, err, "the tracer must be created")
			t.Cleanup(func() { _ = tracer.Close() })

			_, span := tracer.StartSpan(context.Background(), "test.span")
			tracer.EndSpan(span)

			err = tracer.Flush(context.Background())

			if tt.wantErr == "" {
				require.NoError(t, err, "the export must succeed on the last attempt")
			} else {
				require.ErrorContains(t, err, tt.wantErr, "the export must fail with the reason")
			}
			require.Equal(t, int32(len(tt.statuses)), requests.Load(), "the server must see every attempt")

			// The count of open bodies when each attempt started.
			want := make([]int32, len(tt.statuses))
			assert.Equal(t, want, transport.attempts(),
				"no body of an earlier attempt may be open when the next attempt starts")
			assert.Equal(t, int32(0), transport.open.Load(), "no body may be open after the flush")
			// Each body was drained and closed, so the one connection is
			// used again for every attempt.
			assert.Equal(t, int32(1), connections.Load(), "the attempts must share one connection")
		})
	}
}
