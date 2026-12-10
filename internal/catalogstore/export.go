package catalogstore

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/open-rails/contentkit/access"
	catalog "github.com/open-rails/contentkit/catalog"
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
		for _, c := range got {
			if c != nil {
				out = append(out, *c)
			}
		}
	}
	return out, nil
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
