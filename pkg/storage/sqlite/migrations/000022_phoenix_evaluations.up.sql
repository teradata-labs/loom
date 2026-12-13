-- Arize Phoenix evaluation data that belongs to imported traces: annotations
-- on traces and sessions, Phoenix's per-span cost records, and its session
-- groupings. Rows carry the owner of the import, like the traces themselves,
-- and are filled by `looms traces import --format phoenix`.

CREATE TABLE IF NOT EXISTS trace_annotations (
    trace_id          TEXT NOT NULL,
    name              TEXT NOT NULL,
    identifier        TEXT NOT NULL DEFAULT '',
    label             TEXT,
    score             REAL,
    explanation       TEXT,
    metadata_json     TEXT NOT NULL DEFAULT '{}',
    annotator_kind    TEXT NOT NULL DEFAULT '',
    annotation_source TEXT NOT NULL DEFAULT '',
    created_at        TEXT NOT NULL DEFAULT '',
    updated_at        TEXT NOT NULL DEFAULT '',
    owner_user_id     TEXT NOT NULL,
    source            TEXT NOT NULL,
    PRIMARY KEY (trace_id, name, identifier)
);
CREATE INDEX IF NOT EXISTS idx_trace_annotations_owner ON trace_annotations(owner_user_id, name);

CREATE TABLE IF NOT EXISTS trace_session_annotations (
    session_id        TEXT NOT NULL,
    name              TEXT NOT NULL,
    identifier        TEXT NOT NULL DEFAULT '',
    label             TEXT,
    score             REAL,
    explanation       TEXT,
    metadata_json     TEXT NOT NULL DEFAULT '{}',
    annotator_kind    TEXT NOT NULL DEFAULT '',
    annotation_source TEXT NOT NULL DEFAULT '',
    created_at        TEXT NOT NULL DEFAULT '',
    updated_at        TEXT NOT NULL DEFAULT '',
    owner_user_id     TEXT NOT NULL,
    source            TEXT NOT NULL,
    PRIMARY KEY (session_id, name, identifier)
);
CREATE INDEX IF NOT EXISTS idx_trace_session_annotations_owner ON trace_session_annotations(owner_user_id, name);

CREATE TABLE IF NOT EXISTS trace_sessions (
    session_id    TEXT PRIMARY KEY,
    project       TEXT NOT NULL DEFAULT '',
    start_us      INTEGER,
    end_us        INTEGER,
    owner_user_id TEXT NOT NULL,
    source        TEXT NOT NULL
);

-- details_json is Phoenix's span_cost_details for the span: a list of
-- {token_type, is_prompt, cost, tokens, cost_per_token}.
CREATE TABLE IF NOT EXISTS trace_span_costs (
    trace_id          TEXT NOT NULL,
    span_id           TEXT NOT NULL,
    model             TEXT NOT NULL DEFAULT '',
    provider          TEXT NOT NULL DEFAULT '',
    span_start_us     INTEGER,
    total_cost        REAL,
    total_tokens      REAL,
    prompt_cost       REAL,
    prompt_tokens     REAL,
    completion_cost   REAL,
    completion_tokens REAL,
    details_json      TEXT NOT NULL DEFAULT '[]',
    owner_user_id     TEXT NOT NULL,
    source            TEXT NOT NULL,
    PRIMARY KEY (trace_id, span_id)
);
CREATE INDEX IF NOT EXISTS idx_trace_span_costs_owner ON trace_span_costs(owner_user_id);
