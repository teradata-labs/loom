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
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/agent"
	"github.com/teradata-labs/loom/pkg/communication"
	llmtypes "github.com/teradata-labs/loom/pkg/llm/types"
	"github.com/teradata-labs/loom/pkg/observability"
	"github.com/teradata-labs/loom/pkg/shuttle"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// A turn refused because its session is busy reaches a gRPC client as
// Unavailable — retry shortly — and is never cached as an outcome.
func TestABusySessionIsUnavailableToAClient(t *testing.T) {
	busy := fmt.Errorf("turn: %w", &agent.SessionBusyError{SessionID: "s", Holder: "h"})
	err := wrapAgentError(busy)
	if status.Code(err) != codes.Unavailable {
		t.Fatalf("a busy session reached the client as %v, want Unavailable", status.Code(err))
	}
	if !isTransientOutcome(err) {
		t.Fatal("a busy session's refusal must not be cached as an outcome")
	}
}

// A queued message handed to a busy session is not lost: it goes back to the
// queue and is delivered again. One the session heard is settled.
func TestAQueuedMessageForABusySessionIsDeliveredAgain(t *testing.T) {
	q, err := communication.NewMessageQueue(":memory:", nil, zaptest.NewLogger(t))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = q.Close() }()
	ctx := context.Background()
	send := func() {
		if err := q.Enqueue(ctx, &communication.QueueMessage{ToAgent: "coord", FromAgent: "sub", MessageType: "result",
			Payload: &loomv1.MessagePayload{Data: &loomv1.MessagePayload_Value{Value: []byte("done")}}, MaxRetries: 3}); err != nil {
			t.Fatal(err)
		}
	}

	send()
	first, err := q.Dequeue(ctx, "coord")
	if err != nil || first == nil {
		t.Fatalf("dequeue: %v %v", first, err)
	}
	settleQueued(ctx, q, zaptest.NewLogger(t), first.ID, agent.ErrSessionBusy)
	again, err := q.Dequeue(ctx, "coord")
	if err != nil || again == nil || again.ID != first.ID {
		t.Fatalf("the message for a busy session was lost: %v %v", again, err)
	}

	settleQueued(ctx, q, zaptest.NewLogger(t), again.ID, nil)
	if next, _ := q.Dequeue(ctx, "coord"); next != nil {
		t.Fatalf("a message the session heard was delivered again: %v", next)
	}
}

// A busy bounce is not a delivery attempt: the session never heard the
// message, so the bounce must not spend the queue's retry budget. A reply
// bounced more often than the budget allows is still delivered once the
// session is free.
func TestABusyBounceDoesNotSpendTheRetryBudget(t *testing.T) {
	logger := zaptest.NewLogger(t)
	q, err := communication.NewMessageQueue(":memory:", nil, logger)
	require.NoError(t, err)
	t.Cleanup(func() { _ = q.Close() })
	ctx := context.Background()
	require.NoError(t, q.Enqueue(ctx, &communication.QueueMessage{ID: "reply", ToAgent: "coord", FromAgent: "sub",
		MessageType: "result", MaxRetries: 3,
		Payload: &loomv1.MessagePayload{Data: &loomv1.MessagePayload_Value{Value: []byte("done")}}}))

	busy := fmt.Errorf("%w: %w", errInjectNotDelivered, &agent.SessionBusyError{SessionID: "s", Holder: "h"})
	for bounce := 1; bounce <= 10; bounce++ {
		msg, err := q.Dequeue(ctx, "coord")
		require.NoError(t, err)
		require.NotNil(t, msg, "the reply was dropped after %d busy bounces", bounce-1)
		settleQueued(ctx, q, logger, msg.ID, busy)
	}

	msg, err := q.Dequeue(ctx, "coord")
	require.NoError(t, err)
	require.NotNil(t, msg, "the reply was dropped after ten busy bounces")
	assert.Equal(t, int32(1), msg.DequeueCount, "busy bounces were counted as delivery attempts")
	settleQueued(ctx, q, logger, msg.ID, nil)
	next, err := q.Dequeue(ctx, "coord")
	require.NoError(t, err)
	assert.Nil(t, next, "a message the session heard was delivered again")
}

// busyLLM records the last message of every turn it is asked to run.
type busyLLM struct {
	mu      sync.Mutex
	prompts []string
}

func (l *busyLLM) Chat(_ context.Context, messages []llmtypes.Message, _ []shuttle.Tool) (*llmtypes.LLMResponse, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.prompts = append(l.prompts, messages[len(messages)-1].Content)
	return &llmtypes.LLMResponse{Content: "ok", StopReason: "end_turn"}, nil
}
func (l *busyLLM) Name() string  { return "busy-test" }
func (l *busyLLM) Model() string { return "busy-test-v1" }

// saw counts the turns whose last message contains substr.
func (l *busyLLM) saw(substr string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	n := 0
	for _, p := range l.prompts {
		if strings.Contains(p, substr) {
			n++
		}
	}
	return n
}

// busySessionRig is an agent over a session store that can refuse a turn as
// busy, and a server to inject messages with.
type busySessionRig struct {
	store *agent.SessionStore
	llm   *busyLLM
	ag    *agent.Agent
	srv   *MultiAgentServer
}

func newBusySessionRig(t *testing.T) *busySessionRig {
	t.Helper()
	store, err := agent.NewSessionStore(filepath.Join(t.TempDir(), "busy.db"), observability.NewNoOpTracer())
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	llm := &busyLLM{}
	ag := agent.NewAgent(&mockBackend{}, llm, agent.WithName("worker"),
		agent.WithMemory(agent.NewMemoryWithStore(store)))
	srv := setupBroadcastTestServer(t, map[string]*agent.Agent{"worker": ag}, nil)
	srv.injectBusy = injectBusyPolicy{initial: 10 * time.Millisecond, max: 20 * time.Millisecond, total: 10 * time.Second}
	return &busySessionRig{store: store, llm: llm, ag: ag, srv: srv}
}

// hold claims sessionID for another turn, as a person's own turn in the
// session would, and returns how to end that turn.
func (r *busySessionRig) hold(t *testing.T, sessionID string) (free func()) {
	t.Helper()
	ctx := context.Background()
	require.NoError(t, r.store.SaveSession(ctx, &agent.Session{
		ID: sessionID, AgentID: "worker", CreatedAt: time.Now(), UpdatedAt: time.Now()}))
	claim, err := r.store.TakeTurn(ctx, sessionID, "another-turn", "", time.Now().Add(-time.Hour))
	require.NoError(t, err)
	require.True(t, claim.Taken, "the session could not be made busy")
	var once sync.Once
	return func() {
		once.Do(func() { assert.NoError(t, r.store.EndTurn(ctx, sessionID, "another-turn")) })
	}
}

// An injected message waits out a session busy with another turn and is
// delivered exactly once when it is free.
func TestChatInjected_WaitsOutABusySession(t *testing.T) {
	rig := newBusySessionRig(t)
	free := rig.hold(t, "s-wait")
	time.AfterFunc(200*time.Millisecond, free)

	ctx := context.Background()
	err := rig.srv.chatInjected(ctx, ctx, rig.ag, "s-wait", "[MESSAGE FROM coordinator]: result", time.Second)
	require.NoError(t, err, "the injection must be delivered once the session is free")
	assert.Equal(t, 1, rig.llm.saw("result"), "the message must reach the session exactly once")
}

// A session that stays busy past the wait is reported as not delivered, and
// no turn ran.
func TestChatInjected_GivesUpWithoutRunningTheTurn(t *testing.T) {
	rig := newBusySessionRig(t)
	rig.srv.injectBusy.total = 100 * time.Millisecond
	free := rig.hold(t, "s-give-up")
	defer free()

	ctx := context.Background()
	err := rig.srv.chatInjected(ctx, ctx, rig.ag, "s-give-up", "[MESSAGE FROM coordinator]: result", time.Second)
	require.Error(t, err)
	assert.True(t, injectNotDelivered(err), "a message that never reached the session must say so: %v", err)
	assert.ErrorIs(t, err, agent.ErrSessionBusy, "the cause must stay in the chain")
	assert.Zero(t, rig.llm.saw("result"), "a refused injection ran a turn")
}

// Waiting for a busy session holds no LLM concurrency slot: with a limit of
// one, another agent's call still gets the slot while the injection waits.
func TestWaitingOnABusySessionHoldsNoLLMSlot(t *testing.T) {
	rig := newBusySessionRig(t)
	rig.srv.SetLLMConcurrencyLimit(1)
	free := rig.hold(t, "s-slot")

	ctx := context.Background()
	done := make(chan error, 1)
	go func() {
		done <- rig.srv.chatInjected(ctx, ctx, rig.ag, "s-slot", "[MESSAGE FROM coordinator]: result", time.Second)
	}()

	// Every probe while the injection waits must get the only slot at once.
	for probe := 0; probe < 20; probe++ {
		release, err := rig.srv.acquireLLMSlot(ctx, 500*time.Millisecond)
		require.NoError(t, err, "an injection waiting on a busy session held the only LLM slot")
		release()
		time.Sleep(5 * time.Millisecond)
	}
	free()
	select {
	case err := <-done:
		require.NoError(t, err, "the injection must be delivered once the session is free")
	case <-time.After(10 * time.Second):
		t.Fatal("the injection was never delivered")
	}
}

// A workflow sub-agent whose session is busy does not strand the messages it
// dequeued: they go back to the queue and are delivered once the session is
// free.
func TestAWorkflowSubAgentKeepsItsMessagesWhileItsSessionIsBusy(t *testing.T) {
	rig := newBusySessionRig(t)
	rig.srv.injectBusy.total = 300 * time.Millisecond
	free := rig.hold(t, "s-workflow")

	ctx, stop := context.WithCancel(context.Background())
	notify := make(chan struct{}, 1)
	exited := make(chan struct{})
	go func() {
		defer close(exited)
		rig.srv.runWorkflowSubAgent(ctx, rig.ag, "worker", "coord-session:worker", "s-workflow", "wf", notify)
	}()
	t.Cleanup(func() { stop(); <-exited })

	require.NoError(t, rig.srv.messageQueue.Enqueue(ctx, &communication.QueueMessage{ID: "task-1", ToAgent: "worker",
		FromAgent: "coordinator", MessageType: "task", MaxRetries: 3,
		Payload: &loomv1.MessagePayload{Data: &loomv1.MessagePayload_Value{Value: []byte("task: count the rows")}}}))
	// The queue monitor's part: tell the worker while a message is pending.
	renotify := func() {
		if rig.srv.messageQueue.GetQueueDepth("worker") > 0 {
			select {
			case notify <- struct{}{}:
			default:
			}
		}
	}

	// Bounce once on the busy session, then free it.
	renotify()
	require.Eventually(t, func() bool { return rig.srv.messageQueue.GetQueueDepth("worker") == 0 },
		5*time.Second, time.Millisecond, "the worker never took the message")
	require.Eventually(t, func() bool { return rig.srv.messageQueue.GetQueueDepth("worker") == 1 },
		5*time.Second, 10*time.Millisecond, "the message dequeued for a busy session was not put back")
	assert.Zero(t, rig.llm.saw("count the rows"), "the message reached a session another turn was driving")
	free()

	require.Eventually(t, func() bool { renotify(); return rig.llm.saw("count the rows") == 1 },
		10*time.Second, 20*time.Millisecond, "the message was lost while the session was busy")
	require.Eventually(t, func() bool {
		next, err := rig.srv.messageQueue.Dequeue(ctx, "worker")
		return err == nil && next == nil && rig.srv.messageQueue.GetQueueDepth("worker") == 0
	}, 5*time.Second, 20*time.Millisecond, "the delivered message is still queued")
}

// A spawned agent whose session is busy does not drop the bus message it
// read: a bus message cannot be put back, so the agent waits for the session
// and answers once it is free.
func TestASpawnedAgentWaitsOutABusySession(t *testing.T) {
	rig := newBusySessionRig(t)
	ctx := context.Background()
	sub, err := rig.srv.messageBus.Subscribe(ctx, "worker", "findings", nil, 8)
	require.NoError(t, err)
	_, _, err = rig.srv.messageBus.Publish(ctx, "findings", &loomv1.BusMessage{Id: "m1", Topic: "findings",
		FromAgent: "peer", Payload: &loomv1.MessagePayload{Data: &loomv1.MessagePayload_Value{Value: []byte("finding: 42 rows")}}})
	require.NoError(t, err)
	require.Eventually(t, func() bool { return len(sub.Channel) == 1 }, 5*time.Second, 5*time.Millisecond)

	free := rig.hold(t, "s-spawned")
	time.AfterFunc(200*time.Millisecond, free)
	rig.srv.processSpawnedAgentMessages(ctx, &spawnedAgentContext{
		subAgentID: "worker", subSessionID: "s-spawned", agent: rig.ag, runCtx: ctx})

	assert.Equal(t, 1, rig.llm.saw("42 rows"), "the bus message was dropped because the session was busy")
}
