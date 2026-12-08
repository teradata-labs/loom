# State machine: note-and-check

`note-and-check` is the smallest state machine that uses each kind of step
that `looms workflow run` can run:

| State | Kind | What it does |
|---|---|---|
| `WRITE` | agent | `note-writer` writes one sentence and ends with the signal `written`. |
| `CHECK` | tool | `shell_execute` runs `echo checked`. The last line of its output, `checked`, is the signal. |
| `DONE` | terminal | The walk ends. |

The route table moves the walk: `written` goes to `CHECK`, and `checked`
goes to `DONE`. A move is a map lookup. It costs no LLM call.

Every key of the pattern is in the
[State Machine Workflow Reference](../../../../docs/reference/workflow-state-machine.md).

## Run it

```bash
mkdir -p "$LOOM_DATA_DIR/agents"
cp agents/note-writer.yaml "$LOOM_DATA_DIR/agents/"
looms workflow validate workflows/note-and-check.yaml
looms workflow run workflows/note-and-check.yaml
```

`LOOM_DATA_DIR` is `~/.loom` when it is not set.

## What `looms workflow run` gives a state machine

- **An execution log on every agent.** A state machine refuses an agent
  that has no execution log. It runs one turn at a time in each session, and
  the log's store holds the lock for that (the session lease). The lease
  without the log is opt-in (`session_lease.enabled`) and is not enough for a
  state machine. For a state
  machine, `looms workflow run` turns the log on with no setting. The log is in the storage backend of `looms.yaml`, and
  the sessions of the run are in the same backend. On Postgres, give `--user`.
- **The agents' tools.** A tool state, an edge hook and a computed
  destination call a tool of one of the workflow's own agents.
  `looms workflow run` gives its agents no admission chain and no permission
  checker (it reads neither `tools.hooks` nor `tools.permissions`), so no
  rule of those settings checks the call here. On `looms serve` the call goes
  through that agent's admission chain and permission checker. Here, `CHECK`
  uses the `shell_execute` tool of `note-writer`. A machine that names a tool
  that none of its agents has is refused before any state runs.
- **Saved workflows for named delegates.** A `delegate` state that names a
  workflow (`delegate: {workflow: <name>}`) finds `<name>.yaml` in
  `$LOOM_DATA_DIR/workflows`. That is the directory that `ExecuteWorkflow`'s
  `workflow_ref` reads in `looms serve`.

## In `looms serve`

`looms serve` needs two settings in `looms.yaml` to run this example.
Restart the server after you change them.

1. **The execution log.** `looms serve` does not turn the log on by itself,
   because its agents are shared by every chat and every workflow. Set
   `execution_log.enabled: true` (or `LOOM_EXECUTION_LOG_ENABLED=true`).
   Without it, `ExecuteWorkflow` refuses a state machine with
   `FailedPrecondition`, and the message names the key to set. The server
   log names the file at startup; the message to the caller does not.
2. **The tool of `CHECK`.** `looms serve` treats every workflow it runs as a
   remote caller's, also a saved one. A remote workflow's tool states may
   call only the tools in `workflows.remote_tool_state_tools`, and the
   default is no tool. Without `shell_execute` in that list, `ExecuteWorkflow`
   refuses this example with `PermissionDenied` before any state runs, and
   the message names the key. The server log names the file.

   Read the warning in
   [the security model](../../../../docs/reference/security-model.md#trust-model-state-machine-workflows)
   before you list `shell_execute`: a tool-state call has no session, so
   every caller of the server can then run commands as the server's user.

   ```yaml
   execution_log:
     enabled: true
   workflows:
     remote_tool_state_tools:
       - shell_execute
   ```

The saved workflows are found as in `looms workflow run`: a `delegate` state
that names a workflow reads `$LOOM_DATA_DIR/workflows/<name>.yaml`.
