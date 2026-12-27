-- Migration 0003: Add full-text search support for work_versions
BEGIN;

-- Add a generated column for full-text search vector on packet content.
-- A generated column cannot use a subquery, so the JSON arrays are flattened by
-- quoting them out of their text form: `->>` returns `["a", "b"]` and
-- translate turns brackets and quotes into spaces. array_to_string(text, text)
-- does not exist, which is why this migration previously failed on every fresh
-- database and left search_vector absent.
ALTER TABLE work_versions
ADD COLUMN IF NOT EXISTS search_vector tsvector
GENERATED ALWAYS AS (
    to_tsvector('english',
        COALESCE(packet->>'title', '') || ' ' ||
        translate(COALESCE(packet->>'scope', ''), '[]"', '   ') || ' ' ||
        translate(COALESCE(packet->>'deliverables', ''), '[]"', '   ') || ' ' ||
        translate(COALESCE(packet->>'acceptance_criteria', ''), '[]"', '   ')
    )
) STORED;

-- Create GIN index for efficient full-text search
CREATE INDEX IF NOT EXISTS work_versions_search_vector_idx 
ON work_versions USING GIN (search_vector);

-- Add a comment explaining the search functionality
COMMENT ON COLUMN work_versions.search_vector IS 'Full-text search vector for packet title, scope, deliverables, and acceptance criteria';

COMMIT;
