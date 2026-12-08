package discoverystore

import (
	"context"
	"io/fs"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	discovery "github.com/open-rails/contentkit/discovery"
	"github.com/open-rails/contentkit/internal/migrations"
	"github.com/open-rails/contentkit/internal/subject"
	"github.com/open-rails/contentkit/kinds"
)

func newPlanTestService() *Service {
	appID := uuid.MustParse("11111111-1111-4111-8111-111111111111")
	return &Service{
		o: Options{
			Tenant: appID.String(),
			Kinds: kinds.Config{
				Languages: []string{"en", "de"},
				Kinds: map[string]kinds.Kind{
					"article": {TitlePolicy: kinds.TitleLocalized},
					"gallery": {TitlePolicy: kinds.TitleOriginalAndVersion},
				},
			},
		},
		t: tables{
			items:     `"contentkit"."content_items"`,
			facets:    `"contentkit"."content_facets"`,
			entities:  `"contentkit"."content_entities"`,
			codes:     `"contentkit"."content_codes"`,
			counts:    `"contentkit"."content_interaction_counts"`,
			reading:   `"contentkit"."reading_state"`,
			reactions: `"contentkit"."content_reactions"`,
		},
	}
}

func TestInteractionSortUsesIndexedBranches(t *testing.T) {
	s := newPlanTestService()
	q := &sel{
		where: []string{"f.tenant_id = @d_tenant", "NOT f.deleted"},
		args:  pgx.NamedArgs{"d_tenant": s.o.Tenant, "d_display": "en"},
	}

	t.Run("top_rated_single_kind", func(t *testing.T) {
		o, err := s.parseSort(context.Background(), discovery.SortTopRated, Filter{Kind: "gallery"})
		if err != nil {
			t.Fatalf("parseSort: %v", err)
		}
		sql := s.interactionPageSQL(q, o, cursor{})
		for _, want := range []string{
			`FROM "contentkit"."content_interaction_counts" counts`,
			`counts.tenant_id = @d_tenant AND counts.content_kind = @d_kind AND counts.content_version_id IS NULL AND (counts.likes + counts.dislikes) > 0`,
			`ORDER BY ((CASE WHEN (counts.likes+counts.dislikes)=0`,
			`counts.content_id DESC LIMIT @d_scan_limit`,
			`UNION ALL`,
			`0::float8 AS sk`,
			`GROUP BY f.content_id ORDER BY f.content_id DESC LIMIT @d_scan_limit`,
		} {
			if !strings.Contains(sql, want) {
				t.Fatalf("missing %q in SQL:\n%s", want, sql)
			}
		}
		if strings.Contains(sql, "coalesce(counts.likes") {
			t.Fatalf("indexed branch must not wrap counts.likes in coalesce:\n%s", sql)
		}
	})

	t.Run("top_rated_cross_kind_and_cursors", func(t *testing.T) {
		o, err := s.parseSort(context.Background(), discovery.SortTopRated, Filter{})
		if err != nil {
			t.Fatalf("parseSort: %v", err)
		}
		sqlZero := s.interactionPageSQL(q, o, cursor{Sort: discovery.SortTopRated, Value: "0", ID: "c1"})
		if strings.Contains(sqlZero, "counts.content_kind = @d_kind") {
			t.Fatalf("cross-kind top_rated must not filter by @d_kind:\n%s", sqlZero)
		}
		if !strings.Contains(sqlZero, "AND f.content_id < @d_cid::text") {
			t.Fatalf("zero cursor must simplify unscored branch to sargable content_id predicate:\n%s", sqlZero)
		}
		sqlPos := s.interactionPageSQL(q, o, cursor{Sort: discovery.SortTopRated, Value: "0.75", ID: "c1"})
		if strings.Contains(sqlPos, "f.content_id < @d_cid::text") {
			t.Fatalf("positive cursor does not need unscored content_id cursor filter:\n%s", sqlPos)
		}
		sqlNeg := s.interactionPageSQL(q, o, cursor{Sort: discovery.SortTopRated, Value: "-0.1", ID: "c1"})
		if strings.Contains(sqlNeg, "UNION ALL") || strings.Contains(sqlNeg, "0::float8 AS sk") {
			t.Fatalf("negative cursor must omit unscored zero branch:\n%s", sqlNeg)
		}
	})

	t.Run("most_favorited_single_kind_and_zero_cursor", func(t *testing.T) {
		o, err := s.parseSort(context.Background(), discovery.SortMostFavorited, Filter{Kind: "article"})
		if err != nil {
			t.Fatalf("parseSort: %v", err)
		}
		sql := s.interactionPageSQL(q, o, cursor{Sort: discovery.SortMostFavorited, Value: "5", ID: "c1"})
		for _, want := range []string{
			`counts.tenant_id = @d_tenant AND counts.content_kind = @d_kind AND counts.content_version_id IS NULL AND counts.favorites > 0`,
			`ORDER BY ((counts.favorites)::bigint) DESC, counts.content_id DESC LIMIT @d_scan_limit`,
			`AND (((counts.favorites)::bigint), counts.content_id) < (@d_cv::bigint, @d_cid::text)`,
			`UNION ALL`,
			`0::bigint AS sk`,
		} {
			if !strings.Contains(sql, want) {
				t.Fatalf("missing %q in SQL:\n%s", want, sql)
			}
		}

		// Once paging zero-favorite items, skip the favorites > 0 branch completely.
		sqlZero := s.interactionPageSQL(q, o, cursor{Sort: discovery.SortMostFavorited, Value: "0", ID: "c1"})
		if strings.Contains(sqlZero, "UNION ALL") || strings.Contains(sqlZero, "FROM \"contentkit\".\"content_interaction_counts\" counts\n") {
			t.Fatalf("zero cursor on most_favorited must omit scored branch:\n%s", sqlZero)
		}
		if !strings.Contains(sqlZero, "AND f.content_id < @d_cid::text") {
			t.Fatalf("zero cursor on most_favorited must use sargable content_id seek:\n%s", sqlZero)
		}

		sqlNeg := s.interactionPageSQL(q, o, cursor{Sort: discovery.SortMostFavorited, Value: "-1", ID: "c1"})
		if !strings.Contains(sqlNeg, "WHERE false") {
			t.Fatalf("negative cursor on most_favorited must short-circuit empty:\n%s", sqlNeg)
		}
	})

	t.Run("migration_0005_defines_aligned_indexes", func(t *testing.T) {
		raw, err := fs.ReadFile(migrations.Postgres, "0005_interaction_sort_indexes.up.sql")
		if err != nil {
			t.Fatalf("read 0005 migration: %v", err)
		}
		sql := string(raw)
		for _, want := range []string{
			"content_interaction_counts_top_rated_kind_idx",
			"content_interaction_counts_top_rated_tenant_idx",
			"content_interaction_counts_favorites_kind_idx",
			"content_interaction_counts_favorites_tenant_idx",
			"content_facets_kind_content_id_idx",
			"WHERE (content_version_id IS NULL AND (likes + dislikes) > 0)",
			"WHERE (content_version_id IS NULL AND favorites > 0)",
		} {
			if !strings.Contains(sql, want) {
				t.Fatalf("missing %q in 0005 migration", want)
			}
		}
	})
}

func TestSitemapEntitiesSingleEntityJoin(t *testing.T) {
	s := newPlanTestService()
	sql := s.sitemapEntitiesSQL("NOT f.deleted")
	if got := strings.Count(sql, s.t.entities); got != 1 {
		t.Fatalf("expected single content_entities join in SitemapEntities, got %d:\n%s", got, sql)
	}
	if strings.Contains(sql, "EXISTS") {
		t.Fatalf("SitemapEntities must not use correlated EXISTS:\n%s", sql)
	}
	if !strings.Contains(sql, "GROUP BY g.id, g.slug, g.updated_at") {
		t.Fatalf("expected entity columns carried through CTE:\n%s", sql)
	}
}

func TestReactionProbesAlignWithIndexes(t *testing.T) {
	s := newPlanTestService()
	member := uuid.MustParse("22222222-2222-4222-8222-222222222222")
	anon, ok := subject.Anonymous(s.app(), "33333333-3333-4333-8333-333333333333")
	if !ok || !subject.IsAnonymous(anon) {
		t.Fatalf("expected anonymous subject, got %s", anon)
	}

	t.Run("continue_member_with_kind", func(t *testing.T) {
		sql, args := s.continueSQL(member, "gallery", 25, 0)
		for _, want := range []string{
			"AND c.kind = $6",
			"x.content_kind = c.kind AND x.content_id = c.id AND x.user_id = $7 AND x.value < 0",
			"LIMIT $8 OFFSET $9",
		} {
			if !strings.Contains(sql, want) {
				t.Fatalf("missing %q in continueSQL:\n%s", want, sql)
			}
		}
		if strings.Contains(sql, " OR ") {
			t.Fatalf("continueSQL must not use OR predicates:\n%s", sql)
		}
		if len(args) != 9 {
			t.Fatalf("expected 9 args, got %d", len(args))
		}
	})

	t.Run("continue_anonymous_without_kind", func(t *testing.T) {
		sql, args := s.continueSQL(anon, "", 25, 10)
		for _, want := range []string{
			"x.content_kind = c.kind AND x.content_id = c.id AND x.anonymous_subject = $3 AND x.value < 0",
			"LIMIT $6 OFFSET $7",
		} {
			if !strings.Contains(sql, want) {
				t.Fatalf("missing %q in continueSQL:\n%s", want, sql)
			}
		}
		if strings.Contains(sql, "c.kind =") || strings.Contains(sql, "x.user_id") {
			t.Fatalf("unexpected kind or user_id filter:\n%s", sql)
		}
		if len(args) != 7 {
			t.Fatalf("expected 7 args, got %d", len(args))
		}
	})

	t.Run("topReads_with_and_without_kinds", func(t *testing.T) {
		sqlAll, argsAll := s.topReadsSQL(member, nil, 5)
		if strings.Contains(sqlAll, "cardinality(") || strings.Contains(sqlAll, "c.kind = ANY") {
			t.Fatalf("topReads without kinds must omit kind filter:\n%s", sqlAll)
		}
		if !strings.Contains(sqlAll, "x.content_kind = c.kind AND x.content_id = c.id AND x.user_id = $5 AND x.value < 0") {
			t.Fatalf("topReads must align reaction probe with index:\n%s", sqlAll)
		}
		if len(argsAll) != 6 {
			t.Fatalf("expected 6 args, got %d", len(argsAll))
		}

		sqlKind, argsKind := s.topReadsSQL(member, []string{"gallery"}, 5)
		if !strings.Contains(sqlKind, "AND c.kind = ANY($5)") || !strings.Contains(sqlKind, "x.user_id = $6") {
			t.Fatalf("topReads with kinds must bind kind and user_id cleanly:\n%s", sqlKind)
		}
		if len(argsKind) != 7 {
			t.Fatalf("expected 7 args, got %d", len(argsKind))
		}
	})

	t.Run("viewStates_member_and_anonymous", func(t *testing.T) {
		sqlMem, argsMem := s.viewStatesSQL(member, []string{"c1"})
		if !strings.Contains(sqlMem, "x.content_kind = c.kind AND x.content_id = c.id AND x.user_id = $5 AND x.value < 0") || len(argsMem) != 6 {
			t.Fatalf("unexpected member viewStatesSQL (%d args):\n%s", len(argsMem), sqlMem)
		}
		sqlAnon, argsAnon := s.viewStatesSQL(anon, []string{"c1"})
		if !strings.Contains(sqlAnon, "x.content_kind = c.kind AND x.content_id = c.id AND x.anonymous_subject = $3 AND x.value < 0") || len(argsAnon) != 5 {
			t.Fatalf("unexpected anonymous viewStatesSQL (%d args):\n%s", len(argsAnon), sqlAnon)
		}
	})
}
