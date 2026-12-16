package discoverystore

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/open-rails/contentkit/access"
	discovery "github.com/open-rails/contentkit/discovery"
)

// filteredReleases relaxes only optional preferences for a private selection.
// No omitted content IDs, metadata or covers leave this count path.
func (s *Service) filteredReleases(ctx context.Context, out *discovery.DailyReleases, filter Filter, visible *sel, visibleIDs []string, from, until, now time.Time) error {
	hidden, entries, err := s.hiddenFilterEntities(ctx, visible, filter.Kind)
	if err != nil || len(entries) == 0 {
		return err
	}
	indices := make(map[string]int, len(out.Days))
	for i := range out.Days {
		out.Days[i].FilteredEntities = slices.Clone(entries)
		indices[out.Days[i].Date] = i
	}
	counted := make([]string, len(entries))
	for i, entry := range entries {
		counted[i] = string(entry.Entity.ID)
	}
	q := visible.withViewer(visible.viewer.WithoutContentFilters())
	// A visible matching edition already represents this content, even when a
	// different edition would be hidden by one of the optional filters.
	q.and("NOT (f.content_id = ANY(@r_visible::text[]))", pgx.NamedArgs{"r_visible": visibleIDs})
	got, err := s.releasePicks(ctx, q, from, until, now)
	if err != nil {
		return err
	}
	const batchSize = 256
	for offset := 0; offset < len(got); offset += batchSize {
		batch := got[offset:min(offset+batchSize, len(got))]
		vids := make([]string, len(batch))
		dates := make(map[string]string, len(batch))
		for i, r := range batch {
			vids[i], dates[r.content] = r.version, r.at.In(visible.loc).Format(time.DateOnly)
		}
		rows, err := s.settledCountRows(ctx, q, vids, counted)
		if err != nil {
			return err
		}
		for _, row := range rows {
			i, ok := indices[dates[row.ID]]
			if !ok {
				continue
			}
			day := &out.Days[i]
			day.FilteredCount++
			for j := range day.FilteredEntities {
				entry := &day.FilteredEntities[j]
				if slices.Contains(hidden[row.Kind], string(entry.Entity.ID)) && slices.Contains(row.entityIDs, string(entry.Entity.ID)) {
					entry.Count++
				}
			}
		}
	}
	return nil
}

// settledCountRows loads only the access and filtered-entity fields needed to
// count omitted items, avoiding full card hydration (codes, text, counts, Shown).
func (s *Service) settledCountRows(ctx context.Context, q *sel, vids, counted []string) ([]cardRow, error) {
	if len(vids) == 0 {
		return nil, nil
	}
	ownApp, ownChannels := q.viewer.OwnRead()
	args := pgx.NamedArgs{
		"rc_tenant":       s.o.Tenant,
		"rc_vids":         vids,
		"rc_entities":     counted,
		"rc_user":         person(q.reader.Actor),
		"rc_own_app":      ownApp,
		"rc_own_channels": ownChannels,
	}
	ownPred := q.viewer.OwnAuthorSQL("c", "@rc_user", "@rc_own_app", "@rc_own_channels")
	rows, err := s.readPool().Query(ctx, fmt.Sprintf(`SELECT c.id, c.kind, c.access, CASE WHEN v.released THEN v.released_access ELSE v.access END, v.id,
 ARRAY(SELECT e FROM unnest(f.entity_ids) e WHERE e = ANY(@rc_entities::text[])), coalesce(f.owner_entity_id, ''), %[4]s
FROM unnest(@rc_vids::text[]) AS p(vid)
JOIN %[1]s f ON f.tenant_id = @rc_tenant AND f.version_id = p.vid
JOIN %[2]s c ON c.tenant_id = f.tenant_id AND c.id = f.content_id
JOIN %[3]s v ON v.tenant_id = f.tenant_id AND v.id = f.version_id`,
		s.t.facets, s.t.items, s.t.versions, ownPred), args)
	if err != nil {
		return nil, err
	}
	got, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (cardRow, error) {
		var c cardRow
		err := r.Scan(&c.ID, &c.Kind, &c.contentRule, &c.override, &c.Version.ID, &c.entityIDs, &c.owner, &c.creator)
		return c, err
	})
	if err != nil {
		return nil, err
	}
	if err := s.settle(ctx, q, got); err != nil {
		return nil, err
	}
	got = slices.DeleteFunc(got, func(c cardRow) bool {
		return !c.Access.Allowed && q.reader.Mode == access.Hide
	})
	s.lock(got)
	return got, nil
}
