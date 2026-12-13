# One database for Loom

Status: phases 1-3 built (2026-12-12); phase 4 (retiring old stores) follows verification.

## Decision

All local Loom data lives in one file, `~/.loom/loom.db` (`%USERPROFILE%\.loom\loom.db` on Windows). The location is configurable with `database.path` or `storage.sqlite.path`, and the file sits outside the source repositories. The Loom backend is its only owner: it defines the schema, runs the migrations and performs every write. Loom Desktop, the CLI and agents reach the data only through Loom's API. Desktop starts and monitors its local backend. Ballista may serve as an analytical query engine over this data, but it never holds authoritative data.

The database stores:
- projects, sessions, messages and memory;
- agents, tasks and workflows;
- experiments, traces and evaluations;
- notes, artifacts and historical records.

Its own installation identity and schema versions are stored inside it.

## Phase 1: the backend's own files (done)

| Before | Now |
|---|---|
| `hitl.db` (human approval requests) | The `human_requests` table in loom.db, through the storage backend's store |
| `loom.db.tools` (tool registry) | The `tools`, `tool_sources` and `tools_fts` tables in loom.db |
| `scheduler.db` (workflow schedules) | `scheduled_workflows` and `schedule_executions` in loom.db. The scheduler no longer uses `PRAGMA user_version` |
| `observability.db` (eval runs) | `evals`, `eval_runs` and `eval_metrics` in loom.db. `observability.sqlite_path` is no longer needed |

Existing files are folded in by `looms serve` (when auto-migrate is on) and by `looms upgrade`, in `pkg/storage/sqlite/consolidate.go`:
- Missing tables, indexes, triggers and FTS5 tables are created from the legacy file's own DDL, and the rows are copied.
- If loom.db already holds a row's key with different content, loom.db's row is kept and the legacy row goes to `_merge_superseded_rows`.
- Each source and its SHA-256 are recorded in `_merge_sources`.
- A legacy file is deleted only after every one of its rows is verified.

An install with SQLCipher encryption enabled keeps the separate files, because those stores open the file without the key. Making every store key-aware is a follow-up.

## Phase 2: Desktop entities and notes (built)

Migration 000019 adds the tables below. `WorkspaceService` and `NotesService` (`proto/loom/v1/workspace.proto`; HTTP routes under `/v1/workspace` and `/v1/notes`) are the only way in. The store is `pkg/storage/sqlite/workspace_store.go` and `notes_store.go`, with its types in `pkg/workspace`.

### Workspace tables

- **`installation`**: key/value pairs. `install_id` is taken over from Desktop's `installation.json`, so trace keys stay valid. If an ID already exists, Desktop's is kept as `desktop_install_id`.
- **`workspace_records`**: one row per project, intent, work item, attention item or experiment.
  - The entity is stored as Desktop defines it, in `data_json`. Desktop's model therefore isn't duplicated field by field here.
  - Its relationships are real indexed columns: `project_id`, `intent_id`, `work_item_id`, `experiment_id`, `session_id` and `execution_id`. The webview's `exp-work` map becomes `experiment.work_item_id`.
  - `origin` says where a row came from: `live`, `import:<sha256>` or `archive:<name>`. That, with the project and experiment columns, keeps experiments separate from live work.
  - Writes take an expected version, so a stale write is refused instead of overwriting newer data.
- **`workspace_record_versions`**: every version of every record, including deletes. Append-only. A delete only marks the record and adds a version.
- **`ui_state`**: (scope, key, value_json). This covers the active project and intent, the workspace root, the canvas layout, every localStorage key and any Desktop file the import doesn't recognise, kept whole.

### Notes: dedicated tables, not graph memory (built)

- **`notes`**: id, path (unique per project), title, project_id, created_at, updated_at, deleted_at. Deleting a note only sets `deleted_at`.
- **`note_versions`**: note_id, version, markdown, frontmatter_json, author (a user or an agent ID), created_at. Each save appends a version.
- **`note_links`**: source_note_id, target_name, kind (`wikilink`, `embed`, `tag`), and target_note_id once the target resolves. Links resolve the way Obsidian resolves them: by file name, case-insensitive, within the project. A dangling link resolves when its target note appears. Backlinks come from the same table, so links work in both directions.
- **`note_associations`**: note_id, entity_type (`project`, `agent`, `session`, `experiment`, `trace`, `memory`, `task`) and entity_id.
- **`notes_fts`**: an FTS5 index over the current version's title and markdown.
- **Frontmatter**: read from YAML (Obsidian) or JSON (Loom Desktop) blocks.
- **Obsidian compatibility**:
  - import reads a vault: frontmatter, `[[wikilinks]]`, embeds and tags;
  - export writes `.md` files plus attachments;
  - neither creates a second authoritative vault.

Why dedicated tables instead of reusing graph memory (`graph_entities`, `graph_memories`, `graph_memory_lineage`):
- graph memory is scoped per agent, and its names must be unique within an agent;
- its memories decay, and they can be merged or forgotten by `Consolidate`;
- note history must never be lost or rewritten.

Notes still join the knowledge graph: a note can be associated with graph entities and memories, and an agent can read and write notes through `NotesService`, with the same permissions and search a person has.

### Moving Desktop's data in

When Desktop first connects to a backend on this version, it should send its JSON files to `WorkspaceService.ImportDesktopState`:
- `projects.json`, `work.json`, `intents.json`, `experiments.json`, `canvas-layout.json`, `installation.json`;
- the knowledge vault's ledger and history;
- the localStorage keys listed above.

The backend processes the snapshot in one transaction. It records a single hash of the files and localStorage in `_merge_sources`. An exact retry returns the original counts with `already_imported` set. A different hash does not establish which records are newer. Legacy snapshots lack a backend base version, so the importer inserts only missing `(kind, id)` pairs and missing UI state keys. Normal versioned writes remain available for edits.

The count for each record kind covers new rows. Suffixes distinguish identical rows (`_unchanged`), conflicting live rows (`_skipped_existing`) and soft deletes (`_skipped_deleted`). Existing UI keys count as `ui_state_skipped_existing`. Desktop should retain the source files for reconciliation when values were skipped. A populated database alone does not establish that this snapshot was processed.

## Phase 3: traces (built)

- **Tables.** Migration 000020 adds `trace_spans`, `traces` and `trace_imports`:
  - each span keeps its full hierarchy (parent ID), timestamps, attributes, events, status, token usage, cost and model, plus its source (`live`, `archive:<sha256>` or `phoenix:<sha256>`) and its trace's owner;
  - `traces` is the index the trace browser lists. It is computed with the rules Loom Desktop applied to its JSONL archive: the earliest parentless span is the root; project, agent and session come from the first span that has them; any error status marks the trace.
- **One span pipeline.** The GetTrace trace store hands every span it admits to a trace, with that trace's owner, to a background writer (`pkg/server/trace_persistence.go`). The writer persists the span to `loom.db`. GetTrace reads the database for traces no longer in memory, under the same owner rule. The embedded observability tracer stores eval runs, not spans, so there is no second span store.
- **API.** `TraceStoreService` (`proto/loom/v1/trace_store.proto`) serves `GET /v1/traces`, `POST /v1/traces:query`, `/v1/traces:overview` and `/v1/traces:stats`, filtered by owner. A single trace is still `GET /v1/traces/{trace_id}`.
- **Imports.** `looms traces import <file>` reads Loom JSONL archives and Phoenix SQLite databases.
  - Each file is imported in one transaction and recorded by SHA-256, so a repeat import changes nothing.
  - Imported traces are owned by the importing user. By default that is `default-user`, the identity every caller has when authentication is off. With authentication on, `--owner` names the user who should read them, and `looms traces set-owner` moves existing traces to a new owner.
  - A span already stored is kept. A copy with more attributes enriches it, and a copy with other content is recorded in `_merge_superseded_rows`.
  - `--exclude-manifest` skips trace IDs listed in a manifest, such as known synthetic test traces.
  - Imports are CLI-only, so the API can never be made to read arbitrary files.

Constraints agreed for this phase:

- **Owner-only access.**
  - Every trace row carries an owner and is readable only by that owner, with the same check `GetTrace` applies. Spans are stored unredacted, so this check is what keeps them private.
  - Archive imports get an explicit owner, the importing user (`default-user` on a local install without authentication). They are never readable by everyone.
- **One span pipeline.**
  - Persisting traces extends the existing `SinkTracer` and trace-store path (`pkg/observability/span_sink.go`, `pkg/server/observability_rpc.go`; upstream #649). It does not add a second pipeline.
  - The embedded tracer's own SQLite span tables are either reused or replaced, not kept alongside.
- **Identity and deduplication.**
  - Rows are keyed by canonical trace ID and span ID.
  - The import ledger is keyed by the archive file's SHA-256, so a repeat import changes nothing.
  - Listings must match the existing JSONL trace index, derived from the data format itself.
- **Synthetic test records.** The synthetic records in the installed app's trace store (12 traces, 36 spans, listed in a local cleanup manifest) are not imported as real data. Removing them needs the user's separate approval.
- **Desktop.** Desktop's trace reading moves to the backend API in the same switch-over. The sidecar is retired only with the user's approval.

## Phase 4: retire the old stores (after verification)

After each phase is verified row by row, its old store is removed:
- Desktop's JSON files and its localStorage stores;
- the Iceberg trace store;
- the backend's legacy files, already removed in phase 1.

Ballista's source code is not touched.
