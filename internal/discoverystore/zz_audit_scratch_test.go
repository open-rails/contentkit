package discoverystore

import (
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/contentkit/access"
	discovery "github.com/open-rails/contentkit/discovery"
	entitlement "github.com/open-rails/contentkit/internal/entitlement"
	"github.com/open-rails/contentkit/kinds"
)

func TestZZScratch(t *testing.T) {
	pool, schema := openDiscoveryTestPG(t)
	tenant := uuid.New()
	now := time.Now()
	cfg := kinds.Config{Languages: []string{"en", "ja"}, Tiers: []string{"gold"},
		EntityKinds: map[string]kinds.EntityKind{"tag": {Route: "tags"}},
		Kinds:       map[string]kinds.Kind{"gallery": {Route: "galleries", Presentation: "reader", Versions: kinds.VersionRules{Languages: "many"}, Entities: []string{"tag"}}}}
	svc := newTestDiscoveryHarness(t, pool, schema, tenant, cfg, pgSummaryAuth{}, pgSummaryBilling{}, func() time.Time { return now })
	qs := pgx.Identifier{schema}.Sanitize()
	id := func(p, g string) string { return fmt.Sprintf(`('00000000-0000-7000-%s-'||lpad(to_hex(%s),12,'0'))`, p, g) }
	for _, s := range []string{
		`INSERT INTO @.content_entities (tenant_id,id,kind,slug) SELECT $1,` + id("9000", "g") + `,'tag','tag-'||g FROM generate_series(1,8000) g`,
		`INSERT INTO @.content_codes (tenant_id,code,content_kind,content_id,slug) SELECT $1,'A'||lpad(translate(to_hex(g),'abcdef','ABCDEF'),8,'0'),'tag',` + id("9000", "g") + `,'tag-'||g FROM generate_series(1,8000) g`,
		`INSERT INTO @.content_items (tenant_id,id,kind,state,published,published_at) SELECT $1,` + id("8000", "g") + `,'gallery','published',true,now()-g*interval '1 hour' FROM generate_series(1,50000) g`,
		`INSERT INTO @.content_codes (tenant_id,code,content_kind,content_id,slug) SELECT $1,'B'||lpad(translate(to_hex(g),'abcdef','ABCDEF'),8,'0'),'gallery',` + id("8000", "g") + `,'g-'||g FROM generate_series(1,50000) g`,
		`INSERT INTO @.content_versions (tenant_id,id,content_id,languages,state,published,released,access,released_access,published_at) SELECT $1,` + id("a000", "g") + `,` + id("8000", "g") + `,ARRAY['en'],'published',true,true,'{"level":"public"}','{"level":"public"}',now()-g*interval '1 hour' FROM generate_series(1,50000) g`,
		`INSERT INTO @.content_facets (tenant_id,content_id,version_id,kind,released,live_from,languages,access_level,published_at,entity_ids) SELECT $1,` + id("8000", "g") + `,` + id("a000", "g") + `,'gallery',true,now()-g*interval '1 hour',ARRAY['en'],'public',now()-g*interval '1 hour',ARRAY(SELECT DISTINCT ` + id("9000", "(1+8000*power(((g::bigint*h*7919)%10007)/10007.0,3))::int") + ` FROM generate_series(1,16) h) FROM generate_series(1,50000) g`,
	} {
		sql := ""
		for _, r := range s {
			if r == '@' {
				sql += qs
			} else {
				sql += string(r)
			}
		}
		if _, err := pool.Exec(t.Context(), sql, tenant.String()); err != nil {
			t.Fatal(err, sql)
		}
	}
	if _, err := pool.Exec(t.Context(), "ANALYZE"); err != nil {
		t.Fatal(err)
	}
	ctx := entitlement.WithMemo(t.Context())
	timed := func(name string, f func() error) {
		var ds []time.Duration
		for range 5 {
			a := time.Now()
			if err := f(); err != nil {
				t.Fatal(name, err)
			}
			ds = append(ds, time.Since(a).Round(time.Millisecond))
		}
		t.Log(name, ds)
	}
	for _, c := range []*summaryCandidates{nil, {timeout: true}} {
		timed(fmt.Sprint("summary timeout=", c != nil), func() error {
			filter := Filter{Kind: "gallery"}
			q, err := svc.compile(ctx, discovery.Reader{Actor: access.Actor{Anonymous: true}, Host: "main.invalid", Mode: access.Lock}, filter)
			if err != nil {
				return err
			}
			sort, _ := svc.parseSort(ctx, discovery.SortNewest, filter)
			_, _, err = svc.settledListingSummary(ctx, filter, q, sort, c)
			return err
		})
	}
	for _, l := range []int{1000, 10000} {
		n := 0
		timed(fmt.Sprint("sitemap entities ", l), func() error {
			p, err := svc.SitemapEntities(ctx, discovery.SitemapOptions{Host: "main.invalid", Kind: "tag", Limit: l})
			n = len(p.Entries)
			return err
		})
		t.Log("entries", n)
		timed(fmt.Sprint("sitemap contents ", l), func() error {
			_, err := svc.SitemapContents(ctx, discovery.SitemapOptions{Host: "main.invalid", Kind: "gallery", Limit: l})
			return err
		})
	}
}
