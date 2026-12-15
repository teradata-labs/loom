-- Copyright 2026 Teradata
--
-- Licensed under the Apache License, Version 2.0 (the "License");
-- you may not use this file except in compliance with the License.

-- 000034_session_run_id.up.sql
-- Run attribution: the workflow run that owns this session. The sessions a
-- state-machine run opens all share the same value, so the cost of a run is a
-- sum over the messages of its sessions. '' means the session was not created
-- for a run (a person opened it directly, or another caller made it), which
-- is every existing row.
ALTER TABLE sessions ADD COLUMN IF NOT EXISTS run_id TEXT NOT NULL DEFAULT '';

-- SessionsInRun reads the sessions of one run for one user
-- (WHERE run_id = $1 AND user_id = $2). user_id is first because the
-- row-security policy filters on it as well.
CREATE INDEX IF NOT EXISTS idx_sessions_user_run ON sessions(user_id, run_id);
