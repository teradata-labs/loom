-- Copyright 2026 Teradata
--
-- Licensed under the Apache License, Version 2.0 (the "License");
-- you may not use this file except in compliance with the License.
-- 000030_workspaces.up.sql
--
-- A workspace is where work lives: one body of work, the repositories it
-- spans, its sessions. Every session binds to exactly one, for its whole
-- life. `kind` decides the shape of the workspace directory. Row security for
-- these tables is added by the next migration (000031_workspace_rls).
--
-- The tables carry the loom_ prefix. A product that embeds loom shares its
-- schema and can have a workspaces table of its own; with the plain name,
-- CREATE TABLE IF NOT EXISTS would take that table for loom's and the next
-- migration would put loom's policies on it.
--
-- This migration creates the schema and writes no row. Sessions that predate
-- it keep workspace_id = '' and are adopted at run time: the first time a user
-- is seen, workspace.Manager.EnsurePersonal creates that user's personal
-- workspace, with its directory, and Store.AdoptUnboundSessions binds the
-- user's unbound sessions to it.
--
-- The adoption is not done here in SQL, for two reasons. Run as the
-- non-superuser role that owns the tables, a statement that names no user
-- sees no session row (sessions has FORCE ROW LEVEL SECURITY since 000007),
-- so a backfill adopts nothing. Run as a superuser, it creates workspace rows
-- with root_path = '', which the open check then reports as a missing
-- directory, and which stop EnsurePersonal from ever making a real one.

CREATE TABLE IF NOT EXISTS loom_workspaces (
    id             TEXT        PRIMARY KEY,
    owner_user_id  TEXT        NOT NULL DEFAULT 'default-user',
    name           TEXT        NOT NULL,
    kind           TEXT        NOT NULL,
    root_path      TEXT        NOT NULL DEFAULT '',
    is_personal    BOOLEAN     NOT NULL DEFAULT FALSE,
    status         TEXT        NOT NULL DEFAULT 'active',
    config_json    JSONB       NOT NULL DEFAULT '{}'::jsonb,
    created_at     TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at     TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
-- Deleting a workspace is a status change and the row stays. Both rules
-- therefore hold among live rows only: a deleted workspace does not keep its
-- name, and a deleted personal workspace does not stop the next one.
CREATE UNIQUE INDEX IF NOT EXISTS loom_ws_owner_name
    ON loom_workspaces (owner_user_id, name) WHERE status <> 'deleted';
CREATE UNIQUE INDEX IF NOT EXISTS loom_ws_personal
    ON loom_workspaces (owner_user_id) WHERE is_personal AND status <> 'deleted';

CREATE TABLE IF NOT EXISTS loom_workspace_repos (
    workspace_id   TEXT NOT NULL REFERENCES loom_workspaces(id) ON DELETE CASCADE,
    name           TEXT NOT NULL,
    url            TEXT NOT NULL,
    ref            TEXT NOT NULL,
    worktree_path  TEXT NOT NULL,
    PRIMARY KEY (workspace_id, name)
);

ALTER TABLE sessions ADD COLUMN IF NOT EXISTS workspace_id TEXT NOT NULL DEFAULT '';
CREATE INDEX IF NOT EXISTS idx_sessions_workspace ON sessions (workspace_id);
