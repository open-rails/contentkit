-- Drop retired poll and reaction-feedback tables, remove verified dead or
-- redundant indexes, align recount and favorite indexes with live query
-- predicates, and add a partial index for hidden reading_state lookups.

DROP TABLE IF EXISTS content_poll_votes, content_poll_options, content_poll_questions, content_reaction_feedback;

DROP INDEX IF EXISTS eventlog_events_source_scope_event_type_position_idx;
DROP INDEX IF EXISTS content_entity_contents_public_cover_idx;
DROP INDEX IF EXISTS content_facets_next_release_idx;
DROP INDEX IF EXISTS content_facets_list_idx;
DROP INDEX IF EXISTS content_interaction_counts_best_idx;
DROP INDEX IF EXISTS content_interaction_counts_favorites_idx;
DROP INDEX IF EXISTS content_interaction_counts_comments_idx;
DROP INDEX IF EXISTS content_interaction_counts_likes_idx;
DROP INDEX IF EXISTS content_reactions_user_idx;

DROP INDEX IF EXISTS content_import_recounts_marked_idx;
CREATE INDEX IF NOT EXISTS content_import_recounts_marked_idx
    ON content_import_recounts USING btree (tenant_id, marked_at, target, content_kind, content_id, COALESCE(content_version_id, ''));

DROP INDEX IF EXISTS content_favorites_user_created_idx;
CREATE INDEX IF NOT EXISTS content_favorites_user_created_idx
    ON content_favorites USING btree (app_id, user_id, created_at DESC NULLS LAST)
    WHERE ((value = 1) AND (user_id IS NOT NULL));

CREATE INDEX IF NOT EXISTS reading_state_hidden_idx
    ON reading_state USING btree (app_id, subject, content_id)
    WHERE hidden;
