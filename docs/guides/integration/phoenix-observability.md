# Arize Phoenix Observability Guide

**Version**: v1.4.0

## Table of Contents

- [Overview](#overview)
- [Prerequisites](#prerequisites)
- [Quick Start](#quick-start)
- [Confirm the Span Arrived](#confirm-the-span-arrived)
- [Check That a Phoenix Outage Does Not Block Turns](#check-that-a-phoenix-outage-does-not-block-turns)
- [Security Notes](#security-notes)
- [Delivery Semantics](#delivery-semantics)
- [Verification Record](#verification-record)
- [Troubleshooting](#troubleshooting)
- [Next Steps](#next-steps)

## Overview

Loom's OTLP/HTTP exporter (`observability.mode: otel`) can send traces to [Arize Phoenix](https://github.com/Arize-ai/phoenix), which accepts OTLP/HTTP on `/v1/traces`. No Phoenix SDK and no Phoenix-specific config keys are involved: the example `examples/config/otlp-phoenix.yaml` sets the endpoint, the project header and a restrictive tool policy.

**Status**

✅ Implemented:
- Export to a local Phoenix with `otlp_endpoint: http://127.0.0.1:6006/v1/traces`
- Project routing through `otlp_headers.x-project-name`
- A receiver test (`TestOTelTracerExportsToOTLPReceiver` in `pkg/observability/otel_test.go`) that checks the request path (the Phoenix path and a non-default one), the project header and the decoded span payload, and that `mode: none` sends nothing
- Best-effort OTLP redaction and bounded redacted-preview helpers ([#643](https://github.com/teradata-labs/loom/issues/643)). Agent and LLM previews (`message.preview`, `response.preview`, `recall.query`) and the `llm.thinking` and `turn.llm_response` event content redact before truncating; `query.preview` and the workflow prompt attributes still truncate first ([#725](https://github.com/teradata-labs/loom/issues/725))

⚠️ Partial:
- OpenInference span kinds (`LLM`, `AGENT`, `TOOL`, `RETRIEVER`, `RERANKER`, else `CHAIN`), `input.value` / `output.value` from the previews, and cache-inclusive token counts on `llm.completion` spans ([#644](https://github.com/teradata-labs/loom/issues/644)). Covered by exporter tests; not yet checked against a live Phoenix.

📋 Planned (Phoenix views that are not yet correct):
- LLM and tool inputs and outputs in Phoenix's input/output panes ([#645](https://github.com/teradata-labs/loom/issues/645))
- Exported OTel IDs on Loom spans and session grouping ([#646](https://github.com/teradata-labs/loom/issues/646))
- One root span per turn, and the trace ID in `Weave` responses ([#647](https://github.com/teradata-labs/loom/issues/647))
- A nested span tree for each turn ([#648](https://github.com/teradata-labs/loom/issues/648))

Until those land, do not rely on Phoenix's input/output panes or trace hierarchy for Loom spans, and check span kinds and token counts against your provider's usage before you rely on them. `WeaveResponse.trace_id` is not set, so this guide finds a turn by its session ID.

## Prerequisites

- `looms` built from this repository (`go build -tags fts5 ./cmd/looms`)
- A model. The example uses Bedrock; credentials come from `AWS_*` variables or a named profile, never from the YAML. For the [outage check](#check-that-a-phoenix-outage-does-not-block-turns), use a local model through Ollama instead, so model latency does not hide or cause a delay
- Phoenix, through Docker or pip. The [verification record](#verification-record) used Phoenix 20.22.0 from pip
- Python 3 for the REST check script

## Quick Start

### 1. Start Phoenix on the loopback address

**Before you start Phoenix:** `PHOENIX_HOST` does not apply to Phoenix's OTLP/gRPC listener on port 4317. With pip, that listener accepts connections on every interface. Read [Phoenix's OTLP/gRPC port 4317](#phoenixs-otlpgrpc-port-4317) first; Docker without `-p` for 4317 avoids it.

Docker, publishing only the UI and OTLP/HTTP port on `127.0.0.1`:

```bash
docker run -d --name phoenix -p 127.0.0.1:6006:6006 arizephoenix/phoenix:version-20.22.0
curl -fsS -m 5 http://127.0.0.1:6006/healthz
```

pip, in a virtual environment and with a fresh working directory so the run has its own Phoenix database. `--uploaded-prior-to` resolves the dependencies as they were when 20.22.0 was verified; see [Troubleshooting](#troubleshooting) for why. It needs a recent pip (the run used pip 26.2.1).

PowerShell:

```powershell
python -m venv phoenix-venv
.\phoenix-venv\Scripts\python -m pip install --uploaded-prior-to 2026-11-19T00:00:00Z arize-phoenix==20.22.0
$env:PHOENIX_HOST = "127.0.0.1"
$env:PHOENIX_WORKING_DIR = Join-Path ([IO.Path]::GetTempPath()) ("phoenix-" + [guid]::NewGuid().ToString("N").Substring(0, 8))
.\phoenix-venv\Scripts\phoenix serve
```

Bash:

```bash
python3 -m venv phoenix-venv
phoenix-venv/bin/python -m pip install --uploaded-prior-to 2026-11-19T00:00:00Z arize-phoenix==20.22.0
PHOENIX_HOST=127.0.0.1 PHOENIX_WORKING_DIR="$(mktemp -d)" phoenix-venv/bin/phoenix serve
```

Then [check the listeners](#phoenixs-otlpgrpc-port-4317) before you go on.

### 2. Make an isolated Loom environment

A fresh data directory keeps your existing agents, sessions, memory and database out of the run. Loom reads agents, skills and its default database from `LOOM_DATA_DIR`, and the example's `storage.sqlite.path` (`./loom-phoenix-dev.db`) is relative to the directory `looms` starts in, so start it from the same fresh directory.

PowerShell, from the repository root:

```powershell
$repo = (Get-Location).Path
$run = Join-Path ([IO.Path]::GetTempPath()) ("loom-phoenix-" + [guid]::NewGuid().ToString("N").Substring(0, 8))
New-Item -ItemType Directory -Path (Join-Path $run "agents") | Out-Null
```

Bash, from the repository root:

```bash
repo="$PWD"
run="$(mktemp -d)"
mkdir -p "$run/agents"
```

Save this no-tool agent as `agents/phoenix-smoke.yaml` in that directory (`$run`):

```yaml
apiVersion: loom/v1
kind: Agent
metadata:
  name: phoenix-smoke
  description: No-tool agent for the Phoenix connection check

spec:
  system_prompt: |
    Answer in one short sentence.
```

The tool policy in `otlp-phoenix.yaml` (`yolo: false`, `require_approval: true`, `allowed_tools: []`, `default_action: deny`) hides every tool from the model, including the tools the server adds to every agent and the results of `tool_search`, because `tools.permissions.require_approval` has no approval prompt yet: a tool that is not in `allowed_tools` could never run, so it is not offered.

Pick a fresh project name for each run so its spans are isolated: copy the example into `$run` and change `otlp_headers.x-project-name`. The commands below use the example as it is (`loom-dev`).

### 3. Clear the overrides and start Loom

Environment variables and command-line flags override the YAML (see [Security Notes](#security-notes)). Clear every `LOOM_*` and `OTEL_*` variable, set only `LOOM_DATA_DIR`, pass `--config` and no other flag.

PowerShell:

```powershell
Get-ChildItem Env: | Where-Object { $_.Name -like "LOOM_*" -or $_.Name -like "OTEL_*" } | ForEach-Object { Remove-Item "Env:$($_.Name)" }
$env:LOOM_DATA_DIR = $run
Set-Location $run
looms serve --config (Join-Path $repo "examples\config\otlp-phoenix.yaml")
```

Bash:

```bash
for name in $(env | awk -F= '/^(LOOM|OTEL)_/ {print $1}'); do unset "$name"; done
export LOOM_DATA_DIR="$run"
cd "$run"
looms serve --config "$repo/examples/config/otlp-phoenix.yaml"
```

Before you send anything, check the effective settings in the JSON startup log:

| Log line (`msg`) | Must show |
|---|---|
| `Tool permissions configuration` | `"yolo":false`, `"require_approval":true`, `"allowed_tools":0`, `"default_action":"deny"` |
| `Observability enabled with OTLP export` | `"endpoint":"http://127.0.0.1:6006/v1/traces"` |
| `Server listening` | `"address":"127.0.0.1:60051"` |
| `Starting HTTP/SSE server` | `"address":"127.0.0.1:5006"` |

The project header and the insecure flag are not logged. They are confirmed when the span arrives in the named project in the next step; with every `LOOM_*` and `OTEL_*` variable cleared, only the YAML sets them.

### 4. Send one turn with synthetic input

Use a session ID you have not used before; it identifies the turn's span.

```powershell
$session = "phoenix-smoke-" + [guid]::NewGuid().ToString("N").Substring(0, 8)
$body = @{ query = "Say hello."; sessionId = $session; agentId = "phoenix-smoke" } | ConvertTo-Json
Invoke-RestMethod -Method Post -Uri http://127.0.0.1:5006/v1/weave -ContentType application/json -Body $body -TimeoutSec 60
$session
```

In Bash:

```bash
session="phoenix-smoke-$(python3 -c 'import uuid; print(uuid.uuid4().hex[:8])')"
curl -fsS -m 60 -X POST http://127.0.0.1:5006/v1/weave \
  -H 'Content-Type: application/json' \
  -d "{\"query\":\"Say hello.\",\"sessionId\":\"$session\",\"agentId\":\"phoenix-smoke\"}"
printf '\n%s\n' "$session"
```

The response's `contextState.toolsLoaded` lists registered tools, not the tools offered to the model; check the startup log for the effective policy.

Spans are sent in batches about every 5 seconds, and on shutdown (see [Delivery Semantics](#delivery-semantics)).

## Confirm the Span Arrived

**Phoenix UI.** Open http://127.0.0.1:6006, select the project named in `x-project-name` (`loom-dev` in the example), and find the `server.Weave` span whose `session.id` attribute is the session ID from step 4.

**Phoenix REST API.** In Phoenix 20.22.0, `GET /v1/projects/{project}/spans` returns `{"data": [...], "next_cursor": ...}`. `limit` defaults to 100 and accepts up to 1000; follow `next_cursor` until it is empty. Each span's `attributes` is a flat object with dotted keys, such as `session.id`. Save as `phoenix_spans.py`:

```python
import json
import sys
import urllib.parse
import urllib.request

def phoenix_spans(project, base="http://127.0.0.1:6006"):
    spans, cursor = [], None
    while True:
        params = {"limit": "1000"}
        if cursor:
            params["cursor"] = cursor
        url = f"{base}/v1/projects/{urllib.parse.quote(project)}/spans?{urllib.parse.urlencode(params)}"
        with urllib.request.urlopen(url, timeout=10) as r:
            page = json.load(r)
        spans += page["data"]
        cursor = page.get("next_cursor")
        if not cursor:
            return spans

project, session = sys.argv[1], sys.argv[2]
turn = [s for s in phoenix_spans(project)
        if s["name"] == "server.Weave" and s.get("attributes", {}).get("session.id") == session]
print(len(turn), "server.Weave span(s) for", session)
```

Run it with the project and session ID: `python3 phoenix_spans.py loom-dev phoenix-smoke-<id>`.

Expected output: `1 server.Weave span(s) for phoenix-smoke-<id>`.

The project also holds spans the turn did not create: at startup, `looms` makes background model calls (for example skill-index summaries and memory extraction), and those are traced and exported too (44 spans in the project after one turn in the [verification record](#verification-record)). Filter by `session.id`, as the script does; do not take the newest trace as the turn's.

## Check That a Phoenix Outage Does Not Block Turns

Export runs off the request path, so a stopped Phoenix must not delay a turn. To check it without model latency in the measurement, use a local model: copy the example and replace its `llm:` block, for example with Ollama:

```yaml
llm:
  provider: ollama
  ollama_endpoint: http://127.0.0.1:11434
  ollama_model: <a model you have pulled>
  temperature: 0
```

Then, with the isolated environment above:

1. Phoenix running: send a turn and confirm its span (as above).
2. Stop Phoenix (Ctrl+C, or `docker stop phoenix`) and leave `looms` running. Send a turn with a new session ID and time only the request, with a 10-second client deadline: `-TimeoutSec 10` or `curl -m 10`, then compare the elapsed time. `looms` logs `traces export: ... connection refused` (on Windows: `actively refused it`).
3. Start Phoenix again with the same `PHOENIX_WORKING_DIR` (or the same container).
4. Send a turn with another new session ID and confirm its span arrives. The span of the turn from step 2 does not arrive: it is not replayed.

## Security Notes

**Verify the effective settings before running.** A safe YAML is not enough: environment variables and flags override it. `looms serve` merges, from highest to lowest priority, command-line flags, then (for the keys below) environment variables, then the config file:

| Setting | Overridden by |
|---|---|
| Config file | `--config`; without it `looms` reads `looms.yaml` from `$LOOM_DATA_DIR`, then the current directory, then `/etc/loom/` |
| Server bind address and ports | `--host`, `--port`, `--http-port`; `LOOM_SERVER_HOST`, `LOOM_SERVER_PORT`, `LOOM_SERVER_HTTP_PORT` |
| Observability on/off and mode | `--observability`; `LOOM_OBSERVABILITY_ENABLED`, `LOOM_OBSERVABILITY_MODE` |
| OTLP endpoint | `OTEL_EXPORTER_OTLP_TRACES_ENDPOINT`, `OTEL_EXPORTER_OTLP_ENDPOINT`, `LOOM_OTLP_ENDPOINT` (these always win), `LOOM_OBSERVABILITY_OTLP_ENDPOINT` |
| OTLP headers | `OTEL_EXPORTER_OTLP_TRACES_HEADERS`, `OTEL_EXPORTER_OTLP_HEADERS`, `LOOM_OTLP_HEADERS` (only together with an endpoint variable, or when `otlp_headers` is empty), `LOOM_OBSERVABILITY_OTLP_HEADERS` |
| OTLP insecure transport | `LOOM_OTLP_INSECURE=true` (only together with an endpoint variable), `LOOM_OBSERVABILITY_OTLP_INSECURE` |
| Tool permissions | `--yolo`, `--require-approval`; `LOOM_YOLO=true` (or `1`); `LOOM_TOOLS_PERMISSIONS_*` |
| Database | `LOOM_STORAGE_SQLITE_PATH` and the other `LOOM_STORAGE_*` variables |

The `LOOM_<SECTION>_<KEY>` names come from Loom's environment binding (prefix `LOOM`, dots become underscores), so any key in the file can be overridden this way; the table lists the ones that matter here. Step 3 clears all `LOOM_*` and `OTEL_*` variables for that reason, and the startup log check confirms the result.

**Plaintext HTTP on loopback only.** `otlp_insecure: true` with an `http://` endpoint sends traces unencrypted. Keep it on `127.0.0.1`. For a remote Phoenix use an `https://` endpoint and `otlp_insecure: false`. The example also binds Loom's own gRPC and HTTP servers to `127.0.0.1`.

**Traces can contain sensitive data.** Exported spans can hold prompts, responses, tool arguments and results, and error messages. With `mode: otel`, `looms serve` drops recognized credential-named span and event attributes and masks matching credential, email, phone, SSN and card-number patterns in supported values and status messages. Resource attributes are outside this pass, and allowlisted attributes bypass it. Agent and LLM preview attributes (`message.preview`, `response.preview`, `recall.query`) and the `llm.thinking` and `turn.llm_response` event content redact before truncating; `query.preview` and the workflow prompt attributes still truncate first, so a value that crosses their cut can leave a fragment, and patterns can still miss secrets or PII. Use synthetic input and inspect what Phoenix stored before sending real data.

### Phoenix's OTLP/gRPC port 4317

Phoenix also runs an OTLP/gRPC receiver on port 4317 (`PHOENIX_GRPC_PORT`).

- **pip (Phoenix 20.22.0):** the gRPC server binds `[::]:<port>` in code (`phoenix/server/grpc_server.py`). `PHOENIX_HOST` moves only the HTTP listener, and there is no setting that binds the gRPC listener to loopback; `PHOENIX_GRPC_PORT` changes only the port. Both runs in the [verification record](#verification-record) showed 6006 on `127.0.0.1` and 4317 on `::`. Other Phoenix versions may differ: check.
- **Docker:** 4317 is not reachable from outside the container unless you publish it (`-p`). The command in step 1 publishes only 6006, on `127.0.0.1`. This was not run for this guide.

Check the binds after starting Phoenix:

```powershell
Get-NetTCPConnection -State Listen -LocalPort 4317, 6006 | Select-Object LocalAddress, LocalPort
```

```bash
lsof -nP -iTCP:4317 -iTCP:6006 -sTCP:LISTEN
```

If 4317 is bound to `0.0.0.0` or `::`, other hosts can send spans to it. Block inbound TCP 4317 with the host firewall before you use the install (Windows, from an elevated prompt: `New-NetFirewallRule -DisplayName "Block Phoenix OTLP gRPC" -Direction Inbound -Protocol TCP -LocalPort 4317 -Action Block`; on Linux use your distribution's firewall, for example `sudo ufw deny 4317/tcp` where ufw is active), or use Docker instead. Stop Phoenix when you are done.

## Delivery Semantics

These are the exporter's settings in `looms serve` (OpenTelemetry Go SDK `otlptracehttp` v1.47.0 with Loom's defaults). They describe this commit, not a guarantee.

- Spans wait in a queue of up to 2048 and are sent in batches of up to 512, about every 5 seconds, and when `looms` shuts down. When the queue is full, new spans are dropped.
- Each export request times out after 10 seconds.
- Connection refused (Phoenix stopped) is not retried: that batch is dropped and is not sent when Phoenix returns.
- HTTP 429, 502, 503 and 504 responses and temporary network errors are retried with backoff for up to 1 minute, then dropped.
- Export runs in a background goroutine, so turns do not wait for it.

## Verification Record

**Run 2 (outage check with a controlled model).** 2026-12-04, Windows 11, Loom commit `2aab23e1` built with `go build -tags fts5 ./cmd/looms`. Phoenix 20.22.0 from pip (dependencies resolved with `--uploaded-prior-to 2026-11-19T00:00:00Z`), `PHOENIX_HOST=127.0.0.1` and a fresh `PHOENIX_WORKING_DIR`. The example config with three changes: a fresh project `loom-642-20261204-100310`, the database in the run directory, and `llm.provider: ollama` pointed at a local stub of the Ollama API that returns a fixed answer immediately. A fresh `LOOM_DATA_DIR` with only the `phoenix-smoke` agent, every `LOOM_*` and `OTEL_*` variable cleared. Each turn used the synthetic input `Say hello.` and its own session ID. Each turn was timed with a 10-second client deadline, excluding startup (25 s) and shutdown.

| Check | Result |
|---|---|
| Startup log | `yolo` false, `require_approval` true, `allowed_tools` 0, `default_action` deny; endpoint `http://127.0.0.1:6006/v1/traces`; Loom on `127.0.0.1:60051` and `127.0.0.1:5006` |
| Tools offered to the model | None: 17 model calls (the turns and startup background calls), each with an empty tool list |
| Turn 1, Phoenix up | ✅ 0.66 s; one `server.Weave` span with that turn's `session.id` (44 spans in the project) |
| Turn 2, Phoenix stopped | ✅ 0.63 s; one `traces export: ... actively refused it` log line; no span for that session after Phoenix returned (not replayed) |
| Turn 3, after Phoenix restart | ✅ 0.61 s; one `server.Weave` span with the new turn's `session.id` |
| Phoenix listeners | 6006 on `127.0.0.1`; 4317 on `::` despite `PHOENIX_HOST` |

**Run 1 (connection with Bedrock).** 2026-11-19, Windows 11, Loom commit `aef3f2e1`, Phoenix 20.22.0 from pip, the example config with a fresh project `loom-642-20261119-135834`, the `phoenix-smoke` agent and Bedrock Claude Sonnet 4.5. Turn 1 (Phoenix up): one `server.Weave` span for the turn's session. Turn 2 (Phoenix stopped): completed in 2.9 s, including model latency; not replayed. Turn 3 (after restart): one new span. Listeners as in run 2.

`WeaveResponse.traceId` was empty in both runs, as expected on these commits ([#647](https://github.com/teradata-labs/loom/issues/647)). These are local runs, not a latency guarantee.

## Troubleshooting

**No spans in Phoenix.**
- `otlp_endpoint` must end in `/v1/traces`. Loom sends to the configured URL's path, so a different path reaches a different route (the receiver test checks that the configured path is kept).
- Check you are viewing the project named in `x-project-name`.
- `OTEL_EXPORTER_OTLP_TRACES_ENDPOINT`, `OTEL_EXPORTER_OTLP_ENDPOINT` and `LOOM_OTLP_ENDPOINT` override `otlp_endpoint` in `looms serve`.
- `OTEL_EXPORTER_OTLP_TRACES_HEADERS`, `OTEL_EXPORTER_OTLP_HEADERS` and `LOOM_OTLP_HEADERS` replace configured `otlp_headers` only when an endpoint env var is also set. If `otlp_headers` is empty, Loom uses environment headers as a fallback even without an endpoint override. Unset the endpoint and header env vars to use the example's settings.
- `observability.enabled` must be `true` and `mode` must be `otel`. Loom logs `Observability enabled with OTLP export` at startup, or `Failed to create OTLP tracer, using no-op tracer` when the exporter cannot be built.
- Spans are sent in batches; wait about 5 seconds after the turn, or stop `looms` to flush.

**Spans land in the `default` project.** Check that `otlp_headers` sets `x-project-name` to the intended project. If both endpoint and header env vars are set, check `x-project-name` in the environment headers instead.

**Phoenix's `/healthz` returns 500 after a pip install.** On 2026-12-04, a plain `pip install arize-phoenix==20.22.0` resolved FastAPI 0.165.1 with `opentelemetry-api` 1.46.0, and every request failed with `TypeError: get_logger() takes 1 positional argument` in `fastapi/telemetry`. Installing with `--uploaded-prior-to 2026-11-19T00:00:00Z`, as in step 1, resolved FastAPI 0.165.0 with `opentelemetry-api` 1.45.2, which worked.

**`UnicodeEncodeError` in Phoenix's output on Windows.** Phoenix prints characters the console code page cannot encode when its output is redirected to a file. Set `PYTHONIOENCODING=utf-8` before `phoenix serve`.

**A tool call returns `permission_denied`.** This example's policy offers the model no tools, so any tool call names a tool that was not offered. Loom does not run it: the model gets a `permission_denied` result and the turn continues. Use the no-tool agent from step 2.

**Phoenix is down.** Turns do not wait on Phoenix (see the [verification record](#verification-record)). `looms` logs `traces export: ...` errors. See [Delivery Semantics](#delivery-semantics) for what is dropped and what is retried.

## Next Steps

- [OTLP integration architecture](../../architecture/otlp-integration.md): exporter configuration and attribute mapping
- [Embedded observability](embedded-observability-guide.md): local trace storage
- [Observability with Hawk](observability.md)
