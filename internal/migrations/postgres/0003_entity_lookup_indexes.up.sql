-- Support cross-kind slug and language-agnostic normalized-name lookups in discovery search.
CREATE INDEX IF NOT EXISTS content_entities_tenant_slug_idx
    ON content_entities USING btree (tenant_id, slug, id)
    WHERE (state = 'active'::text AND NOT internal);

CREATE INDEX IF NOT EXISTS content_entity_names_normalized_idx
    ON content_entity_names USING btree (tenant_id, normalized, entity_id);
