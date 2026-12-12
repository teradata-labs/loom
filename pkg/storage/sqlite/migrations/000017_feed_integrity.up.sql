-- Reserve every historical project. Existing explicit ACLs remain authoritative;
-- projects with no manager are quarantined until a trusted database operator
-- provisions their owner. Historical event authors are NOT assumed to be owners.
CREATE TABLE feed_projects (project TEXT PRIMARY KEY NOT NULL, quarantined INTEGER NOT NULL DEFAULT 0 CHECK(quarantined IN (0,1)));
INSERT INTO feed_projects(project)
SELECT project FROM feed_events UNION SELECT project FROM feed_evidence
UNION SELECT project FROM feed_project_acl;
-- A pre-fix bootstrap race could have created multiple managers. Do not
-- assume any of them is the rightful owner.
UPDATE feed_projects SET quarantined=1 WHERE (SELECT COUNT(*) FROM feed_project_acl a WHERE a.project=feed_projects.project AND a.can_manage=1) != 1;

-- Persistent secret binds cursors to this database generation across restarts.
CREATE TABLE feed_metadata (id INTEGER PRIMARY KEY CHECK (id = 1), cursor_key BLOB NOT NULL);
INSERT INTO feed_metadata(id, cursor_key) VALUES (1, X'');

-- Evidence IDs/versions are unique within a project, not across tenants.
ALTER TABLE feed_evidence RENAME TO feed_evidence_legacy;
CREATE TABLE feed_evidence (
    evidence_id TEXT NOT NULL,
    project TEXT NOT NULL,
    version TEXT NOT NULL DEFAULT '1',
    sha256 TEXT NOT NULL,
    selector TEXT NOT NULL DEFAULT '',
    author TEXT NOT NULL,
    recorded_at TEXT NOT NULL,
    content TEXT NOT NULL,
    PRIMARY KEY (project, evidence_id, version)
);
INSERT INTO feed_evidence SELECT * FROM feed_evidence_legacy;
DROP TABLE feed_evidence_legacy;
