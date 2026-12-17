package discoverystore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/open-rails/contentkit/access"
	discovery "github.com/open-rails/contentkit/discovery"
	"github.com/open-rails/contentkit/entities"
	entitlement "github.com/open-rails/contentkit/internal/entitlement"
	entitystore "github.com/open-rails/contentkit/internal/entitystore"
	"github.com/open-rails/contentkit/internal/search"
	"github.com/open-rails/contentkit/kinds"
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

// hiddenFilterEntities loads the display cards (with covers stripped) for the
// optional content-filter entities hidden by visible for kind (all kinds when
// kind == ""), sorted by name then ID.
func (s *Service) hiddenFilterEntities(ctx context.Context, visible *sel, filterKind string) (map[string][]string, []discovery.ReleaseFilteredEntity, error) {
	hidden := visible.viewer.HiddenContentFilters()
	var ids []entities.EntityID
	for kind, entries := range hidden {
		if filterKind != "" && kind != filterKind {
			continue
		}
		for _, id := range entries {
			if !slices.Contains(ids, entities.EntityID(id)) {
				ids = append(ids, entities.EntityID(id))
			}
		}
	}
	if len(ids) == 0 {
		return hidden, []discovery.ReleaseFilteredEntity{}, nil
	}
	cards, err := s.o.Entities.Cards(ctx, ids, entitystore.CardOptions{Language: visible.display, NamesOnly: true})
	if err != nil {
		return nil, nil, err
	}
	entries := make([]discovery.ReleaseFilteredEntity, 0, len(cards))
	for _, entity := range cards {
		// A directory cover can identify an omitted member. Filter explanations
		// expose the entity and counts, never a member selected as its cover.
		entity.Cover = nil
		entries = append(entries, discovery.ReleaseFilteredEntity{Entity: entity})
	}
	slices.SortFunc(entries, func(a, b discovery.ReleaseFilteredEntity) int {
		if n := strings.Compare(strings.ToLower(a.Entity.Name), strings.ToLower(b.Entity.Name)); n != 0 {
			return n
		}
		return strings.Compare(string(a.Entity.ID), string(b.Entity.ID))
	})
	return hidden, entries, nil
}

// settledListingSummary is listingSummary, and whether some access went
// unsettled (billing unavailable).
func (s *Service) settledListingSummary(ctx context.Context, filter Filter, selected *sel, sort order, candidates *summaryCandidates) (*discovery.ListingSummary, bool, error) {
	out := &discovery.ListingSummary{FilteredEntities: []discovery.ReleaseFilteredEntity{}}
	visible := selected
	if candidates != nil {
		if candidates.selection != nil {
			visible = candidates.selection(visible)
		}
		visible = summaryCandidateSelection(visible, "summary_visible_candidates", candidates.visible)
		out.Truncated = candidates.truncated
	}
	hidden, filteredEntities, err := s.hiddenFilterEntities(ctx, visible, filter.Kind)
	if err != nil {
		return nil, false, err
	}
	out.FilteredEntities = filteredEntities
	var relaxed *sel
	if len(filteredEntities) > 0 {
		relaxed = selected.withViewer(selected.viewer.WithoutContentFilters())
		if candidates != nil {
			if candidates.selection != nil {
				relaxed = candidates.selection(relaxed)
			}
			relaxed = summaryCandidateSelection(relaxed, "summary_relaxed_candidates", candidates.relaxed)
		}
	}

	entFilter, err := s.o.Gate.Filter(ctx, visible.reader.Actor)
	if err != nil && !errors.Is(err, entitlement.ErrUnavailable) {
		return nil, false, err
	}
	if entFilter != nil && entFilter.Complete() {
		if err := s.sqlListingSummary(ctx, visible, relaxed, sort, entFilter, hidden, out, candidates != nil && candidates.timeout); err != nil {
			return nil, false, err
		}
		return out, false, nil
	}

	var visibleIDs map[string]struct{}
	if relaxed != nil {
		visibleIDs = map[string]struct{}{}
	}
	unknownVisible, truncated, err := s.summaryRows(ctx, visible, sort, nil, maxSummaryRows, candidates != nil && candidates.timeout, func(row cardRow) {
		out.Total++
		if visibleIDs != nil {
			visibleIDs[row.ID] = struct{}{}
		}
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
	if relaxed == nil {
		return out, unknownVisible, nil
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

func summaryCandidateSelection(q *sel, arg string, ids []string) *sel {
	if ids == nil {
		return q
	}
	return q.with("f.content_id = ANY(@"+arg+"::text[])", pgx.NamedArgs{arg: ids})
}

// sqlListingSummary aggregates listing counts directly in Postgres when the
// viewer's entitlement filter is complete, avoiding full-set hydration into Go.
func (s *Service) sqlListingSummary(ctx context.Context, visible, relaxed *sel, sort order, entFilter *entitlement.Filter, hidden map[string][]string, out *discovery.ListingSummary, timeout bool) error {
	args := maps.Clone(visible.args)
	if relaxed != nil {
		for k, v := range relaxed.args {
			if _, exists := args[k]; !exists {
				args[k] = v
			}
		}
	}
	tiers := []string{}
	for _, t := range s.o.Gate.Tiers() {
		if entFilter.Tier(t) {
			tiers = append(tiers, t)
		}
	}
	showEntitiesKinds := []string{}
	for name, spec := range s.o.Kinds.Kinds {
		if spec.LockedView().Shows(kinds.ShowEntities) {
			showEntitiesKinds = append(showEntitiesKinds, name)
		}
	}
	slices.Sort(showEntitiesKinds)

	knownEditors := visible.viewer.KnownEditors()
	ownApp, ownChannels := visible.viewer.OwnRead()
	args["summary_tenant"] = s.o.Tenant
	args["summary_user"] = person(visible.reader.Actor)
	args["summary_own_app"] = ownApp
	args["summary_own_channels"] = ownChannels
	args["summary_staff"] = visible.viewer.Staff()
	args["summary_hide"] = visible.reader.Mode == access.Hide
	args["summary_now"] = s.o.Now()
	args["summary_tiers"] = tiers
	args["summary_groups"] = entFilter.Channels()
	args["summary_versions"] = entFilter.Versions()
	args["summary_editors"] = knownEditors
	args["summary_cap"] = maxSummaryRows
	args["summary_limit"] = maxSummaryRows + 1
	args["summary_show_entities_kinds"] = showEntitiesKinds

	if relaxed != nil {
		hiddenKinds := []string{}
		hiddenEntities := []string{}
		for _, entry := range out.FilteredEntities {
			id := string(entry.Entity.ID)
			for kind, list := range hidden {
				if slices.Contains(list, id) {
					hiddenKinds = append(hiddenKinds, kind)
					hiddenEntities = append(hiddenEntities, id)
				}
			}
		}
		args["summary_hidden_kinds"] = hiddenKinds
		args["summary_hidden_entities"] = hiddenEntities
	}

	ownAuthored := visible.viewer.OwnAuthorSQL("authored", "@summary_user", "@summary_own_app", "@summary_own_channels")
	allowedSQL := fmt.Sprintf(`(@summary_staff::boolean
 OR p.access_level = 'public'
 OR EXISTS (SELECT 1 FROM jsonb_array_elements(p.access_releases) release
  WHERE (release->>'at')::timestamptz <= @summary_now::timestamptz
   AND (release->>'level' = 'public'
    OR (release->>'level' = 'tier' AND ARRAY(SELECT jsonb_array_elements_text(release->'tiers')) && @summary_tiers::text[])
    OR (release->>'level' = 'group' AND release->>'group_id' = ANY(@summary_groups::text[]))))
 OR (p.access_level = 'tier' AND p.access_tiers && @summary_tiers::text[])
 OR (p.access_level = 'group' AND p.access_entity_id = ANY(@summary_groups::text[]))
 OR p.version_id = ANY(@summary_versions::text[])
 OR (@summary_user <> '' AND EXISTS (SELECT 1 FROM %s authored WHERE authored.tenant_id = @summary_tenant AND authored.id = p.content_id AND %s))
 OR (p.owner_entity_id IS NOT NULL AND p.owner_entity_id = ANY(@summary_editors::text[])))`, s.t.items, ownAuthored)

	visCTEs := fmt.Sprintf(`WITH vis_picked AS MATERIALIZED (
 SELECT DISTINCT ON (f.content_id) f.content_id, f.version_id, f.access_level, f.access_tiers, f.access_entity_id, f.access_releases, f.owner_entity_id
 FROM %[1]s f WHERE %[2]s ORDER BY f.content_id, %[3]s LIMIT @summary_limit
),
vis_eval AS MATERIALIZED (
 SELECT p.content_id, p.access_level, p.owner_entity_id, (%[4]s) AS allowed
 FROM (SELECT * FROM vis_picked ORDER BY content_id LIMIT @summary_cap) p
)`, s.t.facets, visible.predicate(), preference, allowedSQL)

	var querySQL string
	if relaxed == nil {
		querySQL = visCTEs + `
SELECT
 (SELECT count(*) > @summary_cap FROM vis_picked),
 count(*) FILTER (WHERE NOT @summary_hide::boolean OR allowed)::int,
 count(*) FILTER (WHERE NOT @summary_hide::boolean AND NOT allowed AND access_level IN ('tier', 'group', 'ppv', 'group_ppv'))::int,
 0::int,
 '{}'::jsonb,
 coalesce(array_agg(DISTINCT owner_entity_id) FILTER (WHERE NOT allowed AND owner_entity_id IS NOT NULL), '{}'::text[])
FROM vis_eval`
	} else {
		querySQL = visCTEs + fmt.Sprintf(`,
vis_kept AS (
 SELECT content_id FROM vis_eval WHERE NOT @summary_hide::boolean OR allowed
),
rel_picked AS MATERIALIZED (
 SELECT DISTINCT ON (f.content_id) f.content_id, f.version_id, f.kind, f.access_level, f.access_tiers, f.access_entity_id, f.access_releases, f.owner_entity_id, f.entity_ids
 FROM %[1]s f WHERE %[2]s ORDER BY f.content_id, %[3]s LIMIT @summary_limit
),
rel_eval AS MATERIALIZED (
 SELECT p.content_id, p.kind, p.owner_entity_id, p.entity_ids, (%[4]s) AS allowed
 FROM (SELECT * FROM rel_picked ORDER BY content_id LIMIT @summary_cap) p
),
rel_only AS MATERIALIZED (
 SELECT r.kind, r.entity_ids, r.allowed
 FROM rel_eval r
 WHERE (NOT @summary_hide::boolean OR r.allowed)
  AND NOT EXISTS (SELECT 1 FROM vis_kept v WHERE v.content_id = r.content_id)
),
entity_counts AS (
 SELECT h.entity_id, count(*)::int AS cnt
 FROM rel_only r
 JOIN unnest(@summary_hidden_kinds::text[], @summary_hidden_entities::text[]) AS h(kind, entity_id)
  ON h.kind = r.kind AND h.entity_id = ANY(r.entity_ids)
 WHERE r.allowed OR r.kind = ANY(@summary_show_entities_kinds::text[])
 GROUP BY h.entity_id
)
SELECT
 (SELECT count(*) > @summary_cap FROM vis_picked) OR (SELECT count(*) > @summary_cap FROM rel_picked),
 (SELECT count(*)::int FROM vis_kept),
 (SELECT count(*) FILTER (WHERE NOT @summary_hide::boolean AND NOT allowed AND access_level IN ('tier', 'group', 'ppv', 'group_ppv'))::int FROM vis_eval),
 (SELECT count(*)::int FROM rel_only),
 coalesce((SELECT jsonb_object_agg(entity_id, cnt) FROM entity_counts), '{}'::jsonb),
 coalesce((SELECT array_agg(DISTINCT owner_entity_id) FROM (
  SELECT owner_entity_id FROM vis_eval WHERE NOT allowed AND owner_entity_id IS NOT NULL
  UNION
  SELECT owner_entity_id FROM rel_eval WHERE NOT allowed AND owner_entity_id IS NOT NULL
 ) lo), '{}'::text[])`, s.t.facets, relaxed.predicate(), preference, allowedSQL)
	}

	var deadline time.Time
	if timeout {
		deadline = time.Now().Add(2 * time.Second)
	}
	run := func() (truncated bool, total, lockedCount, filteredCount int, rawCounts []byte, lockedOwners []string, err error) {
		queryRow := s.readPool().QueryRow
		var tx pgx.Tx
		if timeout {
			remainingMS := int(time.Until(deadline).Milliseconds())
			if remainingMS <= 0 {
				return false, 0, 0, 0, nil, nil, search.Timeout(ctx, ctx, context.DeadlineExceeded)
			}
			tx, err = s.readPool().BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
			if err != nil {
				return false, 0, 0, 0, nil, nil, search.Timeout(ctx, ctx, err)
			}
			defer tx.Rollback(ctx)
			if _, err = tx.Exec(ctx, fmt.Sprintf(`SET LOCAL statement_timeout=%d`, remainingMS)); err != nil {
				return false, 0, 0, 0, nil, nil, search.Timeout(ctx, ctx, err)
			}
			queryRow = tx.QueryRow
		}
		err = queryRow(ctx, querySQL, args).Scan(&truncated, &total, &lockedCount, &filteredCount, &rawCounts, &lockedOwners)
		if err != nil && timeout {
			err = search.Timeout(ctx, ctx, err)
		}
		return truncated, total, lockedCount, filteredCount, rawCounts, lockedOwners, err
	}

	truncated, total, lockedCount, filteredCount, rawCounts, lockedOwners, err := run()
	if err != nil {
		return err
	}
	if len(lockedOwners) > 0 && !visible.viewer.Staff() && !visible.reader.Actor.Anonymous && visible.reader.Actor.ID != "" {
		editors := visible.viewer.Editors(ctx, lockedOwners)
		merged := slices.Clone(knownEditors)
		added := false
		for _, id := range lockedOwners {
			if editors[id] && !slices.Contains(merged, id) {
				merged = append(merged, id)
				added = true
			}
		}
		if added {
			slices.Sort(merged)
			args["summary_editors"] = merged
			truncated, total, lockedCount, filteredCount, rawCounts, _, err = run()
			if err != nil {
				return err
			}
		}
	}

	out.Truncated = out.Truncated || truncated
	out.Total = total
	out.LockedCount = lockedCount
	out.FilteredCount = filteredCount
	if relaxed != nil && len(out.FilteredEntities) > 0 && len(rawCounts) > 0 {
		counts := map[string]int{}
		if err := json.Unmarshal(rawCounts, &counts); err != nil {
			return err
		}
		for i := range out.FilteredEntities {
			out.FilteredEntities[i].Count = counts[string(out.FilteredEntities[i].Entity.ID)]
		}
	}
	return nil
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
	ownApp, ownChannels := q.viewer.OwnRead()
	args["summary_tenant"], args["summary_user"] = s.o.Tenant, person(q.reader.Actor)
	args["summary_own_app"], args["summary_own_channels"] = ownApp, ownChannels
	// Descriptive associations only support filter counts; they never open content.
	args["summary_entities"] = counted
	entityIDs := "ARRAY(SELECT e FROM unnest(f.entity_ids) e WHERE e = ANY(@summary_entities::text[]))"
	query := s.readPool().Query
	queryCtx := ctx
	var tx pgx.Tx
	if timeout {
		var cancel context.CancelFunc
		queryCtx, cancel = context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		tx, err = s.readPool().BeginTx(queryCtx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
		if err != nil {
			return false, false, search.Timeout(ctx, queryCtx, err)
		}
		defer tx.Rollback(ctx)
		if err = search.SetStatementTimeout(queryCtx, tx); err != nil {
			return false, false, search.Timeout(ctx, queryCtx, err)
		}
		query = tx.Query
	}
	ownPred := q.viewer.OwnAuthorSQL("c", "@summary_user", "@summary_own_app", "@summary_own_channels")
	rows, err := query(queryCtx, fmt.Sprintf(`SELECT c.id, c.kind, c.access, CASE WHEN v.released THEN v.released_access ELSE v.access END, v.id, %[6]s, coalesce(f.owner_entity_id, ''), f.published_at,
 %[4]s
 FROM (%[5]s) p
 JOIN %[3]s v ON v.tenant_id = @summary_tenant AND v.id = p.version_id
 JOIN %[1]s f ON f.tenant_id = v.tenant_id AND f.version_id = v.id
 JOIN %[2]s c ON c.tenant_id = f.tenant_id AND c.id = f.content_id
 ORDER BY p.content_id`, s.t.facets, s.t.items, s.t.versions, ownPred, pickSQL, entityIDs), args)
	if err != nil {
		if timeout {
			err = search.Timeout(ctx, queryCtx, err)
		}
		return false, false, err
	}
	defer rows.Close()

	const batchSize = 2048
	batch := make([]cardRow, 0, batchSize)
	flush := func() error {
		if len(batch) == 0 {
			return nil
		}
		if err := s.settle(ctx, q, batch); err != nil {
			return err
		}
		for _, row := range batch {
			unknown = unknown || row.Access.Unknown
		}
		kept := batch[:0]
		for _, row := range batch {
			if !row.Access.Allowed && q.reader.Mode == access.Hide {
				continue
			}
			kept = append(kept, row)
		}
		s.lock(kept)
		for _, row := range kept {
			visit(row)
		}
		clear(batch)
		batch = batch[:0]
		return nil
	}

	seen := 0
	for rows.Next() {
		if limit > 0 && seen >= limit {
			truncated = true
			break
		}
		var c cardRow
		if err := rows.Scan(&c.ID, &c.Kind, &c.contentRule, &c.override, &c.Version.ID, &c.entityIDs, &c.owner, &c.PublishedAt, &c.creator); err != nil {
			if timeout {
				err = search.Timeout(ctx, queryCtx, err)
			}
			return false, false, err
		}
		seen++
		batch = append(batch, c)
		if len(batch) == batchSize {
			if err := flush(); err != nil {
				return false, false, err
			}
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		if timeout {
			err = search.Timeout(ctx, queryCtx, err)
		}
		return false, false, err
	}
	if timeout {
		// Free the read-only transaction before settling the final batch.
		_ = tx.Rollback(ctx)
	}
	if err := flush(); err != nil {
		return false, false, err
	}
	return unknown, truncated, nil
}
