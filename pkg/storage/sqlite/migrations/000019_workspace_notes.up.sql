-- Workspace and notes: Loom Desktop's data (projects, intents, work items,
-- experiments, UI state) and first-class notes, in the one Loom database.
-- The backend owns these tables; clients reach them only through
-- WorkspaceService and NotesService. Nothing here is deleted in place:
-- deletes set deleted_at, and every change appends a version row.

-- Installation identity (install_id) and other per-install facts.
CREATE TABLE IF NOT EXISTS installation (
    key        TEXT PRIMARY KEY,
    value      TEXT NOT NULL,
    updated_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now'))
);

-- One row per workspace entity. kind is one of: project, intent, work_item,
-- attention_item, experiment. Relationships are real, indexed columns; the
-- entity itself is data_json, as the client defines it. origin says where the
-- row came from (live, import:<sha256>, archive:<name>), which keeps imported
-- and experimental data apart from live work.
CREATE TABLE IF NOT EXISTS workspace_records (
    kind          TEXT NOT NULL,
    id            TEXT NOT NULL,
    project_id    TEXT NOT NULL DEFAULT '',
    intent_id     TEXT NOT NULL DEFAULT '',
    work_item_id  TEXT NOT NULL DEFAULT '',
    experiment_id TEXT NOT NULL DEFAULT '',
    session_id    TEXT NOT NULL DEFAULT '',
    execution_id  TEXT NOT NULL DEFAULT '',
    title         TEXT NOT NULL DEFAULT '',
    status        TEXT NOT NULL DEFAULT '',
    data_json     TEXT NOT NULL,
    version       INTEGER NOT NULL,
    origin        TEXT NOT NULL DEFAULT 'live',
    created_at    TEXT NOT NULL,
    updated_at    TEXT NOT NULL,
    deleted_at    TEXT,
    PRIMARY KEY (kind, id)
);
CREATE INDEX IF NOT EXISTS idx_workspace_records_project ON workspace_records(project_id, kind);
CREATE INDEX IF NOT EXISTS idx_workspace_records_intent ON workspace_records(intent_id) WHERE intent_id <> '';
CREATE INDEX IF NOT EXISTS idx_workspace_records_work_item ON workspace_records(work_item_id) WHERE work_item_id <> '';
CREATE INDEX IF NOT EXISTS idx_workspace_records_experiment ON workspace_records(experiment_id) WHERE experiment_id <> '';
CREATE INDEX IF NOT EXISTS idx_workspace_records_session ON workspace_records(session_id) WHERE session_id <> '';

-- Every version of every record, including deletes. Append-only.
CREATE TABLE IF NOT EXISTS workspace_record_versions (
    kind       TEXT NOT NULL,
    id         TEXT NOT NULL,
    version    INTEGER NOT NULL,
    data_json  TEXT NOT NULL,
    deleted    INTEGER NOT NULL DEFAULT 0,
    changed_by TEXT NOT NULL DEFAULT '',
    changed_at TEXT NOT NULL,
    PRIMARY KEY (kind, id, version)
);

-- Client state worth keeping across reinstalls: active project and intent,
-- canvas layout, drafts, run records. Keyed by scope and key.
CREATE TABLE IF NOT EXISTS ui_state (
    scope      TEXT NOT NULL,
    key        TEXT NOT NULL,
    value_json TEXT NOT NULL,
    updated_at TEXT NOT NULL,
    PRIMARY KEY (scope, key)
);

-- Notes: Markdown documents shared by people and agents.
CREATE TABLE IF NOT EXISTS notes (
    id              TEXT PRIMARY KEY,
    project_id      TEXT NOT NULL DEFAULT '',
    path            TEXT NOT NULL,
    title           TEXT NOT NULL,
    current_version INTEGER NOT NULL,
    origin          TEXT NOT NULL DEFAULT 'live',
    created_at      TEXT NOT NULL,
    updated_at      TEXT NOT NULL,
    deleted_at      TEXT,
    UNIQUE (project_id, path)
);
CREATE INDEX IF NOT EXISTS idx_notes_project ON notes(project_id, updated_at);

-- Every saved version of a note. Append-only.
CREATE TABLE IF NOT EXISTS note_versions (
    note_id          TEXT NOT NULL REFERENCES notes(id),
    version          INTEGER NOT NULL,
    markdown         TEXT NOT NULL,
    frontmatter_json TEXT NOT NULL DEFAULT '{}',
    author           TEXT NOT NULL DEFAULT '',
    created_at       TEXT NOT NULL,
    PRIMARY KEY (note_id, version)
);

-- Links from a note's current version: [[wikilinks]], ![[embeds]], #tags.
-- target_note_id is filled when the target resolves to a note in the same
-- project; backlinks are the rows whose target is a given note.
CREATE TABLE IF NOT EXISTS note_links (
    source_note_id TEXT NOT NULL REFERENCES notes(id),
    target_name    TEXT NOT NULL,
    kind           TEXT NOT NULL,
    target_note_id TEXT,
    PRIMARY KEY (source_note_id, kind, target_name)
);
CREATE INDEX IF NOT EXISTS idx_note_links_target ON note_links(target_note_id) WHERE target_note_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_note_links_name ON note_links(target_name);

-- Associations between a note and anything else Loom stores.
CREATE TABLE IF NOT EXISTS note_associations (
    note_id     TEXT NOT NULL REFERENCES notes(id),
    entity_type TEXT NOT NULL,
    entity_id   TEXT NOT NULL,
    created_by  TEXT NOT NULL DEFAULT '',
    created_at  TEXT NOT NULL,
    PRIMARY KEY (note_id, entity_type, entity_id)
);
CREATE INDEX IF NOT EXISTS idx_note_associations_entity ON note_associations(entity_type, entity_id);

-- Full-text search over each note's current title and Markdown. Maintained
-- by the notes store on every save (the body lives in note_versions).
CREATE VIRTUAL TABLE IF NOT EXISTS notes_fts USING fts5(
    note_id UNINDEXED,
    title,
    body,
    tokenize = 'porter unicode61'
);
