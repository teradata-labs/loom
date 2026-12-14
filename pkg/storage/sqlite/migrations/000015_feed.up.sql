-- Feed: the durable, append-only per-project event log that powers the
-- human-agent collaboration feed. feed_events is the authoritative record;
-- the bus and shared memory are projections of it, never the other way around.

CREATE TABLE feed_events (
    project        TEXT NOT NULL,
    seq            INTEGER NOT NULL,
    event_id       TEXT NOT NULL,
    content_hash   TEXT NOT NULL,
    author         TEXT NOT NULL,
    principal_kind TEXT NOT NULL DEFAULT '',
    delegation_id  TEXT NOT NULL DEFAULT '',
    recorded_at    TEXT NOT NULL,
    envelope       TEXT NOT NULL,
    PRIMARY KEY (project, seq)
);

CREATE UNIQUE INDEX feed_events_event_id ON feed_events(event_id);

-- Idempotency is scoped to (principal, project, idempotency_key): a same-key,
-- same-content retry returns the original event; a different principal may
-- reuse the same key for a different event.
CREATE TABLE feed_idempotency (
    principal       TEXT NOT NULL,
    project         TEXT NOT NULL,
    idempotency_key TEXT NOT NULL,
    event_id        TEXT NOT NULL,
    content_hash    TEXT NOT NULL,
    PRIMARY KEY (principal, project, idempotency_key)
);

-- feed_evidence: the project-scoped artifact registry. An event may only
-- reference evidence from its own project; every evidence_ref is validated
-- (existence + project + sha256) at append time.
CREATE TABLE feed_evidence (
    evidence_id TEXT NOT NULL,
    project     TEXT NOT NULL,
    version     TEXT NOT NULL DEFAULT '1',
    sha256      TEXT NOT NULL,
    selector    TEXT NOT NULL DEFAULT '',
    author      TEXT NOT NULL,
    recorded_at TEXT NOT NULL,
    content     TEXT NOT NULL,
    PRIMARY KEY (evidence_id, version)
);
