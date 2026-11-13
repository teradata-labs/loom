-- Copyright 2026 Teradata
--
-- Licensed under the Apache License, Version 2.0 (the "License");
-- you may not use this file except in compliance with the License.

-- 000033_tool_execution_turn.up.sql
-- The turn a tool execution ran in, derived at insert from the session's
-- messages like messages.turn. A rewind (SessionStore.TruncateFrom) removes
-- the tool executions of the turns it removes; without this column a tool
-- execution cannot be tied to a turn. Existing rows keep 0: they belong to no
-- known turn, so a rewind never removes them.
ALTER TABLE tool_executions ADD COLUMN IF NOT EXISTS turn BIGINT NOT NULL DEFAULT 0;
