-- Copyright 2026 Teradata
--
-- Licensed under the Apache License, Version 2.0 (the "License");
-- you may not use this file except in compliance with the License.

-- 000034_workspace_rls.down.sql

DROP POLICY IF EXISTS loom_workspace_repos_user_isolation ON loom_workspace_repos;
DROP POLICY IF EXISTS loom_workspaces_user_isolation ON loom_workspaces;
ALTER TABLE loom_workspace_repos NO FORCE ROW LEVEL SECURITY;
ALTER TABLE loom_workspaces NO FORCE ROW LEVEL SECURITY;
ALTER TABLE loom_workspace_repos DISABLE ROW LEVEL SECURITY;
ALTER TABLE loom_workspaces DISABLE ROW LEVEL SECURITY;
