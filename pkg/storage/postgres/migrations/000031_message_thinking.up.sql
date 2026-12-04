-- Copyright 2026 Teradata
--
-- Licensed under the Apache License, Version 2.0 (the "License");
-- you may not use this file except in compliance with the License.

-- 000031_message_thinking.up.sql
-- A message keeps the thinking text of the reply it was made from and why the
-- provider ended that reply, as the SQLite store does. '' is every existing
-- row: its thinking was not kept, and no stop reason was recorded for it.
-- Thinking text is kept for reading a session back; it is never sent to a
-- provider.

ALTER TABLE messages ADD COLUMN IF NOT EXISTS thinking_content TEXT NOT NULL DEFAULT '';
ALTER TABLE messages ADD COLUMN IF NOT EXISTS stop_reason      TEXT NOT NULL DEFAULT '';
