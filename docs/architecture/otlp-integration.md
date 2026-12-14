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
  - [GenAI and OpenInference Attribute Export](#genai-and-openinference-attribute-export)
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
2. **Standard attribute mapping**: Loom attributes translate to OTel GenAI semantic conventions (`gen_ai.*`), and OpenInference attributes (`openinference.span.kind`, `input.value`, `llm.token_count.*`) are derived for backends that read them, such as Arize Phoenix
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
pkg/observability/otel_attrs.go   ✅  Loom → gen_ai.* / OpenInference export (exportAttributes)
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
│    4. exportAttributes(name, attrs) → SetAttributes  │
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

**Responsibility**: Map Loom's internal attribute constants (`AttrLLM*`, `AttrTool*`, etc.) to OTel's GenAI semantic conventions (`gen_ai.*`) and derive the OpenInference attributes Arize Phoenix reads. One mapping serves every OTLP backend; there is no per-backend configuration.

**Target vocabularies**:
- OTel GenAI registry at revision `e6658f14c9d9ea0760825f029cb82e7673f48fab` (2026-11-06). These conventions have Development status, not Stable: recheck the revision before changing a `gen_ai.*` name or value.
- OpenInference semantic conventions (`openinference.span.kind`, `input.value`, `output.value`, `llm.token_count.*`, `llm.cost.total`, `tool.name`, `metadata`).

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
    │               ├─ exportAttrs    │                  │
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
Loom Span (redacted)                exportAttributes(name, attrs)              OTel span
┌──────────────────────────┐      ┌──────────────────────────────────┐      ┌────────────────────┐
│ name: "llm.completion"   │      │ 1. kind = explicit               │      │ one attribute per  │
│ llm.provider: "gemini"   │─────▶│    openinference.span.kind,      │─────▶│ key, sorted by key │
│ llm.tokens.input: 240    │      │    else table by exact name,     │      │                    │
│ llm.tokens.cache_read:   │      │    else CHAIN                    │      │ gen_ai.system /    │
│   1600                   │      │ 2. each Loom key, sorted:        │      │ gen_ai.provider.   │
│ llm.tokens.output: 112   │      │    loomToGenAI │ llmUsageToGenAI │      │   name: gcp.gemini │
│ llm.tokens.input_        │      │    (LLM only) │ passthrough │    │      │ gen_ai.usage.      │
│   includes_cache: false  │      │    "loom." + key; plus           │      │   input_tokens 1840│
│ message.preview: "..."   │      │    loomAlsoExport second keys    │      │ llm.token_count.   │
│ llm.tools.names: [a, b]  │      │ 3. derived values fill free keys │      │   prompt 1840      │
└──────────────────────────┘      │    (kind, input/output.value,    │      │ input.value "..."  │
                                  │    LLM token counts and cost)    │      │ loom.llm.tools.    │
                                  └──────────────────────────────────┘      │   names [a, b]     │
                                                                            └────────────────────┘
```

**Key rules**:
- **Mapped keys**: `loomToGenAI` applies on every span. Per-call usage keys (`llm.tokens.*`, `llm.cost.usd`) map to `gen_ai.usage.*` on LLM spans only; on other spans they stay `loom.*`.
- **Pass-through**: keys that already have OpenInference or OTel names export unchanged: `openinference.*`, `input.*`, `output.*`, `llm.token_count.*`, `llm.cost.*` (Loom's own `llm.cost.usd` excepted), `llm.invocation_parameters`, `llm.input_messages.*`, `llm.output_messages.*`, `llm.prompt_template.*`, `tool.parameters`, `tool.description`, `tool.id`, `retrieval.documents.*`, `reranker.*`, `embedding.*`, `graph.node.*`, `agent.name`, `metadata` (exact; `metadata.*` stays prefixed), `tag.tags`, `gen_ai.*`.
- **Everything else** is forwarded with a `loom.` prefix, so Loom-specific metadata (`loom.llm.duration_ms`, `loom.pattern.name`, `loom.conversation.*`) never collides with a standard name.
- **Privacy-first ordering**: redaction runs before export. Attributes the redactor removes never reach `exportAttributes`. The previews are redacted as text by `PrivacyConfig`; the mapping itself is not a privacy control.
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

Loom attribute keys (`pkg/observability/instrumentation.go`, `pkg/llm/instrumented_provider.go`) → exported keys:

| Loom key | Exported as | Notes |
|---|---|---|
| `llm.provider` | `gen_ai.system` and `gen_ai.provider.name` | value normalized: `bedrock`, `bedrock-mantle` → `aws.bedrock`; `azure-openai` → `azure.ai.openai`; `gemini` → `gcp.gemini`; `huggingface` → `hugging_face`; `anthropic`, `openai`, `ollama`, `mistral` unchanged |
| `llm.model` | `gen_ai.request.model` | |
| `llm.operation` | `gen_ai.operation.name` | |
| `llm.temperature`, `llm.max_tokens` | `gen_ai.request.temperature`, `gen_ai.request.max_tokens` | |
| `llm.stop_reason` | `gen_ai.response.finish_reasons` | |
| `llm.tokens.input` | `gen_ai.usage.input_tokens` (LLM spans) | cache-inclusive prompt total; see [Token Normalization](#token-normalization). `loom.llm.tokens.input` when the total is not known |
| `llm.tokens.output` | `gen_ai.usage.output_tokens` (LLM spans) | |
| `llm.tokens.cache_read` | `gen_ai.usage.cache_read.input_tokens` (LLM spans) | |
| `llm.tokens.cache_write` | `gen_ai.usage.cache_write.input_tokens` (LLM spans) | |
| `llm.tokens.total` | `gen_ai.usage.total_tokens` (LLM spans) | recomputed as normalized input + output; a compatibility key the pinned registry does not define. `loom.llm.tokens.total` when not computable |
| `llm.tokens.input_includes_cache` | `loom.llm.tokens.input_includes_cache` | declares the input semantics; read by the exporter |
| `llm.cost.usd` | `gen_ai.usage.cost` (LLM spans) | also derives `llm.cost.total` |
| `message.preview`, `response.preview` | `gen_ai.prompt`, `gen_ai.completion` | Opik's Input/Output columns; also derive `input.value`, `output.value` |
| `tool.name` | `gen_ai.tool.name` and `tool.name` | `tool.name` is the OpenInference key naming a TOOL span's tool |
| `mcp.tool.name`, `mcp.tool.args` | `gen_ai.tool.name`, `gen_ai.tool.call.arguments` | |
| `mcp.server.name`, `mcp.server.version` | `server.address`, `server.version` | OTel RPC semconv |
| `agent.id`, `agent_id` | `gen_ai.agent.id` | |
| `agent.name` | `agent.name` and `gen_ai.agent.name` | |
| `error.message`, `error.type`, `error.stack` | `exception.message`, `exception.type`, `exception.stacktrace` | OTel exception semconv |
| `session.id`, `user.id`, `trace.id` | unchanged | indexed by backends without a prefix |
| `conversation.tokens.*`, `conversation.cost.usd`, `conversation.stop_reason` | `loom.conversation.*` | turn totals; not `gen_ai.usage.*`, so a backend summing usage over a trace counts each LLM call once |
| any other key, e.g. `pattern.name`, `llm.tools.names` | `loom.<key>` | |
| resource attributes (`service.name`, `service.version`, `agent.id`, ...) | unchanged | set from `Span.ResourceAttributes` |

**OpenInference span kind** (`openinference.span.kind`), by exact span name:

| Span name | Kind |
|---|---|
| `llm.completion` | `LLM` |
| `agent.chat`, `agent.chat_with_progress`, `agent.chat_with_content_blocks`, `agent.conversation.resume` | `AGENT` |
| `agent.tool_execution`, `tool.execute`, `mcp.tools.call` | `TOOL` |
| `graph_memory.recall`, `memory.search_messages` | `RETRIEVER` |
| `memory.rerank_search_results` | `RERANKER` |
| any other name (including `agent.chat_*` names not listed) | `CHAIN` |

A non-empty `openinference.span.kind` set on the span wins. Token derivation applies to spans whose kind is `LLM`.

**Not derived**: `llm.provider`, `llm.system`, `llm.model_name`. Phoenix derives them from `gen_ai.provider.name` / `gen_ai.system` and `gen_ai.request.model`; an explicit value would override that mapping.

**Value types**:
- `string`, integers, floats and `bool` export as scalars.
- `[]string`, `[]int`, `[]int64`, `[]float64` and `[]bool` export as typed OTLP arrays. The redactor keeps the numeric and bool slices typed.
- Maps with string keys and other JSON-marshalable composites export as compact JSON strings (keys sorted, as `encoding/json` writes them).
- `error` and `fmt.Stringer` values export as their text.
- A value that cannot be encoded (a channel, a function, a non-finite float) is omitted and reported through `otel.Handle`. It is never formatted with `%v`.

**Span name pass-through**: Loom span names (`llm.completion`, `tool.execute`, `agent.chat`, etc.) are forwarded as-is to OTel. These are already meaningful; backends display them in their trace UIs without transformation.


## Algorithms

### Loom-to-OTel Span Bridge

**Problem**: Loom's `Span` and OTel's `trace.Span` have different lifecycle models. Loom spans are value types (`*Span` struct); OTel spans are interface values managed internally by the SDK. They must be paired for the duration of a Loom span's life.

**Solution**: `sync.Map` pairing by `SpanID`.

```
StartSpan(ctx, name, opts):
  loomSpan = newLoomSpan(name, opts)
  otelCtx = ctx
  if parent = SpanFromContext(ctx):
    inheritParentSessionID(loomSpan, parent)       // session.id, if the child has none
    if parent is in t.activeSpans:
      otelCtx = trace.ContextWithSpan(ctx, liveParent)
    else:                                          // parent ended or came from another tracer
      otelCtx = trace.ContextWithRemoteSpanContext(ctx, buildOTelSpanContext(parent.TraceID, parent.SpanID))
  else if override = ContextWithTraceID value:
    if override is valid, non-zero 32-hex:
      otelCtx = ctx with no SDK span + override for loomIDGenerator
    else:
      loomSpan.SetAttribute("loom.trace_id_override", override)
  otelCtx, otelSpan = t.tracer.Start(otelCtx, name,
    trace.WithTimestamp(loomSpan.StartTime),
    trace.WithSpanKind(spanKindFor(name)),
  )
  sc = otelSpan.SpanContext()
  loomSpan.TraceID = sc.TraceID().String()         // 32-hex OTel trace ID
  loomSpan.SpanID = sc.SpanID().String()           // 16-hex OTel span ID
  t.activeSpans.Store(loomSpan.SpanID, otelSpan)
  return ContextWithSpan(otelCtx, loomSpan), loomSpan

EndSpan(span):
  span.EndTime = now()
  span.Duration = span.EndTime - span.StartTime
  redacted = t.redact(span)                        // privacy filter
  raw, ok = t.activeSpans.LoadAndDelete(span.SpanID)
  if !ok: return                                   // span was never started (no-op)
  otelSpan = raw.(trace.Span)
  attrs, invalid = exportAttributes(redacted.Name, redacted.Attributes)
  report each invalid value to otel.Handle   // omitted, never %v-formatted
  otelSpan.SetAttributes(attrs...)
  for _, event := range redacted.Events:
    otelSpan.AddEvent(event.Name, ...)
  if redacted.Status.Code == StatusError:
    otelSpan.SetStatus(codes.Error, redacted.Status.Message)
  otelSpan.End(trace.WithTimestamp(span.EndTime))
  t.activeSpans.Delete(span.SpanID)                // cleanup (LoadAndDelete covers this)
```

**Complexity**: O(1) amortised for `sync.Map` operations.

**Race safety**: `sync.Map` is goroutine-safe. Loom's context propagation ensures `EndSpan` is called by the same goroutine that called `StartSpan` (via `defer`), so no concurrent access to the same `SpanID` entry occurs in practice. `sync.Map` handles the edge case where it could.

**TraceID / SpanID format**: OTel uses 128-bit trace IDs (32 lowercase hex characters) and 64-bit span IDs (16 lowercase hex characters) in W3C format.

- `OTelTracer.StartSpan` sets `Span.TraceID` and `Span.SpanID` to the IDs of the exported OTel span. `TraceIDFromContext` and the trace IDs Loom returns are the IDs the OTLP backend stores.
- A child whose parent is active in the tracer is linked through the parent's live SDK span.
- A child whose parent is not active (the parent ended first, as asynchronous memory extraction can; or the parent came from another tracer) is linked through `buildOTelSpanContext`. It accepts the parent's 32/16-hex IDs or dashed UUIDs (dashes removed, first 32 / 16 hex characters). Because the parent carries its exported IDs, the child is exported in the parent's trace with the parent's span ID as parent.
- Other tracers (embedded, Hawk, NoOp, mock) keep dashed UUIDs.

**`ContextWithTraceID` override rule** (`OTelTracer` only):

- It applies only to a root span (no parent span in the context). With a parent, the parent's trace wins and the override is ignored.
- A valid, non-zero 32-hex value (any case) becomes the root's trace ID. The tracer provider's `IDGenerator` (`loomIDGenerator`) assigns it, so the exported root has no parent span.
- Any other value (a dashed UUID, 32 zeros, a short string) is recorded on the root span as `loom.trace_id_override`, and the SDK assigns a valid 32-hex trace ID. The first such value is also logged at debug level.

**`session.id` inheritance**: every tracer copies the parent's `session.id` onto a child that sets none, when the child starts.

- `Span.SetAttribute` caches a string `session.id` atomically, and the child reads that cache, so a concurrent `SetAttribute` on the parent does not race with the child's `StartSpan`.
- A `session.id` set on the parent after a child started does not reach that child.
- A parent without `session.id` gives its children none.


### GenAI and OpenInference Attribute Export

**Problem**: Backends classify spans from different vocabularies. Opik and Grafana read `gen_ai.*`; Phoenix reads OpenInference. Before this mapping:
- Phoenix classified `agent.chat` as an LLM span (it carried `gen_ai.request.model`) and counted the turn's tokens twice.
- Turn totals were exported as `gen_ai.usage.*`, so a backend summing usage over a trace counted them on top of the LLM spans.
- Every other span was `UNKNOWN`, and Phoenix's Input/Output columns were empty.
- The prompt count left out cache reads and writes.
- Slices were Go `%v` strings, and two Loom keys mapped to one OTel key resolved by map iteration order.

**Solution**: `exportAttributes` returns one attribute per exported key, sorted by key.

```
exportAttributes(name, attrs) → (attributes, invalid values):
  kind  = openInferenceKind(name, attrs)
  isLLM = kind == "LLM"
  for key in sorted(attrs):
    skip openinference.span.kind              // exported once, below
    on LLM spans skip llm.tokens.input/total  // normalized, below
    value = normalize provider name if key == llm.provider
    (otelKey, direct) = exportKey(key, isLLM)
    put(otelKey, value, direct)
    put(loomAlsoExport[key], value)           // second key, if any
  derive(openinference.span.kind, kind)
  derive(input.value,  message.preview)
  derive(output.value, response.preview)
  if isLLM: exportLLMUsage(attrs)
  return sorted(exported), invalid

put(key, value, direct):    keep an existing direct value; a direct value
                            replaces a mapped one; else first (lexically
                            first Loom key) wins
derive(key, value):         only if no span key exports key
```

**Precedence rule**:
1. A key the span sets under its exported name (pass-through, for example an explicit `gen_ai.tool.name`) wins over a mapped alias.
2. Between mapped aliases, the lexically first Loom key wins (`mcp.tool.name` before `tool.name` for `gen_ai.tool.name`; `agent.id` before `agent_id` for `gen_ai.agent.id`).
3. Derived values fill only keys the span does not export.

Supported, permitted attributes are exported under their canonical `gen_ai.*`
name or a `loom.*` fallback. Privacy rules can remove attributes, and values
that cannot be encoded are omitted and reported.

**Invariant**: for a given span name and attribute map the output is identical on every run: same keys, same values, same order. Each key appears once.

#### Token Normalization

The pinned GenAI registry defines `gen_ai.usage.input_tokens` as the prompt total including cached input. Loom's `types.Usage` keeps the cache buckets out of `InputTokens`. Whether a span's `llm.tokens.input` includes cached tokens is declared on the span, at the provider boundary, in `llm.tokens.input_includes_cache`:

| Declaration | Normalized input |
|---|---|
| `false` | `llm.tokens.input` + each reported cache bucket (`llm.tokens.cache_read`, `llm.tokens.cache_write`), each added once. A bucket the span does not set separated no tokens. |
| `true` | `llm.tokens.input` as is. Cache buckets are details, not added again. |
| absent | unknown: no `gen_ai.usage.input_tokens`, no derived prompt or total; the raw value exports as `loom.llm.tokens.input`. |

`InstrumentedProvider` declares `false` on every `llm.completion` span, following the `types.Usage` contract: clients that parse cache fields subtract them from `InputTokens`, and clients that parse none (Azure OpenAI, Ollama) report no buckets and a whole-prompt `InputTokens`. The exporter never infers the semantics from the numbers.

**OpenInference counts on LLM spans**:
- **Prompt** (`llm.token_count.prompt`): explicit value, else explicit `gen_ai.usage.input_tokens`, else normalized input.
- **Completion** (`llm.token_count.completion`): explicit value, else explicit `gen_ai.usage.output_tokens`, else `llm.tokens.output`.
- **Total** (`llm.token_count.total`): explicit value; else prompt + completion when both are known, using the values chosen above.
- **Cache details** (`llm.token_count.prompt_details.cache_read` / `.cache_write`): the reported bucket values.
- **Cost** (`llm.cost.total`): explicit value, else `llm.cost.usd`.
- `gen_ai.usage.total_tokens` is recomputed the same way from the `gen_ai.usage.input_tokens` and `.output_tokens` values.

**Missing versus zero**: a count or cost that is not reported is omitted, never exported as `0`. An explicitly reported `0` is exported.

**Explicit values are authoritative**: an explicit `llm.token_count.prompt` of 100 next to counters summing to 10 exports 100, and the derived total uses 100. Only derived counts are guaranteed to equal the component arithmetic.

Worked example (one `llm.completion` span, exclusive input):

```
llm.tokens.input 240, llm.tokens.cache_read 1600, llm.tokens.output 112,
llm.tokens.input_includes_cache false
  → gen_ai.usage.input_tokens               1840   (240 + 1600)
    gen_ai.usage.cache_read.input_tokens    1600
    gen_ai.usage.total_tokens               1952
    llm.token_count.prompt                  1840
    llm.token_count.completion               112
    llm.token_count.total                   1952
    llm.token_count.prompt_details.cache_read 1600
    openinference.span.kind                  LLM
```

**Complexity**: O(n log n) per span for n attributes (two sorts); n is typically under 30.

Supported, permitted attributes are exported under a standard name or a
`loom.*` fallback. Privacy rules can remove attributes, and values that cannot
be encoded are omitted and reported.

#### Compatibility with Non-Phoenix Consumers

The mapping is shared by every OTLP backend. Compared with the earlier export, for an Opik deployment (Opik reads `gen_ai.*` and `gen_ai.prompt` / `gen_ai.completion`):

| Unchanged | Changed |
|---|---|
| `gen_ai.request.model`, `gen_ai.operation.name`, `gen_ai.response.finish_reasons` on LLM spans | `gen_ai.usage.input_tokens` on LLM spans includes cached input (larger when the call read or wrote the cache) |
| `gen_ai.prompt`, `gen_ai.completion` | cache keys renamed to `gen_ai.usage.cache_read.input_tokens` / `cache_write.input_tokens` |
| `gen_ai.usage.output_tokens`, `gen_ai.usage.cost` on LLM spans | `gen_ai.usage.total_tokens` recomputed from the inclusive input |
| `gen_ai.tool.name`, `exception.*`, `session.id`, `user.id`, `server.*` | `agent.chat` no longer carries `gen_ai.usage.*` or `gen_ai.response.finish_reasons` (now `loom.conversation.*`) |
| all other `loom.*` keys | provider values `azure.ai.openai`, `gcp.gemini`; new `gen_ai.provider.name`; `gen_ai.agent.id` / `gen_ai.agent.name` replace `loom.agent.id` / `loom.agent.name` |
| | slices are OTLP arrays and maps are JSON strings, not `%v` strings |
| | additional OpenInference keys (`openinference.span.kind`, `input.value`, `llm.token_count.*`, `tool.name`, ...) |

`TestExportAttributesUnaffectedOpikKeys` pins the unchanged keys; the changed ones have their own tests in `otel_export_attrs_test.go`. Dashboards keyed on the old names need updating (see the CHANGELOG).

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

**Workaround**: Manual TraceID correlation using `ContextWithTraceID`. Under `OTelTracer` the value must be a valid, non-zero 32-hex trace ID; see the override rule in [Loom-to-OTel Span Bridge](#loom-to-otel-span-bridge).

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
`eval_runs` record or automatically protect other stores.

`GetTrace` reads the server's in-memory trace store:

- ✅ It returns a request's whole span tree (model calls, tool executions,
  memory retrieval, session store work, nested agent spans, error spans).
  `looms serve` wraps its one tracer in `observability.SinkTracer`, which
  reports every ended span to the store; the configured tracer (embedded,
  Hawk, OTLP or no-op) still receives each span once, unchanged.
- ✅ Only traces a request records (`server.Weave`, `server.StreamWeave`,
  `server.ResumeSession`) are served, to the caller that made the request
  ([#601](https://github.com/teradata-labs/loom/issues/601)). A span started
  under another caller identity never joins the trace. Spans of traces no
  request records are held for 10 minutes and never served.
- ⚠️ The store keeps spans as recorded. Export-time redaction does not apply
  to it, so it is an owner-only view, like session history; redaction is not
  a substitute for the owner check.
- ⚠️ Traces stay for one hour and are lost when the server restarts. Up to
  10,000 spans per trace are kept; the root span reports any others in
  `loom.trace.spans_dropped`. Reloading persisted traces is tracked in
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
