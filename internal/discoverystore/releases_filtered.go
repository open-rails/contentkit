package discoverystore

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	discovery "github.com/open-rails/contentkit/discovery"
	"github.com/open-rails/contentkit/entities"
	entitystore "github.com/open-rails/contentkit/internal/entitystore"
)

// filteredReleases relaxes only optional preferences for a private selection.
// No omitted content IDs, metadata or covers leave this count path.
func (s *Service) filteredReleases(ctx context.Context, out *discovery.DailyReleases, filter Filter, visible *sel, visibleIDs []string, from, until, now time.Time) error {
	hidden := visible.viewer.HiddenContentFilters()
	var ids []entities.EntityID
	for kind, entries := range hidden {
		if filter.Kind != "" && kind != filter.Kind {
			continue
		}
		for _, id := range entries {
			if !slices.Contains(ids, entities.EntityID(id)) {
				ids = append(ids, entities.EntityID(id))
			}
		}
	}
	if len(ids) == 0 {
		return nil
	}
	entityCards, err := s.o.Entities.Cards(ctx, ids, entitystore.CardOptions{Language: visible.display, NamesOnly: true})
	if err != nil {
		return err
	}
	byID := make(map[string]entities.EntityCard, len(entityCards))
	for _, entity := range entityCards {
		// A directory cover can identify an omitted member. Filter explanations
		// expose the entity and counts, never a member selected as its cover.
		entity.Cover = nil
		byID[string(entity.ID)] = entity
	}
	entries := []discovery.ReleaseFilteredEntity{}
	for _, id := range ids {
		if entity, ok := byID[string(id)]; ok {
			entries = append(entries, discovery.ReleaseFilteredEntity{Entity: entity})
		}
	}
	slices.SortFunc(entries, func(a, b discovery.ReleaseFilteredEntity) int {
		if n := strings.Compare(strings.ToLower(a.Entity.Name), strings.ToLower(b.Entity.Name)); n != 0 {
			return n
		}
		return strings.Compare(string(a.Entity.ID), string(b.Entity.ID))
	})
	indices := make(map[string]int, len(out.Days))
	for i := range out.Days {
		out.Days[i].FilteredEntities = slices.Clone(entries)
		indices[out.Days[i].Date] = i
	}
	q, err := s.compileWithViewer(ctx, visible.reader, filter, visible.viewer.WithoutContentFilters())
	if err != nil {
		return err
	}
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
		picks := make([]pick, len(batch))
		dates := make(map[string]string, len(batch))
		for i, r := range batch {
			picks[i], dates[r.content] = r.pick, r.at.In(visible.loc).Format(time.DateOnly)
		}
		rows, err := s.cardRows(ctx, q, picks, false)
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
