
# Agent Configuration Reference

Technical specification for Loom agent configuration. Covers both the **server-level** agent
definitions (in `looms.yaml`) and the **standalone agent YAML** files loaded by the server.

**Version**: v1.3.0
**API Version**: loom/v1
**Configuration Kind**: `Agent`

---

## Table of Contents

- [Quick Reference](#quick-reference)
- [Two Configuration Layers](#two-configuration-layers)
- [Standalone Agent YAML Schema](#standalone-agent-yaml-schema)
  - [K8s-Style Format](#k8s-style-format)
  - [Legacy Format](#legacy-format)
- [Configuration Fields](#configuration-fields)
  - [Metadata](#metadata)
  - [LLM Configuration](#llm-configuration)
  - [Role-Specific LLM Overrides](#role-specific-llm-overrides)
  - [Provider Pool](#provider-pool)
  - [Decision Layer](#decision-layer)
  - [System Prompt and ROM](#system-prompt-and-rom)
  - [Tools Configuration](#tools-configuration)
  - [Memory Configuration](#memory-configuration)
  - [Graph Memory Configuration](#graph-memory-configuration)
  - [Memory Compression Configuration](#memory-compression-configuration)
  - [Behavior Configuration](#behavior-configuration)
  - [Pattern Configuration](#pattern-configuration)
  - [Skills Configuration](#skills-configuration)
  - [Ephemeral Agents](#ephemeral-agents)
  - [Backend (Inline or Path)](#backend-inline-or-path)
- [Server-Level Agent Configuration](#server-level-agent-configuration)
- [Execution Log](#execution-log)
- [LLM Providers](#llm-providers)
- [Backend Types](#backend-types)
- [Environment Variable Expansion](#environment-variable-expansion)
- [Validation Rules](#validation-rules)
- [Examples](#examples)
- [See Also](#see-also)

---

## Quick Reference

| Field (spec) | Type | Default | Description |
|---|---|---|---|
| `metadata.name` | `string` | **required** | Agent identifier |
| `metadata.description` | `string` | optional | Human-readable description |
| `spec.llm` | `LLMConfigYAML` | inherits server | LLM provider and model |
| `spec.system_prompt` | `string` | optional | System prompt text |
| `spec.rom` | `string` | `""` | Read-only memory ID (`TD`, `teradata`, `weaver`, `auto`, `none`, `""`) |
| `spec.tools` | `[]string` or `ToolsConfigYAML` | optional | Tool list |
| `spec.memory` | `MemoryConfigYAML` | `type: memory` | Session storage |
| `spec.config` | `BehaviorConfigYAML` | defaults below | Behavior limits |
| `spec.backend_path` | `string` | optional | Path to backend YAML |
| `spec.backend` | inline object | optional | Inline backend config |
| `spec.judge_llm` | `LLMConfigYAML` | inherits main | Judge LLM override |
| `spec.orchestrator_llm` | `LLMConfigYAML` | inherits main | Orchestrator LLM override |
| `spec.classifier_llm` | `LLMConfigYAML` | inherits main | Classifier LLM override |
| `spec.compressor_llm` | `LLMConfigYAML` | inherits main | Compressor LLM override |
| `spec.active_provider` | `string` | optional | Named provider from global pool |
| `spec.allowed_providers` | `[]string` | optional | Restrict to subset of pool |
| `spec.decision` | `DecisionConfigYAML` | off | Typed decision layer: shadow by default, live per site with a band |

---

## Two Configuration Layers

Loom has two distinct configuration surfaces:

1. **Server config (`looms.yaml`)** -- configures the `looms` server process: gRPC port, default
   LLM provider, storage backend, MCP servers, observability, and optionally a map of inline
   agent definitions under the `agents.agents:` key. See [Server-Level Agent Configuration](#server-level-agent-configuration).

2. **Standalone agent YAML** -- a per-agent file loaded by the server at startup (or hot-reloaded).
   Uses `apiVersion: loom/v1 / kind: Agent` (k8s-style) or the legacy `agent:` root key.
   The remainder of this document focuses on this format.

If an agent YAML omits `spec.llm`, the agent inherits the server's default LLM provider.

---

## Standalone Agent YAML Schema

### K8s-Style Format

The recommended format. Detected by the presence of the `apiVersion` field.

```yaml
apiVersion: loom/v1       # Required
kind: Agent               # Required

metadata:
  name: my-agent          # Required
  version: "1.0.0"        # Optional
  description: "..."      # Optional
  role: executor           # Optional (for workflow agents)
  workflow: my-workflow    # Optional (for workflow agents)
  labels:                  # Optional (arbitrary key-value pairs)
    team: platform

spec:
  llm:                     # Optional (inherits from server)
    provider: anthropic
    model: claude-sonnet-4-5-20250929
    temperature: 0.7
    max_tokens: 4096

  system_prompt: |
    Direct, task-oriented instructions for the agent.

  rom: "auto"              # Optional

  tools:                   # Flat array of tool names, or structured ToolsConfigYAML
    - shell_execute
    - web_search
    - tool_search

  memory:
    type: sqlite
    max_history: 1000

  config:                  # Behavior settings
    max_turns: 25
    max_tool_executions: 50
    timeout_seconds: 300
```

### Legacy Format

Detected when `apiVersion` is absent and an `agent:` root key is present.

```yaml
agent:
  name: my-agent          # Required
  description: "..."      # Optional
  backend_path: ./backends/my-backend.yaml  # Optional
  llm:
    provider: anthropic
    model: claude-sonnet-4-5-20250929
  system_prompt: |
    Direct, task-oriented instructions.
  tools:
    builtin:
      - shell_execute
    mcp:
      - server: vantage
        tools: [execute_query]
  memory:
    type: memory
    max_history: 50
  behavior:
    max_turns: 25
    max_tool_executions: 50
    timeout_seconds: 300
```

Both formats are converted to the same `loomv1.AgentConfig` proto at load time.

---

## Configuration Fields

### Metadata

**k8s-style**: fields live under `metadata:`.
**Legacy**: fields live directly under `agent:`.

#### metadata.name

**Type**: `string`
**Required**: Yes

Agent identifier. Used to address the agent in gRPC calls and in multi-agent workflows.

#### metadata.version

**Type**: `string`
**Required**: No

Semantic version string. Stored in agent metadata map.

#### metadata.description

**Type**: `string`
**Required**: No

Human-readable description of the agent.

#### metadata.labels

**Type**: `map[string]interface{}`
**Required**: No

Arbitrary key-value pairs. Merged into the proto `metadata` map as strings (complex values are JSON-encoded).

---

### LLM Configuration

Under `spec.llm` (k8s-style) or `agent.llm` (legacy).

All fields are optional. If `spec.llm` is omitted entirely, the agent inherits the server's default LLM provider. If partially specified, **both** `provider` and `model` are required.

| Field | Type | Default | Description |
|---|---|---|---|
| `provider` | `string` | (server default) | Provider name. See [LLM Providers](#llm-providers). |
| `model` | `string` | (server default) | Model identifier |
| `temperature` | `float64` | `0.7` | Sampling temperature (0.0 - 1.0) |
| `max_tokens` | `int` | `4096` | Maximum response tokens. Sent by the agent's client when the agent names a `provider`; an agent on the server's client sends the server's `llm.max_tokens`. An agent registered through the API with none set also sends the server's. It is the reply reservation a step in flight is fitted against. An agent on a provider pool entry, or after a runtime model switch, is fitted against the `max_tokens` that client sends |
| `stop_sequences` | `[]string` | `[]` | Stop generation sequences |
| `top_p` | `float64` | `0.0` | Nucleus sampling (0.0 - 1.0) |
| `top_k` | `int` | `0` | Top-k sampling |
| `max_context_tokens` | `int` | 200000; on `vercel-ai-gateway`, `max_model_context_tokens` when set, else the gateway catalog's window for the model when it is below 200000 | The window loom budgets against: the fold keeps the settled conversation under the profile's threshold of it. May sit below the model's window to bound cost |
| `reserved_output_tokens` | `int` | 10% of context, or `max_tokens` when larger; with `max_tokens` unset, the catalog's max output for the model when larger | Tokens reserved for model output |
| `max_model_context_tokens` | `int` | the model's listed window | The window the model is served with, when below its listed one (vLLM `--max-model-len`, TGI `--max-total-tokens`, Ollama `num_ctx`). A step in flight is fitted to it before the send. It describes this `provider` and `model` only: after a runtime model switch to another model it does not apply |

**Runtime model switch.** `SwitchModel` (and a provider pool switch) changes the
agent's client. Memory follows the new model in the same call:

- for a model of any provider except `vercel-ai-gateway`, the window is
  `max_context_tokens` (or the memory default, 200,000) capped at the new
  model's listed window. The reply reservation is 10% of that window, or the
  `max_tokens` the new client sends when that is larger, or the model's
  catalog output limit when the client does not report one;
- for a `vercel-ai-gateway` model, the window is `max_context_tokens` when
  set, capped at the window that the catalog of the new client's own endpoint
  lists for the model; else that listed window, when it is below 200,000;
  else the default. The reply reservation is that of a new agent on that
  model with that window (the defaults in the table above). A new agent
  differs in one point: at construction a `max_context_tokens` above the
  model's listing is used as is. A window that was derived for the first model
  when the agent was built is not a setting, and it is not carried to the
  next model. `max_model_context_tokens` is not applied;
- `reserved_output_tokens` is not applied to another model;
- the compressor the agent built on its own model is rebuilt on the new client.
  A dedicated `compressor_llm` stays as it is, and so does a compressor an
  embedder set on the memory;
- a switch back to the configured `provider` and `model` restores the
  configured limits and `max_model_context_tokens`. For a `vercel-ai-gateway`
  agent with no `max_context_tokens`, it restores the window and reservation
  derived when the agent was built.

On the other providers a switched agent and a new agent can differ. A new
agent with no `max_context_tokens` budgets against 200,000 on every model. An
agent switched to a model listed below 200,000 budgets against the listing.

The configured model is recognised by its `provider` and `model` names. Two
endpoints with the same names (for example two vLLM servers with different
`--max-model-len` values) are the same model to the agent: after a switch from
one to the other, `max_model_context_tokens` and the configured limits still
apply.

For an embedder: the limits are the ones set on the agent's `Memory` with
`Memory.SetContextLimits`. `NewAgent` applies `max_context_tokens` and
`reserved_output_tokens` from the agent `Config` through that call, and an
embedder can also set them on the `Memory` alone and leave the `Config` at
zero. A switch never erases them. A switch to the configured model restores
that pair, also when the switch is to the same model. For another model, the
window is that window capped at the model's listed window (for a
`vercel-ai-gateway` model, the window its own endpoint lists), and the
reservation follows the rule above.

The pair is always the setting for the configured model. `SetContextLimits`
called while the agent is on another model stores the pair, and new sessions
get what the switch derives from it (the capped window and that model's
reservation), not the pair as it is. The next switch derives from the pair
again. The same holds on a `vercel-ai-gateway` agent whose window was derived
when it was built: the `Memory` keeps the pair that was set, and new sessions
get what the gateway rule derives from it. A `Memory` given to a new agent (`WithMemory`) after its earlier agent
switched models starts on the pair: `NewAgent` drops the earlier switch. It
does so before it reads the gateway catalog window, so a new
`vercel-ai-gateway` agent with no window set takes the window of its own model.

Cached sessions and new sessions take the new values. Each session changes in
one step, so a fold sees the old values or the new ones, never a mix. A turn in
flight uses the new client from its next LLM call. A switch of the
`compressor` role rebuilds the compressor on the new compressor model.

---

### Role-Specific LLM Overrides

Each role can use a different provider/model optimized for its task.
Fallback chain: role-specific LLM -> agent default LLM -> server default LLM.

| Field | Purpose | Example use case |
|---|---|---|
| `spec.judge_llm` | Evaluation / judging | Gemini for unbiased evaluation |
| `spec.orchestrator_llm` | Fork-join merge / synthesis | Fast model for combining results |
| `spec.classifier_llm` | Intent classification | Small local model (Ollama) for pattern selection |
| `spec.compressor_llm` | Memory compression / reranking | Cost-effective model (Haiku) for compression |

Each accepts the same `LLMConfigYAML` schema as the main `llm` field.

**Compressor served window.** `compressor_llm.max_model_context_tokens` is the
window the compressor model is served with when its server caps it below the
listing (vLLM `--max-model-len`). A fold sends the compressor no more than this
window less the compressor's `max_tokens`; a larger region is folded in chunks.
Unset, the compressor model's listed window applies. The YAML loader, the agent
registry and `looms serve` (start and hot reload) read it. It applies to the
configured compressor model only: after a runtime switch of the `compressor`
role to another model, that model's listing applies, and a switch back applies
the setting again.

```yaml
spec:
  compressor_llm:
    provider: openai
    model: qwen2.5-7b-instruct
    max_tokens: 1024
    max_model_context_tokens: 32768   # vLLM --max-model-len
```

```yaml
spec:
  llm:
    provider: anthropic
    model: claude-sonnet-4-5-20250929
  judge_llm:
    provider: gemini
    model: gemini-2.5-flash
  classifier_llm:
    provider: ollama
    model: llama3.1:8b
```

---

### Provider Pool

Agents can reference named providers from the server's global provider pool instead of (or in addition to) specifying their own LLM config.

| Field | Type | Description |
|---|---|---|
| `spec.active_provider` | `string` | Name of a provider entry from the global pool |
| `spec.allowed_providers` | `[]string` | Restrict this agent to a subset of pool entries (empty = all) |

```yaml
spec:
  active_provider: claude-opus
  allowed_providers:
    - claude-opus
    - llama-local
```

---

### Decision Layer

Under `spec.decision` (k8s-style) or `agent.decision` (legacy). Off when the block is absent or `provider` is empty or `off`. With a provider set, the agent runs the decider in the background at every site it reaches (`recall.rerank`, `tool_search.rerank`, `tool.failure_kind`, `memory.extract`, `skill.route`, and the workflow sites `workflow.branch`, `stage.validation`, `swarm.tie_break` and `debate.consensus` when it is a condition, stage, judge or moderator agent) and stores shadow rows beside what Loom decided. A site acts on a decider answer only where a band without `shadow: true` is configured for it (see Band fields). See [`decision-layer.md`](../architecture/decision-layer.md), including what each site sends to the decider.

Source: `DecisionConfigYAML` in `pkg/agent/config_loader.go`; rules in `decision.ValidateConfig` (`pkg/decision/config.go`), which runs on every path that accepts a decision config. A configuration the agent cannot use (no LLM for `llm`, no credential for `jev`) disables the layer with a logged warning; it does not fail agent construction.

| Field | Type | Default | Description |
|---|---|---|---|
| `provider` | `string` | `off` | `off`, `llm` (adapter over one of the agent's LLMs), `jev` (TypeSafe System One API) or `mock`. Case-insensitive in YAML |
| `llm_role` | `string` | main LLM | With `llm`: `classifier`, `compressor`, `judge` or `orchestrator`; an unset or unconfigured role uses the main LLM |
| `model` | `string` | `jev-1.13.0` (jev direct), `typesafe-ai/jev` (gateway) | jev model id (the `llm` provider uses its role LLM's own model and ignores this). Floating aliases (`jev-latest`, `jev-preview`, `latest`, `typesafe-ai/jev`) are rejected unless `allow_alias: true` |
| `allow_alias` | `bool` | `false` | Accept a floating alias. Required for the Vercel AI Gateway, whose only id is `typesafe-ai/jev` |
| `timeout_ms` | `int` | `0` (5 s for jev, 20 s for llm) | Per-request timeout; must be `>= 0` |
| `max_per_session` | `int` | `0` (no cap) | Decider calls per session before the router falls back; must be `>= 0` |
| `max_cost_usd_per_session` | `float` | `0` (no cap) | Decider spend per session in USD; must be `>= 0` |
| `requests_per_minute` | `int` | `0` (jev default 1,000) | jev only. Process-wide: agents with the same decider settings share one client and one limit. Set from the tier in use (gateway free tier: 30) |
| `max_questions_per_request` | `int` | `0` (decider default; Jev 16) | Most questions one request carries before the router splits it into concurrent chunks; must be `>= 0`. Changes how many round trips carry the answers, never the answers |
| `expose_tool` | `bool` | `false` | Register the `decide` builtin so the agent can put one typed question (`yes_no`, `choice`, `scale`) to its decider mid-turn. Calls are recorded at site `tool.decide`; nothing acts on the answer automatically. `WithoutBuiltinTool("decide")` suppresses it |
| `bands` | list | none (every site shadow) | Per-site bands, below |
| `base_url` | `string` | — | **Rejected.** The decider endpoint is server-level only (`decision.base_url` in `looms.yaml` / `LOOM_DECISION_BASE_URL`, or `TYPESAFE_BASE_URL`; see `ENV_VARS.md`) |

Credentials are never read from YAML: `jev` uses `TYPESAFE_API_KEY`, else `AI_GATEWAY_API_KEY`, else `JEV_API_KEY`.

**Band fields** (`bands[]`):

| Field | Type | Default | Description |
|---|---|---|---|
| `site` | `string` | **required** | Call site, e.g. `recall.rerank`, `tool_search.rerank`, `memory.extract`, `stage.validation`. Unique within the list |
| `act_min` | `float` | `0` | How decisive an answer must be (its distance from 0.5, for a yes/no) before the site may act on it; in `[0, 1]`. `0` acts on every answer however uncertain |
| `true_min` | `float` | `0` (site default 0.5) | Probability at or above which a yes/no answer counts as true: the keep threshold at a rerank, "valid" at `stage.validation`, "consensus reached" at `debate.consensus`; in `[0, 1]`. Not the same as `act_min` |
| `aggregate` | `string` | `min` | `min` (the least confident answer must clear `act_min`) or `per_question` (`per-question` and `each` also accepted: each answer is judged on its own). Fan-out reranks need `per_question`, or one uncertain candidate disables the whole answer |
| `mode` | `string` | site default | `replace` or `tighten_only` (`tighten-only` and `tighten` also accepted). Read only by `stage.validation` and `debate.consensus`, whose default (mode unset) is tighten-only: the decider can only fail an output or keep a debate going, never pass an output or declare consensus on its own (`Band.ModeOr`). `mode: replace` lets it act on either verdict |
| `shadow` | `bool` | `false` | Record only, never act |

A site with no band is shadow. A band without `shadow: true` is **live** at the sites that act (`recall.rerank`, `tool_search.rerank`, `memory.extract`, `skill.route`, `workflow.branch`, `stage.validation`, `swarm.tie_break`, `debate.consensus`): an answer that clears `act_min` decides there instead of the existing mechanism, which remains the fallback. When the agent builds its decider it logs one `decision config` warning per non-shadow band naming the site and saying it is LIVE; at a site that only records (`tool.failure_kind`, `tool.decide`) the warning says nothing acts there. No shipped agent YAML has a `decision:` block. Read a site's shadow report (`loom decision report --site <site>`) before removing `shadow: true`.

```yaml
spec:
  decision:
    provider: jev
    model: typesafe-ai/jev       # through the Vercel AI Gateway (AI_GATEWAY_API_KEY)
    allow_alias: true
    timeout_ms: 2000
    max_per_session: 200
    requests_per_minute: 28      # gateway free tier allows 30
    bands:
      - site: recall.rerank
        act_min: 0.9
        aggregate: per_question  # fan-out: judge each candidate on its own
        shadow: true             # remove only after reading the site's shadow report
```

---

### System Prompt and ROM

#### spec.system_prompt

**Type**: `string`
**Required**: No (but recommended)

Direct system prompt text. Defines the agent's behavior and instructions.

Per project convention: **no role prompting**. Use direct, task-oriented instructions.

```yaml
spec:
  system_prompt: |
    Analyze SQL queries for performance issues.
    Use EXPLAIN output to identify bottlenecks.
    Suggest index and partitioning improvements.
```

#### spec.rom

**Type**: `string`
**Default**: `""` (no ROM)

Read-Only Memory identifier. Embeds domain-specific documentation into the system prompt.

| Value | Behavior |
|---|---|
| `"TD"` or `"teradata"` | Load embedded Teradata SQL guidance (~6KB domain + ~1KB base = ~7KB total) |
| `"weaver"` | Load embedded Weaver ROM |
| `"auto"` | Auto-detect from `backend_path` (looks for "teradata" or "vantage") |
| `"none"` | Explicit opt-out (no ROM at all, not even base ROM) |
| `""` | Base ROM only (operational guidance for all agents); auto-detects domain if `backend_path` is set |

---

### Tools Configuration

Under `spec.tools` (k8s-style) or `agent.tools` (legacy).

**K8s-style** supports two sub-formats:

**Flat array** (preferred for simplicity):
```yaml
spec:
  tools:
    - shell_execute
    - web_search
    - tool_search
    - http_request
```

**Structured format** (for MCP and custom tools):
```yaml
spec:
  tools:
    builtin:
      - shell_execute
      - web_search
    mcp:
      - server: vantage
        tools:
          - execute_query
          - list_tables
    custom:
      - name: my_tool
        implementation: /path/to/plugin.so
```

**Tool categories**:

| Category | Behavior |
|---|---|
| **Configurable** (list in `spec.tools`) | `http_request`, `web_search`, `file_read`, `file_write`, `analyze_image`, `parse_document`, `grpc_call`, `shell_execute`, `contact_human`, `agent_management`, `tool_search`, `run_lua` (also needs the server's `tools.lua.enabled` and an admission chain or permission checker), `manage_lua_scripts` (also needs `run_lua` and `tools.lua.scripts.save_enabled`); see [lua-script-api.md](lua-script-api.md). A custom tool with `implementation: lua://<name>` registers the published saved script `<name>` as `lua_<name>`. |
| **Registered at construction** (not listed in `spec.tools`; present from the first turn when their subsystem is wired) | `load_pattern` (always), `manage_skills` (skill orchestrator wired), `graph_memory` (graph memory store configured and enabled), `task_board` (task manager wired and `task_board.enabled`) |
| **Progressively disclosed** (registered dynamically after triggering conditions) | `get_error_details` (after first error), `conversation_memory` (after first L2 swap), `session_memory` (after 3+ sessions), `query_tool_result` (after first large result or first tool result returned by reference) |
| **Workflow-injected** (auto-added for workflow agents) | `send_message`, `publish`, `shared_memory_read`, `shared_memory_write`, `top_n_query`, `group_by_query` |

`tools.minimal` suppresses `graph_memory` and `task_board`; `tools.none` additionally suppresses `conversation_memory`, `session_memory`, `get_error_details`, `query_tool_result`, and the workflow-injected tools. `manage_skills` and `load_pattern` are not suppressed by either policy. `manage_ephemeral_agents` is not suppressed by `tools.none`; see the manage_ephemeral_agents section for opt-in/opt-out details. A builtin the agent lists by name in `tools.builtin` stays surfaced under either policy: for example `tools.builtin: [task_board, recall]` keeps both tools for that agent while `tools.none` hides them from agents that don't list them. When `task_board` is hidden, the task board's prompt section and the in-context task summary are left out too, so the model is never told to use a tool it isn't offered.

#### manage_skills

**Registered when**: `spec.config.skills.enabled` is true and a skill library is wired.
**Available since**: v1.3.0

The model's only route to a skill body. Skills are never injected into the prompt: the system prompt carries a static `name — description` menu of the agent's bound skills, rendered once at session creation, and the body of a skill arrives only when the model loads it.

**Input**:

| Field | Type | Required | Description |
|---|---|---|---|
| `action` | `enum` (`list`, `load`) | Yes | Operation to perform |
| `name` | `string` | For `load` | Skill name |

**Behavior**:

- `list` returns the whole library as JSON: `session_id`, `active_count`, and one entry per skill with its catalog summary plus an `active` flag for this session.
- `load` activates the skill for this session, registers the skill's `required_tools` for this session, returns `Skill loaded: <name>` as the tool result, and delivers the verbatim skill body as a separate user-role message. Pattern references declared by the skill are appended to that message as `load_pattern` references.
- There is no `unload` action. A load appends to the session's active set; it never displaces an already-active skill, and no skill-count cap bounds the set. Loading a skill that is already active replaces its entry in place.
- Activation is per session and lasts until the session ends.

**Errors**:

| Code | Condition |
|---|---|
| `invalid_input` | `action` is neither `load` nor `list`, or `load` was called without `name` |
| `not_found` | No skill by that name in the library |
| `approval_required` | Skill's `risk_level` is `HIGH` or `RESTRICTED`, a permission checker is wired, and YOLO mode is off. The skill is not activated. A nil permission checker or `tools.permissions.yolo=true` disables the gate. |

#### load_pattern

**Registered when**: always — every agent gets a pattern library object, whose content comes from `patterns_dir`. With no pattern directory configured, every reference resolves to `PATTERN_NOT_FOUND`.
**Available since**: v1.3.0

Pulls one pattern's content into the conversation. Patterns are never injected; the reference comes from the pattern list surfaced by a `manage_skills` load.

**Input**:

| Field | Type | Required | Description |
|---|---|---|---|
| `reference` | `string` | Yes | Pattern reference, as surfaced by `manage_skills(load)` |

**Behavior**: returns the pattern's LLM rendering as ordinary string tool-result data. It lands in L1 like any other tool result and is subject to the same size threshold and compaction rules. It never populates the system-prompt pattern slot.

**Errors**:

| Code | Condition |
|---|---|
| `INVALID_PARAMETER` | `reference` empty |
| `PATTERN_LIBRARY_UNAVAILABLE` | No pattern library configured |
| `PATTERN_NOT_FOUND` | Unknown reference. No pattern content enters the conversation. |

---

### Memory Configuration

Under `spec.memory` (k8s-style) or `agent.memory` (legacy).

| Field | Type | Default | Description |
|---|---|---|---|
| `type` | `string` | `"memory"` | `memory` (ephemeral), `sqlite`, or `postgres` |
| `path` | `string` | `""` | SQLite database file path |
| `dsn` | `string` | `""` | PostgreSQL connection string |
| `max_history` | `int` | `50` | Max conversation messages to retain |
| `shared_memory_threshold_bytes` | `int64` | `16384` (16 KiB) | One byte threshold, three roles: arrival bound (a tool result strictly over it enters as its first bytes plus a tail), stored-row bound, and retrieval page bound — plus the tool executor's large-parameter offload. `>0` sets the bound (the arrival and stored-row bounds floor it at 256 bytes); `-1` keeps the 16 KiB default; `0` in YAML is indistinguishable from unset. `0` through the Go API `SetSharedMemoryThreshold` makes the executor store every tool parameter by reference and leaves the arrival bound at its default. A tool named in `Agent.SetOffloadExemptTools` is not bounded: its result enters whole and stays whole in the conversation for every later turn, until a fold summarises it, so an exempt tool with large results makes every later turn larger. |
| `max_tool_results` | `int` | `5` | Max tool results kept in conversation kernel |
| `memory_compression` | object | optional | See [Memory Compression](#memory-compression-configuration) |
| `graph_memory` | object | optional | See [Graph Memory](#graph-memory-configuration) |

Single-agent lifecycle RPCs (`CreateAgentFromConfig`, `GetAgent`, `StartAgent`,
`StopAgent`, and `ReloadAgent`) return `AgentInfo.config` with a nonempty
`memory.dsn` replaced by `[REDACTED]`; the HTTP gateway exposes the same
redacted `AgentInfo`. `ListAgents` omits `config` entirely. Agent YAML is
environment-expanded before loading; arbitrary fields such as `system_prompt`
and metadata are not secret-filtered, so do not embed credentials there.

**Large tool results**: a result is bounded once, at arrival. Above the threshold it enters the conversation as its first bytes plus a tail that says how much was cut and names the result's `tool_use_id`, with which `query_tool_result` pages the whole of it this turn (registered by default; when it is suppressed, the tail says to narrow the call and re-run). What enters memory, what is stored and what the model is sent are the same bytes, so a compiled prefix stays valid for the whole session and the fold — not the threshold — is what controls context size. The one exception: a step whose results together do not fit the window the model is served with has them replaced, before the send, by a note telling the model to call fewer tools at once. That window is `max_model_context_tokens` when set, else the model's listed window (catalog, then prefix table; `max_context_tokens` only when nothing lists the model). No provider has a rule of its own: an Ollama server running a smaller `num_ctx` states it in `max_model_context_tokens`.

---

### Graph Memory Configuration

Salience-driven graph-backed episodic memory. Stores entities, relationships, and memories with FTS5 full-text search. **Enabled by default**: graph memory is automatically enabled for all agents when the storage backend provides a `GraphMemoryStore`. No YAML changes required -- pre-existing agents get graph memory on server restart via `DefaultGraphMemoryConfig()`.

Under `spec.memory.graph_memory`.

| Field | Type | Default | Description |
|---|---|---|---|
| `enabled` | `*bool` | `true` (opt-out) | Enable graph memory |
| `context_budget_percent` | `int` | `20` | % of max context window for memory budget |
| `max_context_tokens` | `int` | `0` | Fixed token budget (overrides percent if > 0) |
| `decay_rate` | `float64` | `0.95` | Salience decay rate per day (~14-day half-life) |
| `boost_amount` | `float64` | `0.1` | Salience boost per access |
| `min_salience_threshold` | `float64` | `0.1` | Minimum salience for recall |
| `max_recall_candidates` | `int` | `50` | Max memories to consider during recall |
| `default_salience` | `float64` | `0.5` | Initial salience for new memories |
| `fleet_lesson_sharing` | `bool` | `false` (opt-in) | Store mined lessons in one partition shared by every agent on the server (`__fleet_lessons__`) instead of the agent's private `<key>__lessons` partition (key: `Config.GraphMemoryAgentID` when set, otherwise the agent name). Affects only where lessons are stored and recalled; the lesson lane below runs either way. Do not enable it with untrusted tool servers: see [Security Model](security-model.md). |
| `share_lessons_across_users` | `bool` | `false` (opt-in) | Share mined lessons among everyone using the agent (stored and recalled as `default-user`) instead of keeping each user's lessons to that user, like the rest of graph memory. A lesson can quote one user's SQL, table names or values: do not enable it where users must not see each other's data. See [Security Model](security-model.md). |

```yaml
spec:
  memory:
    type: sqlite
    max_history: 100
    graph_memory:
      enabled: true
      context_budget_percent: 15
      decay_rate: 0.99
      max_recall_candidates: 100
```

To opt out:

```yaml
spec:
  memory:
    graph_memory:
      enabled: false
```

#### Lesson lane (on by default)

Agents with graph memory get a lesson lane without any configuration. `fleet_lesson_sharing` changes only which partition it uses, and `share_lessons_across_users` only whether its lessons are each user's own or shared by all the agent's users. Design: [Lesson grounding and outcome credit](../architecture/lesson-grounding-and-credit.md).

- **Mining, at turn end.** When graph memory and `enable_extraction` are both on (the defaults), the end of every `Chat()` call (one user message) starts a background pass over that turn's tool ledger. It looks for a failed call followed by a later successful call of the same kind with an observable change between them. If it finds at least one such pair, it makes **one extra LLM call**, using the `compressor_llm` role if set, otherwise the agent's LLM, with a 30 s timeout. A turn with no error-then-fix pair makes no call, and a chat-only turn does not mine earlier turns again. Only a session that recorded no ledger in this process (for example, one restored from storage after a restart) is mined from its message history instead, and only once. The lessons it returns are stored with `memory_type: lesson`. A lesson that names none of the changed fragments is dropped.
- **Recall.** At conversation start, matching lessons are added to the graph-memory context block, also when no ordinary memory matches. When a tool batch contains failures, the error text is used to query the lesson partition again, and any lessons not yet shown are appended to the conversation as a **user-role `<system-reminder>` message** before the model's retry turn. It is stored under the synthetic role `lesson_reminder` and sent to the provider as `user`, never as `system`: providers move system messages to the head of the request, so a system message added after a tool result would miss every message-level cache breakpoint. This happens at most 5 times per session. Error-time injection needs only graph memory to be enabled, not `enable_extraction`.
- **Outcome credit.** Lessons injected at error time are scored against the rest of that turn's ledger: a later success of the failing kind of call raises salience, a failure after the injection with no recovery lowers it, and a turn that simply ends scores nothing. Credit needs a store with `AdjustSalience` (the SQLite and Postgres stores both have it).
- **Tracing.** Each pass emits a span with its counts: `graph_memory.lesson_mining`, `graph_memory.lesson_credit` and `graph_memory.lesson_injection`. Conversation-start lessons are counted on the `graph_memory.recall` span: `recall.injected` is the total, `recall.injected_memories` and `recall.injected_lessons` split it.
- **Prompt text.** The mining prompt and the injection headings are prompt-registry entries `memory.lesson_*` in `prompts/memory/lessons.yaml`. When the agent has a prompt registry with those keys, their text is used; otherwise the built-in text, which is identical to the shipped file, is used.

Lessons come from tool output and reach the model as trusted guidance: at conversation start inside the graph-memory context block (a `system` message), at error time as a `<system-reminder>`. See [Security Model](security-model.md) for what that means with untrusted tool servers. To turn the lane off, disable graph memory (`enabled: false`). Setting `enable_extraction: false` stops mining but not recall of lessons already stored.

---

### Memory Compression Configuration

Conversation history compression using a tiered L1/L2 cache with workload-aware thresholds.

Compression triggers on one criterion: token-budget usage above the profile's `warning_threshold_percent`, measured against the session's real context window. There is no fixed L1 message or token cap — L1 grows until the budget is under pressure. Once triggered, the batch size is chosen by severity (normal / warning / critical), and compression stops while L1 is down to `min_l1_messages`.

Compressed batches are summarized by the LLM compressor when both an LLM (the `compressor_llm` role if set, otherwise the agent LLM) and a prompt registry are configured; otherwise a heuristic summarizer is used, and it is also the fallback when a compression prompt fails to load.

Under `spec.memory.memory_compression`.

| Field | Type | Default | Description |
|---|---|---|---|
| `workload_profile` | `string` | `balanced` | `balanced`, `data_intensive`, or `conversational` |
| `max_l1_messages` | `int` | profile-dependent | No longer drives behaviour. Still parsed: it sets the profile's L1 token target (`max_l1_messages` × 800), which is reported in memory stats and startup logs but does not gate compression. |
| `min_l1_messages` | `int` | max_l1 / 2 | Min messages left in L1 after compression |
| `warning_threshold_percent` | `int` | profile-dependent | Warning threshold (0-100) |
| `critical_threshold_percent` | `int` | profile-dependent | Critical threshold (0-100) |
| `protected_recent_turns` | `int` | `16` | Recent turns a fold keeps, user messages and assistant steps alike; the fold summarises everything before them. Also the top rung of the pressure ladder |
| `max_failed_fold_rounds` | `int` | `1` | In-loop fold rounds that may fail in one turn (two replies in a row that are not a usable summary) before the fold stops arming for the rest of the turn. `0` means never stop. A new turn arms the fold again. Raise it for a model that sometimes answers the fold ask badly; each failed round costs two full-context calls |
| `batch_sizes.normal` | `int` | profile-dependent | Messages per batch (normal) |
| `batch_sizes.warning` | `int` | profile-dependent | Messages per batch (warning) |
| `batch_sizes.critical` | `int` | profile-dependent | Messages per batch (critical) |
| `disable_auto_fold` | `bool` | `false` | Turns the automatic fold off. See [Turning the automatic fold off](#turning-the-automatic-fold-off) |

**Workload profiles**:

| Profile | L1 token target | min_l1 | warning | critical | batch (N/W/C) | Use case |
|---|---|---|---|---|---|---|
| `balanced` | 6400 | 4 | 60% | 90% | 3/5/7 | General-purpose agents |
| `data_intensive` | 4000 | 3 | 45% | 80% | 2/4/6 | SQL, large file operations |
| `conversational` | 9600 | 6 | 70% | 92% | 4/6/8 | Chat-heavy, minimal tool usage |

The two percentages are the relief water marks, as percentages of usable context
(window minus reserved): `critical` is the high mark where relief begins, and
`warning` is the low mark it sheds down to. The band between them decides how
often relief runs and how much each pass sheds — `data_intensive` starts early
and sheds deep because one tool result can add tens of points in a single call,
while `conversational` starts late and sheds shallow to keep recency.

The L1 token target is a reporting figure only.

**Load errors.** A bad value in this block fails the agent config; it does not
fall back to the `balanced` defaults. The error names the key and the value.
These values fail:

- an integer outside the int32 range (for example `max_l1_messages: 9999999999`);
- a negative integer in any key (`0` means "the profile default" everywhere,
  and for `max_failed_fold_rounds` it means "never stop");
- a value of the wrong type (`max_l1_messages: lots`);
- a `workload_profile` other than `balanced`, `data_intensive` or `conversational`;
- values that do not form a valid profile, for example
  `critical_threshold_percent` not above `warning_threshold_percent`, or
  `min_l1_messages` above 20.

Before this change only a value of the wrong type failed the load. The others
did not fail the config:

- an integer outside the int32 range made the loader drop the whole block. The
  agent ran on the `balanced` defaults, and nothing was logged;
- values that do not form a valid profile, and a negative
  `max_failed_fold_rounds`, loaded. The registry and `looms serve` then logged
  a warning and used the `balanced` defaults for the whole block;
- a negative value in another integer key was accepted. That key took the
  profile default, and the rest of the block applied;
- an unknown `workload_profile` was accepted. It was read as `balanced`, and
  the rest of the block applied.

The last two were accepted with no log line and are now errors. A file that
loaded before can fail after the upgrade.

The YAML loader refuses all of these. `ValidateAgentConfig` refuses the same
values in a config that did not come from a file (the `CreateAgentFromConfig` and
`ReloadAgent` RPCs, and every file after it loads): a negative integer in any
key, an unknown profile, and values that do not form a valid profile. The
error names the key. The registry build and `looms serve` (start and hot
reload) resolve the profile again, which refuses an unknown profile and values
that do not form a valid profile. At start, `looms serve` skips the agent and
logs the error; a hot reload is refused and the running agent keeps its old
config.

One case is not refused. A config that an earlier version stored in
`agents.db` for an agent with no file reaches the registry build without the
loader and without `ValidateAgentConfig`. A negative value in it is read as
unset, and the profile default applies, as before.

**An agent file that fails at start.** This applies to every load or
validation failure of a file under `$LOOM_DATA_DIR/agents`, not only to
`memory_compression`. The registry keeps the last loaded config of each agent
in `agents.db`. When the agent's file fails, that stored config is not used:
the agent is not built, it is not in the server's `ListAgents` answer, and one
error line names the agent, the file and the error
(`stored_config_dropped: true`).
Before this change the stored config kept serving, with one error line, so an
agent could run on the previous prompt or on the defaults. The agent keeps its
ID; when the file is fixed, a hot reload or a restart serves it again under
the same ID. The same rule applies to the agents of a workflow file under
`$LOOM_DATA_DIR/workflows`.

The rule applies at start only. A file named `.reload` written to
`$LOOM_DATA_DIR/agents` makes a running server read every file again. A file
that fails then is logged (`stored_config_dropped: false`), and the
registered config and the running agent stay as they are. The next start
applies the rule.

**Which agent a failed file belongs to.** Every good load of a file at start, every
hot reload of an agent file, and `ForceReload` record the file on the
agent's row in `agents.db`, in the `source_file` column. The hot reload of a
workflow file does not; its agents keep the record of the last start. The path is relative
to `$LOOM_DATA_DIR`, so a data directory that moved still matches. A failed
file is matched to:

1. the agent whose row records that file, and
2. the agent the file names (`metadata.name`, or `agent.name` in the legacy
   layout), when the name can be read. A name does not match an agent whose
   row records another file that exists.

When neither gives an agent (the file does not parse and no row records it),
the file name without the extension is tried, and only for an agent whose row
records no file. An agent that is matched by a name or by a file name gets
the file recorded on its row at that start. The error line says how the file
was matched in `matched_by`: `file`, `declared_name`, `file_name`, or
`workflow_file` (below).

These configs are kept: an agent that has no file (created over RPC), a
config that another file loaded, and an agent that is already built. One case
drops an agent with no file: a file that does not parse, was never loaded,
and has that agent's name as its file name.

**First start on a database from an older version.** The registry adds the
`source_file` column when it opens the database. No row records a file until
its file loads once on this version. Until then:

- A file that parses is matched by the name it declares.
- A file that does not parse is matched by its file name only. When the file
  name is not the agent name (`sql_expert.yaml` declares `sql-expert`),
  nothing is matched: the error line has `stored_config_dropped: false`, and
  the agent runs on its stored config.
- A workflow file that does not parse is matched by the `workflow_file` path
  that its stored agents carry (`matched_by: workflow_file`). That path names
  the data directory of the earlier run. When the data directory moved before
  this start, nothing is matched.

Run the check below before the upgrade to find these files.

To find the agent files the server will refuse to load, run the check with
the binary you are about to start, in the server's environment (the loader
expands environment variables):

```bash
looms validate dir $LOOM_DATA_DIR/agents
```

For `kind: Agent` and for the legacy `agent:` layout, `looms validate` runs the
same loader and `ValidateAgentConfig` as the server.

The check does not cover three cases:

- An agent whose file loads can still be skipped at start, when its LLM
  client cannot be built and its provider allows no fallback. The server
  logs that skip.
- For a `kind: Workflow` file, `looms validate` checks only the structure.
  The server's workflow-agent loader takes the server's LLM provider and
  resolves agent references in `$LOOM_DATA_DIR/agents`; `looms validate` has
  neither. A workflow file under `$LOOM_DATA_DIR/workflows` that the server
  refuses to load is in the server log at start (`Failed to load workflow
  agents` or `Invalid workflow agent config`, with `stored_config_dropped`).
  A workflow that references an agent file fails with that file, which the
  check of `agents` reports.
- An agent that has no file (created over the API with
  `CreateAgentFromConfig`, `POST /v1/agents`). `looms validate` reads files,
  and the config of such an agent is only in the registry database. When the
  `memory_compression` block of that stored config does not resolve (for
  example a `critical_threshold_percent` that is not above
  `warning_threshold_percent`), the server skips the agent at start and does
  not serve it. The server log at start is where this shows: one error line,
  `Invalid memory_compression block; skipping agent`, with the agent's name
  and the error.

  No loom command lists the stored agents with their block. To find such
  agents before the upgrade, read the registry database. It is the SQLite
  file that `database.path` names (this page calls it `agents.db`; under
  `looms serve` the default is `$LOOM_DATA_DIR/loom.db`):

  ```bash
  sqlite3 -readonly "$LOOM_DATA_DIR/loom.db" \
    "SELECT name, json_extract(config_json, '$.memory.memory_compression')
     FROM agents
     WHERE json_extract(config_json, '$.memory.memory_compression') IS NOT NULL"
  ```

  The answer has every stored agent that has a block. Check the blocks of
  the agents that have no file under `$LOOM_DATA_DIR/agents`. On a running
  server, `GET /v1/agents/{id}` (`GetAgent`) returns one agent's block as
  `config.memory.memoryCompression`.

#### Turning the automatic fold off

**Status**: ✅ Implemented (`pkg/agent/fold_switch_test.go`, `pkg/agent/fold_switch_config_test.go`)

`disable_auto_fold` is a `bool`. The default is `false`: the fold is on, and an agent file that does not set the key behaves as before. A Go embedder sets `agent.Config.DisableAutoFold`; `agent.RegistryAgentConfig` sets it from this key.

```yaml
spec:
  memory:
    memory_compression:
      disable_auto_fold: true
```

| Where loom folds on its own | `disable_auto_fold: false` (default) | `disable_auto_fold: true` |
|---|---|---|
| The estimate reaches `critical_threshold_percent` of the usable window | The next call is a fold call; its reply becomes the summary. `max_failed_fold_rounds` limits how often it is asked again | No fold call is made, so `max_failed_fold_rounds` has no effect. The context grows |
| The provider refuses a prompt as too long | One relief pass (a fold through the compressor) and one resend | No relief pass and no resend. The turn ends with the recoverable `context_exhausted` error |
| The provider refuses the synthesis send that ends a turn at its budget | One relief pass and one resend | No relief pass and no resend. The response is the budget message, with `synthesis_error` in its metadata |

The switch does not change these:

- **The step check.** A step whose results together do not fit the provider's window is replaced with a note before the send. After a refusal, a step in flight is replaced with the same note and sent once more; with the switch on, that happens after the relief pass.
- **A compaction the caller asks for.** `CompactSession` (`loom sessions compact`, `Agent.CompactSession`) folds as before.
- **The load of a session that holds folds.** The reload drops the calls whose results are folded, as before. Turning the switch on or off does not change what a stored session sends.

`context_exhausted` is an `*agent.RecoverableError` with `ErrorType` `context_exhausted`. Its cause is `llm.ErrContextTooLong`, and its payload has `estimate` and `target` (tokens). A host that gets it can ask for a compaction of the session (`CompactSession`, which the switch does not stop), or start a new session.

**Hot reload.** The registry rebuilds the agent when its file is reloaded (`Registry.ReloadAgent`), and the rebuilt agent has the new value. `looms serve` builds its agents' config with the same `RegistryAgentConfig`. A turn in flight ends with the value it started with.

**Downgrade.** A loom older than this change does not know the key and ignores it without a word: the agent file loader is not strict, and proto3 drops an unknown field. After a rollback to such a build the fold is on again, and a newer client that sends the field to an older server over gRPC gets an agent with the fold on. Over the HTTP gateway an older server refuses such a request with `unknown field` and creates or reloads no agent, because the gateway decodes JSON strictly. To check a running agent, look for the `fold.armed` span event on the `agent.conversation_loop` span or the `inloopFold: armed` log line: either one means the fold is on.

**Limits.**

- With the switch off nothing shortens the settled context during a turn, so it can pass the provider's window. From then on the step check replaces the results of every step with the note (the model no longer reads its tool results), and a refusal by the provider ends the turn.
- A provider that does not refuse an over-long prompt gives no such end. Ollama cuts the prompt to its window (`num_ctx`) and answers from what is left: the oldest context is gone, the answer looks normal, and the turn reports no error. The only sign is one warning per turn in the server log, at the first send whose estimate is above the usable window (`automatic fold is off and the context estimate is above the usable window`, with `estimate_tokens` and `usable_window_tokens`), and the `fold.off_over_window` span event. The usable window of the warning is the smaller of two figures, each less the reply reservation: the window loom budgets against (`llm.max_context_tokens`, 200,000 when not set) and the window the provider serves (`llm.max_model_context_tokens`, else the model's listed window). The warning needs one of them to be right. An Ollama model that nothing lists, served with a `num_ctx` that neither key states, gets no warning: loom then knows no window below 200,000. Keep the fold on for an agent on such a provider. If the fold must be off, set `llm.max_model_context_tokens` to the window the server really serves; that gives the warning its line and fits a step in flight to it. Neither setting shortens the settled context.
- The switch is one key of the `memory_compression` block, so the load errors above apply: a bad value in another key of the block fails the agent config, and the agent is not built with the fold on.

**What a turn reports of its folds** (switch on): `Response.Metadata["auto_compaction"]` and the `CONTEXT_FOLD` progress stage. The metadata key is on the Go `Response` only, for an embedder: `Weave` and `StreamWeave` do not send it. Over gRPC or HTTP, `StreamWeave` carries the stage and unary `Weave` carries neither. See [Memory Systems](../architecture/memory-systems.md#the-automatic-fold-its-switch-and-its-notice) for the seven entries of the key and for which fold is counted.

---

### Behavior Configuration

Under `spec.config` (k8s-style) or `agent.behavior` (legacy).

| Field | Type | Default | Description |
|---|---|---|---|
| `max_iterations` | `int` | `10` | Max tool call iterations per turn |
| `timeout_seconds` | `int` | `300` | Timeout per message (seconds) |
| `allow_code_execution` | `bool` | `false` | Allow shell execution |
| `allowed_domains` | `[]string` | `[]` | Domain whitelist for web access |
| `max_turns` | `int` | `25` | Max loop passes for one user message: the LLM calls before the final synthesis call. Each in-loop fold call uses one pass, whether its reply is usable or not. |
| `max_tool_executions` | `int` | `50` | Max tool calls per conversation |
| `output_token_cb_threshold` | `int` | `8` | Consecutive truncated-tool-call turns before circuit breaker fires. `0` = default (8). `-1` = disabled. |
| `patterns` | object | optional | See [Pattern Configuration](#pattern-configuration) |
| `skills` | object | optional | See [Skills Configuration](#skills-configuration) |

---

### Pattern Configuration

Under `spec.config.patterns` (k8s-style) or `agent.behavior.patterns` (legacy).

Patterns reach the conversation on demand only, through the `load_pattern` tool. The conversation loop performs no intent classification, no pattern selection and no pattern injection, so the fields below no longer drive runtime behaviour. They remain in the YAML schema and the proto, and are still parsed.

| Field | Type | Default | Description |
|---|---|---|---|
| `enabled` | `*bool` | `true` | No longer drives behaviour. There is no injection path to enable or disable; `load_pattern` is registered regardless. |
| `min_confidence` | `*float64` | `0.75` | No longer drives behaviour. Parsed and validated (0.0 - 1.0), never read at runtime. |
| `max_patterns_per_turn` | `*int` | `1` | No longer drives behaviour. Nothing injects patterns per turn; the model may call `load_pattern` as often as it needs. |
| `enable_tracking` | `*bool` | `true` | No longer drives behaviour on the agent path. |
| `use_llm_classifier` | `*bool` | `true` | Installs an LLM intent classifier on the pattern orchestrator, using `classifier_llm` when set. The conversation loop does not invoke it; only callers that drive the pattern orchestrator directly do. |

Pattern content is pulled with references a loaded skill declares. See [manage_skills](#manage_skills) and [load_pattern](#load_pattern).

---

### Skills Configuration

Under `spec.config.skills` (k8s-style) or `agent.behavior.skills` (legacy).

Skills reach the conversation on demand only, through the `manage_skills` tool. The system prompt carries a static `name — description` menu of the skills bound to this agent, rendered once at session creation; a skill body enters the conversation only after a load. There is no keyword or intent auto-activation, no slash-command activation, no always-on mode, and no per-turn discovery pass. The YAML trigger modes (`AUTO`, `ALWAYS`, `HYBRID`), `sticky`, and `max_prompt_tokens` in a skill file are parsed but no longer drive runtime behaviour.

| Field | Type | Default | Description |
|---|---|---|---|
| `enabled` | `*bool` | `true` once any skills field is set | Master switch for the skills subsystem. A skills config is built when any skill field is present (`enabled`, `bindings`, `enabled_skills`, `disabled_skills`, the router knobs, the task knobs). With no skills config at all, or with `enabled: false`, no orchestrator is built, `manage_skills` is not registered, and no skill menu is rendered. |
| `bindings` | `[]SkillBinding` | `[]` | Declarative skill attachment: which skills this agent is bound to, and therefore what the prompt menu lists. Each entry takes `name` (exact name, fully-qualified name, or glob — `*` does not cross `/`), `mode`, `priority`, `label_match` (ANDed across keys), and `min_version`. `mode` (`EAGER`, `LAZY`, `ALWAYS`) is parsed but does not change what reaches the conversation: every bound skill appears in the menu, and none of them enters the context until the model loads it. |
| `enabled_skills` | `[]string` | `[]` | Whitelist of skill names. Legacy shim: used only when `bindings` is empty, where each name becomes an eager binding. |
| `disabled_skills` | `[]string` | `[]` | Blacklist of skill names. Legacy shim: used only when both `bindings` and `enabled_skills` are empty, where the binding set becomes the whole library minus these names. |
| `min_auto_confidence` | `*float64` | `0.7` | No longer drives behaviour on the conversation path: a load is always explicit, so nothing is scored against this floor. It still bounds keyword-match candidates for callers that drive skill discovery directly. |
| `max_concurrent_skills` | `*int` | `3` | No longer caps the active set. A `manage_skills` load appends to the session's active set and never evicts. The value still bounds search candidates for callers that drive skill matching directly. |
| `skills_dir` | `string` | `""` | Directory containing skill definitions |
| `context_budget_percent` | `*int` | `5` | No longer drives behaviour. A loaded skill body enters whole; it is not trimmed to a share of the context window. |
| `hygiene` | `HygieneConfig` | (defaults) | End-of-turn task-board hygiene for skill-emitted tasks. See below. |

**High-risk skills**: a skill whose `risk_level` is `HIGH` or `RESTRICTED` is not loaded when a permission checker is wired and YOLO mode is off; the load returns an `approval_required` error and the active set is untouched. A nil permission checker disables the gate, as does `tools.permissions.yolo=true`.

#### HygieneConfig

**Available since**: v1.2.0+ (PR #184)

Governs the end-of-turn audit that catches skill-emitted tasks left in `IN_PROGRESS`, `BLOCKED` (with no surfaced HITL), or `OPEN` (never started) state. Scope is strictly skill-emitted tasks (matched via `SkillIdempotencyKey`); tasks created ad-hoc through `TaskBoardTool` are not audited.

| Field | Type | Default | Description |
|---|---|---|---|
| `enabled` | `*bool` | `true` (when unset) | Enable end-of-turn auditing. Uses proto3 optional so the loader distinguishes "not specified" (default true) from "explicitly false". |
| `policy` | enum `HygienePolicy` | `REQUIRE_FIX` | Action taken when violations are found. See enum below. |
| `max_retries` | `int32` | `2` | Cap on `REQUIRE_FIX` retries per turn before falling through to `AUTO_FIX` so the loop terminates. Values `<= 0` fall back to the default. |
| `settle_without_task_tool` | `bool` | `false` | For an agent without the `task_board` tool, which cannot act on a fix-up request. When `true` (and `policy` is not `WARN_ONLY`), the agent is not asked to fix its board; its unfinished `OPEN` and `IN_PROGRESS` skill steps are moved to `DEFERRED` with a `[hygiene]` note saying the turn ended before the step ran. Nothing is marked `DONE` and no completion memory is written; `BLOCKED` steps are left as they are. Ignored for agents that have the tool. When `false`, the configured `policy` applies as for any agent. |

**`HygienePolicy` enum values**:

| Value | Behavior |
|---|---|
| `HYGIENE_POLICY_UNSPECIFIED` | Falls back to `REQUIRE_FIX`. |
| `HYGIENE_POLICY_REQUIRE_FIX` | Inject a synthetic user message describing the violations and re-run the LLM turn. Capped by `max_retries`; on exhaustion the auditor downgrades to `AUTO_FIX` for that pass so the conversation loop terminates. |
| `HYGIENE_POLICY_AUTO_FIX` | Machine-transition each violating task: `OPEN`-unstarted → `DEFERRED`, `IN_PROGRESS` → `OPEN`, `BLOCKED` → spawn HITL (when a HITL spawner is wired; logged otherwise). Each mutated task gets a `[hygiene]`-prefixed note in `Task.Notes`. |
| `HYGIENE_POLICY_WARN_ONLY` | Emit observability events + add a violations summary to `Response.Metadata`. Do not change task state and do not retry. |

**Example**:

```yaml
spec:
  config:
    skills:
      enabled: true
      hygiene:
        enabled: true
        policy: HYGIENE_POLICY_REQUIRE_FIX
        max_retries: 2
```

**Response metadata stamped on every turn that ran the auditor**:

| Key | Type | Notes |
|---|---|---|
| `hygiene_policy` | string | Resolved policy name. |
| `hygiene_violations_found` | int | Total violations detected this turn. |
| `hygiene_by_kind` | `map[string]int` | Counts keyed by violation kind: `in_progress_orphan`, `blocked_no_hitl`, `open_unstarted`. |
| `hygiene_resolved` | int | Tasks transitioned under `AUTO_FIX`. |
| `hygiene_hitl_spawned` | int | `BLOCKED` tasks turned into HITL requests. |
| `hygiene_fallthrough` | string | Set only when `REQUIRE_FIX` exhausted retries and fell through to `AUTO_FIX`. |

**See also**:
- [`skill-hygiene.md`](../architecture/skill-hygiene.md) — design rationale and trade-off analysis.
- [`task-system.md`](../architecture/task-system.md) — the `ListBySkillRun` query backing the audit.

---

### Ephemeral Agents

Defined in proto as `AgentConfig.ephemeral_agents`. Policies for dynamically spawning agents at runtime.

Dynamic spawning is opt-in. The agent must explicitly include `manage_ephemeral_agents` in `spec.tools`; otherwise the server does not register the spawning tool for that agent, even when ephemeral-agent policies are present. The `personal_assistant`, `task_automator`, and `coordinator` built-in presets include this tool. Programmatic `MultiAgentServer` embedders without an agent registry can opt in per agent with `SetAgentSpawnEnabled(agentID, true)`. Other agents should add it only when their instructions require runtime delegation.

> **Note**: Ephemeral agent policies are defined in the proto schema but are **not currently parsed from YAML** by the config loader. They must be set programmatically via the Go API or gRPC. The YAML example below shows the proto schema for reference.

```yaml
spec:
  ephemeral_agents:
    - role: judge
      trigger:
        type: CONSENSUS_NOT_REACHED
        threshold: 0.67
      template:
        name: ephemeral-judge
        system_prompt: |
          Analyze all perspectives and make an evidence-based decision.
        config:
          max_turns: 5
          timeout_seconds: 60
      max_spawns: 1
      cost_limit_usd: 0.50
```

**Spawn trigger types**:

| Type | Description | `threshold` usage |
|---|---|---|
| `CONSENSUS_NOT_REACHED` | Consensus failed in debate/swarm | Minimum agreement % |
| `CONFIDENCE_BELOW` | Average confidence below threshold | Minimum confidence |
| `TIE_DETECTED` | Voting tie | Not used |
| `ESCALATION_REQUESTED` | Agent requests escalation | Not used |
| `ALWAYS` | Unconditional (testing) | Not used |
| `CUSTOM` | Custom runtime expression | `condition` field |

---

### Backend (Inline or Path)

Agents connect to data sources via backend configuration. Two approaches:

**Path reference** (recommended -- keeps backend config separate):
```yaml
spec:
  backend_path: ./backends/analytics-postgres.yaml
```

**Inline backend** (k8s-style only):
```yaml
spec:
  backend:
    name: my-backend
    type: rest
    config:
      base_url: https://api.example.com
      auth_type: bearer
      auth_token_env: API_TOKEN
```

See [Backend Types](#backend-types) for supported backend types.

---

### `behavior.failure_recovery`

Failure-recovery memory records tool failures and the remedy derived from the error text that followed, then injects hints on later failures. A hint is a suggestion taken from an earlier error; it is not verified for the current call. Off unless `enabled: true`. Works without an embedder (keyword search); an embedder adds vector recall.

Relation to the [lesson lane](#lesson-lane-on-by-default): the lane is on for every agent with graph memory and already mines error-to-fix lessons from the tool ledger, injects them after a failed tool batch and at turn start. Failure-recovery is a separate second lane with its own partition (`<agent>__failure_recovery`) and memory type. The two keep separate storage and recall, but they share one injection point. After a failed tool batch, the failure-recovery remedies are not appended to the tool result; they ride in the lane's `<system-reminder>` as a separate section, after the lane's lessons, labelled as unverified and capped at 3. A remedy that restates a lane lesson (at least 70% of its words appear in one lesson) is dropped. If the lane delivers nothing, the remedies are delivered alone. At turn start the pitfall note is joined to the lane's note in one block, with the same de-duplication and cap. The de-duplication is word overlap, not semantic matching. Whether to merge the two stores and recall fully remains a decision for the maintainers; the shared injection is a separate commit that can be reverted.

```yaml
behavior:
  failure_recovery:
    enabled: true
    similarity_threshold: 0.82   # [0,1], default 0.82
    max_hints: 2                 # >= 0, default 2
    classes: [tool_exec, tool_args, guardrail]
    initial_salience: 0.6        # [0,1], default 0.6
    proactive:
      enabled: true              # default true when failure_recovery is set
      threshold: 0.3             # [0,1], default 0.3
      llm_intent: true           # default true when failure_recovery is set
    llm_abstraction:
      enabled: false
      timeout_sec: 0             # >= 0
```

Validation runs at load time. Out-of-range values or an unknown class name fail the load. Valid classes are `tool_exec`, `tool_args` and `guardrail`.

Notes:

- Lessons are shared across users by default only on SQLite. On Postgres, row-level security keeps lessons per user.
- With `llm_abstraction` enabled, the LLM is called only after a failure is followed by a success, not on the failure path. It requires `user_scoped: true`; `enabled: true` without it is rejected at load, and the engine refuses to build the abstractor without it.
- Failure-recovery rows use their own partition (`<agent>__failure_recovery`) and memory type `failure_recovery`, separate from the graph-memory `lesson` lane. Both lanes can hold a record of the same failure; there is no cross-lane de-duplication.
- `semantic_only` was removed (field 9 is reserved); remove it from existing YAML.
- The Bedrock embedder supports Titan Text Embeddings V2 only. Other model IDs are rejected at startup.
- Each embedding call emits an `embedding.embed` (or `embedding.embed_batch`) span with model and latency attributes.

### `embedding` (server config)

Set in the `looms` server config. Memory embeddings are generated only when `enabled: true`.

| Field | Meaning |
|-------|---------|
| `enabled` | Turns embedding generation and vector recall on. Default false. |
| `provider` | `openai` (default), `vercel-ai-gateway` (alias `vercel`), or `bedrock` (alias `titan`). |
| `model` | Embedding model. For `bedrock`, only `amazon.titan-embed-text-v2:*` is accepted; the OpenAI default is replaced with the Titan default. |
| `dimensions` | Vector size; 0 uses the model default (1024 for Titan V2). |
| `region` | AWS region for `bedrock`. Falls back to `llm.bedrock_region`. |

Credentials for `bedrock` come from the `llm.bedrock_*` settings. If the embedder fails to initialize, the server logs a warning and falls back to keyword search.

```yaml
embedding:
  enabled: true
  provider: bedrock
  region: us-east-1
```

Changing the model requires re-embedding; vectors from a previous model are skipped during recall.

### `storage.memory_eviction` (server config)

Background sweep that decays idle graph-memory salience and sets `expires_at` on rows that fall below `min_salience`. It does not delete rows; expired rows are excluded from recall. Set in the `looms` server config, not agent YAML.

| Field | Meaning |
|-------|---------|
| `enabled` | Turns the sweep on. Validated only when enabled. |
| `interval_seconds` | Sweep period. Must be >= 0. |
| `max_idle_seconds` | Decay applies only to rows idle at least this long. Must be >= 0. It must be set explicitly: `decay_factor > 0` with `max_idle_seconds: 0` is rejected at load, and at runtime decay is skipped with a warning when it is <= 0. |
| `decay_factor` | Multiplier applied to idle salience. Must be in [0,1); 0 disables decay. Default 0.98. |
| `min_salience` | Rows decayed below this are evicted. Must be in [0,1]. |

On Postgres the sweep must run as a role with `BYPASSRLS` (or a superuser). At startup the server checks this; if the role lacks it, the sweep is not started and the server logs "Graph-memory eviction sweep NOT started". The store has one connection pool, so a role with `BYPASSRLS` turns row-level security off for every request that uses it, not only the sweep. Grant it only if that is acceptable for the deployment; otherwise leave the sweep disabled.

---

## Server-Level Agent Configuration

Agents can also be defined inline in the server config file (`looms.yaml`) under the `agents.agents` key. These use a simpler structure than standalone agent YAML.

Source: `AgentConfig` struct in `cmd/looms/config.go`.

| Field | Type | Default | Description |
|---|---|---|---|
| `name` | `string` | required | Agent name |
| `description` | `string` | `""` | Agent description |
| `backend_path` | `string` | `""` | Path to backend YAML config file |
| `system_prompt` | `string` | `""` | Direct system prompt text (takes precedence over `system_prompt_key`) |
| `system_prompt_key` | `string` | `""` | Key for loading prompt from promptio |
| `max_turns` | `int` | `0` (use agent default) | Max conversation turns |
| `max_tool_executions` | `int` | `0` (use agent default) | Max tool executions per conversation |
| `enable_tracing` | `bool` | `false` | Enable observability tracing |
| `patterns_dir` | `string` | `""` | Directory containing pattern YAML files |
| `llm` | `LLMConfig` | inherits server | Per-agent LLM override |

```yaml
# looms.yaml
agents:
  agents:
    sql-agent:
      name: SQL Query Agent
      description: Executes SQL queries against configured databases
      backend_path: ./backends/postgres.yaml
      system_prompt_key: agent.system.sql
      max_turns: 25
      max_tool_executions: 50
      enable_tracing: true
      patterns_dir: ./patterns/sql
      llm:
        provider: anthropic
        anthropic_model: claude-sonnet-4-5-20250929
```

---

## Execution Log

Server-level setting in `looms.yaml` (`execution_log`). While on, every agent
built by `looms serve` records an event before and after every LLM call and
every tool call, so a crashed turn can be finished with
`loom sessions resume`. Events of finished turns are deleted once the reply is
saved.

| Field | Type | Default | Description |
|---|---|---|---|
| `enabled` | `bool` | `false` | Record write-ahead execution events for crash resume. Requires a storage backend with execution-log support (SQLite or Postgres); the server exits at startup otherwise, and turns that ran with it off are refused, not resumed. |
| `unknown_outcome` | `string` | `stop` | What a resume does with a call whose intent is recorded but whose result is not: `stop` ends with an execution gap for an operator to settle with `loom sessions resolve-gap`; `fail` records the call as failed with "outcome unknown" and lets the turn go on, for agents nobody is watching. Anything else stops `looms serve` at startup. |

```yaml
# looms.yaml
execution_log:
  enabled: true
  # "stop" (the default) reports an execution gap for an operator to resolve;
  # "fail" records the call as failed with "outcome unknown" and lets the turn
  # go on.
  unknown_outcome: stop
```

See the [Crash Resume guide](../guides/crash-resume.md) for what resume does
with a recorded turn.

---

## LLM Providers

Eight providers are supported. Provider name is the value of `llm.provider` (in agent YAML) or `llm.provider` (in `looms.yaml`).

| Provider | Config key | Auth | Default model |
|---|---|---|---|
| `anthropic` | `anthropic` | API key | `claude-sonnet-4-5-20250929` |
| `bedrock` | `bedrock` | AWS credentials or profile | `us.anthropic.claude-sonnet-4-5-20250929-v1:0` |
| `ollama` | `ollama` | None (local) | `llama3.1` |
| `openai` | `openai` | API key | `gpt-4.1` |
| `azure-openai` or `azureopenai` | `azure-openai` | API key or Entra token | (deployment-specific) |
| `mistral` | `mistral` | API key | `mistral-large-latest` |
| `gemini` | `gemini` | API key | `gemini-3-flash-preview` |
| `huggingface` | `huggingface` | Token | `meta-llama/Meta-Llama-3.1-70B-Instruct` |

In standalone agent YAML, set `provider` and `model` under `spec.llm`:

```yaml
spec:
  llm:
    provider: gemini
    model: gemini-2.5-flash
    temperature: 0.5
    max_tokens: 8192
```

In the server config (`looms.yaml`), provider-specific fields use flat keys under `llm:`:

```yaml
llm:
  provider: anthropic
  anthropic_model: claude-sonnet-4-5-20250929
  # anthropic_api_key: set via keyring (looms config set-key anthropic_api_key)
  temperature: 1.0
  max_tokens: 4096
  timeout_seconds: 60
```

**Server-level provider-specific fields** (from `LLMConfig` in `config.go`):

| Provider | Model field | Auth field(s) | Extra fields |
|---|---|---|---|
| anthropic | `anthropic_model` | `anthropic_api_key` | -- |
| bedrock | `bedrock_model_id` | `bedrock_access_key_id`, `bedrock_secret_access_key`, `bedrock_session_token` | `bedrock_region`, `bedrock_profile` |
| ollama | `ollama_model` | -- | `ollama_endpoint` |
| openai | `openai_model` | `openai_api_key` | -- |
| azure-openai | -- | `azure_openai_api_key`, `azure_openai_entra_token` | `azure_openai_endpoint`, `azure_openai_deployment_id` |
| mistral | `mistral_model` | `mistral_api_key` | -- |
| gemini | `gemini_model` | `gemini_api_key` | -- |
| huggingface | `huggingface_model` | `huggingface_token` | -- |

API keys and tokens should be stored in the system keyring:

```bash
looms config set-key anthropic_api_key
looms config set-key openai_api_key
looms config set-key gemini_api_key
looms config set-key mistral_api_key
looms config set-key huggingface_token
looms config set-key azure_openai_api_key
```

---

## Backend Types

Backend configuration is defined in standalone YAML files (referenced by `backend_path`).
Backend files use `apiVersion: loom/v1` and `kind: Backend`.

Supported backend types (from `pkg/fabric/config.go`):

| Type | Connection section | Description |
|---|---|---|
| `postgres` | `database:` | PostgreSQL database |
| `mysql` | `database:` | MySQL database |
| `sqlite` | `database:` | SQLite database |
| `file` | `database:` (DSN = base dir) | File system operations |
| `rest` | `rest:` | REST API |
| `graphql` | `graphql:` | GraphQL API |
| `grpc` | `grpc:` | gRPC service |
| `mcp` | `mcp:` | Model Context Protocol server |
| `supabase` | `supabase:` | Supabase project |

Example backend file:

```yaml
apiVersion: loom/v1
kind: Backend
name: analytics-db
description: Analytics PostgreSQL database
type: postgres

database:
  dsn: "postgres://${DB_USER}:${DB_PASS}@localhost:5432/analytics?sslmode=require"
  max_connections: 10
  connection_timeout_seconds: 30

schema_discovery:
  enabled: true
  cache_ttl_seconds: 3600

health_check:
  enabled: true
  interval_seconds: 30
  query: "SELECT 1"
```

---

## Environment Variable Expansion

Agent YAML loading supports `${VAR}` and `$VAR` syntax. Variables are expanded
from the process environment at load time via `os.Expand`.

Trusted server-startup settings for LLM, MCP, and OTLP values use a stricter
single-pass expander: only `${VAR}` is expanded, bare dollar signs are
preserved, `$$` emits one literal dollar sign, and an unresolved placeholder is
preserved for diagnostics. Runtime management APIs do not expand
caller-supplied configuration.

```yaml
spec:
  memory:
    type: sqlite
    path: $LOOM_DATA_DIR/memory/my-agent.db
```

---

## Validation Rules

Enforced by `ValidateAgentConfig()` and `LoadConfigFromString()`:

1. `name` is required.
2. If `llm.provider` is set, `llm.model` must also be set (and vice versa).
3. `llm.provider` must be one of: `anthropic`, `bedrock`, `ollama`, `openai`, `azure-openai`, `azureopenai`, `mistral`, `gemini`, `huggingface`.
4. `llm.temperature` must be between 0.0 and 1.0.
5. `memory.type` (if set) must be one of: `memory`, `sqlite`, `postgres`.
6. Role-specific LLM configs (`judge_llm`, etc.) follow the same provider+model co-requirement.
7. All `int` fields are bounds-checked to fit `int32`.

---

## Examples

### Minimal Agent (Inherits Server LLM)

```yaml
apiVersion: loom/v1
kind: Agent
metadata:
  name: simple-agent
  description: Minimal agent that inherits server LLM defaults
spec:
  system_prompt: |
    Answer questions accurately. Use tools when needed.
  config:
    max_turns: 15
```

### SQL Expert with Teradata ROM

```yaml
apiVersion: loom/v1
kind: Agent
metadata:
  name: teradata-expert
  version: "1.0.0"
  description: Teradata SQL analyst with bound performance skills
  labels:
    backend: teradata
spec:
  llm:
    provider: anthropic
    model: claude-sonnet-4-5-20250929
    temperature: 0.0
    max_tokens: 4096
    max_context_tokens: 200000
    reserved_output_tokens: 20000

  system_prompt: |
    Analyze Teradata databases using available tools.
    Write efficient SQL following Teradata best practices.
    Use EXPLAIN for query plan analysis.

  rom: "TD"

  tools:
    - shell_execute
    - tool_search

  memory:
    type: sqlite
    max_history: 1000
    memory_compression:
      workload_profile: data_intensive
    graph_memory:
      enabled: true
      context_budget_percent: 15

  config:
    max_turns: 25
    max_tool_executions: 50
    timeout_seconds: 300
    skills:
      enabled: true
      bindings:
        - name: "teradata/performance/*"
```

The bound skills appear in the system prompt as a name-and-description menu. The agent loads one with `manage_skills`, and loads any pattern the skill references with `load_pattern`.

### Multi-Provider Agent with Role Overrides

```yaml
apiVersion: loom/v1
kind: Agent
metadata:
  name: multi-model-agent
  description: Uses different models for different roles
spec:
  llm:
    provider: anthropic
    model: claude-sonnet-4-5-20250929
  judge_llm:
    provider: gemini
    model: gemini-2.5-flash
  classifier_llm:
    provider: ollama
    model: llama3.1:8b
  compressor_llm:
    provider: anthropic
    model: claude-sonnet-4-5-20250929

  system_prompt: |
    Multi-purpose agent with specialized model routing.

  config:
    max_turns: 30
    max_tool_executions: 60
```

### Agent Using Named Provider Pool

```yaml
apiVersion: loom/v1
kind: Agent
metadata:
  name: pool-agent
spec:
  active_provider: claude-opus
  allowed_providers:
    - claude-opus
    - llama-local

  system_prompt: |
    Use the assigned provider from the global pool.
  config:
    max_turns: 20
```

### Agent with Graph Memory Disabled

```yaml
apiVersion: loom/v1
kind: Agent
metadata:
  name: stateless-agent
spec:
  system_prompt: |
    Stateless query agent. No episodic memory needed.
  memory:
    type: memory
    max_history: 20
    graph_memory:
      enabled: false
  config:
    max_turns: 10
```

---

## See Also

- [CLI Reference](./cli.md) -- `looms serve`, `looms config`, agent management commands
- [LLM Providers Reference](./llm-providers.md) -- per-provider details, models, auth
- [Backend Reference](./backend.md) -- backend YAML schema, connection types
- [Patterns Reference](./patterns.md) -- pattern YAML schema, effectiveness tracking
- Example agent configs: `examples/reference/agents/` (15+ working examples)
- Proto definition: `proto/loom/v1/agent_config.proto`
- Config loader source: `pkg/agent/config_loader.go`
- Server config source: `cmd/looms/config.go`
