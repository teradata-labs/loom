# OTLP Integration Architecture

Architecture for exporting Loom traces via OpenTelemetry Protocol (OTLP), enabling backend-agnostic observability across Opik, Jaeger, Grafana Tempo, Honeycomb, Datadog, and any OTLP-compliant system.

**Target Audience**: Architects, academics, and advanced developers

**Version**: v1.3.0

---

## Table of Contents

- [Overview](#overview)
- [Design Goals](#design-goals)
- [Current State](#current-state)
- [System Context](#system-context)
- [Architecture Overview](#architecture-overview)
- [Components](#components)
  - [OTelTracer](#oteltracer)
  - [Attribute Translation Layer](#attribute-translation-layer)
  - [Usage and Cost Provenance](#usage-and-cost-provenance)
  - [OTelConfig](#otelconfig)
  - [Auto-Select Extension](#auto-select-extension)
- [Key Interactions](#key-interactions)
  - [Span Export Flow](#span-export-flow)
  - [Attribute Translation Flow](#attribute-translation-flow)
- [Data Structures](#data-structures)
  - [OTelConfig](#otelconfig-struct)
  - [Span Mapping Table](#span-mapping-table)
- [Algorithms](#algorithms)
  - [Loom-to-OTel Span Bridge](#loom-to-otel-span-bridge)
  - [GenAI Attribute Translation](#genai-attribute-translation)
- [Design Trade-offs](#design-trade-offs)
- [Constraints and Limitations](#constraints-and-limitations)
- [Performance Characteristics](#performance-characteristics)
- [Concurrency Model](#concurrency-model)
- [Error Handling](#error-handling)
- [Security Considerations](#security-considerations)
- [Backend Compatibility](#backend-compatibility)
- [Related Work](#related-work)
- [References](#references)
- [Further Reading](#further-reading)


## Overview

Loom's observability system (`pkg/observability`) currently exports traces to two destinations: Hawk (proprietary HTTP API) and an embedded in-process store (memory or SQLite). Neither destination speaks the OpenTelemetry Protocol (OTLP), which is the industry standard for trace export adopted by all major observability platforms.

This document describes the design for an `OTelTracer` — a new `Tracer` implementation that bridges Loom's internal span model to the OTel SDK, enabling trace export to any OTLP-compliant backend via a single configuration change.

The primary motivation is **backend freedom**: a Loom deployment wired for Opik today should be rewirable for Jaeger or Grafana Tempo tomorrow with no code change — only a different `otlp_endpoint` in `looms.yaml`.


## Design Goals

1. **Backend-agnostic**: Any OTLP HTTP endpoint works without code changes
2. **Standard attribute mapping**: Loom attributes translate to OTel GenAI semantic conventions (`gen_ai.*`) so backends render LLM/tool spans correctly out of the box
3. **Zero instrumentation change**: Existing `StartSpan` / `EndSpan` call sites are untouched
4. **Consistent config pattern**: `mode: otel` follows the same `looms.yaml` / env var pattern as `mode: service` and `mode: embedded`
5. **Privacy preservation**: Configured credential and PII redaction applied before OTLP export; Hawk shares the credential-key rule but has different value coverage
6. **No new required dependencies**: OTel SDK packages are already in `go.mod` as indirect deps

**Non-goals**:
- gRPC OTLP transport (HTTP-only; Opik and most backends support HTTP)
- OTel metrics export (Loom's `RecordMetric` remains internal only for now)
- Distributed trace propagation across process boundaries (single-process server)
- OTel logs API integration


## Current State

Understanding what already exists clarifies exactly what must be built.

### What Is Present

```
pkg/observability/
  interface.go        ✅  Tracer + SpanExporter interfaces defined
  types.go            ✅  Span, Event, Status, ResourceAttributes
  instrumentation.go  ✅  80+ span name + attribute constants (AttrLLM*, AttrTool*, etc.)
  hawk.go             ✅  HTTP export tracer (HawkTracer) — reference implementation
  embedded.go         ✅  In-process tracer with SpanExporter hook
  noop.go             ✅  Zero-overhead tracer for testing
  auto_select.go      ✅  Mode-based tracer factory (service / embedded / none / auto)

go.mod                ✅  OTel SDK already present as indirect deps:
                          go.opentelemetry.io/otel v1.43.0
                          go.opentelemetry.io/otel/trace v1.43.0
                          go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp v1.43.0

cmd/looms/config.go   ✅  ObservabilityConfig.Provider = "hawk, otlp" (comment placeholder)
                      ✅  mode switch in cmd_serve.go (service / embedded / none)
```

### Implemented OTLP Components

```
pkg/observability/otel.go         ✅  OTelTracer implementation
pkg/observability/otel_attrs.go   ✅  Loom AttrLLM* → gen_ai.* translation map
pkg/observability/otel_config.go  ✅  OTelConfig struct + env var loading
pkg/observability/otel_test.go    ✅  Unit tests, including exported parent linkage

cmd/looms/config.go               ✅  OTLPEndpoint / OTLPHeaders fields on ObservabilityConfig
cmd/looms/cmd_serve.go            ✅  case "otel": branch in tracer switch
pkg/observability/auto_select.go  ✅  TracerModeOTel constant + env-aware selection
pkg/agent/agent.go                ✅  prompt and completion previews bounded to 200 runes
pkg/llm/instrumented_provider.go  ✅  prompt and completion previews bounded to 200 runes
```

### Key Insight: SpanExporter Already Exists

`pkg/observability/interface.go` defines a `SpanExporter` interface already used by `EmbeddedTracer` for dual-write:

```go
type SpanExporter interface {
    ExportSpans(ctx context.Context, spans []*Span) error
    ForceFlush(ctx context.Context) error
    Shutdown(ctx context.Context) error
}
```

An `OTLPSpanExporter` through this interface was considered as a lighter
alternative. Loom uses `OTelTracer` instead so OTLP resource, trace-context,
and attribute translation behavior are owned in one tracer implementation.


## System Context

```
┌──────────────────────────────────────────────────────────────────────┐
│                         External Environment                         │
│                                                                      │
│  ┌──────────┐     ┌──────────────────┐     ┌────────────────────┐  │
│  │  Agent   │────▶│   Loom Server    │────▶│  OTLP Backend      │  │
│  │  (user)  │     │  (looms serve)   │     │  (Opik / Jaeger /  │  │
│  └──────────┘     └──────────────────┘     │   Tempo / Datadog) │  │
│                          │                 └────────────────────┘  │
│                          │ also exports to                          │
│                   ┌──────▼──────┐                                   │
│                   │  Hawk       │                                   │
│                   │  (existing) │                                   │
│                   └─────────────┘                                   │
└──────────────────────────────────────────────────────────────────────┘
```

**External Dependencies**:
- **OTLP HTTP endpoint**: Any backend accepting `POST /v1/traces` (OTLP HTTP format)
- **OTel SDK**: `go.opentelemetry.io/otel` — already in `go.mod`
- **LLM Providers**: Instrumented via `InstrumentedProvider`; spans carry `AttrLLM*` attributes that translate to `gen_ai.*` on export
- **Agent Runtime**: Unchanged — `StartSpan` / `EndSpan` call sites require no modification


## Architecture Overview

```
┌──────────────────────────────────────────────────────────────────────────┐
│                         Observability System                             │
│                                                                          │
│  ┌────────────────────────────────────────────────────────────────────┐  │
│  │                     Tracer Interface                               │  │
│  │   StartSpan / EndSpan / RecordMetric / RecordEvent / Flush        │  │
│  └──────────────────────────┬─────────────────────────────────────────┘  │
│                             │ implements                                  │
│         ┌───────────────────┼────────────────────┬──────────────┐        │
│         ▼                   ▼                    ▼              ▼        │
│  ┌─────────────┐  ┌──────────────────┐  ┌──────────────┐  ┌──────────┐  │
│  │ HawkTracer  │  │  EmbeddedTracer  │  │  OTelTracer  │  │ NoOp     │  │
│  │ (HTTP/Hawk) │  │  (Mem / SQLite)  │  │  (OTLP HTTP) │  │ Tracer   │  │
│  └─────────────┘  └──────────────────┘  └──────┬───────┘  └──────────┘  │
│                                                 │                        │
│                   ┌─────────────────────────────┘                        │
│                   │                                                       │
│                   ▼                                                       │
│  ┌────────────────────────────────────────────────────────────────────┐  │
│  │                       OTelTracer Internals                         │  │
│  │                                                                    │  │
│  │  ┌───────────────┐     ┌─────────────────┐     ┌───────────────┐  │  │
│  │  │  Loom Span    │────▶│ Attribute        │────▶│  OTel Span   │  │  │
│  │  │  (StartSpan)  │     │ Translator       │     │  (SDK trace) │  │  │
│  │  └───────────────┘     │ Loom → gen_ai.*  │     └──────┬────────┘  │  │
│  │                        └─────────────────┘            │           │  │
│  │                                                        ▼           │  │
│  │  ┌───────────────┐     ┌─────────────────┐     ┌───────────────┐  │  │
│  │  │  Privacy      │────▶│  OTel SDK        │────▶│  OTLP HTTP   │  │  │
│  │  │  Redaction    │     │  BatchSpanProc   │     │  Exporter    │  │  │
│  │  └───────────────┘     └─────────────────┘     └──────┬────────┘  │  │
│  │                                                        │           │  │
│  └────────────────────────────────────────────────────────────────────┘  │
│                                                           │               │
│                                                           ▼               │
│                                              ┌────────────────────────┐   │
│                                              │  OTLP Backend          │   │
│                                              │  (Opik / Jaeger /      │   │
│                                              │   Tempo / Honeycomb)   │   │
│                                              └────────────────────────┘   │
└──────────────────────────────────────────────────────────────────────────┘
```

The `OTelTracer` owns an OTel `TracerProvider` internally. On `StartSpan`, it creates both a Loom `*Span` (for the existing context propagation chain) and an OTel span (held in a `sync.Map` keyed by Loom `SpanID`). On `EndSpan`, it translates Loom attributes to `gen_ai.*` semantic conventions, applies privacy redaction, and ends the OTel span — letting the OTel SDK batch and export via OTLP HTTP.


## Components

### OTelTracer

**Responsibility**: Implement the `Tracer` interface, bridging Loom's span lifecycle to the OTel SDK while preserving Loom's context propagation model.

**File**: `pkg/observability/otel.go`

**Core Structure**:
```
┌──────────────────────────────────────────────────────┐
│                    OTelTracer                        │
│                                                      │
│  provider    *sdktrace.TracerProvider                │
│  tracer      otelTrace.Tracer                        │
│  activeSpans sync.Map  (loomSpanID → otelSpan)       │
│  redact      func(*Span) *Span  (privacy)            │
│  cfg         OTelConfig                              │
│                                                      │
│  StartSpan(ctx, name, opts) → (ctx, *Span)           │
│    1. Create Loom span (same as NoOpTracer)          │
│    2. Start OTel span via t.tracer.Start()           │
│    3. Store otelSpan in activeSpans[loom.SpanID]     │
│    4. Return context carrying Loom span              │
│                                                      │
│  EndSpan(span)                                       │
│    1. Calculate duration (same as all tracers)       │
│    2. Apply privacy redaction                        │
│    3. Load otelSpan from activeSpans                 │
│    4. Call translateAttrs(otelSpan, span.Attributes) │
│    5. Set OTel span status from span.Status          │
│    6. Call otelSpan.End()                            │
│                                                      │
│  Flush(ctx) → error                                  │
│    ForceFlush on TracerProvider                      │
│                                                      │
│  Shutdown(ctx) → error                               │
│    Graceful shutdown of TracerProvider               │
└──────────────────────────────────────────────────────┘
```

**OTel TracerProvider setup** at construction time:
```
NewOTelTracer(cfg OTelConfig):
  1. Build otlptracehttp.Exporter with cfg.Endpoint + cfg.Headers
  2. Build sdktrace.TracerProvider with:
       - BatchSpanProcessor(exporter)
       - Resource(service.name = cfg.ServiceName, ...)
  3. Register as global (optional) or keep local
  4. Return OTelTracer{provider, tracer, ...}
```

**Build tag**: No additional build tag required. OTel SDK packages are in `go.mod`. Consider `//go:build otel` for clean separation only if binary size is a concern.

**Invariants**:
```
∀ span s: s.SpanID ∈ activeSpans during [StartSpan, EndSpan]
∀ span s: activeSpans[s.SpanID] deleted after EndSpan
In-process child spans use the active parent OTel SpanContext
Cross-process children derive a remote parent from Loom IDs when no active parent exists
```


### Attribute Translation Layer

**Responsibility**: Map Loom's internal attribute constants (`AttrLLM*`, `AttrTool*`, etc.) to OTel's GenAI semantic conventions (`gen_ai.*`). This layer is what makes traces render correctly in Opik, Grafana, and other backends without custom configuration.

**File**: `pkg/observability/otel_attrs.go`

**Translation is applied at `EndSpan` time**, not `StartSpan` — attributes are often set by calling code between the two, so translation must happen on completion.

**Full attribute mapping** (see [Span Mapping Table](#span-mapping-table) for complete list).

**Span kind assignment** by span name prefix:

```
"llm.*"        → SpanKindClient   (outbound LLM API call)
"tool.*"       → SpanKindInternal (internal tool execution)
"agent.*"      → SpanKindInternal (agent orchestration)
"backend.*"    → SpanKindClient   (outbound backend query)
"mcp.*"        → SpanKindClient   (outbound MCP call)
"workflow.*"   → SpanKindInternal (orchestration)
default        → SpanKindInternal
```

**Rationale**: Span kind affects how backends display latency and error rates. LLM and backend calls are modelled as client calls because they initiate outbound I/O with measurable latency.

### Usage and Cost Provenance

**Responsibility**: Record on each `llm.completion` span how every usage counter and the cost were obtained, so that a value the provider never sent is not recorded, or exported, as an exact count or a known cost.

**Files**: `pkg/llm/usage_provenance.go` (types and rules), each provider client under `pkg/llm` (what its response contained), `pkg/llm/instrumented_provider.go` (`recordUsage`), `pkg/observability/embedded.go` (embedded-store fallback).

**Design problem**: `types.Usage` holds plain integers and a float. A response with no usage, a stream that ends without a usage chunk, and a response that reports `0` all produce the same `types.Usage`. Before provenance, `InstrumentedProvider` copied those numbers onto every span, so the exporter mapped them to `gen_ai.usage.*` as exact values. The exporter cannot repair this: it receives the same numbers in every case.

```
┌──────────────────────────┐   types.Usage (unchanged values)   ┌────────────────────────┐
│  Provider client         │───────────────────────────────────▶│ Usage consumers        │
│  (pkg/llm/<provider>)    │                                    │ (turn/session totals,  │
│                          │   LLMResponse.Metadata             │  budgets, scheduler,   │
│  decodes the response,   │   llm.usage_reported.<counter>     │  storage, quotas)      │
│  records which usage     │   llm.usage_unreported.<counter>   └────────────────────────┘
│  fields were present     │   llm.usage_estimated.<counter>
│                          │   llm.cost_unpriced / _estimated
└────────────┬─────────────┘
             │
             ▼
┌──────────────────────────┐   span attributes
│  InstrumentedProvider    │   reported   → llm.tokens.<counter> = value (0 included)
│  recordUsage()           │   unreported → llm.usage_unreported.<counter> = true
│                          │   estimated  → + llm.usage_estimated.<counter> = true
│                          │                + llm.usage_estimate.<counter> = value
│                          │   undeclared → previous behaviour
└────────────┬─────────────┘
             │
     ┌───────┴──────────────────────────────┐
     ▼                                      ▼
┌──────────────────────────┐   ┌──────────────────────────┐
│  OTLP exporter           │   │  Embedded store          │
│  absent counter →        │   │  token_count from        │
│  no gen_ai.usage.*       │   │  llm.usage_stored_total  │
│  flags → loom.llm.*      │   │  (types.Usage total)     │
└──────────────────────────┘   └──────────────────────────┘
```

**Usage counters**: input, output, total, cache read, cache write. Each maps to one `types.Usage` field and one `llm.tokens.*` attribute. For each counter a client declares one source:

| Source | Meaning | Span |
|---|---|---|
| Reported | The decoded response contained the counter's field. A field present with `0` is reported. | `llm.tokens.<counter>` with the value |
| Unreported | The provider defines the counter; the response did not contain it (absent or `null`). | no `llm.tokens.<counter>`; `llm.usage_unreported.<counter> = true` |
| Estimated | The client computed the value itself: the stream chunk-count fallback of the OpenAI-compatible, Azure OpenAI, Gemini and Anthropic clients, or a total the client sums over parts some of which were not reported. | as unreported, plus `llm.usage_estimated.<counter> = true` and `llm.usage_estimate.<counter>` = the value |
| Undeclared | The client says nothing: its provider does not define the counter, or the provider is not a loom client (a test double, a third-party `LLMProvider`). | as before provenance: input, output and total always; cache buckets when non-zero |

**Invariants**:

1. **Presence comes from structure, never from value.** A client decides reported/unreported from the members of the decoded JSON object (`llm.JSONFields`), from nil pointers (Bedrock Converse `TokenUsage`) or from the SDK's field metadata (`respjson.Field.Valid` in the Anthropic SDK). The stream chunk-count fallbacks that predate provenance still fire on a zero or missing total, because they set `types.Usage` values, which stay as they were (invariant 2). When a fallback puts a chunk count in, that counter is marked estimated, unless the provider reported it; when it puts nothing in (no streamed text), the counter keeps the source its field gave it, so a reported zero stays reported.
6. **A reported value reaches the span even when `types.Usage` holds another figure.** A streaming client builds its provenance from the usage events it received (`llm.UsageReport`), apart from the `types.Usage` it returns. When `types.Usage` holds a figure other than the reported one for a reported counter, the client writes the reported value into the response metadata as `llm.usage_value.<counter>`, and `InstrumentedProvider` records that value as `llm.tokens.<counter>`. Cases: the OpenAI-compatible and Azure OpenAI fallback writes the chunk count over a reported `completion_tokens` when `total_tokens` is absent; Gemini takes `usageMetadata` into `types.Usage` only from a chunk with a total; Anthropic writes each `message_delta`'s output count, so a later delta without one leaves 0; the Bedrock SDK stream takes only the output count from `message_delta`. A cost computed from such a `types.Usage` figure is computed from a count the provider did not report, so it is flagged unpriced.
2. **`types.Usage` is unchanged.** For every response, tokens, cache buckets, `RateLimitTokens`, `CostUSD` and `CostEstimated` are what the client returned before provenance. The chunk-count estimate stays in `OutputTokens` and `TotalTokens`, and the cost computed from it stays in `CostUSD`. Provenance adds metadata keys only.
3. **A total is reported only when the provider sent it, or when every component it is computed from was reported.** A client-computed sum is unreported when no part was reported, and estimated otherwise (a part was estimated, or some parts were not reported): the sum is a count the client computed, so it goes under the estimate key. When the provider sent input and output but no total, the sum of the two is reported (`ReportComputedTotal`, `SumSource`); the OpenAI-compatible and Azure OpenAI streams whose usage chunk has no total take this path, and their `types.Usage` total keeps the chunk-count fallback. Gemini does not take it: its total also counts thinking and tool-use prompt tokens that the response may give separately, so a Gemini total without `totalTokenCount` stays estimated.
4. **Cache-token semantics are unchanged.** Each client splits the prompt between `InputTokens` and the cache buckets as before (see the `types.Usage` comment). A client with no cache parsing (Azure OpenAI, Ollama) declares nothing about the cache buckets.
5. **No provenance key contains `token`, `secret`, `password` or `key`.** Span credential redaction treats keys containing `token` as possible credentials; the provenance and estimate keys are kept whatever their value.

**Cost provenance**: a client marks a `CostUSD` it computed from usage with the existing flags (`llm.cost_unpriced`, `llm.cost_estimated`, #668), through `llm.MarkCostProvenance`:

| Situation | `llm.cost_unpriced` | `llm.cost_estimated` | `CostUSD` |
|---|---|---|---|
| Published rate, every counter the formula uses reported | – | – | computed |
| Substitute or estimated rate (Anthropic Sonnet 4 card for an unknown model, Azure and OpenAI gpt-4o guess, Gemini 2.5 Flash default, Gemini tier averages for `gemini-3-pro` and `gemini-2.5-pro` outside the catalog (estimated), Mistral large, HuggingFace 1/1, the HuggingFace `Qwen/Qwen2.5-72B-Instruct` rate documented as an estimate, ReportUnpriced creator median) | true | true | computed |
| No rate (uncatalogued Bedrock model, ReportUnpriced with no priced catalog model) | true | – | 0 ("unknown") |
| A counter the formula uses is unreported or estimated, or `types.Usage` holds a figure other than its reported value (invariant 6) | true | – | computed, unchanged |
| Free local model (Ollama) | – | – | 0 (known) |
| Cost reported by the provider or gateway | – | – | reported |

Mistral and HuggingFace declare no cache counter: their APIs define none. The counters "the formula uses" differ by client: the OpenAI-compatible, Anthropic and Bedrock formulas price the cache buckets separately, so an unreported cache counter makes their cost unknown; the Azure OpenAI, Gemini, Mistral and HuggingFace formulas price the whole prompt and the output, so only those two counters count.

**Trade-offs**:

- **Metadata flags instead of presence in `types.Usage`.** Pointer fields or a presence bitmask in `types.Usage` would be exact, but every client and every consumer of `types.Usage` would change, and every summation would need a rule for unknown parts. Flags in `LLMResponse.Metadata` reach the span, which is where the problem is, and leave the consumers unchanged.
- **The estimate stays in `types.Usage`.** Removing the chunk count from `OutputTokens` would make the computed cost `0`, so budgets and session totals would count the call as free. Keeping it, and keeping it off the span as a token count, prevents both errors.
- **Strict presence on optional fields.** OpenAI's `prompt_tokens_details`, Gemini's `cachedContentTokenCount` (omitted when zero) and the Converse cache members are optional in their APIs. An absent optional field is still unreported, because loom does not infer a value from absence. A consequence: a client whose cost formula prices the cache buckets marks its cost unpriced when the response carries no cache figure (for example a Converse model without prompt caching, or an OpenAI-compatible server that sends no `prompt_tokens_details`).
- **Undeclared counters keep the old behaviour.** A provider that does not declare provenance is recorded as before, so test doubles and third-party providers are not affected.

**Compatibility limits**:

- A reader of span attributes that treats an absent counter as `0` sees the same value as before for a response without usage. For partial usage, a total that a client sums from parts some of which were not reported moves from `llm.tokens.total` to `llm.usage_estimate.total`, so such a reader sees `0` there unless it reads the estimate key. A total the client sums from reported parts (a stream whose usage chunk has input and output but no total) is now on the span as `llm.tokens.total`, where it was absent before.
- The embedded store keeps its stored token count. It reads `llm.usage_stored_total`, the total in `types.Usage` as `llm.tokens.total` carried it before provenance, so a reported total that differs from `types.Usage.TotalTokens` (invariant 6: an Anthropic stream whose later delta carries no output count, a Bedrock SDK stream whose `message_delta` carries input or cache counts) does not change the stored count or the aggregates over it. It falls back to `llm.tokens.total`, then `llm.usage_estimate.total`. Its `token_count` column is `NOT NULL` and still stores `0` for a span without usage, as before. `llm.usage_stored_total` contains no `token` segment, so credential redaction keeps it.
- Keeping `types.Usage` unchanged prevents new cost regressions. It does not change how budget and quota consumers treat an unknown cost already on `main` (an unpriced Bedrock call has `CostUSD = 0`); what a budget does with a flagged cost is tracked in #235.
- The `llm.call.completed` and `stream.completed` span events follow the same rule: an unreported or estimated count is left out of the event. The token metrics (`llm.tokens.input`, `llm.tokens.output`, cache metrics) and `llm.streaming.throughput` still read `types.Usage`: they are summed by metric consumers, and changing them would change those sums.
- Agent-level usage (the `conversation_loop` events and the `conversation.*` totals) sums `types.Usage` and does not read provenance.
- The legacy Bedrock `InvokeModelWithResponseStream` path (`chatStreamDisabled`) and the Converse stream path are disabled; the Converse "stream" falls back to `Chat`, which declares provenance.



### OTelConfig

**Responsibility**: Carry all configuration required to construct an `OTelTracer` and resolve from environment variables.

**File**: `pkg/observability/otel_config.go`

```
OTelConfig
  Endpoint       string            // OTLP HTTP endpoint URL
  Headers        map[string]string // Request headers (API keys, workspace IDs)
  Insecure       bool              // Use plaintext HTTP transport (local dev only)
  ServiceName    string            // resource: service.name
  ServiceVersion string            // resource: service.version
  Timeout        time.Duration     // Per-request timeout (default: 10s)
  FlushInterval  time.Duration     // BatchSpanProcessor flush interval (default: 5s)
  MaxBatchSize   int               // BatchSpanProcessor batch size (default: 512)
  Privacy        PrivacyConfig     // PII redaction (reused from HawkTracer)
```

**Standard OTel environment variable support** (resolved automatically if config fields are empty):

```
OTEL_EXPORTER_OTLP_TRACES_ENDPOINT    ← Endpoint
OTEL_EXPORTER_OTLP_TRACES_HEADERS     ← Headers (comma-separated key=value)
OTEL_SERVICE_NAME                      ← ServiceName
OTEL_SERVICE_VERSION                   ← ServiceVersion
```

These are the canonical env vars used by the OTel spec — any operator familiar with OTel will expect them to work.

For `looms serve` and `looms workflow`, these environment values configure an
already selected OTLP tracer. Set `observability.mode: otel` or an explicit
`observability.otlp_endpoint` to select OTLP. `OTEL_SERVICE_NAME` overrides
the command default (`looms` or `looms-workflow`) only after OTLP is selected.
A generic `OTEL_EXPORTER_OTLP_*` variable never changes an explicitly
configured Hawk or embedded tracer mode.

**Loom-specific fallback env vars** (when OTel standard vars are not set):

```
LOOM_OTLP_ENDPOINT      ← Endpoint
LOOM_OTLP_HEADERS       ← Headers
LOOM_OTLP_INSECURE      ← Insecure (default: false)
```


### Auto-Select Extension

**Responsibility**: Recognise `mode: otel` and construct an `OTelTracer`.

**File**: `pkg/observability/auto_select.go`

`TracerMode` constants:
```go
TracerModeAuto     TracerMode = "auto"
TracerModeService  TracerMode = "service"
TracerModeEmbedded TracerMode = "embedded"
TracerModeNone     TracerMode = "none"
TracerModeOTel     TracerMode = "otel"
```

The auto-selection heuristic for `TracerModeAuto` prefers `otel` mode when `OTLPEndpoint` is set.

**`cmd/looms/config.go` changes**:

```
ObservabilityConfig (existing fields unchanged):
  Enabled       bool
  Provider      string   // "hawk", "otlp"
  Mode          string   // "embedded", "service", "none", "otel"  ← add "otel"
  HawkEndpoint  string
  HawkAPIKey    string
  StorageType   string
  SQLitePath    string
  FlushInterval string

  OTLPEndpoint  string            // OTLP HTTP endpoint
  OTLPHeaders   map[string]string // auth headers
  OTLPInsecure  bool              // use plaintext HTTP transport (dev only)
```

**`cmd/looms/cmd_serve.go` change** — add one case to the tracer switch:

```
case "otel":
    otelTracer, err := observability.NewOTelTracer(observability.OTelConfig{
        Endpoint:    config.Observability.OTLPEndpoint,
        Headers:     config.Observability.OTLPHeaders,
        Insecure:    config.Observability.OTLPInsecure,
        ServiceName: config.Server.Name,
        Privacy:     privacyCfg,
    })
    if err != nil { ... fallback to NoOpTracer }
    tracer = otelTracer
```


## Key Interactions

### Span Export Flow

```
Agent Code      OTelTracer       OTel SDK          OTLP HTTP
    │               │                │                  │
    ├─ StartSpan ──▶│                │                  │
    │               ├─ newLoomSpan   │                  │
    │               ├─ tracer.Start ▶│                  │
    │               │◀─ otelSpan ────┤                  │
    │               ├─ store(loomID, otelSpan)           │
    │◀─ (ctx, span) ┤                │                  │
    │               │                │                  │
    ├─ span.SetAttr  │                │                  │
    ├─ span.AddEvent │                │                  │
    │               │                │                  │
    ├─ EndSpan ─────▶│                │                  │
    │               ├─ calcDuration   │                  │
    │               ├─ redact(span)   │                  │
    │               ├─ translateAttrs │                  │
    │               ├─ load otelSpan  │                  │
    │               ├─ otelSpan.SetAttributes            │
    │               ├─ otelSpan.SetStatus                │
    │               ├─ otelSpan.End ─▶│                  │
    │               │                ├─ BatchProc.OnEnd  │
    │               │                │  (buffered)       │
    │               │                │                  │
    │               │                │ (batch full / tick)
    │               │                ├─ POST /v1/traces ▶│
    │               │                │◀─ 200 OK ─────────┤
    │               │                │                  │
```

**Invariant**: `otelSpan.End()` is called exactly once per `StartSpan`, via `defer tracer.EndSpan(span)`. The OTel SDK enforces single-end semantics; double-end is a no-op in the SDK.


### Attribute Translation Flow

```
Loom Span.Attributes        translateAttrs()        OTel Span
  {                               │                  .SetAttribute(
    "llm.provider": "anthropic"   ├── gen_ai.system      "gen_ai.system", "anthropic")
    "llm.model": "claude-..."     ├── gen_ai.request.model  "claude-...")
    "llm.tokens.input": 1234      ├── gen_ai.usage.input_tokens  1234)
    "llm.tokens.output": 567      ├── gen_ai.usage.output_tokens  567)
    "llm.cost": 0.0023            ├── (pass-through as "loom.llm.cost")
    "tool.name": "query_db"       ├── gen_ai.tool.name  "query_db")
    "session.id": "abc-123"       ├── session.id  "abc-123")
    "error.message": "timeout"    └── exception.message  "timeout")
  }
```

**Pass-through rule**: Loom attributes with no OTel equivalent are forwarded with a `loom.` prefix. This preserves Loom-specific metadata (e.g., `loom.llm.cost`, `loom.pattern.name`) without polluting the `gen_ai.*` namespace.

**Privacy-first ordering**: Redaction runs before translation. Attributes removed by the redactor are never passed to `translateAttrs`.


## Data Structures

### OTelConfig Struct

**Definition** (`pkg/observability/otel_config.go`):
```
OTelConfig
  Endpoint       string            Required. Full OTLP HTTP URL including path.
  Headers        map[string]string Optional. Authorization, workspace, project headers.
  Insecure       bool              Optional. Selects plaintext HTTP transport. Dev only.
  ServiceName    string            Populates resource attribute service.name.
  ServiceVersion string            Populates resource attribute service.version.
  Timeout        time.Duration     Per-export request timeout. Default: 10s.
  FlushInterval  time.Duration     BatchSpanProcessor schedule delay. Default: 5s.
  MaxBatchSize   int               BatchSpanProcessor max export batch size. Default: 512.
  Privacy        PrivacyConfig     Reused from HawkTracer. PII + credential redaction.
```

**Invariants**:
```
Endpoint != ""                   (validated at construction)
Timeout > 0                      (defaults to 10s if zero)
MaxBatchSize > 0                 (defaults to 512 if zero)
```


### Span Mapping Table

Loom attribute constants (`pkg/observability/instrumentation.go`) → OTel GenAI semantic conventions (OTel semconv v1.28+):

| Loom Constant | Loom Value | OTel Attribute | Notes |
|---|---|---|---|
| `AttrLLMProvider` | `"anthropic"` | `gen_ai.system` | |
| `AttrLLMModel` | `"claude-sonnet-4-5"` | `gen_ai.request.model` | |
| `AttrLLMInputTokens` | `1234` | `gen_ai.usage.input_tokens` | |
| `AttrLLMOutputTokens` | `567` | `gen_ai.usage.output_tokens` | |
| `AttrLLMCacheReadTokens` | `890` | `gen_ai.usage.cache_read_input_tokens` | |
| `AttrLLMTemperature` | `0.7` | `gen_ai.request.temperature` | |
| `AttrLLMMaxTokens` | `4096` | `gen_ai.request.max_tokens` | |
| `AttrLLMStopReason` | `"end_turn"` | `gen_ai.response.finish_reasons` | wrapped as array |
| `AttrToolName` | `"query_db"` | `gen_ai.tool.name` | |
| `AttrSessionID` | `"sess-abc"` | `session.id` | resource attr |
| `AttrAgentID` | `"agent-1"` | `loom.agent.id` | no OTel equiv → prefix |
| `AttrLLMCost` | `0.0023` | `loom.llm.cost` | no OTel equiv → prefix |
| `AttrPatternName` | `"sql-analysis"` | `loom.pattern.name` | no OTel equiv → prefix |
| `AttrErrorMessage` | `"timeout"` | `exception.message` | OTel exception semconv |
| `AttrErrorType` | `"DeadlineExceeded"` | `exception.type` | |
| `ResourceAttrServiceName` | `"looms"` | `service.name` | resource attribute |
| `ResourceAttrServiceVersion` | `"1.3.0"` | `service.version` | resource attribute |

**Span name pass-through**: Loom span names (`llm.completion`, `tool.execute`, `agent.chat`, etc.) are forwarded as-is to OTel. These are already meaningful; backends display them in their trace UIs without transformation.


## Algorithms

### Loom-to-OTel Span Bridge

**Problem**: Loom's `Span` and OTel's `trace.Span` have different lifecycle models. Loom spans are value types (`*Span` struct); OTel spans are interface values managed internally by the SDK. They must be paired for the duration of a Loom span's life.

**Solution**: `sync.Map` pairing by `SpanID`.

```
StartSpan(ctx, name, opts):
  loomSpan = newLoomSpan(ctx, name, opts)          // same as NoOpTracer
  otelCtx, otelSpan = t.tracer.Start(ctx, name,
    trace.WithTimestamp(loomSpan.StartTime),
    trace.WithSpanKind(spanKindFor(name)),
  )
  t.activeSpans.Store(loomSpan.SpanID, otelSpan)
  return ContextWithSpan(otelCtx, loomSpan), loomSpan

EndSpan(span):
  span.EndTime = now()
  span.Duration = span.EndTime - span.StartTime
  redacted = t.redact(span)                        // privacy filter
  raw, ok = t.activeSpans.LoadAndDelete(span.SpanID)
  if !ok: return                                   // span was never started (no-op)
  otelSpan = raw.(trace.Span)
  translateAttrs(otelSpan, redacted.Attributes)
  for _, event := range redacted.Events:
    otelSpan.AddEvent(event.Name, ...)
  if redacted.Status.Code == StatusError:
    otelSpan.SetStatus(codes.Error, redacted.Status.Message)
  otelSpan.End(trace.WithTimestamp(span.EndTime))
  t.activeSpans.Delete(span.SpanID)                // cleanup (LoadAndDelete covers this)
```

**Complexity**: O(1) amortised for `sync.Map` operations.

**Race safety**: `sync.Map` is goroutine-safe. Loom's context propagation ensures `EndSpan` is called by the same goroutine that called `StartSpan` (via `defer`), so no concurrent access to the same `SpanID` entry occurs in practice. `sync.Map` handles the edge case where it could.

**TraceID / SpanID format**: OTel uses 128-bit trace IDs and 64-bit span IDs in W3C hex format. Loom uses UUID strings. The bridge converts Loom UUIDs to OTel IDs by stripping hyphens and truncating / zero-padding to the required byte lengths.


### GenAI Attribute Translation

**Problem**: Backends identify LLM spans by the presence of `gen_ai.*` attributes. Without translation, Opik and Grafana would show raw Loom attribute names (`llm.model`, `llm.tokens.input`) instead of recognised GenAI fields.

**Solution**: Static lookup table applied at `EndSpan`.

```
translateAttrs(otelSpan trace.Span, attrs map[string]interface{}):
  for key, value in attrs:
    if otelKey = loomToGenAI[key]; otelKey != "":
      otelSpan.SetAttribute(otelKey, value)
    else:
      otelSpan.SetAttribute("loom." + key, value)   // preserve with namespace
```

`loomToGenAI` is a `map[string]string` constant defined in `otel_attrs.go`. Lookups are O(1). The table is initialised once at package init.

Supported, permitted attributes are exported under their canonical `gen_ai.*`
name or a `loom.*` fallback. Privacy rules can remove attributes, and values
that cannot be encoded are omitted and reported.


## Design Trade-offs

### Decision 1: Full OTelTracer vs. OTLPSpanExporter on EmbeddedTracer

**Option A — Full OTelTracer** (recommended):
- Implements `Tracer` interface directly
- Owns the OTel `TracerProvider`
- Configured via `mode: otel` in `looms.yaml`
- Works without `EmbeddedTracer`

**Option B — OTLPSpanExporter**:
- Implements `SpanExporter` interface
- Attached to `EmbeddedTracer` via `WithSpanExporter`
- Enables simultaneous local storage + OTLP export
- Cannot be used standalone (requires `EmbeddedTracer`)

**Chosen: Option A** for the primary implementation, with Option B available as a composition pattern.

**Rationale**:
- Option A is a first-class deployment mode — operators configure a single endpoint and do not need embedded storage
- Option A matches the `HawkTracer` pattern exactly, keeping the codebase consistent
- Option B is still useful for hybrid deployments (local SQLite + remote Opik) and can be built on top of Option A's REST client code without duplication

**Consequences**:
- Two code paths to maintain (OTelTracer + optional OTLPSpanExporter)
- Option A cannot simultaneously write to embedded storage — hybrid mode requires Option B

---

### Decision 2: Translate Attributes at EndSpan vs. at Export

**Option A — Translate at EndSpan** (chosen):
- Attribute translation happens inside `OTelTracer.EndSpan`
- OTel span carries `gen_ai.*` natively
- No custom exporter needed

**Option B — Translate in a custom SpanProcessor**:
- OTel span carries raw Loom attributes
- A `SpanProcessor.OnEnd` transforms to `gen_ai.*` before the exporter sees them

**Chosen: Option A**.

**Rationale**:
- Simpler — no custom `SpanProcessor` to implement or test
- Translation is co-located with the bridge logic in `otel.go`
- `gen_ai.*` attributes are what backends want; there is no value in carrying both

**Consequences**:
- Translated attributes are immutable after `EndSpan` (the OTel span has already ended)
- Cannot inspect raw Loom attributes after export; they are preserved only in redacted form within `loom.*` prefixed attributes

---

### Decision 3: HTTP-only (no gRPC OTLP)

**Chosen: HTTP only** (`otlptracehttp`).

**Rationale**:
- Opik's OTLP endpoint is HTTP-only (no gRPC port documented)
- `otlptracehttp` is already in `go.mod`; `otlptracegrpc` is not — avoiding a new dependency
- All major backends accept OTLP HTTP; gRPC adds latency for span sizes typical in Loom

**Consequences**:
- gRPC-only backends (rare) are not supported
- Binary size remains smaller (one exporter package vs. two)
- Can add `otlptracegrpc` later without breaking the interface


## Constraints and Limitations

### Constraint 1: HTTP-Only OTLP Transport

**Description**: OTel gRPC transport is not implemented.

**Rationale**: Opik, Jaeger (HTTP mode), Grafana Tempo, and Honeycomb all accept OTLP HTTP. gRPC requires an additional dependency not currently in `go.mod`.

**Impact**: Backends that accept only gRPC OTLP will not receive traces.

**Workaround**: Deploy an OTel Collector in front of the gRPC-only backend; configure `otlp_endpoint` to point at the Collector's HTTP receiver.

---

### Constraint 2: No OTel Metrics Export

**Description**: `RecordMetric` data is not exported to the OTLP backend. Loom metrics (token counts, call rates, latency histograms) remain internal to the process.

**Rationale**: OTel metrics export requires `go.opentelemetry.io/otel/sdk/metric`, which is not in `go.mod`. Adding it is a non-trivial dependency bump.

**Impact**: Backend dashboards cannot display aggregate LLM cost or throughput metrics from Loom.

**Workaround**: Backends can derive metrics from spans (token counts appear on `llm.completion` spans). Dedicated metrics export is a planned follow-up.

---

### Constraint 3: Single-Process Trace Scope

**Description**: Traces do not cross process boundaries. If Loom makes an outbound HTTP call to another Loom instance, trace context is not propagated via W3C `traceparent` headers.

**Rationale**: Loom is a single-process server. Multi-process trace propagation requires injecting/extracting OTel context from outbound HTTP requests, which is not part of the current scope.

**Impact**: Multi-agent workflows where agents run in separate processes will show disconnected traces in the backend.

**Workaround**: Manual TraceID correlation using `ContextWithTraceID`.

---

### Constraint 4: Opik Rate Limit

**Description**: Opik Cloud imposes a 10,000 events/minute ingestion limit. A busy Loom instance emitting many spans per second may breach this.

**Mitigation**: OTel's `BatchSpanProcessor` (default max batch 512 spans, 5s interval) naturally smooths burst traffic. The `MaxBatchSize` and `FlushInterval` fields in `OTelConfig` allow tuning for high-throughput deployments.


## Performance Characteristics

### Additional Latency per Span

| Operation | Added Latency (vs. NoOpTracer) | Notes |
|---|---|---|
| `StartSpan` | +2–5µs | OTel SDK span start + `sync.Map` store |
| `EndSpan` (no redaction) | +5–15µs | Attribute translation + OTel span end + BatchProc.OnEnd |
| `EndSpan` (with redaction) | Not measured for the current implementation | Pattern matching and nested-value inspection add work |
| Background batch export | 0 (async) | BatchSpanProcessor goroutine, does not block caller |

These are additive to the existing NoOpTracer baseline (~1µs per StartSpan / EndSpan).

### Memory Usage

| Component | Size |
|---|---|
| `sync.Map` entry (per open span) | ~200 bytes |
| OTel SDK BatchSpanProcessor buffer | 512 spans × ~1KB ≈ 512KB |
| `OTelConfig` + TracerProvider overhead | ~50KB |
| **Total steady-state** | **~600KB** |

Peak memory occurs when the batch is full (512 spans buffered). For typical Loom workloads (< 50 concurrent spans), steady-state memory is well under 100KB.

### Export Throughput

BatchSpanProcessor defaults:
- Max export batch size: 512 spans
- Schedule delay: 5s
- Sustained throughput: 512 / 5s = ~100 spans/s

Opik rate limit: 10,000 events/min ≈ 167 events/s. At 100 spans/s, Loom stays within this limit with ~40% headroom.


## Concurrency Model

**OTelTracer itself is goroutine-safe** by design:

- `sync.Map`: Used for `activeSpans` — concurrent read/write/delete without external locking
- OTel SDK `TracerProvider` and `BatchSpanProcessor`: Goroutine-safe by OTel SDK contract
- `otlptracehttp.Exporter`: Goroutine-safe; uses connection pooling internally
- Privacy redaction (`redact()`): Stateless function, no shared state

**Background export goroutine**: Owned entirely by the OTel SDK's `BatchSpanProcessor`. Loom does not need to manage it. `TracerProvider.Shutdown()` signals the goroutine to drain and exit.

**Shutdown sequence**:
```
OTelTracer.Shutdown(ctx):
  1. provider.ForceFlush(ctx)    ← drain buffered spans
  2. provider.Shutdown(ctx)      ← stop background goroutine, close exporter
  3. Return error if context expires
```

This is called from Loom server's graceful shutdown path. The existing `cmd_serve.go` shutdown chain will invoke `tracer.Flush(ctx)`, which forwards to `provider.ForceFlush`.


## Error Handling

### Strategy

The `OTelTracer` follows the same best-effort strategy as `HawkTracer`:
- Export failures are **logged but not propagated** to the calling agent
- A failed export does not affect agent execution
- The OTel SDK internally retries transient HTTP failures (5xx, network errors) via `otlptracehttp`'s built-in retry policy

### Error Categories

| Error | Handling | Recovery |
|---|---|---|
| OTLP endpoint unreachable at startup | Log warning, return NoOpTracer | Fix endpoint config and restart |
| Transient export failure (5xx) | OTel SDK retries (3 attempts, exponential backoff) | Automatic |
| 401 Unauthorized | OTel SDK logs error, drops batch | Fix `otlp_headers` auth token |
| `sync.Map` miss on EndSpan | No-op, log at debug level | Not an error — span may have been created before OTelTracer replaced NoOpTracer |
| TracerProvider.Shutdown timeout | Log warning, return context error | Increase shutdown timeout |


## Security Considerations

### Export-time redaction

When a privacy flag is enabled, `OTelTracer.EndSpan` applies `PrivacyConfig`
to a copy before translating span and event attributes and exporting the
status message. Credential redaction drops recognized credential-named span
and event keys and replaces recognized credential values in text and supported
JSON-marshalable nested maps and lists. PII redaction replaces supported
email, phone, SSN and card patterns in strings, including nested map keys,
nested values and the status message.
Nested values are encoded as JSON for OTLP. A top-level `error` or
`fmt.Stringer` value without its own JSON or text encoding is exported as its
string form (an error as its message, a `time.Duration` as `1.5s`), and that
string goes through the same redaction; JSON would encode these as `{}` or a
nanosecond count. Such values nested inside a map or list are still encoded
as JSON. A value whose JSON form is a string, such as a `time.Time`, exports
as that string without JSON quotes (`2026-12-02T10:30:00Z`), with or without
redaction. Before #643 these values exported as their `%v` text (for
`time.Time`, `2026-12-02 10:30:00 +0000 UTC`), so consumers that parse that
format need to change. A `[]string` value exports as an OTLP string array;
before #643 it was one `%v` string (`"[file_read graph_memory]"`), so
queries on `loom.llm.tools.names` and `loom.llm.tool_calls.names` change.
Attributes containing nonempty
byte slices or byte arrays that may be serialized are omitted when privacy is
enabled, since encoding them first could hide credentials in base64 or numeric
data; `json.RawMessage` is inspected as JSON instead. Attributes that cannot
be inspected or encoded, including objects whose redacted keys collide, are
omitted and reported through the OpenTelemetry error handler without their
contents. The caller's span and event attributes are not mutated.

The shared credential-key rule normalizes separators and camelCase before
matching. Substrings such as `password`, `secret` and `cookie` mark a
credential anywhere in a key, which also drops keys such as `password_policy`
and `secretary`; the rule drops a value rather than risk exporting it. Any key
containing `token` is a credential (`token_value`, `access_token_value`,
`csrftoken`), as in Hawk's filter before #643, with one explicit exception: an
LLM token count. A count is a key with a `tokens` segment and a counter
segment such as `max`, `input`, `output`, `total`, `llm`, `usage`, `estimate`,
`target` or `saved` (`max_tokens`, `llm.tokens.input`, `estimate_tokens`,
`tokens_saved`), or a `token` segment followed by a count
word (`input_token_count`, `token_usage`), and no credential qualifier such as
`access`, `refresh`, `session` or `api`. A plural key without counter context
(`github_tokens`, `bot_tokens`) is a credential.

The exception needs a count as the value. A token-count name, or a bare
`tokens` key (which several Loom spans and events use for a count), is kept
only when its value is a whole number: an integer, or a string of digits,
which is what Loom's producers record under these names. Any other value
under such a name is dropped: a string, a fraction, a boolean, null, an
object or an array. A name that reads as a metric says nothing about its
value, so `{"max_tokens":"<secret>"}` is redacted. The same decision is used
for OTLP span and event attributes, nested values, JSON in text and
`name=value` text, and by Hawk, for attribute keys and string values, when
`RedactCredentials` is on. As an
accepted trade-off, a secret made only of digits under a count name is
exported as a count. API keys are matched by segment: an
`api` segment followed later by `key`, or a segment ending in `apikey`, so
`rapid_key` is not an API key. Opaque secrets under keys that are not
credential-named may still not match any value pattern.

`HawkTracer` uses the same key rule. With `RedactCredentials` on it now also
redacts recognized credentials in string span and event attribute values and
in the status message; before #643 it only dropped credential-named span
attributes and left values and event attributes unchanged. Hawk queries or
dashboards that match on such values may see `[REDACTED]` where they saw the
original text. Hawk does not apply the OTLP nested-value pass.

The shipped entry points do not turn Hawk's export pass on. `looms serve` and
`looms workflow` with `mode: service`, the HITL command, and
`NewAutoSelectTracer` in service mode without `AutoSelectConfig.Privacy`
build `HawkConfig` with no `PrivacyConfig`, so `RedactCredentials` and
`RedactPII` are both false and Hawk's export pass does not run (reconciling
older architecture docs and deciding whether shipped Hawk entry points should
enable `PrivacyConfig` is tracked in
[#716](https://github.com/teradata-labs/loom/issues/716)). The record-time
fields (`message.preview`, `response.preview`, `recall.query`, the
`llm.thinking` event `content`, and `turn.llm_response` `response_preview`
and `thinking`) are redacted before any tracer sees them, Hawk included.
Every other attribute and the status message go to Hawk from these binaries
unredacted, as on `main`. The Hawk export behaviour described above applies
only to code that sets `HawkConfig.Privacy` itself.

Value patterns include `name=value` and `name: value` pairs anywhere in text,
including after an earlier `label:` clause (`auth failed: password=…`), and
the password in URL userinfo (`postgres://user:…@host`, the user name is
kept). The userinfo password runs to the last `@` before the host, so a raw
`@`, `/` or `#` in the password is covered. A port of at most five digits
followed by `/`, `?` or `#` is read as host and port, not a password, so
`https://host:8080/p?email=a@b.com` is kept whole; as a consequence, a
password such as `8080/x` is not redacted. DSNs without a scheme are covered
in two forms, `user:password@tcp(host:port)/db` (also `unix` and `udp`) and
`user:password@host:port`; the password may contain `:` and `@`.

JSON keys in text are read as the decoder reads them in a complete document.
The text patterns accept a key written with `\uXXXX` or `\/` escapes and
decode it before it is classified, and they accept keys that contain a space,
`/` or `:`, which the key rule folds to `_`. `{"pass\u0077ord":"x"}` and
`{"api key":"x"}` are therefore redacted when the JSON is embedded in text,
escaped inside a string, or cut by the preview window, as they are when the
value is a complete JSON document. A number or literal under a credential key
in escaped JSON is redacted too. Keys that use other escapes, or that are not
quoted, are matched by their literal characters only.

The `name=value` scan is linear in the length of the text: it matches a value
only after a credential name, so a chain such as `a=a=a=…` is not rescanned
once per name. Before this, 16 KB of such a chain took about 1.3 s on the
span-end path. The closing parentheses kept after an unquoted credential
value (`connect(password=…)`) are taken as one slice; building them one at a
time made `password=x` followed by 100,000 `)` allocate about 10 GB.

`AllowedAttributes` bypasses both rules of the export-time pass for the named
span or event attribute. The record-time previews Loom writes are already
redacted when they are written, so allow-listing one of their keys
(`message.preview`, `response.preview`, `recall.query`, the `llm.thinking`
content and the `turn.llm_response` fields) does not export it unredacted
(making record-time redaction follow `PrivacyConfig` is tracked in
[#721](https://github.com/teradata-labs/loom/issues/721)). `query.preview`,
the workflow prompt attributes and any attribute an embedder sets directly are
not redacted at record time, so allow-listing them exports them as written
(redacting the first two at record time is tracked in
[#725](https://github.com/teradata-labs/loom/issues/725)).
It is currently programmatic-only; exposing an allow-list key in `looms.yaml`
is tracked in [#717](https://github.com/teradata-labs/loom/issues/717).
Resource attributes are outside this pass. `looms serve` enables both flags;
auto-selection enables both when its privacy setting is omitted. A directly
constructed `OTelConfig` uses its supplied flags, whose zero values are false.
Patterns do **not** detect every secret or PII value, including secrets encoded
in formats the patterns do not recognize.

### Record-time previews and local storage

`RedactPreview` and `RedactPreviewWhole` are separate record-time helpers: they
redact at most the first 4,096 runes, with at most one rune of lookahead to
detect additional content, then retain up to 200 redacted runes and append an
ellipsis if the redacted window is longer.
`RedactText` makes at most eight passes; if the eighth still changes the text,
it returns `[REDACTED]` for the whole input. Bounding the window limits preview
work independently of the remaining document length. An unfinished recognized
credential value at the window edge is conservatively removed.

The `pkg/agent` (`message.preview`, `response.preview`, `recall.query`) and
`pkg/llm` (`message.preview`, `response.preview`, and the `llm.thinking` event
`content`) preview call sites use `RedactPreview` before truncating so values
crossing the 200-rune edge are not cut into unredacted fragments and
`llm.thinking` event content stays bounded (`llm.thinking.length` records the
full byte length). The `turn.llm_response` event keeps its own limits
(`response_preview` 500 bytes, `thinking` 2,000 bytes, `...` marker) and
redacts first with `RedactWindow`, which is the redaction step of
`RedactPreview` without the truncation: it redacts the first 4,096 runes and
returns them, and the caller truncates the result. A producer that truncates
first exports the head of a credential, card number or email address that
crosses its cut, because the exporter cannot recognize the fragment.
Record-time redaction happens before the span reaches a tracer, so these
previews are redacted for every tracer, including Hawk and the embedded
tracer, whatever their privacy settings.

Two producers still truncate before export and can leave such a fragment:
`query.preview` in `pkg/fabric` (500 bytes) and the workflow prompt
attributes in `pkg/orchestration` (`pipeline.initial_prompt`,
`fork_join.prompt`, `swarm.question`, `conditional.condition_prompt`, 100
bytes). Redacting them at record time would also change what the Hawk and
embedded tracers store, so they are not changed here. The planned
input/output instrumentation in
[#645](https://github.com/teradata-labs/loom/issues/645) will use the helpers.

Redaction runs every credential and PII pattern over the window, so the
agent and LLM call sites build no preview for a span from a tracer that
drops spans: `Span.IsRecording()` is false only for nil spans and spans from
`NoOpTracer`, which is the tracer when tracing is off. Export-time redaction does not rewrite the local
`eval_runs` record or automatically protect other stores. `GetTrace` does not
yet have the owner access check tracked in
[#601](https://github.com/teradata-labs/loom/issues/601); redaction is not a
substitute for that check. The local trace-store work is tracked in
[#649](https://github.com/teradata-labs/loom/issues/649).

### Transport Security

- HTTPS is strongly recommended for the `otlp_endpoint` in any non-local deployment
- `OTelConfig.Insecure = true` selects plaintext HTTP and must only be used for local development
- API keys are passed in HTTP headers (not query parameters), consistent with industry practice
- `otlp_headers` may contain credentials and must be supplied through environment-backed configuration

### Header Exposure

`otlp_headers` may contain bearer tokens. Use HTTPS for every non-local deployment and avoid literal secrets in checked-in YAML.


## Backend Compatibility

Any backend that accepts OTLP HTTP `POST /v1/traces` is compatible. The following have been analysed:

| Backend | OTLP HTTP | GenAI semconv | Notes |
|---|---|---|---|
| **Opik** (cloud) | ✅ | ✅ | `https://www.comet.com/opik/api/v1/private/otel/v1/traces`; requires `Authorization` header |
| **Opik** (self-hosted) | ✅ | ✅ | `http://<host>/api/v1/private/otel/v1/traces` |
| **Jaeger** (≥ v1.35) | ✅ | ⚠️ partial | Port 4318; GenAI attrs displayed as raw tags |
| **Grafana Tempo** | ✅ | ⚠️ partial | Port 4318; GenAI attrs available via TraceQL |
| **Honeycomb** | ✅ | ✅ | Renders `gen_ai.*` natively in LLM query panel |
| **Datadog** | ✅ | ✅ | `https://trace.agent.datadoghq.com`; maps to LLM Observability product |
| **New Relic** | ✅ | ⚠️ partial | OTLP endpoint at `otlp.nr-data.net:4318` |
| **OTel Collector** | ✅ | N/A | Use as proxy/fan-out to multiple backends |

The config change to switch backends:

```yaml
# looms.yaml
observability:
  enabled: true
  mode: otel
  otlp_endpoint: http://localhost:5173/api/v1/private/otel/v1/traces  # Opik local
  otlp_headers:
    Authorization: "Bearer <opik-api-key>"

# Switch to Jaeger — no code change needed:
  otlp_endpoint: http://jaeger:4318/v1/traces
  otlp_headers: {}
```


## Related Work

### OpenTelemetry

The OTel specification (CNCF, 2019) defines the Traces API, SDK, and OTLP. Loom's `Tracer` interface predates OTel adoption and was designed independently with a similar but not identical API. The bridge approach (wrapping Loom spans inside OTel spans) is the standard integration pattern for non-OTel frameworks.

- **OTel Go SDK**: `go.opentelemetry.io/otel/sdk/trace` — `TracerProvider`, `BatchSpanProcessor`
- **OTel GenAI Semantic Conventions**: Draft specification defining `gen_ai.*` attribute names for LLM tracing (OTel semconv v1.28+)

### Opik

Opik (Comet ML, 2024) is an LLM observability platform that supports both a native Python SDK and OTLP ingestion. Its OTLP support uses the standard `gen_ai.*` semantic conventions, making it compatible with the translation layer described here without Opik-specific code.

### HawkTracer (existing)

The `HawkTracer` (`pkg/observability/hawk.go`) is the reference implementation for Loom's export pattern: batched async HTTP export with retry and privacy redaction. `OTelTracer` follows the same structural pattern but delegates batching and retry to the OTel SDK's `BatchSpanProcessor` rather than implementing them directly.


## References

1. OpenTelemetry. (2024). *OpenTelemetry Protocol (OTLP) Specification*. https://opentelemetry.io/docs/specs/otlp/

2. OpenTelemetry. (2024). *Semantic Conventions for GenAI systems*. https://opentelemetry.io/docs/specs/semconv/gen-ai/gen-ai-spans/

3. OpenTelemetry Go SDK. (2024). `go.opentelemetry.io/otel` v1.43.0. https://pkg.go.dev/go.opentelemetry.io/otel

4. Comet ML. (2024). *Opik OpenTelemetry Integration*. https://www.comet.com/docs/opik/integrations/opentelemetry

5. W3C. (2021). *Trace Context Level 1*. https://www.w3.org/TR/trace-context/


## Further Reading

### Architecture

- [Observability Architecture](observability.md) — Current tracer design, HawkTracer, EmbeddedTracer
- [Agent System Design](agent-system-design.md) — Where spans are emitted in the conversation loop
- [Loom System Architecture](loom-system-architecture.md) — Overall system context

### Reference

- `pkg/observability/interface.go` — `Tracer` and `SpanExporter` interfaces
- `pkg/observability/instrumentation.go` — All span name and attribute constants
- `pkg/observability/hawk.go` — Reference implementation for export + privacy redaction pattern
- `cmd/looms/config.go` — `ObservabilityConfig` struct (where `OTLPEndpoint` fields will be added)
