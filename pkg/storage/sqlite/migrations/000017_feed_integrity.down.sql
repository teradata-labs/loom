-- A downgrade cannot represent duplicate IDs across projects: the INSERT
-- intentionally fails rather than silently dropping evidence.
ALTER TABLE feed_evidence RENAME TO feed_evidence_scoped;
CREATE TABLE feed_evidence (
    evidence_id TEXT NOT NULL,
    project TEXT NOT NULL,
    version TEXT NOT NULL DEFAULT '1',
    sha256 TEXT NOT NULL,
    selector TEXT NOT NULL DEFAULT '',
    author TEXT NOT NULL,
    recorded_at TEXT NOT NULL,
    content TEXT NOT NULL,
    PRIMARY KEY (evidence_id, version)
);
INSERT INTO feed_evidence SELECT * FROM feed_evidence_scoped;
DROP TABLE feed_evidence_scoped;
DROP TABLE feed_projects;
DROP TABLE feed_metadata;
