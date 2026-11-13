-- Copyright 2026 Teradata
--
-- Licensed under the Apache License, Version 2.0 (the "License");
-- you may not use this file except in compliance with the License.

-- 000034_workspace_rls.up.sql
-- Workspaces belong to their owner, as sessions belong to theirs (000007,
-- 000016): a caller sees and changes only the workspaces it owns, and only
-- their repos. Same resolution as every other user table: loom_current_user_id().
--
-- FORCE is not optional. Loom connects as the role that owns these tables, and
-- an owner is exempt from row security under ENABLE alone: without FORCE the
-- policies below would bind no query loom itself runs (same as 000007). A
-- superuser still bypasses them; a deployment that needs isolation must not
-- connect as one.

ALTER TABLE loom_workspaces ENABLE ROW LEVEL SECURITY;
ALTER TABLE loom_workspace_repos ENABLE ROW LEVEL SECURITY;
ALTER TABLE loom_workspaces FORCE ROW LEVEL SECURITY;
ALTER TABLE loom_workspace_repos FORCE ROW LEVEL SECURITY;

DROP POLICY IF EXISTS loom_workspaces_user_isolation ON loom_workspaces;
CREATE POLICY loom_workspaces_user_isolation ON loom_workspaces
    USING (owner_user_id = loom_current_user_id())
    WITH CHECK (owner_user_id = loom_current_user_id());

DROP POLICY IF EXISTS loom_workspace_repos_user_isolation ON loom_workspace_repos;
CREATE POLICY loom_workspace_repos_user_isolation ON loom_workspace_repos
    USING (workspace_id IN (SELECT id FROM loom_workspaces WHERE owner_user_id = loom_current_user_id()))
    WITH CHECK (workspace_id IN (SELECT id FROM loom_workspaces WHERE owner_user_id = loom_current_user_id()));
