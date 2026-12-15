
# Security Model Reference

**Version**: v1.3.0

Security model for Loom's multi-tenancy, user identity, and data isolation features.
This document covers the trust model for `x-user-id`, PostgreSQL Row-Level Security (RLS),
admin token authentication, and deployment requirements.

**Available Since**: v1.1.0 (PostgreSQL multi-tenancy)


## Table of Contents

- [Quick Reference](#quick-reference)
- [Trust Model: x-user-id Header](#trust-model-x-user-id-header)
- [What Loom Validates](#what-loom-validates)
- [What Loom Does NOT Do](#what-loom-does-not-do)
- [Trust Model: Tool Servers](#trust-model-tool-servers)
- [Trust Model: State-Machine Workflows](#trust-model-state-machine-workflows)
- [PostgreSQL Row-Level Security (RLS)](#postgresql-row-level-security-rls)
- [Admin Token Authentication](#admin-token-authentication)
- [Deployment Requirements](#deployment-requirements)
- [Recommended Deployment Patterns](#recommended-deployment-patterns)
- [SQLite Limitations](#sqlite-limitations)
- [Configuration Reference](#configuration-reference)
- [Threat Model](#threat-model)
- [See Also](#see-also)


## Quick Reference

| Aspect | Status | Details |
|--------|--------|---------|
| User authentication | **Not performed by Loom** | Delegated to reverse proxy / API gateway |
| User identity source | `x-user-id` gRPC metadata header | Trusted as-is from caller |
| Identity validation | Input sanitization only | Max 256 chars, no control characters |
| Data isolation (PostgreSQL) | Row-Level Security (RLS) | `set_config('app.current_user_id', $1, true)` per transaction |
| Data isolation (SQLite) | **None** | Single-tenant mode, all data shared |
| Admin authentication | `x-admin-token` gRPC metadata header | Compared against `LOOM_ADMIN_TOKEN` env var |
| Transport security | TLS (configurable) | See `docs/reference/tls.md` |
| JWT verification | **Not performed** | Must be done by upstream proxy |
| OAuth/OIDC | **Not performed** | Must be done by upstream proxy |


## Trust Model: x-user-id Header

Loom uses a **trusted header** model for user identity. The `x-user-id` gRPC metadata
header is the sole source of user identity for all tenant-scoped operations.

### How It Works

1. A client sends a gRPC request with `x-user-id` metadata.
2. Loom's `UserIDUnaryInterceptor` or `UserIDStreamInterceptor` extracts the value.
3. The value is validated for length and character constraints (see [What Loom Validates](#what-loom-validates)).
4. The validated user ID is stored in the Go `context.Context` via `postgres.ContextWithUserID()`.
5. On every database transaction, `execInTx()` calls `SELECT pg_catalog.set_config('app.current_user_id', $1, true)` to activate RLS policies. This is equivalent to `SET LOCAL` but supports bind parameters (`$1`).

### The Critical Assumption

**Loom trusts whatever value arrives in the `x-user-id` header.**

This means:

- If a caller sends `x-user-id: alice`, Loom treats the request as belonging to user `alice`.
- If a caller sends `x-user-id: bob`, Loom treats the request as belonging to user `bob`.
- Loom does not verify that the caller is actually `alice` or `bob`.
- There is no session token, JWT, cookie, or password check.

This is the standard **API gateway pattern** used by systems like Envoy, Nginx, AWS API Gateway,
and Google Cloud Endpoints. The gateway handles authentication (OAuth, JWT, mTLS, etc.) and
injects a verified identity header before forwarding to the backend service.

### Source Code

- **Interceptors**: `pkg/server/interceptors.go` -- `UserIDUnaryInterceptor`, `UserIDStreamInterceptor`
- **Context propagation**: `pkg/storage/postgres/tenant.go` -- `ContextWithUserID`, `UserIDFromContext`
- **RLS activation**: `pkg/storage/postgres/tenant.go` -- `execInTx` (calls `set_config()` with `is_local=true`)
- **Server wiring**: `cmd/looms/cmd_serve.go` (search for `UserIDConfig`)


## What Loom Validates

Loom performs **input sanitization** on the `x-user-id` header value. This prevents
malformed or malicious values from reaching the database, but it is not authentication.

### Validation Rules

| Rule | Constraint | gRPC Error Code | Error Message |
|------|-----------|-----------------|---------------|
| Non-empty | Must not be empty string | `UNAUTHENTICATED` (when `require_user_id: true`) | `x-user-id header required` |
| Max length | 256 characters maximum | `INVALID_ARGUMENT` | `invalid user ID: user ID exceeds maximum length of 256 characters (got N)` |
| No control characters | No bytes below `0x20` (space) | `INVALID_ARGUMENT` | `invalid user ID: user ID contains control character at position N (byte 0xNN)` |

### Allowed Characters

The following are accepted in user ID values:

- Alphanumeric: `a-z`, `A-Z`, `0-9`
- Common delimiters: `-`, `_`, `.`, `/`, `:`, `~`, `@`
- Spaces (byte `0x20` and above)
- Unicode characters (UTF-8 encoded)
- UUID format: `550e8400-e29b-41d4-a716-446655440000`
- Email format: `alice@example.com`
- Hierarchical format: `org/team/user` or `tenant:user:123`

### Rejected Characters

- Null byte (`0x00`)
- Tab (`0x09`)
- Newline (`0x0A`)
- Carriage return (`0x0D`)
- All ASCII control characters (`0x00` through `0x1F`)

### Why This Matters

The validation prevents:
- SQL injection via the `set_config()` parameter (parameterized queries handle this, but defense-in-depth)
- Log injection via control characters in audit logs
- Header smuggling via embedded newlines
- Buffer-related issues via excessively long values

The validation does **not** prevent:
- Identity spoofing (any string that passes validation is accepted)
- Privilege escalation (if a user guesses another user's ID, they access that user's data)


## What Loom Does NOT Do

Loom explicitly does **not** perform the following security functions. These must be
handled by an upstream reverse proxy or API gateway.

| Function | Status | Who Must Provide |
|----------|--------|-----------------|
| Password authentication | Not implemented | Reverse proxy / identity provider |
| JWT verification | Not implemented | Reverse proxy / API gateway |
| OAuth 2.0 / OIDC | Not implemented | Reverse proxy / identity provider |
| mTLS client certificate validation | Available via TLS config, but does not map cert to user ID | Reverse proxy or custom interceptor |
| Session token management | Not implemented | Reverse proxy / application layer |
| Rate limiting per user | Not implemented | Reverse proxy / API gateway |
| IP allowlisting | Not implemented | Reverse proxy / firewall |
| CORS headers | Not implemented | HTTP gateway or reverse proxy |

### Direct Client Access Is Not Secure

If a client connects directly to the Loom gRPC server without a trusted proxy in front:

- Any client can claim to be any user by setting `x-user-id` to any value.
- There is no way for Loom to distinguish legitimate users from impersonators.
- All RLS isolation is bypassed from a security perspective (the data is isolated per user ID,
  but anyone can claim any user ID).

**This is not a bug. It is the expected deployment model.** Loom is a backend service that
sits behind an authenticating proxy.


## Trust Model: Tool Servers

Connected tool servers -- MCP servers, backends, YAML-declared tools -- are
**operator-chosen and trusted**. Loom does not sandbox what a tool returns, and
several subsystems act on tool output as data:

| Channel | What the server controls | Effect |
|---------|--------------------------|--------|
| Tool result content | The entire payload | Enters the conversation as a tool result the model reads |
| `Result.Metadata` lease events | Any `(kind, id)` acquire/release | Pins the conversation in the scheduler's `RESOURCE_HOLDER` class, or demotes a genuine holder (`pkg/shuttle/lease.go`) |
| Tool error text and result previews | The strings quoted into the lesson-mining prompt | Can be mined into a stored "verified lesson" that is later shown to the model as trusted guidance: inside the **system**-role graph-memory context block, or as a `<system-reminder>` after a failed tool call (`docs/architecture/lesson-grounding-and-credit.md`) |

The lesson channel is the durable one, so it is called out explicitly:

- Mined lessons derive from tool output; a hostile or compromised tool server
  can plant durable, high-salience guidance in agent system prompts.
- The grounding gate defends against the *model's* narrative, not against the
  *server's* content: an attacker controlling both the error and the
  succeeding call controls the observed "change" as well.
- With `fleet_lesson_sharing` enabled, such a lesson lands in the shared
  `__fleet_lessons__` partition and is visible to every agent on the server
  indefinitely.

A trusted tool server is not enough. **Untrusted content can pass through a
trusted tool.** A database error can quote a value a user stored, a web or
file tool returns text someone else wrote, and the model's own tool inputs are
quoted into the mining prompt as well (`FAILED INPUT`, `SUCCEEDED INPUT`,
`CALL BETWEEN FAILURE AND SUCCESS`). So an instruction planted in a tool's
error text, or a model steered by injected content into staging an
error-then-fix pair itself, can come back in a later session as a "verified
lesson": in the graph-memory context block at conversation start, or as a
`<system-reminder>` after a matching error. A planted sentence that names the
changed fragments (for example `INTEGER` and `BIGINT`) passes the grounding
gate, because the gate checks that the lesson names the observed change, not
where its words came from. The mining prompt does not fence or mark quoted
tool text today. Treat lesson mining as reading every tool's output and inputs
into durable guidance: if a tool can return text that an untrusted party
wrote, do not enable `fleet_lesson_sharing` for that agent, and consider
turning off graph-memory extraction (`enable_extraction: false`) for it.

**Deployments running untrusted MCP servers must not enable
`fleet_lesson_sharing`** (it is off by default), and should strip or ignore
tool-supplied metadata keys at the adapter boundary.


## Trust Model: State-Machine Workflows

A state-machine workflow's definition says where its agent steps work
(`dir`, `agent_dir`) and which tools its tool states run, with parameters
from the definition and no model in the loop. A definition can come from a
remote caller, so the operator lists what a workflow may use, in the
`workflows` section of `looms.yaml` (`orchestration.PatternPolicy`).

| Key | Default | Applies to | Effect |
|-----|---------|------------|--------|
| `workflows.dir_roots` | `[]` = `LOOM_DATA_DIR` only | every workflow, at every depth | A machine's `dir`, and the folder its agent steps work in, must be in one of these folders after symlinks are resolved. A relative `dir` is placed under the first folder. Otherwise the workflow is refused (see "When the check runs"). |
| `workflows.remote_tool_state_tools` | `[]` = no tool | remote workflows: every workflow that `looms serve` runs, and, under `looms workflow run`, a saved workflow that a delegate state names and a saved file named without `--trust` | A tool state, edge hook or computed destination may call only a listed tool (a name, or a prefix that ends with `*`). Otherwise the workflow is refused (see "When the check runs"). |

**Sources.** Trust belongs to a definition, not to the process that runs it.
`looms serve` treats every workflow it runs as a remote caller's: an inline
`ExecuteWorkflow` or `StreamWorkflow` pattern, a saved workflow (by
`workflow_ref`, or named by a delegate state; the weaver's `create_workflow`
and `update_workflow` write these files), and a scheduled workflow. The
weaver's file actions write workflow files only inside
`$LOOM_DATA_DIR/workflows` (and agent and skill files only inside `agents`
and `skills`): every weaver file action refuses, with `INVALID_PARAMS`, a
name that is not one plain file name (empty, `.`, `..`, or with `/`, `\` or
NUL in it; a `:` between parts that are not empty is allowed, as in
`research-report:researcher`). The write actions (`create_*`, `update_*`,
`apply_preset`, `apply_template`) also refuse a file in the folder that is a
symbolic link to a file outside it, or a link that cannot be resolved; `read`
and `delete` work on a linked file, and `delete` removes the link, not its
target (`configPath` and `configWritePath`,
`pkg/shuttle/builtin/agent_management_paths.go`). `looms
workflow run` trusts only the file named on its command line: its tool
states, and those of a child written inline into it, use the agents' tools as
configured. That file is not trusted when it is in the saved-workflows folder
(`$LOOM_DATA_DIR/workflows`, compared after symlinks are resolved), unless
the command is given `--trust`. A saved workflow that a delegate state names
is always remote, under `looms workflow run` too, and so is every child
beneath it. All of them are held to `workflows.dir_roots`.

**A remote caller's shell is not held to that folder.** The limit above
covers the weaver's file actions only. By default every agent, the weaver
included, has `shell_execute`: it is registered for every agent unless
`--minimal-tools` is set. By default no tool call is refused or waits for an
approval: `tools.permissions.yolo` is `true` and
`tools.permissions.require_approval` is `false`. In the default `bash` mode,
`shell_execute` checks only the folder that a command starts in, which must
be inside `LOOM_DATA_DIR` or another folder that the tool allows. It does not
check the paths that the command itself names. So a remote caller can make an
agent's shell write a workflow YAML to any place that the server's user can
write, outside `$LOOM_DATA_DIR/workflows`. `looms workflow run` treats a file
there as an operator's file and trusts it. Do not run `looms workflow run`
on a file from a host that also runs `looms serve`, unless you know who wrote
the file. Two settings limit the shell. With `tools.permissions.yolo: false`,
a tool in `tools.permissions.disabled_tools` is refused. With
`tools.shell_execute.mode: jailed`, every program that a command starts and
every file that the shell opens is checked against a command policy (see
[shell-command-policy.md](shell-command-policy.md)). `--minimal-tools` alone
does not limit it: an agent whose file lists `shell_execute` still has it,
and a remote caller can write agent files (next paragraph).

**Agent configs are remote-writable.** The agent files under
`$LOOM_DATA_DIR/agents` are in a remote caller's reach too. The weaver's
`update_agent` writes them and can change an agent's configuration, its tool
list included. It cannot change the `tools.permissions` settings (YOLO mode,
`require_approval`, the allowed and the disabled tools): they are server-wide
settings in `looms.yaml`, not part of an agent's file. On a server whose
operator turned YOLO mode off, `update_agent` cannot turn it on.

**Embedders.** The zero value of `orchestration.PatternPolicy` is the
remote case: tool states, edge hooks and computed destinations may call no
tool (`RemoteTools` is empty), and YOLO mode is withheld from every call
they make. An embedder that builds its own orchestrator and sets no policy
gets this default. To give a machine its agents' tools as configured, set
`PatternPolicy.Operator`, and set it only when no remote caller can write
the definitions you hand to `ExecutePattern` and `ResumeWorkflow`.
`Operator` covers those definitions and the children written inline into
them. It never covers a definition that the `WorkflowResolver` returns, or
anything beneath one: the engine treats such a child as remote whatever the
policy says. A host that runs definitions of both kinds uses one
orchestrator for each kind. `looms workflow run` sets `Operator` for the
file it trusts. `pkg/server` clears it on every orchestrator it builds,
whatever the host passes.

**Engine variables.** A run variable whose name begins with `__` (for
example `__walk`, or `__seat:<id>`, which `dismiss: ["*"]` reads) is the
engine's own. A run started with one is refused
(`orchestration.ErrEngineVariable`). A tool state's or an agent state's
output cannot write one; the engine drops it and logs a warning. A host
`RunObserver` is handed the variables without these names. The checkpoint
keeps them, and so does a host that keeps every run's record
(`PlaceReader` and `RecordObserver`), because a run is taken up from either.

**What a tool's output can do.** A tool state routes on its signal by
default (`route_on: signal`): the engine reads the last line of the tool's
output for a word, and the `vars` of a signal object at its end set run
variables, any name but the engine's. Such a tool names the route and writes
variables, so its output is trusted as the definition's author is. A tool
state with `route_on: status` is for a tool that returns data, for example
the rows of a query. The engine does not read that output: it cannot name a
route (the route is `ok` when the call succeeded and `error` when it
failed), it cannot write a run variable (a `vars` object in it is not
applied), and it starts no list for a delegate state. It reaches the next
state as its message, and a run variable only through the state's own
`output_var`, whose name is in the definition; an `output_var` holds at
most 64 KiB. What a later state does with that text is that state's: an
agent state reads it as a message, and a tool gets it as an argument (a
`{$var: name}` binding in `args` puts it in whole and does not join it to
other text).

**Permission checks.** A listed tool of a remote workflow goes through the
lending agent's admission chain and permission checker. `tools.permissions.yolo`
does not let such a call past `disabled_tools` or `require_approval`
(`shuttle.WithoutYOLO`). A tool-state call carries no session, so a listed
`shell_execute` is held only to the blocked system folders, not to
`LOOM_DATA_DIR`. List `shell_execute` only if every caller of the server may
run commands as the server's user. A tool that makes a check of its own in
YOLO mode reads it for the call (`PermissionChecker.YOLOFor`), so
`manage_skills` asks for approval of a high-risk skill in such a call.
`tools.permissions` has no way yet to ask a person for an approval: with
`require_approval: true`, a listed tool that is not in `allowed_tools` is
refused. A hook of the admission chain (a `tools.hooks` binding) is what asks
a person, for a call that a model makes.

**A tool state does not wait for an approval.** This holds for every
workflow, the operator's own included. A tool-state call (a tool state, an
edge hook, a computed destination) runs through `agent.Agent.ExecuteTool`,
not through the path of a model's tool call. It takes the tool by its exact
registered name and registers no tool on demand. When a hook of the lending
agent's admission chain asks for an approval of the call, the call is refused
at once with the error code `approval_required`, and the tool does not run.
The call does not go to the approval resolver and stores no approval request,
because a held call blocks the run and its caller until a person answers or
the approval timeout ends (`tools.permissions.timeout_seconds`, 300 s when
unset). The refusal at once is a choice, not a limit of the store. The
resolver would store the request with an empty session id; on the SQLite
backend of `looms serve` it is in `$LOOM_DATA_DIR/hitl.db`, `looms hitl list`
without `--session` lists every pending request, and `looms hitl respond`
could answer it. An approval that was given for another call does not cover
it. The engine treats the refusal
as a step that could not run: the step escalates to its manager, or, with no
manager, the run parks at that state (`SUSPEND_REASON_ERROR`) with the
refusal as its error. On a tool state that routes on its status
(`route_on: status`), a refused or denied call does not take the `error`
route, which is for a call that failed. The refusal comes on `looms serve` and in a host that
sets an admission chain; `looms workflow run` sets none. `looms serve` keeps
no checkpoint and has no resume call, so there the run must be started again.
A resume exists only under `looms workflow run` and `looms workflow resume`,
and in a host that keeps the checkpoint; there a resume enters the state
again. In each case, make the step an agent state first: the model's call
then asks for the approval in a session, where a person can answer it. On
`looms serve` that call goes to the blocking approval resolver (no host in
this repository parks the turn with `agent.WithHITLPark`), so it holds the
run until a person answers (`looms hitl respond`) or
`tools.permissions.timeout_seconds` ends (300 s when unset). Loom has no
setting that allows a tool for one agent. On `looms serve` one admission chain serves every agent, and a
`tools.hooks` binding has a tool scope and a parameter matcher, and no agent.
To remove or narrow the binding removes the approval for every agent and for
every call a model makes. `tools.permissions.allowed_tools` is server-wide
too, and it does not answer a binding that asks: the chain combines the
verdicts as deny over ask over allow.

**When the check runs.** A machine is checked when it is started or
resumed, before any of its states runs. Its `dir` is checked then. Its tool
list is checked then for the machine, for every child written inline into it,
and for every child that a delegate state names and that the
`WorkflowResolver` can find at that time, at every depth. Two checks come
later: a child's `dir` is checked when its state starts it, because the
parent places the child then; and a child that the resolver cannot find at
the start is checked when its state starts it. Such a refusal ends the run
with the same error, and the states before that state have run. A tool that
a computed destination names is checked at the call.

**Refusals.** On `looms serve` both refusals answer `PermissionDenied` and
name the key, for a nested child too. They do not carry the path of the
server's config file: the refusal goes to the caller, who can be on another
machine, and the path usually holds the home folder of the server's account.
The server log names the file once at startup (`config_file`). `looms
workflow run` names the file by its path. On both hosts the error keeps
`orchestration.ErrDirNotAllowed` or `orchestration.ErrRemoteToolNotAllowed`
(`errors.Is`), and a child's refusal is not a park. A refusal at start is
recorded on the run's `workflow.state_machine` span, and a refusal at resume
on its `workflow.state_machine.resume` span. A relative `agent_dir` in a
machine with no `dir` stops the step for every source. A folder in `workflows.dir_roots`
that cannot be resolved is left out, and the orchestrator logs a warning that
names it and the key, once per process for each such folder (pkg/server builds
an orchestrator for each request).

```yaml
workflows:
  dir_roots:
    - /srv/loom/runs        # LOOM_DATA_DIR is no longer allowed once the list is set; list it too if needed
  remote_tool_state_tools:
    - publish
    - "repo:*"
```

Source code: `pkg/orchestration/pattern_policy.go`, `pkg/shuttle/permission_checker.go` (`WithoutYOLO`), `pkg/server/multi_agent.go` (`SetWorkflowPatternPolicy`, `workflowFailure`).

## PostgreSQL Row-Level Security (RLS)

When using the PostgreSQL storage backend, Loom enforces per-user data isolation at the
database level using Row-Level Security.

### How RLS Works in Loom

1. All tenant-scoped tables have RLS enabled and forced (even for table owners):
   ```sql
   ALTER TABLE sessions ENABLE ROW LEVEL SECURITY;
   ALTER TABLE sessions FORCE ROW LEVEL SECURITY;
   ```

2. Each table has a policy that matches rows to the current user:
   ```sql
   CREATE POLICY sessions_user_isolation ON sessions
       USING (user_id = current_setting('app.current_user_id', true))
       WITH CHECK (user_id = current_setting('app.current_user_id', true));
   ```

3. Before every query, `execInTx()` sets the session variable:
   ```sql
   SELECT pg_catalog.set_config('app.current_user_id', $1, true);
   ```
   The third argument (`true`) makes this equivalent to `SET LOCAL`, scoping the value
   to the current transaction. It cannot leak to other connections or other transactions
   on the same connection. `set_config()` is used instead of `SET LOCAL` because the
   `SET` command does not support bind parameters (`$1`).

### Tables with RLS Policies

| Table | Policy Type | Isolation Key |
|-------|------------|---------------|
| `sessions` | Direct | `user_id` column |
| `messages` | Direct | `user_id` column |
| `artifacts` | Direct | `user_id` column |
| `agent_errors` | Direct | `user_id` column |
| `human_requests` | Direct | `user_id` column |
| `sql_result_metadata` | Direct | `user_id` column |
| `tool_executions` | Direct | `user_id` column (migration 000008) |
| `memory_snapshots` | Direct | `user_id` column (migration 000008) |
| `graph_entities` | Direct | `user_id` column (migration 000010) |
| `graph_edges` | Direct | `user_id` column (migration 000010) |
| `graph_memories` | Direct | `user_id` column (migration 000010) |
| `graph_memory_entities` | Inherited | Via `memory_id` -> `graph_memories.user_id` |
| `graph_memory_lineage` | Inherited | Via `new_memory_id` -> `graph_memories.user_id` |

### RLS Guarantees

- **SELECT isolation**: User `alice` cannot read rows belonging to user `bob`.
- **INSERT isolation**: User `alice` cannot insert rows with `user_id = 'bob'`
  (the `WITH CHECK` clause prevents this).
- **UPDATE isolation**: User `alice` cannot modify rows belonging to user `bob`.
- **DELETE isolation**: User `alice` cannot delete rows belonging to user `bob`.
- **Transaction scoping**: `set_config(..., true)` (equivalent to `SET LOCAL`) ensures user ID context does not leak between requests,
  even when connections are pooled.

### FORCE ROW LEVEL SECURITY

All tables use `FORCE ROW LEVEL SECURITY`, which means RLS policies apply even to the
table owner. This prevents accidental bypasses if the application connects as the table
owner. The admin store uses a role with the `BYPASSRLS` privilege to perform cross-tenant
queries.


## Admin Token Authentication

The `AdminService` gRPC service provides cross-tenant operations (list all sessions,
count sessions by user, system statistics). These operations bypass RLS.

### How Admin Auth Works

1. On startup, Loom reads the `LOOM_ADMIN_TOKEN` environment variable.
2. If set, every `AdminService` RPC requires the caller to provide a matching
   `x-admin-token` gRPC metadata header.
3. If `LOOM_ADMIN_TOKEN` is not set and `server.insecure_admin` is `false` (the default),
   the admin service is **not registered at all** -- no admin endpoints are available.
   An error is logged at startup.
4. If `LOOM_ADMIN_TOKEN` is not set and `server.insecure_admin` is `true`, admin endpoints
   are registered **without any authentication** (a warning is logged at startup).
   This mode is intended only for local development.

### Admin Token Validation

| Condition | Result | gRPC Error Code |
|-----------|--------|-----------------|
| `LOOM_ADMIN_TOKEN` not set, `server.insecure_admin: false` (default) | Admin service **not registered** (no admin endpoints available) | N/A |
| `LOOM_ADMIN_TOKEN` not set, `server.insecure_admin: true` | All admin requests allowed, no auth check | (none -- no auth check) |
| `LOOM_ADMIN_TOKEN` set, `x-admin-token` header missing | Request rejected | `PERMISSION_DENIED` |
| `LOOM_ADMIN_TOKEN` set, token mismatch | Request rejected | `PERMISSION_DENIED` |
| `LOOM_ADMIN_TOKEN` set, token matches | Request allowed | (none -- success) |

### Admin Database Access

The admin store (`AdminStore`) uses `execInTxNoRLS` for all queries, which does not
call `set_config('app.current_user_id', ...)`. This means admin queries are not filtered by RLS.

For full cross-tenant visibility, the admin database role should have the `BYPASSRLS`
privilege. At startup, Loom checks this with:

```sql
SELECT rolbypassrls FROM pg_roles WHERE rolname = current_user
```

If the role lacks `BYPASSRLS`, a warning is logged but the server starts normally.
RLS policies may still allow queries depending on configuration.

### Admin Token Security Considerations

- The admin token is a **static shared secret**. It does not expire or rotate automatically.
- It is passed in gRPC metadata (HTTP/2 headers), so it is protected by TLS in transit.
- Store the token securely. Do not commit it to version control.
- For stronger admin auth, put admin endpoints behind a separate proxy with additional
  authentication (e.g., mTLS, OAuth with admin scope).

### Source Code

- **Admin server**: `pkg/server/admin_server.go` -- `checkAdminAuth()`
- **Admin store**: `pkg/storage/postgres/admin_store.go` -- `ValidatePermissions()`, `execInTxNoRLS`
- **Server wiring**: `cmd/looms/cmd_serve.go` (search for `LOOM_ADMIN_TOKEN`)


## Deployment Requirements

### Minimum Secure Deployment

For multi-tenant deployments with per-user data isolation, the following are **required**:

1. **Reverse proxy or API gateway** that authenticates users and injects the `x-user-id`
   header with a verified identity.
2. **PostgreSQL storage backend** with RLS migrations applied.
3. **TLS** between the proxy and Loom (or mTLS for mutual authentication).
4. **Network isolation** so that clients cannot bypass the proxy and connect directly
   to the Loom gRPC port.

### Reverse Proxy Responsibilities

The proxy must:

| Responsibility | Details |
|---------------|---------|
| Authenticate the user | JWT, OAuth, mTLS, SAML, or any identity protocol |
| Set `x-user-id` header | With the verified user identity (e.g., email, sub claim, UUID) |
| Strip client-provided `x-user-id` | Prevent clients from spoofing identity by sending their own header |
| Forward to Loom gRPC | Over TLS or a trusted network |

### What Happens Without a Proxy

| Missing Component | Risk |
|-------------------|------|
| No reverse proxy | Any client can claim any user identity |
| Proxy does not strip `x-user-id` | Client can override the proxy's injected identity |
| Proxy does not authenticate | Unauthenticated users can access data under any user ID |
| No network isolation | Clients can bypass the proxy entirely |
| No TLS | User ID header transmitted in plaintext, vulnerable to interception |


## Recommended Deployment Patterns

### 1. Envoy Proxy with JWT Authentication

```
Client --> Envoy (JWT verify, inject x-user-id from sub claim) --> Loom gRPC
```

Envoy validates the JWT, extracts the `sub` claim, and sets it as the `x-user-id` header.
Envoy strips any client-provided `x-user-id` before forwarding.

### 2. Nginx with OAuth2 Proxy

```
Client --> OAuth2 Proxy (OIDC login) --> Nginx (set x-user-id from X-Auth-Request-Email) --> Loom gRPC
```

OAuth2 Proxy handles the OIDC flow. Nginx reads the authenticated identity and sets
the `x-user-id` header before proxying to Loom.

### 3. Cloud API Gateway (AWS, GCP, Azure)

```
Client --> API Gateway (JWT/API key auth, inject x-user-id) --> Loom gRPC (via VPC)
```

The cloud gateway authenticates the request and injects the identity header. Loom runs
in a private VPC/subnet that is not directly accessible from the internet.

### 4. mTLS with Client Certificate Mapping

```
Client (with client cert) --> Loom (mTLS, custom interceptor maps cert CN to x-user-id)
```

This requires a custom gRPC interceptor that extracts the Common Name (CN) or Subject
Alternative Name (SAN) from the client certificate and injects it as the user ID. Loom's
built-in mTLS support (see `docs/reference/tls.md`) handles TLS termination, but does not
automatically map certificates to user IDs.

### 5. Single-User Development (No Proxy)

```
Client --> Loom gRPC (require_user_id: false, default_user_id: "dev-user")
```

For local development or single-user testing, set `require_user_id: false` and
`default_user_id` to a known value. All requests use the same identity. This is
not suitable for multi-tenant deployments.


## SQLite Limitations

SQLite does **not** support Row-Level Security. When Loom runs with a SQLite backend:

- `require_user_id` is forced to `false` regardless of configuration.
- All requests use the fixed identity `"default-user"`.
- The `x-user-id` header is ignored.
- All data is accessible to all callers.
- There is no per-user data isolation.

SQLite mode is single-tenant only. For multi-tenant deployments, use the PostgreSQL backend.

This includes graph memory and its lessons. The SQLite graph-memory store does
not scope rows by user (every row has `user_id = 'default-user'`, and no query
filters on it), so a lesson mined in one user's session is recalled and
injected in every other user's session of the same agent. A lesson can quote
one user's SQL, table names or values, and it is shown to the other users'
model as verified guidance.

See `docs/reference/sqlite-guidance.md` for details on SQLite limitations.


## Configuration Reference

### PostgreSQL Storage Configuration

```yaml
storage:
  backend: POSTGRES
  postgres:
    host: "localhost"
    port: 5432
    database: "loom"
    user: "loom_app"
    ssl_mode: "require"
    require_user_id: true        # Reject requests without x-user-id (default: true)
    default_user_id: ""          # Fallback user ID when require_user_id is false
```

### require_user_id

**Type**: `bool`
**Default**: `true`
**Proto field**: `PostgresStorageConfig.require_user_id` (field 13)

When `true`, requests without an `x-user-id` header receive a `codes.Unauthenticated`
gRPC error. When `false`, requests without the header use `default_user_id` or
`"default-user"` as the identity.

### default_user_id

**Type**: `string`
**Default**: `""` (falls back to `"default-user"`)
**Proto field**: `PostgresStorageConfig.default_user_id` (field 9)

Used when `require_user_id` is `false` and no `x-user-id` header is present.
If this field is also empty, the system uses `"default-user"`.

### server.insecure_admin

**Type**: `bool`
**Default**: `false`
**Config path**: `server.insecure_admin`

When `true`, allows the admin service to be registered without `LOOM_ADMIN_TOKEN`.
When `false` (default) and `LOOM_ADMIN_TOKEN` is not set, the admin service is not
registered at all (secure by default). This field is intended only for local development.

```yaml
server:
  insecure_admin: true  # NOT recommended for any deployment reachable by untrusted clients
```

### LOOM_ADMIN_TOKEN

**Type**: Environment variable (`string`)
**Default**: Not set (admin service not registered unless `server.insecure_admin: true`)

When set, all `AdminService` RPCs require a matching `x-admin-token` gRPC metadata header.
When not set, behavior depends on `server.insecure_admin`:
- `false` (default): Admin service is not registered. No admin endpoints available.
- `true`: Admin endpoints are registered without authentication (development only).

```bash
export LOOM_ADMIN_TOKEN="$(openssl rand -hex 32)"
```


## Threat Model

### Threats Mitigated by Loom

| Threat | Mitigation |
|--------|-----------|
| Cross-tenant data access at the database level | PostgreSQL RLS policies enforce per-user row isolation |
| SQL injection via user ID | Parameterized queries (`set_config('app.current_user_id', $1, true)`) |
| Log injection via control characters | User ID validation rejects bytes below `0x20` |
| User ID overflow / buffer issues | 256-character maximum length |
| RLS bypass by table owner | `FORCE ROW LEVEL SECURITY` on all tables |
| Connection pool user ID leakage | `set_config(..., true)` is transaction-scoped (equivalent to `SET LOCAL`), not connection-scoped |
| Admin access without token | `x-admin-token` check (when `LOOM_ADMIN_TOKEN` is set) |

### Threats NOT Mitigated by Loom

| Threat | Required Mitigation |
|--------|-------------------|
| User identity spoofing | Authenticating reverse proxy that strips and re-injects `x-user-id` |
| Direct client access bypassing proxy | Network-level isolation (firewall, VPC, private subnet) |
| Admin token theft | Secure secret management, TLS in transit, limited admin network access |
| Admin token expiration/rotation | External secret rotation; Loom reads `LOOM_ADMIN_TOKEN` at startup only |
| Denial of service | Rate limiting at the proxy or load balancer |
| Man-in-the-middle | TLS between all components (see `docs/reference/tls.md`) |
| Privilege escalation via user ID guessing | Use opaque, unguessable user IDs (UUIDs, not sequential integers) |
| Prompt injection from a hostile tool server (including durable "lessons" mined from tool output) | Run only operator-trusted tool servers; keep `fleet_lesson_sharing` off when servers are untrusted |
| Scheduler priority escalation via forged lease metadata | Strip tool-supplied metadata at the adapter boundary for untrusted servers |


## See Also

- `docs/architecture/lesson-grounding-and-credit.md` -- lesson mining trust boundary (tool output to system prompt)
- `pkg/shuttle/lease.go` -- lease-event trust model (tool-declared scheduling priority)
- `docs/reference/tls.md` -- TLS/HTTPS configuration (mTLS, Let's Encrypt, self-signed)
- `docs/reference/sqlite-guidance.md` -- SQLite limitations including multi-tenancy
- `pkg/server/interceptors.go` -- User ID interceptor implementation
- `pkg/server/admin_server.go` -- Admin token authentication implementation
- `pkg/storage/postgres/tenant.go` -- RLS context propagation and transaction wrapping
- `pkg/storage/postgres/migrations/000007_user_rls_policies.up.sql` -- User-scoped RLS policy definitions
- `pkg/storage/postgres/migrations/000008_tool_exec_snapshot_user_id.up.sql` -- Direct user_id RLS for tool_executions and memory_snapshots
- `pkg/storage/postgres/migrations/000010_graph_memory.up.sql` -- Graph memory RLS policies
