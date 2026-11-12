-- Copyright 2026 Teradata
--
-- Licensed under the Apache License, Version 2.0 (the "License");
-- you may not use this file except in compliance with the License.

-- 000031_workspace_rls.up.sql
-- Workspaces belong to their owner, as sessions belong to theirs (000007,
-- 000016): a caller sees and changes only the workspaces it owns, and only
-- their repos. Same resolution as every other user table: loom_current_user_id().
--
-- FORCE is not optional. Loom connects as the role that owns these tables, and
-- an owner is exempt from row security under ENABLE alone: without FORCE the
-- policies below would bind no query loom itself runs (same as 000007). A
-- superuser still bypasses them; a deployment that needs isolation must not
-- connect as one.

ALTER TABLE workspaces ENABLE ROW LEVEL SECURITY;
ALTER TABLE workspace_repos ENABLE ROW LEVEL SECURITY;
ALTER TABLE workspaces FORCE ROW LEVEL SECURITY;
ALTER TABLE workspace_repos FORCE ROW LEVEL SECURITY;

CREATE POLICY workspaces_user_isolation ON workspaces
    USING (owner_user_id = loom_current_user_id())
    WITH CHECK (owner_user_id = loom_current_user_id());

CREATE POLICY workspace_repos_user_isolation ON workspace_repos
    USING (workspace_id IN (SELECT id FROM workspaces WHERE owner_user_id = loom_current_user_id()))
    WITH CHECK (workspace_id IN (SELECT id FROM workspaces WHERE owner_user_id = loom_current_user_id()));
