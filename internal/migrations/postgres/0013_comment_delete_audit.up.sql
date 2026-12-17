-- Track delete/restore provenance and distinguish author self-deletes from
-- moderator removals so staff cannot restore a comment the author deleted.
ALTER TABLE content_comments
    ADD COLUMN IF NOT EXISTS deleted_by text,
    ADD COLUMN IF NOT EXISTS deleted_by_author boolean NOT NULL DEFAULT false,
    ADD COLUMN IF NOT EXISTS restored_by text,
    ADD COLUMN IF NOT EXISTS restored_at timestamp with time zone;

-- Support incremental catalog sync polling of content interaction counts.
CREATE INDEX IF NOT EXISTS content_interaction_counts_updated_idx
    ON content_interaction_counts (tenant_id, updated_at, content_id)
    WHERE content_version_id IS NULL AND content_kind <> 'comment';
