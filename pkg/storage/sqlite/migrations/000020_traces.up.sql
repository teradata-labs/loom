-- Traces in the Loom database: live spans the server records (through the
-- GetTrace trace store, the one span pipeline) and imported archives. Every
-- trace has an owner and is readable only by callers the server's owner rule
-- admits; spans are kept unredacted for that owner.

-- One row per span. rowid order is recording order (file order for imports),
-- which decides "first span with an attribute" for the trace index.
CREATE TABLE IF NOT EXISTS trace_spans (
    trace_id        TEXT NOT NULL,
    span_id         TEXT NOT NULL,
    parent_id       TEXT NOT NULL DEFAULT '',
    name            TEXT NOT NULL DEFAULT '',
    start_time_us   INTEGER,
    end_time_us     INTEGER,
    duration_us     INTEGER,
    status          TEXT NOT NULL DEFAULT '',
    status_message  TEXT NOT NULL DEFAULT '',
    attributes_json TEXT NOT NULL DEFAULT '{}',
    events_json     TEXT NOT NULL DEFAULT '[]',
    -- Index inputs lifted from the span (and, for archives, its line).
    project         TEXT NOT NULL DEFAULT '',
    agent_id        TEXT NOT NULL DEFAULT '',
    session_attr    TEXT NOT NULL DEFAULT '',
    loom_session_id TEXT NOT NULL DEFAULT '',
    line_session_id TEXT NOT NULL DEFAULT '',
    input_tokens    INTEGER NOT NULL DEFAULT 0,
    output_tokens   INTEGER NOT NULL DEFAULT 0,
    total_tokens    INTEGER NOT NULL DEFAULT 0,
    cost_usd        REAL NOT NULL DEFAULT 0,
    model           TEXT NOT NULL DEFAULT '',
    owner_user_id   TEXT NOT NULL DEFAULT '',
    source          TEXT NOT NULL,
    recorded_at     TEXT NOT NULL,
    UNIQUE (trace_id, span_id)
);
CREATE INDEX IF NOT EXISTS idx_trace_spans_trace ON trace_spans(trace_id);

-- One row per trace: the index the trace browser lists.
CREATE TABLE IF NOT EXISTS traces (
    trace_id      TEXT PRIMARY KEY,
    owner_user_id TEXT NOT NULL DEFAULT '',
    source        TEXT NOT NULL,
    root_name     TEXT NOT NULL DEFAULT '',
    start_us      INTEGER NOT NULL DEFAULT 0,
    end_us        INTEGER NOT NULL DEFAULT 0,
    span_count    INTEGER NOT NULL DEFAULT 0,
    project       TEXT NOT NULL DEFAULT '',
    agent         TEXT NOT NULL DEFAULT '',
    session       TEXT NOT NULL DEFAULT '',
    has_error     INTEGER NOT NULL DEFAULT 0,
    input_tokens  INTEGER NOT NULL DEFAULT 0,
    output_tokens INTEGER NOT NULL DEFAULT 0,
    total_tokens  INTEGER NOT NULL DEFAULT 0,
    cost_usd      REAL NOT NULL DEFAULT 0,
    updated_at    TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_traces_owner_start ON traces(owner_user_id, start_us);
CREATE INDEX IF NOT EXISTS idx_traces_project ON traces(project);
CREATE INDEX IF NOT EXISTS idx_traces_agent ON traces(agent);
CREATE INDEX IF NOT EXISTS idx_traces_session ON traces(session);
CREATE INDEX IF NOT EXISTS idx_traces_source ON traces(source);

-- Import ledger: one row per imported file, keyed by its SHA-256, so a
-- repeated import is a no-op.
CREATE TABLE IF NOT EXISTS trace_imports (
    sha256         TEXT PRIMARY KEY,
    source         TEXT NOT NULL,
    format         TEXT NOT NULL,
    file           TEXT NOT NULL,
    owner_user_id  TEXT NOT NULL,
    lines          INTEGER NOT NULL DEFAULT 0,
    spans_inserted INTEGER NOT NULL DEFAULT 0,
    spans_present  INTEGER NOT NULL DEFAULT 0,
    spans_enriched INTEGER NOT NULL DEFAULT 0,
    spans_conflict INTEGER NOT NULL DEFAULT 0,
    spans_skipped  INTEGER NOT NULL DEFAULT 0,
    traces         INTEGER NOT NULL DEFAULT 0,
    imported_at    TEXT NOT NULL
);
