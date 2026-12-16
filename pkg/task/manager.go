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

package task

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/communication"
	"github.com/teradata-labs/loom/pkg/memory"
	"github.com/teradata-labs/loom/pkg/observability"
)

// Bus topics for task lifecycle events.
const (
	TopicTaskCreated   = "task.created"
	TopicTaskClaimed   = "task.claimed"
	TopicTaskReleased  = "task.released"
	TopicTaskCompleted = "task.completed"
	TopicTaskBlocked   = "task.blocked"
	TopicTaskUpdated   = "task.updated"
	TopicTaskDeleted   = "task.deleted"
	TopicBoardUpdated  = "board.updated"
)

// Manager provides business logic on top of TaskStore.
// It handles cycle detection, auto-status propagation, event publishing,
// WIP limit enforcement, and task compaction.
type Manager struct {
	store       TaskStore
	bus         *communication.MessageBus // optional, nil = no events
	graphMemory memory.GraphMemoryStore   // optional, nil = no memory integration
	// memoryPolicy reports whether task-completion memories may be recorded
	// for the task's owner agent. nil = allowed whenever graphMemory is set.
	memoryPolicy func(agentID string) bool
	tracer       observability.Tracer
	logger       *zap.Logger
}

// NewManager creates a new task manager.
func NewManager(store TaskStore, bus *communication.MessageBus, tracer observability.Tracer, logger *zap.Logger) *Manager {
	if tracer == nil {
		tracer = observability.NewNoOpTracer()
	}
	if logger == nil {
		logger = zap.NewNop()
	}
	return &Manager{store: store, bus: bus, tracer: tracer, logger: logger}
}

// Store returns the underlying TaskStore for direct access when needed.
func (m *Manager) Store() TaskStore {
	return m.store
}

// SetBus sets the message bus for event publishing. This supports two-phase
// initialization where the Manager is created before the bus is available.
func (m *Manager) SetBus(bus *communication.MessageBus) {
	m.bus = bus
}

// SetGraphMemory sets the graph memory store for auto-creating memories
// when tasks are completed. Supports two-phase initialization.
func (m *Manager) SetGraphMemory(store memory.GraphMemoryStore) {
	m.graphMemory = store
}

// SetGraphMemoryPolicy installs the per-agent gate consulted before a
// task-completion memory is written into the owner agent's partition. The
// task manager is server-wide while graph memory is opted in/out per agent
// in YAML; without this gate a `graph_memory.enabled: false` agent still
// accrues an "experience" memory on every closed task.
func (m *Manager) SetGraphMemoryPolicy(allowed func(agentID string) bool) {
	m.memoryPolicy = allowed
}

// MemoryRecordingAllowed reports whether task-completion memories may be
// recorded for agentID: a graph memory store must be wired and the installed
// policy (if any) must permit it.
func (m *Manager) MemoryRecordingAllowed(agentID string) bool {
	if m.graphMemory == nil {
		return false
	}
	if m.memoryPolicy == nil {
		return true
	}
	return m.memoryPolicy(agentID)
}

// =============================================================================
// Task CRUD (delegates to store, adds events + history)
// =============================================================================

// CreateTask creates a task and publishes a task.created event.
func (m *Manager) CreateTask(ctx context.Context, t *Task) (*Task, error) {
	ctx, span := m.tracer.StartSpan(ctx, "task_manager.create")
	defer m.tracer.EndSpan(span)

	created, err := m.store.CreateTask(ctx, t)
	if err != nil {
		return nil, err
	}

	m.recordHistory(ctx, created.ID, "created", "", StatusName(created.Status), t.OwnerAgentID, "")
	m.publishEvent(ctx, TopicTaskCreated, created, t.OwnerAgentID)

	return created, nil
}

// GetTaskByIdempotencyKey returns the task that owns the given idempotency
// key, or (nil, nil) when no such task exists. Pass-through to the store.
func (m *Manager) GetTaskByIdempotencyKey(ctx context.Context, key string) (*Task, error) {
	return m.store.GetTaskByIdempotencyKey(ctx, key)
}

// HasOpenSkillTasks returns true when at least one task with the given
// (skill, session) prefix is still in flight. Used by the skills
// orchestrator to keep skills sticky while they have open work.
func (m *Manager) HasOpenSkillTasks(ctx context.Context, skillName, sessionID string) (bool, error) {
	return m.store.HasOpenSkillTasks(ctx, skillName, sessionID)
}

// ListBySkillRun returns every non-deleted task emitted by the given
// (skill, session) tuple, regardless of status. Used by the end-of-turn
// hygiene auditor to inventory the active skill's tasks. Returns an
// empty slice (never nil) when no tasks match.
func (m *Manager) ListBySkillRun(ctx context.Context, skillName, sessionID string) ([]*Task, error) {
	return m.store.ListBySkillRun(ctx, skillName, sessionID)
}

// CreateTaskIdempotent looks up an existing task by SkillIdempotencyKey and
// returns it when present; otherwise it creates the task normally. The
// boolean return is true when the task was newly created (and history +
// event were emitted) and false when an existing task was returned.
//
// Callers that supply an empty SkillIdempotencyKey degrade to plain
// CreateTask semantics — the lookup is only meaningful for non-empty keys.
//
// Used by the skills task emitter to dedupe concurrent skill activations
// for the same (skill, session, step) tuple.
func (m *Manager) CreateTaskIdempotent(ctx context.Context, t *Task) (*Task, bool, error) {
	ctx, span := m.tracer.StartSpan(ctx, "task_manager.create_idempotent")
	defer m.tracer.EndSpan(span)

	if t.SkillIdempotencyKey != "" {
		existing, err := m.store.GetTaskByIdempotencyKey(ctx, t.SkillIdempotencyKey)
		if err != nil {
			return nil, false, err
		}
		if existing != nil {
			return existing, false, nil
		}
	}

	created, err := m.store.CreateTask(ctx, t)
	if err != nil {
		return nil, false, err
	}

	m.recordHistory(ctx, created.ID, "created", "", StatusName(created.Status), t.OwnerAgentID, "")
	m.publishEvent(ctx, TopicTaskCreated, created, t.OwnerAgentID)
	return created, true, nil
}

// countFallbackPageSize is the page size used when a store cannot aggregate.
const countFallbackPageSize = 500

// countFallbackMaxPages bounds the fallback scan. At the default page size this
// covers 250k tasks; beyond that the count is reported as reached-the-bound
// rather than silently wrong.
const countFallbackMaxPages = 500

// CountByStatus returns per-status task counts.
//
// Uses the store's aggregate when it implements StatusCounter — one query,
// independent of board size. Otherwise pages through ListTasks and accumulates,
// which is slower, and exact only because both in-repo stores now order pages
// on a unique tiebreak (created_at alone is second-resolution, and OFFSET
// paging over non-unique keys double-counts and drops rows across page
// boundaries). A downstream store without a total order can still return
// approximate counts here. The previous implementation fetched a single capped
// page and silently under-reported any board larger than the cap.
func (m *Manager) CountByStatus(ctx context.Context, opts CountByStatusOpts) (StatusCounts, error) {
	ctx, span := m.tracer.StartSpan(ctx, "task_manager.count_by_status")
	defer m.tracer.EndSpan(span)

	if counter, ok := m.store.(StatusCounter); ok {
		span.SetAttribute("path", "aggregate")
		return counter.CountByStatus(ctx, opts)
	}

	span.SetAttribute("path", "paged_fallback")
	return m.countByStatusPaged(ctx, opts)
}

// countByStatusPaged accumulates counts by walking every matching task.
//
// Correct but O(n) in rows transferred. A store that cares about this path
// should implement StatusCounter; the log line below says so explicitly rather
// than letting the cost stay invisible.
func (m *Manager) countByStatusPaged(ctx context.Context, opts CountByStatusOpts) (StatusCounts, error) {
	var counts StatusCounts

	for page := 0; page < countFallbackMaxPages; page++ {
		batch, _, err := m.store.ListTasks(ctx, ListTasksOpts{
			BoardID:           opts.BoardID,
			ExcludeCreatedVia: opts.ExcludeCreatedVia,
			Limit:             countFallbackPageSize,
			Offset:            page * countFallbackPageSize,
		})
		if err != nil {
			return StatusCounts{}, fmt.Errorf("count by status (paged): %w", err)
		}
		for _, t := range batch {
			counts.Add(t.Status, 1)
		}
		if len(batch) < countFallbackPageSize {
			return counts, nil
		}
	}

	m.logger.Warn("count by status hit the fallback page bound; counts may be short",
		zap.String("board_id", opts.BoardID),
		zap.Int("max_rows", countFallbackPageSize*countFallbackMaxPages),
		zap.String("remedy", "implement task.StatusCounter on the store"))
	return counts, nil
}

// GetTask retrieves a task by ID and populates ChildIDs.
func (m *Manager) GetTask(ctx context.Context, id string) (*Task, error) {
	t, err := m.store.GetTask(ctx, id)
	if err != nil {
		return nil, err
	}
	m.populateChildIDs(ctx, t)
	return t, nil
}

// UpdateTask updates a task and publishes a task.updated event.
func (m *Manager) UpdateTask(ctx context.Context, t *Task, fields []string) (*Task, error) {
	ctx, span := m.tracer.StartSpan(ctx, "task_manager.update")
	defer m.tracer.EndSpan(span)

	updated, err := m.store.UpdateTask(ctx, t, fields)
	if err != nil {
		return nil, err
	}

	m.publishEvent(ctx, TopicTaskUpdated, updated, "")
	return updated, nil
}

// DeleteTask soft-deletes a task and records history + event.
func (m *Manager) DeleteTask(ctx context.Context, id string) error {
	ctx, span := m.tracer.StartSpan(ctx, "task_manager.delete")
	defer m.tracer.EndSpan(span)

	// Capture status before delete for history.
	existing, _ := m.store.GetTask(ctx, id)

	if err := m.store.DeleteTask(ctx, id); err != nil {
		return err
	}

	oldStatus := ""
	if existing != nil {
		oldStatus = StatusName(existing.Status)
	}
	m.recordHistory(ctx, id, "deleted", oldStatus, "", "", "")
	m.publishEvent(ctx, TopicTaskDeleted, existing, "")
	return nil
}

// ListTasks lists tasks with filtering and pagination.
func (m *Manager) ListTasks(ctx context.Context, opts ListTasksOpts) ([]*Task, int, error) {
	return m.store.ListTasks(ctx, opts)
}

// =============================================================================
// Workflow Operations (claim, release, close, transition)
// =============================================================================

// ClaimTask atomically claims a task for an agent session.
// Enforces WIP limits if the task's board has a lane with a WIP limit set.
func (m *Manager) ClaimTask(ctx context.Context, taskID, agentID, sessionID string) (*Task, error) {
	ctx, span := m.tracer.StartSpan(ctx, "task_manager.claim")
	defer m.tracer.EndSpan(span)

	// Respect the order its dependencies set (see AddDependency).
	if err := m.checkClaimOrder(ctx, taskID); err != nil {
		return nil, err
	}

	// Check WIP limits before claiming.
	if err := m.checkWIPLimit(ctx, taskID); err != nil {
		return nil, err
	}

	claimed, err := m.store.ClaimTask(ctx, taskID, agentID, sessionID)
	if err != nil {
		return nil, err
	}

	m.recordHistory(ctx, taskID, "claimed", StatusName(loomv1.TaskStatus_TASK_STATUS_OPEN), StatusName(claimed.Status), agentID, sessionID)
	m.publishEvent(ctx, TopicTaskClaimed, claimed, agentID)

	return claimed, nil
}

// ReleaseTask releases a claim, returning the task to OPEN status.
func (m *Manager) ReleaseTask(ctx context.Context, taskID, sessionID string) (*Task, error) {
	ctx, span := m.tracer.StartSpan(ctx, "task_manager.release")
	defer m.tracer.EndSpan(span)

	released, err := m.store.ReleaseTask(ctx, taskID, sessionID)
	if err != nil {
		return nil, err
	}

	m.recordHistory(ctx, taskID, "released", StatusName(loomv1.TaskStatus_TASK_STATUS_IN_PROGRESS), StatusName(released.Status), "", sessionID)
	m.publishEvent(ctx, TopicTaskReleased, released, "")

	return released, nil
}

// ErrTaskAlreadyTerminal reports a close/cancel that found the task already in
// a terminal status. Stores return it so the manager can treat a lost
// close-race as the benign no-op it is — WITHOUT re-recording history,
// re-publishing task.completed, or re-feeding graph memory a completion, which
// is what an unguarded double close did. Downstream stores that never return
// it keep their current behavior.
var ErrTaskAlreadyTerminal = errors.New("task already in a terminal status")

// CloseTask marks a task as DONE and auto-completes the parent if all siblings are done.
func (m *Manager) CloseTask(ctx context.Context, taskID, reason string) (*Task, error) {
	ctx, span := m.tracer.StartSpan(ctx, "task_manager.close")
	defer m.tracer.EndSpan(span)

	// Capture old status before closing for history.
	existing, err := m.store.GetTask(ctx, taskID)
	if err != nil {
		return nil, err
	}
	if existing == nil {
		// Some stores report absence as (nil, nil) — this round's whole theme
		// was a store returning a shape the manager didn't expect. CancelTask
		// gained this guard in round 6; the close path dereferenced unguarded.
		return nil, fmt.Errorf("close task %s: not found", taskID)
	}
	oldStatus := StatusName(existing.Status)

	closed, err := m.store.CloseTask(ctx, taskID, reason)
	if errors.Is(err, ErrTaskAlreadyTerminal) {
		// Someone else's close won the race. The row is already settled; firing
		// the side effects again is the harm the sentinel exists to prevent.
		if closed == nil {
			// The sentinel's contract is (settled task, sentinel), but a store
			// can report the sentinel alone. Every caller of this branch
			// dereferences the result — task_board's close tool builds a
			// detail map from it — so returning (nil, nil) turns a benign
			// double close into a panic. The pre-close read is the settled row.
			return existing, nil
		}
		return closed, nil
	}
	if err != nil {
		return nil, err
	}

	m.recordHistory(ctx, taskID, "closed", oldStatus, StatusName(closed.Status), existing.AssigneeAgentID, existing.ClaimedBySession)
	m.publishEvent(ctx, TopicTaskCompleted, closed, "")

	// Auto-create graph memory summarizing the completed task.
	m.rememberTaskCompletion(ctx, closed)

	// Auto-unblock tasks that were waiting on this task as a blocker.
	m.tryUnblockDependents(ctx, taskID)

	// Auto-complete parent if all children are done.
	if closed.ParentID != "" {
		m.tryAutoCompleteParent(ctx, closed.ParentID)
	}

	return closed, nil
}

// CancelTask marks a task as CANCELLED with a reason. Like CloseTask it is a
// terminal transition: it stamps closed_at, releases any claim
// (assignee/session/claimed_at), unblocks dependents that were waiting on
// this task, and settles the parent when every child is now terminal. Unlike
// CloseTask it publishes task.updated (not task.completed) and creates no
// completion memory — cancellation is not an accomplishment.
func (m *Manager) CancelTask(ctx context.Context, taskID, reason string) (*Task, error) {
	ctx, span := m.tracer.StartSpan(ctx, "task_manager.cancel")
	defer m.tracer.EndSpan(span)

	existing, err := m.store.GetTask(ctx, taskID)
	if err != nil {
		return nil, err
	}
	if existing == nil {
		return nil, fmt.Errorf("task %s not found", taskID)
	}
	oldStatus := StatusName(existing.Status)
	oldAssignee := existing.AssigneeAgentID
	oldSession := existing.ClaimedBySession

	// A cancel that finds the row already settled is the same benign no-op a
	// double close is: no history, no event, no unblock — and, above all, no
	// flip of a DONE row to CANCELLED. The sentinel's doc always said
	// "close/cancel"; until this guard only CloseTask honoured it.
	if IsTerminal(existing.Status) {
		span.SetAttribute("path", "already_terminal")
		return existing, nil
	}

	var cancelled *Task
	if canceller, ok := m.store.(TaskCanceller); ok {
		// One statement with a status predicate: the store decides the race,
		// not this goroutine's stale read.
		span.SetAttribute("path", "guarded")
		cancelled, err = canceller.CancelTask(ctx, taskID, reason)
		if errors.Is(err, ErrTaskAlreadyTerminal) {
			if cancelled == nil {
				return existing, nil
			}
			return cancelled, nil
		}
		if err != nil {
			return nil, err
		}
	} else {
		// Read-modify-write fallback for stores without the capability. The
		// IsTerminal check above closes the sequential cases (double cancel,
		// cancel after close); a close that lands between that read and this
		// write can still be overwritten here, which is what TaskCanceller
		// exists to prevent.
		span.SetAttribute("path", "update_fallback")
		now := time.Now().UTC()
		existing.Status = loomv1.TaskStatus_TASK_STATUS_CANCELLED
		existing.CloseReason = reason
		existing.ClosedAt = &now
		existing.AssigneeAgentID = ""
		existing.ClaimedBySession = ""
		existing.ClaimedAt = nil

		cancelled, err = m.store.UpdateTask(ctx, existing, nil)
		if err != nil {
			return nil, err
		}
		if cancelled == nil {
			return nil, fmt.Errorf("task %s: store returned no row from cancel", taskID)
		}
	}

	m.recordHistory(ctx, taskID, "cancelled", oldStatus, StatusName(cancelled.Status), oldAssignee, oldSession)
	m.publishEvent(ctx, TopicTaskUpdated, cancelled, "")

	// CANCELLED is terminal: tasks blocked on this one can proceed.
	m.tryUnblockDependents(ctx, taskID)

	// Settle the parent if this was the last non-terminal child.
	if cancelled.ParentID != "" {
		m.tryAutoCompleteParent(ctx, cancelled.ParentID)
	}

	return cancelled, nil
}

// SetAcceptanceCriteria atomically sets a task's write-once acceptance
// criteria (store-enforced guard, see TaskStore.SetAcceptanceCriteria) and
// publishes a task.updated event on success. Returns an error wrapping
// ErrAcceptanceCriteriaLocked when different criteria are already set.
func (m *Manager) SetAcceptanceCriteria(ctx context.Context, taskID, criteria string) (*Task, error) {
	ctx, span := m.tracer.StartSpan(ctx, "task_manager.set_acceptance_criteria")
	defer m.tracer.EndSpan(span)

	updated, err := m.store.SetAcceptanceCriteria(ctx, taskID, criteria)
	if err != nil {
		return nil, err
	}
	m.publishEvent(ctx, TopicTaskUpdated, updated, "")
	return updated, nil
}

// TransitionTask changes task status with validation.
func (m *Manager) TransitionTask(ctx context.Context, taskID string, newStatus loomv1.TaskStatus) (*Task, error) {
	ctx, span := m.tracer.StartSpan(ctx, "task_manager.transition")
	defer m.tracer.EndSpan(span)

	existing, err := m.store.GetTask(ctx, taskID)
	if err != nil {
		return nil, err
	}
	oldStatus := StatusName(existing.Status)

	transitioned, err := m.store.TransitionTask(ctx, taskID, newStatus)
	if err != nil {
		return nil, err
	}

	details := ""
	if transitioned.Status == loomv1.TaskStatus_TASK_STATUS_BLOCKED {
		// Nothing in Loom moves a task to BLOCKED on its own any more, so a
		// move here is a hold someone asked for. Marked so the dependency
		// release (tryUnblock) leaves it alone; see explicitHoldDetails.
		details = explicitHoldDetails
	}
	m.recordHistoryWithDetails(ctx, taskID, "transitioned", oldStatus, StatusName(transitioned.Status), "", "", details)

	if newStatus == loomv1.TaskStatus_TASK_STATUS_BLOCKED {
		m.publishEvent(ctx, TopicTaskBlocked, transitioned, "")
	} else {
		m.publishEvent(ctx, TopicTaskUpdated, transitioned, "")
	}

	// Moving into a finished state releases dependents the way CloseTask and
	// CancelTask do. DEFERRED counts as finished for readiness (IsTerminal), but
	// only close and cancel used to unblock, so a deferred first step left a
	// chain created before AddDependency stopped auto-blocking stuck BLOCKED.
	// Only those legacy auto-blocks are released: an explicit hold stays.
	if IsTerminal(transitioned.Status) {
		m.tryUnblockDependents(ctx, taskID)
	}

	return transitioned, nil
}

// =============================================================================
// Dependencies (with cycle detection)
// =============================================================================

// AddDependency adds a dependency edge after checking for cycles.
//
// A BLOCKS edge records ORDER: from_task runs after to_task. It does not change
// either task's status. It used to move the dependent to BLOCKED until its
// blocker finished, and boards read BLOCKED as "waiting on someone", so every
// chain an agent or a skill planned (and every workflow's later stages) read as
// stuck on the user from the moment it was created. Order is enforced where
// it matters instead: the ready front skips a task whose blocker is unfinished,
// ClaimTask refuses one (ErrTaskNotReady), and IsReady answers the question
// directly. BLOCKED is left to its real meaning, a wait on a person or an
// outside system, set explicitly with TransitionTask.
func (m *Manager) AddDependency(ctx context.Context, dep *TaskDependency) error {
	ctx, span := m.tracer.StartSpan(ctx, "task_manager.add_dependency")
	defer m.tracer.EndSpan(span)

	// Cycle detection: check if adding from→to would create a cycle.
	// Edge semantics: from_task depends on to_task (to_task blocks from_task).
	if err := m.detectCycle(ctx, dep.FromTaskID, dep.ToTaskID); err != nil {
		return err
	}
	return m.store.AddDependency(ctx, dep)
}

// ErrTaskNotReady reports a claim on a task whose BLOCKS dependencies have not
// finished. A task waiting on an earlier one is OPEN, not BLOCKED, so the
// status alone no longer keeps it from being claimed out of order.
var ErrTaskNotReady = errors.New("task is waiting on unfinished dependencies")

// IsReady reports whether every BLOCKS dependency of the task has finished.
// A task with no BLOCKS dependencies is ready.
//
// A deleted blocker does not hold its dependent, the same policy the stores'
// ready-front queries apply (they join only live blocker rows): a task the
// ready front offers must also be claimable, and deleting a finished
// predecessor used to leave its dependent listed as ready but refused on every
// claim. Any other failure to read a dependency counts as unfinished, so an
// unknown state never starts work early.
func (m *Manager) IsReady(ctx context.Context, taskID string) bool {
	finished, err := m.blockersFinished(ctx, taskID)
	return err == nil && finished
}

// blockersFinished reports whether every BLOCKS dependency of the task is
// terminal or deleted. A storage error is returned, never read as finished.
func (m *Manager) blockersFinished(ctx context.Context, taskID string) (bool, error) {
	deps, err := m.store.GetDependencies(ctx, taskID)
	if err != nil {
		return false, err
	}
	for _, dep := range deps {
		if dep.Type != loomv1.TaskDependencyType_TASK_DEPENDENCY_TYPE_BLOCKS {
			continue
		}
		blocker, err := m.store.GetTask(ctx, dep.ToTaskID)
		if err != nil {
			if isMissingTask(err) {
				continue // deleted: it no longer orders anything
			}
			return false, err
		}
		if blocker == nil {
			// Absent, reported the way some stores do: (nil, nil), the shape
			// CloseTask and CancelTask already allow for. Same as deleted.
			continue
		}
		if !IsTerminal(blocker.Status) {
			return false, nil
		}
	}
	return true, nil
}

// isMissingTask reports whether a GetTask error means the row does not exist
// (or is soft-deleted, which both stores read as absent). Both stores wrap the
// driver's no-rows error: database/sql's for SQLite, pgx's for PostgreSQL,
// which matches sql.ErrNoRows.
func isMissingTask(err error) bool {
	return errors.Is(err, sql.ErrNoRows)
}

// AddSequenceDependency records the BLOCKS edge a workflow's own stages are
// chained with (fromTask runs after toTask) and marks it (sequence in the
// edge's metadata). It orders exactly as AddDependency does: no status changes,
// and the claim waits for the predecessor. The mark tells a reader of the
// graph that the order is a run's stage order, not a wait the agent planned.
func (m *Manager) AddSequenceDependency(ctx context.Context, dep *TaskDependency) error {
	ctx, span := m.tracer.StartSpan(ctx, "task_manager.add_sequence_dependency")
	defer m.tracer.EndSpan(span)

	if err := m.detectCycle(ctx, dep.FromTaskID, dep.ToTaskID); err != nil {
		return err
	}
	if dep.Metadata == nil {
		dep.Metadata = map[string]string{}
	}
	dep.Metadata[SequenceDependencyMetadataKey] = "true"
	return m.store.AddDependency(ctx, dep)
}

// SequenceDependencyMetadataKey marks a dependency edge written by
// AddSequenceDependency. It does not change how the edge orders claims.
const SequenceDependencyMetadataKey = "sequence"

// checkClaimOrder refuses, with ErrTaskNotReady, a claim on a task whose BLOCKS
// dependencies have not finished (IsReady's rule). When a dependency or a
// blocker cannot be read, the order cannot be checked, so the claim is refused
// with the storage error, wrapped, never ErrTaskNotReady: a caller that retries
// "not ready" would wait forever on what is really a failing store.
func (m *Manager) checkClaimOrder(ctx context.Context, taskID string) error {
	finished, err := m.blockersFinished(ctx, taskID)
	if err != nil {
		return fmt.Errorf("claim %s: check dependency order: %w", taskID, err)
	}
	if !finished {
		return fmt.Errorf("claim %s: %w", taskID, ErrTaskNotReady)
	}
	return nil
}

// RemoveDependency removes a dependency edge and checks if the dependent task
// should be unblocked (transitioned from BLOCKED back to OPEN).
func (m *Manager) RemoveDependency(ctx context.Context, fromTaskID, toTaskID string) error {
	ctx, span := m.tracer.StartSpan(ctx, "task_manager.remove_dependency")
	defer m.tracer.EndSpan(span)

	if err := m.store.RemoveDependency(ctx, fromTaskID, toTaskID); err != nil {
		return err
	}

	// Check if the dependent task should be unblocked.
	m.tryUnblock(ctx, fromTaskID)

	return nil
}

// GetReadyFront returns tasks with all dependencies satisfied.
func (m *Manager) GetReadyFront(ctx context.Context, boardID string, opts ReadyFrontOpts) ([]*Task, error) {
	return m.store.GetReadyFront(ctx, boardID, opts)
}

// GetBlockedTasks returns tasks in BLOCKED status: explicit holds, and rows an earlier build
// blocked automatically. A task that only waits on an unfinished BLOCKS dependency is OPEN and
// is not listed; GetReadyFront and ClaimTask enforce that order.
func (m *Manager) GetBlockedTasks(ctx context.Context, boardID string) ([]*Task, error) {
	return m.store.GetBlockedTasks(ctx, boardID)
}

// =============================================================================
// Boards
// =============================================================================

// CreateBoard creates a new kanban board.
func (m *Manager) CreateBoard(ctx context.Context, board *TaskBoard) (*TaskBoard, error) {
	ctx, span := m.tracer.StartSpan(ctx, "task_manager.create_board")
	defer m.tracer.EndSpan(span)

	created, err := m.store.CreateBoard(ctx, board)
	if err != nil {
		return nil, err
	}
	m.publishEvent(ctx, TopicBoardUpdated, nil, "")
	return created, nil
}

// GetBoard retrieves a board by ID.
func (m *Manager) GetBoard(ctx context.Context, id string) (*TaskBoard, error) {
	return m.store.GetBoard(ctx, id)
}

// ListBoards lists all boards.
func (m *Manager) ListBoards(ctx context.Context) ([]*TaskBoard, error) {
	return m.store.ListBoards(ctx)
}

// =============================================================================
// History
// =============================================================================

// GetHistory retrieves the audit trail for a task.
func (m *Manager) GetHistory(ctx context.Context, taskID string) ([]*TaskHistoryEntry, error) {
	return m.store.GetHistory(ctx, taskID)
}

// =============================================================================
// Compaction
// =============================================================================

// CompactClosedTasks summarizes old closed tasks to reduce context token usage.
// Tasks older than maxAge with compaction_level=0 get their description and notes
// replaced with a compact summary. The summary is generated by the provided
// summarize function (typically an LLM call — wired in Phase 4 Decomposer).
// Returns the number of tasks compacted.
func (m *Manager) CompactClosedTasks(ctx context.Context, boardID string, maxAge time.Duration, summarize func(t *Task) (string, error)) (int, error) {
	ctx, span := m.tracer.StartSpan(ctx, "task_manager.compact")
	defer m.tracer.EndSpan(span)

	tasks, _, err := m.store.ListTasks(ctx, ListTasksOpts{
		BoardID: boardID,
		Status:  loomv1.TaskStatus_TASK_STATUS_DONE,
		Limit:   100,
	})
	if err != nil {
		return 0, fmt.Errorf("list tasks for compaction: %w", err)
	}

	cutoff := time.Now().Add(-maxAge)
	compacted := 0
	for _, t := range tasks {
		if t.CompactionLevel > 0 {
			continue // already compacted
		}
		if t.ClosedAt == nil || t.ClosedAt.After(cutoff) {
			continue // too recent
		}

		summary, err := summarize(t)
		if err != nil {
			m.logger.Warn("compaction summarize failed", zap.String("task_id", t.ID), zap.Error(err))
			continue
		}

		t.CompactedSummary = summary
		t.CompactionLevel = 1
		t.Description = "" // clear full content
		t.Notes = ""
		t.Approach = ""
		if _, err := m.store.UpdateTask(ctx, t, nil); err != nil {
			m.logger.Warn("compaction update failed", zap.String("task_id", t.ID), zap.Error(err))
			continue
		}
		compacted++
	}

	return compacted, nil
}

// =============================================================================
// WIP Limit Enforcement
// =============================================================================

// checkWIPLimit verifies that claiming this task won't exceed the board lane's
// work-in-progress limit. Returns an error if the limit would be exceeded.
func (m *Manager) checkWIPLimit(ctx context.Context, taskID string) error {
	t, err := m.store.GetTask(ctx, taskID)
	if err != nil {
		return err
	}
	if t.BoardID == "" {
		return nil // no board, no WIP limit
	}

	board, err := m.store.GetBoard(ctx, t.BoardID)
	if err != nil {
		return nil // board not found, allow claim
	}

	// Find the IN_PROGRESS lane and check its WIP limit.
	for _, lane := range board.Lanes {
		if lane.Status == loomv1.TaskStatus_TASK_STATUS_IN_PROGRESS && lane.WIPLimit > 0 {
			// Count current IN_PROGRESS tasks on this board.
			inProgress, _, err := m.store.ListTasks(ctx, ListTasksOpts{
				BoardID: t.BoardID,
				Status:  loomv1.TaskStatus_TASK_STATUS_IN_PROGRESS,
				Limit:   lane.WIPLimit + 1, // only need to know if we exceed
			})
			if err != nil {
				return nil // on error, allow claim
			}
			if len(inProgress) >= lane.WIPLimit {
				return fmt.Errorf("WIP limit reached: board %q lane %q has %d/%d tasks in progress",
					board.Name, lane.Name, len(inProgress), lane.WIPLimit)
			}
			break
		}
	}
	return nil
}

// =============================================================================
// Cycle Detection (DFS)
// =============================================================================

// detectCycle checks if adding an edge from→to would create a cycle in the
// BLOCKS dependency graph. Uses DFS: starting from toTaskID, follow all
// outgoing BLOCKS dependencies. If we reach fromTaskID, a cycle exists.
//
// Edge semantics: from_task depends on to_task. GetDependencies(X) returns
// edges where X is from_task_id, meaning "X depends on Y" for each result.
// So following dep.ToTaskID walks the "depends on" chain.
func (m *Manager) detectCycle(ctx context.Context, fromTaskID, toTaskID string) error {
	if fromTaskID == toTaskID {
		return fmt.Errorf("cannot add self-dependency: %s", fromTaskID)
	}

	visited := make(map[string]bool)
	return m.dfs(ctx, toTaskID, fromTaskID, visited)
}

// dfs walks outgoing dependencies from current, looking for target.
func (m *Manager) dfs(ctx context.Context, current, target string, visited map[string]bool) error {
	if current == target {
		return fmt.Errorf("adding dependency would create a cycle (path reaches %s)", target)
	}
	if visited[current] {
		return nil
	}
	visited[current] = true

	deps, err := m.store.GetDependencies(ctx, current)
	if err != nil {
		return fmt.Errorf("cycle detection: %w", err)
	}
	for _, dep := range deps {
		if dep.Type == loomv1.TaskDependencyType_TASK_DEPENDENCY_TYPE_BLOCKS {
			if err := m.dfs(ctx, dep.ToTaskID, target, visited); err != nil {
				return err
			}
		}
	}
	return nil
}

// =============================================================================
// Auto-Status Propagation
// =============================================================================

// tryAutoCompleteParent checks if all children of the parent are done.
// If so, auto-closes the parent with a reason explaining the auto-completion.
func (m *Manager) tryAutoCompleteParent(ctx context.Context, parentID string) {
	children, _, err := m.store.ListTasks(ctx, ListTasksOpts{
		ParentID: parentID,
		Limit:    1000,
	})
	if err != nil || len(children) == 0 {
		return
	}

	allDone := true
	for _, child := range children {
		if !IsTerminal(child.Status) {
			allDone = false
			break
		}
	}

	if allDone {
		parent, err := m.store.GetTask(ctx, parentID)
		if err != nil || IsTerminal(parent.Status) {
			return
		}
		oldStatus := StatusName(parent.Status)
		reason := fmt.Sprintf("auto-completed: all %d child tasks are done", len(children))
		closed, err := m.store.CloseTask(ctx, parentID, reason)
		if err != nil {
			m.logger.Warn("auto-complete parent failed", zap.String("parent_id", parentID), zap.Error(err))
			return
		}
		m.recordHistory(ctx, parentID, "auto-closed", oldStatus, StatusName(loomv1.TaskStatus_TASK_STATUS_DONE), "", "")
		m.rememberTaskCompletion(ctx, closed)
		m.publishEvent(ctx, TopicTaskCompleted, closed, "")

		// Recurse: if the parent itself has a parent, check that too.
		if parent.ParentID != "" {
			m.tryAutoCompleteParent(ctx, parent.ParentID)
		}
	}
}

// tryUnblock releases a task that AddDependency auto-blocked, once its BLOCKS
// dependencies are all finished (or deleted, as IsReady reads them).
//
// AddDependency no longer blocks anything, so this exists for the rows it
// blocked before: their BLOCKED meant "waiting on an earlier task" and ends
// with that wait. A hold someone set explicitly (TransitionTask to BLOCKED,
// marked in its history) means "waiting on a person or an outside system" and
// stays, whatever its ordering dependencies do. When the status or the history
// cannot be read the task stays blocked.
func (m *Manager) tryUnblock(ctx context.Context, taskID string) {
	t, err := m.store.GetTask(ctx, taskID)
	if err != nil || t.Status != loomv1.TaskStatus_TASK_STATUS_BLOCKED {
		return
	}
	if held, err := m.isExplicitHold(ctx, taskID); err != nil || held {
		return
	}
	if finished, err := m.blockersFinished(ctx, taskID); err != nil || !finished {
		return
	}
	_, _ = m.TransitionTask(ctx, taskID, loomv1.TaskStatus_TASK_STATUS_OPEN)
}

// explicitHoldDetails is the history detail TransitionTask records on a move to
// BLOCKED. It is what tells an explicit hold from a legacy auto-block, which
// AddDependency recorded with no detail.
const explicitHoldDetails = `{"hold":"explicit"}`

// isExplicitHold reports whether the task's latest move to BLOCKED was an
// explicit hold (see explicitHoldDetails) rather than a legacy auto-block.
func (m *Manager) isExplicitHold(ctx context.Context, taskID string) (bool, error) {
	history, err := m.store.GetHistory(ctx, taskID)
	if err != nil {
		return false, err
	}
	blocked := StatusName(loomv1.TaskStatus_TASK_STATUS_BLOCKED)
	for i := len(history) - 1; i >= 0; i-- {
		e := history[i]
		if e == nil || e.NewStatus != blocked {
			continue
		}
		var d struct {
			Hold string `json:"hold"`
		}
		// PostgreSQL stores details as jsonb and returns it re-serialised, so
		// the detail is parsed rather than compared as text.
		_ = json.Unmarshal([]byte(e.DetailsJSON), &d)
		return d.Hold == "explicit", nil
	}
	return false, nil
}

// tryUnblockDependents finds all tasks that depend on the given task (as a blocker)
// and checks if they should be unblocked now that this blocker is complete.
func (m *Manager) tryUnblockDependents(ctx context.Context, blockerTaskID string) {
	dependents, err := m.store.GetDependents(ctx, blockerTaskID)
	if err != nil {
		return
	}
	for _, dep := range dependents {
		if dep.Type == loomv1.TaskDependencyType_TASK_DEPENDENCY_TYPE_BLOCKS {
			m.tryUnblock(ctx, dep.FromTaskID)
		}
	}
}

// =============================================================================
// Helpers
// =============================================================================

// rememberTaskCompletion creates a graph memory entry when a task is completed.
// Links the memory to any entities referenced by the task. Best-effort.
func (m *Manager) rememberTaskCompletion(ctx context.Context, t *Task) {
	if t == nil || !m.MemoryRecordingAllowed(t.OwnerAgentID) {
		return
	}

	content := fmt.Sprintf("Completed task: %s\nObjective: %s\nResult: %s",
		t.Title, t.Objective, t.CloseReason)
	if t.Notes != "" {
		// Include last ~300 chars of notes for context.
		notes := t.Notes
		if len(notes) > 300 {
			notes = notes[len(notes)-300:]
		}
		content += "\nNotes: " + notes
	}

	summary := fmt.Sprintf("Task completed: %s — %s", t.Title, t.CloseReason)

	tags := append([]string{"task-completion"}, t.Tags...)
	tags = append(tags, CategoryName(t.Category))

	mem := &memory.Memory{
		AgentID:       t.OwnerAgentID,
		Content:       content,
		Summary:       summary,
		MemoryType:    "experience",
		Source:        "task",
		SourceID:      t.ID,
		MemoryAgentID: t.AssigneeAgentID,
		Tags:          tags,
		Salience:      0.75, // high-signal: validated accomplishment with structured acceptance criteria
		EntityIDs:     t.EntityIDs,
	}

	_, err := m.graphMemory.Remember(ctx, mem)
	if err != nil {
		m.logger.Warn("failed to create task completion memory",
			zap.String("task_id", t.ID),
			zap.Error(err))
	}

	// Boost salience on related entities asynchronously. This leverages
	// existing FTS search + TouchMemories (zero LLM calls) to strengthen
	// the relevance signal for entities related to the completed task.
	// The boost runs after the request returns, so it keeps the caller's
	// identity (graph memory is per user) but not the request's cancellation.
	go m.boostRelatedEntitySalience(context.WithoutCancel(ctx), t) // #nosec G118 -- intentional: background worker must outlive the request context
}

// boostRelatedEntitySalience searches graph memory for entities related to
// the task's subject matter and touches their memories to bump access count
// and last-accessed timestamp (which the salience ranking function uses).
// Best-effort, never blocks the caller, zero LLM calls.
func (m *Manager) boostRelatedEntitySalience(ctx context.Context, t *Task) {
	if t == nil || !m.MemoryRecordingAllowed(t.OwnerAgentID) {
		return
	}

	// Build a search query from the task's title + objective.
	query := t.Title
	if t.Objective != "" {
		query += " " + t.Objective
	}

	entities, err := m.graphMemory.SearchEntities(ctx, t.OwnerAgentID, query, 5)
	if err != nil {
		m.logger.Debug("salience boost: entity search failed",
			zap.String("task_id", t.ID),
			zap.Error(err))
		return
	}

	// Collect memory IDs from the found entities.
	var memoryIDs []string
	for _, ent := range entities {
		// Recall memories attached to this entity (limit 3 per entity).
		memories, recallErr := m.graphMemory.Recall(ctx, memory.RecallOpts{
			AgentID:   t.OwnerAgentID,
			EntityIDs: []string{ent.ID},
			Limit:     3,
		})
		if recallErr != nil {
			continue
		}
		for _, mem := range memories {
			memoryIDs = append(memoryIDs, mem.ID)
		}
	}

	// Also search for the skill entity if metadata contains skill_name.
	if skillName, ok := t.Metadata["skill_name"]; ok && skillName != "" {
		skillEntities, skillErr := m.graphMemory.SearchEntities(ctx, t.OwnerAgentID, skillName, 1)
		if skillErr == nil {
			for _, ent := range skillEntities {
				memories, recallErr := m.graphMemory.Recall(ctx, memory.RecallOpts{
					AgentID:   t.OwnerAgentID,
					EntityIDs: []string{ent.ID},
					Limit:     3,
				})
				if recallErr != nil {
					continue
				}
				for _, mem := range memories {
					memoryIDs = append(memoryIDs, mem.ID)
				}
			}
		}
	}

	if len(memoryIDs) == 0 {
		return
	}

	// Deduplicate memory IDs.
	seen := make(map[string]struct{}, len(memoryIDs))
	deduped := memoryIDs[:0]
	for _, id := range memoryIDs {
		if _, exists := seen[id]; !exists {
			seen[id] = struct{}{}
			deduped = append(deduped, id)
		}
	}

	if err := m.graphMemory.TouchMemories(ctx, deduped); err != nil {
		m.logger.Debug("salience boost: TouchMemories failed",
			zap.String("task_id", t.ID),
			zap.Int("memory_count", len(deduped)),
			zap.Error(err))
		return
	}

	m.logger.Debug("salience boost: touched memories on task close",
		zap.String("task_id", t.ID),
		zap.Int("entity_count", len(entities)),
		zap.Int("memory_count", len(deduped)))
}

// populateChildIDs queries child tasks and fills the ChildIDs field.
func (m *Manager) populateChildIDs(ctx context.Context, t *Task) {
	if t == nil {
		return
	}
	children, _, err := m.store.ListTasks(ctx, ListTasksOpts{
		ParentID: t.ID,
		Limit:    1000,
	})
	if err != nil {
		return
	}
	t.ChildIDs = make([]string, 0, len(children))
	for _, child := range children {
		t.ChildIDs = append(t.ChildIDs, child.ID)
	}
}

// recordHistory creates an audit trail entry. Best-effort — errors are logged, not returned.
func (m *Manager) recordHistory(ctx context.Context, taskID, action, oldStatus, newStatus, agentID, sessionID string) {
	m.recordHistoryWithDetails(ctx, taskID, action, oldStatus, newStatus, agentID, sessionID, "")
}

// recordHistoryWithDetails is recordHistory with a JSON detail on the entry.
func (m *Manager) recordHistoryWithDetails(ctx context.Context, taskID, action, oldStatus, newStatus, agentID, sessionID, details string) {
	err := m.store.RecordHistory(ctx, &TaskHistoryEntry{
		TaskID:      taskID,
		Action:      action,
		OldStatus:   oldStatus,
		NewStatus:   newStatus,
		AgentID:     agentID,
		SessionID:   sessionID,
		DetailsJSON: details,
	})
	if err != nil {
		m.logger.Warn("failed to record task history",
			zap.String("task_id", taskID),
			zap.String("action", action),
			zap.Error(err))
	}
}

// publishEvent publishes a task lifecycle event to the message bus. Best-effort.
func (m *Manager) publishEvent(ctx context.Context, topic string, t *Task, agentID string) {
	if m.bus == nil {
		return
	}

	metadata := map[string]string{
		"topic": topic,
	}
	if t != nil {
		metadata["task_id"] = t.ID
		metadata["status"] = StatusName(t.Status)
		metadata["board_id"] = t.BoardID
	}
	if agentID != "" {
		metadata["agent_id"] = agentID
	}

	var payload []byte
	if t != nil {
		payload, _ = json.Marshal(t)
	}

	msg := &loomv1.BusMessage{
		Id:        uuid.New().String(),
		Topic:     topic,
		FromAgent: agentID,
		Payload: &loomv1.MessagePayload{
			Data: &loomv1.MessagePayload_Value{Value: payload},
		},
		Metadata:  metadata,
		Timestamp: time.Now().UnixMilli(),
	}

	delivered, dropped, err := m.bus.Publish(ctx, topic, msg)
	if err != nil {
		m.logger.Warn("task event publish failed", zap.String("topic", topic), zap.Error(err))
	} else if dropped > 0 {
		m.logger.Warn("task event dropped", zap.String("topic", topic), zap.Int("delivered", delivered), zap.Int("dropped", dropped))
	}
}

// IsTerminal returns true if the status is a terminal state (DONE, DEFERRED, CANCELLED).
func IsTerminal(status loomv1.TaskStatus) bool {
	switch status {
	case loomv1.TaskStatus_TASK_STATUS_DONE,
		loomv1.TaskStatus_TASK_STATUS_DEFERRED,
		loomv1.TaskStatus_TASK_STATUS_CANCELLED:
		return true
	default:
		return false
	}
}

// PriorityName returns the human-readable name of a task priority.
func PriorityName(priority loomv1.TaskPriority) string {
	switch priority {
	case loomv1.TaskPriority_TASK_PRIORITY_CRITICAL:
		return "P0"
	case loomv1.TaskPriority_TASK_PRIORITY_HIGH:
		return "P1"
	case loomv1.TaskPriority_TASK_PRIORITY_MEDIUM:
		return "P2"
	case loomv1.TaskPriority_TASK_PRIORITY_LOW:
		return "P3"
	case loomv1.TaskPriority_TASK_PRIORITY_BACKLOG:
		return "P4"
	default:
		return "P2"
	}
}

// CategoryName returns the human-readable name of a task category.
func CategoryName(category loomv1.TaskCategory) string {
	switch category {
	case loomv1.TaskCategory_TASK_CATEGORY_RESEARCH:
		return "research"
	case loomv1.TaskCategory_TASK_CATEGORY_ANALYSIS:
		return "analysis"
	case loomv1.TaskCategory_TASK_CATEGORY_IMPLEMENTATION:
		return "implementation"
	case loomv1.TaskCategory_TASK_CATEGORY_REVIEW:
		return "review"
	case loomv1.TaskCategory_TASK_CATEGORY_WRITING:
		return "writing"
	case loomv1.TaskCategory_TASK_CATEGORY_DECISION:
		return "decision"
	case loomv1.TaskCategory_TASK_CATEGORY_INVESTIGATION:
		return "investigation"
	case loomv1.TaskCategory_TASK_CATEGORY_PLANNING:
		return "planning"
	default:
		return "other"
	}
}

// StatusName returns the human-readable name of a task status.
func StatusName(status loomv1.TaskStatus) string {
	switch status {
	case loomv1.TaskStatus_TASK_STATUS_OPEN:
		return "OPEN"
	case loomv1.TaskStatus_TASK_STATUS_IN_PROGRESS:
		return "IN_PROGRESS"
	case loomv1.TaskStatus_TASK_STATUS_BLOCKED:
		return "BLOCKED"
	case loomv1.TaskStatus_TASK_STATUS_DONE:
		return "DONE"
	case loomv1.TaskStatus_TASK_STATUS_DEFERRED:
		return "DEFERRED"
	case loomv1.TaskStatus_TASK_STATUS_CANCELLED:
		return "CANCELLED"
	default:
		return "UNSPECIFIED"
	}
}
