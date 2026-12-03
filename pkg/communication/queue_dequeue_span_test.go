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
package communication

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/observability"
)

func newSpanTestQueue(t *testing.T, tracer observability.Tracer) (*MessageQueue, *observer.ObservedLogs) {
	t.Helper()
	core, logs := observer.New(zap.WarnLevel)
	q, err := NewMessageQueue(filepath.Join(t.TempDir(), "queue.db"), tracer, zap.New(core))
	require.NoError(t, err)
	t.Cleanup(func() { _ = q.Close() })
	return q, logs
}

func spanTestMessage(id, to string) *QueueMessage {
	return &QueueMessage{
		ID: id, ToAgent: to, FromAgent: "sender", MessageType: "workflow.start",
		Payload: &loomv1.MessagePayload{Data: &loomv1.MessagePayload_Value{Value: []byte("go")}},
	}
}

type queueCounters struct{ dequeued, expired, failed int64 }

func countersOf(q *MessageQueue) queueCounters {
	return queueCounters{q.totalDequeued.Load(), q.totalExpired.Load(), q.totalFailed.Load()}
}

// TestDequeue_TracesOnlyWhenAMessageIsReturned: idle workers poll Dequeue
// about once per second, so an empty poll must not create a span.
func TestDequeue_TracesOnlyWhenAMessageIsReturned(t *testing.T) {
	tracer := observability.NewMockTracer()
	q, _ := newSpanTestQueue(t, tracer)
	ctx := context.Background()

	msg, err := q.Dequeue(ctx, "wf:agent-a")
	require.NoError(t, err)
	assert.Nil(t, msg)

	require.NoError(t, q.Enqueue(ctx, spanTestMessage("m-1", "wf:agent-a")))
	msg, err = q.Dequeue(ctx, "wf:agent-a")
	require.NoError(t, err)
	require.NotNil(t, msg)
	msg, err = q.Dequeue(ctx, "wf:agent-a") // drained: the poll that ends a worker's loop
	require.NoError(t, err)
	assert.Nil(t, msg)

	spans := tracer.GetSpansByName(SpanQueueDequeue)
	require.Len(t, spans, 1, "only the dequeue that returned a message is traced")
	assert.Equal(t, "m-1", spans[0].Attributes["message_id"])
	assert.Equal(t, "wf:agent-a", spans[0].Attributes["agent_id"])
	assert.Equal(t, int32(1), spans[0].Attributes["dequeue_count"])
}

// TestDequeue_EmptyPollChangesNoCounters: an empty poll records no span and
// leaves the dequeued, expired and failed counters as they were.
func TestDequeue_EmptyPollChangesNoCounters(t *testing.T) {
	tracer := observability.NewMockTracer()
	q, logs := newSpanTestQueue(t, tracer)
	ctx := context.Background()

	before := countersOf(q)
	for range 3 {
		msg, err := q.Dequeue(ctx, "idle-agent")
		require.NoError(t, err)
		assert.Nil(t, msg)
	}

	assert.Empty(t, tracer.GetSpansByName(SpanQueueDequeue))
	assert.Equal(t, before, countersOf(q))
	assert.Zero(t, logs.Len())
}

// TestDequeue_OnlyExpiredOrExhaustedMessagesNoSpan: a poll that finds only
// expired or retry-exhausted messages records no span, and still marks them
// and counts them as before.
func TestDequeue_OnlyExpiredOrExhaustedMessagesNoSpan(t *testing.T) {
	tracer := observability.NewMockTracer()
	q, logs := newSpanTestQueue(t, tracer)
	ctx := context.Background()

	expired := spanTestMessage("expired-1", "agent-a")
	expired.ExpiresAt = time.Now().Add(-time.Minute)
	require.NoError(t, q.Enqueue(ctx, expired))

	exhausted := spanTestMessage("exhausted-1", "agent-a")
	exhausted.MaxRetries = 1
	exhausted.DequeueCount = 1
	require.NoError(t, q.Enqueue(ctx, exhausted))

	before := countersOf(q)
	logsBefore := logs.Len() // Enqueue warns that no notification channel is registered
	msg, err := q.Dequeue(ctx, "agent-a")
	require.NoError(t, err)
	assert.Nil(t, msg)

	assert.Empty(t, tracer.GetSpansByName(SpanQueueDequeue))
	assert.Equal(t, queueCounters{
		dequeued: before.dequeued,
		expired:  before.expired + 1,
		failed:   before.failed + 1,
	}, countersOf(q))
	assert.Equal(t, QueueMessageStatusExpired, expired.Status)
	assert.Equal(t, QueueMessageStatusFailed, exhausted.Status)
	// Dequeue logs a warning for these only when persisting the status fails.
	assert.Equal(t, logsBefore, logs.Len())
}
