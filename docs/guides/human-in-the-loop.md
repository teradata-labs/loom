
# Human-in-the-Loop Guide

**Version**: v1.3.0

## Table of Contents

- [Overview](#overview)
- [Prerequisites](#prerequisites)
- [Quick Start](#quick-start)
- [Configuration](#configuration)
  - [Keeping a Held Stream Alive](#keeping-a-held-stream-alive)
  - [Which Progress Event Is an Answerable Card](#which-progress-event-is-an-answerable-card)
- [Common Tasks](#common-tasks)
  - [Request Approval Before Actions](#request-approval-before-actions)
  - [Request User Input](#request-user-input)
  - [Request Code Review](#request-code-review)
  - [Handle Timeouts](#handle-timeouts)
- [Examples](#examples)
  - [Example 1: Database Deletion Approval](#example-1-database-deletion-approval)
  - [Example 2: Multi-Choice Decision](#example-2-multi-choice-decision)
- [Workflow HITL Gates (Durable Checkpoint/Resume)](#workflow-hitl-gates-durable-checkpointresume)
  - [Suspending on an agent's question](#suspending-on-an-agents-question)
- [Troubleshooting](#troubleshooting)
  - [The Turn Hangs After a Human Approves](#the-turn-hangs-after-a-human-approves)
- [Next Steps](#next-steps)


## Overview

✅ **Available** - Feature fully working with tests (see `pkg/shuttle/human_tool_test.go`, `pkg/shuttle/human_store_sqlite_test.go`)

Request human approval, input, or decision-making during agent execution using the ContactHumanTool.

## Prerequisites

- Loom v1.3.0+
- Agent with the `contact_human` tool enabled

## Quick Start

The ContactHumanTool is included in the builtin tool registry:

```go
import "github.com/teradata-labs/loom/pkg/shuttle/builtin"

tools := builtin.All(promptRegistry)  // Includes contact_human
```

Request human input:

```go
tool := shuttle.NewContactHumanTool(shuttle.ContactHumanConfig{})

result, err := tool.Execute(ctx, map[string]interface{}{
    "question":     "Should I delete table 'users'?",
    "request_type": "approval",
    "priority":     "high",
    "timeout_seconds": float64(300),
})

if result.Success {
    response := result.Data.(map[string]interface{})
    if response["status"] == "approved" {
        // Proceed with deletion
    }
}
```

## Configuration

### ContactHumanConfig

```go
type ContactHumanConfig struct {
    Store        HumanRequestStore    // Storage backend (default: in-memory)
    Notifier     Notifier             // Notification mechanism (default: no-op)
    Timeout      time.Duration        // Default timeout (default: 5 minutes)
    PollInterval time.Duration        // Check interval (default: 1 second)
    Tracer       observability.Tracer // Tracer for observability (default: NoOpTracer)
    Logger       *zap.Logger          // Logger for structured logging (default: NoOp logger)
}
```

### Keeping a Held Stream Alive

✅ Available

> **Note:** Added after v1.4.0 — available in the next release, not in v1.4.0
> itself.

A hold blocks the turn until a human answers, and emits nothing in between. A
streaming caller therefore sees no bytes for the whole window — up to 300s for
an approval hold, up to your configured `Timeout` for `contact_human` — which
can be long enough for a load balancer or proxy to trip its idle timeout and
drop the stream the decision has to come back on.

Under `looms serve` this is handled for you: every hold emits a keep-alive on
the progress stream every 30s, with no configuration.

When you supply your own `Notifier`, opt in by also implementing `Heartbeater`:

```go
type webhookNotifier struct{ url string }

func (n *webhookNotifier) Notify(ctx context.Context, req *shuttle.HumanRequest) error {
    return postJSON(ctx, n.url, req) // the card a human acts on
}

// Heartbeat is called every 30s while the request is still pending.
func (n *webhookNotifier) Heartbeat(ctx context.Context) error {
    return pingKeepAlive(ctx, n.url) // no payload — just traffic
}
```

Both hold types — an `ask` admission verdict and `contact_human` — use it on the
same terms:

- **Opt in, or nothing changes.** A `Notifier` without `Heartbeat` is never
  called and behaves exactly as before.
- **Never affects the outcome.** An error returned from `Heartbeat` is ignored,
  and a heartbeat never delays a decision.
- **Keep it quick and non-blocking.** `Heartbeat` is called from the waiting
  turn. An implementation that blocks stalls the hold, so use a timeout and
  return — never wait on a slow endpoint.

### Which Progress Event Is an Answerable Card

✅ Available

If you are building a client that renders HITL prompts, gate on a **non-empty
`hitl_request.request_id`**. That id is what
`AnswerClarificationQuestion` submits against. Three shapes arrive on
`EXECUTION_STAGE_HUMAN_IN_THE_LOOP` and only one is answerable:

| `hitl_request` | `request_id` | What it is | Show a prompt? |
|----------------|--------------|------------|----------------|
| absent | — | Keep-alive; carries no state and may be dropped under load | No |
| present | empty | Early "a hold is coming" hint, sent before the request is stored | No |
| present | non-empty | The answerable card | Yes |

```go
// Correct: only an id-bearing event can accept an answer.
if p.GetStage() == loomv1.ExecutionStage_EXECUTION_STAGE_HUMAN_IN_THE_LOOP &&
    p.GetHitlRequest().GetRequestId() != "" {
    showPrompt(p.GetHitlRequest())
}
```

Prompting on either of the other two gives the human a box with no id to submit
against: the answer goes nowhere and the hold sits pending until it times out.
Loom's TUI gates on the id; a client written against `hitl_request != nil` needs
updating.

### Request Types

| Type | Description | Use Case |
|------|-------------|----------|
| `approval` | Yes/no decision | "Delete this data?" |
| `decision` | Choose between options | "Which approach: A, B, or C?" |
| `input` | Request information | "What email address?" |
| `review` | Quality check | "Review this code" |

### Priority Levels

| Priority | Suggested Timeout | Description |
|----------|-------------------|-------------|
| `low` | 24+ hours | Non-urgent |
| `normal` | 1-4 hours | Standard |
| `high` | 15-60 minutes | Needs attention |
| `critical` | 5-15 minutes | Urgent |

## Common Tasks

### Request Approval Before Actions

```go
result, err := tool.Execute(ctx, map[string]interface{}{
    "question":     "Delete all test data from the users table?",
    "request_type": "approval",
    "priority":     "high",
    "context": map[string]interface{}{
        "table_name": "users",
        "row_count":  1000000,
    },
    "timeout_seconds": float64(300),
})

if !result.Success {
    if result.Error.Code == "TIMEOUT" {
        return fmt.Errorf("approval timed out")
    }
    return fmt.Errorf("approval failed: %s", result.Error.Message)
}

response := result.Data.(map[string]interface{})
if response["status"] != "approved" {
    return fmt.Errorf("rejected by %s", response["responded_by"])
}

// Proceed with approved action
```

### Request User Input

```go
result, err := tool.Execute(ctx, map[string]interface{}{
    "question":     "What is the customer's preferred contact method?",
    "request_type": "input",
    "priority":     "normal",
    "context": map[string]interface{}{
        "customer_id": "CUST-12345",
        "options":     []string{"email", "phone", "SMS"},
    },
})

if result.Success {
    response := result.Data.(map[string]interface{})
    contactMethod := response["response"].(string)
}
```

### Request Code Review

```go
result, err := tool.Execute(ctx, map[string]interface{}{
    "question":     "Review this SQL query before execution",
    "request_type": "review",
    "priority":     "high",
    "context": map[string]interface{}{
        "query":          "DELETE FROM orders WHERE created_at < '2023-01-01'",
        "estimated_rows": 10000,
    },
    "timeout_seconds": float64(1800),  // 30 minutes for review — also raise ContactHumanConfig.Timeout: the per-request value is capped at the configured maximum
})
```

### Handle Timeouts

```go
result, err := tool.Execute(ctx, map[string]interface{}{
    "question":        "Approve this transaction?",
    "request_type":    "approval",
    "timeout_seconds": float64(300),
})

if !result.Success && result.Error.Code == "TIMEOUT" {
    // Human didn't respond in time
    // Default to safe action (cancel operation)
    log.Warn("Human approval timed out, canceling operation")
    return nil
}
```

## Examples

### Example 1: Database Deletion Approval

```go
func deleteTableWithApproval(ctx context.Context, tableName string, rowCount int) error {
    tool := shuttle.NewContactHumanTool(shuttle.ContactHumanConfig{
        Timeout: 10 * time.Minute,
    })

    priority := "normal"
    if rowCount > 1000000 {
        priority = "high"
    }

    result, err := tool.Execute(ctx, map[string]interface{}{
        "question": fmt.Sprintf("Delete table '%s' with %d rows?", tableName, rowCount),
        "request_type": "approval",
        "priority": priority,
        "context": map[string]interface{}{
            "table":     tableName,
            "row_count": rowCount,
            "operation": "DROP TABLE",
        },
    })
    if err != nil {
        return err
    }

    if !result.Success {
        return fmt.Errorf("approval request failed")
    }

    response := result.Data.(map[string]interface{})
    if response["status"] == "approved" {
        return executeDeleteTable(tableName)
    }

    return fmt.Errorf("deletion rejected by %s", response["responded_by"])
}
```

### Example 2: Multi-Choice Decision

```go
func selectDatabaseWithHuman(ctx context.Context, workload string) (string, error) {
    tool := shuttle.NewContactHumanTool(shuttle.ContactHumanConfig{})

    result, err := tool.Execute(ctx, map[string]interface{}{
        "question":     "Which database should I use for this workload?",
        "request_type": "decision",
        "priority":     "normal",
        "context": map[string]interface{}{
            "workload_type":  workload,
            "options":        []string{"PostgreSQL", "Teradata", "BigQuery"},
            "recommendation": "Teradata for OLAP workloads",
        },
        "timeout_seconds": float64(3600), // capped at ContactHumanConfig.Timeout — raise both together
    })
    if err != nil {
        return "", err
    }

    if !result.Success {
        return "", fmt.Errorf("decision request failed")
    }

    response := result.Data.(map[string]interface{})
    return response["response"].(string), nil
}
```

## Workflow HITL Gates (Durable Checkpoint/Resume)

✅ **Available** - Feature fully working with tests (see `pkg/orchestration/hitl_gate_test.go`)

`contact_human` blocks an agent *mid-turn*. Workflow **HITL gates** are the
complementary mechanism for pipelines: a declarative approval gate on a
**stage boundary** that fires deterministically — no LLM decides whether to
ask. Because gates only fire between stages, the workflow suspends into a
small, durable `WorkflowCheckpoint` (proto) instead of a blocked goroutine:
the process can exit, and any process holding the checkpoint can resume the
run later.

### Declaring a gate

Gates are supported on `pipeline` and `iterative` patterns only:

```yaml
spec:
  type: pipeline
  initial_prompt: "Create a partitioned orders table in the sales database"
  stages:
    - agent_id: ddl-designer
      prompt_template: "Design Teradata DDL for: {{previous}}"
      hitl_gate:
        prompt_template: "Review this DDL before execution:\n{{output}}"
        request_type: approval          # approval | decision | input | review
        timeout_seconds: 1800           # advisory; hosts enforce expiry in suspend mode
        revise_target_stage_id: ddl-designer  # stage to restart on REVISE (default: this stage)
        max_revisions: 3                # revision budget before the run fails
        on_timeout: fail                # fail | reject | approve
    - agent_id: ddl-executor
      prompt_template: "Execute exactly this DDL: {{previous}}"
```

### Suspend / resume lifecycle

1. The gated stage completes (including its output validation/retries).
2. The executor emits a progress event carrying `HITLGateRequest`, then —
   with no inline handler configured — returns a `*WorkflowSuspended` error
   wrapping the checkpoint. Detect it with `errors.As`.
3. The host persists the checkpoint and shows `pending_gate` to a human.
4. `Orchestrator.ResumeWorkflow(ctx, pattern, checkpoint, decision)`:
   - **APPROVE** — continues at the next stage.
   - **REVISE** — jumps back to `revise_target_stage_id` with the feedback
     threaded into that stage's prompt (`{{revision_feedback}}` placeholder,
     or an appended `## REVISION FEEDBACK` section). The gate fires again
     after the re-run; `max_revisions` bounds the loop.
   - **REJECT** — returns `*GateRejected` without executing anything.
5. The checkpoint records a SHA-256 fingerprint of the workflow definition;
   resuming with a modified definition is refused (`fingerprint … changed
   since suspension`) so edits can never bypass a pending review.

### Suspending on an agent's question

✅ **Available** - tests in `pkg/orchestration/agent_question_test.go` and
`pkg/orchestration/agent_question_resume_test.go`

A gate is not the only way a pipeline suspends. When a stage's agent asks a
person a question mid-turn, the run suspends at that stage, with no
`hitl_gate` on it. This happens when the agent's turn ends parked
(`agent.TurnParkedError`), which is what `contact_human` does on an agent
built with `agent.WithHITLPark`. Without park enabled, `contact_human` blocks
inside the turn as described earlier and nothing is checkpointed.

The executor returns a `*WorkflowSuspended` whose checkpoint has
`pending_gate.request_type` set to `"agent_question"`
(`orchestration.AgentQuestionRequestType`; test it with
`orchestration.IsAgentQuestionCheckpoint`). The checkpoint points back at the
asking stage: `next_stage_index` is that stage's index and `stage_snapshots`
holds only the stages before it, because the asking turn never finished.

Answer it with `Orchestrator.ResumeWorkflow`:

- **APPROVE**, with the answer in `GateDecision.feedback`, re-runs the asking
  stage in a fresh session with the answer in its prompt (at
  `{{revision_feedback}}`, or in an appended `## ANSWER TO YOUR QUESTION`
  section). No gate revision is used.
- **REVISE** is refused, and so is APPROVE with a blank or whitespace-only
  answer. Both are checked before anything runs or is written to the task
  board, so the run stays waiting and can be answered again.
- **REJECT** ends the run with `*GateRejected`, as at a gate.

From the CLI, answer with `looms workflow resume <workflow> <checkpoint> --answer "<text>"`
(or `--reject`); `--approve` and `--revise` are refused on a question checkpoint, and `--answer`
on a review gate.
No Loom binary enables `agent.WithHITLPark`, so `looms workflow run` never writes
a question checkpoint: `--answer` is for checkpoints written by a host that enables park.

A question checkpoint is answered once. If its resume asks again, the run writes
a new checkpoint for the new question: answer that one. Resuming the earlier
checkpoint a second time reuses its answer session, which is parked on the new
question, and fails with `SessionParkedError`.

The checkpoint names the human request it waits on: `pending_gate.parked_request_id`
and `pending_gate.parked_session_id` (each ask, including a second one or a
validation retry that asks, gets its own). Read them rather than parsing `question`.
The run's usage before the suspension that no result carries, including the parked
turn's calls, rides in `carried_usage` and is added to the totals on resume.

The question itself is not in the checkpoint. It lives in the host's
human-request store (the store passed to `agent.WithHITLPark`), under the id in
`pending_gate.parked_request_id` (in the session `pending_gate.parked_session_id`);
`pending_gate.question` carries only the park notice.

A stage can ask again after it is answered, and each re-run starts a fresh
session. So that the stage still sees its earlier answers, the new checkpoint
lists them in `stage_answers` (`WorkflowCheckpoint` field 16), oldest first.
The next resume appends its answer and puts every answer into the stage's
prompt. If an answered attempt fails output validation, each retry's prompt
includes the answers again. A host that persists checkpoints must keep
`stage_answers`; dropping it loses the earlier answers.

`stage_answers` names only the stage the checkpoint is waiting on. Once an
answered stage completes, its result in `all_results` records its answers and
the session it ran in (metadata `stage_answers`, a JSON array, and
`answer_session_salt`), so every later checkpoint, a gate's included, still
carries them per stage. When a later gate's REVISE rewinds to that stage (or to
a stage before it), the stage re-runs in that session, never the one it parked
in, with its answers in the prompt next to the reviewer's feedback; if it asks
again, the new checkpoint's `stage_answers` starts from them.

If a stage's output fails validation and the retry asks the question, the
failed attempt is not a completed stage, but it stays in `all_results` (as a
revised stage's superseded attempt does) so the run's cost counts it.

Limits:

- Only the pipeline executor suspends on a question. An `iterative` pattern
  without a restart policy also does, because it runs as a plain pipeline.
- With the iterative restart policy enabled, and in every other pattern
  (parallel, fork-join, conditional, swarm, and the debate-style
  collaboration patterns), a parked turn is not a suspension: it is handled
  as an ordinary agent error, and the run does whatever that pattern does
  with one. Parallel and fork-join fail only when every task fails; otherwise
  the run completes, the parked task's output is the error text
  (`Error: agent chat failed: turn parked awaiting human decision (request …)`),
  and the question stays pending with no run waiting on it. Do not enable
  park for agents in those patterns.

### CLI

```bash
# Non-interactive (or with --suspend-to): a gate writes a checkpoint and exits
looms workflow run create-table.yaml --suspend-to review.pb

# Review, then resume with exactly one decision
looms workflow resume create-table.yaml review.pb --approve
looms workflow resume create-table.yaml review.pb --revise "Use MULTISET and add COMPRESS"
looms workflow resume create-table.yaml review.pb --reject

# On an interactive terminal, `run` prompts inline instead ([a]/[r]/[j]/[s])
looms workflow run create-table.yaml
```

`--reject` ends the workflow without creating an LLM provider or any agent,
so it works on a machine with no LLM credentials configured.

### Resuming when the checkpoint file is lost

✅ **Available** - tests in `cmd/looms/cmd_workflow_storage_test.go`,
`pkg/storage/sqlite/checkpoint_store_test.go` and
`pkg/storage/postgres/checkpoint_store_test.go`

When a gate suspends, the CLI writes the checkpoint file and also saves the
checkpoint to the configured storage backend (SQLite by default, or Postgres).
If the backend save succeeds, the CLI prints the workflow ID next to the
file-based resume commands:

```
💾 Checkpoint written: review.pb
...
If review.pb is lost, the checkpoint is also stored under workflow ID pipeline-3f2b9c1e:
  looms workflow resume create-table.yaml --workflow-id pipeline-3f2b9c1e --approve
```

When the run was started with `--user alice`, every printed resume command,
file-based or by ID, includes `--user alice`.

If `review.pb` is gone (another machine, a wiped container), pass the workflow
ID with `--workflow-id` in place of the file:

```bash
looms workflow resume create-table.yaml --workflow-id pipeline-3f2b9c1e --approve
```

Give either the checkpoint file or `--workflow-id`, never both. The file
argument is always a file path: a mistyped path is an error, not a workflow ID
lookup. Generated workflow IDs look like `<pattern type>-<8 hex characters>`
(for example `pipeline-3f2b9c1e`); a workflow can also set its own `workflow_id`
in the YAML.

**When the backend is used.** The workflow commands open the storage backend
only to save a checkpoint when a gate suspends, to look one up by
`--workflow-id`, and to delete one when a resume finishes (below). A run that
never suspends, and a resume from a checkpoint file, otherwise never touch it.
Each open and each call is bounded at 10 seconds, so an unreachable Postgres
host delays those steps by at most that long. The commands do **not** run
migrations (`storage.migration.auto_migrate` is ignored here, as in `looms
hitl`): the `workflow_checkpoints` table is created by `looms serve` (when
`storage.migration.auto_migrate` is on, its default) or `looms upgrade`. Until
one has run against that database, the backend save fails, the
CLI logs a warning, the file is still written, and no workflow ID is printed.
The backend save is best-effort in every case: a failure never fails the run.

**A finished workflow cannot be resumed again.** Once a resume completes the
workflow or rejects it, the CLI deletes the stored checkpoint, so
`--workflow-id` for that workflow fails with "no checkpoint found". A resume
that fails, or suspends at another gate, leaves the stored checkpoint in
place (a new suspension replaces it). The delete is best-effort: if it fails,
the CLI logs a warning and the stored checkpoint stays resumable.

When the CLI stores a checkpoint it records the tenant in the checkpoint
itself, in the file as well as the stored copy. Finishing a workflow from the
checkpoint file therefore deletes the stored copy under the tenant that saved
it, even if the resume command omits `--user`. A resume with no `--user` runs
as the recorded tenant, so a workflow that suspends again at a later gate keeps
every checkpoint under that one tenant. A `--user` that names a different
tenant than the one recorded is refused with an error. One recorded tenant is
never adopted on Postgres: `default-user`, which a SQLite run records when it
had no `--user`. A file resumed against Postgres needs `--user default-user`
passed explicitly to resume as that tenant; without `--user`, or with another
one, the resume is refused. The resume commands the
CLI prints include `--user` when the run was given one or the checkpoint records
one; a SQLite run with no `--user` records `default-user`, so the commands
printed after a resume from that file carry `--user default-user`. A checkpoint
file written by an earlier version records no tenant; resuming from it falls
back to `--user`, and on Postgres with no `--user` the CLI logs a warning that
the stored copy was not deleted. Limits:

- The local checkpoint file is not deleted and can still be resumed on the
  machine that has it.
- Nothing claims a checkpoint before the stages run, so two operators who
  resume the same workflow ID at the same moment can both run the remaining
  stages.
- The delete is keyed by tenant and workflow ID only (see the next
  paragraph).

**Workflow IDs are per tenant, one checkpoint per ID.** A second suspended run
of the same tenant that uses the same workflow ID (a fixed `workflow_id` in
the YAML) replaces the first run's stored checkpoint. It also means that
finishing the first run from its file deletes the stored checkpoint of the
second run, which can then be resumed only from its own file. Use a distinct
`workflow_id` per run, or leave it unset so the CLI generates one, if runs of
the same workflow can be suspended at the same time. Generated IDs do not
collide in practice.

**Tenants.** Stored checkpoints belong to one tenant, and each tenant sees only
its own. Two tenants can use the same workflow ID without affecting each other.
On Postgres the rule is the same as for `looms hitl`. On SQLite it is not:
`looms hitl` ignores `--user` there (the SQLite human-request store has no user
column), while SQLite checkpoints are scoped by `--user`, or `default-user`
when it is not given.

| Backend  | Tenant used                                      |
|----------|--------------------------------------------------|
| SQLite   | `--user` if given, otherwise `default-user`      |
| Postgres | `--user` is required for `run` and `resume --workflow-id`; `default_user_id` is not used. A resume from a checkpoint file uses the tenant the file records |

On Postgres with no `--user`, `run` writes only the file and logs a warning,
and `resume --workflow-id` fails with an error asking for `--user`:

```bash
looms workflow resume create-table.yaml --workflow-id pipeline-3f2b9c1e --approve --user alice
```

`looms serve` does not read these checkpoints; only the `looms workflow`
commands do.

### Embedding hosts (inline decisions)

A host that wants to decide gates in-process (chat bridge, terminal, tests)
sets an `orchestration.HITLHandler` in `orchestration.Config`; returning
`orchestration.ErrSuspendWorkflow` from the handler converts the gate into a
durable suspension. Leave the handler nil to always suspend.

### What a checkpoint contains (and does not)

The checkpoint holds completed stage outputs, cost history, iteration and
revision counters, the pending gate request, agent-written
workflow-namespace SharedMemory entries, and, on an `agent_question`
checkpoint, the stage's earlier answers (`stage_answers`). It never contains
in-flight agent-loop state: gates only fire at stage boundaries, and a
stage that asked a question is re-run from its start. Checkpoints are host
state: persist them server-side, not on untrusted clients.

See `examples/reference/workflows/orchestration-patterns/hitl-gated-pipeline.yaml`
for a runnable example.

## Troubleshooting

### Request Times Out Immediately

Increase timeout:

```go
tool := shuttle.NewContactHumanTool(shuttle.ContactHumanConfig{
    Timeout: 30 * time.Minute,
})

// Or per-request
result, _ := tool.Execute(ctx, map[string]interface{}{
    "question":        "...",
    "timeout_seconds": float64(1800),
})
```

### No Notification Received

Under `looms serve` the progress-stream bridge is wired for you. When embedding
the tool directly the default notifier is no-op — configure one:

```go
notifier := shuttle.NewJSONNotifier("https://myapp.com/webhook/hitl")
tool := shuttle.NewContactHumanTool(shuttle.ContactHumanConfig{
    Notifier: notifier,
})
```

### The Turn Hangs After a Human Approves

Two causes, both fixed but worth recognising in an older client or a custom
consumer:

1. **The stream was dropped during the hold.** A hold that emits nothing for its
   whole window can trip a proxy or load balancer idle timeout, so the approval
   comes back to a stream that no longer exists. Use a notifier that implements
   [`Heartbeater`](#keeping-a-held-stream-alive) — `looms serve` already does.
2. **The prompt had no request id.** A client that shows its dialog for any
   HITL-stage event also shows one for a keep-alive or the early hint, and that
   dialog has no id to submit against — the human answers, the answer goes
   nowhere, and the hold times out. Gate on a non-empty
   `hitl_request.request_id`; see
   [which one is answerable](#which-progress-event-is-an-answerable-card).

### Request Not Found After Restart

The default in-memory store loses data on restart. For persistence, use the SQLite store (`SQLiteHumanRequestStore`), which is the default when running `looms serve`. The server initializes it automatically at `$LOOM_DATA_DIR/hitl.db`:

```go
store, err := shuttle.NewSQLiteHumanRequestStore(shuttle.SQLiteConfig{
    Path:   "/path/to/hitl.db",
    Tracer: tracer,
})
```

You can also manage requests via the CLI:

```bash
# List all pending requests
looms hitl list

# List requests for a specific session
looms hitl list --session sess-123

# Show details of a specific request
looms hitl show req-abc123

# Approve a request
looms hitl respond req-abc123 --status approved --message "Yes, proceed"

# Reject a request
looms hitl respond req-abc123 --status rejected --message "No, do not proceed"
```

### Multiple Responses Rejected

Only the first response is accepted. `RespondToRequest` (available on both `InMemoryHumanRequestStore` and `SQLiteHumanRequestStore`) returns an error if the request has already been responded to:

```go
// Using the concrete SQLiteHumanRequestStore (or InMemoryHumanRequestStore)
req, _ := store.Get(ctx, requestID)
if req.Status != "pending" {
    return fmt.Errorf("already responded: status=%s", req.Status)
}

err := store.RespondToRequest(ctx, requestID, "approved", "Yes", "alice", nil)
if err != nil {
    // Returns error if request not found or already responded
    return err
}
```

## Next Steps

- [Agent Configuration Reference](/docs/reference/agent-configuration.md) - Configure agents with `contact_human` in the builtin tools list
- [Observability Guide](/docs/guides/integration/observability.md) - Trace HITL requests with Hawk
- [Streaming Reference](/docs/reference/streaming.md) - Stream HITL events to clients
