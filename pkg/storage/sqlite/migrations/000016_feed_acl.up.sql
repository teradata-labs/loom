-- feed_project_acl: per-project read/append/manage rights. A principal may
-- read, append, or grant on a project only if a row grants that specific
-- right. No row means no access. can_manage is the ownership/grant right and
-- is distinct from can_append: an append-only principal cannot grant or revoke.
CREATE TABLE feed_project_acl (
    project    TEXT NOT NULL,
    principal  TEXT NOT NULL,
    can_read   INTEGER NOT NULL DEFAULT 0,
    can_append INTEGER NOT NULL DEFAULT 0,
    can_manage INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (project, principal)
);
