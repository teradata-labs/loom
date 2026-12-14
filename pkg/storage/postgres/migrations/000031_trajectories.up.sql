CREATE TABLE trajectory_runtime (singleton INTEGER PRIMARY KEY CHECK(singleton=1), instance_id TEXT NOT NULL);
CREATE TABLE trajectory_streams (
 owner_id TEXT NOT NULL, project TEXT NOT NULL, trace_id TEXT NOT NULL,
 source_instance_id TEXT NOT NULL, source_session_id TEXT NOT NULL,
 root_source_session_id TEXT NOT NULL, parent_source_session_id TEXT NOT NULL,
 source_format_version INTEGER NOT NULL CHECK(source_format_version=1),
 schema_version INTEGER NOT NULL CHECK(schema_version=1),
 header_json TEXT NOT NULL, inherited_event_count BIGINT NOT NULL CHECK(inherited_event_count>=0),
 loom_session_id TEXT NOT NULL, root_trace_id TEXT NOT NULL,
 next_seq BIGINT NOT NULL DEFAULT 0 CHECK(next_seq>=0), created_at TEXT NOT NULL, updated_at TEXT NOT NULL,
 PRIMARY KEY(owner_id,project,trace_id), UNIQUE(owner_id,project,source_instance_id,source_session_id)
);
CREATE INDEX trajectory_root_idx ON trajectory_streams(owner_id,project,root_trace_id,trace_id);
CREATE INDEX trajectory_list_idx ON trajectory_streams(owner_id,project,created_at,trace_id);
CREATE TABLE trajectory_events (
 owner_id TEXT NOT NULL, project TEXT NOT NULL, trace_id TEXT NOT NULL,
 source_seq BIGINT NOT NULL CHECK(source_seq>=0), record_key TEXT NOT NULL, event_type TEXT NOT NULL,
 occurred_at_ms BIGINT NOT NULL, event_json TEXT NOT NULL, content_hash TEXT NOT NULL, recorded_at TEXT NOT NULL,
 PRIMARY KEY(owner_id,project,trace_id,source_seq), UNIQUE(owner_id,project,trace_id,record_key),
 FOREIGN KEY(owner_id,project,trace_id) REFERENCES trajectory_streams(owner_id,project,trace_id) ON DELETE CASCADE
);
ALTER TABLE trajectory_streams ENABLE ROW LEVEL SECURITY;
ALTER TABLE trajectory_streams FORCE ROW LEVEL SECURITY;
CREATE POLICY trajectory_streams_owner ON trajectory_streams USING (owner_id=loom_current_user_id()) WITH CHECK (owner_id=loom_current_user_id());
ALTER TABLE trajectory_events ENABLE ROW LEVEL SECURITY;
ALTER TABLE trajectory_events FORCE ROW LEVEL SECURITY;
CREATE POLICY trajectory_events_owner ON trajectory_events USING (owner_id=loom_current_user_id()) WITH CHECK (owner_id=loom_current_user_id());
