-- Copyright 2026 Teradata
--
-- Licensed under the Apache License, Version 2.0 (the "License");
-- you may not use this file except in compliance with the License.

-- 000033_session_run_id.down.sql
DROP INDEX IF EXISTS idx_sessions_user_run;
ALTER TABLE sessions DROP COLUMN IF EXISTS run_id;
