BEGIN;

DROP INDEX IF EXISTS work_versions_search_vector_idx;

ALTER TABLE work_versions
    DROP COLUMN IF EXISTS search_vector;

ALTER TABLE work_versions
    ADD COLUMN search_vector tsvector
    GENERATED ALWAYS AS (
        to_tsvector(
            'english',
            COALESCE(packet->>'Title', packet->>'title', '') || ' ' ||
            COALESCE(packet->>'Scope', packet->>'scope', '') || ' ' ||
            COALESCE(packet->>'Deliverables', packet->>'deliverables', '') || ' ' ||
            COALESCE(packet->>'AcceptanceCriteria', packet->>'acceptance_criteria', '')
        )
    ) STORED;

CREATE INDEX work_versions_search_vector_idx
    ON work_versions USING GIN (search_vector);

COMMENT ON COLUMN work_versions.search_vector IS
    'Full-text search vector for packet title, scope, deliverables, and acceptance criteria';

COMMIT;
