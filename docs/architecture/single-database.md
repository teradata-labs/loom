# One database for Loom

Status: phase 1 done (2026-12-12); phases 2-4 proposed.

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

On this machine, 448,870 eval runs, 48 evals, 38 eval metrics, 10 tools and 2 tool sources were folded in and checked row by row. `hitl.db` was empty. The schema went from version 14 to 18.

## Phase 2: Desktop entities and notes (proposed)

A new migration adds the tables below. A new `WorkspaceService` and `NotesService` (gRPC plus HTTP gateway routes under `/v1/workspace` and `/v1/notes`) are their only way in.

### Workspace tables

Each row carries `origin`: `live`, `import:<file sha>` or `archive:<name>`.

- **`installation`**: key/value pairs, including `install_id` (taken over from Desktop's `installation.json`, so trace keys stay valid) and `created_at`.
- **`projects`**: id, name, data_json, created_at, updated_at, deleted_at. Also `project_trace_links`. The active project goes in `ui_state`.
- **`intents`, `intent_versions` and `acceptance_criteria`**: every version is kept, and versions are never overwritten.
- **`work_items` and `attention_items`**:
  - `project_id`, `intent_id` and `session_id` are real columns;
  - `artifact_ids` and `autonomy_history` become child tables;
  - `execution_id` takes over from the localStorage `exec-work` map.
- **`experiments` and `experiment_arms`**: `project_id` and `work_item_id` are real columns, replacing the localStorage `exp-work` map. Evidence files are referenced by path and hash.
- **`ui_state`**: (scope, key, value_json, updated_at). This covers the canvas layout, the active project, layers, chat drafts and the other localStorage keys worth keeping. Purely visual preferences, such as theme, may stay in the webview.

### Notes: dedicated tables, not graph memory

- **`notes`**: id, path (unique per project), title, project_id, created_at, updated_at, deleted_at. Deleting a note only sets `deleted_at`.
- **`note_versions`**: note_id, version, markdown, frontmatter_json, author (a user or an agent ID), created_at. Each save appends a version.
- **`note_links`**: source_note_id, target_note_id or an unresolved target name, kind (`wikilink`, `embed`, `tag`). Backlinks come from the same table, so links work in both directions.
- **`note_associations`**: note_id, entity_type (`project`, `agent`, `session`, `experiment`, `trace`, `memory`, `task`) and entity_id.
- **`notes_fts`**: an FTS5 index over the current version's title and markdown.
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

When Desktop first connects to a backend on this version, it sends its JSON files to `WorkspaceService.ImportDesktopState`:
- `projects.json`, `work.json`, `intents.json`, `experiments.json`, `canvas-layout.json`, `installation.json`;
- the knowledge vault's ledger and history;
- the localStorage keys listed above.

The backend stores them in one transaction, records each file's hash in `_merge_sources` (a repeated import adds nothing), and returns per-entity counts. Desktop removes its own files only after those counts match its own count of what it sent.

## Phase 3: traces (proposed)

- **Tables.** `trace_spans`, `traces`, `trace_index` and `trace_imports` in loom.db, following the trace-DB schema version 2:
  - rows are keyed by install, source, trace and span;
  - the original span JSON is kept, with typed token, cost and time columns.
- **API.** A backend trace store and API serve Desktop's trace browser.
- **Import.** The 294,256-record JSONL archive and the two Phoenix databases are imported as separate sources.
- **Iceberg store.** It stops being a store. The Ballista/DataFusion sidecar may stay as a read-only analytics engine over loom.db, or over exports of it.

## Phase 4: retire the old stores (after verification)

After each phase is verified row by row, its old store is removed:
- Desktop's JSON files and its localStorage stores;
- the Iceberg trace store;
- the backend's legacy files, already removed in phase 1.

Ballista's source code is not touched.
