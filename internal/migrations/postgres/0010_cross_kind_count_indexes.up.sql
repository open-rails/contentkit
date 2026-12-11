-- Cross-kind content-level favorites and Wilson rating indexes so unfiltered
-- sort=most_favorited and sort=top_rated (omitting kind=) drive top-N pages
-- from content_interaction_counts instead of seq-scanning every comment and
-- content count row plus content_facets. Excluding content_kind = 'comment'
-- keeps comment reaction rows (~85% of the table) out of the partial indexes,
-- and INCLUDE (content_kind) lets the EXISTS probe read kind from the index.
CREATE INDEX IF NOT EXISTS content_interaction_counts_all_favorites_idx
    ON content_interaction_counts USING btree (tenant_id, favorites DESC, content_id DESC)
    INCLUDE (content_kind)
    WHERE ((content_version_id IS NULL) AND (content_kind <> 'comment'::text) AND (favorites > 0));

CREATE INDEX IF NOT EXISTS content_interaction_counts_all_best_idx
    ON content_interaction_counts USING btree (tenant_id, (
CASE
    WHEN ((likes + dislikes) = 0) THEN (0)::double precision
    ELSE ((((((likes)::numeric + 1.9208) / ((likes + dislikes))::numeric))::double precision - (((1.96)::double precision * sqrt(((((likes)::double precision * (dislikes)::double precision) / ((likes + dislikes))::double precision) + (0.9604)::double precision))) / ((likes + dislikes))::double precision)) / (((1)::numeric + (3.8416 / ((likes + dislikes))::numeric)))::double precision)
END) DESC, content_id DESC)
    INCLUDE (content_kind)
    WHERE ((content_version_id IS NULL) AND (content_kind <> 'comment'::text) AND ((likes + dislikes) > 0));
