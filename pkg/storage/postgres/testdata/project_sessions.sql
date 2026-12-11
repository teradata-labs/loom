CREATE TABLE project_session_store (
    singleton BOOLEAN PRIMARY KEY DEFAULT TRUE CHECK (singleton),
    store_id TEXT NOT NULL
);
INSERT INTO project_session_store(singleton, store_id) VALUES (TRUE, gen_random_uuid()::text);

ALTER TABLE sessions ADD COLUMN project_id TEXT;
ALTER TABLE sessions ADD COLUMN project_create_name TEXT;
ALTER TABLE sessions ADD COLUMN project_create_agent_id TEXT;
CREATE UNIQUE INDEX project_sessions_root ON sessions(user_id, project_id)
    WHERE project_id IS NOT NULL AND parent_session_id IS NULL;

CREATE FUNCTION protect_project_session() RETURNS trigger AS $$
BEGIN
    IF OLD.project_id IS NOT NULL THEN
        IF TG_OP = 'DELETE' THEN
            RAISE EXCEPTION 'project sessions cannot be deleted';
        END IF;
        IF NEW.parent_session_id IS DISTINCT FROM OLD.parent_session_id THEN
            RAISE EXCEPTION 'project session parent is immutable';
        END IF;
        IF NEW.deleted_at IS NOT NULL AND OLD.deleted_at IS NULL THEN
            RAISE EXCEPTION 'project sessions cannot be deleted';
        END IF;
    END IF;
    IF TG_OP = 'DELETE' THEN
        RETURN OLD;
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;
CREATE TRIGGER project_session_protection
    BEFORE UPDATE OF parent_session_id, deleted_at ON sessions
    FOR EACH ROW EXECUTE FUNCTION protect_project_session();
CREATE TRIGGER project_session_delete_protection
    BEFORE DELETE ON sessions
    FOR EACH ROW EXECUTE FUNCTION protect_project_session();
