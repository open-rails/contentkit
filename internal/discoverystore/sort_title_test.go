package discoverystore

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	discovery "github.com/open-rails/contentkit/discovery"
	"github.com/open-rails/contentkit/kinds"
)

func newSortTestService(kindMap map[string]kinds.Kind) *Service {
	return &Service{
		o: Options{
			Tenant: "t1",
			Kinds:  kinds.Config{Languages: []string{"en", "de"}, Kinds: kindMap},
		},
		t: tables{
			facets: `"contentkit"."content_facets"`,
		},
	}
}

func TestSortTitleUsesDenormalizedSortKeySQL(t *testing.T) {
	q := &sel{
		where: []string{"f.tenant_id = @d_tenant", "NOT f.deleted"},
		args:  pgx.NamedArgs{"d_tenant": "t1", "d_display": "en"},
	}

	t.Run("single_localized_kind", func(t *testing.T) {
		s := newSortTestService(map[string]kinds.Kind{
			"article": {TitlePolicy: kinds.TitleLocalized},
			"gallery": {TitlePolicy: kinds.TitleOriginalAndVersion},
		})
		o, err := s.parseSort(context.Background(), discovery.SortTitle, Filter{Kind: "article"})
		if err != nil {
			t.Fatalf("parseSort: %v", err)
		}
		if !o.title || o.edition || o.desc || o.cast != "text" {
			t.Fatalf("unexpected order metadata: %+v", o)
		}
		if !reflect.DeepEqual(o.origKinds, []string{"gallery"}) || !reflect.DeepEqual(o.localKinds, []string{"article"}) {
			t.Fatalf("unexpected kind partitions: orig=%v local=%v", o.origKinds, o.localKinds)
		}
		sql := s.titlePageSQL(q, o, cursor{Sort: discovery.SortTitle, Value: "alpha", ID: "c1"})
		for _, want := range []string{
			"ORDER BY (f.sort_key) ASC, f.content_id ASC LIMIT @d_scan_limit",
			"((f.sort_key), f.content_id) > (@d_cv::text, @d_cid::text)",
			"f.sort_keys <> '{}'::jsonb AND f.sort_keys ? @d_display::text",
			"UNION ALL",
		} {
			if !strings.Contains(sql, want) {
				t.Fatalf("missing %q in SQL:\n%s", want, sql)
			}
		}
		if strings.Contains(sql, "content_version_text") || strings.Contains(sql, "original_sort_key") {
			t.Fatalf("localized kind SQL should not reference content_version_text or original_sort_key:\n%s", sql)
		}
	})

	t.Run("single_original_and_version_kind", func(t *testing.T) {
		s := newSortTestService(map[string]kinds.Kind{
			"article": {TitlePolicy: kinds.TitleLocalized},
			"gallery": {TitlePolicy: kinds.TitleOriginalAndVersion},
		})
		o, err := s.parseSort(context.Background(), discovery.SortTitle, Filter{Kind: "gallery"})
		if err != nil {
			t.Fatalf("parseSort: %v", err)
		}
		sql := s.titlePageSQL(q, o, cursor{})
		for _, want := range []string{
			"COALESCE(NULLIF(f.sort_key, ''::text), f.original_sort_key)",
			"COALESCE(NULLIF(f.sort_keys ->> @d_display::text, ''::text), f.original_sort_key)",
		} {
			if !strings.Contains(sql, want) {
				t.Fatalf("missing %q in SQL:\n%s", want, sql)
			}
		}
	})

	t.Run("cross_kind_mixed_splits_into_three_indexed_branches", func(t *testing.T) {
		s := newSortTestService(map[string]kinds.Kind{
			"article": {TitlePolicy: kinds.TitleLocalized},
			"gallery": {TitlePolicy: kinds.TitleOriginalAndVersion},
		})
		o, err := s.parseSort(context.Background(), discovery.SortTitle, Filter{})
		if err != nil {
			t.Fatalf("parseSort: %v", err)
		}
		sql := s.titlePageSQL(q, o, cursor{})
		if strings.Count(sql, "UNION ALL") != 2 {
			t.Fatalf("expected 3 branches (2 UNION ALLs) for mixed cross-kind sort:\n%s", sql)
		}
		if !strings.Contains(sql, "NOT (f.kind = ANY(@d_sort_title_kinds::text[]))") ||
			!strings.Contains(sql, "COALESCE(NULLIF(f.sort_key, ''::text), f.original_sort_key)") {
			t.Fatalf("expected disjoint localized and original_sort_key branches:\n%s", sql)
		}
	})

	t.Run("selective_or_keyword_sort_title_uses_single_pass_denorm_expr", func(t *testing.T) {
		s := newSortTestService(map[string]kinds.Kind{
			"article": {TitlePolicy: kinds.TitleLocalized},
			"gallery": {TitlePolicy: kinds.TitleOriginalAndVersion},
		})
		oLoc, err := s.parseSort(context.Background(), discovery.SortTitle, Filter{Kind: "article", Entities: []string{"tag-1"}})
		if err != nil {
			t.Fatalf("parseSort localized: %v", err)
		}
		if oLoc.expr != `COALESCE(f.sort_keys ->> @d_display::text, f.sort_key)` {
			t.Fatalf("unexpected localized denorm expr: %s", oLoc.expr)
		}
		oOrig, err := s.parseSort(context.Background(), discovery.SortTitle, Filter{Kind: "gallery", Entities: []string{"tag-1"}})
		if err != nil {
			t.Fatalf("parseSort original: %v", err)
		}
		if oOrig.expr != `COALESCE(NULLIF(COALESCE(f.sort_keys ->> @d_display::text, f.sort_key), ''::text), f.original_sort_key)` {
			t.Fatalf("unexpected original denorm expr: %s", oOrig.expr)
		}
		oMix, err := s.parseSort(context.Background(), discovery.SortTitle, Filter{})
		if err != nil {
			t.Fatalf("parseSort mixed: %v", err)
		}
		if !strings.Contains(oMix.expr, "CASE WHEN f.kind = ANY(@d_sort_title_kinds::text[])") {
			t.Fatalf("unexpected mixed denorm expr: %s", oMix.expr)
		}
	})
}
