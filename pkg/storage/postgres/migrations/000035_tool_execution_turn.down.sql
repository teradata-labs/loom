-- Copyright 2026 Teradata
--
-- Licensed under the Apache License, Version 2.0 (the "License");
-- you may not use this file except in compliance with the License.

-- 000035_tool_execution_turn.down.sql

ALTER TABLE tool_executions DROP COLUMN IF EXISTS turn;
