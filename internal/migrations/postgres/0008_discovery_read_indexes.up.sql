-- Discovery, domain policy, comment thread, and interaction-count read indexes.

-- domainpolicy.Resolve queries (tenant_id, kind, scope_id, slug) across both
-- active and inactive/deleted rows so missing internal exclusions fail closed.
-- content_entities_slug_idx is partial (WHERE state = 'active'), which forced
-- a full content_entities sequential scan on every catalog/discovery request.
CREATE INDEX IF NOT EXISTS content_entities_kind_scope_slug_idx
    ON content_entities USING btree (tenant_id, kind, scope_id, slug)
    INCLUDE (id, internal, state);

-- Cross-kind / unfiltered newest and oldest discovery listings over live facets.
-- Existing content_facets_published_order_idx and content_facets_oldest_order_idx
-- lead with (tenant_id, kind, ...), forcing a full content_facets scan + sort
-- whenever kind is not narrowed to a single value.
CREATE INDEX IF NOT EXISTS content_facets_published_order_live_idx
    ON content_facets USING btree (tenant_id, COALESCE(published_at, '1970-01-01 00:00:00+00'::timestamp with time zone) DESC, content_id DESC)
    WHERE ((NOT deleted) AND released);

CREATE INDEX IF NOT EXISTS content_facets_oldest_order_live_idx
    ON content_facets USING btree (tenant_id, COALESCE(published_at, '9999-12-31 23:59:59.999999+00'::timestamp with time zone), content_id)
    WHERE ((NOT deleted) AND released);

-- Top-level comment listings without a language filter.
-- content_comments_toplevel_idx places language before created_at DESC, causing
-- unfiltered thread reads on popular items to scan content_comments_admin_idx
-- across the entire tenant.
CREATE INDEX IF NOT EXISTS content_comments_toplevel_all_lang_idx
    ON content_comments USING btree (tenant_id, content_kind, content_id, created_at DESC NULLS LAST, id DESC)
    WHERE ((reply_to_id IS NULL) AND (content_version_id IS NULL));

CREATE INDEX IF NOT EXISTS content_comments_toplevel_version_all_lang_idx
    ON content_comments USING btree (tenant_id, content_kind, content_id, content_version_id, created_at DESC NULLS LAST, id DESC)
    WHERE ((reply_to_id IS NULL) AND (content_version_id IS NOT NULL));

-- Content-level favorites and Wilson rating indexes with content_id tie-breaker
-- so sort=most_favorited and sort=top_rated can drive top-N pages from
-- content_interaction_counts instead of scanning every comment/content count row.
CREATE INDEX IF NOT EXISTS content_interaction_counts_content_favorites_idx
    ON content_interaction_counts USING btree (tenant_id, content_kind, favorites DESC, content_id DESC)
    WHERE ((content_version_id IS NULL) AND (favorites > 0));

CREATE INDEX IF NOT EXISTS content_interaction_counts_content_best_idx
    ON content_interaction_counts USING btree (tenant_id, content_kind, (
CASE
    WHEN ((likes + dislikes) = 0) THEN (0)::double precision
    ELSE ((((((likes)::numeric + 1.9208) / ((likes + dislikes))::numeric))::double precision - (((1.96)::double precision * sqrt(((((likes)::double precision * (dislikes)::double precision) / ((likes + dislikes))::double precision) + (0.9604)::double precision))) / ((likes + dislikes))::double precision)) / (((1)::numeric + (3.8416 / ((likes + dislikes))::numeric)))::double precision)
END) DESC, content_id DESC)
    WHERE ((content_version_id IS NULL) AND ((likes + dislikes) > 0));
