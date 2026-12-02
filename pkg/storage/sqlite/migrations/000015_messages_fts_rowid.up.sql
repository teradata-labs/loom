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

-- 000015_messages_fts_rowid.up.sql
-- Key each row of the message search index by the id of its message
-- (messages_fts5.rowid = messages.id), and replace the three sync triggers.
--
-- Before: the update and delete triggers ran
--   DELETE FROM messages_fts5 WHERE message_id = OLD.id
-- message_id is an UNINDEXED column, so FTS5 read every index row to find
-- one. The update trigger had no column list, so it ran for every update of
-- a messages row, also one that changed only folded, task_id or a cost
-- column. A fold of 1,000 messages was 1,000 reads of the whole index.
--
-- After: the triggers delete WHERE rowid = OLD.id, which is a primary-key
-- lookup in FTS5, and the update trigger runs only when a column the index
-- row holds is in the SET list. The message_id column is still written: the
-- search queries join on it.
--
-- The same triggers are defined in pkg/agent/session_store_fts.go, which
-- installs them when the session store opens a database. Keep the two in
-- step (TestMessagesFTS_SchemaPathsAgree in pkg/storage/backend).
--
-- The migrator runs this file and the version record in one transaction. If
-- a statement fails, the previous index and triggers stay.

-- Step 0: the two tables this migration reads and writes, as 000001 defines
-- them. They are here already in every database that ran 000001 or that the
-- session store opened, and both statements then do nothing. They are missing
-- only in a database the migrator took over at version 1 without running
-- 000001 (bootstrapIfNeeded) and that the session store never opened; the
-- statements below fail there with "no such table" without them.
CREATE TABLE IF NOT EXISTS messages (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    session_id TEXT NOT NULL,
    role TEXT NOT NULL,
    content TEXT,
    tool_calls_json TEXT,
    tool_use_id TEXT,
    tool_result_json TEXT,
    session_context TEXT DEFAULT 'direct',
    timestamp INTEGER NOT NULL,
    token_count INTEGER DEFAULT 0,
    cost_usd REAL DEFAULT 0,
    agent_id TEXT,
    FOREIGN KEY (session_id) REFERENCES sessions(id) ON DELETE CASCADE
);

CREATE VIRTUAL TABLE IF NOT EXISTS messages_fts5 USING fts5(
    message_id UNINDEXED,
    session_id UNINDEXED,
    role UNINDEXED,
    content,
    timestamp UNINDEXED,
    tokenize='porter unicode61'
);

-- Step 1: rebuild the index rows with rowid = id, once.
--
-- The rows of an existing index have rowids that FTS5 assigned, not message
-- ids, so the new triggers would not find them. The trigger text in
-- sqlite_master is the record that a database is already keyed: when the
-- insert and update triggers already write each row at its rowid and the
-- update and delete triggers already delete by rowid (the session store got
-- there first, with these triggers or an earlier form of them), both
-- statements below change nothing. messagesFTSTriggersKeyed in
-- pkg/agent/session_store_fts.go is the same test.
DELETE FROM messages_fts5
WHERE (
    SELECT COUNT(*) FROM sqlite_master
    WHERE type = 'trigger'
      AND ((name = 'messages_fts5_insert' AND sql LIKE '%INSERT INTO messages_fts5(rowid, message_id,%')
        OR (name = 'messages_fts5_update' AND sql LIKE '%INSERT INTO messages_fts5(rowid, message_id,%'
                                          AND sql LIKE '%DELETE FROM messages_fts5 WHERE rowid = OLD.id;%')
        OR (name = 'messages_fts5_delete' AND sql LIKE '%DELETE FROM messages_fts5 WHERE rowid = OLD.id;%'))
) < 3;

INSERT INTO messages_fts5(rowid, message_id, session_id, role, content, timestamp)
SELECT id, id, session_id, role, content, timestamp
FROM messages
WHERE (
    SELECT COUNT(*) FROM sqlite_master
    WHERE type = 'trigger'
      AND ((name = 'messages_fts5_insert' AND sql LIKE '%INSERT INTO messages_fts5(rowid, message_id,%')
        OR (name = 'messages_fts5_update' AND sql LIKE '%INSERT INTO messages_fts5(rowid, message_id,%'
                                          AND sql LIKE '%DELETE FROM messages_fts5 WHERE rowid = OLD.id;%')
        OR (name = 'messages_fts5_delete' AND sql LIKE '%DELETE FROM messages_fts5 WHERE rowid = OLD.id;%'))
) < 3
ORDER BY id;

-- Step 2: replace the triggers. CREATE TRIGGER IF NOT EXISTS would leave the
-- old definitions in place, so drop them first.
DROP TRIGGER IF EXISTS messages_fts5_insert;
DROP TRIGGER IF EXISTS messages_fts5_update;
DROP TRIGGER IF EXISTS messages_fts5_delete;

-- The insert trigger first removes any index row at rowid = NEW.id. No row
-- is there when the index is in step. A stale one (written out of band)
-- would fail the INSERT with a constraint error, and the save of the message
-- with it.
CREATE TRIGGER messages_fts5_insert AFTER INSERT ON messages
BEGIN
    DELETE FROM messages_fts5 WHERE rowid = NEW.id;
    INSERT INTO messages_fts5(rowid, message_id, session_id, role, content, timestamp)
    VALUES (NEW.id, NEW.id, NEW.session_id, NEW.role, NEW.content, NEW.timestamp);
END;

CREATE TRIGGER messages_fts5_update AFTER UPDATE OF id, session_id, role, content, timestamp ON messages
BEGIN
    DELETE FROM messages_fts5 WHERE rowid = OLD.id;
    INSERT INTO messages_fts5(rowid, message_id, session_id, role, content, timestamp)
    VALUES (NEW.id, NEW.id, NEW.session_id, NEW.role, NEW.content, NEW.timestamp);
END;

CREATE TRIGGER messages_fts5_delete AFTER DELETE ON messages
BEGIN
    DELETE FROM messages_fts5 WHERE rowid = OLD.id;
END;
