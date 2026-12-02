-- Merges now move location rule targets to the survivor. Move those an
-- earlier merge left on a merged entity, which no content carries any more.
WITH moved AS (
    DELETE FROM content_location_rule_entities t USING content_entities e
    WHERE e.tenant_id = t.tenant_id AND e.id = t.entity_id AND e.state = 'merged' AND e.merged_into IS NOT NULL
    RETURNING t.tenant_id, t.rule_id, e.merged_into
)
INSERT INTO content_location_rule_entities (tenant_id, rule_id, entity_id)
SELECT tenant_id, rule_id, merged_into FROM moved ON CONFLICT DO NOTHING;
