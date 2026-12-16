-- Replace the non-deferrable partial unique index on content_segments.start_page
-- with a deferrable unique constraint so chapter-path renames/swaps can update
-- start_page in a single statement without transient uniqueness conflicts.
DROP INDEX IF EXISTS content_segments_start_page_idx;

ALTER TABLE content_segments
    ADD CONSTRAINT content_segments_start_page_key UNIQUE (tenant_id, version_id, start_page) DEFERRABLE INITIALLY DEFERRED;
