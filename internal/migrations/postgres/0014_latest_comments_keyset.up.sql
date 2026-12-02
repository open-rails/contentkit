-- The latest comments feed pages by keyset over the comments it may show:
-- dated ones newest first, then those of unknown time, in every language or
-- one. Each page reads from its cursor through one of these indexes.
DROP INDEX content_comments_latest_idx;
CREATE INDEX content_comments_latest_idx ON content_comments USING btree (tenant_id, created_at DESC NULLS LAST, id DESC)
 WHERE deleted_at IS NULL AND moderation = 'approved' AND NOT author_hidden;
CREATE INDEX content_comments_latest_language_idx ON content_comments USING btree (tenant_id, language, created_at DESC NULLS LAST, id DESC)
 WHERE deleted_at IS NULL AND moderation = 'approved' AND NOT author_hidden;
