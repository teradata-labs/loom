-- 000033_graph_memory_embeddings.up.sql
-- Adds pgvector-backed semantic recall for graph_memories.
--
-- The embedding column is declared without a fixed dimension so it stays
-- model-agnostic (different embedders produce different dimensionalities).
-- VectorRecall always filters by embedding_model, so every candidate row in a
-- single query shares the query vector's dimension and the cosine-distance
-- operator (<=>) never sees a dimension mismatch.
--
-- No ANN index (ivfflat/hnsw) is created: those require a fixed dimension and
-- the workload here is per-agent exact search over a small candidate set.
--
-- pgvector is OPTIONAL. If the extension is not available on the server
-- (stock Postgres), this migration only adds embedding_model and skips the
-- vector column. The store detects the missing column at runtime: inserts
-- omit the embedding and VectorRecall returns no rows (keyword recall is
-- used instead). Installing pgvector later and re-running this block by hand
-- enables vector recall.

ALTER TABLE graph_memories
    ADD COLUMN IF NOT EXISTS embedding_model TEXT;

-- CREATE EXTENSION needs privileges the migration role may lack (managed
-- Postgres often has the extension pre-installed by an admin but does not let
-- the application role create it). So: if the extension is already installed,
-- use it; otherwise try to create it, and if that fails for any reason, carry
-- on without it instead of aborting the whole migration.
DO $$
DECLARE
    have_vector boolean;
BEGIN
    SELECT EXISTS (SELECT 1 FROM pg_extension WHERE extname = 'vector') INTO have_vector;

    IF NOT have_vector AND EXISTS (SELECT 1 FROM pg_available_extensions WHERE name = 'vector') THEN
        BEGIN
            CREATE EXTENSION IF NOT EXISTS vector;
            have_vector := true;
        EXCEPTION WHEN OTHERS THEN
            RAISE NOTICE 'could not create pgvector extension (%); vector recall disabled', SQLERRM;
        END;
    END IF;

    IF have_vector THEN
        ALTER TABLE graph_memories ADD COLUMN IF NOT EXISTS embedding vector;
        -- Partial index to restrict candidates to rows that carry an
        -- embedding for a given agent/model before the exact cosine scan.
        CREATE INDEX IF NOT EXISTS idx_graph_memories_embedding
            ON graph_memories(agent_id, embedding_model)
            WHERE embedding IS NOT NULL;
    ELSE
        RAISE NOTICE 'pgvector not available; graph_memories.embedding not created (vector recall disabled)';
    END IF;
END
$$;
