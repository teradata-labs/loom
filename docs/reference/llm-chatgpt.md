# ChatGPT subscription provider (local preview)

Connect a personal ChatGPT account to a local Loom runtime with **Sign in with
ChatGPT**. The `chatgpt` provider uses the user's authorized ChatGPT allowance;
`openai` continues to use separately billed API credentials. There is no automatic
fallback between them. Loom continues to own conversation context, memory,
approvals, tool execution, and the agent loop.

## Connect and select a model

Build the CLI and server with the repository's normal `fts5` tag:

```sh
go build -tags fts5 -o bin/loom ./cmd/loom
go build -tags fts5 -o bin/looms ./cmd/looms
bin/loom chatgpt login
bin/loom chatgpt status
bin/loom chatgpt models
```

The login opens the system browser and listens on `127.0.0.1` for up to five
minutes. Review the ChatGPT plan permission in the browser. A successful identity
login alone is insufficient: the token grant must authorize plan usage. Use a
model slug printed by `models`, not an assumed API model name.

In the server's `looms.yaml`:

```yaml
llm:
  provider: chatgpt
  chatgpt_profile: default
  chatgpt_model: REPLACE_WITH_ACCOUNT_MODEL_SLUG
  timeout_seconds: 300
```

Named provider pools accept the same fields. An agent can select `provider:
chatgpt` and a model through its existing `llm` configuration; its credentials
come from the server's ChatGPT profile. The provider factory also accepts
`ChatGPTProfile` and `ChatGPTModel` for Go embeddings. A configured ChatGPT workflow
provider does not fall back to a paid API provider on construction failure.

An additional account/workspace uses a distinct local profile:

```sh
bin/loom chatgpt login --profile research
bin/loom chatgpt models --profile research
bin/loom chatgpt status --profile research
bin/loom chatgpt logout --profile research
```

Set `chatgpt_profile: research` in the server/provider entry. Each profile retains
its own verified subject, issued OAuth client ID, and tokens. Returning login
reuses that registration. Login cannot replace the profile with another subject
or client ID. Logout clears tokens and attempts remote refresh-token revocation;
if that cannot be confirmed, it reports that the user must disconnect Loom in
ChatGPT Settings. Registration mappings and the stable installation host ID
survive logout.

## Runtime and credential boundary

This preview is for a local, single-user CLI/server pair running under the same
OS account with the same `LOOM_DATA_DIR` (default `~/.loom`). It does not transfer
credentials over gRPC or attach ChatGPT tokens to Loom RPCs. The existing Supabase
login remains independent. Do not expose a personal-account provider to other
users through a shared server. Hosted/commercial distribution needs the relevant
OpenAI integration process.

Credential records live in `$LOOM_DATA_DIR/auth/chatgpt/<profile>.json`; the host
ID is in `host-id`. New credential directories are `0700`, and records are
written atomically with Unix mode `0600`. These files contain secrets: do not
commit, log, include in support bundles, or copy them into browser storage. This
initial implementation uses protected files, not an OS keyring. Use an OS account
and data directory that are private to the operator. Windows ACL behavior has not
been verified by the local acceptance suite.

Login, logout, and refresh use a cross-process directory lock. Refresh reads the
latest disk state under that lock and persists token rotation before releasing
it. A killed process can leave `auth/chatgpt/.lock` behind; wait for other commands
to finish and confirm that no login or refresh is running before removing that
empty lock directory. The implementation deliberately does not break locks by
age, since a concurrent login may remain valid for several minutes.

## Inference contract

- Calls the public `https://api.openai.com/v1/responses` endpoint using OAuth.
- Always sends `store: false`, `stream: true`, and complete supplied history.
- Converts system messages to developer messages. Omits unsupported sampling and
  server-side history fields, including `temperature`, `max_output_tokens`, and
  `previous_response_id`. Loom's configured output cap cannot be enforced by this
  preview route; timeout/cancellation still bound the HTTP request.
- Groups local function tools in the `loom` namespace, restores original MCP tool
  names, and returns calls to Loom for execution. It does not execute hosted tools.
- Carries encrypted reasoning items through the existing in-turn thinking-block
  mechanism. Tokens and opaque reasoning are not printed by the login command.
- Requires `response.completed`; failures, quota errors, incomplete output, or EOF
  before completion return an error and never dispatch partial tool calls.
- Does not retry inference automatically or charge an API key after failure.
- Reports token counts with cache reads separated. Dollar cost is unknown, marked
  unpriced, and is not estimated using API rates. Review actual allowance and app
  limits at <https://chatgpt.com/settings/usage>.

## Validation and limits

Offline HTTP fixtures cover dynamic registration and returning login, state and
PKCE, signed ID-token validation (issuer, audience, nonce, expiry, signature),
plan-scope rejection, account/client substitution, profile paths, refresh rotation
and contention, logout, account-model discovery, tool/reasoning replay, usage,
stream failure handling, and the absence of API-key fallback.

```sh
go test -tags fts5 -race -short ./pkg/llm/chatgpt ./pkg/llm/factory ./cmd/looms ./cmd/loom
```

A real-account login/inference has **not** been performed by the implementing
agent. Before merging, a maintainer must complete browser login on their own
machine and verify a text response, a local tool round trip, renewal, and logout.
Account eligibility and current preview availability are controlled by OpenAI.

The initial UI is CLI-based; the TUI's built-in model inventory is not populated
from the account catalog. Use `loom chatgpt models` and explicit model selection.
Hosted MCP/connectors, server-side conversations, and other unsupported Responses
tools are outside this integration. Text and user images are supported; other
content blocks fail explicitly. Persistent cross-restart reasoning replay follows
Loom's existing thinking-block lifetime, rather than introducing new storage.

## Official protocol references

- <https://developers.openai.com/siwc/token-sharing-open-source>
- <https://developers.openai.com/siwc/token-sharing-open-source/sign-in>
- <https://developers.openai.com/siwc/token-sharing-open-source/profiles-and-sessions>
- <https://developers.openai.com/siwc/token-sharing-open-source/models-and-inference>
- <https://developers.openai.com/siwc/token-sharing-open-source/preview-limitations>
