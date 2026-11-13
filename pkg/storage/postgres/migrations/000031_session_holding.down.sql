-- Copyright 2026 Teradata
--
-- Licensed under the Apache License, Version 2.0 (the "License");
-- you may not use this file except in compliance with the License.

-- 000031_session_holding.down.sql

ALTER TABLE sessions DROP COLUMN IF EXISTS holding;
ALTER TABLE sessions DROP COLUMN IF EXISTS run_id;
