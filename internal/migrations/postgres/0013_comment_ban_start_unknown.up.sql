-- An imported comment ban keeps its start as its source recorded it, or none:
-- banned_at is NULL when unknown, and such bans list after dated ones.
ALTER TABLE content_comment_bans ALTER COLUMN banned_at DROP NOT NULL;
DROP INDEX content_comment_bans_scope_idx;
CREATE INDEX content_comment_bans_scope_idx ON content_comment_bans USING btree (tenant_id, scope, banned_at DESC NULLS LAST, user_id);
