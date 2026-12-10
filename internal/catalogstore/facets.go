package catalogstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/jackc/pgx/v5"
	"github.com/open-rails/contentkit/access"
	catalog "github.com/open-rails/contentkit/catalog"
	entitlement "github.com/open-rails/contentkit/internal/entitlement"
	entitystore "github.com/open-rails/contentkit/internal/entitystore"
)

// RefreshFacets rewrites the content_facets rows of every version of the
// content items in q's transaction.
// released marks a version open to its audience from live_from: the latest
// known of its and its content's first publication and scheduled times, so a
// re-schedule hides it at once while the earlier release's withdrawal is still
// queued, and null when none is known (open since an unknown time). Both are
// kept through deletion so holders of a deleted item still read what was
// live; deleted marks either deletion. Availability comes only from a
// completed publication.
// Every
// write to a content item, its versions, memberships, access, listing,
// restrictions, traits or attributes calls it before committing; the entities
// module calls it after membership changes.
func (s *Store) RefreshFacets(ctx context.Context, q Querier, contentIDs []string) error {
	ids := slices.Compact(slices.Sorted(slices.Values(contentIDs)))
	if len(ids) == 0 {
		return nil
	}
	rows, err := q.Query(ctx, `SELECT v.id, c.access, CASE WHEN v.released THEN v.released_access ELSE v.access END FROM `+s.t.versions+` v JOIN `+s.t.items+` c ON c.tenant_id = v.tenant_id AND c.id = v.content_id
 WHERE v.tenant_id = $1 AND v.content_id = ANY($2) ORDER BY v.id`, s.tenant, ids)
	if err != nil {
		return err
	}
	// versionFacet is a version's access facet (access.Rule.Facet of its
	// effective rule) and effective entities.
	type versionFacet struct {
		VersionID string           `json:"version_id"`
		Level     access.Level     `json:"level"`
		Tiers     []string         `json:"tiers"`
		EntityID  *string          `json:"entity_id"`
		Releases  []access.Release `json:"releases"`
		Entities  []string         `json:"entities"`
	}
	var facets []versionFacet
	var versions []string
	for rows.Next() {
		var id string
		var content, override []byte
		if err := rows.Scan(&id, &content, &override); err != nil {
			rows.Close()
			return err
		}
		rule, err := effectiveRule(content, override)
		if err != nil {
			rows.Close()
			return fmt.Errorf("catalog: version %s: %w", id, err)
		}
		f := rule.Facet()
		facets = append(facets, versionFacet{VersionID: id, Level: f.Level, Tiers: f.Tiers, EntityID: f.ChannelID, Releases: f.Releases, Entities: []string{}})
		versions = append(versions, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	if s.entities != nil && len(versions) > 0 {
		entities, err := s.entities.EffectiveEntities(ctx, q, versions)
		if err != nil {
			return err
		}
		for i := range facets {
			if gs := entities[facets[i].VersionID]; len(gs) > 0 {
				facets[i].Entities = slices.Compact(slices.Sorted(slices.Values(gs)))
			}
		}
	}
	data, err := json.Marshal(facets)
	if err != nil {
		return err
	}
	if _, err := q.Exec(ctx, `INSERT INTO `+s.t.facets+` AS f (tenant_id, content_id, version_id, kind, released, live_from, deleted, languages,
 access_level, access_tiers, access_entity_id, access_releases, restrictions, entity_ids, traits, owner_entity_id, position, published_at, attributes,
 sort_key, original_sort_key, sort_keys, updated_at)
 SELECT c.tenant_id, c.id, v.id, c.kind, r.released,
  CASE WHEN r.released THEN greatest(c.published_at, v.published_at, c.publish_at, v.publish_at) END,
  c.state = 'deleted' OR v.state = 'deleted', v.languages,
  a.level, a.tiers, a.entity_id, coalesce(a.releases, '[]'::jsonb), c.restrictions, a.entities, v.traits, c.owner_entity_id, v.position, c.published_at,
  c.attributes || v.attributes, coalesce(sk_def.sk, ''), lower(coalesce(v.original_title, '')), coalesce(sk_ov.overrides, '{}'::jsonb), now()
 FROM jsonb_to_recordset($3::jsonb) AS a(version_id text, level text, tiers text[], entity_id text, releases jsonb, entities text[])
 JOIN `+s.t.versions+` v ON v.tenant_id = $1 AND v.id = a.version_id
 JOIN `+s.t.items+` c ON c.tenant_id = v.tenant_id AND c.id = v.content_id
 CROSS JOIN LATERAL (SELECT c.state IN ('published', 'deleted') AND v.state IN ('published', 'deleted') AND c.published AND v.published
  AND v.released AS released) r
 LEFT JOIN LATERAL (SELECT lower(coalesce(nullif(t.sort_key, ''), nullif(t.title, ''), '')) AS sk
  FROM `+s.t.versionText+` t WHERE t.tenant_id = v.tenant_id AND t.version_id = v.id
  ORDER BY array_position(v.languages, t.language), t.language LIMIT 1) sk_def ON true
 LEFT JOIN LATERAL (SELECT jsonb_object_agg(t.language, lower(coalesce(nullif(t.sort_key, ''), nullif(t.title, ''), ''))) AS overrides
  FROM `+s.t.versionText+` t WHERE t.tenant_id = v.tenant_id AND t.version_id = v.id
   AND lower(coalesce(nullif(t.sort_key, ''), nullif(t.title, ''), '')) <> coalesce(sk_def.sk, '')) sk_ov ON true
 WHERE c.id = ANY($2)
 ON CONFLICT (tenant_id, version_id) DO UPDATE SET content_id = EXCLUDED.content_id, kind = EXCLUDED.kind, released = EXCLUDED.released,
  live_from = EXCLUDED.live_from,
  deleted = EXCLUDED.deleted, languages = EXCLUDED.languages, access_level = EXCLUDED.access_level,
  access_tiers = EXCLUDED.access_tiers, access_entity_id = EXCLUDED.access_entity_id, access_releases = EXCLUDED.access_releases,
  restrictions = EXCLUDED.restrictions, entity_ids = EXCLUDED.entity_ids, traits = EXCLUDED.traits, owner_entity_id = EXCLUDED.owner_entity_id,
  position = EXCLUDED.position, published_at = EXCLUDED.published_at, attributes = EXCLUDED.attributes,
  sort_key = EXCLUDED.sort_key, original_sort_key = EXCLUDED.original_sort_key, sort_keys = EXCLUDED.sort_keys,
  updated_at = EXCLUDED.updated_at`,
		s.tenant, ids, string(data)); err != nil {
		return err
	}
	if err := s.recordAccessHistory(ctx, q, ids); err != nil {
		return err
	}
	if tx, ok := q.(pgx.Tx); ok {
		if _, err := s.recordReleases(ctx, tx, ids); err != nil {
			return err
		}
	}
	return nil
}

// effectiveRule decodes a version's effective rule: its override, else its
// content's.
func effectiveRule(content, override []byte) (access.Rule, error) {
	var c access.Rule
	if err := json.Unmarshal(content, &c); err != nil {
		return c, err
	}
	if override == nil {
		return c, nil
	}
	var o access.Rule
	if err := json.Unmarshal(override, &o); err != nil {
		return c, err
	}
	return entitlement.Effective(c, &o), nil
}

// ContentChanged is entities.Options.ContentChanged: after the entities module
// re-derived the items' entity_ids in q's transaction, it re-derives their
// decorative paths (a path entity may have changed) and records the change.
func (s *Store) ContentChanged(ctx context.Context, q entitystore.Querier, contentIDs []string) error {
	tx, ok := q.(pgx.Tx)
	if !ok {
		return errors.New("catalog: ContentChanged requires the mutation transaction")
	}
	ids := slices.Compact(slices.Sorted(slices.Values(contentIDs)))
	if len(ids) == 0 {
		return nil
	}
	if err := s.putCodes(ctx, q, ids); err != nil {
		return err
	}
	// Catalog revisions track association changes independently of the imported
	// source timestamp. Advancing in this transaction lets optimistic editors
	// and background publication observe them under the same content-row lock.
	rows, err := q.Query(ctx, `WITH changed AS (UPDATE `+s.t.items+` SET revision=revision+1
 WHERE tenant_id = $1 AND id = ANY($2) RETURNING id, kind) SELECT id,kind FROM changed ORDER BY id`, s.tenant, ids)
	if err != nil {
		return err
	}
	var events []catalog.Event
	for rows.Next() {
		var e catalog.Event
		if err := rows.Scan(&e.ContentID, &e.Kind); err != nil {
			rows.Close()
			return err
		}
		e.Type = catalog.EventContentUpdated
		events = append(events, e)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	return s.emit(ctx, tx, events...)
}
