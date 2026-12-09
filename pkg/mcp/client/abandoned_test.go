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

package client

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/teradata-labs/loom/pkg/mcp/protocol"
)

const unknownResponseMsg = "received response for unknown request"

// The demo rehearsal's /mcp connection test logged "received response for
// unknown request id=3" every time: the test cancels the tool-list
// subscription, sends notifications/cancelled, and the server then closes
// the listen request. MCP says the side that cancelled ignores that answer.
func TestLateResponseToCancelledSubscription_NotWarned(t *testing.T) {
	core, logs := observer.New(zapcore.DebugLevel)
	ft := newScriptedTransport()
	ft.discoverResult = statelessDiscoverResult()
	ft.listenSupported = true
	c := connectClient(t, ft, Config{Logger: zap.New(core)})
	require.NoError(t, c.Connect(context.Background(), protocol.Implementation{Name: "loom"}))

	ctx, cancel := context.WithCancel(context.Background())
	sub, err := c.Subscribe(ctx, protocol.NotificationFilter{ToolsListChanged: true})
	require.NoError(t, err)
	ft.mu.Lock()
	listenID := string(ft.listenIDs[0])
	ft.mu.Unlock()

	cancel()
	select {
	case <-sub.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("subscription did not end on caller cancellation")
	}

	ft.inject([]byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":{}}`, listenID)))
	require.Eventually(t, func() bool {
		return logs.FilterMessage("ignored response to a request the client gave up on").Len() == 1
	}, 2*time.Second, 10*time.Millisecond)
	assert.Zero(t, logs.FilterMessage(unknownResponseMsg).Len())

	// A second answer to the same ID, or an ID never sent, is still unknown.
	ft.inject([]byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":{}}`, listenID)))
	ft.inject([]byte(`{"jsonrpc":"2.0","id":999999,"result":{}}`))
	require.Eventually(t, func() bool { return logs.FilterMessage(unknownResponseMsg).Len() == 2 },
		2*time.Second, 10*time.Millisecond)
}

// A request whose caller gave up (context cancelled) gets the same treatment
// when the server answers it late; one that was answered does not stay
// remembered.
func TestLateResponseToCancelledRequest_NotWarned(t *testing.T) {
	core, logs := observer.New(zapcore.DebugLevel)
	c := &Client{
		transport: &mockTransport{},
		logger:    zap.New(core),
		pending:   make(map[string]chan *protocol.Response),
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	late := &protocol.Request{JSONRPC: protocol.JSONRPCVersion, ID: protocol.NewNumericRequestID(7), Method: "tools/call"}
	_, err := c.dispatchAndWait(ctx, late)
	require.ErrorIs(t, err, context.DeadlineExceeded)

	c.handleResponse(&protocol.Response{JSONRPC: protocol.JSONRPCVersion, ID: protocol.NewNumericRequestID(7)})
	assert.Zero(t, logs.FilterMessage(unknownResponseMsg).Len())
	assert.Equal(t, 1, logs.FilterMessage("ignored response to a request the client gave up on").Len())

	// Answered in time: nothing is remembered, so a duplicate answer warns.
	answered := &protocol.Request{JSONRPC: protocol.JSONRPCVersion, ID: protocol.NewNumericRequestID(8), Method: "tools/list"}
	go func() {
		assert.Eventually(t, func() bool {
			c.pendingMu.RLock()
			defer c.pendingMu.RUnlock()
			_, ok := c.pending["8"]
			return ok
		}, time.Second, time.Millisecond)
		c.handleResponse(&protocol.Response{JSONRPC: protocol.JSONRPCVersion, ID: protocol.NewNumericRequestID(8)})
	}()
	_, err = c.dispatchAndWait(context.Background(), answered)
	require.NoError(t, err)
	c.handleResponse(&protocol.Response{JSONRPC: protocol.JSONRPCVersion, ID: protocol.NewNumericRequestID(8)})
	assert.Equal(t, 1, logs.FilterMessage(unknownResponseMsg).Len())
}

func TestAbandonedIDs_BoundedOldestFirst(t *testing.T) {
	var a abandonedIDs
	assert.False(t, a.take("x"), "zero value is empty")
	for i := range maxAbandonedIDs + 1 {
		a.add(fmt.Sprint(i))
	}
	a.add("5") // already present: no duplicate, no eviction
	assert.Len(t, a.ids, maxAbandonedIDs)
	assert.Len(t, a.order, maxAbandonedIDs)
	assert.False(t, a.take("0"), "oldest evicted")
	assert.True(t, a.take("1"))
	assert.False(t, a.take("1"), "a request has one answer")
	assert.True(t, a.take(fmt.Sprint(maxAbandonedIDs)))
	assert.Len(t, a.order, maxAbandonedIDs-2)
}
