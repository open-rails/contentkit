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

	// Verify 0008 indexes exist in the migrated schema.
	for _, idx := range []string{
		"content_entities_kind_scope_slug_idx",
		"content_facets_published_order_live_idx",
		"content_facets_oldest_order_live_idx",
		"content_comments_toplevel_all_lang_idx",
		"content_comments_toplevel_version_all_lang_idx",
		"content_interaction_counts_content_favorites_idx",
		"content_interaction_counts_content_best_idx",
	} {
		var found bool
		if err := writePool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_indexes WHERE schemaname = $1 AND indexname = $2)`, schema, idx).Scan(&found); err != nil {
			t.Fatalf("check index %s: %v", idx, err)
		}
		if !found {
			t.Fatalf("expected index %s from migration 0008", idx)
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
		if _, err := writePool.Exec(ctx, `INSERT INTO `+qs+`.content_versions (tenant_id, id, content_id, position, state, languages, released, access, released_access) VALUES ($1,$2,$3,0,'ready',ARRAY['en'],true,'{"level":"public"}','{"level":"public"}')`, appID.String(), vid, id); err != nil {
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
	if _, err := writePool.Exec(ctx, `INSERT INTO `+qs+`.content_interaction_counts (tenant_id, content_kind, content_id, content_version_id, likes, dislikes, favorites) VALUES ($1,'gallery',$2,NULL,5,1,10), ($1,'gallery',$3,NULL,20,0,50)`, appID.String(), ids[0], ids[1]); err != nil {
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
	resp, err = http.Get(ts.URL + "/api/v1/comments?content_kind=gallery&content_id=" + ids[0])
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

func (readTestAuthz) ResolveActor(_ context.Context, _ Scope, v auth.Verified) (string, error) {
	if v == nil {
		return "", nil
	}
	return v.Identity().Subject, nil
}

func (readTestAuthz) Authorize(_ context.Context, _ Scope, _ auth.Verified, _ PermissionTarget) (bool, error) {
	return false, nil
}
