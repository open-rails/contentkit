-- Hot-path reaction lookup, deleted purge partial indexes, missing foreign-key
-- child indexes, and HOT-update fix on content_comments.

-- Discovery card hydration lateral lookup by (tenant_id, user_id, content_kind, content_id).
CREATE INDEX IF NOT EXISTS content_reactions_user_content_idx
    ON content_reactions USING btree (tenant_id, user_id, content_kind, content_id)
    WHERE (user_id IS NOT NULL);

-- Deleted content item and version retention purge scans (matching content_entities_purge_idx).
CREATE INDEX IF NOT EXISTS content_items_purge_idx
    ON content_items USING btree (tenant_id, COALESCE(deleted_at, deletion_recorded_at), id)
    WHERE (state = 'deleted'::text);

CREATE INDEX IF NOT EXISTS content_versions_purge_idx
    ON content_versions USING btree (tenant_id, COALESCE(deleted_at, deletion_recorded_at), id)
    WHERE (state = 'deleted'::text);

-- Supporting child indexes for ON DELETE CASCADE / parent FK checks.
CREATE INDEX IF NOT EXISTS content_memberships_version_idx
    ON content_memberships USING btree (tenant_id, version_id)
    WHERE (version_id IS NOT NULL);

CREATE INDEX IF NOT EXISTS content_channel_entities_entity_idx
    ON content_channel_entities USING btree (tenant_id, entity_id);

CREATE INDEX IF NOT EXISTS content_channel_reposts_content_idx
    ON content_channel_reposts USING btree (tenant_id, content_id);

CREATE INDEX IF NOT EXISTS content_release_receipts_content_idx
    ON content_release_receipts USING btree (tenant_id, content_id);

CREATE INDEX IF NOT EXISTS content_code_aliases_code_idx
    ON content_code_aliases USING btree (tenant_id, code);

-- Replace partial notification index (WHERE NOT withdrawn) with an unconditional
-- index so FK cascades on content_comments do not sequentially scan withdrawn rows.
DROP INDEX IF EXISTS content_comment_notifications_comment_idx;
CREATE INDEX content_comment_notifications_comment_idx
    ON content_comment_notifications USING btree (tenant_id, comment_id);

-- Unconditional index covering all rows (including anonymized votes) for
-- content_poll_votes(tenant_id, question_id) FK cascades.
CREATE INDEX IF NOT EXISTS content_poll_votes_question_idx
    ON content_poll_votes USING btree (tenant_id, question_id);

-- Drop INCLUDE (likes, dislikes) from content_comments_author_published_idx so
-- frequent comment like/dislike counter updates can use PostgreSQL HOT updates.
DROP INDEX IF EXISTS content_comments_author_published_idx;
CREATE INDEX content_comments_author_published_idx
    ON content_comments USING btree (tenant_id, user_id)
    WHERE ((deleted_at IS NULL) AND (moderation = 'approved'::text) AND (user_id IS NOT NULL));
