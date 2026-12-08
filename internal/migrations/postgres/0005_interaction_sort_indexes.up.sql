-- Align content_interaction_counts and content_facets indexes with unselective
-- top_rated and most_favorited discovery pagination (content_version_id IS NULL,
-- tie-broken by content_id DESC, both per-kind and cross-kind).

CREATE INDEX IF NOT EXISTS content_interaction_counts_top_rated_kind_idx
    ON content_interaction_counts USING btree (
        tenant_id,
        content_kind,
        ((CASE WHEN (likes+dislikes)=0 THEN 0::float8 ELSE ((likes+1.9208)/(likes+dislikes) - 1.96*sqrt((likes::float8*dislikes)/(likes+dislikes)+0.9604)/(likes+dislikes))/(1+3.8416/(likes+dislikes)) END)) DESC,
        content_id DESC
    )
    WHERE (content_version_id IS NULL AND (likes + dislikes) > 0);

CREATE INDEX IF NOT EXISTS content_interaction_counts_top_rated_tenant_idx
    ON content_interaction_counts USING btree (
        tenant_id,
        ((CASE WHEN (likes+dislikes)=0 THEN 0::float8 ELSE ((likes+1.9208)/(likes+dislikes) - 1.96*sqrt((likes::float8*dislikes)/(likes+dislikes)+0.9604)/(likes+dislikes))/(1+3.8416/(likes+dislikes)) END)) DESC,
        content_id DESC
    )
    WHERE (content_version_id IS NULL AND (likes + dislikes) > 0);

CREATE INDEX IF NOT EXISTS content_interaction_counts_favorites_kind_idx
    ON content_interaction_counts USING btree (
        tenant_id,
        content_kind,
        ((favorites)::bigint) DESC,
        content_id DESC
    )
    WHERE (content_version_id IS NULL AND favorites > 0);

CREATE INDEX IF NOT EXISTS content_interaction_counts_favorites_tenant_idx
    ON content_interaction_counts USING btree (
        tenant_id,
        ((favorites)::bigint) DESC,
        content_id DESC
    )
    WHERE (content_version_id IS NULL AND favorites > 0);

CREATE INDEX IF NOT EXISTS content_facets_kind_content_id_idx
    ON content_facets USING btree (tenant_id, kind, content_id DESC);
