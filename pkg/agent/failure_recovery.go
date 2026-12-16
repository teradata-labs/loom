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

package agent

import (
	"context"
	"fmt"
	"strings"

	"go.uber.org/zap"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/failurerecovery"
	"github.com/teradata-labs/loom/pkg/memory"
	"github.com/teradata-labs/loom/pkg/observability"
	"github.com/teradata-labs/loom/pkg/prompts"
	"github.com/teradata-labs/loom/pkg/shuttle"
	"github.com/teradata-labs/loom/pkg/types"
)

// FailureRecoveryWiringDeps is everything BuildFailureRecoveryOptions needs.
// It is the single source of truth for engine construction, used by both the
// static-YAML loader (cmd/looms/cmd_serve.go) and Registry.buildAgent
// (dynamically created agents), the same way BuildSkillsOptions is shared.
type FailureRecoveryWiringDeps struct {
	// Behavior is the agent's behavior config; failure_recovery is read from it.
	Behavior *loomv1.BehaviorConfig
	// Store persists lessons; nil disables the feature.
	Store memory.GraphMemoryStore
	// Embedder is optional; nil falls back to keyword recall.
	Embedder memory.Embedder
	// PrimaryLLM is the agent's own (instrumented) provider, reused by the
	// optional LLM abstractor so no new data egress is introduced.
	PrimaryLLM LLMProvider
	// Prompts supplies the abstractor and pitfall prompt text; nil uses the
	// built-in text.
	Prompts   prompts.PromptRegistry
	AgentName string
	Logger    *zap.Logger
	// Tracer, when set, gives background lesson drafting its own span.
	Tracer observability.Tracer
}

// BuildFailureRecoveryOptions returns the agent options that enable
// failure-recovery memory, or nil when the agent did not opt in or no store is
// available.
func BuildFailureRecoveryOptions(deps FailureRecoveryWiringDeps) []Option {
	if deps.Store == nil {
		return nil
	}
	frCfg := FailureRecoveryConfigFromProto(deps.Behavior.GetFailureRecovery())
	if frCfg == nil || !frCfg.Enabled {
		return nil
	}
	// Static YAML is validated by the config loader; agents created through
	// the registry/gRPC reach here unvalidated, so reject bad settings here.
	if err := frCfg.Validate(); err != nil {
		if deps.Logger != nil {
			deps.Logger.Error("Failure-recovery memory disabled: invalid configuration",
				zap.String("agent", deps.AgentName), zap.Error(err))
		}
		return nil
	}
	var frOpts []failurerecovery.EngineOption
	if deps.Tracer != nil {
		frOpts = append(frOpts, failurerecovery.WithTracer(deps.Tracer))
	}
	if deps.Prompts != nil {
		frOpts = append(frOpts, failurerecovery.WithPromptRegistry(deps.Prompts))
	}
	if deps.Logger != nil {
		logger, agentName := deps.Logger, deps.AgentName
		frOpts = append(frOpts, failurerecovery.WithLLMAbstractorDebug(func(event string, fields map[string]any) {
			zf := make([]zap.Field, 0, len(fields)+1)
			zf = append(zf, zap.String("agent", agentName))
			for k, v := range fields {
				zf = append(zf, zap.Any(k, v))
			}
			logger.Debug("failure-recovery "+event, zf...)
		}))
	}
	if deps.PrimaryLLM != nil && (frCfg.LLMAbstraction.Enabled || frCfg.Proactive.LLMIntent) {
		frOpts = append(frOpts, failurerecovery.WithLLMAbstractor(deps.PrimaryLLM))
	}
	engine := failurerecovery.NewEngine(deps.Store, deps.Embedder, *frCfg, frOpts...)
	if deps.Logger != nil {
		deps.Logger.Info("Failure-recovery memory enabled",
			zap.String("agent", deps.AgentName),
			zap.Bool("proactive", frCfg.Proactive.Enabled),
			zap.Bool("llm_abstraction", frCfg.LLMAbstraction.Enabled))
	}
	return []Option{WithFailureRecovery(engine)}
}

// This file wires the failure-recovery memory engine into the conversation loop.
// The learn/reactive hooks live in commitToolRow (agent.go); the proactive hook
// is invoked at turn setup alongside graph-memory injection. All calls are
// best-effort and no-op when the engine is nil or disabled.
// See docs/plans/failure-recovery-memory-spec.md.

// failureRecoveryHintMarker opens an injected reactive-fix block appended to a
// failing tool result, mirroring the escalation-message convention.
const failureRecoveryHintMarker = "[Failure-Recovery Hint]"

// failureRecoveryPitfallMarker opens the proactive-pitfall note. The note rides
// the turn as a <system-reminder> user message (a TurnReminder), never the
// stored session, the same way the graph-memory note does.
const failureRecoveryPitfallMarker = "[Failure-Recovery Notes]"

// failureErrorText derives the raw error text to abstract from a tool outcome.
// The raw text never leaves the abstraction boundary â€” the engine scrubs it
// before anything is persisted or embedded.
func failureErrorText(result *shuttle.Result, err error) string {
	if err != nil {
		return err.Error()
	}
	if result != nil && result.Error != nil && result.Error.Message != "" {
		return result.Error.Message
	}
	return "unknown error"
}

// formatFailureRecoveryHint renders reactive fix hints for injection after a
// failing tool result.
func formatFailureRecoveryHint(tool string, hints []string) string {
	if len(hints) == 0 {
		return ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, "\n\n%s A similar failure of %q was recorded earlier. ", failureRecoveryHintMarker, tool)
	if len(hints) == 1 {
		fmt.Fprintf(&b, "Suggested remedy (derived from the earlier error text, not verified for this call): %s.", hints[0])
		return b.String()
	}
	b.WriteString("Suggested remedies (derived from earlier error text, not verified for this call):")
	for _, h := range hints {
		fmt.Fprintf(&b, "\n- %s", h)
	}
	return b.String()
}

// latestUserIntent returns the most recent user message content, used as the
// task intent for proactive recall. Intent is already natural-language and
// PII-lighter than tool arguments (spec §9).
func latestUserIntent(session *types.Session) string {
	msgs := session.GetMessages()
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role == "user" && !IsSystemReminder(msgs[i]) {
			return strings.TrimSpace(msgs[i].Content)
		}
	}
	return ""
}

// failureRecoveryPitfallNote performs the proactive read: it matches the task
// intent against stored problems and returns the notes as text for the turn's
// reminder, or "" when there is nothing to say. Computed per turn (and again on
// a resumed turn, since nothing of it is stored). Best-effort; gated by
// ProactiveEnabled. laneNote is the graph-memory note for the same turn; a
// remedy that restates one of its lines is dropped, and at most
// maxMergedFailureRecoveryHints remain.
func (a *Agent) failureRecoveryPitfallNote(ctx context.Context, session *types.Session, laneNote string) string {
	if !a.failureRecovery.ProactiveEnabled() {
		return ""
	}
	intent := latestUserIntent(session)
	if intent == "" {
		return ""
	}

	ctx, span := a.tracer.StartSpan(ctx, "failure_recovery.proactive")
	defer a.tracer.EndSpan(span)

	hints := a.failureRecovery.ProactiveHints(ctx, a.config.Name, intent, span)
	hints = dedupeProactiveHints(hints, laneNote)
	if len(hints) == 0 {
		return ""
	}

	span.AddEvent("failure_recovery.hint_injected", map[string]interface{}{
		"failure_recovery.hook":  "proactive",
		"failure_recovery.hints": len(hints),
	})
	return failureRecoveryPitfallMarker + " " + a.failureRecovery.PitfallDirective(ctx, hints)
}
