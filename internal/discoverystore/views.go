package discoverystore

import (
	"context"
	"fmt"

	discovery "github.com/open-rails/contentkit/discovery"
)

// PutViewCounts sets the listed contents' view totals from source, leaving
// their other source and every content not listed alone. Contents that do not
// exist are skipped. The totals are display only: no list ranks by them.
func (s *Service) PutViewCounts(ctx context.Context, source discovery.ViewSource, counts []discovery.ViewCount) error {
	var column string
	switch source {
	case discovery.LegacyViews:
		column = "legacy_views"
	case discovery.MeasuredViews:
		column = "measured_views"
	default:
		return fmt.Errorf("%w: unknown view source %q", ErrInvalid, source)
	}
	if len(counts) > discovery.MaxViewCounts {
		return fmt.Errorf("%w: at most %d view counts at once", ErrInvalid, discovery.MaxViewCounts)
	}
	ids, views := make([]string, len(counts)), make([]int64, len(counts))
	seen := make(map[string]bool, len(counts))
	for i, c := range counts {
		if c.Views < 0 {
			return fmt.Errorf("%w: counts[%d].views is negative", ErrInvalid, i)
		}
		if seen[c.ContentID] {
			return fmt.Errorf("%w: duplicate content_id %s", ErrInvalid, c.ContentID)
		}
		seen[c.ContentID] = true
		ids[i], views[i] = c.ContentID, c.Views
	}
	if len(ids) == 0 {
		return nil
	}
	// Writers lock rows in id order, so two pushes never deadlock.
	_, err := s.o.Pool.Exec(ctx, `INSERT INTO `+s.t.views+` AS x (tenant_id, content_id, `+column+`)
SELECT c.tenant_id, c.id, u.views FROM unnest($2::text[], $3::bigint[]) AS u(id, views)
JOIN `+s.t.items+` c ON c.tenant_id = $1 AND c.id = u.id
ORDER BY c.id
ON CONFLICT (tenant_id, content_id) DO UPDATE SET `+column+` = EXCLUDED.`+column+`, updated_at = now()
WHERE x.`+column+` IS DISTINCT FROM EXCLUDED.`+column, s.o.Tenant, ids, views)
	if err != nil {
		return fmt.Errorf("discovery: put %s views: %w", source, err)
	}
	return nil
}
