-- An imported interaction, poll, entity or channel's missing time is unknown
-- (NULL), never the import's instant. Native writes still default to now().
-- Reads order an unknown time as earlier than every known one.
ALTER TABLE content_comments ALTER COLUMN created_at DROP NOT NULL, ALTER COLUMN updated_at DROP NOT NULL;
ALTER TABLE content_reactions ALTER COLUMN created_at DROP NOT NULL, ALTER COLUMN updated_at DROP NOT NULL;
ALTER TABLE content_favorites ALTER COLUMN created_at DROP NOT NULL, ALTER COLUMN updated_at DROP NOT NULL;
-- A poll of unknown live_at is live since an unknown time.
ALTER TABLE content_poll_questions ALTER COLUMN live_at DROP NOT NULL, ALTER COLUMN created_at DROP NOT NULL, ALTER COLUMN updated_at DROP NOT NULL;
ALTER TABLE content_poll_votes ALTER COLUMN created_at DROP NOT NULL;
ALTER TABLE content_entities ALTER COLUMN created_at DROP NOT NULL, ALTER COLUMN updated_at DROP NOT NULL;

DROP INDEX content_favorites_user_created_idx;
CREATE INDEX content_favorites_user_created_idx ON content_favorites USING btree (app_id, user_id, created_at DESC NULLS LAST) WHERE (value = 1);
DROP INDEX content_comments_admin_idx;
CREATE INDEX content_comments_admin_idx ON content_comments USING btree (tenant_id, created_at DESC NULLS LAST, id DESC);
DROP INDEX content_comments_author_idx;
CREATE INDEX content_comments_author_idx ON content_comments USING btree (tenant_id, user_id, created_at DESC NULLS LAST, id DESC) WHERE (user_id IS NOT NULL);
DROP INDEX content_comments_held_idx;
CREATE INDEX content_comments_held_idx ON content_comments USING btree (tenant_id, created_at NULLS FIRST, id) WHERE (moderation = 'held'::text);
DROP INDEX content_comments_latest_idx;
CREATE INDEX content_comments_latest_idx ON content_comments USING btree (tenant_id, created_at DESC NULLS LAST) WHERE (deleted_at IS NULL);
DROP INDEX content_comments_reply_idx;
CREATE INDEX content_comments_reply_idx ON content_comments USING btree (tenant_id, reply_to_id, created_at NULLS FIRST) WHERE (reply_to_id IS NOT NULL);
DROP INDEX content_comments_toplevel_idx;
CREATE INDEX content_comments_toplevel_idx ON content_comments USING btree (tenant_id, content_kind, content_id, content_version_id, language, created_at DESC NULLS LAST) WHERE (reply_to_id IS NULL);
DROP INDEX content_poll_questions_live_idx;
CREATE INDEX content_poll_questions_live_idx ON content_poll_questions USING btree (tenant_id, language, live_at DESC NULLS LAST) WHERE ((deleted_at IS NULL) AND is_active);

-- An entity's deletion time is its delete's own (UpdateEntities stamps it);
-- an imported deletion of unknown time stays unknown.
CREATE OR REPLACE FUNCTION contentkit_entity_deleted() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF NEW.state <> 'deleted' THEN
        NEW.deleted_at := NULL;
        NEW.media_purged_at := NULL;
    END IF;
    RETURN NEW;
END;
$$;
