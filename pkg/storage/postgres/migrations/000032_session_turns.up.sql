-- Copyright 2026 Teradata
--
-- Licensed under the Apache License, Version 2.0 (the "License");
-- you may not use this file except in compliance with the License.

-- 000032_session_turns.up.sql
-- How many turns a session has had (agent.TurnCounter, pkg/agent/session_turns.go).
-- Every entry into the conversation loop that held the session counts one,
-- and so does a rewind, so the count only grows. An agent object whose copy of
-- the session is from a lower count holds a stale copy and loads it again.
-- 0 is every existing row: no object has a copy it believes newer, so this
-- changes no behaviour until a turn is counted.
ALTER TABLE sessions ADD COLUMN IF NOT EXISTS turns BIGINT NOT NULL DEFAULT 0;
