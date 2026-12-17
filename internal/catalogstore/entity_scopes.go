package catalogstore

import (
	"cmp"
	"context"
	"maps"
	"slices"

	catalog "github.com/open-rails/contentkit/catalog"
)

type entityScope struct{ content, version string }

// scopedMember is one active membership of a scope: an entity in a role, with
// its optional sequence position when the entity is ordered.
type scopedMember struct {
	entity   string
	role     string
	position *int
}

// entityScopes reads actual ownership once for the visible batch. Facet entity
// IDs deliberately combine parent and version associations for access/search;
// that union must not erase credit ownership in public content details.
func (s *Store) entityScopes(ctx context.Context, ids []string) (map[entityScope][]scopedMember, error) {
	rows, err := s.reader(ctx).Query(ctx, `SELECT content_id, COALESCE(version_id, ''), entity_id, role, position
FROM `+s.t.memberships+` WHERE tenant_id=$1 AND content_id=ANY($2) AND state='active'`, s.tenant, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[entityScope][]scopedMember{}
	for rows.Next() {
		var scope entityScope
		var m scopedMember
		if err := rows.Scan(&scope.content, &scope.version, &m.entity, &m.role, &m.position); err != nil {
			return nil, err
		}
		out[scope] = append(out[scope], m)
	}
	return out, rows.Err()
}

// scopedEntities is one summary per membership, each with its role and optional position.
func scopedEntities(members []scopedMember, names map[string]catalog.EntitySummary) []catalog.EntitySummary {
	out := make([]catalog.EntitySummary, 0, len(members))
	for _, m := range members {
		if n, ok := names[m.entity]; ok {
			n.Role = m.role
			if m.position != nil {
				p := *m.position
				n.Position = &p
			}
			if len(n.Names) > 0 {
				n.Names = maps.Clone(n.Names)
			}
			out = append(out, n)
		}
	}
	slices.SortFunc(out, func(a, b catalog.EntitySummary) int {
		return cmp.Or(compare(a.Kind, b.Kind), compare(a.Slug, b.Slug), compare(a.Role, b.Role))
	})
	return out
}
