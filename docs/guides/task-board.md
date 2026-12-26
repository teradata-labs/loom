---
title: "Task Board Guide"
weight: 15
---

# Task Board Guide

This guide covers how to configure and use the task board system for dependency-aware work management within Loom agents.

---

## Overview

The task board gives agents the ability to:

1. **Decompose** complex goals into dependency-tracked subtasks using an LLM.
2. **Track** work via a kanban board with status transitions.
3. **Remember** what they are working on across context window compaction.

---

## Enabling the Task Board

### Server-Level Requirement

The task manager must be initialized at the server level. When running `looms serve`, the task subsystem is wired automatically if the database migrations include the task tables (migration `000003_tasks`).

### Agent Configuration

Add `task_board` to the agent's `memory` config in the agent YAML or via `AgentConfig` proto:

```yaml
memory:
  task_board:
    enabled: true
    default_board_id: "my-agent-board"
    max_depth: 3
    default_strategy: DECOMPOSE_STRATEGY_BACKWARD
    context_budget_tokens: 500
```

**Fields**:

| Field | Default | Description |
|-------|---------|-------------|
| `enabled` | false | Whether the `task_board` tool is surfaced to the agent |
| `default_board_id` | "" | Board ID used when none is specified. Empty means the agent creates/uses a board named after itself |
| `max_depth` | 3 | Maximum decomposition depth |
| `default_strategy` | BACKWARD | Default LLM decomposition strategy |
| `context_budget_tokens` | 500 | Max tokens for the task context block rendered into the system prompt. 0 disables it |
| `implicit_tasks` | on | Runtime recording of working turns as tasks. **Independent of `enabled`** and on by default — see below and the [TaskService reference](../reference/task-service.md#implicittaskconfig-field-7--runtime-task-recording) |

**What `enabled: false` does**: it hides the `task_board` tool and the task context block from the agent. Tasks already on a board stay in the store and remain readable and writable over the gRPC `TaskService`.

**What `enabled: false` does not do**: it does not stop implicit task recording. Recording is governed by `implicit_tasks` alone; with the default policy an agent that has `enabled: false` still writes one `task_boards` row per session and one task row (plus history) per turn that calls a tool or asks a human. To stop recording:

```yaml
memory:
  task_board:
    implicit_tasks:
      mode: disabled
```

The nesting under `memory:` is load-bearing — the loader warns about, and ignores, a `task_board` block anywhere else. Implicit tasks are stamped `created_via: implicit` and excluded from the agent's own task queries, so they never cost the agent context; over the `TaskService` API they are returned with that field set so a client can filter them the same way.

---

## Using the task_board Tool

When `enabled: true`, the agent has access to a `task_board` tool with 10 actions.

### Recommended Workflow

```
decompose → ready → claim → work → update notes → close → ready → claim → ...
```

### Actions

#### decompose

Break a complex goal into a dependency DAG of subtasks.

```json
{
  "action": "decompose",
  "goal": "Research and implement a caching layer for the API",
  "context": "The API currently makes redundant database calls on every request",
  "strategy": "backward"
}
```

**Parameters**:
- `goal` (required): The high-level objective to break down
- `context` (optional): Additional information for the LLM
- `strategy` (optional): `backward` (default), `forward`, or `parallel`
- `board_id` (optional): Target board (falls back to config default)
- `parent_id` (optional): Create subtasks under this parent task

**Response** includes tasks created, dependency count, and the LLM's reasoning.

**Strategies explained**:
- `backward`: Start from the goal, work backward identifying prerequisites recursively. Best for complex goals with many unknowns. Produces deep DAGs.
- `forward`: Plan sequentially from current state. Best for well-understood linear workflows. Produces pipeline-like structures.
- `parallel`: Maximize concurrent work. Best for multi-agent scenarios. Produces wide, shallow DAGs.

#### ready

Get the "ready front": tasks with all dependencies satisfied, available to claim.

```json
{
  "action": "ready",
  "board_id": "my-board"
}
```

Returns up to 10 tasks sorted by priority with their ID, title, status, priority, and assignee.

#### claim

Atomically claim a task to work on. Prevents other agents from picking it up.

```json
{
  "action": "claim",
  "task_id": "abc123..."
}
```

Transitions the task from OPEN to IN_PROGRESS and sets the assignee/session. Fails if:
- Task is not in OPEN status
- WIP limit would be exceeded

#### update

Update task notes, approach, description, or status.

```json
{
  "action": "update",
  "task_id": "abc123...",
  "notes": "[PROGRESS] Found that Redis has 200ms cold-start latency",
  "approach": "Using in-memory LRU with Redis as L2 fallback"
}
```

**Key behavior**: Notes are APPENDED (never overwritten). Use structured prefixes:
- `[STARTED]` — Beginning work
- `[PROGRESS]` — Intermediate findings
- `[KEY FINDING]` — Important discovery
- `[BLOCKED]` — Hit a blocker
- `[DECISION]` — Made a choice

**Status changes run the real lifecycle** (never a raw status write):
- `done` / `cancelled` — terminal close with the entry's `reason` (defaults:
  "closed via task_board update" / "cancelled via task_board update"):
  stamps `closed_at`, releases any claim, unblocks dependents, and settles
  the parent when all children are terminal. `done` additionally creates the
  completion memory; `cancelled` does not.
- `in_progress` — atomic claim (WIP-limited); when two sessions race,
  exactly one wins. Re-asserting `in_progress` succeeds only for the session
  holding the claim.
- `open` — releases the claim when the task is claimed (making it
  re-claimable), otherwise a plain transition.

**Batch form**: pass `updates` as an array of update objects (max 20) to
apply several transitions in one call — e.g. mark the current task done and
claim the next. Entries apply independently with per-entry results; the call
reports failure only when every entry fails.

**Write-once acceptance criteria**: `acceptance_criteria` is settable at
create or while still empty, then immutable (enforced atomically in the
store — concurrent writers cannot both win). To change criteria, cancel the
task (`update` with `status=cancelled` and a `reason`) and re-create it.

#### close

Mark a task as done with a completion reason.

```json
{
  "action": "close",
  "task_id": "abc123...",
  "reason": "Implemented LRU cache with 95% hit rate in testing"
}
```

**Side effects**:
- Creates a graph memory entity summarizing the completed work
- Makes dependents claimable once their remaining blockers are all terminal (a dependent an earlier build left BLOCKED returns to OPEN; one held explicitly stays BLOCKED)
- Auto-completes parent task if all siblings are also terminal

#### create

Create a single task manually (without LLM decomposition).

```json
{
  "action": "create",
  "title": "Review cache invalidation edge cases",
  "objective": "Ensure stale data is never served after a write",
  "category": "review",
  "priority": "P1",
  "estimated_effort": "30 min",
  "tags": ["cache", "correctness"],
  "parent_id": "parent-task-id"
}
```

#### list

List tasks with optional filtering.

```json
{
  "action": "list",
  "status": "open",
  "priority": "P1",
  "query": "cache"
}
```

Returns up to 20 tasks matching the filters, with total count.

#### show

Get full task details including dependencies and dependents.

```json
{
  "action": "show",
  "task_id": "abc123..."
}
```

Returns complete task fields plus:
- `dependencies`: tasks that block this one
- `dependents`: tasks blocked by this one
- `child_ids`: subtask IDs

#### add_dep

Add a BLOCKS dependency between tasks.

```json
{
  "action": "add_dep",
  "task_id": "task-that-depends",
  "depends_on": "task-that-blocks"
}
```

Rejects if the edge would create a cycle. The edge records order only: the dependent task stays OPEN, but it is left out of the ready front and cannot be claimed until the blocker is finished (DONE, DEFERRED or CANCELLED) or deleted. BLOCKED is kept for a wait on a person or an outside system, set explicitly.

#### board

Get board overview with stats, or list all boards.

```json
{
  "action": "board",
  "board_id": "my-board"
}
```

Without `board_id`, lists all boards. With `board_id`, returns the board info and per-status counts.

---

## Task Context in the System Prompt

When `enabled: true` and `context_budget_tokens > 0`, the agent's system prompt carries a `--- TASK CONTEXT ---` block built from the database when the session is created. This block contains:

1. **Current tasks**: Tasks the agent has claimed (IN_PROGRESS), with objective, approach, and recent notes.
2. **Ready front**: Tasks available to claim, with priority and effort estimates.
3. **Recent completions**: Last 3 closed tasks with close reasons (for momentum).
4. **Board stats**: Total/open/in_progress/blocked/done counts.

The block lives in the system prompt, not in conversation history, so compaction of the conversation never drops it. It reflects board state as of session creation; changes made during the session show up on the next session.

**Budget enforcement**: The context block is truncated to `context_budget_tokens * 4` characters (rough 4-chars-per-token estimate). Default is 500 tokens (2000 characters).

---

## Periodic Skill Maintenance

The `skill-health-audit` workflow template (`/template skill-health-audit`) is available for periodic skill library maintenance. It runs a 2-agent pipeline that audits all skills for staleness (confidence decay below threshold, deprecated status, missing validation timestamps) and produces an actionable report. Schedule it weekly to keep the skill library healthy.

---

## Working with Boards

### Creating a Board

Boards are auto-created when needed (by `resolveBoardForWrite` in the tool). To create one explicitly:

```bash
# TaskService is gRPC-only — it is NOT registered with the HTTP/REST gateway
# (only LoomService is), so use grpcurl rather than curl.
grpcurl -d '{"board": {"id": "my-board", "name": "My Project Board"}}' \
  localhost:60051 loom.v1.TaskService/CreateBoard
```

### Board-less Tasks

Tasks with an empty `board_id` are valid. They are queryable by `owner_agent_id` and participate in the dependency graph normally. They just don't appear in board-level queries (GetReadyFront, GetBlockedTasks with a board filter).

### WIP Limits

Set `wip_limit` on a board's IN_PROGRESS lane to cap how many tasks can be claimed simultaneously:

```json
{
  "board": {
    "id": "focused-board",
    "name": "Focus Board",
    "lanes": [
      {"name": "To Do", "status": "TASK_STATUS_OPEN"},
      {"name": "Doing", "status": "TASK_STATUS_IN_PROGRESS", "wip_limit": 2},
      {"name": "Done", "status": "TASK_STATUS_DONE"}
    ]
  }
}
```

When the WIP limit is reached, `ClaimTask` fails with an error message explaining the limit.

---

## Scheduling Workflows with Task Tracking

### Pattern: Workflow as Board

Use one board per workflow execution. Set `workflow_id` on the board to link it to a workflow run:

```json
{
  "board": {
    "id": "wf-run-12345",
    "name": "Data Pipeline Run #12345",
    "workflow_id": "data-pipeline-v2"
  }
}
```

### Pattern: Decompose then Distribute

1. Decompose a goal with `parallel` strategy to maximize concurrency.
2. Multiple agents can each call `ready` and `claim` tasks from the same board.
3. Closing tasks auto-unblocks dependents, making them available for the next agent.

### Pattern: Progressive Decomposition

1. Decompose at a high level (max_depth: 2) to get top-level phases.
2. When claiming a phase task, decompose it further with `parent_id` set to the phase.
3. Complete subtasks; parent auto-completes when all children are done.

---

## Monitoring

### StreamTaskUpdates

Subscribe to real-time task changes:

```bash
grpcurl -d '{"board_id": "my-board"}' \
  localhost:60051 loom.v1.TaskService/StreamTaskUpdates
```

### Event Bus Topics

If your agent has a MessageBus connected, these events fire:
- `task.created` — New task
- `task.claimed` — Task claimed by agent
- `task.released` — Claim released
- `task.completed` — Task closed as DONE
- `task.blocked` — Task transitioned to BLOCKED
- `task.updated` — Task fields updated
- `task.deleted` — Task soft-deleted
- `board.updated` — Board created

---

## Troubleshooting

### "FOREIGN KEY constraint failed"

The task's `board_id` references a board that does not exist. This should be auto-handled by `resolveBoardForWrite`, but if you see this error:
1. Create the board explicitly via `CreateBoard`.
2. Ensure `default_board_id` in the agent config matches an existing board.

### Tasks not appearing in context

Check:
1. `task_board.enabled` is `true` in agent config.
2. `context_budget_tokens` is > 0 (0 disables the block).
3. Tasks exist on the configured `default_board_id`.
4. The tasks were on the board before the session started — the block is built at session creation, so start a new session to pick up newer tasks.
5. The tasks are not implicit ones. Runtime-recorded tasks (`created_via: implicit`) are excluded from the agent's context by design; `implicit_tasks.agent_visible: true` surfaces them.

### Stuck claimed tasks

If an agent crashed while holding a claim:
```bash
grpcurl -d '{"task_id": "abc123", "session_id": "the-session"}' \
  localhost:60051 loom.v1.TaskService/ReleaseTask
```

---

## Further Reading

- [Task System Architecture](../architecture/task-system.md): Design rationale and internals
- [TaskService API Reference](../reference/task-service.md): Complete RPC specifications
- [Skills Overhaul Architecture](../architecture/skills-overhaul.md): the skills subsystem
- [Task Timeline Architecture](../architecture/task-timeline.md): attribution (`task_id` on messages and human requests), implicit recording, and the timeline read model
- [Task Admin Observability](../architecture/task-admin-observability.md): metrics the task subsystem emits and the planned operator view
