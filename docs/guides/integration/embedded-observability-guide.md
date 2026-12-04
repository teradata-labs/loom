
# Embedded Observability Guide

**Version**: v1.3.0

## Table of Contents

- [Overview](#overview)
- [Prerequisites](#prerequisites)
- [Quick Start](#quick-start)
- [Configuration](#configuration)
- [Common Tasks](#common-tasks)
  - [Memory Storage](#memory-storage)
  - [SQLite Storage](#sqlite-storage)
  - [Auto-Selection Mode (Library API only)](#auto-selection-mode-library-api-only)
  - [Keep eval_runs While Exporting over OTLP](#keep-eval_runs-while-exporting-over-otlp)
- [Examples](#examples)
  - [Example 1: Development Setup](#example-1-development-setup)
  - [Example 2: Production Setup](#example-2-production-setup)
- [Troubleshooting](#troubleshooting)


## Overview

✅ **Status: Implemented** — Embedded observability works with both memory and SQLite storage backends.

Use in-process trace storage instead of an external service. Embedded mode provides zero-setup tracing with no network latency and no external dependencies.

**Benefits:**
- Zero network latency for tracing
- Single binary deployment
- Offline capability
- No external services required
- Choice of memory or SQLite storage

## Prerequisites

- Loom v1.3.0+
- Build with FTS5 tag for SQLite: `go build -tags fts5`
- No external dependencies required

## Quick Start

### Memory Storage (Fast, Ephemeral)

```yaml
# looms.yaml
observability:
  enabled: true
  mode: embedded
  storage_type: memory
  flush_interval: 5s
```

### SQLite Storage (Persistent)

```yaml
# looms.yaml
observability:
  enabled: true
  mode: embedded
  storage_type: sqlite
  sqlite_path: ./traces.db
  flush_interval: 30s
```

Start the server:

```bash
looms serve --config looms.yaml
```


## Configuration

### EmbeddedConfig Options

```yaml
observability:
  enabled: true
  mode: embedded           # embedded, service, or none

  # Storage configuration
  storage_type: sqlite     # "memory" or "sqlite"
  sqlite_path: ./traces.db # Required for sqlite storage

  # Performance tuning
  flush_interval: 30s      # How often to flush metrics
```

### Configuration via YAML

```yaml
observability:
  enabled: true
  mode: embedded
  storage_type: sqlite
  sqlite_path: /var/lib/loom/traces.db
  flush_interval: 10s
```

### Environment Variables

When using `looms serve`, Viper maps YAML keys to environment variables with the `LOOM_` prefix (dots become underscores):

```bash
export LOOM_OBSERVABILITY_MODE=embedded
export LOOM_OBSERVABILITY_STORAGE_TYPE=sqlite
export LOOM_OBSERVABILITY_SQLITE_PATH=./traces.db
```

> **Note:** The library API (`NewAutoSelectTracerFromEnv`) uses different env var names:
> `LOOM_TRACER_MODE`, `LOOM_EMBEDDED_STORAGE`, `LOOM_EMBEDDED_SQLITE_PATH`.
> The env vars above are for the `looms serve` command specifically.


## Common Tasks

### Memory Storage

For ephemeral traces (development, testing):

**Configuration**:
```yaml
observability:
  enabled: true
  mode: embedded
  storage_type: memory
```

**Characteristics**:
- ✅ Fast (no disk I/O)
- ✅ Zero setup
- ❌ Traces lost on restart
- ❌ Limited capacity (10,000 spans, not configurable via YAML)

**Use cases**:
- Local development
- Unit/integration tests
- Temporary debugging

### SQLite Storage

For persistent traces:

**Configuration**:
```yaml
observability:
  enabled: true
  mode: embedded
  storage_type: sqlite
  sqlite_path: ./traces.db
```

**Characteristics**:
- ✅ Persistent across restarts
- ✅ Queryable with SQL
- ✅ Indexed for fast lookups
- ❌ Slightly slower than memory (disk I/O)

**Use cases**:
- Production deployments
- Long-running sessions
- Trace analysis and debugging

**Query traces with SQL**:
```bash
sqlite3 ./traces.db

# View recent sessions
SELECT id, name, status, datetime(created_at, 'unixepoch') as created
FROM evals ORDER BY created_at DESC LIMIT 10;

# View run metrics
SELECT eval_id, total_runs, successful_runs,
       ROUND(success_rate, 4) as success_rate,
       ROUND(avg_execution_time_ms, 2) as avg_ms
FROM eval_metrics;

# View detailed runs
SELECT id, session_id, model, success, execution_time_ms, token_count,
       datetime(timestamp, 'unixepoch') as time
FROM eval_runs ORDER BY timestamp DESC LIMIT 20;
```

### Auto-Selection Mode (Library API only)

> **Note:** The `looms serve` config does **not** accept `mode: auto`. Valid
> `mode` values for the server are `embedded`, `service`, and `none`
> (see `cmd/looms/config.go`). If you omit `mode` in the server config, it
> defaults to `service`, and service mode requires `hawk_endpoint` — so an
> omitted `mode` without a `hawk_endpoint` fails validation. For embedded
> tracing with `looms serve`, set `mode: embedded` explicitly.

Auto-selection is available through the Go library API, not the server config.
`NewAutoSelectTracer` (and `NewAutoSelectTracerFromEnv`) pick a tracer based on
which sources are configured:

```go
tracer, err := observability.NewAutoSelectTracer(&observability.AutoSelectConfig{
    Mode:                observability.TracerModeAuto, // "auto"
    PreferEmbedded:      true,                         // default in *FromEnv
    HawkURL:             os.Getenv("HAWK_URL"),
    EmbeddedStorageType: "sqlite",
    EmbeddedSQLitePath:  "./traces.db",
})
```

**Selection logic** (when `Mode` is `auto`, per `pkg/observability/auto_select.go`):
1. Embedded is "available" when `EmbeddedStorageType` is set (and, for `sqlite`,
   `EmbeddedSQLitePath` is provided); service is "available" when `HawkURL` is set.
2. If only one is available, that one is selected.
3. If both are available, `PreferEmbedded` decides (embedded when `true`,
   service when `false`).
4. If neither is available, a no-op tracer is used.

`NewAutoSelectTracerFromEnv` reads these from environment variables
(`LOOM_TRACER_MODE`, `LOOM_TRACER_PREFER_EMBEDDED`, `HAWK_URL`, `HAWK_API_KEY`,
`LOOM_EMBEDDED_STORAGE`, `LOOM_EMBEDDED_SQLITE_PATH`) and defaults `Mode` to
`auto` with `PreferEmbedded=true`.


### Keep eval_runs While Exporting over OTLP

✅ **Available.** `mode: otel` exports spans to an OTLP backend (Phoenix, Opik, Jaeger) and by default writes nothing locally. Set `otlp_record_eval_runs: true` to also write the `eval_runs`, `evals` and `eval_metrics` rows described in [Database Schema](#database-schema), so queries and judge workflows that read the SQLite file keep working:

```yaml
observability:
  enabled: true
  mode: otel
  otlp_endpoint: "http://127.0.0.1:6006/v1/traces"
  otlp_record_eval_runs: true
  storage_type: sqlite        # required with otlp_record_eval_runs
  sqlite_path: ./observability.db
  flush_interval: 30s         # eval_metrics refresh (default 30s serve, 5s workflow)
```

Without `storage_type: sqlite` and `sqlite_path`, the server rejects the configuration:

```
observability.otlp_record_eval_runs requires observability.sqlite_path
```

What the rows contain:

- The same rows `mode: embedded` writes, apart from the row `id` (the exported span ID), `eval_id` and timing columns.
- Every span is recorded, including spans that `otlp_include_spans` keeps out of the export.
- `session_id` is set only on rows whose span has a `session.id` attribute. Group rows into sessions by `session_id`, not by row order: a memory span that ends after its turn carries its own session ID.
- One `evals` row (`loom-session-<unix-seconds>`) groups all spans of one server or workflow run, including concurrent sessions.

> **Warning: the local file is not redacted.** Rows are written before export redaction. `configuration_json` can hold message and response previews, tool arguments and results, and other sensitive values, even when the OTLP export redacts them. You are responsible for:
> - **Access**: restrict the file (and its `-wal` / `-shm` files) to the Loom service account and the people allowed to read raw agent content.
> - **Retention**: Loom never deletes rows; rotate or delete the file according to your retention policy.
> - **Deletion**: delete the file, or delete one run by its eval ID from `eval_runs`, `eval_metrics` and `evals` (`DELETE FROM eval_runs WHERE eval_id = '<eval_id>'`, and the same for the other two tables, keyed by `eval_id` and `id`).

If a row cannot be written (for example, the disk is full), the server logs `failed to store eval run` and still exports the span.

## Examples

### Example 1: Development Setup

```yaml
# dev.yaml - Fast in-memory tracing
server:
  port: 60053
  host: localhost

llm:
  provider: anthropic
  anthropic_api_key: ${ANTHROPIC_API_KEY}
  anthropic_model: claude-sonnet-4-5-20250929

observability:
  enabled: true
  mode: embedded
  storage_type: memory
  flush_interval: 5s

logging:
  level: debug
```

Start server:
```bash
looms serve --config dev.yaml
```

### Example 2: Production Setup

```yaml
# prod.yaml - Persistent SQLite tracing
server:
  port: 60053
  host: 0.0.0.0

llm:
  provider: bedrock
  bedrock_region: us-west-2
  bedrock_model_id: anthropic.claude-sonnet-4-5-20250929-v1:0

database:
  path: /var/lib/loom/sessions.db
  driver: sqlite

observability:
  enabled: true
  mode: embedded
  storage_type: sqlite
  sqlite_path: /var/lib/loom/traces.db
  flush_interval: 30s

logging:
  level: info
  format: json
```

Start server:
```bash
looms serve --config prod.yaml
```

Query traces:
```bash
sqlite3 /var/lib/loom/traces.db "
SELECT eval_id, total_runs, successful_runs,
       ROUND(success_rate, 4) as success_rate
FROM eval_metrics;
"
```


## Troubleshooting

### FTS5 Build Error

**Error:** `undefined: sqlite3.FTS5`

**Solution:** Build with FTS5 tag:
```bash
go build -tags fts5 -o bin/looms ./cmd/looms
```

### Database Locked

**Error:** `database is locked`

**Solution:** Reduce flush interval or use memory storage:
```yaml
observability:
  storage_type: sqlite
  flush_interval: 10s  # Smaller interval
```

Or switch to memory:
```yaml
observability:
  storage_type: memory
```

### Missing Traces

**Problem:** Traces not appearing in storage

**Solution:** Verify configuration:
```yaml
observability:
  enabled: true  # Must be true
  mode: embedded # Must be embedded
  storage_type: sqlite
  sqlite_path: ./traces.db
```

Check file permissions:
```bash
ls -l ./traces.db
# Should be writable by looms process
```

Force flush on shutdown:
```yaml
observability:
  flush_interval: 5s  # More frequent flushes
```

### High Memory Usage

**Solution:** Reduce flush interval to write to disk more frequently:
```yaml
observability:
  storage_type: sqlite
  flush_interval: 10s  # More frequent writes
```

### SQLite File Not Created

**Problem:** `traces.db` file doesn't exist

**Causes:**
1. Path not writable
2. Parent directory doesn't exist
3. Observability not enabled

**Solution:**
```bash
# Create parent directory
mkdir -p /var/lib/loom

# Set permissions
chmod 755 /var/lib/loom

# Verify configuration
grep -A 5 "observability:" looms.yaml
```


## Storage Comparison

| Storage | Persistence | Speed | Queryable | Use Case |
|---------|-------------|-------|-----------|----------|
| Memory | None | Fastest | No | Development, testing |
| SQLite | File-based | Fast | Yes (SQL) | Production, analysis |


## Database Schema

When using SQLite storage, traces are stored in three tables:

**evals** - Sessions/conversations:
```sql
CREATE TABLE evals (
    id TEXT PRIMARY KEY,
    name TEXT NOT NULL,
    suite TEXT NOT NULL,
    status TEXT NOT NULL,
    created_at INTEGER NOT NULL,
    updated_at INTEGER NOT NULL
);
```

**eval_runs** - Individual spans/operations:
```sql
CREATE TABLE eval_runs (
    id TEXT PRIMARY KEY,
    eval_id TEXT NOT NULL,
    query TEXT,
    model TEXT,
    configuration_json TEXT,
    response TEXT,
    execution_time_ms INTEGER NOT NULL,
    token_count INTEGER NOT NULL,
    success INTEGER NOT NULL,
    error_message TEXT,
    session_id TEXT,
    timestamp INTEGER NOT NULL,
    FOREIGN KEY (eval_id) REFERENCES evals(id) ON DELETE CASCADE
);
```

**eval_metrics** - Aggregated metrics:
```sql
CREATE TABLE eval_metrics (
    eval_id TEXT PRIMARY KEY,
    total_runs INTEGER NOT NULL,
    successful_runs INTEGER NOT NULL,
    failed_runs INTEGER NOT NULL,
    success_rate REAL NOT NULL,
    avg_execution_time_ms REAL NOT NULL,
    total_tokens INTEGER NOT NULL,
    avg_tokens_per_run REAL NOT NULL,
    total_cost REAL NOT NULL,
    first_run_timestamp INTEGER NOT NULL,
    last_run_timestamp INTEGER NOT NULL,
    updated_at INTEGER NOT NULL,
    FOREIGN KEY (eval_id) REFERENCES evals(id) ON DELETE CASCADE
);
```
