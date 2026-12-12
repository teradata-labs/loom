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
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/internal/version"
	"github.com/teradata-labs/loom/pkg/agent"
	"github.com/teradata-labs/loom/pkg/artifacts"
	"github.com/teradata-labs/loom/pkg/evals"
	"github.com/teradata-labs/loom/pkg/evals/judges"
	"github.com/teradata-labs/loom/pkg/llm/factory"
	"github.com/teradata-labs/loom/pkg/observability"
	"github.com/teradata-labs/loom/pkg/shuttle"
	"github.com/teradata-labs/loom/pkg/shuttle/builtin"
	"github.com/teradata-labs/loom/pkg/shuttle/metadata"
	"github.com/teradata-labs/loom/pkg/types"
	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/structpb"
)

const (
	// DefaultProgressBufferSize is the default buffer size for progress event channels
	DefaultProgressBufferSize = 10
)

// Server implements the LoomService gRPC server.
type Server struct {
	loomv1.UnimplementedLoomServiceServer

	agent              *agent.Agent
	sessionStore       agent.SessionStorage
	factory            *factory.ProviderFactory
	modelRegistry      *factory.ModelRegistry
	providerPool       map[string]agent.LLMProvider // name → provider
	activeProviderName string                       // currently active pool provider
	evalStore          *evals.Store                 // optional; nil means no persistence
	judgeServer        *JudgeServer                 // optional; nil means use hardcoded judge

	// tracer starts the server.Weave / server.StreamWeave root spans; nil
	// means none. Guarded by tracerMu: SetTracer may run while turns do.
	tracerMu sync.RWMutex
	tracer   observability.Tracer

	// allowTimeOverride accepts WeaveRequest.occurred_at (replay/import arrival
	// times). Default false: client-supplied timestamps can poison temporal
	// grounding, so honoring them is an explicit operator decision
	// (server.allow_time_override). Set via SetAllowTimeOverride.
	allowTimeOverride bool

	// allowAssistantOverride accepts WeaveRequest.replay_assistant_message
	// (generation-free conversation replay — the caller supplies the
	// assistant's turn verbatim). Default false (server.allow_assistant_override).
	// Set via SetAllowAssistantOverride.
	allowAssistantOverride bool
}

// SetAllowTimeOverride configures whether WeaveRequest.occurred_at is honored
// (server.allow_time_override). See applyOccurredAt for the gate semantics.
func (s *Server) SetAllowTimeOverride(allow bool) {
	s.allowTimeOverride = allow
}

// SetAllowAssistantOverride configures whether
// WeaveRequest.replay_assistant_message is honored
// (server.allow_assistant_override). See applyReplayAssistant for the gate
// semantics.
func (s *Server) SetAllowAssistantOverride(allow bool) {
	s.allowAssistantOverride = allow
}

// SetJudgeServer wires an in-memory JudgeServer so that ABTest can resolve req.JudgeId.
func (s *Server) SetJudgeServer(js *JudgeServer) {
	s.judgeServer = js
}

// SetEvalStore configures the evaluation store for persisting ABTest results.
func (s *Server) SetEvalStore(store *evals.Store) {
	s.evalStore = store
}

// SetTracer configures the tracer for the Weave and StreamWeave root spans.
// Safe to call while requests run.
func (s *Server) SetTracer(tracer observability.Tracer) {
	s.tracerMu.Lock()
	defer s.tracerMu.Unlock()
	s.tracer = tracer
}

func (s *Server) getTracer() observability.Tracer {
	s.tracerMu.RLock()
	defer s.tracerMu.RUnlock()
	return s.tracer
}

// NewServer creates a new LoomService server.
func NewServer(ag *agent.Agent, store agent.SessionStorage) *Server {
	return &Server{
		agent:         ag,
		sessionStore:  store,
		factory:       nil, // Set via SetProviderFactory
		modelRegistry: factory.NewModelRegistry(),
	}
}

// SetProviderFactory sets the LLM provider factory for dynamic model switching.
func (s *Server) SetProviderFactory(f *factory.ProviderFactory) {
	s.factory = f
}

// SetProviderPool configures the server's named provider pool.
func (s *Server) SetProviderPool(pool map[string]agent.LLMProvider, active string) {
	s.providerPool = pool
	s.activeProviderName = active
}

// GetProviderPool returns the server's named provider pool (may be nil).
func (s *Server) GetProviderPool() map[string]agent.LLMProvider {
	return s.providerPool
}

// SetActiveProviderName updates the tracked active provider name.
func (s *Server) SetActiveProviderName(name string) {
	s.activeProviderName = name
}

// Weave executes a user query using the agent.
func (s *Server) Weave(ctx context.Context, req *loomv1.WeaveRequest) (_ *loomv1.WeaveResponse, weaveErr error) {
	if req.Query == "" {
		return nil, status.Error(codes.InvalidArgument, "query is required")
	}
	if err := agent.AuthorizeProjectExecution(ctx, s.sessionStore, req.GetSessionId()); err != nil {
		return nil, wrapAgentError(err)
	}
	if err := s.agent.AuthorizeProjectExecution(ctx, req.GetSessionId()); err != nil {
		return nil, wrapAgentError(err)
	}

	// Root span of the request's trace, started before any session work so
	// the turn's spans share it. One defer ends it on every return.
	weaveStart := time.Now()
	tracer := s.getTracer()
	ctx, span := startWeaveSpan(ctx, tracer, "server.Weave", req)
	defer func() { endWeaveSpan(tracer, span, weaveErr) }()

	// Replay/import support: validate occurred_at and thread it through the
	// context so persisted rows anchor at the conversation's historical time.
	ctx, err := applyOccurredAt(ctx, req, s.allowTimeOverride)
	if err != nil {
		return nil, err
	}
	// Generation-free replay: a scripted assistant turn substitutes for the LLM
	// call while the memory pipeline still runs (see applyReplayAssistant).
	ctx, err = applyReplayAssistant(ctx, req, s.allowAssistantOverride)
	if err != nil {
		return nil, err
	}

	// Get or create session
	sessionID := req.SessionId
	if sessionID == "" {
		sessionID = GenerateSessionID()
	}
	agentID := s.agent.GetID()
	setWeaveSpanRouting(span, sessionID, agentID)

	// Slot scheduling: install this turn's SlotInfo (origin from the
	// client's own report — gRPC metadata "loom-slot-origin"; a session that
	// already has history classifies IN_FLIGHT from its first call).
	// Installed on every turn-executing entry point, unary and streaming.
	_, sessionResumed := s.agent.GetSession(sessionID)
	ctx = installTurnSlotInfo(ctx, sessionResumed, sessionID, agentID)

	// Door admission (see enterTurnDoor): batch turns queue at the front
	// door when the active ceiling is reached; interactive turns bypass.
	releaseDoor, doorErr := enterTurnDoor(ctx, nil)
	if doorErr != nil {
		return nil, doorErr
	}
	defer releaseDoor()

	// Reset context window if requested (before processing the message)
	if req.ResetContext {
		s.agent.ResetSessionContext(sessionID)
	}

	// Execute agent chat
	resp, err := s.agent.Chat(ctx, sessionID, req.Query)
	if err != nil {
		return nil, wrapAgentError(err)
	}
	recordWeaveSpanUsage(span, resp)

	// Build context state snapshot (after response, reflects post-conversation state)
	var contextState *loomv1.ContextState
	if cs := s.agent.GetContextState(sessionID); cs != nil {
		contextState = &loomv1.ContextState{
			ActivePattern:     cs.ActivePattern,
			ContextTokensUsed: cs.ContextTokensUsed,
			ContextTokensMax:  cs.ContextTokensMax,
			Rom:               cs.Rom,
			ToolsLoaded:       cs.ToolsLoaded,
		}
	}

	// Convert response to proto format
	return &loomv1.WeaveResponse{
		Text:         resp.Content,
		SessionId:    sessionID,
		TraceId:      resolveWeaveTraceID(span, resp),
		AgentId:      agentID,
		ContextState: contextState,
		Cost:         buildWeaveCostInfo(s.agent.GetLLMProviderName(), s.agent.GetLLMModel(), resp),
		Metadata:     buildExecutionMetadata(resp, contextState, time.Since(weaveStart)),
	}, nil
}

// StreamWeave streams agent execution progress.
func (s *Server) StreamWeave(req *loomv1.WeaveRequest, stream loomv1.LoomService_StreamWeaveServer) (weaveErr error) {
	// Validate query
	if req.Query == "" {
		return status.Error(codes.InvalidArgument, "query cannot be empty")
	}
	if err := agent.AuthorizeProjectExecution(stream.Context(), s.sessionStore, req.GetSessionId()); err != nil {
		return wrapAgentError(err)
	}
	if err := s.agent.AuthorizeProjectExecution(stream.Context(), req.GetSessionId()); err != nil {
		return wrapAgentError(err)
	}

	// Root span of the request's trace (see Weave).
	tracer := s.getTracer()
	ctx, span := startWeaveSpan(stream.Context(), tracer, "server.StreamWeave", req)
	defer func() { endWeaveSpan(tracer, span, weaveErr) }()

	// Replay/import support: validate occurred_at and thread it through the
	// context used for the agent call (see applyOccurredAt).
	ctx, err := applyOccurredAt(ctx, req, s.allowTimeOverride)
	if err != nil {
		return err
	}
	// Generation-free replay: a scripted assistant turn substitutes for the LLM
	// call while the memory pipeline still runs (see applyReplayAssistant).
	ctx, err = applyReplayAssistant(ctx, req, s.allowAssistantOverride)
	if err != nil {
		return err
	}

	// Generate session ID if not provided
	sessionID := req.SessionId
	if sessionID == "" {
		sessionID = GenerateSessionID()
	}
	agentID := s.agent.GetID()
	setWeaveSpanRouting(span, sessionID, agentID)

	// Slot scheduling: install this turn's SlotInfo (see Weave — every
	// turn-executing entry point installs it).
	_, sessionResumed := s.agent.GetSession(sessionID)
	ctx = installTurnSlotInfo(ctx, sessionResumed, sessionID, agentID)

	// Door admission (see enterTurnDoor): batch turns queue at the front
	// door when the active ceiling is reached; interactive turns bypass.
	releaseDoor, doorErr := enterTurnDoor(ctx, nil)
	if doorErr != nil {
		return doorErr
	}
	defer releaseDoor()

	// Reset context window if requested (before processing the message)
	if req.ResetContext {
		s.agent.ResetSessionContext(sessionID)
	}

	// Channel to receive agent result
	type agentResult struct {
		resp *agent.Response
		err  error
	}
	resultChan := make(chan agentResult, 1)

	// Channel to receive progress events
	progressChan := make(chan agent.ProgressEvent, DefaultProgressBufferSize)

	// Create progress callback that sends events to channel
	progressCallback := newProgressSender(progressChan, stream.Context().Done())

	// Execute agent with progress callback
	go func() {
		resp, err := s.agent.ChatWithProgress(ctx, sessionID, req.Query, progressCallback)
		resultChan <- agentResult{resp: resp, err: err}
		close(progressChan) // Signal no more progress events
	}()

	// Stream progress events to client
	var finalResult *agentResult
	agentDone := false

	for !agentDone || progressChan != nil {
		select {
		case event, ok := <-progressChan:
			// Receive progress event from agent
			if !ok {
				// Channel closed, all progress events delivered
				progressChan = nil
				continue
			}

			// Convert agent progress to proto format.
			// Sanitize string fields: LLM streaming can produce invalid UTF-8
			// (e.g. multi-byte chars split across chunks), which proto3 rejects.
			protoProgress := &loomv1.WeaveProgress{
				Stage:          convertAgentStageToProto(event.Stage),
				Progress:       event.Progress,
				Message:        sanitizeUTF8(event.Message),
				ToolName:       event.ToolName,
				Timestamp:      event.Timestamp.Unix(),
				PartialContent: sanitizeUTF8(event.PartialContent),
				IsTokenStream:  event.IsTokenStream,
				TokenCount:     event.TokenCount,
				TtftMs:         event.TTFT,
			}

			// Include HITL request info if present
			if event.HITLRequest != nil {
				protoProgress.HitlRequest = convertHITLRequestToProto(event.HITLRequest)
			}

			// Include tool lifecycle fields if present
			applyToolLifecycleFields(protoProgress, event)
			applyToolInputStreamFields(protoProgress, event)

			// Send to client
			if err := stream.Send(protoProgress); err != nil {
				return err
			}

		case result := <-resultChan:
			// Agent finished - save result
			finalResult = &result
			agentDone = true
			// Continue to drain remaining progress events
			// The for loop condition (line 112) will exit when progressChan is also nil

		case <-stream.Context().Done():
			// Client cancelled
			return stream.Context().Err()
		}
	}

	// Process final agent result
	if finalResult == nil {
		return status.Error(codes.Internal, "no result received from agent")
	}

	if finalResult.err != nil {
		// Same status mapping as Weave and the multi-agent StreamWeave:
		// cancellation, deadline, and provider capacity failures keep
		// retryable codes instead of collapsing into Internal.
		return wrapAgentError(finalResult.err)
	}

	// Send final completion event with result and context state
	resp := finalResult.resp
	recordWeaveSpanUsage(span, resp)

	// Build context state snapshot
	var contextState *loomv1.ContextState
	if cs := s.agent.GetContextState(sessionID); cs != nil {
		contextState = &loomv1.ContextState{
			ActivePattern:     cs.ActivePattern,
			ContextTokensUsed: cs.ContextTokensUsed,
			ContextTokensMax:  cs.ContextTokensMax,
			Rom:               cs.Rom,
			ToolsLoaded:       cs.ToolsLoaded,
		}
	}

	completionProgress := &loomv1.WeaveProgress{
		Stage:     loomv1.ExecutionStage_EXECUTION_STAGE_COMPLETED,
		Progress:  100,
		Message:   "Query completed successfully",
		Timestamp: time.Now().Unix(),
		PartialResult: &loomv1.ExecutionResult{
			Type:     "text",
			DataJson: sanitizeUTF8(resp.Content),
		},
		PartialContent: sanitizeUTF8(resp.Content),
		ContextState:   contextState,
		Cost:           buildWeaveCostInfo(s.agent.GetLLMProviderName(), s.agent.GetLLMModel(), resp),
		TraceId:        resolveWeaveTraceID(span, resp),
	}

	return stream.Send(completionProgress)
}

// convertAgentStageToProto converts agent.ExecutionStage to proto ExecutionStage.
func convertAgentStageToProto(stage agent.ExecutionStage) loomv1.ExecutionStage {
	switch stage {
	case agent.StagePatternSelection:
		return loomv1.ExecutionStage_EXECUTION_STAGE_PATTERN_SELECTION
	case agent.StageSchemaDiscovery:
		return loomv1.ExecutionStage_EXECUTION_STAGE_SCHEMA_DISCOVERY
	case agent.StageLLMGeneration:
		return loomv1.ExecutionStage_EXECUTION_STAGE_LLM_GENERATION
	case agent.StageToolExecution:
		return loomv1.ExecutionStage_EXECUTION_STAGE_TOOL_EXECUTION
	case agent.StageHumanInTheLoop:
		return loomv1.ExecutionStage_EXECUTION_STAGE_HUMAN_IN_THE_LOOP
	case agent.StageGuardrailCheck:
		return loomv1.ExecutionStage_EXECUTION_STAGE_GUARDRAIL_CHECK
	case agent.StageSelfCorrection:
		return loomv1.ExecutionStage_EXECUTION_STAGE_SELF_CORRECTION
	case agent.StageSynthesis:
		return loomv1.ExecutionStage_EXECUTION_STAGE_LLM_GENERATION
	case agent.StageCompleted:
		return loomv1.ExecutionStage_EXECUTION_STAGE_COMPLETED
	case agent.StageFailed:
		return loomv1.ExecutionStage_EXECUTION_STAGE_FAILED
	case agent.StageContextFold:
		return loomv1.ExecutionStage_EXECUTION_STAGE_CONTEXT_FOLD
	default:
		return loomv1.ExecutionStage_EXECUTION_STAGE_UNSPECIFIED
	}
}

// convertHITLRequestToProto converts agent.HITLRequestInfo to proto
// HITLRequestInfo. Every progress stream (Weave and the multi-agent stream)
// builds its card through here, so a gRPC client sees the same card on both:
// Context goes to context_json, and the stored request's Kind, Summary, Params
// and ParamsTruncated go to kind, summary, params_json and params_truncated.
// For a parked turn, params_json is the per-item descriptor map, which carries
// each approval item's joined admission-hook reason.
func convertHITLRequestToProto(info *agent.HITLRequestInfo) *loomv1.HITLRequestInfo {
	if info == nil {
		return nil
	}

	return &loomv1.HITLRequestInfo{
		RequestId:       info.RequestID,
		Question:        info.Question,
		RequestType:     info.RequestType,
		Priority:        info.Priority,
		TimeoutSeconds:  types.SafeInt32(int(info.Timeout.Seconds())),
		ContextJson:     hitlMapJSON(info.RequestID, "context", info.Context),
		Kind:            info.Kind,
		Summary:         info.Summary,
		ParamsJson:      hitlMapJSON(info.RequestID, "params", info.Params),
		ParamsTruncated: info.ParamsTruncated,
	}
}

// hitlMapJSON serializes one of a HITL card's maps for its *_json field. An
// empty map yields "". A map that cannot be serialized also yields "" (the
// rest of the card still goes out, so the human is still asked) and is logged
// with the request ID so the missing field can be traced; values are not
// logged because they may hold tool arguments.
func hitlMapJSON(requestID, field string, m map[string]interface{}) string {
	if len(m) == 0 {
		return ""
	}
	b, err := json.Marshal(m)
	if err != nil {
		zap.L().Warn("HITL card field dropped: not serializable to JSON",
			zap.String("request_id", requestID),
			zap.String("field", field),
			zap.Error(err))
		return ""
	}
	return string(b)
}

// applyToolLifecycleFields populates tool lifecycle fields on a WeaveProgress proto
// if the source event is a tool-started or tool-completed event.
// sanitizeUTF8 ensures a string contains only valid UTF-8 bytes.
// Proto3 string fields require valid UTF-8; LLM streaming responses can
// contain invalid sequences (e.g., multi-byte characters split across chunks).
func sanitizeUTF8(s string) string {
	if utf8.ValidString(s) {
		return s
	}
	return strings.ToValidUTF8(s, "\uFFFD")
}

// applyToolInputStreamFields marks a tool-input stream event and carries the
// call's id, position and argument bytes so far, so clients can show the tool
// before it starts and tell parallel calls to the same tool apart.
func applyToolInputStreamFields(proto *loomv1.WeaveProgress, event agent.ProgressEvent) {
	if !event.IsToolInputStream {
		return
	}

	proto.IsToolInputStream = true
	proto.ToolCallId = event.ToolCallID
	proto.ToolInputBytes = event.ToolInputBytes
	proto.ToolCallIndex = event.ToolCallIndex
}

func applyToolLifecycleFields(proto *loomv1.WeaveProgress, event agent.ProgressEvent) {
	if !event.IsToolStarted && !event.IsToolCompleted {
		return
	}

	proto.IsToolStarted = event.IsToolStarted
	proto.IsToolCompleted = event.IsToolCompleted
	proto.ToolCallId = event.ToolCallID
	proto.ToolError = sanitizeUTF8(event.ToolError)
	proto.ToolSuccess = event.ToolSuccess
	proto.ToolDurationMs = event.ToolDurationMs

	// Convert ToolInput map to proto Struct
	if event.ToolInput != nil {
		if s, err := structpb.NewStruct(event.ToolInput); err == nil {
			proto.ToolInput = s
		}
	}

	// Convert ToolResult to proto Value
	if event.ToolResult != nil {
		if v, err := structpb.NewValue(event.ToolResult); err == nil {
			proto.ToolResult = v
		}
	}
}

// CreateSession creates a new conversation session.
func (s *Server) CreateSession(ctx context.Context, req *loomv1.CreateSessionRequest) (*loomv1.Session, error) {
	sessionID := GenerateSessionID()

	// Create session without sending a message to the LLM
	session, err := s.agent.CreateSessionChecked(ctx, sessionID, req.GetName())
	if err != nil {
		return nil, wrapAgentError(err)
	}

	return ConvertSession(session), nil
}

// GetSession retrieves session details.
func (s *Server) GetSession(ctx context.Context, req *loomv1.GetSessionRequest) (*loomv1.Session, error) {
	if req.SessionId == "" {
		return nil, status.Error(codes.InvalidArgument, "session_id is required")
	}

	session, ok := s.agent.GetSession(req.SessionId)
	if !ok {
		return nil, status.Error(codes.NotFound, "session not found")
	}

	return ConvertSession(session), nil
}

// ListSessions lists all sessions.
func (s *Server) ListSessions(ctx context.Context, req *loomv1.ListSessionsRequest) (*loomv1.ListSessionsResponse, error) {
	if err := validateListSessionsRequest(req); err != nil {
		return nil, err
	}

	sessions := s.agent.ListSessions()

	enrichDisk := listSessionsNeedsArtifactDisk(req)
	protoSessions := make([]*loomv1.Session, 0, len(sessions))
	for _, sess := range sessions {
		protoSessions = append(protoSessions, convertSession(sess, enrichDisk))
	}

	filtered := filterListSessions(protoSessions, req)
	total := types.SafeInt32(len(filtered))
	paged := pageProtoSessions(filtered, req.GetOffset(), req.GetLimit())

	return &loomv1.ListSessionsResponse{
		Sessions:   paged,
		TotalCount: total,
	}, nil
}

// DeleteSession deletes a session.
func (s *Server) DeleteSession(ctx context.Context, req *loomv1.DeleteSessionRequest) (*loomv1.DeleteSessionResponse, error) {
	if req.SessionId == "" {
		return nil, status.Error(codes.InvalidArgument, "session_id is required")
	}

	_, inMemory := s.agent.GetSession(req.SessionId)
	// Only consult the persistent store when the session is not already in
	// memory. Otherwise we'd add a store round-trip (and on Postgres, pull the
	// session row and its messages) to every delete on the happy path.
	inStore := false
	if !inMemory && s.sessionStore != nil {
		if loaded, err := s.sessionStore.LoadSession(ctx, req.SessionId); err == nil && loaded != nil {
			inStore = true
		}
	}
	if !inMemory && !inStore {
		return nil, status.Error(codes.NotFound, "session not found")
	}

	if s.sessionStore != nil {
		if err := s.sessionStore.DeleteSession(ctx, req.SessionId); err != nil {
			return nil, status.Errorf(codes.Internal, "delete session: %v", err)
		}
	}

	if err := artifacts.CompleteSessionArtifactMetadata(req.SessionId); err != nil {
		zap.L().Warn("session artifact metadata completion failed",
			zap.String("session_id", req.SessionId),
			zap.Error(err))
	}

	if inMemory {
		s.agent.DeleteSession(req.SessionId)
	}

	return &loomv1.DeleteSessionResponse{
		Success: true,
	}, nil
}

// GetConversationHistory retrieves conversation history.
func (s *Server) GetConversationHistory(ctx context.Context, req *loomv1.GetConversationHistoryRequest) (*loomv1.ConversationHistory, error) {
	if req.SessionId == "" {
		return nil, status.Error(codes.InvalidArgument, "session_id is required")
	}

	session, ok := s.agent.GetSession(req.SessionId)
	if !ok {
		return nil, status.Error(codes.NotFound, "session not found")
	}

	// The compiled view holds the current turn's <system-reminder> rows
	// (harness state pinned for the turn's provider calls, never stored);
	// history shows what the user and the assistant said.
	messages := session.GetMessages()
	protoMessages := make([]*loomv1.Message, 0, len(messages))
	for i := range messages {
		if agent.IsSystemReminder(messages[i]) {
			continue
		}
		protoMessages = append(protoMessages, ConvertMessage(&messages[i]))
	}

	return &loomv1.ConversationHistory{
		SessionId: req.SessionId,
		Messages:  protoMessages,
	}, nil
}

// ListTools lists all registered tools.
// If req.Backend is specified, only tools for that backend are returned.
func (s *Server) ListTools(ctx context.Context, req *loomv1.ListToolsRequest) (*loomv1.ListToolsResponse, error) {
	// Get tools from agent's registry, optionally filtered by backend
	var tools []shuttle.Tool
	if req.Backend != "" {
		tools = s.agent.RegisteredToolsByBackend(req.Backend)
	} else {
		tools = s.agent.RegisteredTools()
	}

	protoTools := make([]*loomv1.ToolDefinition, len(tools))
	for i, tool := range tools {
		protoTools[i] = ConvertTool(tool)
	}

	return &loomv1.ListToolsResponse{
		Tools: protoTools,
	}, nil
}

// RegisterTool dynamically registers a new tool.
func (s *Server) RegisterTool(ctx context.Context, req *loomv1.RegisterToolRequest) (*loomv1.RegisterToolResponse, error) {
	return nil, status.Error(codes.Unimplemented, "dynamic tool registration not yet implemented")
}

// LoadPatterns loads pattern definitions.
func (s *Server) LoadPatterns(ctx context.Context, req *loomv1.LoadPatternsRequest) (*loomv1.LoadPatternsResponse, error) {
	return nil, status.Error(codes.Unimplemented, "pattern loading not yet implemented")
}

// ListPatterns lists available patterns.
func (s *Server) ListPatterns(ctx context.Context, req *loomv1.ListPatternsRequest) (*loomv1.ListPatternsResponse, error) {
	return nil, status.Error(codes.Unimplemented, "pattern listing not yet implemented")
}

// GetPattern retrieves a specific pattern.
func (s *Server) GetPattern(ctx context.Context, req *loomv1.GetPatternRequest) (*loomv1.Pattern, error) {
	return nil, status.Error(codes.Unimplemented, "get pattern not yet implemented")
}

// GetTrace retrieves execution trace.
func (s *Server) GetTrace(ctx context.Context, req *loomv1.GetTraceRequest) (*loomv1.Trace, error) {
	return nil, status.Error(codes.Unimplemented, "trace retrieval not yet implemented")
}

// GetHealth performs a health check against each configured LLM provider,
// preferring each provider's lightweight HealthCheck (see pingProvider in
// health.go) over a real chat completion so transient LLM latency/rate
// limits don't falsely report a live agent as unhealthy.
// Returns per-component status in the components map with keys like "llm.agent", "llm.judge", etc.
// Overall status is "healthy" if all pass, "degraded" if some fail, "unhealthy" if all fail.
func (s *Server) GetHealth(ctx context.Context, req *loomv1.GetHealthRequest) (*loomv1.HealthStatus, error) {
	components := make(map[string]*loomv1.ComponentHealth)
	overallHealthy := true

	// Check each configured LLM provider
	roleLLMs := s.agent.GetAllRoleLLMs()
	for role, llmProvider := range roleLLMs {
		componentName := "llm." + llmRoleToString(role)
		start := time.Now()

		// Send minimal health check with short timeout
		checkCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		err := pingProvider(checkCtx, llmProvider)
		cancel()

		latency := time.Since(start).Milliseconds()

		if err != nil {
			components[componentName] = &loomv1.ComponentHealth{
				Status:    "unhealthy",
				LastCheck: time.Now().Unix(),
				Error:     err.Error(),
				LatencyMs: latency,
			}
			overallHealthy = false
		} else {
			components[componentName] = &loomv1.ComponentHealth{
				Status:    "healthy",
				LastCheck: time.Now().Unix(),
				LatencyMs: latency,
			}
		}
	}

	healthStatus := "healthy"
	if !overallHealthy {
		// Check if ANY are healthy for "degraded" vs "unhealthy"
		anyHealthy := false
		for _, c := range components {
			if c.Status == "healthy" {
				anyHealthy = true
				break
			}
		}
		if anyHealthy {
			healthStatus = "degraded"
		} else {
			healthStatus = "unhealthy"
		}
	}

	return &loomv1.HealthStatus{
		Status:     healthStatus,
		Version:    version.Get(),
		Components: components,
	}, nil
}

// llmRoleToString converts an LLMRole enum to a human-readable string for component naming.
func llmRoleToString(role loomv1.LLMRole) string {
	switch role {
	case loomv1.LLMRole_LLM_ROLE_AGENT:
		return "agent"
	case loomv1.LLMRole_LLM_ROLE_JUDGE:
		return "judge"
	case loomv1.LLMRole_LLM_ROLE_ORCHESTRATOR:
		return "orchestrator"
	case loomv1.LLMRole_LLM_ROLE_CLASSIFIER:
		return "classifier"
	case loomv1.LLMRole_LLM_ROLE_COMPRESSOR:
		return "compressor"
	default:
		return "unknown"
	}
}

// SwitchModel switches the LLM model/provider for a session.
func (s *Server) SwitchModel(ctx context.Context, req *loomv1.SwitchModelRequest) (*loomv1.SwitchModelResponse, error) {
	// Pool-based switches (provider_name set) are server-level and don't require a session.
	// Legacy switches (provider + model) still require session_id for backward compat.
	if req.ProviderName == "" && req.SessionId == "" {
		return nil, status.Error(codes.InvalidArgument, "session_id is required (or use provider_name for pool-based switch)")
	}

	// Get previous model info using role-aware methods.
	// When req.Role is LLM_ROLE_UNSPECIFIED (0), GetLLMModelForRole/GetLLMProviderNameForRole
	// fall through to the main agent LLM, preserving backward compatibility.
	previousModel := &loomv1.ModelInfo{
		Id:       s.agent.GetLLMModelForRole(req.Role),
		Name:     s.agent.GetLLMModelForRole(req.Role),
		Provider: s.agent.GetLLMProviderNameForRole(req.Role),
	}

	// If provider_name is set, use the named pool provider.
	if req.ProviderName != "" {
		if s.providerPool == nil {
			return nil, status.Error(codes.FailedPrecondition, "provider pool not configured")
		}
		provider, ok := s.providerPool[req.ProviderName]
		if !ok {
			return nil, status.Errorf(codes.InvalidArgument, "provider %q not found in pool", req.ProviderName)
		}
		// Apply directly to the agent — the pool is stored server-side, not on the agent itself.
		s.agent.SetLLMProviderForRole(req.Role, provider)
		s.activeProviderName = req.ProviderName
		actualModel := s.agent.GetLLMModelForRole(req.Role)
		actualProvider := s.agent.GetLLMProviderNameForRole(req.Role)
		return &loomv1.SwitchModelResponse{
			Success:       true,
			PreviousModel: previousModel,
			NewModel: &loomv1.ModelInfo{
				Id:       actualModel,
				Name:     actualModel,
				Provider: actualProvider,
			},
			Message: fmt.Sprintf("Switched to provider pool entry %q", req.ProviderName),
		}, nil
	}

	// Standard model switch: require provider and model.
	if req.Provider == "" {
		return nil, status.Error(codes.InvalidArgument, "provider is required (or set provider_name for pool-based switch)")
	}
	if req.Model == "" {
		return nil, status.Error(codes.InvalidArgument, "model is required (or set provider_name for pool-based switch)")
	}

	// Check if factory is configured
	if s.factory == nil {
		return nil, status.Error(codes.FailedPrecondition, "model switching not available: provider factory not configured")
	}

	// Create new LLM provider using factory
	newProviderIface, err := s.factory.CreateProvider(req.Provider, req.Model)
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "failed to create provider: %v", err)
	}

	// Type assert to agent.LLMProvider
	newProvider, ok := newProviderIface.(agent.LLMProvider)
	if !ok {
		return nil, status.Error(codes.Internal, "failed to cast provider to LLMProvider interface")
	}

	// Switch the agent's LLM provider for the specified role.
	// When req.Role is LLM_ROLE_UNSPECIFIED, SetLLMProviderForRole delegates to the main agent LLM.
	s.agent.SetLLMProviderForRole(req.Role, newProvider)

	// Verify the switch by reading back actual values from the agent
	actualModel := s.agent.GetLLMModelForRole(req.Role)
	actualProvider := s.agent.GetLLMProviderNameForRole(req.Role)

	newModel := &loomv1.ModelInfo{
		Id:       actualModel,
		Name:     actualModel,
		Provider: actualProvider,
	}

	return &loomv1.SwitchModelResponse{
		PreviousModel: previousModel,
		NewModel:      newModel,
		Success:       true,
	}, nil
}

// ListProviders lists named providers in the pool.
func (s *Server) ListProviders(_ context.Context, _ *loomv1.ListProvidersRequest) (*loomv1.ListProvidersResponse, error) {
	if s.providerPool == nil {
		return &loomv1.ListProvidersResponse{}, nil
	}
	entries := make([]*loomv1.ProviderEntry, 0, len(s.providerPool))
	for name, p := range s.providerPool {
		entries = append(entries, &loomv1.ProviderEntry{
			Name: name,
			Config: &loomv1.LLMConfig{
				Provider: p.Name(),
				Model:    p.Model(),
			},
		})
	}
	// Sort for stable ordering
	sort.Slice(entries, func(i, j int) bool {
		return entries[i].Name < entries[j].Name
	})
	return &loomv1.ListProvidersResponse{
		Providers:      entries,
		ActiveProvider: s.activeProviderName,
	}, nil
}

// ABTest runs an A/B test across multiple named providers.
func (s *Server) ABTest(req *loomv1.ABTestRequest, stream loomv1.LoomService_ABTestServer) error {
	if req.Prompt == "" {
		return status.Error(codes.InvalidArgument, "prompt is required")
	}
	if s.providerPool == nil {
		return status.Error(codes.FailedPrecondition, "provider pool not configured")
	}

	abTestID := uuid.New().String()

	// Determine which providers to test
	poolProviders := s.providerPool
	var providerNames []string
	if len(req.ProviderNames) > 0 {
		for _, name := range req.ProviderNames {
			if _, ok := poolProviders[name]; ok {
				providerNames = append(providerNames, name)
			}
		}
	} else {
		for name := range poolProviders {
			providerNames = append(providerNames, name)
		}
		sort.Strings(providerNames)
	}

	if len(providerNames) == 0 {
		return status.Error(codes.InvalidArgument, "no valid providers found")
	}

	ctx := stream.Context()
	sessionID := req.SessionId
	if sessionID == "" {
		sessionID = GenerateSessionID()
	}

	switch req.Mode {
	case loomv1.ABTestMode_AB_TEST_MODE_SIDE_BY_SIDE, loomv1.ABTestMode_AB_TEST_MODE_UNSPECIFIED:
		return s.runABTestSideBySide(ctx, req, stream, providerNames, poolProviders, abTestID, sessionID)
	case loomv1.ABTestMode_AB_TEST_MODE_SEQUENTIAL_SCORED:
		return s.runABTestSequentialScored(ctx, req, stream, providerNames, poolProviders, abTestID, sessionID)
	case loomv1.ABTestMode_AB_TEST_MODE_SHADOW:
		return s.runABTestShadow(ctx, req, stream, providerNames, poolProviders, abTestID, sessionID)
	default:
		return status.Errorf(codes.InvalidArgument, "unknown AB test mode: %v", req.Mode)
	}
}

// runABTestSideBySide runs all providers concurrently and streams results with provider labels
// as each goroutine completes. It calls the LLM provider directly rather than mutating s.agent,
// eliminating data races. The winner is the first provider (by original sort order) with a
// successful response.
func (s *Server) runABTestSideBySide(ctx context.Context, req *loomv1.ABTestRequest, stream loomv1.LoomService_ABTestServer, providerNames []string, pool map[string]agent.LLMProvider, abTestID, sessionID string) error {
	var mu sync.Mutex
	sendEvent := func(evt *loomv1.ABTestEvent) error {
		mu.Lock()
		defer mu.Unlock()
		return stream.Send(evt)
	}

	type result struct {
		name    string
		content string
		latency int64
		err     error
	}
	results := make([]result, len(providerNames))

	messages := []types.Message{{Role: "user", Content: req.Prompt}}

	var wg sync.WaitGroup
	for i, name := range providerNames {
		wg.Add(1)
		go func(i int, name string) {
			defer wg.Done()
			if ctx.Err() != nil {
				results[i] = result{name: name, err: ctx.Err()}
				return
			}
			provider := pool[name]
			start := time.Now()
			llmResp, err := provider.Chat(ctx, messages, nil)
			latency := time.Since(start).Milliseconds()
			if err != nil {
				results[i] = result{name: name, err: err, latency: latency}
				_ = sendEvent(&loomv1.ABTestEvent{
					ProviderName: name,
					Finished:     true,
					AbTestId:     abTestID,
					LatencyMs:    latency,
				})
				return
			}
			results[i] = result{name: name, content: llmResp.Content, latency: latency}
			_ = sendEvent(&loomv1.ABTestEvent{
				ProviderName: name,
				ContentChunk: sanitizeUTF8(llmResp.Content),
				Finished:     true,
				LatencyMs:    latency,
				AbTestId:     abTestID,
			})
		}(i, name)
	}
	wg.Wait()

	// Send final event with winner (first successful response for side-by-side)
	winner := ""
	for _, r := range results {
		if r.err == nil {
			winner = r.name
			break
		}
	}
	if err := sendEvent(&loomv1.ABTestEvent{
		AbTestId: abTestID,
		Winner:   winner,
		Finished: true,
	}); err != nil {
		return err
	}

	// Persist results if eval store is configured.
	if s.evalStore != nil {
		responses := make([]evals.ABTestResponse, 0, len(results))
		for _, r := range results {
			if r.err == nil {
				responses = append(responses, evals.ABTestResponse{
					ProviderName: r.name,
					ResponseText: r.content,
					LatencyMs:    r.latency,
				})
			}
		}
		abResult := evals.ABTestResult{
			ABTestID:       abTestID,
			SessionID:      sessionID,
			Prompt:         req.Prompt,
			Mode:           "side_by_side",
			WinnerProvider: winner,
			Responses:      responses,
		}
		if saveErr := s.evalStore.SaveABTest(ctx, abResult); saveErr != nil {
			zap.L().Warn("failed to persist ABTest result", zap.String("ab_test_id", abTestID), zap.Error(saveErr))
		}
	}

	return nil
}

// runABTestSequentialScored runs each provider sequentially and scores each response using an
// LLM judge. It calls the LLM provider directly rather than mutating s.agent, eliminating data races.
func (s *Server) runABTestSequentialScored(ctx context.Context, req *loomv1.ABTestRequest, stream loomv1.LoomService_ABTestServer, providerNames []string, pool map[string]agent.LLMProvider, abTestID, sessionID string) error {
	// Resolve the judge LLM: prefer the dedicated judge role, fall back to the main agent LLM.
	judgeLLM := s.agent.GetLLMForRole(loomv1.LLMRole_LLM_ROLE_JUDGE)
	if judgeLLM == nil {
		judgeLLM = s.agent.GetLLMForRole(loomv1.LLMRole_LLM_ROLE_AGENT)
	}
	judgeConfig := &loomv1.JudgeConfig{
		Name:     "ab-test-scorer",
		Criteria: "response quality, accuracy, completeness",
	}
	if req.JudgeId != "" {
		if s.judgeServer == nil {
			return status.Errorf(codes.FailedPrecondition, "judge server not initialized; cannot resolve judge_id %q", req.JudgeId)
		}
		cfg, cfgErr := s.judgeServer.GetJudgeConfig(req.JudgeId)
		if cfgErr != nil {
			return status.Errorf(codes.NotFound, "judge %q not found: %v", req.JudgeId, cfgErr)
		}
		judgeConfig = cfg
	}
	judge, err := judges.NewJudgeFromConfig(judgeLLM, judgeConfig, observability.NewNoOpTracer())
	if err != nil {
		return status.Errorf(codes.FailedPrecondition, "cannot create judge for scoring: %v", err)
	}

	var mu sync.Mutex
	sendEvent := func(evt *loomv1.ABTestEvent) error {
		mu.Lock()
		defer mu.Unlock()
		return stream.Send(evt)
	}

	type result struct {
		name    string
		content string
		score   float32
		latency int64
		err     error
	}
	results := make([]result, len(providerNames))

	messages := []types.Message{{Role: "user", Content: req.Prompt}}

	for i, name := range providerNames {
		if ctx.Err() != nil {
			break
		}
		provider := pool[name]
		start := time.Now()
		llmResp, err := provider.Chat(ctx, messages, nil)
		latency := time.Since(start).Milliseconds()
		if err != nil {
			_ = sendEvent(&loomv1.ABTestEvent{
				ProviderName: name,
				Finished:     true,
				AbTestId:     abTestID,
				LatencyMs:    latency,
			})
			results[i] = result{name: name, err: err, latency: latency}
			continue
		}
		// Score the response using the LLM judge.
		evalCtx := &loomv1.EvaluationContext{
			Prompt:    req.Prompt,
			Response:  llmResp.Content,
			SessionId: sessionID,
			LatencyMs: latency,
		}
		var score float32
		if judgeResult, judgeErr := judge.Evaluate(ctx, evalCtx); judgeErr != nil {
			score = 0.0
		} else {
			score = float32(judgeResult.OverallScore)
		}
		results[i] = result{name: name, content: llmResp.Content, score: score, latency: latency}
		if err2 := sendEvent(&loomv1.ABTestEvent{
			ProviderName: name,
			ContentChunk: sanitizeUTF8(llmResp.Content),
			Finished:     true,
			Score:        score,
			LatencyMs:    latency,
			AbTestId:     abTestID,
		}); err2 != nil {
			return err2
		}
	}

	// Pick winner by highest score among successful results
	winner := ""
	var bestScore float32 = -1
	for _, r := range results {
		if r.err == nil && r.score > bestScore {
			bestScore = r.score
			winner = r.name
		}
	}
	if err := sendEvent(&loomv1.ABTestEvent{
		AbTestId: abTestID,
		Winner:   winner,
		Finished: true,
	}); err != nil {
		return err
	}

	// Persist results if eval store is configured.
	if s.evalStore != nil {
		responses := make([]evals.ABTestResponse, 0, len(results))
		for _, r := range results {
			if r.err == nil {
				responses = append(responses, evals.ABTestResponse{
					ProviderName: r.name,
					ResponseText: r.content,
					Score:        float64(r.score),
					LatencyMs:    r.latency,
				})
			}
		}
		abResult := evals.ABTestResult{
			ABTestID:       abTestID,
			SessionID:      sessionID,
			Prompt:         req.Prompt,
			Mode:           "sequential_scored",
			WinnerProvider: winner,
			Responses:      responses,
		}
		if saveErr := s.evalStore.SaveABTest(ctx, abResult); saveErr != nil {
			zap.L().Warn("failed to persist ABTest result", zap.String("ab_test_id", abTestID), zap.Error(saveErr))
		}
	}

	return nil
}

// runABTestShadow runs the primary provider for the client and the rest silently in the background.
// It calls the LLM provider directly rather than mutating s.agent, eliminating data races.
// Shadow goroutines are bounded by a 30-second timeout and tracked via a WaitGroup.
func (s *Server) runABTestShadow(ctx context.Context, req *loomv1.ABTestRequest, stream loomv1.LoomService_ABTestServer, providerNames []string, pool map[string]agent.LLMProvider, abTestID, sessionID string) error {
	if len(providerNames) == 0 {
		return status.Error(codes.InvalidArgument, "no providers for shadow test")
	}

	messages := []types.Message{{Role: "user", Content: req.Prompt}}

	// Primary provider: first in list
	primaryName := providerNames[0]
	primaryProvider := pool[primaryName]

	start := time.Now()
	primaryResp, err := primaryProvider.Chat(ctx, messages, nil)
	latency := time.Since(start).Milliseconds()

	if err != nil {
		return status.Errorf(codes.Internal, "primary provider %q failed: %v", primaryName, err)
	}

	if err2 := stream.Send(&loomv1.ABTestEvent{
		ProviderName: primaryName,
		ContentChunk: sanitizeUTF8(primaryResp.Content),
		Finished:     true,
		LatencyMs:    latency,
		AbTestId:     abTestID,
		Winner:       primaryName,
	}); err2 != nil {
		return err2
	}

	// Persist primary result if eval store is configured.
	if s.evalStore != nil {
		abResult := evals.ABTestResult{
			ABTestID:       abTestID,
			SessionID:      sessionID,
			Prompt:         req.Prompt,
			Mode:           "shadow",
			WinnerProvider: primaryName,
			Responses: []evals.ABTestResponse{
				{
					ProviderName: primaryName,
					ResponseText: primaryResp.Content,
					LatencyMs:    latency,
				},
			},
		}
		if saveErr := s.evalStore.SaveABTest(ctx, abResult); saveErr != nil {
			zap.L().Warn("failed to persist ABTest result", zap.String("ab_test_id", abTestID), zap.Error(saveErr))
		}
	}

	// Shadow providers run in the background with a 30-second timeout; results are only logged.
	if len(providerNames) > 1 {
		var wg sync.WaitGroup
		bgCtx, bgCancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer bgCancel()

		for _, name := range providerNames[1:] {
			shadowName := name
			shadowProvider := pool[shadowName]
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, _ = shadowProvider.Chat(bgCtx, messages, nil)
			}()
		}

		// Wait in background so the RPC returns promptly while goroutines are bounded.
		go func() {
			wg.Wait()
			bgCancel()
		}()
	}

	return nil
}

// ListAvailableModels lists all available LLM models/providers.
func (s *Server) ListAvailableModels(ctx context.Context, req *loomv1.ListAvailableModelsRequest) (*loomv1.ListAvailableModelsResponse, error) {
	// Use factory to determine which models are actually available
	var models []*loomv1.ModelInfo
	if s.factory != nil {
		// Dynamic: only return models from configured providers
		models = s.modelRegistry.GetAvailableModels(s.factory)
	} else {
		// Fallback: return all models (legacy behavior)
		models = s.modelRegistry.GetAllModels()
	}

	// Apply provider filter if specified
	if req.ProviderFilter != "" {
		filtered := make([]*loomv1.ModelInfo, 0)
		for _, m := range models {
			if m.Provider == req.ProviderFilter {
				filtered = append(filtered, m)
			}
		}
		models = filtered
	}

	return &loomv1.ListAvailableModelsResponse{
		Models:     models,
		TotalCount: types.SafeInt32(len(models)),
	}, nil
}

// ListAvailableModelsLegacy is the old static implementation (deprecated).
func (s *Server) ListAvailableModelsLegacy(ctx context.Context, req *loomv1.ListAvailableModelsRequest) (*loomv1.ListAvailableModelsResponse, error) {
	// Static list of all supported models (kept for reference)
	models := []*loomv1.ModelInfo{
		// Anthropic Claude models
		{
			Id:                  "claude-opus-4-6",
			Name:                "Claude Opus 4.6",
			Provider:            "anthropic",
			Capabilities:        []string{"text", "vision", "tool-use"},
			ContextWindow:       200000,
			CostPer_1MInputUsd:  5.0,
			CostPer_1MOutputUsd: 25.0,
			Available:           true,
		},
		{
			Id:                  "claude-sonnet-4-5-20250929",
			Name:                "Claude Sonnet 4.5",
			Provider:            "anthropic",
			Capabilities:        []string{"text", "vision", "tool-use"},
			ContextWindow:       200000,
			CostPer_1MInputUsd:  3.0,
			CostPer_1MOutputUsd: 15.0,
			Available:           true,
		},
		{
			Id:                  "claude-haiku-4-5-20251001",
			Name:                "Claude Haiku 4.5",
			Provider:            "anthropic",
			Capabilities:        []string{"text", "vision", "tool-use"},
			ContextWindow:       200000,
			CostPer_1MInputUsd:  1.0,
			CostPer_1MOutputUsd: 5.0,
			Available:           true,
		},
		// AWS Bedrock models
		{
			Id:                  "anthropic.claude-opus-4-6-v1",
			Name:                "Claude Opus 4.6 (Bedrock)",
			Provider:            "bedrock",
			Capabilities:        []string{"text", "vision", "tool-use"},
			ContextWindow:       200000,
			CostPer_1MInputUsd:  5.0,
			CostPer_1MOutputUsd: 25.0,
			Available:           true,
		},
		{
			Id:                  "anthropic.claude-sonnet-4-5-20250929-v1:0",
			Name:                "Claude Sonnet 4.5 (Bedrock)",
			Provider:            "bedrock",
			Capabilities:        []string{"text", "vision", "tool-use"},
			ContextWindow:       200000,
			CostPer_1MInputUsd:  3.0,
			CostPer_1MOutputUsd: 15.0,
			Available:           true,
		},
		{
			Id:                  "anthropic.claude-haiku-4-5-20251001-v1:0",
			Name:                "Claude Haiku 4.5 (Bedrock)",
			Provider:            "bedrock",
			Capabilities:        []string{"text", "vision", "tool-use"},
			ContextWindow:       200000,
			CostPer_1MInputUsd:  1.0,
			CostPer_1MOutputUsd: 5.0,
			Available:           true,
		},
		// Ollama local models
		{
			Id:                  "llama3.1",
			Name:                "Llama 3.1 (Ollama)",
			Provider:            "ollama",
			Capabilities:        []string{"text", "tool-use"},
			ContextWindow:       128000,
			CostPer_1MInputUsd:  0.0,
			CostPer_1MOutputUsd: 0.0,
			Available:           true,
		},
		{
			Id:                  "llama3.2",
			Name:                "Llama 3.2 (Ollama)",
			Provider:            "ollama",
			Capabilities:        []string{"text", "tool-use"},
			ContextWindow:       128000,
			CostPer_1MInputUsd:  0.0,
			CostPer_1MOutputUsd: 0.0,
			Available:           true,
		},
		{
			Id:                  "qwen2.5",
			Name:                "Qwen 2.5 (Ollama)",
			Provider:            "ollama",
			Capabilities:        []string{"text", "tool-use"},
			ContextWindow:       128000,
			CostPer_1MInputUsd:  0.0,
			CostPer_1MOutputUsd: 0.0,
			Available:           true,
		},
		// OpenAI models
		{
			Id:                  "gpt-4o",
			Name:                "GPT-4o",
			Provider:            "openai",
			Capabilities:        []string{"text", "vision", "tool-use"},
			ContextWindow:       128000,
			CostPer_1MInputUsd:  2.5,
			CostPer_1MOutputUsd: 10.0,
			Available:           true,
		},
		{
			Id:                  "gpt-4-turbo",
			Name:                "GPT-4 Turbo",
			Provider:            "openai",
			Capabilities:        []string{"text", "vision", "tool-use"},
			ContextWindow:       128000,
			CostPer_1MInputUsd:  10.0,
			CostPer_1MOutputUsd: 30.0,
			Available:           true,
		},
		// Azure OpenAI models
		{
			Id:                  "gpt-4o",
			Name:                "GPT-4o (Azure)",
			Provider:            "azureopenai",
			Capabilities:        []string{"text", "vision", "tool-use"},
			ContextWindow:       128000,
			CostPer_1MInputUsd:  2.5,
			CostPer_1MOutputUsd: 10.0,
			Available:           true,
		},
		// Google Gemini models
		{
			Id:                  "gemini-3-flash-preview",
			Name:                "Gemini 3 Flash",
			Provider:            "gemini",
			Capabilities:        []string{"text", "vision", "tool-use", "thinking"},
			ContextWindow:       1048576,
			CostPer_1MInputUsd:  0.0,
			CostPer_1MOutputUsd: 0.0,
			Available:           true,
		},
		{
			Id:                  "gemini-3-pro-preview",
			Name:                "Gemini 3 Pro",
			Provider:            "gemini",
			Capabilities:        []string{"text", "vision", "tool-use", "thinking", "image-gen"},
			ContextWindow:       1048576,
			CostPer_1MInputUsd:  3.0,
			CostPer_1MOutputUsd: 15.0,
			Available:           true,
		},
		{
			Id:                  "gemini-2.5-flash",
			Name:                "Gemini 2.5 Flash",
			Provider:            "gemini",
			Capabilities:        []string{"text", "vision", "tool-use", "thinking"},
			ContextWindow:       1048576,
			CostPer_1MInputUsd:  0.30,
			CostPer_1MOutputUsd: 2.50,
			Available:           true,
		},
		{
			Id:                  "gemini-2.5-pro",
			Name:                "Gemini 2.5 Pro",
			Provider:            "gemini",
			Capabilities:        []string{"text", "vision", "tool-use", "thinking"},
			ContextWindow:       1048576,
			CostPer_1MInputUsd:  1.875,
			CostPer_1MOutputUsd: 12.50,
			Available:           true,
		},
		// Mistral models
		{
			Id:                  "mistral-large-latest",
			Name:                "Mistral Large",
			Provider:            "mistral",
			Capabilities:        []string{"text", "tool-use"},
			ContextWindow:       128000,
			CostPer_1MInputUsd:  2.0,
			CostPer_1MOutputUsd: 6.0,
			Available:           true,
		},
		{
			Id:                  "mistral-small-latest",
			Name:                "Mistral Small",
			Provider:            "mistral",
			Capabilities:        []string{"text", "tool-use"},
			ContextWindow:       32000,
			CostPer_1MInputUsd:  0.2,
			CostPer_1MOutputUsd: 0.6,
			Available:           true,
		},
		// HuggingFace models
		{
			Id:                  "meta-llama/Llama-3.1-70B-Instruct",
			Name:                "Llama 3.1 70B (HuggingFace)",
			Provider:            "huggingface",
			Capabilities:        []string{"text", "tool-use"},
			ContextWindow:       128000,
			CostPer_1MInputUsd:  0.0,
			CostPer_1MOutputUsd: 0.0,
			Available:           true,
		},
	}

	// Apply filters if provided
	filtered := models
	if req.ProviderFilter != "" {
		var temp []*loomv1.ModelInfo
		for _, m := range filtered {
			if m.Provider == req.ProviderFilter {
				temp = append(temp, m)
			}
		}
		filtered = temp
	}

	return &loomv1.ListAvailableModelsResponse{
		Models:     filtered,
		TotalCount: types.SafeInt32(len(filtered)),
	}, nil
}

// RequestToolPermission requests user permission to execute a tool.
func (s *Server) RequestToolPermission(ctx context.Context, req *loomv1.ToolPermissionRequest) (*loomv1.ToolPermissionResponse, error) {
	if req.SessionId == "" {
		return nil, status.Error(codes.InvalidArgument, "session_id is required")
	}
	if req.ToolName == "" {
		return nil, status.Error(codes.InvalidArgument, "tool_name is required")
	}

	// TODO: Implement permission request mechanism
	// This should:
	// 1. Store the permission request
	// 2. Send notification to client (via streaming or callback)
	// 3. Wait for user response with timeout
	// 4. Return the user's decision
	return nil, status.Error(codes.Unimplemented, "tool permission requests not yet implemented")
}

// Helper functions

// Scalar cost sources do not distinguish a recorded zero from an unknown cost.
func knownCostUSD(cost float64) *float64 {
	if cost == 0 {
		return nil
	}
	return &cost
}

// ConvertSession converts an agent.Session to proto format, merging artifacts/sessions/<id>/metadata.json when present.
func ConvertSession(s *agent.Session) *loomv1.Session {
	return convertSession(s, true)
}

// convertSession optionally skips disk metadata reads (used for ListSessions to avoid O(n) I/O).
func convertSession(s *agent.Session, enrichFromArtifactDisk bool) *loomv1.Session {
	if s == nil {
		return nil
	}
	md := sessionMetadataFromContext(s)
	backend := ""
	if md != nil {
		backend = md["backend"]
	}
	p := &loomv1.Session{
		Id:                s.ID,
		Name:              s.Name,
		Backend:           backend,
		CreatedAt:         s.CreatedAt.Unix(),
		UpdatedAt:         s.UpdatedAt.Unix(),
		State:             "active",
		TotalCostUsd:      knownCostUSD(s.TotalCostUSD),
		ConversationCount: s.MessageCount(),
		Metadata:          md,
		AgentId:           s.AgentID,
		AgentName:         artifacts.AgentNameFromSession(s),
		StartedAt:         s.CreatedAt.UTC().Format(time.RFC3339),
	}
	if enrichFromArtifactDisk && artifacts.SessionMetadataEnabled() {
		mergeArtifactMetadataIntoProto(p, s.ID)
	}
	if artifacts.SessionMetadataEnabled() && enrichFromArtifactDisk && p.MetadataStatus == "" {
		p.MetadataStatus = "active"
	}
	return p
}

// ConvertMessage converts an agent.Message to proto format.
func ConvertMessage(m *agent.Message) *loomv1.Message {
	return &loomv1.Message{
		Id:        m.ID,
		Role:      m.Role,
		Content:   m.Content,
		Timestamp: m.Timestamp.Unix(),
	}
}

// ConvertTool converts a shuttle.Tool to proto format with rich metadata.
// Attempts to load metadata from YAML files; falls back to basic info if not found.
// Logs warnings if metadata loading fails but continues with basic tool definition.
func ConvertTool(t shuttle.Tool) *loomv1.ToolDefinition {
	def := &loomv1.ToolDefinition{
		Name:        t.Name(),
		Description: t.Description(),
	}

	// Try to load rich metadata for builtin tools
	meta, err := builtin.LoadMetadata(t.Name())
	if err != nil {
		// Log error but continue with basic definition
		fmt.Fprintf(os.Stderr, "Warning: failed to load metadata for tool %s: %v\n", t.Name(), err)
		return def
	}
	if meta == nil {
		// No metadata file found (not an error - tool may not have metadata yet)
		return def
	}

	// Populate rich metadata fields
	def.Category = meta.Category
	def.Capabilities = meta.Capabilities
	def.Keywords = meta.Keywords
	def.Providers = meta.Providers
	def.BestPractices = meta.BestPractices

	// Convert use cases
	def.UseCases = convertUseCases(meta.UseCases)

	// Convert conflicts
	def.Conflicts = convertConflicts(meta.Conflicts)

	// Convert alternatives
	def.Alternatives = convertAlternatives(meta.Alternatives)

	// Convert complements
	def.Complements = convertComplements(meta.Complements)

	// Convert examples
	def.Examples = convertExamples(meta.Examples)

	// Convert prerequisites
	def.Prerequisites = convertPrerequisites(meta.Prerequisites)

	// Convert common errors
	def.CommonErrors = convertCommonErrors(meta.CommonErrors)

	// Convert rate limit
	if meta.RateLimit != nil {
		def.RateLimit = convertRateLimit(meta.RateLimit)
	}

	return def
}

// Helper functions to convert metadata types to proto types

func convertUseCases(useCases []metadata.UseCase) []*loomv1.ToolUseCase {
	result := make([]*loomv1.ToolUseCase, len(useCases))
	for i, uc := range useCases {
		result[i] = &loomv1.ToolUseCase{
			Title:     uc.Title,
			WhenToUse: uc.WhenToUse,
			Example:   uc.Example,
			NotFor:    uc.NotFor,
		}
	}
	return result
}

func convertConflicts(conflicts []metadata.Conflict) []*loomv1.ToolConflict {
	result := make([]*loomv1.ToolConflict, len(conflicts))
	for i, c := range conflicts {
		result[i] = &loomv1.ToolConflict{
			ToolName:        c.ToolName,
			Reason:          c.Reason,
			WhenPreferThis:  c.WhenPreferThis,
			WhenPreferOther: c.WhenPreferOther,
			Severity:        c.Severity,
		}
	}
	return result
}

func convertAlternatives(alternatives []metadata.Alternative) []*loomv1.ToolAlternative {
	result := make([]*loomv1.ToolAlternative, len(alternatives))
	for i, a := range alternatives {
		result[i] = &loomv1.ToolAlternative{
			ToolName: a.ToolName,
			When:     a.When,
			Benefits: a.Benefits,
		}
	}
	return result
}

func convertComplements(complements []metadata.Complement) []*loomv1.ToolComplement {
	result := make([]*loomv1.ToolComplement, len(complements))
	for i, c := range complements {
		result[i] = &loomv1.ToolComplement{
			ToolName: c.ToolName,
			Scenario: c.Scenario,
			Example:  c.Example,
		}
	}
	return result
}

func convertExamples(examples []metadata.Example) []*loomv1.ToolExample {
	result := make([]*loomv1.ToolExample, len(examples))
	for i, e := range examples {
		// Marshal input/output to JSON strings
		inputJSON, _ := json.Marshal(e.Input)
		outputJSON, _ := json.Marshal(e.Output)

		// Combine name and description for proto description field
		desc := e.Name
		if e.Description != "" {
			desc = desc + ": " + e.Description
		}
		if e.Explanation != "" {
			desc = desc + " (" + e.Explanation + ")"
		}

		result[i] = &loomv1.ToolExample{
			Description: desc,
			Input:       string(inputJSON),
			Output:      string(outputJSON),
		}
	}
	return result
}

func convertPrerequisites(prerequisites []metadata.Prerequisite) []*loomv1.ToolPrerequisite {
	result := make([]*loomv1.ToolPrerequisite, len(prerequisites))
	for i, p := range prerequisites {
		result[i] = &loomv1.ToolPrerequisite{
			Name:        p.Name,
			RequiredFor: p.RequiredFor,
			EnvVars:     p.EnvVars,
			HowToGet:    p.HowToGet,
			Fallback:    p.Fallback,
		}
	}
	return result
}

func convertCommonErrors(errors []metadata.CommonError) []*loomv1.ToolCommonError {
	result := make([]*loomv1.ToolCommonError, len(errors))
	for i, e := range errors {
		result[i] = &loomv1.ToolCommonError{
			Error:    e.Error,
			Cause:    e.Cause,
			Solution: e.Solution,
		}
	}
	return result
}

func convertRateLimit(rateLimit *metadata.RateLimit) *loomv1.RateLimitInfo {
	// The proto RateLimitInfo has fixed fields (requests_per_minute, requests_per_hour)
	// but metadata.RateLimit is flexible (map of provider -> limit per month)
	// For now, return basic info with notes about provider-specific limits

	notes := rateLimit.Notes
	if len(rateLimit.Limits) > 0 {
		if notes != "" {
			notes += ". "
		}
		notes += "Provider limits: "
		first := true
		for provider, limit := range rateLimit.Limits {
			if !first {
				notes += ", "
			}
			notes += fmt.Sprintf("%s: %d/month", provider, limit)
			first = false
		}
	}

	return &loomv1.RateLimitInfo{
		RequestsPerMinute: 0, // Not specified in metadata
		RequestsPerHour:   0, // Not specified in metadata
		Notes:             notes,
	}
}

// GenerateSessionID generates a new session ID.
func GenerateSessionID() string {
	return fmt.Sprintf("sess_%s", uuid.New().String()[:8])
}
