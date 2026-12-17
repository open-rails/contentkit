package catalogstore

import (
	"context"
	"fmt"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/open-rails/contentkit/access"
	catalog "github.com/open-rails/contentkit/catalog"
	contentstore "github.com/open-rails/contentkit/internal/contentstore"
	"github.com/open-rails/contentkit/internal/edition"
)

const (
	defaultExportLimit = 100
	maxExportLimit     = 200
)

// ExportQuery configures a keyset-paginated app-wide catalog export.
type ExportQuery struct {
	After string
	Limit int
	Kinds []string
}

// ExportPage is one page of exported published catalog items.
type ExportPage struct {
	Items      []catalog.Content
	NextCursor string
	HasMore    bool
}

// UpdatedContentCountsQuery configures a keyset-paginated delta query over
// content-level interaction counts ordered by (updated_at ASC, content_id ASC).
type UpdatedContentCountsQuery struct {
	Since   time.Time
	AfterID string
	Limit   int
	Kinds   []string
}

// UpdatedContentCountsPage is one keyset-paginated slice of content items
// whose content-level interaction counts changed at or after the query watermark.
type UpdatedContentCountsPage struct {
	Items       []catalog.UpdatedContentCount
	NextSince   time.Time
	NextAfterID string
	HasMore     bool
}

func (s *Store) exportViewer(now time.Time) *Viewer {
	return &Viewer{
		s:          s,
		language:   s.defaultLanguage(),
		mode:       access.Lock,
		now:        now,
		staff:      true,
		staffWrite: true,
		management: true,
		export:     true,
	}
}

func (s *Store) validateExportQuery(q ExportQuery) (limit int, kindFilter []string, err error) {
	limit = q.Limit
	if limit == 0 {
		limit = defaultExportLimit
	}
	if limit < 1 || limit > maxExportLimit {
		return 0, nil, invalid("limit must be between 1 and %d", maxExportLimit)
	}
	kindFilter = []string{}
	if len(q.Kinds) > 0 {
		kindFilter = make([]string, 0, len(q.Kinds))
		for _, k := range q.Kinds {
			k = strings.TrimSpace(k)
			if _, ok := s.cfg.Kinds[k]; !ok {
				return 0, nil, invalid("content kind %q is not configured", k)
			}
			kindFilter = append(kindFilter, k)
		}
		slices.Sort(kindFilter)
		kindFilter = slices.Compact(kindFilter)
	}
	return limit, kindFilter, nil
}

// ExportPage returns one keyset-paginated page of published, non-deleted, live
// content items across the tenant, ordered by content ID ascending. Hydration
// uses staff management context with domain and location policies bypassed so
// domain-hidden items and internal entities are preserved.
func (s *Store) ExportPage(ctx context.Context, q ExportQuery) (ExportPage, error) {
	limit, kindFilter, err := s.validateExportQuery(q)
	if err != nil {
		return ExportPage{}, err
	}
	now := s.now()
	v := s.exportViewer(now)
	args := []any{s.tenant, now}
	where := `c.tenant_id = $1 AND c.state = 'published'`
	if q.After != "" {
		args = append(args, q.After)
		where += ` AND c.id > $` + strconv.Itoa(len(args))
	}
	if len(kindFilter) > 0 {
		args = append(args, kindFilter)
		where += ` AND c.kind = ANY($` + strconv.Itoa(len(args)) + `::text[])`
	}
	args = append(args, limit+1)
	limitArg := strconv.Itoa(len(args))
	rows, err := s.pool.Query(ctx, `SELECT c.id FROM `+s.t.items+` c
 WHERE `+where+`
  AND EXISTS (
    SELECT 1 FROM `+s.t.facets+` f
    WHERE f.tenant_id = c.tenant_id AND f.content_id = c.id
     AND NOT f.deleted AND `+edition.Open("f", "$2::timestamptz")+`
     AND `+v.channelReady("f")+`
  )
 ORDER BY c.id ASC
 LIMIT $`+limitArg, args...)
	if err != nil {
		return ExportPage{}, err
	}
	ids := make([]string, 0, limit+1)
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return ExportPage{}, err
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return ExportPage{}, err
	}
	hasMore := len(ids) > limit
	if hasMore {
		ids = ids[:limit]
	}
	var nextCursor string
	if hasMore && len(ids) > 0 {
		nextCursor = ids[len(ids)-1]
	}
	items, err := s.exportByIDs(ctx, v, ids)
	if err != nil {
		return ExportPage{}, err
	}
	return ExportPage{
		Items:      items,
		NextCursor: nextCursor,
		HasMore:    hasMore,
	}, nil
}

// ExportByIDs hydrates the requested content IDs using the same domain-bypass
// and internal-entity-preserving management context as ExportPage.
func (s *Store) ExportByIDs(ctx context.Context, ids []string) ([]catalog.Content, error) {
	return s.exportByIDs(ctx, s.exportViewer(s.now()), ids)
}

func (s *Store) exportByIDs(ctx context.Context, v *Viewer, ids []string) ([]catalog.Content, error) {
	if len(ids) == 0 {
		return []catalog.Content{}, nil
	}
	unique := make([]string, 0, len(ids))
	seen := make(map[string]bool, len(ids))
	for _, id := range ids {
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		unique = append(unique, id)
	}
	if len(unique) == 0 {
		return []catalog.Content{}, nil
	}
	out := make([]catalog.Content, 0, len(unique))
	for start := 0; start < len(unique); start += maxExportLimit {
		end := min(start+maxExportLimit, len(unique))
		got, err := s.Contents(ctx, v, unique[start:end])
		if err != nil {
			return nil, err
		}
		chunk := make([]catalog.Content, 0, len(got))
		for _, c := range got {
			if c != nil {
				chunk = append(chunk, *c)
			}
		}
		if err := s.fillExportCounts(ctx, chunk); err != nil {
			return nil, err
		}
		if err := s.fillExportEntityNames(ctx, chunk); err != nil {
			return nil, err
		}
		out = append(out, chunk...)
	}
	return out, nil
}

// fillExportCounts batch-loads content-level interaction totals and the 95%
// Wilson lower-bound rating score (matching contentstore.RatingSQL) for every
// exported content item in one query. Items without an interaction rollup row
// receive non-nil zero counts.
func (s *Store) fillExportCounts(ctx context.Context, items []catalog.Content) error {
	return s.fillExportCountsWith(ctx, s.pool, items)
}

func (s *Store) fillExportCountsWith(ctx context.Context, q Querier, items []catalog.Content) error {
	if len(items) == 0 {
		return nil
	}
	kinds := make([]string, len(items))
	ids := make([]string, len(items))
	byID := make(map[string]*catalog.Content, len(items))
	for i := range items {
		items[i].Counts = &catalog.ContentCounts{}
		kinds[i] = items[i].Kind
		ids[i] = items[i].ID
		byID[items[i].ID] = &items[i]
	}
	rows, err := q.Query(ctx, `SELECT ic.content_id, ic.likes, ic.dislikes, ic.favorites, `+
		contentstore.RatingSQL("ic.likes", "ic.dislikes")+`
 FROM `+s.t.counts+` ic
 JOIN unnest($2::text[], $3::text[]) AS r(kind, id)
   ON ic.content_kind = r.kind AND ic.content_id = r.id
 WHERE ic.tenant_id = $1 AND ic.content_version_id IS NULL`, s.tenant, kinds, ids)
	if err != nil {
		return fmt.Errorf("catalog export counts: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var c catalog.ContentCounts
		if err := rows.Scan(&id, &c.Likes, &c.Dislikes, &c.Favorites, &c.Rating); err != nil {
			return fmt.Errorf("catalog export counts scan: %w", err)
		}
		c.Rating = clampNonNegativeRating(c.Rating)
		if item, ok := byID[id]; ok {
			counts := c
			item.Counts = &counts
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("catalog export counts rows: %w", err)
	}
	return nil
}

// fillExportEntityNames batch-loads all localized canonical names (kind='name')
// for entities attached to items or their versions in a single query, preserving
// EntitySummary.Name in the default language while populating EntitySummary.Names.
func (s *Store) fillExportEntityNames(ctx context.Context, items []catalog.Content) error {
	return s.fillExportEntityNamesWith(ctx, s.pool, items)
}

func (s *Store) fillExportEntityNamesWith(ctx context.Context, q Querier, items []catalog.Content) error {
	entityIDs := collectExportEntityIDs(items)
	if len(entityIDs) == 0 {
		return nil
	}
	rows, err := q.Query(ctx, `SELECT entity_id, language, name
 FROM `+s.t.entityNames+`
 WHERE tenant_id = $1 AND entity_id = ANY($2::text[]) AND kind = 'name'
 ORDER BY entity_id, language`, s.tenant, entityIDs)
	if err != nil {
		return fmt.Errorf("catalog export entity names: %w", err)
	}
	defer rows.Close()
	byEntity := make(map[string]map[string]string, len(entityIDs))
	for rows.Next() {
		var entityID, lang, name string
		if err := rows.Scan(&entityID, &lang, &name); err != nil {
			return fmt.Errorf("catalog export entity names scan: %w", err)
		}
		loc := byEntity[entityID]
		if loc == nil {
			loc = make(map[string]string)
			byEntity[entityID] = loc
		}
		loc[lang] = name
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("catalog export entity names rows: %w", err)
	}
	applyExportEntityNames(items, byEntity)
	return nil
}

func collectExportEntityIDs(items []catalog.Content) []string {
	var ids []string
	seen := make(map[string]struct{})
	add := func(list []catalog.EntitySummary) {
		for _, e := range list {
			if e.ID == "" {
				continue
			}
			if _, ok := seen[e.ID]; ok {
				continue
			}
			seen[e.ID] = struct{}{}
			ids = append(ids, e.ID)
		}
	}
	for i := range items {
		add(items[i].Entities)
		for j := range items[i].Versions {
			add(items[i].Versions[j].Entities)
		}
	}
	return ids
}

func applyExportEntityNames(items []catalog.Content, byEntity map[string]map[string]string) {
	if len(byEntity) == 0 {
		return
	}
	for i := range items {
		for j := range items[i].Entities {
			if loc := byEntity[items[i].Entities[j].ID]; len(loc) > 0 {
				items[i].Entities[j].Names = maps.Clone(loc)
			}
		}
		for j := range items[i].Versions {
			for k := range items[i].Versions[j].Entities {
				if loc := byEntity[items[i].Versions[j].Entities[k].ID]; len(loc) > 0 {
					items[i].Versions[j].Entities[k].Names = maps.Clone(loc)
				}
			}
		}
	}
}

func (s *Store) validateUpdatedCountsQuery(q UpdatedContentCountsQuery) (limit int, kindFilter []string, afterID string, err error) {
	limit = q.Limit
	if limit == 0 {
		limit = defaultExportLimit
	}
	if limit < 1 || limit > maxExportLimit {
		return 0, nil, "", invalid("limit must be between 1 and %d", maxExportLimit)
	}
	afterID = strings.TrimSpace(q.AfterID)
	if afterID != "" && q.Since.IsZero() {
		return 0, nil, "", invalid("since is required when after_id is set")
	}
	if len(q.Kinds) > 0 {
		kindFilter = make([]string, 0, len(q.Kinds))
		for _, k := range q.Kinds {
			k = strings.TrimSpace(k)
			if _, ok := s.cfg.Kinds[k]; !ok {
				return 0, nil, "", invalid("content kind %q is not configured", k)
			}
			kindFilter = append(kindFilter, k)
		}
		slices.Sort(kindFilter)
		kindFilter = slices.Compact(kindFilter)
	} else {
		kindFilter = make([]string, 0, len(s.cfg.Kinds))
		for k := range s.cfg.Kinds {
			kindFilter = append(kindFilter, k)
		}
		slices.Sort(kindFilter)
	}
	return limit, kindFilter, afterID, nil
}

func (s *Store) buildUpdatedCountsSQL(q UpdatedContentCountsQuery, limit int, kindFilter []string, afterID string) (string, []any) {
	args := []any{s.tenant, kindFilter}
	where := `ic.tenant_id = $1 AND ic.content_version_id IS NULL AND ic.content_kind = ANY($2::text[])`
	if !q.Since.IsZero() {
		args = append(args, q.Since.UTC())
		sinceArg := strconv.Itoa(len(args))
		if afterID != "" {
			args = append(args, afterID)
			afterArg := strconv.Itoa(len(args))
			where += ` AND (ic.updated_at, ic.content_id) > ($` + sinceArg + `::timestamptz, $` + afterArg + `::text)`
		} else {
			where += ` AND ic.updated_at >= $` + sinceArg + `::timestamptz`
		}
	}
	args = append(args, limit+1)
	limitArg := strconv.Itoa(len(args))
	query := `SELECT ic.content_id, ic.content_kind, ic.likes, ic.dislikes, ic.favorites, ` +
		contentstore.RatingSQL("ic.likes", "ic.dislikes") + `, ic.updated_at
 FROM ` + s.t.counts + ` ic
 WHERE ` + where + `
 ORDER BY ic.updated_at ASC, ic.content_id ASC
 LIMIT $` + limitArg
	return query, args
}

// ListUpdatedContentCountsSince returns one keyset-paginated page of content
// items whose content-level interaction counts changed at or after q.Since,
// ordered by (updated_at ASC, content_id ASC). Version-level, comment, and
// entity count rows are excluded.
func (s *Store) ListUpdatedContentCountsSince(ctx context.Context, q UpdatedContentCountsQuery) (UpdatedContentCountsPage, error) {
	return s.listUpdatedContentCountsSinceWith(ctx, s.pool, q)
}

func (s *Store) listUpdatedContentCountsSinceWith(ctx context.Context, q Querier, query UpdatedContentCountsQuery) (UpdatedContentCountsPage, error) {
	limit, kindFilter, afterID, err := s.validateUpdatedCountsQuery(query)
	if err != nil {
		return UpdatedContentCountsPage{}, err
	}
	if len(kindFilter) == 0 {
		return UpdatedContentCountsPage{Items: []catalog.UpdatedContentCount{}}, nil
	}
	sqlText, args := s.buildUpdatedCountsSQL(query, limit, kindFilter, afterID)
	rows, err := q.Query(ctx, sqlText, args...)
	if err != nil {
		return UpdatedContentCountsPage{}, fmt.Errorf("catalog updated content counts: %w", err)
	}
	defer rows.Close()
	items := make([]catalog.UpdatedContentCount, 0, limit+1)
	for rows.Next() {
		var item catalog.UpdatedContentCount
		if err := rows.Scan(&item.ContentID, &item.Kind, &item.Likes, &item.Dislikes, &item.Favorites, &item.Rating, &item.UpdatedAt); err != nil {
			return UpdatedContentCountsPage{}, fmt.Errorf("catalog updated content counts scan: %w", err)
		}
		item.Rating = clampNonNegativeRating(item.Rating)
		item.UpdatedAt = item.UpdatedAt.UTC()
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return UpdatedContentCountsPage{}, fmt.Errorf("catalog updated content counts rows: %w", err)
	}
	hasMore := len(items) > limit
	if hasMore {
		items = items[:limit]
	}
	var nextSince time.Time
	var nextAfterID string
	if hasMore && len(items) > 0 {
		last := items[len(items)-1]
		nextSince = last.UpdatedAt
		nextAfterID = last.ContentID
	}
	return UpdatedContentCountsPage{
		Items:       items,
		NextSince:   nextSince,
		NextAfterID: nextAfterID,
		HasMore:     hasMore,
	}, nil
}

// clampNonNegativeRating guards against sub-epsilon negative float noise when
// likes == 0 and dislikes > 0 in SQL float8 Wilson evaluation.
func clampNonNegativeRating(r float64) float64 {
	if r < 0 || math.IsNaN(r) {
		return 0
	}
	return r
}

// wilsonLowerBound computes the 95% Wilson lower bound matching
// contentstore.RatingSQL (z = 1.96, z² = 3.8416, z²/2 = 1.9208, z²/4 = 0.9604).
func wilsonLowerBound(likes, dislikes int) float64 {
	if likes <= 0 {
		return 0
	}
	if dislikes < 0 {
		dislikes = 0
	}
	l := float64(likes)
	d := float64(dislikes)
	n := l + d
	if n <= 0 {
		return 0
	}
	score := ((l+1.9208)/n - 1.96*math.Sqrt((l*d)/n+0.9604)/n) / (1 + 3.8416/n)
	return clampNonNegativeRating(score)
}

func sortedUnique(in []string) []string {
	if len(in) == 0 {
		return []string{}
	}
	out := slices.Clone(in)
	slices.Sort(out)
	out = slices.Compact(out)
	if len(out) == 0 {
		return []string{}
	}
	return out
}
