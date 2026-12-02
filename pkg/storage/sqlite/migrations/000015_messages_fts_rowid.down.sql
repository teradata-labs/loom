-- Copyright 2026 Teradata
--
-- Licensed under the Apache License, Version 2.0 (the "License");
-- you may not use this file except in compliance with the License.
-- You may obtain a copy of the License at
--
--     http://www.apache.org/licenses/LICENSE-2.0
--
-- Unless required by applicable law or agreed to in writing, software
-- distributed under the License is distributed on an "AS IS" BASIS,
-- WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
-- See the License for the specific language governing permissions and
-- limitations under the License.

-- 000015_messages_fts_rowid.down.sql
-- Restore the sync triggers of 000001_initial_schema: delete by message_id,
-- and an update trigger with no column list.
--
-- The index rows are not rewritten. They keep rowid = id, and the restored
-- triggers find them by message_id, which every row still carries. Rows the
-- restored insert trigger writes get a rowid from FTS5, so the index is no
-- longer keyed by message id after this: 000015 up rebuilds it when it sees
-- the old triggers.
--
-- The session store installs the new triggers again the next time it opens
-- the database (pkg/agent/session_store_fts.go), as it creates the tables of
-- 000001 again after that migration is rolled back.

DROP TRIGGER IF EXISTS messages_fts5_insert;
DROP TRIGGER IF EXISTS messages_fts5_update;
DROP TRIGGER IF EXISTS messages_fts5_delete;

CREATE TRIGGER messages_fts5_insert AFTER INSERT ON messages
BEGIN
    INSERT INTO messages_fts5(message_id, session_id, role, content, timestamp)
    VALUES (NEW.id, NEW.session_id, NEW.role, NEW.content, NEW.timestamp);
END;

CREATE TRIGGER messages_fts5_update AFTER UPDATE ON messages
BEGIN
    DELETE FROM messages_fts5 WHERE message_id = OLD.id;
    INSERT INTO messages_fts5(message_id, session_id, role, content, timestamp)
    VALUES (NEW.id, NEW.session_id, NEW.role, NEW.content, NEW.timestamp);
END;

CREATE TRIGGER messages_fts5_delete AFTER DELETE ON messages
BEGIN
    DELETE FROM messages_fts5 WHERE message_id = OLD.id;
END;
