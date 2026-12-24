package discoverystore

import (
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/contentkit/access"
	discovery "github.com/open-rails/contentkit/discovery"
	entitlement "github.com/open-rails/contentkit/internal/entitlement"
	"github.com/open-rails/contentkit/kinds"
)

func TestReleaseDatesTimeZoneAliasesAndFallbackPostgres(t *testing.T) {
	pool, schema := openDiscoveryTestPG(t)
	qs := pgx.Identifier{schema}.Sanitize()
	tenant := uuid.MustParse("22222222-2222-7222-8222-222222222222")
	nowTime := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	nowFn := func() time.Time { return nowTime }

	cfg := kinds.Config{
		Languages: []string{"en"},
		Tiers:     []string{"gold"},
		Kinds: map[string]kinds.Kind{
			"article": {
				Route:        "articles",
				Presentation: "post",
				Versions:     kinds.VersionRules{Languages: "many"},
				TitlePolicy:  kinds.TitleLocalized,
			},
		},
	}

	const (
		c1 = "00000000-0000-7000-8000-000000000011"
		c2 = "00000000-0000-7000-8000-000000000012"
		c3 = "00000000-0000-7000-8000-000000000013"
		v1 = "00000000-0000-7000-8000-000000000111"
		v2 = "00000000-0000-7000-8000-000000000112"
		v3 = "00000000-0000-7000-8000-000000000113"
	)

	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(t.Context(), sql, args...); err != nil {
			t.Fatalf("exec failed: %v\nSQL: %s", err, sql)
		}
	}

	// Timestamps chosen to cross calendar-day boundaries between UTC+05:30
	// (Asia/Kolkata) and UTC+05:45 (Asia/Kathmandu), and between UTC+07:00
	// (Asia/Ho_Chi_Minh) and UTC+02:00 (Europe/Kyiv):
	// - c1: 2026-01-01T18:20:00Z -> Kolkata 2026-01-01 23:50, Kathmandu 2026-01-02 00:05, Ho_Chi_Minh 2026-01-02 01:20, Kyiv 2026-01-01 20:20
	// - c2: 2026-01-01T17:30:00Z -> Kolkata 2026-01-01 23:00, Kathmandu 2026-01-01 23:15, Ho_Chi_Minh 2026-01-02 00:30, Kyiv 2026-01-01 19:30
	// - c3: 2026-02-15T12:00:00Z -> 2026-02-15 in all four zones (locked tier)
	exec(fmt.Sprintf(`INSERT INTO %s.content_items (tenant_id, id, kind, state, published, published_at, access) VALUES
  ($1, $2, 'article', 'published', true, '2026-01-01T18:20:00Z', '{"level":"public"}'),
  ($1, $3, 'article', 'published', true, '2026-01-01T17:30:00Z', '{"level":"public"}'),
  ($1, $4, 'article', 'published', true, '2026-02-15T12:00:00Z', '{"level":"tier","tiers":["gold"]}')`, qs), tenant.String(), c1, c2, c3)
	exec(fmt.Sprintf(`INSERT INTO %s.content_versions (tenant_id, id, content_id, position, languages, state, published, released, access, released_access, published_at) VALUES
  ($1, $5, $2, 0, ARRAY['en'], 'published', true, true, '{"level":"public"}', '{"level":"public"}', '2026-01-01T18:20:00Z'),
  ($1, $6, $3, 0, ARRAY['en'], 'published', true, true, '{"level":"public"}', '{"level":"public"}', '2026-01-01T17:30:00Z'),
  ($1, $7, $4, 0, ARRAY['en'], 'published', true, true, '{"level":"tier","tiers":["gold"]}', '{"level":"tier","tiers":["gold"]}', '2026-02-15T12:00:00Z')`, qs), tenant.String(), c1, c2, c3, v1, v2, v3)
	exec(fmt.Sprintf(`INSERT INTO %s.content_facets (tenant_id, content_id, version_id, kind, released, live_from, deleted, languages, access_level, access_tiers, access_releases, entity_ids, position, published_at) VALUES
  ($1, $2, $5, 'article', true, '2026-01-01T18:20:00Z', false, ARRAY['en'], 'public', '{}', '[]', '{}', 0, '2026-01-01T18:20:00Z'),
  ($1, $3, $6, 'article', true, '2026-01-01T17:30:00Z', false, ARRAY['en'], 'public', '{}', '[]', '{}', 0, '2026-01-01T17:30:00Z'),
  ($1, $4, $7, 'article', true, '2026-02-15T12:00:00Z', false, ARRAY['en'], 'tier', ARRAY['gold'], '[]', '{}', 0, '2026-02-15T12:00:00Z')`, qs), tenant.String(), c1, c2, c3, v1, v2, v3)

	svc := newTestDiscoveryHarness(t, pool, schema, tenant, cfg, pgSummaryAuth{}, pgSummaryBilling{}, nowFn)
	reader := discovery.Reader{Actor: access.Actor{Anonymous: true}, Mode: access.Lock}

	t.Run("legacy aliases succeed and match canonical zones", func(t *testing.T) {
		cases := []struct {
			alias     string
			canonical string
			wantDays  []discovery.DateCount
		}{
			{
				alias:     "Asia/Calcutta",
				canonical: "Asia/Kolkata",
				wantDays: []discovery.DateCount{
					{Date: "2026-02-15", Count: 1, Free: 0},
					{Date: "2026-01-01", Count: 2, Free: 2},
				},
			},
			{
				alias:     "Asia/Katmandu",
				canonical: "Asia/Kathmandu",
				wantDays: []discovery.DateCount{
					{Date: "2026-02-15", Count: 1, Free: 0},
					{Date: "2026-01-02", Count: 1, Free: 1},
					{Date: "2026-01-01", Count: 1, Free: 1},
				},
			},
			{
				alias:     "Asia/Saigon",
				canonical: "Asia/Ho_Chi_Minh",
				wantDays: []discovery.DateCount{
					{Date: "2026-02-15", Count: 1, Free: 0},
					{Date: "2026-01-02", Count: 2, Free: 2},
				},
			},
			{
				alias:     "Europe/Kiev",
				canonical: "Europe/Kyiv",
				wantDays: []discovery.DateCount{
					{Date: "2026-02-15", Count: 1, Free: 0},
					{Date: "2026-01-01", Count: 2, Free: 2},
				},
			},
		}

		for _, tc := range cases {
			gotAlias, err := svc.ReleaseDates(t.Context(), ReleaseDatesOptions{
				Reader: reader,
				Filter: Filter{Kind: "article", TimeZone: tc.alias},
				By:     "day",
			})
			if err != nil {
				t.Fatalf("ReleaseDates(%q): %v", tc.alias, err)
			}
			if !reflect.DeepEqual(gotAlias.Dates, tc.wantDays) {
				t.Fatalf("ReleaseDates(%q) = %+v, want %+v", tc.alias, gotAlias.Dates, tc.wantDays)
			}
			gotCanonical, err := svc.ReleaseDates(t.Context(), ReleaseDatesOptions{
				Reader: reader,
				Filter: Filter{Kind: "article", TimeZone: tc.canonical},
				By:     "day",
			})
			if err != nil {
				t.Fatalf("ReleaseDates(%q): %v", tc.canonical, err)
			}
			if !reflect.DeepEqual(gotAlias, gotCanonical) {
				t.Fatalf("ReleaseDates(%q) != ReleaseDates(%q): %+v vs %+v", tc.alias, tc.canonical, gotAlias, gotCanonical)
			}

			gotMonths, err := svc.ReleaseDates(t.Context(), ReleaseDatesOptions{
				Reader: reader,
				Filter: Filter{Kind: "article", TimeZone: tc.alias},
				By:     "month",
			})
			if err != nil {
				t.Fatalf("ReleaseDates(%q, month): %v", tc.alias, err)
			}
			wantMonths := []discovery.DateCount{
				{Date: "2026-02", Count: 1, Free: 0},
				{Date: "2026-01", Count: 2, Free: 2},
			}
			if !reflect.DeepEqual(gotMonths.Dates, wantMonths) {
				t.Fatalf("ReleaseDates(%q, month) = %+v, want %+v", tc.alias, gotMonths.Dates, wantMonths)
			}
		}
	})

	t.Run("SQLSTATE 22023 falls back to Go-side date bucketing", func(t *testing.T) {
		// Verify Postgres genuinely rejects this zone name with SQLSTATE 22023.
		const unknownTZ = "Invalid/Unrecognized_By_Postgres"
		var probe time.Time
		probeErr := pool.QueryRow(t.Context(), `SELECT '2026-01-01T00:00:00Z'::timestamptz AT TIME ZONE $1::text`, unknownTZ).Scan(&probe)
		if !isInvalidParameterValue(probeErr) {
			t.Fatalf("expected Postgres SQLSTATE 22023 for %q, got %v", unknownTZ, probeErr)
		}

		ctx := entitlement.WithMemo(t.Context())
		q, err := svc.compile(ctx, reader, Filter{Kind: "article", TimeZone: "Asia/Kathmandu"})
		if err != nil {
			t.Fatalf("compile: %v", err)
		}
		// Keep Kathmandu's exact +05:45 offset, but give q.loc a name Postgres rejects.
		q.loc = time.FixedZone(unknownTZ, 5*3600+45*60)

		gotDays, err := svc.sqlReleaseDates(ctx, q, "day", time.DateOnly, "YYYY-MM-DD", "", 60)
		if err != nil {
			t.Fatalf("sqlReleaseDates fallback (day): %v", err)
		}
		wantDays := []discovery.DateCount{
			{Date: "2026-02-15", Count: 1, Free: 0},
			{Date: "2026-01-02", Count: 1, Free: 1},
			{Date: "2026-01-01", Count: 1, Free: 1},
		}
		if !reflect.DeepEqual(gotDays, wantDays) {
			t.Fatalf("sqlReleaseDates fallback (day) = %+v, want %+v", gotDays, wantDays)
		}

		gotPaged, err := svc.sqlReleaseDates(ctx, q, "day", time.DateOnly, "YYYY-MM-DD", "2026-02-15", 60)
		if err != nil {
			t.Fatalf("sqlReleaseDates fallback (cursor): %v", err)
		}
		wantPaged := []discovery.DateCount{
			{Date: "2026-01-02", Count: 1, Free: 1},
			{Date: "2026-01-01", Count: 1, Free: 1},
		}
		if !reflect.DeepEqual(gotPaged, wantPaged) {
			t.Fatalf("sqlReleaseDates fallback (cursor) = %+v, want %+v", gotPaged, wantPaged)
		}

		gotMonths, err := svc.sqlReleaseDates(ctx, q, "month", "2006-01", "YYYY-MM", "", 60)
		if err != nil {
			t.Fatalf("sqlReleaseDates fallback (month): %v", err)
		}
		wantMonths := []discovery.DateCount{
			{Date: "2026-02", Count: 1, Free: 0},
			{Date: "2026-01", Count: 2, Free: 2},
		}
		if !reflect.DeepEqual(gotMonths, wantMonths) {
			t.Fatalf("sqlReleaseDates fallback (month) = %+v, want %+v", gotMonths, wantMonths)
		}
	})
}
