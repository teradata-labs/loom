# Google Gemini Provider

Technical reference for connecting Loom to Google Gemini via the Google AI Studio API.

**Version**: v1.3.0

**Status**: ✅ Implemented. Supports text, vision, tool calling, and streaming.


## Table of Contents

1. [Quick Reference](#quick-reference)
2. [Overview](#overview)
3. [Authentication](#authentication)
4. [Configuration](#configuration)
5. [Available Models](#available-models)
6. [Features](#features)
7. [YAML Configuration Examples](#yaml-configuration-examples)
8. [Server Integration](#server-integration)
9. [Builder API Usage](#builder-api-usage)
10. [Cost Estimation](#cost-estimation)
11. [Rate Limiting](#rate-limiting)
12. [Error Codes](#error-codes)
13. [Limitations and Notes](#limitations-and-notes)
14. [See Also](#see-also)


## Quick Reference

### Configuration Summary

```yaml
llm:
  provider: gemini
  gemini_model: gemini-3-flash-preview
  temperature: 1.0
  max_tokens: 8192
  timeout_seconds: 60
```

### Environment Variables

| Variable | Description | Required |
|----------|-------------|----------|
| `GEMINI_API_KEY` | Google AI Studio API key | Yes (if not set via config or keyring) |
| `LOOM_LLM_GEMINI_API_KEY` | Alternative env var via Loom prefix | Yes (if not set via config or keyring) |
| `LOOM_LLM_GEMINI_MODEL` | Model override via Loom prefix | No |

### Authentication Priority

1. Config file (`llm.gemini_api_key` in `looms.yaml`)
2. System keyring (`looms config set-key gemini_api_key`)
3. Environment variable (`GEMINI_API_KEY` or `LOOM_LLM_GEMINI_API_KEY`)

**Note**: There is no `--gemini-key` CLI flag. Unlike the Anthropic provider which has `--anthropic-key`, Gemini authentication must use config, keyring, or environment variables.


## Overview

The Gemini provider connects Loom to Google's Gemini models through the Google AI Studio REST API (`generativelanguage.googleapis.com/v1beta`). It implements both the `LLMProvider` and `StreamingLLMProvider` interfaces, supporting:

- Text generation
- Vision (base64-encoded images via `inlineData`)
- Native function calling (tool use)
- Token-by-token streaming via Server-Sent Events (SSE)
- Implicit caching (automatic since May 2025; cached tokens tracked in usage metadata)
- Cost calculation per model
- Client-side rate limiting (shared per model + rate-limit config)

**Source code**: `pkg/llm/gemini/client.go`, `pkg/llm/gemini/types.go`


## Authentication

An API key from [Google AI Studio](https://makersuite.google.com/) is required.

### Setting the API Key

**System keyring** (recommended):
```bash
looms config set-key gemini_api_key
```

**Environment variable**:
```bash
export GEMINI_API_KEY=your-api-key-here
```

**Config file** (not recommended for secrets):
```yaml
llm:
  gemini_api_key: your-api-key-here  # Prefer keyring instead
```

If no API key is found, the factory returns an error:
```
gemini API key not configured (set llm.gemini_api_key or GEMINI_API_KEY)
```


## Configuration

### Config Struct

The Go `Config` struct in `pkg/llm/gemini/client.go`:

```go
type Config struct {
    APIKey            string              // Required: API key from https://makersuite.google.com/
    Model             string              // Default: "gemini-3-flash-preview"
    MaxTokens         int                 // Default: 8192
    Temperature       float64             // Default: 1.0
    Timeout           time.Duration       // Default: 60s
    RateLimiterConfig llm.RateLimiterConfig // Optional rate limiter
}
```

### Configuration Parameters

#### provider

**Type**: `string`
**Required**: Yes
**Value**: `gemini`

Set this to `gemini` to use Google Gemini.


#### gemini_api_key

**Type**: `string`
**Required**: Yes (via config, keyring, or env var)

Google AI Studio API key. See [Authentication](#authentication) for all methods to provide this value.

**Security**: Do not store in config files checked into source control. Use keyring or environment variables.


#### gemini_model

**Type**: `string`
**Default**: `gemini-3-flash-preview`
**Required**: No

The Gemini model identifier. See [Available Models](#available-models) for all options.

**Examples**:
- `gemini-3-flash-preview` -- Default, balanced speed and quality (free during preview)
- `gemini-3-pro-preview` -- Most intelligent Gemini model (preview)
- `gemini-2.5-flash` -- Stable workhorse, $0.30/$2.50 per 1M tokens
- `gemini-2.5-pro` -- Complex reasoning with 1M context
- `gemini-2.5-flash-lite` -- Fastest and cheapest


#### temperature

**Type**: `float64`
**Default**: `1.0`
**Range**: `0.0` - `2.0`
**Required**: No

Sampling temperature for generation.

- **0.0-0.3**: Deterministic, focused responses
- **0.7-1.0**: Balanced
- **1.5-2.0**: Creative, may be less coherent


#### max_tokens

**Type**: `int`
**Default**: `8192`
**Range**: `1` - model's max output tokens (see model table)
**Required**: No

Maximum number of output tokens per response. Maps to the Gemini API's `maxOutputTokens` field.


#### timeout_seconds

**Type**: `int`
**Default**: `60`
**Range**: `1` - `3600`
**Required**: No

HTTP client timeout in seconds for API requests.


## Available Models

Source of truth: `pkg/llm/catalog/catalog.go` (`BuildCatalog()`). All 7 Gemini entries below have `ShowInDropdown: true`. The 2.5 family is GA; the 3.x entries are preview endpoints that the catalog includes (verified against OpenRouter traffic on 2026-04-22). The default model when none is configured is `gemini-3-flash-preview` (`pkg/llm/factory/factory.go`).

| Model ID | Name | Context Window | Max Output | Input Cost (per 1M) | Output Cost (per 1M) | Capabilities |
|----------|------|----------------|------------|---------------------|----------------------|--------------|
| `gemini-3.1-pro-preview` | Gemini 3.1 Pro (Preview) | 1,048,576 | 65,536 | $2.00 | $12.00 | text, vision, tool-use, thinking |
| `gemini-3.1-flash-lite-preview` | Gemini 3.1 Flash-Lite (Preview) | 1,048,576 | 32,768 | $0.25 | $1.50 | text, vision, tool-use, thinking |
| `gemini-3-pro-preview` | Gemini 3 Pro (Preview) | 1,048,576 | 65,536 | $2.00 | $12.00 | text, vision, tool-use, thinking |
| `gemini-3-flash-preview` | Gemini 3 Flash (Preview) | 1,048,576 | 32,768 | $0.50 | $3.00 | text, vision, tool-use, thinking |
| `gemini-2.5-pro` | Gemini 2.5 Pro | 1,048,576 | 65,536 | $1.25 | $10.00 | text, vision, tool-use, thinking |
| `gemini-2.5-flash` | Gemini 2.5 Flash | 1,048,576 | 65,536 | $0.30 | $2.50 | text, vision, tool-use, thinking |
| `gemini-2.5-flash-lite` | Gemini 2.5 Flash-Lite | 1,048,576 | 32,768 | $0.10 | $0.40 | text, vision, tool-use |

**Catalog vs. runtime cost calculator**: The table above shows catalog pricing. The `calculateCost()` function in `pkg/llm/gemini/client.go` is a separate code path with its own (in some cases tiered/averaged) rates — see [Cost Estimation](#cost-estimation). Notably, `calculateCost()` does not have entries for the `gemini-3.1-*` IDs and falls back to `gemini-2.5-flash` pricing ($0.30/$2.50) for them.

**Pricing source**: Catalog (`pkg/llm/catalog/catalog.go`) and runtime comments in `pkg/llm/gemini/client.go`. Check [ai.google.dev/pricing](https://ai.google.dev/pricing) for current rates.


## Features

### Text Generation

Standard text input/output via the `Chat` method. Messages are converted to Gemini's `contents` format:
- `user` role maps to Gemini `user`
- `assistant` role maps to Gemini `model`
- `system` role is prepended as a `user` message with `"System instruction: "` prefix (Gemini does not have a native system role)
- `tool` role maps to Gemini `function`

### Vision (Multimodal)

Images are supported via base64-encoded inline data. When a message includes `ContentBlocks` of type `"image"` with a `base64` source, they are converted to Gemini's `inlineData` parts with the appropriate MIME type.

**Limitation**: URL-based image references are not supported by the Gemini REST API. Images must be base64-encoded.

### Tool Calling (Function Calling)

Tools registered with the agent are converted to Gemini `FunctionDeclaration` objects. The provider handles:
- Tool name sanitization (Gemini has stricter naming rules than other providers) and reverse mapping on response
- One ID per tool call, made by the client (see [Limitations and Notes](#limitations-and-notes), item 7)
- Schema conversion including nested properties, arrays with items, and enum values
- Empty type defaults: properties with empty `type` default to `"string"`; properties with sub-`properties` default to `"object"`; properties with `items` default to `"array"`. An untyped tool root defaults to `"object"`. Only each `anyOf` branch node skips inference, so empty or constraint-only branch nodes do not become string constraints. Properties and items below that node resume normal recursive fill-in, including nullable object/array descendants.
- Conservative format annotations: STRING retains only `enum` and `date-time`, INTEGER retains `int32` and `int64`, and NUMBER retains `float` and `double`. Other values, including STRING `uri` and `text`, are omitted recursively without changing the source schema. This is not a claim of live acceptance of every retained keyword combination.
- Incompatible tool roots, null nested schema nodes, and unsupported nested composites are omitted per tool rather than failing every request. Root composites and root `enum` are not advertised. Warnings are emitted once per tool and failure reason per client, with an omission event on each active request span; a changed schema can therefore produce a new warning. Go embedders can opt into pre-HTTP errors with the library-only `Config.StrictToolSchemas`; YAML, the factory, `loom`, and `looms` do not expose that switch. See [Tool Schema Compatibility](./llm-providers/#tool-schema-compatibility).

Gemini skips tools containing unsupported nested `oneOf`, `allOf`, or `not`, or returns a strict error naming the tool and schema path. These keywords are not silently discarded. Type fill-in and format filtering are provider-compatibility behavior, not full JSON Schema validation; tool-side validation remains necessary.

When the model returns `FunctionCall` parts, the response `StopReason` is set to `"tool_use"`.

### ThoughtSignature

Gemini 3+ models return an opaque `thoughtSignature` token at the `Part` level alongside function calls. This token must be echoed back verbatim in conversation history for function calling to work correctly. Loom handles this automatically:
1. The signature is captured from the response `Part` and stored on `ToolCall.ThoughtSignature`
2. When building the next request, the signature is placed back on the `Part` (not inside `FunctionCall`)
3. For parallel function calls, only the first call receives a signature per Gemini documentation

### Streaming

Token-by-token streaming is implemented via the `ChatStream` method using Gemini's `streamGenerateContent` endpoint with `alt=sse`. The stream:
- Uses Server-Sent Events (SSE) format
- Calls the `tokenCallback` for each text token received
- Extracts tool calls, finish reason, and usage metadata from streamed chunks
- Supports context cancellation during streaming
- Includes `"streaming": true` in response metadata

### Implicit Caching

Gemini's implicit caching (automatic since May 2025) is tracked via `UsageMetadata.CachedContentTokenCount`. This maps to `Usage.CacheReadInputTokens` in the Loom response for observability. Note: cached tokens still count against rate limits (cost savings only).


## YAML Configuration Examples

### Minimal Configuration

```yaml
llm:
  provider: gemini
  # API key set via keyring: looms config set-key gemini_api_key
```

Uses defaults: model `gemini-3-flash-preview`, temperature `1.0`, max_tokens `8192`, timeout `60s`.

### Full Configuration

```yaml
llm:
  provider: gemini
  gemini_model: gemini-3-flash-preview
  temperature: 0.7
  max_tokens: 4096
  timeout_seconds: 120

  # Rate limiting (optional)
  rate_limit:
    disabled: false
    requests_per_second: 2.0
    tokens_per_minute: 40000   # observational only: reported in metrics, NOT enforced
    burst_capacity: 5
    min_delay_ms: 300
    max_retries: 5
    retry_backoff_ms: 1000
    queue_timeout_seconds: 300
```

### Per-Agent Configuration

```yaml
agents:
  agents:
    reasoning-agent:
      name: Reasoning Agent
      description: Uses Gemini 2.5 Pro for complex reasoning tasks
      system_prompt: "Analyze the following data and provide insights."
      max_turns: 25
      llm:
        provider: gemini
        gemini_model: gemini-2.5-pro
        temperature: 0.5
        max_tokens: 8192

    fast-agent:
      name: Fast Agent
      description: Uses Gemini 2.5 Flash-Lite for quick responses
      system_prompt: "Respond concisely."
      max_turns: 10
      llm:
        provider: gemini
        gemini_model: gemini-2.5-flash-lite
        temperature: 1.0
        max_tokens: 2048
```

### Named Provider Pool Entry

```yaml
providers:
  - name: gemini-flash
    provider: gemini
    gemini_model: gemini-3-flash-preview
    temperature: 1.0
    max_tokens: 4096

  - name: gemini-pro
    provider: gemini
    gemini_model: gemini-2.5-pro
    temperature: 0.7
    max_tokens: 8192

active_provider: gemini-flash
```


## Server Integration

### Starting with `looms serve`

```bash
# Using keyring for API key (recommended)
looms config set-key gemini_api_key
looms serve

# Using environment variable
export GEMINI_API_KEY=your-key
looms serve
```

**Note**: There is no `--gemini-key` CLI flag. Use keyring, environment variable, or config file to provide the API key.

### Verifying the Provider

After starting the server, verify with gRPC:

```bash
grpcurl -plaintext -d '{"query": "Hello"}' \
  localhost:60051 loom.v1.LoomService/Weave
```

The response `cost.llmCost.provider` field will show `"gemini"`.


## Builder API Usage

The `builder` package provides convenience methods for creating agents with Gemini.

### Default Model (gemini-3-flash-preview)

`WithGeminiLLM` defaults to `gemini-3-flash-preview` (free during preview).

```go
package main

import (
    "context"
    "fmt"
    "log"
    "os"

    "github.com/teradata-labs/loom/pkg/builder"
)

func main() {
    apiKey := os.Getenv("GEMINI_API_KEY")
    if apiKey == "" {
        log.Fatal("GEMINI_API_KEY not set")
    }

    // WithBackend is required; WithGeminiLLM defaults to gemini-3-flash-preview
    ag, err := builder.NewAgentBuilder().
        WithBackend(myBackend).  // see backend.md for creating backends
        WithGeminiLLM(apiKey).
        Build()
    if err != nil {
        log.Fatalf("Failed to build agent: %v", err)
    }

    ctx := context.Background()
    resp, err := ag.Chat(ctx, "session-1", "What is 2 + 2?")
    if err != nil {
        log.Fatalf("Chat failed: %v", err)
    }
    fmt.Println(resp.Content)
}
```

### Custom Model

```go
ag, err := builder.NewAgentBuilder().
    WithBackend(myBackend).
    WithGeminiLLMCustomModel(apiKey, "gemini-2.5-pro").
    Build()
```

**Note**: The builder has no `WithSystemPrompt` method. To set a system prompt, use `agent.WithSystemPrompt()` as an agent option, or configure it via YAML (`system_prompt` field in agent config).

### Direct Client Construction

For full control over configuration, create the client directly:

```go
package main

import (
    "time"

    "github.com/teradata-labs/loom/pkg/llm"
    "github.com/teradata-labs/loom/pkg/llm/gemini"
)

func main() {
    client := gemini.NewClient(gemini.Config{
        APIKey:      "your-api-key",
        Model:       "gemini-3-flash-preview",
        MaxTokens:   4096,
        Temperature: 0.7,
        Timeout:     120 * time.Second,
        RateLimiterConfig: llm.RateLimiterConfig{
            Enabled:           true,
            RequestsPerSecond: 2.0,   // enforced: paces request admission
            TokensPerMinute:   40000, // observational only: reported in metrics, NOT enforced
        },
    })

    // client implements both llmtypes.LLMProvider and llmtypes.StreamingLLMProvider
    _ = client.Name()  // "gemini"
    _ = client.Model() // "gemini-3-flash-preview"
}
```


## Cost Estimation

Cost is calculated per-request in `calculateCost()` using per-million-token rates. The pricing is hardcoded in `pkg/llm/gemini/client.go`. For models with tiered pricing (above/below 200k tokens), mid-range averages are used.

| Model | Input Cost (per 1M tokens) | Output Cost (per 1M tokens) | Cost for 1k input + 500 output tokens |
|-------|---------------------------|----------------------------|---------------------------------------|
| `gemini-3-pro-preview` | $3.00 (mid-range) | $15.00 (mid-range) | ~$0.01050 |
| `gemini-3-flash-preview` | $0.00 (free during preview) | $0.00 (free during preview) | $0.00000 |
| `gemini-2.5-pro` | $1.875 (mid-range) | $12.50 (mid-range) | ~$0.00813 |
| `gemini-2.5-flash` | $0.30 | $2.50 | ~$0.00155 |
| `gemini-2.5-flash-lite` | $0.10 | $0.40 | ~$0.00030 |

The `gemini-3.1-pro-preview` and `gemini-3.1-flash-lite-preview` catalog IDs are not in `calculateCost()` and fall through to the default. Unknown models default to `gemini-2.5-flash` pricing ($0.30/$2.50).

**Note**: The mid-range averages differ from the model catalog's low-tier prices. The catalog shows $1.25/$10.00 for 2.5 Pro (low tier, prompts up to 200k tokens). The cost calculator uses the mid-range average ($1.875/$12.50) to better reflect mixed workloads.


## Rate Limiting

The Gemini provider uses a **shared rate limiter**: clients on the same model with the same rate-limit values share one limiter; a different model or different values gets its own (a warning is logged when two configs share one quota boundary).

Rate limiting is optional and controlled by the `RateLimiterConfig` passed in the `Config` struct. When enabled via YAML:

```yaml
llm:
  provider: gemini
  rate_limit:
    disabled: false
    requests_per_second: 2.0
    tokens_per_minute: 40000   # observational only: reported in metrics, NOT enforced
    burst_capacity: 5
    min_delay_ms: 300
    max_retries: 5
    retry_backoff_ms: 1000
    queue_timeout_seconds: 300
```

Both `Chat` and `ChatStream` methods respect the rate limiter. Token usage is recorded for the rate limiter's metrics after streaming completes.

**Note**: `tokens_per_minute` is observational only today — token consumption is tracked and reported in rate-limiter metrics, but never enforced. Only `requests_per_second`, `burst_capacity`, and `min_delay_ms` gate requests; size `requests_per_second` against your TPM quota.


## Error Codes

### API Error (HTTP non-200)

**Cause**: Gemini API returned a non-200 HTTP status code.

**Example**:
```
API error (status 401): {"error":{"code":401,"message":"API key not valid","status":"UNAUTHENTICATED"}}
```

**Resolution**: Verify API key is correct and has not been revoked. Check at [makersuite.google.com](https://makersuite.google.com/).


### Gemini API Error (in-body)

**Cause**: The HTTP response was 200 but the body contains an `error` object.

**Example**:
```
gemini API error: Invalid API key (code: 400)
```

**Resolution**: Same as above. Check API key validity.


### Request Marshaling Error

**Cause**: Failed to serialize request body to JSON.

**Example**:
```
failed to marshal request: json: unsupported type
```

**Resolution**: This indicates a bug in message/tool conversion. File an issue.


### Stream Read Error

**Cause**: Error reading SSE stream during `ChatStream`.

**Example**:
```
error reading stream: unexpected EOF
```

**Resolution**: May indicate network interruption or server-side timeout. Increase `timeout_seconds` or retry the request.


### Context Cancellation

**Cause**: The context was cancelled during streaming.

**Resolution**: This is expected behavior when the caller cancels the request. No action needed unless unintentional.


## Limitations and Notes

1. **No native system role**: Gemini does not have a `system` role. System messages are prepended as `user` messages with a `"System instruction: "` prefix.

2. **Role mapping**: Gemini uses `"model"` instead of `"assistant"` and `"function"` instead of `"tool"` for message roles. Loom handles this conversion automatically.

3. **No URL-based images**: The Gemini REST API does not support URL-based image references. Images must be provided as base64-encoded data via `inlineData`.

4. **Tool name sanitization**: Gemini has stricter tool name requirements than other providers. Loom sanitizes tool names before sending and reverses the mapping on response. A function declaration, a function call in the history and the function response that answers it all carry the same sanitized name.

5. **Empty message handling**: Messages with empty content or no parts are skipped to avoid the Gemini "at least one parts field" API error.

6. **ThoughtSignature round-trip**: Gemini 3+ models return an opaque `thoughtSignature` that must be echoed back verbatim. Loom handles this automatically; however, if you are constructing message history manually, you must preserve `ToolCall.ThoughtSignature` values.

7. **Call IDs**: Every tool call has its own ID inside the session. The client makes it: `loomcall_` and 24 lowercase hex characters from `crypto/rand` (`llm.NewToolCallID`). A made ID has no counter, so it does not repeat in a later turn or after a resume in another process. The Gemini API has an optional `functionCall.id`; Loom does not use it. Loom never sends a call ID back to Gemini, so the API's ID would serve no purpose, and nothing guarantees that it is unique across the responses of a turn or that its characters and length suit a provider the session later moves to. Loom does not send call IDs to Gemini: a request carries no `id` on a function call or on a function response, whichever ID the session holds for the call. A session that began on another provider holds that provider's IDs, whether Gemini accepts an ID it did not issue has not been verified against the live API, and a refusal would fail every later request of the session. A function response is sent under the sanitized name of the function its call named, which the client finds by the tool use ID. Sessions stored before this change hold the tool name as the ID of every call; they still convert, and in such a stored session two calls of one tool still share an ID. A session that began on another provider can hold calls and results with no ID (an Ollama before v0.12.10, an incomplete Azure OpenAI call): a result with no ID goes back as a function response under the name of the next call with no ID of the assistant row before it, in order, the rule the Ollama client uses. A tool result whose ID names no call in the history, or a result with no ID when no such call is left, is sent in one of two ways. When the ID, sanitized, is the name of a function the request declares (an old-style name ID), the result goes back as a function response under that name. Otherwise nothing names its function (a message holds no tool name), and the result goes back as text in a user turn, `Tool result: ` and the content, with a warning in the log; a function response under the ID would carry a name of no declared function. The agent keeps a call and its results together when it compiles the context, so this is a guard for a history that reaches the client another way.

8. **Shared rate limiter**: Clients on the same model with the same rate-limit values share one limiter. Differing values on the same model are honored separately (their combined rate can exceed the quota; a warning is logged).

9. **Cached tokens and rate limits**: Gemini's implicit caching provides cost savings, but cached tokens still count against rate limits.


## See Also

### Loom Documentation
- [LLM Providers Overview](./llm-providers.md) -- All supported LLM providers
- [CLI Reference](./cli.md) -- Command-line interface
- [Agent Configuration](./agent-configuration.md) -- Agent YAML configuration

### Google Documentation
- [Google AI Studio](https://makersuite.google.com/) -- API key management
- [Gemini API Pricing](https://ai.google.dev/pricing) -- Current pricing
- [Gemini API Reference](https://ai.google.dev/api/rest) -- REST API docs
- [Gemini Function Calling](https://ai.google.dev/docs/function_calling) -- Tool calling guide
