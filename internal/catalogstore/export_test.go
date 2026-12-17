package catalogstore

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	catalog "github.com/open-rails/contentkit/catalog"
	contentstore "github.com/open-rails/contentkit/internal/contentstore"
	"github.com/open-rails/contentkit/kinds"
)

func TestValidateExportQuery(t *testing.T) {
	s := &Store{
		cfg: kinds.Config{
			Languages: []string{"en", "ja"},
			Kinds: map[string]kinds.Kind{
				"gallery": {Route: "galleries", Presentation: "reader", Versions: kinds.VersionRules{Languages: "one"}},
				"video":   {Route: "videos", Presentation: "player", Versions: kinds.VersionRules{Languages: "one"}},
			},
		},
	}

	limit, ks, err := s.validateExportQuery(ExportQuery{})
	if err != nil {
		t.Fatalf("default query failed: %v", err)
	}
	if limit != defaultExportLimit || len(ks) != 0 || ks == nil {
		t.Fatalf("default query = (%d, %#v), want (%d, [])", limit, ks, defaultExportLimit)
	}

	limit, ks, err = s.validateExportQuery(ExportQuery{
		Limit: 200,
		Kinds: []string{" video ", "gallery", "video"},
	})
	if err != nil {
		t.Fatalf("valid query failed: %v", err)
	}
	if limit != 200 || !slices.Equal(ks, []string{"gallery", "video"}) {
		t.Fatalf("valid query = (%d, %v), want (200, [gallery video])", limit, ks)
	}

	for _, tc := range []struct {
		name string
		q    ExportQuery
	}{
		{"negative limit", ExportQuery{Limit: -1}},
		{"limit above max", ExportQuery{Limit: maxExportLimit + 1}},
		{"unknown kind", ExportQuery{Kinds: []string{"article"}}},
		{"empty kind", ExportQuery{Kinds: []string{""}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, _, err := s.validateExportQuery(tc.q); err == nil {
				t.Fatalf("expected error for %+v", tc.q)
			}
		})
	}
}

func TestExportViewerDefaults(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	s := &Store{cfg: kinds.Config{Languages: []string{"en", "ja"}}}
	v := s.exportViewer(now)
	if !v.management || !v.staff || !v.staffWrite || !v.export {
		t.Fatalf("exportViewer flags: management=%v staff=%v staffWrite=%v export=%v", v.management, v.staff, v.staffWrite, v.export)
	}
	if v.language != "en" || !v.now.Equal(now) {
		t.Fatalf("exportViewer language=%q now=%v", v.language, v.now)
	}
	if len(v.policies) != 0 || !v.locations.Empty() || len(v.hidden) != 0 {
		t.Fatalf("exportViewer should bypass domain/location/hidden policies")
	}
}

func TestSortedUnique(t *testing.T) {
	if got := sortedUnique(nil); got == nil || len(got) != 0 {
		t.Fatalf("sortedUnique(nil) = %#v, want non-nil empty slice", got)
	}
	in := []string{"c", "a", "b", "a", "c"}
	got := sortedUnique(in)
	if !slices.Equal(got, []string{"a", "b", "c"}) {
		t.Fatalf("sortedUnique = %v, want [a b c]", got)
	}
	if !slices.Equal(in, []string{"c", "a", "b", "a", "c"}) {
		t.Fatalf("sortedUnique mutated input slice: %v", in)
	}
}

type fakeExportQuerier struct {
	calls int
	sql   string
	args  []any
	rows  pgx.Rows
	err   error
}

func (f *fakeExportQuerier) Query(_ context.Context, sql string, args ...any) (pgx.Rows, error) {
	f.calls++
	f.sql = sql
	f.args = args
	if f.err != nil {
		return nil, f.err
	}
	return f.rows, nil
}

func (f *fakeExportQuerier) QueryRow(context.Context, string, ...any) pgx.Row {
	panic("unexpected QueryRow call")
}

func (f *fakeExportQuerier) Exec(context.Context, string, ...any) (pgconn.CommandTag, error) {
	panic("unexpected Exec call")
}

type fakeExportRows struct {
	pgx.Rows
	data    [][]any
	idx     int
	scanErr error
	rowsErr error
	closed  bool
}

func (r *fakeExportRows) Close()     { r.closed = true }
func (r *fakeExportRows) Err() error { return r.rowsErr }

func (r *fakeExportRows) Next() bool {
	if r.closed || r.idx >= len(r.data) {
		return false
	}
	r.idx++
	return true
}

func (r *fakeExportRows) Scan(dest ...any) error {
	if r.scanErr != nil {
		return r.scanErr
	}
	row := r.data[r.idx-1]
	if len(dest) != len(row) {
		return fmt.Errorf("scan dest len %d != row len %d", len(dest), len(row))
	}
	for i := range dest {
		dv := reflect.ValueOf(dest[i])
		if dv.Kind() != reflect.Pointer || dv.IsNil() {
			return fmt.Errorf("dest[%d] is not a non-nil pointer", i)
		}
		dv.Elem().Set(reflect.ValueOf(row[i]))
	}
	return nil
}

func exportTestStore() *Store {
	return &Store{
		tenant: "tenant-1",
		t:      catalogTables("contentkit"),
		cfg: kinds.Config{
			Languages: []string{"en", "ja"},
			Kinds: map[string]kinds.Kind{
				"gallery": {Route: "galleries", Presentation: "reader", Versions: kinds.VersionRules{Languages: "one"}},
				"video":   {Route: "videos", Presentation: "player", Versions: kinds.VersionRules{Languages: "one"}},
			},
		},
	}
}

func TestValidateUpdatedCountsQuery(t *testing.T) {
	s := exportTestStore()
	ts := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

	limit, ks, afterID, err := s.validateUpdatedCountsQuery(UpdatedContentCountsQuery{})
	if err != nil {
		t.Fatalf("default query failed: %v", err)
	}
	if limit != defaultExportLimit || !slices.Equal(ks, []string{"gallery", "video"}) || afterID != "" {
		t.Fatalf("default query = (%d, %v, %q), want (%d, [gallery video], \"\")", limit, ks, afterID, defaultExportLimit)
	}

	limit, ks, afterID, err = s.validateUpdatedCountsQuery(UpdatedContentCountsQuery{
		Since:   ts,
		AfterID: "  item-1  ",
		Limit:   50,
		Kinds:   []string{" video ", "video"},
	})
	if err != nil {
		t.Fatalf("valid query failed: %v", err)
	}
	if limit != 50 || !slices.Equal(ks, []string{"video"}) || afterID != "item-1" {
		t.Fatalf("valid query = (%d, %v, %q), want (50, [video], \"item-1\")", limit, ks, afterID)
	}

	// Whitespace-only AfterID with zero Since is treated as empty.
	if _, _, afterID, err := s.validateUpdatedCountsQuery(UpdatedContentCountsQuery{AfterID: "   "}); err != nil || afterID != "" {
		t.Fatalf("whitespace AfterID = (%q, %v), want (\"\", nil)", afterID, err)
	}

	for _, tc := range []struct {
		name string
		q    UpdatedContentCountsQuery
	}{
		{"negative limit", UpdatedContentCountsQuery{Limit: -1}},
		{"limit above max", UpdatedContentCountsQuery{Limit: maxExportLimit + 1}},
		{"after_id without since", UpdatedContentCountsQuery{AfterID: "item-1"}},
		{"unknown kind", UpdatedContentCountsQuery{Kinds: []string{"comment"}}},
		{"empty kind", UpdatedContentCountsQuery{Kinds: []string{""}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, _, _, err := s.validateUpdatedCountsQuery(tc.q); err == nil {
				t.Fatalf("expected error for %+v", tc.q)
			}
		})
	}
}

func TestBuildUpdatedCountsSQL(t *testing.T) {
	s := exportTestStore()
	jst := time.FixedZone("JST", 9*60*60)
	ts := time.Date(2026, 12, 10, 21, 30, 0, 0, jst)
	wantRatingSQL := contentstore.RatingSQL("ic.likes", "ic.dislikes")

	t.Run("zero since omits updated_at filter", func(t *testing.T) {
		sqlText, args := s.buildUpdatedCountsSQL(UpdatedContentCountsQuery{}, 25, []string{"gallery", "video"}, "")
		if !strings.Contains(sqlText, wantRatingSQL) {
			t.Fatalf("SQL missing RatingSQL: %s", sqlText)
		}
		if !strings.Contains(sqlText, "ic.content_version_id IS NULL") || !strings.Contains(sqlText, "ic.content_kind = ANY($2::text[])") {
			t.Fatalf("SQL missing base filters: %s", sqlText)
		}
		if strings.Contains(sqlText, "ic.updated_at >=") || strings.Contains(sqlText, "(ic.updated_at, ic.content_id)") {
			t.Fatalf("SQL unexpectedly filtered updated_at for zero Since: %s", sqlText)
		}
		if len(args) != 3 || args[0] != "tenant-1" || !slices.Equal(args[1].([]string), []string{"gallery", "video"}) || args[2] != 26 {
			t.Fatalf("args = %#v", args)
		}
	})

	t.Run("since without after_id uses inclusive lower bound in UTC", func(t *testing.T) {
		sqlText, args := s.buildUpdatedCountsSQL(UpdatedContentCountsQuery{Since: ts}, 10, []string{"video"}, "")
		if !strings.Contains(sqlText, "ic.updated_at >= $3::timestamptz") {
			t.Fatalf("SQL missing inclusive since filter: %s", sqlText)
		}
		if len(args) != 4 || !args[2].(time.Time).Equal(ts.UTC()) || args[2].(time.Time).Location() != time.UTC || args[3] != 11 {
			t.Fatalf("args = %#v", args)
		}
	})

	t.Run("since with after_id uses tuple keyset predicate", func(t *testing.T) {
		sqlText, args := s.buildUpdatedCountsSQL(UpdatedContentCountsQuery{Since: ts, AfterID: "item-1"}, 10, []string{"video"}, "item-1")
		if !strings.Contains(sqlText, "(ic.updated_at, ic.content_id) > ($3::timestamptz, $4::text)") {
			t.Fatalf("SQL missing tuple keyset predicate: %s", sqlText)
		}
		if !strings.Contains(sqlText, "ORDER BY ic.updated_at ASC, ic.content_id ASC") {
			t.Fatalf("SQL missing deterministic ORDER BY: %s", sqlText)
		}
		if len(args) != 5 || !args[2].(time.Time).Equal(ts.UTC()) || args[3] != "item-1" || args[4] != 11 {
			t.Fatalf("args = %#v", args)
		}
	})
}

func TestFillExportCountsWith(t *testing.T) {
	s := exportTestStore()
	ctx := context.Background()

	t.Run("empty slice skips database", func(t *testing.T) {
		q := &fakeExportQuerier{}
		if err := s.fillExportCountsWith(ctx, q, nil); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if q.calls != 0 {
			t.Fatalf("calls = %d, want 0", q.calls)
		}
	})

	t.Run("hydrates matched items and defaults missing items to non-nil zeros", func(t *testing.T) {
		r1 := wilsonLowerBound(20, 2)
		rows := &fakeExportRows{data: [][]any{
			{"c1", 20, 2, 15, r1},
			{"c2", 0, 3, 1, -1e-17}, // negative float noise must clamp to 0
			{"c3", 0, 0, 0, math.NaN()},
		}}
		q := &fakeExportQuerier{rows: rows}
		items := []catalog.Content{
			{ID: "c1", Kind: "video"},
			{ID: "c2", Kind: "gallery"},
			{ID: "c3", Kind: "video"},
			{ID: "c4", Kind: "video"}, // no interaction_counts row
		}
		if err := s.fillExportCountsWith(ctx, q, items); err != nil {
			t.Fatalf("fillExportCountsWith: %v", err)
		}
		if q.calls != 1 || !rows.closed {
			t.Fatalf("calls=%d closed=%v, want 1/true", q.calls, rows.closed)
		}
		if !strings.Contains(q.sql, contentstore.RatingSQL("ic.likes", "ic.dislikes")) {
			t.Fatalf("SQL missing contentstore.RatingSQL: %s", q.sql)
		}
		if items[0].Counts == nil || items[0].Counts.Likes != 20 || items[0].Counts.Dislikes != 2 || items[0].Counts.Favorites != 15 || math.Abs(items[0].Counts.Rating-r1) > 1e-12 {
			t.Fatalf("c1 counts = %+v", items[0].Counts)
		}
		if items[1].Counts == nil || items[1].Counts.Likes != 0 || items[1].Counts.Dislikes != 3 || items[1].Counts.Favorites != 1 || items[1].Counts.Rating != 0 {
			t.Fatalf("c2 counts = %+v, want rating clamped to 0", items[1].Counts)
		}
		if items[2].Counts == nil || items[2].Counts.Rating != 0 {
			t.Fatalf("c3 counts = %+v, want NaN rating clamped to 0", items[2].Counts)
		}
		if items[3].Counts == nil || *items[3].Counts != (catalog.ContentCounts{}) {
			t.Fatalf("c4 counts = %+v, want non-nil zero ContentCounts", items[3].Counts)
		}
	})

	t.Run("error propagation", func(t *testing.T) {
		sentinel := errors.New("boom")
		items := []catalog.Content{{ID: "c1", Kind: "video"}}

		if err := s.fillExportCountsWith(ctx, &fakeExportQuerier{err: sentinel}, items); !errors.Is(err, sentinel) {
			t.Fatalf("query err = %v, want wrapped %v", err, sentinel)
		}
		scanRows := &fakeExportRows{data: [][]any{{"c1"}}, scanErr: sentinel}
		if err := s.fillExportCountsWith(ctx, &fakeExportQuerier{rows: scanRows}, items); !errors.Is(err, sentinel) || !scanRows.closed {
			t.Fatalf("scan err = %v closed=%v, want wrapped %v / true", err, scanRows.closed, sentinel)
		}
		iterRows := &fakeExportRows{rowsErr: sentinel}
		if err := s.fillExportCountsWith(ctx, &fakeExportQuerier{rows: iterRows}, items); !errors.Is(err, sentinel) || !iterRows.closed {
			t.Fatalf("rows err = %v closed=%v, want wrapped %v / true", err, iterRows.closed, sentinel)
		}
	})
}

func TestFillExportEntityNamesWith(t *testing.T) {
	s := exportTestStore()
	ctx := context.Background()

	t.Run("no entities skips database", func(t *testing.T) {
		q := &fakeExportQuerier{}
		items := []catalog.Content{{ID: "c1", Kind: "video"}}
		if err := s.fillExportEntityNamesWith(ctx, q, items); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if q.calls != 0 {
			t.Fatalf("calls = %d, want 0", q.calls)
		}
	})

	t.Run("batch loads canonical names across content and version entities without aliasing", func(t *testing.T) {
		rows := &fakeExportRows{data: [][]any{
			{"e1", "en", "Action"},
			{"e1", "ja", "アクション"},
			{"e2", "en", "Season One"},
			{"e2", "ja", "シーズン1"},
		}}
		q := &fakeExportQuerier{rows: rows}
		items := []catalog.Content{
			{
				ID: "c1",
				Entities: []catalog.EntitySummary{
					{ID: "e1", Kind: "tag", Slug: "action", Name: "Action"},
					{ID: "e3", Kind: "tag", Slug: "slug-only", Name: ""},
				},
				Versions: []catalog.Version{
					{
						ID: "v1",
						Entities: []catalog.EntitySummary{
							{ID: "e2", Kind: "season", Slug: "season-one", Name: "Season One"},
						},
					},
				},
			},
			{
				ID: "c2",
				Entities: []catalog.EntitySummary{
					{ID: "e1", Kind: "tag", Slug: "action", Name: "Action"},
				},
			},
		}
		if err := s.fillExportEntityNamesWith(ctx, q, items); err != nil {
			t.Fatalf("fillExportEntityNamesWith: %v", err)
		}
		if q.calls != 1 || !rows.closed {
			t.Fatalf("calls=%d closed=%v, want 1/true", q.calls, rows.closed)
		}
		if !strings.Contains(q.sql, "AND kind = 'name'") {
			t.Fatalf("SQL must filter canonical names (kind = 'name'): %s", q.sql)
		}
		if gotIDs := q.args[1].([]string); !slices.Equal(gotIDs, []string{"e1", "e3", "e2"}) {
			t.Fatalf("queried entity IDs = %v, want deduped [e1 e3 e2]", gotIDs)
		}

		wantE1 := map[string]string{"en": "Action", "ja": "アクション"}
		wantE2 := map[string]string{"en": "Season One", "ja": "シーズン1"}
		if !maps.Equal(items[0].Entities[0].Names, wantE1) || items[0].Entities[0].Name != "Action" {
			t.Fatalf("c1 e1 = %+v", items[0].Entities[0])
		}
		if items[0].Entities[1].Names != nil {
			t.Fatalf("slug-only entity e3 Names = %v, want nil", items[0].Entities[1].Names)
		}
		if !maps.Equal(items[0].Versions[0].Entities[0].Names, wantE2) {
			t.Fatalf("c1 v1 e2 = %+v", items[0].Versions[0].Entities[0])
		}
		if !maps.Equal(items[1].Entities[0].Names, wantE1) {
			t.Fatalf("c2 e1 = %+v", items[1].Entities[0])
		}

		// Mutating one item's Names map must not alias another item's Names map.
		items[0].Entities[0].Names["ja"] = "mutated"
		if items[1].Entities[0].Names["ja"] != "アクション" {
			t.Fatalf("shared entity Names map aliased across items: %+v", items[1].Entities[0].Names)
		}
	})

	t.Run("error propagation", func(t *testing.T) {
		sentinel := errors.New("db failure")
		items := []catalog.Content{{ID: "c1", Entities: []catalog.EntitySummary{{ID: "e1"}}}}
		if err := s.fillExportEntityNamesWith(ctx, &fakeExportQuerier{err: sentinel}, items); !errors.Is(err, sentinel) {
			t.Fatalf("query err = %v, want wrapped %v", err, sentinel)
		}
		scanRows := &fakeExportRows{data: [][]any{{"e1"}}, scanErr: sentinel}
		if err := s.fillExportEntityNamesWith(ctx, &fakeExportQuerier{rows: scanRows}, items); !errors.Is(err, sentinel) || !scanRows.closed {
			t.Fatalf("scan err = %v closed=%v", err, scanRows.closed)
		}
		iterRows := &fakeExportRows{rowsErr: sentinel}
		if err := s.fillExportEntityNamesWith(ctx, &fakeExportQuerier{rows: iterRows}, items); !errors.Is(err, sentinel) || !iterRows.closed {
			t.Fatalf("rows err = %v closed=%v", err, iterRows.closed)
		}
	})
}

func TestListUpdatedContentCountsSinceWith(t *testing.T) {
	s := exportTestStore()
	ctx := context.Background()
	jst := time.FixedZone("JST", 9*60*60)
	t1 := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	t2 := time.Date(2026, 12, 10, 21, 5, 0, 0, jst) // 12:05 UTC

	t.Run("empty result returns non-nil empty slice", func(t *testing.T) {
		q := &fakeExportQuerier{rows: &fakeExportRows{}}
		page, err := s.listUpdatedContentCountsSinceWith(ctx, q, UpdatedContentCountsQuery{Limit: 10})
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if page.Items == nil || len(page.Items) != 0 || page.HasMore || !page.NextSince.IsZero() || page.NextAfterID != "" {
			t.Fatalf("empty page = %+v", page)
		}
	})

	t.Run("hasMore trims overflow row and sets keyset cursor in UTC", func(t *testing.T) {
		rows := &fakeExportRows{data: [][]any{
			{"c1", "video", 10, 1, 5, wilsonLowerBound(10, 1), t1},
			{"c2", "gallery", 0, 2, 0, -1e-18, t2},
			{"c3", "video", 3, 0, 1, wilsonLowerBound(3, 0), t2},
		}}
		q := &fakeExportQuerier{rows: rows}
		page, err := s.listUpdatedContentCountsSinceWith(ctx, q, UpdatedContentCountsQuery{Since: t1, Limit: 2})
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if !rows.closed {
			t.Fatal("rows not closed")
		}
		if !page.HasMore || len(page.Items) != 2 {
			t.Fatalf("page = %+v, want HasMore=true and 2 items", page)
		}
		if page.Items[0].ContentID != "c1" || page.Items[1].ContentID != "c2" || page.Items[1].Rating != 0 {
			t.Fatalf("items = %+v", page.Items)
		}
		if !page.NextSince.Equal(t2.UTC()) || page.NextSince.Location() != time.UTC || page.NextAfterID != "c2" {
			t.Fatalf("next cursor = (%v, %q), want (%v UTC, c2)", page.NextSince, page.NextAfterID, t2.UTC())
		}
	})

	t.Run("final page leaves NextSince and NextAfterID empty", func(t *testing.T) {
		rows := &fakeExportRows{data: [][]any{
			{"c1", "video", 10, 1, 5, wilsonLowerBound(10, 1), t1},
			{"c2", "video", 3, 0, 1, wilsonLowerBound(3, 0), t2},
		}}
		q := &fakeExportQuerier{rows: rows}
		page, err := s.listUpdatedContentCountsSinceWith(ctx, q, UpdatedContentCountsQuery{Since: t1, Limit: 2})
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if page.HasMore || !page.NextSince.IsZero() || page.NextAfterID != "" || len(page.Items) != 2 {
			t.Fatalf("final page = %+v", page)
		}
	})

	t.Run("empty configured kinds skips database", func(t *testing.T) {
		emptyStore := &Store{tenant: "t", t: catalogTables("contentkit")}
		q := &fakeExportQuerier{}
		page, err := emptyStore.listUpdatedContentCountsSinceWith(ctx, q, UpdatedContentCountsQuery{})
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if q.calls != 0 || page.Items == nil || len(page.Items) != 0 {
			t.Fatalf("calls=%d page=%+v", q.calls, page)
		}
	})

	t.Run("error propagation", func(t *testing.T) {
		sentinel := errors.New("query failed")
		if _, err := s.listUpdatedContentCountsSinceWith(ctx, &fakeExportQuerier{err: sentinel}, UpdatedContentCountsQuery{}); !errors.Is(err, sentinel) {
			t.Fatalf("query err = %v, want %v", err, sentinel)
		}
		scanRows := &fakeExportRows{data: [][]any{{"c1"}}, scanErr: sentinel}
		if _, err := s.listUpdatedContentCountsSinceWith(ctx, &fakeExportQuerier{rows: scanRows}, UpdatedContentCountsQuery{}); !errors.Is(err, sentinel) || !scanRows.closed {
			t.Fatalf("scan err = %v closed=%v", err, scanRows.closed)
		}
		iterRows := &fakeExportRows{rowsErr: sentinel}
		if _, err := s.listUpdatedContentCountsSinceWith(ctx, &fakeExportQuerier{rows: iterRows}, UpdatedContentCountsQuery{}); !errors.Is(err, sentinel) || !iterRows.closed {
			t.Fatalf("rows err = %v closed=%v", err, iterRows.closed)
		}
	})
}

func TestWilsonLowerBound(t *testing.T) {
	for _, tc := range []struct {
		name            string
		likes, dislikes int
		want            float64
		tol             float64
	}{
		{"zero votes", 0, 0, 0, 0},
		{"only dislikes", 0, 10, 0, 0},
		{"negative inputs clamped", -1, 5, 0, 0},
		{"single like", 1, 0, 0.20654329147389294, 1e-12},
		{"five likes zero dislikes", 5, 0, 0.565508505247919, 1e-12},
		{"twenty likes two dislikes", 20, 2, 0.7218461934161422, 1e-12},
		{"hundred likes ten dislikes", 100, 10, 0.8407019514690315, 1e-12},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := wilsonLowerBound(tc.likes, tc.dislikes)
			if math.Abs(got-tc.want) > tc.tol {
				t.Fatalf("wilsonLowerBound(%d, %d) = %.16f, want %.16f", tc.likes, tc.dislikes, got, tc.want)
			}
		})
	}
	// Higher confidence at same ratio must score higher.
	if !(wilsonLowerBound(100, 10) > wilsonLowerBound(10, 1) && wilsonLowerBound(10, 1) > wilsonLowerBound(1, 0)) {
		t.Fatal("Wilson lower bound must rank higher-confidence samples above low-sample ties")
	}
}
