DROP POLICY IF EXISTS loom_workspace_repos_user_isolation ON loom_workspace_repos;
DROP POLICY IF EXISTS loom_workspaces_user_isolation ON loom_workspaces;
ALTER TABLE loom_workspace_repos NO FORCE ROW LEVEL SECURITY;
ALTER TABLE loom_workspaces NO FORCE ROW LEVEL SECURITY;
ALTER TABLE loom_workspace_repos DISABLE ROW LEVEL SECURITY;
ALTER TABLE loom_workspaces DISABLE ROW LEVEL SECURITY;
