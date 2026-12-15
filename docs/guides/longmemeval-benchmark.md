# LongMemEval Benchmark Guide

**Version**: v1.4.0 | **Status**: ✅ Implemented (merged to `main` via PR #159)

## Table of Contents

- [Overview](#overview)
- [Prerequisites](#prerequisites)
- [Quick Start](#quick-start)
- [Common Tasks](#common-tasks)
  - [Download the Dataset](#download-the-dataset)
  - [Run the Benchmark](#run-the-benchmark)
  - [Score Results](#score-results)
  - [Filter by Question Type](#filter-by-question-type)
- [Run Modes](#run-modes)
- [Results We Observed](#results-we-observed)
- [Troubleshooting](#troubleshooting)

---

## Overview

`loom-longmemeval` evaluates Loom's graph memory against the LongMemEval benchmark (ICLR 2025) — 500 questions across six categories that test long-term memory across multiple conversation sessions. The harness drives each question through a running Loom server via gRPC, then scores each hypothesis with the Loom `JudgeService` using a LongMemEval-specific rubric.

The six question categories are:

| Type | Count | What it tests |
|------|-------|---------------|
| `temporal-reasoning` | 133 | Relative ordering and date arithmetic |
| `multi-session` | 133 | Recall across multiple prior sessions |
| `knowledge-update` | 78 | Handling changed or superseded facts |
| `single-session-user` | 70 | Facts the user stated once |
| `single-session-assistant` | 56 | Facts the assistant stated once |
| `single-session-preference` | 30 | Respecting user preferences in recommendations |

## Prerequisites

- Loom server running (`just build-server && ./bin/looms serve`)
- An LLM provider configured in `~/.loom/looms.yaml` with judge access (examples in this guide use Bedrock Opus 4.6)
- `server.allow_time_override: true` in `~/.loom/looms.yaml`. In the memory modes (`ingest`, `multi-session`, `conversation`) the harness sends each haystack session's date as `WeaveRequest.occurred_at` so extraction anchors memories at the historical date instead of the run day; `context-stuffing` never sends it, so the baseline runs on a stock server. Without the flag, the server rejects the first memory-mode turn with `FAILED_PRECONDITION` and the harness aborts the whole run with a nonzero exit, naming the flag (pass `--occurred-at=false` to run without the override; memories then anchor to the run date instead of the historical session date. Note: the only A/B measured so far — oracle x30, temporal-reasoning — scored slightly HIGHER with the override off (100% vs 93.3%), because the extractor also reads dates from the conversation text itself; the override's value is mechanism correctness on full haystacks where the text cue may be absent, not a measured accuracy win)
- For `--mode conversation` additionally `server.allow_assistant_override: true`. Generation-free replay sends the dataset's assistant turns verbatim (`WeaveRequest.replay_assistant_message`); it is gated separately from timestamp anchoring because it lets the caller write the assistant's side of the conversation. The harness aborts the run with a nonzero exit in two cases: the server refuses the field (`FAILED_PRECONDITION`, flag off), or the server accepts the turn but answers with text other than the scripted assistant turn. The second case means the server ignored the field. A looms build that predates generation-free replay, such as v1.4.0, drops the unknown field and generates a new assistant turn, so the run would otherwise become generative replay and still exit 0. Upgrade looms or use another `--mode`. A user turn whose dataset reply is blank (a few occur in the S set) cannot be replayed, so it is sent as a normal generating turn
- Benchmark binary built: `just build-longmemeval`
- Network access to `huggingface.co` for the one-time dataset download (~285 MB for the oracle set)

## Scoring with the official LongMemEval judge

The official metric comes from `scripts/longmemeval-eval/evaluate_qa.py` (adapted from
[xiaowu0162/LongMemEval](https://github.com/xiaowu0162/LongMemEval); judge prompts are byte-identical to upstream):

```bash
pip install -r scripts/longmemeval-eval/requirements.txt
# judge model backends: gpt-5.1 (OpenAI, OPENAI_API_KEY), azure-gpt
# (AZURE_OPENAI_ENDPOINT/_API_KEY/_DEPLOYMENT_ID), or
# claude-opus-4-6-bedrock (AWS default credential chain)
python3 scripts/longmemeval-eval/evaluate_qa.py \
    results/hypotheses.jsonl data/longmemeval_oracle.json claude-opus-4-6-bedrock
```

Known deviation from upstream, disclosed: the judge reply budget is 64 tokens
(upstream: `max_tokens: 10`); the verdict check is upstream's substring
`'yes' in response`, so a verbose judge has marginally more room to emit an
incidental "yes". Kept for parity with the runs published on the PRs; flip the
`JUDGE_MAX_TOKENS` constant at the top of the script to 10 to reproduce
upstream exactly.

## Quick Start

```bash
# 1. Build
just build-server build-longmemeval

# 2. Make sure the server is running
nohup ./bin/looms serve > /tmp/looms.log 2>&1 &

# 3. Download the oracle dataset (one-time, ~285 MB)
./bin/loom-longmemeval download

# 4. Run 30 temporal-reasoning questions
./bin/loom-longmemeval run \
  --mode ingest \
  --types temporal-reasoning \
  --limit 30 \
  --concurrency 2 \
  --output /tmp/out.jsonl \
  --detailed /tmp/out.json

# 5. Score the run
./bin/loom-longmemeval score --results /tmp/out.json --concurrency 5
```

Expected tail of the `score` output:

```
Judge-Scored Results:
  PASS:    24/30 (80%)
  PARTIAL: 5/30
  FAIL:    0/30
  ERRORS:  1/30
  Avg Score: 90.0/100
```

## Common Tasks

### Download the Dataset

```bash
# Default: oracle (~285 MB)
./bin/loom-longmemeval download

# Other sets
./bin/loom-longmemeval download --datasets small
./bin/loom-longmemeval download --datasets medium

# Custom directory
./bin/loom-longmemeval --data-dir /var/data/longmemeval download
```

Files are downloaded to `./data/longmemeval/` by default and are in `.gitignore`.

`download` skips a dataset file that already exists. Each file is written to
`<name>.tmp` and renamed into place only after the whole body arrived, so an
interrupted download leaves nothing behind and the next `download` fetches it
again. (A truncated file written by a build older than this change is not
detected — delete it by hand.)

### Run the Benchmark

Run every question in the oracle set (500 total):

```bash
./bin/loom-longmemeval run \
  --mode ingest \
  --concurrency 2 \
  --output /tmp/full.jsonl \
  --detailed /tmp/full.json
```

Run a specific question range (offset + limit):

```bash
./bin/loom-longmemeval run \
  --types temporal-reasoning \
  --offset 50 --limit 30 \
  --output /tmp/range.jsonl \
  --detailed /tmp/range.json
```

Exit status of `run` (results files are written in every case that gets as
far as running entries):

| Status | Meaning |
|--------|---------|
| 0 | Run finished. Entries may still have failed — check the `error` fields in `--detailed`. A user interrupt (Ctrl-C) also exits 0 unless the exit-75 rule (`ExitTransient`, `HARNESS_RC_TRANSIENT` in the AKS runner) applies. |
| 1 | Could not start (bad flags, dataset missing, server health check failed) or aborted (the server rejects `occurred_at`). |
| 75 | Run finished and at least one entry failed, but **every** failure carries a retryable gRPC status (`Unavailable`, `DeadlineExceeded`, `ResourceExhausted`). Retry the same range. |

A provider throttle or outage that outlasts the server's own LLM retries comes
back with a retryable status, so it counts toward 75: a throttle is
`ResourceExhausted`; a temporary provider server fault or timeout (HTTP 408,
500, 502, 503, 504 or 529, Bedrock `InternalServerException`/
`ServiceUnavailableException`/`ModelNotReadyException`/`ModelTimeoutException`,
or an `overloaded_error` from the Anthropic SDK that the Bedrock client uses
for Claude) is `Unavailable`. A deterministic provider refusal (a validation
error or any other 4xx except 408 and 429) is `Internal` and is an ordinary entry failure (exit 0).

`DeadlineExceeded` here means a deadline inside the server elapsed. The
harness sets no per-call deadline: it sends `timeout_seconds` on each
`WeaveRequest`, but the server never reads that field (#481), and the
harness puts no deadline on the call context.

On AKS, `deploy/longmemeval/runner-script.yaml` runs the harness one chunk at a
time and treats exit 75 as `HARNESS_RC_TRANSIENT`: the chunk is retried on the
next pod restart without consuming its deterministic-failure budget. Each
rejected attempt is kept as `runs/<run-id>/rejected/<chunk>.a<NNN>.jsonl` and
`<chunk>.a<NNN>-detailed.json`, numbered so no attempt overwrites another. Any
pass that ends with a chunk not done writes `runs/<run-id>/RUN-INCOMPLETE.txt`,
listing quarantined, transient-failed and under-budget chunks under separate
headings; only a pass in which every chunk is done removes it. See
`deploy/longmemeval/README.md` for the full contract.

Limitation: the server only recognises a 5xx that the provider client typed.
Both Bedrock clients do (AWS SDK and Anthropic SDK errors carry the status),
and so do the direct HTTP clients (Anthropic API, OpenAI, Azure OpenAI, Gemini,
Ollama) for a 5xx that arrives before any content, so against any of them a
5xx outage that outlasts looms' retries comes back as `Unavailable` (exit 75).
A 5xx after content has started streaming is not typed and comes back as
`Internal` (exit 0). Throttling is recognised for every provider:
the HTTP clients type a 429, and the SDK clients' throttling errors carry the
status or a recognisable message.

### Score Results

```bash
./bin/loom-longmemeval score --results /tmp/out.json --concurrency 5
```

The scorer:
- Registers a LongMemEval-specific correctness judge on the running server.
- Feeds each (question, ground truth, hypothesis) tuple to `JudgeService.EvaluateWithJudges`.
- Writes a scored JSON file at `<results>.scored.json` containing `verdict` (`PASS`/`PARTIAL`/`FAIL`/`ERROR`/`JUDGE_ERROR`) and `score` (0-100) per entry.

The judge uses the criteria-driven prompt path (requires the `fix(judge): honor JudgeConfig.Criteria` commit from April 2026; without that patch, the judge falls back to a SQL-oriented hardcoded prompt and mis-scores non-SQL tasks).

### Filter by Question Type

Single type:

```bash
./bin/loom-longmemeval run --types knowledge-update --limit 30 ...
```

Multiple types (comma-separated):

```bash
./bin/loom-longmemeval run --types temporal-reasoning,multi-session --limit 60 ...
```

List available types and counts:

```bash
./bin/loom-longmemeval info
```

Expected output:

```
Dataset:  data/longmemeval/longmemeval_oracle.json
Entries:  500

Question Types:
  knowledge-update               78
  multi-session                  133
  single-session-assistant       56
  single-session-preference      30
  single-session-user            70
  temporal-reasoning             133

Total sessions: 948 (avg 1.9/entry)
Total turns:    10960 (avg 11.6/session)
```

`--json` emits the same statistics machine-readably (`entries`,
`question_types` as an ordered `{type, count}` array, `total_sessions`,
`total_turns`). The AKS slice loop uses it to derive its per-type chunk counts
from the dataset instead of hardcoding them:

```bash
./bin/loom-longmemeval info --json | jq -r '.question_types[] | [.type, .count] | @tsv'
```

## Run Modes

Selected with `--mode`:

| Mode | Behavior | Use when |
|------|----------|----------|
| `ingest` (default) | All haystack sessions + the question run through one agent session. Memory is built during ingestion; the question is asked in the same session. | Evaluating how well graph memory builds from a contiguous stream. |
| `multi-session` | Separate agent session per haystack conversation, then the question is asked in a fresh session. Cross-session recall via graph memory + conversation memory. | Evaluating real-world Loom usage where sessions are bounded. Note: underperforms ingest mode today (see [Results](#results-we-observed)). |
| `conversation` | Replays every haystack turn, in order, into one continuous session — user turns as user messages and the original assistant turns recorded verbatim (generation-free), never regenerated. The question is asked in the same thread. Unlike the blob-per-session modes, this exercises the memory pipeline as a live chat would: salience accumulates turn-by-turn and context compression fires as the thread grows. Requires `server.allow_assistant_override: true` (plus `server.allow_time_override: true` for date anchoring). | Evaluating memory under realistic accumulation (salience + compression), not just retrieval over a static transcript. |
| `context-stuffing` | All session history is injected directly into one Weave call as prompt context; no memory system involved. | Baseline comparison. |

Any other word for `--mode` is refused before the dataset is read or a file is written.

Additional run flags:

| Flag | Default | What it does |
|------|---------|--------------|
| `--isolate` | `true` | Create a fresh `lme-tmp-<qid>` agent per entry; delete it afterward. Ensures no cross-entry memory bleed. |
| `--occurred-at` | `true` | Send haystack/question dates as `WeaveRequest.occurred_at` so memories anchor at historical dates. Requires `server.allow_time_override: true` on the server. Ignored in `context-stuffing` mode — the no-memory baseline never sends `occurred_at` and runs on a stock server. |
| `--concurrency` | `3` | Number of entries processed in parallel, at least `1`; a lower value is refused before the run starts. Lower to `2` if you see Bedrock throttling. |
| `--server` | `localhost:60051` | Loom gRPC address. |
| `--agent` | `""` | Use a specific agent ID instead of cloning the default. |
| `--offset` | `0` | Skip the first N filtered entries. |
| `--limit` | `0` (all) | Max entries to process after filtering. |

## Results We Observed

Against Bedrock Opus 4.6 (`global.anthropic.claude-opus-4-6-v1`) with the April 2026 memory + judge fixes applied:

| Category | n | PASS % | Avg |
|----------|---|--------|-----|
| temporal-reasoning | 30 | 80% | 90.0 |
| knowledge-update | 30 | 60% | 84.4 |
| multi-session | 30 | 57% | 82.1 |
| single-session-assistant | 30 | 67% | 87.5 |
| single-session-user | 30 | 77% | 85.9 |
| single-session-preference | 30 | 40% | 70.7 |

Key findings from this evaluation campaign:

- **Judge criteria were being ignored before the fix.** The original judge prompt template was hardcoded to a SQL-evaluation framing; `JudgeConfig.Criteria` never reached the judge LLM. Fixing this alone moved temporal-reasoning from 73% → 87% PASS on the same answer data.
- **Temporal ordering regressions at answer time** were caused by the graph memory extractor keeping relative time phrases (`"about 2 months ago"`) in prose. Adding an explicit `event_date` column populated at extraction time, and rendering it as `[YYYY-MM-DD]` in the injected context, flipped two of four targeted wrong-order cases from FAIL to PASS.
- **The remaining failure mode is extraction coverage**, not reasoning. "I don't know" responses dominate the residual FAILs — facts mentioned once in passing (e.g. a GPS issue after a car service, a specific workshop date) were never captured in graph memory.
- **`single-session-preference` scoring is noisy** because the dataset's ground-truth field is a *preference description* (e.g. "prefers Sony-compatible gear"), not a reference answer. The current rubric partially handles this but can score technically-compliant recommendations as PARTIAL when they don't verbally reference the preference.

## Troubleshooting

### `agent lme-tmp-<qid> is already running`

A previous run crashed mid-entry, leaving a registered-but-still-running agent. Restart the Loom server or delete the stuck agent via the admin API. This produces `verdict=ERROR` for affected entries.

### `lookup bedrock-runtime.us-west-2.amazonaws.com: no such host`

Transient DNS or network drop. The Bedrock SDK does not refresh its resolver mid-run, so once a worker hits this it keeps failing until the run ends. If you see this, kill the benchmark and restart once DNS resolves again (`host bedrock-runtime.us-west-2.amazonaws.com`).

### `failed to parse verdict: invalid verdict: `

The judge LLM returned JSON that the scorer couldn't parse. These entries are marked `JUDGE_ERROR` and not counted in PASS/PARTIAL/FAIL. At 5 concurrency we see ~1-2% of entries hit this; rerunning the scorer usually clears them.

### `duplicate column name: embedding` on server startup

The migration numbering changed when `000003_tasks` landed on `main`; older local databases applied the embedding/event-date migrations under the old numbering (3 and 4). Fix the `schema_migrations` table in `~/.loom/loom.db`:

```sql
DELETE FROM schema_migrations WHERE version IN (3, 4);
INSERT INTO schema_migrations (version, applied_at, description) VALUES
  (5, strftime('%s','now'), 'embedding_column (re-numbered)'),
  (6, strftime('%s','now'), 'memory_event_date (re-numbered)');
```

Then restart the server. Tasks migration (version 3) will apply fresh on next startup.

### Dataset not found

`run`, `info`, and `score` auto-detect the dataset at `./data/longmemeval/longmemeval_oracle.json` (then `_s_cleaned.json`, then `_m_cleaned.json`). Override with `--dataset /path/to/file.json` or `--data-dir /path/to/dir`.

## Next Steps

- [Graph Memory Architecture](/docs/architecture/graph-memory.md) — how event-date anchoring and salience-driven recall work internally.
- [Judge CLI Guide](/docs/guides/judge_cli_guide.md) — for registering and running additional custom judges.
