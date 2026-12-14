-- Covering indexes for the trace browser: totals, facets, the ordered first
-- page and the grouped overview read these instead of scanning every trace
-- row (about 1.6 s per pass over 290k traces without them).
CREATE INDEX IF NOT EXISTS idx_traces_owner_project_order ON traces(owner_user_id, project, span_count DESC, start_us DESC, trace_id);
CREATE INDEX IF NOT EXISTS idx_traces_owner_agent ON traces(owner_user_id, agent);
CREATE INDEX IF NOT EXISTS idx_traces_owner_session ON traces(owner_user_id, session);
CREATE INDEX IF NOT EXISTS idx_traces_owner_spans ON traces(owner_user_id, span_count);
CREATE INDEX IF NOT EXISTS idx_traces_owner_groups ON traces(owner_user_id, project, agent, session, start_us);
