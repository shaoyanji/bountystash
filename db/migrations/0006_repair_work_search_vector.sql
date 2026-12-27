BEGIN;

-- Rebuild search_vector so databases that applied an earlier 0003 (or a variant
-- of it) converge on one definition. It reads lowercase keys first and falls
-- back to legacy PascalCase keys, so packets stored before NormalizedPacket
-- gained JSON tags are indexed too. Array fields arrive as their text form
-- (["a", "b"]); translate() turns brackets and quotes into spaces.
DROP INDEX IF EXISTS work_versions_search_vector_idx;

ALTER TABLE work_versions
    DROP COLUMN IF EXISTS search_vector;

ALTER TABLE work_versions
    ADD COLUMN search_vector tsvector
    GENERATED ALWAYS AS (
        to_tsvector(
            'english',
            COALESCE(packet->>'title', packet->>'Title', '') || ' ' ||
            translate(COALESCE(packet->>'scope', packet->>'Scope', ''), '[]"', '   ') || ' ' ||
            translate(COALESCE(packet->>'deliverables', packet->>'Deliverables', ''), '[]"', '   ') || ' ' ||
            translate(COALESCE(packet->>'acceptance_criteria', packet->>'AcceptanceCriteria', ''), '[]"', '   ')
        )
    ) STORED;

CREATE INDEX work_versions_search_vector_idx
    ON work_versions USING GIN (search_vector);

COMMENT ON COLUMN work_versions.search_vector IS
    'Full-text search vector for packet title, scope, deliverables, and acceptance criteria';

COMMIT;
