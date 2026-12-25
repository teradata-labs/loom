# Loom Environment Variables

This document describes all environment variables used in the Loom project.

## Table of Contents

- [Core Configuration](#core-configuration)
- [LLM Providers](#llm-providers)
  - [Anthropic](#anthropic)
  - [AWS Bedrock](#aws-bedrock)
  - [Ollama](#ollama)
  - [OpenAI](#openai)
  - [Azure OpenAI](#azure-openai)
  - [Mistral AI](#mistral-ai)
  - [Google Gemini](#google-gemini)
  - [HuggingFace](#huggingface)
  - [AWS Bedrock Mantle](#aws-bedrock-mantle)
  - [Vercel AI Gateway](#vercel-ai-gateway)
  - [looms server credential variables (`LOOM_LLM_*`)](#looms-server-credential-variables-loom_llm_)
- [Decision Layer](#decision-layer)
- [AWS Credentials](#aws-credentials)
- [Observability (Hawk)](#observability-hawk)
- [Observability (OTLP)](#observability-otlp)
- [Web Search Tools](#web-search-tools)
- [Docker Configuration](#docker-configuration)
- [TLS/ACME Configuration](#tlsacme-configuration)
- [Debug Flags](#debug-flags)
- [System Environment](#system-environment)

---

## Core Configuration

### LOOM_DATA_DIR
**Default:** `$HOME/.loom`
**Used in:** `pkg/config/paths.go`

Specifies the Loom data directory where configuration, databases, and other persistent data are stored.

- If relative path, converted to absolute
- Tilde (`~`) expansion supported
- Takes precedence over default `$HOME/.loom`
- `just clean` deletes the resolved data directory (after a confirmation prompt); default target is `$HOME/.loom` when unset

**Examples:**
```bash
export LOOM_DATA_DIR=/custom/loom        # Custom absolute path
export LOOM_DATA_DIR=~/my-loom           # Expands to /home/user/my-loom
export LOOM_DATA_DIR=relative/path       # Converted to absolute
```

**Directory Structure:**

Loom creates the following subdirectories within `$LOOM_DATA_DIR/`:

```
$LOOM_DATA_DIR/
├── looms.yaml              # Main configuration file
├── loom.db                 # SQLite database (sessions, artifacts, etc.)
├── agents/                 # Agent configuration files
├── workflows/              # Workflow definitions
├── patterns/               # Pattern library (installed via 'just install-patterns')
├── documentation/          # Loom documentation (installed via 'just install-docs')
├── examples/               # Example configurations
├── artifacts/              # User artifacts and agent outputs
├── scratchpad/             # Agent working directory
├── memory/                 # Agent memory databases
├── tool_results/           # Tool result cache
├── certs/                  # TLS certificates (Let's Encrypt)
└── scheduler.db            # Workflow scheduler database
```

**Migration from $LOOM_DATA_DIR:**

Existing installations using the default location will continue to work. To migrate to a custom location:

```bash
# Stop Loom server
# Move data directory
mv $LOOM_DATA_DIR /var/lib/loom

# Set environment variable (add to ~/.bashrc or ~/.zshrc)
export LOOM_DATA_DIR=/var/lib/loom

# Start Loom server
looms serve
```

**Docker/Container Usage:**

```bash
# Set LOOM_DATA_DIR to a mounted volume
docker run -e LOOM_DATA_DIR=/data/loom -v /host/loom-data:/data/loom loom:latest
```

### LOOM_BIN_DIR
**Default:** `$HOME/.local/bin`
**Used in:** `Justfile` (installation scripts only)
**Type:** Installation-time only (not used at runtime)

Specifies where Loom binaries are installed during `just install` and cleaned during `just clean`.

- Only affects installation scripts, not the running application
- The application never needs to know where its binary is installed
- NOT managed by viper or included in runtime configuration
- Tilde (`~`) expansion supported for interactive shells when exporting this variable
- `just clean` removes `loom`, `looms`, and `hawk` from this directory (after a confirmation prompt); literal `~/...` values from the environment are normalized to `$HOME/...` in the `Justfile` before removal

**Examples:**
```bash
# Install to custom location
export LOOM_BIN_DIR=/usr/local/bin
just install

# Install to user bin directory (default)
just install  # Uses $HOME/.local/bin

# Clean from custom location
export LOOM_BIN_DIR=/usr/local/bin
just clean
```

**Why not in viper?**
- `LOOM_DATA_DIR` is used **at runtime** by the application to find config/data
- `LOOM_BIN_DIR` is used **at installation time** by build scripts to copy binaries
- The running application never needs to know where its binary is installed

### LOOM_YOLO
**Default:** unset (YOLO itself defaults to on; see `LOOM_TOOLS_PERMISSIONS_YOLO`)
**Values:** `true`, `1`
**Used in:** `cmd/looms/config.go` (`setDefaults`)

Turns YOLO mode on, which bypasses all tool permission prompts for autonomous operation.
It only turns YOLO on, and it wins over the config file: `LOOM_YOLO=false` or `0` does
nothing. To turn YOLO off, use `LOOM_TOOLS_PERMISSIONS_YOLO=false` or
`tools.permissions.yolo: false`.

```bash
export LOOM_YOLO=true
# or
export LOOM_YOLO=1
```

⚠️ **Warning:** YOLO mode allows agents to execute tools without user approval. Use with caution.

### LOOM_TOOLS_PERMISSIONS_YOLO
**Default:** `true` (`viper.SetDefault("tools.permissions.yolo", true)`)
**Values:** `true`, `false`
**Used in:** `cmd/looms/config.go` (bound by viper `AutomaticEnv` from the `tools.permissions.yolo` key)

The environment form of `tools.permissions.yolo`. It overrides the config file. Unlike
`LOOM_YOLO`, it can turn YOLO off:

```bash
export LOOM_TOOLS_PERMISSIONS_YOLO=false
```

### LOOM_TOOLS_LUA_ENABLED
**Default:** `false`
**Values:** `true`, `false`
**Used in:** `cmd/looms/lua_tools.go` (`LuaToolsConfig.Enabled`, bound by viper `AutomaticEnv` from the `tools.lua.enabled` key)

The environment form of `tools.lua.enabled`, the server switch for the `run_lua` tool.
When it is false, `run_lua` is never registered, even on agents that list it in
`tools.builtin`. When it is true, an agent also needs `run_lua` in `tools.builtin` and an
admission guard (`tools.hooks` or `tools.permissions`). Under the default YOLO checker
with no `tools.hooks` bindings, serve logs a startup warning that every tool call a
script makes is allowed without a check. See
[Lua script API](docs/reference/lua-script-api.md#enabling-it).

```bash
export LOOM_TOOLS_LUA_ENABLED=true
```

### LOOM_DB_KEY
**Used in:** `pkg/agent/db_config.go`

Encryption key for database encryption (if enabled). Optional - only needed if database encryption is configured.

```bash
export LOOM_DB_KEY=your-encryption-key
```

### LOOM_TOOL_CACHE_DIR
**Used in:** `pkg/storage/persistent_store.go`

Directory for caching tool results and artifacts. If not set, uses system temp directory.

```bash
export LOOM_TOOL_CACHE_DIR=/path/to/cache
```

### LOOM_SHELL_PASS_ENV
**Default:** empty (no variables passed)
**Format:** comma-separated variable names, exact (case-sensitive) match; blanks and surrounding spaces are ignored
**Used in:** `pkg/shuttle/builtin/shell_execute.go` (`PassEnvVar`)

The `shell_execute` tool withholds server environment variables whose names look like credentials (`GH_TOKEN`, `AWS_ACCESS_KEY_ID`, `AWS_SESSION_TOKEN`, `NPM_TOKEN`, `LOOM_OTLP_HEADERS`, ...) and variables whose value is a URL with a password. The full pattern list is in [docs/architecture/artifacts.md](docs/architecture/artifacts.md). A command that needs one of them, such as `gh` or `aws`, reports that it is not logged in. `LOOM_SHELL_PASS_ENV` re-allows the named server variables:

```bash
export LOOM_SHELL_PASS_ENV=GH_TOKEN,AWS_ACCESS_KEY_ID,AWS_SECRET_ACCESS_KEY,AWS_SESSION_TOKEN
```

The value is read when the tool is created (at server start), so changing it needs a restart. It applies only to the inherited server environment; a call's own `env` parameter is filtered regardless. Programs embedding Loom can call `ShellExecuteTool.SetPassEnv` instead.

Each call logs the names it withheld (never the values) at Debug level, with the session ID, as `shell_execute withheld credential-like server environment variables from the command`.

It applies to bash mode only. In jailed mode (`tools.shell_execute.mode: jailed`) a command's environment is built from scratch and no server variable reaches it, so this setting has no effect there.

### LOOM_SHELLJAIL_CHILD
**Internal. Do not set.**
**Used in:** `pkg/shelljail/spec.go` (`MarkerEnv`), `pkg/shelljail/child.go` (`Main`)

Jailed `shell_execute` runs each command in a child process: the server re-executes its own binary with `LOOM_SHELLJAIL_CHILD=1` and only a few other variables, and sends the command spec on stdin. `shelljail.Main()`, which `looms` calls first in `main()`, sees the value `1` and runs the jailed interpreter instead of the server, then exits. Any other value, or none, starts the binary normally.

Operators must not set it. With `LOOM_SHELLJAIL_CHILD=1` in its environment, `looms` does not start as a server: it waits for a jail spec on stdin and exits with status 125 when none arrives.

---

## LLM Providers

### Anthropic

#### ANTHROPIC_API_KEY
**Required for:** Anthropic provider
**Used in:** `cmd/looms/cmd_serve.go`, `pkg/llm/factory/factory.go`, `pkg/agent/registry.go`

API key for Anthropic Claude models.

```bash
export ANTHROPIC_API_KEY=sk-ant-...
```

**Alternative:** Store in system keyring using:
```bash
looms config set-key anthropic_api_key
```

#### ANTHROPIC_DEFAULT_MODEL
**Default:** `claude-sonnet-4-5-20250929`
**Used in:** `pkg/llm/anthropic/client.go`

Override default Anthropic model.

```bash
export ANTHROPIC_DEFAULT_MODEL=claude-opus-4-5-20250929
```

#### ANTHROPIC_API_ENDPOINT
**Default:** Anthropic production API
**Used in:** `pkg/llm/anthropic/client.go`

Custom API endpoint for Anthropic (for proxies or testing).

```bash
export ANTHROPIC_API_ENDPOINT=https://custom-proxy.example.com
```

---

### AWS Bedrock

#### AWS_BEDROCK_MODEL_ID
**Default:** `us.anthropic.claude-sonnet-4-5-20250929-v1:0`
**Used in:** `pkg/llm/bedrock/client.go`

Bedrock model ID. Alternative to `LOOM_LLM_BEDROCK_MODEL_ID`.

```bash
export AWS_BEDROCK_MODEL_ID=anthropic.claude-sonnet-4-5-v2:0
```

#### LOOM_LLM_BEDROCK_MODEL_ID
**Default:** `us.anthropic.claude-sonnet-4-5-20250929-v1:0`
**Used in:** `pkg/llm/bedrock/client.go`

Loom-specific Bedrock model ID (takes precedence over `AWS_BEDROCK_MODEL_ID`).

#### LOOM_LLM_BEDROCK_REGION
**Default:** `us-west-2`
**Used in:** `pkg/llm/bedrock/client.go`

AWS region for Bedrock service. Takes precedence over `AWS_DEFAULT_REGION`.

```bash
export LOOM_LLM_BEDROCK_REGION=us-east-1
```

#### AWS_BEARER_TOKEN_BEDROCK
**Default:** None (disabled)
**Used in:** AWS SDK `bedrockruntime` client (auto-detected at initialization)
**Available since:** `bedrockruntime v1.35.0` (Loom ships `v1.50.4`)

Bearer token for Bedrock authentication via AWS IAM Identity Center (formerly AWS SSO). When set, bypasses SigV4 signing entirely — no `AWS_ACCESS_KEY_ID`, `AWS_SECRET_ACCESS_KEY`, `AWS_PROFILE`, or IAM role is needed.

```bash
export AWS_BEARER_TOKEN_BEDROCK="your-bearer-token"
```

**How it works:**
- The AWS SDK's `resolveEnvBearerToken()` function reads this env var during client initialization
- Sets `AuthSchemePreference` to `httpBearerAuth`, which takes priority over SigV4
- Region and model ID defaults still apply (`us-west-2`, `us.anthropic.claude-sonnet-4-5-20250929-v1:0`)

**Limitations:**
- Static token only — no automatic refresh/rotation from the env var path
- For rotating tokens, use IAM roles or AWS profiles with SSO

See [AWS Credentials](#aws-credentials) section for other authentication environment variables.

---

### Ollama

#### OLLAMA_ENDPOINT
**Default:** `http://localhost:11434`
**Used in:** `pkg/llm/factory/factory.go`, `pkg/agent/registry.go`

Ollama service endpoint. Alternative to `LOOM_LLM_OLLAMA_ENDPOINT`.

```bash
export OLLAMA_ENDPOINT=http://192.168.1.100:11434
```

#### OLLAMA_BASE_URL
**Default:** `http://localhost:11434`
**Used in:** `pkg/builder/builder.go`

Standard Ollama environment variable. Used if `LOOM_LLM_OLLAMA_ENDPOINT` not set.

#### LOOM_LLM_OLLAMA_ENDPOINT
**Used in:** `pkg/builder/builder.go`

Loom-specific Ollama endpoint (takes precedence over `OLLAMA_BASE_URL`).

#### LOOM_LLM_OLLAMA_MODEL
**Default:** `llama3.1:8b`
**Used in:** `pkg/builder/builder.go`

Ollama model to use.

```bash
export LOOM_LLM_OLLAMA_MODEL=llama3.1:70b
```

---

### OpenAI

#### OPENAI_API_KEY
**Required for:** OpenAI provider
**Used in:** `cmd/looms/cmd_serve.go`, `pkg/llm/factory/factory.go`, `pkg/agent/registry.go`

OpenAI API key.

```bash
export OPENAI_API_KEY=sk-...
```

**Alternative:** Store in keyring:
```bash
looms config set-key openai_api_key
```

#### OPENAI_DEFAULT_MODEL
**Default:** `gpt-4.1`
**Used in:** `pkg/llm/openai/client.go`

Default OpenAI model. Alternative to `LOOM_LLM_OPENAI_MODEL`.

```bash
export OPENAI_DEFAULT_MODEL=gpt-4o
```

#### LOOM_LLM_OPENAI_MODEL
**Used in:** `pkg/llm/openai/client.go`, `pkg/builder/builder.go`

Loom-specific OpenAI model (takes precedence).

#### OPENAI_API_ENDPOINT
**Used in:** `pkg/llm/openai/client.go`

Custom OpenAI API endpoint (for proxies or compatible APIs).

```bash
export OPENAI_API_ENDPOINT=https://api.openai.com/v1
```

#### LOOM_LLM_OPENAI_ENDPOINT
**Used in:** `pkg/llm/openai/client.go`

Loom-specific OpenAI endpoint (takes precedence).

---

### Azure OpenAI

#### AZURE_OPENAI_ENDPOINT
**Required for:** Azure OpenAI provider
**Used in:** `pkg/llm/factory/factory.go`, `pkg/agent/registry.go`

Azure OpenAI service endpoint.

```bash
export AZURE_OPENAI_ENDPOINT=https://your-resource.openai.azure.com
```

#### AZURE_OPENAI_DEPLOYMENT_ID
**Required for:** Azure OpenAI provider
**Used in:** `pkg/llm/factory/factory.go`

Azure OpenAI deployment ID.

```bash
export AZURE_OPENAI_DEPLOYMENT_ID=gpt-4o-deployment
```

#### AZURE_OPENAI_API_KEY
**Used in:** `pkg/llm/factory/factory.go`, `pkg/agent/registry.go`

Azure OpenAI API key (alternative to Entra token).

```bash
export AZURE_OPENAI_API_KEY=your-key
```

**Alternative:** Store in keyring:
```bash
looms config set-key azure_openai_api_key
```

#### AZURE_OPENAI_ENTRA_TOKEN
**Used in:** `pkg/llm/factory/factory.go`

Azure Entra ID token (alternative to API key).

```bash
export AZURE_OPENAI_ENTRA_TOKEN=your-token
```

---

### Mistral AI

#### MISTRAL_API_KEY
**Required for:** Mistral provider
**Used in:** `pkg/llm/factory/factory.go`, `pkg/agent/registry.go`

Mistral AI API key.

```bash
export MISTRAL_API_KEY=your-key
```

**Alternative:** Store in keyring:
```bash
looms config set-key mistral_api_key
```

---

### Google Gemini

#### GEMINI_API_KEY
**Required for:** Gemini provider
**Used in:** `pkg/llm/factory/factory.go`, `pkg/agent/registry.go`

Google Gemini API key.

```bash
export GEMINI_API_KEY=your-key
```

**Alternative:** Store in keyring:
```bash
looms config set-key gemini_api_key
```

---

### HuggingFace

#### HUGGINGFACE_API_KEY
**Used in:** `pkg/agent/registry.go`, `cmd/looms/cmd_serve.go` (server default LLM, agent YAML LLMs, runtime-created agents)

HuggingFace API token, checked before `HUGGINGFACE_TOKEN`.

#### HUGGINGFACE_TOKEN
**Required for:** HuggingFace provider
**Used in:** `pkg/llm/factory/factory.go`, `pkg/agent/registry.go`

HuggingFace API token.

```bash
export HUGGINGFACE_TOKEN=hf_...
```

**Alternative:** Store in keyring:
```bash
looms config set-key huggingface_token
```

---

### AWS Bedrock Mantle

#### BEDROCK_MANTLE_REGION
**Used in:** `pkg/agent/registry.go`, `pkg/llm/factory/factory.go`, `pkg/builder/builder.go`, `cmd/loom-standalone/main.go`, `cmd/looms/cmd_serve.go` (agent YAML LLMs)

Region of the `bedrock-mantle` endpoint. Falls back to `AWS_REGION`.

#### BEDROCK_MANTLE_ENDPOINT
**Used in:** `pkg/agent/registry.go`, `pkg/llm/factory/factory.go`, `cmd/looms/cmd_serve.go`

Base URL override (PrivateLink, tests). Empty = `https://bedrock-mantle.<region>.api.aws`.

#### BEDROCK_MANTLE_API_KEY
**Used in:** `pkg/agent/registry.go`, `pkg/llm/factory/factory.go`, `pkg/builder/builder.go`, `cmd/loom-standalone/main.go`, `cmd/looms/cmd_serve.go`

Bedrock API key, sent as a bearer credential. Empty = every request is SigV4-signed from the AWS credential chain. Keyring: `looms config set-key bedrock_mantle_api_key`.

#### LOOM_LLM_BEDROCK_MANTLE_MODEL
**Used in:** `pkg/builder/builder.go` (`WithBedrockMantleLLM`); in `looms` it is the viper override of `llm.bedrock_mantle_model`

Mantle model id. Default `anthropic.claude-haiku-4-5`.

---

### Vercel AI Gateway

See `docs/reference/llm-vercel-ai-gateway.md`.

#### LOOM_LLM_VERCEL_GATEWAY_API_KEY
**Used in:** `pkg/llm/vercelgateway/client.go` (`ResolveAPIKey`), every path that builds a `vercel-ai-gateway` client; in `looms` also the viper override of `llm.vercel_gateway_api_key`

Gateway API key. Checked before `AI_GATEWAY_API_KEY`. Keyring: `looms config set-key vercel_gateway_api_key`.

#### AI_GATEWAY_API_KEY
**Used in:** `pkg/llm/vercelgateway/client.go` (`ResolveAPIKey`), `pkg/decision/jev/config.go`

Vercel's own key variable. Used as the `vercel-ai-gateway` LLM credential when neither the config/keyring nor `LOOM_LLM_VERCEL_GATEWAY_API_KEY` sets one, and by the Jev decision provider (see [Decision Layer](#decision-layer)).

#### VERCEL_OIDC_TOKEN
**Used in:** `pkg/llm/vercelgateway/oidc.go`

Vercel OIDC token, used when `llm.vercel_gateway_oidc: true` and no token file is set. Read again on every request (Vercel rotates it). Never sent together with an API key.

#### VERCEL_AI_GATEWAY_ENDPOINT
**Used in:** `pkg/agent/registry.go`, `pkg/builder/builder.go`, `cmd/loom-standalone/main.go`, `cmd/loom/decision.go`

Gateway base URL for the paths that have no `looms.yaml` (`llm.vercel_gateway_endpoint` is the `looms` setting). Empty = `https://ai-gateway.vercel.sh`. Must be https, except a loopback host.

#### LOOM_LLM_VERCEL_GATEWAY_MODEL, LOOM_LLM_VERCEL_GATEWAY_ENDPOINT
**Used in:** `cmd/looms/config.go`

viper overrides of `llm.vercel_gateway_model` and `llm.vercel_gateway_endpoint`.

---

### looms server credential variables (`LOOM_LLM_*`)

**Used in:** `cmd/looms/config.go` (`setDefaults`, `stringToStringMapHook`, `loadSecretsFromKeyring`)

`looms` maps every config key to `LOOM_` + the key in upper case with dots replaced by underscores (`llm.bedrock_bearer_token` becomes `LOOM_LLM_BEDROCK_BEARER_TOKEN`). The variables below set the `llm.*` credential and endpoint keys of `looms serve`. They are separate from the provider-native variables above (`ANTHROPIC_API_KEY`, `AWS_BEARER_TOKEN_BEDROCK`, ...), which the provider clients and SDKs read on their own.

**Credentials** (keyring key in brackets; `looms config set-key <key>` stores it):

| Variable | Config key | Keyring key |
|---|---|---|
| `LOOM_LLM_ANTHROPIC_API_KEY` | `llm.anthropic_api_key` | `anthropic_api_key` |
| `LOOM_LLM_BEDROCK_ACCESS_KEY_ID` | `llm.bedrock_access_key_id` | `bedrock_access_key_id` |
| `LOOM_LLM_BEDROCK_SECRET_ACCESS_KEY` | `llm.bedrock_secret_access_key` | `bedrock_secret_access_key` |
| `LOOM_LLM_BEDROCK_SESSION_TOKEN` | `llm.bedrock_session_token` | `bedrock_session_token` |
| `LOOM_LLM_BEDROCK_BEARER_TOKEN` | `llm.bedrock_bearer_token` | `bedrock_bearer_token` |
| `LOOM_LLM_OPENAI_API_KEY` | `llm.openai_api_key` | `openai_api_key` |
| `LOOM_LLM_AZURE_OPENAI_API_KEY` | `llm.azure_openai_api_key` | `azure_openai_api_key` |
| `LOOM_LLM_AZURE_OPENAI_ENTRA_TOKEN` | `llm.azure_openai_entra_token` | `azure_openai_entra_token` |
| `LOOM_LLM_MISTRAL_API_KEY` | `llm.mistral_api_key` | `mistral_api_key` |
| `LOOM_LLM_GEMINI_API_KEY` | `llm.gemini_api_key` | `gemini_api_key` |
| `LOOM_LLM_HUGGINGFACE_TOKEN` | `llm.huggingface_token` | `huggingface_token` |
| `LOOM_LLM_LITELLM_API_KEY` | `llm.litellm_api_key` | none |

**Endpoints and other non-secret keys:**

| Variable | Config key | Accepts |
|---|---|---|
| `LOOM_LLM_BEDROCK_PROFILE` | `llm.bedrock_profile` | an AWS profile name |
| `LOOM_LLM_LITELLM_ENDPOINT` | `llm.litellm_endpoint` | the LiteLLM gateway URL |
| `LOOM_LLM_LITELLM_MODEL` | `llm.litellm_model` | the gateway model name |
| `LOOM_LLM_LITELLM_EXTRA_HEADERS` | `llm.litellm_extra_headers` | see below |

**Precedence:** explicit flag > environment variable > config file > keyring. The keyring is read only for a credential that is still empty after the others are loaded, so an exported `LOOM_LLM_*` variable wins over a keyring entry for the same key.

#### LOOM_LLM_LITELLM_EXTRA_HEADERS

Extra HTTP headers sent with every LiteLLM request. Two formats are accepted:

```bash
# Comma-separated key=value pairs, split on the first '=' (values may contain '=')
export LOOM_LLM_LITELLM_EXTRA_HEADERS='X-Team=research,X-Trace=abc'

# A JSON object of strings (use this when a value contains a comma)
export LOOM_LLM_LITELLM_EXTRA_HEADERS='{"X-Team":"a,b","X-Trace":"abc"}'
```

An empty value means no headers. When the variable is set it replaces `llm.litellm_extra_headers` from the config file; the two are not merged.

**A malformed value stops `looms serve` at startup** (for example `Authorization: Bearer ...`, with a colon instead of `=`). The error reads `failed to unmarshal config (check LOOM_LLM_LITELLM_EXTRA_HEADERS)` and names the config key and the entry's position (`entry 1 of 1 is not key=value`), or the byte offset of a JSON syntax error. It never includes the value or any part of it, because header values are often credentials.

---

## Decision Layer

Settings for the typed decision layer (`pkg/decision`, shadow by default and live per site with a band; see `docs/architecture/decision-layer.md`). They matter only for an agent or a `JUDGE_TYPE_DECISION` judge whose `decision:` block has `provider: jev`, and for `loom decision replay --decider jev` and `loom decision ask --decider jev`. Agent YAML can set neither the credential nor the endpoint.

### LOOM_DECISION_BASE_URL
**Used in:** `cmd/looms/config.go` (binds `decision.base_url` in `looms.yaml`), `pkg/decision/jev/config.go`

Server-level decider endpoint, installed by every `looms` command when its config loads. It takes precedence over `TYPESAFE_BASE_URL`. Must be an `https` URL; plain `http` is refused unless the host is loopback and `LOOM_DECISION_ALLOW_INSECURE_HTTP` is true. A refused value is fatal for `looms serve` (config validation); other `looms` commands print a warning, leave the endpoint unset and fall back to `TYPESAFE_BASE_URL` or the provider default. `loom decision replay` and `loom decision ask` do not read it; use their `--base-url` flag.

```bash
export LOOM_DECISION_BASE_URL=https://ai-gateway.vercel.sh/typesafe
```

### LOOM_DECISION_ALLOW_INSECURE_HTTP
**Used in:** `cmd/looms/config.go` (binds `decision.allow_insecure_http`)
**Default:** `false`

Allows an `http://` `LOOM_DECISION_BASE_URL` on a loopback host (a local proxy or mock decider). Non-loopback `http` is refused even when set. The `loom decision replay` and `loom decision ask` equivalent is `--allow-insecure-http`.

```bash
export LOOM_DECISION_BASE_URL=http://127.0.0.1:4000
export LOOM_DECISION_ALLOW_INSECURE_HTTP=true
```

### TYPESAFE_BASE_URL
**Used in:** `pkg/decision/jev/config.go`

Decider endpoint when neither `decision.base_url` / `LOOM_DECISION_BASE_URL` (looms) nor `--base-url` (loom CLI) is set. Same `https` rule. With none of them set, the endpoint is `https://api.typesafe.ai`, or `https://ai-gateway.vercel.sh/typesafe` when the only key present is `AI_GATEWAY_API_KEY`.

### TYPESAFE_API_KEY
**Used in:** `pkg/decision/jev/config.go`

TypeSafe API key. Consulted first. Sent as `Authorization: Bearer <key>` to the resolved endpoint.

```bash
export TYPESAFE_API_KEY=your-key
```

### AI_GATEWAY_API_KEY
**Used in:** `pkg/decision/jev/config.go` (also the `vercel-ai-gateway` LLM credential; see [Vercel AI Gateway](#vercel-ai-gateway))

Vercel AI Gateway key, consulted when `TYPESAFE_API_KEY` is unset. When no endpoint is configured it also selects the gateway URL; the gateway serves Jev only as `typesafe-ai/jev`, a floating alias, so the agent's `decision.model` must be that id (or empty) with `allow_alias: true`.

### JEV_API_KEY
**Used in:** `pkg/decision/jev/config.go`

Alias some community tooling uses, consulted last, after `TYPESAFE_API_KEY` and `AI_GATEWAY_API_KEY`. It does not change the endpoint.

With none of the three keys set, `provider: jev` is disabled for the agent with a logged warning (agent construction does not fail).

---

## AWS Credentials

These environment variables are used for AWS Bedrock authentication and other AWS services.

### AWS_BEARER_TOKEN_BEDROCK
**Default:** None (disabled)
**Used in:** AWS SDK `bedrockruntime` client (auto-detected at initialization)

Bearer token for Bedrock authentication. When set, bypasses SigV4 signing — no other AWS credential env vars are needed. See [AWS Bedrock](#aws-bedrock) section for details.

```bash
export AWS_BEARER_TOKEN_BEDROCK="your-bearer-token"
```

### AWS_REGION
**Used in:** `pkg/llm/factory/factory.go`, `pkg/agent/registry.go`

AWS region for services. Alternative to `AWS_DEFAULT_REGION`.

```bash
export AWS_REGION=us-east-1
```

### AWS_DEFAULT_REGION
**Default:** `us-west-2`
**Used in:** `pkg/llm/bedrock/client.go`, `pkg/agent/semantic_search_conversation_test.go`

Default AWS region (used if `AWS_REGION` not set).

```bash
export AWS_DEFAULT_REGION=us-west-2
```

### AWS_ACCESS_KEY_ID
**Used in:** `pkg/agent/semantic_search_conversation_test.go`

AWS access key ID for authentication.

```bash
export AWS_ACCESS_KEY_ID=your-access-key-id
```

⚠️ **Security Note:** Prefer using AWS profiles or IAM roles over explicit credentials.

### AWS_SECRET_ACCESS_KEY
**Used in:** `pkg/agent/semantic_search_conversation_test.go`

AWS secret access key for authentication.

```bash
export AWS_SECRET_ACCESS_KEY=your-secret-access-key
```

⚠️ **Security Note:** Never commit this to version control. Use keyring or AWS profiles.

### AWS_SESSION_TOKEN
**Used in:** `pkg/agent/semantic_search_conversation_test.go`

AWS session token for temporary credentials.

```bash
export AWS_SESSION_TOKEN=your-session-token
```

### AWS_PROFILE
**Used in:** `pkg/agent/registry.go`, `pkg/agent/semantic_search_conversation_test.go`

AWS credentials profile name from `~/.aws/credentials`.

```bash
export AWS_PROFILE=bedrock
```

**Recommended:** Use profiles instead of explicit credentials:
```bash
aws configure --profile bedrock
export AWS_PROFILE=bedrock
```

---

## Observability (Hawk)

### HAWK_URL
**Used in:** `pkg/observability/auto_select.go`

Hawk service URL for observability tracing.

```bash
export HAWK_URL=https://hawk.example.com
```

Alternative name for `HAWK_ENDPOINT`.

### HAWK_ENDPOINT
**Used in:** `pkg/evals/hawk_export.go`, `pkg/observability/hawk_judge_exporter.go`

Hawk service endpoint URL.

```bash
export HAWK_ENDPOINT=https://hawk.example.com
```

### HAWK_API_KEY
**Used in:** `pkg/observability/auto_select.go`, `pkg/evals/hawk_export.go`

API key for Hawk service authentication.

```bash
export HAWK_API_KEY=your-hawk-key
```

**Alternative:** Store in keyring:
```bash
looms config set-key hawk_api_key
```

### LOOM_TRACER_MODE
**Default:** `auto`
**Values:** `auto`, `service`, `embedded`, `otel`, `none`
**Used in:** `pkg/builder/builder.go`, `pkg/observability/auto_select.go`

Controls which tracer implementation to use:
- `auto`: Automatically select based on environment (OTLP endpoint takes priority, then Hawk service, then embedded)
- `service`: Use Hawk service (gRPC)
- `embedded`: Use embedded storage (memory or SQLite)
- `otel`: Export spans via OTLP HTTP to any compatible backend (Jaeger, Grafana Tempo, Opik, Honeycomb, Datadog, etc.)
- `none`: Disable tracing

```bash
export LOOM_TRACER_MODE=embedded
```

### LOOM_TRACER_PREFER_EMBEDDED
**Default:** `true`
**Values:** `true`, `false`
**Used in:** `pkg/builder/builder.go`

When `LOOM_TRACER_MODE=auto`, prefer embedded tracer over service if both available.

```bash
export LOOM_TRACER_PREFER_EMBEDDED=false
```

### LOOM_EMBEDDED_STORAGE
**Default:** `memory`
**Values:** `memory`, `sqlite`
**Used in:** `pkg/builder/builder.go`

Storage backend for embedded tracer.

```bash
export LOOM_EMBEDDED_STORAGE=sqlite
```

### LOOM_EMBEDDED_SQLITE_PATH
**Required when:** `LOOM_EMBEDDED_STORAGE=sqlite`
**Used in:** `pkg/observability/auto_select.go`

Path to SQLite database for embedded tracer.

```bash
export LOOM_EMBEDDED_SQLITE_PATH=/path/to/traces.db
```

---

## Observability (OTLP)

Loom supports exporting traces to any **OpenTelemetry Protocol (OTLP) HTTP**-compatible backend (Jaeger, Grafana Tempo, Opik, Honeycomb, Datadog, OTLP Collector, etc.).

Set `LOOM_TRACER_MODE=otel` (or leave `auto` and set the endpoint — OTLP takes priority in `auto` mode).

### OTEL_EXPORTER_OTLP_TRACES_ENDPOINT
**Used in:** `pkg/observability/otel_config.go`, `pkg/observability/auto_select.go`

Full OTLP HTTP URL including path. Standard OTel env var — checked first before `LOOM_OTLP_ENDPOINT`.

```bash
# Jaeger
export OTEL_EXPORTER_OTLP_TRACES_ENDPOINT=http://localhost:4318/v1/traces
# Grafana Tempo
export OTEL_EXPORTER_OTLP_TRACES_ENDPOINT=https://tempo.example.com/otlp/v1/traces
# Opik (local)
export OTEL_EXPORTER_OTLP_TRACES_ENDPOINT=http://localhost:5173/api/v1/private/otel/v1/traces
```

### LOOM_OTLP_ENDPOINT
**Used in:** `pkg/observability/otel_config.go`, `pkg/observability/auto_select.go`

Loom-specific fallback for the OTLP HTTP endpoint. Used when `OTEL_EXPORTER_OTLP_TRACES_ENDPOINT` is not set.

```bash
export LOOM_OTLP_ENDPOINT=http://localhost:4318/v1/traces
```

### OTEL_EXPORTER_OTLP_TRACES_HEADERS
**Used in:** `pkg/observability/otel_config.go`, `pkg/observability/auto_select.go`

HTTP headers sent with every OTLP export request. Standard OTel env var — checked first before `LOOM_OTLP_HEADERS`.

**Format:** Comma-separated `key=value` pairs.

```bash
# Bearer token auth (Honeycomb, Grafana Cloud, etc.)
export OTEL_EXPORTER_OTLP_TRACES_HEADERS="Authorization=Bearer my-api-key"
# Multiple headers
export OTEL_EXPORTER_OTLP_TRACES_HEADERS="Authorization=Bearer my-key,x-project-id=my-project"
```

### LOOM_OTLP_HEADERS
**Used in:** `pkg/observability/otel_config.go`, `pkg/observability/auto_select.go`

Loom-specific fallback for OTLP headers. Used when `OTEL_EXPORTER_OTLP_TRACES_HEADERS` is not set. Same `key=value,key2=value2` format.

```bash
export LOOM_OTLP_HEADERS="Authorization=Bearer my-api-key"
```

### LOOM_OTLP_INSECURE
**Default:** `false`
**Values:** `true`, `false`
**Used in:** `pkg/observability/otel_config.go`, `pkg/observability/auto_select.go`

Forces plain HTTP transport for the OTLP exporter (uses `http://` even if the endpoint URL specifies `https://`). This is implemented via `otlptracehttp.WithInsecure()` which **forces plaintext** — it does **not** disable TLS certificate verification for existing `https://` connections. Use only for local development against collectors that listen on plain HTTP (e.g. Jaeger or Opik on localhost).

For `https://` endpoints with self-signed certificates, configure the collector to use a trusted certificate instead.

```bash
export LOOM_OTLP_INSECURE=true
```

⚠️ **Warning:** Never set this in production — spans are transmitted without encryption.

### OTEL_SERVICE_NAME
**Used in:** `pkg/observability/otel_config.go`, `pkg/observability/auto_select.go`

Sets the `service.name` resource attribute on all exported spans. Standard OTel env var.

```bash
export OTEL_SERVICE_NAME=my-loom-agent
```

### OTEL_SERVICE_VERSION
**Used in:** `pkg/observability/otel_config.go`

Sets the `service.version` resource attribute on all exported spans. Standard OTel env var.

```bash
export OTEL_SERVICE_VERSION=1.3.0
```

### Quick-Start Examples

**Jaeger (local, no auth):**
```bash
export LOOM_TRACER_MODE=otel
export OTEL_EXPORTER_OTLP_TRACES_ENDPOINT=http://localhost:4318/v1/traces
export LOOM_OTLP_INSECURE=true
export OTEL_SERVICE_NAME=my-agent
```

**Grafana Cloud (with bearer token):**
```bash
export LOOM_TRACER_MODE=otel
export OTEL_EXPORTER_OTLP_TRACES_ENDPOINT=https://otlp-gateway-prod-us-central-0.grafana.net/otlp/v1/traces
export OTEL_EXPORTER_OTLP_TRACES_HEADERS="Authorization=Bearer <instance-id>:<api-key>"
export OTEL_SERVICE_NAME=my-agent
```

**Auto-select OTLP (no explicit mode needed):**
```bash
# Setting the endpoint is enough — auto mode selects OTLP first
export OTEL_EXPORTER_OTLP_TRACES_ENDPOINT=http://localhost:4318/v1/traces
export OTEL_SERVICE_NAME=my-agent
```

---

## Web Search Tools

`looms serve` also reads the web-search keys from `LOOM_TOOLS_WEB_SEARCH_KEENABLE_API_KEY`, `LOOM_TOOLS_WEB_SEARCH_BRAVE_API_KEY`, `LOOM_TOOLS_WEB_SEARCH_TAVILY_API_KEY` and `LOOM_TOOLS_WEB_SEARCH_SERPAPI_KEY` (config keys `tools.web_search.keenable_api_key`, `tools.web_search.brave_api_key`, `tools.web_search.tavily_api_key`, `tools.web_search.serpapi_key`; keyring keys `keenable_api_key`, `brave_search_api_key`, `tavily_api_key`, `serpapi_key`). The same precedence applies: an exported variable wins over the keyring. When one of them is set, `looms serve` exports it to the tool as `KEENABLE_API_KEY`, `BRAVE_API_KEY`, `TAVILY_API_KEY` or `SERPAPI_KEY`, replacing any value already in that variable.

### LOOM_WEB_SEARCH_ONLY_PROVIDER
**Used in:** `pkg/shuttle/builtin/web_search.go`

The one provider `web_search` may use: `keenable`, `brave`, `tavily`, `serpapi` or `duckduckgo`. When set, the `provider` and `api_key` the model passes are ignored, API keys for other providers do not switch away from the pinned provider, and a missing key suggests no other provider, so search words go only to the company named. An unknown name is refused (`INVALID_PROVIDER`). `looms serve` sets it from the config key `tools.web_search.only_provider`; a library embedding sets the variable itself. Unset (the default): the model may pass `provider`, or omit it to use `tools.web_search.default_provider` (see `LOOM_WEB_SEARCH_DEFAULT_PROVIDER`; otherwise `tavily`). Setting `KEENABLE_API_KEY` alone does not select Keenable. With `TAVILY_API_KEY` set and no `only_provider`, non-Tavily provider choices are switched to Tavily except an explicit `provider: keenable`.

```yaml
tools:
  web_search:
    only_provider: brave
```

### LOOM_WEB_SEARCH_DEFAULT_PROVIDER
**Used in:** `pkg/shuttle/builtin/web_search.go`

Default provider when the model omits `provider`. `looms serve` sets it from `tools.web_search.default_provider` (default in config: `tavily`). A library embedding sets the variable itself.

```yaml
tools:
  web_search:
    default_provider: keenable  # keenable, tavily, brave, serpapi, duckduckgo
```

### KEENABLE_API_KEY
**Used in:** `pkg/shuttle/builtin/web_search.go`

Keenable Search API key (100,000 requests/month free tier). Use with `provider: keenable`, or set `LOOM_WEB_SEARCH_ONLY_PROVIDER=keenable` to pin Keenable as the only provider.

```bash
export KEENABLE_API_KEY=...
```

**Alternative:** Store in keyring:
```bash
looms config set-key keenable_api_key
```

### TAVILY_API_KEY
**Used in:** `pkg/shuttle/builtin/web_search.go`

Tavily AI Search API key (1000 searches/month free tier). When set and `LOOM_WEB_SEARCH_ONLY_PROVIDER` is unset, the tool switches non-Tavily provider choices to Tavily, except an explicit `provider: keenable`.

```bash
export TAVILY_API_KEY=tvly-...
```

**Alternative:** Store in keyring:
```bash
looms config set-key tavily_api_key
```

### BRAVE_API_KEY
**Used in:** `pkg/shuttle/builtin/web_search.go`

Brave Search API key (2000 searches/month free tier). Alternative to `BRAVE_SEARCH_API_KEY`.

```bash
export BRAVE_API_KEY=BSA...
```

### BRAVE_SEARCH_API_KEY
**Used in:** `pkg/shuttle/builtin/web_search.go`

Alternative name for Brave Search API key.

**Alternative:** Store in keyring:
```bash
looms config set-key brave_search_api_key
```

### SERPAPI_KEY
**Used in:** `pkg/shuttle/builtin/web_search.go`

SerpAPI key. Alternative to `SERPAPI_API_KEY`.

```bash
export SERPAPI_KEY=your-key
```

### SERPAPI_API_KEY
**Used in:** `pkg/shuttle/builtin/web_search.go`

Alternative name for SerpAPI key.

**Alternative:** Store in keyring:
```bash
looms config set-key serpapi_key
```

### LOOM_WEB_SEARCH_TIMEOUT_SECONDS
**Default:** `30`
**Used in:** `pkg/shuttle/builtin/web_search.go`

HTTP timeout for web search requests (in seconds).

```bash
export LOOM_WEB_SEARCH_TIMEOUT_SECONDS=60
```

### LOOM_WEB_SEARCH_KEENABLE_ENDPOINT
**Default:** `https://api.keenable.ai/v1/search`
**Used in:** `pkg/shuttle/builtin/web_search.go`

Custom Keenable Search API endpoint.

### LOOM_WEB_SEARCH_BRAVE_ENDPOINT
**Default:** `https://api.search.brave.com/res/v1/web/search`
**Used in:** `pkg/shuttle/builtin/web_search.go`

Custom Brave Search API endpoint.

### LOOM_WEB_SEARCH_TAVILY_ENDPOINT
**Default:** `https://api.tavily.com/search`
**Used in:** `pkg/shuttle/builtin/web_search.go`

Custom Tavily API endpoint.

### LOOM_WEB_SEARCH_SERPAPI_ENDPOINT
**Default:** `https://serpapi.com/search`
**Used in:** `pkg/shuttle/builtin/web_search.go`

Custom SerpAPI endpoint.

### LOOM_WEB_SEARCH_DUCKDUCKGO_ENDPOINT
**Default:** `https://api.duckduckgo.com/`
**Used in:** `pkg/shuttle/builtin/web_search.go`

Custom DuckDuckGo API endpoint.

---

## Docker Configuration

### DOCKER_HOST
**Used in:** `pkg/docker/scheduler.go`

Docker daemon host. Supports Unix sockets and TCP.

```bash
export DOCKER_HOST=unix:///var/run/docker.sock
# or
export DOCKER_HOST=tcp://localhost:2375
```

**Auto-detection:** If not set, Loom tries:
- macOS: `$HOME/.orbstack/run/docker.sock`, `$HOME/.docker/run/docker.sock`, `/var/run/docker.sock`
- Linux: `/var/run/docker.sock`

### LOOM_DOCKER_SOCKET_PATHS
**Used in:** `pkg/docker/scheduler.go`

Comma-separated list of Docker socket paths to try (overrides defaults).

```bash
export LOOM_DOCKER_SOCKET_PATHS=/custom/docker.sock,/var/run/docker.sock
```

---

## TLS/ACME Configuration

### LOOM_ACME_PRODUCTION_URL
**Default:** Let's Encrypt production URL
**Used in:** `pkg/tls/letsencrypt.go`

Custom ACME directory URL for production certificates.

```bash
export LOOM_ACME_PRODUCTION_URL=https://acme-v02.api.letsencrypt.org/directory
```

### LOOM_ACME_STAGING_URL
**Default:** Let's Encrypt staging URL
**Used in:** `pkg/tls/letsencrypt.go`

Custom ACME directory URL for staging/testing certificates.

```bash
export LOOM_ACME_STAGING_URL=https://acme-staging-v02.api.letsencrypt.org/directory
```

---

## Debug Flags

### LOOM_DEBUG_BEDROCK
**Default:** `0` (disabled)
**Values:** `1` (enabled), `0` (disabled)
**Used in:** `pkg/llm/bedrock/converse.go`, `pkg/agent/agent.go`

Enable verbose debug logging for AWS Bedrock interactions.

```bash
export LOOM_DEBUG_BEDROCK=1
```

Logs:
- Request/response payloads
- Token usage
- Timing information
- Tool call details

### LOOM_DEBUG_BEDROCK_TOOLS
**Default:** `0` (disabled)
**Values:** `1` (enabled), `0` (disabled)
**Used in:** `pkg/mcp/adapter/shuttle.go`

Enable debug logging for Bedrock tool execution.

```bash
export LOOM_DEBUG_BEDROCK_TOOLS=1
```

---

## System Environment

These are standard Unix/Linux environment variables that Loom respects.

### EDITOR
**Default:** `vi` or `nano` (fallback)
**Used in:** `cmd/looms/cmd_docs.go`, `internal/uiutil/uiutil.go`, `internal/tui/components/chat/editor/editor.go`

Default text editor for interactive editing.

```bash
export EDITOR=vim
# or
export EDITOR=code  # VS Code
# or
export EDITOR=nano
```

### HOME
**Used in:** `pkg/docker/scheduler.go`, `cmd/looms/cmd_serve.go`

User home directory. Used for:
- Docker socket path detection (`$HOME/.orbstack/run/docker.sock`)
- Default config paths
- Path expansion

Typically set by the system. Manual override:
```bash
export HOME=/home/username
```

### USER
**Used in:** `pkg/docker/scheduler.go`, `cmd/looms/cmd_hitl.go`

Current username. Used for:
- Docker socket path detection on macOS (`$HOME/.orbstack/run/docker.sock`)
- HITL (human-in-the-loop) respondent tracking

Typically set by the system. Manual override:
```bash
export USER=username
```

---

## Environment Variable Naming Conventions

Loom uses the following naming conventions:

1. **LOOM_** prefix: Loom-specific configuration
   - Runtime: `LOOM_DATA_DIR`, `LOOM_YOLO`
   - Installation-time: `LOOM_BIN_DIR`

2. **LOOM_LLM_** prefix: LLM provider configuration
   - Example: `LOOM_LLM_BEDROCK_REGION`, `LOOM_LLM_OLLAMA_MODEL`

3. **LOOM_WEB_SEARCH_** prefix: Web search tool configuration
   - Example: `LOOM_WEB_SEARCH_TIMEOUT_SECONDS`

4. **LOOM_DEBUG_** prefix: Debug flags
   - Example: `LOOM_DEBUG_BEDROCK`

5. **LOOM_TOOLS_** prefix: `tools.*` config keys, derived by viper (dots become underscores)
   - Example: `LOOM_TOOLS_LUA_ENABLED`, `LOOM_TOOLS_PERMISSIONS_YOLO`

6. **Standard names**: Standard environment variables from external tools
   - Example: `AWS_REGION`, `ANTHROPIC_API_KEY`, `DOCKER_HOST`

---

## Priority Order

Configuration sources are applied in this order (highest to lowest priority):

1. **Command-line flags** (e.g., `--anthropic-key`)
2. **Environment variables** (e.g., `ANTHROPIC_API_KEY`)
3. **Configuration file** (`looms.yaml`)
4. **System keyring** (via `looms config set-key`)
5. **Defaults** (hardcoded in application)

**Note:** Installation-time environment variables like `LOOM_BIN_DIR` are not part of this priority order because they are only used by installation scripts (`Justfile`), not by the running application.

---

## Security Best Practices

### Secrets Management

❌ **Don't:**
- Commit secrets to version control
- Store secrets in config files
- Use explicit credentials in CI/CD (prefer IAM roles)

✅ **Do:**
- Use system keyring for local development:
  ```bash
  looms config set-key anthropic_api_key
  ```
- Use environment variables for CI/CD
- Use AWS profiles instead of explicit credentials
- Use IAM roles in cloud environments

### Example: Secure Setup

```bash
# Store API keys in keyring (recommended for local dev)
looms config set-key anthropic_api_key
looms config set-key hawk_api_key

# Option A: Use AWS profile (recommended for Bedrock)
aws configure --profile bedrock
export AWS_PROFILE=bedrock

# Option B: Use bearer token (for corporate SSO / Identity Center)
export AWS_BEARER_TOKEN_BEDROCK="your-bearer-token"

# Customize installation directories (optional)
export LOOM_BIN_DIR=/usr/local/bin      # Where to install binaries
export LOOM_DATA_DIR=~/my-loom-data     # Where to store data/config

# Install with custom paths
just install

# Enable YOLO mode for autonomous operation (optional)
export LOOM_YOLO=true

# Start server (uses LOOM_DATA_DIR at runtime)
looms serve
```

---

## MCP Endpoint (loom-mcp)

### LOOM_MCP_RESOURCE_URL

The public URL identifying this HTTP-MCP deployment as an OAuth 2.0 protected
resource (RFC 9728). When set together with the `LOOM_SERVER_AUTH_*` auth
configuration (enabled + an explicit `LOOM_SERVER_AUTH_SUPABASE_ISSUER` or a
project ref to derive one), `loom-mcp --http` serves the metadata document at
`/.well-known/oauth-protected-resource`, pointing clients at the deployment's
authorization server. Unset (the default) disables the endpoint.

```bash
export LOOM_MCP_RESOURCE_URL=https://mcp.example.com
```

## Testing Environment Variables

Many environment variables are used in tests. See test files for examples:

- `pkg/config/paths_test.go` - LOOM_DATA_DIR tests
- `pkg/agent/semantic_search_conversation_test.go` - AWS credentials tests
- `pkg/server/hot_reload_integration_test.go` - ANTHROPIC_API_KEY tests

To run tests with environment variables:

```bash
export ANTHROPIC_API_KEY=sk-ant-...
export AWS_PROFILE=bedrock
just test
```

---

## Troubleshooting

### "API key not configured"

**Problem:** Missing API key for LLM provider.

**Solution:**
```bash
# Check current configuration
looms config list

# Set API key in keyring
looms config set-key anthropic_api_key

# Or use environment variable
export ANTHROPIC_API_KEY=sk-ant-...
```

### "Docker daemon not found"

**Problem:** DOCKER_HOST not found or invalid.

**Solution:**
```bash
# Check Docker status
docker ps

# Set DOCKER_HOST if needed
export DOCKER_HOST=unix:///var/run/docker.sock

# Or specify custom socket paths
export LOOM_DOCKER_SOCKET_PATHS=/custom/docker.sock
```

### "Failed to connect to Hawk"

**Problem:** Hawk observability service not reachable.

**Solution:**
```bash
# Set Hawk endpoint
export HAWK_ENDPOINT=https://hawk.example.com
export HAWK_API_KEY=your-key

# Or disable observability
looms serve --observability=false

# Or use embedded mode
export LOOM_TRACER_MODE=embedded
export LOOM_EMBEDDED_STORAGE=sqlite
export LOOM_EMBEDDED_SQLITE_PATH=./traces.db
```

---

## See Also

- [README.md](README.md) - Project overview
- [CLAUDE.md](CLAUDE.md) - Development guidelines
- Configuration file: `$LOOM_DATA_DIR/looms.yaml`
- Keyring management: `looms config set-key`, `looms config get-key`, `looms config list-keys`
- Build configuration: `Justfile` - Uses `LOOM_BIN_DIR` and `LOOM_DATA_DIR` for installation
