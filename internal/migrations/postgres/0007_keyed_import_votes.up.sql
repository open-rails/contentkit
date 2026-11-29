-- An imported vote may carry its source's id for it (import_key), so a source
-- that counted every vote keeps its tally: a keyed vote is one per poll and
-- key, names no account, and may share its address. The address is kept so a
-- live vote from it has already voted. An unkeyed vote stays one per account,
-- or address, per poll: the address index takes a NULL key as equal, and also
-- finds an address's keyed votes.
ALTER TABLE content_poll_votes ADD COLUMN import_key text;
ALTER TABLE content_poll_votes ADD CONSTRAINT content_poll_votes_import_key_check CHECK ((import_key <> ''::text));
ALTER TABLE content_poll_votes DROP CONSTRAINT content_poll_votes_actor_ck;
ALTER TABLE content_poll_votes ADD CONSTRAINT content_poll_votes_actor_ck CHECK ((((import_key IS NOT NULL) AND (user_id IS NULL) AND (anonymous_actor_id IS NULL)) OR ((import_key IS NULL) AND (anonymous_actor_id IS NOT NULL) AND (user_id IS NULL) AND (ip IS NULL)) OR ((import_key IS NULL) AND (anonymous_actor_id IS NULL) AND ((user_id IS NOT NULL) OR (ip IS NOT NULL)))));
DROP INDEX content_poll_votes_ip_uq;
CREATE UNIQUE INDEX content_poll_votes_ip_uq ON content_poll_votes USING btree (tenant_id, question_id, ip, import_key) NULLS NOT DISTINCT WHERE ((user_id IS NULL) AND (ip IS NOT NULL));
CREATE UNIQUE INDEX content_poll_votes_import_key_uq ON content_poll_votes USING btree (tenant_id, question_id, import_key) WHERE (import_key IS NOT NULL);
