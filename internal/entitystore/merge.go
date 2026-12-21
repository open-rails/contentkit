package entitystore

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5/pgconn"
	entities "github.com/open-rails/contentkit/entities"
	"github.com/open-rails/contentkit/internal/codes"
)

type mergeSlugConflict struct{}

func (mergeSlugConflict) Error() string { return "merging would make two entities share a slug" }

func (mergeSlugConflict) Unwrap() error { return ErrConflict }

// Merge folds each From into its Into in one transaction: memberships move
// (duplicates collapse, an accepted membership wins over a proposed one),
// names move, and children, scoped entities and location rules re-point.
// From becomes merged and its code redirects to Into's. Entities of a
// user-owned or entitlement-backed kind are never merged (ErrConflict).
func (s *Store) Merge(ctx context.Context, merges []entities.Merge) ([]entities.MergeReport, error) {
	reports := make([]entities.MergeReport, len(merges))
	if len(merges) == 0 {
		return reports, nil
	}
	var all []entities.EntityID
	for _, m := range merges {
		if m.From == m.Into {
			return nil, fmt.Errorf("%w: cannot merge a group into itself", entities.ErrInvalid)
		}
		all = append(all, m.From, m.Into)
	}
	list, err := uniqueIDs(all)
	if err != nil {
		return nil, err
	}
	err = s.run(ctx, func(q Querier) error {
		if err := s.lockHierarchy(ctx, q); err != nil {
			return err
		}
		locked, err := s.lock(ctx, q, list)
		if err != nil {
			return err
		}
		byID := map[entities.EntityID]entities.Entity{}
		for _, g := range locked {
			byID[g.ID] = g
		}
		var touched []string
		var changes []entities.Change
		for i, m := range merges {
			src, dst := byID[m.From], byID[m.Into]
			if err := s.mergeable(ctx, q, src, dst); err != nil {
				return err
			}
			var moved []entities.Change
			if reports[i], moved, err = s.merge(ctx, q, src, dst); err != nil {
				return err
			}
			changes = append(changes, moved...)
			src.State, src.MergedInto = entities.StateMerged, dst.ID
			byID[src.ID] = src
			touched = append(touched, string(src.ID), string(dst.ID))
		}
		if err := s.checkLinks(ctx, q, list, list, list); err != nil {
			return err
		}
		if err := s.refreshEntityFacets(ctx, q, touched); err != nil {
			return err
		}
		if err := s.syncCodes(ctx, q, list); err != nil {
			return err
		}
		return s.record(ctx, q, changes)
	})
	if err != nil {
		return nil, err
	}
	return reports, nil
}

func (s *Store) mergeable(ctx context.Context, q Querier, src, dst entities.Entity) error {
	if src.State != entities.StateActive || dst.State != entities.StateActive {
		return fmt.Errorf("%w: both groups must be active", ErrConflict)
	}
	after := src
	after.State = entities.StateMerged
	if err := s.checkPolicyBinding(src, after); err != nil {
		return err
	}
	if src.Kind != dst.Kind {
		return fmt.Errorf("%w: cannot merge a %s into a %s", ErrConflict, src.Kind, dst.Kind)
	}
	if src.Internal != dst.Internal {
		return fmt.Errorf("%w: internal and public groups cannot be merged; change their classification explicitly first", ErrConflict)
	}
	if s.cfg.EntityKinds[src.Kind].Owner == "user" {
		return fmt.Errorf("%w: %s groups are owned by users and never merged", ErrConflict, src.Kind)
	}
	if s.cfg.EntityKinds[src.Kind].Entitled {
		return fmt.Errorf("%w: entitlement-backed entities cannot be merged; their identity must remain stable", ErrConflict)
	}
	return nil
}

// merge returns the merge's events: From and earlier merges into it merged
// into Into, and Into and the entities re-pointed to it updated.
func (s *Store) merge(ctx context.Context, q Querier, src, dst entities.Entity) (entities.MergeReport, []entities.Change, error) {
	r := entities.MergeReport{From: src.ID, Into: dst.ID}
	changes := []entities.Change{{Type: entities.EventMerged, Kind: src.Kind, ID: src.ID, MergedInto: dst.ID}}
	from, into := string(src.ID), string(dst.ID)
	m := s.table("content_memberships")
	if _, err := q.Exec(ctx, fmt.Sprintf(`UPDATE %[1]s d SET state = 'active' FROM %[1]s o
 WHERE o.tenant_id = $1 AND o.entity_id = $2 AND o.state = 'active' AND d.tenant_id = $1 AND d.entity_id = $3 AND d.state = 'proposed'
   AND d.content_id = o.content_id AND d.version_id IS NOT DISTINCT FROM o.version_id AND d.role = o.role`, m), s.tenant, from, into); err != nil {
		return r, nil, err
	}
	insert := fmt.Sprintf(`INSERT INTO %[1]s (tenant_id, entity_id, content_id, version_id, role, position, state)
 SELECT tenant_id, $3, content_id, version_id, role, position, state FROM %[1]s WHERE tenant_id = $1 AND entity_id = $2
 ON CONFLICT (tenant_id, entity_id, content_id, version_id, role) DO NOTHING`, m)
	if s.cfg.EntityKinds[dst.Kind].Ordered {
		if _, err := q.Exec(ctx, lockPositions, s.tenant, []string{into}); err != nil {
			return r, nil, err
		}
		// All roles for a member share one position. Reuse a survivor's
		// position for additional roles and append new members in source order.
		insert = fmt.Sprintf(`WITH destination AS (
 SELECT content_id, coalesce(version_id, '') AS version_key, min(position) AS position, max(position) AS last_position
 FROM %[1]s WHERE tenant_id = $1 AND entity_id = $3 GROUP BY 1, 2
), source AS (
 SELECT o.content_id, coalesce(o.version_id, '') AS version_key, min(o.position) AS position
 FROM %[1]s o WHERE o.tenant_id = $1 AND o.entity_id = $2
 AND NOT EXISTS (SELECT 1 FROM %[1]s d WHERE d.tenant_id = $1 AND d.entity_id = $3
   AND d.content_id = o.content_id AND d.version_id IS NOT DISTINCT FROM o.version_id AND d.role = o.role)
 GROUP BY 1, 2
), positions AS (
 SELECT content_id, version_key, coalesce(d.position, (SELECT coalesce(max(last_position), 0) FROM destination) +
   count(*) FILTER (WHERE d.position IS NULL) OVER (ORDER BY o.position NULLS LAST, content_id, version_key)) AS position
 FROM source o LEFT JOIN destination d USING (content_id, version_key)
)
 INSERT INTO %[1]s (tenant_id, entity_id, content_id, version_id, role, position, state)
 SELECT o.tenant_id, $3, o.content_id, o.version_id, o.role, p.position, o.state
 FROM %[1]s o JOIN positions p ON p.content_id = o.content_id AND p.version_key = coalesce(o.version_id, '')
 WHERE o.tenant_id = $1 AND o.entity_id = $2
 ON CONFLICT (tenant_id, entity_id, content_id, version_id, role) DO NOTHING`, m)
	}
	if _, err := q.Exec(ctx, insert, s.tenant, from, into); err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "22003" {
			return r, nil, fmt.Errorf("%w: merged membership positions exceed the supported range", entities.ErrInvalid)
		}
		return r, nil, err
	}
	tag, err := q.Exec(ctx, fmt.Sprintf(`DELETE FROM %s WHERE tenant_id = $1 AND entity_id = $2`, m), s.tenant, from)
	if err != nil {
		return r, nil, err
	}
	r.MembershipsMoved = tag.RowsAffected()
	// Channel metadata follows the same canonical survivor as content tags.
	// The hierarchy lock serializes this move with SetChannelMetadata.
	channelMetadata := s.table("content_channel_entities")
	if _, err := q.Exec(ctx, `INSERT INTO `+channelMetadata+` (tenant_id,channel_id,entity_id) SELECT tenant_id,channel_id,$3 FROM `+channelMetadata+` WHERE tenant_id=$1 AND entity_id=$2 ON CONFLICT DO NOTHING`, s.tenant, from, into); err != nil {
		return r, nil, err
	}
	if _, err := q.Exec(ctx, `DELETE FROM `+channelMetadata+` WHERE tenant_id=$1 AND entity_id=$2`, s.tenant, from); err != nil {
		return r, nil, err
	}
	// Location rules covering From cover Into, which now carries From's content.
	if s.merged != nil {
		if err := s.merged(ctx, q, from, into); err != nil {
			return r, nil, err
		}
	}
	names := s.table("content_entity_names")
	if _, err := q.Exec(ctx, fmt.Sprintf(`UPDATE %[1]s dst SET kind = 'name', name = src.name
 FROM %[1]s src WHERE src.tenant_id = $1 AND src.entity_id = $2 AND src.kind = 'name'
  AND dst.tenant_id = $1 AND dst.entity_id = $3 AND dst.language = src.language AND dst.normalized = src.normalized AND dst.kind = 'alias'
  AND NOT EXISTS (SELECT 1 FROM %[1]s n WHERE n.tenant_id = $1 AND n.entity_id = $3 AND n.language = src.language AND n.kind = 'name')`, names), s.tenant, from, into); err != nil {
		return r, nil, err
	}
	if tag, err = q.Exec(ctx, fmt.Sprintf(`INSERT INTO %[1]s (tenant_id, entity_id, language, kind, name)
 SELECT src.tenant_id, $3, src.language,
  CASE WHEN src.kind = 'name' AND NOT EXISTS (SELECT 1 FROM %[1]s dst WHERE dst.tenant_id = $1 AND dst.entity_id = $3 AND dst.language = src.language AND dst.kind = 'name')
   THEN 'name' ELSE 'alias' END, src.name
 FROM %[1]s src WHERE src.tenant_id = $1 AND src.entity_id = $2
 ON CONFLICT (tenant_id, entity_id, language, normalized) DO NOTHING`, names), s.tenant, from, into); err != nil {
		return r, nil, err
	}
	r.NamesMoved = tag.RowsAffected()
	if _, err := q.Exec(ctx, fmt.Sprintf(`DELETE FROM %s WHERE tenant_id = $1 AND entity_id = $2`, names), s.tenant, from); err != nil {
		return r, nil, err
	}
	text := s.table("content_entity_text")
	if _, err := q.Exec(ctx, fmt.Sprintf(`INSERT INTO %[1]s (tenant_id, entity_id, language, description, sort_key)
 SELECT tenant_id, $3, language, description, sort_key FROM %[1]s WHERE tenant_id = $1 AND entity_id = $2
 ON CONFLICT (tenant_id, entity_id, language) DO NOTHING`, text), s.tenant, from, into); err != nil {
		return r, nil, err
	}
	if _, err := q.Exec(ctx, fmt.Sprintf(`DELETE FROM %s WHERE tenant_id = $1 AND entity_id = $2`, text), s.tenant, from); err != nil {
		return r, nil, err
	}
	g := s.table("content_entities")
	// Into may sit under From; it takes From's place.
	if _, err := q.Exec(ctx, fmt.Sprintf(`UPDATE %s SET parent_id = (SELECT parent_id FROM %[1]s WHERE tenant_id = $1 AND id = $2)
 WHERE tenant_id = $1 AND id = $3 AND parent_id = $2`, g), s.tenant, from, into); err != nil {
		return r, nil, err
	}
	repointed, err := s.returned(ctx, q, entities.EventUpdated, "", fmt.Sprintf(`UPDATE %s SET parent_id = CASE WHEN parent_id = $2 THEN $3 ELSE parent_id END,
 scope_id = CASE WHEN scope_id = $2 THEN $3 ELSE scope_id END, updated_at = now(), revision = revision + 1
 WHERE tenant_id = $1 AND (parent_id = $2 OR scope_id = $2) AND id <> $3 RETURNING id, kind`, g), from, into)
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" && pgErr.ConstraintName == "content_entities_slug_idx" {
			return r, nil, mergeSlugConflict{}
		}
		return r, nil, err
	}
	r.EntitiesMoved = int64(len(repointed))
	earlier, err := s.returned(ctx, q, entities.EventMerged, dst.ID, fmt.Sprintf(`UPDATE %s SET merged_into = $3, updated_at = now() WHERE tenant_id = $1 AND merged_into = $2 RETURNING id, kind`, g), from, into)
	if err != nil {
		return r, nil, err
	}
	changes = append(append(append(changes, earlier...), repointed...), entities.Change{Type: entities.EventUpdated, Kind: dst.Kind, ID: dst.ID})
	if _, err := q.Exec(ctx, fmt.Sprintf(`UPDATE %s SET state = 'merged', merged_into = $3, updated_at = now(), revision = revision + 1 WHERE tenant_id = $1 AND id = $2`, g), s.tenant, from, into); err != nil {
		return r, nil, err
	}
	if _, err := q.Exec(ctx, fmt.Sprintf(`UPDATE %s SET updated_at = now(), revision = revision + 1 WHERE tenant_id = $1 AND id = $2`, g), s.tenant, into); err != nil {
		return r, nil, err
	}
	if err := s.syncCodes(ctx, q, []string{from, into}); err != nil {
		return r, nil, err
	}
	return r, changes, codes.Merge(ctx, codes.Pgx(q), s.qs, s.tenant, codes.Key{Kind: src.Kind, ID: from}, codes.Key{Kind: dst.Kind, ID: into})
}

// returned runs an UPDATE returning id and kind with the tenant, from and into
// as $1-$3 and reports each row as a typ change.
func (s *Store) returned(ctx context.Context, q Querier, typ string, mergedInto entities.EntityID, sql, from, into string) ([]entities.Change, error) {
	rows, err := q.Query(ctx, sql, s.tenant, from, into)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []entities.Change
	for rows.Next() {
		c := entities.Change{Type: typ, MergedInto: mergedInto}
		if err := rows.Scan(&c.ID, &c.Kind); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}
