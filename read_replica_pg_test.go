package contentkit

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/open-rails/authkit/auth"
	"github.com/open-rails/contentkit/catalog"
	"github.com/open-rails/contentkit/content"
	"github.com/open-rails/contentkit/discovery"
	"github.com/open-rails/contentkit/kinds"
)

func TestPostgresReadPoolAndDiscoveryCountsPagination(t *testing.T) {
	dsn := os.Getenv("CONTENTKIT_TEST_URL")
	if dsn == "" {
		t.Skip("CONTENTKIT_TEST_URL is required for Postgres read-replica and counts-index tests")
	}
	ctx := t.Context()
	writePool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("connect write postgres: %v", err)
	}
	t.Cleanup(writePool.Close)

	readCfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatalf("parse read config: %v", err)
	}
	// Force read-only transactions on PostgresRead so any accidental write
	// routed through the read pool fails immediately with SQLSTATE 25006.
	readCfg.ConnConfig.RuntimeParams["default_transaction_read_only"] = "on"
	var readQueries int
	readCfg.ConnConfig.Tracer = &readCountTracer{count: &readQueries}
	readPool, err := pgxpool.NewWithConfig(ctx, readCfg)
	if err != nil {
		t.Fatalf("connect read postgres: %v", err)
	}
	t.Cleanup(readPool.Close)

	schema := "ck_it_ro_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	accountSchema := schema + "_acct"
	riverSchema := schema + "_river"
	t.Cleanup(func() {
		cleanCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		for _, s := range []string{schema, accountSchema, riverSchema} {
			_, _ = writePool.Exec(cleanCtx, `DROP SCHEMA IF EXISTS `+pgx.Identifier{s}.Sanitize()+` CASCADE`)
		}
	})

	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	scope := Scope{TenantID: NewTenantID(), AppID: NewAppID()}
	appID := scope.AppID
	cfg := Config{
		Scope:    &scope,
		Database: DatabaseConfig{Schema: schema, RiverSchema: riverSchema},
		Accounts: &AccountsConfig{Schema: accountSchema},
		Content: kinds.Config{
			Languages: []string{"en"},
			Kinds: map[string]kinds.Kind{
				"gallery": {
					Route:        "g",
					Presentation: "reader",
					Entities:     []string{"tag"},
					Versions:     kinds.VersionRules{Languages: "one"},
				},
				"blog": {
					Route:        "b",
					Presentation: "post",
					Entities:     []string{"tag"},
					Versions:     kinds.VersionRules{Languages: "one"},
				},
			},
			EntityKinds: map[string]kinds.EntityKind{
				"tag": {Route: "tag", MembershipScopes: []kinds.MembershipScope{kinds.ContentScope, kinds.VersionScope}},
			},
		},
	}

	eng, err := New(ctx, cfg, Deps{
		Postgres:      writePool,
		PostgresRead:  readPool,
		Auth:          exportTestAuth{},
		Authorization: readTestAuthz{},
		Clock:         func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("contentkit.New: %v", err)
	}
	t.Cleanup(func() { _ = eng.Close(context.Background()) })

	// Verify 0008 and 0010 indexes exist in the migrated schema.
	for _, idx := range []string{
		"content_entities_kind_scope_slug_idx",
		"content_facets_published_order_live_idx",
		"content_facets_oldest_order_live_idx",
		"content_comments_toplevel_all_lang_idx",
		"content_comments_toplevel_version_all_lang_idx",
		"content_interaction_counts_content_favorites_idx",
		"content_interaction_counts_content_best_idx",
		"content_interaction_counts_all_favorites_idx",
		"content_interaction_counts_all_best_idx",
	} {
		var found bool
		if err := writePool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_indexes WHERE schemaname = $1 AND indexname = $2)`, schema, idx).Scan(&found); err != nil {
			t.Fatalf("check index %s: %v", idx, err)
		}
		if !found {
			t.Fatalf("expected index %s from migration 0008/0010", idx)
		}
	}

	// Seed 4 published galleries directly via primary writePool: 2 with favorites/ratings, 2 with zero counts.
	ids := []string{
		"01970000-0000-7000-8000-000000000001",
		"01970000-0000-7000-8000-000000000002",
		"01970000-0000-7000-8000-000000000003",
		"01970000-0000-7000-8000-000000000004",
	}
	qs := pgx.Identifier{schema}.Sanitize()
	for i, id := range ids {
		vid := "01970000-0000-7000-9000-00000000000" + string(rune('1'+i))
		pub := now.Add(-time.Duration(i) * time.Hour)
		if _, err := writePool.Exec(ctx, `INSERT INTO `+qs+`.content_items (tenant_id, id, kind, state, published, published_at, first_published_at, access) VALUES ($1,$2,'gallery','published',true,$3,$3,'{"level":"public"}')`, appID.String(), id, pub); err != nil {
			t.Fatalf("insert item %s: %v", id, err)
		}
		if _, err := writePool.Exec(ctx, `INSERT INTO `+qs+`.content_versions (tenant_id, id, content_id, position, state, languages, released, access, released_access) VALUES ($1,$2,$3,0,'published',ARRAY['en'],true,'{"level":"public"}','{"level":"public"}')`, appID.String(), vid, id); err != nil {
			t.Fatalf("insert version %s: %v", vid, err)
		}
		if _, err := writePool.Exec(ctx, `INSERT INTO `+qs+`.content_version_text (tenant_id, version_id, language, title, slug, sort_key) VALUES ($1,$2,'en',$3,$4,$4)`, appID.String(), vid, "Title "+id[len(id)-1:], "slug-"+id[len(id)-1:]); err != nil {
			t.Fatalf("insert version text %s: %v", vid, err)
		}
		if _, err := writePool.Exec(ctx, `INSERT INTO `+qs+`.content_facets (tenant_id, version_id, content_id, kind, position, released, deleted, languages, published_at, access_level, sort_key, original_sort_key) VALUES ($1,$2,$3,'gallery',0,true,false,ARRAY['en'],$4,'public',$5,$5)`, appID.String(), vid, id, pub, "slug-"+id[len(id)-1:]); err != nil {
			t.Fatalf("insert facet %s: %v", vid, err)
		}
	}
	// Item 2 has 50 favorites + 20 likes/0 dislikes; item 1 has 10 favorites + 5 likes/1 dislike;
	// items 3 & 4 have zero counts (and item 4 sorts before item 3 in content_id DESC).
	// Also seed a cross-kind blog item with 25 favorites + 12 likes/0 dislikes and a comment
	// count row with 999 likes to verify cross-kind pageByCounts interleaves kinds and ignores comments.
	blogID := "01970000-0000-7000-8000-000000000005"
	blogVID := "01970000-0000-7000-9000-000000000005"
	blogPub := now.Add(-5 * time.Hour)
	if _, err := writePool.Exec(ctx, `INSERT INTO `+qs+`.content_items (tenant_id, id, kind, state, published, published_at, first_published_at, access) VALUES ($1,$2,'blog','published',true,$3,$3,'{"level":"public"}')`, appID.String(), blogID, blogPub); err != nil {
		t.Fatalf("insert blog item: %v", err)
	}
	if _, err := writePool.Exec(ctx, `INSERT INTO `+qs+`.content_versions (tenant_id, id, content_id, position, state, languages, released, access, released_access) VALUES ($1,$2,$3,0,'published',ARRAY['en'],true,'{"level":"public"}','{"level":"public"}')`, appID.String(), blogVID, blogID); err != nil {
		t.Fatalf("insert blog version: %v", err)
	}
	if _, err := writePool.Exec(ctx, `INSERT INTO `+qs+`.content_version_text (tenant_id, version_id, language, title, slug, sort_key) VALUES ($1,$2,'en','Blog 5','blog-5','blog-5')`, appID.String(), blogVID); err != nil {
		t.Fatalf("insert blog version text: %v", err)
	}
	if _, err := writePool.Exec(ctx, `INSERT INTO `+qs+`.content_facets (tenant_id, version_id, content_id, kind, position, released, deleted, languages, published_at, access_level, sort_key, original_sort_key) VALUES ($1,$2,$3,'blog',0,true,false,ARRAY['en'],$4,'public','blog-5','blog-5')`, appID.String(), blogVID, blogID, blogPub); err != nil {
		t.Fatalf("insert blog facet: %v", err)
	}
	if _, err := writePool.Exec(ctx, `INSERT INTO `+qs+`.content_interaction_counts (tenant_id, content_kind, content_id, content_version_id, likes, dislikes, favorites) VALUES ($1,'gallery',$2,NULL,5,1,10), ($1,'gallery',$3,NULL,20,0,50), ($1,'blog',$4,NULL,12,0,25), ($1,'comment','01970000-0000-7000-8000-000000000099',NULL,999,0,999)`, appID.String(), ids[0], ids[1], blogID); err != nil {
		t.Fatalf("insert counts: %v", err)
	}

	routes, err := eng.Routes(Routes{Prefix: "/api", Groups: DiscoveryRoutes | ContentRoutes | EntityRoutes | CodeRoutes})
	if err != nil {
		t.Fatalf("Routes: %v", err)
	}
	mux := http.NewServeMux()
	for _, r := range routes {
		mux.Handle(r.Path, r.Handler)
	}
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)

	// 1. Public discovery read must hit readPool and return exact most_favorited order across cursor pages.
	readQueries = 0
	var gotOrder []string
	cursor := ""
	for range 3 {
		u := ts.URL + "/api/v1/contents?kind=gallery&sort=most_favorited&limit=2"
		if cursor != "" {
			u += "&cursor=" + cursor
		}
		resp, err := http.Get(u)
		if err != nil {
			t.Fatalf("GET contents: %v", err)
		}
		var page discovery.ContentPage
		if err := json.NewDecoder(resp.Body).Decode(&page); err != nil {
			_ = resp.Body.Close()
			t.Fatalf("decode page: %v", err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s status = %d", u, resp.StatusCode)
		}
		for _, c := range page.Contents {
			gotOrder = append(gotOrder, c.ID)
		}
		cursor = page.NextCursor
		if cursor == "" {
			break
		}
	}
	wantOrder := []string{ids[1], ids[0], ids[3], ids[2]}
	if strings.Join(gotOrder, ",") != strings.Join(wantOrder, ",") {
		t.Fatalf("most_favorited cursor order = %v, want %v", gotOrder, wantOrder)
	}
	if readQueries == 0 {
		t.Fatalf("expected public discovery reads to execute against Deps.PostgresRead")
	}

	// 2. top_rated order across cursor boundary (positive -> zero tail).
	var ratedOrder []string
	cursor = ""
	for range 3 {
		u := ts.URL + "/api/v1/contents?kind=gallery&sort=top_rated&limit=2"
		if cursor != "" {
			u += "&cursor=" + cursor
		}
		resp, err := http.Get(u)
		if err != nil {
			t.Fatalf("GET top_rated: %v", err)
		}
		var page discovery.ContentPage
		if err := json.NewDecoder(resp.Body).Decode(&page); err != nil {
			_ = resp.Body.Close()
			t.Fatalf("decode top_rated: %v", err)
		}
		_ = resp.Body.Close()
		for _, c := range page.Contents {
			ratedOrder = append(ratedOrder, c.ID)
		}
		cursor = page.NextCursor
		if cursor == "" {
			break
		}
	}
	if strings.Join(ratedOrder, ",") != strings.Join(wantOrder, ",") {
		t.Fatalf("top_rated cursor order = %v, want %v", ratedOrder, wantOrder)
	}

	// 2b. Cross-kind (omitting kind=) most_favorited and top_rated must use pageByCounts
	// with the 0010 partial indexes, interleaving gallery + blog and ignoring comment counts.
	wantCrossOrder := []string{ids[1], blogID, ids[0], ids[3], ids[2]}
	for _, sortName := range []string{"most_favorited", "top_rated"} {
		var crossOrder []string
		cursor = ""
		for range 4 {
			u := ts.URL + "/api/v1/contents?sort=" + sortName + "&limit=2"
			if cursor != "" {
				u += "&cursor=" + cursor
			}
			resp, err := http.Get(u)
			if err != nil {
				t.Fatalf("GET cross-kind %s: %v", sortName, err)
			}
			var page discovery.ContentPage
			if err := json.NewDecoder(resp.Body).Decode(&page); err != nil {
				_ = resp.Body.Close()
				t.Fatalf("decode cross-kind %s: %v", sortName, err)
			}
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("GET %s status = %d", u, resp.StatusCode)
			}
			for _, c := range page.Contents {
				crossOrder = append(crossOrder, c.ID)
			}
			cursor = page.NextCursor
			if cursor == "" {
				break
			}
		}
		if strings.Join(crossOrder, ",") != strings.Join(wantCrossOrder, ",") {
			t.Fatalf("cross-kind %s cursor order = %v, want %v", sortName, crossOrder, wantCrossOrder)
		}
	}

	// Verify Postgres can match both 0010 partial indexes for the cross-kind pageByCounts queries.
	tx, err := writePool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin explain tx: %v", err)
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `SET LOCAL enable_seqscan = off`); err != nil {
		t.Fatalf("set enable_seqscan: %v", err)
	}
	wilson := `(CASE WHEN (counts.likes + counts.dislikes) = 0 THEN 0::float8 ELSE (((counts.likes::numeric + 1.9208) / (counts.likes + counts.dislikes)::numeric)::float8 - 1.96::float8 * sqrt(((counts.likes::float8 * counts.dislikes::float8) / (counts.likes + counts.dislikes)::float8) + 0.9604::float8) / (counts.likes + counts.dislikes)::float8) / (1::numeric + 3.8416 / (counts.likes + counts.dislikes)::numeric)::float8 END)`
	for _, tc := range []struct {
		wantIdx string
		sql     string
	}{
		{
			wantIdx: "content_interaction_counts_all_favorites_idx",
			sql:     `EXPLAIN (FORMAT TEXT) SELECT counts.content_id FROM ` + qs + `.content_interaction_counts counts WHERE counts.tenant_id = $1 AND counts.content_version_id IS NULL AND counts.content_kind <> 'comment' AND counts.favorites > 0 ORDER BY (counts.favorites) DESC, counts.content_id DESC LIMIT 25`,
		},
		{
			wantIdx: "content_interaction_counts_all_best_idx",
			sql:     `EXPLAIN (FORMAT TEXT) SELECT counts.content_id FROM ` + qs + `.content_interaction_counts counts WHERE counts.tenant_id = $1 AND counts.content_version_id IS NULL AND counts.content_kind <> 'comment' AND (counts.likes + counts.dislikes) > 0 AND (` + wilson + `) > 0 ORDER BY (` + wilson + `) DESC, counts.content_id DESC LIMIT 25`,
		},
	} {
		rows, err := tx.Query(ctx, tc.sql, appID.String())
		if err != nil {
			t.Fatalf("explain %s: %v", tc.wantIdx, err)
		}
		var planLines []string
		for rows.Next() {
			var line string
			if err := rows.Scan(&line); err != nil {
				rows.Close()
				t.Fatalf("scan plan %s: %v", tc.wantIdx, err)
			}
			planLines = append(planLines, line)
		}
		rows.Close()
		plan := strings.Join(planLines, "\n")
		if !strings.Contains(plan, tc.wantIdx) {
			t.Fatalf("expected plan to use %s, got:\n%s", tc.wantIdx, plan)
		}
		if strings.Contains(plan, "Sort ") {
			t.Fatalf("expected streaming index scan without Sort for %s, got:\n%s", tc.wantIdx, plan)
		}
	}

	// 3. Totals and public catalog detail GET also route cleanly over read-only PostgresRead.
	readQueries = 0
	resp, err := http.Get(ts.URL + "/api/v1/catalog/totals")
	if err != nil {
		t.Fatalf("GET totals: %v", err)
	}
	var totals catalog.Totals
	if err := json.NewDecoder(resp.Body).Decode(&totals); err != nil {
		_ = resp.Body.Close()
		t.Fatalf("decode totals: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || totals.Kinds["gallery"].Public != 4 {
		t.Fatalf("unexpected totals response: status=%d totals=%+v", resp.StatusCode, totals)
	}
	if readQueries == 0 {
		t.Fatalf("expected catalog totals to query Deps.PostgresRead")
	}

	readQueries = 0
	resp, err = http.Get(ts.URL + "/api/v1/contents/" + ids[0] + "/comments")
	if err != nil {
		t.Fatalf("GET comments: %v", err)
	}
	var comments []content.Comment
	_ = json.NewDecoder(resp.Body).Decode(&comments)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET comments status = %d", resp.StatusCode)
	}
	if readQueries == 0 {
		t.Fatalf("expected public comments GET to query Deps.PostgresRead")
	}

	// 4. Anonymous /releases hits readPool once and serves repeat calls from the 30s cache.
	readQueries = 0
	for i := range 2 {
		resp, err := http.Get(ts.URL + "/api/v1/releases?days=2")
		if err != nil {
			t.Fatalf("GET releases #%d: %v", i, err)
		}
		var rel discovery.DailyReleases
		if err := json.NewDecoder(resp.Body).Decode(&rel); err != nil {
			_ = resp.Body.Close()
			t.Fatalf("decode releases #%d: %v", i, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK || len(rel.Days) != 2 {
			t.Fatalf("GET releases #%d status=%d days=%d", i, resp.StatusCode, len(rel.Days))
		}
		if i == 0 && readQueries == 0 {
			t.Fatalf("expected first /releases call to query Deps.PostgresRead")
		}
		if i == 0 {
			readQueries = 0
		} else if readQueries != 0 {
			// Domain/location policy caches + anonymous releases cache should avoid repeat discovery queries.
			t.Fatalf("expected second anonymous /releases call to hit cache (0 read queries, got %d)", readQueries)
		}
	}
}

type readCountTracer struct {
	count *int
}

func (t *readCountTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	*t.count++
	return ctx
}

func (t *readCountTracer) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

type readTestAuthz struct{}

func (readTestAuthz) ResolveScopedActor(_ context.Context, _ Scope, v auth.Verified) (ScopedActor, error) {
	if v == nil {
		return ScopedActor{}, nil
	}
	sub := v.Identity().Subject
	return ScopedActor{ActorID: sub, AccountID: sub}, nil
}

func (readTestAuthz) Authorize(_ context.Context, _ Scope, _ auth.Verified, _ PermissionTarget) (bool, error) {
	return false, nil
}
