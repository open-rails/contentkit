package entitystore

import (
	"context"
	"fmt"
	"maps"

	"github.com/jackc/pgx/v5"

	entities "github.com/open-rails/contentkit/entities"
	"github.com/open-rails/contentkit/internal/edition"
	"github.com/open-rails/contentkit/kinds"
)

// LiveListed reads completed-publication facets. released is set only after
// durable publication; a scheduled date alone never creates availability.
// Counts and automatic covers follow committed edits without projection jobs.
var LiveListed = "NOT f.deleted AND " + edition.Open("f", "now()")

// CoveredKinds are the content kinds whose locked view shows covers.
func CoveredKinds(cfg kinds.Config) []string {
	out := []string{}
	for name, k := range cfg.Kinds {
		if k.LockedView().Shows(kinds.ShowCover) {
			out = append(out, name)
		}
	}
	return out
}

// hasFutureLive reports whether this tenant currently holds any released,
// non-deleted facet row scheduled to open in the future (live_from > now()).
// An index-only probe on content_facets_live_from_idx returns false in O(1)
// when no rescheduled future edition is pending, allowing reads to use the
// transactionally maintained entity rollups directly.
func (s *Store) hasFutureLive(ctx context.Context, q Querier) (bool, error) {
	var exists bool
	err := q.QueryRow(ctx, fmt.Sprintf(`SELECT EXISTS (SELECT 1 FROM %s WHERE tenant_id = $1 AND NOT deleted AND released AND live_from > now())`,
		s.table("content_facets")), s.tenant).Scan(&exists)
	return exists, err
}

func (s *Store) counts(ctx context.Context, q Querier, ids []string, scope readScope, futureLive bool) (map[entities.EntityID][]entities.Count, error) {
	var rows pgx.Rows
	var err error
	if !futureLive && !scope.bounded() {
		rows, err = q.Query(ctx, fmt.Sprintf(`SELECT g.id, cc.content_kind, cc.language, cc.content_count
 FROM %s g JOIN %s cc ON cc.tenant_id = g.tenant_id AND cc.entity_id = g.id AND cc.content_kind <> '' AND cc.content_count > 0
 WHERE g.tenant_id = @tenant AND g.id = ANY(@ids::text[]) AND g.state = 'active'
 ORDER BY g.id, cc.content_kind, cc.language`,
			s.table("content_entities"), s.table("content_entity_counts")), pgx.NamedArgs{"tenant": s.tenant, "ids": ids})
	} else {
		boundary, args := scope.sql("f", "entity_domain")
		params := pgx.NamedArgs{"tenant": s.tenant, "ids": ids}
		maps.Copy(params, args)
		rows, err = q.Query(ctx, fmt.Sprintf(`SELECT g.id, f.kind, l.language, count(DISTINCT f.content_id)::int
 FROM %s g JOIN %s f ON f.tenant_id=g.tenant_id
  AND (f.entity_ids @> ARRAY[g.id] OR f.owner_entity_id=g.id)
 CROSS JOIN LATERAL unnest(array_append(f.languages, '')) l(language)
 WHERE g.tenant_id=@tenant AND g.id=ANY(@ids::text[]) AND g.state='active' AND %s AND %s
 GROUP BY g.id,f.kind,l.language ORDER BY g.id,f.kind,l.language`,
			s.table("content_entities"), s.table("content_facets"), LiveListed, boundary), params)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[entities.EntityID][]entities.Count{}
	for rows.Next() {
		var id string
		var c entities.Count
		if err := rows.Scan(&id, &c.ContentKind, &c.Language, &c.Count); err != nil {
			return nil, err
		}
		out[entities.EntityID(id)] = append(out[entities.EntityID(id)], c)
	}
	return out, rows.Err()
}
