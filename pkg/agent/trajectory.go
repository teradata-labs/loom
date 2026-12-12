package agent

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/teradata-labs/loom/pkg/shuttle"
	"github.com/teradata-labs/loom/pkg/types"
	"go.uber.org/zap"
)

type trajectoryTurnKey struct{}
type trajectoryTurn struct {
	id      string
	session string
	index   *int64
}

func (a *Agent) trajectoryEnabled(ctx Context) bool {
	return ctx != nil && ctx.Session() != nil && a.trajectory.Enabled(types.UserIDFromContext(ctx))
}
func (a *Agent) recordTrajectory(ctx Context, kind string, data map[string]any) {
	if !a.trajectoryEnabled(ctx) {
		return
	}
	if t, ok := ctx.Value(trajectoryTurnKey{}).(trajectoryTurn); ok && t.session == ctx.Session().ID {
		data["turnId"] = t.id
		if t.index != nil {
			data["turn"] = *t.index
		}
	}
	if err := a.trajectory.Record(ctx, types.UserIDFromContext(ctx), ctx.Session().ID, kind, data); err != nil {
		// Never log raw prompts/tool data or fail a conversation due to tracing.
		zap.L().Warn("native trajectory capture failed", zap.String("event_type", kind))
	}
}

func hasTrajectoryTurn(ctx Context) bool {
	t, ok := ctx.Value(trajectoryTurnKey{}).(trajectoryTurn)
	return ok && t.session == ctx.Session().ID
}

func (a *Agent) beginTrajectoryTurn(ctx Context, mode string) Context {
	t := trajectoryTurn{id: uuid.NewString(), session: ctx.Session().ID}
	// A crash resume is a new capture invocation, not the interrupted turn.
	// Its original ordinal may be unavailable, so emit a fresh turnId without
	// a turn index rather than inventing or reusing a misleading ordinal.
	if mode != "crash-resume" {
		if c, ok := ctx.(interface{ TurnIndex() int64 }); ok {
			n := c.TurnIndex()
			t.index = &n
		}
	}
	if c, ok := ctx.(*agentContext); ok {
		clone := *c
		clone.Context = context.WithValue(c.Context, trajectoryTurnKey{}, t)
		ctx = &clone
	} else {
		ctx = &contextWithValue{Context: ctx, key: trajectoryTurnKey{}, val: t}
	}
	data := map[string]any{"agentId": a.id, "mode": mode}
	if c, ok := ctx.(interface{ UserMessage() string }); ok && mode == "conversation" {
		data["userMessage"] = c.UserMessage()
	}
	a.recordTrajectory(ctx, "turn/start", data)
	return ctx
}

func trajectoryErrorText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
func (a *Agent) endTrajectoryTurn(ctx Context, r *Response, err error) {
	state := "completed"
	if err != nil {
		state = "failed"
		var parked *TurnParkedError
		if errors.As(err, &parked) {
			state = "parked"
		} else if errors.Is(err, context.Canceled) {
			state = "cancelled"
		}
	}
	data := map[string]any{"state": state, "error": trajectoryErrorText(err)}
	if r != nil {
		data["content"] = r.Content
		data["usage"] = r.TurnUsage
		data["llmCalls"] = r.TurnLLMCalls
	}
	a.recordTrajectory(ctx, "turn/end", data)
}

// Record each actual provider attempt, including retries, rather than just
// successful assistant messages. These are Loom's normalized provider inputs,
// not a claim to have the provider's opaque wire payload.
func (a *Agent) tracedModelAttempt(ctx Context, messages []Message, tools []shuttle.Tool, call func() (*LLMResponse, error)) (*LLMResponse, error) {
	if !a.trajectoryEnabled(ctx) {
		return call()
	}
	id := uuid.NewString()
	schemas := make([]map[string]any, 0, len(tools))
	for _, t := range tools {
		schemas = append(schemas, map[string]any{"name": t.Name(), "description": t.Description(), "inputSchema": t.InputSchema()})
	}
	a.recordTrajectory(ctx, "model/request", map[string]any{"attemptId": id, "name": a.llm.Model(), "provider": a.llm.Name(), "messages": messages, "tools": schemas})
	start := time.Now()
	r, err := call()
	data := map[string]any{"attemptId": id, "name": a.llm.Model(), "durationMs": time.Since(start).Milliseconds(), "error": trajectoryErrorText(err)}
	if r != nil {
		data["content"] = r.Content
		data["toolCalls"] = r.ToolCalls
		data["usage"] = r.Usage
		data["stopReason"] = r.StopReason
		data["thinking"] = r.Thinking
	}
	a.recordTrajectory(ctx, "model/response", data)
	return r, err
}
