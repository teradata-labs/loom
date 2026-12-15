
# Loom CLI Reference

Command reference for `loom` (client) and `looms` (server).

**Version**: v1.3.0


## Table of Contents

### Server Commands (`looms`)
- [looms serve](#looms-serve) - Start gRPC/HTTP server
- [looms config](#looms-config) - Manage server configuration and secrets
- [looms hitl](#looms-hitl) - Human-in-the-loop request management
- [looms upgrade](#looms-upgrade) - Upgrade database schema
- [looms pattern](#looms-pattern) - Create and watch patterns
- [looms workflow](#looms-workflow) - Manage and execute workflow orchestrations
- [looms learning](#looms-learning) - Manage learning agent operations
- [looms eval](#looms-eval) - Run and manage evaluation suites (requires `hawk` build tag)
- [looms judge](#looms-judge) - Multi-dimensional judge evaluation
- [looms validate](#looms-validate) - Validate configuration files
- [looms teleprompter](#looms-teleprompter) - DSPy-style prompt optimization

### Client Commands (`loom`)
- [loom (root)](#loom-root) - Launch TUI chat interface
- [loom chat](#loom-chat) - Send message to agent (CLI only, no TUI)
- [loom agents](#loom-agents) - List available agents/threads
- [loom sessions](#loom-sessions) - Manage conversation sessions
- [loom artifacts](#loom-artifacts) - Manage artifacts
- [loom mcp](#loom-mcp) - Manage MCP servers
- [loom providers](#loom-providers) - Manage LLM provider pool
- [loom decision](#loom-decision) - Replay, report and ask typed decisions

### Reference
- [Global Server Flags](#global-server-flags) - Flags available on all `looms` commands
- [Global Client Flags](#global-client-flags) - Flags available on all `loom` commands
- [Environment Variables](#environment-variables) - Environment configuration
- [Configuration Files](#configuration-files) - YAML configuration examples
- [Exit Codes](#exit-codes) - Exit code meanings
- [Common Workflows](#common-workflows) - Standard patterns
- [Troubleshooting](#troubleshooting) - Common issues


## Quick Reference

### Server Commands Summary

| Command | Purpose | Key Flags |
|---------|---------|-----------|
| `looms serve` | Start gRPC/HTTP server | (uses global flags) |
| `looms config init` | Generate example config | (interactive) |
| `looms config set` | Set config value | `<key> <value>` |
| `looms config get` | Get config value | `<key>` |
| `looms config show` | Show current config | |
| `looms config set-key` | Store secret in keyring | `<key-name>` |
| `looms config get-key` | Retrieve secret from keyring | `<key-name>` |
| `looms config delete-key` | Delete secret from keyring | `<key-name>` |
| `looms config list-keys` | List available secret keys | |
| `looms hitl list` | List pending HITL requests (an approval is labelled with its call digest, e.g. `shell_execute command=rm notes.txt`; labels are cut to 70 characters; control, format (bidi, zero-width) and line-separator characters are shown escaped in every column, e.g. `\n`, `\u202e`) | `--session`, `--agent`, `--db` |
| `looms hitl show` | Show HITL request details; for an approval, also the call digest and the held call's parameters as JSON (for `shell_execute`, the whole command), noting any left out for size. Control, format (bidi, zero-width) and line-separator characters are escaped in every field shown (IDs, type, priority, status, question, digest, context, response), and inside the JSON | `<request-id>`, `--db` |
| `looms hitl respond` | Respond to HITL request | `<request-id>`, `--status`, `--message` |
| `looms upgrade` | Upgrade database schema | `--dry-run`, `--no-backup`, `--yes` |
| `looms pattern create` | Create a new pattern | `<name>`, `--thread`, `--file` |
| `looms pattern watch` | Watch pattern updates | `--thread`, `--category` |
| `looms workflow validate` | Validate workflow YAML | `<file>` |
| `looms workflow run` | Execute a workflow | `<file>`, `--threads`, `--dry-run`, `--timeout`, `--suspend-to`, `--user`, `--trust`, `--wait-timers` |
| `looms workflow resume` | Resume a workflow that suspended | `<file>`, `[checkpoint-file]`, `--approve`, `--revise`, `--reject`, `--workflow-id`, `--take-over`, `--trust`, `--wait-timers` |
| `looms workflow list` | List workflow files | `[directory]`, `--dir` |
| `looms learning analyze` | Analyze pattern effectiveness | `--domain`, `--agent`, `--window` |
| `looms learning proposals` | List improvement proposals | `--status`, `--domain`, `--limit` |
| `looms learning apply` | Apply improvement | `<improvement-id>` |
| `looms learning rollback` | Rollback improvement | `<improvement-id>` |
| `looms learning history` | Get improvement history | `--domain`, `--agent`, `--status` |
| `looms learning stream` | Stream pattern metrics | `--domain`, `--agent` |
| `looms learning tune` | Auto-tune pattern priorities | `--domain`, `--strategy`, `--library` |
| `looms eval run` | Run evaluation suite | `<suite-file>`, `--thread`, `--store` |
| `looms eval list` | List evaluation runs | `--suite`, `--store`, `--limit` |
| `looms eval show` | Show eval run details | `<run-id>`, `--store` |
| `looms judge evaluate` | Evaluate with judges | `--agent`, `--judges`, `--prompt`, `--response` |
| `looms judge evaluate-stream` | Streaming judge evaluation | `--agent`, `--judges`, `--prompt`, `--response` |
| `looms judge register` | Register judge from YAML | `<config-file>` |
| `looms judge history` | Get evaluation history | `--agent`, `--judges`, `--pattern` |
| `looms validate file` | Validate a single YAML file | `<path>` |
| `looms validate dir` | Validate all YAML in directory | `<path>` |
| `looms teleprompter bootstrap` | Bootstrap few-shot demos | `--agent`, `--trainset`, `--judges` |
| `looms teleprompter mipro` | MIPRO prompt optimization | `--agent`, `--trainset`, `--instructions`, `--judges`, `--output` |
| `looms teleprompter textgrad` | TextGrad prompt optimization | `--agent`, `--example`, `--variables`, `--judges`, `--output` |
| `looms teleprompter history` | Show compilation history | `--agent`, `--limit` |
| `looms teleprompter rollback` | Rollback a compilation | `<compilation-id>`, `--agent` |
| `looms teleprompter compare` | Compare two compilations (A/B test) | `<compilation-a> <compilation-b>`, `--agent`, `--testset`, `--judges` |

### Client Commands Summary

| Command | Purpose | Key Flags |
|---------|---------|-----------|
| `loom` | Launch TUI | `--thread`, `--server`, `--session` |
| `loom chat` | CLI chat (no TUI) | `--thread`, `--message`, `--stream`, `--timeout` |
| `loom agents` | List agents/threads | |
| `loom sessions list` | List sessions | `--limit`, `--offset` |
| `loom sessions show` | Show session details | `<session-id>` |
| `loom sessions delete` | Delete session | `<session-id>` |
| `loom sessions resume` | Finish a turn a server crash interrupted | `<session-id>`, `--timeout` |
| `loom sessions resolve-gap` | Record the outcome of a call resume could not determine | `<session-id>`, `--outcome`, `--result` |
| `loom sessions compact` | Shrink a session's context between turns | `<session-id>`, `--keep-turns`, `--focus`, `--timeout` |
| `loom artifacts list` | List artifacts | `--source`, `--content-type`, `--tags` |
| `loom artifacts search` | Full-text search artifacts | `<query>`, `--limit` |
| `loom artifacts show` | Show artifact details | `<artifact-id-or-name>` |
| `loom artifacts upload` | Upload file as artifact | `<file-path>`, `--purpose`, `--tags` |
| `loom artifacts download` | Download artifact | `<artifact-id-or-name>`, `--output` |
| `loom artifacts delete` | Delete artifact | `<artifact-id-or-name>`, `--hard` |
| `loom artifacts stats` | Show storage statistics | |
| `loom mcp list` | List MCP servers | |
| `loom mcp test` | Test MCP server | `<server-name>` |
| `loom mcp tools` | List tools from MCP server | `<server-name>` |
| `loom providers list` | List LLM providers | |
| `loom providers switch` | Switch active LLM provider | `<provider-name>`, `--session`, `--thread` |
| `loom skills import` | Bulk-import Anthropic-style skills via `SkillsImportService` | `<src-dir>`, `--out`, `--dry-run`, `--force`, `--classify`, `--taxonomy`, `--zip` |
| `loom skills add` | Add a single skill (dir or zip) via `SkillsImportService` | `<path>`, `--out`, `--force`, `--classify`, `--taxonomy`, `--zip` |
| `loom skills classify` | Re-classify an existing skill in the catalog | `<skill-name>`, `--taxonomy` |
| `loom skills migrate` | Migrate a legacy `enabled_skills`/`disabled_skills` config to bindings | `<agent.yaml>` |
| `loom decision replay` | Run recorded tool executions through the failure-kind decider and write shadow rows | `--db`, `--decider`, `--limit`, `--errors-only`, `--sample`, `--dry-run` |
| `loom decision report` | Print agreement and calibration for shadow rows | `--db`, `--site`, `--since`, `--limit` |
| `loom decision ask` | Put one typed question to a decider and print its probabilities | `--decider`, `--kind`, `--options`, `--facts`, `--json` |


## Global Server Flags

These persistent flags are available on all `looms` commands:

| Flag | Type | Default | Description |
|------|------|---------|-------------|
| `--config` | string | `$LOOM_DATA_DIR/looms.yaml` | Path to config file |
| `--port` | int | `60051` | gRPC server port |
| `--host` | string | `0.0.0.0` | gRPC server host |
| `--http-port` | int | `5006` | HTTP/REST+SSE server port (0=disabled) |
| `--reflection` | bool | `true` | Enable gRPC reflection |
| `--llm-provider` | string | `anthropic` | LLM provider (anthropic, bedrock, ollama, openai, azure-openai, mistral, gemini, huggingface) |
| `--anthropic-key` | string | `""` | Anthropic API key (or use keyring/env) |
| `--anthropic-model` | string | `claude-sonnet-4-5-20250929` | Anthropic model |
| `--temperature` | float64 | `1.0` | LLM temperature |
| `--max-tokens` | int | `4096` | Maximum tokens per request |
| `--db` | string | `$LOOM_DATA_DIR/loom.db` | SQLite database path |
| `--observability` | bool | `true` | Enable observability (use `--observability=false` to disable) |
| `--hawk-endpoint` | string | `""` | Hawk endpoint URL |
| `--hawk-key` | string | `""` | Hawk API key (or use keyring/env) |
| `--log-level` | string | `info` | Log level (debug, info, warn, error) |
| `--log-format` | string | `text` | Log format (text, json) |
| `--yolo` | bool | `false` | Bypass all tool permission prompts |
| `--require-approval` | bool | `false` | Require user approval before executing tools |
| `--minimal-tools` | bool | `false` | Suppress always-on auto-injected tools (`shell_execute`, `workspace`, `tool_search`, `graph_memory`, `task_board`) at agent construction; applies to all agents including the weaver. Lazy/progressive tools still fire when their conditions trigger. |


## Global Client Flags

These persistent flags are available on all `loom` commands:

| Flag | Type | Default | Description |
|------|------|---------|-------------|
| `-s`, `--server` | string | `127.0.0.1:60051` | Loom server address |
| `--session` | string | `""` | Resume existing session ID |
| `-t`, `--thread` | string | `""` | Thread ID to connect to |
| `--tls` | bool | `false` | Enable TLS connection |
| `--tls-insecure` | bool | `false` | Skip TLS certificate verification |
| `--tls-ca-file` | string | `""` | Path to CA certificate file |
| `--tls-server-name` | string | `""` | Override TLS server name verification |


## Server Commands (`looms`)

### looms serve

Start the Loom gRPC server. Initializes agents from config, sets up session persistence with SQLite, enables observability, and listens for gRPC and HTTP requests.

**Usage:**
```bash
looms serve [flags]
```

No additional flags beyond the global server flags. Server port, host, HTTP port, LLM provider, database path, and all other settings are controlled via global flags or the config file.

**Examples:**

Start server with defaults (gRPC on :60051, HTTP on :5006):
```bash
looms serve
```

Start with custom ports:
```bash
looms serve --port 9090 --http-port 8888
```

Start with Ollama and debug logging:
```bash
looms serve --llm-provider ollama --log-level debug
```

Start with YOLO mode (skip tool approval prompts):
```bash
looms serve --yolo
```

**When to Use:**
- Starting the server for agent interactions
- Running multiple agents simultaneously
- Development and production deployments


### looms config

Manage Loom Server configuration files and secrets.

**Usage:**
```bash
looms config <subcommand> [flags]
```

**Subcommands:**

| Subcommand | Description |
|------------|-------------|
| `init` | Generate example configuration file (interactive) |
| `set <key> <value>` | Set a non-sensitive configuration value |
| `get <key>` | Get a configuration value |
| `show` | Display current configuration (merged from all sources) |
| `set-key <key-name>` | Save API key to system keyring (interactive, input hidden) |
| `get-key <key-name>` | Retrieve API key from system keyring (partially masked) |
| `delete-key <key-name>` | Delete API key from system keyring |
| `list-keys` | List available secret key names |

**Examples:**

Initialize config interactively:
```bash
looms config init
```

Set LLM provider to Bedrock:
```bash
looms config set llm.provider bedrock
looms config set llm.bedrock_region us-west-2
looms config set llm.bedrock_model_id anthropic.claude-sonnet-4-5-20250929-v1:0
```

Store API key securely:
```bash
looms config set-key anthropic_api_key
# Prompts: Enter anthropic_api_key (input hidden):
```

View current configuration:
```bash
looms config show
```

**Configuration Hierarchy:**
1. Command-line flags (highest priority)
2. `$LOOM_DATA_DIR/looms.yaml`
3. Default values (lowest priority)

**When to Use:**
- Initial server setup
- Changing LLM providers
- Storing API keys securely in the OS keyring
- Verifying current configuration


### looms hitl

Manage human-in-the-loop (HITL) requests from agents.

**Usage:**
```bash
looms hitl <subcommand> [flags]
```

**Subcommands:**

| Subcommand | Description |
|------------|-------------|
| `list` | List pending HITL requests |
| `show <request-id>` | Show details of a specific HITL request |
| `respond <request-id>` | Respond to a HITL request |

**Flags (list):**

| Flag | Type | Default | Description |
|------|------|---------|-------------|
| `--session` | string | `""` | Filter by session ID |
| `--agent` | string | `""` | Filter by agent ID |
| `--db` | string | `$LOOM_DATA_DIR/hitl.db` | Path to HITL SQLite database |

**Flags (respond):**

| Flag | Type | Default | Description |
|------|------|---------|-------------|
| `--status` | string | `approved` | Response status (approved, rejected, responded) |
| `--message` | string | required | Response message |
| `--data` | string | `""` | Response data as JSON (optional) |
| `--by` | string | `""` | Who is responding (default: current user) |
| `--db` | string | `$LOOM_DATA_DIR/hitl.db` | Path to HITL SQLite database |

**Examples:**

List pending requests:
```bash
looms hitl list
looms hitl list --session sess-123
looms hitl list --agent agent-1
```

Show details of a request:
```bash
looms hitl show req-abc123
```

Approve a request:
```bash
looms hitl respond req-abc123 --status approved --message "Yes, proceed"
```

Reject a request:
```bash
looms hitl respond req-abc123 --status rejected --message "No, cancel"
```

Provide input with structured data:
```bash
looms hitl respond req-abc123 --status responded --message "Use PostgreSQL" --data '{"confirmed":true}'
```


### looms upgrade

Upgrade the Loom database schema to the latest version.

**Usage:**
```bash
looms upgrade [flags]
```

**Flags:**

| Flag | Type | Default | Description |
|------|------|---------|-------------|
| `--dry-run` | bool | `false` | Show pending migrations without applying |
| `--backup-only` | bool | `false` | Only create a backup, don't migrate (SQLite only) |
| `--no-backup` | bool | `false` | Skip backup (not recommended) |
| `-y`, `--yes` | bool | `false` | Skip confirmation prompt |

**Examples:**

Show pending migrations without applying:
```bash
looms upgrade --dry-run
```

Upgrade with backup (default behavior):
```bash
looms upgrade
```

Upgrade without prompting:
```bash
looms upgrade --yes
```


### looms pattern

Manage patterns for agents.

**Usage:**
```bash
looms pattern <subcommand> [flags]
```

**Subcommands:**

| Subcommand | Description |
|------------|-------------|
| `create <pattern-name>` | Create a new pattern at runtime |
| `watch` | Watch for real-time pattern updates |

**Flags (create):**

| Flag | Type | Default | Description |
|------|------|---------|-------------|
| `--thread` | string | required | Thread ID to create pattern for |
| `--file` | string | `""` | Path to pattern YAML file |
| `--stdin` | bool | `false` | Read pattern YAML from stdin |
| `--interactive` | bool | `false` | Open editor to create pattern interactively |
| `--server` | string | `localhost:60051` | Loom server address |
| `--timeout` | int | `30` | Request timeout in seconds |

**Flags (watch):**

| Flag | Type | Default | Description |
|------|------|---------|-------------|
| `--thread` | string | `""` | Filter by thread ID (optional) |
| `--category` | string | `""` | Filter by pattern category (optional) |
| `--server` | string | `localhost:60051` | Loom server address |

**Examples:**

Create pattern from file:
```bash
looms pattern create my-pattern --thread sql-thread --file pattern.yaml
```

Create pattern from stdin:
```bash
cat pattern.yaml | looms pattern create my-pattern --thread sql-thread --stdin
```

Watch all pattern updates:
```bash
looms pattern watch
```

Watch updates for a specific thread:
```bash
looms pattern watch --thread sql-thread
```


### looms workflow

Manage and execute workflow orchestrations for multi-agent coordination.

Workflows support 8 orchestration patterns: debate, fork-join, pipeline, parallel, conditional, iterative, swarm, and state-machine.

**Usage:**
```bash
looms workflow <subcommand> [flags]
```

**Subcommands:**

| Subcommand | Description |
|------------|-------------|
| `validate <file>` | Validate a workflow YAML file |
| `run <file>` | Execute a workflow from YAML file |
| `resume <file> [checkpoint-file]` | Resume a workflow that suspended, from its checkpoint file or, with `--workflow-id`, from the storage backend |
| `list [directory]` | List available workflow files |

**Flags (run):**

| Flag | Type | Default | Description |
|------|------|---------|-------------|
| `--threads` | stringSlice | `[]` | Comma-separated thread IDs to register |
| `--dry-run` | bool | `false` | Validate without executing |
| `--timeout` | int | `3600` | Execution timeout in seconds |
| `--suspend-to` | string | `""` | Write the checkpoint to this file when the run suspends (default: `<workflow>.checkpoint.pb`); also turns off interactive gate prompts |
| `--user` | string | `""` | Tenant user ID that owns the workflow checkpoint in the storage backend (required on Postgres) |
| `--trust` | bool | `false` | Run the file as your own although it is in the saved-workflows folder (`$LOOM_DATA_DIR/workflows`). See "Trust" below |
| `--wait-timers` | bool | `false` | Sleep in the command through a state machine's wait states until their time, instead of parking the run at each. A wait that ends at or after `--timeout` is not slept into: the run parks at it. A process that ends during a sleep keeps no checkpoint of it |

**Flags (resume):**

| Flag | Type | Default | Description |
|------|------|---------|-------------|
| `--approve` | bool | `false` | Approve the pending gate and continue; for a state machine that parked, take the run up (at a wait state: go on now, also before the time) |
| `--revise` | string | `""` | Request a revision with this feedback; for a state machine that parked, run the state again with it (refused at a wait state) |
| `--reject` | bool | `false` | Reject the pending gate, or the parked run, and end the workflow |
| `--workflow-id` | string | `""` | Read the checkpoint stored under this ID in the storage backend, instead of a checkpoint file |
| `--timeout` | int | `3600` | Execution timeout in seconds. For a state machine it is also how long the command's claim on the run holds; `0` is no timeout and a claim with no end. See "A resume claims its run" below |
| `--suspend-to` | string | `""` | Write the next checkpoint to this file if the run suspends again |
| `--take-over` | bool | `false` | Resume a state machine although another command's claim on its run still holds, and replace that claim with this command's. Use it only when the other command was killed: if it is still alive, the steps after the park run twice |
| `--user` | string | `""` | Tenant user ID that owns the checkpoint (Postgres) |
| `--trust` | bool | `false` | As for `run`: resume the file as your own although it is in the saved-workflows folder |
| `--wait-timers` | bool | `false` | As for `run`, for the wait states the resumed run enters. With no decision flag, on a run parked at a wait whose time has not come, the command also sleeps until that time and then goes on, when the time is inside `--timeout`; otherwise it refuses at once and changes nothing. It claims the run only when it wakes, so another command can approve or reject the run meanwhile, and of two commands that waited one goes on. `--take-over` does not go with such a sleep and is refused before it. The sleep counts toward `--timeout` |

Give exactly one of `--approve`, `--revise` and `--reject`. A state machine
that parked at a wait state is the one exception: it is resumed with no
decision flag, and goes on when its time has passed (see "A state machine
that waits for a time" below).

When a state machine parks, `looms workflow run` (and `looms workflow resume`,
when the resumed run parks again) prints why, and what each decision does for
that reason:

```text
================================================================================
⏸  WORKFLOW PARKED — A STEP COULD NOT RUN
================================================================================

State:  DEV › PROVE
        The last state is in a child run. Your decision goes to that child.
Reason: The state could not run. Everything before it is kept.
Error:  model unreachable

💾 Checkpoint written: dev.checkpoint.pb

Take the run up with one of:
  looms workflow resume dev.yaml dev.checkpoint.pb --approve
      Run the state again. Do this when you have dealt with the error.
  looms workflow resume dev.yaml dev.checkpoint.pb --revise "<feedback>"
      Run the state again with your feedback.
  looms workflow resume dev.yaml dev.checkpoint.pb --reject
      End the run. Nothing more runs.
```

The `Error:` line is printed only when the checkpoint has an error. The gate's
question and the output under review are printed only for a gate. On a
cost-cap park, `--approve` and `--revise` both raise the ceiling by one
`max_cost_usd`. The decisions for each reason are
in [State Machine Workflow Reference, "Bounds and Parks"](workflow-state-machine.md#bounds-and-parks).
A pipeline's or an iterative workflow's stage gate prints as before
(`WORKFLOW SUSPENDED — HUMAN REVIEW REQUIRED`, the stage and its question).

**A state machine that waits for a time.** A wait state (`wait`) parks the
run until its time (`WORKFLOW PARKED — WAITING FOR A TIME`). The reason says
until when the run waits, in UTC. No command of looms takes such a run up by
itself: run the resume when the time has come.

| `looms workflow resume` on a run that waits | What it does |
|---|---|
| No decision flag, and the time has passed | The run goes on |
| No decision flag, and the time has not come | Refused, with the time and how long it is until then. Exit status 1. The checkpoint file and the stored record are not changed |
| `--approve` | The run goes on now, also before the time |
| `--reject` | The run ends |
| `--revise` | Refused before anything is started: a wait has no answer to revise |

The first command that the park prints is the one with no decision flag. For
a park of any other reason, a resume with no decision flag is refused, as
before. With `--wait-timers`, `looms workflow run` does not park at a wait
state that ends before `--timeout`: it sleeps there until the time. A wait
that ends at or after `--timeout` is not slept into: the run parks at it and
its checkpoint is written, as without the flag. The rules of the wait state
are in
[State Machine Workflow Reference, "Wait States"](workflow-state-machine.md#wait-states).

**A state machine's checkpoint is resumed once.** `looms workflow resume`
refuses a state machine's checkpoint that is not the newest of its run, for
every decision, `--reject` included. A resume of such a checkpoint would run
the steps after it a second time, and a step with a side effect (a write, a
message, a ticket) would happen twice. The command reads the record stored
under the checkpoint's workflow ID and refuses in two cases:

| The stored record | The command says | What to do |
|---|---|---|
| A newer checkpoint of the same run (the run went on after this one) | `the checkpoint is not the newest of its run: it was written at <time>, and the run went on and wrote a newer checkpoint at <time>` | Resume the newest checkpoint: its file, or `--workflow-id <id>` |
| The note that the run finished (it completed, or it was rejected) | `the checkpoint is not the newest of its run: the run of workflow ID <id> finished at <time>` | Nothing is left to resume. Start a new run with `looms workflow run` |

How the command orders two checkpoints: by `created_at_ms`, the time the
engine stamps on every checkpoint, among checkpoints of one run. A run is
known by its walk id, which the checkpoint keeps in `vars["__walk"]` from the
first start through every resume. When a state machine's run ends, the command
stores a small note in the place of the stored checkpoint
(`run_finished_at_ms` is set; the note holds the workflow ID, the walk id and
no position), where it deleted the stored checkpoint before. There is no flag
that forces a resume of an older checkpoint.

**A resume claims its run.** The check above and a claim are one step. Once
the checkpoint is read and the decision is settled, and before anything of
the run starts, the command writes its claim to the stored record, in one
transaction of the store with the read of that record. Of two resume commands
for one checkpoint that start at the same time, exactly one goes on. The
other is refused, and so is any later one while the first runs the steps:

| The stored record | The command says | What to do |
|---|---|---|
| The checkpoint's own record, with the claim of another command that still holds | `another command is resuming this run: host <name>, process <pid>, claim <token> took the run of workflow ID <id> up at <time>, and its claim holds until <time>` (or `and its claim has no end (that command runs with --timeout 0)`) | Wait until that command has ended. If it was killed: resume after the claim's end, or pass `--take-over` |

A refused resume exits with status 1 and changes nothing.

- The claim ends at the command's own deadline: the moment of the claim plus
  `--timeout`. The run's context ends at the same instant, so the timeout of
  a claimed run counts from the claim. With `--timeout 0` the claim has no
  end.
- A run that parks again stores its new checkpoint, and a run that finishes
  or is rejected stores the note that it finished; neither record has a
  claim. A run that fails (an error, the timeout, an orchestrator that could
  not start) removes its own claim from the stored record, and the same
  checkpoint can be resumed again.
- A command that is interrupted (Ctrl-C, or `SIGTERM`) stops its run and
  takes its claim off before it exits. A second interrupt ends the process at
  once and leaves the claim.
- A command that was killed removes nothing. Its claim holds until its end;
  a claim with no end holds until `--take-over` replaces it.
- `--take-over` overrides a claim that still holds, and nothing else: an
  older checkpoint and a finished run are refused with it too. If the other
  command is still alive, the steps after the park run twice.
- `--reject` claims the run too. While another command holds the run, a
  rejection is refused with the text above and does not end the run.
  `--reject --take-over` ends the run of a command that was killed.
- The claimant text names the host and the process, and no user. The claim
  is in the stored record only (`resume_claim`); a checkpoint file has none.

Limits:

- The check and the claim read the storage backend. A run whose newest
  checkpoint was never stored there (the store write failed, which the run
  logged) is not checked and not claimed: two resume commands for such a
  checkpoint both go on. If the stored record cannot be read or claimed, the
  resume is refused with the cause.
- The claim needs a checkpoint store that can claim
  (`checkpoint.CheckpointClaimer`). The SQLite and the PostgreSQL store of
  this repository can. With a store that cannot, the command only reads the
  stored record, as it did before: an older checkpoint and a finished run are
  refused, and two resume commands that start at the same time both pass.
- The claim ends at the command's deadline. A step that does not stop when
  the deadline passes can still be ending when a second command takes the
  run up.
- The store keeps one record for each workflow ID and tenant. Two runs that
  share a fixed `workflow_id` have different walk ids, and a checkpoint of one
  is not compared with the record of the other. When a later run with the same
  `workflow_id` parks, its checkpoint replaces the note of a finished run, and
  an old checkpoint of that finished run is then no longer refused. It also
  replaces a claimed record of the earlier run, and so ends that claim.
- The order, and the times of a claim, are by the clock of the machine that
  wrote each. A resume on a machine whose clock is behind can write a
  checkpoint that looks older than the one before it, and can read a claim as
  holding after its end. A resume on a machine whose clock is ahead can read
  a claim as ended while the command that made it still runs.
- The notes of finished runs stay in the storage backend. Nothing removes
  them.
- A pipeline's or an iterative workflow's checkpoint is not checked and its
  run is not claimed. Its checkpoint file can be resumed again after the run
  went on or finished, and by two commands at once, and the stages after the
  gate then run again. Its stored checkpoint is deleted when the run ends, as
  before.

The checkpoint of a state machine also carries the engine's record of each
child run (variable `__records`), so a child that stopped is taken up where
it stopped by a resume in a new process. If a child's record is missing (for
example, `__records` was removed from the checkpoint), the resume refuses
with an error that names the state, the child and the step it stopped at,
and leaves the checkpoint in place. It does not run the child again from its
entry. A checkpoint written before this change has no note of its stopped
children: a resume of it runs such a child again from its entry, as before.
The records in a checkpoint are at most 1 MiB of JSON
(`orchestration.MaxRecordsBytes`), without the checkpoints that a run holds
for children that stopped together and wait to be reported: those are not
counted, and with them the records can be larger (the table below). A run
whose counted records are larger is not checkpointed: it fails when it would
park, with an error
(`orchestration.ErrRecordsTooLarge`) that names the size and the bound. Give
the run fewer children, or keep less in their variables. The failure marks
the run's span, and the engine logs it at Error level with the run id, the
size and the bound.

What counts toward the bound is the record of every child run, at every
depth, finished or not:

| Part of a child run's record | Counted |
|---|---|
| The step it stands at, and the word it stopped on | Yes |
| Its variables | Yes, for every child run |
| Whether it ended, and the terminal it ended at | Yes |
| Its message (the words its next turn reads) | Only for a child run that has not ended |
| The list of each run's children | Yes |
| The checkpoints a child run holds for its children that stopped together and wait to be reported (`__unheard:<STATE>`), also inside the variables it keeps of a child run of its own that ended | No. They are written into the records only for a child run that stopped on an unrouted signal, which is taken up from its record; the records can then be larger than the bound. For every other run they are in its own checkpoint, and the records do not repeat them |

The checkpoint does not carry the message of a child run that has ended. A
resume does not read it: an ended child is not run again, or it is started
again with the words of the state that runs it. How much smaller the records
are depends on the length of the words each finished child's last step was
handed. The variables of a finished child stay in its record and are counted.

**Trust.** `looms workflow run` and `looms workflow resume` trust only the
workflow file named on the command line. Its tool states, edge hooks and
computed destinations, and those of a child written inline into it, run with
the tools of the workflow's agents as configured
(`orchestration.PatternPolicy.Operator`). Two kinds of workflow are not
trusted, and their tool states may call only the tools in
`workflows.remote_tool_state_tools` (default: none), with
`tools.permissions.yolo` withheld:

- a file in the saved-workflows folder, `$LOOM_DATA_DIR/workflows`, unless the
  command is given `--trust`. The weaver's `create_workflow` and
  `update_workflow` write that folder, and only that folder (they refuse a
  name that is not one plain file name, in which a `:` is allowed, and they
  do not write through a symbolic link that leaves the folder), and a remote
  caller of `looms serve` can reach them. The command resolves symlinks before it compares the
  file's folder with that folder, and prints a `Trust: remote` line for such
  a file. This covers the weaver's file actions only. By default every agent
  has `shell_execute`, and a remote caller can make an agent's shell write a
  file outside that folder. The command trusts such a file as yours. See
  [Trust Model: State-Machine Workflows](security-model.md#trust-model-state-machine-workflows).
- a saved workflow that a delegate state names, and every child beneath it.
  `--trust` does not change this.

A refused workflow names `workflows.remote_tool_state_tools` and `--trust`.
`looms serve` reads the same key from the same `looms.yaml`. A tool that you
list there for a CLI run may also run in the tool states of every workflow that
a remote caller of `looms serve` sends. To run a saved child with your own
trust and not open the tool to `looms serve`, write the child inline into your
file, or run the child's own file with `looms workflow run --trust`.

**Flags (list):**

| Flag | Type | Default | Description |
|------|------|---------|-------------|
| `-d`, `--dir` | string | `""` | Directory to search (default: auto-detect) |

**Examples:**

Validate a workflow file:
```bash
looms workflow validate architecture-debate.yaml
```

Execute a workflow:
```bash
looms workflow run code-review.yaml
```

Execute with specific threads:
```bash
looms workflow run --threads=architect,pragmatist code-review.yaml
```

Dry-run (validate without executing):
```bash
looms workflow run --dry-run feature-pipeline.yaml
```

List available workflows:
```bash
looms workflow list examples/workflows
```

**Running a state machine:**

A `state-machine` workflow runs with `looms workflow run` like any other
pattern. Its keys and behavior are in
[State Machine Workflow Reference](workflow-state-machine.md). The sample is in
`examples/reference/workflows/state-machine/`:

```bash
mkdir -p "$LOOM_DATA_DIR/agents"
cp examples/reference/workflows/state-machine/agents/note-writer.yaml "$LOOM_DATA_DIR/agents/"
looms workflow validate examples/reference/workflows/state-machine/workflows/note-and-check.yaml
looms workflow run examples/reference/workflows/state-machine/workflows/note-and-check.yaml
```

`looms workflow validate` and `looms workflow run --dry-run` make, for a state
machine, every check of the definition that the engine makes before any state
runs (`orchestration.ValidateStateMachine`; the list is in
[Checks Before Any State Runs](workflow-state-machine.md#checks-before-any-state-runs)).
They also read the workflows that its delegate states name from
`$LOOM_DATA_DIR/workflows`: a name that reaches itself through the workflows
it delegates to, or a saved workflow that the loader refuses, fails the
command. They start no agent and no tool. For a state machine the output ends
with one line that names what was not checked, because it needs the host:

```text
   Not checked, because it needs the host (`looms workflow run` checks it before any state runs): that each agent exists and has an event log, that each tool exists and is allowed, and `dir` against workflows.dir_roots. The machine names no child workflow.
```

The line names each child workflow that was read and checked, and each one
that is not in the folder and so was not checked.

For a state machine, `looms workflow run` does these things:

- It gives every agent an execution log, with no setting. A state machine
  refuses an agent that has no execution log. The log's store holds the
  session lease, which lets one turn at a time run in a session. For every
  other agent the lease is opt-in (`session_lease.enabled`), and that setting
  does not replace the log for a state machine. The
  log and the run's sessions are in the storage backend of `looms.yaml`. On
  Postgres, give `--user`. If the backend cannot be opened or migrated, the
  run stops before any agent is built, and the error names the cause.
  `execution_log.enabled: true` turns the log on for every other pattern too.
- It runs tool states, edge hooks and computed destinations with the tools of
  the workflow's own agents: the agents that the machine names. The call goes
  through the admission chain of the agent that has the tool. A tool is
  taken by its exact registered name. A call that needs a person's approval
  (an approval binding of the chain) is refused at once with
  `approval_required`: a held call would block the run until a person
  answers or the approval timeout ends, so it does not wait for a person. A
  refused or denied tool is a step that could not run: the step escalates
  to its manager, or, with no manager, the run parks at that state with the
  refusal as its error. On a tool state with `route_on: status` it does not
  take the `error` route, which is for a call that failed. To let the step
  run, make the step an agent state:
  the model's call then asks for the approval in a session, where a person
  can answer it. On `looms serve` that call holds the run until a person
  answers (`looms hitl respond`) or `tools.permissions.timeout_seconds` ends
  (300 s when unset). Loom has no setting that allows a tool for one agent. The
  rule that asks is a `tools.hooks` binding of `looms serve`, and it is
  server-wide (a binding has a tool scope and a parameter matcher, and no
  agent): to remove or narrow it removes the approval for every agent.
  `tools.permissions.allowed_tools` is server-wide too and does not answer a
  binding that asks. `looms workflow run` itself gives its agents no
  admission chain and no permission checker (it reads neither `tools.hooks`
  nor `tools.permissions`), so this refusal comes on `looms serve` and in a
  host that sets a chain, not under this command. The file named
  on the command line is the operator's own run
  (`orchestration.PatternPolicy.Operator`), so these calls are not held to
  `workflows.remote_tool_state_tools`, unless the file is in the
  saved-workflows folder and `--trust` is not given (see "Trust" above). A
  machine that names a tool that none of its agents has is refused before any
  state runs.
- It finds a delegate state's named workflow (`delegate: {workflow: <name>}`)
  as `$LOOM_DATA_DIR/workflows/<name>.yaml`. That workflow is not the
  operator's own: its tool states are held to
  `workflows.remote_tool_state_tools`.
- It holds the machine's `dir`, and the folder its agent steps work in, to the
  folders of `workflows.dir_roots` in `looms.yaml` (default: `LOOM_DATA_DIR`
  only). A relative `dir` is placed under the first folder. A machine outside
  them is refused before any state runs. A relative `agent_dir` with no `dir`
  stops the step.

`looms serve` gives the same tools and saved workflows to `ExecuteWorkflow`
and to scheduled workflows. The scheduled workflows share one orchestrator,
but a machine can use only the tools of the agents that it names, not the
tools of an agent that only another scheduled workflow names. A delegated
child also gets the tools of the agents that its parent runs name. It does not
turn the execution log on by itself,
because its agents are shared by every chat and every workflow. Set
`execution_log.enabled: true` (or `LOOM_EXECUTION_LOG_ENABLED=true`) and
restart it. Without the log, `ExecuteWorkflow` refuses a state machine with
`FailedPrecondition`, and the message names the key to set. It does not carry
the path of the server's config file, because the caller can be on another
machine: the server log names the file at startup (`config_file`).

`looms serve` treats every workflow it runs as a remote caller's (an inline
pattern, a saved workflow, a schedule). Its tool states, edge hooks and
computed destinations may call only the tools in
`workflows.remote_tool_state_tools` (default: none), and each call is held to
the agent's permission checker with `tools.permissions.yolo` withheld. A
workflow that names another tool, or whose `dir` is outside
`workflows.dir_roots`, is refused with `PermissionDenied`. See
[Trust Model: State-Machine Workflows](security-model.md#trust-model-state-machine-workflows).

**A parked run can be resumed only on the CLI.** `looms workflow run` keeps
the checkpoint of a run that parks (a gate, a cost ceiling, a transition
bound, a word that nothing routes, a step that could not run and has no
manager), and `looms workflow resume` takes the run up from it. `looms serve`
and its scheduler keep no checkpoint and have no resume call. When a workflow
that `ExecuteWorkflow`, `StreamWorkflow` or a schedule runs parks there, the
run ends:

| What happened | `ExecuteWorkflow` / `StreamWorkflow` status | Stored |
|---------------|---------------------------------------------|--------|
| The run parked | `FailedPrecondition`, message `workflow parked: ...` with the place and the reason | status `failed`; the error is the same text |
| A stopped child's record is missing (`orchestration.ErrChildRecordMissing`) | `FailedPrecondition` | status `failed` |
| The run records are too large for a checkpoint (`orchestration.ErrRecordsTooLarge`) | `FailedPrecondition`, message `workflow execution failed: ...` with the size and the bound | status `failed` |

The text of a park says that this host does not keep the checkpoint and that
the run cannot be resumed here. Do not send the same run again, in any of the
three cases: it starts from its first state and stops at the same place. No
case is `ResourceExhausted` or `Unavailable`, the codes this server uses for
"retry later". For records that are too large, give the run fewer children,
or keep less in their variables. The server logs the park at Warn
with the execution id and the run id (`workflow_id`); a scheduled run's
history has status `failed` with the same text, and its log line also has
the schedule id. A pipeline that parks at a stage gate is reported the same
way. To run a workflow that can park, use `looms workflow run`.


### looms learning

Manage the Learning Agent (Burler) -- self-improving agent system.

**Usage:**
```bash
looms learning <subcommand> [flags]
```

**Subcommands:**

| Subcommand | Description |
|------------|-------------|
| `analyze` | Analyze pattern effectiveness |
| `proposals` | List improvement proposals |
| `apply <improvement-id>` | Apply an improvement proposal |
| `rollback <improvement-id>` | Rollback an applied improvement |
| `history` | Get improvement history |
| `stream` | Stream real-time pattern metrics |
| `tune` | Automatically tune pattern priorities |

All subcommands share these common flags:

| Flag | Type | Default | Description |
|------|------|---------|-------------|
| `--server` | string | `localhost:60051` | Loom server address |
| `--timeout` | int | `30` | Request timeout in seconds |

**Flags (analyze):**

| Flag | Type | Default | Description |
|------|------|---------|-------------|
| `--domain` | string | `""` | Filter by domain (optional) |
| `--agent` | string | `""` | Filter by agent ID (optional) |
| `--window` | int | `24` | Time window in hours |

**Flags (proposals):**

| Flag | Type | Default | Description |
|------|------|---------|-------------|
| `--domain` | string | `""` | Filter by domain |
| `--agent` | string | `""` | Filter by agent ID |
| `--status` | string | `pending` | Filter by status (pending, applied, rolled_back, rejected). Note: unrecognized values default to pending. |
| `--limit` | int32 | `20` | Maximum number of proposals to show |

**Flags (history):**

| Flag | Type | Default | Description |
|------|------|---------|-------------|
| `--domain` | string | `""` | Filter by domain |
| `--agent` | string | `""` | Filter by agent ID |
| `--status` | string | `""` | Filter by status (pending, applied, rolled_back, rejected) |
| `--limit` | int32 | `50` | Maximum number of entries |

**Flags (stream):**

| Flag | Type | Default | Description |
|------|------|---------|-------------|
| `--domain` | string | `""` | Filter by domain |
| `--agent` | string | `""` | Filter by agent ID |

**Flags (tune):**

| Flag | Type | Default | Description |
|------|------|---------|-------------|
| `--domain` | string | `""` | Filter by domain |
| `--agent` | string | `""` | Filter by agent ID |
| `--strategy` | string | `moderate` | Tuning strategy (conservative, moderate, aggressive) |
| `--dry-run` | bool | `false` | Preview changes without applying them |
| `--library` | string | required | Path to pattern library YAML files |
| `--cost-weight` | float64 | `0.0` | Legacy: Optimization weight for cost (0.0-1.0) |
| `--quality-weight` | float64 | `0.0` | Legacy: Optimization weight for quality (0.0-1.0) |
| `--latency-weight` | float64 | `0.0` | Legacy: Optimization weight for latency (0.0-1.0) |
| `--dimension-quality` | float64 | `0.0` | Judge dimension weight for quality (0.0-1.0) |
| `--dimension-safety` | float64 | `0.0` | Judge dimension weight for safety (0.0-1.0) |
| `--dimension-cost` | float64 | `0.0` | Judge dimension weight for cost (0.0-1.0) |
| `--dimension-domain` | float64 | `0.0` | Judge dimension weight for domain compliance (0.0-1.0) |
| `--dimension-performance` | float64 | `0.0` | Judge dimension weight for performance (0.0-1.0) |
| `--dimension-usability` | float64 | `0.0` | Judge dimension weight for usability (0.0-1.0) |

**Examples:**

Analyze pattern effectiveness:
```bash
looms learning analyze
looms learning analyze --domain=sql --window=48
looms learning analyze --agent=sql-optimizer-abc123
```

List pending improvement proposals:
```bash
looms learning proposals
looms learning proposals --status=applied --domain=sql
```

Apply an improvement:
```bash
looms learning apply abc123-def456-ghi789
```

Rollback an applied improvement:
```bash
looms learning rollback abc123-def456-ghi789
```

Stream real-time pattern metrics:
```bash
looms learning stream
looms learning stream --domain=sql
```

Tune patterns with dimension weights:
```bash
looms learning tune --domain=sql --strategy=moderate --library=/path/to/patterns
looms learning tune --domain=sql --dry-run \
  --dimension-quality=0.6 --dimension-safety=0.3 --dimension-cost=0.1 \
  --library=/path/to/patterns
```


### looms eval

Run and manage evaluation suites.

**Note:** Requires the `hawk` build tag (`go build -tags hawk,fts5`).

**Usage:**
```bash
looms eval <subcommand> [flags]
```

**Subcommands:**

| Subcommand | Description |
|------------|-------------|
| `run <suite-file>` | Run an evaluation suite |
| `list` | List evaluation runs |
| `show <run-id>` | Show evaluation run details |

**Flags (run):**

| Flag | Type | Default | Description |
|------|------|---------|-------------|
| `--thread` | string | `""` | Thread ID to use (default: suite's agent_id) |
| `--store` | string | `./evals.db` | SQLite database path |

**Flags (list):**

| Flag | Type | Default | Description |
|------|------|---------|-------------|
| `--suite` | string | `""` | Filter by suite name |
| `--store` | string | `./evals.db` | SQLite database path |
| `--limit` | int | `10` | Maximum number of results |

**Flags (show):**

| Flag | Type | Default | Description |
|------|------|---------|-------------|
| `--store` | string | `./evals.db` | SQLite database path |

**Examples:**

Run an eval suite:
```bash
looms eval run examples/dogfooding/config-loader-eval.yaml
```

Run with custom thread ID:
```bash
looms eval run --thread my-thread suite.yaml
```

List recent eval runs for a suite:
```bash
looms eval list --suite config-loader-quality
```

Show specific run details:
```bash
looms eval show 42
```


### looms judge

Multi-dimensional LLM evaluation across 6 dimensions: quality, safety, cost, domain, performance, usability.

**Usage:**
```bash
looms judge <subcommand> [flags]
```

**Subcommands:**

| Subcommand | Description |
|------------|-------------|
| `evaluate` | Evaluate agent output with judges |
| `evaluate-stream` | Evaluate with streaming progress |
| `register <config-file>` | Register a new judge from YAML config |
| `history` | Get judge evaluation history |

All subcommands share these common flags:

| Flag | Type | Default | Description |
|------|------|---------|-------------|
| `--server` | string | `localhost:60051` | Loom server address |
| `--timeout` | int | `60` | Request timeout in seconds |

**Flags (evaluate / evaluate-stream):**

| Flag | Type | Default | Description |
|------|------|---------|-------------|
| `--agent` | string | required | Agent ID |
| `--prompt` | string | `""` | User prompt/input |
| `--prompt-file` | string | `""` | Read prompt from file |
| `--response` | string | `""` | Agent response/output |
| `--response-file` | string | `""` | Read response from file |
| `--judges` | stringSlice | required | Judge IDs (comma-separated) |
| `--aggregation` | string | `weighted-average` | Strategy: weighted-average, all-must-pass, majority-pass, any-pass, min-score, max-score |
| `--export-to-hawk` | bool | `false` | Export results to Hawk |
| `--fail-fast` | bool | `false` | Abort if any critical judge fails |
| `--pattern` | string | `""` | Pattern used (optional) |

**Flags (register):**

| Flag | Type | Default | Description |
|------|------|---------|-------------|
| `--max-attempts` | int | `3` | Maximum retry attempts |
| `--initial-backoff-ms` | int | `1000` | Initial backoff in milliseconds |
| `--max-backoff-ms` | int | `8000` | Maximum backoff in milliseconds |
| `--backoff-multiplier` | float64 | `2.0` | Backoff multiplier |
| `--circuit-breaker` | bool | `true` | Enable circuit breaker |
| `--circuit-breaker-failure-threshold` | int | `5` | Circuit breaker failure threshold |
| `--circuit-breaker-reset-timeout-ms` | int | `60000` | Circuit breaker reset timeout |
| `--circuit-breaker-success-threshold` | int | `2` | Circuit breaker success threshold |

**Flags (history):**

| Flag | Type | Default | Description |
|------|------|---------|-------------|
| `--agent` | string | `""` | Filter by agent ID |
| `--pattern` | string | `""` | Filter by pattern name |
| `--judges` | stringSlice | `[]` | Filter by judge ID(s) |
| `--start-time` | string | `""` | Start time (RFC3339 format) |
| `--end-time` | string | `""` | End time (RFC3339 format) |
| `--limit` | int32 | `50` | Maximum number of results |
| `--offset` | int32 | `0` | Offset for pagination |

**Examples:**

Evaluate with quality and safety judges:
```bash
looms judge evaluate \
  --agent=sql-agent \
  --prompt="Generate a SELECT query" \
  --response="SELECT * FROM users" \
  --judges=quality-judge,safety-judge
```

Stream evaluation progress:
```bash
looms judge evaluate-stream \
  --agent=sql-agent \
  --prompt="Query for admins" \
  --response="SELECT * FROM users WHERE role='admin'" \
  --judges=quality-judge,safety-judge,cost-judge \
  --aggregation=weighted-average
```

Register a judge:
```bash
looms judge register config/judges/quality-judge.yaml
```

View evaluation history:
```bash
looms judge history --agent=sql-agent --limit=20
looms judge history --start-time=2026-01-01T00:00:00Z --end-time=2026-01-10T23:59:59Z
```


### looms validate

Validate Loom configuration files (agent configs, backends, patterns, workflows, skills, eval suites).

**Usage:**
```bash
looms validate <subcommand> [flags]
```

**Subcommands:**

| Subcommand | Description |
|------------|-------------|
| `file <path>` | Validate a single configuration file |
| `dir <path>` | Validate all YAML files in a directory recursively |

The `file` subcommand automatically detects file type by reading the `kind` field in the YAML:
- `Agent` -- Agent configuration. After the structure check, the file is loaded and validated the way `looms serve` loads it at start (the YAML loader, then `ValidateAgentConfig`), so a file the server refuses fails here. A file in the legacy layout (`agent:` at the top, no `kind`) gets the same two checks. The loader expands environment variables; run the command in the server's environment.
- `AgentTemplate` -- Agent template configuration
- `Workflow` -- Workflow configuration. A state machine (`spec.type: state-machine`) is read by the loader that `looms workflow validate` and `looms workflow run` use, so a machine they refuse fails here with the same message. This command does not read the workflows that the machine names, or a child of another pattern type written into a delegate state; see [State-machine workflows](workflow-state-machine.md#limitations).
- `Skill` -- Skill configuration
- `Project` -- Project configuration
- `Backend` -- Backend configuration
- `PatternLibrary` -- Pattern library configuration
- `EvalSuite` -- Evaluation suite configuration

**Examples:**

Validate a single file:
```bash
looms validate file agents/my-agent.yaml
looms validate file workflows/my-workflow.yaml
```

Validate all YAML files in a directory:
```bash
looms validate dir examples/
looms validate dir examples/backends/
```


### looms teleprompter

DSPy-style prompt optimization using multi-judge evaluation.

**Usage:**
```bash
looms teleprompter <subcommand> [flags]
```

**Subcommands:**

| Subcommand | Description |
|------------|-------------|
| `bootstrap` | Bootstrap few-shot demonstrations using multi-judge evaluation |
| `mipro` | MIPRO (Multi-prompt Instruction Proposal Optimizer) prompt optimization |
| `textgrad` | TextGrad-style prompt optimization using gradient-based feedback (not yet integrated with TeleprompterService) |
| `history` | Show compilation history for an agent |
| `rollback <compilation-id>` | Rollback to a previous compilation |
| `compare <compilation-a> <compilation-b>` | A/B test two compiled versions on a testset |

**Flags (bootstrap):**

| Flag | Type | Default | Description |
|------|------|---------|-------------|
| `--agent` | string | required | Agent ID |
| `--trainset` | string | required | Path to training data JSONL file |
| `--judges` | string | required | Comma-separated judge IDs |
| `--output` | string | required | Output file path |
| `--max-demos` | int | `5` | Maximum number of demonstrations to select |
| `--min-confidence` | float64 | `0.8` | Minimum confidence threshold (0.0-1.0) |
| `--dimension-weights` | string | `""` | JSON map of dimension weights |
| `--aggregation` | string | `WEIGHTED_AVERAGE` | Aggregation strategy (WEIGHTED_AVERAGE, ALL_MUST_PASS, MAJORITY_PASS, etc.) |
| `--server` | string | `localhost:60051` | Loom server address |
| `--timeout` | int | `300` | Request timeout in seconds |
| `--export-hawk` | bool | `false` | Export results to Hawk |

**Examples:**

Bootstrap with quality and safety judges:
```bash
looms teleprompter bootstrap \
  --agent=sql-agent \
  --trainset=examples.jsonl \
  --judges=quality-judge,safety-judge \
  --max-demos=5 \
  --min-confidence=0.8 \
  --output=demos.yaml
```

With dimension weights:
```bash
looms teleprompter bootstrap \
  --agent=sql-agent \
  --trainset=examples.jsonl \
  --judges=quality-judge,safety-judge,cost-judge \
  --dimension-weights='{"quality":0.6,"safety":0.3,"cost":0.1}' \
  --max-demos=10 \
  --output=demos.yaml
```


## Client Commands (`loom`)

### loom (root)

Launch the interactive TUI chat interface. Connects to the Loom server via gRPC and provides a Bubbletea-based terminal UI with session management, streaming, and real-time cost tracking.

**Usage:**
```bash
loom [flags]
```

When run without a `--thread` flag, defaults to the built-in "guide" agent that helps users discover and select agents. If the server is not reachable, shows a "no-server" splash with connection instructions.

**Examples:**

Start TUI with auto-select:
```bash
loom
```

Connect to a specific thread:
```bash
loom --thread sql-agent
loom -t file-explorer-abc123
```

Connect to a remote server:
```bash
loom --server 192.168.1.100:60051 --thread sql-agent
```

Resume a previous session:
```bash
loom --thread sql-agent --session sess_abc123
```

Connect with TLS:
```bash
loom --tls --tls-ca-file /path/to/ca.pem --server myserver:60051
```


### loom chat

Send a message to an agent and get a response in the terminal, without launching the TUI.

**Usage:**
```bash
loom chat [message] [flags]
```

The `--thread` flag is required. Message can be provided as an argument, via `--message` flag, or piped from stdin.

**Flags:**

| Flag | Type | Default | Description |
|------|------|---------|-------------|
| `-m`, `--message` | string | `""` | Message to send (if not via args or stdin) |
| `--stream` | bool | `false` | Stream response in real-time (shows progress stages) |
| `--timeout` | duration | `5m` | Timeout for response |

**Examples:**

Send message as argument:
```bash
loom chat --thread sql-agent "show me all tables"
```

Send message via flag:
```bash
loom chat --thread sql-agent --message "explain the schema"
```

Pipe from stdin:
```bash
echo "analyze this query" | loom chat --thread sql-agent
```

Stream response with progress:
```bash
loom chat --thread sql-agent --stream "explain the schema"
```

With custom timeout:
```bash
loom chat --thread sql-agent --timeout 10m "run a long analysis"
```

**With `--session`**, the server resolves the session for the caller before it
runs the turn (`Weave` and `StreamWeave`):

| Session | Result |
|---------|--------|
| The caller's own | The turn runs on the stored history |
| An id the session store does not have | A new session starts under that id |
| Another user's | gRPC `NOT_FOUND` (`session not found`), whether its stored row can be read or not |
| The caller's own, and the session store cannot load it | gRPC `UNAVAILABLE`. No turn runs and nothing is stored. Retry: the next call after the store can read the session runs on the stored history |
| Any id, and the session store answers nothing (an outage) | gRPC `UNAVAILABLE`, the same for every id |


### loom agents

List all available agents and threads configured on the server.

**Usage:**
```bash
loom agents [flags]
```

**Aliases:** `list`, `ls`, `threads`

No additional flags beyond the global client flags.

**Examples:**

```bash
loom agents
loom ls
loom threads
```

**Expected Output:**
```
Available agents (2):

  sql-agent (SQL Agent)
    Status: running | Active sessions: 3 | Total messages: 42
    Uptime: 2h 15m
    Model: claude-sonnet-4-5-20250929 (anthropic)

  file-explorer
    Status: running
    Uptime: 2h 15m

To connect to an agent:
  loom --thread <agent-id>                # Open TUI
  loom chat --thread <agent-id> 'message' # CLI chat
```


### loom sessions

Manage conversation sessions.

**Usage:**
```bash
loom sessions <subcommand> [flags]
```

**Subcommands:**

| Subcommand | Description |
|------------|-------------|
| `list` | List conversation sessions |
| `show <session-id>` | Show session details |
| `delete <session-id>` | Delete a session and its conversation history |
| `resume <session-id>` | Finish a turn that a server crash interrupted (needs `execution_log.enabled`) |
| `resolve-gap <session-id>` | Record the outcome of the tool call `resume` reported as an execution gap |
| `compact <session-id>` | Fold older turns into the summary, keeping the newest turns |

**Flags (list):**

| Flag | Type | Default | Description |
|------|------|---------|-------------|
| `-n`, `--limit` | int32 | `20` | Maximum number of sessions to return |
| `--offset` | int32 | `0` | Number of sessions to skip |

**Examples:**

List sessions:
```bash
loom sessions list
loom sessions list --limit 50
```

Show session details:
```bash
loom sessions show sess_abc123def456
```

Delete a session:
```bash
loom sessions delete sess_abc123def456
```

#### loom sessions resume

Calls the server's `ResumeSession` RPC. The server finishes the session's
interrupted turn on the agent it built for the session, using the execution
log. See the [Crash Resume guide](../guides/crash-resume.md).

| Flag | Type | Default | Description |
|------|------|---------|-------------|
| `--timeout` | duration | `10m` | How long to wait for the resumed turn, which runs LLM and tool calls |

| Result | Output | Exit code |
|--------|--------|-----------|
| Turn finished | `Resumed session <id>.` and the reply | 0 |
| Last turn already complete | `Nothing to resume: ...` | 0 |
| Turn stopped for a human decision | `Session <id> is waiting for a human decision again.` | 0 |
| Execution gap | The call's tool, call ID, step and position, and the `resolve-gap` commands | 1 |
| Refused (gRPC `FAILED_PRECONDITION`) | The turn was not recorded, its batch was not saved, the execution log is off, or a human decision is pending | 1 |
| Busy (gRPC `ABORTED`) | Another process holds the session's lease (a live turn or another resume) | 1 |
| Unavailable (gRPC `UNAVAILABLE`) | The session store cannot load the caller's own session, or answers nothing; nothing ran. Retry once the store answers | 1 |
| Not found (gRPC `NOT_FOUND`) | No such session for the caller: the id is missing or another user's, with no difference between the two | 1 |

#### loom sessions resolve-gap

Calls the server's `ResolveExecutionGap` RPC: records an operator's finding for
the tool call that `resume` reported as an execution gap, then exits. Run
`loom sessions resume` again afterwards.

| Flag | Type | Default | Description |
|------|------|---------|-------------|
| `--outcome` | string | (required) | `succeeded` or `failed` |
| `--result` | string (JSON) | | The call's result; required with `--outcome succeeded` |

```bash
loom sessions resolve-gap sess_abc123def456 --outcome succeeded --result '{"rows": 3}'
loom sessions resolve-gap sess_abc123def456 --outcome failed
```

Exits 1 with gRPC `FAILED_PRECONDITION` when the session has no execution gap,
with gRPC `NOT_FOUND` when the session is missing or another user's, and with
gRPC `UNAVAILABLE` when the session store cannot load the caller's own session
or answers nothing (retry once the store answers).

#### loom sessions compact

Calls the server's `CompactSession` RPC between turns. Older turns are folded
into the session's running summary (one LLM call); no tool result is stubbed.
The system prompt, the summary and the newest turns stay verbatim. Without a
summary nothing is folded and the command fails. See
[Memory Systems](../architecture/memory-systems.md#manual-compaction-and-the-request-size-log).

| Flag | Type | Default | Description |
|------|------|---------|-------------|
| `--keep-turns` | int32 | `0` | Newest turns kept verbatim; `0` is the server default (2) |
| `--focus` | string | | What the summary must keep, in priority order (at most 2000 bytes) |
| `--timeout` | duration | `3m` | How long to wait |

| Result | Output | Exit code |
|--------|--------|-----------|
| Compacted | What was folded, turns kept, estimated tokens before and after | 0 |
| Nothing older than the kept turns | `Nothing to compact: ...` | 0 |
| Busy (gRPC `ABORTED`) | A turn or another compaction is running on the session | 1 |
| Refused (gRPC `FAILED_PRECONDITION`) | The session waits for a human decision | 1 |
| Unavailable (gRPC `UNAVAILABLE`) | No summary could be produced, the result could not be saved, the session store cannot load the caller's own session, or the session store answers nothing; history is unchanged | 1 |
| Not found (gRPC `NOT_FOUND`) | No such session for the caller: the id is missing or another user's, with no difference between the two | 1 |

```bash
loom sessions compact sess_abc123def456 --focus "keep the final SQL and the open approvals"
```


### loom artifacts

Manage artifacts (upload, download, search, delete).

**Usage:**
```bash
loom artifacts <subcommand> [flags]
```

**Subcommands:**

| Subcommand | Description |
|------------|-------------|
| `list` | List artifacts with optional filtering |
| `search <query>` | Search artifacts with FTS5 full-text search |
| `show <id-or-name>` | Show artifact details |
| `upload <file-path>` | Upload a file as an artifact |
| `download <id-or-name>` | Download artifact content |
| `delete <id-or-name>` | Delete an artifact |
| `stats` | Show artifact storage statistics |

**Flags (list):**

| Flag | Type | Default | Description |
|------|------|---------|-------------|
| `-n`, `--limit` | int32 | `20` | Maximum number of artifacts to return |
| `--offset` | int32 | `0` | Number of artifacts to skip |
| `--source` | string | `""` | Filter by source (user, generated, agent) |
| `--content-type` | string | `""` | Filter by MIME type |
| `--tags` | stringSlice | `[]` | Filter by tags (comma-separated) |
| `--include-deleted` | bool | `false` | Include soft-deleted artifacts |

**Flags (search):**

| Flag | Type | Default | Description |
|------|------|---------|-------------|
| `-n`, `--limit` | int32 | `20` | Maximum number of results to return |

**Flags (upload):**

| Flag | Type | Default | Description |
|------|------|---------|-------------|
| `--purpose` | string | `""` | Purpose or description of the artifact |
| `--tags` | stringSlice | `[]` | Tags for the artifact (comma-separated) |

**Flags (download):**

| Flag | Type | Default | Description |
|------|------|---------|-------------|
| `-o`, `--output` | string | `""` | Output file path (default: stdout or original filename) |

**Flags (delete):**

| Flag | Type | Default | Description |
|------|------|---------|-------------|
| `--hard` | bool | `false` | Permanently delete artifact (cannot be undone) |

**Examples:**

List artifacts:
```bash
loom artifacts list
loom artifacts list --source user --tags sql,report
```

Search artifacts:
```bash
loom artifacts search "sales report"
loom artifacts search "excel AND quarterly"
```

Upload a file:
```bash
loom artifacts upload ~/data.csv
loom artifacts upload report.pdf --purpose "Q4 sales report" --tags excel,sales,2024
```

Download an artifact:
```bash
loom artifacts download art_abc123def456
loom artifacts download data.csv --output ~/Downloads/data.csv
```

Delete an artifact:
```bash
loom artifacts delete art_abc123def456
loom artifacts delete data.csv --hard
```

Show storage stats:
```bash
loom artifacts stats
```


### loom mcp

Manage Model Context Protocol (MCP) servers.

**Usage:**
```bash
loom mcp <subcommand> [flags]
```

**Subcommands:**

| Subcommand | Description |
|------------|-------------|
| `list` | List configured MCP servers and their status |
| `test <server-name>` | Test MCP server connection |
| `tools <server-name>` | List tools from a specific MCP server |

**Examples:**

List MCP servers:
```bash
loom mcp list
```

Test MCP server connection:
```bash
loom mcp test vantage
```

List tools from a server:
```bash
loom mcp tools github
```


### loom providers

Manage the LLM provider pool.

**Usage:**
```bash
loom providers <subcommand> [flags]
```

**Subcommands:**

| Subcommand | Description |
|------------|-------------|
| `list` | List available providers in the pool |
| `switch <provider-name>` | Switch to a named provider |

**Flags (switch):**

| Flag | Type | Default | Description |
|------|------|---------|-------------|
| `--session` | string | `""` | Session ID to switch model for |
| `--thread` | string | `""` | Thread (agent) ID |

**Examples:**

List available providers:
```bash
loom providers list
```

**Expected Output:**
```
NAME      PROVIDER    MODEL                           ACTIVE
fast      anthropic   claude-sonnet-4-5-20250929      ✓
cheap     ollama      qwen2.5:7b
```

Switch to a different provider:
```bash
loom providers switch cheap
loom providers switch fast --session sess_abc123
```


### loom skills

**Available since**: v1.2.0+ (PRs #182, #183)

Manage the server's skill catalog. The `import`, `add`, and `classify` subcommands are thin gRPC clients of `SkillsImportService` — all transformation, classification, and writes happen on the server, which holds the classifier credentials, the persisted index, and the wired router subsystems that need to be reloaded after writes. `migrate` is a local YAML transform with no server dependency.

**Usage:**
```bash
loom skills <subcommand> [flags]
```

**Subcommands:**

| Subcommand | Description |
|------------|-------------|
| `import <src-dir>` | Walk a tree of Anthropic-style Agent Skill directories and convert each to a loom/v1 YAML on the server. Streams per-skill progress. |
| `add <path>` | Add a single skill from a directory or `.zip` archive. |
| `classify <skill-name>` | Re-classify an already-imported skill's `parent_index_path` using the graph-aware classifier. |
| `migrate <agent.yaml>` | Convert a legacy `enabled_skills`/`disabled_skills` agent config to the new `bindings` block. Prints to stdout. |

**Source delivery for `import` and `add`**: when `--server` resolves to a loopback address (default: `127.0.0.1:60051`), the CLI sends the source path via `src_dir` and the server reads it directly. For non-loopback servers, the CLI zips the source tree client-side and uploads it. `--zip` forces zip mode regardless of address.

---

#### loom skills import

Bulk-import Anthropic-style Agent Skill directories. The server walks `<src-dir>` for subdirectories containing a `SKILL.md` file and converts each one into a loom/v1 Skill YAML.

**Usage:**
```bash
loom skills import <src-dir> [flags]
```

**Flags:**

| Flag | Type | Default | Description |
|------|------|---------|-------------|
| `--out` | string | `""` | Server-side output directory. Empty uses the server's default (`$LOOM_SKILLS_DIR` or `~/.loom/skills`). |
| `--dry-run` | bool | `false` | Server reports what would be written; no files written. |
| `--force` | bool | `false` | Overwrite existing destination YAML files. |
| `--classify` | bool | `false` | Server runs the graph-aware LLM classifier to assign `parent_index_path`. Requires `LOOM_CLASSIFY_PROVIDER` + the provider's standard creds on the server. |
| `--taxonomy` | string | `""` | Path to a custom taxonomy YAML; only consulted with `--classify`. File contents are uploaded to the server. |
| `--zip` | bool | `false` | Zip `<src-dir>` and upload to the server even when the server is on a loopback address. |

**Behavior**:
- Reference markdown files under `<skill>/references/` are inlined into the generated `prompt.instructions` under labeled `## Reference: <basename>` sections.
- Cross-skill markdown links of the form `[name](../<other>/SKILL.md)` are extracted into `skill_refs` (capped at 3).
- Trigger keywords are synthesized from the skill name and any `## When to Use` bullets.
- `<name>/SKILL.md` ending in `-skill-index` becomes a parent-index meta skill (`mode: ALWAYS`, `domain: meta-agent`).
- `agent-skill-builder` is skipped (meta-tooling for authoring skills).
- After a successful import, the server reloads all running agents' routers so newly imported skills are routable on the next chat turn.

**Examples:**

```bash
# Default destination (server's $LOOM_SKILLS_DIR or ~/.loom/skills)
loom skills import ~/Projects/skills

# Custom server-side output directory
loom skills import ~/Projects/skills --out /custom/server-side/path

# Dry run (server reports what would be written)
loom skills import ~/Projects/skills --dry-run

# Force zip upload (e.g., for a non-loopback dev server)
loom skills import ~/Projects/skills --zip

# Classify against a custom taxonomy
loom skills import ~/Projects/skills --classify --taxonomy ~/my-taxonomy.yaml
```

---

#### loom skills add

Add a single skill from a directory or zip archive.

**Usage:**
```bash
loom skills add <path> [flags]
```

`<path>` is either a directory containing exactly one `<name>/` subdirectory holding `SKILL.md` (+ optional `references/*.md`), or a `.zip` file with the same shape.

**Flags:**

| Flag | Type | Default | Description |
|------|------|---------|-------------|
| `--out` | string | `""` | Server-side output directory. Empty uses the server's default. |
| `--force` | bool | `false` | Overwrite existing destination YAML if a skill with this name already exists in the catalog. |
| `--classify` | bool | `false` | Server runs `ClassifyAgainstGraph`: the classifier sees the live catalog and tends to join existing buckets. |
| `--taxonomy` | string | `""` | Path to a custom taxonomy YAML; only consulted with `--classify`. |
| `--zip` | bool | `false` | Zip the source and upload (forced for non-loopback servers). |

**Examples:**

```bash
# Add from a directory
loom skills add ~/Projects/skills/teradata-recovery

# Add from a zip archive
loom skills add ~/Downloads/teradata-recovery.zip

# Add and classify in one shot
loom skills add ~/Projects/skills/teradata-recovery --classify
```

---

#### loom skills classify

Re-classify an already-imported skill's `parent_index_path` using the graph-aware classifier. Useful after hand-editing a skill or after a taxonomy change.

**Usage:**
```bash
loom skills classify <skill-name> [flags]
```

**Flags:**

| Flag | Type | Default | Description |
|------|------|---------|-------------|
| `--taxonomy` | string | `""` | Path to a custom taxonomy YAML (uploaded to the server). Empty uses the server's default seed. |

**Errors:**

| gRPC Code | Condition |
|---|---|
| `FailedPrecondition` | Server has no classifier provider configured (`LOOM_CLASSIFY_PROVIDER` + creds missing). |
| `NotFound` | No skill with the given name exists in the server's `skills_dir`. |

**Behavior**: The server reads the skill from `skills_dir`, builds a `GraphContext` from the live router index, runs the graph-aware classifier, writes the updated YAML back, and triggers a router rebuild. When the persisted index has not been built yet (fresh server, pre-warm), the server builds it inline before reading — the first call after boot may therefore be slower than subsequent ones.

**Examples:**

```bash
# Re-classify with the server's default taxonomy
loom skills classify teradata-statistics

# Re-classify against a custom taxonomy
loom skills classify teradata-statistics --taxonomy ~/my-taxonomy.yaml
```

---

#### loom skills migrate

**Available since**: v1.2.0 (skills overhaul Phase 11)

Migrate a legacy `enabled_skills`/`disabled_skills` agent config to the new `bindings` block. Local YAML transformation; no server contact.

**Usage:**
```bash
loom skills migrate <agent.yaml>
```

**Behavior**:
- `enabled_skills` present → emits `bindings:` with `mode: EAGER` (preserves v1.2.0 behavior).
- `enabled_skills` empty → no bindings synthesized; runtime applies the LAZY default minus `disabled_skills`.
- The original `enabled_skills`/`disabled_skills` keys are retained as a fallback shim.
- Output goes to stdout; redirect to a file to write.

**Examples:**

```bash
# Preview migrated config
loom skills migrate examples/agent.yaml

# Write to a new file
loom skills migrate examples/agent.yaml > examples/agent-migrated.yaml
```

**See also**: [`skills-import.md`](../architecture/skills-import.md) (importer internals + taxonomy format), [`skills-import-guide.md`](../guides/skills-import-guide.md) (workflow guide).

---

### loom decision

Shadow-evaluate the typed decision layer (`pkg/decision`) against Loom's own telemetry, or ask a decider one question directly. `replay` and `report` open the local SQLite `loom.db` directly; they do not talk to a server, and they cannot read shadow rows a Postgres-backed server stored. Agreement is with what Loom decides today, not with ground truth. See [`decision-layer.md`](../architecture/decision-layer.md).

**Usage:**
```bash
loom decision <subcommand> [flags]
```

**Subcommands:**

| Subcommand | Description |
|------------|-------------|
| `replay` | Run recorded `tool_executions` rows through the `tool.failure_kind` request and store one shadow row per question, comparing the decider's answer with the `Success` flag plus `fabric.InferErrorType`. |
| `report` | Read shadow rows for a site and print agreement, expected calibration error, confusion, decider error rate, the most frequent decider errors, latency percentiles and token and cost totals as Markdown. |
| `ask` | Put one typed question about facts you supply to a decider and print the answer: the probability or label to branch on first, then the whole distribution, the decider's confidence, model, cost and latency. The same request the agent `decide` tool sends (site `tool.decide`). Writes nothing to `loom.db`. |

**Flags (all subcommands):**

| Flag | Type | Default | Description |
|------|------|---------|-------------|
| `--db` | string | `$LOOM_DATA_DIR/loom.db` | Path to `loom.db` |

**Flags (replay):**

| Flag | Type | Default | Description |
|------|------|---------|-------------|
| `--decider` | string | `llm` | `jev`, `llm` or `mock` (`mock` returns a fixed answer, for exercising the pipeline) |
| `--provider` | string | `$LOOM_LLM_PROVIDER`, else `anthropic` | LLM provider for `--decider llm`; credentials from the usual provider env vars |
| `--model` | string | provider default | Model for `--decider llm`; with `--decider jev`, the Jev model id |
| `--base-url` | string | `$TYPESAFE_BASE_URL`, else provider default | Endpoint for `--decider jev`, `https` only. `LOOM_DECISION_BASE_URL` is not read here |
| `--allow-insecure-http` | bool | `false` | With `--decider jev`: allow an `http://` `--base-url` on a loopback host |
| `--rpm` | float | `0` (client default, 1,000) | With `--decider jev`: requests per minute (the Vercel AI Gateway free tier allows 30) |
| `--limit` | int | `1000` | Maximum executions to replay, newest first |
| `--errors-only` | bool | `false` | Replay only executions that recorded an error |
| `--sample` | string | `newest` | `newest` or `random` (random reaches across the whole history) |
| `--seed` | int | `0` | With `--sample random`: a fixed order so two deciders score the same rows (`0` = random) |
| `--concurrency` | int | `4` | Decider calls in flight at once |
| `--dry-run` | bool | `false` | Build requests and references, call no decider, write nothing |

`--decider jev` reads `TYPESAFE_API_KEY`, else `AI_GATEWAY_API_KEY`, else `JEV_API_KEY` (see `ENV_VARS.md`), and sends each replayed row's tool name, error code, error text (up to 2,000 runes) and input digest to the endpoint.

**Flags (report):**

| Flag | Type | Default | Description |
|------|------|---------|-------------|
| `--site` | string | `tool.failure_kind` | Site to report on (empty = all sites) |
| `--since` | string | `""` | Only rows recorded after a duration ago (`24h`), a day count (`7d`) or an RFC3339 time |
| `--limit` | int | `0` (store default) | Maximum rows to read, newest first |

**Flags (ask):** `loom decision ask [flags] QUESTION` (exactly one question argument)

| Flag | Type | Default | Description |
|------|------|---------|-------------|
| `--decider` | string | `jev` | `jev`, `llm` or `mock` (`mock` scripts a plausible answer, so the command runs without credentials) |
| `--kind` | string | `yes_no` | `yes_no`, `choice` or `scale` |
| `--facts` | string | **required** | What the answer depends on: plain text, JSON text, or `@path` to read either from a file. A JSON object becomes structured facts. The decider sees only the facts and the question |
| `--options` | strings | none | `choice`: the labels to choose among (`none_of_these` is added); `scale`: the levels, lowest first (2 to 10) |
| `--when-yes` | string | `""` | `yes_no`: what a yes means |
| `--when-no` | string | `""` | `yes_no`: what a no means |
| `--json` | bool | `false` | Print the answer as JSON |
| `--timeout` | duration | `30s` | Decider call timeout |
| `--provider` | string | `$LOOM_LLM_PROVIDER`, else `anthropic` | LLM provider for `--decider llm` |
| `--model` | string | decider default | Model for the chosen decider |
| `--base-url` | string | `$TYPESAFE_BASE_URL`, else provider default | Endpoint for `--decider jev`, `https` only. `LOOM_DECISION_BASE_URL` is not read here |
| `--allow-insecure-http` | bool | `false` | With `--decider jev`: allow an `http://` `--base-url` on a loopback host |
| `--rpm` | float | `0` (client default) | With `--decider jev`: requests per minute |

`--decider jev` sends the facts and the question to the endpoint, with the same credential order as `replay`.

**Examples:**
```bash
# Exercise the pipeline without a provider
loom decision replay --decider mock --dry-run --limit 50

# Score 600 random failed executions with Jev through the gateway free tier
AI_GATEWAY_API_KEY=... loom decision replay --decider jev \
  --errors-only --sample random --seed 7 --limit 600 --rpm 28

# Report the last week
loom decision report --site tool.failure_kind --since 7d

# Ask one question without an agent
loom decision ask --decider jev --kind choice --options transient,auth,bad_input \
  --facts @error.txt "What kind of failure is this?"
```


## Environment Variables

### Server Environment

```bash
# Data directory (all defaults relative to this)
LOOM_DATA_DIR=~/.loom              # Default data directory

# LLM providers (alternatives to config file / keyring)
ANTHROPIC_API_KEY=sk-ant-...
AWS_REGION=us-west-2
OLLAMA_BASE_URL=http://localhost:11434
```

### Client Environment

```bash
# Data directory
LOOM_DATA_DIR=~/.loom
```


## Configuration Files

### Server Configuration (`$LOOM_DATA_DIR/looms.yaml`)

```yaml
server:
  port: 60051
  host: 0.0.0.0
  enable_reflection: true
  http_port: 5006

llm:
  provider: anthropic
  anthropic_model: claude-sonnet-4-5-20250929
  # anthropic_api_key: set via keyring (looms config set-key anthropic_api_key)
  temperature: 1.0
  max_tokens: 4096
  timeout_seconds: 60

database:
  path: ./loom.db
  driver: sqlite

observability:
  enabled: false
  provider: hawk
  hawk_endpoint: ""

logging:
  level: info
  format: text

tools:
  permissions:
    yolo: false
    require_approval: false

# Multi-agent configuration
agents:
  agents:
    sql-agent:
      name: SQL Agent
      description: Queries databases
      backend_path: ./examples/backends/sqlite.yaml
      system_prompt: |
        Help users query databases. Explain what you're doing before taking action.
      max_turns: 25
      max_tool_executions: 50
      enable_tracing: true
```


## Exit Codes

All commands use standard exit codes:

| Code | Meaning |
|------|---------|
| 0 | Success |
| 1 | General error |


## Common Workflows

### Initial Setup

```bash
# 1. Initialize server configuration interactively
looms config init

# 2. Store API key securely
looms config set-key anthropic_api_key

# 3. Start the server
looms serve

# 4. In another terminal, list available agents
loom agents

# 5. Connect to an agent
loom --thread sql-agent

# 6. Or use CLI chat
loom chat --thread sql-agent "show me all tables"
```


### Pattern Development

```bash
# 1. Create pattern from file
looms pattern create my-pattern --thread sql-thread --file pattern.yaml

# 2. Watch for pattern updates in real-time
looms pattern watch --thread sql-thread

# 3. Monitor pattern effectiveness
looms learning analyze --domain=sql --window=24

# 4. Tune pattern priorities
looms learning tune --domain=sql --strategy=moderate --library=/path/to/patterns
```


### Evaluation Workflow

```bash
# 1. Run evaluation suite
looms eval run examples/dogfooding/config-loader-eval.yaml

# 2. List eval runs
looms eval list --suite config-loader-quality

# 3. Show run details
looms eval show 42

# 4. Judge-based evaluation
looms judge evaluate \
  --agent=sql-agent \
  --judges=quality-judge,safety-judge \
  --prompt="Generate a SELECT query" \
  --response="SELECT * FROM users"
```


### Database Upgrade

```bash
# 1. Check pending migrations (dry-run)
looms upgrade --dry-run

# 2. Apply migrations (with automatic backup)
looms upgrade --yes
```


## Troubleshooting

### Server Won't Start

**Symptom:** `looms serve` fails with "address already in use"

**Solution:**
```bash
# Check what's using the port
lsof -i :60051

# Kill the process or use a different port
looms serve --port 9090
```


### Cannot Connect to Server

**Symptom:** `loom agents` fails with "Failed to connect to Loom server"

**Solution:**
```bash
# Verify server is running
lsof -i :60051

# Check server address
loom agents --server 127.0.0.1:60051

# Test connectivity
grpcurl -plaintext localhost:60051 list
```


### MCP Server Connection Failed

**Symptom:** `loom mcp test` shows "Not connected"

**Solution:**
```bash
# Test MCP server manually
loom mcp test vantage

# Check server details in output
# Verify the command exists and is executable
which vantage-mcp
```


### No LLM Provider Configured

**Symptom:** `looms serve` fails with "No LLM provider configured"

**Solution:**
```bash
# Run interactive setup
looms config init

# Or set manually
looms config set llm.provider anthropic
looms config set-key anthropic_api_key
```


## See Also

- [Agent Configuration Reference](./agent-configuration.md) - Agent YAML spec
- [Backend Reference](./backend.md) - Backend configuration
- [Pattern System Reference](./patterns.md) - Pattern authoring guide
- [LLM Providers Reference](./llm-providers.md) - LLM configuration
