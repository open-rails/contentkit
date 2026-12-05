package discoverystore

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/open-rails/contentkit/access"
	discovery "github.com/open-rails/contentkit/discovery"
	"github.com/open-rails/contentkit/entities"
	entitystore "github.com/open-rails/contentkit/internal/entitystore"
	"github.com/open-rails/contentkit/internal/search"
)

// summaryCandidates optionally bounds a keyword selection independently before
// and after preferences. Nil slices mean no candidate bound; empty non-nil
// slices intentionally select nothing.
type summaryCandidates struct {
	visible, relaxed []string
	truncated        bool
	selection        func(*sel) *sel
	// timeout applies search's two-second ceiling to the summary reads.
	timeout bool
}

func (s *Service) listingSummary(ctx context.Context, filter Filter, selected *sel, sort order, candidates *summaryCandidates) (*discovery.ListingSummary, error) {
	out, _, err := s.settledListingSummary(ctx, filter, selected, sort, candidates)
	return out, err
}

// settledListingSummary is listingSummary, and whether some access went
// unsettled (billing unavailable).
func (s *Service) settledListingSummary(ctx context.Context, filter Filter, selected *sel, sort order, candidates *summaryCandidates) (*discovery.ListingSummary, bool, error) {
	out := &discovery.ListingSummary{FilteredEntities: []discovery.ReleaseFilteredEntity{}}
	reader := selected.reader
	visible, err := s.compileWithViewer(ctx, reader, filter, selected.viewer)
	if err != nil {
		return nil, false, err
	}
	if candidates != nil {
		if candidates.selection != nil {
			visible = candidates.selection(visible)
		}
		visible = summaryCandidateSelection(visible, candidates.visible)
		out.Truncated = candidates.truncated
	}
	visibleIDs := map[string]struct{}{}
	unknownVisible, truncated, err := s.summaryRows(ctx, visible, sort, nil, maxSummaryRows, candidates != nil && candidates.timeout, func(row cardRow) {
		visibleIDs[row.ID] = struct{}{}
		if !row.Access.Allowed && !row.Access.Unknown {
			switch row.Access.Level {
			case access.TierLevel, access.ChannelLevel, access.PPV, access.ChannelPPV:
				out.LockedCount++
			}
		}
	})
	if err != nil {
		return nil, false, err
	}
	out.Truncated = out.Truncated || truncated
	out.Total = len(visibleIDs)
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
		return out, unknownVisible, nil
	}
	entities, err := s.o.Entities.Cards(ctx, ids, entitystore.CardOptions{Language: visible.display})
	if err != nil {
		return nil, false, err
	}
	for _, entity := range entities {
		entity.Cover = nil
		out.FilteredEntities = append(out.FilteredEntities, discovery.ReleaseFilteredEntity{Entity: entity})
	}
	slices.SortFunc(out.FilteredEntities, func(a, b discovery.ReleaseFilteredEntity) int {
		if n := strings.Compare(strings.ToLower(a.Entity.Name), strings.ToLower(b.Entity.Name)); n != 0 {
			return n
		}
		return strings.Compare(string(a.Entity.ID), string(b.Entity.ID))
	})
	relaxed, err := s.compileWithViewer(ctx, reader, filter, selected.viewer.WithoutContentFilters())
	if err != nil {
		return nil, false, err
	}
	if candidates != nil {
		if candidates.selection != nil {
			relaxed = candidates.selection(relaxed)
		}
		relaxed = summaryCandidateSelection(relaxed, candidates.relaxed)
	}
	var counted []string
	for _, entry := range out.FilteredEntities {
		counted = append(counted, string(entry.Entity.ID))
	}
	unknown, truncated, err := s.summaryRows(ctx, relaxed, sort, counted, maxSummaryRows, candidates != nil && candidates.timeout, func(row cardRow) {
		// A visible matching edition already represents this content, even
		// when a sibling edition has an optional hidden entity.
		if _, ok := visibleIDs[row.ID]; ok {
			return
		}
		out.FilteredCount++
		for i := range out.FilteredEntities {
			entry := &out.FilteredEntities[i]
			if slices.Contains(hidden[row.Kind], string(entry.Entity.ID)) && slices.Contains(row.entityIDs, string(entry.Entity.ID)) {
				entry.Count++
			}
		}
	})
	out.Truncated = out.Truncated || truncated
	return out, unknownVisible || unknown, err
}

func summaryCandidateSelection(q *sel, ids []string) *sel {
	if ids == nil {
		return q
	}
	return q.with("f.content_id = ANY(@summary_candidates::text[])", pgx.NamedArgs{"summary_candidates": ids})
}

// maxSummaryRows bounds the contents one summary count reads, as search
// bounds its candidates; a larger selection is counted as a lower bound.
const maxSummaryRows = search.MaxCandidateLimit

// summaryRows visits each selected content once, with the version its card
// would show, settled and redacted exactly as cards are. It reads only what
// the counts need, in one query: no titles, codes, media or offers.
// It also reports unresolved access, including rows withheld from the visitor,
// and, with a limit, whether the selection held more contents than it read.
// Rows carry, of their entities, those visit counts by and those that can open
// them.
func (s *Service) summaryRows(ctx context.Context, q *sel, sort order, counted []string, limit int, timeout bool, visit func(cardRow)) (unknown, truncated bool, err error) {
	args := maps.Clone(q.args)
	for key, value := range sort.args {
		args[key] = value
	}
	pickSQL := fmt.Sprintf(`SELECT DISTINCT ON (f.content_id) f.content_id, f.version_id FROM %s f WHERE %s ORDER BY f.content_id, %s`,
		s.t.facets, q.predicate(), preference)
	if limit > 0 {
		pickSQL += " LIMIT @summary_limit"
		args["summary_limit"] = limit + 1
	}
	// One read of the selection; access is then settled a batch at a time.
	args["summary_tenant"], args["summary_user"] = s.o.Tenant, person(q.reader.Actor)
	// Descriptive associations only support filter counts; they never open content.
	args["summary_entities"] = counted
	entityIDs := "ARRAY(SELECT e FROM unnest(f.entity_ids) e WHERE e = ANY(@summary_entities::text[]))"
	query := s.o.Pool.Query
	var tx pgx.Tx
	if timeout {
		tx, err = s.o.Pool.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
		if err != nil {
			return false, false, search.Timeout(ctx, ctx, err)
		}
		defer tx.Rollback(ctx)
		if _, err = tx.Exec(ctx, `SET LOCAL statement_timeout=2000`); err != nil {
			return false, false, search.Timeout(ctx, ctx, err)
		}
		query = tx.Query
	}
	rows, err := query(ctx, fmt.Sprintf(`SELECT c.id, c.kind, c.access, v.access, v.id, %[6]s, coalesce(f.owner_entity_id, ''), f.published_at,
 @summary_user <> '' AND EXISTS (SELECT 1 FROM %[4]s cc WHERE cc.tenant_id = c.tenant_id AND cc.content_id = c.id AND cc.user_id = @summary_user)
 FROM (%[5]s) p
 JOIN %[3]s v ON v.tenant_id = @summary_tenant AND v.id = p.version_id
 JOIN %[1]s f ON f.tenant_id = v.tenant_id AND f.version_id = v.id
 JOIN %[2]s c ON c.tenant_id = f.tenant_id AND c.id = f.content_id`, s.t.facets, s.t.items, s.t.versions, s.t.creators, pickSQL, entityIDs), args)
	if err != nil {
		if timeout {
			err = search.Timeout(ctx, ctx, err)
		}
		return false, false, err
	}
	all, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (cardRow, error) {
		var c cardRow
		err := r.Scan(&c.ID, &c.Kind, &c.contentRule, &c.override, &c.Version.ID, &c.entityIDs, &c.owner, &c.PublishedAt, &c.creator)
		return c, err
	})
	if err != nil {
		if timeout {
			err = search.Timeout(ctx, ctx, err)
		}
		return false, false, err
	}
	if timeout {
		// Free the connection before settling access, which reads on its own.
		_ = tx.Rollback(ctx)
	}
	if limit > 0 && len(all) > limit {
		all, truncated = all[:limit], true
	}
	const batchSize = 2048
	for start := 0; start < len(all); start += batchSize {
		batch := all[start:min(start+batchSize, len(all))]
		if err := s.settle(ctx, q, batch); err != nil {
			return false, false, err
		}
		for _, row := range batch {
			unknown = unknown || row.Access.Unknown
		}
		batch = slices.DeleteFunc(batch, func(c cardRow) bool {
			return !c.Access.Allowed && q.reader.Mode == access.Hide
		})
		s.lock(batch)
		for _, row := range batch {
			visit(row)
		}
	}
	return unknown, truncated, nil
}
