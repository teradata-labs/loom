// Copyright © 2026 Teradata Corporation - All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package server

import (
	"context"
	"errors"
	"fmt"
	"time"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/agent"
	"github.com/teradata-labs/loom/pkg/communication"
	"github.com/teradata-labs/loom/pkg/metaagent"
	"github.com/teradata-labs/loom/pkg/observability"
	"github.com/teradata-labs/loom/pkg/shuttle/builtin"
	"go.uber.org/zap"
)

// spawnTaskTimeout bounds a synchronous spawn task. Tool execution carries no
// timeout of its own — a tool call is bounded only by the incoming request's
// context — so without this a stuck sub-agent would hold the parent's turn open
// for as long as the request lives. Derived from the caller's context, so
// parent cancellation still propagates.
const spawnTaskTimeout = 2 * time.Minute

// SpawnSubAgent spawns a new agent as a child of the current session.
// This implements the builtin.SpawnHandler interface.
func (s *MultiAgentServer) SpawnSubAgent(ctx context.Context, req *builtin.SpawnSubAgentRequest) (*builtin.SpawnSubAgentResponse, error) {
	if req == nil {
		return nil, fmt.Errorf("spawn request cannot be nil")
	}

	// Validate required fields
	if req.ParentSessionID == "" {
		return nil, fmt.Errorf("parent session ID is required")
	}
	if req.AgentID == "" {
		return nil, fmt.Errorf("agent ID is required")
	}

	// Check registry is available
	s.mu.RLock()
	registry := s.registry
	logger := s.logger
	messageBus := s.messageBus
	s.mu.RUnlock()

	if registry == nil {
		return nil, fmt.Errorf("agent registry not configured")
	}
	if logger == nil {
		logger = zap.NewNop()
	}

	logger.Info("Spawning sub-agent",
		zap.String("parent_session", req.ParentSessionID),
		zap.String("parent_agent", req.ParentAgentID),
		zap.String("agent_id", req.AgentID),
		zap.String("workflow_id", req.WorkflowID))

	// Check spawn limits (prevent spawn bombs)
	existingSpawns := s.countSpawnedAgentsByParent(req.ParentSessionID)
	maxSpawnsPerParent := 10 // TODO: Make configurable
	if existingSpawns >= maxSpawnsPerParent {
		return nil, fmt.Errorf("spawn limit reached: parent has %d spawned agents (max: %d)", existingSpawns, maxSpawnsPerParent)
	}

	// Build full sub-agent ID with namespace (ALWAYS namespaced)
	// If workflow_id provided, use it; otherwise auto-generate namespace from parent
	namespace := req.WorkflowID
	if namespace == "" {
		// Auto-generate namespace: parent-agent-id + session-based suffix
		namespace = fmt.Sprintf("%s-spawn", req.ParentAgentID)
	}
	subAgentID := fmt.Sprintf("%s:%s", namespace, req.AgentID)

	logger.Info("Building namespaced sub-agent ID",
		zap.String("namespace", namespace),
		zap.String("agent_id", req.AgentID),
		zap.String("sub_agent_id", subAgentID))

	// IMPORTANT: Load fresh agent instance for spawned agent (not from cache)
	// This prevents concurrent Chat() calls on the same agent instance which can cause
	// issues with shared state (memory, sessions, etc.)
	if registry == nil {
		return nil, fmt.Errorf("agent registry not configured")
	}

	ag, err := registry.GetAgent(ctx, req.AgentID)
	if err != nil {
		return nil, fmt.Errorf("failed to load agent %s: %w", req.AgentID, err)
	}

	logger.Debug("Loaded fresh agent instance for spawned agent",
		zap.String("agent_id", req.AgentID),
		zap.String("sub_agent_id", subAgentID))

	// Create new session for sub-agent
	sessionID := GenerateSessionID()
	session := &agent.Session{
		ID:              sessionID,
		AgentID:         req.AgentID,
		ParentSessionID: req.ParentSessionID, // Link to parent
		CreatedAt:       time.Now(),
		UpdatedAt:       time.Now(),
		Incarnation:     time.Now().UnixNano(),
	}

	// Store session
	if err := s.sessionStore.SaveSession(ctx, session); err != nil {
		return nil, fmt.Errorf("failed to create session: %w", err)
	}

	logger.Info("Created sub-agent session",
		zap.String("session_id", sessionID),
		zap.String("sub_agent_id", subAgentID))

	// Auto-subscribe to topics if specified
	var subscribedTopics []string
	var subscriptionIDs []string
	var notifyChannels []chan struct{}

	if messageBus != nil && len(req.AutoSubscribe) > 0 {
		for _, topic := range req.AutoSubscribe {
			subscription, err := messageBus.Subscribe(ctx, subAgentID, topic, nil, 100)
			if err != nil {
				logger.Warn("Failed to auto-subscribe to topic",
					zap.String("topic", topic),
					zap.String("sub_agent_id", subAgentID),
					zap.Error(err))
				continue
			}

			// Create notification channel for event-driven wake-up
			notifyChan := make(chan struct{}, 10)
			messageBus.RegisterNotificationChannel(subscription.ID, notifyChan)

			subscribedTopics = append(subscribedTopics, topic)
			subscriptionIDs = append(subscriptionIDs, subscription.ID)
			notifyChannels = append(notifyChannels, notifyChan)

			logger.Info("Auto-subscribed spawned agent to topic",
				zap.String("sub_agent_id", subAgentID),
				zap.String("topic", topic),
				zap.String("subscription_id", subscription.ID))
		}
	}

	// Inject workflow communication context into spawned agent
	spawnCommCtx := &agent.WorkflowCommunicationContext{}

	// Add subscribed topics (pub-sub)
	if len(subscribedTopics) > 0 {
		spawnCommCtx.SubscribedTopics = subscribedTopics
	}

	// Add workflow name if provided
	if namespace != "" {
		spawnCommCtx.WorkflowName = namespace
	}

	// For spawned agents, we don't know available agents upfront
	// They'll discover via workflow or parent communication
	// TODO: Could potentially query parent's workflow context here

	ag.SetWorkflowCommunicationContext(spawnCommCtx)

	logger.Info("Injected workflow communication context into spawned agent",
		zap.String("sub_agent_id", subAgentID),
		zap.Strings("subscribed_topics", spawnCommCtx.SubscribedTopics),
		zap.String("workflow_name", spawnCommCtx.WorkflowName))

	// Create contexts for lifecycle management. Rooted in the spawning
	// request's tenant identity (not a bare Background): the turns these
	// contexts drive reach tenant-scoped stores, and the postgres HITL store
	// refuses any operation with no user id in context — which would deny
	// every held tool call on a spawned agent in microseconds with no card.
	subCtx, cancel := context.WithCancel(turnIdentityContext(ctx))      // #nosec -- intentional: background worker goroutine that must outlive request context; carries tenant identity only
	loopCtx, loopCancel := context.WithCancel(turnIdentityContext(ctx)) // #nosec -- intentional: background worker goroutine that must outlive request context; carries tenant identity only

	// Determine auto-despawn timeout (default: 15 minutes of inactivity)
	autoDespawnTimeout := 15 * time.Minute
	if timeoutStr, ok := req.Metadata["auto_despawn_minutes"]; ok {
		if minutes, err := time.ParseDuration(timeoutStr + "m"); err == nil {
			autoDespawnTimeout = minutes
		}
	}

	// Track spawned agent
	spawnedAgent := &spawnedAgentContext{
		parentSessionID:    req.ParentSessionID,
		parentAgentID:      req.ParentAgentID,
		subAgentID:         subAgentID,
		subSessionID:       sessionID,
		workflowID:         req.WorkflowID,
		agent:              ag,
		spawnedAt:          time.Now(),
		subscriptions:      subscribedTopics,
		subscriptionIDs:    subscriptionIDs,
		notifyChannels:     notifyChannels,
		metadata:           req.Metadata,
		cancelFunc:         cancel,
		loopCancelFunc:     loopCancel,
		autoDespawnTimeout: autoDespawnTimeout,
		runCtx:             loopCtx,
	}

	s.spawnedAgentsMu.Lock()
	s.spawnedAgents[sessionID] = spawnedAgent
	s.spawnedAgentsMu.Unlock()

	logger.Info("Spawned sub-agent tracked",
		zap.String("session_id", sessionID),
		zap.String("sub_agent_id", subAgentID),
		zap.Int("subscribed_topics", len(subscribedTopics)))

	// A spawn carrying a task runs it now: the sub-agent's answer is this call's
	// result (SpawnSubAgentResponse.Output), so the parent reads it where it
	// called, and no reply has to find its way back. Runs before the monitor and
	// message-loop goroutines start, so a failure returns with nothing running.
	var (
		output     string
		status     = "spawned"
		tokensUsed int64
		costUSD    float64
		durationMs int64
	)
	if req.InitialMessage != "" {
		logger.Info("Running spawned agent's initial task",
			zap.String("sub_agent_id", subAgentID),
			zap.String("session_id", sessionID),
			zap.String("message_preview", truncateString(req.InitialMessage, 50)))

		taskStart := time.Now()
		taskCtx, taskCancel := context.WithTimeout(ctx, spawnTaskTimeout)
		chatResp, chatErr := ag.Chat(taskCtx, sessionID, req.InitialMessage)
		taskCancel()
		durationMs = time.Since(taskStart).Milliseconds()

		if chatErr != nil {
			s.cleanupSpawnedAgent(sessionID, "initial task failed")
			return nil, fmt.Errorf("sub-agent %s failed its task: %w", subAgentID, chatErr)
		}

		output = chatResp.Content
		status = "completed"
		tokensUsed = int64(chatResp.Usage.TotalTokens)
		costUSD = chatResp.Usage.CostUSD

		logger.Info("Spawned agent completed its task",
			zap.String("sub_agent_id", subAgentID),
			zap.Int("output_len", len(output)),
			zap.Int64("duration_ms", durationMs))

		// A sub-agent that answered and subscribes to nothing is finished: its
		// answer is already this call's result, and there is no command to give
		// it another task. Tear it down here rather than leaving it to the idle
		// reaper — it would otherwise hold one of the parent's spawn slots for
		// fifteen minutes, so a parent delegating repeatedly would hit the
		// spawn limit for children that had all already answered. Nothing has
		// been started yet, so this is the whole teardown.
		if len(subscriptionIDs) == 0 {
			s.cleanupSpawnedAgent(sessionID, "task completed")
			logger.Info("One-shot sub-agent despawned after answering",
				zap.String("sub_agent_id", subAgentID))
			return &builtin.SpawnSubAgentResponse{
				SubAgentID: subAgentID,
				SessionID:  sessionID,
				Status:     status,
				Output:     output,
				TokensUsed: tokensUsed,
				CostUSD:    costUSD,
				DurationMs: durationMs,
			}, nil
		}
	}

	// Start background monitoring for sub-agent lifecycle. Admission closes
	// once shutdown begins; an unmonitored spawn would outlive its lifecycle
	// management, so a spawn racing shutdown fails cleanly instead.
	if !s.goWorker("spawned-agent-monitor", func() {
		s.monitorSpawnedAgent(subCtx, sessionID)
	}) {
		s.cleanupSpawnedAgent(sessionID, "server shutting down")
		return nil, fmt.Errorf("cannot spawn sub-agent %s: server is shutting down", subAgentID)
	}

	// Start background message processing loop (active agent)
	if len(subscriptionIDs) > 0 {
		if s.goWorker("spawned-agent-loop", func() {
			s.runSpawnedAgentLoop(loopCtx, spawnedAgent)
		}) {
			logger.Info("Started background message processing loop for spawned agent",
				zap.String("sub_agent_id", subAgentID),
				zap.Int("subscriptions", len(subscriptionIDs)))
		}
	}

	// Build response
	resp := &builtin.SpawnSubAgentResponse{
		SubAgentID:       subAgentID,
		SessionID:        sessionID,
		Status:           status,
		SubscribedTopics: subscribedTopics,
		Output:           output,
		TokensUsed:       tokensUsed,
		CostUSD:          costUSD,
		DurationMs:       durationMs,
	}

	logger.Info("Sub-agent spawn complete",
		zap.String("sub_agent_id", subAgentID),
		zap.String("session_id", sessionID),
		zap.Int("subscribed_topics", len(subscribedTopics)))

	return resp, nil
}

// countSpawnedAgentsByParent counts how many agents a parent has spawned
func (s *MultiAgentServer) countSpawnedAgentsByParent(parentSessionID string) int {
	s.spawnedAgentsMu.RLock()
	defer s.spawnedAgentsMu.RUnlock()

	count := 0
	for _, spawned := range s.spawnedAgents {
		if spawned.parentSessionID == parentSessionID {
			count++
		}
	}
	return count
}

// monitorSpawnedAgent monitors a spawned agent's lifecycle and cleans up when done
func (s *MultiAgentServer) monitorSpawnedAgent(ctx context.Context, sessionID string) {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()

	logger := s.logger
	if logger == nil {
		logger = zap.NewNop()
	}

	for {
		select {
		case <-ctx.Done():
			// Context canceled (parent shutdown)
			logger.Info("Spawned agent monitor canceled",
				zap.String("session_id", sessionID))
			s.cleanupSpawnedAgent(sessionID, "parent context canceled")
			return

		case <-ticker.C:
			// Check if session is still active
			session, err := s.sessionStore.LoadSession(ctx, sessionID)
			if err != nil {
				logger.Warn("Failed to get spawned agent session",
					zap.String("session_id", sessionID),
					zap.Error(err))
				continue
			}

			// Get agent context to check auto-despawn timeout
			s.spawnedAgentsMu.RLock()
			spawned, exists := s.spawnedAgents[sessionID]
			s.spawnedAgentsMu.RUnlock()

			if !exists {
				// Agent was already cleaned up
				return
			}

			// Check if session expired (exceeded auto-despawn timeout)
			timeout := spawned.autoDespawnTimeout
			if time.Since(session.UpdatedAt) > timeout {
				logger.Info("Spawned agent auto-despawn triggered",
					zap.String("session_id", sessionID),
					zap.String("sub_agent_id", spawned.subAgentID),
					zap.Duration("idle_time", time.Since(session.UpdatedAt)),
					zap.Duration("timeout", timeout))
				s.cleanupSpawnedAgent(sessionID, "auto-despawn: inactivity timeout")
				return
			}
		}
	}
}

// DespawnSubAgent terminates a spawned sub-agent.
// This implements the builtin.DespawnHandler interface.
func (s *MultiAgentServer) DespawnSubAgent(ctx context.Context, req *builtin.DespawnSubAgentRequest) (*builtin.DespawnSubAgentResponse, error) {
	if req == nil {
		return nil, fmt.Errorf("despawn request cannot be nil")
	}
	if req.SubAgentID == "" {
		return nil, fmt.Errorf("sub_agent_id is required")
	}

	logger := s.logger
	if logger == nil {
		logger = zap.NewNop()
	}

	logger.Info("Despawning sub-agent",
		zap.String("parent_session", req.ParentSessionID),
		zap.String("sub_agent_id", req.SubAgentID),
		zap.String("reason", req.Reason))

	// Find the spawned agent by sub-agent ID
	s.spawnedAgentsMu.Lock()
	var targetSessionID string
	for sessionID, spawned := range s.spawnedAgents {
		if spawned.subAgentID == req.SubAgentID && spawned.parentSessionID == req.ParentSessionID {
			targetSessionID = sessionID
			break
		}
	}
	s.spawnedAgentsMu.Unlock()

	if targetSessionID == "" {
		logger.Warn("Sub-agent not found for despawn",
			zap.String("sub_agent_id", req.SubAgentID),
			zap.String("parent_session", req.ParentSessionID))
		return &builtin.DespawnSubAgentResponse{
			SubAgentID: req.SubAgentID,
			SessionID:  "",
			Status:     "not_found",
		}, nil
	}

	// Clean up the spawned agent
	reason := req.Reason
	if reason == "" {
		reason = "despawned by parent"
	}
	s.cleanupSpawnedAgent(targetSessionID, reason)

	logger.Info("Sub-agent despawned successfully",
		zap.String("sub_agent_id", req.SubAgentID),
		zap.String("session_id", targetSessionID))

	return &builtin.DespawnSubAgentResponse{
		SubAgentID: req.SubAgentID,
		SessionID:  targetSessionID,
		Status:     "despawned",
	}, nil
}

// cleanupSpawnedAgent removes a spawned agent from tracking and cleans up resources
func (s *MultiAgentServer) cleanupSpawnedAgent(sessionID string, reason string) {
	s.spawnedAgentsMu.Lock()
	spawned, exists := s.spawnedAgents[sessionID]
	if !exists {
		s.spawnedAgentsMu.Unlock()
		return
	}
	delete(s.spawnedAgents, sessionID)
	s.spawnedAgentsMu.Unlock()

	logger := s.logger
	if logger == nil {
		logger = zap.NewNop()
	}

	logger.Info("Cleaning up spawned agent",
		zap.String("session_id", sessionID),
		zap.String("sub_agent_id", spawned.subAgentID),
		zap.String("reason", reason))

	// Cancel background message processing loop
	if spawned.loopCancelFunc != nil {
		spawned.loopCancelFunc()
	}

	// Cancel session monitoring context
	if spawned.cancelFunc != nil {
		spawned.cancelFunc()
	}

	// Close notification channels
	for _, notifyChan := range spawned.notifyChannels {
		close(notifyChan)
	}

	// Unsubscribe from topics using subscription IDs
	if s.messageBus != nil {
		for _, subID := range spawned.subscriptionIDs {
			err := s.messageBus.Unsubscribe(context.Background(), subID)
			if err != nil {
				logger.Warn("Failed to unsubscribe spawned agent",
					zap.String("subscription_id", subID),
					zap.Error(err))
			} else {
				logger.Debug("Unsubscribed spawned agent",
					zap.String("sub_agent_id", spawned.subAgentID),
					zap.String("subscription_id", subID))
			}
		}
	}

	logger.Info("Spawned agent cleanup complete",
		zap.String("session_id", sessionID),
		zap.String("sub_agent_id", spawned.subAgentID))
}

// cleanupSpawnedAgentsByParent cleans up all spawned agents for a parent session
func (s *MultiAgentServer) cleanupSpawnedAgentsByParent(parentSessionID string) {
	s.spawnedAgentsMu.Lock()
	var toCleanup []string
	for sessionID, spawned := range s.spawnedAgents {
		if spawned.parentSessionID == parentSessionID {
			toCleanup = append(toCleanup, sessionID)
		}
	}
	s.spawnedAgentsMu.Unlock()

	logger := s.logger
	if logger == nil {
		logger = zap.NewNop()
	}

	if len(toCleanup) > 0 {
		logger.Info("Cleaning up spawned agents for parent",
			zap.String("parent_session", parentSessionID),
			zap.Int("spawned_count", len(toCleanup)))

		for _, sessionID := range toCleanup {
			s.cleanupSpawnedAgent(sessionID, "parent session ended")
		}
	}
}

// truncateString truncates a string to maxLen characters
func truncateString(s string, maxLen int) string {
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen] + "..."
}

// runSpawnedAgentLoop runs a background loop that processes messages from subscribed topics.
// This makes spawned agents "active" - they wake up when messages arrive and respond.
func (s *MultiAgentServer) runSpawnedAgentLoop(ctx context.Context, spawned *spawnedAgentContext) {
	logger := s.logger
	if logger == nil {
		logger = zap.NewNop()
	}

	logger.Info("Starting spawned agent message processing loop",
		zap.String("agent", spawned.subAgentID),
		zap.String("session", spawned.subSessionID),
		zap.Int("subscriptions", len(spawned.subscriptionIDs)))

	// Process messages from all subscriptions
	for {
		select {
		case <-ctx.Done():
			logger.Info("Spawned agent loop terminated",
				zap.String("agent", spawned.subAgentID))
			return

		default:
			// Wait for message notifications from any subscription
			// Use a select with all notification channels
			if len(spawned.notifyChannels) == 0 {
				return
			}

			// For simplicity, handle single subscription first
			// TODO: Support multiple subscriptions with dynamic select
			notifyChan := spawned.notifyChannels[0]

			select {
			case <-ctx.Done():
				return
			case <-notifyChan:
				// Message available! Process all pending messages
				s.processSpawnedAgentMessages(ctx, spawned)
			case <-time.After(1 * time.Second):
				// Periodic check for context cancellation
				continue
			}
		}
	}
}

// processSpawnedAgentMessages drains and processes all pending messages for a spawned agent
func (s *MultiAgentServer) processSpawnedAgentMessages(ctx context.Context, spawned *spawnedAgentContext) {
	logger := s.logger
	if logger == nil {
		logger = zap.NewNop()
	}

	// Get subscriptions for this agent
	subscriptions := s.messageBus.GetSubscriptionsByAgent(spawned.subAgentID)
	if len(subscriptions) == 0 {
		return
	}

	// Drain all pending messages from all subscriptions
	var messages []*BusMessage
	for _, sub := range subscriptions {
		// Non-blocking drain
		for {
			select {
			case msg := <-sub.Channel:
				messages = append(messages, &BusMessage{
					msg:   msg,
					topic: sub.Topic,
				})
			default:
				goto nextSubscription
			}
		}
	nextSubscription:
	}

	if len(messages) == 0 {
		return
	}

	logger.Debug("Spawned agent processing messages",
		zap.String("agent", spawned.subAgentID),
		zap.Int("message_count", len(messages)))

	// Process each message
	for i, busMsg := range messages {
		// A stopping agent must not start another turn (#540).
		if ctx.Err() != nil {
			logSpawnedBatchDropped(logger, spawned, messages[i:])
			return
		}
		msg := busMsg.msg

		// Skip messages from self
		if msg.FromAgent == spawned.subAgentID {
			continue
		}

		// An error reply is not a prompt. Running it would make every other
		// spawned agent on the topic answer it, and when the LLM is down
		// those turns fail too and publish error replies of their own, so a
		// single failure would loop between the agents. Only the reserved
		// marker counts: callers set free-form metadata, and a message with
		// an ordinary "error" key is a prompt like any other.
		if isSpawnedErrorReply(msg) {
			logger.Debug("Spawned agent skipped an error reply",
				zap.String("agent", spawned.subAgentID),
				zap.String("from", msg.FromAgent),
				zap.String("message_id", msg.Id))
			continue
		}

		// Extract message content
		var content string
		if msg.Payload != nil {
			if value := msg.Payload.GetValue(); value != nil {
				content = string(value)
			} else if ref := msg.Payload.GetReference(); ref != nil {
				content = fmt.Sprintf("[Reference: %s]", ref.Id)
			}
		}

		if content == "" {
			continue
		}

		logger.Info("Spawned agent received message",
			zap.String("agent", spawned.subAgentID),
			zap.String("from", msg.FromAgent),
			zap.String("topic", msg.Topic),
			zap.String("message_preview", truncateString(content, 50)))

		// Call agent.Chat() to process the message with timeout
		logger.Info("Calling agent.Chat() for spawned agent",
			zap.String("agent", spawned.subAgentID),
			zap.String("session", spawned.subSessionID))

		resp, err := s.chatSpawnedAgent(ctx, spawned, msg, content, logger)
		if err != nil {
			if ctx.Err() != nil {
				// The spawned agent is stopping; the rest of the batch would
				// only fail the same way (#540).
				logSpawnedBatchDropped(logger, spawned, messages[i+1:])
				return
			}
			continue
		}

		logger.Info("agent.Chat() returned successfully",
			zap.String("agent", spawned.subAgentID),
			zap.Int("response_len", len(resp.Content)))

		// Publish response back to the same topic
		responseMsg := &loomv1.BusMessage{
			Id:        fmt.Sprintf("%s-response-%d", msg.Id, time.Now().UnixNano()),
			Topic:     msg.Topic,
			FromAgent: spawned.subAgentID,
			Payload: &loomv1.MessagePayload{
				Data: &loomv1.MessagePayload_Value{
					Value: []byte(resp.Content),
				},
			},
			Metadata:  map[string]string{"in_reply_to": msg.Id},
			Timestamp: time.Now().UnixMilli(),
		}

		delivered, dropped, err := s.messageBus.Publish(ctx, msg.Topic, responseMsg)
		if err != nil {
			logger.Warn("Spawned agent failed to publish response",
				zap.String("agent", spawned.subAgentID),
				zap.String("topic", msg.Topic),
				zap.Error(err))
			continue
		}

		logger.Info("Spawned agent published response",
			zap.String("agent", spawned.subAgentID),
			zap.String("topic", msg.Topic),
			zap.Int("delivered", delivered),
			zap.Int("dropped", dropped),
			zap.String("response_preview", truncateString(resp.Content, 50)))

		// Emit SSE event for real-time visibility (if parent session has progress multiplexer)
		s.emitPubSubEvent(spawned.parentSessionID, &PubSubEvent{
			Type:      "agent_message",
			Topic:     msg.Topic,
			FromAgent: spawned.subAgentID,
			ToAgents:  delivered,
			Content:   resp.Content,
			Timestamp: time.Now(),
		})
	}
}

// spawnedChatTimeout bounds one spawned-agent turn for a bus message. It
// starts once the session and an LLM slot are held, so time spent waiting for
// them does not count against the turn.
const spawnedChatTimeout = 2 * time.Minute

// spawnedSlotTimeout bounds the wait for an LLM concurrency slot, as at the
// other injection sites. Spawned-agent turns share llm.concurrency_limit with
// coordinator and sub-agent turns; when the slots stay taken, the message is
// answered with a not_delivered error reply instead of waiting in silence.
// A variable so tests can shorten it.
var spawnedSlotTimeout = 30 * time.Second

// spawnedErrorMetadataKey carries an error reply's outcome (failed or
// not_delivered).
const spawnedErrorMetadataKey = "error"

// spawnedErrorReplyMetadataKey marks a message as an error reply, with the
// value "true". Spawned agents do not run such messages as prompts. The key is
// reserved so that no caller's own metadata sets it by accident.
const spawnedErrorReplyMetadataKey = communication.ErrorReplyMetadataKey

// isSpawnedErrorReply reports whether msg is an error reply from a spawned
// agent: it carries the reserved marker and replies to a message.
func isSpawnedErrorReply(msg *loomv1.BusMessage) bool {
	md := msg.GetMetadata()
	return md[spawnedErrorReplyMetadataKey] != "" && md["in_reply_to"] != ""
}

// Outcomes of one bus message handed to a spawned agent, recorded on the
// spawned_agent.message span and in the logs.
const (
	spawnedOutcomeReplied      = "replied"
	spawnedOutcomeParked       = "parked"
	spawnedOutcomeNotDelivered = "not_delivered"
	spawnedOutcomeFailed       = "failed"
	spawnedOutcomeCancelled    = "cancelled"
)

// chatSpawnedAgent runs the spawned agent's turn for one bus message.
//
// It does not add a retry layer of its own: the agent already retries a
// failing LLM call, and the rate limiter retries 429 and 5xx responses. The one
// failure those layers cannot absorb, a busy session, is waited out by
// chatInjectedResponse, which offers the prompt again only while Chat refuses
// it before touching the conversation. A turn is therefore never run twice, so
// the user message is stored once and tools are not run again.
//
// Bus messages are not persisted, so a message that still fails is answered
// with an error reply published to the message's topic, where every
// subscriber (including the sender) sees it (in_reply_to the message, metadata
// "error" and "loom.error_reply"), instead of being dropped silently (#532). A turn parked for a human
// decision is not a failure and gets no error reply; nothing publishes its
// result to the bus if it is resumed later.
func (s *MultiAgentServer) chatSpawnedAgent(
	ctx context.Context,
	spawned *spawnedAgentContext,
	msg *loomv1.BusMessage,
	content string,
	logger *zap.Logger,
) (*agent.Response, error) {
	s.mu.RLock()
	tracer := s.tracer
	s.mu.RUnlock()
	var span *observability.Span
	if tracer != nil {
		ctx, span = tracer.StartSpan(ctx, "spawned_agent.message",
			observability.WithAttribute("agent.id", spawned.subAgentID),
			observability.WithAttribute(observability.AttrSessionID, spawned.subSessionID),
			observability.WithAttribute("message.id", msg.Id),
			observability.WithAttribute("message.from", msg.FromAgent),
		)
		defer tracer.EndSpan(span)
	}

	resp, err := s.chatInjectedTimed(ctx, ctx, spawnedChatTimeout, spawned.agent, spawned.subSessionID, content, spawnedSlotTimeout)

	outcome := spawnedChatOutcome(ctx, err)
	if span != nil {
		span.SetAttribute("spawned_agent.outcome", outcome)
		// Parked and cancelled turns are expected outcomes, logged at INFO;
		// only a turn that failed or never ran is a span error.
		if outcome == spawnedOutcomeFailed || outcome == spawnedOutcomeNotDelivered {
			span.RecordError(err)
		}
	}

	fields := []zap.Field{
		zap.String("agent", spawned.subAgentID),
		zap.String("from", msg.FromAgent),
		zap.String("message_id", msg.Id),
		zap.String("outcome", outcome),
		zap.Error(err),
	}
	switch outcome {
	case spawnedOutcomeReplied:
		return resp, nil
	case spawnedOutcomeParked:
		logger.Info("Spawned agent turn parked for a human decision; no reply is sent", fields...)
	case spawnedOutcomeCancelled:
		logger.Info("Spawned agent stopped before finishing the message", fields...)
	default:
		logger.Error("Spawned agent could not process message; sending an error reply", fields...)
		s.publishSpawnedErrorReply(ctx, spawned, msg, outcome, logger)
	}
	return nil, err
}

// spawnedChatOutcome classifies the result of a spawned-agent turn.
func spawnedChatOutcome(ctx context.Context, err error) string {
	var turnParked *agent.TurnParkedError
	var sessionParked *agent.SessionParkedError
	switch {
	case err == nil:
		return spawnedOutcomeReplied
	case errors.As(err, &turnParked):
		return spawnedOutcomeParked
	case ctx.Err() != nil:
		return spawnedOutcomeCancelled
	case injectNotDelivered(err), errors.As(err, &sessionParked):
		// A parked session refuses the prompt before it reaches the
		// conversation, like a session that stayed busy.
		return spawnedOutcomeNotDelivered
	default:
		return spawnedOutcomeFailed
	}
}

// publishSpawnedErrorReply publishes, to the topic the message came from, that
// the message was not processed; every subscriber of the topic receives it,
// not only the sender. The payload names the outcome but not the error text, which can carry
// provider details and goes to every subscriber of the topic; the error is in
// the server log under the message ID.
func (s *MultiAgentServer) publishSpawnedErrorReply(ctx context.Context, spawned *spawnedAgentContext, msg *loomv1.BusMessage, outcome string, logger *zap.Logger) {
	content := fmt.Sprintf("[ERROR] %s could not process message %s (%s)", spawned.subAgentID, msg.Id, outcome)
	reply := &loomv1.BusMessage{
		Id:        fmt.Sprintf("%s-error-%d", msg.Id, time.Now().UnixNano()),
		Topic:     msg.Topic,
		FromAgent: spawned.subAgentID,
		Payload: &loomv1.MessagePayload{
			Data: &loomv1.MessagePayload_Value{
				Value: []byte(content),
			},
		},
		Metadata: map[string]string{
			"in_reply_to":                msg.Id,
			spawnedErrorMetadataKey:      outcome,
			spawnedErrorReplyMetadataKey: "true",
		},
		Timestamp: time.Now().UnixMilli(),
	}
	delivered, dropped, err := s.messageBus.Publish(ctx, msg.Topic, reply)
	if err != nil {
		logger.Error("Spawned agent failed to publish error reply; message is lost",
			zap.String("agent", spawned.subAgentID),
			zap.String("message_id", msg.Id),
			zap.Error(err))
		return
	}
	if delivered == 0 || dropped > 0 {
		logger.Warn("Spawned agent error reply did not reach every subscriber",
			zap.String("agent", spawned.subAgentID),
			zap.String("message_id", msg.Id),
			zap.Int("delivered", delivered),
			zap.Int("dropped", dropped))
	}
	// Same visibility in the parent session as a successful reply.
	s.emitPubSubEvent(spawned.parentSessionID, &PubSubEvent{
		Type:      "agent_message",
		Topic:     msg.Topic,
		FromAgent: spawned.subAgentID,
		ToAgents:  delivered,
		Content:   content,
		Timestamp: time.Now(),
	})
}

// logSpawnedBatchDropped records the messages a stopping spawned agent leaves
// unprocessed. Bus messages are not persisted, so they are gone after this.
func logSpawnedBatchDropped(logger *zap.Logger, spawned *spawnedAgentContext, rest []*BusMessage) {
	ids := make([]string, 0, len(rest))
	for _, m := range rest {
		if m.msg.FromAgent != spawned.subAgentID {
			ids = append(ids, m.msg.Id)
		}
	}
	if len(ids) == 0 {
		return
	}
	logger.Info("Spawned agent stopped; unprocessed messages dropped",
		zap.String("agent", spawned.subAgentID),
		zap.Strings("message_ids", ids))
}

// BusMessage wraps a bus message with its topic for processing
type BusMessage struct {
	msg   *loomv1.BusMessage
	topic string
}

// PubSubEvent represents a pub/sub message event for SSE streaming
type PubSubEvent struct {
	Type      string    // "agent_message"
	Topic     string    // Topic name
	FromAgent string    // Agent ID that sent the message
	ToAgents  int       // Number of agents that received the message
	Content   string    // Message content
	Timestamp time.Time // When the message was published
}

// emitPubSubEvent emits a pub/sub event to the SSE stream if available
func (s *MultiAgentServer) emitPubSubEvent(sessionID string, event *PubSubEvent) {
	s.mu.RLock()
	pm, ok := s.progressMultiplexers[sessionID]
	s.mu.RUnlock()

	if !ok || pm == nil {
		// No progress multiplexer for this session
		return
	}

	// Emit event to progress multiplexer for SSE stream
	pm.Emit(&metaagent.ProgressEvent{
		Type:      "pub_sub_message", // Custom event type
		Timestamp: event.Timestamp,
		Message:   fmt.Sprintf("💬 %s → %s", event.FromAgent, event.Topic),
		Details: map[string]interface{}{
			"from_agent":   event.FromAgent,
			"topic":        event.Topic,
			"delivered_to": event.ToAgents,
			"content":      truncateString(event.Content, 150),
		},
	})
}

// ListAvailableAgents returns the agents currently registered in this server
// that are available to spawn as sub-agents.
func (s *MultiAgentServer) ListAvailableAgents(_ context.Context, _ *builtin.ListAvailableAgentsRequest) (*builtin.ListAvailableAgentsResponse, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	var result []builtin.AvailableAgentInfo
	for id, ag := range s.agents {
		var tools []string
		for _, t := range ag.RegisteredTools() {
			tools = append(tools, t.Name())
		}
		result = append(result, builtin.AvailableAgentInfo{
			ID:          id,
			Name:        ag.GetName(),
			Description: ag.GetDescription(),
			Tools:       tools,
			Source:      "config",
		})
	}

	return &builtin.ListAvailableAgentsResponse{Agents: result}, nil
}
