-- An imported record's missing time is unknown (NULL), never the import's
-- instant. Whether a record has been published is its own fact, apart from
-- when: published_at is NULL both before the first publication and when an
-- import does not know it.
ALTER TABLE content_items ADD COLUMN published boolean DEFAULT false NOT NULL;
UPDATE content_items SET published = true WHERE published_at IS NOT NULL;
ALTER TABLE content_items ADD CONSTRAINT content_items_published_check CHECK (published OR published_at IS NULL);
ALTER TABLE content_items ALTER COLUMN created_at DROP NOT NULL, ALTER COLUMN updated_at DROP NOT NULL;

ALTER TABLE content_versions ADD COLUMN published boolean DEFAULT false NOT NULL;
UPDATE content_versions SET published = true WHERE published_at IS NOT NULL;
ALTER TABLE content_versions ADD CONSTRAINT content_versions_published_check CHECK (published OR published_at IS NULL);
ALTER TABLE content_versions ALTER COLUMN created_at DROP NOT NULL, ALTER COLUMN updated_at DROP NOT NULL;

-- A released version opens to its audience from live_from, the latest of its
-- known times; NULL is open since an unknown time.
ALTER TABLE content_facets ADD COLUMN released boolean DEFAULT false NOT NULL;
UPDATE content_facets SET released = true WHERE live_from IS NOT NULL;

-- Management lists newest first, unknown creation last.
DROP INDEX content_items_management_order_idx;
CREATE INDEX content_items_management_order_idx ON content_items USING btree (tenant_id, kind, created_at DESC NULLS LAST, id DESC);

-- Access history records whether each version was released; a released
-- version's live_from may be unknown.
UPDATE content_access_history SET snapshot = snapshot || jsonb_build_object('released', snapshot->>'live_from' IS NOT NULL);

-- A receipt belongs to its version's first release, whose time may be
-- unknown.
ALTER TABLE content_release_receipts DROP CONSTRAINT content_release_receipts_pkey;
ALTER TABLE content_release_receipts ALTER COLUMN live_from DROP NOT NULL;
ALTER TABLE content_release_receipts ADD CONSTRAINT content_release_receipts_key UNIQUE NULLS NOT DISTINCT (tenant_id, version_id, release_key, live_from);

-- Oldest-first lists put an unknown publication time last, as newest-first
-- lists (content_facets_published_order_idx) do.
CREATE INDEX content_facets_oldest_order_idx ON content_facets USING btree (tenant_id, kind, COALESCE(published_at, '9999-12-31 23:59:59.999999+00'::timestamp with time zone), content_id);
