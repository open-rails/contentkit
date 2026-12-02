-- A version is addressed by its own id. Its media item is its folder,
-- {kind}/{version id}/: the cache row is keyed by that id alone, and a
-- version's access history is found by its id.
DO $ckdo$
BEGIN
    -- The catalog and account tables may share a schema: whichever of the two
    -- migrations runs first re-keys the shared table.
    IF EXISTS (SELECT 1 FROM information_schema.columns WHERE table_schema = current_schema()
               AND table_name = 'content_media_items' AND column_name = 'content_version_id') THEN
        UPDATE content_media_items SET content_id = content_version_id WHERE content_version_id <> '';
        ALTER TABLE content_media_items DROP CONSTRAINT content_media_items_pkey, DROP COLUMN content_version_id;
        ALTER TABLE content_media_items ADD CONSTRAINT content_media_items_pkey PRIMARY KEY (tenant_id, content_kind, content_id);
    END IF;
END
$ckdo$;

DROP INDEX content_access_history_version_time;
CREATE INDEX content_access_history_version_time ON content_access_history USING btree (tenant_id, version_id, occurred_at, id);
