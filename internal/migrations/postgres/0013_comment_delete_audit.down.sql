DROP INDEX IF EXISTS content_interaction_counts_updated_idx;

ALTER TABLE content_comments
    DROP COLUMN IF EXISTS restored_at,
    DROP COLUMN IF EXISTS restored_by,
    DROP COLUMN IF EXISTS deleted_by_author,
    DROP COLUMN IF EXISTS deleted_by;
