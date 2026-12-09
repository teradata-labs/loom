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
	"time"

	"go.uber.org/zap"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/skills/hygiene"
	"github.com/teradata-labs/loom/pkg/task"
)

// runEndOfTurnHygiene audits the active skill's tasks for hygiene
// violations and applies the configured policy. The retryCount pointer is
// incremented when a REQUIRE_FIX retry is requested so the outer loop can
// cap retries without leaking state across turns.
//
// Returns (retry, outcome). retry=true tells the caller to re-enter the
// conversation loop after the synthetic fixup message has been appended
// to the session. outcome is non-nil when the auditor actually ran and
// produced a result; the caller surfaces it into Response.Metadata.
//
// Hygiene failures are treated as non-fatal: any error during audit or
// enforcement is logged and the call returns (false, nil) so the agent
// can still hand control back to the user with whatever state it has.
func (a *Agent) runEndOfTurnHygiene(ctx context.Context, session *Session, retryCount *int) (bool, *hygiene.EnforcementOutcome) {
	if a.hygieneAuditor == nil || a.hygieneEnforcer == nil || session == nil {
		return false, nil
	}

	cfg := a.resolveHygieneConfig()
	if !a.hygieneAuditor.Enabled(cfg) {
		return false, nil
	}

	report, err := a.hygieneAuditor.Audit(ctx, session.ID, cfg)
	if err != nil {
		zap.L().Warn("end-of-turn hygiene audit failed; skipping",
			zap.String("session", session.ID),
			zap.Error(err))
		return false, nil
	}
	if !report.HasViolations() {
		return false, nil
	}

	// An agent without the task_board tool cannot act on a fix-up request:
	// asking it to update tasks it has no tool to touch costs a full LLM round
	// per retry. A host can opt such an agent out of being asked
	// (HygieneConfig.settle_without_task_tool); its unfinished steps are then
	// deferred, never closed, because the agent did not do them. Off by
	// default, so every other agent gets the configured policy as before.
	// WARN_ONLY still means "never change task state".
	if cfg.GetSettleWithoutTaskTool() && !a.canUpdateTasks() && report.Policy != loomv1.HygienePolicy_HYGIENE_POLICY_WARN_ONLY {
		return false, a.settleSkillPlan(ctx, report)
	}

	maxRetries := a.hygieneAuditor.ResolveMaxRetries(cfg)
	outcome, err := a.hygieneEnforcer.Enforce(ctx, report, *retryCount, maxRetries)
	if err != nil {
		zap.L().Warn("end-of-turn hygiene enforcement failed; surfacing partial outcome",
			zap.String("session", session.ID),
			zap.Error(err))
		return false, outcome
	}

	if outcome != nil && outcome.ShouldRetry && outcome.InjectionMessage != "" {
		// Append the synthetic message to the session so the LLM sees it on
		// the next turn as user-turn content (folded in
		// normalizeWireRoles), but persisted under its own role so it is
		// never mistaken for something the human typed.
		a.appendMessage(ctx, session, Message{
			Role:      roleHygieneInjection,
			Content:   outcome.InjectionMessage,
			AgentID:   a.GetID(),
			Timestamp: time.Now(),
		}, false)
		*retryCount++
		return true, outcome
	}

	return false, outcome
}

// resolveHygieneConfig returns the HygieneConfig from the agent's
// SkillsConfig, or nil when no skills config is wired. Nil is the signal
// to the auditor to apply defaults (enabled, REQUIRE_FIX, max_retries=2).
func (a *Agent) resolveHygieneConfig() *loomv1.HygieneConfig {
	if a.config == nil || a.config.SkillsConfig == nil {
		return nil
	}
	return a.config.SkillsConfig.Hygiene
}

// taskBoardToolName is the tool an agent updates its own tasks with.
const taskBoardToolName = "task_board"

// canUpdateTasks reports whether the agent has the task_board tool this turn.
// Read from the tool registry rather than the board config: hosts register the
// tool by hand for some agents whose config leaves it disabled.
func (a *Agent) canUpdateTasks() bool {
	if a.tools == nil {
		return false
	}
	_, ok := a.tools.Get(taskBoardToolName)
	return ok
}

// skillPlanDeferredNote is the note on a skill step the runtime deferred.
const skillPlanDeferredNote = "[hygiene] deferred at the end of the turn: the turn ended before this step ran. The %s skill planned it and this agent has no task tool to report steps one by one, so it was set aside, not done. Reopen it to carry on."

// settleSkillPlan sets aside the unfinished steps of an active skill's plan at
// the end of a turn, for an agent that has no task_board tool and whose host
// opted in (HygieneConfig.settle_without_task_tool).
//
// It never records a step as done: the runtime cannot know the agent did it,
// and CloseTask would write DONE, "Completed task" history and a completion
// memory. An OPEN or IN_PROGRESS step moves to DEFERRED with a note saying the
// turn ended before it ran. DEFERRED rather than CANCELLED because the plan is
// not abandoned: the auditor treats DEFERRED as settled, so the next turn is
// not nagged, and a person (or an agent with the tool) can reopen the step,
// while the skill's idempotent emitter hands the same rows back when the skill
// runs again in the session.
//
// A BLOCKED step is waiting on someone and is left as it is, unless deferring
// its predecessor released it (a legacy auto-block); then it is deferred too.
func (a *Agent) settleSkillPlan(ctx context.Context, report *hygiene.Report) *hygiene.EnforcementOutcome {
	outcome := &hygiene.EnforcementOutcome{
		Policy:           report.Policy,
		ViolationsFound:  len(report.Violations),
		ViolationsByKind: report.CountByKind(),
	}
	if a.taskManager == nil {
		return outcome
	}
	var blocked []hygiene.Violation
	for _, v := range report.Violations {
		if v.Task == nil {
			continue
		}
		if v.Kind == hygiene.ViolationBlockedNoHITL {
			blocked = append(blocked, v)
			continue
		}
		if a.deferSkillStep(ctx, v.Task, v.SkillName) {
			outcome.Resolved++
		}
	}
	for _, v := range blocked {
		current, err := a.taskManager.GetTask(ctx, v.Task.ID)
		if err != nil || current == nil {
			continue
		}
		if current.Status != loomv1.TaskStatus_TASK_STATUS_OPEN &&
			current.Status != loomv1.TaskStatus_TASK_STATUS_IN_PROGRESS {
			continue
		}
		if a.deferSkillStep(ctx, current, v.SkillName) {
			outcome.Resolved++
		}
	}
	return outcome
}

// deferSkillStep notes why a skill step is being set aside and moves it to
// DEFERRED. Reports whether it moved.
func (a *Agent) deferSkillStep(ctx context.Context, t *task.Task, skillName string) bool {
	note := fmt.Sprintf(skillPlanDeferredNote, skillName)
	if t.Notes == "" {
		t.Notes = note
	} else {
		t.Notes = t.Notes + "\n" + note
	}
	if _, err := a.taskManager.UpdateTask(ctx, t, []string{"notes"}); err != nil {
		zap.L().Warn("could not note a deferred skill step at the end of the turn",
			zap.String("task_id", t.ID), zap.String("skill", skillName), zap.Error(err))
	}
	if _, err := a.taskManager.TransitionTask(ctx, t.ID, loomv1.TaskStatus_TASK_STATUS_DEFERRED); err != nil {
		zap.L().Warn("could not defer a skill step at the end of the turn",
			zap.String("task_id", t.ID), zap.String("skill", skillName), zap.Error(err))
		return false
	}
	return true
}
