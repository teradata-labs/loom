-- Copyright 2026 Teradata
--
-- Licensed under the Apache License, Version 2.0 (the "License");
-- you may not use this file except in compliance with the License.

-- 000031_message_thinking.down.sql

ALTER TABLE messages DROP COLUMN IF EXISTS stop_reason;
ALTER TABLE messages DROP COLUMN IF EXISTS thinking_content;
